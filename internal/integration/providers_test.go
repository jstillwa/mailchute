package integration

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/config"
)

func sampleEmailContext() EmailContext {
	return EmailContext{
		From:           "alice@example.com",
		FromName:       "Alice Sender",
		Subject:        "Urgent Invoice #42",
		BodyPreview:    "Please review the attached invoice.",
		Body:           "Full sensitive body text for invoice #42.",
		Folder:         "Finance/Invoices",
		MatchedPath:    "Root > Finance > Invoices",
		WebLink:        "https://outlook.office.com/mail/id/AAQk123?exvsurl=1&view=detail",
		ReceivedAt:     time.Date(2026, 5, 1, 14, 30, 0, 0, time.UTC),
		WorkflowName:   "Inbox Triage",
		NodeTitle:      "Notify Ops",
		DeliveryID:     "del_0123456789abcdef",
		ImmutableMsgID: "msg_immutable_001",
		IncludeBody:    false,
	}
}

func assertNoCanary(t *testing.T, label string, text string, canaries ...string) {
	t.Helper()
	for _, c := range canaries {
		if c != "" && strings.Contains(text, c) {
			t.Fatalf("%s leaked canary %q in %q", label, c, text)
		}
	}
}

// ---------------------------------------------------------------------------
// Registry, ExpandTemplate, IsAllowedOWALink
// ---------------------------------------------------------------------------

func TestRegistryAndDefaultRegistry(t *testing.T) {
	reg := NewDefaultRegistry(DefaultRegistryConfig{
		WebhookAllowedHosts: []string{"hooks.example.com"},
	})
	wantIDs := []string{"webhook", "slack", "teams", "jira"}
	for _, id := range wantIDs {
		p, ok := reg.Get(id)
		if !ok || p == nil {
			t.Fatalf("DefaultRegistry missing provider %q", id)
		}
		if p.ID() != id {
			t.Fatalf("provider.ID() = %q, want %q", p.ID(), id)
		}
		if strings.TrimSpace(p.DisplayName()) == "" {
			t.Fatalf("provider %q has empty DisplayName", id)
		}
	}
	if p, ok := reg.Get("nonexistent"); ok || p != nil {
		t.Fatalf("Get(nonexistent) = (%v, %v), want (nil, false)", p, ok)
	}
	list := reg.List()
	if len(list) != len(wantIDs) {
		t.Fatalf("List() len = %d, want %d", len(list), len(wantIDs))
	}
	// Mutating returned slice must not affect registry internals.
	list[0] = nil
	if again := reg.List(); again[0] == nil {
		t.Fatal("Registry.List must return a defensive copy")
	}

	custom := NewRegistry(NewSlackProvider(), NewTeamsProvider())
	if _, ok := custom.Get("slack"); !ok {
		t.Fatal("custom registry missing slack")
	}
	if _, ok := custom.Get("jira"); ok {
		t.Fatal("custom registry should not contain unregistered jira")
	}
}

func TestExpandTemplateSinglePassBodyGateAndSanitization(t *testing.T) {
	t.Run("single_pass_prevents_template_injection", func(t *testing.T) {
		em := sampleEmailContext()
		em.Subject = "Try expanding {{body}} and {{from}}!"
		em.Body = "SECRET_BODY_MUST_NOT_EXPAND"
		em.IncludeBody = true

		got := ExpandTemplate("Subject={{subject}}", em)
		want := "Subject=Try expanding {{body}} and {{from}}!"
		if got != want {
			t.Fatalf("ExpandTemplate = %q, want %q (must be single-pass)", got, want)
		}
	})

	t.Run("body_forced_empty_when_IncludeBody_false", func(t *testing.T) {
		em := sampleEmailContext()
		em.Body = "TOP_SECRET_BODY"
		em.IncludeBody = false

		got := ExpandTemplate("From={{from}} Body=[{{body}}]", em)
		if strings.Contains(got, "TOP_SECRET_BODY") {
			t.Fatalf("ExpandTemplate leaked body when IncludeBody=false: %q", got)
		}
		if got != "From=alice@example.com Body=[]" {
			t.Fatalf("ExpandTemplate = %q, want %q", got, "From=alice@example.com Body=[]")
		}

		em.IncludeBody = true
		gotWithBody := ExpandTemplate("Body=[{{body}}]", em)
		if gotWithBody != "Body=[TOP_SECRET_BODY]" {
			t.Fatalf("ExpandTemplate(IncludeBody=true) = %q, want %q", gotWithBody, "Body=[TOP_SECRET_BODY]")
		}
	})

	t.Run("strips_control_and_unicode_bidi_characters", func(t *testing.T) {
		em := sampleEmailContext()
		em.Subject = "Hi\x00\x07\x08\x1b\x7f\u202eEVIL\u202c\u2066ISO\u2069\u202aLTR\u200fRTL"
		got := ExpandTemplate("{{subject}}", em)
		for _, forbidden := range []string{"\x00", "\x07", "\x08", "\x1b", "\x7f", "\u202e", "\u202c", "\u2066", "\u2069", "\u202a", "\u200f"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("ExpandTemplate retained forbidden char %U in %q", []rune(forbidden)[0], got)
			}
		}
		if !strings.Contains(got, "Hi") || !strings.Contains(got, "EVIL") {
			t.Fatalf("ExpandTemplate corrupted printable text: %q", got)
		}
	})
}

func TestIsAllowedOWALink(t *testing.T) {
	allowed := []string{
		"https://outlook.office.com/mail/id/AAQk123",
		"https://outlook.office.com:443/mail/id/AAQk123?a=1&b=2",
		"https://OUTLOOK.OFFICE365.COM/mail/deeplink/read/123",
		"https://outlook.cloud.microsoft/mail/id/abc",
		"https://outlook.live.com/mail/0/inbox/id/xyz",
		"https://outlook.office365.us/mail/id/gov",
		"https://partner.outlook.cn/mail/id/cn",
	}
	for _, raw := range allowed {
		if !IsAllowedOWALink(raw) {
			t.Errorf("IsAllowedOWALink(%q) = false, want true", raw)
		}
	}

	rejected := []string{
		"",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"http://outlook.office.com/mail/id/1",
		"https://outlook.office.com:8443/mail/id/1",
		"https://evil.example.com/mail/id/1",
		"https://outlook.office.com.evil.com/mail/id/1",
		"https://notoutlook.office.com/mail/id/1",
		"https://user:pass@outlook.office.com/mail/id/1",
	}
	for _, raw := range rejected {
		if IsAllowedOWALink(raw) {
			t.Errorf("IsAllowedOWALink(%q) = true, want false", raw)
		}
	}
}

// ---------------------------------------------------------------------------
// Provider 1: Webhook
// ---------------------------------------------------------------------------

