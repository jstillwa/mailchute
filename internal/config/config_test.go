package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

const (
	testSecret     = "s3cr3t-session-value-0123456789abcdef"
	testCSRFSecret = "c5rf-d3d1cat3d-s3cr3t-value-0123456789"
)

var (
	testIntegrationKeyRaw = bytes.Repeat([]byte{0x42}, 32)
	testIntegrationKey    = base64.StdEncoding.EncodeToString(testIntegrationKeyRaw)
)

func prodEnv() map[string]string {
	return map[string]string{
		"ENV":                        "production",
		"BASE_URL":                   "https://mailchute.example.com/",
		"HOOKS_BASE_URL":             "https://mailchute-hooks.example.com",
		"DB_PATH":                    "/data/mailchute.db",
		"SESSION_SECRET":             testSecret,
		"INTEGRATION_ENCRYPTION_KEY": testIntegrationKey,
		"OKTA_ISSUER":                "https://idp.example.com/oauth2/default",
		"OKTA_CLIENT_ID":             "client-id",
		"OKTA_CLIENT_SECRET":         "okta-client-secret-value",
		"OKTA_ADMIN_GROUP":           "Permission - mailchute - Admin",
		"GRAPH_TENANT_ID":            "tenant",
		"GRAPH_CLIENT_ID":            "graph-client",
		"GRAPH_CERT_PATH":            "/secrets/graph.pem",
		"ENTRA_RBAC_GROUP_ID":        "group",
		"RBAC_CANARY_UPNS":           "mailchute-canary-1@example.com, mailchute-canary-2@example.com",
		"DECIDER_PROVIDER":           "typesafe_jev",
		"DECIDER_MODEL":              "jev-1.14.0",
		"TYPESAFE_API_KEY":           "typesafe-api-key-value",
		"BIFROST_BASE_URL":           "https://llm.example.com",
		"BIFROST_API_KEY":            "bifrost-api-key-value",
		"SLACK_WEBHOOK_URL":          "https://hooks.slack.com/services/T/B/slack-token-value",
		"GOOGLE_DECISIONS_API_KEY":   "",
	}
}

