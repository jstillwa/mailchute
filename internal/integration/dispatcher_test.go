package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
)

var dispSeq atomic.Int64

func openDispDB(t *testing.T) (*db.DB, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "dispatcher.db")
	d, err := db.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, dbPath
}

func newTestKeystore(t *testing.T) *Keystore {
	t.Helper()
	ks, err := NewKeystore(testKey32(0x7a))
	if err != nil {
		t.Fatalf("NewKeystore: %v", err)
	}
	return ks
}

func createActiveSortingUser(t *testing.T, d *db.DB, tag string) db.User {
	t.Helper()
	n := dispSeq.Add(1)
	u, err := d.CreateUser(context.Background(), db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       fmt.Sprintf("sub-%s-%d", tag, n),
		ADImmutableID: fmt.Sprintf("ad-%s-%d", tag, n),
		Email:         fmt.Sprintf("%s-%d@example.com", tag, n),
		DisplayName:   "User " + tag,
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", tag, err)
	}
	if err := d.ForUser(u.ID).SetSortingEnabled(context.Background(), true); err != nil {
		t.Fatalf("SetSortingEnabled: %v", err)
	}
	if err := d.ForUser(u.ID).SetDryRunOnly(context.Background(), false); err != nil {
		t.Fatalf("SetDryRunOnly: %v", err)
	}
	return u
}

func publishMinimalVersion(t *testing.T, r *db.UserRepo) db.WorkflowVersion {
	t.Helper()
	irJSON := []byte(`{"ir_version":1,"root_id":"root","nodes":{"root":{"id":"root"}}}`)
	rev, err := r.SaveDraft(context.Background(), 0, irJSON, "init")
	if err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	v, err := r.PublishDraft(context.Background(), rev)
	if err != nil {
		t.Fatalf("PublishDraft: %v", err)
	}
	return v
}

func seedConnection(
	t *testing.T,
	r *db.UserRepo,
	ks *Keystore,
	provider Provider,
	in ConnectionInput,
	overrideCfg []byte,
) (db.IntegrationConnection, ValidatedConnection) {
	t.Helper()
	vc, err := provider.ValidateConnection(in)
	if err != nil {
		t.Fatalf("ValidateConnection(%s): %v", provider.ID(), err)
	}
	connID := fmt.Sprintf("conn_%s_%d", provider.ID(), dispSeq.Add(1))
	ct, err := ks.Encrypt(vc.SecretsJSON, ConnAAD(r.UserID(), connID, provider.ID(), vc.Origin))
	if err != nil {
		t.Fatalf("Encrypt connection secrets: %v", err)
	}
	cfg := vc.ConfigJSON
	if len(overrideCfg) > 0 {
		cfg = overrideCfg
	}
	conn, err := r.CreateConnection(context.Background(), db.CreateConnectionInput{
		ID:                connID,
		Provider:          provider.ID(),
		Name:              in.Name,
		ConfigJSON:        cfg,
		SecretsCiphertext: ct,
	})
	if err != nil {
		t.Fatalf("CreateConnection(%s): %v", provider.ID(), err)
	}
	return conn, vc
}

func seedJiraClassicConnection(
	t *testing.T,
	r *db.UserRepo,
	ks *Keystore,
	jp Provider,
	name, siteHost, email, apiToken string,
) (db.IntegrationConnection, ValidatedConnection) {
	t.Helper()
	in := ConnectionInput{
		Name:     name,
		SiteHost: siteHost,
		Email:    email,
		APIToken: config.Secret(apiToken),
	}
	vc, err := jp.ValidateConnection(in)
	if err != nil {
		t.Fatalf("Jira ValidateConnection: %v", err)
	}
	bootClient := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Path == "/_edge/tenant_info":
				return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"564480b4-007f-40f3-b439-190b8929e081"}`), nil), nil
			case req.URL.Host == siteHost && strings.HasSuffix(req.URL.Path, "/project/search"):
				return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"key":"OPS"}]}`), nil), nil
			default:
				return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
			}
		}),
	})
	tr, err := jp.TestConnection(context.Background(), bootClient, vc.ConfigJSON, vc.SecretsJSON)
	if err != nil || !tr.OK {
		t.Fatalf("Jira bootstrap TestConnection: tr=%+v err=%v", tr, err)
	}
	return seedConnection(t, r, ks, jp, in, tr.UpdatedConfigJSON)
}

func enqueueDelivery(
	t *testing.T,
	r *db.UserRepo,
	ks *Keystore,
	wfVerID int64,
	msgID, delID, nodeID, connID string,
	payload DeliveryPayload,
) int64 {
	t.Helper()
	if payload.Email.DeliveryID == "" {
		payload.Email.DeliveryID = delID
	}
	if payload.Node.NodeID == "" {
		payload.Node.NodeID = nodeID
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal DeliveryPayload: %v", err)
	}
	ct, err := ks.Encrypt(raw, DeliveryAAD(r.UserID(), delID))
	if err != nil {
		t.Fatalf("Encrypt delivery payload: %v", err)
	}
	ctx := context.Background()
	if _, err := r.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:    msgID,
		WorkflowVersionID: wfVerID,
		Status:            db.IntentPatching,
	}); err != nil {
		t.Fatalf("CreateIntent(%s): %v", msgID, err)
	}
	if err := r.CompleteIntentWithDecision(ctx, db.CompleteIntentInput{
		ImmutableMsgID:    msgID,
		WorkflowVersionID: wfVerID,
		Decision: db.Decision{
			ImmutableMsgID:    msgID,
			WorkflowVersionID: wfVerID,
			Sender:            payload.Email.From,
			Subject:           payload.Email.Subject,
			DestinationFolder: "Archive",
		},
		Deliveries: []db.NewIntegrationDelivery{
			{
				ID:                delID,
				NodeID:            nodeID,
				ConnectionID:      connID,
				PayloadCiphertext: ct,
			},
		},
	}); err != nil {
		t.Fatalf("CompleteIntentWithDecision(%s): %v", msgID, err)
	}
	decs, err := r.ListDecisions(ctx, db.DecisionQuery{Limit: 1000})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	for _, dc := range decs {
		if dc.ImmutableMsgID == msgID {
			return dc.ID
		}
	}
	t.Fatalf("decision for %s not found", msgID)
	return 0
}

func loadDelivery(t *testing.T, r *db.UserRepo, decID int64, delID string) db.IntegrationDelivery {
	t.Helper()
	byDec, err := r.ListDeliveriesForDecisions(context.Background(), []int64{decID})
	if err != nil {
		t.Fatalf("ListDeliveriesForDecisions: %v", err)
	}
	for _, dl := range byDec[decID] {
		if dl.ID == delID {
			return dl
		}
	}
	t.Fatalf("delivery %s for decision %d not found", delID, decID)
	return db.IntegrationDelivery{}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func startDispatcher(t *testing.T, disp *Dispatcher) (stop func()) {
	t.Helper()
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		disp.Run(runCtx)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Errorf("Dispatcher.Run did not exit within 5s after context cancellation")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func sqlBackdateCreatedAt(t *testing.T, dbPath, delID string, createdAt time.Time) {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`UPDATE integration_deliveries SET created_at = ? WHERE id = ?`, createdAt.UnixMilli(), delID); err != nil {
		t.Fatalf("backdate created_at(%s): %v", delID, err)
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestNewDispatcherValidation(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	cl := NewSafeHTTPClient(SafeClientConfig{})
	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})

	cases := []struct {
		name string
		cfg  DispatcherConfig
	}{
		{"missing_db", DispatcherConfig{Keystore: ks, Client: cl, Registry: reg}},
		{"missing_keystore", DispatcherConfig{DB: d, Client: cl, Registry: reg}},
		{"missing_client", DispatcherConfig{DB: d, Keystore: ks, Registry: reg}},
		{"missing_registry", DispatcherConfig{DB: d, Keystore: ks, Client: cl}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewDispatcher(tc.cfg); err == nil {
				t.Fatalf("NewDispatcher(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestDispatcherStartupResetsOrphanedSendingDeliveries(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "orphan")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")
	conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{
		Name: "Hook",
		URL:  config.Secret("https://hooks.example.com/orphan"),
	}, nil)

	decID := enqueueDelivery(t, r, ks, v.ID, "msg_orphan", "del_orphan", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})

	// Simulate a prior process crash that left del_orphan stuck in status='sending'.
	claimed, err := d.ClaimDueDeliveries(context.Background(), 1)
	if err != nil || len(claimed) != 1 || claimed[0].Delivery.ID != "del_orphan" {
		t.Fatalf("pre-claim orphan failed: claimed=%+v err=%v", claimed, err)
	}
	if dl := loadDelivery(t, r, decID, "del_orphan"); dl.Status != db.DeliverySending {
		t.Fatalf("pre-start status = %s, want sending", dl.Status)
	}

	var calls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return makeHTTPResp(http.StatusOK, []byte(`{"ok":true}`), nil), nil
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      2,
		PollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	waitUntil(t, 5*time.Second, "orphaned delivery recovered and delivered", func() bool {
		return loadDelivery(t, r, decID, "del_orphan").Status == db.DeliveryDelivered
	})
	if calls.Load() != 1 {
		t.Fatalf("HTTP calls = %d, want 1", calls.Load())
	}
	dl := loadDelivery(t, r, decID, "del_orphan")
	if len(dl.PayloadCiphertext) != 0 {
		t.Fatalf("delivered payload not wiped: len=%d", len(dl.PayloadCiphertext))
	}
}

func TestDispatcherEndToEndDeliveryWipesPayloadAndStoresExternalURL(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "e2e")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	jp, _ := reg.Get("jira")
	conn, _ := seedJiraClassicConnection(t, r, ks, jp, "Jira Ops", "acme.atlassian.net", "bot@acme.example", "tok-e2e")

	decID := enqueueDelivery(t, r, ks, v.ID, "msg_e2e", "del_e2e", "n_jira", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_jira",
			Params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
		},
	})

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/createmeta") {
				return makeHTTPResp(http.StatusOK, []byte(`{"projects":[{"key":"OPS","issuetypes":[{"id":"10001","name":"Task","fields":{"summary":{},"labels":{}}}]}],"issueTypes":[{"id":"10001","name":"Task"}],"values":[{"fieldId":"summary","key":"summary"},{"fieldId":"labels","key":"labels"}],"fields":[{"fieldId":"summary","key":"summary"},{"fieldId":"labels","key":"labels"}]}`), nil), nil
			}
			if strings.HasSuffix(req.URL.Path, "/issue") {
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"10007","key":"OPS-7"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNotFound, nil, nil), nil
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      2,
		PollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()
	disp.Notify()

	waitUntil(t, 5*time.Second, "e2e Jira delivery", func() bool {
		return loadDelivery(t, r, decID, "del_e2e").Status == db.DeliveryDelivered
	})

	dl := loadDelivery(t, r, decID, "del_e2e")
	if len(dl.PayloadCiphertext) != 0 {
		t.Fatalf("payload_ciphertext must be wiped on delivery, len=%d", len(dl.PayloadCiphertext))
	}
	if dl.ExternalURL != "https://acme.atlassian.net/browse/OPS-7" {
		t.Fatalf("ExternalURL = %q, want https://acme.atlassian.net/browse/OPS-7", dl.ExternalURL)
	}
	if dl.Attempts != 1 || dl.LastError != "" {
		t.Fatalf("Attempts=%d LastError=%q, want 1 / empty", dl.Attempts, dl.LastError)
	}
}

