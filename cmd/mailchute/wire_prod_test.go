//go:build !devmode

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/integration"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNewSlackCanaryHaltNotifier(t *testing.T) {
	t.Parallel()

	const (
		secretToken = "T000/B000/super-secret-slack-token-xyz"
		webhookURL  = "https://hooks.slack.com/services/" + secretToken
	)

	t.Run("nil_when_unset_or_missing_client", func(t *testing.T) {
		client := integration.NewSafeHTTPClient(integration.SafeClientConfig{})
		if fn := newSlackCanaryHaltNotifier("", client, nil); fn != nil {
			t.Fatal("expected nil notifier for empty webhook URL")
		}
		if fn := newSlackCanaryHaltNotifier("   ", client, nil); fn != nil {
			t.Fatal("expected nil notifier for whitespace webhook URL")
		}
		if fn := newSlackCanaryHaltNotifier(webhookURL, nil, nil); fn != nil {
			t.Fatal("expected nil notifier for nil client")
		}
	})

	t.Run("posts_json_alert_with_5s_deadline", func(t *testing.T) {
		var (
			gotMethod      string
			gotURL         string
			gotContentType string
			gotBody        []byte
			gotDeadline    time.Time
			hasDeadline    bool
		)
		client := integration.NewSafeHTTPClient(integration.SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				gotMethod = req.Method
				gotURL = req.URL.String()
				gotContentType = req.Header.Get("Content-Type")
				gotDeadline, hasDeadline = req.Context().Deadline()
				var err error
				gotBody, err = io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("ok")),
					Request:    req,
				}, nil
			}),
		})

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		notify := newSlackCanaryHaltNotifier(webhookURL, client, logger)
		if notify == nil {
			t.Fatal("expected non-nil notifier")
		}

		before := time.Now()
		notify(context.Background(), `canary "out-of-scope" returned 200`)

		if gotMethod != http.MethodPost {
			t.Fatalf("method = %q, want POST", gotMethod)
		}
		if gotURL != webhookURL {
			t.Fatalf("url = %q, want %q", gotURL, webhookURL)
		}
		if gotContentType != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", gotContentType)
		}
		if !hasDeadline {
			t.Fatal("expected 5s deadline on Slack alert request context")
		}
		remaining := gotDeadline.Sub(before)
		if remaining <= 0 || remaining > slackAlertTimeout+time.Second {
			t.Fatalf("deadline delta = %v, want <= %v", remaining, slackAlertTimeout)
		}

		var payload struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(gotBody, &payload); err != nil {
			t.Fatalf("invalid JSON payload %q: %v", string(gotBody), err)
		}
		const wantText = `Mailchute RBAC canary halt latched: canary "out-of-scope" returned 200`
		if payload.Text != wantText {
			t.Fatalf("payload.text = %q, want %q", payload.Text, wantText)
		}
		if logBuf.Len() != 0 {
			t.Fatalf("expected no warning logs on 200 OK, got: %s", logBuf.String())
		}
	})

	t.Run("logs_warning_without_leaking_webhook_on_transport_error", func(t *testing.T) {
		client := integration.NewSafeHTTPClient(integration.SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("dial failure to " + req.URL.String())
			}),
		})

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		notify := newSlackCanaryHaltNotifier(webhookURL, client, logger)
		notify(context.Background(), "canary probe failed")

		logged := logBuf.String()
		if !strings.Contains(logged, "slack canary alert send failed") {
			t.Fatalf("expected warning log on transport failure, got: %s", logged)
		}
		if strings.Contains(logged, secretToken) {
			t.Fatalf("warning log leaked Slack webhook token: %s", logged)
		}
	})

	t.Run("logs_warning_without_leaking_webhook_on_non_2xx", func(t *testing.T) {
		client := integration.NewSafeHTTPClient(integration.SafeClientConfig{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("internal error")),
					Request:    req,
				}, nil
			}),
		})

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		notify := newSlackCanaryHaltNotifier(webhookURL, client, logger)
		notify(context.Background(), "canary probe failed")

		logged := logBuf.String()
		if !strings.Contains(logged, "slack canary alert rejected") || !strings.Contains(logged, `"status":500`) {
			t.Fatalf("expected status 500 warning log, got: %s", logged)
		}
		if strings.Contains(logged, secretToken) {
			t.Fatalf("warning log leaked Slack webhook token: %s", logged)
		}
	})
}
