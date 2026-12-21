package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
	"github.com/jstillwa/mailchute/internal/mailrun"
)

type hardeningLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *hardeningLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *hardeningLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *hardeningLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *hardeningLogBuffer) Records(t *testing.T) []map[string]any {
	t.Helper()
	raw := b.String()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal slog JSON line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func newHardeningTestServer(t *testing.T, customCoach coach.Coach) (*Server, *db.DB, *auth.SessionManager, string, *hardeningLogBuffer) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hardening.db")
	database, err := db.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	baseURL, _ := url.Parse("https://mailchute.example.com")
	sessions, err := auth.NewSessionManager(auth.SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}

	sg := &stubGraph{messages: make(map[string]graph.MessageSummary)}
	exec, err := mailrun.NewExecutor(mailrun.ExecutorConfig{DB: database, Graph: sg, Decider: stubDecider{}})
	if err != nil {
		t.Fatal(err)
	}
	ks, err := integration.NewKeystore([]byte("fedcba9876543210fedcba9876543210"))
	if err != nil {
		t.Fatal(err)
	}
	intClient := integration.NewSafeHTTPClient(integration.SafeClientConfig{
		Transport: &stubIntegrationTransport{},
		Timeout:   5 * time.Second,
	})
	intReg := integration.NewDefaultRegistry(integration.DefaultRegistryConfig{
		WebhookAllowedHosts: []string{"hooks.example.com"},
	})

	logBuf := &hardeningLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	if customCoach == nil {
		customCoach = stubCoach{}
	}

	srv, err := NewServer(Config{
		DB:                  database,
		Sessions:            sessions,
		Coach:               customCoach,
		Decider:             stubDecider{},
		StormLimiter:        decider.NewStormLimiter(500, nil),
		Executor:            exec,
		Keystore:            ks,
		IntegrationClient:   intClient,
		IntegrationRegistry: intReg,
		OktaOrigin:          "https://idp.example.com",
		Logger:              logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, database, sessions, dbPath, logBuf
}

func execSQLiteAdmin(t *testing.T, dbPath, stmt string) {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(context.Background(), stmt); err != nil {
		t.Fatalf("exec sqlite %q: %v", stmt, err)
	}
}

func postHardeningForm(srv *Server, path string, cookie *http.Cookie, csrfTok string, form url.Values, htmx bool) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf_token", csrfTok)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

type countingCoach struct {
	stubCoach
	generateCalls atomic.Int32
}

func (c *countingCoach) GenerateSampleDeck(ctx context.Context, userID string, wf *ir.Workflow) ([]coach.SampleEmail, error) {
	c.generateCalls.Add(1)
	return c.stubCoach.GenerateSampleDeck(ctx, userID, wf)
}

type racingDraftStore struct {
	real        *db.UserRepo
	winnerBytes []byte
	winnerDeck  []byte
	draftCalls  int
}

func (r *racingDraftStore) Draft(ctx context.Context) (db.Draft, error) {
	r.draftCalls++
	if r.draftCalls == 1 {
		return db.Draft{}, db.ErrNotFound
	}
	return r.real.Draft(ctx)
}

func (r *racingDraftStore) SaveDraft(ctx context.Context, expectedRevision int64, irJSON []byte, summary string) (int64, error) {
	// Simulate concurrent creator winning rev 1 (with a different workflow + deck)
	// before this caller's initial rev-0 insert executes.
	if _, err := r.real.SaveDraft(ctx, 0, r.winnerBytes, "Concurrent winner"); err != nil {
		return 0, err
	}
	if len(r.winnerDeck) > 0 {
		if err := r.real.SetDraftDeck(ctx, r.winnerDeck); err != nil {
			return 0, err
		}
	}
	// Now run the losing rev-0 save against the real DB, producing db.ErrRevisionConflict.
	return r.real.SaveDraft(ctx, expectedRevision, irJSON, summary)
}

func (r *racingDraftStore) SetDraftDeck(ctx context.Context, deckJSON []byte) error {
	return r.real.SetDraftDeck(ctx, deckJSON)
}

func TestHardeningEnsureDraftConcurrentRaceReloadsWinner(t *testing.T) {
	cc := &countingCoach{}
	srv, database, sessions, _, _ := newHardeningTestServer(t, cc)
	user, _, _ := seedLoggedInUser(t, database, sessions, false)

	winnerWF, err := ir.Template("it_ops")
	if err != nil {
		t.Fatal(err)
	}
	winnerBytes, err := ir.Marshal(winnerWF)
	if err != nil {
		t.Fatal(err)
	}
	winnerDeck, err := json.Marshal(storedDeckState{
		Emails:   []coach.SampleEmail{{ID: "winner_1", FromEmail: "ops@example.com", Subject: "Alert"}},
		Landings: map[string]string{"winner_1": "Inbox"},
	})
	if err != nil {
		t.Fatal(err)
	}

	store := &racingDraftStore{
		real:        database.ForUser(user.ID),
		winnerBytes: winnerBytes,
		winnerDeck:  winnerDeck,
	}

	dr, gotWF, err := srv.ensureDraftWithStore(context.Background(), user, store)
	if err != nil {
		t.Fatalf("ensureDraftWithStore failed: %v", err)
	}
	if dr.Revision != 1 {
		t.Fatalf("expected winner revision 1, got %d", dr.Revision)
	}
	if gotWF.RootID != winnerWF.RootID {
		t.Fatalf("expected winning workflow root %q, got %q (starter template leaked)", winnerWF.RootID, gotWF.RootID)
	}
	if gotWF.Nodes[gotWF.RootID].Title != winnerWF.Nodes[winnerWF.RootID].Title {
		t.Fatalf("expected winning root title %q, got %q", winnerWF.Nodes[winnerWF.RootID].Title, gotWF.Nodes[gotWF.RootID].Title)
	}
	if cc.generateCalls.Load() != 0 {
		t.Fatalf("race loser must not regenerate sample deck; got %d calls", cc.generateCalls.Load())
	}
	if string(dr.DeckJSON) != string(winnerDeck) {
		t.Fatalf("expected winner deck preserved, got %s", string(dr.DeckJSON))
	}

	// Real concurrent callers under -race must all observe a workflow matching their draft IR.
	user2, _, _ := seedNamedUser(t, database, sessions, "concurrent", false)
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, w, e := srv.ensureDraft(context.Background(), user2)
			if e != nil {
				errs <- e
				return
			}
			parsed, pe := ir.Parse(d.IRJSON)
			if pe != nil {
				errs <- pe
				return
			}
			if w.RootID != parsed.RootID {
				errs <- fmt.Errorf("workflow root %q != draft IR root %q", w.RootID, parsed.RootID)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent ensureDraft error: %v", e)
	}
}

func TestHardeningTemplateLoadPreservesPendingCoachOnSaveFailure(t *testing.T) {
	t.Run("stale_revision_409_preserves_pending_coach", func(t *testing.T) {
		srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

		dr, wf, err := srv.ensureDraft(context.Background(), user)
		if err != nil {
			t.Fatal(err)
		}
		wantPending, err := json.Marshal(pendingCoachState{
			NodeID:         wf.RootID,
			SourceRevision: dr.Revision,
			Proposal:       coach.Proposal{Before: wf.Nodes[wf.RootID], After: wf.Nodes[wf.RootID], Notes: []string{"keep me"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := database.ForUser(user.ID).SetPendingCoach(context.Background(), wantPending); err != nil {
			t.Fatal(err)
		}

		rec := postHardeningForm(srv, "/templates/load", cookie, csrfTok, url.Values{
			"template":       {"it_ops"},
			"draft_revision": {strconv.FormatInt(dr.Revision+99, 10)},
		}, false)
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict on stale revision, got %d", rec.Code)
		}

		after, err := database.ForUser(user.ID).Draft(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if string(after.PendingCoachJSON) != string(wantPending) {
			t.Fatalf("pending coach proposal was discarded on 409 conflict: got %q, want %q", string(after.PendingCoachJSON), string(wantPending))
		}
	})

	t.Run("storage_error_500_preserves_pending_coach", func(t *testing.T) {
		srv, database, sessions, dbPath, logBuf := newHardeningTestServer(t, nil)
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

		dr, wf, err := srv.ensureDraft(context.Background(), user)
		if err != nil {
			t.Fatal(err)
		}
		wantPending, err := json.Marshal(pendingCoachState{
			NodeID:         wf.RootID,
			SourceRevision: dr.Revision,
			Proposal:       coach.Proposal{Before: wf.Nodes[wf.RootID], After: wf.Nodes[wf.RootID], Notes: []string{"keep on 500"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := database.ForUser(user.ID).SetPendingCoach(context.Background(), wantPending); err != nil {
			t.Fatal(err)
		}

		// Fail ONLY revision-bumping SaveDraft updates so a premature SetPendingCoach(nil)
		// before SaveDraft would succeed and corrupt state.
		execSQLiteAdmin(t, dbPath, `CREATE TRIGGER fail_draft_save BEFORE UPDATE ON workflow_drafts WHEN NEW.draft_revision != OLD.draft_revision BEGIN SELECT RAISE(ABORT, 'simulated template load failure'); END;`)
		defer execSQLiteAdmin(t, dbPath, `DROP TRIGGER IF EXISTS fail_draft_save;`)

		rec := postHardeningForm(srv, "/templates/load", cookie, csrfTok, url.Values{
			"template":       {"it_ops"},
			"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		}, false)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 Internal Server Error, got %d", rec.Code)
		}
		if !strings.Contains(logBuf.String(), "simulated template load failure") {
			t.Fatalf("expected underlying DB error to be logged, got logs: %s", logBuf.String())
		}

		after, err := database.ForUser(user.ID).Draft(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if string(after.PendingCoachJSON) != string(wantPending) {
			t.Fatalf("pending coach proposal was discarded on 500 save failure: got %q, want %q", string(after.PendingCoachJSON), string(wantPending))
		}
	})

	t.Run("success_clears_pending_coach", func(t *testing.T) {
		srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

		dr, wf, err := srv.ensureDraft(context.Background(), user)
		if err != nil {
			t.Fatal(err)
		}
		pending, err := json.Marshal(pendingCoachState{
			NodeID:         wf.RootID,
			SourceRevision: dr.Revision,
			Proposal:       coach.Proposal{Before: wf.Nodes[wf.RootID], After: wf.Nodes[wf.RootID]},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := database.ForUser(user.ID).SetPendingCoach(context.Background(), pending); err != nil {
			t.Fatal(err)
		}

		rec := postHardeningForm(srv, "/templates/load", cookie, csrfTok, url.Values{
			"template":       {"it_ops"},
			"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		}, false)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("expected 303 See Other, got %d", rec.Code)
		}

		after, err := database.ForUser(user.ID).Draft(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(after.PendingCoachJSON) != 0 {
			t.Fatalf("expected pending coach proposal cleared after successful template load, got %q", string(after.PendingCoachJSON))
		}
	})
}

func TestHardeningWorkflowRevertErrorsAndLogging(t *testing.T) {
	srv, database, sessions, dbPath, logBuf := newHardeningTestServer(t, nil)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

	dr, _, err := srv.ensureDraft(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	v1, err := database.ForUser(user.ID).PublishDraft(context.Background(), dr.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.ForUser(user.ID).PublishDraft(context.Background(), dr.Revision); err != nil {
		t.Fatal(err)
	}

	// 1. Missing version -> 404 Not Found.
	logBuf.Reset()
	recNotFound := postHardeningForm(srv, "/workflow/revert", cookie, csrfTok, url.Values{
		"version_id": {"999999"},
	}, false)
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown version, got %d", recNotFound.Code)
	}

	// 2. Genuine storage failure -> 500 Internal Server Error + logged.
	logBuf.Reset()
	execSQLiteAdmin(t, dbPath, `CREATE TRIGGER fail_version_revert BEFORE UPDATE ON workflow_versions BEGIN SELECT RAISE(ABORT, 'simulated revert storage failure'); END;`)
	defer execSQLiteAdmin(t, dbPath, `DROP TRIGGER IF EXISTS fail_version_revert;`)

	recErr := postHardeningForm(srv, "/workflow/revert", cookie, csrfTok, url.Values{
		"version_id": {strconv.FormatInt(v1.ID, 10)},
	}, false)
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on storage failure during revert, got %d", recErr.Code)
	}
	if !strings.Contains(logBuf.String(), "simulated revert storage failure") {
		t.Fatalf("expected underlying DB error logged on revert failure, got: %s", logBuf.String())
	}
}

func TestHardeningIntegrationToggleAndDeleteErrorsAndLogging(t *testing.T) {
	srv, database, sessions, dbPath, logBuf := newHardeningTestServer(t, nil)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)

	activeConn, err := repo.CreateConnection(context.Background(), db.CreateConnectionInput{
		Provider:          "slack",
		Name:              "Alerts Slack",
		ConfigJSON:        []byte(`{"origin":"https://hooks.slack.com"}`),
		SecretsCiphertext: []byte("ct"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pausedConn, err := repo.CreateConnection(context.Background(), db.CreateConnectionInput{
		Provider:          "slack",
		Name:              "Paused Slack",
		ConfigJSON:        []byte(`{"origin":"https://hooks.slack.com"}`),
		SecretsCiphertext: []byte("ct"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetConnectionStatus(context.Background(), pausedConn.ID, db.ConnPaused, false); err != nil {
		t.Fatal(err)
	}

	// 1. Missing IDs -> 404.
	if rec := postHardeningForm(srv, "/integrations/conn_missing/toggle", cookie, csrfTok, nil, false); rec.Code != http.StatusNotFound {
		t.Fatalf("toggle missing conn: expected 404, got %d", rec.Code)
	}
	if rec := postHardeningForm(srv, "/integrations/conn_missing/delete", cookie, csrfTok, nil, false); rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing conn: expected 404, got %d", rec.Code)
	}

	// 2. Storage failure during pause toggle -> 500 + logged.
	execSQLiteAdmin(t, dbPath, `CREATE TRIGGER fail_conn_update BEFORE UPDATE ON integration_connections BEGIN SELECT RAISE(ABORT, 'simulated conn storage failure'); END;`)

	logBuf.Reset()
	recPause := postHardeningForm(srv, "/integrations/"+activeConn.ID+"/toggle", cookie, csrfTok, nil, false)
	if recPause.Code != http.StatusInternalServerError {
		t.Fatalf("toggle pause storage failure: expected 500, got %d", recPause.Code)
	}
	if !strings.Contains(logBuf.String(), "simulated conn storage failure") {
		t.Fatalf("toggle pause: expected DB error logged, got: %s", logBuf.String())
	}

	// 3. Storage failure during resume toggle -> 500 + logged.
	logBuf.Reset()
	recResume := postHardeningForm(srv, "/integrations/"+pausedConn.ID+"/toggle", cookie, csrfTok, nil, false)
	if recResume.Code != http.StatusInternalServerError {
		t.Fatalf("toggle resume storage failure: expected 500, got %d", recResume.Code)
	}
	if !strings.Contains(logBuf.String(), "simulated conn storage failure") {
		t.Fatalf("toggle resume: expected DB error logged, got: %s", logBuf.String())
	}

	// 4. Storage failure during delete -> 500 + logged.
	logBuf.Reset()
	recDel := postHardeningForm(srv, "/integrations/"+activeConn.ID+"/delete", cookie, csrfTok, nil, false)
	if recDel.Code != http.StatusInternalServerError {
		t.Fatalf("delete storage failure: expected 500, got %d", recDel.Code)
	}
	if !strings.Contains(logBuf.String(), "simulated conn storage failure") {
		t.Fatalf("delete: expected DB error logged, got: %s", logBuf.String())
	}

	execSQLiteAdmin(t, dbPath, `DROP TRIGGER IF EXISTS fail_conn_update;`)

	// 5. Storage failure during initial GetConnection (closed DB) -> 500 + logged (not 404).
	sess := db.Session{UserID: user.ID, TokenHash: []byte("0123456789abcdef")}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request, db.User, db.Session)
		path string
	}{
		{"toggle", srv.handleIntegrationToggle, "/integrations/" + activeConn.ID + "/toggle"},
		{"delete", srv.handleIntegrationDelete, "/integrations/" + activeConn.ID + "/delete"},
		{"update", srv.handleIntegrationUpdate, "/integrations/" + activeConn.ID + "/update"},
		{"test", srv.handleIntegrationTest, "/integrations/" + activeConn.ID + "/test"},
	} {
		t.Run("get_conn_db_closed_"+tc.name, func(t *testing.T) {
			logBuf.Reset()
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			req.SetPathValue("id", activeConn.ID)
			rec := httptest.NewRecorder()
			tc.fn(rec, req, user, sess)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s on closed DB: expected 500, got %d", tc.name, rec.Code)
			}
			if !strings.Contains(logBuf.String(), "database is closed") {
				t.Fatalf("%s on closed DB: expected underlying DB error logged, got: %s", tc.name, logBuf.String())
			}
		})
	}
}

func TestHardeningActivityCorrectErrorsAndLogging(t *testing.T) {
	t.Run("revision_conflict_409", func(t *testing.T) {
		srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
		user, _, _ := seedLoggedInUser(t, database, sessions, false)
		sess := db.Session{UserID: user.ID, TokenHash: []byte("0123456789abcdef")}

		dr, wf, err := srv.ensureDraft(context.Background(), user)
		if err != nil {
			t.Fatal(err)
		}
		origBytes, err := ir.Marshal(wf)
		if err != nil {
			t.Fatal(err)
		}

		repo := database.ForUser(user.ID)
		form := url.Values{
			"sender": {"billing@vendor.example"},
			"folder": {"Receipts & Bills"},
		}
		req := httptest.NewRequest(http.MethodPost, "/activity/correct", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()

		srv.handleActivityCorrectWithSave(rec, req, user, sess, func(ctx context.Context, expectedRevision int64, irJSON []byte, summary string) (int64, error) {
			// Simulate concurrent tab bumping revision before our SaveDraft runs.
			if _, bumpErr := repo.SaveDraft(ctx, dr.Revision, origBytes, "Concurrent edit"); bumpErr != nil {
				return 0, bumpErr
			}
			return repo.SaveDraft(ctx, expectedRevision, irJSON, summary)
		})
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict on draft revision conflict, got %d (body=%q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("storage_error_500_logged", func(t *testing.T) {
		srv, database, sessions, dbPath, logBuf := newHardeningTestServer(t, nil)
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

		if _, _, err := srv.ensureDraft(context.Background(), user); err != nil {
			t.Fatal(err)
		}

		execSQLiteAdmin(t, dbPath, `CREATE TRIGGER fail_activity_draft_save BEFORE UPDATE ON workflow_drafts BEGIN SELECT RAISE(ABORT, 'simulated activity save failure'); END;`)
		defer execSQLiteAdmin(t, dbPath, `DROP TRIGGER IF EXISTS fail_activity_draft_save;`)

		logBuf.Reset()
		rec := postHardeningForm(srv, "/activity/correct", cookie, csrfTok, url.Values{
			"sender": {"billing@vendor.example"},
			"folder": {"Receipts & Bills"},
		}, false)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 Internal Server Error on DB failure, got %d (location=%q)", rec.Code, rec.Header().Get("Location"))
		}
		if !strings.Contains(logBuf.String(), "simulated activity save failure") {
			t.Fatalf("expected DB error logged on activity correction failure, got: %s", logBuf.String())
		}
	})
}

type echoAssistantCoach struct {
	stubCoach
}

func (echoAssistantCoach) BuildRuleTurn(_ context.Context, _ string, req coach.AssistantRequest) (*coach.AssistantResponse, error) {
	return &coach.AssistantResponse{
		Status: coach.AssistantStatusClarification,
		Reply:  "reply for: " + req.Message,
		Questions: []coach.AssistantQuestion{
			{ID: "q1", Prompt: "Anything else?"},
		},
	}, nil
}

func TestHardeningAssistantHistoryBounded(t *testing.T) {
	srv, database, sessions, _, _ := newHardeningTestServer(t, echoAssistantCoach{})
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

	if _, _, err := srv.ensureDraft(context.Background(), user); err != nil {
		t.Fatal(err)
	}

	const exchanges = 15 // 30 turns if unbounded; bound should keep last 20 turns (10 exchanges).
	for i := 1; i <= exchanges; i++ {
		rec := postHardeningForm(srv, "/assistant/message", cookie, csrfTok, url.Values{
			"prompt": {fmt.Sprintf("prompt %d", i)},
		}, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("exchange %d: expected 200, got %d", i, rec.Code)
		}
		dr, err := database.ForUser(user.ID).Draft(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		st := decodeAssistantState(dr.AssistantStateJSON)
		if len(st.Turns) > 20 {
			t.Fatalf("exchange %d: persisted turns grew to %d (must be bounded to <= 20)", i, len(st.Turns))
		}
	}

	dr, err := database.ForUser(user.ID).Draft(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var raw persistedAssistantState
	if err := json.Unmarshal(dr.AssistantStateJSON, &raw); err != nil {
		t.Fatalf("unmarshal assistant_state_json: %v", err)
	}
	if len(raw.Turns) != 20 {
		t.Fatalf("expected 20 persisted turns after %d exchanges, got %d", exchanges, len(raw.Turns))
	}
	if raw.Turns[0].Role != "user" || raw.Turns[0].Content != "prompt 6" {
		t.Fatalf("expected oldest retained turn to be prompt 6, got %+v", raw.Turns[0])
	}
	if raw.Turns[19].Role != "assistant" ||
		!strings.HasPrefix(raw.Turns[19].Content, "reply for: prompt 15") ||
		!strings.Contains(raw.Turns[19].Content, "Anything else?") {
		t.Fatalf("expected newest retained turn to include reply for prompt 15 and its question, got %+v", raw.Turns[19])
	}

	// Decoding pre-existing oversized history must also bound to the last 20 turns.
	oversized := persistedAssistantState{Turns: make([]coach.AssistantTurn, 0, 50)}
	for i := 1; i <= 25; i++ {
		oversized.Turns = append(oversized.Turns,
			coach.AssistantTurn{Role: "user", Content: fmt.Sprintf("old %d", i)},
			coach.AssistantTurn{Role: "assistant", Content: fmt.Sprintf("old reply %d", i)},
		)
	}
	oversizedBytes, err := json.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	decoded := decodeAssistantState(oversizedBytes)
	if len(decoded.Turns) != 20 {
		t.Fatalf("decodeAssistantState expected 20 turns, got %d", len(decoded.Turns))
	}
	if decoded.Turns[0].Content != "old 16" || decoded.Turns[19].Content != "old reply 25" {
		t.Fatalf("unexpected decoded turn window: first=%+v last=%+v", decoded.Turns[0], decoded.Turns[19])
	}
}

func TestHardeningTestbenchCustomDropPrunesEvictedLandings(t *testing.T) {
	srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

	if _, _, err := srv.ensureDraft(context.Background(), user); err != nil {
		t.Fatal(err)
	}

	// Seed a full deck of coach.MaxSampleEmails entries, each with a recorded landing.
	seed := storedDeckState{
		Emails:   make([]coach.SampleEmail, 0, coach.MaxSampleEmails),
		Landings: make(map[string]string, coach.MaxSampleEmails),
	}
	for i := 1; i <= coach.MaxSampleEmails; i++ {
		id := fmt.Sprintf("sample_%02d", i)
		seed.Emails = append(seed.Emails, coach.SampleEmail{
			ID:        id,
			FromEmail: fmt.Sprintf("sender%d@example.com", i),
			Subject:   fmt.Sprintf("Sample %d", i),
		})
		seed.Landings[id] = "Receipts & Bills"
	}
	seedBytes, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ForUser(user.ID).SetDraftDeck(context.Background(), seedBytes); err != nil {
		t.Fatal(err)
	}

	// Drop 3 custom emails, which must evict sample_10, sample_11, sample_12.
	for i := 1; i <= 3; i++ {
		rec := postHardeningForm(srv, "/test/drop", cookie, csrfTok, url.Values{
			"mode":       {"custom"},
			"from_email": {fmt.Sprintf("custom%d@example.com", i)},
			"subject":    {fmt.Sprintf("Custom %d", i)},
			"body":       {"Custom drop body"},
		}, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("custom drop %d: expected 200, got %d", i, rec.Code)
		}
	}

	dr, err := database.ForUser(user.ID).Draft(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := decodeDeckState(dr.DeckJSON)
	if len(got.Emails) != coach.MaxSampleEmails {
		t.Fatalf("expected %d emails in deck, got %d", coach.MaxSampleEmails, len(got.Emails))
	}
	if len(got.Landings) != coach.MaxSampleEmails {
		t.Fatalf("expected %d landings matching deck size (no stale evicted IDs), got %d: %+v", coach.MaxSampleEmails, len(got.Landings), got.Landings)
	}

	activeIDs := make(map[string]bool, len(got.Emails))
	for _, em := range got.Emails {
		activeIDs[em.ID] = true
	}
	for id := range got.Landings {
		if !activeIDs[id] {
			t.Fatalf("stale landing retained for evicted sample ID %q", id)
		}
	}
	for _, evicted := range []string{"sample_10", "sample_11", "sample_12"} {
		if _, exists := got.Landings[evicted]; exists {
			t.Fatalf("evicted sample %q still present in landings", evicted)
		}
	}

	// Board view model bin counts must sum to the remaining deck landings only (12, not 15).
	vmReq := httptest.NewRequest(http.MethodGet, "/", nil)
	vmSess := db.Session{UserID: user.ID, TokenHash: []byte("0123456789abcdef")}
	vm, err := srv.buildBoardViewModel(context.Background(), vmReq, user, vmSess, boardRenderOpts{})
	if err != nil {
		t.Fatalf("buildBoardViewModel failed: %v", err)
	}
	totalBinCount := 0
	for _, b := range vm.Bins {
		totalBinCount += b.Count
	}
	if totalBinCount != coach.MaxSampleEmails {
		t.Fatalf("expected board bin count total %d (no phantom evicted landings), got %d", coach.MaxSampleEmails, totalBinCount)
	}
}

func TestHardeningMiddlewarePanicLogsStackTrace(t *testing.T) {
	srv, _, _, _, logBuf := newHardeningTestServer(t, nil)

	panicking := srv.withSecurityAndRecovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("hardening-panic-sentinel")
	}))

	req := httptest.NewRequest(http.MethodGet, "/panic-check", nil)
	rec := httptest.NewRecorder()
	panicking.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on recovered panic, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "goroutine") || strings.Contains(rec.Body.String(), "hardening-panic-sentinel") {
		t.Fatalf("panic details must not leak to HTTP response body: %q", rec.Body.String())
	}

	logs := logBuf.String()
	for _, want := range []string{
		"web: recovered panic",
		"hardening-panic-sentinel",
		"stack=",
		"goroutine ",
		"TestHardeningMiddlewarePanicLogsStackTrace",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected recovered panic log to contain %q, got:\n%s", want, logs)
		}
	}
}

func TestHardeningTemplatesRenderBlockLogsErrors(t *testing.T) {
	t.Run("execution_error_logged_via_default_logger", func(t *testing.T) {
		logBuf := &hardeningLogBuffer{}
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(prev) })

		tmpl := template.Must(template.New("base").Parse(`{{define "broken"}}{{.MissingField.Sub}}{{end}}`))
		ts := &templateSet{
			pages: map[string]*template.Template{
				"broken.html": tmpl,
			},
		}

		rec := httptest.NewRecorder()
		ts.renderBlock(rec, http.StatusOK, "broken.html", "broken", struct{}{})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on template execution error, got %d", rec.Code)
		}

		logs := logBuf.String()
		for _, want := range []string{"broken.html", "broken", "MissingField"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("expected template execution error log to contain %q, got:\n%s", want, logs)
			}
		}
	})

	t.Run("unknown_page_logged", func(t *testing.T) {
		logBuf := &hardeningLogBuffer{}
		ts := &templateSet{
			pages:  map[string]*template.Template{},
			logger: slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		}
		rec := httptest.NewRecorder()
		ts.renderBlock(rec, http.StatusOK, "missing.html", "base", nil)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on unknown template page, got %d", rec.Code)
		}
		logs := logBuf.String()
		if !strings.Contains(logs, "missing.html") || !strings.Contains(logs, "base") {
			t.Fatalf("expected unknown template page error logged, got:\n%s", logs)
		}
	})
}

func TestHardeningEditorRefreshPreservesSubmittedRevision(t *testing.T) {
	t.Run("jira_refresh_preserves_stale_revision", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev1 := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{"project_key": "ZAM", "issue_type": "Task"})

		// Tab 2 saves rev 2 on the same integration node.
		tab2Save := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":    {strconv.FormatInt(rev1, 10)},
			"title":             {"Tab 2 Saved Title"},
			"connection_id":     {conn.ID},
			"title_template":    {"{{subject}}"},
			"message_template":  {"{{body_preview}}"},
			"param_project_key": {"ZAM"},
			"param_issue_type":  {"Task"},
		}, true)
		if tab2Save.Code != http.StatusOK {
			t.Fatalf("tab 2 save status = %d, want 200 (body=%.300s)", tab2Save.Code, tab2Save.Body.String())
		}
		dr2, err := database.ForUser(user.ID).Draft(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if dr2.Revision != rev1+1 {
			t.Fatalf("expected rev %d after tab 2 save, got %d", rev1+1, dr2.Revision)
		}

		// Tab 1 (still on rev1) clicks Load Jira options (jira_refresh=1) with stale unsaved title.
		refreshRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":    {strconv.FormatInt(rev1, 10)},
			"jira_refresh":      {"1"},
			"title":             {"Tab 1 Stale Title"},
			"connection_id":     {conn.ID},
			"title_template":    {"Stale {{subject}}"},
			"message_template":  {"{{body_preview}}"},
			"param_project_key": {"ZAM"},
			"param_issue_type":  {"Task"},
		}, false)
		if refreshRec.Code != http.StatusOK {
			t.Fatalf("tab 1 jira_refresh status = %d, want 200", refreshRec.Code)
		}

		doc := parseHTMLDoc(t, refreshRec.Body.String())
		card := elementByID(doc, "node-n_int")
		if card == nil {
			t.Fatal("missing #node-n_int in jira_refresh response")
		}
		editorForm := findElement(card, func(n *html.Node) bool {
			action, _ := htmlAttr(n, "action")
			return n.Data == "form" && action == "/draft/nodes/n_int"
		})
		if editorForm == nil {
			t.Fatal("missing editor form inside #node-n_int")
		}
		revInputs := findControlsByName(editorForm, "draft_revision")
		if len(revInputs) != 1 {
			t.Fatalf("expected 1 draft_revision input in editor form, got %d", len(revInputs))
		}
		renderedRev, _ := htmlAttr(revInputs[0], "value")
		if hasControlWithValue(editorForm, "title", "Tab 1 Stale Title") && renderedRev == strconv.FormatInt(dr2.Revision, 10) {
			t.Fatalf("C-186 violation: stale form values paired with latest DB draft_revision=%s", renderedRev)
		}
		if renderedRev != strconv.FormatInt(rev1, 10) {
			t.Fatalf("expected refreshed form to preserve submitted draft_revision=%d, got %q", rev1, renderedRev)
		}

		// Subsequent Save using the rendered draft_revision MUST fail with 409 Conflict instead of overwriting Tab 2.
		staleSave := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":    {renderedRev},
			"title":             {"Tab 1 Stale Title"},
			"connection_id":     {conn.ID},
			"title_template":    {"Stale {{subject}}"},
			"message_template":  {"{{body_preview}}"},
			"param_project_key": {"ZAM"},
			"param_issue_type":  {"Task"},
		}, true)
		if staleSave.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict on subsequent save from stale refreshed form, got %d", staleSave.Code)
		}
		drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
		wfAfter, _ := ir.Parse(drAfter.IRJSON)
		if wfAfter.Nodes["n_int"].Title != "Tab 2 Saved Title" {
			t.Fatalf("Tab 2 title was overwritten: got %q, want %q", wfAfter.Nodes["n_int"].Title, "Tab 2 Saved Title")
		}
	})

	t.Run("validation_422_preserves_stale_revision", func(t *testing.T) {
		srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
		dr1, _, err := srv.ensureDraft(context.Background(), user)
		if err != nil {
			t.Fatal(err)
		}

		// Tab 2 updates n_boss (rev1 -> rev2).
		tab2Rec := postHardeningForm(srv, "/draft/nodes/n_boss", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
			"title":          {"Tab 2 Boss Title"},
			"field":          {"from"},
			"value":          {"ceo@example.com"},
		}, true)
		if tab2Rec.Code != http.StatusOK {
			t.Fatalf("tab 2 save failed: %d", tab2Rec.Code)
		}
		dr2, _ := database.ForUser(user.ID).Draft(context.Background())

		// Tab 1 (still on rev1) submits invalid regex -> 422.
		badRec := postHardeningForm(srv, "/draft/nodes/n_boss", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
			"title":          {"Tab 1 Stale Boss"},
			"field":          {"subject_regex"},
			"value":          {"[unclosed"},
		}, true)
		if badRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 on invalid regex, got %d", badRec.Code)
		}

		doc := parseHTMLDoc(t, badRec.Body.String())
		card := elementByID(doc, "node-n_boss")
		if card == nil {
			t.Fatal("missing #node-n_boss in 422 response")
		}
		editorForm := findElement(card, func(n *html.Node) bool {
			action, _ := htmlAttr(n, "action")
			return n.Data == "form" && action == "/draft/nodes/n_boss"
		})
		revInputs := findControlsByName(editorForm, "draft_revision")
		if len(revInputs) != 1 {
			t.Fatalf("expected 1 draft_revision input, got %d", len(revInputs))
		}
		renderedRev, _ := htmlAttr(revInputs[0], "value")
		if renderedRev == strconv.FormatInt(dr2.Revision, 10) {
			t.Fatalf("C-186 violation: 422 re-render paired stale form values with latest DB draft_revision=%s", renderedRev)
		}
		if renderedRev != strconv.FormatInt(dr1.Revision, 10) {
			t.Fatalf("expected 422 form to keep submitted draft_revision=%d, got %q", dr1.Revision, renderedRev)
		}

		// Fixing the regex and submitting using the rendered revision MUST hit 409 Conflict.
		retryRec := postHardeningForm(srv, "/draft/nodes/n_boss", cookie, csrfTok, url.Values{
			"draft_revision": {renderedRev},
			"title":          {"Tab 1 Stale Boss"},
			"field":          {"subject_regex"},
			"value":          {"^Urgent:"},
		}, true)
		if retryRec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict on save after stale 422, got %d", retryRec.Code)
		}
		drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
		wfAfter, _ := ir.Parse(drAfter.IRJSON)
		if wfAfter.Nodes["n_boss"].Title != "Tab 2 Boss Title" {
			t.Fatalf("Tab 2 title overwritten: got %q, want %q", wfAfter.Nodes["n_boss"].Title, "Tab 2 Boss Title")
		}
	})
}