func TestDispatcherHourlyUserQuotaDefersWithoutBurningAttempts(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	uA := createActiveSortingUser(t, d, "quotaA")
	uB := createActiveSortingUser(t, d, "quotaB")
	rA, rB := d.ForUser(uA.ID), d.ForUser(uB.ID)
	vA, vB := publishMinimalVersion(t, rA), publishMinimalVersion(t, rB)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")
	connA, _ := seedConnection(t, rA, ks, wh, ConnectionInput{Name: "A", URL: config.Secret("https://a.example.com/hook")}, nil)
	connB, _ := seedConnection(t, rB, ks, wh, ConnectionInput{Name: "B", URL: config.Secret("https://b.example.com/hook")}, nil)

	decIDsA := make([]int64, 4)
	delIDsA := make([]string, 4)
	for i := 0; i < 4; i++ {
		delIDsA[i] = fmt.Sprintf("del_qa_%d", i)
		decIDsA[i] = enqueueDelivery(t, rA, ks, vA.ID, fmt.Sprintf("msg_qa_%d", i), delIDsA[i], "n1", connA.ID, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1"},
		})
	}
	decB := enqueueDelivery(t, rB, ks, vB.ID, "msg_qb_0", "del_qb_0", "n1", connB.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})

	var callsA, callsB atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "a.example.com" {
				callsA.Add(1)
			} else {
				callsB.Add(1)
			}
			return makeHTTPResp(http.StatusOK, nil, nil), nil
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:              d,
		Keystore:        ks,
		Client:          client,
		Registry:        reg,
		Workers:         4,
		PollInterval:    15 * time.Millisecond,
		HourlyUserQuota: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()
	disp.Notify()

	waitUntil(t, 5*time.Second, "user A hits quota=2 and defers remainder while user B delivers", func() bool {
		if loadDelivery(t, rB, decB, "del_qb_0").Status != db.DeliveryDelivered {
			return false
		}
		deliveredA := 0
		deferredA := 0
		for i := 0; i < 4; i++ {
			dl := loadDelivery(t, rA, decIDsA[i], delIDsA[i])
			switch dl.Status {
			case db.DeliveryDelivered:
				deliveredA++
			case db.DeliveryPending:
				if dl.NextAttemptAt.After(time.Now().Add(time.Second)) {
					deferredA++
				}
			}
		}
		return deliveredA == 2 && deferredA == 2
	})

	if callsA.Load() != 2 {
		t.Fatalf("user A HTTP calls = %d, want 2 (quota=2)", callsA.Load())
	}
	if callsB.Load() != 1 {
		t.Fatalf("user B HTTP calls = %d, want 1 (independent quota)", callsB.Load())
	}
	for i := 0; i < 4; i++ {
		dl := loadDelivery(t, rA, decIDsA[i], delIDsA[i])
		if dl.Status == db.DeliveryPending {
			if dl.Attempts != 0 {
				t.Fatalf("quota-deferred delivery %s burned attempts=%d, want 0", dl.ID, dl.Attempts)
			}
			if !dl.NextAttemptAt.After(time.Now().Add(time.Second)) {
				t.Fatalf("quota-deferred delivery %s next_attempt_at=%v not in future", dl.ID, dl.NextAttemptAt)
			}
		}
	}
}

func TestDispatcherRetryAfterClampingAndJiraMinBackoff(t *testing.T) {
	t.Run("webhook_retry_after_clamped_to_10s_15m", func(t *testing.T) {
		cases := []struct {
			name       string
			retryAfter string
			minDelay   time.Duration
			maxDelay   time.Duration
		}{
			{"clamp_floor_10s", "1", 9 * time.Second, 20 * time.Second},
			{"honors_mid_range_120s", "120", 115 * time.Second, 130 * time.Second},
			{"clamp_ceiling_15m", "7200", 14*time.Minute + 50*time.Second, 15*time.Minute + 15*time.Second},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d, _ := openDispDB(t)
				ks := newTestKeystore(t)
				u := createActiveSortingUser(t, d, tc.name)
				r := d.ForUser(u.ID)
				v := publishMinimalVersion(t, r)
				reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
				wh, _ := reg.Get("webhook")
				conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "H", URL: config.Secret("https://hooks.example.com/ra")}, nil)

				t0 := time.Now()
				decID := enqueueDelivery(t, r, ks, v.ID, "msg_ra", "del_ra", "n1", conn.ID, DeliveryPayload{
					Email: sampleEmailContext(),
					Node:  NodeConfig{NodeID: "n1"},
				})

				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						hdr := make(http.Header)
						hdr.Set("Retry-After", tc.retryAfter)
						return makeHTTPResp(http.StatusTooManyRequests, nil, hdr), nil
					}),
				})
				disp, err := NewDispatcher(DispatcherConfig{
					DB:           d,
					Keystore:     ks,
					Client:       client,
					Registry:     reg,
					Workers:      1,
					PollInterval: 15 * time.Millisecond,
				})
				if err != nil {
					t.Fatal(err)
				}
				stop := startDispatcher(t, disp)
				defer stop()

				waitUntil(t, 5*time.Second, "retry scheduled", func() bool {
					dl := loadDelivery(t, r, decID, "del_ra")
					return dl.Status == db.DeliveryPending && dl.Attempts == 1
				})
				dl := loadDelivery(t, r, decID, "del_ra")
				delay := dl.NextAttemptAt.Sub(t0)
				if delay < tc.minDelay || delay > tc.maxDelay {
					t.Fatalf("Retry-After=%s scheduled delay=%v, want within [%v, %v]", tc.retryAfter, delay, tc.minDelay, tc.maxDelay)
				}
			})
		}
	})

	t.Run("jira_retry_enforces_minimum_30s_backoff", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			status     int
			retryAfter string
		}{
			{"500_without_retry_after", http.StatusInternalServerError, ""},
			{"429_with_small_retry_after_10s", http.StatusTooManyRequests, "10"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d, _ := openDispDB(t)
				ks := newTestKeystore(t)
				u := createActiveSortingUser(t, d, tc.name)
				r := d.ForUser(u.ID)
				v := publishMinimalVersion(t, r)
				reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
				jp, _ := reg.Get("jira")
				conn, _ := seedJiraClassicConnection(t, r, ks, jp, "Jira", "acme.atlassian.net", "bot@acme.example", "tok")

				t0 := time.Now()
				decID := enqueueDelivery(t, r, ks, v.ID, "msg_j", "del_j", "n1", conn.ID, DeliveryPayload{
					Email: sampleEmailContext(),
					Node:  NodeConfig{NodeID: "n1", Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}},
				})

				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						if strings.Contains(req.URL.Path, "/createmeta") {
							return makeHTTPResp(http.StatusOK, []byte(`{"projects":[{"key":"OPS","issuetypes":[{"id":"10001","name":"Task","fields":{"summary":{},"labels":{}}}]}],"issueTypes":[{"id":"10001","name":"Task"}],"values":[{"fieldId":"summary","key":"summary"},{"fieldId":"labels","key":"labels"}],"fields":[{"fieldId":"summary","key":"summary"},{"fieldId":"labels","key":"labels"}]}`), nil), nil
						}
						hdr := make(http.Header)
						if tc.retryAfter != "" {
							hdr.Set("Retry-After", tc.retryAfter)
						}
						return makeHTTPResp(tc.status, nil, hdr), nil
					}),
				})
				disp, err := NewDispatcher(DispatcherConfig{
					DB:           d,
					Keystore:     ks,
					Client:       client,
					Registry:     reg,
					Workers:      1,
					PollInterval: 15 * time.Millisecond,
				})
				if err != nil {
					t.Fatal(err)
				}
				stop := startDispatcher(t, disp)
				defer stop()

				waitUntil(t, 5*time.Second, "jira retry scheduled", func() bool {
					dl := loadDelivery(t, r, decID, "del_j")
					return dl.Status == db.DeliveryPending && dl.Attempts == 1
				})
				dl := loadDelivery(t, r, decID, "del_j")
				if delay := dl.NextAttemptAt.Sub(t0); delay < 29*time.Second {
					t.Fatalf("Jira retry backoff = %v, want >= 30s", delay)
				}
			})
		}
	})
}

func TestDispatcherMaxAttemptsTransitionsToFailedAndWipesPayload(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "maxatt")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")
	conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "H", URL: config.Secret("https://hooks.example.com/fail")}, nil)

	decID := enqueueDelivery(t, r, ks, v.ID, "msg_max", "del_max", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusInternalServerError, []byte("boom"), nil), nil
		}),
	})
	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      1,
		PollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	// Attempts 1..4 stay pending with payload preserved; expedite next_attempt_at via MarkDeliveryDeferred.
	for attempt := 1; attempt <= 4; attempt++ {
		waitUntil(t, 5*time.Second, fmt.Sprintf("attempt %d pending", attempt), func() bool {
			dl := loadDelivery(t, r, decID, "del_max")
			return dl.Status == db.DeliveryPending && dl.Attempts == attempt
		})
		dl := loadDelivery(t, r, decID, "del_max")
		if len(dl.PayloadCiphertext) == 0 {
			t.Fatalf("attempt %d wiped payload_ciphertext prematurely", attempt)
		}
		if err := d.MarkDeliveryDeferred(context.Background(), "del_max", time.Now().Add(-time.Second)); err != nil {
			t.Fatalf("expedite attempt %d: %v", attempt+1, err)
		}
		disp.Notify()
	}

	// Attempt 5 must transition to failed and wipe payload_ciphertext.
	waitUntil(t, 5*time.Second, "attempt 5 failed", func() bool {
		return loadDelivery(t, r, decID, "del_max").Status == db.DeliveryFailed
	})
	dl := loadDelivery(t, r, decID, "del_max")
	if dl.Attempts != 5 {
		t.Fatalf("terminal Attempts = %d, want 5", dl.Attempts)
	}
	if len(dl.PayloadCiphertext) != 0 {
		t.Fatalf("terminal failed delivery retained payload_ciphertext (len=%d)", len(dl.PayloadCiphertext))
	}
	if dl.LastError == "" {
		t.Fatal("terminal failed delivery should record scrubbed LastError")
	}
}

func TestDispatcherCircuitBreaker(t *testing.T) {
	t.Run("5_consecutive_auth_or_gone_auto_pauses_connection", func(t *testing.T) {
		d, _ := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "cb_auth")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)
		reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
		wh, _ := reg.Get("webhook")
		conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "AuthCB", URL: config.Secret("https://hooks.example.com/authcb")}, nil)

		for i := 0; i < 6; i++ {
			enqueueDelivery(t, r, ks, v.ID, fmt.Sprintf("msg_a_%d", i), fmt.Sprintf("del_a_%d", i), "n1", conn.ID, DeliveryPayload{
				Email: sampleEmailContext(),
				Node:  NodeConfig{NodeID: "n1"},
			})
		}

		statuses := []int{401, 403, 404, 410, 401, 200}
		var calls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				idx := int(calls.Add(1)) - 1
				code := http.StatusOK
				if idx < len(statuses) {
					code = statuses[idx]
				}
				return makeHTTPResp(code, nil, nil), nil
			}),
		})

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       client,
			Registry:     reg,
			Workers:      2,
			PollInterval: 15 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()

		waitUntil(t, 5*time.Second, "connection auto-paused at 5 auth errors", func() bool {
			c, err := r.GetConnection(context.Background(), conn.ID)
			return err == nil && c.Status == db.ConnPaused
		})
		time.Sleep(60 * time.Millisecond)

		c, err := r.GetConnection(context.Background(), conn.ID)
		if err != nil {
			t.Fatal(err)
		}
		if c.ConsecutiveErrors != 5 {
			t.Fatalf("ConsecutiveErrors = %d, want 5", c.ConsecutiveErrors)
		}
		if calls.Load() != 5 {
			t.Fatalf("HTTP calls = %d, want 5 (6th delivery must not fire after auto-pause)", calls.Load())
		}
	})

	t.Run("10_consecutive_500_or_timeout_auto_pauses_connection", func(t *testing.T) {
		d, _ := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "cb_5xx")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)
		reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
		wh, _ := reg.Get("webhook")
		conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "TransientCB", URL: config.Secret("https://hooks.example.com/5xx")}, nil)

		for i := 0; i < 11; i++ {
			enqueueDelivery(t, r, ks, v.ID, fmt.Sprintf("msg_t_%d", i), fmt.Sprintf("del_t_%d", i), "n1", conn.ID, DeliveryPayload{
				Email: sampleEmailContext(),
				Node:  NodeConfig{NodeID: "n1"},
			})
		}

		var calls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				n := calls.Add(1)
				if n%2 == 0 {
					return nil, context.DeadlineExceeded
				}
				return makeHTTPResp(http.StatusInternalServerError, nil, nil), nil
			}),
		})

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       client,
			Registry:     reg,
			Workers:      2,
			PollInterval: 15 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()

		waitUntil(t, 5*time.Second, "connection auto-paused at 10 transient errors", func() bool {
			c, err := r.GetConnection(context.Background(), conn.ID)
			return err == nil && c.Status == db.ConnPaused
		})
		time.Sleep(60 * time.Millisecond)

		c, err := r.GetConnection(context.Background(), conn.ID)
		if err != nil {
			t.Fatal(err)
		}
		if c.ConsecutiveErrors != 10 {
			t.Fatalf("ConsecutiveErrors = %d, want 10", c.ConsecutiveErrors)
		}
		if calls.Load() != 10 {
			t.Fatalf("HTTP calls = %d, want 10 (11th delivery must not fire after auto-pause)", calls.Load())
		}
	})

	t.Run("per_node_400_marks_failed_and_never_increments_consecutive_errors_or_pauses", func(t *testing.T) {
		d, _ := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "cb_400")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)
		reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
		wh, _ := reg.Get("webhook")
		conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "BadReq", URL: config.Secret("https://hooks.example.com/400")}, nil)

		decIDs := make([]int64, 6)
		delIDs := make([]string, 6)
		for i := 0; i < 6; i++ {
			delIDs[i] = fmt.Sprintf("del_400_%d", i)
			decIDs[i] = enqueueDelivery(t, r, ks, v.ID, fmt.Sprintf("msg_400_%d", i), delIDs[i], "n1", conn.ID, DeliveryPayload{
				Email: sampleEmailContext(),
				Node:  NodeConfig{NodeID: "n1"},
			})
		}

		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusBadRequest, []byte("invalid node payload"), nil), nil
			}),
		})
		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       client,
			Registry:     reg,
			Workers:      2,
			PollInterval: 15 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()

		waitUntil(t, 5*time.Second, "all 6 per-node 400 deliveries marked failed", func() bool {
			for i := 0; i < 6; i++ {
				if loadDelivery(t, r, decIDs[i], delIDs[i]).Status != db.DeliveryFailed {
					return false
				}
			}
			return true
		})

		for i := 0; i < 6; i++ {
			dl := loadDelivery(t, r, decIDs[i], delIDs[i])
			if dl.Attempts != 1 || len(dl.PayloadCiphertext) != 0 {
				t.Fatalf("delivery %s: attempts=%d payload_len=%d, want 1 and 0", dl.ID, dl.Attempts, len(dl.PayloadCiphertext))
			}
		}
		c, err := r.GetConnection(context.Background(), conn.ID)
		if err != nil {
			t.Fatal(err)
		}
		if c.Status != db.ConnActive || c.ConsecutiveErrors != 0 {
			t.Fatalf("connection after 400s: status=%s consecutive_errors=%d, want active / 0", c.Status, c.ConsecutiveErrors)
		}
	})
}

