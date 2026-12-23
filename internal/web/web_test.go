package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
	"github.com/jstillwa/mailchute/internal/mailrun"
	webassets "github.com/jstillwa/mailchute/web"
	"golang.org/x/net/html"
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
func (g *stubGraph) GetMessageBody(context.Context, string, string, int, bool) (string, error) {
	return "", nil
}
func (g *stubGraph) FindByInternetMessageID(context.Context, string, string) ([]graph.MessageSummary, error) {
	return nil, nil
}
func (g *stubGraph) MoveMessage(_ context.Context, _, id, dest string) (graph.MoveResult, error) {
	m := g.messages[id]
	m.ParentFolderID = dest
	g.messages[id] = m
	return graph.MoveResult{
		ID:      id,
		WebLink: "https://outlook.office.com/mail/id/" + id,
	}, nil
}
func (g *stubGraph) GetWebLink(_ context.Context, _, id string) (string, error) {
	return "https://outlook.office.com/mail/id/" + id, nil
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

type stubIntegrationTransport struct {
	mu       sync.Mutex
	requests []*http.Request
	handler  func(*http.Request) (*http.Response, error)
}

func (rt *stubIntegrationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.requests = append(rt.requests, req.Clone(req.Context()))
	fn := rt.handler
	rt.mu.Unlock()

	if fn != nil {
		return fn(req)
	}
	return defaultStubIntegrationResponse(req), nil
}

func (rt *stubIntegrationTransport) setHandler(fn func(*http.Request) (*http.Response, error)) {
	rt.mu.Lock()
	rt.handler = fn
	rt.mu.Unlock()
}

func (rt *stubIntegrationTransport) callCount() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.requests)
}

func (rt *stubIntegrationTransport) reset() {
	rt.mu.Lock()
	rt.requests = nil
	rt.mu.Unlock()
}

func (rt *stubIntegrationTransport) lastRequest() *http.Request {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.requests) == 0 {
		return nil
	}
	return rt.requests[len(rt.requests)-1]
}

func jsonHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func defaultStubIntegrationResponse(req *http.Request) *http.Response {
	host := strings.ToLower(req.URL.Hostname())
	switch {
	case strings.HasSuffix(host, ".atlassian.net") && req.URL.Path == "/_edge/tenant_info":
		if strings.HasPrefix(host, "classic-") {
			return jsonHTTPResponse(http.StatusOK, `{"cloudId":"22222222-2222-3333-4444-555555555555"}`)
		}
		return jsonHTTPResponse(http.StatusOK, `{"cloudId":"11111111-2222-3333-4444-555555555555"}`)
	case host == "api.atlassian.com" && strings.Contains(req.URL.Path, "/ex/jira/22222222-2222-3333-4444-555555555555/"):
		return jsonHTTPResponse(http.StatusUnauthorized, `{"message":"unauthorized"}`)
	case host == "api.atlassian.com" && strings.Contains(req.URL.Path, "/rest/api/3/project/search"):
		return jsonHTTPResponse(http.StatusOK, `{"values":[]}`)
	case strings.HasSuffix(host, ".atlassian.net") && strings.Contains(req.URL.Path, "/rest/api/3/project/search"):
		return jsonHTTPResponse(http.StatusOK, `{"values":[]}`)
	case host == "hooks.slack.com":
		return jsonHTTPResponse(http.StatusOK, `{"ok":true}`)
	case strings.Contains(host, "powerplatform") || strings.Contains(host, "appsplatform"):
		return jsonHTTPResponse(http.StatusAccepted, `{}`)
	default:
		return jsonHTTPResponse(http.StatusOK, `{"ok":true}`)
	}
}

func newTestServerWithIntegration(
	t *testing.T,
	devMode bool,
	allowBody bool,
	rt *stubIntegrationTransport,
) (*Server, *db.DB, *auth.SessionManager, *stubGraph, *integration.Keystore, *integration.Registry, *stubIntegrationTransport) {
	t.Helper()
	return newTestServerWithBodyPolicy(t, devMode, func(string) bool { return allowBody }, rt)
}

func newTestServerWithBodyPolicy(
	t *testing.T,
	devMode bool,
	allowsBody func(providerID string) bool,
	rt *stubIntegrationTransport,
) (*Server, *db.DB, *auth.SessionManager, *stubGraph, *integration.Keystore, *integration.Registry, *stubIntegrationTransport) {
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

	ks, err := integration.NewKeystore([]byte("fedcba9876543210fedcba9876543210"))
	if err != nil {
		t.Fatal(err)
	}
	if rt == nil {
		rt = &stubIntegrationTransport{}
	}
	intClient := integration.NewSafeHTTPClient(integration.SafeClientConfig{
		Transport: rt,
		Timeout:   5 * time.Second,
	})
	intReg := integration.NewDefaultRegistry(integration.DefaultRegistryConfig{
		WebhookAllowedHosts: []string{"hooks.example.com", "alt.example.com", "*.webhooks.example"},
	})

	srv, err := NewServer(Config{
		DB:                  database,
		Sessions:            sessions,
		Coach:               stubCoach{},
		Decider:             stubDecider{},
		StormLimiter:        decider.NewStormLimiter(500, nil),
		Executor:            exec,
		WebhookHandler:      wh,
		Keystore:            ks,
		IntegrationClient:   intClient,
		IntegrationRegistry: intReg,
		AllowsBody:          allowsBody,
		OktaOrigin:          "https://idp.example.com",
		HooksHost:           "mailchute-hooks.example.com",
		DevMode:             devMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, database, sessions, sg, ks, intReg, rt
}

func newTestServer(t *testing.T, devMode bool) (*Server, *db.DB, *auth.SessionManager, *stubGraph) {
	t.Helper()
	srv, database, sessions, sg, _, _, _ := newTestServerWithIntegration(t, devMode, false, nil)
	return srv, database, sessions, sg
}

func seedNamedUser(t *testing.T, database *db.DB, sessions *auth.SessionManager, tag string, isAdmin bool) (db.User, *http.Cookie, string) {
	t.Helper()
	u, err := database.CreateUser(context.Background(), db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       "sub-" + t.Name() + "-" + tag,
		ADImmutableID: "ad-" + t.Name() + "-" + tag,
		EntraOID:      "oid-" + t.Name() + "-" + tag,
		Email:         tag + "@example.com",
		DisplayName:   "User " + tag,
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
		"/static/js/help-film.js",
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
		rec.Header().Get("Cache-Control") != "private, no-store" ||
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
	hooksBlocked := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/"},
		{http.MethodGet, "/login"},
		{http.MethodGet, "/admin"},
		{http.MethodGet, "/activity"},
		{http.MethodGet, "/static/css/base.css"},
		{http.MethodGet, "/health"},
		{http.MethodGet, "/integrations"},
		{http.MethodPost, "/integrations"},
		{http.MethodPost, "/integrations/conn_x/update"},
		{http.MethodPost, "/integrations/conn_x/test"},
		{http.MethodPost, "/integrations/conn_x/toggle"},
		{http.MethodPost, "/integrations/conn_x/delete"},
		{http.MethodPost, "/draft/nodes/n1/branches"},
	}
	for _, tc := range hooksBlocked {
		for _, host := range []string{"mailchute-hooks.example.com", "mailchute-hooks.example.com:443"} {
			hReq := httptest.NewRequest(tc.method, tc.path, nil)
			hReq.Host = host
			hRec := httptest.NewRecorder()
			srv.ServeHTTP(hRec, hReq)
			if hRec.Code != http.StatusNotFound {
				t.Fatalf("Hooks host %s %s (Host=%s) expected 404, got %d", tc.method, tc.path, host, hRec.Code)
			}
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
	proposalID := extractProposalID(t, turn2.Body.String())

	// Stale revision on apply -> 409
	applyStale := postFormA("/assistant/apply", url.Values{
		"draft_revision": {"2"},
		"proposal_id":    {proposalID},
		"mode":           {"top"},
	}, true)
	if applyStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale assistant apply, got %d", applyStale.Code)
	}

	// Valid revision 3 + proposal_id on apply -> 200 (rev 3 -> 4), splices ast_sw at root
	applyOK := postFormA("/assistant/apply", url.Values{
		"draft_revision": {"3"},
		"proposal_id":    {proposalID},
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
		`hx-post="/test/drop" hx-target="#board-fragment" hx-swap="outerMorph" hx-sync="#board-fragment:replace"`,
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

// -----------------------------------------------------------------------------
// Integration & Editor UI Test Helpers (HTML-First Form Inspection & Integration Seeding)
// -----------------------------------------------------------------------------

type parsedInput struct {
	Tag          string
	Name         string
	Type         string
	Value        string
	Autocomplete string
	Checked      bool
	Options      []string
}

type parsedForm struct {
	Action  string
	Method  string
	Inputs  []parsedInput
	Buttons []parsedInput
}

func parseHTMLDoc(t *testing.T, raw string) *html.Node {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse HTML: %v", err)
	}
	return doc
}

func htmlAttr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val, true
		}
	}
	return "", false
}

func walkHTML(n *html.Node, fn func(*html.Node)) {
	if n == nil {
		return
	}
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkHTML(c, fn)
	}
}

func parseForms(t *testing.T, raw string) []parsedForm {
	t.Helper()
	doc := parseHTMLDoc(t, raw)
	var forms []parsedForm
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "form" {
			return
		}
		action, _ := htmlAttr(n, "action")
		method, _ := htmlAttr(n, "method")
		f := parsedForm{Action: action, Method: strings.ToUpper(method)}
		walkHTML(n, func(el *html.Node) {
			if el.Type != html.ElementNode {
				return
			}
			switch el.Data {
			case "input":
				name, _ := htmlAttr(el, "name")
				typ, _ := htmlAttr(el, "type")
				val, _ := htmlAttr(el, "value")
				ac, _ := htmlAttr(el, "autocomplete")
				_, checked := htmlAttr(el, "checked")
				f.Inputs = append(f.Inputs, parsedInput{
					Tag:          "input",
					Name:         name,
					Type:         strings.ToLower(typ),
					Value:        val,
					Autocomplete: strings.ToLower(ac),
					Checked:      checked,
				})
			case "textarea":
				name, _ := htmlAttr(el, "name")
				var text string
				if el.FirstChild != nil && el.FirstChild.Type == html.TextNode {
					text = el.FirstChild.Data
				}
				f.Inputs = append(f.Inputs, parsedInput{
					Tag:   "textarea",
					Name:  name,
					Value: text,
				})
			case "select":
				name, _ := htmlAttr(el, "name")
				in := parsedInput{Tag: "select", Name: name}
				walkHTML(el, func(opt *html.Node) {
					if opt.Type == html.ElementNode && opt.Data == "option" {
						v, _ := htmlAttr(opt, "value")
						in.Options = append(in.Options, v)
						if _, sel := htmlAttr(opt, "selected"); sel {
							in.Value = v
						}
					}
				})
				f.Inputs = append(f.Inputs, in)
			case "button":
				name, _ := htmlAttr(el, "name")
				typ, _ := htmlAttr(el, "type")
				val, _ := htmlAttr(el, "value")
				f.Buttons = append(f.Buttons, parsedInput{
					Tag:   "button",
					Name:  name,
					Type:  strings.ToLower(typ),
					Value: val,
				})
			}
		})
		forms = append(forms, f)
	})
	return forms
}

func (f parsedForm) defaultValues() url.Values {
	vals := url.Values{}
	for _, in := range f.Inputs {
		if in.Name == "" {
			continue
		}
		if in.Tag == "input" && (in.Type == "checkbox" || in.Type == "radio") {
			if in.Checked {
				v := in.Value
				if v == "" {
					v = "on"
				}
				vals.Add(in.Name, v)
			}
			continue
		}
		vals.Set(in.Name, in.Value)
	}
	return vals
}

func (f parsedForm) hasInput(name string) bool {
	for _, in := range f.Inputs {
		if in.Name == name {
			return true
		}
	}
	return false
}

func (f parsedForm) setField(vals url.Values, candidates []string, value string) {
	for _, cand := range candidates {
		if f.hasInput(cand) {
			vals.Set(cand, value)
			return
		}
	}
	if len(candidates) > 0 {
		vals.Set(candidates[0], value)
	}
}

func findProviderCreateForm(t *testing.T, htmlStr, provider string) parsedForm {
	t.Helper()
	forms := parseForms(t, htmlStr)
	var fallback *parsedForm
	for i := range forms {
		f := forms[i]
		if f.Action != "/integrations" {
			continue
		}
		for _, in := range f.Inputs {
			if in.Name == "provider" {
				if in.Tag == "input" && in.Value == provider {
					return f
				}
				if in.Tag == "select" {
					for _, opt := range in.Options {
						if opt == provider {
							return f
						}
					}
					fallback = &forms[i]
				}
			}
		}
		if fallback == nil {
			fallback = &forms[i]
		}
	}
	if fallback != nil {
		return *fallback
	}
	t.Fatalf("no <form action=\"/integrations\"> found for provider %q", provider)
	return parsedForm{}
}

func findFormByAction(t *testing.T, htmlStr, action string) (parsedForm, bool) {
	t.Helper()
	for _, f := range parseForms(t, htmlStr) {
		if f.Action == action {
			return f, true
		}
	}
	return parsedForm{}, false
}

func seedConnectionDirect(
	t *testing.T,
	database *db.DB,
	ks *integration.Keystore,
	reg *integration.Registry,
	userID, providerID, name string,
	in integration.ConnectionInput,
) db.IntegrationConnection {
	t.Helper()
	prov, ok := reg.Get(providerID)
	if !ok {
		t.Fatalf("unknown provider %q", providerID)
	}
	vc, err := prov.ValidateConnection(in)
	if err != nil {
		t.Fatalf("ValidateConnection(%s): %v", providerID, err)
	}
	connID := "conn_" + randHex(8)
	ct, err := ks.Encrypt(vc.SecretsJSON, integration.ConnAAD(userID, connID, providerID, vc.Origin))
	if err != nil {
		t.Fatalf("Encrypt connection secrets: %v", err)
	}
	conn, err := database.ForUser(userID).CreateConnection(context.Background(), db.CreateConnectionInput{
		ID:                connID,
		Provider:          providerID,
		Name:              name,
		ConfigJSON:        vc.ConfigJSON,
		SecretsCiphertext: ct,
	})
	if err != nil {
		t.Fatalf("CreateConnection(%s): %v", providerID, err)
	}
	return conn
}

