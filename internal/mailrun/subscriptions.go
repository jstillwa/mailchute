package mailrun

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/graph"
)

const (
	SubscriptionDuration     = 5 * 24 * time.Hour
	SubscriptionRenewWindow  = 48 * time.Hour
	SubscriptionFolderID     = "Inbox"
	SubscriptionStatusActive = "active"
	SubscriptionChangeType   = "created"
	clientStateRandomBytes   = 32
)

type subEntry struct {
	userID          string
	clientStateHash [sha256.Size]byte
}

// SubscriptionManagerConfig configures Graph webhook subscription lifecycle
// management and the O(1) in-memory verification cache.
type SubscriptionManagerConfig struct {
	DB                       *db.DB
	Graph                    graph.MailClient
	NotificationURL          string
	LifecycleNotificationURL string
	Logger                   *slog.Logger
	Now                      func() time.Time
}

// SubscriptionManager coordinates Microsoft Graph change-notification
// subscriptions across SQLite, Graph, and an O(1) in-memory lookup map.
type SubscriptionManager struct {
	db                       *db.DB
	graph                    graph.MailClient
	notificationURL          string
	lifecycleNotificationURL string
	logger                   *slog.Logger
	now                      func() time.Time

	mu   sync.RWMutex
	subs map[string]subEntry // subscriptionID -> {userID, sha256(clientState)}

	opMu        sync.Mutex
	inFlightOps map[string]bool // deduplicates concurrent renew/recreate per key
}

// NewSubscriptionManager constructs a SubscriptionManager.
func NewSubscriptionManager(cfg SubscriptionManagerConfig) (*SubscriptionManager, error) {
	if cfg.DB == nil {
		return nil, errors.New("mailrun: DB is required")
	}
	if cfg.Graph == nil {
		return nil, errors.New("mailrun: Graph client is required")
	}
	notifURL, err := validateWebhookHTTPSURL(cfg.NotificationURL)
	if err != nil {
		return nil, fmt.Errorf("mailrun: invalid NotificationURL: %w", err)
	}
	rawLifecycle := strings.TrimSpace(cfg.LifecycleNotificationURL)
	if rawLifecycle == "" {
		rawLifecycle = strings.TrimRight(notifURL, "/") + "/lifecycle"
	}
	lifecycleURL, err := validateWebhookHTTPSURL(rawLifecycle)
	if err != nil {
		return nil, fmt.Errorf("mailrun: invalid LifecycleNotificationURL: %w", err)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &SubscriptionManager{
		db:                       cfg.DB,
		graph:                    cfg.Graph,
		notificationURL:          notifURL,
		lifecycleNotificationURL: lifecycleURL,
		logger:                   logger,
		now:                      nowFn,
		subs:                     make(map[string]subEntry),
		inFlightOps:              make(map[string]bool),
	}, nil
}

func validateWebhookHTTPSURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return "", errors.New("must be an absolute URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("must use https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must not carry userinfo, query, or fragment")
	}
	return u.String(), nil
}

// Lookup performs an O(1) in-memory check for subscriptionID with zero SQLite access.
func (m *SubscriptionManager) Lookup(subscriptionID string) (userID string, clientStateHash [sha256.Size]byte, ok bool) {
	id := strings.TrimSpace(subscriptionID)
	if id == "" {
		return "", [sha256.Size]byte{}, false
	}
	m.mu.RLock()
	entry, exists := m.subs[id]
	m.mu.RUnlock()
	if !exists {
		return "", [sha256.Size]byte{}, false
	}
	return entry.userID, entry.clientStateHash, true
}

// Count returns the number of active subscriptions cached in memory.
func (m *SubscriptionManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.subs)
}

// SyncFromDB refreshes the O(1) in-memory map from SQLite.
func (m *SubscriptionManager) SyncFromDB(ctx context.Context) error {
	all, err := m.db.AllSubscriptions(ctx)
	if err != nil {
		return err
	}
	next := make(map[string]subEntry, len(all))
	for _, s := range all {
		if len(s.ClientStateHash) != sha256.Size || s.UserID == "" || s.ID == "" {
			continue
		}
		var hash [sha256.Size]byte
		copy(hash[:], s.ClientStateHash)
		next[s.ID] = subEntry{userID: s.UserID, clientStateHash: hash}
	}
	m.mu.Lock()
	m.subs = next
	m.mu.Unlock()
	return nil
}

