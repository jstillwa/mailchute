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