func TestWebhookValidateConnectionAllowlistAndAuthLifecycle(t *testing.T) {
	t.Run("disabled_when_allowlist_empty", func(t *testing.T) {
		p := NewWebhookProvider(nil)
		_, err := p.ValidateConnection(ConnectionInput{
			Name: "Ops Hook",
			URL:  config.Secret("https://hooks.example.com/ingest"),
		})
		if !errors.Is(err, ErrProviderDisabled) {
			t.Fatalf("err = %v, want ErrProviderDisabled", err)
		}
	})

	t.Run("host_allowlist_exact_wildcard_and_star", func(t *testing.T) {
		p := NewWebhookProvider([]string{"exact.example.com", "*.hooks.example.org"})

		if _, err := p.ValidateConnection(ConnectionInput{
			Name: "Exact",
			URL:  config.Secret("https://exact.example.com/v1/events"),
		}); err != nil {
			t.Fatalf("exact host rejected: %v", err)
		}
		if _, err := p.ValidateConnection(ConnectionInput{
			Name: "Wildcard",
			URL:  config.Secret("https://team1.hooks.example.org/events"),
		}); err != nil {
			t.Fatalf("wildcard host rejected: %v", err)
		}

		rejectedURLs := []string{
			"https://sub.exact.example.com/events",
			"https://hooks.example.org/events",
			"https://evilhooks.example.org/events",
			"https://other.example.net/events",
			"http://exact.example.com/events",
			"https://exact.example.com:8443/events",
			"https://93.184.216.34/events",
			"https://[::1]/events",
			"https://u:p@exact.example.com/events",
		}
		for _, bad := range rejectedURLs {
			if _, err := p.ValidateConnection(ConnectionInput{Name: "Bad", URL: config.Secret(bad)}); err == nil {
				t.Errorf("ValidateConnection(%q) succeeded, want error", bad)
			}
		}

		pStar := NewWebhookProvider([]string{"*"})
		if _, err := pStar.ValidateConnection(ConnectionInput{
			Name: "Any",
			URL:  config.Secret("https://anywhere.example.io/hook"),
		}); err != nil {
			t.Fatalf("star allowlist rejected valid https host: %v", err)
		}
		if _, err := pStar.ValidateConnection(ConnectionInput{
			Name: "IPStillRejected",
			URL:  config.Secret("https://93.184.216.34/hook"),
		}); err == nil {
			t.Fatal("star allowlist must still reject raw IP literals")
		}
	})

	t.Run("hmac_create_rename_rotate_and_INV6_origin_change", func(t *testing.T) {
		p := NewWebhookProvider([]string{"*.example.com"})

		created, err := p.ValidateConnection(ConnectionInput{
			Name:     "Alerts",
			URL:      config.Secret("https://a.example.com/hook?secret=CANARY_WH_QUERY"),
			AuthMode: "hmac",
		})
		if err != nil {
			t.Fatalf("create hmac: %v", err)
		}
		if !strings.HasPrefix(created.OneTimeSecret, "whsec_") {
			t.Fatalf("OneTimeSecret = %q, want whsec_ prefix", created.OneTimeSecret)
		}
		rawKey, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(created.OneTimeSecret, "whsec_"))
		if err != nil || len(rawKey) != 32 {
			t.Fatalf("OneTimeSecret decoded len=%d err=%v, want 32 bytes", len(rawKey), err)
		}
		assertNoCanary(t, "webhook ConfigJSON", string(created.ConfigJSON), created.OneTimeSecret, "CANARY_WH_QUERY")

		// Rename-only update preserves HMAC secret and emits no new OneTimeSecret.
		renamed, err := p.ValidateConnection(ConnectionInput{
			Name:                "Alerts Renamed",
			URL:                 config.Secret("https://a.example.com/hook?secret=CANARY_WH_QUERY"),
			AuthMode:            "hmac",
			ExistingConfigJSON:  created.ConfigJSON,
			ExistingSecretsJSON: created.SecretsJSON,
		})
		if err != nil {
			t.Fatalf("rename hmac: %v", err)
		}
		if renamed.OneTimeSecret != "" {
			t.Fatalf("rename should not mint a new OneTimeSecret, got %q", renamed.OneTimeSecret)
		}

		// Explicit rotation mints a distinct whsec_ key.
		rotated, err := p.ValidateConnection(ConnectionInput{
			Name:                "Alerts Renamed",
			URL:                 config.Secret("https://a.example.com/hook?secret=CANARY_WH_QUERY"),
			AuthMode:            "hmac",
			RotateSecret:        true,
			ExistingConfigJSON:  renamed.ConfigJSON,
			ExistingSecretsJSON: renamed.SecretsJSON,
		})
		if err != nil {
			t.Fatalf("rotate hmac: %v", err)
		}
		if !strings.HasPrefix(rotated.OneTimeSecret, "whsec_") || rotated.OneTimeSecret == created.OneTimeSecret {
			t.Fatalf("rotated OneTimeSecret = %q, want fresh whsec_ distinct from original", rotated.OneTimeSecret)
		}

		// INV-6: Changing destination origin without RotateSecret must fail with ErrFreshCredentialRequired.
		_, err = p.ValidateConnection(ConnectionInput{
			Name:                "Moved Host",
			URL:                 config.Secret("https://b.example.com/hook"),
			AuthMode:            "hmac",
			ExistingConfigJSON:  rotated.ConfigJSON,
			ExistingSecretsJSON: rotated.SecretsJSON,
		})
		if !errors.Is(err, ErrFreshCredentialRequired) {
			t.Fatalf("origin change without rotate err = %v, want ErrFreshCredentialRequired", err)
		}

		// Changing destination origin WITH RotateSecret succeeds and mints a fresh key.
		moved, err := p.ValidateConnection(ConnectionInput{
			Name:                "Moved Host",
			URL:                 config.Secret("https://b.example.com/hook"),
			AuthMode:            "hmac",
			RotateSecret:        true,
			ExistingConfigJSON:  rotated.ConfigJSON,
			ExistingSecretsJSON: rotated.SecretsJSON,
		})
		if err != nil {
			t.Fatalf("origin change with rotate: %v", err)
		}
		if !strings.HasPrefix(moved.OneTimeSecret, "whsec_") || moved.OneTimeSecret == rotated.OneTimeSecret {
			t.Fatal("origin change with rotate must mint a fresh whsec_ key")
		}
	})

	t.Run("bearer_create_and_INV6_origin_and_mode_switch", func(t *testing.T) {
		p := NewWebhookProvider([]string{"*.example.com"})

		if _, err := p.ValidateConnection(ConnectionInput{
			Name:     "Bearer Missing Token",
			URL:      config.Secret("https://a.example.com/hook"),
			AuthMode: "bearer",
		}); err == nil {
			t.Fatal("bearer create without BearerToken must fail")
		}

		vc, err := p.ValidateConnection(ConnectionInput{
			Name:        "Bearer Hook",
			URL:         config.Secret("https://a.example.com/hook"),
			AuthMode:    "bearer",
			BearerToken: config.Secret("CANARY_BEARER_1"),
		})
		if err != nil {
			t.Fatalf("create bearer: %v", err)
		}
		assertNoCanary(t, "bearer ConfigJSON", string(vc.ConfigJSON), "CANARY_BEARER_1")

		// Rename-only preserves existing bearer token.
		if _, err := p.ValidateConnection(ConnectionInput{
			Name:                "Bearer Hook v2",
			URL:                 config.Secret("https://a.example.com/hook"),
			AuthMode:            "bearer",
			ExistingConfigJSON:  vc.ConfigJSON,
			ExistingSecretsJSON: vc.SecretsJSON,
		}); err != nil {
			t.Fatalf("bearer rename-only update failed: %v", err)
		}

		// Changing origin without fresh BearerToken fails with ErrFreshCredentialRequired.
		if _, err := p.ValidateConnection(ConnectionInput{
			Name:                "Bearer Moved",
			URL:                 config.Secret("https://b.example.com/hook"),
			AuthMode:            "bearer",
			ExistingConfigJSON:  vc.ConfigJSON,
			ExistingSecretsJSON: vc.SecretsJSON,
		}); !errors.Is(err, ErrFreshCredentialRequired) {
			t.Fatalf("bearer origin change without token err = %v, want ErrFreshCredentialRequired", err)
		}

		// Switching bearer -> hmac without RotateSecret fails with ErrFreshCredentialRequired.
		if _, err := p.ValidateConnection(ConnectionInput{
			Name:                "Switch Mode",
			URL:                 config.Secret("https://a.example.com/hook"),
			AuthMode:            "hmac",
			ExistingConfigJSON:  vc.ConfigJSON,
			ExistingSecretsJSON: vc.SecretsJSON,
		}); !errors.Is(err, ErrFreshCredentialRequired) {
			t.Fatalf("mode switch bearer->hmac without RotateSecret err = %v, want ErrFreshCredentialRequired", err)
		}

		// Switching hmac -> bearer without fresh BearerToken fails with ErrFreshCredentialRequired.
		hmacConn, err := p.ValidateConnection(ConnectionInput{
			Name:     "HMAC Start",
			URL:      config.Secret("https://a.example.com/hook"),
			AuthMode: "hmac",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.ValidateConnection(ConnectionInput{
			Name:                "Switch To Bearer",
			URL:                 config.Secret("https://a.example.com/hook"),
			AuthMode:            "bearer",
			ExistingConfigJSON:  hmacConn.ConfigJSON,
			ExistingSecretsJSON: hmacConn.SecretsJSON,
		}); !errors.Is(err, ErrFreshCredentialRequired) {
			t.Fatalf("mode switch hmac->bearer without BearerToken err = %v, want ErrFreshCredentialRequired", err)
		}
	})
}

func TestWebhookDeliverCanonicalJSONStandardWebhooksHMACAndBodyGate(t *testing.T) {
	p := NewWebhookProvider([]string{"hooks.example.com"})
	vc, err := p.ValidateConnection(ConnectionInput{
		Name:     "Ops",
		URL:      config.Secret("https://hooks.example.com/events"),
		AuthMode: "hmac",
	})
	if err != nil {
		t.Fatal(err)
	}
	hmacKey, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(vc.OneTimeSecret, "whsec_"))
	if err != nil {
		t.Fatal(err)
	}

	var (
		capturedHeaders http.Header
		capturedBody    []byte
	)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedHeaders = r.Header.Clone()
			var rerr error
			capturedBody, rerr = io.ReadAll(r.Body)
			if rerr != nil {
				return nil, rerr
			}
			return makeHTTPResp(http.StatusOK, []byte(`{"received":true}`), nil), nil
		}),
	})

	// 1. Body MUST be omitted when AllowBody=false even if Node.IncludeBody=true.
	payload := DeliveryPayload{
		Email:     sampleEmailContext(),
		Node:      NodeConfig{NodeID: "n1", Title: "Notify", IncludeBody: true},
		AllowBody: false,
	}
	res, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, payload, 0)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if res.ConnErrorClass != ConnErrNone || res.Permanent {
		t.Fatalf("unexpected DeliverResult on 200: %+v", res)
	}

	// Verify Standard Webhooks v1 headers & HMAC-SHA256 signature.
	whID := capturedHeaders.Get("webhook-id")
	whTS := capturedHeaders.Get("webhook-timestamp")
	whSig := capturedHeaders.Get("webhook-signature")
	if whID == "" {
		t.Fatal("missing webhook-id header")
	}
	if _, err := strconv.ParseInt(whTS, 10, 64); err != nil {
		t.Fatalf("webhook-timestamp = %q is not Unix seconds integer: %v", whTS, err)
	}
	if !strings.HasPrefix(whSig, "v1,") {
		t.Fatalf("webhook-signature = %q, want v1,<b64>", whSig)
	}
	mac := hmac.New(sha256.New, hmacKey)
	mac.Write([]byte(whID + "." + whTS + "." + string(capturedBody)))
	wantSig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if whSig != wantSig {
		t.Fatalf("webhook-signature = %q, want %q", whSig, wantSig)
	}

	// Verify canonical JSON shape and omitted email.body.
	var doc map[string]any
	if err := json.Unmarshal(capturedBody, &doc); err != nil {
		t.Fatalf("unmarshal webhook body: %v", err)
	}
	for _, key := range []string{"event", "delivery_id", "occurred_at", "email", "workflow"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("canonical JSON missing top-level key %q: %s", key, capturedBody)
		}
	}
	emailObj, ok := doc["email"].(map[string]any)
	if !ok {
		t.Fatalf("email field is not an object: %T", doc["email"])
	}
	if _, hasBody := emailObj["body"]; hasBody {
		t.Fatalf("email.body must be omitted when AllowBody=false: %s", capturedBody)
	}

	// 2. Body MUST be omitted when Node.IncludeBody=false even if AllowBody=true.
	payload.Node.IncludeBody = false
	payload.AllowBody = true
	if _, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, payload, 0); err != nil {
		t.Fatalf("Deliver(IncludeBody=false): %v", err)
	}
	doc = nil
	if err := json.Unmarshal(capturedBody, &doc); err != nil {
		t.Fatal(err)
	}
	if _, hasBody := doc["email"].(map[string]any)["body"]; hasBody {
		t.Fatalf("email.body must be omitted when Node.IncludeBody=false: %s", capturedBody)
	}

	// 3. Body MUST be present when BOTH Node.IncludeBody=true AND AllowBody=true.
	payload.Node.IncludeBody = true
	payload.AllowBody = true
	if _, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, payload, 0); err != nil {
		t.Fatalf("Deliver(both true): %v", err)
	}
	doc = nil
	if err := json.Unmarshal(capturedBody, &doc); err != nil {
		t.Fatal(err)
	}
	if gotBody, _ := doc["email"].(map[string]any)["body"].(string); gotBody != payload.Email.Body {
		t.Fatalf("email.body = %q, want %q", gotBody, payload.Email.Body)
	}
}

