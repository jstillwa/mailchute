// Package config reads the service configuration from environment variables
// only, validates it at startup, and keeps secrets out of logs.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
)

// Env values.
const (
	EnvProduction  = "production"
	EnvDevelopment = "development"
)

// Decider providers. local_dev exists only in devmode builds.
const (
	DeciderTypeSafeJev     = "typesafe_jev"
	DeciderGoogleDecisions = "google_decisions"
	DeciderLocalDev        = "local_dev"
	defaultCoachModel      = "anthropic/claude-sonnet-5-5"
	defaultListenAddr      = ":8080"
	minSessionSecretBytes  = 32
	minRBACCanaryMailboxes = 2
	redacted               = "[REDACTED]"
)

// Secret holds a credential. Every formatting path (fmt, slog, JSON) prints
// [REDACTED]; call Reveal at the one place the raw value is needed.
type Secret string

// Reveal returns the raw secret.
func (s Secret) Reveal() string { return string(s) }

// String redacts.
func (s Secret) String() string { return redactIfSet(s) }

// GoString redacts %#v.
func (s Secret) GoString() string { return redactIfSet(s) }

// LogValue redacts slog output.
func (s Secret) LogValue() slog.Value { return slog.StringValue(redactIfSet(s)) }

// MarshalText redacts JSON and text encoders.
func (s Secret) MarshalText() ([]byte, error) { return []byte(redactIfSet(s)), nil }

func redactIfSet(s Secret) string {
	if s == "" {
		return ""
	}
	return redacted
}

// Config is the validated service configuration.
type Config struct {
	Env string
	// DevMode enables the dev user switcher, mock mailbox, and local_dev
	// decider. It can only be true in a devmode build (IsDevBuild).
	DevMode bool

	ListenAddr   string
	BaseURL      *url.URL // UI host
	HooksBaseURL *url.URL // public Graph webhook host; nil until webhooks are enabled
	DBPath       string
	OrgName      string

	SessionSecret Secret
	CSRFSecret    Secret

	OktaIssuer       *url.URL
	OktaClientID     string
	OktaClientSecret Secret
	OktaAdminGroup   string

	GraphTenantID     string
	GraphClientID     string
	GraphCertPath     string // PEM (certificate + private key) mounted read-only outside /data
	GraphNextCertPath string // optional overlap certificate during rotation
	EntraRBACGroupID  string
	RBACCanaryUPNs    []string

	DeciderProvider       string
	DeciderModel          string
	TypeSafeAPIKey        Secret
	TypeSafeBaseURL       *url.URL // optional override (SystemOne-compatible hosts)
	GoogleDecisionsAPIKey Secret

	BifrostBaseURL *url.URL
	BifrostAPIKey  Secret
	CoachModel     string

	SlackWebhookURL Secret

	IntegrationEncryptionKey       Secret
	IntegrationWebhookAllowedHosts []string
	IntegrationBlockedCIDRs        []netip.Prefix
	IntegrationAllowBody           bool
	IntegrationAllowBodyProviders  []string
	IntegrationThreadComments      bool
}

// LookupFunc matches os.LookupEnv.
type LookupFunc func(key string) (string, bool)

// FromEnv loads the configuration from the process environment.
func FromEnv() (*Config, error) {
	return Load(os.LookupEnv)
}