func doUIRequest(srv *Server, method, path string, cookie *http.Cookie, body string, headers map[string]string) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Host = "mailchute.example.com"
	if body != "" && (headers == nil || headers["Content-Type"] == "") {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func doUIFormPost(srv *Server, path string, cookie *http.Cookie, csrfTok string, vals url.Values, htmx bool) *httptest.ResponseRecorder {
	if vals == nil {
		vals = url.Values{}
	}
	if csrfTok != "" && vals.Get("csrf_token") == "" {
		vals.Set("csrf_token", csrfTok)
	}
	hdrs := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	if htmx {
		hdrs["HX-Request"] = "true"
	}
	return doUIRequest(srv, http.MethodPost, path, cookie, vals.Encode(), hdrs)
}

func followIfRedirect(srv *Server, rec *httptest.ResponseRecorder, cookie *http.Cookie) *httptest.ResponseRecorder {
	if rec.Code == http.StatusSeeOther || rec.Code == http.StatusFound {
		loc := rec.Header().Get("Location")
		if loc != "" {
			return doUIRequest(srv, http.MethodGet, loc, cookie, "", nil)
		}
	}
	return rec
}

// -----------------------------------------------------------------------------
// Integration & Editor UI Tests
// -----------------------------------------------------------------------------

func TestGlobalNonSafeMethodAuthCSRFAndBodyCap(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, csrfTok := seedNamedUser(t, database, sessions, "nonsafe", false)

	nonSafeMethods := []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	for _, method := range nonSafeMethods {
		// 1. Unauthenticated -> 401 Unauthorized (never falls through to 404/405).
		unauth := doUIRequest(srv, method, "/integrations", nil, "name=x", nil)
		if unauth.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s /integrations expected 401, got %d", method, unauth.Code)
		}

		// 2. Authenticated without CSRF -> 403 Forbidden.
		noCSRF := doUIRequest(srv, method, "/integrations", cookie, "name=x", nil)
		if noCSRF.Code != http.StatusForbidden {
			t.Fatalf("authenticated %s /integrations missing CSRF expected 403, got %d", method, noCSRF.Code)
		}

		// 3. Authenticated with bad CSRF -> 403 Forbidden.
		badCSRF := doUIRequest(srv, method, "/integrations", cookie, "csrf_token=wrong&name=x", map[string]string{
			"X-CSRF-Token": "wrong-token",
		})
		if badCSRF.Code != http.StatusForbidden {
			t.Fatalf("authenticated %s /integrations bad CSRF expected 403, got %d", method, badCSRF.Code)
		}

		// 4. Authenticated with cross-site Origin -> 403 Forbidden.
		badOrigin := doUIRequest(srv, method, "/integrations", cookie, "", map[string]string{
			"X-CSRF-Token": csrfTok,
			"Origin":       "https://evil.example",
		})
		if badOrigin.Code != http.StatusForbidden {
			t.Fatalf("authenticated %s /integrations cross-site Origin expected 403, got %d", method, badOrigin.Code)
		}

		// 5. Body cap (maxUIBodyBytes) enforced on every non-safe method.
		var readErr error
		wrapped := srv.withSecurityAndRecovery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, readErr = io.ReadAll(r.Body)
			if readErr != nil {
				http.Error(w, "too large", http.StatusRequestEntityTooLarge)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		oversized := strings.Repeat("a", maxUIBodyBytes+1024)
		req := httptest.NewRequest(method, "/integrations", strings.NewReader(oversized))
		req.Host = "mailchute.example.com"
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("X-CSRF-Token", csrfTok)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		var maxErr *http.MaxBytesError
		if !errors.As(readErr, &maxErr) {
			t.Fatalf("%s body > maxUIBodyBytes expected *http.MaxBytesError, got status=%d err=%v", method, rec.Code, readErr)
		}
	}

	// Safe methods remain allowed without CSRF.
	for _, safeMethod := range []string{http.MethodGet, http.MethodHead} {
		rec := doUIRequest(srv, safeMethod, "/health", nil, "", nil)
		if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
			t.Fatalf("safe method %s /health must not be blocked by non-safe guard, got %d", safeMethod, rec.Code)
		}
	}
}

func TestIntegrationsPageNavigationGuidesAndPasswordInputs(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedNamedUser(t, database, sessions, "intnav", false)

	// Unauthenticated GET /integrations redirects to /login (303).
	unauth := doUIRequest(srv, http.MethodGet, "/integrations", nil, "", nil)
	if unauth.Code != http.StatusSeeOther || unauth.Header().Get("Location") != "/login" {
		t.Fatalf("unauthenticated GET /integrations expected 303 -> /login, got %d loc=%q", unauth.Code, unauth.Header().Get("Location"))
	}

	// Authenticated GET / displays Integrations link in topbar nav.
	boardRec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if boardRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", boardRec.Code)
	}
	foundBoardNav := false
	walkHTML(parseHTMLDoc(t, boardRec.Body.String()), func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			if href, ok := htmlAttr(n, "href"); ok && href == "/integrations" {
				foundBoardNav = true
			}
		}
	})
	if !foundBoardNav {
		t.Fatal("expected Integrations nav link (href=\"/integrations\") in topbar on /")
	}

	// Authenticated GET /integrations returns 200 with strict CSP, no-store, single <h1>, active nav, guides, and password inputs.
	intRec := doUIRequest(srv, http.MethodGet, "/integrations", cookie, "", nil)
	if intRec.Code != http.StatusOK {
		t.Fatalf("GET /integrations expected 200, got %d", intRec.Code)
	}
	if !strings.Contains(intRec.Header().Get("Content-Security-Policy"), "script-src 'self'") ||
		intRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing strict CSP or no-store on /integrations: %+v", intRec.Header())
	}
	body := intRec.Body.String()
	if strings.Count(body, "<h1") != 1 {
		t.Fatalf("expected exactly 1 <h1> on /integrations, got %d", strings.Count(body, "<h1"))
	}

	// Active nav link has aria-current="page".
	activeNav := false
	passwordCount := 0
	walkHTML(parseHTMLDoc(t, body), func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if n.Data == "a" {
			href, _ := htmlAttr(n, "href")
			cur, _ := htmlAttr(n, "aria-current")
			if href == "/integrations" && cur == "page" {
				activeNav = true
			}
		}
		if n.Data == "input" {
			typ, _ := htmlAttr(n, "type")
			if strings.EqualFold(typ, "password") {
				passwordCount++
				ac, _ := htmlAttr(n, "autocomplete")
				if ac != "new-password" {
					name, _ := htmlAttr(n, "name")
					t.Fatalf("password input %q must set autocomplete=\"new-password\", got %q", name, ac)
				}
			}
		}
	})
	if !activeNav {
		t.Fatal("expected Integrations nav link to carry aria-current=\"page\" on /integrations")
	}
	if passwordCount < 3 {
		t.Fatalf("expected secret inputs (Slack/Teams URL, Webhook bearer token, Jira API token) to use type=\"password\", found only %d", passwordCount)
	}

	// Slack Workflow Builder variable copy guide.
	lower := strings.ToLower(body)
	if !strings.Contains(lower, "workflow builder") {
		t.Fatal("expected Slack Workflow Builder guide on /integrations")
	}
	for _, slackVar := range []string{"from", "subject", "body_preview", "folder", "message"} {
		if !strings.Contains(body, slackVar) {
			t.Fatalf("expected Slack variable %q in Workflow Builder variable copy guide", slackVar)
		}
	}

	// Jira Cloud classic-scope guidance.
	for _, scope := range []string{"read:jira-work", "write:jira-work"} {
		if !strings.Contains(body, scope) {
			t.Fatalf("expected Jira Cloud scope guidance %q on /integrations", scope)
		}
	}
}

func TestIntegrationsCreateAllProvidersOneTimeSecretAndCanarySafety(t *testing.T) {
	srv, database, sessions, _, _, _, rt := newTestServerWithIntegration(t, false, false, nil)
	alice, cookie, csrfTok := seedNamedUser(t, database, sessions, "alice-create", false)
	repo := database.ForUser(alice.ID)

	pageRec := doUIRequest(srv, http.MethodGet, "/integrations", cookie, "", nil)
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /integrations failed: %d", pageRec.Code)
	}
	pageHTML := pageRec.Body.String()

	const (
		canaryWebhookPath = "CANARYWEBHOOKPATH999"
		canarySlackSecret = "CANARYSLACKSECRET999"
		canaryTeamsSig    = "CANARYTEAMSSIG999"
		canaryJiraScoped  = "ATATT3xCANARYJIRASCOPED999"
		canaryJiraClassic = "ATATT3xCANARYJIRACLASSIC999"
	)

	// 1. Webhook (HMAC): probes TestConnection, shows one-time whsec_ banner, never leaks on reload or in Location.
	rt.reset()
	whForm := findProviderCreateForm(t, pageHTML, "webhook")
	whVals := whForm.defaultValues()
	whVals.Set("provider", "webhook")
	whForm.setField(whVals, []string{"name"}, "Ops Webhook")
	whForm.setField(whVals, []string{"url", "webhook_url", "endpoint_url"}, "https://hooks.example.com/in/"+canaryWebhookPath)
	whForm.setField(whVals, []string{"auth_mode", "auth"}, "hmac")
	whRec := doUIFormPost(srv, "/integrations", cookie, csrfTok, whVals, false)
	if whRec.Code != http.StatusOK && whRec.Code != http.StatusCreated {
		t.Fatalf("Webhook HMAC create expected 200/201 rendering one-time whsec_ banner (not redirect), got %d loc=%q body=%.240s",
			whRec.Code, whRec.Header().Get("Location"), whRec.Body.String())
	}
	if strings.Contains(whRec.Header().Get("Location"), "whsec_") {
		t.Fatal("whsec_ secret must NEVER appear in Location header")
	}
	if rt.callCount() == 0 {
		t.Fatal("expected POST /integrations to probe Provider.TestConnection for Webhook")
	}
	if last := rt.lastRequest(); last == nil || last.Header.Get("webhook-signature") == "" {
		t.Fatal("expected Webhook HMAC TestConnection probe to include webhook-signature header")
	}
	reWhsec := regexp.MustCompile(`whsec_[A-Za-z0-9+/=_-]+`)
	whsecMatch := reWhsec.FindString(whRec.Body.String())
	if whsecMatch == "" {
		t.Fatalf("expected one-time whsec_ secret banner in Webhook create response, body=%.300s", whRec.Body.String())
	}
	if strings.Contains(whRec.Body.String(), canaryWebhookPath) {
		t.Fatal("canary webhook URL path leaked into create response")
	}

	// Reload GET /integrations: masked host/mode visible, whsec_ and canary URL MUST NOT appear.
	reloadRec := doUIRequest(srv, http.MethodGet, "/integrations", cookie, "", nil)
	reloadHTML := reloadRec.Body.String()
	if !strings.Contains(reloadHTML, "Ops Webhook") || !strings.Contains(reloadHTML, "hooks.example.com") {
		t.Fatalf("expected connection name and masked host hint on reload, got %.300s", reloadHTML)
	}
	if strings.Contains(reloadHTML, whsecMatch) || strings.Contains(reloadHTML, "whsec_") {
		t.Fatal("one-time whsec_ secret leaked on subsequent GET /integrations reload")
	}
	if strings.Contains(reloadHTML, canaryWebhookPath) {
		t.Fatal("canary webhook secret URL path leaked on GET /integrations reload")
	}

	// 2. Slack Workflow Builder trigger connection.
	rt.reset()
	slForm := findProviderCreateForm(t, pageHTML, "slack")
	slVals := slForm.defaultValues()
	slVals.Set("provider", "slack")
	slForm.setField(slVals, []string{"name"}, "Alerts Slack")
	slForm.setField(slVals, []string{"url", "trigger_url", "webhook_url"}, "https://hooks.slack.com/triggers/T11111111/B22222222/"+canarySlackSecret)
	slRec := doUIFormPost(srv, "/integrations", cookie, csrfTok, slVals, false)
	if slRec.Code != http.StatusSeeOther && slRec.Code != http.StatusOK && slRec.Code != http.StatusCreated {
		t.Fatalf("Slack create failed: code=%d body=%.240s", slRec.Code, slRec.Body.String())
	}
	if strings.Contains(slRec.Header().Get("Location"), canarySlackSecret) || strings.Contains(slRec.Body.String(), canarySlackSecret) {
		t.Fatal("Slack canary secret leaked in create response")
	}
	if rt.callCount() == 0 {
		t.Fatal("expected Slack create to probe TestConnection")
	}

	// 3. Teams Power Automate connection.
	rt.reset()
	tmForm := findProviderCreateForm(t, pageHTML, "teams")
	tmVals := tmForm.defaultValues()
	tmVals.Set("provider", "teams")
	tmForm.setField(tmVals, []string{"name"}, "Alerts Teams")
	tmForm.setField(tmVals, []string{"url", "trigger_url", "webhook_url"},
		"https://default123.environment.api.powerplatform.com/powerautomate/automations/direct/workflows/abc/triggers/manual/paths/invoke?api-version=1&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig="+canaryTeamsSig)
	tmRec := doUIFormPost(srv, "/integrations", cookie, csrfTok, tmVals, false)
	if tmRec.Code != http.StatusSeeOther && tmRec.Code != http.StatusOK && tmRec.Code != http.StatusCreated {
		t.Fatalf("Teams create failed: code=%d body=%.240s", tmRec.Code, tmRec.Body.String())
	}
	if strings.Contains(tmRec.Header().Get("Location"), canaryTeamsSig) || strings.Contains(tmRec.Body.String(), canaryTeamsSig) {
		t.Fatal("Teams canary ?sig= leaked in create response")
	}
	if rt.callCount() == 0 {
		t.Fatal("expected Teams create to probe TestConnection")
	}

	// 4. Jira Cloud scoped auto-detect (tenant_info -> api.atlassian.com/ex/jira/<uuid>/rest/api/3).
	rt.reset()
	jrForm := findProviderCreateForm(t, pageHTML, "jira")
	jrScopedVals := jrForm.defaultValues()
	jrScopedVals.Set("provider", "jira")
	jrForm.setField(jrScopedVals, []string{"name"}, "Jira Scoped")
	jrForm.setField(jrScopedVals, []string{"site_host", "jira_site_host", "host"}, "scoped-acme.atlassian.net")
	jrForm.setField(jrScopedVals, []string{"email", "jira_email"}, "bot@acme.com")
	jrForm.setField(jrScopedVals, []string{"api_token", "jira_api_token", "token"}, canaryJiraScoped)
	jrScopedRec := doUIFormPost(srv, "/integrations", cookie, csrfTok, jrScopedVals, false)
	if jrScopedRec.Code != http.StatusSeeOther && jrScopedRec.Code != http.StatusOK && jrScopedRec.Code != http.StatusCreated {
		t.Fatalf("Jira scoped create failed: code=%d body=%.240s", jrScopedRec.Code, jrScopedRec.Body.String())
	}

	// 5. Jira Cloud classic fallback (scoped returns 401 -> falls back to classic-acme.atlassian.net/rest/api/3).
	jrClassicVals := jrForm.defaultValues()
	jrClassicVals.Set("provider", "jira")
	jrForm.setField(jrClassicVals, []string{"name"}, "Jira Classic")
	jrForm.setField(jrClassicVals, []string{"site_host", "jira_site_host", "host"}, "classic-acme.atlassian.net")
	jrForm.setField(jrClassicVals, []string{"email", "jira_email"}, "bot@acme.com")
	jrForm.setField(jrClassicVals, []string{"api_token", "jira_api_token", "token"}, canaryJiraClassic)
	jrClassicRec := doUIFormPost(srv, "/integrations", cookie, csrfTok, jrClassicVals, false)
	if jrClassicRec.Code != http.StatusSeeOther && jrClassicRec.Code != http.StatusOK && jrClassicRec.Code != http.StatusCreated {
		t.Fatalf("Jira classic create failed: code=%d body=%.240s", jrClassicRec.Code, jrClassicRec.Body.String())
	}

	// Verify DB connections and Jira auto-detected api_base_url values.
	conns, err := repo.ListConnections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(conns) != 5 {
		t.Fatalf("expected 5 active connections in DB, got %d", len(conns))
	}
	var slackConnID string
	var scopedOK, classicOK bool
	for _, c := range conns {
		if c.Provider == "slack" {
			slackConnID = c.ID
		}
		if c.Provider == "jira" {
			var cfg struct {
				APIBaseURL string `json:"api_base_url"`
			}
			_ = json.Unmarshal(c.ConfigJSON, &cfg)
			if c.Name == "Jira Scoped" && cfg.APIBaseURL == "https://api.atlassian.com/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3" {
				scopedOK = true
			}
			if c.Name == "Jira Classic" && cfg.APIBaseURL == "https://classic-acme.atlassian.net/rest/api/3" {
				classicOK = true
			}
		}
	}
	if !scopedOK || !classicOK {
		t.Fatalf("Jira auto-detection failed: scopedOK=%v classicOK=%v", scopedOK, classicOK)
	}

	// GET /integrations must NEVER leak any canary secrets in HTML or form input values.
	finalRec := doUIRequest(srv, http.MethodGet, "/integrations", cookie, "", nil)
	finalHTML := finalRec.Body.String()
	for _, canary := range []string{canaryWebhookPath, canarySlackSecret, canaryTeamsSig, canaryJiraScoped, canaryJiraClassic, whsecMatch} {
		if strings.Contains(finalHTML, canary) {
			t.Fatalf("canary secret %q leaked into GET /integrations HTML", canary)
		}
	}

	// POST /integrations/{id}/test: success + scrubbed error on downstream 401/transport error (never leaks canary).
	rt.reset()
	testOKRec := doUIFormPost(srv, "/integrations/"+slackConnID+"/test", cookie, csrfTok, nil, false)
	if testOKRec.Code != http.StatusSeeOther && testOKRec.Code != http.StatusOK {
		t.Fatalf("POST /integrations/{id}/test expected 303/200, got %d", testOKRec.Code)
	}
	if rt.callCount() == 0 {
		t.Fatal("expected POST /integrations/{id}/test to execute Provider.TestConnection")
	}

	rt.setHandler(func(req *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("dial failed for secret %s", canarySlackSecret)
	})
	testErrRec := doUIFormPost(srv, "/integrations/"+slackConnID+"/test", cookie, csrfTok, nil, false)
	testErrPage := followIfRedirect(srv, testErrRec, cookie)
	for _, s := range []string{testErrRec.Header().Get("Location"), testErrRec.Body.String(), testErrPage.Body.String()} {
		if strings.Contains(s, canarySlackSecret) {
			t.Fatal("canary secret leaked into POST /integrations/{id}/test error output")
		}
	}
}

