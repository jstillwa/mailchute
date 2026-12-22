package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
)

var (
	// ErrFreshCredentialRequired reports an origin or auth-mode change without a new credential.
	ErrFreshCredentialRequired = errors.New("integration: fresh credential required for this change")
	// ErrProviderDisabled reports a provider that is disabled by configuration.
	ErrProviderDisabled = errors.New("integration: provider is disabled")
	// ErrInvalidConfig reports malformed or disallowed connection configuration.
	ErrInvalidConfig = errors.New("integration: invalid connection configuration")
	// ErrInvalidNodeParams reports invalid workflow node parameters for a provider.
	ErrInvalidNodeParams = errors.New("integration: invalid node parameters")
)

// ConnErrorClass classifies how a delivery failure affects the connection circuit breaker.
type ConnErrorClass int

const (
	ConnErrNone ConnErrorClass = iota
	ConnErrTransient
	ConnErrAuthOrGone
)

// ConnectionInput carries user-supplied fields for creating or updating a connection.
type ConnectionInput struct {
	Name                string
	URL                 config.Secret
	AuthMode            string
	BearerToken         config.Secret
	RotateSecret        bool
	SiteHost            string
	Email               string
	APIToken            config.Secret
	ExistingConfigJSON  []byte
	ExistingSecretsJSON []byte
}

// ValidatedConnection holds split non-secret config and secret payloads ready for storage.
type ValidatedConnection struct {
	Origin        string
	ConfigJSON    []byte
	SecretsJSON   []byte
	OneTimeSecret string
}

// TestResult reports the outcome of Provider.TestConnection.
type TestResult struct {
	OK                bool
	Message           string
	UpdatedConfigJSON []byte
}

// EmailContext contains email and routing metadata used for delivery payloads and templates.
type EmailContext struct {
	From              string
	FromName          string
	Subject           string
	BodyPreview       string
	Body              string
	UniqueBody        string
	Folder            string
	MatchedPath       string
	WebLink           string
	ReceivedAt        time.Time
	WorkflowName      string
	NodeTitle         string
	DeliveryID        string
	ImmutableMsgID    string
	ConversationID    string
	InternetMessageID string
	IncludeBody       bool
}

// NodeConfig carries per-node delivery settings from the workflow IR.
type NodeConfig struct {
	NodeID          string
	Title           string
	TitleTemplate   string
	MessageTemplate string
	IncludeBody     bool
	Params          map[string]string
}

// ThreadLinkContext carries an existing Jira/JSM issue link hydrated at dispatch time.
type ThreadLinkContext struct {
	Origin   string
	IssueKey string
	IsJSM    bool
}

// DeliveryPayload is the encrypted outbox payload passed to Provider.Deliver.
type DeliveryPayload struct {
	Email        EmailContext
	Node         NodeConfig
	AllowBody    bool
	FollowThread bool `json:"follow_thread,omitempty"`
	PriorClaimed bool
	ThreadLink   *ThreadLinkContext `json:"-"`
}

// DeliverResult captures the scrubbed outcome of one delivery attempt.
type DeliverResult struct {
	ExternalURL           string
	DeliveryKind          string
	TargetIssueKey        string
	ThreadLinkUpsert      *db.IntegrationThreadLinkUpsert
	DeleteStaleLink       bool
	OverflowBody          []byte
	OverflowIsJSM         bool
	OverflowServiceDeskID string
	Permanent             bool
	ConnErrorClass        ConnErrorClass
	RetryAfter            time.Duration
	ScrubbedError         string
}

// OverflowAttacher is optionally implemented by providers that upload a best-effort
// overflow body attachment after a delivery has been durably committed.
type OverflowAttacher interface {
	AttachOverflowBody(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, issueKey string, isJSM bool, serviceDeskID string, body []byte) error
}

