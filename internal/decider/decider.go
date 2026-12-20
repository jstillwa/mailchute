// Package decider provides pluggable AI classification adapters (TypeSafe Jev
// and Google Gemini Decisions) with shared redirect refusal, HTTPS validation,
// bounded retries, scrubbed errors, output validation, and per-user storm caps.
package decider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	DefaultHTTPTimeout       = 30 * time.Second
	DefaultMaxAttempts       = 4
	DefaultBaseRetryDelay    = 250 * time.Millisecond
	DefaultMaxRetryDelay     = 10 * time.Second
	DefaultStormLimitPerHour = 500
	MaxResponseBytes         = 1 << 20 // 1 MiB
	MaxErrorBodyBytes        = 64 << 10
	MaxBodyPreviewRunes      = 4000

	statusTooManyRequests = http.StatusTooManyRequests
	statusSiteOverloaded  = 529
)

var (
	ErrRateLimited     = errors.New("decider: rate limited")
	ErrTransient       = errors.New("decider: transient upstream failure")
	ErrBadRequest      = errors.New("decider: bad request")
	ErrAuth            = errors.New("decider: authentication failed")
	ErrSafetyBlocked   = errors.New("decider: blocked by safety filter")
	ErrStormCap        = errors.New("decider: per-user hourly storm cap exceeded")
	ErrUntrustedURL    = errors.New("decider: untrusted endpoint URL")
	ErrRedirectRefused = errors.New("decider: unexpected HTTP redirect refused")
)

var questionKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Decider evaluates one classification question against an email state.
type Decider interface {
	Decide(ctx context.Context, req Request) (Response, error)
}

// EmailState is the sanitized email representation sent to decider providers.
// Callers must never persist or log raw bodies.
type EmailState struct {
	From               string   `json:"from"`
	FromName           string   `json:"from_name,omitempty"`
	To                 []string `json:"to,omitempty"`
	Cc                 []string `json:"cc,omitempty"`
	Subject            string   `json:"subject"`
	Received           string   `json:"received,omitempty"`
	HasAttachments     bool     `json:"has_attachments,omitempty"`
	HasListUnsubscribe bool     `json:"has_list_unsubscribe,omitempty"`
	BodyPreview        string   `json:"body_preview"`
}

// Question describes a single IR decider node's classification prompt.
type Question struct {
	Key         string
	Mode        ir.DeciderMode
	Title       string
	Question    string
	Caution     ir.Caution
	Buckets     []ir.Bucket
	YesCriteria string
	NoCriteria  string
	Levels      []string
}

// Request is the provider-neutral decider input.
type Request struct {
	Email    EmailState
	Question Question
}

// Response is the validated provider-neutral decider output.
type Response struct {
	BucketID      string
	Confidence    float64
	Probabilities map[string]float64
	Probability   float64
	Rating        int
	Reason        string
	MatchedTerms  []string
	Provider      string
	Model         string
	InputTokens   int
	OutputTokens  int
}

