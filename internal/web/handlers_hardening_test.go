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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	if raw.Turns[19].Role != "assistant" || raw.Turns[19].Content != "reply for: prompt 15" {
		t.Fatalf("expected newest retained turn to be reply for prompt 15, got %+v", raw.Turns[19])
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
