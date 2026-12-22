package web

import (
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/mailrun"
	webassets "github.com/jstillwa/mailchute/web"
)

// Config configures the host-split web server.
type Config struct {
	DB                    *db.DB
	Sessions              *auth.SessionManager
	OIDC                  *auth.OIDCHandler
	Coach                 coach.Coach
	Decider               decider.Decider
	StormLimiter          *decider.StormLimiter
	Executor              *mailrun.Executor
	WebhookHandler        *mailrun.WebhookHandler
	Keystore              *integration.Keystore
	IntegrationClient     *integration.SafeHTTPClient
	IntegrationRegistry   *integration.Registry
	AllowsBody            func(providerID string) bool
	DisableThreadComments bool
	OnSortingChanged      func(userID string, enabled bool)
	CanaryHalted          func() bool
	OktaOrigin            string
	HooksHost             string
	OrgName               string
	Version               string
	ReleaseDate           string
	DevMode               bool
	Logger                *slog.Logger
	Now                   func() time.Time
}

// Server serves the HTML-first UI host and (when configured) the isolated
// Graph webhook host.
type Server struct {
	db                    *db.DB
	sessions              *auth.SessionManager
	oidc                  *auth.OIDCHandler
	coach                 coach.Coach
	decider               decider.Decider
	stormLimiter          *decider.StormLimiter
	executor              *mailrun.Executor
	webhooks              *mailrun.WebhookHandler
	keystore              *integration.Keystore
	integrationClient     *integration.SafeHTTPClient
	integrationRegistry   *integration.Registry
	allowsBodyFn          func(providerID string) bool
	disableThreadComments bool
	onSortingChanged      func(userID string, enabled bool)
	canaryHalted          func() bool
	templates             *templateSet
	cspHeader             string
	hooksHost             string
	orgName               string
	devMode               bool
	logger                *slog.Logger
	now                   func() time.Time

	intGuardMu     sync.Mutex
	intRateHits    map[string][]time.Time
	intInFlight    map[string]bool
	jiraMetaCache  *jiraMetaCache
	jiraPickerMu   sync.Mutex
	jiraPickerHits map[string][]time.Time

	uiHandler    http.Handler
	hooksHandler http.Handler
}

// NewServer builds the Server and validates embedded templates and static assets.
func NewServer(cfg Config) (*Server, error) {
	if cfg.DB == nil {
		return nil, errors.New("web: DB is required")
	}
	if cfg.Sessions == nil {
		return nil, errors.New("web: SessionManager is required")
	}
	ts, err := loadTemplates(cfg.Version, cfg.ReleaseDate)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	s := &Server{
		db:                    cfg.DB,
		sessions:              cfg.Sessions,
		oidc:                  cfg.OIDC,
		coach:                 cfg.Coach,
		decider:               cfg.Decider,
		stormLimiter:          cfg.StormLimiter,
		executor:              cfg.Executor,
		webhooks:              cfg.WebhookHandler,
		keystore:              cfg.Keystore,
		integrationClient:     cfg.IntegrationClient,
		integrationRegistry:   cfg.IntegrationRegistry,
		allowsBodyFn:          cfg.AllowsBody,
		disableThreadComments: cfg.DisableThreadComments,
		onSortingChanged:      cfg.OnSortingChanged,
		canaryHalted:          cfg.CanaryHalted,
		templates:             ts,
		cspHeader:             buildCSPHeader(cfg.OktaOrigin),
		hooksHost:             normalizedHostOnly(cfg.HooksHost),
		orgName:               strings.TrimSpace(cfg.OrgName),
		devMode:               cfg.DevMode,
		logger:                logger,
		now:                   nowFn,
		intRateHits:           make(map[string][]time.Time),
		intInFlight:           make(map[string]bool),
		jiraPickerHits:        make(map[string][]time.Time),
	}
	s.jiraMetaCache = newJiraMetaCache(func() time.Time { return s.now() })

	s.uiHandler = s.withAccessLog("ui", s.withSecurityAndRecovery(s.buildUIMux()))
	s.hooksHandler = s.withAccessLog("hooks", s.buildHooksMux())
	return s, nil
}