func TestIntegrationsUpdateINV6CrossUserINV7ToggleAndSoftDelete(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()
	alice, aliceCookie, aliceCSRF := seedNamedUser(t, database, sessions, "alice-upd", false)
	_, bobCookie, bobCSRF := seedNamedUser(t, database, sessions, "bob-upd", false)
	aliceRepo := database.ForUser(alice.ID)

	// Seed Alice's Webhook (HMAC), Webhook (Bearer), and Jira connections.
	whHMAC := seedConnectionDirect(t, database, ks, reg, alice.ID, "webhook", "Ops HMAC", integration.ConnectionInput{
		URL:      config.Secret("https://hooks.example.com/in/hmac1"),
		AuthMode: "hmac",
	})
	whBearer := seedConnectionDirect(t, database, ks, reg, alice.ID, "webhook", "Ops Bearer", integration.ConnectionInput{
		URL:         config.Secret("https://hooks.example.com/in/bearer1"),
		AuthMode:    "bearer",
		BearerToken: config.Secret("BEARER_ORIG_SECRET"),
	})
	jiraConn := seedConnectionDirect(t, database, ks, reg, alice.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("JIRA_ORIG_TOKEN"),
	})

	intPage := doUIRequest(srv, http.MethodGet, "/integrations", aliceCookie, "", nil)
	if intPage.Code != http.StatusOK {
		t.Fatalf("GET /integrations failed: %d", intPage.Code)
	}
	intHTML := intPage.Body.String()

	// 1. Rename without changing origin/mode succeeds without re-entering secret and preserves ciphertext.
	updForm, hasUpdForm := findFormByAction(t, intHTML, "/integrations/"+whHMAC.ID+"/update")
	renameVals := url.Values{}
	if hasUpdForm {
		renameVals = updForm.defaultValues()
		updForm.setField(renameVals, []string{"name"}, "Ops HMAC Renamed")
	} else {
		renameVals.Set("name", "Ops HMAC Renamed")
		renameVals.Set("auth_mode", "hmac")
	}
	renameRec := doUIFormPost(srv, "/integrations/"+whHMAC.ID+"/update", aliceCookie, aliceCSRF, renameVals, false)
	if renameRec.Code != http.StatusSeeOther && renameRec.Code != http.StatusOK {
		t.Fatalf("rename without changing origin/mode expected 303/200, got %d body=%.200s", renameRec.Code, renameRec.Body.String())
	}
	afterRename, err := aliceRepo.GetConnection(ctx, whHMAC.ID)
	if err != nil || afterRename.Name != "Ops HMAC Renamed" || len(afterRename.SecretsCiphertext) == 0 {
		t.Fatalf("rename failed to persist name or wiped secret: err=%v conn=%+v", err, afterRename)
	}

	// 2. INV-6: Changing Webhook HMAC host without rotating secret -> 422.
	hostChangeVals := url.Values{"name": {"Ops HMAC Renamed"}, "url": {"https://alt.example.com/in/hmac1"}, "auth_mode": {"hmac"}}
	if hasUpdForm {
		hostChangeVals = updForm.defaultValues()
		updForm.setField(hostChangeVals, []string{"name"}, "Ops HMAC Renamed")
		updForm.setField(hostChangeVals, []string{"url", "webhook_url", "endpoint_url"}, "https://alt.example.com/in/hmac1")
		updForm.setField(hostChangeVals, []string{"auth_mode", "auth"}, "hmac")
		hostChangeVals.Del("rotate_secret")
	}
	hostChangeRec := doUIFormPost(srv, "/integrations/"+whHMAC.ID+"/update", aliceCookie, aliceCSRF, hostChangeVals, false)
	if hostChangeRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("INV-6: Webhook HMAC origin change without rotate_secret expected 422, got %d", hostChangeRec.Code)
	}

	// 3. INV-6: Changing Webhook auth_mode (hmac -> bearer) without fresh bearer_token -> 422.
	modeChangeVals := url.Values{"name": {"Ops HMAC Renamed"}, "auth_mode": {"bearer"}}
	if hasUpdForm {
		modeChangeVals = updForm.defaultValues()
		updForm.setField(modeChangeVals, []string{"auth_mode", "auth"}, "bearer")
		updForm.setField(modeChangeVals, []string{"bearer_token", "token"}, "")
	}
	modeChangeRec := doUIFormPost(srv, "/integrations/"+whHMAC.ID+"/update", aliceCookie, aliceCSRF, modeChangeVals, false)
	if modeChangeRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("INV-6: Webhook auth_mode change without fresh credential expected 422, got %d", modeChangeRec.Code)
	}

	// 4. INV-6: Changing Webhook Bearer host without fresh bearer_token -> 422.
	bearerHostVals := url.Values{"name": {"Ops Bearer"}, "url": {"https://alt.example.com/in/bearer1"}, "auth_mode": {"bearer"}}
	if bf, ok := findFormByAction(t, intHTML, "/integrations/"+whBearer.ID+"/update"); ok {
		bearerHostVals = bf.defaultValues()
		bf.setField(bearerHostVals, []string{"url", "webhook_url", "endpoint_url"}, "https://alt.example.com/in/bearer1")
		bf.setField(bearerHostVals, []string{"bearer_token", "token"}, "")
	}
	bearerHostRec := doUIFormPost(srv, "/integrations/"+whBearer.ID+"/update", aliceCookie, aliceCSRF, bearerHostVals, false)
	if bearerHostRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("INV-6: Webhook Bearer origin change without fresh bearer_token expected 422, got %d", bearerHostRec.Code)
	}

	// 5. INV-6: Changing Jira site_host without fresh api_token -> 422.
	jiraHostVals := url.Values{"name": {"Ops Jira"}, "site_host": {"other-acme.atlassian.net"}, "email": {"bot@acme.com"}}
	if jf, ok := findFormByAction(t, intHTML, "/integrations/"+jiraConn.ID+"/update"); ok {
		jiraHostVals = jf.defaultValues()
		jf.setField(jiraHostVals, []string{"site_host", "jira_site_host", "host"}, "other-acme.atlassian.net")
		jf.setField(jiraHostVals, []string{"api_token", "jira_api_token", "token"}, "")
	}
	jiraHostRec := doUIFormPost(srv, "/integrations/"+jiraConn.ID+"/update", aliceCookie, aliceCSRF, jiraHostVals, false)
	if jiraHostRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("INV-6: Jira site_host change without fresh api_token expected 422, got %d", jiraHostRec.Code)
	}

	// 6. INV-6: Changing provider on update -> 422.
	provChangeVals := url.Values{"name": {"Switch Provider"}, "provider": {"slack"}}
	provChangeRec := doUIFormPost(srv, "/integrations/"+whHMAC.ID+"/update", aliceCookie, aliceCSRF, provChangeVals, false)
	if provChangeRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("INV-6: changing provider on update expected 422, got %d", provChangeRec.Code)
	}
	stillHMAC, _ := aliceRepo.GetConnection(ctx, whHMAC.ID)
	if stillHMAC.Provider != "webhook" || stillHMAC.Name != "Ops HMAC Renamed" {
		t.Fatalf("rejected 422 updates mutated connection: %+v", stillHMAC)
	}

	// 7. INV-7: Cross-user update, test, toggle, delete (Bob targeting Alice's conn_id) -> 404 & no mutation.
	for _, tc := range []struct {
		path string
		vals url.Values
	}{
		{"/integrations/" + whHMAC.ID + "/update", url.Values{"name": {"Hijacked"}}},
		{"/integrations/" + whHMAC.ID + "/test", nil},
		{"/integrations/" + whHMAC.ID + "/toggle", nil},
		{"/integrations/" + whHMAC.ID + "/delete", nil},
	} {
		rec := doUIFormPost(srv, tc.path, bobCookie, bobCSRF, tc.vals, false)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("INV-7: cross-user POST %s expected 404, got %d", tc.path, rec.Code)
		}
	}
	aliceCheck, _ := aliceRepo.GetConnection(ctx, whHMAC.ID)
	if aliceCheck.Name != "Ops HMAC Renamed" || aliceCheck.Status != db.ConnActive {
		t.Fatalf("INV-7: cross-user requests mutated Alice's connection: %+v", aliceCheck)
	}

	// 8. Toggle active -> paused, inject errors, toggle paused -> active resets consecutive_errors & last_error.
	pauseRec := doUIFormPost(srv, "/integrations/"+whHMAC.ID+"/toggle", aliceCookie, aliceCSRF, nil, false)
	if pauseRec.Code != http.StatusSeeOther && pauseRec.Code != http.StatusOK {
		t.Fatalf("toggle active -> paused failed: %d", pauseRec.Code)
	}
	pausedConn, _ := aliceRepo.GetConnection(ctx, whHMAC.ID)
	if pausedConn.Status != db.ConnPaused {
		t.Fatalf("expected connection status paused, got %s", pausedConn.Status)
	}
	if _, err := database.RecordConnectionError(ctx, whHMAC.ID, "webhook returned HTTP 500", 5); err != nil {
		t.Fatal(err)
	}
	resumeRec := doUIFormPost(srv, "/integrations/"+whHMAC.ID+"/toggle", aliceCookie, aliceCSRF, nil, false)
	if resumeRec.Code != http.StatusSeeOther && resumeRec.Code != http.StatusOK {
		t.Fatalf("toggle paused -> active failed: %d", resumeRec.Code)
	}
	resumedConn, _ := aliceRepo.GetConnection(ctx, whHMAC.ID)
	if resumedConn.Status != db.ConnActive || resumedConn.ConsecutiveErrors != 0 || resumedConn.LastError != "" {
		t.Fatalf("resume must set active and reset errors: status=%s errs=%d lastErr=%q",
			resumedConn.Status, resumedConn.ConsecutiveErrors, resumedConn.LastError)
	}

	// 9. Soft-delete wipes ciphertext, sets status='deleted', removes from GET /integrations.
	delRec := doUIFormPost(srv, "/integrations/"+whHMAC.ID+"/delete", aliceCookie, aliceCSRF, nil, false)
	if delRec.Code != http.StatusSeeOther && delRec.Code != http.StatusOK {
		t.Fatalf("delete connection failed: %d", delRec.Code)
	}
	deletedConn, err := aliceRepo.GetConnection(ctx, whHMAC.ID)
	if err != nil {
		t.Fatal(err)
	}
	if deletedConn.Status != db.ConnDeleted || len(deletedConn.SecretsCiphertext) != 0 {
		t.Fatalf("soft-delete must set deleted and wipe secrets_ciphertext: status=%s ctLen=%d",
			deletedConn.Status, len(deletedConn.SecretsCiphertext))
	}
	afterDelHTML := doUIRequest(srv, http.MethodGet, "/integrations", aliceCookie, "", nil).Body.String()
	if strings.Contains(afterDelHTML, "Ops HMAC Renamed") {
		t.Fatal("soft-deleted connection still rendered on GET /integrations")
	}
}

func TestIntegrationsPerUserRateLimit(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)

	// Subtest A: POST /integrations/{id}/test -> 10/min per user, 11th returns 429, other user unaffected.
	userA, cookieA, csrfA := seedNamedUser(t, database, sessions, "rl-test-a", false)
	userB, cookieB, csrfB := seedNamedUser(t, database, sessions, "rl-test-b", false)
	connA := seedConnectionDirect(t, database, ks, reg, userA.ID, "slack", "Slack A", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/SECRETAAA"),
	})
	connB := seedConnectionDirect(t, database, ks, reg, userB.ID, "slack", "Slack B", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/SECRETBBB"),
	})

	for i := 1; i <= 10; i++ {
		rec := doUIFormPost(srv, "/integrations/"+connA.ID+"/test", cookieA, csrfA, nil, false)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("call %d/10 to POST /integrations/{id}/test unexpectedly rate-limited (429)", i)
		}
	}
	rec11 := doUIFormPost(srv, "/integrations/"+connA.ID+"/test", cookieA, csrfA, nil, false)
	if rec11.Code != http.StatusTooManyRequests {
		t.Fatalf("11th rapid POST /integrations/{id}/test expected 429, got %d", rec11.Code)
	}
	recB := doUIFormPost(srv, "/integrations/"+connB.ID+"/test", cookieB, csrfB, nil, false)
	if recB.Code == http.StatusTooManyRequests {
		t.Fatal("User B must not be rate-limited by User A's test burst")
	}

	// Subtest B: POST /integrations -> 10/min per user, 11th returns 429, other user unaffected.
	userC, cookieC, csrfC := seedNamedUser(t, database, sessions, "rl-create-c", false)
	userD, cookieD, csrfD := seedNamedUser(t, database, sessions, "rl-create-d", false)
	_ = userC
	_ = userD
	pageHTML := doUIRequest(srv, http.MethodGet, "/integrations", cookieC, "", nil).Body.String()
	slForm := findProviderCreateForm(t, pageHTML, "slack")

	makeSlackCreateVals := func(idx int) url.Values {
		v := slForm.defaultValues()
		v.Del("csrf_token")
		v.Set("provider", "slack")
		slForm.setField(v, []string{"name"}, fmt.Sprintf("Slack %d", idx))
		slForm.setField(v, []string{"url", "trigger_url", "webhook_url"}, fmt.Sprintf("https://hooks.slack.com/triggers/T1/B1/SECRET%03d", idx))
		return v
	}

	for i := 1; i <= 10; i++ {
		rec := doUIFormPost(srv, "/integrations", cookieC, csrfC, makeSlackCreateVals(i), false)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("call %d/10 to POST /integrations unexpectedly rate-limited (429)", i)
		}
	}
	recC11 := doUIFormPost(srv, "/integrations", cookieC, csrfC, makeSlackCreateVals(11), false)
	if recC11.Code != http.StatusTooManyRequests {
		t.Fatalf("11th rapid POST /integrations expected 429, got %d", recC11.Code)
	}
	recD1 := doUIFormPost(srv, "/integrations", cookieD, csrfD, makeSlackCreateVals(1), false)
	if recD1.Code == http.StatusTooManyRequests {
		t.Fatal("User D must not be rate-limited by User C's create burst")
	}
}

