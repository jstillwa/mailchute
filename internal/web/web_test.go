package web

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/ir"
	"github.com/jstillwa/mailchute/internal/mailrun"
	webassets "github.com/jstillwa/mailchute/web"
)

type stubCoach struct{}

func (stubCoach) ImproveNode(_ context.Context, _ string, wf *ir.Workflow, nodeID ir.NodeID) (coach.Proposal, error) {
	orig := wf.Nodes[nodeID].Clone()
	after := orig.Clone()
	if after.Decider != nil && after.Decider.Mode == ir.ModeChoice && len(after.Decider.Buckets) > 0 {
		after.Decider.Buckets[0].Description = "Coached concrete description for " + after.Decider.Buckets[0].Name + "."
		after.Decider.Buckets[0].Example = "Coached concrete example for " + after.Decider.Buckets[0].Name + "."
	}
	return coach.Proposal{
		Before: orig,
		After:  after,
		Notes:  []string{"Sharpened bucket criteria."},
	}, nil
}

func (stubCoach) GenerateSampleDeck(_ context.Context, _ string, _ *ir.Workflow) ([]coach.SampleEmail, error) {
	return []coach.SampleEmail{
		{
			ID:          "sample_1",
			FromName:    "Elena Boss",
			FromEmail:   "elena@example.com",
			Subject:     "Urgent review <script>alert(1)</script>",
			Body:        "Please review before 4pm <img src=x onerror=alert(1)>",
			PathLabel:   "Yes",
			ExpectedBin: "Inbox",
		},
		{
			ID:          "sample_2",
			FromName:    "Billing Vendor",
			FromEmail:   "billing@vendor.example",
			Subject:     "Paid invoice #901",
			Body:        "Completed order receipt attached.",
			PathLabel:   "Receipts",
			ExpectedBin: "Receipts & Bills",
		},
	}, nil
}

func (stubCoach) BuildRuleTurn(_ context.Context, _ string, req coach.AssistantRequest) (*coach.AssistantResponse, error) {
	all := strings.ToLower(req.Message)
	for _, t := range req.History {
		all += " " + strings.ToLower(t.Content)
	}
	if strings.Contains(all, "software") && !strings.Contains(all, "top") {
		return &coach.AssistantResponse{
			Status: coach.AssistantStatusClarification,
			Reply:  "Found Software Engineering (5 people).",
			Questions: []coach.AssistantQuestion{
				{ID: "q1", Prompt: "Where should this rule go?", QuickReplies: []string{"At top of tree", "Replace draft"}},
			},
		}, nil
	}
	return &coach.AssistantResponse{
		Status: coach.AssistantStatusReady,
		Reply:  "Built Software Engineering rule.",
		Proposal: &coach.AssistantSubtree{
			Mode:      "top",
			SubRootID: "ast_sw",
			Nodes: map[ir.NodeID]*ir.Node{
				"ast_sw": {
					ID:    "ast_sw",
					Type:  ir.TypeRule,
					Title: "From Software Engineering",
					Rule:  &ir.Rule{Field: ir.FieldFromGroup, Value: "dept:Software Engineering", YesNextID: "ast_keep"},
				},
				"ast_keep": {
					ID:     "ast_keep",
					Type:   ir.TypeAction,
					Title:  "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox, Flag: true},
				},
			},
			Summary: "Software Engineering -> Keep in Inbox",
		},
	}, nil
}

type stubDecider struct {
	calls *int
}

func (d stubDecider) Decide(_ context.Context, req decider.Request) (decider.Response, error) {
	if d.calls != nil {
		*d.calls++
	}
	if req.Question.Mode == ir.ModeYesNo {
		return decider.Response{Probability: 0.2, Confidence: 0.8, Provider: "stub", Model: "stub-1"}, nil
	}
	if req.Question.Mode == ir.ModeScale {
		return decider.Response{Rating: 2, Confidence: 0.9, Provider: "stub", Model: "stub-1"}, nil
	}
	bid := ir.BranchOther
	if len(req.Question.Buckets) > 0 {
		bid = req.Question.Buckets[0].ID
	}
	return decider.Response{
		BucketID:      bid,
		Confidence:    0.92,
		Probabilities: map[string]float64{bid: 0.92},
		Provider:      "stub",
		Model:         "stub-1",
	}, nil
}

type stubGraph struct {
	mu       []string
	messages map[string]graph.MessageSummary
}

func (g *stubGraph) ResolveUser(context.Context, string) (graph.UserProfile, error) {
	return graph.UserProfile{}, nil
}
func (g *stubGraph) CheckGroupMember(context.Context, string, string) (bool, error) {
	return true, nil
}
func (g *stubGraph) WalkFolders(context.Context, string) ([]graph.Folder, error) {
	return []graph.Folder{
		{ID: "fld-inbox", DisplayName: "Inbox", Path: "Inbox"},
		{ID: "fld-rec", DisplayName: "Receipts & Bills", Path: "Receipts & Bills"},
	}, nil
}
func (g *stubGraph) CreateFolder(context.Context, string, string) (graph.Folder, error) {
	return graph.Folder{ID: "fld-new", DisplayName: "New", Path: "New"}, nil
}
func (g *stubGraph) DeltaInbox(context.Context, string, string) (graph.DeltaResult, error) {
	return graph.DeltaResult{}, nil
}
func (g *stubGraph) GetMessage(_ context.Context, _, id string) (graph.MessageSummary, error) {
	if m, ok := g.messages[id]; ok {
		return m, nil
	}
	return graph.MessageSummary{}, &graph.GraphError{Status: 404, Code: "ErrorItemNotFound"}
}
func (g *stubGraph) GetBodyPlainText(context.Context, string, string) (string, error) {
	return "", nil
}
func (g *stubGraph) FindByInternetMessageID(context.Context, string, string) ([]graph.MessageSummary, error) {
	return nil, nil
}
func (g *stubGraph) MoveMessage(_ context.Context, _, id, dest string) (string, error) {
	m := g.messages[id]
	m.ParentFolderID = dest
	g.messages[id] = m
	return id, nil
}
func (g *stubGraph) PatchMessage(_ context.Context, _, id string, p graph.MessagePatch) error {
	m := g.messages[id]
	if p.IsRead != nil {
		m.IsRead = *p.IsRead
	}
	g.messages[id] = m
	return nil
}
func (g *stubGraph) CreateSubscription(context.Context, graph.CreateSubscriptionRequest) (graph.Subscription, error) {
	return graph.Subscription{}, nil
}
func (g *stubGraph) RenewSubscription(context.Context, string, time.Time) (graph.Subscription, error) {
	return graph.Subscription{}, nil
}
func (g *stubGraph) DeleteSubscription(context.Context, string) error { return nil }
func (g *stubGraph) ListSubscriptions(context.Context) ([]graph.Subscription, error) {
	return nil, nil
}
func (g *stubGraph) RBACCanaryCheck(context.Context, []string) error { return nil }
func (g *stubGraph) ListGALUsers(context.Context) ([]graph.GALDirectoryUser, error) {
	return nil, nil
}
func (g *stubGraph) ListGALGroupsWithMembers(context.Context) ([]graph.GALDirectoryGroup, map[string][]string, error) {
	return nil, nil, nil
}