func TestHardeningActionBranchOccupiedErrorAttachesToPlacement(t *testing.T) {
	srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	dr1, _, err := srv.ensureDraft(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}

	insRec := postHardeningForm(srv, "/draft/nodes/n_act_boss/insert-before", cookie, csrfTok, url.Values{
		"kind":           {"action"},
		"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
	}, true)
	if insRec.Code != http.StatusOK {
		t.Fatalf("insert-before action failed: %d", insRec.Code)
	}
	reNode := regexp.MustCompile(`id="node-(n_[0-9a-f]+)"`)
	m := reNode.FindStringSubmatch(insRec.Body.String())
	if len(m) != 2 {
		t.Fatal("could not locate inserted action node ID")
	}
	modID := m[1]

	dr2, _ := database.ForUser(user.ID).Draft(context.Background())
	badRec := postHardeningForm(srv, "/draft/nodes/"+modID, cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr2.Revision, 10)},
		"title":          {"Archive Boss Mail"},
		"placement":      {"archive"},
	}, true)
	if badRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on branch-occupied action update, got %d", badRec.Code)
	}
	body := badRec.Body.String()
	if strings.Contains(body, "ir: lane already leads to a node") {
		t.Fatalf("C-183 violation: raw ir error leaked into rendered HTML")
	}

	doc := parseHTMLDoc(t, body)
	assertNoDanglingAriaErrorMessage(t, doc, "action branch occupied 422")

	if titleErr := elementByID(doc, "err-title-"+modID); titleErr != nil {
		t.Fatalf("C-183 violation: branch-occupied error attached to Title field (#err-title-%s): %q", modID, nodeText(titleErr))
	}
	titleInput := elementByID(doc, "title-"+modID)
	if titleInput != nil && hasAttr(titleInput, "aria-invalid") {
		t.Fatalf("C-183 violation: title input must not be marked aria-invalid for placement/branch error")
	}

	placeErr := elementByID(doc, "err-place-"+modID)
	if placeErr == nil {
		t.Fatalf("expected placement field error #err-place-%s", modID)
	}
	if !strings.Contains(strings.ToLower(nodeText(placeErr)), "delete the steps after") {
		t.Fatalf("expected clear copy on #err-place-%s, got %q", modID, nodeText(placeErr))
	}
	placeSelect := elementByID(doc, "place-"+modID)
	if placeSelect == nil {
		t.Fatalf("missing #place-%s select", modID)
	}
	if inv, _ := htmlAttr(placeSelect, "aria-invalid"); inv != "true" {
		t.Fatalf("expected aria-invalid=true on #place-%s, got %q", modID, inv)
	}
	if errRef, _ := htmlAttr(placeSelect, "aria-errormessage"); errRef != "err-place-"+modID {
		t.Fatalf("expected aria-errormessage=err-place-%s, got %q", modID, errRef)
	}
}