func TestDispatcherFairnessConcurrencyCaps(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u1 := createActiveSortingUser(t, d, "fair1")
	u2 := createActiveSortingUser(t, d, "fair2")
	r1, r2 := d.ForUser(u1.ID), d.ForUser(u2.ID)
	v1, v2 := publishMinimalVersion(t, r1), publishMinimalVersion(t, r2)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")

	// User 1: 3 connections, 2 deliveries each (6 deliveries).
	// User 2: 2 connections, 1 delivery each (2 deliveries).
	type tracked struct {
		r     *db.UserRepo
		decID int64
		delID string
	}
	var all []tracked

	for cIdx := 1; cIdx <= 3; cIdx++ {
		conn, _ := seedConnection(t, r1, ks, wh, ConnectionInput{
			Name: fmt.Sprintf("u1-c%d", cIdx),
			URL:  config.Secret(fmt.Sprintf("https://u1-c%d.example.com/hook", cIdx)),
		}, nil)
		for dIdx := 1; dIdx <= 2; dIdx++ {
			delID := fmt.Sprintf("del_u1_c%d_%d", cIdx, dIdx)
			decID := enqueueDelivery(t, r1, ks, v1.ID, fmt.Sprintf("msg_u1_c%d_%d", cIdx, dIdx), delID, "n1", conn.ID, DeliveryPayload{
				Email: sampleEmailContext(),
				Node:  NodeConfig{NodeID: "n1"},
			})
			all = append(all, tracked{r: r1, decID: decID, delID: delID})
		}
	}
	for cIdx := 1; cIdx <= 2; cIdx++ {
		conn, _ := seedConnection(t, r2, ks, wh, ConnectionInput{
			Name: fmt.Sprintf("u2-c%d", cIdx),
			URL:  config.Secret(fmt.Sprintf("https://u2-c%d.example.com/hook", cIdx)),
		}, nil)
		delID := fmt.Sprintf("del_u2_c%d", cIdx)
		decID := enqueueDelivery(t, r2, ks, v2.ID, fmt.Sprintf("msg_u2_c%d", cIdx), delID, "n1", conn.ID, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1"},
		})
		all = append(all, tracked{r: r2, decID: decID, delID: delID})
	}

	var (
		mu             sync.Mutex
		connActive     = map[string]int{}
		maxConnActive  = map[string]int{}
		userActive     = map[string]int{}
		maxUserActive  = map[string]int{}
		totalActive    int
		maxTotalActive int
	)

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			host := req.URL.Hostname()
			userKey := host[:2] // "u1" or "u2"

			mu.Lock()
			connActive[host]++
			if connActive[host] > maxConnActive[host] {
				maxConnActive[host] = connActive[host]
			}
			userActive[userKey]++
			if userActive[userKey] > maxUserActive[userKey] {
				maxUserActive[userKey] = userActive[userKey]
			}
			totalActive++
			if totalActive > maxTotalActive {
				maxTotalActive = totalActive
			}
			mu.Unlock()

			time.Sleep(60 * time.Millisecond)

			mu.Lock()
			connActive[host]--
			userActive[userKey]--
			totalActive--
			mu.Unlock()
			return makeHTTPResp(http.StatusOK, nil, nil), nil
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      6,
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()
	disp.Notify()

	waitUntil(t, 15*time.Second, "all 8 fairness deliveries complete", func() bool {
		for _, item := range all {
			if loadDelivery(t, item.r, item.decID, item.delID).Status != db.DeliveryDelivered {
				return false
			}
		}
		return true
	})

	mu.Lock()
	defer mu.Unlock()
	for host, mx := range maxConnActive {
		if mx > 1 {
			t.Errorf("connection %s exceeded cap 1 in-flight: max=%d", host, mx)
		}
	}
	for userKey, mx := range maxUserActive {
		if mx > 2 {
			t.Errorf("user %s exceeded cap 2 in-flight: max=%d", userKey, mx)
		}
	}
	if maxTotalActive < 3 {
		t.Errorf("expected concurrent worker execution across users (>=3 in-flight), got maxTotal=%d", maxTotalActive)
	}
}

func TestDispatcherGracefulDrainOnContextCancel(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "drain")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")
	conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "Drain", URL: config.Secret("https://hooks.example.com/drain")}, nil)

	// Two due deliveries on the same connection: only del_1 can be in-flight while del_2 waits.
	dec1 := enqueueDelivery(t, r, ks, v.ID, "msg_d1", "del_d1", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	dec2 := enqueueDelivery(t, r, ks, v.ID, "msg_d2", "del_d2", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})

	startedCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var calls atomic.Int32

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			select {
			case startedCh <- struct{}{}:
			default:
			}
			// Simulate in-flight HTTP response finishing shortly after ctx cancel.
			<-releaseCh
			return makeHTTPResp(http.StatusOK, nil, nil), nil
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      2,
		PollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		disp.Run(runCtx)
	}()

	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		cancel()
		close(releaseCh)
		t.Fatal("timed out waiting for first delivery to start")
	}

	// Simulate lease loss / shutdown while del_d1 is in-flight.
	cancel()

	// Run must wait for the in-flight worker rather than returning early.
	select {
	case <-runDone:
		close(releaseCh)
		t.Fatal("Dispatcher.Run returned before in-flight delivery finished draining")
	case <-time.After(40 * time.Millisecond):
	}

	// Release the in-flight HTTP response; worker must commit via detached commit context.
	close(releaseCh)

	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Dispatcher.Run did not exit cleanly after in-flight delivery completed")
	}

	dl1 := loadDelivery(t, r, dec1, "del_d1")
	dl2 := loadDelivery(t, r, dec2, "del_d2")
	if dl1.Status != db.DeliveryDelivered || len(dl1.PayloadCiphertext) != 0 {
		t.Fatalf("in-flight del_d1 must commit delivered with wiped payload via detached ctx: status=%s payload_len=%d", dl1.Status, len(dl1.PayloadCiphertext))
	}
	if dl2.Status != db.DeliveryPending || dl2.Attempts != 0 {
		t.Fatalf("queued del_d2 must not be claimed after ctx cancel: status=%s attempts=%d", dl2.Status, dl2.Attempts)
	}
	if calls.Load() != 1 {
		t.Fatalf("HTTP calls = %d, want 1", calls.Load())
	}
}