func TestWebhookDeliverStatusClassificationBearerAndCanaryScrubbing(t *testing.T) {
	const (
		canaryBearer = "CANARY_WEBHOOK_BEARER_XYZ"
		canaryQuery  = "CANARY_WEBHOOK_QUERY_XYZ"
	)
	p := NewWebhookProvider([]string{"hooks.example.com"})
	vc, err := p.ValidateConnection(ConnectionInput{
		Name:        "Bearer",
		URL:         config.Secret("https://hooks.example.com/in?token=" + canaryQuery),
		AuthMode:    "bearer",
		BearerToken: config.Secret(canaryBearer),
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		status         int
		retryAfter     string
		wantOK         bool
		wantPermanent  bool
		wantErrClass   ConnErrorClass
		wantRetryAfter time.Duration
	}{
		{"200_ok", 200, "", true, false, ConnErrNone, 0},
		{"202_accepted", 202, "", true, false, ConnErrNone, 0},
		{"204_no_content", 204, "", true, false, ConnErrNone, 0},
		{"400_bad_request", 400, "", false, true, ConnErrNone, 0},
		{"401_unauthorized", 401, "", false, false, ConnErrAuthOrGone, 0},
		{"403_forbidden", 403, "", false, false, ConnErrAuthOrGone, 0},
		{"404_not_found", 404, "", false, false, ConnErrAuthOrGone, 0},
		{"410_gone", 410, "", false, false, ConnErrAuthOrGone, 0},
		{"429_rate_limit", 429, "45", false, false, ConnErrTransient, 45 * time.Second},
		{"500_server_error", 500, "", false, false, ConnErrTransient, 0},
		{"503_unavailable", 503, "30", false, false, ConnErrTransient, 30 * time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth string
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					gotAuth = r.Header.Get("Authorization")
					hdr := make(http.Header)
					if tc.retryAfter != "" {
						hdr.Set("Retry-After", tc.retryAfter)
					}
					// Hostile server echoes secrets back in response body.
					body := []byte("error echoing " + canaryBearer + " and " + canaryQuery)
					return makeHTTPResp(tc.status, body, hdr), nil
				}),
			})

			res, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
				Email: sampleEmailContext(),
				Node:  NodeConfig{NodeID: "n1"},
			}, 0)

			if gotAuth != "Bearer "+canaryBearer {
				t.Fatalf("Authorization = %q, want Bearer %s", gotAuth, canaryBearer)
			}
			if tc.wantOK {
				if err != nil {
					t.Fatalf("Deliver(%d) err = %v, want nil", tc.status, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Deliver(%d) err = nil, want non-nil error", tc.status)
			}
			if res.ConnErrorClass != tc.wantErrClass {
				t.Fatalf("Deliver(%d) ConnErrorClass = %v, want %v", tc.status, res.ConnErrorClass, tc.wantErrClass)
			}
			if tc.status == 400 && !res.Permanent {
				t.Fatalf("Deliver(400) Permanent = false, want true")
			}
			if tc.wantRetryAfter > 0 && res.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("Deliver(%d) RetryAfter = %v, want %v", tc.status, res.RetryAfter, tc.wantRetryAfter)
			}
			assertNoCanary(t, "webhook err", err.Error(), canaryBearer, canaryQuery)
			assertNoCanary(t, "webhook ScrubbedError", res.ScrubbedError, canaryBearer, canaryQuery)
		})
	}
}

// ---------------------------------------------------------------------------
// Provider 2: Slack Workflow Trigger
// ---------------------------------------------------------------------------

func TestSlackValidateConnection(t *testing.T) {
	p := NewSlackProvider()
	const validURL = "https://hooks.slack.com/triggers/T01234567/9876543210/AbCdEf0123456789"

	vc, err := p.ValidateConnection(ConnectionInput{
		Name: "Slack Ops",
		URL:  config.Secret(validURL),
	})
	if err != nil {
		t.Fatalf("ValidateConnection(valid): %v", err)
	}
	assertNoCanary(t, "slack ConfigJSON", string(vc.ConfigJSON), "T01234567", "9876543210", "AbCdEf0123456789")

	// Rename-only update preserves existing trigger URL.
	renamed, err := p.ValidateConnection(ConnectionInput{
		Name:                "Slack Ops Renamed",
		ExistingConfigJSON:  vc.ConfigJSON,
		ExistingSecretsJSON: vc.SecretsJSON,
	})
	if err != nil {
		t.Fatalf("rename-only update failed: %v", err)
	}
	if len(renamed.SecretsJSON) == 0 {
		t.Fatal("rename-only update lost SecretsJSON")
	}

	rejected := []struct {
		name string
		url  string
	}{
		{"empty_on_create", ""},
		{"legacy_services_webhook", "https://hooks.slack.com/services/T01234567/B01234567/AbCdEf"},
		{"query_string", validURL + "?foo=bar"},
		{"fragment", validURL + "#frag"},
		{"too_few_segments", "https://hooks.slack.com/triggers/T01234567/9876543210"},
		{"too_many_segments", validURL + "/extra"},
		{"non_alnum_segment", "https://hooks.slack.com/triggers/T01234567/9876-5432/AbCdEf"},
		{"wrong_host", "https://evil.hooks.slack.com/triggers/T01234567/9876543210/AbCdEf"},
		{"http_scheme", "http://hooks.slack.com/triggers/T01234567/9876543210/AbCdEf"},
		{"non_443_port", "https://hooks.slack.com:8443/triggers/T01234567/9876543210/AbCdEf"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.ValidateConnection(ConnectionInput{Name: "Bad", URL: config.Secret(tc.url)}); err == nil {
				t.Fatalf("ValidateConnection(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestSlackDeliverFlatStringPayloadEscapingAndSizeCap(t *testing.T) {
	p := NewSlackProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name: "Slack",
		URL:  config.Secret("https://hooks.slack.com/triggers/T01ABC/999888/SecretTok123"),
	})
	if err != nil {
		t.Fatal(err)
	}

	var capturedBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedBody, _ = io.ReadAll(r.Body)
			return makeHTTPResp(http.StatusOK, []byte(`{"ok":true}`), nil), nil
		}),
	})

	em := sampleEmailContext()
	em.FromName = "Bob <admin> & <!channel>"
	em.Subject = "Alert <script> & Co"
	em.BodyPreview = "Preview <tag> & more"
	em.Body = "SECRET_BODY <raw> & text"
	em.Folder = "Ops & <Alerts>"
	em.MatchedPath = "Root > Ops & <Alerts>"
	em.WebLink = "https://outlook.office.com/mail/id/123?a=1&b=2"

	// 1. Without body (AllowBody=false): flat strings, escaping everywhere except validated web_link, no body key.
	_, err = p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
		Email:     em,
		Node:      NodeConfig{NodeID: "n1", MessageTemplate: "Msg: {{subject}} & <tag>", IncludeBody: true},
		AllowBody: false,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if len(capturedBody) > 64<<10 {
		t.Fatalf("slack payload len = %d > 64 KiB", len(capturedBody))
	}

	var rawMap map[string]any
	if err := json.Unmarshal(capturedBody, &rawMap); err != nil {
		t.Fatalf("unmarshal slack payload: %v", err)
	}
	if len(rawMap) > 20 {
		t.Fatalf("slack payload has %d keys, max 20", len(rawMap))
	}
	keyRe := regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	flat := make(map[string]string, len(rawMap))
	for k, v := range rawMap {
		if !keyRe.MatchString(k) {
			t.Fatalf("invalid slack key %q", k)
		}
		s, ok := v.(string)
		if !ok {
			t.Fatalf("slack value for key %q has non-string type %T", k, v)
		}
		flat[k] = s
	}

	requiredKeys := []string{"from", "from_name", "subject", "body_preview", "folder", "matched_path", "web_link", "received_at", "message"}
	for _, k := range requiredKeys {
		if _, ok := flat[k]; !ok {
			t.Fatalf("slack payload missing required key %q", k)
		}
	}
	if _, hasBody := flat["body"]; hasBody {
		t.Fatalf("slack payload must omit body when AllowBody=false: %v", flat)
	}
	// Escaping check: every value except web_link must escape <, >, &.
	for k, v := range flat {
		if k == "web_link" {
			if v != em.WebLink {
				t.Fatalf("validated web_link was altered: got %q, want %q", v, em.WebLink)
			}
			continue
		}
		if strings.ContainsAny(v, "<>") {
			t.Fatalf("slack field %q contains unescaped < or >: %q", k, v)
		}
	}
	if !strings.Contains(flat["subject"], "&lt;script&gt;") || !strings.Contains(flat["subject"], "&amp;") {
		t.Fatalf("subject not mrkdwn-escaped: %q", flat["subject"])
	}
	if !strings.Contains(flat["from_name"], "&lt;!channel&gt;") {
		t.Fatalf("from_name did not escape <!channel>: %q", flat["from_name"])
	}

	// 2. Non-OWA web_link becomes "", and body IS included when IncludeBody && AllowBody, capped <= 64 KiB.
	em.WebLink = "https://evil.example.com/phish"
	em.Body = strings.Repeat("B", 80<<10)
	_, err = p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
		Email:     em,
		Node:      NodeConfig{NodeID: "n1", IncludeBody: true},
		AllowBody: true,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver(large body): %v", err)
	}
	if len(capturedBody) > 64<<10 {
		t.Fatalf("large slack payload len = %d > 64 KiB", len(capturedBody))
	}
	var flat2 map[string]string
	if err := json.Unmarshal(capturedBody, &flat2); err != nil {
		t.Fatalf("large slack payload not valid flat string JSON: %v", err)
	}
	if flat2["web_link"] != "" {
		t.Fatalf("non-OWA web_link = %q, want empty string", flat2["web_link"])
	}
	if len(flat2["body"]) == 0 {
		t.Fatal("expected body key populated when IncludeBody && AllowBody")
	}
}