type multiProposalCoach struct {
	stubCoach
	mu          sync.Mutex
	seenHistory [][]coach.AssistantTurn
}

func (m *multiProposalCoach) BuildRuleTurn(_ context.Context, _ string, req coach.AssistantRequest) (*coach.AssistantResponse, error) {
	m.mu.Lock()
	histCopy := make([]coach.AssistantTurn, len(req.History))
	copy(histCopy, req.History)
	m.seenHistory = append(m.seenHistory, histCopy)
	m.mu.Unlock()

	switch {
	case strings.Contains(req.Message, "clarify"):
		return &coach.AssistantResponse{
			Status: coach.AssistantStatusClarification,
			Reply:  "Need one quick detail.",
			Questions: []coach.AssistantQuestion{
				{
					ID:           "q1",
					Prompt:       "Which folder should receipts use?",
					QuickReplies: []string{"Receipts", "Finance"},
				},
			},
		}, nil
	case strings.Contains(req.Message, "proposal B"):
		return &coach.AssistantResponse{
			Status: coach.AssistantStatusReady,
			Reply:  "Built proposal B.",
			Proposal: &coach.AssistantSubtree{
				Mode:      "top",
				SubRootID: "ast_b_rule",
				Summary:   "Move Vendor B emails to VendorB",
				Nodes: map[ir.NodeID]*ir.Node{
					"ast_b_rule": {
						ID: "ast_b_rule", Type: ir.TypeRule, Title: "From Vendor B",
						Rule: &ir.Rule{Field: ir.FieldFrom, Value: "vendorb@example.com", YesNextID: "ast_b_act"},
					},
					"ast_b_act": {
						ID: "ast_b_act", Type: ir.TypeAction, Title: "File Vendor B",
						Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "VendorB"},
					},
				},
			},
		}, nil
	default:
		return &coach.AssistantResponse{
			Status: coach.AssistantStatusReady,
			Reply:  "Built proposal A.",
			Proposal: &coach.AssistantSubtree{
				Mode:      "top",
				SubRootID: "ast_a_rule",
				Summary:   "Move Vendor A emails to VendorA",
				Nodes: map[ir.NodeID]*ir.Node{
					"ast_a_rule": {
						ID: "ast_a_rule", Type: ir.TypeRule, Title: "From Vendor A",
						Rule: &ir.Rule{Field: ir.FieldFrom, Value: "vendora@example.com", YesNextID: "ast_a_act"},
					},
					"ast_a_act": {
						ID: "ast_a_act", Type: ir.TypeAction, Title: "File Vendor A",
						Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "VendorA"},
					},
				},
			},
		}, nil
	}
}