func TestBoardMenusAndNodeBranchesAndInsertBeforeRules(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "board-menus", false)
	repo := database.ForUser(user.ID)

	// Seed a paused connection first, then an active connection — kind=integration MUST auto-select the first ACTIVE one.
	pausedConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Paused Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/PAUSED111"),
	})
	if err := repo.SetConnectionStatus(ctx, pausedConn.ID, db.ConnPaused, false); err != nil {
		t.Fatal(err)
	}
	activeConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Active Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/ACTIVE222"),
	})

	// 1. Check + Insert step menu on default board includes both "and" and "integration".
	initRec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if initRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", initRec.Code)
	}
	insertFormCount := 0
	for _, f := range parseForms(t, initRec.Body.String()) {
		if strings.HasSuffix(f.Action, "/insert-before") {
			insertFormCount++
			hasAnd, hasInt := false, false
			for _, b := range f.Buttons {
				if b.Name == "kind" && b.Value == "and" {
					hasAnd = true
				}
				if b.Name == "kind" && b.Value == "integration" {
					hasInt = true
				}
			}
			if !hasAnd {
				t.Fatalf("+ Insert step form %q must include kind=and", f.Action)
			}
			if !hasInt {
				t.Fatalf("+ Insert step form %q must include kind=integration", f.Action)
			}
		}
	}
	if insertFormCount == 0 {
		t.Fatal("expected at least one /insert-before form on default board")
	}

	// POST /draft/nodes/n_boss/insert-before with kind=integration succeeds, auto-selects first ACTIVE connection,
	// sets ContinueNext=true, and points NextID at n_boss.
	dr, _ := repo.Draft(ctx)
	intIns := doUIFormPost(srv, "/draft/nodes/n_boss/insert-before", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"kind":           {"integration"},
	}, true)
	if intIns.Code != http.StatusOK {
		t.Fatalf("insert-before with kind=integration expected 200, got %d body=%.200s", intIns.Code, intIns.Body.String())
	}
	dr, _ = repo.Draft(ctx)
	insWF, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse draft after insert-before integration: %v", err)
	}
	insInt := insWF.Nodes[insWF.RootID]
	if insInt == nil || insInt.Type != ir.TypeIntegration || insInt.Integration == nil {
		t.Fatalf("expected root TypeIntegration after insert-before, got %+v", insInt)
	}
	if insInt.Integration.ConnectionID != activeConn.ID {
		t.Fatalf("insert-before integration ConnectionID = %q, want active %q", insInt.Integration.ConnectionID, activeConn.ID)
	}
	if !insInt.Integration.ContinueNext || insInt.Integration.NextID != "n_boss" {
		t.Fatalf("insert-before integration ContinueNext=%v NextID=%q, want true / n_boss", insInt.Integration.ContinueNext, insInt.Integration.NextID)
	}

	// Server-side: POST /draft/nodes/n_boss/insert-before with kind=and succeeds!
	okIns := doUIFormPost(srv, "/draft/nodes/n_boss/insert-before", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"kind":           {"and"},
	}, true)
	if okIns.Code != http.StatusOK {
		t.Fatalf("insert-before with kind=and expected 200, got %d body=%.200s", okIns.Code, okIns.Body.String())
	}

	// 2. Load empty template -> verify + Add first step menu includes both "and" and "integration".
	dr, _ = repo.Draft(ctx)
	loadEmpty := doUIFormPost(srv, "/templates/load", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"template":       {"empty"},
	}, true)
	if loadEmpty.Code != http.StatusOK {
		t.Fatalf("load empty template failed: %d", loadEmpty.Code)
	}
	checkAddStepMenu := func(htmlStr, ctxLabel string) {
		t.Helper()
		foundAdd := false
		for _, f := range parseForms(t, htmlStr) {
			if f.Action != "/draft/nodes" {
				continue
			}
			foundAdd = true
			hasAnd, hasInt := false, false
			for _, b := range f.Buttons {
				if b.Name == "kind" && b.Value == "and" {
					hasAnd = true
				}
				if b.Name == "kind" && b.Value == "integration" {
					hasInt = true
				}
			}
			if !hasAnd || !hasInt {
				t.Fatalf("%s + Add step form must include both kind=and (%v) and kind=integration (%v)", ctxLabel, hasAnd, hasInt)
			}
		}
		if !foundAdd {
			t.Fatalf("%s expected at least one /draft/nodes form", ctxLabel)
		}
	}
	checkAddStepMenu(loadEmpty.Body.String(), "empty board")

	// 3. POST /draft/nodes kind=and adds valid 2-lane And node; its open lanes expose + Add step with and & integration.
	dr, _ = repo.Draft(ctx)
	addAndRec := doUIFormPost(srv, "/draft/nodes", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"parent_id":      {""},
		"branch_id":      {""},
		"kind":           {"and"},
	}, true)
	if addAndRec.Code != http.StatusOK {
		t.Fatalf("add kind=and failed: code=%d body=%.200s", addAndRec.Code, addAndRec.Body.String())
	}
	checkAddStepMenu(addAndRec.Body.String(), "And open lanes")

	dr, _ = repo.Draft(ctx)
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatal(err)
	}
	andNode := wf.Nodes[wf.RootID]
	if andNode == nil || andNode.Type != ir.TypeAnd || andNode.And == nil || len(andNode.And.Branches) != 2 {
		t.Fatalf("expected root 2-lane And node, got %+v", andNode)
	}
	andID := andNode.ID
	branch0ID := andNode.And.Branches[0].ID

	// 4. POST /draft/nodes kind=integration auto-selects user's first ACTIVE connection.
	addIntRec := doUIFormPost(srv, "/draft/nodes", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"parent_id":      {string(andID)},
		"branch_id":      {branch0ID},
		"kind":           {"integration"},
	}, true)
	if addIntRec.Code != http.StatusOK {
		t.Fatalf("add kind=integration failed: code=%d body=%.200s", addIntRec.Code, addIntRec.Body.String())
	}
	dr, _ = repo.Draft(ctx)
	wf, _ = ir.Parse(dr.IRJSON)
	intID := wf.Nodes[andID].And.Branches[0].NextID
	intNode := wf.Nodes[intID]
	if intNode == nil || intNode.Type != ir.TypeIntegration || intNode.Integration == nil {
		t.Fatalf("expected TypeIntegration child on lane 0, got %+v", intNode)
	}
	if intNode.Integration.ConnectionID != activeConn.ID {
		t.Fatalf("kind=integration must auto-select first active connection %q, got %q", activeConn.ID, intNode.Integration.ConnectionID)
	}

	// 5. POST /draft/nodes/{id}/branches: CSRF 403, stale rev 409, add up to 4 (5th -> 422), delete down to 2 (at 2 -> 422).
	noCSRF := doUIRequest(srv, http.MethodPost, "/draft/nodes/"+string(andID)+"/branches", cookie, "op=add&draft_revision="+strconv.FormatInt(dr.Revision, 10), nil)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("branches missing CSRF expected 403, got %d", noCSRF.Code)
	}

	staleRev := doUIFormPost(srv, "/draft/nodes/"+string(andID)+"/branches", cookie, csrfTok, url.Values{
		"draft_revision": {"999"},
		"op":             {"add"},
		"label":          {"Stale lane"},
	}, true)
	if staleRev.Code != http.StatusConflict {
		t.Fatalf("branches stale draft_revision expected 409, got %d", staleRev.Code)
	}

	// Add 3rd and 4th branch.
	for wantCount := 3; wantCount <= 4; wantCount++ {
		dr, _ = repo.Draft(ctx)
		rec := doUIFormPost(srv, "/draft/nodes/"+string(andID)+"/branches", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
			"op":             {"add"},
			"label":          {fmt.Sprintf("Lane %d", wantCount)},
		}, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("add branch to %d expected 200, got %d body=%.200s", wantCount, rec.Code, rec.Body.String())
		}
		dr, _ = repo.Draft(ctx)
		wf, _ = ir.Parse(dr.IRJSON)
		if got := len(wf.Nodes[andID].And.Branches); got != wantCount {
			t.Fatalf("expected %d branches after op=add, got %d", wantCount, got)
		}
	}

	// 5th branch -> 422.
	dr, _ = repo.Draft(ctx)
	fifthRec := doUIFormPost(srv, "/draft/nodes/"+string(andID)+"/branches", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"op":             {"add"},
		"label":          {"Lane 5"},
	}, true)
	if fifthRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("5th And branch expected 422, got %d", fifthRec.Code)
	}

	// Delete 4th -> 3, 3rd -> 2.
	for wantCount := 3; wantCount >= 2; wantCount-- {
		dr, _ = repo.Draft(ctx)
		wf, _ = ir.Parse(dr.IRJSON)
		lastBranchID := wf.Nodes[andID].And.Branches[len(wf.Nodes[andID].And.Branches)-1].ID
		rec := doUIFormPost(srv, "/draft/nodes/"+string(andID)+"/branches", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
			"op":             {"delete"},
			"branch_id":      {lastBranchID},
		}, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("delete branch down to %d expected 200, got %d body=%.200s", wantCount, rec.Code, rec.Body.String())
		}
		dr, _ = repo.Draft(ctx)
		wf, _ = ir.Parse(dr.IRJSON)
		if got := len(wf.Nodes[andID].And.Branches); got != wantCount {
			t.Fatalf("expected %d branches after op=delete, got %d", wantCount, got)
		}
	}

	// Deleting at 2 branches -> 422.
	dr, _ = repo.Draft(ctx)
	wf, _ = ir.Parse(dr.IRJSON)
	delAt2 := doUIFormPost(srv, "/draft/nodes/"+string(andID)+"/branches", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"op":             {"delete"},
		"branch_id":      {wf.Nodes[andID].And.Branches[1].ID},
	}, true)
	if delAt2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("deleting branch at min=2 expected 422, got %d", delAt2.Code)
	}
}

func TestIntegrationNodeUpdateINV7ValidationAndCrossNodeChecklist(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()
	alice, aliceCookie, aliceCSRF := seedNamedUser(t, database, sessions, "alice-intnode", false)
	bob, _, _ := seedNamedUser(t, database, sessions, "bob-intnode", false)
	aliceRepo := database.ForUser(alice.ID)

	aliceJira := seedConnectionDirect(t, database, ks, reg, alice.ID, "jira", "Alice Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "alice@acme.com",
		APIToken: config.Secret("ALICE_JIRA_TOKEN"),
	})
	aliceDeleted := seedConnectionDirect(t, database, ks, reg, alice.ID, "slack", "Deleted Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/DEL111"),
	})
	if err := aliceRepo.SoftDeleteConnection(ctx, aliceDeleted.ID); err != nil {
		t.Fatal(err)
	}
	bobSlack := seedConnectionDirect(t, database, ks, reg, bob.ID, "slack", "Bob Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/BOB111"),
	})

	// Seed draft with And -> (Integration on b1, MoveFolder on b2).
	baseWF := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Notify & File",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Create ticket", NextID: "n_int"},
					{ID: "b2", Label: "File mail", NextID: "n_act1"},
				}},
			},
			"n_int": {
				ID:    "n_int",
				Type:  ir.TypeIntegration,
				Title: "Create Jira issue",
				Integration: &ir.Integration{
					ConnectionID:    aliceJira.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
				},
			},
			"n_act1": {
				ID:     "n_act1",
				Type:   ir.TypeAction,
				Title:  "Move to Urgent",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Urgent"},
			},
		},
	}
	rawIR, err := ir.Marshal(baseWF)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aliceRepo.SaveDraft(ctx, 0, rawIR, "seed"); err != nil {
		t.Fatal(err)
	}

	// Open editor for n_int to inspect form fields.
	editRec := doUIRequest(srv, http.MethodGet, "/?edit=n_int", aliceCookie, "", nil)
	if editRec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=n_int failed: %d", editRec.Code)
	}
	intForm, ok := findFormByAction(t, editRec.Body.String(), "/draft/nodes/n_int")
	if !ok {
		t.Fatal("expected <form action=\"/draft/nodes/n_int\"> when editing TypeIntegration node")
	}

	buildIntVals := func(rev int64, connID, projKey, issueType string) url.Values {
		v := intForm.defaultValues()
		v.Del("csrf_token")
		v.Set("draft_revision", strconv.FormatInt(rev, 10))
		intForm.setField(v, []string{"title"}, "Create Ops Jira Issue")
		intForm.setField(v, []string{"connection_id"}, connID)
		intForm.setField(v, []string{"title_template"}, "Alert: {{subject}}")
		intForm.setField(v, []string{"message_template"}, "Filed in {{folder}}")
		intForm.setField(v, []string{"param_project_key", "project_key", "params.project_key", "jira_project_key"}, projKey)
		intForm.setField(v, []string{"param_issue_type", "issue_type", "params.issue_type", "jira_issue_type"}, issueType)
		return v
	}

	// 1. Valid own Jira connection + valid Jira params succeeds.
	dr, _ := aliceRepo.Draft(ctx)
	okRec := doUIFormPost(srv, "/draft/nodes/n_int", aliceCookie, aliceCSRF, buildIntVals(dr.Revision, aliceJira.ID, "ITHELP", "Incident"), true)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid TypeIntegration update expected 200, got %d body=%.240s", okRec.Code, okRec.Body.String())
	}
	dr, _ = aliceRepo.Draft(ctx)
	savedWF, _ := ir.Parse(dr.IRJSON)
	savedInt := savedWF.Nodes["n_int"].Integration
	if savedInt.ConnectionID != aliceJira.ID || savedInt.Params["project_key"] != "ITHELP" || savedInt.Params["issue_type"] != "Incident" {
		t.Fatalf("expected updated Jira params persisted, got %+v", savedInt)
	}

	// 2. INV-7: Foreign connection_id (Bob's), deleted connection_id, and missing connection_id all return 422.
	for _, tc := range []struct {
		label  string
		connID string
	}{
		{"foreign Bob connection", bobSlack.ID},
		{"deleted own connection", aliceDeleted.ID},
		{"missing connection", "conn_does_not_exist"},
	} {
		dr, _ = aliceRepo.Draft(ctx)
		rec := doUIFormPost(srv, "/draft/nodes/n_int", aliceCookie, aliceCSRF, buildIntVals(dr.Revision, tc.connID, "ITHELP", "Incident"), true)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("INV-7 %s expected 422, got %d", tc.label, rec.Code)
		}
		drAfter, _ := aliceRepo.Draft(ctx)
		if drAfter.Revision != dr.Revision {
			t.Fatalf("INV-7 %s must not bump draft revision", tc.label)
		}
	}

	// 3. Invalid provider params (bad Jira project_key) -> 422.
	dr, _ = aliceRepo.Draft(ctx)
	badParamsRec := doUIFormPost(srv, "/draft/nodes/n_int", aliceCookie, aliceCSRF, buildIntVals(dr.Revision, aliceJira.ID, "bad-key!", "Incident"), true)
	if badParamsRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid Jira project_key expected 422, got %d", badParamsRec.Code)
	}

	// 4. Cross-node validation issue on draft save:
	// Add a 3rd branch to n_and and place a second terminal Action on it (2 placement lanes under And).
	// Draft save MUST succeed with a non-blocking validation checklist banner, while POST /workflow/publish MUST return 422!
	dr, _ = aliceRepo.Draft(ctx)
	addBrRec := doUIFormPost(srv, "/draft/nodes/n_and/branches", aliceCookie, aliceCSRF, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"op":             {"add"},
		"label":          {"Second placement lane"},
	}, true)
	if addBrRec.Code != http.StatusOK {
		t.Fatalf("add 3rd branch failed: %d", addBrRec.Code)
	}
	dr, _ = aliceRepo.Draft(ctx)
	wfWith3, _ := ir.Parse(dr.IRJSON)
	b3ID := wfWith3.Nodes["n_and"].And.Branches[2].ID

	// Add second placement Action on b3 -> succeeds despite cross-node placement conflict.
	addAct2Rec := doUIFormPost(srv, "/draft/nodes", aliceCookie, aliceCSRF, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"parent_id":      {"n_and"},
		"branch_id":      {b3ID},
		"kind":           {"action"},
	}, true)
	if addAct2Rec.Code != http.StatusOK {
		t.Fatalf("adding action creating cross-node issue should save draft (200), got %d", addAct2Rec.Code)
	}

	// Updating n_act1 (valid per-node edit while cross-node And placement conflict exists) MUST save draft and show non-blocking checklist banner.
	dr, _ = aliceRepo.Draft(ctx)
	updAct1Rec := doUIFormPost(srv, "/draft/nodes/n_act1", aliceCookie, aliceCSRF, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"Move to Urgent Updated"},
		"placement":      {"move_folder"},
		"folder":         {"Urgent"},
	}, true)
	if updAct1Rec.Code != http.StatusOK {
		t.Fatalf("valid per-node edit with cross-node issue must save draft (200), got %d body=%.240s", updAct1Rec.Code, updAct1Rec.Body.String())
	}
	if !strings.Contains(strings.ToLower(updAct1Rec.Body.String()), "at most one lane") {
		t.Fatalf("expected non-blocking cross-node validation checklist banner mentioning placement conflict, got %.300s", updAct1Rec.Body.String())
	}

	// POST /workflow/publish strictly rejects invalid IR with 422.
	dr, _ = aliceRepo.Draft(ctx)
	pubRec := doUIFormPost(srv, "/workflow/publish", aliceCookie, aliceCSRF, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, true)
	if pubRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /workflow/publish on cross-node invalid IR expected 422, got %d", pubRec.Code)
	}
	if _, err := aliceRepo.ActiveVersion(ctx); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("invalid publish must not create an active workflow version, got err=%v", err)
	}
}