// Load reads and validates every variable, returning all problems at once.
// Error messages name variables but never echo their values.
func Load(lookup LookupFunc) (*Config, error) {
	r := reader{lookup: lookup}
	c := &Config{}

	c.Env = r.str("ENV")
	switch c.Env {
	case EnvProduction, EnvDevelopment:
	case "":
		r.fail("ENV", "is required (production or development)")
	default:
		r.fail("ENV", "must be production or development")
	}
	prod := c.Env == EnvProduction

	devRequested := r.str("DEV_MODE")
	switch {
	case devRequested == "" || devRequested == "0":
	case devRequested != "1":
		r.fail("DEV_MODE", "must be 1 or unset")
	case !IsDevBuild:
		r.fail("DEV_MODE", "is not available in this build; dev auth is compiled out of production binaries")
	case prod:
		r.fail("DEV_MODE", "is refused when ENV=production")
	default:
		c.DevMode = true
	}
	if IsDevBuild && prod {
		r.fail("ENV", "production is refused by a devmode build")
	}

	c.ListenAddr = r.str("LISTEN_ADDR")
	if c.ListenAddr == "" {
		c.ListenAddr = defaultListenAddr
	}
	c.BaseURL = r.url("BASE_URL", true, prod)
	c.HooksBaseURL = r.url("HOOKS_BASE_URL", false, true)
	if c.BaseURL != nil && c.HooksBaseURL != nil && normalizedHostPort(c.BaseURL) == normalizedHostPort(c.HooksBaseURL) {
		r.fail("HOOKS_BASE_URL", "must be a different host from BASE_URL (split ingress)")
	}
	c.DBPath = r.str("DB_PATH")
	if c.DBPath == "" {
		r.fail("DB_PATH", "is required")
	}
	c.OrgName = r.str("ORG_NAME")

	c.SessionSecret = Secret(r.str("SESSION_SECRET"))
	if len(c.SessionSecret) < minSessionSecretBytes {
		r.fail("SESSION_SECRET", fmt.Sprintf("must be at least %d bytes", minSessionSecretBytes))
	}
	c.CSRFSecret = Secret(r.str("CSRF_SECRET"))
	if c.CSRFSecret != "" && len(c.CSRFSecret) < minSessionSecretBytes {
		r.fail("CSRF_SECRET", fmt.Sprintf("must be at least %d bytes", minSessionSecretBytes))
	}

	// Production needs real identity, Graph, decider, and coach settings.
	// Dev builds may leave them unset and fall back to dev stand-ins.
	need := prod || !c.DevMode
	c.OktaIssuer = r.url("OKTA_ISSUER", need, true)
	c.OktaClientID = r.required("OKTA_CLIENT_ID", need)
	c.OktaClientSecret = Secret(r.required("OKTA_CLIENT_SECRET", need))
	c.OktaAdminGroup = r.required("OKTA_ADMIN_GROUP", need)

	c.GraphTenantID = r.required("GRAPH_TENANT_ID", need)
	c.GraphClientID = r.required("GRAPH_CLIENT_ID", need)
	c.GraphCertPath = r.required("GRAPH_CERT_PATH", need)
	c.GraphNextCertPath = r.str("GRAPH_NEXT_CERT_PATH")
	c.EntraRBACGroupID = r.required("ENTRA_RBAC_GROUP_ID", need)
	c.RBACCanaryUPNs = r.list("RBAC_CANARY_UPNS", false)
	if need && len(c.RBACCanaryUPNs) < minRBACCanaryMailboxes {
		r.fail("RBAC_CANARY_UPNS", fmt.Sprintf("needs at least %d comma-separated out-of-scope mailboxes", minRBACCanaryMailboxes))
	}

	c.DeciderProvider = r.str("DECIDER_PROVIDER")
	c.DeciderModel = r.str("DECIDER_MODEL")
	c.TypeSafeAPIKey = Secret(r.str("TYPESAFE_API_KEY"))
	c.TypeSafeBaseURL = r.url("TYPESAFE_BASE_URL", false, true)
	c.GoogleDecisionsAPIKey = Secret(r.str("GOOGLE_DECISIONS_API_KEY"))
	switch c.DeciderProvider {
	case DeciderTypeSafeJev:
		if c.TypeSafeAPIKey == "" {
			r.fail("TYPESAFE_API_KEY", "is required for DECIDER_PROVIDER=typesafe_jev")
		}
	case DeciderGoogleDecisions:
		if c.GoogleDecisionsAPIKey == "" {
			r.fail("GOOGLE_DECISIONS_API_KEY", "is required for DECIDER_PROVIDER=google_decisions")
		}
	case DeciderLocalDev:
		if !c.DevMode {
			r.fail("DECIDER_PROVIDER", "local_dev needs a devmode build with DEV_MODE=1")
		}
	case "":
		if c.DevMode {
			c.DeciderProvider = DeciderLocalDev
		} else {
			r.fail("DECIDER_PROVIDER", "is required (typesafe_jev or google_decisions)")
		}
	default:
		r.fail("DECIDER_PROVIDER", "must be typesafe_jev or google_decisions")
	}
	if c.DeciderModel == "" && c.DeciderProvider != DeciderLocalDev {
		r.fail("DECIDER_MODEL", "is required")
	}

	c.BifrostBaseURL = r.urlWithAlias("LLM_BASE_URL", "BIFROST_BASE_URL", need, true)
	c.BifrostAPIKey = Secret(r.requiredWithAlias("LLM_API_KEY", "BIFROST_API_KEY", need))
	c.CoachModel = r.str("COACH_MODEL")
	if c.CoachModel == "" {
		c.CoachModel = defaultCoachModel
	}

	if raw := r.str("SLACK_WEBHOOK_URL"); raw != "" {
		if u, err := url.Parse(raw); err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" {
			r.fail("SLACK_WEBHOOK_URL", "must be an https URL")
		} else {
			c.SlackWebhookURL = Secret(raw)
		}
	}

	if rawKey := r.str("INTEGRATION_ENCRYPTION_KEY"); rawKey != "" {
		c.IntegrationEncryptionKey = Secret(rawKey)
		if _, err := c.IntegrationEncryptionKeyBytes(); err != nil {
			r.fail("INTEGRATION_ENCRYPTION_KEY", "must be a standard base64-encoded 32-byte key")
		}
	} else if c.DevMode {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			r.fail("INTEGRATION_ENCRYPTION_KEY", "failed to generate ephemeral dev key")
		} else {
			c.IntegrationEncryptionKey = Secret(base64.StdEncoding.EncodeToString(buf[:]))
		}
	} else {
		r.fail("INTEGRATION_ENCRYPTION_KEY", "is required")
	}

	c.IntegrationWebhookAllowedHosts = r.list("INTEGRATION_WEBHOOK_ALLOWED_HOSTS", true)
	for _, h := range c.IntegrationWebhookAllowedHosts {
		if strings.HasPrefix(h, "*.") {
			rest := strings.TrimRight(strings.TrimPrefix(h, "*."), ".")
			if rest == "" || strings.Contains(rest, "*") || strings.Contains(rest, "..") {
				r.fail("INTEGRATION_WEBHOOK_ALLOWED_HOSTS", "contains invalid wildcard host")
				break
			}
		} else if h != "*" && strings.Contains(h, "*") {
			r.fail("INTEGRATION_WEBHOOK_ALLOWED_HOSTS", "contains invalid wildcard host")
			break
		}
	}
	if len(c.IntegrationWebhookAllowedHosts) == 0 && c.DevMode {
		c.IntegrationWebhookAllowedHosts = []string{"*"}
	}

	c.IntegrationBlockedCIDRs = r.cidrs("INTEGRATION_BLOCKED_CIDRS")

	rawAllowBody, allowBodySet := lookup("INTEGRATION_ALLOW_BODY")
	switch strings.ToLower(strings.TrimSpace(rawAllowBody)) {
	case "":
		if c.DevMode && !allowBodySet {
			c.IntegrationAllowBody = true
		}
	case "0", "false":
		c.IntegrationAllowBody = false
	case "1", "true":
		c.IntegrationAllowBody = true
	default:
		r.fail("INTEGRATION_ALLOW_BODY", "must be true, false, 1, or 0")
	}

	c.IntegrationAllowBodyProviders = r.list("INTEGRATION_ALLOW_BODY_PROVIDERS", true)
	for _, p := range c.IntegrationAllowBodyProviders {
		if !isValidIntegrationProvider(p) {
			r.fail("INTEGRATION_ALLOW_BODY_PROVIDERS", "must contain only valid provider IDs (webhook, slack, teams, jira)")
			break
		}
	}

	rawThreadComments, _ := lookup("INTEGRATION_THREAD_COMMENTS")
	switch strings.ToLower(strings.TrimSpace(rawThreadComments)) {
	case "", "1", "true":
		c.IntegrationThreadComments = true
	case "0", "false":
		c.IntegrationThreadComments = false
	default:
		r.fail("INTEGRATION_THREAD_COMMENTS", "must be true, false, 1, or 0")
	}

	if err := r.err(); err != nil {
		return nil, err
	}
	return c, nil
}