func TestDispatcherPeriodicScrubExpiredDeliveryPayloads(t *testing.T) {
	d, dbPath := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "scrub")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")
	conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "Scrub", URL: config.Secret("https://hooks.example.com/scrub")}, nil)
	// Pause the connection so workers can never claim deliveries while we test
	// startup + periodic payload scrubbing (no race between enqueue and defer).
	if err := r.SetConnectionStatus(context.Background(), conn.ID, db.ConnPaused, false); err != nil {
		t.Fatal(err)
	}

	// Seed a startup sentinel row so we can deterministically observe that
	// Dispatcher.runScrubber has completed its startup scrub before we insert
	// the rows that must be handled by the periodic ticker.
	decStartup := enqueueDelivery(t, r, ks, v.ID, "msg_startup_exp", "del_startup_exp", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	sqlBackdateCreatedAt(t, dbPath, "del_startup_exp", time.Now().Add(-25*time.Hour))

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, nil, nil), nil
		}),
	})
	disp, err := NewDispatcher(DispatcherConfig{
		DB:            d,
		Keystore:      ks,
		Client:        client,
		Registry:      reg,
		Workers:       1,
		PollInterval:  time.Hour,
		ScrubInterval: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	// Wait until the startup scrub has definitively completed.
	waitUntil(t, 5*time.Second, "startup scrub completed on sentinel delivery", func() bool {
		dl := loadDelivery(t, r, decStartup, "del_startup_exp")
		return len(dl.PayloadCiphertext) == 0 && dl.Status == db.DeliveryFailed
	})

	// Insert and backdate expired + fresh deliveries AFTER startup scrub completed,
	// proving that the periodic ticker actually performs scrubbing.
	decExpired := enqueueDelivery(t, r, ks, v.ID, "msg_exp", "del_exp", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	decFresh := enqueueDelivery(t, r, ks, v.ID, "msg_fresh", "del_fresh", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	sqlBackdateCreatedAt(t, dbPath, "del_exp", time.Now().Add(-25*time.Hour))

	waitUntil(t, 5*time.Second, "periodic ticker scrubbed expired delivery payload", func() bool {
		dl := loadDelivery(t, r, decExpired, "del_exp")
		return len(dl.PayloadCiphertext) == 0 && dl.Status == db.DeliveryFailed
	})

	exp := loadDelivery(t, r, decExpired, "del_exp")
	if exp.Status != db.DeliveryFailed || exp.LastError != "delivery payload expired" {
		t.Fatalf("expired delivery = status:%s last_error:%q, want failed / 'delivery payload expired'", exp.Status, exp.LastError)
	}
	fresh := loadDelivery(t, r, decFresh, "del_fresh")
	if fresh.Status != db.DeliveryPending || len(fresh.PayloadCiphertext) == 0 {
		t.Fatalf("fresh (<24h) delivery must remain pending with intact payload: status=%s payload_len=%d", fresh.Status, len(fresh.PayloadCiphertext))
	}
}

func TestDispatcherCanarySecretLeakInLogsAndDB(t *testing.T) {
	const (
		canaryWebhookBearer = "CANARY_DISP_WH_BEARER_001"
		canaryWebhookQuery  = "CANARY_DISP_WH_QUERY_002"
		canaryHMACQuery     = "CANARY_DISP_HMAC_QUERY_003"
		canarySlackTeam     = "T0CANARYDISP04"
		canarySlackFlow     = "998877665544"
		canarySlackToken    = "CanaryDispSlackTok005"
		canaryTeamsSig      = "CANARY_DISP_TEAMS_SIG_006"
		canaryJiraEmail     = "canary-disp-jira@acme.example"
		canaryJiraToken     = "canary-jira-marker-001"
		canaryEmailBody     = "CANARY_DISP_EMAIL_BODY_008"
		canaryEmailSubject  = "CANARY_DISP_EMAIL_SUBJ_009"
	)
	canaryJiraBasic := base64.StdEncoding.EncodeToString([]byte(canaryJiraEmail + ":" + canaryJiraToken))

	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "canary")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	whProv, _ := reg.Get("webhook")
	slackProv, _ := reg.Get("slack")
	teamsProv, _ := reg.Get("teams")
	jiraProv, _ := reg.Get("jira")

	cWHBearer, _ := seedConnection(t, r, ks, whProv, ConnectionInput{
		Name:        "WH Bearer",
		URL:         config.Secret("https://bearer.example.com/in?key=" + canaryWebhookQuery),
		AuthMode:    "bearer",
		BearerToken: config.Secret(canaryWebhookBearer),
	}, nil)
	cWHHMAC, vcHMAC := seedConnection(t, r, ks, whProv, ConnectionInput{
		Name:     "WH HMAC",
		URL:      config.Secret("https://hmac.example.com/in?key=" + canaryHMACQuery),
		AuthMode: "hmac",
	}, nil)
	cSlack, _ := seedConnection(t, r, ks, slackProv, ConnectionInput{
		Name: "Slack",
		URL:  config.Secret("https://hooks.slack.com/triggers/" + canarySlackTeam + "/" + canarySlackFlow + "/" + canarySlackToken),
	}, nil)
	cTeams, _ := seedConnection(t, r, ks, teamsProv, ConnectionInput{
		Name: "Teams",
		URL:  config.Secret("https://prod-01.westus.environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?api-version=1&sig=" + canaryTeamsSig),
	}, nil)
	cJira, _ := seedJiraClassicConnection(t, r, ks, jiraProv, "Jira", "acme.atlassian.net", canaryJiraEmail, canaryJiraToken)

	em := sampleEmailContext()
	em.Subject = canaryEmailSubject
	em.Body = canaryEmailBody

	type seeded struct {
		decID  int64
		delID  string
		connID string
	}
	items := []seeded{
		{enqueueDelivery(t, r, ks, v.ID, "m_c1", "del_c1", "n1", cWHBearer.ID, DeliveryPayload{Email: em, Node: NodeConfig{NodeID: "n1"}}), "del_c1", cWHBearer.ID},
		{enqueueDelivery(t, r, ks, v.ID, "m_c2", "del_c2", "n1", cWHHMAC.ID, DeliveryPayload{Email: em, Node: NodeConfig{NodeID: "n1"}}), "del_c2", cWHHMAC.ID},
		{enqueueDelivery(t, r, ks, v.ID, "m_c3", "del_c3", "n1", cSlack.ID, DeliveryPayload{Email: em, Node: NodeConfig{NodeID: "n1"}}), "del_c3", cSlack.ID},
		{enqueueDelivery(t, r, ks, v.ID, "m_c4", "del_c4", "n1", cTeams.ID, DeliveryPayload{Email: em, Node: NodeConfig{NodeID: "n1"}}), "del_c4", cTeams.ID},
		{enqueueDelivery(t, r, ks, v.ID, "m_c5", "del_c5", "n1", cJira.ID, DeliveryPayload{
			Email: em,
			Node:  NodeConfig{NodeID: "n1", Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}},
		}), "del_c5", cJira.ID},
	}

	// Hostile transport returns errors echoing URLs, query secrets, Authorization headers, and response bodies.
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Hostname() {
			case "bearer.example.com":
				return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: errors.New("dial failed " + req.Header.Get("Authorization"))}
			case "hmac.example.com":
				return makeHTTPResp(http.StatusInternalServerError, []byte("echo "+canaryHMACQuery+" "+vcHMAC.OneTimeSecret), nil), nil
			case "hooks.slack.com":
				return makeHTTPResp(http.StatusNotFound, []byte("bad trigger "+req.URL.String()), nil), nil
			case "prod-01.westus.environment.api.powerplatform.com":
				return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: context.DeadlineExceeded}
			case "acme.atlassian.net":
				return makeHTTPResp(http.StatusUnauthorized, []byte("denied "+req.Header.Get("Authorization")+" "+canaryJiraEmail+" "+canaryJiraToken), nil), nil
			default:
				return makeHTTPResp(http.StatusInternalServerError, nil, nil), nil
			}
		}),
	})

	var (
		logMu  sync.Mutex
		logBuf bytes.Buffer
	)
	lockedBuf := &syncBuffer{mu: &logMu, buf: &logBuf}
	logger := slog.New(slog.NewJSONHandler(lockedBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      4,
		PollInterval: 15 * time.Millisecond,
		Logger:       logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	disp.Notify()

	waitUntil(t, 5*time.Second, "all 5 canary deliveries attempted", func() bool {
		for _, it := range items {
			dl := loadDelivery(t, r, it.decID, it.delID)
			if dl.Attempts < 1 {
				return false
			}
		}
		return true
	})
	stop()

	allCanaries := []string{
		canaryWebhookBearer,
		canaryWebhookQuery,
		canaryHMACQuery,
		vcHMAC.OneTimeSecret,
		canarySlackTeam,
		canarySlackFlow,
		canarySlackToken,
		canaryTeamsSig,
		canaryJiraEmail,
		canaryJiraToken,
		canaryJiraBasic,
		canaryEmailBody,
		canaryEmailSubject,
	}
	secretCanaries := []string{
		canaryWebhookBearer,
		canaryWebhookQuery,
		canaryHMACQuery,
		vcHMAC.OneTimeSecret,
		canarySlackTeam,
		canarySlackFlow,
		canarySlackToken,
		canaryTeamsSig,
		canaryJiraToken,
		canaryJiraBasic,
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	assertNoCanary(t, "dispatcher slog output", logs, allCanaries...)

	for _, it := range items {
		dl := loadDelivery(t, r, it.decID, it.delID)
		assertNoCanary(t, "delivery.LastError("+it.delID+")", dl.LastError, allCanaries...)
		conn, err := r.GetConnection(context.Background(), it.connID)
		if err != nil {
			t.Fatal(err)
		}
		assertNoCanary(t, "connection.LastError("+it.connID+")", conn.LastError, allCanaries...)
		assertNoCanary(t, "connection.ConfigJSON("+it.connID+")", string(conn.ConfigJSON), secretCanaries...)
	}
}

type syncBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func TestDispatcherQuotaDeferralWakesWorkersForOtherEligibleWork(t *testing.T) {
	d, dbPath := openDispDB(t)
	ks := newTestKeystore(t)
	uA := createActiveSortingUser(t, d, "qwakeA")
	uB := createActiveSortingUser(t, d, "qwakeB")
	rA, rB := d.ForUser(uA.ID), d.ForUser(uB.ID)
	vA, vB := publishMinimalVersion(t, rA), publishMinimalVersion(t, rB)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")
	connA, _ := seedConnection(t, rA, ks, wh, ConnectionInput{Name: "A", URL: config.Secret("https://a.example.com/hook")}, nil)
	connB, _ := seedConnection(t, rB, ks, wh, ConnectionInput{Name: "B", URL: config.Secret("https://b.example.com/hook")}, nil)

	decA1 := enqueueDelivery(t, rA, ks, vA.ID, "msg_qw_a1", "del_qw_a1", "n1", connA.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	decA2 := enqueueDelivery(t, rA, ks, vA.ID, "msg_qw_a2", "del_qw_a2", "n1", connA.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	decB1 := enqueueDelivery(t, rB, ks, vB.ID, "msg_qw_b1", "del_qw_b1", "n1", connB.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	// Ensure user A's two deliveries sort strictly before user B's delivery so
	// the single worker hits user A's quota deferral before user B is claimed.
	now := time.Now()
	sqlBackdateCreatedAt(t, dbPath, "del_qw_a1", now.Add(-3*time.Minute))
	sqlBackdateCreatedAt(t, dbPath, "del_qw_a2", now.Add(-2*time.Minute))
	sqlBackdateCreatedAt(t, dbPath, "del_qw_b1", now.Add(-1*time.Minute))
	if err := d.MarkDeliveryDeferred(context.Background(), "del_qw_a1", now.Add(-3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDeferred(context.Background(), "del_qw_a2", now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDeferred(context.Background(), "del_qw_b1", now.Add(-1*time.Minute)); err != nil {
		t.Fatal(err)
	}

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, nil, nil), nil
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:              d,
		Keystore:        ks,
		Client:          client,
		Registry:        reg,
		Workers:         1,
		PollInterval:    30 * time.Second,
		HourlyUserQuota: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	// Must wake and deliver user B well before the 30s PollInterval expires.
	waitUntil(t, 2*time.Second, "user B delivered immediately after user A quota deferral", func() bool {
		return loadDelivery(t, rB, decB1, "del_qw_b1").Status == db.DeliveryDelivered
	})

	if dlA1 := loadDelivery(t, rA, decA1, "del_qw_a1"); dlA1.Status != db.DeliveryDelivered {
		t.Fatalf("del_qw_a1 status = %s, want delivered", dlA1.Status)
	}
	dlA2 := loadDelivery(t, rA, decA2, "del_qw_a2")
	if dlA2.Status != db.DeliveryPending || dlA2.Attempts != 0 || !dlA2.NextAttemptAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("del_qw_a2 = (status=%s attempts=%d next=%v), want deferred pending with 0 attempts", dlA2.Status, dlA2.Attempts, dlA2.NextAttemptAt)
	}
}

func TestDispatcherLogsPermanentPreSendFailuresAndRealDBErrors(t *testing.T) {
	t.Run("logs_credential_decrypt_payload_decrypt_and_unregistered_provider", func(t *testing.T) {
		const secretCanary = "CANARY_PRESEND_SECRET_TOKEN_771"
		d, _ := openDispDB(t)
		ksSeed := newTestKeystore(t)
		ksWrong, err := NewKeystore(testKey32(0x11))
		if err != nil {
			t.Fatal(err)
		}
		u := createActiveSortingUser(t, d, "presend")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)

		fullReg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
		wh, _ := fullReg.Get("webhook")
		slack, _ := fullReg.Get("slack")

		// Connection 1: credentials encrypted with ksWrong so ksSeed fails decryption.
		connBadCred, _ := seedConnection(t, r, ksWrong, wh, ConnectionInput{
			Name:        "BadCred",
			URL:         config.Secret("https://hooks.example.com/badcred"),
			AuthMode:    "bearer",
			BearerToken: config.Secret(secretCanary),
		}, nil)
		decBadCred := enqueueDelivery(t, r, ksSeed, v.ID, "msg_ps_cred", "del_ps_cred", "n1", connBadCred.ID, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1"},
		})

		// Connection 2: credentials valid under ksSeed, payload encrypted with ksWrong.
		connBadPayload, _ := seedConnection(t, r, ksSeed, wh, ConnectionInput{
			Name: "BadPayload",
			URL:  config.Secret("https://hooks.example.com/badpayload"),
		}, nil)
		decBadPayload := enqueueDelivery(t, r, ksWrong, v.ID, "msg_ps_payload", "del_ps_payload", "n1", connBadPayload.ID, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1"},
		})

		// Connection 3: slack provider not registered in dispatcher registry.
		connNoProv, _ := seedConnection(t, r, ksSeed, slack, ConnectionInput{
			Name: "NoProv",
			URL:  config.Secret("https://hooks.slack.com/triggers/T1/123/abc"),
		}, nil)
		decNoProv := enqueueDelivery(t, r, ksSeed, v.ID, "msg_ps_noprov", "del_ps_noprov", "n1", connNoProv.ID, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1"},
		})

		var (
			logMu  sync.Mutex
			logBuf bytes.Buffer
		)
		logger := slog.New(slog.NewJSONHandler(&syncBuffer{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ksSeed,
			Client:       NewSafeHTTPClient(SafeClientConfig{}),
			Registry:     NewRegistry(wh), // slack intentionally omitted
			Workers:      2,
			PollInterval: 15 * time.Millisecond,
			Logger:       logger,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		disp.Notify()

		waitUntil(t, 5*time.Second, "all 3 pre-send failures marked failed", func() bool {
			return loadDelivery(t, r, decBadCred, "del_ps_cred").Status == db.DeliveryFailed &&
				loadDelivery(t, r, decBadPayload, "del_ps_payload").Status == db.DeliveryFailed &&
				loadDelivery(t, r, decNoProv, "del_ps_noprov").Status == db.DeliveryFailed
		})
		stop()

		logMu.Lock()
		logs := logBuf.String()
		logMu.Unlock()

		assertNoCanary(t, "pre-send logs", logs, secretCanary)
		for _, want := range []string{
			"integration delivery failed before send",
			"del_ps_cred",
			"failed to decrypt connection credentials",
			ErrDecryptFailed.Error(),
			"del_ps_payload",
			"failed to decrypt delivery payload",
			"del_ps_noprov",
			"provider not registered",
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("expected pre-send log output to contain %q, got:\n%s", want, logs)
			}
		}
	})

	t.Run("logs_real_db_error_instead_of_literal_placeholder", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "closed.db")
		d, err := db.Open(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		// Close DB so every DB call returns a real underlying error.
		if err := d.Close(); err != nil {
			t.Fatalf("db.Close: %v", err)
		}

		var (
			logMu  sync.Mutex
			logBuf bytes.Buffer
		)
		logger := slog.New(slog.NewJSONHandler(&syncBuffer{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

		disp, err := NewDispatcher(DispatcherConfig{
			DB:            d,
			Keystore:      newTestKeystore(t),
			Client:        NewSafeHTTPClient(SafeClientConfig{}),
			Registry:      NewDefaultRegistry(DefaultRegistryConfig{}),
			Workers:       1,
			PollInterval:  15 * time.Millisecond,
			ScrubInterval: 15 * time.Millisecond,
			Logger:        logger,
		})
		if err != nil {
			t.Fatal(err)
		}

		runCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		disp.Run(runCtx)

		logMu.Lock()
		logs := logBuf.String()
		logMu.Unlock()

		if strings.Contains(logs, `"error":"db error"`) {
			t.Fatalf("logs still contain literal placeholder \"db error\":\n%s", logs)
		}
		if !strings.Contains(logs, "database is closed") {
			t.Fatalf("expected real DB error details in logs, got:\n%s", logs)
		}
	})
}

func TestDispatcherStatusWriteRetryDoesNotDoubleIncrementCircuitBreaker(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "nodouble")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
	wh, _ := reg.Get("webhook")
	conn, _ := seedConnection(t, r, ks, wh, ConnectionInput{Name: "CB", URL: config.Secret("https://hooks.example.com/cb")}, nil)

	decID := enqueueDelivery(t, r, ks, v.ID, "msg_nd", "del_nd", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})
	claimed, err := d.ClaimDueDeliveries(context.Background(), 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimDueDeliveries: claimed=%d err=%v", len(claimed), err)
	}

	var (
		logMu  sync.Mutex
		logBuf bytes.Buffer
	)
	logger := slog.New(slog.NewJSONHandler(&syncBuffer{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	disp, err := NewDispatcher(DispatcherConfig{
		DB:       d,
		Keystore: ks,
		Client:   NewSafeHTTPClient(SafeClientConfig{}),
		Registry: reg,
		Logger:   logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	var recordCalls, markCalls atomic.Int32
	disp.commitFailureOutcome(
		claimed[0].Delivery,
		claimed[0].Connection,
		func(cctx context.Context) error {
			recordCalls.Add(1)
			_, err := d.RecordConnectionError(cctx, conn.ID, "webhook returned HTTP 500", transientPauseThreshold)
			return err
		},
		func(cctx context.Context) error {
			if markCalls.Add(1) == 1 {
				return errors.New("database is locked (SQLITE_BUSY)")
			}
			return d.MarkDeliveryRetry(cctx, claimed[0].Delivery.ID, time.Now().Add(time.Minute), "webhook returned HTTP 500")
		},
	)

	if markCalls.Load() != 2 {
		t.Fatalf("markDelivery calls = %d, want 2 (1 SQLITE_BUSY retry + 1 success)", markCalls.Load())
	}
	if recordCalls.Load() != 1 {
		t.Fatalf("recordConnErr calls = %d, want 1 (must not double-increment on status write retry)", recordCalls.Load())
	}

	gotConn, err := r.GetConnection(context.Background(), conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotConn.ConsecutiveErrors != 1 {
		t.Fatalf("ConsecutiveErrors = %d, want 1", gotConn.ConsecutiveErrors)
	}
	gotDel := loadDelivery(t, r, decID, "del_nd")
	if gotDel.Status != db.DeliveryPending || gotDel.Attempts != 1 {
		t.Fatalf("delivery after retry = (status=%s attempts=%d), want pending / 1", gotDel.Status, gotDel.Attempts)
	}

	// Also verify commitFailureOutcome logs real error details when delivery status commit fails permanently.
	disp.commitFailureOutcome(
		claimed[0].Delivery,
		claimed[0].Connection,
		nil,
		func(context.Context) error {
			return errors.New("disk I/O error: real sqlite failure")
		},
	)
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "disk I/O error: real sqlite failure") {
		t.Fatalf("expected commit failure log to include real error details, got:\n%s", logs)
	}
}

func TestDispatcherForwardsLoggerToJiraProvider(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "jiralog")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	// Registry created without Logger: Dispatcher's injected Logger should still capture Jira warnings.
	reg := NewDefaultRegistry(DefaultRegistryConfig{})
	jp, _ := reg.Get("jira")
	conn, _ := seedJiraClassicConnection(t, r, ks, jp, "Jira JSM", "jsm-log.atlassian.net", "bot@acme.example", "tok-123")

	decID := enqueueDelivery(t, r, ks, v.ID, "msg_jlog", "del_jlog", "n_jsm", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_jsm",
			Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	})

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.Method {
			case http.MethodPost:
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-777"}`), nil), nil
			case http.MethodPut:
				return makeHTTPResp(http.StatusForbidden, []byte(`{"errorMessages":["forbidden"]}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	var (
		logMu  sync.Mutex
		logBuf bytes.Buffer
	)
	logger := slog.New(slog.NewJSONHandler(&syncBuffer{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      1,
		PollInterval: 15 * time.Millisecond,
		Logger:       logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	waitUntil(t, 5*time.Second, "JSM delivery completed", func() bool {
		return loadDelivery(t, r, decID, "del_jlog").Status == db.DeliveryDelivered
	})

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "jsm dedup label put failed") || !strings.Contains(logs, "jsm dedup label put disabled cached") {
		t.Fatalf("expected Jira warnings in Dispatcher's injected logger, got:\n%s", logs)
	}
}

// ---------------------------------------------------------------------------
// Provider-Scoped Body Policy, Thread Commenting, FIFO, Overflow, and Caps
// ---------------------------------------------------------------------------

type multiDeliverySpec struct {
	delID   string
	nodeID  string
	connID  string
	convID  string
	payload DeliveryPayload
}

func enqueueMultiDeliveries(
	t *testing.T,
	r *db.UserRepo,
	ks *Keystore,
	wfVerID int64,
	msgID, convID string,
	specs []multiDeliverySpec,
) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := r.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:    msgID,
		WorkflowVersionID: wfVerID,
		Status:            db.IntentPatching,
	}); err != nil {
		t.Fatalf("CreateIntent(%s): %v", msgID, err)
	}

	dels := make([]db.NewIntegrationDelivery, 0, len(specs))
	var sender, subject string
	for _, sp := range specs {
		pl := sp.payload
		if pl.Email.DeliveryID == "" {
			pl.Email.DeliveryID = sp.delID
		}
		if pl.Node.NodeID == "" {
			pl.Node.NodeID = sp.nodeID
		}
		if sender == "" {
			sender = pl.Email.From
			subject = pl.Email.Subject
		}
		raw, err := json.Marshal(pl)
		if err != nil {
			t.Fatalf("marshal DeliveryPayload(%s): %v", sp.delID, err)
		}
		ct, err := ks.Encrypt(raw, DeliveryAAD(r.UserID(), sp.delID))
		if err != nil {
			t.Fatalf("Encrypt(%s): %v", sp.delID, err)
		}
		dels = append(dels, db.NewIntegrationDelivery{
			ID:                sp.delID,
			NodeID:            sp.nodeID,
			ConnectionID:      sp.connID,
			ConversationID:    sp.convID,
			PayloadCiphertext: ct,
		})
	}

	if err := r.CompleteIntentWithDecision(ctx, db.CompleteIntentInput{
		ImmutableMsgID:    msgID,
		WorkflowVersionID: wfVerID,
		Decision: db.Decision{
			ImmutableMsgID:    msgID,
			ConversationID:    convID,
			WorkflowVersionID: wfVerID,
			Sender:            sender,
			Subject:           subject,
			DestinationFolder: "Inbox",
		},
		Deliveries: dels,
	}); err != nil {
		t.Fatalf("CompleteIntentWithDecision(%s): %v", msgID, err)
	}

	decs, err := r.ListDecisions(ctx, db.DecisionQuery{Limit: 1000})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	for _, dc := range decs {
		if dc.ImmutableMsgID == msgID {
			return dc.ID
		}
	}
	t.Fatalf("decision for %s not found", msgID)
	return 0
}

func sqlCountThreadLinks(t *testing.T, dbPath, userID, convID string) int {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=query_only(ON)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM integration_thread_links WHERE user_id = ? AND conversation_id = ?`, userID, convID).Scan(&n); err != nil {
		t.Fatalf("query integration_thread_links: %v", err)
	}
	return n
}

func TestDispatcherAllowsBodyNilFailsClosedAndProviderScoped(t *testing.T) {
	t.Run("nil_AllowsBody_fails_closed_and_strips_Body_and_UniqueBody", func(t *testing.T) {
		d, _ := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "ab_nil")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)

		reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
		jp, _ := reg.Get("jira")
		sp, _ := reg.Get("slack")
		cJira, _ := seedJiraClassicConnection(t, r, ks, jp, "Jira", "abnil.atlassian.net", "bot@acme.example", "tok")
		cSlack, _ := seedConnection(t, r, ks, sp, ConnectionInput{
			Name: "Slack",
			URL:  config.Secret("https://hooks.slack.com/triggers/T1/123/abnil"),
		}, nil)

		em := sampleEmailContext()
		em.Body = "CANARY_STRIP_FULL_BODY_NIL"
		em.UniqueBody = "CANARY_STRIP_UNIQUE_BODY_NIL"

		decJira := enqueueDelivery(t, r, ks, v.ID, "msg_abn_j", "del_abn_j", "n_jira", cJira.ID, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_jira",
				MessageTemplate: "{{body}}",
				IncludeBody:     true,
				Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
			AllowBody: true,
		})
		decSlack := enqueueDelivery(t, r, ks, v.ID, "msg_abn_s", "del_abn_s", "n_slack", cSlack.ID, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_slack",
				MessageTemplate: "Slack: {{body}}",
				IncludeBody:     true,
			},
			AllowBody: true,
		})

		var mu sync.Mutex
		var jiraReq, slackReq string
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(req.Body)
				mu.Lock()
				switch req.URL.Hostname() {
				case "abnil.atlassian.net":
					if strings.Contains(req.URL.Path, "/createmeta/") {
						mu.Unlock()
						if strings.HasSuffix(req.URL.Path, "/issuetypes") {
							return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
						}
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
					}
					jiraReq = string(b)
					mu.Unlock()
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"1","key":"OPS-1"}`), nil), nil
				case "hooks.slack.com":
					slackReq = string(b)
					mu.Unlock()
					return makeHTTPResp(http.StatusOK, []byte(`{"ok":true}`), nil), nil
				default:
					mu.Unlock()
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       client,
			Registry:     reg,
			Workers:      2,
			PollInterval: 15 * time.Millisecond,
			AllowsBody:   nil, // explicit nil -> fail closed
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()

		waitUntil(t, 5*time.Second, "both nil-AllowsBody deliveries complete", func() bool {
			return loadDelivery(t, r, decJira, "del_abn_j").Status == db.DeliveryDelivered &&
				loadDelivery(t, r, decSlack, "del_abn_s").Status == db.DeliveryDelivered
		})

		mu.Lock()
		defer mu.Unlock()
		assertNoCanary(t, "jira req with nil AllowsBody", jiraReq, "CANARY_STRIP_FULL_BODY_NIL", "CANARY_STRIP_UNIQUE_BODY_NIL")
		assertNoCanary(t, "slack req with nil AllowsBody", slackReq, "CANARY_STRIP_FULL_BODY_NIL", "CANARY_STRIP_UNIQUE_BODY_NIL")
	})

	t.Run("provider_scoped_AllowsBody_allows_jira_and_strips_slack", func(t *testing.T) {
		d, _ := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "ab_scoped")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)

		reg := NewDefaultRegistry(DefaultRegistryConfig{WebhookAllowedHosts: []string{"*"}})
		jp, _ := reg.Get("jira")
		sp, _ := reg.Get("slack")
		cJira, _ := seedJiraClassicConnection(t, r, ks, jp, "Jira", "abscoped.atlassian.net", "bot@acme.example", "tok")
		cSlack, _ := seedConnection(t, r, ks, sp, ConnectionInput{
			Name: "Slack",
			URL:  config.Secret("https://hooks.slack.com/triggers/T1/123/abscoped"),
		}, nil)

		emJira := sampleEmailContext()
		emJira.Body = "CANARY_JIRA_BODY_ALLOWED"
		emSlack := sampleEmailContext()
		emSlack.Body = "CANARY_SLACK_BODY_STRIPPED"

		decJira := enqueueDelivery(t, r, ks, v.ID, "msg_abs_j", "del_abs_j", "n_jira", cJira.ID, DeliveryPayload{
			Email: emJira,
			Node: NodeConfig{
				NodeID:          "n_jira",
				MessageTemplate: "{{body_preview}}",
				IncludeBody:     true,
				Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
			AllowBody: true,
		})
		decSlack := enqueueDelivery(t, r, ks, v.ID, "msg_abs_s", "del_abs_s", "n_slack", cSlack.ID, DeliveryPayload{
			Email: emSlack,
			Node: NodeConfig{
				NodeID:          "n_slack",
				MessageTemplate: "Slack: {{body}}",
				IncludeBody:     true,
			},
			AllowBody: true,
		})

		var mu sync.Mutex
		var jiraReq, slackReq string
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(req.Body)
				mu.Lock()
				switch req.URL.Hostname() {
				case "abscoped.atlassian.net":
					if strings.Contains(req.URL.Path, "/createmeta/") {
						mu.Unlock()
						if strings.HasSuffix(req.URL.Path, "/issuetypes") {
							return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
						}
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
					}
					jiraReq = string(b)
					mu.Unlock()
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"2","key":"OPS-2"}`), nil), nil
				case "hooks.slack.com":
					slackReq = string(b)
					mu.Unlock()
					return makeHTTPResp(http.StatusOK, []byte(`{"ok":true}`), nil), nil
				default:
					mu.Unlock()
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       client,
			Registry:     reg,
			Workers:      2,
			PollInterval: 15 * time.Millisecond,
			AllowsBody:   func(providerID string) bool { return providerID == "jira" },
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()

		waitUntil(t, 5*time.Second, "both provider-scoped deliveries complete", func() bool {
			return loadDelivery(t, r, decJira, "del_abs_j").Status == db.DeliveryDelivered &&
				loadDelivery(t, r, decSlack, "del_abs_s").Status == db.DeliveryDelivered
		})

		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(jiraReq, "CANARY_JIRA_BODY_ALLOWED") {
			t.Fatalf("expected Jira request to include body when AllowsBody(\"jira\")=true, got: %s", jiraReq)
		}
		assertNoCanary(t, "slack req with AllowsBody(\"slack\")=false", slackReq, "CANARY_SLACK_BODY_STRIPPED")
	})
}

func TestDispatcherSameConversationFIFOCreatesIssueThenPostsPrivateComment(t *testing.T) {
	d, dbPath := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "fifo_conv")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{})
	jp, _ := reg.Get("jira")
	conn, _ := seedJiraClassicConnection(t, r, ks, jp, "JSM FIFO", "fifo-jsm.atlassian.net", "bot@acme.example", "tok")

	const convID = "conv-fifo-thread-1"
	params := map[string]string{
		"project_key":     "ITHELP",
		"service_desk_id": "2",
		"request_type_id": "1",
		"thread_comments": "1",
	}

	em1 := sampleEmailContext()
	em1.ConversationID = convID
	em1.InternetMessageID = "<root-fifo@example.com>"
	em1.Body = "Original full email creating the ticket."
	dec1 := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_fifo_1", convID, []multiDeliverySpec{
		{
			delID: "del_fifo_1", nodeID: "n_jsm", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{
				Email:     em1,
				Node:      NodeConfig{NodeID: "n_jsm", MessageTemplate: "{{body_preview}}", IncludeBody: true, Params: params},
				AllowBody: true,
			},
		},
	})

	em2 := sampleEmailContext()
	em2.ConversationID = convID
	em2.InternetMessageID = "<reply-fifo@example.com>"
	em2.Body = "Unique reply text\n> Original full email creating the ticket."
	em2.UniqueBody = "Unique reply text"
	dec2 := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_fifo_2", convID, []multiDeliverySpec{
		{
			delID: "del_fifo_2", nodeID: "n_jsm", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{
				Email:     em2,
				Node:      NodeConfig{NodeID: "n_jsm", MessageTemplate: "{{body_preview}}", IncludeBody: true, Params: params},
				AllowBody: true,
			},
		},
	})

	now := time.Now()
	sqlBackdateCreatedAt(t, dbPath, "del_fifo_1", now.Add(-2*time.Minute))
	sqlBackdateCreatedAt(t, dbPath, "del_fifo_2", now.Add(-1*time.Minute))
	if err := d.MarkDeliveryDeferred(context.Background(), "del_fifo_1", now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDeferred(context.Background(), "del_fifo_2", now.Add(-1*time.Minute)); err != nil {
		t.Fatal(err)
	}

	var createCalls, commentCalls atomic.Int32
	var mu sync.Mutex
	var commentPayload []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/rest/servicedeskapi/request":
				createCalls.Add(1)
				// Hold create briefly to verify Email #2 waits via FIFO instead of racing concurrently.
				time.Sleep(60 * time.Millisecond)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-101"}`), nil), nil
			case req.Method == http.MethodPut:
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			case req.Method == http.MethodPost && req.URL.Path == "/rest/servicedeskapi/request/ITHELP-101/comment":
				commentCalls.Add(1)
				b, _ := io.ReadAll(req.Body)
				mu.Lock()
				commentPayload = b
				mu.Unlock()
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"55501"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      4,
		PollInterval: 15 * time.Millisecond,
		AllowsBody:   func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	waitUntil(t, 5*time.Second, "both FIFO same-conversation deliveries complete", func() bool {
		return loadDelivery(t, r, dec1, "del_fifo_1").Status == db.DeliveryDelivered &&
			loadDelivery(t, r, dec2, "del_fifo_2").Status == db.DeliveryDelivered
	})

	if createCalls.Load() != 1 || commentCalls.Load() != 1 {
		t.Fatalf("createCalls=%d commentCalls=%d, want 1 / 1", createCalls.Load(), commentCalls.Load())
	}
	if n := sqlCountThreadLinks(t, dbPath, u.ID, convID); n != 1 {
		t.Fatalf("integration_thread_links count = %d, want 1", n)
	}
	dl1 := loadDelivery(t, r, dec1, "del_fifo_1")
	dl2 := loadDelivery(t, r, dec2, "del_fifo_2")
	if dl1.ExternalURL != "https://fifo-jsm.atlassian.net/browse/ITHELP-101" {
		t.Fatalf("Email #1 ExternalURL = %q, want ITHELP-101", dl1.ExternalURL)
	}
	if dl2.ExternalURL != "https://fifo-jsm.atlassian.net/browse/ITHELP-101?focusedCommentId=55501" {
		t.Fatalf("Email #2 ExternalURL = %q, want ITHELP-101?focusedCommentId=55501", dl2.ExternalURL)
	}

	mu.Lock()
	defer mu.Unlock()
	var cmtDoc map[string]any
	if err := json.Unmarshal(commentPayload, &cmtDoc); err != nil {
		t.Fatalf("unmarshal comment payload: %v", err)
	}
	if pub, ok := cmtDoc["public"]; !ok || pub != false {
		t.Fatalf("Email #2 comment must be private (public:false), got %s", commentPayload)
	}
	bodyStr, _ := cmtDoc["body"].(string)
	if !strings.Contains(bodyStr, "Unique reply text") || strings.Contains(bodyStr, "> Original full email") {
		t.Fatalf("Email #2 comment should use UniqueBody without quoted history, got %q", bodyStr)
	}
}