func extractProposalID(t *testing.T, htmlBody string) string {
	t.Helper()
	doc := parseHTMLDoc(t, htmlBody)
	applyForm := findElement(doc, func(n *html.Node) bool {
		action, _ := htmlAttr(n, "action")
		return n.Data == "form" && action == "/assistant/apply"
	})
	if applyForm == nil {
		t.Fatalf("missing /assistant/apply form in HTML")
	}
	inputs := findControlsByName(applyForm, "proposal_id")
	if len(inputs) != 1 {
		t.Fatalf("expected 1 hidden proposal_id input in /assistant/apply form, got %d", len(inputs))
	}
	val, _ := htmlAttr(inputs[0], "value")
	if strings.TrimSpace(val) == "" {
		t.Fatalf("expected non-empty proposal_id value")
	}
	return val
}

func TestHardeningAssistantApplyProposalIDConflict(t *testing.T) {
	mc := &multiProposalCoach{}
	srv, database, sessions, _, _ := newHardeningTestServer(t, mc)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	dr1, _, err := srv.ensureDraft(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}

	// Tab 1 gets Proposal A at draft_revision=1.
	recA := postHardeningForm(srv, "/assistant/message", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
		"prompt":         {"Build proposal A"},
	}, true)
	if recA.Code != http.StatusOK {
		t.Fatalf("proposal A message failed: %d", recA.Code)
	}
	idA := extractProposalID(t, recA.Body.String())

	// Tab 2 generates Proposal B at the SAME draft_revision=1.
	recB := postHardeningForm(srv, "/assistant/message", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
		"prompt":         {"Build proposal B"},
	}, true)
	if recB.Code != http.StatusOK {
		t.Fatalf("proposal B message failed: %d", recB.Code)
	}
	idB := extractProposalID(t, recB.Body.String())
	if idA == idB {
		t.Fatalf("distinct proposals must have distinct proposal_ids: both=%q", idA)
	}

	// Tab 1 clicks Apply with stale proposal_id=idA (even though draft_revision still matches!).
	staleApply := postHardeningForm(srv, "/assistant/apply", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
		"proposal_id":    {idA},
		"mode":           {"top"},
	}, true)
	if staleApply.Code != http.StatusConflict {
		t.Fatalf("C-187 violation: expected 409 Conflict applying stale proposal_id, got %d", staleApply.Code)
	}
	staleBody := staleApply.Body.String()
	if !strings.Contains(staleBody, "Move Vendor B emails to VendorB") {
		t.Fatalf("expected 409 response to re-render current Proposal B")
	}
	if gotID := extractProposalID(t, staleBody); gotID != idB {
		t.Fatalf("expected 409 response to render current proposal_id=%q, got %q", idB, gotID)
	}
	if !strings.Contains(strings.ToLower(staleBody), "newer") {
		t.Fatalf("expected clear conflict notice mentioning newer proposal in 409 response")
	}

	// Draft MUST remain unchanged at dr1.Revision (neither A nor B applied).
	drCheck, _ := database.ForUser(user.ID).Draft(context.Background())
	if drCheck.Revision != dr1.Revision {
		t.Fatalf("stale proposal apply must not mutate draft: rev=%d, want %d", drCheck.Revision, dr1.Revision)
	}

	// Missing proposal_id MUST also be rejected with 409 Conflict.
	missingApply := postHardeningForm(srv, "/assistant/apply", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
		"mode":           {"top"},
	}, true)
	if missingApply.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when proposal_id is missing, got %d", missingApply.Code)
	}

	// Applying with current proposal_id=idB succeeds and splices Proposal B.
	okApply := postHardeningForm(srv, "/assistant/apply", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
		"proposal_id":    {idB},
		"mode":           {"top"},
	}, true)
	if okApply.Code != http.StatusOK {
		t.Fatalf("apply with current proposal_id failed: %d", okApply.Code)
	}
	if !strings.Contains(okApply.Body.String(), "From Vendor B") {
		t.Fatalf("expected Proposal B spliced into board")
	}
}

