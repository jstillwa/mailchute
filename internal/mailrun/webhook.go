package mailrun

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	MaxWebhookBodyBytes       = 128 << 10 // 128 KB
	MaxWebhookNotifications   = 64
	MaxValidationTokenBytes   = 256
	DefaultGlobalRatePerSec   = 100.0
	DefaultGlobalBurst        = 200.0
	DefaultPerIPRatePerSec    = 20.0
	DefaultPerIPBurst         = 40.0
	maxTrackedIPBuckets       = 10000
	ipBucketIdleExpiry        = 5 * time.Minute
	asyncLifecycleTimeout     = 30 * time.Second
	webhookTriggerSweepWindow = 2 * time.Minute
)

// UserWaker triggers an asynchronous coalesced delta sweep for a DB-bound userID.
type UserWaker interface {
	WakeUser(userID string)
}

// LeaseGate provides the runner's active lease context when held.
type LeaseGate interface {
	LeaseContext() (context.Context, bool)
}

// WakeUser schedules a non-blocking single-flight delta sweep for userID
// when this Runner currently holds the global runner lease.
func (r *Runner) WakeUser(userID string) {
	if r == nil || strings.TrimSpace(userID) == "" {
		return
	}
	r.stateMu.Lock()
	if !r.leaseHeld || r.leaseCtx == nil {
		r.stateMu.Unlock()
		return
	}
	leaseCtx := r.leaseCtx
	r.wakeWG.Add(1)
	r.stateMu.Unlock()

	r.flightMu.Lock()
	if st := r.userFlight[userID]; st != nil && st.running {
		st.dirty = true
		r.flightMu.Unlock()
		r.wakeWG.Done()
		return
	}
	r.flightMu.Unlock()

	go func() {
		defer r.wakeWG.Done()
		ctx, cancel := context.WithTimeout(leaseCtx, webhookTriggerSweepWindow)
		defer cancel()
		if !r.HasLease() {
			return
		}
		if !r.ensureCanaryHealthy(ctx) {
			return
		}
		if err := r.TriggerUser(ctx, userID); err != nil {
			r.logger.Warn("mailrun: webhook-triggered user sweep failed", "user_id", userID, "error", err.Error())
		}
	}()
}

// WebhookConfig configures the hardened Microsoft Graph webhook receiver.
type WebhookConfig struct {
	TenantID          string
	Subscriptions     *SubscriptionManager
	Waker             UserWaker
	LeaseGate         LeaseGate
	Logger            *slog.Logger
	Now               func() time.Time
	GlobalRatePerSec  float64
	GlobalBurst       float64
	PerIPRatePerSec   float64
	PerIPBurst        float64
	TrustProxyHeaders bool
}

// WebhookHandler serves POST /webhooks/graph and POST /webhooks/graph/lifecycle.
type WebhookHandler struct {
	tenantID          string
	subs              *SubscriptionManager
	waker             UserWaker
	leaseGate         LeaseGate
	logger            *slog.Logger
	now               func() time.Time
	limiter           *webhookRateLimiter
	trustProxyHeaders bool

	wg sync.WaitGroup
}

