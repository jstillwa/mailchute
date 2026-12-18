package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const testSecret = "s3cr3t-session-value-0123456789abcdef"

func prodEnv() map[string]string {
	return map[string]string{
		"ENV":                      "production",
		"BASE_URL":                 "https://mailchute.example.com/",
		"HOOKS_BASE_URL":           "https://mailchute-hooks.example.com",
		"DB_PATH":                  "/data/mailsorter.db",
		"SESSION_SECRET":           testSecret,
		"OKTA_ISSUER":              "https://idp.example.com/oauth2/default",
		"OKTA_CLIENT_ID":           "client-id",
		"OKTA_CLIENT_SECRET":       "okta-client-secret-value",
		"OKTA_ADMIN_GROUP":         "Permission - mailsorter - Admin",
		"GRAPH_TENANT_ID":          "tenant",
		"GRAPH_CLIENT_ID":          "graph-client",
		"GRAPH_CERT_PATH":          "/secrets/graph.pem",
		"ENTRA_RBAC_GROUP_ID":      "group",
		"RBAC_CANARY_UPNS":         "mailsorter-canary-1@example.com, mailsorter-canary-2@example.com",
		"DECIDER_PROVIDER":         "typesafe_jev",
		"DECIDER_MODEL":            "jev-1.14.0",
		"TYPESAFE_API_KEY":         "typesafe-api-key-value",
		"BIFROST_BASE_URL":         "https://llm.example.com",
		"BIFROST_API_KEY":          "bifrost-api-key-value",
		"SLACK_WEBHOOK_URL":        "https://hooks.slack.com/services/T/B/slack-token-value",
		"GOOGLE_DECISIONS_API_KEY": "",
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
	if c.GraphCertPath != "/secrets/graph.pem" || c.GraphNextCertPath != "" {
		t.Fatalf("expected startup config valid with only GRAPH_CERT_PATH set, got cur=%q next=%q", c.GraphCertPath, c.GraphNextCertPath)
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
		{"same hooks host", func(e map[string]string) { e["HOOKS_BASE_URL"] = "https://MAILCHUTE.example.com" }, "different host"},
		{"same hooks host explicit 443", func(e map[string]string) { e["HOOKS_BASE_URL"] = "https://MAILCHUTE.example.com:443" }, "different host"},
		{"same hooks host trailing dot", func(e map[string]string) { e["HOOKS_BASE_URL"] = "https://mailchute.example.com.:443" }, "different host"},
		{"short session secret", func(e map[string]string) { e["SESSION_SECRET"] = "short" }, "SESSION_SECRET must be at least 32 bytes"},
		{"missing db path", func(e map[string]string) { delete(e, "DB_PATH") }, "DB_PATH is required"},
		{"one canary", func(e map[string]string) { e["RBAC_CANARY_UPNS"] = "a@x, a@x" }, "RBAC_CANARY_UPNS needs at least 2"},
		{"missing typesafe key", func(e map[string]string) { delete(e, "TYPESAFE_API_KEY") }, "TYPESAFE_API_KEY is required"},
		{"missing google key", func(e map[string]string) { e["DECIDER_PROVIDER"] = "google_decisions" }, "GOOGLE_DECISIONS_API_KEY is required"},
		{"unknown provider", func(e map[string]string) { e["DECIDER_PROVIDER"] = "systemone_compat" }, "DECIDER_PROVIDER must be"},
		{"missing model", func(e map[string]string) { delete(e, "DECIDER_MODEL") }, "DECIDER_MODEL is required"},
		{"http slack", func(e map[string]string) { e["SLACK_WEBHOOK_URL"] = "http://hooks.slack.com/x" }, "SLACK_WEBHOOK_URL must be an https URL"},
		{"missing bifrost", func(e map[string]string) { delete(e, "BIFROST_API_KEY") }, "LLM_API_KEY (or BIFROST_API_KEY) is required"},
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
	env := prodEnv()
	env["SESSION_SECRET"] = "tooshort-but-secret"
	env["SLACK_WEBHOOK_URL"] = "http://hooks.slack.com/services/leaky-token"
	env["BASE_URL"] = "https://user:leaky-password@x.y"
	_, err := load(t, env)
	if err == nil {
		t.Fatal("want error")
	}
	for _, leak := range []string{"tooshort-but-secret", "leaky-token", "leaky-password"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
}

func TestSecretsRedactedEverywhere(t *testing.T) {
	if IsDevBuild {
		t.Skip("uses production config")
	}
	c, err := load(t, prodEnv())
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("config", "cfg", c, "secret", c.OktaClientSecret)
	js, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{
		"%v":   fmt.Sprintf("%v", c),
		"%+v":  fmt.Sprintf("%+v", c),
		"%#v":  fmt.Sprintf("%#v", c.BifrostAPIKey),
		"%s":   fmt.Sprintf("%s", c.TypeSafeAPIKey),
		"json": string(js),
		"slog": logBuf.String(),
	}
	secrets := []string{testSecret, "okta-client-secret-value", "typesafe-api-key-value", "bifrost-api-key-value", "slack-token-value"}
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