func TestHardeningAssistantHistoryRetainsQuestionsAndProposalSummary(t *testing.T) {
	mc := &multiProposalCoach{}
	srv, database, sessions, _, _ := newHardeningTestServer(t, mc)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	dr, _, err := srv.ensureDraft(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1: Clarification with question + quick replies.
	t1 := postHardeningForm(srv, "/assistant/message", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"prompt":         {"please clarify receipts rule"},
	}, true)
	if t1.Code != http.StatusOK {
		t.Fatalf("turn 1 failed: %d", t1.Code)
	}

	// Turn 2: User answers -> Proposal A.
	t2 := postHardeningForm(srv, "/assistant/message", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"prompt":         {"Finance please, build proposal A"},
	}, true)
	if t2.Code != http.StatusOK {
		t.Fatalf("turn 2 failed: %d", t2.Code)
	}

	// Turn 3: Follow-up refining Proposal A -> Proposal B.
	t3 := postHardeningForm(srv, "/assistant/message", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"prompt":         {"Switch that to proposal B"},
	}, true)
	if t3.Code != http.StatusOK {
		t.Fatalf("turn 3 failed: %d", t3.Code)
	}

	mc.mu.Lock()
	defer mc.mu.Unlock()
	if len(mc.seenHistory) != 3 {
		t.Fatalf("expected 3 BuildRuleTurn calls, got %d", len(mc.seenHistory))
	}

	// Turn 2 history must include Turn 1's clarifying question and quick replies.
	if len(mc.seenHistory[1]) != 2 {
		t.Fatalf("turn 2 expected 2 history turns, got %d", len(mc.seenHistory[1]))
	}
	t1Assistant := mc.seenHistory[1][1].Content
	for _, want := range []string{"Need one quick detail.", "Which folder should receipts use?", "Receipts", "Finance"} {
		if !strings.Contains(t1Assistant, want) {
			t.Fatalf("C-241 violation: turn 1 assistant history missing %q; got %q", want, t1Assistant)
		}
	}

	// Turn 3 history must include Turn 2's concise proposal summary and steps.
	if len(mc.seenHistory[2]) != 4 {
		t.Fatalf("turn 3 expected 4 history turns, got %d", len(mc.seenHistory[2]))
	}
	t2Assistant := mc.seenHistory[2][3].Content
	for _, want := range []string{"Built proposal A.", "Move Vendor A emails to VendorA", "From Vendor A"} {
		if !strings.Contains(t2Assistant, want) {
			t.Fatalf("C-241 violation: turn 2 assistant history missing %q; got %q", want, t2Assistant)
		}
	}
}