// AllowsBodyForProvider reports whether email body content may be sent to providerID.
func (c *Config) AllowsBodyForProvider(providerID string) bool {
	if c == nil {
		return false
	}
	norm := strings.ToLower(strings.TrimSpace(providerID))
	if norm == "" {
		return false
	}
	if c.IntegrationAllowBody {
		return true
	}
	for _, p := range c.IntegrationAllowBodyProviders {
		if strings.ToLower(strings.TrimSpace(p)) == norm {
			return true
		}
	}
	return false
}

func isValidIntegrationProvider(id string) bool {
	switch id {
	case "webhook", "slack", "teams", "jira":
		return true
	default:
		return false
	}
}

// IntegrationEncryptionKeyBytes decodes the configured standard base64 key into 32 raw bytes.
func (c *Config) IntegrationEncryptionKeyBytes() ([]byte, error) {
	raw := c.IntegrationEncryptionKey.Reveal()
	if raw == "" {
		return nil, errors.New("config: INTEGRATION_ENCRYPTION_KEY is empty")
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(decoded) != 32 {
		return nil, errors.New("config: INTEGRATION_ENCRYPTION_KEY must be a standard base64-encoded 32-byte key")
	}
	return decoded, nil
}

// OktaOrigin is scheme://host[:port] of the Okta issuer, for the CSP
// form-action directive. It is empty when no issuer is configured.
func (c *Config) OktaOrigin() string {
	if c.OktaIssuer == nil {
		return ""
	}
	return c.OktaIssuer.Scheme + "://" + c.OktaIssuer.Host
}

type reader struct {
	lookup   LookupFunc
	problems []string
}

func (r *reader) str(key string) string {
	v, _ := r.lookup(key)
	return strings.TrimSpace(v)
}

func (r *reader) fail(key, msg string) {
	r.problems = append(r.problems, key+" "+msg)
}

func (r *reader) required(key string, need bool) string {
	v := r.str(key)
	if v == "" && need {
		r.fail(key, "is required")
	}
	return v
}

func (r *reader) requiredWithAlias(primary, fallback string, need bool) string {
	if v := r.str(primary); v != "" {
		return v
	}
	if v := r.str(fallback); v != "" {
		return v
	}
	if need {
		r.fail(primary, fmt.Sprintf("(or %s) is required", fallback))
	}
	return ""
}

func (r *reader) urlWithAlias(primary, fallback string, need, httpsOnly bool) *url.URL {
	if r.str(primary) != "" {
		return r.url(primary, need, httpsOnly)
	}
	if r.str(fallback) != "" {
		return r.url(fallback, need, httpsOnly)
	}
	if need {
		r.fail(primary, fmt.Sprintf("(or %s) is required", fallback))
	}
	return nil
}

func (r *reader) list(key string, lower bool) []string {
	var out []string
	for _, part := range strings.Split(r.str(key), ",") {
		p := strings.TrimSpace(part)
		if lower {
			p = strings.ToLower(p)
		}
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func (r *reader) cidrs(key string) []netip.Prefix {
	raw := r.str(key)
	if raw == "" {
		return nil
	}
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(p)
		if err != nil {
			r.fail(key, "must contain valid comma-separated CIDR prefixes")
			return nil
		}
		out = append(out, prefix)
	}
	return out
}

// url parses an absolute http(s) URL with no user info, query, or fragment.
// httpsOnly rejects plain http; otherwise http is allowed only for loopback
// hosts.
func (r *reader) url(key string, need, httpsOnly bool) *url.URL {
	raw := r.str(key)
	if raw == "" {
		if need {
			r.fail(key, "is required")
		}
		return nil
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Hostname() == "" || u.Opaque != "":
		r.fail(key, "must be an absolute URL")
		return nil
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		r.fail(key, "must not carry credentials, a query, or a fragment")
		return nil
	case u.Scheme == "https":
	case u.Scheme == "http" && !httpsOnly && (isLoopback(u.Hostname()) || (IsDevBuild && isDevMeshIP(u.Hostname()))):
	default:
		r.fail(key, "must use https")
		return nil
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u
}

func normalizedHostPort(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return host + ":" + port
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func isDevMeshIP(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && cgnatPrefix.Contains(addr)
}

func (r *reader) err() error {
	if len(r.problems) == 0 {
		return nil
	}
	return errors.New("config: " + strings.Join(r.problems, "; "))
}