func TestBoardActiveWorkflowConnectionWarningBanner(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()
	user, cookie, _ := seedNamedUser(t, database, sessions, "board-warn", false)
	repo := database.ForUser(user.ID)

	conn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Ops Alert Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/WARN111"),
	})

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_int",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_int": {
				ID:    "n_int",
				Type:  ir.TypeIntegration,
				Title: "Notify Ops",
				Integration: &ir.Integration{
					ConnectionID:    conn.ID,
					MessageTemplate: "{{subject}}",
				},
			},
		},
	}
	rawIR, _ := ir.Marshal(wf)
	rev, err := repo.SaveDraft(ctx, 0, rawIR, "seed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PublishDraft(ctx, rev); err != nil {
		t.Fatal(err)
	}

	// 1. Healthy active connection -> no warning about paused/deleted connection.
	okBoard := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil).Body.String()
	if strings.Contains(okBoard, "slack returned HTTP 401") {
		t.Fatal("healthy connection should not show error banner")
	}

	// 2. Paused connection with non-empty last_error -> GET / renders warning banner with name, state, and last_error.
	if _, err := database.RecordConnectionError(ctx, conn.ID, "slack returned HTTP 401", 1); err != nil {
		t.Fatal(err)
	}
	pausedBoard := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if pausedBoard.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", pausedBoard.Code)
	}
	pausedHTML := pausedBoard.Body.String()
	if !strings.Contains(pausedHTML, "Ops Alert Slack") ||
		!strings.Contains(strings.ToLower(pausedHTML), "paused") ||
		!strings.Contains(pausedHTML, "slack returned HTTP 401") {
		t.Fatalf("expected board warning banner showing connection name, paused state, and last_error, got %.400s", pausedHTML)
	}

	// 3. Deleted connection -> GET / renders warning banner showing deleted state.
	if err := repo.SoftDeleteConnection(ctx, conn.ID); err != nil {
		t.Fatal(err)
	}
	deletedBoard := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if deletedBoard.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", deletedBoard.Code)
	}
	deletedHTML := deletedBoard.Body.String()
	if !strings.Contains(strings.ToLower(deletedHTML), "deleted") || !strings.Contains(deletedHTML, "Ops Alert Slack") {
		t.Fatalf("expected board warning banner showing deleted connection state, got %.400s", deletedHTML)
	}
}

func TestWorkflowToggleShadowToLiveAdvancesEnabledAtINV3(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "shadow-live", false)

	// Enable sorting first while in shadow mode (dry_run_only=1) so enabled_at is stamped at t1.
	recOn := doUIFormPost(srv, "/workflow/toggle", cookie, csrfTok, url.Values{
		"field": {"sorting_enabled"},
		"value": {"1"},
	}, false)
	if recOn.Code != http.StatusSeeOther {
		t.Fatalf("enable sorting expected 303, got %d", recOn.Code)
	}
	u1, err := database.UserByID(ctx, user.ID)
	if err != nil || !u1.DryRunOnly || u1.EnabledAt.IsZero() {
		t.Fatalf("expected dry_run_only=true and stamped enabled_at, got %+v err=%v", u1, err)
	}

	// Wait so UnixMilli strictly advances.
	time.Sleep(15 * time.Millisecond)

	// INV-3: Switching dry_run_only 1 -> 0 MUST advance users.enabled_at to now.
	recLive := doUIFormPost(srv, "/workflow/toggle", cookie, csrfTok, url.Values{
		"field": {"dry_run_only"},
		"value": {"0"},
	}, false)
	if recLive.Code != http.StatusSeeOther {
		t.Fatalf("toggle dry_run_only 1->0 expected 303, got %d", recLive.Code)
	}
	u2, err := database.UserByID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u2.DryRunOnly {
		t.Fatal("expected dry_run_only=false after toggle")
	}
	if !u2.EnabledAt.After(u1.EnabledAt) {
		t.Fatalf("INV-3: switching dry_run_only 1->0 must advance enabled_at: before=%v after=%v", u1.EnabledAt, u2.EnabledAt)
	}

	// Switching 0 -> 1 leaves enabled_at unchanged.
	time.Sleep(15 * time.Millisecond)
	recBack := doUIFormPost(srv, "/workflow/toggle", cookie, csrfTok, url.Values{
		"field": {"dry_run_only"},
		"value": {"1"},
	}, false)
	if recBack.Code != http.StatusSeeOther {
		t.Fatalf("toggle dry_run_only 0->1 expected 303, got %d", recBack.Code)
	}
	u3, _ := database.UserByID(ctx, user.ID)
	if !u3.DryRunOnly || !u3.EnabledAt.Equal(u2.EnabledAt) {
		t.Fatalf("switching dry_run_only 0->1 must preserve enabled_at: u2=%v u3=%v", u2.EnabledAt, u3.EnabledAt)
	}
}

func TestChuteAndWorkflowPostPassPreviewBodyRedactionAndStepLanes(t *testing.T) {
	srv, database, sessions, _, ks, reg, rt := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-and", false)
	repo := database.ForUser(user.ID)

	conn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Urgent Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/CHUTE111"),
	})

	// And workflow: Lane 1 = Integration("{{folder}}", "{{body}}"), Lane 2 = MoveFolder("Urgent").
	// Placing Integration BEFORE MoveFolder proves post-pass expansion after engine.Trace regardless of And lane order.
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Alert & Move",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Notify Slack", NextID: "n_int"},
					{ID: "b2", Label: "File Urgent", NextID: "n_move"},
				}},
			},
			"n_int": {
				ID:    "n_int",
				Type:  ir.TypeIntegration,
				Title: "Post Urgent Alert",
				Integration: &ir.Integration{
					ConnectionID:    conn.ID,
					TitleTemplate:   "Filed into {{folder}}: {{subject}}",
					MessageTemplate: "Target={{folder}} Body={{body}}",
					IncludeBody:     false,
				},
			},
			"n_move": {
				ID:     "n_move",
				Type:   ir.TypeAction,
				Title:  "Move to Urgent",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Urgent"},
			},
		},
	}
	rawIR, _ := ir.Marshal(wf)
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed and"); err != nil {
		t.Fatal(err)
	}

	const bodyCanary = "CONFIDENTIAL_BODY_CANARY_XYZ789"
	customBody := strings.Repeat("Safe preview intro text. ", 20) + bodyCanary
	rt.reset()

	dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"PagerDuty"},
		"from_email": {"alerts@pagerduty.example"},
		"subject":    {"Database failover"},
		"body":       {customBody},
	}, true)
	if dropRec.Code != http.StatusOK {
		t.Fatalf("POST /test/drop failed: code=%d body=%.240s", dropRec.Code, dropRec.Body.String())
	}
	dropHTML := dropRec.Body.String()

	// 1. Ephemeral integration preview expands {{folder}} -> "Urgent" even though Integration was on Lane 1 before MoveFolder on Lane 2.
	if !strings.Contains(dropHTML, "Filed into Urgent: Database failover") && !strings.Contains(dropHTML, "Target=Urgent") {
		t.Fatalf("expected post-pass expanded integration preview with folder=Urgent in chute output, got %.500s", dropHTML)
	}

	// 2. Body canary MUST NOT appear when include_body is false.
	if strings.Contains(dropHTML, bodyCanary) {
		t.Fatal("canary secret from custom email body leaked when include_body=false")
	}

	// 3. INV-3: Test drop enqueues ZERO integration_deliveries rows and makes ZERO outbound HTTP calls.
	pending, err := repo.CountPendingDeliveries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := database.AdminMetrics(ctx, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	var totalSent, totalFailed int64
	for _, m := range metrics {
		totalSent += m.DeliveriesSent
		totalFailed += m.DeliveriesFailed
	}
	if pending != 0 || totalSent != 0 || totalFailed != 0 || rt.callCount() != 0 {
		t.Fatalf("INV-3: /test/drop must enqueue zero deliveries and send zero HTTP requests: pending=%d sent=%d failed=%d http=%d",
			pending, totalSent, totalFailed, rt.callCount())
	}

	// 4. Emits \x1f-delimited data-step-lanes="b1\x1fb2" on the TypeAnd trace step.
	foundAndStep := false
	gotStepLanes := ""
	walkHTML(parseHTMLDoc(t, dropHTML), func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if nid, ok := htmlAttr(n, "data-step-node"); ok && nid == "n_and" {
			foundAndStep = true
			gotStepLanes, _ = htmlAttr(n, "data-step-lanes")
		}
	})
	if !foundAndStep {
		t.Fatal("expected trace step element with data-step-node=\"n_and\"")
	}
	if gotStepLanes != "b1\x1fb2" {
		t.Fatalf("expected data-step-lanes=%q on TypeAnd trace step, got %q", "b1\x1fb2", gotStepLanes)
	}

	// 5. Even if node sets IncludeBody=true, server IntegrationAllowBody=false still suppresses body canary.
	wf.Nodes["n_int"].Integration.IncludeBody = true
	rawIR2, _ := ir.Marshal(wf)
	dr, _ := repo.Draft(ctx)
	if _, err := repo.SaveDraft(ctx, dr.Revision, rawIR2, "enable node include_body"); err != nil {
		t.Fatal(err)
	}
	dropRec2 := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"PagerDuty"},
		"from_email": {"alerts@pagerduty.example"},
		"subject":    {"Database failover 2"},
		"body":       {customBody},
	}, true)
	if dropRec2.Code != http.StatusOK {
		t.Fatalf("second POST /test/drop failed: %d", dropRec2.Code)
	}
	if strings.Contains(dropRec2.Body.String(), bodyCanary) {
		t.Fatal("canary body leaked when node include_body=true but server IntegrationAllowBody=false")
	}
}

func TestIntegrationsStaticAssetsJSAndCSS(t *testing.T) {
	// 1. pachinko-ui.js assertions.
	jsBytes, err := fs.ReadFile(webassets.FS, "static/js/pachinko-ui.js")
	if err != nil {
		t.Fatal(err)
	}
	jsStr := string(jsBytes)

	// Reads data-step-lanes / stepLanes and splits on \x1f.
	if !strings.Contains(jsStr, "stepLanes") && !strings.Contains(jsStr, "data-step-lanes") {
		t.Fatal("pachinko-ui.js must read data-step-lanes / stepLanes for multi-branch And traces")
	}

	// Extract applyTraceUpTo body and verify .peg-token deduplication per node.
	applyIdx := strings.Index(jsStr, "function applyTraceUpTo")
	animIdx := strings.Index(jsStr, "function animateTrace")
	if applyIdx < 0 || animIdx <= applyIdx {
		t.Fatal("could not locate applyTraceUpTo in pachinko-ui.js")
	}
	applyBody := jsStr[applyIdx:animIdx]
	if !strings.Contains(applyBody, "stepLanes") && !strings.Contains(applyBody, "data-step-lanes") {
		t.Fatal("applyTraceUpTo must read stepLanes / data-step-lanes")
	}
	hasDedup := strings.Contains(applyBody, `querySelector(".peg-token")`) ||
		strings.Contains(applyBody, `querySelector('.peg-token')`) ||
		strings.Contains(applyBody, "seenPeg") ||
		strings.Contains(applyBody, "seenNode") ||
		strings.Contains(applyBody, "tokenByNode") ||
		strings.Contains(applyBody, "pegTokens") ||
		regexp.MustCompile(`\b(seen|visited|tokens)\s*\[`).MatchString(applyBody)
	if !hasDedup {
		t.Fatal("applyTraceUpTo must deduplicate .peg-token per node")
	}

	// Extract syncBoardFit body and verify horizontal scroll handling when fit-mode clamps at 0.45.
	fitIdx := strings.Index(jsStr, "function syncBoardFit")
	obsIdx := strings.Index(jsStr, "function observeBoardFit")
	if fitIdx < 0 || obsIdx <= fitIdx {
		t.Fatal("could not locate syncBoardFit in pachinko-ui.js")
	}
	fitBody := jsStr[fitIdx:obsIdx]
	if !strings.Contains(fitBody, "0.45") {
		t.Fatal("syncBoardFit must retain 0.45 minimum scale clamp")
	}
	handlesClampScroll := strings.Contains(fitBody, "overflowX") ||
		strings.Contains(fitBody, "overflow") ||
		strings.Contains(fitBody, "scroll") ||
		strings.Contains(fitBody, "clamped") ||
		strings.Contains(fitBody, "scale <= 0.45") ||
		strings.Contains(fitBody, "scale === 0.45") ||
		regexp.MustCompile(`(scaledW|naturalW\s*\*\s*scale)[^;\n]*>\s*avail`).MatchString(fitBody)
	if !handlesClampScroll {
		t.Fatal("syncBoardFit must handle horizontal scroll when fit-mode scale clamps at 0.45")
	}

	// 2. Embedded CSS defines --and and --int tokens.
	cssFiles, err := fs.Glob(webassets.FS, "static/css/*.css")
	if err != nil {
		t.Fatal(err)
	}
	var allCSS strings.Builder
	for _, p := range cssFiles {
		b, err := fs.ReadFile(webassets.FS, p)
		if err != nil {
			t.Fatal(err)
		}
		allCSS.Write(b)
		allCSS.WriteByte('\n')
	}
	cssText := allCSS.String()
	for _, token := range []string{"--and:", "--int:"} {
		if !strings.Contains(cssText, token) {
			t.Fatalf("expected CSS custom property %s defined in static/css/*.css", token)
		}
	}
}