func TestHardeningTestbenchStepReevaluatesOnDraftChange(t *testing.T) {
	srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	dr1, _, err := srv.ensureDraft(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}

	// Seed a deterministic deck with a boss email matching n_boss -> n_act_boss.
	seed := storedDeckState{
		Emails: []coach.SampleEmail{
			{
				ID:        "sample_boss",
				FromName:  "Elena",
				FromEmail: "elena@example.com",
				Subject:   "Quarterly review",
				Body:      "Let's meet tomorrow.",
			},
		},
		Landings: map[string]string{},
	}
	rawSeed, _ := json.Marshal(seed)
	if err := database.ForUser(user.ID).SetDraftDeck(context.Background(), rawSeed); err != nil {
		t.Fatal(err)
	}

	// Step 1 at rev 1 traces boss@example.com -> Inbox.
	step1 := postHardeningForm(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":     {"step"},
		"email_id": {"sample_boss"},
		"step":     {"1"},
	}, true)
	if step1.Code != http.StatusOK {
		t.Fatalf("step 1 failed: %d", step1.Code)
	}
	drAfterStep1, _ := database.ForUser(user.ID).Draft(context.Background())
	deckAfterStep1 := decodeDeckState(drAfterStep1.DeckJSON)
	if deckAfterStep1.LastDrop == nil || deckAfterStep1.LastDrop.Folder != "Inbox" {
		t.Fatalf("expected rev 1 trace to land in Inbox, got %+v", deckAfterStep1.LastDrop)
	}

	// Edit n_act_boss (rev 1 -> rev 2) to move to "Executive VIP" instead of Keep in Inbox.
	updRec := postHardeningForm(srv, "/draft/nodes/n_act_boss", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr1.Revision, 10)},
		"title":          {"File to Executive VIP"},
		"placement":      {"move_folder"},
		"folder":         {"Executive VIP"},
	}, true)
	if updRec.Code != http.StatusOK {
		t.Fatalf("update n_act_boss failed: %d (body=%.300s)", updRec.Code, updRec.Body.String())
	}

	// Click Step next (step=2) AFTER draft changed — MUST re-evaluate against rev 2 instead of replaying obsolete Inbox trace.
	stepAfterEdit := postHardeningForm(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":     {"step"},
		"email_id": {"sample_boss"},
		"step":     {"2"},
	}, true)
	if stepAfterEdit.Code != http.StatusOK {
		t.Fatalf("step after draft edit failed: %d", stepAfterEdit.Code)
	}
	drAfterEdit, _ := database.ForUser(user.ID).Draft(context.Background())
	deckAfterEdit := decodeDeckState(drAfterEdit.DeckJSON)
	if deckAfterEdit.LastDrop == nil {
		t.Fatal("expected LastDrop stored after re-evaluation")
	}
	if deckAfterEdit.LastDrop.Folder != "Executive VIP" {
		t.Fatalf("C-190 violation: step mode replayed obsolete folder %q instead of re-evaluating to %q", deckAfterEdit.LastDrop.Folder, "Executive VIP")
	}
	if !strings.Contains(stepAfterEdit.Body.String(), `data-shown="1"`) {
		t.Fatalf("expected re-evaluated step trace to restart at step 1 (data-shown=\"1\")")
	}
	if !strings.Contains(stepAfterEdit.Body.String(), "Executive VIP") {
		t.Fatalf("expected rendered trace to show updated destination Executive VIP")
	}
}