// NewWebhookHandler constructs a hardened WebhookHandler.
func NewWebhookHandler(cfg WebhookConfig) (*WebhookHandler, error) {
	tenantID := strings.TrimSpace(cfg.TenantID)
	if tenantID == "" {
		return nil, errors.New("mailrun: TenantID is required")
	}
	if cfg.Subscriptions == nil {
		return nil, errors.New("mailrun: Subscriptions is required")
	}
	if cfg.Waker == nil {
		return nil, errors.New("mailrun: Waker is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	gRate := cfg.GlobalRatePerSec
	if gRate <= 0 {
		gRate = DefaultGlobalRatePerSec
	}
	gBurst := cfg.GlobalBurst
	if gBurst <= 0 {
		gBurst = DefaultGlobalBurst
	}
	ipRate := cfg.PerIPRatePerSec
	if ipRate <= 0 {
		ipRate = DefaultPerIPRatePerSec
	}
	ipBurst := cfg.PerIPBurst
	if ipBurst <= 0 {
		ipBurst = DefaultPerIPBurst
	}

	leaseGate := cfg.LeaseGate
	if leaseGate == nil {
		if lg, ok := cfg.Waker.(LeaseGate); ok {
			leaseGate = lg
		}
	}

	return &WebhookHandler{
		tenantID:          tenantID,
		subs:              cfg.Subscriptions,
		waker:             cfg.Waker,
		leaseGate:         leaseGate,
		logger:            logger,
		now:               nowFn,
		limiter:           newWebhookRateLimiter(gRate, gBurst, ipRate, ipBurst, nowFn),
		trustProxyHeaders: cfg.TrustProxyHeaders,
	}, nil
}

// RegisterRoutes mounts /webhooks/graph and /webhooks/graph/lifecycle on mux.
func (h *WebhookHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/webhooks/graph", h.HandleNotification)
	mux.HandleFunc("/webhooks/graph/lifecycle", h.HandleLifecycle)
}

// Wait blocks until all in-flight asynchronous lifecycle tasks finish.
func (h *WebhookHandler) Wait() {
	h.wg.Wait()
}

type graphNotificationPayload struct {
	Value []graphNotification `json:"value"`
}

type graphNotification struct {
	SubscriptionID string `json:"subscriptionId"`
	ClientState    string `json:"clientState"`
	TenantID       string `json:"tenantId"`
	ChangeType     string `json:"changeType"`
	LifecycleEvent string `json:"lifecycleEvent"`
	Resource       string `json:"resource"` // ignored; routing uses DB-bound userID only
}

// HandleNotification processes POST /webhooks/graph validation handshakes and
// change notifications without touching SQLite on the 202 path.
func (h *WebhookHandler) HandleNotification(w http.ResponseWriter, r *http.Request) {
	payload, handled := h.parseAndGateRequest(w, r)
	if handled {
		return
	}

	if h.leaseGate != nil {
		if _, ok := h.leaseGate.LeaseContext(); !ok {
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}

	woken := make(map[string]bool)
	for _, item := range payload.Value {
		userID, ok := h.verifyItem(item)
		if !ok || woken[userID] {
			continue
		}
		woken[userID] = true
		h.waker.WakeUser(userID)
	}

	w.WriteHeader(http.StatusAccepted)
}

// HandleLifecycle processes POST /webhooks/graph/lifecycle validation
// handshakes and reauthorizationRequired, subscriptionRemoved, and missed events.
func (h *WebhookHandler) HandleLifecycle(w http.ResponseWriter, r *http.Request) {
	payload, handled := h.parseAndGateRequest(w, r)
	if handled {
		return
	}

	parentCtx := context.Background()
	if h.leaseGate != nil {
		leaseCtx, ok := h.leaseGate.LeaseContext()
		if !ok {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		parentCtx = leaseCtx
	}

	renewed := make(map[string]bool)
	recreated := make(map[string]bool)
	woken := make(map[string]bool)

	for _, item := range payload.Value {
		userID, ok := h.verifyItem(item)
		if !ok {
			continue
		}

		switch strings.TrimSpace(item.LifecycleEvent) {
		case "reauthorizationRequired":
			subID := strings.TrimSpace(item.SubscriptionID)
			if subID == "" || renewed[subID] {
				continue
			}
			renewed[subID] = true
			h.spawnAsync(parentCtx, func(ctx context.Context) {
				if err := h.subs.RenewSubscriptionByID(ctx, subID); err != nil {
					h.logger.Warn("mailrun: lifecycle reauthorization PATCH failed", "subscription_id", subID, "error", err.Error())
				}
			})

		case "subscriptionRemoved":
			subID := strings.TrimSpace(item.SubscriptionID)
			if !recreated[userID] {
				recreated[userID] = true
				h.spawnAsync(parentCtx, func(ctx context.Context) {
					if err := h.subs.RecreateForUser(ctx, userID, subID); err != nil {
						h.logger.Warn("mailrun: lifecycle subscription recreate failed", "user_id", userID, "error", err.Error())
					}
				})
			}
			if !woken[userID] {
				woken[userID] = true
				h.waker.WakeUser(userID)
			}

		case "missed":
			if !woken[userID] {
				woken[userID] = true
				h.waker.WakeUser(userID)
			}
		}
	}

	w.WriteHeader(http.StatusAccepted)
}

func (h *WebhookHandler) spawnAsync(parentCtx context.Context, fn func(context.Context)) {
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		ctx, cancel := context.WithTimeout(parentCtx, asyncLifecycleTimeout)
		defer cancel()
		fn(ctx)
	}()
}

func (h *WebhookHandler) parseAndGateRequest(w http.ResponseWriter, r *http.Request) (graphNotificationPayload, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return graphNotificationPayload{}, true
	}

	clientIP := h.clientIP(r)
	if !h.limiter.allow(clientIP) {
		h.logger.Warn("mailrun: rejected webhook request",
			"reason", "rate_limited",
			"endpoint", sanitizeWebhookLogValue(r.URL.Path),
			"client_ip", sanitizeWebhookLogValue(clientIP),
		)
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return graphNotificationPayload{}, true
	}

	q := r.URL.Query()
	if q.Has("validationToken") {
		token := q.Get("validationToken")
		if !isValidValidationToken(token) {
			http.Error(w, "invalid validation token", http.StatusBadRequest)
			return graphNotificationPayload{}, true
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(token))
		return graphNotificationPayload{}, true
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxWebhookBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return graphNotificationPayload{}, true
		}
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return graphNotificationPayload{}, true
	}

	var payload graphNotificationPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return graphNotificationPayload{}, true
	}
	if len(payload.Value) > MaxWebhookNotifications {
		http.Error(w, "too many notifications", http.StatusBadRequest)
		return graphNotificationPayload{}, true
	}
	return payload, false
}

