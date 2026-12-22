package mailrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/ir"
)

type subGraphFake struct {
	mu          sync.Mutex
	subs        map[string]graph.Subscription
	clientState map[string]string
	seq         int
	createReqs  []graph.CreateSubscriptionRequest
	renewCalls  []renewCall
	deleteCalls []string
	listCalls   int
}

type renewCall struct {
	ID        string
	ExpiresAt time.Time
}

func newSubGraphFake() *subGraphFake {
	return &subGraphFake{
		subs:        make(map[string]graph.Subscription),
		clientState: make(map[string]string),
	}
}

func (f *subGraphFake) ResolveUser(context.Context, string) (graph.UserProfile, error) {
	return graph.UserProfile{}, nil
}
func (f *subGraphFake) CheckGroupMember(context.Context, string, string) (bool, error) {
	return true, nil
}
func (f *subGraphFake) WalkFolders(context.Context, string) ([]graph.Folder, error) {
	return nil, nil
}
func (f *subGraphFake) CreateFolder(context.Context, string, string) (graph.Folder, error) {
	return graph.Folder{}, nil
}
func (f *subGraphFake) DeltaInbox(context.Context, string, string) (graph.DeltaResult, error) {
	return graph.DeltaResult{}, nil
}
func (f *subGraphFake) GetMessage(context.Context, string, string) (graph.MessageSummary, error) {
	return graph.MessageSummary{}, nil
}
func (f *subGraphFake) GetBodyPlainText(context.Context, string, string) (string, error) {
	return "", nil
}
func (f *subGraphFake) GetMessageBody(context.Context, string, string, int, bool) (string, error) {
	return "", nil
}
func (f *subGraphFake) FindByInternetMessageID(context.Context, string, string) ([]graph.MessageSummary, error) {
	return nil, nil
}
func (f *subGraphFake) MoveMessage(context.Context, string, string, string) (graph.MoveResult, error) {
	return graph.MoveResult{}, nil
}
func (f *subGraphFake) GetWebLink(context.Context, string, string) (string, error) {
	return "", nil
}
func (f *subGraphFake) PatchMessage(context.Context, string, string, graph.MessagePatch) error {
	return nil
}
func (f *subGraphFake) RBACCanaryCheck(context.Context, []string) error { return nil }
func (f *subGraphFake) ListGALUsers(context.Context) ([]graph.GALDirectoryUser, error) {
	return nil, nil
}
func (f *subGraphFake) ListGALGroupsWithMembers(context.Context) ([]graph.GALDirectoryGroup, map[string][]string, error) {
	return nil, nil, nil
}

func (f *subGraphFake) CreateSubscription(_ context.Context, req graph.CreateSubscriptionRequest) (graph.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("sub-%d", f.seq)
	sub := graph.Subscription{
		ID:                       id,
		Resource:                 req.Resource,
		ChangeType:               req.ChangeType,
		NotificationURL:          req.NotificationURL,
		LifecycleNotificationURL: req.LifecycleNotificationURL,
		ExpirationDateTime:       req.ExpirationDateTime,
	}
	f.subs[id] = sub
	f.clientState[id] = req.ClientState
	f.createReqs = append(f.createReqs, req)
	return sub, nil
}

func (f *subGraphFake) RenewSubscription(_ context.Context, subscriptionID string, expiresAt time.Time) (graph.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewCalls = append(f.renewCalls, renewCall{ID: subscriptionID, ExpiresAt: expiresAt})
	sub, ok := f.subs[subscriptionID]
	if !ok {
		return graph.Subscription{}, &graph.GraphError{
			Method: http.MethodPatch,
			Status: http.StatusNotFound,
			Code:   "ResourceNotFound",
		}
	}
	sub.ExpirationDateTime = expiresAt
	f.subs[subscriptionID] = sub
	return sub, nil
}

func (f *subGraphFake) DeleteSubscription(_ context.Context, subscriptionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, subscriptionID)
	if _, ok := f.subs[subscriptionID]; !ok {
		return &graph.GraphError{
			Method: http.MethodDelete,
			Status: http.StatusNotFound,
			Code:   "ResourceNotFound",
		}
	}
	delete(f.subs, subscriptionID)
	delete(f.clientState, subscriptionID)
	return nil
}

func (f *subGraphFake) ListSubscriptions(context.Context) ([]graph.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	out := make([]graph.Subscription, 0, len(f.subs))
	for _, s := range f.subs {
		out = append(out, s)
	}
	return out, nil
}

type recordingWaker struct {
	mu    sync.Mutex
	woken []string
}

func (w *recordingWaker) WakeUser(userID string) {
	w.mu.Lock()
	w.woken = append(w.woken, userID)
	w.mu.Unlock()
}

func (w *recordingWaker) users() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, len(w.woken))
	copy(out, w.woken)
	return out
}