func TestActivityDeliveryBadgesSafeExternalURLsAndUndoNote(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()
	user, cookie, _ := seedNamedUser(t, database, sessions, "act-badges", false)
	repo := database.ForUser(user.ID)

	// Publish a workflow version so foreign keys on intents/deliveries are valid.
	wf, _ := ir.Template("boss_jev")
	rawIR, _ := ir.Marshal(wf)
	rev, err := repo.SaveDraft(ctx, 0, rawIR, "init")
	if err != nil {
		t.Fatal(err)
	}
	ver, err := repo.PublishDraft(ctx, rev)
	if err != nil {
		t.Fatal(err)
	}

	conn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("ACT_JIRA_SECRET"),
	})

	if _, err := repo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:    "msg-act-1",
		WorkflowVersionID: ver.ID,
		InternetMessageID: "<act-1@ex>",
		Status:            db.IntentPlanned,
	}); err != nil {
		t.Fatal(err)
	}

	if err := repo.CompleteIntentWithDecision(ctx, db.CompleteIntentInput{
		ImmutableMsgID:    "msg-act-1",
		WorkflowVersionID: ver.ID,
		Decision: db.Decision{
			ImmutableMsgID:      "msg-act-1",
			FinalImmutableMsgID: "msg-act-1",
			InternetMessageID:   "<act-1@ex>",
			WorkflowVersionID:   ver.ID,
			Sender:              "alerts@vendor.example",
			Subject:             "Outage notification",
			DestinationFolder:   "Urgent",
			PreActionJSON:       []byte(`{"parent_folder_id":"fld-inbox"}`),
			DryRun:              false,
			Source:              "delta",
		},
		Deliveries: []db.NewIntegrationDelivery{
			{ID: "del_ok", NodeID: "n_ok", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct")},
			{ID: "del_retry", NodeID: "n_retry", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct")},
			{ID: "del_fail", NodeID: "n_fail", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct")},
			{ID: "del_js", NodeID: "n_js", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct")},
			{ID: "del_http", NodeID: "n_http", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct")},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := database.MarkDeliveryDelivered(ctx, "del_ok", "https://acme.atlassian.net/browse/OPS-42"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkDeliveryRetry(ctx, "del_retry", time.Now().Add(time.Minute), "webhook returned HTTP 503"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkDeliveryRetry(ctx, "del_retry", time.Now().Add(2*time.Minute), "webhook returned HTTP 503"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkDeliveryFailed(ctx, "del_fail", "jira returned HTTP 403"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkDeliveryDelivered(ctx, "del_js", "javascript:alert(1)"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkDeliveryDelivered(ctx, "del_http", "http://insecure.example.com/browse/OPS-99"); err != nil {
		t.Fatal(err)
	}

	rec := doUIRequest(srv, http.MethodGet, "/activity", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /activity failed: %d", rec.Code)
	}
	htmlStr := rec.Body.String()

	// 1. Delivery status badges and scrubbed error.
	for _, want := range []string{"Delivered", "Retrying (2/5)", "Failed", "jira returned HTTP 403"} {
		if !strings.Contains(htmlStr, want) {
			t.Fatalf("expected %q in GET /activity HTML", want)
		}
	}

	// 2. Safe https:// external_url rendered with target="_blank" and rel containing noopener & noreferrer;
	// non-https:// (javascript:, http://) MUST NOT render as links.
	foundSafeLink := false
	walkHTML(parseHTMLDoc(t, htmlStr), func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "a" {
			return
		}
		href, ok := htmlAttr(n, "href")
		if !ok {
			return
		}
		lowHref := strings.ToLower(strings.TrimSpace(href))
		if strings.HasPrefix(lowHref, "javascript:") || strings.Contains(lowHref, "insecure.example.com") {
			t.Fatalf("forbidden unsafe external_url rendered as <a href=%q>", href)
		}
		if href == "https://acme.atlassian.net/browse/OPS-42" {
			foundSafeLink = true
			target, _ := htmlAttr(n, "target")
			rel, _ := htmlAttr(n, "rel")
			if target != "_blank" {
				t.Fatalf("external_url link must set target=\"_blank\", got %q", target)
			}
			relTokens := strings.Fields(strings.ToLower(rel))
			hasNoopener, hasNoreferrer := false, false
			for _, tok := range relTokens {
				if tok == "noopener" {
					hasNoopener = true
				}
				if tok == "noreferrer" {
					hasNoreferrer = true
				}
			}
			if !hasNoopener || !hasNoreferrer {
				t.Fatalf("external_url link must set rel=\"noopener noreferrer\", got %q", rel)
			}
		}
	})
	if !foundSafeLink {
		t.Fatal("expected Go-validated https:// external_url link for OPS-42 on /activity")
	}
	if strings.Contains(strings.ToLower(htmlStr), "javascript:alert(1)") || strings.Contains(htmlStr, "http://insecure.example.com") {
		t.Fatal("unsafe non-https external_url must be suppressed from /activity HTML")
	}

	// 3. Undo UI notes that mailbox moves undo while sent external actions/integrations do not reverse.
	lowerHTML := strings.ToLower(htmlStr)
	hasExternalNote := (strings.Contains(lowerHTML, "external") || strings.Contains(lowerHTML, "integration")) &&
		(strings.Contains(lowerHTML, "do not reverse") || strings.Contains(lowerHTML, "cannot be undone") ||
			strings.Contains(lowerHTML, "not reversed") || strings.Contains(lowerHTML, "are not undone") ||
			strings.Contains(lowerHTML, "won't be undone") || strings.Contains(lowerHTML, "not reverse"))
	if !hasExternalNote {
		t.Fatal("expected Activity Undo UI note stating mailbox moves undo while sent external actions do not reverse")
	}
}

func TestSanitizeTSVCellLeadingWhitespaceAndHTTPExport(t *testing.T) {
	// Direct unit tests for sanitizeTSVCell.
	dangerous := []string{
		"=SUM(A1)",
		"=HYPERLINK(\"https://evil.example\",\"click\")",
		"  \"=1+1",
		"\uFEFF=1+1",
		"  =SUM(A1)",
		"\t+cmd|' /C calc'!A0",
		" -1+1",
		" @HYPERLINK(\"https://evil.example\")",
		"\r\n  =1+1",
		"   \t -2+3",
	}
	for _, in := range dangerous {
		got := sanitizeTSVCell(in)
		if !strings.HasPrefix(got, "'") {
			t.Fatalf("sanitizeTSVCell(%q) = %q; must neutralize formula prefix with leading '", in, got)
		}
		if strings.ContainsAny(got, "\t\r\n") {
			t.Fatalf("sanitizeTSVCell(%q) = %q; must strip tabs and newlines", in, got)
		}
		if strings.ContainsRune(got, '\uFEFF') {
			t.Fatalf("sanitizeTSVCell(%q) = %q; must strip UTF-8 BOM", in, got)
		}
	}

	safe := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"Hello world", "Hello world"},
		{"  normal text", "  normal text"},
		{"a\tb\nc", "a b c"},
	}
	for _, tc := range safe {
		got := sanitizeTSVCell(tc.in)
		if got != tc.want {
			t.Fatalf("sanitizeTSVCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// HTTP export test via GET /activity?format=tsv.
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()
	user, cookie, _ := seedNamedUser(t, database, sessions, "tsv-ws", false)
	repo := database.ForUser(user.ID)

	subjects := []string{"  =SUM(A1)", "\t+cmd", " -1+1", " @HYPERLINK"}
	for i, subj := range subjects {
		if _, err := repo.InsertDecision(ctx, db.Decision{
			ImmutableMsgID:    fmt.Sprintf("tsv-%d", i),
			Sender:            "sender@example.com",
			Subject:           subj,
			DestinationFolder: "Receipts",
			DryRun:            true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	tsvRec := doUIRequest(srv, http.MethodGet, "/activity?format=tsv", cookie, "", nil)
	if tsvRec.Code != http.StatusOK {
		t.Fatalf("GET /activity?format=tsv failed: %d", tsvRec.Code)
	}
	lines := strings.Split(strings.TrimSpace(tsvRec.Body.String()), "\n")
	if len(lines) != len(subjects)+1 {
		t.Fatalf("expected %d TSV lines (header + rows), got %d:\n%s", len(subjects)+1, len(lines), tsvRec.Body.String())
	}
	for _, line := range lines[1:] {
		cols := strings.Split(line, "\t")
		if len(cols) < 3 {
			t.Fatalf("unexpected TSV row: %q", line)
		}
		if !strings.HasPrefix(cols[2], "'") {
			t.Fatalf("TSV subject column %q was not formula-neutralized with leading '", cols[2])
		}
	}
}

func TestAdminDeliveriesMetricsAndKillSwitchINV8(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()

	adminUser, adminCookie, adminCSRF := seedNamedUser(t, database, sessions, "admin-ks", true)
	userA, _, _ := seedNamedUser(t, database, sessions, "usera-ks", false)
	userB, _, _ := seedNamedUser(t, database, sessions, "userb-ks", false)
	userC, _, _ := seedNamedUser(t, database, sessions, "userc-ks", false)
	_ = adminUser

	// Enable sorting for User A and User B; leave User C with sorting_enabled=false but active connection.
	if err := database.ForUser(userA.ID).SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := database.ForUser(userB.ID).SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	const (
		canarySecretURL = "CANARYADMINSLACKSECRET777"
		canarySubject   = "CANARY_ADMIN_EMAIL_SUBJECT_777"
		canaryErrStr    = "CANARY_ADMIN_DELIVERY_ERR_777"
	)

	connA1 := seedConnectionDirect(t, database, ks, reg, userA.ID, "slack", "A Slack 1", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/" + canarySecretURL),
	})
	connA2 := seedConnectionDirect(t, database, ks, reg, userA.ID, "slack", "A Slack 2", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B2/SECOND222"),
	})
	connB1 := seedConnectionDirect(t, database, ks, reg, userB.ID, "slack", "B Slack 1", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T2/B1/USERB333"),
	})
	connC1 := seedConnectionDirect(t, database, ks, reg, userC.ID, "slack", "C Slack 1", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T3/B1/USERC444"),
	})

	// Seed 2 delivered + 1 failed delivery for User A so AdminMetrics has DeliveriesSent=2, DeliveriesFailed=1.
	wf, _ := ir.Template("boss_jev")
	rawIR, _ := ir.Marshal(wf)
	rev, err := database.ForUser(userA.ID).SaveDraft(ctx, 0, rawIR, "init")
	if err != nil {
		t.Fatal(err)
	}
	ver, err := database.ForUser(userA.ID).PublishDraft(ctx, rev)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = database.ForUser(userA.ID).CreateIntent(ctx, db.Intent{
		ImmutableMsgID:    "msg-adm-1",
		WorkflowVersionID: ver.ID,
		InternetMessageID: "<adm-1@ex>",
		Status:            db.IntentPlanned,
	})
	if err := database.ForUser(userA.ID).CompleteIntentWithDecision(ctx, db.CompleteIntentInput{
		ImmutableMsgID:    "msg-adm-1",
		WorkflowVersionID: ver.ID,
		Decision: db.Decision{
			ImmutableMsgID:      "msg-adm-1",
			FinalImmutableMsgID: "msg-adm-1",
			InternetMessageID:   "<adm-1@ex>",
			WorkflowVersionID:   ver.ID,
			Sender:              "secret-sender@example.com",
			Subject:             canarySubject,
			DestinationFolder:   "Urgent",
			DryRun:              false,
			Source:              "delta",
		},
		Deliveries: []db.NewIntegrationDelivery{
			{ID: "del_adm_1", NodeID: "n1", ConnectionID: connA1.ID, PayloadCiphertext: []byte("ct")},
			{ID: "del_adm_2", NodeID: "n2", ConnectionID: connA1.ID, PayloadCiphertext: []byte("ct")},
			{ID: "del_adm_3", NodeID: "n3", ConnectionID: connA2.ID, PayloadCiphertext: []byte("ct")},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = database.MarkDeliveryDelivered(ctx, "del_adm_1", "https://acme.atlassian.net/browse/OPS-1")
	_ = database.MarkDeliveryDelivered(ctx, "del_adm_2", "https://acme.atlassian.net/browse/OPS-2")
	_ = database.MarkDeliveryFailed(ctx, "del_adm_3", canaryErrStr)

	// 1. GET /admin displays numeric Deliveries (Sent / Failed) counts only (zero secret URLs, subjects, or error strings).
	adminRec := doUIRequest(srv, http.MethodGet, "/admin", adminCookie, "", nil)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("GET /admin failed: %d", adminRec.Code)
	}
	adminHTML := adminRec.Body.String()
	if !strings.Contains(adminHTML, "Deliveries (Sent / Failed)") || !strings.Contains(adminHTML, "2 / 1") {
		t.Fatalf("expected 'Deliveries (Sent / Failed)' header and '2 / 1' counts on /admin")
	}
	for _, forbidden := range []string{canarySecretURL, canarySubject, canaryErrStr, "secret-sender@example.com"} {
		if strings.Contains(adminHTML, forbidden) {
			t.Fatalf("/admin leaked sensitive value %q", forbidden)
		}
	}

	// 2. Single-user kill switch pauses BOTH sorting_enabled=false AND all active connections for User A,
	// leaving User B and User C untouched.
	singleRec := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, url.Values{
		"user_id": {userA.ID},
	}, false)
	if singleRec.Code != http.StatusSeeOther {
		t.Fatalf("single-user kill switch expected 303, got %d", singleRec.Code)
	}
	uA, _ := database.UserByID(ctx, userA.ID)
	uB, _ := database.UserByID(ctx, userB.ID)
	cA1, _ := database.ForUser(userA.ID).GetConnection(ctx, connA1.ID)
	cA2, _ := database.ForUser(userA.ID).GetConnection(ctx, connA2.ID)
	cB1, _ := database.ForUser(userB.ID).GetConnection(ctx, connB1.ID)
	cC1, _ := database.ForUser(userC.ID).GetConnection(ctx, connC1.ID)
	if uA.SortingEnabled || cA1.Status != db.ConnPaused || cA2.Status != db.ConnPaused {
		t.Fatalf("single-user kill switch must pause User A sorting and all connections: sorting=%v cA1=%s cA2=%s",
			uA.SortingEnabled, cA1.Status, cA2.Status)
	}
	if !uB.SortingEnabled || cB1.Status != db.ConnActive || cC1.Status != db.ConnActive {
		t.Fatalf("single-user kill switch must not affect other users: uB.sorting=%v cB1=%s cC1=%s",
			uB.SortingEnabled, cB1.Status, cC1.Status)
	}

	// 3. Global kill switch without confirm_kill=1 MUST NOT pause User B or User C.
	noConfirm := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, nil, false)
	if noConfirm.Code != http.StatusSeeOther {
		t.Fatalf("global kill switch without confirm expected 303, got %d", noConfirm.Code)
	}
	cB1Check, _ := database.ForUser(userB.ID).GetConnection(ctx, connB1.ID)
	if cB1Check.Status != db.ConnActive {
		t.Fatal("global kill switch without confirm_kill=1 must not pause connections")
	}

	// 4. INV-8: Global kill switch WITH confirm_kill=1 pauses sorting AND ALL active connections globally
	// (including User C whose sorting_enabled was already false).
	globalRec := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, url.Values{
		"confirm_kill": {"1"},
	}, false)
	if globalRec.Code != http.StatusSeeOther {
		t.Fatalf("global kill switch expected 303, got %d", globalRec.Code)
	}
	uB2, _ := database.UserByID(ctx, userB.ID)
	cB1After, _ := database.ForUser(userB.ID).GetConnection(ctx, connB1.ID)
	cC1After, _ := database.ForUser(userC.ID).GetConnection(ctx, connC1.ID)
	if uB2.SortingEnabled || cB1After.Status != db.ConnPaused || cC1After.Status != db.ConnPaused {
		t.Fatalf("INV-8: global kill switch must pause all sorting and all active connections: uB.sorting=%v cB1=%s cC1=%s",
			uB2.SortingEnabled, cB1After.Status, cC1After.Status)
	}
}

func TestIntegrationsEndToEndFlowNoJSAndHTMX(t *testing.T) {
	for _, htmxMode := range []bool{false, true} {
		modeName := "no_js"
		if htmxMode {
			modeName = "htmx4"
		}
		t.Run(modeName, func(t *testing.T) {
			srv, database, sessions, _, _, _, rt := newTestServerWithIntegration(t, false, false, nil)
			ctx := context.Background()
			user, cookie, csrfTok := seedNamedUser(t, database, sessions, "e2e-"+modeName, false)
			repo := database.ForUser(user.ID)

			assertBoardPost := func(rec *httptest.ResponseRecorder, step string) string {
				t.Helper()
				if htmxMode {
					if rec.Code != http.StatusOK {
						t.Fatalf("[%s] %s expected 200 partial, got %d body=%.200s", modeName, step, rec.Code, rec.Body.String())
					}
					body := rec.Body.String()
					if strings.Contains(strings.ToLower(body), "<!doctype html") || !strings.Contains(body, `id="board-fragment"`) {
						t.Fatalf("[%s] %s expected #board-fragment partial without doctype", modeName, step)
					}
					return body
				}
				if rec.Code != http.StatusSeeOther {
					t.Fatalf("[%s] %s expected 303 redirect, got %d body=%.200s", modeName, step, rec.Code, rec.Body.String())
				}
				followed := followIfRedirect(srv, rec, cookie)
				if followed.Code != http.StatusOK {
					t.Fatalf("[%s] %s redirect follow failed: %d", modeName, step, followed.Code)
				}
				return followed.Body.String()
			}

			// 1. Create Slack connection on /integrations.
			intHTML := doUIRequest(srv, http.MethodGet, "/integrations", cookie, "", nil).Body.String()
			slForm := findProviderCreateForm(t, intHTML, "slack")
			slVals := slForm.defaultValues()
			slVals.Del("csrf_token")
			slVals.Set("provider", "slack")
			slForm.setField(slVals, []string{"name"}, "E2E Slack")
			slForm.setField(slVals, []string{"url", "trigger_url", "webhook_url"}, "https://hooks.slack.com/triggers/T1/B1/E2EFLOW123")
			createRec := doUIFormPost(srv, "/integrations", cookie, csrfTok, slVals, htmxMode)
			if createRec.Code != http.StatusSeeOther && createRec.Code != http.StatusOK && createRec.Code != http.StatusCreated {
				t.Fatalf("[%s] create connection failed: %d", modeName, createRec.Code)
			}
			conns, _ := repo.ListConnections(ctx)
			if len(conns) != 1 {
				t.Fatalf("[%s] expected 1 connection, got %d", modeName, len(conns))
			}

			// 2. Initialize board & load empty template.
			_ = doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
			dr, _ := repo.Draft(ctx)
			assertBoardPost(doUIFormPost(srv, "/templates/load", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"template":       {"empty"},
			}, htmxMode), "load empty")

			// 3. Add root And node.
			dr, _ = repo.Draft(ctx)
			assertBoardPost(doUIFormPost(srv, "/draft/nodes", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"parent_id":      {""},
				"branch_id":      {""},
				"kind":           {"and"},
			}, htmxMode), "add and")

			dr, _ = repo.Draft(ctx)
			wf, _ := ir.Parse(dr.IRJSON)
			andID := wf.RootID

			// 4. Add a 3rd branch, then delete it back to 2 branches.
			assertBoardPost(doUIFormPost(srv, "/draft/nodes/"+string(andID)+"/branches", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"op":             {"add"},
				"label":          {"Temp lane"},
			}, htmxMode), "add branch")

			dr, _ = repo.Draft(ctx)
			wf, _ = ir.Parse(dr.IRJSON)
			tempBranchID := wf.Nodes[andID].And.Branches[2].ID
			assertBoardPost(doUIFormPost(srv, "/draft/nodes/"+string(andID)+"/branches", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"op":             {"delete"},
				"branch_id":      {tempBranchID},
			}, htmxMode), "delete branch")

			// 5. Add Integration on branch 0 and Action (MoveFolder("Escalations")) on branch 1.
			dr, _ = repo.Draft(ctx)
			wf, _ = ir.Parse(dr.IRJSON)
			b0 := wf.Nodes[andID].And.Branches[0].ID
			b1 := wf.Nodes[andID].And.Branches[1].ID

			assertBoardPost(doUIFormPost(srv, "/draft/nodes", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"parent_id":      {string(andID)},
				"branch_id":      {b0},
				"kind":           {"integration"},
			}, htmxMode), "add integration")

			dr, _ = repo.Draft(ctx)
			wf, _ = ir.Parse(dr.IRJSON)
			intID := wf.Nodes[andID].And.Branches[0].NextID
			assertBoardPost(doUIFormPost(srv, "/draft/nodes/"+string(intID), cookie, csrfTok, url.Values{
				"draft_revision":   {strconv.FormatInt(dr.Revision, 10)},
				"title":            {"Notify Escalations"},
				"connection_id":    {conns[0].ID},
				"title_template":   {"Esc: {{subject}}"},
				"message_template": {"Folder={{folder}}"},
			}, htmxMode), "update integration")

			dr, _ = repo.Draft(ctx)
			assertBoardPost(doUIFormPost(srv, "/draft/nodes", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"parent_id":      {string(andID)},
				"branch_id":      {b1},
				"kind":           {"action"},
			}, htmxMode), "add action")

			dr, _ = repo.Draft(ctx)
			wf, _ = ir.Parse(dr.IRJSON)
			actID := wf.Nodes[andID].And.Branches[1].NextID
			assertBoardPost(doUIFormPost(srv, "/draft/nodes/"+string(actID), cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"title":          {"Move to Escalations"},
				"placement":      {"move_folder"},
				"folder":         {"Escalations"},
			}, htmxMode), "update action")

			// 6. Test drop in Chute: post-pass preview expands {{folder}} -> Escalations, zero HTTP calls.
			rt.reset()
			dropHTML := assertBoardPost(doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
				"mode":       {"custom"},
				"from_name":  {"VP"},
				"from_email": {"vp@example.com"},
				"subject":    {"P0 Incident"},
				"body":       {"Please escalate."},
			}, htmxMode), "test drop")
			if !strings.Contains(dropHTML, "Folder=Escalations") {
				t.Fatalf("[%s] expected post-pass expanded preview 'Folder=Escalations' in chute HTML", modeName)
			}
			if rt.callCount() != 0 {
				t.Fatalf("[%s] test drop must make zero outbound HTTP calls, got %d", modeName, rt.callCount())
			}

			// 7. Publish draft -> active version saved cleanly.
			dr, _ = repo.Draft(ctx)
			assertBoardPost(doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
			}, htmxMode), "publish")

			activeVer, err := repo.ActiveVersion(ctx)
			if err != nil || !activeVer.IsActive {
				t.Fatalf("[%s] expected active published workflow version, err=%v", modeName, err)
			}
		})
	}
}