func TestSlackDeliverStatusHandlingAndCanaryScrubbing(t *testing.T) {
	const (
		canaryTeam  = "T9CANARYTEAM"
		canaryFlow  = "999888777666"
		canaryToken = "CanarySlackTriggerSecret99"
	)
	p := NewSlackProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name: "Slack",
		URL:  config.Secret("https://hooks.slack.com/triggers/" + canaryTeam + "/" + canaryFlow + "/" + canaryToken),
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("http_200_ok_false_is_failure", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, []byte(`{"ok":false,"error":"invalid_workflow_input `+canaryToken+`"}`), nil), nil
			}),
		})
		res, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1"},
		}, 0)
		if err == nil {
			t.Fatal("HTTP 200 with {\"ok\":false} MUST fail")
		}
		assertNoCanary(t, "slack ok=false err", err.Error(), canaryTeam, canaryFlow, canaryToken)
		assertNoCanary(t, "slack ok=false ScrubbedError", res.ScrubbedError, canaryTeam, canaryFlow, canaryToken)
	})

	t.Run("http_429_parses_retry_after_and_scrubs_canary", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Retry-After", "60")
				return makeHTTPResp(http.StatusTooManyRequests, []byte("rate limited "+canaryToken), hdr), nil
			}),
		})
		res, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1"},
		}, 0)
		if err == nil {
			t.Fatal("HTTP 429 must fail")
		}
		if res.ConnErrorClass != ConnErrTransient {
			t.Fatalf("ConnErrorClass = %v, want ConnErrTransient", res.ConnErrorClass)
		}
		if res.RetryAfter != 60*time.Second {
			t.Fatalf("RetryAfter = %v, want 60s", res.RetryAfter)
		}
		assertNoCanary(t, "slack 429 err", err.Error(), canaryTeam, canaryFlow, canaryToken)
		assertNoCanary(t, "slack 429 ScrubbedError", res.ScrubbedError, canaryTeam, canaryFlow, canaryToken)
	})
}

// ---------------------------------------------------------------------------
// Provider 3: Microsoft Teams Workflows (Power Automate)
// ---------------------------------------------------------------------------