// ReconcileStartup lists existing Graph subscriptions, removes orphans and
// stale rows, ensures every sorting_enabled & in_rbac_group user has an active
// subscription (5-day expiry, 32-byte CSPRNG clientState SHA-256 hashed), and
// syncs the O(1) in-memory lookup map.
func (m *SubscriptionManager) ReconcileStartup(ctx context.Context) error {
	dbSubs, err := m.db.AllSubscriptions(ctx)
	if err != nil {
		return err
	}
	enabledUsers, err := m.db.ListSortingUsers(ctx)
	if err != nil {
		return err
	}
	graphSubs, err := m.graph.ListSubscriptions(ctx)
	if err != nil {
		return err
	}

	now := m.now()
	enabledByID := make(map[string]db.User, len(enabledUsers))
	for _, u := range enabledUsers {
		enabledByID[u.ID] = u
	}
	dbSubByID := make(map[string]db.Subscription, len(dbSubs))
	for _, s := range dbSubs {
		dbSubByID[s.ID] = s
	}

	survivingGraph := make(map[string]bool)
	activeByUser := make(map[string]db.Subscription)

	for _, gSub := range graphSubs {
		if err := ctx.Err(); err != nil {
			return err
		}
		dbSub, inDB := dbSubByID[gSub.ID]
		user, isEnabled := enabledByID[dbSub.UserID]

		// Only manage remote subscriptions owned by this deployment's NotificationURL
		// so startup reconciliation never deletes another environment's subscriptions.
		if !strings.EqualFold(strings.TrimSpace(gSub.NotificationURL), m.notificationURL) {
			if inDB {
				_ = m.db.ForUser(dbSub.UserID).DeleteSubscription(ctx, dbSub.ID)
			}
			continue
		}

		valid := inDB && isEnabled && len(dbSub.ClientStateHash) == sha256.Size
		if valid {
			expectedRes, rErr := subscriptionResourceForUser(user)
			if rErr != nil {
				valid = false
			} else if gSub.Resource != "" && !strings.EqualFold(strings.TrimSpace(gSub.Resource), expectedRes) {
				valid = false
			}
		}
		if valid && !gSub.ExpirationDateTime.IsZero() && !gSub.ExpirationDateTime.After(now) {
			valid = false
		}
		if valid {
			if _, dup := activeByUser[dbSub.UserID]; dup {
				valid = false
			}
		}

		if !valid {
			if dErr := m.graph.DeleteSubscription(ctx, gSub.ID); dErr != nil && !graph.IsNotFound(dErr) {
				m.logger.Warn("mailrun: delete orphan graph subscription failed", "subscription_id", gSub.ID, "error", dErr.Error())
			}
			if inDB {
				_ = m.db.ForUser(dbSub.UserID).DeleteSubscription(ctx, dbSub.ID)
			}
			continue
		}

		survivingGraph[gSub.ID] = true
		activeByUser[dbSub.UserID] = dbSub

		if !gSub.ExpirationDateTime.IsZero() && gSub.ExpirationDateTime.Sub(now) <= SubscriptionRenewWindow {
			if err := m.renewExisting(ctx, dbSub); err != nil {
				m.logger.Warn("mailrun: startup renew expiring subscription failed", "subscription_id", dbSub.ID, "user_id", dbSub.UserID, "error", err.Error())
			}
		}
	}

	// Remove DB rows whose Graph subscription no longer exists.
	for _, dbSub := range dbSubs {
		if !survivingGraph[dbSub.ID] {
			_ = m.db.ForUser(dbSub.UserID).DeleteSubscription(ctx, dbSub.ID)
		}
	}

	// Ensure every enabled RBAC user has a live subscription.
	for _, u := range enabledUsers {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := activeByUser[u.ID]; ok {
			continue
		}
		if _, err := m.createForUser(ctx, u); err != nil {
			m.logger.Warn("mailrun: create user subscription failed", "user_id", u.ID, "error", err.Error())
		}
	}

	return m.SyncFromDB(ctx)
}