func TestWorkflowPublishRevisionTOCTOU409(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "publish-toctou", false)
	repo := database.ForUser(user.ID)

	// Load board to initialize draft at revision 1, then advance to revision 2.
	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", rec.Code)
	}
	if rec := doUIFormPost(srv, "/templates/load", cookie, csrfTok, url.Values{
		"template":       {"boss_jev"},
		"draft_revision": {"1"},
	}, false); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /templates/load failed: %d", rec.Code)
	}
	dr, err := repo.Draft(ctx)
	if err != nil || dr.Revision != 2 {
		t.Fatalf("expected draft revision 2, got %+v err=%v", dr, err)
	}

	// Stale (< current) and future (> current) draft_revision MUST fail closed with 409 and publish nothing.
	for _, tc := range []struct {
		name string
		rev  string
	}{
		{"stale_revision", "1"},
		{"future_revision", "99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
				"draft_revision": {tc.rev},
			}, false)
			if rec.Code != http.StatusConflict {
				t.Fatalf("POST /workflow/publish(%s=%s) = %d, want 409", tc.name, tc.rev, rec.Code)
			}
			if _, aErr := repo.ActiveVersion(ctx); !errors.Is(aErr, db.ErrNotFound) {
				t.Fatalf("publish with %s must not activate a version, got err=%v", tc.name, aErr)
			}
		})
	}

	// Matching draft_revision succeeds and publishes version 1.
	okRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {"2"},
	}, false)
	if okRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /workflow/publish(current=2) = %d, want 303", okRec.Code)
	}
	ver, err := repo.ActiveVersion(ctx)
	if err != nil || !ver.IsActive || ver.VersionNum != 1 {
		t.Fatalf("expected active v1 after valid publish, got %+v err=%v", ver, err)
	}
}

func TestIntegrationsCreate422PreservesNonSecretFieldsNeverSecrets(t *testing.T) {
	srv, database, sessions, _, _, _, _ := newTestServerWithIntegration(t, false, false, nil)
	_, cookie, csrfTok := seedNamedUser(t, database, sessions, "create-422", false)

	t.Run("webhook_422_preserves_name_never_url_or_bearer", func(t *testing.T) {
		const (
			submittedName   = "Preserved Webhook Name"
			canarySecretURL = "canary-create422-url-marker-001"
			canaryBearer    = "canary-create422-bearer-marker-002"
		)
		rec := doUIFormPost(srv, "/integrations", cookie, csrfTok, url.Values{
			"provider":     {"webhook"},
			"name":         {submittedName},
			"url":          {"http://hooks.example.com/" + canarySecretURL},
			"auth_mode":    {"bearer"},
			"bearer_token": {canaryBearer},
		}, false)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 on invalid webhook URL, got %d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `value="`+submittedName+`"`) {
			t.Fatalf("expected 422 form to preserve submitted name %q", submittedName)
		}
		for _, secret := range []string{canarySecretURL, canaryBearer} {
			if strings.Contains(body, secret) {
				t.Fatalf("422 response echoed secret %q", secret)
			}
		}
	})

	t.Run("jira_422_preserves_name_site_email_never_api_token", func(t *testing.T) {
		const (
			submittedName  = "Preserved Jira Name"
			submittedHost  = "not-atlassian.example.com"
			submittedEmail = "ops-bot@acme.example"
			submittedValue = "jira-marker-aaa-bbb"
		)
		rec := doUIFormPost(srv, "/integrations", cookie, csrfTok, url.Values{
			"provider":  {"jira"},
			"name":      {submittedName},
			"site_host": {submittedHost},
			"email":     {submittedEmail},
			"api_token": {submittedValue},
		}, false)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 on invalid Jira host, got %d", rec.Code)
		}
		body := rec.Body.String()
		for _, want := range []string{
			`value="` + submittedName + `"`,
			`value="` + submittedHost + `"`,
			`value="` + submittedEmail + `"`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("expected 422 form to preserve %s", want)
			}
		}
		if strings.Contains(body, submittedValue) {
			t.Fatalf("422 response echoed Jira API token %q", submittedValue)
		}
	})
}

func TestAndNodeEditWithTwoPlacementLanesSavesDraftPublishRejects422(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "and-two-lanes", false)
	repo := database.ForUser(user.ID)

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Parallel lanes",
				And: &ir.And{
					Branches: []ir.AndBranch{
						{ID: "b1", Label: "Lane One", NextID: "n_act1"},
						{ID: "b2", Label: "Lane Two", NextID: "n_act2"},
					},
				},
			},
			"n_act1": {
				ID:     "n_act1",
				Type:   ir.TypeAction,
				Title:  "Move to Urgent",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Urgent"},
			},
			"n_act2": {
				ID:     "n_act2",
				Type:   ir.TypeAction,
				Title:  "Move to Finance",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Finance"},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed two placement lanes"); err != nil {
		t.Fatal(err)
	}

	// Non-HTMX edit of the And node title & branch label saves cleanly (303) and renders non-blocking checklist banner on redirect.
	dr, err := repo.Draft(ctx)
	if err != nil {
		t.Fatal(err)
	}
	noJSRec := doUIFormPost(srv, "/draft/nodes/n_and", cookie, csrfTok, url.Values{
		"draft_revision":  {strconv.FormatInt(dr.Revision, 10)},
		"title":           {"Parallel lanes renamed"},
		"branch_id":       {"b1", "b2"},
		"branch_label_b1": {"Urgent lane"},
		"branch_label_b2": {"Finance lane"},
	}, false)
	if noJSRec.Code != http.StatusSeeOther {
		t.Fatalf("non-HTMX And node edit with 2 placement lanes = %d, want 303; body=%.240s", noJSRec.Code, noJSRec.Body.String())
	}
	boardPage := followIfRedirect(srv, noJSRec, cookie)
	if boardPage.Code != http.StatusOK || !strings.Contains(strings.ToLower(boardPage.Body.String()), "at most one lane") {
		t.Fatalf("expected non-blocking placement checklist banner after non-HTMX And edit: code=%d body=%.300s", boardPage.Code, boardPage.Body.String())
	}

	// HTMX edit of the And node title & branch label also saves cleanly (200) with non-blocking checklist banner.
	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatal(err)
	}
	htmxRec := doUIFormPost(srv, "/draft/nodes/n_and", cookie, csrfTok, url.Values{
		"draft_revision":  {strconv.FormatInt(dr.Revision, 10)},
		"title":           {"Parallel lanes HTMX"},
		"branch_id":       {"b1", "b2"},
		"branch_label_b1": {"Urgent lane v2"},
		"branch_label_b2": {"Finance lane v2"},
	}, true)
	if htmxRec.Code != http.StatusOK {
		t.Fatalf("HTMX And node edit with 2 placement lanes = %d, want 200; body=%.240s", htmxRec.Code, htmxRec.Body.String())
	}
	if !strings.Contains(strings.ToLower(htmxRec.Body.String()), "at most one lane") {
		t.Fatalf("expected non-blocking placement checklist banner after HTMX And edit, got %.300s", htmxRec.Body.String())
	}

	// Verify saved draft reflects the updated And title and branch labels.
	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatal(err)
	}
	savedWF, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatal(err)
	}
	savedAnd := savedWF.Nodes["n_and"]
	if savedAnd == nil || savedAnd.Title != "Parallel lanes HTMX" ||
		savedAnd.And.Branches[0].Label != "Urgent lane v2" || savedAnd.And.Branches[1].Label != "Finance lane v2" {
		t.Fatalf("saved And node = %+v, want updated title and branch labels", savedAnd)
	}

	// Publish gate still strictly rejects the 2-placement-lanes draft with 422.
	pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, false)
	if pubRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /workflow/publish on 2-placement-lanes draft = %d, want 422", pubRec.Code)
	}
	if _, aErr := repo.ActiveVersion(ctx); !errors.Is(aErr, db.ErrNotFound) {
		t.Fatalf("rejected publish must not create an active workflow version, got err=%v", aErr)
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *syncLogBuffer) Records(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	raw := b.buf.String()
	b.mu.Unlock()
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

func TestAdminCanaryHaltedHealthAndBanner(t *testing.T) {
	database, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "admin-canary.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	baseURL, err := url.Parse("https://mailchute.example.com")
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSessionManager(auth.SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}

	var halted atomic.Bool
	srv, err := NewServer(Config{
		DB:           database,
		Sessions:     sessions,
		Coach:        stubCoach{},
		Decider:      stubDecider{},
		StormLimiter: decider.NewStormLimiter(500, nil),
		CanaryHalted: halted.Load,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, adminCookie, _ := seedNamedUser(t, database, sessions, "canary-admin", true)

	// Healthy state when canary is not halted.
	okRec := doUIRequest(srv, http.MethodGet, "/admin", adminCookie, "", nil)
	if okRec.Code != http.StatusOK {
		t.Fatalf("GET /admin healthy status = %d, want 200", okRec.Code)
	}
	okBody := okRec.Body.String()
	if !strings.Contains(okBody, "Healthy") {
		t.Fatalf("GET /admin expected Healthy status")
	}
	if strings.Contains(okBody, "Halted (RBAC canary)") || strings.Contains(okBody, "banner--warn") {
		t.Fatalf("GET /admin unexpectedly rendered halted warning while healthy")
	}

	// Halted state renders HealthSummary = "Halted (RBAC canary)" with a warning banner & badge.
	halted.Store(true)
	haltRec := doUIRequest(srv, http.MethodGet, "/admin", adminCookie, "", nil)
	if haltRec.Code != http.StatusOK {
		t.Fatalf("GET /admin halted status = %d, want 200", haltRec.Code)
	}
	haltDoc := parseHTMLDoc(t, haltRec.Body.String())
	warnBanners := findElementsByClass(haltDoc, "banner--warn")
	if len(warnBanners) == 0 {
		t.Fatalf("GET /admin halted missing .banner--warn warning banner")
	}
	if role, _ := htmlAttr(warnBanners[0], "role"); role != "alert" {
		t.Errorf("GET /admin halted warning banner role = %q, want %q", role, "alert")
	}
	if !strings.Contains(htmlNodeText(warnBanners[0]), "Halted (RBAC canary)") {
		t.Errorf("GET /admin halted warning banner text = %q, want %q", htmlNodeText(warnBanners[0]), "Halted (RBAC canary)")
	}
	dangerBadges := findElementsByClass(warnBanners[0], "badge--danger")
	if len(dangerBadges) == 0 || htmlNodeText(dangerBadges[0]) != "Halted (RBAC canary)" {
		t.Errorf("GET /admin halted missing .badge--danger with text %q", "Halted (RBAC canary)")
	}
}

func TestAdminKillSwitchAuditLogs(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "admin-audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	baseURL, err := url.Parse("https://mailchute.example.com")
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSessionManager(auth.SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}

	ks, err := integration.NewKeystore([]byte("fedcba9876543210fedcba9876543210"))
	if err != nil {
		t.Fatal(err)
	}
	intReg := integration.NewDefaultRegistry(integration.DefaultRegistryConfig{})

	var logBuf syncLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	srv, err := NewServer(Config{
		DB:                  database,
		Sessions:            sessions,
		Coach:               stubCoach{},
		Decider:             stubDecider{},
		StormLimiter:        decider.NewStormLimiter(500, nil),
		Keystore:            ks,
		IntegrationRegistry: intReg,
		Logger:              logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	admin, adminCookie, adminCSRF := seedNamedUser(t, database, sessions, "audit-admin", true)
	userA, _, _ := seedNamedUser(t, database, sessions, "audit-user-a", false)
	userB, _, _ := seedNamedUser(t, database, sessions, "audit-user-b", false)

	if err := database.ForUser(userA.ID).SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := database.ForUser(userB.ID).SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	seedConnectionDirect(t, database, ks, intReg, userA.ID, "slack", "User A Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/AUDITA"),
	})
	seedConnectionDirect(t, database, ks, intReg, userB.ID, "slack", "User B Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/AUDITB"),
	})

	// 1. Per-user pause emits structured WARN audit log with actor_user_id, actor_email, target_user_id.
	logBuf.Reset()
	singleRec := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, url.Values{
		"user_id": {userA.ID},
	}, false)
	if singleRec.Code != http.StatusSeeOther {
		t.Fatalf("per-user kill switch status = %d, want 303", singleRec.Code)
	}
	var foundSingle bool
	for _, rec := range logBuf.Records(t) {
		if rec["level"] == "WARN" &&
			rec["actor_user_id"] == admin.ID &&
			rec["actor_email"] == admin.Email &&
			rec["target_user_id"] == userA.ID {
			foundSingle = true
			break
		}
	}
	if !foundSingle {
		t.Fatalf("expected WARN audit log for per-user pause with actor_user_id=%q actor_email=%q target_user_id=%q; got records=%v",
			admin.ID, admin.Email, userA.ID, logBuf.Records(t))
	}

	// 2. Unconfirmed global kill switch must NOT emit a global audit log.
	logBuf.Reset()
	noConfirmRec := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, nil, false)
	if noConfirmRec.Code != http.StatusSeeOther {
		t.Fatalf("unconfirmed global kill switch status = %d, want 303", noConfirmRec.Code)
	}
	for _, rec := range logBuf.Records(t) {
		if rec["scope"] == "global" {
			t.Fatalf("unexpected global kill switch audit log without confirm_kill=1: %v", rec)
		}
	}

	// 3. Confirmed global kill switch emits structured WARN audit log with actor_user_id, actor_email, scope="global", paused_users, paused_connections.
	logBuf.Reset()
	globalRec := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, url.Values{
		"confirm_kill": {"1"},
	}, false)
	if globalRec.Code != http.StatusSeeOther {
		t.Fatalf("global kill switch status = %d, want 303", globalRec.Code)
	}
	var foundGlobal bool
	for _, rec := range logBuf.Records(t) {
		if rec["level"] == "WARN" &&
			rec["actor_user_id"] == admin.ID &&
			rec["actor_email"] == admin.Email &&
			rec["scope"] == "global" &&
			rec["paused_users"] == float64(1) &&
			rec["paused_connections"] == float64(1) {
			foundGlobal = true
			break
		}
	}
	if !foundGlobal {
		t.Fatalf("expected WARN audit log for global kill switch with actor_user_id=%q actor_email=%q scope=global paused_users=1 paused_connections=1; got records=%v",
			admin.ID, admin.Email, logBuf.Records(t))
	}
}