// Handler returns the root split-ingress http.Handler.
func (s *Server) Handler() http.Handler {
	return s
}

func (s *Server) allowsBody(providerID string) bool {
	if s == nil || s.allowsBodyFn == nil || providerID == "" {
		return false
	}
	return s.allowsBodyFn(providerID)
}

// ServeHTTP enforces host-based split ingress: hooks host serves ONLY
// POST /webhooks/graph, POST /webhooks/graph/lifecycle, and bare GET /readyz;
// UI host refuses all /webhooks/* paths with 404.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.hooksHost != "" && normalizedHostOnly(r.Host) == s.hooksHost {
		s.hooksHandler.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/webhooks" || strings.HasPrefix(r.URL.Path, "/webhooks/") {
		http.NotFound(w, r)
		return
	}
	s.uiHandler.ServeHTTP(w, r)
}

func (s *Server) buildHooksMux() http.Handler {
	mux := http.NewServeMux()
	if s.webhooks != nil {
		s.webhooks.RegisterRoutes(mux)
	}
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.ReadyCheck(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && (r.URL.Path == "/webhooks/graph" || r.URL.Path == "/webhooks/graph/lifecycle"):
			if s.webhooks == nil {
				http.NotFound(w, r)
				return
			}
			mux.ServeHTTP(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/readyz":
			mux.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func (s *Server) buildUIMux() *http.ServeMux {
	mux := http.NewServeMux()

	staticSub, _ := fs.Sub(webassets.FS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticSub))))

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"status":"ok"}`)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.ReadyCheck(r.Context()); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, `{"status":"not_ready"}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"status":"ready"}`)
	})

	// Authentication routes
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("GET /auth/login", func(w http.ResponseWriter, r *http.Request) {
		if s.oidc != nil {
			s.oidc.HandleLogin(w, r)
			return
		}
		if config.IsDevBuild && s.devMode {
			http.Redirect(w, r, "/dev/login", http.StatusSeeOther)
			return
		}
		http.Error(w, "OIDC not configured", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("GET /auth/callback", func(w http.ResponseWriter, r *http.Request) {
		if s.oidc == nil {
			http.NotFound(w, r)
			return
		}
		s.oidc.HandleCallback(w, r)
	})
	mux.HandleFunc("POST /auth/logout", s.requireSession(func(w http.ResponseWriter, r *http.Request, _ db.User, _ db.Session) {
		if err := s.sessions.Logout(r.Context(), w, r); err != nil {
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}))

	// Dev switcher routes (compiled out in production !devmode builds).
	if config.IsDevBuild && s.devMode {
		auth.RegisterDevRoutes(mux, s.db, s.sessions, s.logger)
	} else {
		mux.HandleFunc("/dev/", http.NotFound)
	}

	// Pachinko Board & Workflow Designer
	mux.HandleFunc("GET /{$}", s.requireSession(s.handleBoardGet))
	mux.HandleFunc("POST /templates/load", s.requireSession(s.handleTemplateLoad))
	mux.HandleFunc("POST /draft/nodes", s.requireSession(s.handleNodeAdd))
	mux.HandleFunc("POST /draft/nodes/{id}/insert-before", s.requireSession(s.handleNodeInsertBefore))
	mux.HandleFunc("POST /draft/nodes/{id}", s.requireSession(s.handleNodeUpdate))
	mux.HandleFunc("POST /draft/nodes/{id}/buckets", s.requireSession(s.handleNodeBuckets))
	mux.HandleFunc("POST /draft/nodes/{id}/branches", s.requireSession(s.handleNodeAndBranches))
	mux.HandleFunc("POST /draft/nodes/{id}/improve", s.requireSession(s.handleNodeImprove))
	mux.HandleFunc("POST /draft/nodes/{id}/improve/apply", s.requireSession(s.handleNodeImproveApply))
	mux.HandleFunc("POST /draft/nodes/{id}/delete", s.requireSession(s.handleNodeDelete))
	mux.HandleFunc("POST /draft/undo", s.requireSession(s.handleDraftUndo))
	mux.HandleFunc("POST /workflow/publish", s.requireSession(s.handleWorkflowPublish))
	mux.HandleFunc("POST /workflow/revert", s.requireSession(s.handleWorkflowRevert))
	mux.HandleFunc("POST /workflow/toggle", s.requireSession(s.handleWorkflowToggle))

	// Test Chute
	mux.HandleFunc("POST /test/generate", s.requireSession(s.handleTestGenerate))
	mux.HandleFunc("POST /test/drop", s.requireSession(s.handleTestDrop))

	// GAL Search & Rule Assistant
	mux.HandleFunc("GET /gal/search", s.handleGALSearchAuthed)
	mux.HandleFunc("POST /assistant/message", s.requireSession(s.handleAssistantMessage))
	mux.HandleFunc("POST /assistant/apply", s.requireSession(s.handleAssistantApply))
	mux.HandleFunc("POST /assistant/reset", s.requireSession(s.handleAssistantReset))

	// Help & Welcome Tutorial
	mux.HandleFunc("GET /help", s.requireSession(s.handleHelpGet))
	mux.HandleFunc("POST /tutorial/dismiss", s.requireSession(s.handleTutorialDismiss))
	mux.HandleFunc("POST /tutorial/reset", s.requireSession(s.handleTutorialReset))

	// Integrations
	mux.HandleFunc("GET /integrations", s.requireSession(s.handleIntegrationsGet))
	mux.HandleFunc("GET /integrations/jira-editor", s.requireSession(s.handleJiraEditorFragment))
	mux.HandleFunc("POST /integrations", s.requireSession(s.handleIntegrationCreate))
	mux.HandleFunc("POST /integrations/{id}/update", s.requireSession(s.handleIntegrationUpdate))
	mux.HandleFunc("POST /integrations/{id}/test", s.requireSession(s.handleIntegrationTest))
	mux.HandleFunc("POST /integrations/{id}/toggle", s.requireSession(s.handleIntegrationToggle))
	mux.HandleFunc("POST /integrations/{id}/delete", s.requireSession(s.handleIntegrationDelete))

	// Activity Log & Bulk Undo
	mux.HandleFunc("GET /activity", s.requireSession(s.handleActivityGet))
	mux.HandleFunc("POST /activity/restore", s.requireSession(s.handleActivityRestore))
	mux.HandleFunc("POST /activity/correct", s.requireSession(s.handleActivityCorrect))

	// Admin Operations
	mux.HandleFunc("GET /admin", s.requireAdmin(s.handleAdminGet))
	mux.HandleFunc("POST /admin/kill-switch", s.requireAdmin(s.handleAdminKillSwitch))

	return mux
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/login" {
		http.NotFound(w, r)
		return
	}
	if _, _, err := s.sessions.Authenticate(r.Context(), r); err == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.templates.render(w, http.StatusOK, "login.html", loginVM{
		pageChrome: pageChrome{
			ShowTopbar:   false,
			SectionLabel: "Sign in",
			ErrorBanner:  loginErrorMessage(r.URL.Query().Get("err")),
		},
		OrgName:         s.orgName,
		OIDCEnabled:     s.oidc != nil,
		DevLoginEnabled: config.IsDevBuild && s.devMode,
	})
}

var allowedLoginErrors = map[string]string{
	"session_expired":  "Your session expired. Please sign in again.",
	"auth_failed":      "Sign-in failed. Please try again.",
	"access_denied":    "Access was denied by your identity provider.",
	"missing_rbac":     "Your account is not in the required access group.",
	"invalid_state":    "Sign-in request expired or was invalid. Please try again.",
	"oidc_unavailable": "Single sign-on is temporarily unavailable.",
}

func loginErrorMessage(raw string) string {
	code := strings.TrimSpace(raw)
	if code == "" {
		return ""
	}
	if msg, ok := allowedLoginErrors[strings.ToLower(code)]; ok {
		return msg
	}
	return "Please sign in again."
}

func normalizedHostOnly(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	return strings.TrimRight(strings.ToLower(trimmed), ".")
}