func TestHardeningActivityDeliveryLoadErrorShowsWarning(t *testing.T) {
	srv, database, sessions, dbPath, logBuf := newHardeningTestServer(t, nil)
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)

	dr, _, err := srv.ensureDraft(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	ver, err := repo.PublishDraft(context.Background(), dr.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.InsertDecision(context.Background(), db.Decision{
		ImmutableMsgID:    "msg-act-1",
		WorkflowVersionID: ver.ID,
		Sender:            "billing@vendor.example",
		Subject:           "Monthly invoice",
		DestinationFolder: "Receipts & Bills",
		DecidedAt:         time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Normal load has no delivery warning banner.
	okReq := httptest.NewRequest(http.MethodGet, "/activity", nil)
	okReq.AddCookie(cookie)
	okRec := httptest.NewRecorder()
	srv.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("normal GET /activity failed: %d", okRec.Code)
	}
	if strings.Contains(strings.ToLower(okRec.Body.String()), "delivery status") {
		t.Fatalf("normal /activity must not display delivery status warning banner")
	}

	// Break integration_deliveries query so ListDeliveriesForDecisions fails.
	execSQLiteAdmin(t, dbPath, `DROP TABLE integration_deliveries;`)
	logBuf.Reset()

	failReq := httptest.NewRequest(http.MethodGet, "/activity", nil)
	failReq.AddCookie(cookie)
	failRec := httptest.NewRecorder()
	srv.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusOK {
		t.Fatalf("expected non-fatal 200 OK when delivery lookup fails, got %d", failRec.Code)
	}
	body := failRec.Body.String()
	if !strings.Contains(body, "Monthly invoice") {
		t.Fatalf("expected decision row preserved when delivery lookup fails")
	}
	if !strings.Contains(body, `class="banner banner--warn"`) || !strings.Contains(strings.ToLower(body), "delivery status") {
		t.Fatalf("C-193 violation: expected non-fatal warning banner about delivery statuses on activity.html")
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "web: list activity deliveries failed") || !strings.Contains(logs, "integration_deliveries") {
		t.Fatalf("expected delivery load error logged, got:\n%s", logs)
	}
}

type noopUserWaker struct{}

func (noopUserWaker) WakeUser(string) {}

func TestHardeningStructuredHTTPAccessLogging(t *testing.T) {
	newLoggedServer := func(t *testing.T, level slog.Level) (*Server, *hardeningLogBuffer) {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "accesslog.db")
		database, err := db.Open(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = database.Close() })

		baseURL, _ := url.Parse("https://mailchute.example.com")
		sessions, err := auth.NewSessionManager(auth.SessionConfig{
			DB:      database,
			BaseURL: baseURL,
			Secret:  []byte("0123456789abcdef0123456789abcdef"),
		})
		if err != nil {
			t.Fatal(err)
		}
		sg := &stubGraph{messages: make(map[string]graph.MessageSummary)}
		subs, err := mailrun.NewSubscriptionManager(mailrun.SubscriptionManagerConfig{
			DB:              database,
			Graph:           sg,
			NotificationURL: "https://hooks.example.com/webhooks/graph",
		})
		if err != nil {
			t.Fatal(err)
		}
		wh, err := mailrun.NewWebhookHandler(mailrun.WebhookConfig{
			TenantID:      "tenant-1",
			Subscriptions: subs,
			Waker:         noopUserWaker{},
		})
		if err != nil {
			t.Fatal(err)
		}

		var buf hardeningLogBuffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level}))
		srv, err := NewServer(Config{
			DB:             database,
			Sessions:       sessions,
			WebhookHandler: wh,
			HooksHost:      "hooks.example.com",
			Logger:         logger,
		})
		if err != nil {
			t.Fatal(err)
		}
		return srv, &buf
	}

	t.Run("info_level_logs_ui_and_hooks_without_secrets_and_skips_health", func(t *testing.T) {
		srv, buf := newLoggedServer(t, slog.LevelInfo)

		// 1. UI request with sensitive query string and headers.
		uiReq := httptest.NewRequest(http.MethodGet, "https://mailchute.example.com/login?err=auth_failed&token=SUPER_SECRET_QTOK", nil)
		uiReq.Host = "mailchute.example.com"
		uiReq.Header.Set("Authorization", "Bearer SUPER_SECRET_BEARER")
		uiReq.Header.Set("Cookie", "__Host-mailchute=SUPER_SECRET_COOKIE")
		uiRec := httptest.NewRecorder()
		srv.ServeHTTP(uiRec, uiReq)
		if uiRec.Code != http.StatusOK {
			t.Fatalf("GET /login status = %d, want 200", uiRec.Code)
		}

		// 2. Hooks request with validationToken query param.
		hooksReq := httptest.NewRequest(http.MethodPost, "https://hooks.example.com/webhooks/graph?validationToken=SUPER_SECRET_VALTOK", nil)
		hooksReq.Host = "hooks.example.com"
		hooksReq.Header.Set("X-Secret-Header", "SUPER_SECRET_HDR")
		hooksRec := httptest.NewRecorder()
		srv.ServeHTTP(hooksRec, hooksReq)
		if hooksRec.Code != http.StatusOK {
			t.Fatalf("POST /webhooks/graph validation handshake status = %d, want 200", hooksRec.Code)
		}

		// 3. Health and readyz probes on both surfaces must NOT log at Info.
		for _, probe := range []struct {
			host string
			path string
		}{
			{"mailchute.example.com", "/health"},
			{"mailchute.example.com", "/readyz"},
			{"hooks.example.com", "/readyz"},
		} {
			req := httptest.NewRequest(http.MethodGet, "https://"+probe.host+probe.path, nil)
			req.Host = probe.host
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s%s status = %d, want 200", probe.host, probe.path, rec.Code)
			}
		}

		rawLogs := buf.String()
		for _, secret := range []string{
			"SUPER_SECRET_QTOK",
			"SUPER_SECRET_BEARER",
			"SUPER_SECRET_COOKIE",
			"SUPER_SECRET_VALTOK",
			"SUPER_SECRET_HDR",
			"auth_failed",
			"validationToken",
		} {
			if strings.Contains(rawLogs, secret) {
				t.Fatalf("C-252 violation: sensitive query/header %q leaked into access log:\n%s", secret, rawLogs)
			}
		}

		records := buf.Records(t)
		var sawUI, sawHooks bool
		for _, rec := range records {
			if rec["msg"] != "http request" {
				continue
			}
			if rec["path"] == "/health" || rec["path"] == "/readyz" {
				t.Fatalf("C-252 violation: health/readyz probe logged at Info level: %v", rec)
			}
			if _, ok := rec["duration_ms"].(float64); !ok {
				t.Fatalf("missing numeric duration_ms field in access log: %v", rec)
			}
			if rec["surface"] == "ui" && rec["method"] == "GET" && rec["path"] == "/login" && rec["status"] == float64(200) && rec["level"] == "INFO" {
				sawUI = true
			}
			if rec["surface"] == "hooks" && rec["method"] == "POST" && rec["path"] == "/webhooks/graph" && rec["status"] == float64(200) && rec["level"] == "INFO" {
				sawHooks = true
			}
		}
		if !sawUI {
			t.Fatalf("expected structured INFO access log for ui GET /login; got records=%v", records)
		}
		if !sawHooks {
			t.Fatalf("expected structured INFO access log for hooks POST /webhooks/graph; got records=%v", records)
		}
	})

	t.Run("debug_level_logs_health_and_readyz_at_debug", func(t *testing.T) {
		srv, buf := newLoggedServer(t, slog.LevelDebug)

		for _, probe := range []struct {
			surface string
			host    string
			path    string
		}{
			{"ui", "mailchute.example.com", "/health"},
			{"ui", "mailchute.example.com", "/readyz"},
			{"hooks", "hooks.example.com", "/readyz"},
		} {
			buf.Reset()
			req := httptest.NewRequest(http.MethodGet, "https://"+probe.host+probe.path, nil)
			req.Host = probe.host
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s%s status = %d, want 200", probe.host, probe.path, rec.Code)
			}
			found := false
			for _, r := range buf.Records(t) {
				if r["msg"] == "http request" &&
					r["level"] == "DEBUG" &&
					r["surface"] == probe.surface &&
					r["method"] == "GET" &&
					r["path"] == probe.path &&
					r["status"] == float64(200) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected DEBUG http request log for %s %s; got %v", probe.surface, probe.path, buf.Records(t))
			}
		}
	})
}

func TestHardeningHelpGuideListsAllFiveCardTypes(t *testing.T) {
	srv, database, sessions, _, _ := newHardeningTestServer(t, nil)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	req := httptest.NewRequest(http.MethodGet, "/help", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /help status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(strings.ToLower(body), "three card types") {
		t.Fatalf("C-110 violation: /help still claims 'three card types'")
	}
	for _, want := range []string{
		"five card types",
		"Rule Check",
		"AI Step",
		"Action",
		"Do All (AND)",
		"Integration",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("C-110 violation: /help missing %q", want)
		}
	}
	for _, jargon := range []string{"noul", "daemon", "regex"} {
		if strings.Contains(strings.ToLower(body), jargon) {
			t.Fatalf("found forbidden technical jargon %q in /help", jargon)
		}
	}
}