func (h *WebhookHandler) verifyItem(item graphNotification) (string, bool) {
	subID := strings.TrimSpace(item.SubscriptionID)
	safeSubID := sanitizeWebhookLogValue(subID)
	userID, expectedHash, ok := h.subs.Lookup(subID)
	if !ok {
		h.logger.Debug("mailrun: rejected webhook notification",
			"reason", "unknown_subscription",
			"subscription_id", safeSubID,
			"change_type", sanitizeWebhookLogValue(item.ChangeType),
			"lifecycle_event", sanitizeWebhookLogValue(item.LifecycleEvent),
		)
		return "", false
	}
	receivedTenant := strings.TrimSpace(item.TenantID)
	if !strings.EqualFold(receivedTenant, h.tenantID) {
		h.logger.Warn("mailrun: rejected webhook notification",
			"reason", "tenant_mismatch",
			"subscription_id", safeSubID,
			"user_id", userID,
			"received_tenant_id", sanitizeWebhookLogValue(receivedTenant),
		)
		return "", false
	}
	if item.ClientState == "" {
		h.logger.Warn("mailrun: rejected webhook notification",
			"reason", "client_state_missing",
			"subscription_id", safeSubID,
			"user_id", userID,
		)
		return "", false
	}
	sum := sha256.Sum256([]byte(item.ClientState))
	if subtle.ConstantTimeCompare(sum[:], expectedHash[:]) != 1 {
		h.logger.Warn("mailrun: rejected webhook notification",
			"reason", "client_state_mismatch",
			"subscription_id", safeSubID,
			"user_id", userID,
		)
		return "", false
	}
	return userID, true
}

func sanitizeWebhookLogValue(raw string) string {
	const maxLen = 128
	trimmed := strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(min(len(trimmed), maxLen))
	for _, r := range trimmed {
		if b.Len() >= maxLen {
			break
		}
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isValidValidationToken(token string) bool {
	if len(token) == 0 || len(token) > MaxValidationTokenBytes {
		return false
	}
	if !utf8.ValidString(token) {
		return false
	}
	for i := 0; i < len(token); i++ {
		b := token[i]
		if b < 0x20 || b >= 0x7f {
			return false
		}
	}
	return true
}

func (h *WebhookHandler) clientIP(r *http.Request) string {
	if h.trustProxyHeaders {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if first, _, _ := strings.Cut(xff, ","); strings.TrimSpace(first) != "" {
				return strings.TrimSpace(first)
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if addr := strings.TrimSpace(r.RemoteAddr); addr != "" {
		return addr
	}
	return "unknown"
}

type tokenBucket struct {
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
}

func (b *tokenBucket) refill(now time.Time, ratePerSec, burst float64) {
	if b.lastRefill.IsZero() {
		b.tokens = burst
		b.lastRefill = now
		b.lastSeen = now
		return
	}
	if elapsed := now.Sub(b.lastRefill).Seconds(); elapsed > 0 {
		b.tokens += elapsed * ratePerSec
		if b.tokens > burst {
			b.tokens = burst
		}
		b.lastRefill = now
	}
	b.lastSeen = now
}

type webhookRateLimiter struct {
	globalRate  float64
	globalBurst float64
	perIPRate   float64
	perIPBurst  float64
	now         func() time.Time

	mu        sync.Mutex
	global    tokenBucket
	ipBuckets map[string]*tokenBucket
}

func newWebhookRateLimiter(gRate, gBurst, ipRate, ipBurst float64, now func() time.Time) *webhookRateLimiter {
	return &webhookRateLimiter{
		globalRate:  gRate,
		globalBurst: gBurst,
		perIPRate:   ipRate,
		perIPBurst:  ipBurst,
		now:         now,
		ipBuckets:   make(map[string]*tokenBucket),
	}
}

func (l *webhookRateLimiter) allow(ip string) bool {
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	l.global.refill(now, l.globalRate, l.globalBurst)

	b := l.ipBuckets[ip]
	if b == nil {
		if len(l.ipBuckets) >= maxTrackedIPBuckets {
			l.pruneIdleLocked(now)
		}
		if len(l.ipBuckets) >= maxTrackedIPBuckets {
			return false
		}
		b = &tokenBucket{tokens: l.perIPBurst, lastRefill: now, lastSeen: now}
		l.ipBuckets[ip] = b
	} else {
		b.refill(now, l.perIPRate, l.perIPBurst)
	}

	if b.tokens < 1.0 || l.global.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	l.global.tokens -= 1.0
	return true
}

func (l *webhookRateLimiter) pruneIdleLocked(now time.Time) {
	cutoff := now.Add(-ipBucketIdleExpiry)
	for k, b := range l.ipBuckets {
		if b.lastSeen.Before(cutoff) {
			delete(l.ipBuckets, k)
		}
	}
}