func TestTeamsValidateConnectionAndRawQueryPreservation(t *testing.T) {
	p := NewTeamsProvider()
	const rawQuery = "sv=1.0&api-version=1&sp=%2Ftriggers%2Fmanual%2Frun&sig=CANARY_TEAMS_SIG%2B123%3D"
	const validURL = "https://prod-01.westus.environment.api.powerplatform.com/powerautomate/automations/direct/workflows/wf123/triggers/manual/paths/invoke?" + rawQuery

	vc, err := p.ValidateConnection(ConnectionInput{
		Name: "Teams Ops",
		URL:  config.Secret(validURL),
	})
	if err != nil {
		t.Fatalf("ValidateConnection(commercial): %v", err)
	}
	assertNoCanary(t, "teams ConfigJSON", string(vc.ConfigJSON), "CANARY_TEAMS_SIG")

	// Sovereign suffixes accepted.
	for _, sov := range []string{
		"https://prod-01.usgov.environment.api.gov.powerplatform.microsoft.us/workflows/w1/triggers/manual/paths/invoke?sig=abc",
		"https://prod-01.dod.environment.api.appsplatform.us/workflows/w1/triggers/manual/paths/invoke?sig=abc",
	} {
		if _, err := p.ValidateConnection(ConnectionInput{Name: "Sov", URL: config.Secret(sov)}); err != nil {
			t.Errorf("sovereign URL %q rejected: %v", sov, err)
		}
	}

	// Verify RawQuery is sent verbatim without re-encoding or re-ordering.
	var gotRawQuery string
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotRawQuery = r.URL.RawQuery
			return makeHTTPResp(http.StatusAccepted, nil, nil), nil
		}),
	})
	if _, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	}, 0); err != nil {
		t.Fatalf("Teams Deliver(202): %v", err)
	}
	if gotRawQuery != rawQuery {
		t.Fatalf("Teams RawQuery mutated:\n got: %q\nwant: %q", gotRawQuery, rawQuery)
	}

	// Reject invalid hostnames, wrong paths, > 2048 char URLs, HTTP.
	longSig := strings.Repeat("a", 2050)
	rejected := []struct {
		name string
		url  string
	}{
		{"evil_host", "https://evilpowerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"suffix_spoof", "https://prod.environment.api.powerplatform.com.evil.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"missing_subdomain_label", "https://environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"leading_hyphen_label", "https://-bad.environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"underscore_label", "https://bad_label.environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"leading_dot_label", "https://.a.environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"overlong_label_64", "https://" + strings.Repeat("a", 64) + ".environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"wrong_path", "https://prod-01.westus.environment.api.powerplatform.com/workflows/w1/other/path?sig=x"},
		{"http_scheme", "http://prod-01.westus.environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=x"},
		{"over_2048_chars", "https://prod-01.westus.environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?sig=" + longSig},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.ValidateConnection(ConnectionInput{Name: "Bad", URL: config.Secret(tc.url)}); err == nil {
				t.Fatalf("ValidateConnection(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func collectJSONStrings(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case []any:
		for _, item := range x {
			collectJSONStrings(item, out)
		}
	case map[string]any:
		for _, val := range x {
			collectJSONStrings(val, out)
		}
	}
}

func TestTeamsDeliverAdaptiveCardEscapingSizeCapAndCanaryScrubbing(t *testing.T) {
	const canarySig = "CANARY_TEAMS_SIG_SECRET_404"
	p := NewTeamsProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name: "Teams",
		URL:  config.Secret("https://prod-01.westus.environment.api.powerplatform.com/workflows/w1/triggers/manual/paths/invoke?api-version=1&sig=" + canarySig),
	})
	if err != nil {
		t.Fatal(err)
	}

	var capturedBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedBody, _ = io.ReadAll(r.Body)
			return makeHTTPResp(http.StatusAccepted, nil, nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Subject = "Click [here](https://evil.test) <at>Everyone</at>"
	em.Body = "SECRET_TEAMS_BODY_" + strings.Repeat("Z", 40<<10)

	// 1. Valid OWA web_link -> Action.OpenUrl present; untrusted markdown & <at> escaped; <= 24 KiB; body gated.
	_, err = p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
		Email:     em,
		Node:      NodeConfig{NodeID: "n1", MessageTemplate: "{{subject}} {{body}}", IncludeBody: true},
		AllowBody: false,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if len(capturedBody) > 24<<10 {
		t.Fatalf("Teams payload len = %d > 24 KiB", len(capturedBody))
	}

	// Inspect decoded JSON string values (not raw JSON bytes, where encoding/json escapes < and > to \u003c/\u003e).
	var decoded any
	if err := json.Unmarshal(capturedBody, &decoded); err != nil {
		t.Fatalf("unmarshal Teams card into generic JSON: %v", err)
	}
	var decodedStrings []string
	collectJSONStrings(decoded, &decodedStrings)
	if len(decodedStrings) == 0 {
		t.Fatal("Teams card decoded to zero JSON string values")
	}
	for _, s := range decodedStrings {
		if strings.Contains(s, "SECRET_TEAMS_BODY_") {
			t.Fatalf("Teams card leaked email body when AllowBody=false: %q", s)
		}
		lower := strings.ToLower(s)
		if strings.Contains(lower, "<at>") || strings.Contains(lower, "</at>") {
			t.Fatalf("Teams card did not neutralize <at> mention tag in decoded JSON string: %q", s)
		}
		if strings.Contains(s, "[here](https://evil.test)") {
			t.Fatalf("Teams card did not escape CommonMark link syntax in decoded JSON string: %q", s)
		}
	}

	var envelope struct {
		Type        string `json:"type"`
		Attachments []struct {
			ContentType string `json:"contentType"`
			Content     struct {
				Type    string           `json:"type"`
				Version string           `json:"version"`
				Actions []map[string]any `json:"actions"`
			} `json:"content"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(capturedBody, &envelope); err != nil {
		t.Fatalf("unmarshal Teams card: %v", err)
	}
	if envelope.Type != "message" || len(envelope.Attachments) != 1 {
		t.Fatalf("unexpected Teams envelope: type=%q attachments=%d", envelope.Type, len(envelope.Attachments))
	}
	att := envelope.Attachments[0]
	if att.ContentType != "application/vnd.microsoft.card.adaptive" {
		t.Fatalf("contentType = %q, want application/vnd.microsoft.card.adaptive", att.ContentType)
	}
	if att.Content.Type != "AdaptiveCard" || att.Content.Version != "1.4" {
		t.Fatalf("card type=%q version=%q, want AdaptiveCard 1.4", att.Content.Type, att.Content.Version)
	}
	foundOpenURL := false
	for _, act := range att.Content.Actions {
		if act["type"] == "Action.OpenUrl" && act["url"] == em.WebLink {
			foundOpenURL = true
		}
	}
	if !foundOpenURL {
		t.Fatalf("expected Action.OpenUrl for validated OWA web_link, actions=%+v", att.Content.Actions)
	}

	// 2. Non-OWA web_link -> NO Action.OpenUrl; huge body still capped <= 24 KiB.
	em.WebLink = "https://evil.example.com/steal"
	_, err = p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
		Email:     em,
		Node:      NodeConfig{NodeID: "n1", MessageTemplate: "{{body}}", IncludeBody: true},
		AllowBody: true,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver(large body): %v", err)
	}
	if len(capturedBody) > 24<<10 {
		t.Fatalf("large Teams card len = %d > 24 KiB", len(capturedBody))
	}
	envelope.Attachments = nil
	if err := json.Unmarshal(capturedBody, &envelope); err != nil {
		t.Fatalf("unmarshal large Teams card: %v", err)
	}
	for _, act := range envelope.Attachments[0].Content.Actions {
		if act["type"] == "Action.OpenUrl" {
			t.Fatalf("non-OWA web_link must not emit Action.OpenUrl, got %+v", act)
		}
	}

	// 3. Failure scrubs canary ?sig=...
	failClient := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusUnauthorized, []byte("invalid sig "+canarySig), nil), nil
		}),
	})
	res, err := p.Deliver(context.Background(), failClient, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n1"},
	}, 0)
	if err == nil {
		t.Fatal("Teams 401 must fail")
	}
	if res.ConnErrorClass != ConnErrAuthOrGone {
		t.Fatalf("Teams 401 ConnErrorClass = %v, want ConnErrAuthOrGone", res.ConnErrorClass)
	}
	assertNoCanary(t, "teams 401 err", err.Error(), canarySig)
	assertNoCanary(t, "teams 401 ScrubbedError", res.ScrubbedError, canarySig)
}

// ---------------------------------------------------------------------------
// Provider 4: Jira Cloud
// ---------------------------------------------------------------------------

func TestJiraValidateConnectionAndNodeParams(t *testing.T) {
	p := NewJiraProvider()

	vc, err := p.ValidateConnection(ConnectionInput{
		Name:     "Acme Jira",
		SiteHost: "acme-it.atlassian.net",
		Email:    "bot@acme.example",
		APIToken: config.Secret("CANARY_JIRA_TOKEN_INIT"),
	})
	if err != nil {
		t.Fatalf("ValidateConnection(valid): %v", err)
	}
	assertNoCanary(t, "jira ConfigJSON", string(vc.ConfigJSON), "CANARY_JIRA_TOKEN_INIT")

	// Rename-only update preserves existing API token.
	if _, err := p.ValidateConnection(ConnectionInput{
		Name:                "Acme Jira Renamed",
		SiteHost:            "acme-it.atlassian.net",
		Email:               "bot@acme.example",
		ExistingConfigJSON:  vc.ConfigJSON,
		ExistingSecretsJSON: vc.SecretsJSON,
	}); err != nil {
		t.Fatalf("jira rename-only update failed: %v", err)
	}

	// INV-6: Changing SiteHost without fresh APIToken must return ErrFreshCredentialRequired.
	if _, err := p.ValidateConnection(ConnectionInput{
		Name:                "Other Jira",
		SiteHost:            "other-org.atlassian.net",
		Email:               "bot@acme.example",
		ExistingConfigJSON:  vc.ConfigJSON,
		ExistingSecretsJSON: vc.SecretsJSON,
	}); !errors.Is(err, ErrFreshCredentialRequired) {
		t.Fatalf("SiteHost change without fresh APIToken err = %v, want ErrFreshCredentialRequired", err)
	}

	// Changing SiteHost WITH fresh APIToken succeeds.
	if _, err := p.ValidateConnection(ConnectionInput{
		Name:                "Other Jira",
		SiteHost:            "other-org.atlassian.net",
		Email:               "bot@acme.example",
		APIToken:            config.Secret("FRESH_JIRA_TOKEN"),
		ExistingConfigJSON:  vc.ConfigJSON,
		ExistingSecretsJSON: vc.SecretsJSON,
	}); err != nil {
		t.Fatalf("SiteHost change with fresh APIToken failed: %v", err)
	}

	// Invalid SiteHost / Email / APIToken cases.
	badConns := []struct {
		name string
		in   ConnectionInput
	}{
		{"non_atlassian_host", ConnectionInput{Name: "X", SiteHost: "jira.evil.com", Email: "a@b.com", APIToken: "tok"}},
		{"nested_subdomain", ConnectionInput{Name: "X", SiteHost: "a.b.atlassian.net", Email: "a@b.com", APIToken: "tok"}},
		{"leading_hyphen", ConnectionInput{Name: "X", SiteHost: "-bad.atlassian.net", Email: "a@b.com", APIToken: "tok"}},
		{"trailing_hyphen", ConnectionInput{Name: "X", SiteHost: "bad-.atlassian.net", Email: "a@b.com", APIToken: "tok"}},
		{"label_too_long_64", ConnectionInput{Name: "X", SiteHost: strings.Repeat("a", 64) + ".atlassian.net", Email: "a@b.com", APIToken: "tok"}},
		{"scheme_in_host", ConnectionInput{Name: "X", SiteHost: "https://acme.atlassian.net", Email: "a@b.com", APIToken: "tok"}},
		{"bad_email", ConnectionInput{Name: "X", SiteHost: "acme.atlassian.net", Email: "not-an-email", APIToken: "tok"}},
		{"colon_in_email", ConnectionInput{Name: "X", SiteHost: "acme.atlassian.net", Email: `"a:b"@example.com`, APIToken: "tok"}},
		{"empty_token", ConnectionInput{Name: "X", SiteHost: "acme.atlassian.net", Email: "a@b.com"}},
	}
	for _, tc := range badConns {
		t.Run("conn_"+tc.name, func(t *testing.T) {
			if _, err := p.ValidateConnection(tc.in); err == nil {
				t.Fatalf("ValidateConnection(%s) succeeded, want error", tc.name)
			}
		})
	}

	// ValidateNodeParams.
	validParams := []map[string]string{
		{"project_key": "OPS", "issue_type": "Task"},
		{"project_key": "IT_HELP_1", "issue_type": "Service Request"},
		{"project_key": "A1", "issue_type": strings.Repeat("T", 64)},
	}
	for _, pm := range validParams {
		if err := p.ValidateNodeParams(pm); err != nil {
			t.Errorf("ValidateNodeParams(%v) = %v, want nil", pm, err)
		}
	}

	invalidParams := []struct {
		name   string
		params map[string]string
	}{
		{"missing_all", map[string]string{}},
		{"project_key_too_short", map[string]string{"project_key": "A", "issue_type": "Task"}},
		{"project_key_too_long", map[string]string{"project_key": "ABCDEFGHIJK", "issue_type": "Task"}},
		{"project_key_lowercase", map[string]string{"project_key": "ops", "issue_type": "Task"}},
		{"project_key_starts_digit", map[string]string{"project_key": "1OPS", "issue_type": "Task"}},
		{"project_key_hyphen", map[string]string{"project_key": "IT-OPS", "issue_type": "Task"}},
		{"project_key_jql_injection", map[string]string{"project_key": `OPS" OR 1=1`, "issue_type": "Task"}},
		{"issue_type_empty", map[string]string{"project_key": "OPS", "issue_type": ""}},
		{"issue_type_too_long", map[string]string{"project_key": "OPS", "issue_type": strings.Repeat("x", 65)}},
		{"issue_type_newline", map[string]string{"project_key": "OPS", "issue_type": "Task\nInject"}},
		{"issue_type_ctrl", map[string]string{"project_key": "OPS", "issue_type": "Task\x00"}},
	}
	for _, tc := range invalidParams {
		t.Run("params_"+tc.name, func(t *testing.T) {
			if err := p.ValidateNodeParams(tc.params); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ValidateNodeParams(%s) = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

func TestJiraTestConnectionAutoDetectionScopedVsClassic(t *testing.T) {
	const cloudID = "564480b4-007f-40f3-b439-190b8929e081"
	p := NewJiraProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name:     "Acme Jira",
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.example",
		APIToken: config.Secret("jira-token-123"),
	})
	if err != nil {
		t.Fatal(err)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("bot@acme.example:jira-token-123"))

	t.Run("cloud_scoped", func(t *testing.T) {
		var deliveredHost, deliveredPath string
		var sawMaxResults string
		var createmetaCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Host == "acme.atlassian.net" && r.URL.Path == "/_edge/tenant_info":
					return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"`+cloudID+`"}`), nil), nil
				case r.URL.Host == "api.atlassian.com" && r.URL.Path == "/ex/jira/"+cloudID+"/rest/api/3/project/search":
					sawMaxResults = r.URL.Query().Get("maxResults")
					if r.Header.Get("Authorization") != wantAuth {
						return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"key":"OPS"}]}`), nil), nil
				case r.URL.Host == "acme.atlassian.net" && r.URL.Path == "/rest/api/3/project/search":
					return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
				case strings.Contains(r.URL.Path, "/createmeta/") && strings.HasSuffix(r.URL.Path, "/issuetypes"):
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"issueTypes":[{"id":"10001","name":"Task"}],"isLast":true}`), nil), nil
				case strings.Contains(r.URL.Path, "/createmeta/") && strings.Contains(r.URL.Path, "/issuetypes/"):
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"fieldId":"labels","key":"labels"}],"isLast":true}`), nil), nil
				case r.URL.Host == "api.atlassian.com" && strings.HasSuffix(r.URL.Path, "/issue"):
					deliveredHost, deliveredPath = r.URL.Host, r.URL.Path
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"10042","key":"OPS-42"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		tr, err := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !tr.OK {
			t.Fatalf("TestConnection(scoped) = %+v err=%v, want OK=true", tr, err)
		}
		if sawMaxResults != "1" {
			t.Fatalf("scoped /project/search maxResults = %q, want \"1\"", sawMaxResults)
		}
		if len(tr.UpdatedConfigJSON) == 0 {
			t.Fatal("TestConnection(scoped) must return UpdatedConfigJSON with cached api_base_url & browse_base_url")
		}
		if !strings.Contains(string(tr.UpdatedConfigJSON), "api.atlassian.com/ex/jira/"+cloudID) {
			t.Fatalf("UpdatedConfigJSON missing scoped api_base_url: %s", tr.UpdatedConfigJSON)
		}
		if !strings.Contains(string(tr.UpdatedConfigJSON), "https://acme.atlassian.net") {
			t.Fatalf("UpdatedConfigJSON missing browse_base_url: %s", tr.UpdatedConfigJSON)
		}
		var updatedCfg struct {
			LabelsSupported *bool `json:"labels_supported"`
		}
		if err := json.Unmarshal(tr.UpdatedConfigJSON, &updatedCfg); err != nil {
			t.Fatalf("unmarshal UpdatedConfigJSON: %v", err)
		}
		if updatedCfg.LabelsSupported != nil {
			t.Fatalf("UpdatedConfigJSON labels_supported = %v, want nil (must not persist connection-wide boolean)", *updatedCfg.LabelsSupported)
		}
		if createmetaCalls.Load() != 2 {
			t.Fatalf("TestConnection(scoped) createmeta calls = %d, want 2", createmetaCalls.Load())
		}

		// Deliver using scoped provider cache hits scoped gateway without issuing an extra /createmeta call.
		createmetaCalls.Store(0)
		dr, err := p.Deliver(context.Background(), client, tr.UpdatedConfigJSON, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1", Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver(scoped): %v", err)
		}
		if createmetaCalls.Load() != 0 {
			t.Fatalf("Deliver(scoped) with cached scoped labels capability made %d /createmeta calls, want 0", createmetaCalls.Load())
		}
		if deliveredHost != "api.atlassian.com" || deliveredPath != "/ex/jira/"+cloudID+"/rest/api/3/issue" {
			t.Fatalf("scoped Deliver hit %s%s", deliveredHost, deliveredPath)
		}
		if dr.ExternalURL != "https://acme.atlassian.net/browse/OPS-42" {
			t.Fatalf("ExternalURL = %q, want https://acme.atlassian.net/browse/OPS-42", dr.ExternalURL)
		}
	})

	t.Run("cloud_classic", func(t *testing.T) {
		var deliveredHost, deliveredPath string
		var sawClassicMaxResults string
		var createmetaCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Host == "acme.atlassian.net" && r.URL.Path == "/_edge/tenant_info":
					return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"`+cloudID+`"}`), nil), nil
				case r.URL.Host == "api.atlassian.com" && strings.Contains(r.URL.Path, "/project/search"):
					return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
				case r.URL.Host == "acme.atlassian.net" && r.URL.Path == "/rest/api/3/project/search":
					sawClassicMaxResults = r.URL.Query().Get("maxResults")
					if r.Header.Get("Authorization") != wantAuth {
						return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"key":"OPS"}]}`), nil), nil
				case strings.Contains(r.URL.Path, "/createmeta/") && strings.HasSuffix(r.URL.Path, "/issuetypes"):
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"issueTypes":[{"id":"10001","name":"Task"}],"isLast":true}`), nil), nil
				case strings.Contains(r.URL.Path, "/createmeta/") && strings.Contains(r.URL.Path, "/issuetypes/"):
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"fieldId":"labels","key":"labels"}],"isLast":true}`), nil), nil
				case r.URL.Host == "acme.atlassian.net" && r.URL.Path == "/rest/api/3/issue":
					deliveredHost, deliveredPath = r.URL.Host, r.URL.Path
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"10099","key":"OPS-99"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		tr, err := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !tr.OK {
			t.Fatalf("TestConnection(classic) = %+v err=%v, want OK=true", tr, err)
		}
		if sawClassicMaxResults != "1" {
			t.Fatalf("classic /project/search maxResults = %q, want \"1\"", sawClassicMaxResults)
		}
		if !strings.Contains(string(tr.UpdatedConfigJSON), "https://acme.atlassian.net/rest/api/3") {
			t.Fatalf("UpdatedConfigJSON missing classic api_base_url: %s", tr.UpdatedConfigJSON)
		}
		var updatedCfg struct {
			LabelsSupported *bool `json:"labels_supported"`
		}
		if err := json.Unmarshal(tr.UpdatedConfigJSON, &updatedCfg); err != nil {
			t.Fatalf("unmarshal UpdatedConfigJSON: %v", err)
		}
		if updatedCfg.LabelsSupported != nil {
			t.Fatalf("UpdatedConfigJSON labels_supported = %v, want nil (must not persist connection-wide boolean)", *updatedCfg.LabelsSupported)
		}

		createmetaCalls.Store(0)
		dr, err := p.Deliver(context.Background(), client, tr.UpdatedConfigJSON, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n1", Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver(classic): %v", err)
		}
		if createmetaCalls.Load() != 0 {
			t.Fatalf("Deliver(classic) with cached scoped labels capability made %d /createmeta calls, want 0", createmetaCalls.Load())
		}
		if deliveredHost != "acme.atlassian.net" || deliveredPath != "/rest/api/3/issue" {
			t.Fatalf("classic Deliver hit %s%s", deliveredHost, deliveredPath)
		}
		if dr.ExternalURL != "https://acme.atlassian.net/browse/OPS-99" {
			t.Fatalf("ExternalURL = %q, want https://acme.atlassian.net/browse/OPS-99", dr.ExternalURL)
		}
	})

	t.Run("rejects_non_uuid_cloud_id_path_traversal", func(t *testing.T) {
		var sawBadPath atomic.Bool
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "acme.atlassian.net" && r.URL.Path == "/_edge/tenant_info" {
					return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"../../evil"}`), nil), nil
				}
				if r.URL.Host == "api.atlassian.com" {
					sawBadPath.Store(true)
					return makeHTTPResp(http.StatusOK, []byte(`{"values":[]}`), nil), nil
				}
				return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
			}),
		})
		tr, err := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
		if sawBadPath.Load() {
			t.Fatal("non-UUID cloudId must never be interpolated into api.atlassian.com URL")
		}
		if err == nil && tr.OK {
			t.Fatal("TestConnection must not report OK when both classic fails and cloudId is malformed")
		}
	})
}

func assertNoEmptyADFTextNodes(t *testing.T, node any) {
	t.Helper()
	switch v := node.(type) {
	case map[string]any:
		if v["type"] == "text" {
			txt, _ := v["text"].(string)
			if txt == "" {
				t.Fatalf("ADF contains forbidden empty text node: %+v", v)
			}
		}
		if content, ok := v["content"]; ok {
			assertNoEmptyADFTextNodes(t, content)
		}
	case []any:
		for _, item := range v {
			assertNoEmptyADFTextNodes(t, item)
		}
	}
}

func TestJiraDeliverADFConstraintsLabelsAndRetryJQLDedup(t *testing.T) {
	const (
		canaryEmail = "canary-jira-bot@acme.example"
		canaryToken = "canary-jira-marker-002"
	)
	basicCanary := base64.StdEncoding.EncodeToString([]byte(canaryEmail + ":" + canaryToken))

	p := NewJiraProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name:     "Acme Jira",
		SiteHost: "acme.atlassian.net",
		Email:    canaryEmail,
		APIToken: config.Secret(canaryToken),
	})
	if err != nil {
		t.Fatal(err)
	}

	makeJiraClient := func(labelsSupported bool, searchIssuesJSON string, createRespStatus int, createRespBody string, onIssue func([]byte), onSearch func([]byte)) *SafeHTTPClient {
		return NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(r.Body)
				switch {
				case r.URL.Path == "/_edge/tenant_info":
					return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"564480b4-007f-40f3-b439-190b8929e081"}`), nil), nil
				case strings.HasSuffix(r.URL.Path, "/project/search") && r.URL.Host == "acme.atlassian.net":
					return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"key":"OPS"}]}`), nil), nil
				case strings.HasSuffix(r.URL.Path, "/project/search"):
					return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
				case strings.Contains(r.URL.Path, "/createmeta/") && strings.HasSuffix(r.URL.Path, "/issuetypes"):
					return makeHTTPResp(http.StatusOK, []byte(`{"issueTypes":[{"id":"10001","name":"Task"}],"values":[{"id":"10001","name":"Task"}]}`), nil), nil
				case strings.Contains(r.URL.Path, "/createmeta/") && strings.Contains(r.URL.Path, "/issuetypes/"):
					if labelsSupported {
						return makeHTTPResp(http.StatusOK, []byte(`{"fields":[{"fieldId":"summary","key":"summary"},{"fieldId":"labels","key":"labels"}],"values":[{"fieldId":"summary","key":"summary"},{"fieldId":"labels","key":"labels"}]}`), nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"fields":[{"fieldId":"summary","key":"summary"}],"values":[{"fieldId":"summary","key":"summary"}]}`), nil), nil
				case strings.HasSuffix(r.URL.Path, "/createmeta"):
					if labelsSupported {
						return makeHTTPResp(http.StatusOK, []byte(`{"projects":[{"key":"OPS","issuetypes":[{"id":"10001","name":"Task","fields":{"summary":{},"labels":{}}}]}]}`), nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"projects":[{"key":"OPS","issuetypes":[{"id":"10001","name":"Task","fields":{"summary":{}}}]}]}`), nil), nil
				case strings.HasSuffix(r.URL.Path, "/search/jql"):
					if onSearch != nil {
						onSearch(body)
					}
					return makeHTTPResp(http.StatusOK, []byte(searchIssuesJSON), nil), nil
				case strings.HasSuffix(r.URL.Path, "/issue"):
					if onIssue != nil {
						onIssue(body)
					}
					return makeHTTPResp(createRespStatus, []byte(createRespBody), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})
	}

	// Bootstrap cached classic config via TestConnection.
	bootClient := makeJiraClient(true, `{"issues":[]}`, http.StatusCreated, `{"id":"1","key":"OPS-1"}`, nil, nil)
	tr, err := p.TestConnection(context.Background(), bootClient, vc.ConfigJSON, vc.SecretsJSON)
	if err != nil || !tr.OK {
		t.Fatalf("bootstrap TestConnection failed: tr=%+v err=%v", tr, err)
	}
	cachedCfg := tr.UpdatedConfigJSON

	t.Run("adf_v1_no_empty_text_nodes_summary_255_cap_28KiB_and_dedup_label", func(t *testing.T) {
		var issueReq []byte
		client := makeJiraClient(true, `{"issues":[]}`, http.StatusCreated, `{"id":"10042","key":"OPS-42"}`, func(b []byte) {
			issueReq = b
		}, nil)

		em := sampleEmailContext()
		// 300 multi-byte runes to test rune-safe 255-rune summary cap.
		em.Subject = strings.Repeat("é", 300)
		// Multiple blank lines and 50 KiB body to test ADF empty-text-node prevention & 28 KiB cap.
		em.Body = "Line 1\n\n\n\n" + strings.Repeat("Large line content.\n", 2500)

		dr, err := p.Deliver(context.Background(), client, cachedCfg, vc.SecretsJSON, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_jira",
				TitleTemplate:   "{{subject}}",
				MessageTemplate: "{{body}}",
				IncludeBody:     true,
				Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
			AllowBody: true,
		}, 0)
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		if dr.ExternalURL != "https://acme.atlassian.net/browse/OPS-42" {
			t.Fatalf("ExternalURL = %q, want https://acme.atlassian.net/browse/OPS-42", dr.ExternalURL)
		}
		if len(issueReq) > 28<<10 {
			t.Fatalf("Jira POST /issue payload len = %d > 28 KiB", len(issueReq))
		}

		var bodyDoc struct {
			Fields struct {
				Project   struct{ Key string }  `json:"project"`
				IssueType struct{ Name string } `json:"issuetype"`
				Summary   string                `json:"summary"`
				Desc      map[string]any        `json:"description"`
				Labels    []string              `json:"labels"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(issueReq, &bodyDoc); err != nil {
			t.Fatalf("unmarshal Jira issue request: %v", err)
		}
		if bodyDoc.Fields.Project.Key != "OPS" || bodyDoc.Fields.IssueType.Name != "Task" {
			t.Fatalf("project/issuetype mismatch: %+v", bodyDoc.Fields)
		}
		if rc := utf8.RuneCountInString(bodyDoc.Fields.Summary); rc == 0 || rc > 255 {
			t.Fatalf("summary rune count = %d, want 1..255", rc)
		}
		if !utf8.ValidString(bodyDoc.Fields.Summary) {
			t.Fatal("summary truncation produced invalid UTF-8")
		}
		if bodyDoc.Fields.Desc["type"] != "doc" || bodyDoc.Fields.Desc["version"] != float64(1) {
			t.Fatalf("description is not ADF v1: %+v", bodyDoc.Fields.Desc)
		}
		assertNoEmptyADFTextNodes(t, bodyDoc.Fields.Desc)

		dedupRe := regexp.MustCompile(`^mc-dedup-[0-9a-f]{24}$`)
		foundDedup := false
		for _, lbl := range bodyDoc.Fields.Labels {
			if dedupRe.MatchString(lbl) {
				foundDedup = true
			}
		}
		if !foundDedup {
			t.Fatalf("expected mc-dedup-<hex24> label when createmeta supports labels, got labels=%v", bodyDoc.Fields.Labels)
		}
	})

	t.Run("omits_labels_when_createmeta_lacks_labels_and_gates_body", func(t *testing.T) {
		var issueReq []byte
		client := makeJiraClient(false, `{"issues":[]}`, http.StatusCreated, `{"id":"10044","key":"OPS-44"}`, func(b []byte) {
			issueReq = b
		}, nil)

		// Re-run TestConnection against no-labels Jira in case labels_supported is cached during TestConnection.
		trNoLabels, err := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !trNoLabels.OK {
			t.Fatalf("TestConnection(no labels): tr=%+v err=%v", trNoLabels, err)
		}

		em := sampleEmailContext()
		em.Body = "JIRA_SECRET_BODY_MUST_NOT_LEAK"
		_, err = p.Deliver(context.Background(), client, trNoLabels.UpdatedConfigJSON, vc.SecretsJSON, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_jira",
				MessageTemplate: "Summary: {{subject}}\n{{body}}",
				IncludeBody:     true,
				Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
			AllowBody: false,
		}, 0)
		if err != nil {
			t.Fatalf("Deliver(no labels): %v", err)
		}
		if strings.Contains(string(issueReq), "JIRA_SECRET_BODY_MUST_NOT_LEAK") {
			t.Fatal("Jira issue description leaked email body when AllowBody=false")
		}
		var bodyDoc struct {
			Fields struct {
				Labels []string `json:"labels"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(issueReq, &bodyDoc); err != nil {
			t.Fatal(err)
		}
		if len(bodyDoc.Fields.Labels) != 0 {
			t.Fatalf("expected labels omitted when createmeta lacks labels, got %v", bodyDoc.Fields.Labels)
		}
	})

	t.Run("retry_attempt_gt_0_dedups_via_search_jql_without_creating_duplicate", func(t *testing.T) {
		var searchReq []byte
		var issueCalls atomic.Int32
		client := makeJiraClient(true, `{"issues":[{"id":"10042","key":"OPS-42"}]}`, http.StatusCreated, `{"id":"99999","key":"OPS-999"}`, func(b []byte) {
			issueCalls.Add(1)
		}, func(b []byte) {
			searchReq = b
		})

		dr, err := p.Deliver(context.Background(), client, cachedCfg, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_jira",
				Params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
		}, 1)
		if err != nil {
			t.Fatalf("Deliver(retry hit): %v", err)
		}
		if issueCalls.Load() != 0 {
			t.Fatalf("POST /issue called %d times on JQL dedup hit, want 0", issueCalls.Load())
		}
		if dr.ExternalURL != "https://acme.atlassian.net/browse/OPS-42" {
			t.Fatalf("ExternalURL = %q, want https://acme.atlassian.net/browse/OPS-42", dr.ExternalURL)
		}

		var q struct {
			JQL    string   `json:"jql"`
			Fields []string `json:"fields"`
		}
		if err := json.Unmarshal(searchReq, &q); err != nil {
			t.Fatalf("unmarshal /search/jql request: %v", err)
		}
		if !strings.Contains(q.JQL, `project = "OPS"`) {
			t.Fatalf("JQL must be bounded to project = \"OPS\": %q", q.JQL)
		}
		if !strings.Contains(q.JQL, "mc-dedup-") {
			t.Fatalf("JQL missing mc-dedup label filter: %q", q.JQL)
		}
		if len(q.Fields) != 2 || (q.Fields[0] != "id" && q.Fields[1] != "id") || (q.Fields[0] != "key" && q.Fields[1] != "key") {
			t.Fatalf("search/jql fields = %v, want [id key]", q.Fields)
		}
	})

	t.Run("retry_attempt_gt_0_creates_issue_when_search_jql_empty", func(t *testing.T) {
		var issueCalls atomic.Int32
		client := makeJiraClient(true, `{"issues":[]}`, http.StatusCreated, `{"id":"10043","key":"OPS-43"}`, func(b []byte) {
			issueCalls.Add(1)
		}, nil)

		dr, err := p.Deliver(context.Background(), client, cachedCfg, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_jira",
				Params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
		}, 1)
		if err != nil {
			t.Fatalf("Deliver(retry miss): %v", err)
		}
		if issueCalls.Load() != 1 {
			t.Fatalf("POST /issue called %d times, want 1", issueCalls.Load())
		}
		if dr.ExternalURL != "https://acme.atlassian.net/browse/OPS-43" {
			t.Fatalf("ExternalURL = %q, want https://acme.atlassian.net/browse/OPS-43", dr.ExternalURL)
		}
	})

	t.Run("invalid_returned_issue_key_rejected", func(t *testing.T) {
		client := makeJiraClient(false, `{"issues":[]}`, http.StatusCreated, `{"id":"1","key":"../../evil"}`, nil, nil)
		dr, err := p.Deliver(context.Background(), client, cachedCfg, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_jira",
				Params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
		}, 0)
		if err == nil && dr.ExternalURL != "" {
			t.Fatalf("malformed returned issue key must not produce ExternalURL: %q", dr.ExternalURL)
		}
	})

	t.Run("error_scrubs_canary_api_token_and_email", func(t *testing.T) {
		client := makeJiraClient(false, `{"issues":[]}`, http.StatusUnauthorized,
			"bad credentials "+canaryEmail+" "+canaryToken+" "+basicCanary, nil, nil)
		dr, err := p.Deliver(context.Background(), client, cachedCfg, vc.SecretsJSON, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_jira",
				Params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
		}, 0)
		if err == nil {
			t.Fatal("Jira 401 must fail")
		}
		if dr.ConnErrorClass != ConnErrAuthOrGone {
			t.Fatalf("Jira 401 ConnErrorClass = %v, want ConnErrAuthOrGone", dr.ConnErrorClass)
		}
		assertNoCanary(t, "jira 401 err", err.Error(), canaryEmail, canaryToken, basicCanary)
		assertNoCanary(t, "jira 401 ScrubbedError", dr.ScrubbedError, canaryEmail, canaryToken, basicCanary)
	})
}

func TestJiraConfigTamperingSearchFailureAndMultilineSummary(t *testing.T) {
	p := NewJiraProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name:     "Acme Jira",
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.example",
		APIToken: config.Secret("jira-regression-marker-001"),
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("tampered_api_base_url_fails_closed_with_zero_http_calls", func(t *testing.T) {
		tamperedURLs := []string{
			"https://attacker.example/collect",
			"https://evil.atlassian.net/rest/api/3",
			"https://api.atlassian.com/ex/jira/not-a-uuid/rest/api/3",
		}
		for _, badBase := range tamperedURLs {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"key":"OPS-1"}`), nil), nil
				}),
			})
			tamperedCfg, err := json.Marshal(map[string]string{
				"site_host":       "acme.atlassian.net",
				"origin":          "https://acme.atlassian.net",
				"browse_base_url": "https://acme.atlassian.net",
				"api_base_url":    badBase,
			})
			if err != nil {
				t.Fatal(err)
			}
			res, derr := p.Deliver(context.Background(), client, tamperedCfg, vc.SecretsJSON, DeliveryPayload{
				Email: sampleEmailContext(),
				Node: NodeConfig{
					NodeID: "n_jira",
					Params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
				},
			}, 0)
			if !errors.Is(derr, ErrInvalidConfig) || !res.Permanent {
				t.Fatalf("Deliver(tampered api_base_url=%q) = (res=%+v, err=%v), want Permanent ErrInvalidConfig", badBase, res, derr)
			}
			if calls.Load() != 0 {
				t.Fatalf("Deliver(tampered api_base_url=%q) made %d HTTP calls, want 0", badBase, calls.Load())
			}
		}
	})

	t.Run("search_jql_500_on_retry_returns_retryable_and_skips_create", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			attempt      int
			priorClaimed bool
		}{
			{"attempt_gt_0", 1, false},
			{"prior_claimed_attempt_0", 0, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var searchCalls, issueCalls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						switch {
						case strings.HasSuffix(r.URL.Path, "/search/jql"):
							searchCalls.Add(1)
							return makeHTTPResp(http.StatusInternalServerError, []byte("jira outage"), nil), nil
						case strings.HasSuffix(r.URL.Path, "/issue"):
							issueCalls.Add(1)
							return makeHTTPResp(http.StatusCreated, []byte(`{"key":"OPS-99"}`), nil), nil
						default:
							return makeHTTPResp(http.StatusNotFound, nil, nil), nil
						}
					}),
				})
				res, derr := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
					Email: sampleEmailContext(),
					Node: NodeConfig{
						NodeID: "n_jira",
						Params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
					},
					PriorClaimed: tc.priorClaimed,
				}, tc.attempt)
				if derr == nil || res.Permanent || res.ConnErrorClass != ConnErrTransient {
					t.Fatalf("Deliver(search 500) = (res=%+v, err=%v), want retryable ConnErrTransient error", res, derr)
				}
				if searchCalls.Load() != 1 {
					t.Fatalf("POST /search/jql calls = %d, want 1", searchCalls.Load())
				}
				if issueCalls.Load() != 0 {
					t.Fatalf("POST /issue calls = %d, want 0 when searchExistingIssue fails", issueCalls.Load())
				}
			})
		}
	})

	t.Run("multiline_summary_collapses_newlines_and_carriage_returns", func(t *testing.T) {
		var issueReq []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/issue") {
					issueReq, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"key":"OPS-55"}`), nil), nil
				}
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}),
		})
		em := sampleEmailContext()
		em.Subject = "Line1\r\nLine2\nLine3\tEnd"
		if _, err := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:        "n_jira",
				TitleTemplate: "Alert:\r\n{{subject}}",
				Params:        map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
		}, 0); err != nil {
			t.Fatalf("Deliver(multiline summary): %v", err)
		}
		var doc struct {
			Fields struct {
				Summary string `json:"summary"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(issueReq, &doc); err != nil {
			t.Fatalf("unmarshal issue request: %v", err)
		}
		if strings.ContainsAny(doc.Fields.Summary, "\r\n\t") {
			t.Fatalf("Jira summary still contains newline/CR/tab: %q", doc.Fields.Summary)
		}
		for _, part := range []string{"Alert:", "Line1", "Line2", "Line3", "End"} {
			if !strings.Contains(doc.Fields.Summary, part) {
				t.Fatalf("Jira summary %q missing expected token %q", doc.Fields.Summary, part)
			}
		}
	})
}