func extractIntegrationPreviewItems(t *testing.T, rawHTML string) []string {
	t.Helper()
	doc := parseHTMLDoc(t, rawHTML)
	var items []string
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "section" || !hasHTMLClass(n, "trace-integrations") {
			return
		}
		walkHTML(n, func(li *html.Node) {
			if li.Type == html.ElementNode && li.Data == "li" {
				items = append(items, nodeText(li))
			}
		})
	})
	return items
}

func TestChutePreview_JiraIncludeBodyRendersFullStructuredEmailBody(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }
	srv, database, sessions, _, ks, reg, rt := newTestServerWithBodyPolicy(t, false, jiraOnly, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-jira-full", false)
	repo := database.ForUser(user.ID)

	jiraConn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("CHUTE_JIRA_TOKEN"),
	})

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Ticket & File",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Create ticket", NextID: "n_jira"},
					{ID: "b2", Label: "File mail", NextID: "n_act"},
				}},
			},
			"n_jira": {
				ID:    "n_jira",
				Type:  ir.TypeIntegration,
				Title: "Open Jira Ticket",
				Integration: &ir.Integration{
					ConnectionID:    jiraConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
					Params:          map[string]string{"project_key": "ZAM", "issue_type": "Task"},
				},
			},
			"n_act": {
				ID:     "n_act",
				Type:   ir.TypeAction,
				Title:  "Move to Support",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Support"},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed jira full preview"); err != nil {
		t.Fatal(err)
	}

	const tailCanary = "JIRA_FULL_EMAIL_TAIL_CANARY_99"
	longBody := "Intro paragraph of incident report. " + strings.Repeat("Detailed diagnostic line. ", 15) + tailCanary
	rt.reset()

	dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"Alice Sender"},
		"from_email": {"alice@example.com"},
		"subject":    {"Production Alert 99"},
		"body":       {longBody},
	}, true)
	if dropRec.Code != http.StatusOK {
		t.Fatalf("POST /test/drop status = %d, want 200 (body=%.300s)", dropRec.Code, dropRec.Body.String())
	}

	items := extractIntegrationPreviewItems(t, dropRec.Body.String())
	if len(items) != 1 {
		t.Fatalf("expected 1 integration preview item, got %d: %+v", len(items), items)
	}
	jiraPreview := items[0]
	if !strings.Contains(jiraPreview, tailCanary) {
		t.Fatalf("Jira preview with IncludeBody=true and MessageTemplate={{body_preview}} must render full email body beyond 240-rune preview (missing %q); got: %q", tailCanary, jiraPreview)
	}
	if !strings.Contains(jiraPreview, "alice@example.com") {
		t.Fatalf("Jira structured email preview must include sender metadata (alice@example.com); got: %q", jiraPreview)
	}
	if rt.callCount() != 0 {
		t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
	}
}

func TestChutePreview_SlackUnderJiraOnlyPolicyPreviewsBodyPreviewOnly(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }
	srv, database, sessions, _, ks, reg, rt := newTestServerWithBodyPolicy(t, false, jiraOnly, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-jira-vs-slack", false)
	repo := database.ForUser(user.ID)

	jiraConn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("CHUTE_MIX_JIRA_TOKEN"),
	})
	slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Ops Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/CHUTEMIX1"),
	})

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Jira & Slack",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Jira lane", NextID: "n_jira"},
					{ID: "b2", Label: "Slack lane", NextID: "n_slack"},
				}},
			},
			"n_jira": {
				ID:    "n_jira",
				Type:  ir.TypeIntegration,
				Title: "Jira Ticket Step",
				Integration: &ir.Integration{
					ConnectionID:    jiraConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
					Params:          map[string]string{"project_key": "ZAM", "issue_type": "Task"},
				},
			},
			"n_slack": {
				ID:    "n_slack",
				Type:  ir.TypeIntegration,
				Title: "Slack Notify Step",
				Integration: &ir.Integration{
					ConnectionID:    slackConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
				},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed jira+slack preview"); err != nil {
		t.Fatal(err)
	}

	const headMarker = "SAFE_PREVIEW_HEAD_101"
	const tailCanary = "TAIL_CANARY_JIRA_ONLY_101"
	longBody := headMarker + " " + strings.Repeat("Routine context sentence. ", 15) + tailCanary
	rt.reset()

	dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"Alice Sender"},
		"from_email": {"alice@example.com"},
		"subject":    {"Dual Channel Alert 101"},
		"body":       {longBody},
	}, true)
	if dropRec.Code != http.StatusOK {
		t.Fatalf("POST /test/drop status = %d, want 200", dropRec.Code)
	}

	items := extractIntegrationPreviewItems(t, dropRec.Body.String())
	if len(items) != 2 {
		t.Fatalf("expected 2 integration preview items (Jira + Slack), got %d: %+v", len(items), items)
	}
	var jiraPreview, slackPreview string
	for _, it := range items {
		if strings.Contains(it, "Jira Ticket Step") {
			jiraPreview = it
		}
		if strings.Contains(it, "Slack Notify Step") {
			slackPreview = it
		}
	}
	if jiraPreview == "" || slackPreview == "" {
		t.Fatalf("expected both Jira and Slack preview items, got %+v", items)
	}
	if !strings.Contains(jiraPreview, tailCanary) || !strings.Contains(jiraPreview, "alice@example.com") {
		t.Fatalf("Jira preview under jira-only policy must include full structured body (%q + sender); got: %q", tailCanary, jiraPreview)
	}
	if !strings.Contains(slackPreview, headMarker) {
		t.Fatalf("Slack preview must contain BodyPreview head %q; got: %q", headMarker, slackPreview)
	}
	if strings.Contains(slackPreview, tailCanary) {
		t.Fatalf("Slack preview under jira-only policy must NOT leak full body beyond BodyPreview (%q); got: %q", tailCanary, slackPreview)
	}
	if rt.callCount() != 0 {
		t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
	}
}

func TestChutePreview_JiraIncludeBodyFalsePreviewsBodyPreviewOnly(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }
	srv, database, sessions, _, ks, reg, _ := newTestServerWithBodyPolicy(t, false, jiraOnly, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-jira-off", false)
	repo := database.ForUser(user.ID)

	jiraConn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("CHUTE_OFF_JIRA_TOKEN"),
	})

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_jira",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_jira": {
				ID:    "n_jira",
				Type:  ir.TypeIntegration,
				Title: "Jira Preview Only",
				Integration: &ir.Integration{
					ConnectionID:    jiraConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     false,
					Params:          map[string]string{"project_key": "ZAM", "issue_type": "Task"},
				},
			},
		},
	}
	rawIR, _ := ir.Marshal(wf)
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed jira include_body false"); err != nil {
		t.Fatal(err)
	}

	const headMarker = "SAFE_PREVIEW_HEAD_102"
	const tailCanary = "TAIL_CANARY_DISABLED_102"
	longBody := headMarker + " " + strings.Repeat("Routine context sentence. ", 15) + tailCanary

	dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"Alice Sender"},
		"from_email": {"alice@example.com"},
		"subject":    {"Preview Only Subject"},
		"body":       {longBody},
	}, true)
	if dropRec.Code != http.StatusOK {
		t.Fatalf("POST /test/drop status = %d, want 200", dropRec.Code)
	}

	items := extractIntegrationPreviewItems(t, dropRec.Body.String())
	if len(items) != 1 {
		t.Fatalf("expected 1 integration preview item, got %d", len(items))
	}
	if !strings.Contains(items[0], headMarker) {
		t.Fatalf("expected BodyPreview head %q in Jira preview, got %q", headMarker, items[0])
	}
	if strings.Contains(items[0], tailCanary) {
		t.Fatalf("Jira preview with IncludeBody=false must NOT leak tail canary %q; got %q", tailCanary, items[0])
	}
}

func TestChutePreview_NilAllowsBodyFailsClosedForJira(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithBodyPolicy(t, false, nil, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-nil-policy", false)
	repo := database.ForUser(user.ID)

	jiraConn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("CHUTE_NIL_JIRA_TOKEN"),
	})

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_jira",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_jira": {
				ID:    "n_jira",
				Type:  ir.TypeIntegration,
				Title: "Jira Nil Policy",
				Integration: &ir.Integration{
					ConnectionID:    jiraConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
					Params:          map[string]string{"project_key": "ZAM", "issue_type": "Task"},
				},
			},
		},
	}
	rawIR, _ := ir.Marshal(wf)
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed jira nil policy"); err != nil {
		t.Fatal(err)
	}

	const tailCanary = "TAIL_CANARY_NIL_POLICY_103"
	longBody := strings.Repeat("Routine context sentence. ", 15) + tailCanary

	dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"Alice Sender"},
		"from_email": {"alice@example.com"},
		"subject":    {"Nil Policy Subject"},
		"body":       {longBody},
	}, true)
	if dropRec.Code != http.StatusOK {
		t.Fatalf("POST /test/drop status = %d, want 200", dropRec.Code)
	}

	items := extractIntegrationPreviewItems(t, dropRec.Body.String())
	if len(items) != 1 {
		t.Fatalf("expected 1 integration preview item, got %d", len(items))
	}
	if strings.Contains(items[0], tailCanary) {
		t.Fatalf("nil AllowsBody policy must fail closed and suppress full email body %q; got %q", tailCanary, items[0])
	}
}

func TestChutePreview_JSMOmitDescriptionSuppressesFullBodyPreview(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }
	srv, database, sessions, _, ks, reg, rt := newTestServerWithBodyPolicy(t, false, jiraOnly, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-jsm-omit-desc", false)
	repo := database.ForUser(user.ID)

	jiraConn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("CHUTE_OMIT_DESC_TOKEN"),
	})

	encodedOmit, err := integration.EncodeJSMFieldPayload(integration.JSMFieldPayload{
		Omit: []string{"description"},
	})
	if err != nil {
		t.Fatalf("EncodeJSMFieldPayload: %v", err)
	}

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_jsm",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_jsm": {
				ID:    "n_jsm",
				Type:  ir.TypeIntegration,
				Title: "Password Reset JSM",
				Integration: &ir.Integration{
					ConnectionID:    jiraConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
					Params: map[string]string{
						"project_key":       "ITHELP",
						"service_desk_id":   "2",
						"request_type_id":   "30",
						"request_type_name": "Password Reset",
						"jsm_fields":        encodedOmit,
					},
				},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed jsm omit description"); err != nil {
		t.Fatal(err)
	}

	const tailCanary = "TAIL_CANARY_OMIT_DESC_104"
	longBody := "PREVIEW_HEAD_OMIT_104 " + strings.Repeat("Routine context sentence. ", 15) + tailCanary
	rt.reset()

	dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"Alice Sender"},
		"from_email": {"alice@example.com"},
		"subject":    {"Password Reset Request 104"},
		"body":       {longBody},
	}, true)
	if dropRec.Code != http.StatusOK {
		t.Fatalf("POST /test/drop status = %d, want 200 (body=%.300s)", dropRec.Code, dropRec.Body.String())
	}

	items := extractIntegrationPreviewItems(t, dropRec.Body.String())
	if len(items) != 1 {
		t.Fatalf("expected 1 integration preview item, got %d: %+v", len(items), items)
	}
	if !strings.Contains(items[0], "Password Reset Request 104") {
		t.Fatalf("expected Title in JSM preview, got %q", items[0])
	}
	if strings.Contains(items[0], tailCanary) {
		t.Fatalf("JSM preview with jsm_fields omit=[description] must NOT render full body %q; got %q", tailCanary, items[0])
	}
	if strings.Contains(items[0], "alice@example.com") {
		t.Fatalf("JSM preview with jsm_fields omit=[description] must NOT render structured full-body description metadata; got %q", items[0])
	}
	if rt.callCount() != 0 {
		t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
	}
}

func TestChutePreview_JiraCustomMessageTemplatePreservesPrecedence(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }
	srv, database, sessions, _, ks, reg, rt := newTestServerWithBodyPolicy(t, false, jiraOnly, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-jira-custom-tmpl", false)
	repo := database.ForUser(user.ID)

	jiraConn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "Ops Jira", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("CHUTE_CUSTOM_TMPL_TOKEN"),
	})

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_jira",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_jira": {
				ID:    "n_jira",
				Type:  ir.TypeIntegration,
				Title: "Jira Custom Template",
				Integration: &ir.Integration{
					ConnectionID:    jiraConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "Custom alert: {{subject}} — {{body_preview}}",
					IncludeBody:     true,
					Params:          map[string]string{"project_key": "ZAM", "issue_type": "Task"},
				},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveDraft(ctx, 0, rawIR, "seed jira custom template"); err != nil {
		t.Fatal(err)
	}

	const headMarker = "CUSTOM_HEAD_105"
	const tailCanary = "TAIL_CANARY_CUSTOM_TMPL_105"
	longBody := headMarker + " " + strings.Repeat("Detailed context line. ", 15) + tailCanary
	rt.reset()

	dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
		"mode":       {"custom"},
		"from_name":  {"Alice Sender"},
		"from_email": {"alice@example.com"},
		"subject":    {"Escalation 105"},
		"body":       {longBody},
	}, true)
	if dropRec.Code != http.StatusOK {
		t.Fatalf("POST /test/drop status = %d, want 200 (body=%.300s)", dropRec.Code, dropRec.Body.String())
	}

	items := extractIntegrationPreviewItems(t, dropRec.Body.String())
	if len(items) != 1 {
		t.Fatalf("expected 1 integration preview item, got %d: %+v", len(items), items)
	}
	if !strings.Contains(items[0], "Custom alert: Escalation 105 — "+headMarker) {
		t.Fatalf("Jira preview must expand custom MessageTemplate with precedence; got %q", items[0])
	}
	if strings.Contains(items[0], tailCanary) {
		t.Fatalf("Jira custom MessageTemplate without {{body}} must NOT be overwritten by default full-body description (%q); got %q", tailCanary, items[0])
	}
	if strings.Contains(items[0], "alice@example.com") {
		t.Fatalf("Jira custom MessageTemplate must NOT be replaced by default structured metadata (alice@example.com); got %q", items[0])
	}
	if rt.callCount() != 0 {
		t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
	}
}