func TestDispatcherTwoJiraNodesUnderAndSameConnectionProjectCreateTwoDistinctTickets(t *testing.T) {
	d, dbPath := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "two_nodes_and")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{})
	jp, _ := reg.Get("jira")
	conn, _ := seedJiraClassicConnection(t, r, ks, jp, "JSM And", "and-nodes.atlassian.net", "bot@acme.example", "tok")

	const convID = "conv-and-two-nodes"
	params := map[string]string{
		"project_key":     "ITHELP",
		"service_desk_id": "2",
		"request_type_id": "1",
		"thread_comments": "1",
	}
	em := sampleEmailContext()
	em.ConversationID = convID
	em.InternetMessageID = "<and-both@example.com>"

	decID := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_and_both", convID, []multiDeliverySpec{
		{
			delID: "del_and_1", nodeID: "n_jira_1", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{Email: em, Node: NodeConfig{NodeID: "n_jira_1", Params: params}},
		},
		{
			delID: "del_and_2", nodeID: "n_jira_2", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{Email: em, Node: NodeConfig{NodeID: "n_jira_2", Params: params}},
		},
	})

	var seq atomic.Int32
	var commentCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/rest/servicedeskapi/request":
				n := seq.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(fmt.Sprintf(`{"issueKey":"ITHELP-%d"}`, 200+n)), nil), nil
			case req.Method == http.MethodPut:
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			case strings.Contains(req.URL.Path, "/comment"):
				commentCalls.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"bad"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      2,
		PollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	waitUntil(t, 5*time.Second, "both And Jira nodes delivered", func() bool {
		return loadDelivery(t, r, decID, "del_and_1").Status == db.DeliveryDelivered &&
			loadDelivery(t, r, decID, "del_and_2").Status == db.DeliveryDelivered
	})

	if seq.Load() != 2 || commentCalls.Load() != 0 {
		t.Fatalf("OPUS-03 violation: creates=%d comments=%d, want 2 creates and 0 comments", seq.Load(), commentCalls.Load())
	}
	dl1 := loadDelivery(t, r, decID, "del_and_1")
	dl2 := loadDelivery(t, r, decID, "del_and_2")
	if dl1.ExternalURL == dl2.ExternalURL || dl1.ExternalURL == "" || dl2.ExternalURL == "" {
		t.Fatalf("expected two distinct ticket URLs, got dl1=%q dl2=%q", dl1.ExternalURL, dl2.ExternalURL)
	}
	if n := sqlCountThreadLinks(t, dbPath, u.ID, convID); n != 2 {
		t.Fatalf("integration_thread_links count = %d, want 2 (PK must include origin_node_id)", n)
	}
}