func TestWebhookAllowlistRevocationPathChangeAndBareWildcard(t *testing.T) {
	t.Run("allowlist_revocation_blocks_deliver_and_test_connection", func(t *testing.T) {
		orig := NewWebhookProvider([]string{"hooks.example.com"})
		vc, err := orig.ValidateConnection(ConnectionInput{
			Name:     "Ops Hook",
			URL:      config.Secret("https://hooks.example.com/v1/events"),
			AuthMode: "hmac",
		})
		if err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name    string
			hosts   []string
			wantErr error
		}{
			{"host_removed_from_allowlist", []string{"other.example.com"}, ErrURLNotAllowed},
			{"allowlist_emptied", nil, ErrProviderDisabled},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						calls.Add(1)
						return makeHTTPResp(http.StatusOK, nil, nil), nil
					}),
				})
				revoked := NewWebhookProvider(tc.hosts)
				if _, err := revoked.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON); !errors.Is(err, tc.wantErr) {
					t.Fatalf("TestConnection err = %v, want %v", err, tc.wantErr)
				}
				res, err := revoked.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
					Email: sampleEmailContext(),
					Node:  NodeConfig{NodeID: "n1"},
				}, 0)
				if !errors.Is(err, tc.wantErr) || !res.Permanent {
					t.Fatalf("Deliver = (res=%+v, err=%v), want Permanent %v", res, err, tc.wantErr)
				}
				if calls.Load() != 0 {
					t.Fatalf("revoked webhook made %d HTTP calls, want 0", calls.Load())
				}
			})
		}
	})

	t.Run("same_host_path_or_query_change_requires_fresh_credential", func(t *testing.T) {
		p := NewWebhookProvider([]string{"hooks.example.com"})

		hmacVC, err := p.ValidateConnection(ConnectionInput{
			Name:     "HMAC Hook",
			URL:      config.Secret("https://hooks.example.com/v1/events?env=prod"),
			AuthMode: "hmac",
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, newURL := range []string{
			"https://hooks.example.com/v2/events?env=prod",
			"https://hooks.example.com/v1/events?env=staging",
		} {
			if _, err := p.ValidateConnection(ConnectionInput{
				Name:                "HMAC Hook",
				URL:                 config.Secret(newURL),
				AuthMode:            "hmac",
				RotateSecret:        false,
				ExistingConfigJSON:  hmacVC.ConfigJSON,
				ExistingSecretsJSON: hmacVC.SecretsJSON,
			}); !errors.Is(err, ErrFreshCredentialRequired) {
				t.Fatalf("HMAC URL change to %q without RotateSecret: err = %v, want ErrFreshCredentialRequired", newURL, err)
			}
			if _, err := p.ValidateConnection(ConnectionInput{
				Name:                "HMAC Hook",
				URL:                 config.Secret(newURL),
				AuthMode:            "hmac",
				RotateSecret:        true,
				ExistingConfigJSON:  hmacVC.ConfigJSON,
				ExistingSecretsJSON: hmacVC.SecretsJSON,
			}); err != nil {
				t.Fatalf("HMAC URL change to %q with RotateSecret=true failed: %v", newURL, err)
			}
		}

		bearerVC, err := p.ValidateConnection(ConnectionInput{
			Name:        "Bearer Hook",
			URL:         config.Secret("https://hooks.example.com/v1/events?env=prod"),
			AuthMode:    "bearer",
			BearerToken: config.Secret("initial-bearer-marker"),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, newURL := range []string{
			"https://hooks.example.com/v2/events?env=prod",
			"https://hooks.example.com/v1/events?env=staging",
		} {
			if _, err := p.ValidateConnection(ConnectionInput{
				Name:                "Bearer Hook",
				URL:                 config.Secret(newURL),
				AuthMode:            "bearer",
				ExistingConfigJSON:  bearerVC.ConfigJSON,
				ExistingSecretsJSON: bearerVC.SecretsJSON,
			}); !errors.Is(err, ErrFreshCredentialRequired) {
				t.Fatalf("Bearer URL change to %q without fresh token: err = %v, want ErrFreshCredentialRequired", newURL, err)
			}
			if _, err := p.ValidateConnection(ConnectionInput{
				Name:                "Bearer Hook",
				URL:                 config.Secret(newURL),
				AuthMode:            "bearer",
				BearerToken:         config.Secret("rotated-bearer-marker"),
				ExistingConfigJSON:  bearerVC.ConfigJSON,
				ExistingSecretsJSON: bearerVC.SecretsJSON,
			}); err != nil {
				t.Fatalf("Bearer URL change to %q with fresh token failed: %v", newURL, err)
			}
		}
	})

	t.Run("bare_dot_star_wildcard_never_allows_arbitrary_hosts", func(t *testing.T) {
		pOnlyWild := NewWebhookProvider([]string{"*.", "*..", "*.*.example.com", "hooks*.example.com"})
		if _, err := pOnlyWild.ValidateConnection(ConnectionInput{
			Name: "Arbitrary",
			URL:  config.Secret("https://arbitrary.attacker.example/hook"),
		}); !errors.Is(err, ErrProviderDisabled) {
			t.Fatalf("malformed wildcards only: err = %v, want ErrProviderDisabled", err)
		}

		pMixed := NewWebhookProvider([]string{"*.", "allowed.example.com"})
		if _, err := pMixed.ValidateConnection(ConnectionInput{
			Name: "Arbitrary",
			URL:  config.Secret("https://arbitrary.attacker.example/hook"),
		}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("mixed '*.': arbitrary host err = %v, want ErrInvalidConfig", err)
		}
		if _, err := pMixed.ValidateConnection(ConnectionInput{
			Name: "Allowed",
			URL:  config.Secret("https://allowed.example.com/hook"),
		}); err != nil {
			t.Fatalf("mixed '*.': allowed host failed: %v", err)
		}
	})
}

func TestSlackStrictJSONAndTruncated200Failure(t *testing.T) {
	p := NewSlackProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name: "Slack Strict",
		URL:  config.Secret("https://hooks.slack.com/triggers/T11111/222222/SlackStrictMarker"),
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		body         []byte
		maxBodyBytes int64
	}{
		{"html_200", []byte(`<html><body>ok</body></html>`), 0},
		{"malformed_json", []byte(`{"ok":true`), 0},
		{"missing_ok_field", []byte(`{}`), 0},
		{"empty_body", []byte(""), 0},
		{"truncated_response", []byte(`{"ok":true,"padding":"1234567890"}`), 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSafeHTTPClient(SafeClientConfig{
				MaxBodyBytes: tc.maxBodyBytes,
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusOK, tc.body, nil), nil
				}),
			})
			tr, terr := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
			if terr == nil || tr.OK {
				t.Fatalf("TestConnection(%s) = (tr=%+v, err=%v), want failure", tc.name, tr, terr)
			}
			dr, derr := p.Deliver(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON, DeliveryPayload{
				Email: sampleEmailContext(),
				Node:  NodeConfig{NodeID: "n1"},
			}, 0)
			if derr == nil || !dr.Permanent {
				t.Fatalf("Deliver(%s) = (dr=%+v, err=%v), want Permanent failure", tc.name, dr, derr)
			}
		})
	}
}