// Provider defines the contract implemented by each outbound integration.
type Provider interface {
	ID() string
	DisplayName() string
	ValidateConnection(in ConnectionInput) (ValidatedConnection, error)
	ValidateNodeParams(params map[string]string) error
	TestConnection(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte) (TestResult, error)
	Deliver(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, payload DeliveryPayload, attempt int) (DeliverResult, error)
}

// Registry indexes configured integration providers by ID.
type Registry struct {
	byID map[string]Provider
	list []Provider
}

// NewRegistry builds a Registry from the given providers in order.
func NewRegistry(providers ...Provider) *Registry {
	reg := &Registry{
		byID: make(map[string]Provider, len(providers)),
		list: make([]Provider, 0, len(providers)),
	}
	for _, p := range providers {
		if p == nil {
			continue
		}
		if _, exists := reg.byID[p.ID()]; exists {
			continue
		}
		reg.byID[p.ID()] = p
		reg.list = append(reg.list, p)
	}
	return reg
}

// DefaultRegistryConfig configures NewDefaultRegistry.
type DefaultRegistryConfig struct {
	WebhookAllowedHosts []string
	Logger              *slog.Logger
}

// NewDefaultRegistry returns a Registry containing webhook, slack, teams, and jira.
func NewDefaultRegistry(cfg DefaultRegistryConfig) *Registry {
	return NewRegistry(
		NewWebhookProvider(cfg.WebhookAllowedHosts),
		NewSlackProvider(),
		NewTeamsProvider(),
		NewJiraProviderWithLogger(cfg.Logger),
	)
}

type providerLoggerCtxKey struct{}

func withProviderLogger(ctx context.Context, logger *slog.Logger) context.Context {
	if logger == nil {
		return ctx
	}
	return context.WithValue(ctx, providerLoggerCtxKey{}, logger)
}

func providerLoggerFromContext(ctx context.Context) *slog.Logger {
	if ctx == nil {
		return nil
	}
	l, _ := ctx.Value(providerLoggerCtxKey{}).(*slog.Logger)
	return l
}

// Get returns the provider for id, if registered.
func (r *Registry) Get(id string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	p, ok := r.byID[id]
	return p, ok
}

// List returns a defensive copy of registered providers in registration order.
func (r *Registry) List() []Provider {
	if r == nil {
		return nil
	}
	out := make([]Provider, len(r.list))
	copy(out, r.list)
	return out
}

var allowedOWAHosts = map[string]struct{}{
	"outlook.office.com":      {},
	"outlook.office365.com":   {},
	"outlook.cloud.microsoft": {},
	"outlook.live.com":        {},
	"outlook.office365.us":    {},
	"partner.outlook.cn":      {},
}

const maxConnectionNameRunes = 120

func validateConnectionName(name string) error {
	trimmed := strings.TrimSpace(name)
	if utf8.RuneCountInString(trimmed) > maxConnectionNameRunes {
		return ErrInvalidConfig
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return ErrInvalidConfig
		}
	}
	return nil
}