func newTestServer(t *testing.T, devMode bool) (*Server, *db.DB, *auth.SessionManager, *stubGraph) {
	t.Helper()
	database, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "web.db"))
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
	runner, err := mailrun.NewRunner(mailrun.RunnerConfig{DB: database, Graph: sg, Executor: exec, AllowEmptyCanaries: true})
	if err != nil {
		t.Fatal(err)
	}
	subs, err := mailrun.NewSubscriptionManager(mailrun.SubscriptionManagerConfig{
		DB:              database,
		Graph:           sg,
		NotificationURL: "https://mailchute-hooks.example.com/webhooks/graph",
	})
	if err != nil {
		t.Fatal(err)
	}
	wh, err := mailrun.NewWebhookHandler(mailrun.WebhookConfig{
		TenantID:      "tenant-1",
		Subscriptions: subs,
		Waker:         runner,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{
		DB:             database,
		Sessions:       sessions,
		Coach:          stubCoach{},
		Decider:        stubDecider{},
		StormLimiter:   decider.NewStormLimiter(500, nil),
		Executor:       exec,
		WebhookHandler: wh,
		OktaOrigin:     "https://idp.example.com",
		HooksHost:      "mailchute-hooks.example.com",
		DevMode:        devMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, database, sessions, sg
}

func seedLoggedInUser(t *testing.T, database *db.DB, sessions *auth.SessionManager, isAdmin bool) (db.User, *http.Cookie, string) {
	t.Helper()
	u, err := database.CreateUser(context.Background(), db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       "sub-" + t.Name() + strconv.FormatBool(isAdmin),
		ADImmutableID: "ad-" + t.Name() + strconv.FormatBool(isAdmin),
		EntraOID:      "oid-" + t.Name() + strconv.FormatBool(isAdmin),
		Email:         "user-" + strconv.FormatBool(isAdmin) + "@example.com",
		DisplayName:   "Test User",
		IsAdmin:       isAdmin,
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	sess, err := sessions.CreateSession(context.Background(), rec, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	return u, rec.Result().Cookies()[0], sessions.CSRFToken(sess)
}

func TestVendoredHTMXSHA384AndAssets(t *testing.T) {
	htmxBytes, err := fs.ReadFile(webassets.FS, "static/js/htmx.min.js")
	if err != nil {
		t.Fatal(err)
	}
	sum384 := sha512.Sum384(htmxBytes)
	gotIntegrity := "sha384-" + base64.StdEncoding.EncodeToString(sum384[:])

	versBytes, err := fs.ReadFile(webassets.FS, "static/js/VERSIONS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(versBytes), gotIntegrity) {
		t.Fatalf("htmx.min.js integrity %s missing from VERSIONS.txt:\n%s", gotIntegrity, string(versBytes))
	}

	srv, _, _, _ := newTestServer(t, false)
	for _, path := range []string{
		"/static/js/htmx.min.js",
		"/static/js/pachinko-ui.js",
		"/static/css/base.css",
		"/static/css/chute.css",
		"/static/css/board.css",
		"/static/css/editor.css",
		"/static/css/assistant.css",
		"/static/css/fonts.css",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "mailchute.example.com"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("static asset %s failed: code=%d len=%d", path, rec.Code, rec.Body.Len())
		}
	}
}

func TestVendoredFontsSHA256(t *testing.T) {
	versBytes, err := fs.ReadFile(webassets.FS, "static/fonts/VERSIONS.txt")
	if err != nil {
		t.Fatal(err)
	}
	versText := string(versBytes)

	srv, _, _, _ := newTestServer(t, false)
	fonts := []string{
		"AtkinsonHyperlegibleNext-Regular.woff2",
		"AtkinsonHyperlegibleNext-Italic.woff2",
		"AtkinsonHyperlegibleNext-Bold.woff2",
		"IoskeleyMono-Regular.woff2",
	}
	for _, f := range fonts {
		data, err := fs.ReadFile(webassets.FS, "static/fonts/"+f)
		if err != nil {
			t.Fatalf("missing font %s: %v", f, err)
		}
		sum := sha256.Sum256(data)
		hexSum := hex.EncodeToString(sum[:])
		if !strings.Contains(versText, hexSum) {
			t.Fatalf("font %s sha256 %s not recorded in VERSIONS.txt", f, hexSum)
		}

		req := httptest.NewRequest(http.MethodGet, "/static/fonts/"+f, nil)
		req.Host = "mailchute.example.com"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "wOF2") {
			t.Fatalf("font route /static/fonts/%s failed: code=%d", f, rec.Code)
		}
	}
}

func TestNoUnsafeTemplateOrHtmxPatterns(t *testing.T) {
	// Check Go files in internal/web for template.HTML/JS/URL/CSS bypasses.
	goFiles, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, gf := range goFiles {
		if strings.HasSuffix(gf, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(gf)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"template.HTML(", "template.JS(", "template.URL(", "template.CSS("} {
			if strings.Contains(string(raw), bad) {
				t.Fatalf("forbidden %s in %s", bad, gf)
			}
		}
	}

	// Check templates for inline scripts, on* handlers, hx-on, js:, style=, external URLs.
	onAttrRe := regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	scriptTagRe := regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script>`)
	err = fs.WalkDir(webassets.FS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(webassets.FS, p)
		if err != nil {
			return err
		}
		s := string(raw)
		for _, m := range scriptTagRe.FindAllStringSubmatch(s, -1) {
			attrs, body := m[1], strings.TrimSpace(m[2])
			if body != "" || !strings.Contains(attrs, `src="/static/js/`) {
				t.Fatalf("forbidden inline or non-static <script> in template %s: attrs=%q body=%q", p, attrs, body)
			}
		}
		for _, bad := range []string{"hx-on:", "javascript:", "js:", "style=", "http://", "https://"} {
			if strings.Contains(strings.ToLower(s), bad) {
				t.Fatalf("forbidden %q in template %s", bad, p)
			}
		}
		if onAttrRe.MatchString(s) {
			t.Fatalf("forbidden inline event handler in template %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Check pachinko-ui.js for raw HTML sinks, eval, web storage, CDNs.
	jsBytes, err := fs.ReadFile(webassets.FS, "static/js/pachinko-ui.js")
	if err != nil {
		t.Fatal(err)
	}
	jsStr := string(jsBytes)
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "eval(", "new Function", "localStorage", "sessionStorage", "http://", "https://"} {
		if strings.Contains(jsStr, bad) {
			t.Fatalf("forbidden %q in pachinko-ui.js", bad)
		}
	}
}

func TestSecurityHeadersAndHostSplit(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	// 1. UI host serves / and enforces strict CSP + HSTS + no-store + Vary
	loginReq := httptest.NewRequest(http.MethodGet, "/login", nil)
	loginReq.Host = "mailchute.example.com"
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || !strings.Contains(loginRec.Body.String(), `<p class="eyebrow">Microsoft 365</p>`) {
		t.Fatalf("GET /login without OrgName unexpected: code=%d", loginRec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "mailchute.example.com"
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / expected 200, got %d", rec.Code)
	}
	wantCSP := "default-src 'self'; script-src 'self'; object-src 'none'; form-action 'self' https://idp.example.com; base-uri 'none'; frame-ancestors 'none'"
	if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
		t.Fatalf("CSP mismatch:\n got: %q\nwant: %q", got, wantCSP)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("Referrer-Policy") != "strict-origin-when-cross-origin" ||
		rec.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(rec.Header().Get("Strict-Transport-Security"), "max-age=") ||
		!strings.Contains(rec.Header().Get("Vary"), "HX-Request") {
		t.Fatalf("missing security headers: %+v", rec.Header())
	}

	// UI host MUST return 404 on /webhooks/*
	for _, p := range []string{"/webhooks/graph", "/webhooks/graph/lifecycle"} {
		wReq := httptest.NewRequest(http.MethodPost, p, nil)
		wReq.Host = "mailchute.example.com"
		wRec := httptest.NewRecorder()
		srv.ServeHTTP(wRec, wReq)
		if wRec.Code != http.StatusNotFound {
			t.Fatalf("UI host %s expected 404, got %d", p, wRec.Code)
		}
	}

	// 2. Hooks host serves ONLY POST /webhooks/graph, POST /webhooks/graph/lifecycle, and bare GET /readyz
	for _, uiPath := range []string{"/", "/login", "/admin", "/activity", "/static/css/base.css", "/health"} {
		hReq := httptest.NewRequest(http.MethodGet, uiPath, nil)
		hReq.Host = "mailchute-hooks.example.com:443"
		hRec := httptest.NewRecorder()
		srv.ServeHTTP(hRec, hReq)
		if hRec.Code != http.StatusNotFound {
			t.Fatalf("Hooks host %s expected 404, got %d", uiPath, hRec.Code)
		}
	}

	rReq := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rReq.Host = "mailchute-hooks.example.com"
	rRec := httptest.NewRecorder()
	srv.ServeHTTP(rRec, rReq)
	if rRec.Code != http.StatusOK || rRec.Body.Len() != 0 {
		t.Fatalf("Hooks host /readyz expected bare 200 empty body, got code=%d body=%q", rRec.Code, rRec.Body.String())
	}

	hookReq := httptest.NewRequest(http.MethodPost, "/webhooks/graph?validationToken=ok-token", nil)
	hookReq.Host = "mailchute-hooks.example.com"
	hookRec := httptest.NewRecorder()
	srv.ServeHTTP(hookRec, hookReq)
	if hookRec.Code != http.StatusOK || hookRec.Body.String() != "ok-token" {
		t.Fatalf("Hooks host handshake failed: code=%d body=%q", hookRec.Code, hookRec.Body.String())
	}
}

func TestCSRFAndDraftRevision409(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

	// Load initial board so draft revision = 1 exists
	getReq := httptest.NewRequest(http.MethodGet, "/", nil)
	getReq.AddCookie(cookie)
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", getRec.Code)
	}

	// Missing CSRF token -> 403
	badCSRF := httptest.NewRequest(http.MethodPost, "/templates/load", strings.NewReader("template=empty&draft_revision=1"))
	badCSRF.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badCSRF.AddCookie(cookie)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badCSRF)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on missing CSRF, got %d", badRec.Code)
	}

	// Chrome same-origin POST with Origin: null + Sec-Fetch-Site: same-origin succeeds.
	nullOK := httptest.NewRequest(http.MethodPost, "/templates/load", strings.NewReader("csrf_token="+url.QueryEscape(csrfTok)+"&template=boss_jev&draft_revision=1"))
	nullOK.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	nullOK.Header.Set("Origin", "null")
	nullOK.Header.Set("Sec-Fetch-Site", "same-origin")
	nullOK.AddCookie(cookie)
	nullOKRec := httptest.NewRecorder()
	srv.ServeHTTP(nullOKRec, nullOK)
	if nullOKRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on Chrome same-origin Origin: null POST, got %d", nullOKRec.Code)
	}

	// Origin: null + Sec-Fetch-Site: cross-site MUST fail with 403.
	nullCross := httptest.NewRequest(http.MethodPost, "/templates/load", strings.NewReader("csrf_token="+url.QueryEscape(csrfTok)+"&template=empty&draft_revision=2"))
	nullCross.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	nullCross.Header.Set("Origin", "null")
	nullCross.Header.Set("Sec-Fetch-Site", "cross-site")
	nullCross.AddCookie(cookie)
	nullCrossRec := httptest.NewRecorder()
	srv.ServeHTTP(nullCrossRec, nullCross)
	if nullCrossRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on Origin: null + cross-site, got %d", nullCrossRec.Code)
	}

	// Valid CSRF with stale draft_revision=99 -> 409 Conflict + fresh board
	staleReq := httptest.NewRequest(http.MethodPost, "/templates/load", strings.NewReader("csrf_token="+url.QueryEscape(csrfTok)+"&template=empty&draft_revision=99"))
	staleReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	staleReq.AddCookie(cookie)
	staleRec := httptest.NewRecorder()
	srv.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale draft_revision, got %d", staleRec.Code)
	}
	if !strings.Contains(staleRec.Body.String(), "Another tab updated your draft") {
		t.Fatal("expected 409 conflict banner on re-rendered board")
	}
}