// RenewExpiring renews subscriptions expiring within 48 hours using a single
// PATCH /subscriptions/{id} call (never /reauthorize + PATCH).
func (m *SubscriptionManager) RenewExpiring(ctx context.Context) error {
	allSubs, err := m.db.AllSubscriptions(ctx)
	if err != nil {
		return err
	}
	enabledUsers, err := m.db.ListSortingUsers(ctx)
	if err != nil {
		return err
	}
	enabledByID := make(map[string]db.User, len(enabledUsers))
	for _, u := range enabledUsers {
		enabledByID[u.ID] = u
	}

	activeUsers := make(map[string]bool, len(enabledUsers))
	threshold := m.now().Add(SubscriptionRenewWindow)
	for _, sub := range allSubs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := enabledByID[sub.UserID]; !ok {
			if dErr := m.DeleteForUser(ctx, sub.UserID); dErr != nil {
				m.logger.Warn("mailrun: cleanup disabled user subscription failed", "user_id", sub.UserID, "error", dErr.Error())
			}
			continue
		}
		activeUsers[sub.UserID] = true
		if !sub.ExpiresAt.After(threshold) {
			if err := m.RenewSubscriptionByID(ctx, sub.ID); err != nil {
				m.logger.Warn("mailrun: renew subscription failed", "subscription_id", sub.ID, "user_id", sub.UserID, "error", err.Error())
			}
		}
	}

	// Provision subscriptions for any newly-enabled RBAC users missing one.
	for _, u := range enabledUsers {
		if err := ctx.Err(); err != nil {
			return err
		}
		if activeUsers[u.ID] {
			continue
		}
		if _, err := m.createForUser(ctx, u); err != nil {
			m.logger.Warn("mailrun: create missing user subscription failed", "user_id", u.ID, "error", err.Error())
		}
	}
	return nil
}

// RenewSubscriptionByID renews (and reauthorizes) a subscription using a single
// PATCH /subscriptions/{id} request. If Graph reports 404, it recreates the
// subscription when the owning user is still enabled.
func (m *SubscriptionManager) RenewSubscriptionByID(ctx context.Context, subscriptionID string) error {
	subID := strings.TrimSpace(subscriptionID)
	if subID == "" {
		return errors.New("mailrun: subscriptionID is required")
	}
	if !m.tryStartOp("renew:" + subID) {
		return nil
	}
	defer m.finishOp("renew:" + subID)

	allSubs, err := m.db.AllSubscriptions(ctx)
	if err != nil {
		return err
	}
	var target *db.Subscription
	for i := range allSubs {
		if allSubs[i].ID == subID {
			target = &allSubs[i]
			break
		}
	}
	if target == nil {
		m.removeFromCache(subID)
		return nil
	}

	err = m.renewExisting(ctx, *target)
	if err != nil && graph.IsNotFound(err) {
		return m.RecreateForUser(ctx, target.UserID, target.ID)
	}
	return err
}

func (m *SubscriptionManager) renewExisting(ctx context.Context, sub db.Subscription) error {
	newExpiry := m.now().Add(SubscriptionDuration)
	updated, err := m.graph.RenewSubscription(ctx, sub.ID, newExpiry)
	if err != nil {
		return err
	}
	actualExpiry := updated.ExpirationDateTime
	if actualExpiry.IsZero() {
		actualExpiry = newExpiry
	}
	sub.ExpiresAt = actualExpiry.UTC()
	sub.Status = SubscriptionStatusActive
	if err := m.db.ForUser(sub.UserID).SaveSubscription(ctx, sub); err != nil {
		return err
	}
	m.putInCache(sub.ID, sub.UserID, sub.ClientStateHash)
	return nil
}

// RecreateForUser drops oldSubscriptionID and creates a fresh subscription if
// userID still has sorting enabled and RBAC group membership.
func (m *SubscriptionManager) RecreateForUser(ctx context.Context, userID, oldSubscriptionID string) error {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return errors.New("mailrun: userID is required")
	}
	if !m.tryStartOp("recreate:" + uid) {
		return nil
	}
	defer m.finishOp("recreate:" + uid)

	if oldID := strings.TrimSpace(oldSubscriptionID); oldID != "" {
		m.removeFromCache(oldID)
		_ = m.db.ForUser(uid).DeleteSubscription(ctx, oldID)
	}

	user, err := m.db.UserByID(ctx, uid)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if !user.SortingEnabled || !user.InRBACGroup {
		return nil
	}

	existing, err := m.db.ForUser(uid).Subscriptions(ctx)
	if err == nil && len(existing) > 0 {
		for _, s := range existing {
			m.putInCache(s.ID, uid, s.ClientStateHash)
		}
		return nil
	}

	_, err = m.createForUser(ctx, user)
	return err
}