// ToEngineFunc adapts a Decider (plus optional per-user StormLimiter) into an
// engine.DeciderFunc.
func ToEngineFunc(d Decider, userID string, limiter *StormLimiter) engine.DeciderFunc {
	return func(ctx context.Context, node *ir.Node, email engine.Email) (engine.DeciderAnswer, error) {
		if d == nil {
			return engine.DeciderAnswer{}, errors.New("decider: nil Decider")
		}
		if node == nil || node.Decider == nil {
			return engine.DeciderAnswer{}, errors.New("decider: node has no decider payload")
		}
		if limiter != nil && !limiter.Allow(userID) {
			return engine.DeciderAnswer{}, ErrStormCap
		}

		var received string
		if !email.ReceivedAt.IsZero() {
			received = email.ReceivedAt.UTC().Format(time.RFC3339)
		}

		dec := node.Decider
		req := Request{
			Email: EmailState{
				From:               email.FromAddress,
				FromName:           email.FromName,
				To:                 slicesClone(email.To),
				Cc:                 slicesClone(email.Cc),
				Subject:            email.Subject,
				Received:           received,
				HasAttachments:     email.HasAttachments,
				HasListUnsubscribe: email.HasListUnsubscribe,
				BodyPreview:        truncateRunes(email.Body, MaxBodyPreviewRunes),
			},
			Question: Question{
				Key:         sanitizeQuestionKey(string(node.ID)),
				Mode:        dec.Mode,
				Title:       node.Title,
				Question:    dec.Question,
				Caution:     dec.Caution,
				Buckets:     append([]ir.Bucket(nil), dec.Buckets...),
				YesCriteria: dec.YesCriteria,
				NoCriteria:  dec.NoCriteria,
				Levels:      append([]string(nil), dec.Levels...),
			},
		}

		resp, err := d.Decide(ctx, req)
		if err != nil {
			return engine.DeciderAnswer{}, err
		}

		return engine.DeciderAnswer{
			BucketID:      resp.BucketID,
			Confidence:    resp.Confidence,
			Probabilities: resp.Probabilities,
			Probability:   resp.Probability,
			Rating:        resp.Rating,
			Reason:        resp.Reason,
			MatchedTerms:  resp.MatchedTerms,
			Provider:      resp.Provider,
			Model:         resp.Model,
			InputTokens:   resp.InputTokens,
			OutputTokens:  resp.OutputTokens,
		}, nil
	}
}

// StormLimiter enforces an in-memory per-user hourly decider call cap for
// storm/blast-radius isolation.
type StormLimiter struct {
	limit int
	now   func() time.Time

	mu        sync.Mutex
	calls     map[string][]time.Time
	lastSweep time.Time
}

// NewStormLimiter creates an hourly per-user limiter. If limitPerHour <= 0,
// DefaultStormLimitPerHour (500) is used.
func NewStormLimiter(limitPerHour int, now func() time.Time) *StormLimiter {
	if limitPerHour <= 0 {
		limitPerHour = DefaultStormLimitPerHour
	}
	if now == nil {
		now = time.Now
	}
	return &StormLimiter{
		limit: limitPerHour,
		now:   now,
		calls: make(map[string][]time.Time),
	}
}

// Allow records one attempt for userID and reports whether it is within the
// hourly cap. Empty userIDs are rejected.
func (s *StormLimiter) Allow(userID string) bool {
	if s == nil {
		return true
	}
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return false
	}

	now := s.now()
	cutoff := now.Add(-time.Hour)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.sweepLocked(now, cutoff)

	kept := pruneTimestamps(s.calls[uid], cutoff)
	if len(kept) >= s.limit {
		s.calls[uid] = kept
		return false
	}
	s.calls[uid] = append(kept, now)
	return true
}

// Remaining returns how many calls userID may still make in the current hour.
func (s *StormLimiter) Remaining(userID string) int {
	if s == nil {
		return DefaultStormLimitPerHour
	}
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return 0
	}
	now := s.now()
	cutoff := now.Add(-time.Hour)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.sweepLocked(now, cutoff)

	kept := pruneTimestamps(s.calls[uid], cutoff)
	if len(kept) == 0 {
		delete(s.calls, uid)
		return s.limit
	}
	s.calls[uid] = kept
	if len(kept) >= s.limit {
		return 0
	}
	return s.limit - len(kept)
}

func (s *StormLimiter) sweepLocked(now, cutoff time.Time) {
	if !s.lastSweep.IsZero() && now.Sub(s.lastSweep) < time.Hour {
		return
	}
	s.lastSweep = now
	for uid, ts := range s.calls {
		kept := pruneTimestamps(ts, cutoff)
		if len(kept) == 0 {
			delete(s.calls, uid)
		} else {
			s.calls[uid] = kept
		}
	}
}