func createUserForSubTest(t *testing.T, d *db.DB, oid string, sorting, inRBAC bool) db.User {
	t.Helper()
	ctx := context.Background()
	seq := testUserSeq.Add(1)
	u, err := d.CreateUser(ctx, db.NewUser{
		OktaIssuer:    "https://idp.example.com/oauth2/default",
		OktaSub:       fmt.Sprintf("sub-user-%d", seq),
		ADImmutableID: fmt.Sprintf("ad-%d", seq),
		EntraOID:      oid,
		Email:         fmt.Sprintf("user%d@example.com", seq),
		DisplayName:   "Test User",
		InRBACGroup:   inRBAC,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if sorting {
		if err := d.ForUser(u.ID).SetSortingEnabled(ctx, true); err != nil {
			t.Fatalf("SetSortingEnabled: %v", err)
		}
		u, _ = d.UserByID(ctx, u.ID)
	}
	return u
}

func TestWebhookValidationHandshake(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	fg := newSubGraphFake()
	mgr, err := NewSubscriptionManager(SubscriptionManagerConfig{
		DB:              d,
		Graph:           fg,
		NotificationURL: "https://mailchute-hooks.example.com/webhooks/graph",
	})
	if err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	waker := &recordingWaker{}
	h, err := NewWebhookHandler(WebhookConfig{
		TenantID:      "tenant-123",
		Subscriptions: mgr,
		Waker:         waker,
		Logger:        logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Valid POST validationToken echoed verbatim as text/plain with nosniff.
	secretToken := "ValidationToken_ABC-123:ok"
	req := httptest.NewRequest(http.MethodPost, "/webhooks/graph?validationToken="+url.QueryEscape(secretToken), nil)
	req.RemoteAddr = "198.51.100.10:1234"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if rec.Body.String() != secretToken {
		t.Fatalf("echoed %q, want %q", rec.Body.String(), secretToken)
	}
	if strings.Contains(logBuf.String(), secretToken) {
		t.Fatal("validationToken must never be logged")
	}

	// 2. Exact 256-byte token succeeds; 257-byte token (after URL-decode) is rejected (never truncated).
	tok256 := strings.Repeat("a", 256)
	req256 := httptest.NewRequest(http.MethodPost, "/webhooks/graph?validationToken="+tok256, nil)
	req256.RemoteAddr = "198.51.100.10:1234"
	rec256 := httptest.NewRecorder()
	mux.ServeHTTP(rec256, req256)
	if rec256.Code != http.StatusOK || rec256.Body.Len() != 256 {
		t.Fatalf("256-byte token failed: code=%d len=%d", rec256.Code, rec256.Body.Len())
	}

	tok257 := strings.Repeat("a", 255) + "%20" + "b" // 257 bytes after URL decode
	req257 := httptest.NewRequest(http.MethodPost, "/webhooks/graph?validationToken="+tok257, nil)
	req257.RemoteAddr = "198.51.100.10:1234"
	rec257 := httptest.NewRecorder()
	mux.ServeHTTP(rec257, req257)
	if rec257.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >256B validationToken, got %d", rec257.Code)
	}

	// 3. GET request with validationToken must be rejected (POST only).
	reqGET := httptest.NewRequest(http.MethodGet, "/webhooks/graph?validationToken=valid-token", nil)
	reqGET.RemoteAddr = "198.51.100.10:1234"
	recGET := httptest.NewRecorder()
	mux.ServeHTTP(recGET, reqGET)
	if recGET.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET, got %d", recGET.Code)
	}

	// 4. Lifecycle endpoint also handles POST validationToken handshake.
	reqLC := httptest.NewRequest(http.MethodPost, "/webhooks/graph/lifecycle?validationToken=lc-tok", nil)
	reqLC.RemoteAddr = "198.51.100.10:1234"
	recLC := httptest.NewRecorder()
	mux.ServeHTTP(recLC, reqLC)
	if recLC.Code != http.StatusOK || recLC.Body.String() != "lc-tok" {
		t.Fatalf("lifecycle validation failed: code=%d body=%q", recLC.Code, recLC.Body.String())
	}
}

func TestWebhookBodyCapItemCapAndZeroDBOn202Path(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	d := openTestDB(t)
	fg := newSubGraphFake()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	user := createUserForSubTest(t, d, "entra-oid-alice", true, true)

	mgr, err := NewSubscriptionManager(SubscriptionManagerConfig{
		DB:              d,
		Graph:           fg,
		NotificationURL: "https://mailchute-hooks.example.com/webhooks/graph",
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup: %v", err)
	}

	fg.mu.Lock()
	var subID, rawClientState string
	for id, cs := range fg.clientState {
		subID = id
		rawClientState = cs
	}
	fg.mu.Unlock()
	if subID == "" || rawClientState == "" {
		t.Fatal("expected subscription created for enabled user")
	}

	waker := &recordingWaker{}
	h, err := NewWebhookHandler(WebhookConfig{
		TenantID:         "tenant-123",
		Subscriptions:    mgr,
		Waker:            waker,
		GlobalRatePerSec: 1000,
		GlobalBurst:      1000,
		PerIPRatePerSec:  1000,
		PerIPBurst:       1000,
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. >128KB payload rejected with 413.
	oversized := `{"value":[{"subscriptionId":"` + subID + `","padding":"` + strings.Repeat("x", MaxWebhookBodyBytes+100) + `"}]}`
	reqBig := httptest.NewRequest(http.MethodPost, "/webhooks/graph", strings.NewReader(oversized))
	reqBig.RemoteAddr = "198.51.100.20:1000"
	recBig := httptest.NewRecorder()
	mux.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >128KB body, got %d", recBig.Code)
	}

	// 2. >64 notifications rejected with 400.
	items65 := make([]graphNotification, 65)
	for i := range items65 {
		items65[i] = graphNotification{SubscriptionID: "unknown"}
	}
	body65, _ := json.Marshal(graphNotificationPayload{Value: items65})
	req65 := httptest.NewRequest(http.MethodPost, "/webhooks/graph", bytes.NewReader(body65))
	req65.RemoteAddr = "198.51.100.20:1000"
	rec65 := httptest.NewRecorder()
	mux.ServeHTTP(rec65, req65)
	if rec65.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >64 items, got %d", rec65.Code)
	}

	// Close SQLite DB completely before testing the 202 path to prove ZERO DB reads or writes happen!
	if err := d.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	// 3. Bad clientState, wrong tenantId, and unknown subscriptionId are ignored without touching DB.
	badCases := []graphNotification{
		{SubscriptionID: subID, ClientState: "wrong-secret", TenantID: "tenant-123"},
		{SubscriptionID: subID, ClientState: rawClientState, TenantID: "other-tenant"},
		{SubscriptionID: "non-existent-sub", ClientState: rawClientState, TenantID: "tenant-123"},
	}
	badBody, _ := json.Marshal(graphNotificationPayload{Value: badCases})
	reqBad := httptest.NewRequest(http.MethodPost, "/webhooks/graph", bytes.NewReader(badBody))
	reqBad.RemoteAddr = "198.51.100.20:1000"
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on ignored notifications, got %d", recBad.Code)
	}
	if len(waker.users()) != 0 {
		t.Fatalf("expected zero WakeUser calls for invalid/unknown notifications, got %v", waker.users())
	}

	// 4. Valid notification with spoofed resource wakes ONLY DB-bound userID (with DB closed!).
	validPayload := graphNotificationPayload{
		Value: []graphNotification{
			{
				SubscriptionID: subID,
				ClientState:    rawClientState,
				TenantID:       "TENANT-123", // case-insensitive GUID match
				ChangeType:     "created",
				Resource:       "users/attacker-spoofed-oid/mailFolders('Inbox')/messages/msg-999",
			},
		},
	}
	validBody, _ := json.Marshal(validPayload)
	reqOK := httptest.NewRequest(http.MethodPost, "/webhooks/graph", bytes.NewReader(validBody))
	reqOK.RemoteAddr = "198.51.100.20:1000"
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on valid notification, got %d", recOK.Code)
	}
	if got := waker.users(); !slices.Equal(got, []string{user.ID}) {
		t.Fatalf("woken users = %v, want [%s]", got, user.ID)
	}
}

func TestSubscriptionReconcileOrphansRenewDeleteAndClientStateHashing(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	d := openTestDB(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// Create 3 users:
	// - uEnabled: sorting=1, in_rbac=1 (needs subscription)
	// - uDisabled: sorting=0, in_rbac=1 (existing subscription must be cleaned up)
	// - uKeep: sorting=1, in_rbac=1 with existing valid subscription expiring in 24h (must be renewed via PATCH)
	uEnabled := createUserForSubTest(t, d, "oid-enabled", true, true)
	uDisabled := createUserForSubTest(t, d, "oid-disabled", false, true)
	uKeep := createUserForSubTest(t, d, "oid-keep", true, true)

	// Seed Graph + DB state before startup reconciliation.
	keepSecret := "existing-keep-secret"
	keepHash := sha256.Sum256([]byte(keepSecret))
	if err := d.ForUser(uKeep.ID).SaveSubscription(ctx, db.Subscription{
		ID:              "sub-keep",
		FolderID:        "Inbox",
		ClientStateHash: keepHash[:],
		ExpiresAt:       now.Add(24 * time.Hour), // inside 48h threshold
		Status:          "active",
	}); err != nil {
		t.Fatal(err)
	}

	disHash := sha256.Sum256([]byte("dis-secret"))
	if err := d.ForUser(uDisabled.ID).SaveSubscription(ctx, db.Subscription{
		ID:              "sub-disabled",
		FolderID:        "Inbox",
		ClientStateHash: disHash[:],
		ExpiresAt:       now.Add(72 * time.Hour),
		Status:          "active",
	}); err != nil {
		t.Fatal(err)
	}

	// Also seed a stale DB row that no longer exists on Graph.
	if err := d.ForUser(uEnabled.ID).SaveSubscription(ctx, db.Subscription{
		ID:              "sub-ghost-db",
		FolderID:        "Inbox",
		ClientStateHash: disHash[:],
		ExpiresAt:       now.Add(72 * time.Hour),
		Status:          "active",
	}); err != nil {
		t.Fatal(err)
	}

	// Track raw HTTP calls via real graph.Client + httptest.Server to verify
	// Prefer: IdType="ImmutableId", single PATCH (never /reauthorize), etc.
	var (
		mu          sync.Mutex
		deletedIDs  []string
		patchedIDs  []string
		reauthCalls int
		preferOK    = true
		createdSeq  int
		graphSubs   = map[string]graph.Subscription{
			"sub-orphan-unknown": {
				ID:                 "sub-orphan-unknown",
				Resource:           "users/unknown/mailFolders('Inbox')/messages",
				NotificationURL:    "https://mailchute-hooks.example.com/webhooks/graph",
				ExpirationDateTime: now.Add(72 * time.Hour),
			},
			"sub-disabled": {
				ID:                 "sub-disabled",
				Resource:           "users/oid-disabled/mailFolders('Inbox')/messages",
				NotificationURL:    "https://mailchute-hooks.example.com/webhooks/graph",
				ExpirationDateTime: now.Add(72 * time.Hour),
			},
			"sub-keep": {
				ID:                 "sub-keep",
				Resource:           "users/oid-keep/mailFolders('Inbox')/messages",
				NotificationURL:    "https://mailchute-hooks.example.com/webhooks/graph",
				ExpirationDateTime: now.Add(24 * time.Hour),
			},
		}
		lastClientState string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if r.Header.Get("Prefer") != graph.ImmutableIDPreferHeader {
			preferOK = false
		}
		if strings.Contains(r.URL.Path, "reauthorize") {
			reauthCalls++
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/subscriptions":
			vals := make([]graph.Subscription, 0, len(graphSubs))
			for _, s := range graphSubs {
				vals = append(vals, s)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"value": vals})

		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/subscriptions":
			var req struct {
				Resource           string `json:"resource"`
				NotificationURL    string `json:"notificationUrl"`
				ExpirationDateTime string `json:"expirationDateTime"`
				ClientState        string `json:"clientState"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			createdSeq++
			id := fmt.Sprintf("sub-created-%d", createdSeq)
			exp, _ := time.Parse(time.RFC3339, req.ExpirationDateTime)
			sub := graph.Subscription{
				ID:                 id,
				Resource:           req.Resource,
				NotificationURL:    req.NotificationURL,
				ExpirationDateTime: exp,
			}
			graphSubs[id] = sub
			lastClientState = req.ClientState
			_ = json.NewEncoder(w).Encode(sub)

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1.0/subscriptions/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1.0/subscriptions/")
			var req struct {
				ExpirationDateTime string `json:"expirationDateTime"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			exp, _ := time.Parse(time.RFC3339, req.ExpirationDateTime)
			sub := graphSubs[id]
			sub.ExpirationDateTime = exp
			graphSubs[id] = sub
			patchedIDs = append(patchedIDs, id)
			_ = json.NewEncoder(w).Encode(sub)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1.0/subscriptions/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1.0/subscriptions/")
			delete(graphSubs, id)
			deletedIDs = append(deletedIDs, id)
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gc, err := graph.NewClient(graph.ClientConfig{
		TokenSource:       graph.TokenFunc(func(context.Context) (string, error) { return "tok", nil }),
		BaseURL:           srv.URL,
		AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := NewSubscriptionManager(SubscriptionManagerConfig{
		DB:              d,
		Graph:           gc,
		NotificationURL: "https://mailchute-hooks.example.com/webhooks/graph",
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup: %v", err)
	}

	mu.Lock()
	if !preferOK {
		t.Fatal("missing Prefer: IdType=\"ImmutableId\" header on Graph subscription calls")
	}
	if reauthCalls != 0 {
		t.Fatalf("expected 0 /reauthorize calls, got %d", reauthCalls)
	}
	slices.Sort(deletedIDs)
	if !slices.Equal(deletedIDs, []string{"sub-disabled", "sub-orphan-unknown"}) {
		t.Fatalf("deleted orphans = %v, want [sub-disabled sub-orphan-unknown]", deletedIDs)
	}
	if !slices.Equal(patchedIDs, []string{"sub-keep"}) {
		t.Fatalf("startup renewed = %v, want [sub-keep]", patchedIDs)
	}
	createdClientState := lastClientState
	mu.Unlock()

	// Verify DB stores SHA-256 hash of 32-byte CSPRNG clientState (never raw token).
	enabledSubs, err := d.ForUser(uEnabled.ID).Subscriptions(ctx)
	if err != nil || len(enabledSubs) != 1 {
		t.Fatalf("uEnabled subs = %+v, err=%v", enabledSubs, err)
	}
	expectedHash := sha256.Sum256([]byte(createdClientState))
	if subtle.ConstantTimeCompare(enabledSubs[0].ClientStateHash, expectedHash[:]) != 1 {
		t.Fatal("DB ClientStateHash does not match SHA-256 of generated clientState")
	}
	if bytes.Contains(enabledSubs[0].ClientStateHash, []byte(createdClientState)) {
		t.Fatal("DB must not store raw clientState")
	}
	// Verify 5-day expiry.
	if diff := enabledSubs[0].ExpiresAt.Sub(now); diff < 4*24*time.Hour || diff > 5*24*time.Hour+time.Minute {
		t.Fatalf("unexpected expiry delta: %v", diff)
	}

	// Verify O(1) in-memory map contains both uKeep and uEnabled, and NOT uDisabled.
	if uid, _, ok := mgr.Lookup("sub-keep"); !ok || uid != uKeep.ID {
		t.Fatalf("Lookup(sub-keep) = (%q, %v)", uid, ok)
	}
	if uid, _, ok := mgr.Lookup(enabledSubs[0].ID); !ok || uid != uEnabled.ID {
		t.Fatalf("Lookup(created) = (%q, %v)", uid, ok)
	}
	if _, _, ok := mgr.Lookup("sub-disabled"); ok {
		t.Fatal("sub-disabled must not be in memory map")
	}

	// RenewExpiring at now+4d (both subs are now ~1d from expiry, inside 48h threshold).
	now = now.Add(4 * 24 * time.Hour)
	if err := mgr.RenewExpiring(ctx); err != nil {
		t.Fatalf("RenewExpiring: %v", err)
	}
	mu.Lock()
	if len(patchedIDs) != 3 { // 1 from startup + 2 from RenewExpiring
		t.Fatalf("expected 3 total PATCH renews, got %v", patchedIDs)
	}
	if reauthCalls != 0 {
		t.Fatalf("expected 0 /reauthorize calls after RenewExpiring, got %d", reauthCalls)
	}
	mu.Unlock()

	// DeleteForUser removes subscription from memory, Graph, and DB.
	if err := mgr.DeleteForUser(ctx, uEnabled.ID); err != nil {
		t.Fatalf("DeleteForUser: %v", err)
	}
	if _, _, ok := mgr.Lookup(enabledSubs[0].ID); ok {
		t.Fatal("deleted subscription must be evicted from O(1) map immediately")
	}
	if rem, _ := d.ForUser(uEnabled.ID).Subscriptions(ctx); len(rem) != 0 {
		t.Fatalf("expected 0 DB subscriptions after DeleteForUser, got %d", len(rem))
	}
}

func TestWebhookLifecycleEventsAndRateLimiter(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	d := openTestDB(t)
	fg := newSubGraphFake()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	user := createUserForSubTest(t, d, "oid-lc", true, true)
	mgr, err := NewSubscriptionManager(SubscriptionManagerConfig{
		DB:              d,
		Graph:           fg,
		NotificationURL: "https://mailchute-hooks.example.com/webhooks/graph",
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatal(err)
	}

	fg.mu.Lock()
	subID := "sub-1"
	cs := fg.clientState[subID]
	fg.mu.Unlock()

	waker := &recordingWaker{}
	// Configure tight rate limits to test per-IP and global token-bucket throttling deterministically.
	h, err := NewWebhookHandler(WebhookConfig{
		TenantID:         "tenant-lc",
		Subscriptions:    mgr,
		Waker:            waker,
		Now:              func() time.Time { return now },
		PerIPRatePerSec:  1,
		PerIPBurst:       3,
		GlobalRatePerSec: 1,
		GlobalBurst:      4,
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	postLifecycle := func(remoteAddr, event, curSubID, curState string) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(graphNotificationPayload{
			Value: []graphNotification{
				{
					SubscriptionID: curSubID,
					ClientState:    curState,
					TenantID:       "tenant-lc",
					LifecycleEvent: event,
				},
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/webhooks/graph/lifecycle", bytes.NewReader(payload))
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. reauthorizationRequired -> async single PATCH renew.
	rec1 := postLifecycle("203.0.113.1:5000", "reauthorizationRequired", subID, cs)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec1.Code)
	}
	h.Wait()
	fg.mu.Lock()
	if len(fg.renewCalls) != 1 || fg.renewCalls[0].ID != subID {
		t.Fatalf("expected single PATCH renew for %s, got %+v", subID, fg.renewCalls)
	}
	fg.mu.Unlock()

	// 2. missed -> WakeUser.
	rec2 := postLifecycle("203.0.113.1:5000", "missed", subID, cs)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec2.Code)
	}
	if got := waker.users(); !slices.Equal(got, []string{user.ID}) {
		t.Fatalf("missed event woken users = %v, want [%s]", got, user.ID)
	}

	// 3. subscriptionRemoved -> async recreate + WakeUser.
	rec3 := postLifecycle("203.0.113.1:5000", "subscriptionRemoved", subID, cs)
	if rec3.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec3.Code)
	}
	h.Wait()

	// Old subID must be gone and new sub-2 created & cached.
	if _, _, ok := mgr.Lookup(subID); ok {
		t.Fatal("removed subscription should no longer be cached")
	}
	if uid, _, ok := mgr.Lookup("sub-2"); !ok || uid != user.ID {
		t.Fatalf("recreated subscription sub-2 not in cache: ok=%v uid=%q", ok, uid)
	}
	if got := waker.users(); len(got) != 2 {
		t.Fatalf("expected WakeUser called on subscriptionRemoved too, got %v", got)
	}

	// 4. Per-IP rate limiter: IP 203.0.113.1 exhausted burst=3, so 4th request gets 429.
	rec4 := postLifecycle("203.0.113.1:5000", "missed", "sub-2", "ignored")
	if rec4.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 from per-IP limiter, got %d", rec4.Code)
	}

	// 5. Global rate limiter: IP 203.0.113.2 has per-IP tokens, gets 1 global token left (burst=4 -> 3 used), then 429!
	rec5 := postLifecycle("203.0.113.2:5000", "missed", "sub-2", "ignored")
	if rec5.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for 4th global request, got %d", rec5.Code)
	}
	rec6 := postLifecycle("203.0.113.2:5000", "missed", "sub-2", "ignored")
	if rec6.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 from global limiter, got %d", rec6.Code)
	}
}

func TestRunnerWakeUserCoalescesWhenLeaseHeld(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	fg := newFakeGraph()
	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	user, _ := seedUserAndVersion(t, d, false, wf)

	msg := graph.MessageSummary{
		ID:                "msg-wake-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<msg-wake-1@vendor.example>",
		ConversationID:    "conv-wake-1",
		Subject:           "Receipt #1",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "billing@vendor.example"}},
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg
	fg.deltaMsgs = []graph.MessageSummary{msg}
	fg.bodies[msg.ID] = "Paid receipt for your order."

	exec, err := NewExecutor(ExecutorConfig{
		DB:      d,
		Graph:   fg,
		Decider: &fakeDecider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		AllowEmptyCanaries: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// Without lease, WakeUser is a safe no-op.
	runner.WakeUser(user.ID)

	// Acquire lease and verify WakeUser triggers sweepUser asynchronously.
	if ok, err := d.AcquireLease(ctx, runner.leaseKey, runner.ownerID, time.Minute); err != nil || !ok {
		t.Fatalf("AcquireLease: ok=%v err=%v", ok, err)
	}
	runner.setLeaseContext(true, ctx)
	defer runner.setLeaseContext(false, nil)

	runner.WakeUser(user.ID)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		decisions, err := d.ForUser(user.ID).ListDecisions(ctx, db.DecisionQuery{Limit: 10})
		if err == nil && len(decisions) == 1 {
			if _, fdErr := d.ForUser(user.ID).FolderDelta(ctx, "Inbox"); fdErr == nil {
				if decisions[0].ImmutableMsgID != "msg-wake-1" {
					t.Fatalf("unexpected decision: %+v", decisions[0])
				}
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for Runner.WakeUser to process message")
}

func TestWebhookLeaseGatingAndRenewProvisionsMissingUsers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	d := openTestDB(t)
	fg := newSubGraphFake()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	u1 := createUserForSubTest(t, d, "oid-lease-u1", true, true)
	mgr, err := NewSubscriptionManager(SubscriptionManagerConfig{
		DB:              d,
		Graph:           fg,
		NotificationURL: "https://mailchute-hooks.example.com/webhooks/graph",
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatal(err)
	}

	fg.mu.Lock()
	var subID, secret string
	for id, cs := range fg.clientState {
		subID = id
		secret = cs
	}
	fg.mu.Unlock()

	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Decider: &fakeDecider{}})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{DB: d, Graph: fg, Executor: exec, AllowEmptyCanaries: true})
	if err != nil {
		t.Fatal(err)
	}

	waker := &recordingWaker{}
	h, err := NewWebhookHandler(WebhookConfig{
		TenantID:         "tenant-123",
		Subscriptions:    mgr,
		Waker:            waker,
		LeaseGate:        runner,
		GlobalRatePerSec: 1000,
		GlobalBurst:      1000,
		PerIPRatePerSec:  1000,
		PerIPBurst:       1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Without lease, notification and lifecycle events MUST NOT wake or mutate subscriptions.
	notifBody, _ := json.Marshal(graphNotificationPayload{
		Value: []graphNotification{{SubscriptionID: subID, ClientState: secret, TenantID: "tenant-123", ChangeType: "created"}},
	})
	reqN := httptest.NewRequest(http.MethodPost, "/webhooks/graph", bytes.NewReader(notifBody))
	reqN.RemoteAddr = "198.51.100.50:1234"
	recN := httptest.NewRecorder()
	mux.ServeHTTP(recN, reqN)
	if recN.Code != http.StatusAccepted || len(waker.users()) != 0 {
		t.Fatalf("expected 202 and 0 wakeups without lease, got code=%d woken=%v", recN.Code, waker.users())
	}

	lcBody, _ := json.Marshal(graphNotificationPayload{
		Value: []graphNotification{{SubscriptionID: subID, ClientState: secret, TenantID: "tenant-123", LifecycleEvent: "reauthorizationRequired"}},
	})
	reqLC := httptest.NewRequest(http.MethodPost, "/webhooks/graph/lifecycle", bytes.NewReader(lcBody))
	reqLC.RemoteAddr = "198.51.100.50:1234"
	recLC := httptest.NewRecorder()
	mux.ServeHTTP(recLC, reqLC)
	h.Wait()
	fg.mu.Lock()
	renewsWithoutLease := len(fg.renewCalls)
	fg.mu.Unlock()
	if renewsWithoutLease != 0 {
		t.Fatalf("expected 0 renew calls without lease, got %d", renewsWithoutLease)
	}

	// 2. With active lease, lifecycle reauthorization executes.
	runner.setLeaseContext(true, ctx)
	reqLC2 := httptest.NewRequest(http.MethodPost, "/webhooks/graph/lifecycle", bytes.NewReader(lcBody))
	reqLC2.RemoteAddr = "198.51.100.50:1234"
	recLC2 := httptest.NewRecorder()
	mux.ServeHTTP(recLC2, reqLC2)
	h.Wait()
	runner.setLeaseContext(false, nil)
	fg.mu.Lock()
	renewsWithLease := len(fg.renewCalls)
	fg.mu.Unlock()
	if renewsWithLease != 1 {
		t.Fatalf("expected 1 renew call with active lease, got %d", renewsWithLease)
	}

	// 3. Periodic RenewExpiring provisions missing subscription for newly-enabled u2.
	u2 := createUserForSubTest(t, d, "oid-newly-enabled", true, true)
	if err := mgr.RenewExpiring(ctx); err != nil {
		t.Fatalf("RenewExpiring: %v", err)
	}
	u2Subs, err := d.ForUser(u2.ID).Subscriptions(ctx)
	if err != nil || len(u2Subs) != 1 {
		t.Fatalf("expected RenewExpiring to create missing subscription for %s, got %+v err=%v", u2.ID, u2Subs, err)
	}
	_ = u1
}

func TestWebhookLogsRejectedNotificationsSafely(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	d := openTestDB(t)
	fg := newSubGraphFake()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	user := createUserForSubTest(t, d, "oid-log-test", true, true)
	mgr, err := NewSubscriptionManager(SubscriptionManagerConfig{
		DB:              d,
		Graph:           fg,
		NotificationURL: "https://mailchute-hooks.example.com/webhooks/graph",
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatal(err)
	}

	fg.mu.Lock()
	var subID, validSecret string
	for id, cs := range fg.clientState {
		subID = id
		validSecret = cs
	}
	fg.mu.Unlock()

	logger, logBuf := newCaptureLogger()
	waker := &recordingWaker{}
	h, err := NewWebhookHandler(WebhookConfig{
		TenantID:         "tenant-expected",
		Subscriptions:    mgr,
		Waker:            waker,
		Logger:           logger,
		Now:              func() time.Time { return now },
		GlobalRatePerSec: 1,
		GlobalBurst:      1,
		PerIPRatePerSec:  1,
		PerIPBurst:       1,
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	const bogusSecret = "SUPER-SECRET-WRONG-CLIENT-STATE-9999"
	body, _ := json.Marshal(graphNotificationPayload{
		Value: []graphNotification{
			{SubscriptionID: "sub-unknown-999", ClientState: bogusSecret, TenantID: "tenant-expected", ChangeType: "created"},
			{SubscriptionID: subID, ClientState: validSecret, TenantID: "tenant-wrong", ChangeType: "created"},
			{SubscriptionID: subID, ClientState: "", TenantID: "tenant-expected", ChangeType: "created"},
			{SubscriptionID: subID, ClientState: bogusSecret, TenantID: "tenant-expected", ChangeType: "created"},
		},
	})

	// Request 1: processed (all 4 notifications rejected & logged).
	req1 := httptest.NewRequest(http.MethodPost, "/webhooks/graph", bytes.NewReader(body))
	req1.RemoteAddr = "203.0.113.42:12345"
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec1.Code)
	}
	if len(waker.users()) != 0 {
		t.Fatalf("expected 0 wakeups for rejected notifications, got %v", waker.users())
	}

	// Request 2 (same instant): rate-limited (429) & logged.
	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/graph", bytes.NewReader(body))
	req2.RemoteAddr = "203.0.113.42:12346"
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec2.Code)
	}

	rawLogs := logBuf.String()
	if strings.Contains(rawLogs, bogusSecret) || strings.Contains(rawLogs, validSecret) {
		t.Fatalf("webhook logs leaked raw clientState secret: %s", rawLogs)
	}

	recs := parseJSONLogRecords(t, rawLogs)
	seenReasons := map[string]map[string]any{}
	for _, rec := range recs {
		if reason, ok := rec["reason"].(string); ok {
			seenReasons[reason] = rec
		}
	}

	for _, wantReason := range []string{
		"unknown_subscription",
		"tenant_mismatch",
		"client_state_missing",
		"client_state_mismatch",
		"rate_limited",
	} {
		rec, ok := seenReasons[wantReason]
		if !ok {
			t.Fatalf("missing structured log for reason=%q; logs=%s", wantReason, rawLogs)
		}
		switch wantReason {
		case "unknown_subscription":
			if rec["level"] != "DEBUG" || rec["subscription_id"] != "sub-unknown-999" {
				t.Fatalf("unexpected unknown_subscription log: %+v", rec)
			}
		case "tenant_mismatch":
			if rec["level"] != "WARN" || rec["received_tenant_id"] != "tenant-wrong" || rec["user_id"] != user.ID {
				t.Fatalf("unexpected tenant_mismatch log: %+v", rec)
			}
		case "client_state_missing", "client_state_mismatch":
			if rec["level"] != "WARN" || rec["subscription_id"] != subID || rec["user_id"] != user.ID {
				t.Fatalf("unexpected %s log: %+v", wantReason, rec)
			}
		case "rate_limited":
			if rec["level"] != "WARN" || rec["client_ip"] != "203.0.113.42" || rec["endpoint"] != "/webhooks/graph" {
				t.Fatalf("unexpected rate_limited log: %+v", rec)
			}
		}
	}
}

func TestReconcileStartupOnlyDeletesOwnDeploymentOrphans(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	d := openTestDB(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	fg := newSubGraphFake()
	fg.subs["sub-own-orphan"] = graph.Subscription{
		ID:                 "sub-own-orphan",
		Resource:           "users/orphan/mailFolders('Inbox')/messages",
		NotificationURL:    "https://prod-hooks.example.com/webhooks/graph",
		ExpirationDateTime: now.Add(72 * time.Hour),
	}
	fg.subs["sub-other-env"] = graph.Subscription{
		ID:                 "sub-other-env",
		Resource:           "users/staging-u1/mailFolders('Inbox')/messages",
		NotificationURL:    "https://staging-hooks.example.com/webhooks/graph",
		ExpirationDateTime: now.Add(72 * time.Hour),
	}
	fg.subs["sub-empty-url"] = graph.Subscription{
		ID:                 "sub-empty-url",
		Resource:           "users/unknown-env/mailFolders('Inbox')/messages",
		NotificationURL:    "",
		ExpirationDateTime: now.Add(72 * time.Hour),
	}

	mgr, err := NewSubscriptionManager(SubscriptionManagerConfig{
		DB:              d,
		Graph:           fg,
		NotificationURL: "https://prod-hooks.example.com/webhooks/graph",
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup: %v", err)
	}

	fg.mu.Lock()
	deleted := append([]string(nil), fg.deleteCalls...)
	_, otherSurvives := fg.subs["sub-other-env"]
	_, emptySurvives := fg.subs["sub-empty-url"]
	fg.mu.Unlock()

	if !slices.Equal(deleted, []string{"sub-own-orphan"}) {
		t.Fatalf("expected only own-deployment orphan deleted, got %v", deleted)
	}
	if !otherSurvives || !emptySurvives {
		t.Fatalf("expected foreign-deployment subscriptions preserved on Graph, got other=%v empty=%v", otherSurvives, emptySurvives)
	}
}
