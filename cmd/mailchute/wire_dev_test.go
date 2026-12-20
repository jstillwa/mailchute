//go:build devmode

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
)

func TestWireAppDevExercisesAllFourProvidersOffline(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "dev-wire.db")
	env := map[string]string{
		"ENV":            "development",
		"DEV_MODE":       "1",
		"BASE_URL":       "http://localhost:8080",
		"DB_PATH":        dbPath,
		"SESSION_SECRET": strings.Repeat("s", 32),
	}
	cfg, err := config.Load(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("config.Load dev: %v", err)
	}
	if !cfg.DevMode {
		t.Fatal("expected cfg.DevMode=true")
	}

	database, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wired, err := wireApp(ctx, cfg, database, logger)
	if err != nil {
		t.Fatalf("wireApp: %v", err)
	}
	if wired.server == nil || wired.runner == nil {
		t.Fatalf("expected non-nil server and runner in appWiring: %+v", wired)
	}
	if wired.integrationClient == nil {
		t.Fatal("expected wired.integrationClient to be non-nil in devmode")
	}
	if wired.integrationRegistry == nil {
		t.Fatal("expected wired.integrationRegistry to be non-nil in devmode")
	}

	basePayload := func(nodeID string, params map[string]string) integration.DeliveryPayload {
		return integration.DeliveryPayload{
			Email: integration.EmailContext{
				From:           "billing@vendor.example",
				FromName:       "Vendor Billing",
				Subject:        "Invoice #101",
				BodyPreview:    "Payment due within 30 days",
				Body:           "Full plain-text invoice body for offline dev wiring test",
				Folder:         "Receipts & Bills",
				MatchedPath:    "n_and:b2 > " + nodeID,
				WebLink:        "https://outlook.office.com/mail/id/dev-msg-1",
				ReceivedAt:     time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
				WorkflowName:   "Dev Workflow",
				NodeTitle:      "Notify",
				DeliveryID:     "del_dev_" + nodeID,
				ImmutableMsgID: "dev-msg-1",
				IncludeBody:    true,
			},
			Node: integration.NodeConfig{
				NodeID:          nodeID,
				Title:           "Notify",
				TitleTemplate:   "New: {{subject}}",
				MessageTemplate: "From {{from}}: {{body_preview}}",
				IncludeBody:     true,
				Params:          params,
			},
			AllowBody: true,
		}
	}

	t.Run("webhook_offline_200", func(t *testing.T) {
		p, ok := wired.integrationRegistry.Get("webhook")
		if !ok {
			t.Fatal("webhook provider not registered")
		}
		const hookURL = "https://hooks.dev-offline.invalid/mailchute"
		vc, err := p.ValidateConnection(integration.ConnectionInput{
			Name:     "Dev Webhook",
			URL:      config.Secret(hookURL),
			AuthMode: "hmac",
		})
		if err != nil {
			t.Fatalf("webhook ValidateConnection: %v", err)
		}
		testRes, err := p.TestConnection(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !testRes.OK {
			t.Fatalf("webhook TestConnection: res=%+v err=%v", testRes, err)
		}
		if _, err := p.Deliver(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON, basePayload("n_wh", nil), 0); err != nil {
			t.Fatalf("webhook Deliver: %v", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, hookURL, bytes.NewReader([]byte(`{"event":"ping"}`)))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := wired.integrationClient.Do(req)
		if err != nil {
			t.Fatalf("webhook synthetic Do: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("webhook synthetic status = %d, want %d", resp.StatusCode, http.StatusOK)
		}
	})

	t.Run("slack_offline_200", func(t *testing.T) {
		p, ok := wired.integrationRegistry.Get("slack")
		if !ok {
			t.Fatal("slack provider not registered")
		}
		const slackURL = "https://hooks.slack.com/triggers/T00000000/B00000000/devtesttoken123"
		vc, err := p.ValidateConnection(integration.ConnectionInput{
			Name: "Dev Slack",
			URL:  config.Secret(slackURL),
		})
		if err != nil {
			t.Fatalf("slack ValidateConnection: %v", err)
		}
		testRes, err := p.TestConnection(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !testRes.OK {
			t.Fatalf("slack TestConnection: res=%+v err=%v", testRes, err)
		}
		if _, err := p.Deliver(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON, basePayload("n_slack", nil), 0); err != nil {
			t.Fatalf("slack Deliver: %v", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, slackURL, bytes.NewReader([]byte(`{"subject":"ping"}`)))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := wired.integrationClient.Do(req)
		if err != nil {
			t.Fatalf("slack synthetic Do: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("slack synthetic status = %d, want %d", resp.StatusCode, http.StatusOK)
		}
	})

	t.Run("teams_offline_202", func(t *testing.T) {
		p, ok := wired.integrationRegistry.Get("teams")
		if !ok {
			t.Fatal("teams provider not registered")
		}
		const teamsURL = "https://devorg.environment.api.powerplatform.com/powerautomate/automations/direct/workflows/wf1/triggers/manual/paths/invoke?api-version=1"
		vc, err := p.ValidateConnection(integration.ConnectionInput{
			Name: "Dev Teams",
			URL:  config.Secret(teamsURL),
		})
		if err != nil {
			t.Fatalf("teams ValidateConnection: %v", err)
		}
		testRes, err := p.TestConnection(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !testRes.OK {
			t.Fatalf("teams TestConnection: res=%+v err=%v", testRes, err)
		}
		if _, err := p.Deliver(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON, basePayload("n_teams", nil), 0); err != nil {
			t.Fatalf("teams Deliver: %v", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, teamsURL, bytes.NewReader([]byte(`{"type":"message"}`)))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := wired.integrationClient.Do(req)
		if err != nil {
			t.Fatalf("teams synthetic Do: %v", err)
		}
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("teams synthetic status = %d, want %d", resp.StatusCode, http.StatusAccepted)
		}
	})

	t.Run("jira_offline_201_dev_101", func(t *testing.T) {
		p, ok := wired.integrationRegistry.Get("jira")
		if !ok {
			t.Fatal("jira provider not registered")
		}
		vc, err := p.ValidateConnection(integration.ConnectionInput{
			Name:     "Dev Jira",
			SiteHost: "dev-offline.atlassian.net",
			Email:    "dev@example.com",
			APIToken: config.Secret("dev-jira-token"),
		})
		if err != nil {
			t.Fatalf("jira ValidateConnection: %v", err)
		}
		params := map[string]string{"project_key": "DEV", "issue_type": "Task"}
		if err := p.ValidateNodeParams(params); err != nil {
			t.Fatalf("jira ValidateNodeParams: %v", err)
		}

		testRes, err := p.TestConnection(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !testRes.OK {
			t.Fatalf("jira TestConnection: res=%+v err=%v", testRes, err)
		}
		cfgJSON := vc.ConfigJSON
		if len(testRes.UpdatedConfigJSON) > 0 {
			cfgJSON = testRes.UpdatedConfigJSON
		}

		deliverRes, err := p.Deliver(ctx, wired.integrationClient, cfgJSON, vc.SecretsJSON, basePayload("n_jira", params), 0)
		if err != nil {
			t.Fatalf("jira Deliver: %v", err)
		}
		const wantURL = "https://dev-offline.atlassian.net/browse/DEV-101"
		if deliverRes.ExternalURL != wantURL {
			t.Fatalf("jira Deliver ExternalURL = %q, want %q", deliverRes.ExternalURL, wantURL)
		}

		var discovered struct {
			APIBaseURL string `json:"api_base_url"`
		}
		_ = json.Unmarshal(cfgJSON, &discovered)
		apiBase := discovered.APIBaseURL
		if apiBase == "" {
			apiBase = "https://dev-offline.atlassian.net/rest/api/3"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/issue", bytes.NewReader([]byte(`{"fields":{"summary":"test"}}`)))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := wired.integrationClient.Do(req)
		if err != nil {
			t.Fatalf("jira synthetic issue Do: %v", err)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("jira synthetic issue status = %d, want %d", resp.StatusCode, http.StatusCreated)
		}
		var created struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(resp.Body, &created); err != nil || created.Key != "DEV-101" {
			t.Fatalf("jira synthetic issue body = %q, want key DEV-101 (err=%v)", string(resp.Body), err)
		}
	})

	t.Run("safe_http_client_still_rejects_disallowed_urls_in_devmode", func(t *testing.T) {
		for _, badURL := range []string{
			"http://hooks.dev-offline.invalid/mailchute",
			"https://127.0.0.1/mailchute",
		} {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, badURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := wired.integrationClient.Do(req); !errors.Is(err, integration.ErrURLNotAllowed) {
				t.Fatalf("expected ErrURLNotAllowed for %q, got %v", badURL, err)
			}
		}
	})
}

func TestWireAppDevSupportsJSMDiscoveryAndDeliveryOffline(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "dev-wire-jsm.db")
	env := map[string]string{
		"ENV":            "development",
		"DEV_MODE":       "1",
		"BASE_URL":       "http://localhost:8080",
		"DB_PATH":        dbPath,
		"SESSION_SECRET": strings.Repeat("s", 32),
	}
	cfg, err := config.Load(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("config.Load dev: %v", err)
	}
	database, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wired, err := wireApp(ctx, cfg, database, logger)
	if err != nil {
		t.Fatalf("wireApp: %v", err)
	}

	p, ok := wired.integrationRegistry.Get("jira")
	if !ok {
		t.Fatal("jira provider not registered")
	}
	vc, err := p.ValidateConnection(integration.ConnectionInput{
		Name:     "Dev JSM",
		SiteHost: "dev-offline.atlassian.net",
		Email:    "dev@example.com",
		APIToken: config.Secret("dev-jsm-token"),
	})
	if err != nil {
		t.Fatalf("jira ValidateConnection: %v", err)
	}
	testRes, err := p.TestConnection(ctx, wired.integrationClient, vc.ConfigJSON, vc.SecretsJSON)
	if err != nil || !testRes.OK {
		t.Fatalf("jira TestConnection: res=%+v err=%v", testRes, err)
	}
	cfgJSON := vc.ConfigJSON
	if len(testRes.UpdatedConfigJSON) > 0 {
		cfgJSON = testRes.UpdatedConfigJSON
	}

	t.Run("jsm_discovery_ittest_sd_77", func(t *testing.T) {
		spacesRes, err := integration.ListJiraSpaces(ctx, wired.integrationClient, cfgJSON, vc.SecretsJSON)
		if err != nil {
			t.Fatalf("ListJiraSpaces: %v", err)
		}
		var foundITTest bool
		for _, sp := range spacesRes.Spaces {
			if sp.Key == "ITTEST" && sp.IsJSM && sp.ServiceDeskID == "77" {
				foundITTest = true
				break
			}
		}
		if !foundITTest {
			t.Fatalf("expected JSM space ITTEST with ServiceDeskID=77 in dev discovery, got %+v", spacesRes.Spaces)
		}

		reqTypes, err := integration.ListJSMRequestTypes(ctx, wired.integrationClient, cfgJSON, vc.SecretsJSON, "77")
		if err != nil {
			t.Fatalf("ListJSMRequestTypes(77): %v", err)
		}
		var found382, found383 bool
		for _, rt := range reqTypes {
			if rt.ServiceDeskID != "77" {
				t.Fatalf("unexpected serviceDeskId %q in dev request types: %+v", rt.ServiceDeskID, reqTypes)
			}
			switch rt.ID {
			case "382":
				found382 = true
			case "383":
				found383 = true
			}
		}
		if !found382 || !found383 {
			t.Fatalf("expected dev JSM request types 382 and 383 for SD 77, got %+v", reqTypes)
		}

		rtFields, err := integration.ListJSMRequestTypeFields(ctx, wired.integrationClient, cfgJSON, vc.SecretsJSON, "77", "383")
		if err != nil {
			t.Fatalf("ListJSMRequestTypeFields(77, 383): %v", err)
		}
		if !rtFields.HasSummary || !rtFields.HasDescription {
			t.Fatalf("expected summary and description visible on dev RT 383, got %+v", rtFields)
		}
		foundCategory := false
		for _, rf := range rtFields.RequiredFields {
			if rf.FieldID == "customfield_10217" && rf.Kind == integration.JSMFieldOption && !rf.Unsupported {
				foundCategory = true
				break
			}
		}
		if !foundCategory {
			t.Fatalf("expected required option field customfield_10217 on dev RT 383, got %+v", rtFields.RequiredFields)
		}
	})

	t.Run("jsm_delivery_and_synthetic_endpoints", func(t *testing.T) {
		jsmFields, err := integration.EncodeJSMFieldPayload(integration.JSMFieldPayload{
			Fields: []integration.JSMFieldEntry{
				{ID: "customfield_10217", Kind: string(integration.JSMFieldOption), Value: "10185"},
			},
		})
		if err != nil {
			t.Fatalf("EncodeJSMFieldPayload: %v", err)
		}
		params := map[string]string{
			"project_key":       "ITTEST",
			"service_desk_id":   "77",
			"request_type_id":   "383",
			"request_type_name": "Get IT help",
			"jsm_fields":        jsmFields,
		}
		if err := p.ValidateNodeParams(params); err != nil {
			t.Fatalf("jira ValidateNodeParams(JSM): %v", err)
		}

		payload := integration.DeliveryPayload{
			Email: integration.EmailContext{
				From:           "requester@example.com",
				FromName:       "Test Requester",
				Subject:        "Laptop keyboard stuck",
				BodyPreview:    "Need IT hardware replacement",
				Folder:         "IT Support",
				MatchedPath:    "n_and:b1 > n_jsm",
				WebLink:        "https://outlook.office.com/mail/id/dev-jsm-1",
				ReceivedAt:     time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
				WorkflowName:   "Dev Workflow",
				NodeTitle:      "Create JSM Request",
				DeliveryID:     "del_dev_n_jsm",
				ImmutableMsgID: "dev-jsm-1",
			},
			Node: integration.NodeConfig{
				NodeID:          "n_jsm",
				Title:           "Create JSM Request",
				TitleTemplate:   "IT Request: {{subject}}",
				MessageTemplate: "From {{from}}: {{body_preview}}",
				Params:          params,
			},
		}

		var (
			recMu             sync.Mutex
			calledJSMRequest  bool
			calledJiraIssue   bool
			recordedEndpoints []string
		)
		wired.integrationTransport.setObserver(func(method, path string) {
			recMu.Lock()
			defer recMu.Unlock()
			recordedEndpoints = append(recordedEndpoints, method+" "+path)
			if method == http.MethodPost && strings.HasSuffix(path, "/rest/servicedeskapi/request") {
				calledJSMRequest = true
			}
			if method == http.MethodPost && strings.HasSuffix(path, "/issue") {
				calledJiraIssue = true
			}
		})
		deliverRes, err := p.Deliver(ctx, wired.integrationClient, cfgJSON, vc.SecretsJSON, payload, 0)
		wired.integrationTransport.setObserver(nil)
		if err != nil {
			t.Fatalf("jira JSM Deliver: res=%+v err=%v", deliverRes, err)
		}
		const wantExternalURL = "https://dev-offline.atlassian.net/browse/ITTEST-101"
		if deliverRes.ExternalURL != wantExternalURL {
			t.Fatalf("jira JSM Deliver ExternalURL = %q, want %q", deliverRes.ExternalURL, wantExternalURL)
		}
		if !calledJSMRequest {
			t.Fatalf("expected JSM delivery to POST /rest/servicedeskapi/request, observed requests: %v", recordedEndpoints)
		}
		if calledJiraIssue {
			t.Fatalf("expected JSM delivery NOT to fall back to POST /issue, observed requests: %v", recordedEndpoints)
		}
		if metricProv, ok := p.(interface{ JSMDedupPutFailures() int64 }); ok {
			if failures := metricProv.JSMDedupPutFailures(); failures != 0 {
				t.Fatalf("expected 0 JSMDedupPutFailures in offline dev delivery, got %d", failures)
			}
		}

		var discovered struct {
			APIBaseURL string `json:"api_base_url"`
		}
		_ = json.Unmarshal(cfgJSON, &discovered)
		apiBase := discovered.APIBaseURL
		if apiBase == "" {
			apiBase = "https://dev-offline.atlassian.net/rest/api/3"
		}
		jsmBase := strings.TrimSuffix(apiBase, "/rest/api/3") + "/rest/servicedeskapi"

		postReq, err := http.NewRequestWithContext(ctx, http.MethodPost, jsmBase+"/request", bytes.NewReader([]byte(`{"isAdfRequest":true,"serviceDeskId":"77","requestTypeId":"383","requestFieldValues":{"summary":"test"}}`)))
		if err != nil {
			t.Fatal(err)
		}
		postResp, err := wired.integrationClient.Do(postReq)
		if err != nil {
			t.Fatalf("jsm synthetic POST /request Do: %v", err)
		}
		if postResp.StatusCode != http.StatusCreated {
			t.Fatalf("jsm synthetic POST /request status = %d, want %d (body=%q)", postResp.StatusCode, http.StatusCreated, string(postResp.Body))
		}
		var created struct {
			IssueKey string `json:"issueKey"`
		}
		if err := json.Unmarshal(postResp.Body, &created); err != nil || created.IssueKey != "ITTEST-101" {
			t.Fatalf("jsm synthetic POST /request body = %q, want issueKey ITTEST-101 (err=%v)", string(postResp.Body), err)
		}

		putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, apiBase+"/issue/ITTEST-101", bytes.NewReader([]byte(`{"update":{"labels":[{"add":"mc-dedup-test"}]}}`)))
		if err != nil {
			t.Fatal(err)
		}
		putResp, err := wired.integrationClient.Do(putReq)
		if err != nil {
			t.Fatalf("jsm synthetic PUT /issue/ITTEST-101 Do: %v", err)
		}
		if putResp.StatusCode != http.StatusNoContent {
			t.Fatalf("jsm synthetic PUT /issue/ITTEST-101 status = %d, want %d", putResp.StatusCode, http.StatusNoContent)
		}
	})
}

func TestWireAppDevPassesDedicatedCSRFSecret(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wireWithCSRF := func(csrfSecret string) *appWiring {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "csrf-wire.db")
		env := map[string]string{
			"ENV":            "development",
			"DEV_MODE":       "1",
			"BASE_URL":       "http://localhost:8080",
			"DB_PATH":        dbPath,
			"SESSION_SECRET": strings.Repeat("s", 32),
		}
		if csrfSecret != "" {
			env["CSRF_SECRET"] = csrfSecret
		}
		cfg, err := config.Load(func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		})
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		database, err := db.Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = database.Close() })
		wired, err := wireApp(ctx, cfg, database, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("wireApp: %v", err)
		}
		return wired
	}

	wFallback := wireWithCSRF("")
	wDedicated := wireWithCSRF(strings.Repeat("c", 32))

	sess := db.Session{TokenHash: []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")}
	if wFallback.sessions.CSRFToken(sess) == wDedicated.sessions.CSRFToken(sess) {
		t.Fatal("expected wireApp to pass CSRF_SECRET to SessionManager and produce distinct CSRF tokens")
	}
}