func TestDispatcherPostCommitOverflowAttachmentFailurePreservesDeliveredAndThreadLink(t *testing.T) {
	d, dbPath := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "ovf_postcommit")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{})
	jp, _ := reg.Get("jira")
	conn, _ := seedJiraClassicConnection(t, r, ks, jp, "JSM OVF", "ovf-pc.atlassian.net", "bot@acme.example", "tok")

	const convID = "conv-ovf-pc-1"
	em := sampleEmailContext()
	em.ConversationID = convID
	em.InternetMessageID = "<ovf-pc@example.com>"
	em.Body = strings.Repeat("Overflow body paragraph requiring attachment.\n\n", 1000)

	decID := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_ovf_pc", convID, []multiDeliverySpec{
		{
			delID: "del_ovf_pc", nodeID: "n_ovf", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{
				Email: em,
				Node: NodeConfig{
					NodeID:          "n_ovf",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
					Params: map[string]string{
						"project_key":     "ITHELP",
						"service_desk_id": "2",
						"request_type_id": "1",
						"thread_comments": "1",
					},
				},
				AllowBody: true,
			},
		},
	})

	var attachCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/rest/servicedeskapi/request":
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-301"}`), nil), nil
			case req.Method == http.MethodPut:
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			case strings.Contains(req.URL.Path, "attachTemporaryFile") || strings.HasSuffix(req.URL.Path, "/attachments"):
				attachCalls.Add(1)
				return makeHTTPResp(http.StatusInternalServerError, []byte(`{"errorMessage":"attachment storage outage"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      1,
		PollInterval: 15 * time.Millisecond,
		AllowsBody:   func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)

	waitUntil(t, 5*time.Second, "overflow delivery delivered and attachment attempted", func() bool {
		return loadDelivery(t, r, decID, "del_ovf_pc").Status == db.DeliveryDelivered && attachCalls.Load() >= 1
	})
	stop()

	dl := loadDelivery(t, r, decID, "del_ovf_pc")
	if dl.Status != db.DeliveryDelivered || dl.ExternalURL != "https://ovf-pc.atlassian.net/browse/ITHELP-301" {
		t.Fatalf("delivery after attachment 500 = status:%s url:%q, want delivered / ITHELP-301", dl.Status, dl.ExternalURL)
	}
	if n := sqlCountThreadLinks(t, dbPath, u.ID, convID); n != 1 {
		t.Fatalf("thread link must remain saved after post-commit attachment 500, got count=%d", n)
	}
	c, err := r.GetConnection(context.Background(), conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != db.ConnActive || c.ConsecutiveErrors != 0 {
		t.Fatalf("attachment 500 must not penalize connection: status=%s errors=%d", c.Status, c.ConsecutiveErrors)
	}
}

func TestDispatcherPerUserPerIssueCommentCapFails11thVisiblyWithoutTrippingConnection(t *testing.T) {
	d, dbPath := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "cmt_cap")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{})
	jp, _ := reg.Get("jira")
	conn, _ := seedJiraClassicConnection(t, r, ks, jp, "JSM Cap", "cap-jsm.atlassian.net", "bot@acme.example", "tok")

	const convID = "conv-cmt-cap-1"
	params := map[string]string{
		"project_key":     "ITHELP",
		"service_desk_id": "2",
		"request_type_id": "1",
		"thread_comments": "1",
	}

	var commentPosts atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/rest/servicedeskapi/request":
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-401"}`), nil), nil
			case req.Method == http.MethodPut:
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			case req.Method == http.MethodPost && req.URL.Path == "/rest/servicedeskapi/request/ITHELP-401/comment":
				n := commentPosts.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(fmt.Sprintf(`{"id":"%d"}`, 7000+n)), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	// Phase 1: Seed root issue and wait for thread link to commit, then stop disp1 before enqueueing follow-ups.
	disp1, err := NewDispatcher(DispatcherConfig{
		DB:              d,
		Keystore:        ks,
		Client:          client,
		Registry:        reg,
		Workers:         1,
		PollInterval:    15 * time.Millisecond,
		HourlyUserQuota: 100,
		AllowsBody:      func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}
	stop1 := startDispatcher(t, disp1)

	em0 := sampleEmailContext()
	em0.ConversationID = convID
	em0.InternetMessageID = "<cap-root@example.com>"
	dec0 := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_cap_0", convID, []multiDeliverySpec{
		{
			delID: "del_cap_0", nodeID: "n_cap", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{Email: em0, Node: NodeConfig{NodeID: "n_cap", Params: params}},
		},
	})
	disp1.Notify()
	waitUntil(t, 5*time.Second, "root issue ITHELP-401 created", func() bool {
		return loadDelivery(t, r, dec0, "del_cap_0").Status == db.DeliveryDelivered
	})
	stop1()

	// Phase 2: Enqueue and backdate all 11 follow-up comments while NO dispatcher is polling.
	type tracked struct {
		decID int64
		delID string
	}
	followUps := make([]tracked, 11)
	baseTime := time.Now().Add(-30 * time.Second)
	for i := 0; i < 11; i++ {
		delID := fmt.Sprintf("del_cap_%02d", i+1)
		msgID := fmt.Sprintf("msg_cap_%02d", i+1)
		em := sampleEmailContext()
		em.ConversationID = convID
		em.InternetMessageID = fmt.Sprintf("<cap-%d@example.com>", i+1)
		em.UniqueBody = fmt.Sprintf("Reply #%d", i+1)
		decID := enqueueMultiDeliveries(t, r, ks, v.ID, msgID, convID, []multiDeliverySpec{
			{
				delID: delID, nodeID: "n_cap", connID: conn.ID, convID: convID,
				payload: DeliveryPayload{
					Email:     em,
					Node:      NodeConfig{NodeID: "n_cap", IncludeBody: true, Params: params},
					AllowBody: true,
				},
			},
		})
		ts := baseTime.Add(time.Duration(i) * time.Second)
		sqlBackdateCreatedAt(t, dbPath, delID, ts)
		if err := d.MarkDeliveryDeferred(context.Background(), delID, ts); err != nil {
			t.Fatal(err)
		}
		followUps[i] = tracked{decID: decID, delID: delID}
	}

	// Phase 3: Start disp2 after all 11 deliveries are enqueued & ordered.
	disp2, err := NewDispatcher(DispatcherConfig{
		DB:              d,
		Keystore:        ks,
		Client:          client,
		Registry:        reg,
		Workers:         2,
		PollInterval:    15 * time.Millisecond,
		HourlyUserQuota: 100,
		AllowsBody:      func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}
	stop2 := startDispatcher(t, disp2)
	defer stop2()
	disp2.Notify()

	waitUntil(t, 5*time.Second, "all 11 follow-up comments reach terminal state", func() bool {
		for _, fu := range followUps {
			st := loadDelivery(t, r, fu.decID, fu.delID).Status
			if st != db.DeliveryDelivered && st != db.DeliveryFailed {
				return false
			}
		}
		return true
	})

	if commentPosts.Load() != 10 {
		t.Fatalf("HTTP comment POST calls = %d, want 10 (11th must make zero HTTP POST)", commentPosts.Load())
	}
	for i := 0; i < 10; i++ {
		if dl := loadDelivery(t, r, followUps[i].decID, followUps[i].delID); dl.Status != db.DeliveryDelivered {
			t.Fatalf("follow-up #%d status = %s, want delivered", i+1, dl.Status)
		}
	}
	dl11 := loadDelivery(t, r, followUps[10].decID, followUps[10].delID)
	if dl11.Status != db.DeliveryFailed {
		t.Fatalf("11th delivery status = %s, want failed", dl11.Status)
	}
	if !strings.Contains(strings.ToLower(dl11.LastError), "comment limit") {
		t.Fatalf("11th delivery LastError = %q, want substring \"comment limit\"", dl11.LastError)
	}
	c, err := r.GetConnection(context.Background(), conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != db.ConnActive || c.ConsecutiveErrors != 0 {
		t.Fatalf("comment cap must not pause connection: status=%s errors=%d", c.Status, c.ConsecutiveErrors)
	}
}

func TestDispatcherDisableThreadCommentsSkipsJiraCommentAPI(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "disable_tc")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	reg := NewDefaultRegistry(DefaultRegistryConfig{})
	jp, _ := reg.Get("jira")
	conn, _ := seedJiraClassicConnection(t, r, ks, jp, "JSM KillSwitch", "ks-jsm.atlassian.net", "bot@acme.example", "tok")

	const convID = "conv-killswitch-1"
	params := map[string]string{
		"project_key":     "ITHELP",
		"service_desk_id": "2",
		"request_type_id": "1",
		"thread_comments": "1",
	}

	var createCalls, commentCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/rest/servicedeskapi/request":
				createCalls.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-501"}`), nil), nil
			case req.Method == http.MethodPut:
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			case strings.Contains(req.URL.Path, "/comment"):
				commentCalls.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"bad"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	// Phase 1: Create root issue and commit integration_thread_links.
	disp1, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       client,
		Registry:     reg,
		Workers:      1,
		PollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop1 := startDispatcher(t, disp1)

	em1 := sampleEmailContext()
	em1.ConversationID = convID
	em1.InternetMessageID = "<ks-1@example.com>"
	dec1 := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_ks_1", convID, []multiDeliverySpec{
		{
			delID: "del_ks_1", nodeID: "n_ks", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{Email: em1, Node: NodeConfig{NodeID: "n_ks", Params: params}},
		},
	})
	disp1.Notify()
	waitUntil(t, 5*time.Second, "root issue ITHELP-501 created", func() bool {
		return loadDelivery(t, r, dec1, "del_ks_1").Status == db.DeliveryDelivered
	})
	stop1()

	// Phase 2: Dispatcher with DisableThreadComments: true must fail cleanly without creating a duplicate issue or calling comment API.
	em2 := sampleEmailContext()
	em2.ConversationID = convID
	em2.InternetMessageID = "<ks-2@example.com>"
	em2.UniqueBody = "CANARY_KILLSWITCH_UNIQUE_BODY"
	dec2 := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_ks_2", convID, []multiDeliverySpec{
		{
			delID: "del_ks_2", nodeID: "n_ks", connID: conn.ID, convID: convID,
			payload: DeliveryPayload{Email: em2, Node: NodeConfig{NodeID: "n_ks", Params: params}},
		},
	})

	disp2, err := NewDispatcher(DispatcherConfig{
		DB:                    d,
		Keystore:              ks,
		Client:                client,
		Registry:              reg,
		Workers:               1,
		PollInterval:          15 * time.Millisecond,
		DisableThreadComments: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop2 := startDispatcher(t, disp2)
	defer stop2()
	disp2.Notify()

	waitUntil(t, 5*time.Second, "kill-switch delivery reached terminal state", func() bool {
		st := loadDelivery(t, r, dec2, "del_ks_2").Status
		return st == db.DeliveryDelivered || st == db.DeliveryFailed
	})

	if createCalls.Load() != 1 {
		t.Fatalf("DisableThreadComments=true caused duplicate issue create: createCalls=%d, want 1 (Phase 1 only)", createCalls.Load())
	}
	if commentCalls.Load() != 0 {
		t.Fatalf("DisableThreadComments=true called Jira comment API %d times, want 0", commentCalls.Load())
	}
	dl2 := loadDelivery(t, r, dec2, "del_ks_2")
	if dl2.Status != db.DeliveryFailed {
		t.Fatalf("Phase 2 delivery status = %s, want failed", dl2.Status)
	}
	if dl2.LastError == "" {
		t.Fatal("Phase 2 failed delivery must record scrubbed LastError")
	}
	assertNoCanary(t, "kill-switch LastError", dl2.LastError, "CANARY_KILLSWITCH_UNIQUE_BODY")
	if len(dl2.PayloadCiphertext) != 0 {
		t.Fatalf("Phase 2 failed delivery retained PayloadCiphertext (len=%d)", len(dl2.PayloadCiphertext))
	}
	c, err := r.GetConnection(context.Background(), conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != db.ConnActive || c.ConsecutiveErrors != 0 {
		t.Fatalf("DisableThreadComments must keep connection active with 0 errors: status=%s errors=%d", c.Status, c.ConsecutiveErrors)
	}
}

func sqlInsertStaleThreadLink(
	t *testing.T,
	dbPath, userID, convID, connID, projectKey, originNodeID, origin, issueKey string,
	isJSM bool,
) {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer conn.Close()
	jsmInt := 0
	if isJSM {
		jsmInt = 1
	}
	if _, err := conn.Exec(`INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '<stale-root@example.com>', '<stale-root@example.com>', ?)`,
		userID, convID, connID, projectKey, originNodeID, origin, issueKey, jsmInt, time.Now().UnixMilli(),
	); err != nil {
		t.Fatalf("insert stale integration_thread_links: %v", err)
	}
}

type fakeTestProvider struct {
	id        string
	deliverFn func(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, payload DeliveryPayload, attempt int) (DeliverResult, error)
}

func (f *fakeTestProvider) ID() string          { return f.id }
func (f *fakeTestProvider) DisplayName() string { return "Fake " + f.id }
func (f *fakeTestProvider) ValidateConnection(in ConnectionInput) (ValidatedConnection, error) {
	return ValidatedConnection{
		Origin:      "https://fake.example.com",
		ConfigJSON:  []byte(`{"origin":"https://fake.example.com"}`),
		SecretsJSON: []byte(`{"tok":"x"}`),
	}, nil
}
func (f *fakeTestProvider) ValidateNodeParams(map[string]string) error { return nil }
func (f *fakeTestProvider) TestConnection(context.Context, *SafeHTTPClient, []byte, []byte) (TestResult, error) {
	return TestResult{OK: true}, nil
}
func (f *fakeTestProvider) Deliver(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, payload DeliveryPayload, attempt int) (DeliverResult, error) {
	return f.deliverFn(ctx, client, configJSON, secretsJSON, payload, attempt)
}

func TestDispatcherDeletesAndReplacesStaleOriginLinkWhenDeleteStaleLinkTrue(t *testing.T) {
	t.Run("replaces_stale_origin_link_with_new_site_link_end_to_end", func(t *testing.T) {
		d, dbPath := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "stale_replace")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)

		reg := NewDefaultRegistry(DefaultRegistryConfig{})
		jp, _ := reg.Get("jira")
		conn, _ := seedJiraClassicConnection(t, r, ks, jp, "Current Jira", "current-site.atlassian.net", "bot@acme.example", "tok")

		const convID = "conv-stale-replace"
		sqlInsertStaleThreadLink(t, dbPath, u.ID, convID, conn.ID, "OPS", "n_stale", "https://old-site.atlassian.net", "OPS-42", false)

		em := sampleEmailContext()
		em.ConversationID = convID
		em.InternetMessageID = "<stale-repl@example.com>"
		decID := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_stale_repl", convID, []multiDeliverySpec{
			{
				delID: "del_stale_repl", nodeID: "n_stale", connID: conn.ID, convID: convID,
				payload: DeliveryPayload{
					Email: em,
					Node: NodeConfig{
						NodeID: "n_stale",
						Params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
			},
		})

		var wrongSiteCalls, commentCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "current-site.atlassian.net" {
					wrongSiteCalls.Add(1)
				}
				if strings.Contains(req.URL.Path, "/comment") {
					commentCalls.Add(1)
				}
				switch {
				case strings.Contains(req.URL.Path, "/createmeta/"):
					if strings.HasSuffix(req.URL.Path, "/issuetypes") {
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
				case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/rest/api/3/issue"):
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"300","key":"OPS-300"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       client,
			Registry:     reg,
			Workers:      1,
			PollInterval: 15 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()

		waitUntil(t, 5*time.Second, "stale-origin replacement delivered", func() bool {
			return loadDelivery(t, r, decID, "del_stale_repl").Status == db.DeliveryDelivered
		})

		if wrongSiteCalls.Load() != 0 || commentCalls.Load() != 0 {
			t.Fatalf("wrongSiteCalls=%d commentCalls=%d, want 0 / 0", wrongSiteCalls.Load(), commentCalls.Load())
		}
		dl := loadDelivery(t, r, decID, "del_stale_repl")
		if dl.ExternalURL != "https://current-site.atlassian.net/browse/OPS-300" {
			t.Fatalf("ExternalURL = %q, want OPS-300 on current-site", dl.ExternalURL)
		}
		link, err := r.GetThreadLink(context.Background(), conn.ID, "OPS", "n_stale", convID)
		if err != nil {
			t.Fatalf("GetThreadLink after replacement: %v", err)
		}
		if link.Origin != "https://current-site.atlassian.net" || link.IssueKey != "OPS-300" {
			t.Fatalf("thread link = (%q, %q), want (https://current-site.atlassian.net, OPS-300)", link.Origin, link.IssueKey)
		}
	})

	t.Run("deletes_stale_link_when_DeleteStaleLink_true_without_upsert", func(t *testing.T) {
		d, dbPath := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "stale_delete")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)

		realJira := NewJiraProvider()
		conn, _ := seedJiraClassicConnection(t, r, ks, realJira, "Current Jira", "current-del.atlassian.net", "bot@acme.example", "tok")

		const convID = "conv-stale-delete"
		sqlInsertStaleThreadLink(t, dbPath, u.ID, convID, conn.ID, "OPS", "n_del", "https://old-site.atlassian.net", "OPS-42", false)

		var sawStaleLink atomic.Bool
		fakeJira := &fakeTestProvider{
			id: "jira",
			deliverFn: func(_ context.Context, _ *SafeHTTPClient, _, _ []byte, payload DeliveryPayload, _ int) (DeliverResult, error) {
				if payload.ThreadLink != nil && payload.ThreadLink.Origin == "https://old-site.atlassian.net" && payload.ThreadLink.IssueKey == "OPS-42" {
					sawStaleLink.Store(true)
				}
				return DeliverResult{
					ExternalURL:     "https://current-del.atlassian.net/browse/OPS-301",
					DeliveryKind:    "create",
					TargetIssueKey:  "OPS-301",
					DeleteStaleLink: true,
					ConnErrorClass:  ConnErrNone,
				}, nil
			},
		}

		em := sampleEmailContext()
		em.ConversationID = convID
		decID := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_stale_del", convID, []multiDeliverySpec{
			{
				delID: "del_stale_del", nodeID: "n_del", connID: conn.ID, convID: convID,
				payload: DeliveryPayload{
					Email: em,
					Node: NodeConfig{
						NodeID: "n_del",
						Params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
			},
		})

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       NewSafeHTTPClient(SafeClientConfig{}),
			Registry:     NewRegistry(fakeJira),
			Workers:      1,
			PollInterval: 15 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()

		waitUntil(t, 5*time.Second, "stale-link deletion delivered", func() bool {
			return loadDelivery(t, r, decID, "del_stale_del").Status == db.DeliveryDelivered
		})

		if !sawStaleLink.Load() {
			t.Fatal("expected Dispatcher to hydrate stale ThreadLink onto payload before Deliver")
		}
		if _, err := r.GetThreadLink(context.Background(), conn.ID, "OPS", "n_del", convID); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("expected stale thread link deleted (db.ErrNotFound), got err=%v", err)
		}
		if n := sqlCountThreadLinks(t, dbPath, u.ID, convID); n != 0 {
			t.Fatalf("integration_thread_links count = %d, want 0", n)
		}
	})
}