func lookupFrom(env map[string]string) LookupFunc {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func load(t *testing.T, env map[string]string) (*Config, error) {
	t.Helper()
	return Load(lookupFrom(env))
}

func TestLoadProduction(t *testing.T) {
	if IsDevBuild {
		t.Skip("production config is refused by devmode builds; see TestDevBuildRefusesProduction")
	}
	c, err := load(t, prodEnv())
	if err != nil {
		t.Fatal(err)
	}
	if c.DevMode || c.Env != EnvProduction {
		t.Fatalf("env=%s dev=%v", c.Env, c.DevMode)
	}
	if c.ListenAddr != ":8080" || c.CoachModel != "anthropic/claude-sonnet-5-5" {
		t.Fatalf("defaults: %q %q", c.ListenAddr, c.CoachModel)
	}
	if c.BaseURL.String() != "https://mailchute.example.com" {
		t.Fatalf("base url = %s", c.BaseURL)
	}
	if len(c.RBACCanaryUPNs) != 2 {
		t.Fatalf("canaries = %v", c.RBACCanaryUPNs)
	}
	if got := c.OktaOrigin(); got != "https://idp.example.com" {
		t.Fatalf("OktaOrigin = %q", got)
	}
	if c.SessionSecret.Reveal() != testSecret {
		t.Fatal("Reveal must return the raw secret")
	}
	if c.CSRFSecret.Reveal() != "" {
		t.Fatalf("unset CSRF_SECRET must remain empty, got %q", c.CSRFSecret.Reveal())
	}
	if c.GraphCertPath != "/secrets/graph.pem" || c.GraphNextCertPath != "" {
		t.Fatalf("expected startup config valid with only GRAPH_CERT_PATH set, got cur=%q next=%q", c.GraphCertPath, c.GraphNextCertPath)
	}
	if c.IntegrationEncryptionKey.Reveal() != testIntegrationKey {
		t.Fatal("IntegrationEncryptionKey.Reveal must return raw configured key")
	}
	keyBytes, err := c.IntegrationEncryptionKeyBytes()
	if err != nil {
		t.Fatalf("IntegrationEncryptionKeyBytes: %v", err)
	}
	if !bytes.Equal(keyBytes, testIntegrationKeyRaw) {
		t.Fatalf("IntegrationEncryptionKeyBytes = %x, want %x", keyBytes, testIntegrationKeyRaw)
	}
	if len(c.IntegrationWebhookAllowedHosts) != 0 {
		t.Fatalf("prod IntegrationWebhookAllowedHosts default = %v, want empty", c.IntegrationWebhookAllowedHosts)
	}
	if len(c.IntegrationBlockedCIDRs) != 0 {
		t.Fatalf("prod IntegrationBlockedCIDRs default = %v, want empty", c.IntegrationBlockedCIDRs)
	}
	if c.IntegrationAllowBody {
		t.Fatal("prod IntegrationAllowBody default must be false")
	}
	if len(c.IntegrationAllowBodyProviders) != 0 {
		t.Fatalf("prod IntegrationAllowBodyProviders default = %v, want empty", c.IntegrationAllowBodyProviders)
	}
	if !c.IntegrationThreadComments {
		t.Fatal("prod IntegrationThreadComments default must be true")
	}
}

func TestRejectsHostlessURLsAcrossAllURLFields(t *testing.T) {
	urlFields := []string{
		"BASE_URL",
		"HOOKS_BASE_URL",
		"OKTA_ISSUER",
		"TYPESAFE_BASE_URL",
		"LLM_BASE_URL",
		"BIFROST_BASE_URL",
		"SLACK_WEBHOOK_URL",
	}
	hostlessURLs := []string{
		"https://:8080",
		"https://:443/path",
		"https://:",
		"http://:8080",
		"https://[]:8080",
	}
	for _, field := range urlFields {
		for _, badURL := range hostlessURLs {
			t.Run(field+"_"+badURL, func(t *testing.T) {
				env := prodEnv()
				if field == "BIFROST_BASE_URL" {
					delete(env, "LLM_BASE_URL")
				}
				env[field] = badURL
				_, err := load(t, env)
				if err == nil || !strings.Contains(err.Error(), field) {
					t.Fatalf("Load(%s=%q) err = %v, want validation error naming %s", field, badURL, err, field)
				}
			})
		}
	}
}

func TestProductionBuildRejectsDevMode(t *testing.T) {
	if IsDevBuild {
		t.Skip("prod-build behavior")
	}
	for _, envName := range []string{"production", "development"} {
		env := prodEnv()
		env["ENV"] = envName
		env["DEV_MODE"] = "1"
		_, err := load(t, env)
		if err == nil || !strings.Contains(err.Error(), "DEV_MODE is not available in this build") {
			t.Fatalf("ENV=%s DEV_MODE=1: err = %v", envName, err)
		}
	}
	env := prodEnv()
	env["DECIDER_PROVIDER"] = "local_dev"
	if _, err := load(t, env); err == nil || !strings.Contains(err.Error(), "local_dev") {
		t.Fatalf("local_dev in prod build: err = %v", err)
	}
	// Without DEV_MODE a prod build in ENV=development still needs every credential.
	_, err := load(t, map[string]string{"ENV": "development", "BASE_URL": "http://localhost:8080", "DB_PATH": "x.db", "SESSION_SECRET": testSecret})
	if err == nil || !strings.Contains(err.Error(), "OKTA_ISSUER is required") {
		t.Fatalf("dev env in prod build: err = %v", err)
	}
}

func TestDevBuildRefusesProduction(t *testing.T) {
	if !IsDevBuild {
		t.Skip("devmode-build behavior; run with -tags devmode")
	}
	_, err := load(t, prodEnv())
	if err == nil || !strings.Contains(err.Error(), "ENV production is refused by a devmode build") {
		t.Fatalf("err = %v", err)
	}
	env := prodEnv()
	env["DEV_MODE"] = "1"
	if _, err := load(t, env); err == nil || !strings.Contains(err.Error(), "DEV_MODE is refused when ENV=production") {
		t.Fatalf("err = %v", err)
	}
}

func TestDevBuildMinimalDevelopment(t *testing.T) {
	if !IsDevBuild {
		t.Skip("devmode-build behavior; run with -tags devmode")
	}
	c, err := load(t, map[string]string{
		"ENV": "development", "DEV_MODE": "1", "BASE_URL": "http://localhost:8080",
		"DB_PATH": "dev.db", "SESSION_SECRET": testSecret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !c.DevMode || c.DeciderProvider != DeciderLocalDev || c.OktaOrigin() != "" {
		t.Fatalf("dev config = %+v", c)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(env map[string]string)
		want   string
	}{
		{"missing env", func(e map[string]string) { delete(e, "ENV") }, "ENV is required"},
		{"bad env", func(e map[string]string) { e["ENV"] = "prod" }, "ENV must be production or development"},
		{"bad dev mode", func(e map[string]string) { e["DEV_MODE"] = "yes" }, "DEV_MODE must be 1 or unset"},
		{"http base url", func(e map[string]string) { e["BASE_URL"] = "http://mailchute.example.com" }, "BASE_URL must use https"},
		{"base url query", func(e map[string]string) { e["BASE_URL"] = "https://x.y/?a=b" }, "BASE_URL must not carry"},
		{"base url creds", func(e map[string]string) { e["BASE_URL"] = "https://u:p@x.y" }, "BASE_URL must not carry"},
		{"relative url", func(e map[string]string) { e["OKTA_ISSUER"] = "/oauth2" }, "OKTA_ISSUER must be an absolute URL"},
		{"base url port without host", func(e map[string]string) { e["BASE_URL"] = "https://:8080" }, "BASE_URL must be an absolute URL"},
		{"base url bare colon", func(e map[string]string) { e["BASE_URL"] = "https://:" }, "BASE_URL must be an absolute URL"},
		{"hooks url port without host", func(e map[string]string) { e["HOOKS_BASE_URL"] = "https://:8443" }, "HOOKS_BASE_URL must be an absolute URL"},
		{"okta issuer port without host", func(e map[string]string) { e["OKTA_ISSUER"] = "https://:443/oauth2/default" }, "OKTA_ISSUER must be an absolute URL"},
		{"slack webhook port without host", func(e map[string]string) { e["SLACK_WEBHOOK_URL"] = "https://:8080/services/T/B/X" }, "SLACK_WEBHOOK_URL must be an https URL"},
		{"same hooks host", func(e map[string]string) { e["HOOKS_BASE_URL"] = "https://MAILCHUTE.example.com" }, "different host"},
		{"same hooks host explicit 443", func(e map[string]string) { e["HOOKS_BASE_URL"] = "https://MAILCHUTE.example.com:443" }, "different host"},
		{"same hooks host trailing dot", func(e map[string]string) { e["HOOKS_BASE_URL"] = "https://mailchute.example.com.:443" }, "different host"},
		{"short session secret", func(e map[string]string) { e["SESSION_SECRET"] = "short" }, "SESSION_SECRET must be at least 32 bytes"},
		{"short csrf secret", func(e map[string]string) { e["CSRF_SECRET"] = "short" }, "CSRF_SECRET must be at least 32 bytes"},
		{"missing db path", func(e map[string]string) { delete(e, "DB_PATH") }, "DB_PATH is required"},
		{"one canary", func(e map[string]string) { e["RBAC_CANARY_UPNS"] = "a@x, a@x" }, "RBAC_CANARY_UPNS needs at least 2"},
		{"missing typesafe key", func(e map[string]string) { delete(e, "TYPESAFE_API_KEY") }, "TYPESAFE_API_KEY is required"},
		{"missing google key", func(e map[string]string) { e["DECIDER_PROVIDER"] = "google_decisions" }, "GOOGLE_DECISIONS_API_KEY is required"},
		{"unknown provider", func(e map[string]string) { e["DECIDER_PROVIDER"] = "systemone_compat" }, "DECIDER_PROVIDER must be"},
		{"missing model", func(e map[string]string) { delete(e, "DECIDER_MODEL") }, "DECIDER_MODEL is required"},
		{"http slack", func(e map[string]string) { e["SLACK_WEBHOOK_URL"] = "http://hooks.slack.com/x" }, "SLACK_WEBHOOK_URL must be an https URL"},
		{"missing bifrost", func(e map[string]string) { delete(e, "BIFROST_API_KEY") }, "LLM_API_KEY (or BIFROST_API_KEY) is required"},
		{"missing integration key", func(e map[string]string) { delete(e, "INTEGRATION_ENCRYPTION_KEY") }, "INTEGRATION_ENCRYPTION_KEY"},
		{"invalid base64 integration key", func(e map[string]string) { e["INTEGRATION_ENCRYPTION_KEY"] = "not!valid!base64!!!" }, "INTEGRATION_ENCRYPTION_KEY"},
		{"16 byte integration key", func(e map[string]string) {
			e["INTEGRATION_ENCRYPTION_KEY"] = base64.StdEncoding.EncodeToString(make([]byte, 16))
		}, "INTEGRATION_ENCRYPTION_KEY"},
		{"31 byte integration key", func(e map[string]string) {
			e["INTEGRATION_ENCRYPTION_KEY"] = base64.StdEncoding.EncodeToString(make([]byte, 31))
		}, "INTEGRATION_ENCRYPTION_KEY"},
		{"33 byte integration key", func(e map[string]string) {
			e["INTEGRATION_ENCRYPTION_KEY"] = base64.StdEncoding.EncodeToString(make([]byte, 33))
		}, "INTEGRATION_ENCRYPTION_KEY"},
		{"unpadded integration key", func(e map[string]string) {
			e["INTEGRATION_ENCRYPTION_KEY"] = base64.RawStdEncoding.EncodeToString(testIntegrationKeyRaw)
		}, "INTEGRATION_ENCRYPTION_KEY"},
		{"invalid blocked cidr", func(e map[string]string) { e["INTEGRATION_BLOCKED_CIDRS"] = "10.0.0.1/33" }, "INTEGRATION_BLOCKED_CIDRS"},
		{"blocked cidr missing mask", func(e map[string]string) { e["INTEGRATION_BLOCKED_CIDRS"] = "65.21.225.205" }, "INTEGRATION_BLOCKED_CIDRS"},
		{"invalid allow body", func(e map[string]string) { e["INTEGRATION_ALLOW_BODY"] = "yes" }, "INTEGRATION_ALLOW_BODY"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := prodEnv()
			c.mutate(env)
			_, err := load(t, env)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestErrorsNeverEchoSecrets(t *testing.T) {
	badShortKey := base64.StdEncoding.EncodeToString([]byte("leaky-16b-key!!!"))
	env := prodEnv()
	env["SESSION_SECRET"] = "tooshort-but-secret"
	env["CSRF_SECRET"] = "short-leaky-csrf-secret"
	env["SLACK_WEBHOOK_URL"] = "http://hooks.slack.com/services/leaky-token"
	env["BASE_URL"] = "https://user:leaky-password@x.y"
	env["INTEGRATION_ENCRYPTION_KEY"] = badShortKey
	_, err := load(t, env)
	if err == nil {
		t.Fatal("want error")
	}
	for _, leak := range []string{"tooshort-but-secret", "short-leaky-csrf-secret", "leaky-token", "leaky-password", badShortKey, "leaky-16b-key!!!"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}

	envBadB64 := prodEnv()
	envBadB64["INTEGRATION_ENCRYPTION_KEY"] = "leaky-invalid-b64-value!!!"
	_, err2 := load(t, envBadB64)
	if err2 == nil {
		t.Fatal("want error for invalid base64 integration key")
	}
	if strings.Contains(err2.Error(), "leaky-invalid-b64-value") {
		t.Fatalf("error leaks invalid base64 key: %v", err2)
	}
}

func TestSecretsRedactedEverywhere(t *testing.T) {
	if IsDevBuild {
		t.Skip("uses production config")
	}
	env := prodEnv()
	env["CSRF_SECRET"] = testCSRFSecret
	c, err := load(t, env)
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("config", "cfg", c, "secret", c.OktaClientSecret, "csrf", c.CSRFSecret, "int_key", c.IntegrationEncryptionKey)
	js, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	textKey, err := c.IntegrationEncryptionKey.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{
		"%v":             fmt.Sprintf("%v", c),
		"%+v":            fmt.Sprintf("%+v", c),
		"%#v":            fmt.Sprintf("%#v", c.BifrostAPIKey),
		"%#v_csrf":       fmt.Sprintf("%#v", c.CSRFSecret),
		"%#v_int_key":    fmt.Sprintf("%#v", c.IntegrationEncryptionKey),
		"%s":             fmt.Sprintf("%s", c.TypeSafeAPIKey),
		"%s_csrf":        fmt.Sprintf("%s", c.CSRFSecret),
		"%s_int_key":     fmt.Sprintf("%s", c.IntegrationEncryptionKey),
		"marshal_intkey": string(textKey),
		"json":           string(js),
		"slog":           logBuf.String(),
	}
	secrets := []string{testSecret, testCSRFSecret, testIntegrationKey, "okta-client-secret-value", "typesafe-api-key-value", "bifrost-api-key-value", "slack-token-value"}
	for name, out := range outputs {
		for _, s := range secrets {
			if strings.Contains(out, s) {
				t.Errorf("%s output leaks %q", name, s)
			}
		}
	}
	if !strings.Contains(outputs["json"], redacted) {
		t.Fatalf("json should show %s: %s", redacted, outputs["json"])
	}
	if Secret("").String() != "" {
		t.Fatal("empty secret should render empty")
	}
}

func TestLLMAliasAndOrgName(t *testing.T) {
	if IsDevBuild {
		t.Skip("uses production config")
	}
	// 1. Generic LLM_BASE_URL + LLM_API_KEY + ORG_NAME work without BIFROST_* vars.
	env := prodEnv()
	delete(env, "BIFROST_BASE_URL")
	delete(env, "BIFROST_API_KEY")
	env["LLM_BASE_URL"] = "https://llm.example.com/v1"
	env["LLM_API_KEY"] = "generic-llm-key"
	env["ORG_NAME"] = "Acme Corp"

	c, err := load(t, env)
	if err != nil {
		t.Fatalf("expected LLM_* alias config to load, got %v", err)
	}
	if c.BifrostBaseURL.String() != "https://llm.example.com/v1" || c.BifrostAPIKey.Reveal() != "generic-llm-key" {
		t.Fatalf("LLM_* aliases not loaded: url=%v", c.BifrostBaseURL)
	}
	if c.OrgName != "Acme Corp" {
		t.Fatalf("OrgName = %q, want Acme Corp", c.OrgName)
	}

	// 2. LLM_* takes precedence over BIFROST_* when both are set.
	env["BIFROST_BASE_URL"] = "https://legacy.example.com"
	env["BIFROST_API_KEY"] = "legacy-key"
	c2, err := load(t, env)
	if err != nil {
		t.Fatal(err)
	}
	if c2.BifrostBaseURL.String() != "https://llm.example.com/v1" || c2.BifrostAPIKey.Reveal() != "generic-llm-key" {
		t.Fatalf("expected LLM_* precedence over BIFROST_*, got %v", c2.BifrostBaseURL)
	}
}

func TestIntegrationConfigParsingProduction(t *testing.T) {
	if IsDevBuild {
		t.Skip("uses production config")
	}
	env := prodEnv()
	env["INTEGRATION_WEBHOOK_ALLOWED_HOSTS"] = "  Hooks.Example.COM , *.Internal.Example.org, hooks.example.com , ,  API.TEST  "
	env["INTEGRATION_BLOCKED_CIDRS"] = " 65.21.225.205/32 , 198.51.100.0/24 , 2001:db8:1::/48 "
	env["INTEGRATION_ALLOW_BODY"] = "true"

	c, err := load(t, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	wantHosts := []string{"hooks.example.com", "*.internal.example.org", "api.test"}
	if !slices.Equal(c.IntegrationWebhookAllowedHosts, wantHosts) {
		t.Fatalf("IntegrationWebhookAllowedHosts = %v, want %v", c.IntegrationWebhookAllowedHosts, wantHosts)
	}

	wantCIDRs := []netip.Prefix{
		netip.MustParsePrefix("65.21.225.205/32"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("2001:db8:1::/48"),
	}
	if !slices.Equal(c.IntegrationBlockedCIDRs, wantCIDRs) {
		t.Fatalf("IntegrationBlockedCIDRs = %v, want %v", c.IntegrationBlockedCIDRs, wantCIDRs)
	}

	if !c.IntegrationAllowBody {
		t.Fatal("IntegrationAllowBody = false, want true")
	}

	// Verify explicit boolean forms: "1" -> true, "0"/"false"/"" -> false.
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"1", true},
		{"true", true},
	} {
		t.Run("allow_body_"+tc.raw, func(t *testing.T) {
			e := prodEnv()
			e["INTEGRATION_ALLOW_BODY"] = tc.raw
			got, err := load(t, e)
			if err != nil {
				t.Fatalf("Load(%q): %v", tc.raw, err)
			}
			if got.IntegrationAllowBody != tc.want {
				t.Fatalf("IntegrationAllowBody(%q) = %v, want %v", tc.raw, got.IntegrationAllowBody, tc.want)
			}
		})
	}
}

func TestIntegrationEncryptionKeyBytesErrors(t *testing.T) {
	// URL-safe base64 (uses - / _ instead of + / /) must be rejected by StdEncoding.
	urlSafeBytes := bytes.Repeat([]byte{0xfb, 0xff}, 16)
	urlSafeOnly := base64.URLEncoding.EncodeToString(urlSafeBytes)
	if !strings.ContainsAny(urlSafeOnly, "-_") {
		t.Fatal("test fixture must contain URL-safe base64 characters")
	}

	cases := []struct {
		name string
		key  Secret
	}{
		{"empty", Secret("")},
		{"invalid_base64", Secret("not-valid-base64!!!")},
		{"url_safe_base64", Secret(urlSafeOnly)},
		{"too_short_16", Secret(base64.StdEncoding.EncodeToString(make([]byte, 16)))},
		{"too_long_33", Secret(base64.StdEncoding.EncodeToString(make([]byte, 33)))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{IntegrationEncryptionKey: tc.key}
			if _, err := cfg.IntegrationEncryptionKeyBytes(); err == nil {
				t.Fatalf("IntegrationEncryptionKeyBytes(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestIntegrationConfigDevModeDefaultsAndOverrides(t *testing.T) {
	if !IsDevBuild {
		t.Skip("devmode-build behavior; run with -tags devmode")
	}
	minimal := func() map[string]string {
		return map[string]string{
			"ENV":            "development",
			"DEV_MODE":       "1",
			"BASE_URL":       "http://localhost:8080",
			"DB_PATH":        "dev.db",
			"SESSION_SECRET": testSecret,
		}
	}

	// Unset in DevMode: ephemeral random 32-byte key, webhook allowed hosts ["*"], allow body true.
	c1, err := load(t, minimal())
	if err != nil {
		t.Fatalf("minimal DevMode Load: %v", err)
	}
	k1, err := c1.IntegrationEncryptionKeyBytes()
	if err != nil {
		t.Fatalf("c1.IntegrationEncryptionKeyBytes: %v", err)
	}
	if len(k1) != 32 {
		t.Fatalf("ephemeral key len = %d, want 32", len(k1))
	}
	if bytes.Equal(k1, make([]byte, 32)) {
		t.Fatal("ephemeral key must not be all zeros")
	}
	if !slices.Equal(c1.IntegrationWebhookAllowedHosts, []string{"*"}) {
		t.Fatalf("DevMode IntegrationWebhookAllowedHosts = %v, want [*]", c1.IntegrationWebhookAllowedHosts)
	}
	if !c1.IntegrationAllowBody {
		t.Fatal("DevMode IntegrationAllowBody default must be true")
	}
	if len(c1.IntegrationAllowBodyProviders) != 0 {
		t.Fatalf("DevMode IntegrationAllowBodyProviders default = %v, want empty", c1.IntegrationAllowBodyProviders)
	}
	if !c1.IntegrationThreadComments {
		t.Fatal("DevMode IntegrationThreadComments default must be true")
	}

	// Two DevMode loads without an explicit key generate distinct ephemeral keys.
	c2, err := load(t, minimal())
	if err != nil {
		t.Fatalf("second DevMode Load: %v", err)
	}
	k2, err := c2.IntegrationEncryptionKeyBytes()
	if err != nil {
		t.Fatalf("c2.IntegrationEncryptionKeyBytes: %v", err)
	}
	if bytes.Equal(k1, k2) {
		t.Fatal("ephemeral DevMode integration keys must be random per load")
	}

	// Explicit valid key and overrides in DevMode are respected.
	envOverride := minimal()
	envOverride["INTEGRATION_ENCRYPTION_KEY"] = testIntegrationKey
	envOverride["INTEGRATION_WEBHOOK_ALLOWED_HOSTS"] = "hooks.dev.local"
	envOverride["INTEGRATION_ALLOW_BODY"] = "0"
	envOverride["INTEGRATION_ALLOW_BODY_PROVIDERS"] = "jira"
	envOverride["INTEGRATION_THREAD_COMMENTS"] = "false"
	c3, err := load(t, envOverride)
	if err != nil {
		t.Fatalf("DevMode explicit override Load: %v", err)
	}
	k3, err := c3.IntegrationEncryptionKeyBytes()
	if err != nil || !bytes.Equal(k3, testIntegrationKeyRaw) {
		t.Fatalf("explicit DevMode key = %x err=%v, want %x", k3, err, testIntegrationKeyRaw)
	}
	if !slices.Equal(c3.IntegrationWebhookAllowedHosts, []string{"hooks.dev.local"}) {
		t.Fatalf("explicit DevMode hosts = %v, want [hooks.dev.local]", c3.IntegrationWebhookAllowedHosts)
	}
	if c3.IntegrationAllowBody {
		t.Fatal("explicit INTEGRATION_ALLOW_BODY=0 in DevMode must be false")
	}
	if !slices.Equal(c3.IntegrationAllowBodyProviders, []string{"jira"}) {
		t.Fatalf("explicit DevMode IntegrationAllowBodyProviders = %v, want [jira]", c3.IntegrationAllowBodyProviders)
	}
	if c3.IntegrationThreadComments {
		t.Fatal("explicit INTEGRATION_THREAD_COMMENTS=false in DevMode must be false")
	}

	// Explicit invalid key in DevMode must still fail Load without echoing key.
	envBad := minimal()
	badSecret := base64.StdEncoding.EncodeToString([]byte("dev-bad-16-bytes"))
	envBad["INTEGRATION_ENCRYPTION_KEY"] = badSecret
	if _, err := load(t, envBad); err == nil {
		t.Fatal("invalid explicit INTEGRATION_ENCRYPTION_KEY in DevMode must fail")
	} else if strings.Contains(err.Error(), badSecret) {
		t.Fatalf("error echoed key: %v", err)
	}
}

func TestCSRFSecret(t *testing.T) {
	baseEnv := func() map[string]string {
		if IsDevBuild {
			return map[string]string{
				"ENV":            "development",
				"DEV_MODE":       "1",
				"BASE_URL":       "http://localhost:8080",
				"DB_PATH":        "dev.db",
				"SESSION_SECRET": testSecret,
			}
		}
		return prodEnv()
	}

	t.Run("unset leaves CSRFSecret empty", func(t *testing.T) {
		c, err := load(t, baseEnv())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if c.CSRFSecret.Reveal() != "" {
			t.Fatalf("CSRFSecret = %q, want empty", c.CSRFSecret.Reveal())
		}
	})

	t.Run("whitespace-only leaves CSRFSecret empty", func(t *testing.T) {
		env := baseEnv()
		env["CSRF_SECRET"] = "   \t  "
		c, err := load(t, env)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if c.CSRFSecret.Reveal() != "" {
			t.Fatalf("CSRFSecret = %q, want empty", c.CSRFSecret.Reveal())
		}
	})

	t.Run("31 bytes rejected without echoing secret", func(t *testing.T) {
		env := baseEnv()
		short31 := strings.Repeat("c", 31)
		env["CSRF_SECRET"] = short31
		_, err := load(t, env)
		if err == nil || !strings.Contains(err.Error(), "CSRF_SECRET must be at least 32 bytes") {
			t.Fatalf("err = %v, want CSRF_SECRET length error", err)
		}
		if strings.Contains(err.Error(), short31) {
			t.Fatalf("error echoed CSRF_SECRET: %v", err)
		}
	})

	t.Run("32 bytes accepted", func(t *testing.T) {
		env := baseEnv()
		exact32 := strings.Repeat("k", 32)
		env["CSRF_SECRET"] = "  " + exact32 + "  "
		c, err := load(t, env)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if c.CSRFSecret.Reveal() != exact32 {
			t.Fatalf("CSRFSecret.Reveal() = %q, want %q", c.CSRFSecret.Reveal(), exact32)
		}
		if c.CSRFSecret.String() != redacted {
			t.Fatalf("CSRFSecret.String() = %q, want %q", c.CSRFSecret.String(), redacted)
		}
	})
}

func configBaseEnv() map[string]string {
	if IsDevBuild {
		return map[string]string{
			"ENV":            "development",
			"DEV_MODE":       "1",
			"BASE_URL":       "http://localhost:8080",
			"DB_PATH":        "dev.db",
			"SESSION_SECRET": testSecret,
		}
	}
	return prodEnv()
}

func TestIntegrationAllowBodyProvidersParsingAndNormalization(t *testing.T) {
	t.Run("unset_defaults_to_empty", func(t *testing.T) {
		env := configBaseEnv()
		delete(env, "INTEGRATION_ALLOW_BODY_PROVIDERS")
		c, err := load(t, env)
		if err != nil {
			t.Fatalf("Load(unset INTEGRATION_ALLOW_BODY_PROVIDERS): %v", err)
		}
		if len(c.IntegrationAllowBodyProviders) != 0 {
			t.Fatalf("unset IntegrationAllowBodyProviders = %v, want empty", c.IntegrationAllowBodyProviders)
		}
	})

	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"single_jira", "jira", []string{"jira"}},
		{"mixed_case_spaces_and_dupes", "JIRA, slack, jira", []string{"jira", "slack"}},
		{"all_valid_providers_normalized", "  Webhook , SLACK , Teams , JIRA , slack , , ", []string{"webhook", "slack", "teams", "jira"}},
		{"empty_string", "", nil},
		{"whitespace_and_commas_only", " ,  , ", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := configBaseEnv()
			env["INTEGRATION_ALLOW_BODY_PROVIDERS"] = tc.raw
			c, err := load(t, env)
			if err != nil {
				t.Fatalf("Load(INTEGRATION_ALLOW_BODY_PROVIDERS=%q): %v", tc.raw, err)
			}
			if !slices.Equal(c.IntegrationAllowBodyProviders, tc.want) {
				t.Fatalf("IntegrationAllowBodyProviders = %v, want %v", c.IntegrationAllowBodyProviders, tc.want)
			}
		})
	}
}

func TestIntegrationAllowBodyProvidersRejectsUnknownWithoutSecretEcho(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		leak string
	}{
		{"unknown_single", "pagerduty-secret-token-99", "pagerduty-secret-token-99"},
		{"valid_and_unknown", "jira, linear-secret-987", "linear-secret-987"},
		{"wildcard_rejected", "*", "*"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := configBaseEnv()
			env["INTEGRATION_ALLOW_BODY_PROVIDERS"] = tc.raw
			_, err := load(t, env)
			if err == nil {
				t.Fatalf("Load(INTEGRATION_ALLOW_BODY_PROVIDERS=%q) succeeded, want error", tc.raw)
			}
			if !strings.Contains(err.Error(), "INTEGRATION_ALLOW_BODY_PROVIDERS") {
				t.Fatalf("error = %v, want message naming INTEGRATION_ALLOW_BODY_PROVIDERS", err)
			}
			for _, secret := range []string{tc.leak, testSecret, testIntegrationKey} {
				if secret != "*" && strings.Contains(err.Error(), secret) {
					t.Fatalf("error echoed secret/raw value %q: %v", secret, err)
				}
			}
		})
	}
}

func TestConfigAllowsBodyForProvider(t *testing.T) {
	t.Run("nil_config_returns_false", func(t *testing.T) {
		var nilCfg *Config
		if nilCfg.AllowsBodyForProvider("jira") {
			t.Fatal("nil *Config must return false")
		}
	})

	t.Run("global_allow_body_allows_all_providers", func(t *testing.T) {
		cfg := &Config{IntegrationAllowBody: true}
		for _, p := range []string{"jira", "slack", "teams", "webhook", "JIRA"} {
			if !cfg.AllowsBodyForProvider(p) {
				t.Errorf("AllowsBodyForProvider(%q) = false, want true when IntegrationAllowBody=true", p)
			}
		}
	})

	t.Run("scoped_provider_list_allows_only_configured_provider_case_insensitively", func(t *testing.T) {
		cfg := &Config{
			IntegrationAllowBody:          false,
			IntegrationAllowBodyProviders: []string{"jira"},
		}
		for _, allowed := range []string{"jira", "JIRA", "  Jira  "} {
			if !cfg.AllowsBodyForProvider(allowed) {
				t.Errorf("AllowsBodyForProvider(%q) = false, want true", allowed)
			}
		}
		for _, denied := range []string{"slack", "teams", "webhook", ""} {
			if cfg.AllowsBodyForProvider(denied) {
				t.Errorf("AllowsBodyForProvider(%q) = true, want false", denied)
			}
		}
	})

	t.Run("empty_config_denies_all_providers", func(t *testing.T) {
		cfg := &Config{}
		for _, p := range []string{"jira", "slack", "teams", "webhook"} {
			if cfg.AllowsBodyForProvider(p) {
				t.Errorf("AllowsBodyForProvider(%q) = true, want false", p)
			}
		}
	})
}

func TestIntegrationThreadCommentsParsing(t *testing.T) {
	t.Run("unset_defaults_to_true", func(t *testing.T) {
		env := configBaseEnv()
		delete(env, "INTEGRATION_THREAD_COMMENTS")
		c, err := load(t, env)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !c.IntegrationThreadComments {
			t.Fatal("unset INTEGRATION_THREAD_COMMENTS must default to true")
		}
	})

	validCases := []struct {
		name string
		raw  string
		want bool
	}{
		{"empty", "", true},
		{"whitespace", "   ", true},
		{"true", "true", true},
		{"TRUE", "TRUE", true},
		{"one", "1", true},
		{"false", "false", false},
		{"FALSE", "FALSE", false},
		{"zero", "0", false},
	}
	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			env := configBaseEnv()
			env["INTEGRATION_THREAD_COMMENTS"] = tc.raw
			c, err := load(t, env)
			if err != nil {
				t.Fatalf("Load(INTEGRATION_THREAD_COMMENTS=%q): %v", tc.raw, err)
			}
			if c.IntegrationThreadComments != tc.want {
				t.Fatalf("IntegrationThreadComments(%q) = %v, want %v", tc.raw, c.IntegrationThreadComments, tc.want)
			}
		})
	}

	for _, bad := range []string{"maybe", "yes", "2", "secret-bad-bool"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			env := configBaseEnv()
			env["INTEGRATION_THREAD_COMMENTS"] = bad
			_, err := load(t, env)
			if err == nil || !strings.Contains(err.Error(), "INTEGRATION_THREAD_COMMENTS") {
				t.Fatalf("Load(INTEGRATION_THREAD_COMMENTS=%q) err = %v, want error naming INTEGRATION_THREAD_COMMENTS", bad, err)
			}
			if strings.Contains(err.Error(), bad) {
				t.Fatalf("error echoed raw value %q: %v", bad, err)
			}
		})
	}
}