// IsAllowedOWALink checks that raw is an HTTPS port-443 Outlook Web App URL without userinfo or unsafe characters.
func IsAllowedOWALink(raw string) bool {
	if raw == "" {
		return false
	}
	for _, r := range raw {
		switch {
		case r <= 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return false
		case r == '<' || r == '>' || r == '|':
			return false
		case r == 0x061c || r == 0x200e || r == 0x200f:
			return false
		case r >= 0x202a && r <= 0x202e:
			return false
		case r >= 0x2066 && r <= 0x2069:
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Scheme != "https" || u.User != nil {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	_, ok := allowedOWAHosts[normalizeHost(u.Hostname())]
	return ok
}

// ExpandTemplate performs single-pass token substitution with control/bidi sanitization.
// {{body}} expands to "" whenever em.IncludeBody is false.
func ExpandTemplate(tmpl string, em EmailContext) string {
	body := ""
	if em.IncludeBody {
		body = sanitizeText(em.Body)
	}
	received := ""
	if !em.ReceivedAt.IsZero() {
		received = em.ReceivedAt.UTC().Format(time.RFC3339)
	}
	webLink := ""
	if IsAllowedOWALink(em.WebLink) {
		webLink = em.WebLink
	}
	replacer := strings.NewReplacer(
		"{{from}}", sanitizeText(em.From),
		"{{from_name}}", sanitizeText(em.FromName),
		"{{subject}}", sanitizeText(em.Subject),
		"{{body_preview}}", sanitizeText(em.BodyPreview),
		"{{body}}", body,
		"{{folder}}", sanitizeText(em.Folder),
		"{{matched_path}}", sanitizeText(em.MatchedPath),
		"{{web_link}}", webLink,
		"{{received_at}}", received,
		"{{workflow_name}}", sanitizeText(em.WorkflowName),
		"{{node_title}}", sanitizeText(em.NodeTitle),
		"{{delivery_id}}", sanitizeText(em.DeliveryID),
		"{{immutable_msg_id}}", sanitizeText(em.ImmutableMsgID),
	)
	return replacer.Replace(tmpl)
}

func sanitizeText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
		case r == 0x061c || r == 0x200e || r == 0x200f:
		case r >= 0x202a && r <= 0x202e:
		case r >= 0x2066 && r <= 0x2069:
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func urlOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	return "https://" + normalizeHost(u.Hostname())
}

func effectiveEmailContext(p DeliveryPayload) EmailContext {
	em := p.Email
	em.IncludeBody = p.Node.IncludeBody && p.AllowBody
	if !em.IncludeBody {
		em.Body = ""
		em.UniqueBody = ""
	}
	return em
}

func parseRetryAfter(hdr http.Header) time.Duration {
	if hdr == nil {
		return 0
	}
	raw := strings.TrimSpace(hdr.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	maxSecs := int(retryAfterCeiling / time.Second)
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > maxSecs {
			return retryAfterCeiling
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0
		}
		if d > retryAfterCeiling {
			return retryAfterCeiling
		}
		return d
	}
	return 0
}

func classifyHTTPStatus(code int, hdr http.Header, label string) (DeliverResult, error) {
	switch {
	case code >= 200 && code <= 299:
		return DeliverResult{ConnErrorClass: ConnErrNone}, nil
	case code == http.StatusUnauthorized || code == http.StatusForbidden ||
		code == http.StatusNotFound || code == http.StatusGone:
		msg := fmt.Sprintf("%s returned HTTP %d", label, code)
		return DeliverResult{
			ConnErrorClass: ConnErrAuthOrGone,
			ScrubbedError:  msg,
		}, errors.New(msg)
	case code == http.StatusTooManyRequests || code >= 500:
		msg := fmt.Sprintf("%s returned HTTP %d", label, code)
		return DeliverResult{
			ConnErrorClass: ConnErrTransient,
			RetryAfter:     parseRetryAfter(hdr),
			ScrubbedError:  msg,
		}, errors.New(msg)
	case code >= 400:
		msg := fmt.Sprintf("%s returned HTTP %d", label, code)
		return DeliverResult{
			Permanent:      true,
			ConnErrorClass: ConnErrNone,
			ScrubbedError:  msg,
		}, errors.New(msg)
	default:
		msg := fmt.Sprintf("%s returned HTTP %d", label, code)
		return DeliverResult{
			ConnErrorClass: ConnErrTransient,
			ScrubbedError:  msg,
		}, errors.New(msg)
	}
}

func scrubTransportResult(err error, label string) (DeliverResult, error) {
	msg := label + " delivery failed: " + err.Error()
	if errors.Is(err, ErrBlockedAddress) || errors.Is(err, ErrRedirectRefused) || errors.Is(err, ErrURLNotAllowed) {
		return DeliverResult{
			Permanent:      true,
			ConnErrorClass: ConnErrAuthOrGone,
			ScrubbedError:  msg,
		}, errors.New(msg)
	}
	return DeliverResult{
		ConnErrorClass: ConnErrTransient,
		ScrubbedError:  msg,
	}, errors.New(msg)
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

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