func TestDispatcherDeliverContextHas30SecondDeadlineBelowStaleReclaim(t *testing.T) {
	d, _ := openDispDB(t)
	ks := newTestKeystore(t)
	u := createActiveSortingUser(t, d, "deadline30s")
	r := d.ForUser(u.ID)
	v := publishMinimalVersion(t, r)

	var (
		mu        sync.Mutex
		hasDL     bool
		remaining time.Duration
	)
	probe := &fakeTestProvider{
		id: "webhook",
		deliverFn: func(ctx context.Context, _ *SafeHTTPClient, _, _ []byte, _ DeliveryPayload, _ int) (DeliverResult, error) {
			dl, ok := ctx.Deadline()
			mu.Lock()
			hasDL = ok
			if ok {
				remaining = time.Until(dl)
			}
			mu.Unlock()
			return DeliverResult{ConnErrorClass: ConnErrNone}, nil
		},
	}

	conn, _ := seedConnection(t, r, ks, probe, ConnectionInput{Name: "DeadlineProbe"}, nil)
	decID := enqueueDelivery(t, r, ks, v.ID, "msg_dl30", "del_dl30", "n1", conn.ID, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	})

	disp, err := NewDispatcher(DispatcherConfig{
		DB:           d,
		Keystore:     ks,
		Client:       NewSafeHTTPClient(SafeClientConfig{}),
		Registry:     NewRegistry(probe),
		Workers:      1,
		PollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := startDispatcher(t, disp)
	defer stop()

	waitUntil(t, 5*time.Second, "deadline probe delivered", func() bool {
		return loadDelivery(t, r, decID, "del_dl30").Status == db.DeliveryDelivered
	})

	mu.Lock()
	defer mu.Unlock()
	if !hasDL {
		t.Fatal("Deliver ctx must have an explicit deadline, got none")
	}
	if remaining <= 0 || remaining > 30*time.Second+500*time.Millisecond {
		t.Fatalf("Deliver ctx remaining deadline = %v, want in (0, 30.5s]", remaining)
	}
	if remaining >= staleSendingReclaimAfter {
		t.Fatalf("Deliver ctx deadline (%v) must be strictly less than staleSendingReclaimAfter (%v)", remaining, staleSendingReclaimAfter)
	}
}

func TestDispatcherPrunedLinkFollowThreadDeliveryFailsWithoutCreatingDuplicateIssue(t *testing.T) {
	t.Run("pruned_link_follow_thread_fails_without_http_or_duplicate_issue", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			params map[string]string
		}{
			{
				name:   "standard_jira",
				params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
			},
			{
				name:   "jsm",
				params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d, dbPath := openDispDB(t)
				ks := newTestKeystore(t)
				u := createActiveSortingUser(t, d, "pruned_ft_"+tc.name)
				r := d.ForUser(u.ID)
				v := publishMinimalVersion(t, r)

				reg := NewDefaultRegistry(DefaultRegistryConfig{})
				jp, _ := reg.Get("jira")
				conn, _ := seedJiraClassicConnection(t, r, ks, jp, "Jira Pruned", "pruned-ft.atlassian.net", "bot@acme.example", "tok")

				const convID = "conv-pruned"
				em := sampleEmailContext()
				em.ConversationID = convID
				em.InternetMessageID = "<pruned-reply-" + tc.name + "@example.com>"

				decID := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_pruned_"+tc.name, convID, []multiDeliverySpec{
					{
						delID: "del_pruned_" + tc.name, nodeID: "n_jira_ft", connID: conn.ID, convID: convID,
						payload: DeliveryPayload{
							Email:        em,
							Node:         NodeConfig{NodeID: "n_jira_ft", Params: tc.params},
							FollowThread: true,
						},
					},
				})
				if n := sqlCountThreadLinks(t, dbPath, u.ID, convID); n != 0 {
					t.Fatalf("precondition failed: expected 0 thread links for %q, got %d", convID, n)
				}

				var httpCalls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						httpCalls.Add(1)
						return makeHTTPResp(http.StatusCreated, []byte(`{"id":"999","key":"OPS-999","issueKey":"ITHELP-999"}`), nil), nil
					}),
				})

				disp, err := NewDispatcher(DispatcherConfig{
					DB:           d,
					Keystore:     ks,
					Client:       client,
					Registry:     reg,
					Workers:      1,
					PollInterval: 15 * time.Millisecond,
				})
				if err != nil {
					t.Fatal(err)
				}
				stop := startDispatcher(t, disp)
				defer stop()
				disp.Notify()

				delID := "del_pruned_" + tc.name
				waitUntil(t, 5*time.Second, "pruned follow-thread delivery terminal", func() bool {
					st := loadDelivery(t, r, decID, delID).Status
					return st == db.DeliveryFailed || st == db.DeliveryDelivered
				})

				if httpCalls.Load() != 0 {
					t.Fatalf("pruned-link FollowThread=true made %d HTTP requests to Jira, want 0", httpCalls.Load())
				}
				dl := loadDelivery(t, r, decID, delID)
				if dl.Status != db.DeliveryFailed {
					t.Fatalf("delivery status = %s, want failed", dl.Status)
				}
				if !strings.Contains(strings.ToLower(dl.LastError), "thread link") {
					t.Fatalf("LastError = %q, want scrubbed error containing %q", dl.LastError, "thread link")
				}
				if len(dl.PayloadCiphertext) != 0 {
					t.Fatalf("failed delivery retained PayloadCiphertext (len=%d)", len(dl.PayloadCiphertext))
				}
				if n := sqlCountThreadLinks(t, dbPath, u.ID, convID); n != 0 {
					t.Fatalf("integration_thread_links count = %d, want 0 (must not insert a new thread link)", n)
				}
				c, err := r.GetConnection(context.Background(), conn.ID)
				if err != nil {
					t.Fatal(err)
				}
				if c.Status != db.ConnActive || c.ConsecutiveErrors != 0 {
					t.Fatalf("pruned-link failure must not pause or penalize connection: status=%s consecutive_errors=%d", c.Status, c.ConsecutiveErrors)
				}
			})
		}
	})

	t.Run("normal_delivery_follow_thread_false_creates_fresh_ticket", func(t *testing.T) {
		d, dbPath := openDispDB(t)
		ks := newTestKeystore(t)
		u := createActiveSortingUser(t, d, "normal_ft_false")
		r := d.ForUser(u.ID)
		v := publishMinimalVersion(t, r)

		reg := NewDefaultRegistry(DefaultRegistryConfig{})
		jp, _ := reg.Get("jira")
		conn, _ := seedJiraClassicConnection(t, r, ks, jp, "Jira Normal", "normal-ft.atlassian.net", "bot@acme.example", "tok")

		const convID = "conv-fresh-normal"
		em := sampleEmailContext()
		em.ConversationID = convID
		em.InternetMessageID = "<fresh-normal@example.com>"

		decID := enqueueMultiDeliveries(t, r, ks, v.ID, "msg_normal_ft", convID, []multiDeliverySpec{
			{
				delID: "del_normal_ft", nodeID: "n_jira_new", connID: conn.ID, convID: convID,
				payload: DeliveryPayload{
					Email: em,
					Node: NodeConfig{
						NodeID: "n_jira_new",
						Params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
					FollowThread: false,
				},
			},
		})

		var createCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(req.URL.Path, "/createmeta/"):
					if strings.HasSuffix(req.URL.Path, "/issuetypes") {
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
				case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/rest/api/3/issue"):
					createCalls.Add(1)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"101","key":"OPS-101"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		disp, err := NewDispatcher(DispatcherConfig{
			DB:           d,
			Keystore:     ks,
			Client:       client,
			Registry:     reg,
			Workers:      1,
			PollInterval: 15 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := startDispatcher(t, disp)
		defer stop()
		disp.Notify()

		waitUntil(t, 5*time.Second, "normal FollowThread=false delivery delivered", func() bool {
			return loadDelivery(t, r, decID, "del_normal_ft").Status == db.DeliveryDelivered
		})

		if createCalls.Load() != 1 {
			t.Fatalf("createCalls = %d, want 1", createCalls.Load())
		}
		dl := loadDelivery(t, r, decID, "del_normal_ft")
		if dl.ExternalURL != "https://normal-ft.atlassian.net/browse/OPS-101" {
			t.Fatalf("ExternalURL = %q, want https://normal-ft.atlassian.net/browse/OPS-101", dl.ExternalURL)
		}
		if n := sqlCountThreadLinks(t, dbPath, u.ID, convID); n != 1 {
			t.Fatalf("integration_thread_links count = %d, want 1", n)
		}
	})
}