// DeleteForUser removes all subscriptions for userID from the in-memory cache,
// Microsoft Graph, and SQLite.
func (m *SubscriptionManager) DeleteForUser(ctx context.Context, userID string) error {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return errors.New("mailrun: userID is required")
	}

	m.mu.Lock()
	for id, entry := range m.subs {
		if entry.userID == uid {
			delete(m.subs, id)
		}
	}
	m.mu.Unlock()

	repo := m.db.ForUser(uid)
	subs, err := repo.Subscriptions(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, s := range subs {
		if dErr := m.graph.DeleteSubscription(ctx, s.ID); dErr != nil && !graph.IsNotFound(dErr) && firstErr == nil {
			firstErr = dErr
		}
		if dErr := repo.DeleteSubscription(ctx, s.ID); dErr != nil && firstErr == nil {
			firstErr = dErr
		}
	}
	return firstErr
}

func (m *SubscriptionManager) createForUser(ctx context.Context, user db.User) (db.Subscription, error) {
	resource, err := subscriptionResourceForUser(user)
	if err != nil {
		return db.Subscription{}, err
	}

	clientState, stateHash, err := generateClientState()
	if err != nil {
		return db.Subscription{}, err
	}

	expiresAt := m.now().Add(SubscriptionDuration).UTC()
	created, err := m.graph.CreateSubscription(ctx, graph.CreateSubscriptionRequest{
		Resource:                 resource,
		ChangeType:               SubscriptionChangeType,
		NotificationURL:          m.notificationURL,
		LifecycleNotificationURL: m.lifecycleNotificationURL,
		ExpirationDateTime:       expiresAt,
		ClientState:              clientState,
	})
	if err != nil {
		return db.Subscription{}, err
	}

	actualExpiry := created.ExpirationDateTime
	if actualExpiry.IsZero() {
		actualExpiry = expiresAt
	}

	dbSub := db.Subscription{
		ID:              created.ID,
		UserID:          user.ID,
		FolderID:        SubscriptionFolderID,
		ClientStateHash: stateHash[:],
		ExpiresAt:       actualExpiry.UTC(),
		Status:          SubscriptionStatusActive,
	}
	if err := m.db.ForUser(user.ID).SaveSubscription(ctx, dbSub); err != nil {
		// Best-effort cleanup on Graph so we don't leak an untracked subscription.
		_ = m.graph.DeleteSubscription(ctx, created.ID)
		return db.Subscription{}, err
	}
	m.putInCache(dbSub.ID, user.ID, stateHash[:])
	return dbSub, nil
}

func subscriptionResourceForUser(u db.User) (string, error) {
	mailboxID, err := mailboxForUser(u)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("users/%s/mailFolders('Inbox')/messages", mailboxID), nil
}

func generateClientState() (rawToken string, hash [sha256.Size]byte, err error) {
	var buf [clientStateRandomBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", [sha256.Size]byte{}, fmt.Errorf("mailrun: csprng clientState failed: %w", err)
	}
	rawToken = base64.RawURLEncoding.EncodeToString(buf[:])
	hash = sha256.Sum256([]byte(rawToken))
	return rawToken, hash, nil
}

func (m *SubscriptionManager) putInCache(subID, userID string, hashBytes []byte) {
	if len(hashBytes) != sha256.Size || subID == "" || userID == "" {
		return
	}
	var hash [sha256.Size]byte
	copy(hash[:], hashBytes)
	m.mu.Lock()
	m.subs[subID] = subEntry{userID: userID, clientStateHash: hash}
	m.mu.Unlock()
}

func (m *SubscriptionManager) removeFromCache(subID string) {
	m.mu.Lock()
	delete(m.subs, subID)
	m.mu.Unlock()
}

func (m *SubscriptionManager) tryStartOp(key string) bool {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.inFlightOps[key] {
		return false
	}
	m.inFlightOps[key] = true
	return true
}

func (m *SubscriptionManager) finishOp(key string) {
	m.opMu.Lock()
	delete(m.inFlightOps, key)
	m.opMu.Unlock()
}