func TestFullNoJSFlow(t *testing.T) {
	srv, database, sessions, sg := newTestServer(t, false)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, true)
	nonAdmin, nonAdminCookie, _ := seedLoggedInUser(t, database, sessions, false)
	_ = nonAdmin

	postForm := func(path string, vals url.Values) *httptest.ResponseRecorder {
		t.Helper()
		if vals == nil {
			vals = url.Values{}
		}
		vals.Set("csrf_token", csrfTok)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	getPath := func(path string, ck *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if ck != nil {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Initial GET / creates boss_jev starter draft (rev 1)
	if rec := getPath("/", cookie); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Is this from my boss?") {
		t.Fatalf("initial GET / failed: %d", rec.Code)
	}

	// 2. Load urgency_scale template (rev 1 -> 2)
	if rec := postForm("/templates/load", url.Values{"template": {"urgency_scale"}, "draft_revision": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("load template expected 303, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Load boss_jev back (rev 2 -> 3)
	if rec := postForm("/templates/load", url.Values{"template": {"boss_jev"}, "draft_revision": {"2"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("load boss_jev expected 303, got %d", rec.Code)
	}

	// 4. Insert rule before n_boss (rev 3 -> 4)
	recIns := postForm("/draft/nodes/n_boss/insert-before", url.Values{"kind": {"rule"}, "draft_revision": {"3"}})
	if recIns.Code != http.StatusSeeOther {
		t.Fatalf("insert-before expected 303, got %d body=%s", recIns.Code, recIns.Body.String())
	}
	loc := recIns.Header().Get("Location")
	uLoc, _ := url.Parse(loc)
	insertedID := uLoc.Query().Get("edit")
	if insertedID == "" {
		t.Fatalf("expected edit=<newID> in redirect, got %q", loc)
	}

	// 5. Update inserted rule (rev 4 -> 5)
	if rec := postForm("/draft/nodes/"+insertedID, url.Values{
		"draft_revision": {"4"},
		"title":          {"Urgent alert keyword"},
		"field":          {"subject_contains"},
		"value":          {"declined"},
	}); rec.Code != http.StatusSeeOther {
		t.Fatalf("update rule expected 303, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Coach improve on n_dec_main + apply (rev 5 -> 6)
	if rec := postForm("/draft/nodes/n_dec_main/improve", url.Values{"draft_revision": {"5"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("improve expected 303, got %d", rec.Code)
	}
	editImproveRec := getPath("/?edit=n_dec_main", cookie)
	if editImproveRec.Code != http.StatusOK || !strings.Contains(editImproveRec.Body.String(), "Suggested wording improvements") {
		t.Fatalf("expected coach diff rendered on edit=n_dec_main, got %d", editImproveRec.Code)
	}
	reDigest := regexp.MustCompile(`name="proposal_digest" value="([0-9a-f]{64})"`)
	digestMatch := reDigest.FindStringSubmatch(editImproveRec.Body.String())
	if len(digestMatch) != 2 {
		t.Fatalf("expected proposal_digest hidden field on improve/apply form")
	}
	if rec := postForm("/draft/nodes/n_dec_main/improve/apply", url.Values{
		"draft_revision":  {"5"},
		"proposal_digest": {digestMatch[1]},
	}); rec.Code != http.StatusSeeOther {
		t.Fatalf("improve/apply expected 303, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 7. Generate test deck + Drop 1 + Step next + Drop All + Inspect XSS check
	if rec := postForm("/test/generate", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("test/generate expected 303, got %d", rec.Code)
	}
	if rec := postForm("/test/drop", url.Values{"mode": {"one"}, "email_id": {"sample_1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("test/drop one expected 303, got %d", rec.Code)
	}
	if rec := postForm("/test/drop", url.Values{"mode": {"step"}, "email_id": {"sample_1"}, "step": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("test/drop step expected 303, got %d", rec.Code)
	}
	if rec := postForm("/test/drop", url.Values{"mode": {"all"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("test/drop all expected 303, got %d", rec.Code)
	}
	inspRec := getPath("/?inspect=sample_1", cookie)
	if inspRec.Code != http.StatusOK {
		t.Fatalf("inspect expected 200, got %d", inspRec.Code)
	}
	inspBody := inspRec.Body.String()
	if strings.Contains(inspBody, "<script>alert(1)</script>") || strings.Contains(inspBody, "<img src=x") {
		t.Fatal("raw XSS payload leaked unescaped into inspector HTML")
	}
	if !strings.Contains(inspBody, `data-inspect-id="sample_1"`) {
		t.Fatal("expected data-inspect-id on inspector dialog")
	}

	// 8. Publish draft + Toggle sorting + Undo
	if rec := postForm("/workflow/publish", url.Values{"draft_revision": {"6"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("publish expected 303, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postForm("/workflow/toggle", url.Values{"field": {"sorting_enabled"}, "value": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("toggle sorting expected 303, got %d", rec.Code)
	}
	if rec := postForm("/draft/undo", url.Values{"draft_revision": {"6"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("undo expected 303, got %d", rec.Code)
	}

	// 9. Activity Log, TSV formula neutralization, Move & Teach, Bulk Restore
	sg.messages["msg-live-1"] = graph.MessageSummary{
		ID:             "msg-live-1",
		ParentFolderID: "fld-rec",
		Subject:        "=SUM(1,2) secret",
		Categories:     []string{"Triage:Processed"},
	}
	decID, err := database.ForUser(user.ID).InsertDecision(context.Background(), db.Decision{
		ImmutableMsgID:      "msg-live-1",
		FinalImmutableMsgID: "msg-live-1",
		InternetMessageID:   "<live-1@ex>",
		Sender:              "billing@vendor.example",
		Subject:             "=SUM(1,2) secret",
		DestinationFolder:   "Receipts & Bills",
		PreActionJSON:       []byte(`{"parent_folder_id":"fld-inbox"}`),
		TraceJSON:           []byte(`{"effects":{"placement":"move_folder","folder":"Receipts & Bills"}}`),
		DryRun:              false,
		Source:              "delta",
	})
	if err != nil {
		t.Fatal(err)
	}

	actRecQ := getPath("/activity?q="+url.QueryEscape("a&b#c"), cookie)
	if actRecQ.Code != http.StatusOK {
		t.Fatalf("GET /activity?q= failed: %d", actRecQ.Code)
	}
	if !strings.Contains(actRecQ.Body.String(), "q=a%26b%23c") {
		t.Fatalf("expected percent-encoded query in TSV export URL")
	}

	actRec := getPath("/activity", cookie)
	if actRec.Code != http.StatusOK {
		t.Fatalf("GET /activity failed: %d", actRec.Code)
	}
	actHTML := actRec.Body.String()
	if !strings.Contains(actHTML, `form="restore-form"`) {
		t.Fatal("expected un-nested restore-form association on activity checkboxes")
	}
	if strings.Index(actHTML, `id="restore-form"`) > strings.Index(actHTML, `<table class="data-table">`) {
		t.Fatal("restore-form must close above data-table so row forms are not nested")
	}

	tsvRec := getPath("/activity?format=tsv", cookie)
	if tsvRec.Code != http.StatusOK || !strings.Contains(tsvRec.Body.String(), "'=SUM(1,2) secret") {
		t.Fatalf("expected formula-neutralized TSV, got code=%d body=%q", tsvRec.Code, tsvRec.Body.String())
	}
	if rec := postForm("/activity/correct", url.Values{"sender": {"billing@vendor.example"}, "folder": {"Receipts & Bills"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("activity/correct expected 303, got %d", rec.Code)
	}
	if rec := postForm("/activity/restore", url.Values{"decision_id": {strconv.FormatInt(decID, 10)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("activity/restore expected 303, got %d", rec.Code)
	}
	if sg.messages["msg-live-1"].ParentFolderID != "fld-inbox" {
		t.Fatalf("expected msg-live-1 restored to fld-inbox, got %q", sg.messages["msg-live-1"].ParentFolderID)
	}

	// 10. Admin authorization & kill switch (zero email subjects on /admin!)
	if rec := getPath("/admin", nonAdminCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin on /admin, got %d", rec.Code)
	}
	adminRec := getPath("/admin", cookie)
	if adminRec.Code != http.StatusOK || strings.Contains(adminRec.Body.String(), "=SUM(1,2) secret") {
		t.Fatalf("/admin failed or leaked subject: code=%d", adminRec.Code)
	}
	if rec := postForm("/admin/kill-switch", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("kill-switch without confirm expected 303, got %d", rec.Code)
	}
	if rec := postForm("/admin/kill-switch", url.Values{"confirm_kill": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("kill-switch expected 303, got %d", rec.Code)
	}
	reloaded, _ := database.UserByID(context.Background(), user.ID)
	if reloaded.SortingEnabled {
		t.Fatal("expected kill-switch to pause sorting")
	}
	_ = errors.New("")
}

func TestHTMXPartialSwapsValidationRetentionAndStepCache(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	var decCalls int
	srv.decider = stubDecider{calls: &decCalls}
	_, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

	// Load initial board -> single <h1> check
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/", nil)
	getReq.AddCookie(cookie)
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", getRec.Code)
	}
	if h1Count := strings.Count(getRec.Body.String(), "<h1"); h1Count != 1 {
		t.Fatalf("expected exactly 1 <h1> on /, got %d", h1Count)
	}

	postHTMX := func(path string, vals url.Values, extraHeaders map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		if vals == nil {
			vals = url.Values{}
		}
		vals.Set("csrf_token", csrfTok)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. htmx 4 partial swap on valid template load returns #board-fragment without <!doctype html>
	okPartial := postHTMX("/templates/load", url.Values{"template": {"boss_jev"}, "draft_revision": {"1"}}, nil)
	if okPartial.Code != http.StatusOK {
		t.Fatalf("expected 200 partial swap, got %d", okPartial.Code)
	}
	if strings.Contains(okPartial.Body.String(), "<!doctype html>") || !strings.Contains(okPartial.Body.String(), `id="board-fragment"`) {
		t.Fatal("expected partial #board-fragment without full document shell")
	}

	// 2. HX-History-Restore-Request: true returns 303 redirect (not partial)
	histRec := postHTMX("/templates/load", url.Values{"template": {"boss_jev"}, "draft_revision": {"2"}}, map[string]string{
		"HX-History-Restore-Request": "true",
	})
	if histRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on HX-History-Restore-Request, got %d", histRec.Code)
	}

	// 3. Stale draft_revision on htmx returns 409 partial #board-fragment
	confRec := postHTMX("/templates/load", url.Values{"template": {"empty"}, "draft_revision": {"1"}}, nil)
	if confRec.Code != http.StatusConflict || !strings.Contains(confRec.Body.String(), `id="board-fragment"`) {
		t.Fatalf("expected 409 partial on conflict, got %d", confRec.Code)
	}

	// 4. Coach SourceRevision binding: improve at rev 3, mutate draft to rev 4, apply at rev 3 -> 409
	_ = postHTMX("/draft/nodes/n_dec_main/improve", url.Values{"draft_revision": {"3"}}, nil)
	_ = postHTMX("/draft/nodes/n_boss", url.Values{
		"draft_revision": {"3"},
		"title":          {"Updated boss check"},
		"field":          {"from"},
		"value":          {"elena@example.com"},
	}, nil)
	applyStale := postHTMX("/draft/nodes/n_dec_main/improve/apply", url.Values{"draft_revision": {"3"}}, nil)
	if applyStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 when applying coach proposal from stale SourceRevision, got %d", applyStale.Code)
	}

	// 5. Invalid edit (no-JS 422) retains user's submitted text, keeps node open, and sets aria-invalid + aria-errormessage
	badEditReq := httptest.NewRequest(http.MethodPost, "/draft/nodes/n_boss", strings.NewReader(url.Values{
		"csrf_token":     {csrfTok},
		"draft_revision": {"4"},
		"title":          {"Bad regex title"},
		"field":          {"subject_regex"},
		"value":          {"[unclosed_regex_retained"},
	}.Encode()))
	badEditReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badEditReq.AddCookie(cookie)
	badEditRec := httptest.NewRecorder()
	srv.ServeHTTP(badEditRec, badEditReq)
	if badEditRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on invalid regex, got %d", badEditRec.Code)
	}
	badBody := badEditRec.Body.String()
	if !strings.Contains(badBody, "[unclosed_regex_retained") ||
		!strings.Contains(badBody, `aria-invalid="true"`) ||
		!strings.Contains(badBody, `aria-errormessage="err-value-n_boss"`) {
		t.Fatalf("expected retained value + aria-invalid + aria-errormessage on 422")
	}

	// 6. PlacementNone ("Modify only & continue") auto-sets ContinueNext=true
	insRec := postHTMX("/draft/nodes/n_act_boss/insert-before", url.Values{"kind": {"action"}, "draft_revision": {"4"}}, nil)
	if insRec.Code != http.StatusOK {
		t.Fatalf("insert action expected 200, got %d", insRec.Code)
	}
	reNode := regexp.MustCompile(`id="node-(n_[0-9a-f]+)"`)
	m := reNode.FindStringSubmatch(insRec.Body.String())
	if len(m) != 2 {
		t.Fatalf("could not find inserted node ID")
	}
	modID := m[1]
	modUpdate := postHTMX("/draft/nodes/"+modID, url.Values{
		"draft_revision": {"5"},
		"title":          {"Tag only step"},
		"placement":      {"none"},
		"category":       {"VIP"},
	}, nil)
	if modUpdate.Code != http.StatusOK || !strings.Contains(modUpdate.Body.String(), "Continue") {
		t.Fatalf("expected PlacementNone to keep Continue=true, got %d", modUpdate.Code)
	}

	// 7. Step next advances stored trace steps without re-calling decider
	_ = postHTMX("/test/generate", nil, nil)
	decCallsBefore := decCalls
	_ = postHTMX("/test/drop", url.Values{"mode": {"one"}, "email_id": {"sample_2"}}, nil)
	callsAfterFirstDrop := decCalls
	if callsAfterFirstDrop <= decCallsBefore {
		t.Fatalf("expected decider called on first drop of sample_2")
	}
	stepRec := postHTMX("/test/drop", url.Values{"mode": {"step"}, "email_id": {"sample_2"}, "step": {"1"}}, nil)
	if stepRec.Code != http.StatusOK {
		t.Fatalf("step next failed: %d", stepRec.Code)
	}
	if decCalls != callsAfterFirstDrop {
		t.Fatalf("expected Step next to reuse stored steps without calling decider again: before=%d after=%d", callsAfterFirstDrop, decCalls)
	}
}

func TestDevRoutes404(t *testing.T) {
	srv, _, _, _ := newTestServer(t, !config.IsDevBuild)

	req := httptest.NewRequest(http.MethodGet, "/dev/login", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if !config.IsDevBuild {
		if rec.Code != http.StatusNotFound {
			t.Fatalf("production build MUST return 404 for GET /dev/login, got %d", rec.Code)
		}
		postReq := httptest.NewRequest(http.MethodPost, "/dev/login", strings.NewReader("email=a@b.c"))
		postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		postRec := httptest.NewRecorder()
		srv.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusNotFound {
			t.Fatalf("production build MUST return 404 for POST /dev/login, got %d", postRec.Code)
		}
	} else {
		// In devmode build with DevMode=false (as passed above via !config.IsDevBuild), verify it's also 404,
		// and when DevMode=true, /dev/login returns 200!
		devSrv, _, _, _ := newTestServer(t, true)
		dReq := httptest.NewRequest(http.MethodGet, "/dev/login", nil)
		dRec := httptest.NewRecorder()
		devSrv.ServeHTTP(dRec, dReq)
		if dRec.Code != http.StatusOK {
			t.Fatalf("devmode build with DevMode=true expected 200 on /dev/login, got %d", dRec.Code)
		}
	}
}

func TestGALSearchMultiSenderFromGroupAndAssistantFlow(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()

	// Seed GAL snapshot.
	if err := database.ReplaceGALSnapshot(ctx,
		[]db.GALUser{
			{EntraOID: "g1", Email: "mchen@example.com", DisplayName: "Maya <script>Chen</script>", Department: "Software Engineering"},
			{EntraOID: "g2", Email: "lpatel@example.com", DisplayName: "Liam Patel", Department: "Software Engineering"},
		},
		[]db.GALGroup{
			{EntraID: "grp-sw", DisplayName: "Software Team", Mail: "sw@example.com", MemberCount: 2},
		},
		map[string][]string{"grp-sw": {"mchen@example.com", "lpatel@example.com"}},
	); err != nil {
		t.Fatal(err)
	}

	userA, cookieA, csrfA := seedLoggedInUser(t, database, sessions, false)
	userB, cookieB, _ := seedLoggedInUser(t, database, sessions, true)
	_ = userA
	_ = userB

	// 1. Unauthenticated /gal/search must fail (401).
	unauthGAL := httptest.NewRequest(http.MethodGet, "/gal/search?q=maya", nil)
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthGAL)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /gal/search, got %d", unauthRec.Code)
	}

	// 2. Authenticated /gal/search returns auto-escaped HTML results with no-store.
	authGAL := httptest.NewRequest(http.MethodGet, "/gal/search?q=maya&mode=from&node=n_boss", nil)
	authGAL.AddCookie(cookieA)
	authGALRec := httptest.NewRecorder()
	srv.ServeHTTP(authGALRec, authGAL)
	if authGALRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on authenticated /gal/search, got %d", authGALRec.Code)
	}
	galBody := authGALRec.Body.String()
	if strings.Contains(galBody, "<script>Chen</script>") || !strings.Contains(galBody, "mchen@example.com") {
		t.Fatalf("expected escaped GAL match for Maya, got %q", galBody)
	}

	// 3. Multi-address From save + from_group save & live trace evaluation.
	postFormA := func(path string, vals url.Values, htmx bool) *httptest.ResponseRecorder {
		t.Helper()
		if vals == nil {
			vals = url.Values{}
		}
		vals.Set("csrf_token", csrfA)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		req.AddCookie(cookieA)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Initialize userA draft (rev 1)
	initReq := httptest.NewRequest(http.MethodGet, "/", nil)
	initReq.AddCookie(cookieA)
	srv.ServeHTTP(httptest.NewRecorder(), initReq)

	// Save multi-address From on n_boss (rev 1 -> 2)
	recMulti := postFormA("/draft/nodes/n_boss", url.Values{
		"draft_revision": {"1"},
		"title":          {"Team & Billing"},
		"field":          {"from"},
		"value":          {"mchen@example.com, billing@cdw.com"},
	}, true)
	if recMulti.Code != http.StatusOK || !strings.Contains(recMulti.Body.String(), "billing@cdw.com") {
		t.Fatalf("multi-address From save failed: code=%d", recMulti.Code)
	}

	// Save from_group on n_boss (rev 2 -> 3) and test drop against Maya's email
	recGroup := postFormA("/draft/nodes/n_boss", url.Values{
		"draft_revision": {"2"},
		"title":          {"Software Dept"},
		"field":          {"from_group"},
		"value":          {"dept:Software Engineering"},
	}, true)
	if recGroup.Code != http.StatusOK || !strings.Contains(recGroup.Body.String(), "From group: Software Engineering (2 people)") {
		t.Fatalf("from_group save/summary failed: code=%d", recGroup.Code)
	}

	dropGroup := postFormA("/test/drop", url.Values{
		"mode":       {"custom"},
		"from_name":  {"Maya Chen"},
		"from_email": {"mchen@example.com"},
		"subject":    {"Design doc"},
		"body":       {"Please review"},
	}, true)
	if dropGroup.Code != http.StatusOK || !strings.Contains(dropGroup.Body.String(), "mchen@example.com") {
		t.Fatalf("from_group live drop trace failed: code=%d", dropGroup.Code)
	}

	// 4. Multi-turn Rule Assistant -> Quick Reply -> Apply -> 409 on stale revision -> Undo + cross-user isolation
	turn1 := postFormA("/assistant/message", url.Values{
		"draft_revision": {"3"},
		"prompt":         {"Keep emails from software team"},
	}, true)
	turn1HTML := turn1.Body.String()
	if turn1.Code != http.StatusOK || !strings.Contains(turn1HTML, "At top of tree") {
		t.Fatalf("assistant turn 1 expected quick reply chips, got code=%d body=%s", turn1.Code, turn1HTML)
	}
	if strings.Contains(strings.ToLower(turn1HTML), "<!doctype html") || !strings.HasPrefix(strings.TrimSpace(turn1HTML), `<details class="assistant-panel" id="assistant-panel"`) {
		t.Fatalf("expected #assistant-panel partial response for HX-Request, got: %.120s", turn1HTML)
	}
	if strings.Contains(turn1HTML, `<div class="assistant-questions" hx-ignore`) || strings.Contains(turn1HTML, `<section class="assistant-proposal" aria-label="Proposed rule" hx-ignore`) {
		t.Fatal("quick-reply / proposal forms must NOT be wrapped inside hx-ignore")
	}
	if !strings.Contains(turn1HTML, `<input type="hidden" name="prompt" value="At top of tree">`) || !strings.Contains(turn1HTML, `data-assistant-prompt="At top of tree"`) {
		t.Fatal("expected hidden prompt input and data-assistant-prompt on quick-reply form")
	}
	if !strings.Contains(turn1HTML, `class="inline-form assistant-async-form"`) || !strings.Contains(turn1HTML, `class="assistant-form assistant-async-form"`) {
		t.Fatal("expected assistant-async-form class on both quick-reply and compose forms")
	}

	// Verify cross-user isolation: userB's GET / does NOT contain userA's assistant turns!
	bReq := httptest.NewRequest(http.MethodGet, "/?assistant=open", nil)
	bReq.AddCookie(cookieB)
	bRec := httptest.NewRecorder()
	srv.ServeHTTP(bRec, bReq)
	if strings.Contains(bRec.Body.String(), "Keep emails from software team") {
		t.Fatal("assistant state leaked across users")
	}

	// Turn 2: quick reply "At top of tree" -> ready proposal
	turn2 := postFormA("/assistant/message", url.Values{
		"draft_revision": {"3"},
		"prompt":         {"At top of tree"},
	}, true)
	if turn2.Code != http.StatusOK || !strings.Contains(turn2.Body.String(), "Apply to Draft") {
		t.Fatalf("assistant turn 2 expected ready proposal, got code=%d", turn2.Code)
	}

	// Stale revision on apply -> 409
	applyStale := postFormA("/assistant/apply", url.Values{
		"draft_revision": {"2"},
		"mode":           {"top"},
	}, true)
	if applyStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale assistant apply, got %d", applyStale.Code)
	}

	// Valid revision 3 on apply -> 200 (rev 3 -> 4), splices ast_sw at root
	applyOK := postFormA("/assistant/apply", url.Values{
		"draft_revision": {"3"},
		"mode":           {"top"},
	}, true)
	if applyOK.Code != http.StatusOK || !strings.Contains(applyOK.Body.String(), "From Software Engineering") {
		t.Fatalf("assistant apply failed: code=%d", applyOK.Code)
	}

	// Undo restores draft cleanly (rev 4 -> 5)
	undoRec := postFormA("/draft/undo", url.Values{"draft_revision": {"4"}}, true)
	if undoRec.Code != http.StatusOK || strings.Contains(undoRec.Body.String(), "From Software Engineering") {
		t.Fatalf("undo after assistant apply failed: code=%d", undoRec.Code)
	}
}

func TestHelpPageTooltipsAndWelcomeTutorialLifecycle(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

	getPage := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	postForm := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("csrf_token="+url.QueryEscape(csrfTok)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /help requires auth, returns 200 with strict CSP, single <h1>, zero jargon, and Replay button.
	unauthHelp := httptest.NewRequest(http.MethodGet, "/help", nil)
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthHelp)
	if unauthRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect to /login on unauthenticated /help, got %d", unauthRec.Code)
	}

	helpRec := getPage("/help")
	if helpRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /help, got %d", helpRec.Code)
	}
	helpHTML := helpRec.Body.String()
	if strings.Count(helpHTML, "<h1") != 1 {
		t.Fatalf("expected exactly 1 <h1> on /help, got %d", strings.Count(helpHTML, "<h1"))
	}
	if !strings.Contains(helpRec.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("missing strict CSP on /help")
	}
	if !strings.Contains(helpHTML, "Replay quick welcome tour") || !strings.Contains(helpHTML, "/tutorial/reset") {
		t.Fatal("expected Replay quick welcome tour button on /help")
	}
	for _, jargon := range []string{"noul", "daemon", "regex"} {
		if strings.Contains(strings.ToLower(helpHTML), jargon) {
			t.Fatalf("found forbidden technical jargon %q in /help", jargon)
		}
	}

	// 2. First load of GET / shows #welcome-tutorial AND hover tooltips.
	firstRec := getPage("/")
	if firstRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", firstRec.Code)
	}
	firstHTML := firstRec.Body.String()
	if !strings.Contains(firstHTML, `id="welcome-tutorial"`) {
		t.Fatal("expected #welcome-tutorial rendered on first load")
	}
	for _, wantTitle := range []string{
		`title="Turn automatic background sorting on or off for incoming Outlook emails."`,
		`title="Makes your draft changes active for incoming emails. Edits stay in Draft and never touch Outlook until you publish."`,
		`title="Reverts your most recent edit to the draft tree."`,
	} {
		if !strings.Contains(firstHTML, wantTitle) {
			t.Fatalf("missing tooltip %s on board", wantTitle)
		}
	}

	// 3. When ?inspect= is open, #welcome-tutorial MUST NOT render (PR-02 max 1 modal depth).
	_ = postForm("/test/generate")
	inspRec := getPage("/?inspect=sample_1")
	if inspRec.Code != http.StatusOK {
		t.Fatalf("GET /?inspect=sample_1 failed: %d", inspRec.Code)
	}
	inspHTML := inspRec.Body.String()
	if strings.Contains(inspHTML, `id="welcome-tutorial"`) {
		t.Fatal("PR-02 violation: #welcome-tutorial must not stack when ?inspect= is open")
	}

	// 4. POST /tutorial/dismiss marks TutorialSeenAt so subsequent GET / hides #welcome-tutorial.
	dismissRec := postForm("/tutorial/dismiss")
	if dismissRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on POST /tutorial/dismiss, got %d", dismissRec.Code)
	}
	afterDismiss := getPage("/")
	if strings.Contains(afterDismiss.Body.String(), `id="welcome-tutorial"`) {
		t.Fatal("expected #welcome-tutorial hidden after dismiss")
	}

	// 5. POST /tutorial/reset re-enables #welcome-tutorial on next GET /.
	resetRec := postForm("/tutorial/reset")
	if resetRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on POST /tutorial/reset, got %d", resetRec.Code)
	}
	afterReset := getPage("/")
	if !strings.Contains(afterReset.Body.String(), `id="welcome-tutorial"`) {
		t.Fatal("expected #welcome-tutorial shown again after POST /tutorial/reset")
	}
}

func TestAsyncChuteSwapsAndRightSideAssistantDrawer(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)

	getPage := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	postHTMX := func(path string, vals url.Values) *httptest.ResponseRecorder {
		if vals == nil {
			vals = url.Values{}
		}
		vals.Set("csrf_token", csrfTok)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Initial GET / renders right-side #assistant-drawer, #assistant-drawer-toggle, and chute without wrapping hx-ignore around forms.
	boardRec := getPage("/")
	if boardRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", boardRec.Code)
	}
	boardHTML := boardRec.Body.String()
	for _, want := range []string{
		`id="board-workspace"`,
		`id="assistant-drawer"`,
		`id="assistant-drawer-toggle"`,
		`aria-controls="assistant-drawer"`,
		`hx-post="/test/generate" hx-target="#chute-section" hx-swap="outerHTML"`,
		`hx-post="/test/drop" hx-target="#board-fragment" hx-swap="outerHTML"`,
	} {
		if !strings.Contains(boardHTML, want) {
			t.Fatalf("expected %q in board HTML", want)
		}
	}
	if strings.Contains(boardHTML, `<div class="deck" hx-ignore`) {
		t.Fatal("chute .deck must NOT carry hx-ignore around hx-post forms")
	}

	// ?assistant=open opens the workspace drawer cleanly for no-JS users too.
	openRec := getPage("/?assistant=open")
	if openRec.Code != http.StatusOK || !strings.Contains(openRec.Body.String(), `class="board-workspace is-assistant-open"`) {
		t.Fatalf("expected is-assistant-open when ?assistant=open, got code=%d", openRec.Code)
	}

	// 2. HX-Request POST /test/generate returns #chute-section partial with status 200.
	genRec := postHTMX("/test/generate", nil)
	genHTML := genRec.Body.String()
	if genRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on HX-Request POST /test/generate, got %d", genRec.Code)
	}
	if !strings.HasPrefix(strings.TrimSpace(genHTML), `<section class="chute" id="chute-section"`) || strings.Contains(strings.ToLower(genHTML), "<!doctype html") {
		t.Fatalf("expected #chute-section partial on HX-Request /test/generate, got: %.140s", genHTML)
	}

	// 3. HX-Request POST /test/drop returns #board-fragment partial with status 200.
	dropRec := postHTMX("/test/drop", url.Values{"mode": {"one"}, "email_id": {"sample_1"}})
	dropHTML := dropRec.Body.String()
	if dropRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on HX-Request POST /test/drop, got %d", dropRec.Code)
	}
	if !strings.HasPrefix(strings.TrimSpace(dropHTML), `<div id="board-fragment">`) || strings.Contains(strings.ToLower(dropHTML), "<!doctype html") {
		t.Fatalf("expected #board-fragment partial on HX-Request /test/drop, got: %.140s", dropHTML)
	}
}

func TestActivityRetentionPaginationAndPracticeUndoState(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)
	now := time.Now().UTC()

	getActivity := func(rawQuery string) *httptest.ResponseRecorder {
		path := "/activity"
		if rawQuery != "" {
			path += "?" + rawQuery
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Insert 1 decision older than 14 days (excluded from Activity Log) and 30 Practice-only decisions within 14 days.
	if _, err := repo.InsertDecision(context.Background(), db.Decision{
		ImmutableMsgID:    "expired-15d",
		Sender:            "expired@vendor.example",
		Subject:           "Expired 15d subject",
		DestinationFolder: "Archive",
		DryRun:            true,
		DecidedAt:         now.Add(-15 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 30; i++ {
		if _, err := repo.InsertDecision(context.Background(), db.Decision{
			ImmutableMsgID:    fmt.Sprintf("prac-%02d", i),
			Sender:            fmt.Sprintf("sender%02d@vendor.example", i),
			Subject:           fmt.Sprintf("Practice subject %02d", i),
			DestinationFolder: "Receipts & Bills",
			DryRun:            true,
			DecidedAt:         now.Add(-time.Duration(31-i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Page 1 with limit=25: shows 1–25 of 30 (last 14 days), Next link, disabled Undo button + Practice hint.
	p1Rec := getActivity("limit=25&page=1")
	if p1Rec.Code != http.StatusOK {
		t.Fatalf("GET /activity page 1 failed: %d", p1Rec.Code)
	}
	p1HTML := p1Rec.Body.String()
	if strings.Contains(p1HTML, "Expired 15d subject") {
		t.Fatal("15-day old decision must not appear in Last 14 days Activity Log")
	}
	for _, want := range []string{
		"Showing 1–25 of 30 decisions (last 14 days)",
		"page=2",
		"limit=25",
		"Only live moves can be undone — practice rows never changed your Outlook mailbox.",
		"Practice mode did not move this email in Outlook.",
	} {
		if !strings.Contains(p1HTML, want) {
			t.Fatalf("expected %q in page 1 HTML", want)
		}
	}
	if !strings.Contains(p1HTML, `disabled>Undo selected moves &amp; pause sorting</button>`) {
		t.Fatal("expected disabled Undo button when only Practice rows exist")
	}

	// Page 2 with limit=25: shows 26–30 of 30 and Previous link.
	p2Rec := getActivity("limit=25&page=2")
	if p2Rec.Code != http.StatusOK {
		t.Fatalf("GET /activity page 2 failed: %d", p2Rec.Code)
	}
	p2HTML := p2Rec.Body.String()
	if !strings.Contains(p2HTML, "Showing 26–30 of 30 decisions (last 14 days)") || !strings.Contains(p2HTML, "page=1") {
		t.Fatalf("expected page 2 summary and Previous link, got: %.300s", p2HTML)
	}

	// Insert 1 live un-restored decision -> Undo button becomes enabled on page 1.
	if _, err := repo.InsertDecision(context.Background(), db.Decision{
		ImmutableMsgID:    "live-1",
		Sender:            "live@vendor.example",
		Subject:           "Live moved message",
		DestinationFolder: "Receipts & Bills",
		DryRun:            false,
		DecidedAt:         now,
	}); err != nil {
		t.Fatal(err)
	}
	liveRec := getActivity("limit=25&page=1")
	liveHTML := liveRec.Body.String()
	if strings.Contains(liveHTML, `disabled>Undo selected moves &amp; pause sorting</button>`) ||
		strings.Contains(liveHTML, "Only live moves can be undone") {
		t.Fatal("expected Undo button enabled when a restorable live move is visible")
	}
}

func TestBlocker5ScaleClear422AndBlocker6CoachProposalPreserved(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)

	postForm := func(path string, vals url.Values, htmx bool) *httptest.ResponseRecorder {
		if vals == nil {
			vals = url.Values{}
		}
		vals.Set("csrf_token", csrfTok)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Initialize draft and load urgency_scale template (rev 1 -> 2).
	initReq := httptest.NewRequest(http.MethodGet, "/", nil)
	initReq.AddCookie(cookie)
	srv.ServeHTTP(httptest.NewRecorder(), initReq)

	loadRec := postForm("/templates/load", url.Values{"template": {"urgency_scale"}, "draft_revision": {"1"}}, true)
	if loadRec.Code != http.StatusOK {
		t.Fatalf("load urgency_scale failed: %d", loadRec.Code)
	}

	// Blocker #5: Clearing scale levels to whitespace-only MUST return 422, render empty levels textarea, and NOT bump revision.
	beforeDr, err := repo.Draft(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	clearRec := postForm("/draft/nodes/u_scale", url.Values{
		"draft_revision": {strconv.FormatInt(beforeDr.Revision, 10)},
		"title":          {"Urgency scale cleared"},
		"question":       {"How urgent is this email?"},
		"levels":         {"   \n  \t  "},
		"split_at":       {"3"},
	}, false)
	if clearRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 when scale levels cleared, got %d", clearRec.Code)
	}
	clearHTML := clearRec.Body.String()
	if !strings.Contains(clearHTML, `aria-invalid="true"`) || !strings.Contains(clearHTML, `aria-errormessage="err-levels-u_scale"`) {
		t.Fatal("expected aria-invalid and err-levels-u_scale error on cleared scale levels")
	}
	if !strings.Contains(clearHTML, `name="levels" rows="4" aria-invalid="true" aria-errormessage="err-levels-u_scale" required></textarea>`) {
		t.Fatal("expected cleared empty <textarea> rendered on 422, not old scale levels")
	}
	afterDr, _ := repo.Draft(context.Background())
	if afterDr.Revision != beforeDr.Revision {
		t.Fatalf("422 scale update must not bump draft revision: before=%d after=%d", beforeDr.Revision, afterDr.Revision)
	}
	afterWF, _ := ir.Parse(afterDr.IRJSON)
	if len(afterWF.Nodes["u_scale"].Decider.Levels) == 0 {
		t.Fatal("422 scale update must not mutate stored levels")
	}

	// Blocker #6: Stale coach apply must NOT wipe a newer concurrent coach proposal on another node or revision.
	if rec := postForm("/draft/nodes/u_scale/improve", url.Values{"draft_revision": {strconv.FormatInt(beforeDr.Revision, 10)}}, true); rec.Code != http.StatusOK {
		t.Fatalf("improve u_scale failed: %d", rec.Code)
	}
	// Mutate draft (bumping revision) so the pending coach proposal becomes stale, while leaving pending_coach_json stored.
	if rec := postForm("/draft/nodes/u_scale", url.Values{
		"draft_revision": {strconv.FormatInt(beforeDr.Revision, 10)},
		"title":          {"Urgency scale updated"},
		"question":       {"How urgent is this email?"},
		"levels":         {"1 Low\n2 Medium\n3 High"},
		"split_at":       {"3"},
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("valid scale update failed: %d", rec.Code)
	}
	drBeforeStale, _ := repo.Draft(context.Background())
	if len(drBeforeStale.PendingCoachJSON) == 0 {
		t.Fatal("expected pending_coach_json present before stale apply")
	}
	staleApply := postForm("/draft/nodes/u_scale/improve/apply", url.Values{"draft_revision": {strconv.FormatInt(beforeDr.Revision, 10)}}, true)
	if staleApply.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale coach apply, got %d", staleApply.Code)
	}
	drAfterStale, _ := repo.Draft(context.Background())
	if string(drAfterStale.PendingCoachJSON) != string(drBeforeStale.PendingCoachJSON) {
		t.Fatal("stale coach apply must preserve stored pending_coach_json")
	}

	// Verify AI card editor renders coach-async-form + hx-post='/draft/nodes/.../improve' + data-thinking-msg.
	editReq := httptest.NewRequest(http.MethodGet, "/?edit=u_scale", nil)
	editReq.Host = "mailchute.example.com"
	editReq.AddCookie(cookie)
	editRec := httptest.NewRecorder()
	srv.ServeHTTP(editRec, editReq)
	if editRec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=u_scale failed: %d", editRec.Code)
	}
	editHTML := editRec.Body.String()
	for _, want := range []string{
		`class="inline-form coach-async-form"`,
		`hx-post="/draft/nodes/u_scale/improve"`,
		`data-thinking-msg="Reviewing this AI step for clearer wording…"`,
	} {
		if !strings.Contains(editHTML, want) {
			t.Fatalf("expected %s in AI card editor HTML", want)
		}
	}
}

func TestStaticCSSBraceBalance(t *testing.T) {
	cssFiles, err := fs.Glob(webassets.FS, "static/css/*.css")
	if err != nil || len(cssFiles) == 0 {
		t.Fatalf("expected embedded css files, got %v err=%v", cssFiles, err)
	}
	for _, path := range cssFiles {
		raw, err := fs.ReadFile(webassets.FS, path)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		depth := 0
		inComment := false
		var quote byte
		for i := 0; i < len(src); i++ {
			ch := src[i]
			if inComment {
				if ch == '*' && i+1 < len(src) && src[i+1] == '/' {
					inComment = false
					i++
				}
				continue
			}
			if quote != 0 {
				if ch == '\\' {
					i++
					continue
				}
				if ch == quote {
					quote = 0
				}
				continue
			}
			if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
				inComment = true
				i++
				continue
			}
			if ch == '"' || ch == '\'' {
				quote = ch
				continue
			}
			if ch == '{' {
				depth++
			} else if ch == '}' {
				depth--
				if depth < 0 {
					t.Fatalf("%s has unmatched '}' at byte %d", path, i)
				}
			}
		}
		if depth != 0 {
			t.Fatalf("%s has unclosed '{' (ending depth=%d)", path, depth)
		}
	}
}

func TestCoachApplySameRevisionDigestConflictAndStructuralAction422PreservesFlags(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)

	getPage := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	postForm := func(path string, vals url.Values, htmx bool) *httptest.ResponseRecorder {
		if vals == nil {
			vals = url.Values{}
		}
		vals.Set("csrf_token", csrfTok)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		req.Host = "mailchute.example.com"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Initialize draft (rev 1)
	_ = getPage("/")

	// 1. Coach Apply Preview Identity (Item #6):
	// Generate proposal A on n_dec_main at rev 1, capture its proposal_digest.
	if rec := postForm("/draft/nodes/n_dec_main/improve", url.Values{"draft_revision": {"1"}}, true); rec.Code != http.StatusOK {
		t.Fatalf("improve A failed: %d", rec.Code)
	}
	drA, _ := repo.Draft(context.Background())
	digestA := pendingCoachDigest(drA.PendingCoachJSON)
	if digestA == "" {
		t.Fatal("expected non-empty digestA")
	}

	// Replace PendingCoachJSON on the SAME node and SAME draft revision (simulating proposal B overwriting proposal A).
	propB := []byte(strings.Replace(string(drA.PendingCoachJSON), `"Notes"`, `"NotesB"`, 1))
	if string(propB) == string(drA.PendingCoachJSON) {
		propB = append(append([]byte(nil), drA.PendingCoachJSON...), ' ')
	}
	if err := repo.SetPendingCoach(context.Background(), propB); err != nil {
		t.Fatal(err)
	}

	// Submitting proposal A's Apply form MUST return 409 and preserve proposal B untouched!
	staleDigestRec := postForm("/draft/nodes/n_dec_main/improve/apply", url.Values{
		"draft_revision":  {"1"},
		"proposal_digest": {digestA},
	}, true)
	if staleDigestRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on mismatched proposal_digest at same revision, got %d", staleDigestRec.Code)
	}
	drAfter, _ := repo.Draft(context.Background())
	if string(drAfter.PendingCoachJSON) != string(propB) || drAfter.Revision != 1 {
		t.Fatalf("mismatched proposal_digest wiped proposal B or bumped rev: rev=%d", drAfter.Revision)
	}

	// 2. Full Submitted Action Fields on Structural 422 Errors (Item #5):
	// Insert a PlacementNone ("Modify only & continue") action before n_act_boss so it has a connected child.
	insRec := postForm("/draft/nodes/n_act_boss/insert-before", url.Values{"kind": {"action"}, "draft_revision": {"1"}}, true)
	if insRec.Code != http.StatusOK {
		t.Fatalf("insert action failed: %d", insRec.Code)
	}
	reNode := regexp.MustCompile(`id="node-(n_[0-9a-f]+)"`)
	m := reNode.FindStringSubmatch(insRec.Body.String())
	if len(m) != 2 {
		t.Fatal("could not locate inserted action node ID")
	}
	modID := m[1]

	drBefore422, _ := repo.Draft(context.Background())
	// Attempt to switch modID to terminal PlacementArchive while child n_act_boss is still connected -> structural 422,
	// while submitting mark_read=1 and flag=1. Both checkboxes MUST remain checked in the 422 HTML!
	badActionRec := postForm("/draft/nodes/"+modID, url.Values{
		"draft_revision": {strconv.FormatInt(drBefore422.Revision, 10)},
		"title":          {"Changed title on 422"},
		"placement":      {"archive"},
		"mark_read":      {"1"},
		"flag":           {"1"},
	}, true)
	if badActionRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on structural ErrBranchOccupied action update, got %d", badActionRec.Code)
	}
	badActionHTML := badActionRec.Body.String()
	for _, want := range []string{
		`Changed title on 422`,
		`<option value="archive" selected>`,
		`<input type="checkbox" name="mark_read" value="1" checked>`,
		`<input type="checkbox" name="flag" value="1" checked>`,
	} {
		if !strings.Contains(badActionHTML, want) {
			t.Fatalf("structural 422 HTML missing preserved action field %s", want)
		}
	}
}