func pruneTimestamps(timestamps []time.Time, cutoff time.Time) []time.Time {
	kept := timestamps[:0]
	for _, ts := range timestamps {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	return kept
}

// ValidateQuestion checks that the request's question matches the cross-provider
// IR invariants before making an outbound call.
func ValidateQuestion(q Question) error {
	if !questionKeyRe.MatchString(q.Key) {
		return fmt.Errorf("%w: question key must match [A-Za-z0-9_-]{1,64}", ErrBadRequest)
	}
	switch q.Mode {
	case ir.ModeChoice:
		if len(q.Buckets) < ir.MinBuckets || len(q.Buckets) > ir.MaxBuckets {
			return fmt.Errorf("%w: choice mode requires %d-%d buckets", ErrBadRequest, ir.MinBuckets, ir.MaxBuckets)
		}
		seen := make(map[string]bool, len(q.Buckets))
		for _, b := range q.Buckets {
			if !questionKeyRe.MatchString(b.ID) || b.ID == ir.BranchOther {
				return fmt.Errorf("%w: invalid bucket id", ErrBadRequest)
			}
			if seen[b.ID] {
				return fmt.Errorf("%w: duplicate bucket id", ErrBadRequest)
			}
			seen[b.ID] = true
		}
	case ir.ModeYesNo:
		if strings.TrimSpace(q.Question) == "" && strings.TrimSpace(q.Title) == "" {
			return fmt.Errorf("%w: yesno mode requires question text", ErrBadRequest)
		}
		if strings.TrimSpace(q.YesCriteria) == "" || strings.TrimSpace(q.NoCriteria) == "" {
			return fmt.Errorf("%w: yesno mode requires both criteria", ErrBadRequest)
		}
	case ir.ModeScale:
		if len(q.Levels) < ir.MinScaleLevels || len(q.Levels) > ir.MaxScaleLevels {
			return fmt.Errorf("%w: scale mode requires %d-%d levels", ErrBadRequest, ir.MinScaleLevels, ir.MaxScaleLevels)
		}
	default:
		return fmt.Errorf("%w: unsupported decider mode %q", ErrBadRequest, q.Mode)
	}
	return nil
}

// ValidateResponse enforces strict bucket ID membership and numeric ranges.
// Unknown or out-of-range choice buckets fall back safely to ir.BranchOther.
func ValidateResponse(q Question, resp Response) (Response, error) {
	switch q.Mode {
	case ir.ModeChoice:
		allowed := make(map[string]bool, len(q.Buckets))
		for _, b := range q.Buckets {
			allowed[b.ID] = true
		}

		cleanProbs := make(map[string]float64, len(q.Buckets)+1)
		for k, v := range resp.Probabilities {
			if (allowed[k] || k == ir.BranchOther) && isUnitFloat(v) {
				cleanProbs[k] = v
			}
		}
		resp.Probabilities = cleanProbs

		if !isUnitFloat(resp.Confidence) {
			resp.Confidence = 0
		}
		if !allowed[resp.BucketID] {
			resp.BucketID = ir.BranchOther
			resp.Confidence = 0
		}
		return resp, nil

	case ir.ModeYesNo:
		if !isUnitFloat(resp.Probability) {
			return Response{}, fmt.Errorf("%w: yesno probability out of range", ErrTransient)
		}
		if !isUnitFloat(resp.Confidence) || resp.Confidence == 0 {
			resp.Confidence = math.Max(resp.Probability, 1-resp.Probability)
		}
		return resp, nil

	case ir.ModeScale:
		if resp.Rating < 1 || resp.Rating > len(q.Levels) {
			return Response{}, fmt.Errorf("%w: scale rating %d out of range 1..%d", ErrTransient, resp.Rating, len(q.Levels))
		}
		if !isUnitFloat(resp.Confidence) {
			resp.Confidence = 0
		}
		return resp, nil

	default:
		return Response{}, fmt.Errorf("%w: unsupported decider mode", ErrBadRequest)
	}
}

type httpClientOptions struct {
	HTTPClient     *http.Client
	MaxAttempts    int
	BaseRetryDelay time.Duration
	MaxRetryDelay  time.Duration
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error
}

type safeTransport struct {
	baseURL        string
	endpointPath   string
	httpClient     *http.Client
	maxAttempts    int
	baseRetryDelay time.Duration
	maxRetryDelay  time.Duration
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
}

func newSafeTransport(rawBaseURL, defaultBaseURL, defaultSuffix string, opts httpClientOptions) (*safeTransport, error) {
	base := strings.TrimRight(strings.TrimSpace(rawBaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	u, err := validateEndpointURL(base)
	if err != nil {
		return nil, err
	}

	target := u.String()
	if defaultSuffix != "" && !strings.HasSuffix(u.Path, defaultSuffix) {
		target = strings.TrimRight(target, "/") + defaultSuffix
	}
	finalURL, err := validateEndpointURL(target)
	if err != nil {
		return nil, err
	}

	var hc http.Client
	if opts.HTTPClient != nil {
		hc = *opts.HTTPClient
	} else {
		hc = http.Client{
			Timeout: DefaultHTTPTimeout,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				ForceAttemptHTTP2:   true,
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			},
		}
	}
	if hc.Timeout <= 0 {
		hc.Timeout = DefaultHTTPTimeout
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	baseDelay := opts.BaseRetryDelay
	if baseDelay <= 0 {
		baseDelay = DefaultBaseRetryDelay
	}
	maxDelay := opts.MaxRetryDelay
	if maxDelay <= 0 {
		maxDelay = DefaultMaxRetryDelay
	}
	if maxDelay < baseDelay {
		maxDelay = baseDelay
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}

	return &safeTransport{
		baseURL:        finalURL.String(),
		endpointPath:   finalURL.Path,
		httpClient:     &hc,
		maxAttempts:    maxAttempts,
		baseRetryDelay: baseDelay,
		maxRetryDelay:  maxDelay,
		now:            nowFn,
		sleep:          sleepFn,
	}, nil
}

// validateEndpointURL requires HTTPS for all non-loopback hosts, forbids
// userinfo, query parameters, fragments, and ambiguous paths. Loopback HTTP is
// allowed exclusively for local test servers.
func validateEndpointURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty URL", ErrUntrustedURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, fmt.Errorf("%w: must be an absolute URL", ErrUntrustedURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w: URL must not carry userinfo, query, or fragment", ErrUntrustedURL)
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme == "https":
	case scheme == "http" && isLoopbackHost(u.Hostname()):
	default:
		return nil, fmt.Errorf("%w: scheme %q requires https", ErrUntrustedURL, sanitizeIdentifier(scheme))
	}
	if strings.Contains(u.Path, "..") || strings.Contains(u.Path, `\`) || strings.HasPrefix(u.Path, "//") {
		return nil, fmt.Errorf("%w: invalid path", ErrUntrustedURL)
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type rawHTTPResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func (t *safeTransport) postJSON(
	ctx context.Context,
	provider string,
	payload []byte,
	setHeaders func(req *http.Request),
	classifyError func(status int, hdr http.Header, body []byte) (retry bool, err error),
) (rawHTTPResponse, error) {
	for attempt := 1; attempt <= t.maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return rawHTTPResponse{}, err
		}

		res, retryDelay, shouldRetry, err := t.singleAttempt(ctx, provider, payload, setHeaders, classifyError, attempt)
		if err == nil {
			return res, nil
		}
		if !shouldRetry || attempt == t.maxAttempts || ctx.Err() != nil {
			return rawHTTPResponse{}, err
		}
		if sleepErr := t.sleep(ctx, retryDelay); sleepErr != nil {
			return rawHTTPResponse{}, sleepErr
		}
	}
	return rawHTTPResponse{}, fmt.Errorf("%w: %s exhausted %d attempts", ErrTransient, provider, t.maxAttempts)
}

func (t *safeTransport) singleAttempt(
	ctx context.Context,
	provider string,
	payload []byte,
	setHeaders func(req *http.Request),
	classifyError func(status int, hdr http.Header, body []byte) (retry bool, err error),
	attempt int,
) (rawHTTPResponse, time.Duration, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL, strings.NewReader(string(payload)))
	if err != nil {
		return rawHTTPResponse{}, 0, false, fmt.Errorf("%w: %s request build failed", ErrBadRequest, provider)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if setHeaders != nil {
		setHeaders(req)
	}

	resp, err := t.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return rawHTTPResponse{}, 0, false, ctxErr
		}
		// Never return *url.Error directly so URLs/headers stay scrubbed.
		return rawHTTPResponse{}, t.retryDelay(attempt, ""), true, fmt.Errorf("%w: %s transport failure", ErrTransient, provider)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		drainBody(resp.Body)
		return rawHTTPResponse{}, 0, false, fmt.Errorf("%w: %s status=%d", ErrRedirectRefused, provider, resp.StatusCode)
	}

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		drainBody(resp.Body)
		retry, mappedErr := classifyError(resp.StatusCode, resp.Header, errBody)
		var delay time.Duration
		if retry {
			delay = t.retryDelay(attempt, resp.Header.Get("Retry-After"))
		}
		return rawHTTPResponse{}, delay, retry, mappedErr
	}

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return rawHTTPResponse{}, 0, false, ctxErr
		}
		return rawHTTPResponse{}, t.retryDelay(attempt, ""), true, fmt.Errorf("%w: %s read body failed", ErrTransient, provider)
	}
	if int64(len(data)) > MaxResponseBytes {
		return rawHTTPResponse{}, 0, false, fmt.Errorf("%w: %s response exceeded %d-byte limit", ErrTransient, provider, MaxResponseBytes)
	}

	return rawHTTPResponse{
		Status: resp.StatusCode,
		Header: resp.Header.Clone(),
		Body:   data,
	}, 0, false, nil
}

func (t *safeTransport) retryDelay(attempt int, retryAfterHeader string) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if parsed, ok := parseRetryAfter(retryAfterHeader, t.now()); ok {
		if parsed >= t.maxRetryDelay {
			return t.maxRetryDelay
		}
		jitter := randomDuration(min(t.baseRetryDelay, 250*time.Millisecond))
		if t.maxRetryDelay-parsed <= jitter {
			return t.maxRetryDelay
		}
		return parsed + jitter
	}
	shift := min(attempt-1, 6)
	exp := t.baseRetryDelay * time.Duration(1<<shift)
	if exp > t.maxRetryDelay {
		exp = t.maxRetryDelay
	}
	half := exp / 2
	delay := half + randomDuration(exp-half+1)
	if delay > t.maxRetryDelay {
		return t.maxRetryDelay
	}
	return delay
}

func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	val := strings.TrimSpace(raw)
	if val == "" {
		return 0, false
	}
	const maxRetryAfterSeconds = int64(math.MaxInt64 / int64(time.Second))
	if secs, err := strconv.ParseInt(val, 10, 64); err == nil {
		if secs <= 0 {
			return 0, true
		}
		if secs > maxRetryAfterSeconds {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	} else if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(val, "-") {
			return 0, true
		}
		return time.Duration(math.MaxInt64), true
	}
	if t, err := http.ParseTime(val); err == nil {
		diff := t.Sub(now)
		if diff <= 0 {
			return 0, true
		}
		return diff, true
	}
	return 0, false
}

func isEmptyOrNullJSON(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func randomDuration(maxExclusive time.Duration) time.Duration {
	if maxExclusive <= 1 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return maxExclusive / 2
	}
	n := binary.LittleEndian.Uint64(buf[:])
	return time.Duration(n % uint64(maxExclusive))
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func drainBody(r io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, MaxErrorBodyBytes))
}

func sanitizeQuestionKey(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
			if b.Len() >= 64 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "decision"
	}
	return b.String()
}

func sanitizeIdentifier(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == ':' {
			b.WriteRune(r)
			if b.Len() >= 96 {
				break
			}
		}
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func isUnitFloat(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f <= 1
}

func slicesClone(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func formatBucketCriteria(b ir.Bucket) string {
	var parts []string
	if name := strings.TrimSpace(b.Name); name != "" {
		parts = append(parts, name)
	}
	if desc := strings.TrimSpace(b.Description); desc != "" {
		parts = append(parts, desc)
	}
	if ex := strings.TrimSpace(b.Example); ex != "" {
		parts = append(parts, "Example: "+ex)
	}
	if nh := strings.TrimSpace(b.NotHere); nh != "" {
		parts = append(parts, "Not here: "+nh)
	}
	if len(parts) == 0 {
		return b.ID
	}
	return strings.Join(parts, ". ")
}