func TestParseRetryAfterHugeInt64ClampAndHTTPDate(t *testing.T) {
	t.Run("huge_int64_clamps_to_15m_without_overflow", func(t *testing.T) {
		hdr := http.Header{}
		hdr.Set("Retry-After", "10000000000")
		if got := parseRetryAfter(hdr); got != 15*time.Minute {
			t.Fatalf("parseRetryAfter(10000000000) = %v, want 15m", got)
		}
	})

	t.Run("rfc9110_http_date_parses_and_clamps", func(t *testing.T) {
		future90 := time.Now().UTC().Add(90 * time.Second).Format(http.TimeFormat)
		hdr := http.Header{}
		hdr.Set("Retry-After", future90)
		got := parseRetryAfter(hdr)
		if got < 80*time.Second || got > 95*time.Second {
			t.Fatalf("parseRetryAfter(%q) = %v, want ~90s", future90, got)
		}

		farFuture := time.Now().UTC().Add(2 * time.Hour).Format(http.TimeFormat)
		hdr.Set("Retry-After", farFuture)
		if gotFar := parseRetryAfter(hdr); gotFar != 15*time.Minute {
			t.Fatalf("parseRetryAfter(far future %q) = %v, want 15m", farFuture, gotFar)
		}

		past := time.Now().UTC().Add(-2 * time.Minute).Format(http.TimeFormat)
		hdr.Set("Retry-After", past)
		if gotPast := parseRetryAfter(hdr); gotPast != 0 {
			t.Fatalf("parseRetryAfter(past %q) = %v, want 0", past, gotPast)
		}
	})
}
