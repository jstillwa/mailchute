package decider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/ir"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "tests", "fixtures", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func sampleBuckets() []ir.Bucket {
	return []ir.Bucket{
		{ID: "Invoices", Name: "Invoices", Description: "Bills, invoices, receipts, payment requests"},
		{ID: "Newsletters", Name: "Newsletters", Description: "Marketing, bulk mailings, subscriptions"},
		{ID: "People", Name: "People", Description: "Personal or direct human correspondence"},
	}
}

func sampleEmailState() EmailState {
	return EmailState{
		From:        "billing@vendor.example",
		Subject:     "Invoice INV-2026-0042 for November services",
		Received:    "2026-12-01T09:15:00Z",
		BodyPreview: "Hello, please find attached invoice INV-2026-0042 for $1,240.00 due in 30 days. Thank you for your business.",
	}
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestTypeSafeFixturesAndWireContract(t *testing.T) {
	liveResp := readFixture(t, "jev_live_response.json")
	var fixtureMap map[string]any
	if err := json.Unmarshal(liveResp, &fixtureMap); err != nil {
		t.Fatal(err)
	}

	var driftCalls [][2]string
	var callNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-jev-key" {
			t.Errorf("unexpected auth header %q", got)
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		questions := body["questions"].(map[string]any)
		for key, rawQ := range questions {
			q := rawQ.(map[string]any)
			switch key {
			case "is_automated":
				if q["type"] != "noul" {
					t.Errorf("expected noul type, got %v", q["type"])
				}
				crit := q["criteria"].(map[string]any)
				if _, ok := crit["true"]; !ok {
					t.Errorf("expected Jev noul criteria to contain 'true'")
				}
				if _, ok := crit["false"]; !ok {
					t.Errorf("expected Jev noul criteria to contain 'false'")
				}
				if _, bad := crit["true_description"]; bad {
					t.Errorf("Jev noul criteria must not contain true_description")
				}
			case "folder":
				if q["type"] != "choice" {
					t.Errorf("expected choice type, got %v", q["type"])
				}
			case "urgency":
				if q["type"] != "score" {
					t.Errorf("expected score type, got %v", q["type"])
				}
			}
		}

		// Simulate model drift on call 3 (jev-1.14.0 -> jev-1.15.0)
		respCopy := make(map[string]any, len(fixtureMap))
		for k, v := range fixtureMap {
			respCopy[k] = v
		}
		if callNum.Add(1) >= 4 {
			respCopy["model"] = "jev-1.15.0"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(respCopy)
	}))
	defer srv.Close()

	client, err := NewTypeSafeClient(TypeSafeConfig{
		APIKey:  "test-jev-key",
		BaseURL: srv.URL,
		Model:   "jev-latest",
		Sleep:   noSleep,
		OnModelDrift: func(oldModel, newModel string) {
			driftCalls = append(driftCalls, [2]string{oldModel, newModel})
		},
	})
	if err != nil {
		t.Fatalf("NewTypeSafeClient: %v", err)
	}

	ctx := context.Background()

	// 1. Choice
	choiceResp, err := client.Decide(ctx, Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Which folder should this email be filed in?",
			Buckets: sampleBuckets(),
		},
	})
	if err != nil {
		t.Fatalf("choice Decide: %v", err)
	}
	if choiceResp.BucketID != "Invoices" || choiceResp.Confidence != 1.0 {
		t.Fatalf("unexpected choice result: %+v", choiceResp)
	}
	if choiceResp.Model != "jev-1.14.0" || choiceResp.InputTokens != 593 || choiceResp.OutputTokens != 84 {
		t.Fatalf("unexpected metadata: %+v", choiceResp)
	}

	// 2. Noul (Yes/No) — verifies derived confidence = max(0.8, 0.2) = 0.8
	yesnoResp, err := client.Decide(ctx, Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:         "is_automated",
			Mode:        ir.ModeYesNo,
			Question:    "Automated sender?",
			YesCriteria: "Automated system",
			NoCriteria:  "Human sender",
		},
	})
	if err != nil {
		t.Fatalf("yesno Decide: %v", err)
	}
	if yesnoResp.Probability != 0.8 || yesnoResp.Confidence != 0.8 {
		t.Fatalf("unexpected yesno result: %+v", yesnoResp)
	}

	// 3. Score — 0-based score 1.01 maps to 1-based Rating 2
	levels := []string{
		"No action needed",
		"Low urgency, act within weeks",
		"Moderate, act within days",
		"High, act today",
		"Critical, act immediately",
	}
	scaleResp, err := client.Decide(ctx, Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:      "urgency",
			Mode:     ir.ModeScale,
			Question: "How urgent?",
			Levels:   levels,
		},
	})
	if err != nil {
		t.Fatalf("scale Decide: %v", err)
	}
	if scaleResp.Rating != 2 || scaleResp.Confidence != 0.99 {
		t.Fatalf("unexpected scale result: %+v", scaleResp)
	}

	// 4. Trigger drift jev-1.14.0 -> jev-1.15.0
	_, err = client.Decide(ctx, Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if err != nil {
		t.Fatalf("drift call Decide: %v", err)
	}

	if len(driftCalls) != 2 {
		t.Fatalf("expected 2 drift notifications, got %v", driftCalls)
	}
	if driftCalls[0] != [2]string{"jev-latest", "jev-1.14.0"} || driftCalls[1] != [2]string{"jev-1.14.0", "jev-1.15.0"} {
		t.Fatalf("unexpected drift transitions: %v", driftCalls)
	}
}

func TestGoogleFixturesAndWireContract(t *testing.T) {
	liveResp := readFixture(t, "gemini_decisions_live_response.json")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/decisions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("x-goog-api-key"); got != "test-gemini-key" {
			t.Errorf("unexpected x-goog-api-key %q", got)
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		// Input MUST be a JSON-encoded string, not a JSON object.
		inputStr, ok := body["input"].(string)
		if !ok || !strings.Contains(inputStr, "billing@vendor.example") {
			t.Fatalf("expected JSON-encoded string in 'input', got %T (%v)", body["input"], body["input"])
		}
		if _, hasState := body["state"]; hasState {
			t.Fatalf("Gemini Decisions request must not send 'state'")
		}

		questions := body["questions"].(map[string]any)
		for key, rawQ := range questions {
			if key == "is_automated" {
				crit := rawQ.(map[string]any)["criteria"].(map[string]any)
				if _, ok := crit["true_description"]; !ok {
					t.Errorf("expected true_description in Gemini noul criteria")
				}
				if _, ok := crit["false_description"]; !ok {
					t.Errorf("expected false_description in Gemini noul criteria")
				}
				if _, bad := crit["true"]; bad {
					t.Errorf("Gemini noul criteria must not use 'true'")
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(liveResp)
	}))
	defer srv.Close()

	client, err := NewGoogleClient(GoogleConfig{
		APIKey:  "test-gemini-key",
		BaseURL: srv.URL,
		Sleep:   noSleep,
	})
	if err != nil {
		t.Fatalf("NewGoogleClient: %v", err)
	}

	ctx := context.Background()
	choiceResp, err := client.Decide(ctx, Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if err != nil {
		t.Fatalf("Google choice Decide: %v", err)
	}
	if choiceResp.BucketID != "Invoices" || choiceResp.Model != DefaultGoogleModel || choiceResp.Provider != GoogleProviderName {
		t.Fatalf("unexpected Google choice response: %+v", choiceResp)
	}
	if choiceResp.InputTokens != 379 || choiceResp.OutputTokens != 0 {
		t.Fatalf("unexpected Google token usage: %+v", choiceResp)
	}

	yesnoResp, err := client.Decide(ctx, Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:         "is_automated",
			Mode:        ir.ModeYesNo,
			Question:    "Automated?",
			YesCriteria: "Automated system",
			NoCriteria:  "Human sender",
		},
	})
	if err != nil {
		t.Fatalf("Google yesno Decide: %v", err)
	}
	if yesnoResp.Probability < 0.82 || yesnoResp.Confidence < 0.82 {
		t.Fatalf("unexpected Google yesno response: %+v", yesnoResp)
	}

	scaleResp, err := client.Decide(ctx, Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:      "urgency",
			Mode:     ir.ModeScale,
			Question: "Urgency?",
			Levels:   []string{"0", "1", "2", "3", "4"},
		},
	})
	if err != nil {
		t.Fatalf("Google scale Decide: %v", err)
	}
	// score 1.34 rounds to index 1 -> 1-based Rating 2
	if scaleResp.Rating != 2 {
		t.Fatalf("expected Rating 2, got %+v", scaleResp)
	}
}

func TestGoogleOptionalUsageOmitted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"folder":{"type":"choice","choice":"Invoices","confidence":0.9,"probabilities":{"Invoices":0.9,"Newsletters":0.1}}}}`))
	}))
	defer srv.Close()

	client, err := NewGoogleClient(GoogleConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Decide(context.Background(), Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if err != nil {
		t.Fatalf("Decide without usage: %v", err)
	}
	if resp.InputTokens != 0 || resp.OutputTokens != 0 || resp.Model != DefaultGoogleModel {
		t.Fatalf("unexpected resp: %+v", resp)
	}
}

func TestRedirectRefusedPreventsCredentialLeak(t *testing.T) {
	var evilHit atomic.Bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer evil.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL, http.StatusFound)
	}))
	defer redirector.Close()

	googleClient, err := NewGoogleClient(GoogleConfig{APIKey: "secret-goog-key", BaseURL: redirector.URL, Sleep: noSleep})
	if err != nil {
		t.Fatal(err)
	}
	_, err = googleClient.Decide(context.Background(), Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("expected ErrRedirectRefused for Google, got %v", err)
	}

	tsClient, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "secret-ts-key", BaseURL: redirector.URL, Sleep: noSleep})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tsClient.Decide(context.Background(), Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("expected ErrRedirectRefused for TypeSafe, got %v", err)
	}
	if evilHit.Load() {
		t.Fatal("redirect target was contacted; credentials may have leaked")
	}
}

func TestHTTPSValidationRejectsNonLoopbackHTTP(t *testing.T) {
	if _, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: "http://api.typesafe.ai"}); !errors.Is(err, ErrUntrustedURL) {
		t.Fatalf("expected ErrUntrustedURL for non-loopback http, got %v", err)
	}
	if _, err := NewGoogleClient(GoogleConfig{APIKey: "k", BaseURL: "http://generativelanguage.googleapis.com"}); !errors.Is(err, ErrUntrustedURL) {
		t.Fatalf("expected ErrUntrustedURL for non-loopback http, got %v", err)
	}
	if _, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: "https://user:pass@api.typesafe.ai"}); !errors.Is(err, ErrUntrustedURL) {
		t.Fatalf("expected ErrUntrustedURL for userinfo, got %v", err)
	}
}

func TestTypeSafe422ScrubbingNeverEchoesRequestBody(t *testing.T) {
	secretPayload := "CONFIDENTIAL_BODY_TOKEN_991122"
	echo422 := `{"detail":[{"type":"missing","loc":["body","questions"],"msg":"Field required","input":"{\"state\":{\"body_preview\":\"CONFIDENTIAL_BODY_TOKEN_991122\"}}"}]}`
	fixture422 := readFixture(t, "jev_422_error.json")

	for name, body := range map[string]string{
		"fixture": string(fixture422),
		"echo":    echo422,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("x-typesafe-request-id", "req_test_422")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			client, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Decide(context.Background(), Request{
				Email: EmailState{From: "a@b.c", Subject: "s", BodyPreview: secretPayload},
				Question: Question{
					Key:     "folder",
					Mode:    ir.ModeChoice,
					Title:   "Folder?",
					Buckets: sampleBuckets(),
				},
			})
			if !errors.Is(err, ErrBadRequest) {
				t.Fatalf("expected ErrBadRequest, got %v", err)
			}
			msg := err.Error()
			if strings.Contains(msg, secretPayload) || strings.Contains(msg, "Which folder?") {
				t.Fatalf("error leaked echoed input: %q", msg)
			}
			if !strings.Contains(msg, "req_test_422") || !strings.Contains(msg, "type=missing") {
				t.Fatalf("expected scrubbed metadata in error, got %q", msg)
			}
		})
	}
}

func TestGoogleSafetyBlocksAndErrors(t *testing.T) {
	fixture400 := readFixture(t, "gemini_decisions_400_error.json")

	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{
			name:    "http 200 empty answers with prompt_feedback block_reason",
			status:  http.StatusOK,
			body:    `{"answers":{},"prompt_feedback":{"block_reason":"SAFETY"}}`,
			wantErr: ErrSafetyBlocked,
		},
		{
			name:    "http 400 safety block",
			status:  http.StatusBadRequest,
			body:    `{"error":{"code":"safety","message":"Input was blocked by safety filter"}}`,
			wantErr: ErrSafetyBlocked,
		},
		{
			name:    "http 400 fixture invalid_request",
			status:  http.StatusBadRequest,
			body:    string(fixture400),
			wantErr: ErrBadRequest,
		},
		{
			name:    "http 400 google platform integer code invalid api key",
			status:  http.StatusBadRequest,
			body:    `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"reason":"API_KEY_INVALID"}]}}`,
			wantErr: ErrAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client, err := NewGoogleClient(GoogleConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Decide(context.Background(), Request{
				Email: sampleEmailState(),
				Question: Question{
					Key:     "folder",
					Mode:    ir.ModeChoice,
					Title:   "Folder?",
					Buckets: sampleBuckets(),
				},
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if attempts.Load() != 1 {
				t.Fatalf("expected non-retriable single attempt, got %d", attempts.Load())
			}
		})
	}
}

func TestRetriesOn429And529WithRetryAfter(t *testing.T) {
	liveResp := readFixture(t, "jev_live_response.json")
	fixedNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	t.Run("recovers after 429 and 529", func(t *testing.T) {
		var attempts atomic.Int32
		var recordedDelays []time.Duration

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			switch n {
			case 1:
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				w.Header().Set("Retry-After", fixedNow.Add(3*time.Second).Format(http.TimeFormat))
				w.WriteHeader(529)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(liveResp)
			}
		}))
		defer srv.Close()

		client, err := NewTypeSafeClient(TypeSafeConfig{
			APIKey:  "k",
			BaseURL: srv.URL,
			Now:     func() time.Time { return fixedNow },
			Sleep: func(_ context.Context, d time.Duration) error {
				recordedDelays = append(recordedDelays, d)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		resp, err := client.Decide(context.Background(), Request{
			Email: sampleEmailState(),
			Question: Question{
				Key:     "folder",
				Mode:    ir.ModeChoice,
				Title:   "Folder?",
				Buckets: sampleBuckets(),
			},
		})
		if err != nil {
			t.Fatalf("expected recovery after retries, got %v", err)
		}
		if resp.BucketID != "Invoices" {
			t.Fatalf("unexpected bucket %q", resp.BucketID)
		}
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 attempts, got %d", attempts.Load())
		}
		if len(recordedDelays) != 2 || recordedDelays[0] < 2*time.Second || recordedDelays[1] < 3*time.Second {
			t.Fatalf("expected Retry-After delays (>=2s, >=3s), got %v", recordedDelays)
		}
	})

	t.Run("exhausts 4 attempts on persistent 429", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		client, err := NewGoogleClient(GoogleConfig{
			APIKey:  "k",
			BaseURL: srv.URL,
			Sleep:   noSleep,
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = client.Decide(context.Background(), Request{
			Email: sampleEmailState(),
			Question: Question{
				Key:     "folder",
				Mode:    ir.ModeChoice,
				Title:   "Folder?",
				Buckets: sampleBuckets(),
			},
		})
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("expected ErrRateLimited, got %v", err)
		}
		if attempts.Load() != DefaultMaxAttempts {
			t.Fatalf("expected %d attempts, got %d", DefaultMaxAttempts, attempts.Load())
		}
	})
}

func TestResponseCapOver1MiB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, MaxResponseBytes+128)
		for i := range chunk {
			chunk[i] = 'a'
		}
		_, _ = w.Write(chunk)
	}))
	defer srv.Close()

	client, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Decide(context.Background(), Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if !errors.Is(err, ErrTransient) {
		t.Fatalf("expected ErrTransient for >1MiB response, got %v", err)
	}
}

func TestInvalidBucketFallsBackToOther(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"jev-1.14.0",
			"answers":{
				"folder":{
					"type":"choice",
					"choice":"HallucinatedBucket",
					"confidence":0.95,
					"probabilities":{"Invoices":0.3,"HallucinatedBucket":0.95,"Newsletters":0.1}
				}
			}
		}`))
	}))
	defer srv.Close()

	client, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Decide(context.Background(), Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if err != nil {
		t.Fatalf("expected fallback instead of error, got %v", err)
	}
	if resp.BucketID != ir.BranchOther || resp.Confidence != 0 {
		t.Fatalf("expected other/0 fallback, got %+v", resp)
	}
	if _, leaked := resp.Probabilities["HallucinatedBucket"]; leaked {
		t.Fatalf("expected unknown bucket probability to be stripped, got %v", resp.Probabilities)
	}
}

func TestStormLimiterAndToEngineFuncIntegration(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	limiter := NewStormLimiter(2, func() time.Time { return now })

	if !limiter.Allow("user-a") || !limiter.Allow("user-a") {
		t.Fatal("first two calls for user-a should pass")
	}
	if limiter.Allow("user-a") {
		t.Fatal("third call for user-a within same hour should be capped")
	}
	if !limiter.Allow("user-b") {
		t.Fatal("user-b must be isolated from user-a")
	}
	if limiter.Allow("") {
		t.Fatal("empty userID must be rejected")
	}

	now = now.Add(61 * time.Minute)
	if !limiter.Allow("user-a") {
		t.Fatal("user-a should reset after 1 hour")
	}

	// Integration with engine.Trace using boss_jev template
	w, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatalf("Template(boss_jev): %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		questions := body["questions"].(map[string]any)
		w.Header().Set("Content-Type", "application/json")

		if _, ok := questions["n_dec_main"]; ok {
			_, _ = w.Write([]byte(`{
				"model":"jev-1.14.0",
				"answers":{
					"n_dec_main":{
						"type":"choice",
						"choice":"b_receipts",
						"confidence":0.94,
						"probabilities":{"b_receipts":0.94,"b_quotes":0.03,"b_news":0.02,"other":0.01}
					}
				},
				"usage":{"input_tokens":120,"output_tokens":12}
			}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	client, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
	if err != nil {
		t.Fatal(err)
	}

	engLimiter := NewStormLimiter(1, func() time.Time { return now })
	decideFn := ToEngineFunc(client, "user-eng", engLimiter)

	res, err := engine.Trace(context.Background(), w, engine.Email{
		FromAddress: "billing@vendor.example",
		Subject:     "Paid invoice #100",
		Body:        "Thank you for your payment.",
		ReceivedAt:  now,
	}, engine.Deps{
		Now:    now,
		Decide: decideFn,
	})
	if err != nil {
		t.Fatalf("engine.Trace: %v", err)
	}
	if res.Effects.Folder != "Receipts & Bills" {
		t.Fatalf("expected Receipts & Bills, got %q", res.Effects.Folder)
	}
	if res.Usage.Provider != TypeSafeProviderName || res.Usage.Model != "jev-1.14.0" || res.Usage.InputTokens != 120 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}

	// Second call hits per-user storm cap of 1/hr and wraps ErrStormCap
	_, err = engine.Trace(context.Background(), w, engine.Email{
		FromAddress: "billing@vendor.example",
		Subject:     "Paid invoice #101",
		Body:        "Another invoice.",
		ReceivedAt:  now,
	}, engine.Deps{
		Now:    now,
		Decide: decideFn,
	})
	if !errors.Is(err, ErrStormCap) {
		t.Fatalf("expected ErrStormCap, got %v", err)
	}
}

func TestNoulValidationMissingNullWrongTypeAndZero(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr error
		wantVal float64
	}{
		{
			name:    "missing noul field",
			body:    `{"model":"jev-1.14.0","answers":{"is_automated":{"type":"noul"}}}`,
			wantErr: ErrBadRequest,
		},
		{
			name:    "null noul field",
			body:    `{"model":"jev-1.14.0","answers":{"is_automated":{"type":"noul","noul":null}}}`,
			wantErr: ErrBadRequest,
		},
		{
			name:    "wrong type string noul field",
			body:    `{"model":"jev-1.14.0","answers":{"is_automated":{"type":"noul","noul":"no"}}}`,
			wantErr: ErrBadRequest,
		},
		{
			name:    "explicit 0.0 noul field",
			body:    `{"model":"jev-1.14.0","answers":{"is_automated":{"type":"noul","noul":0.0}}}`,
			wantErr: nil,
			wantVal: 0.0,
		},
	}

	req := Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:         "is_automated",
			Mode:        ir.ModeYesNo,
			Question:    "Automated?",
			YesCriteria: "Yes",
			NoCriteria:  "No",
		},
	}

	for _, tc := range cases {
		t.Run("typesafe/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Decide(context.Background(), req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.Probability != tc.wantVal || resp.Confidence != 1.0 {
				t.Fatalf("unexpected resp: %+v", resp)
			}
		})

		t.Run("google/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewGoogleClient(GoogleConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Decide(context.Background(), req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.Probability != tc.wantVal || resp.Confidence != 1.0 {
				t.Fatalf("unexpected resp: %+v", resp)
			}
		})
	}
}

func TestParseRetryAfterGuardsAgainstDurationOverflow(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	for _, raw := range []string{"10000000000", "9223372037", "99999999999999999999999"} {
		d, ok := parseRetryAfter(raw, now)
		if !ok || d <= 0 {
			t.Fatalf("parseRetryAfter(%q) = (%v, %v), want positive duration", raw, d, ok)
		}
	}
	if d, ok := parseRetryAfter("-99999999999999999999999", now); !ok || d != 0 {
		t.Fatalf("negative huge Retry-After = (%v, %v), want (0, true)", d, ok)
	}

	var recorded []time.Duration
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "10000000000")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"detail":"rate limited"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"folder":{"type":"choice","choice":"Invoices","confidence":0.95}}}`))
	}))
	defer srv.Close()

	c, err := NewTypeSafeClient(TypeSafeConfig{
		APIKey:         "k",
		BaseURL:        srv.URL,
		BaseRetryDelay: 100 * time.Millisecond,
		MaxRetryDelay:  5 * time.Second,
		Now:            func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			recorded = append(recorded, d)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := c.Decide(context.Background(), Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	})
	if err != nil || resp.BucketID != "Invoices" {
		t.Fatalf("Decide = (%+v, %v), want Invoices", resp, err)
	}
	if len(recorded) != 1 || recorded[0] != 5*time.Second {
		t.Fatalf("expected huge Retry-After clamped to MaxRetryDelay (5s), got %v", recorded)
	}
}

func TestGoogleSafetyBlockWithNullAnswerAndStatusPrecedence(t *testing.T) {
	req := Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:     "folder",
			Mode:    ir.ModeChoice,
			Title:   "Folder?",
			Buckets: sampleBuckets(),
		},
	}

	cases := []struct {
		name      string
		status    int
		body      string
		wantErr   error
		wantCalls int32
	}{
		{
			name:      "http 200 null answer with prompt_feedback block_reason",
			status:    http.StatusOK,
			body:      `{"prompt_feedback":{"block_reason":"SAFETY"},"answers":{"folder":null}}`,
			wantErr:   ErrSafetyBlocked,
			wantCalls: 1,
		},
		{
			name:      "http 200 null answer without block_reason",
			status:    http.StatusOK,
			body:      `{"answers":{"folder":null}}`,
			wantErr:   ErrTransient,
			wantCalls: 1,
		},
		{
			name:      "http 401 with blocked text stays ErrAuth",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"status":"UNAUTHENTICATED","message":"Access blocked due to invalid credentials"}}`,
			wantErr:   ErrAuth,
			wantCalls: 1,
		},
		{
			name:      "http 403 API key restriction blocked stays ErrAuth",
			status:    http.StatusForbidden,
			body:      `{"error":{"status":"PERMISSION_DENIED","message":"Requests to this API are blocked."}}`,
			wantErr:   ErrAuth,
			wantCalls: 1,
		},
		{
			name:      "http 429 with blocked text stays ErrRateLimited and retries",
			status:    http.StatusTooManyRequests,
			body:      `{"error":{"status":"RESOURCE_EXHAUSTED","message":"Requests temporarily blocked due to quota"}}`,
			wantErr:   ErrRateLimited,
			wantCalls: 2,
		},
		{
			name:      "http 400 safety block remains ErrSafetyBlocked",
			status:    http.StatusBadRequest,
			body:      `{"error":{"code":"safety","message":"Input was blocked by safety filter"}}`,
			wantErr:   ErrSafetyBlocked,
			wantCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewGoogleClient(GoogleConfig{
				APIKey:      "k",
				BaseURL:     srv.URL,
				MaxAttempts: 2,
				Sleep:       noSleep,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Decide(context.Background(), req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Decide err = %v, want %v", err, tc.wantErr)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("HTTP attempts = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestScaleValidationWrongTypeAndAllZeroProbabilities(t *testing.T) {
	req := Request{
		Email: sampleEmailState(),
		Question: Question{
			Key:      "urgency",
			Mode:     ir.ModeScale,
			Question: "How urgent?",
			Levels:   []string{"Low", "Medium", "High"},
		},
	}

	cases := []struct {
		name       string
		body       string
		wantErr    error
		wantRating int
	}{
		{
			name:    "wrong type choice rejected",
			body:    `{"model":"jev-1.14.0","answers":{"urgency":{"type":"choice","score":1.0,"confidence":0.9}}}`,
			wantErr: ErrBadRequest,
		},
		{
			name:    "wrong type noul rejected",
			body:    `{"model":"jev-1.14.0","answers":{"urgency":{"type":"noul","probabilities":{"0":0.1,"1":0.9}}}}`,
			wantErr: ErrBadRequest,
		},
		{
			name:    "all-zero probabilities rejected",
			body:    `{"model":"jev-1.14.0","answers":{"urgency":{"type":"score","probabilities":{"0":0.0,"1":0.0,"2":0.0}}}}`,
			wantErr: ErrTransient,
		},
		{
			name:       "positive probability distribution accepted",
			body:       `{"model":"jev-1.14.0","answers":{"urgency":{"type":"score","probabilities":{"0":0.0,"1":0.2,"2":0.8},"confidence":0.8}}}`,
			wantRating: 3,
		},
	}

	for _, tc := range cases {
		t.Run("typesafe/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Decide(context.Background(), req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got resp=%+v err=%v", tc.wantErr, resp, err)
				}
				return
			}
			if err != nil || resp.Rating != tc.wantRating {
				t.Fatalf("expected rating %d, got resp=%+v err=%v", tc.wantRating, resp, err)
			}
		})

		t.Run("google/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewGoogleClient(GoogleConfig{APIKey: "k", BaseURL: srv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Decide(context.Background(), req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got resp=%+v err=%v", tc.wantErr, resp, err)
				}
				return
			}
			if err != nil || resp.Rating != tc.wantRating {
				t.Fatalf("expected rating %d, got resp=%+v err=%v", tc.wantRating, resp, err)
			}
		})
	}
}

func TestChoiceModeUsesQuestionPromptOverTitle(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		title    string
		question string
		want     string
	}{
		{
			name:     "prefers_explicit_question_over_title",
			title:    "Sort Incoming Mail",
			question: "Classify this message strictly by vendor billing intent.",
			want:     "Classify this message strictly by vendor billing intent.",
		},
		{
			name:     "falls_back_to_title_when_question_empty",
			title:    "Sort Incoming Mail",
			question: "   ",
			want:     "Sort Incoming Mail",
		},
		{
			name:     "falls_back_to_default_when_both_empty",
			title:    "",
			question: "",
			want:     "Which folder should this email be filed in?",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := Question{
				Key:      "folder",
				Mode:     ir.ModeChoice,
				Title:    tc.title,
				Question: tc.question,
				Buckets:  sampleBuckets(),
			}

			jevQ, err := buildJevQuestion(q)
			if err != nil {
				t.Fatalf("buildJevQuestion: %v", err)
			}
			if jevQ.Instructions != tc.want {
				t.Fatalf("buildJevQuestion instructions = %q, want %q", jevQ.Instructions, tc.want)
			}

			gemQ, err := buildGeminiQuestion(q)
			if err != nil {
				t.Fatalf("buildGeminiQuestion: %v", err)
			}
			if gemQ.Instructions != tc.want {
				t.Fatalf("buildGeminiQuestion instructions = %q, want %q", gemQ.Instructions, tc.want)
			}

			var observedTypeSafe string
			tsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Questions map[string]struct {
						Instructions string `json:"instructions"`
					} `json:"questions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode typesafe request: %v", err)
				}
				observedTypeSafe = body.Questions["folder"].Instructions
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"folder":{"type":"choice","choice":"Invoices","confidence":0.95,"probabilities":{"Invoices":0.95}}}}`))
			}))
			defer tsSrv.Close()

			tsClient, err := NewTypeSafeClient(TypeSafeConfig{APIKey: "k", BaseURL: tsSrv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatalf("NewTypeSafeClient: %v", err)
			}
			if _, err := tsClient.Decide(context.Background(), Request{Email: sampleEmailState(), Question: q}); err != nil {
				t.Fatalf("TypeSafeClient.Decide: %v", err)
			}
			if observedTypeSafe != tc.want {
				t.Fatalf("TypeSafe wire instructions = %q, want %q", observedTypeSafe, tc.want)
			}

			var observedGoogle string
			gSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Questions map[string]struct {
						Instructions string `json:"instructions"`
					} `json:"questions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode google request: %v", err)
				}
				observedGoogle = body.Questions["folder"].Instructions
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{"folder":{"type":"choice","choice":"Invoices","confidence":0.95,"probabilities":{"Invoices":0.95}}}}`))
			}))
			defer gSrv.Close()

			gClient, err := NewGoogleClient(GoogleConfig{APIKey: "k", BaseURL: gSrv.URL, Sleep: noSleep})
			if err != nil {
				t.Fatalf("NewGoogleClient: %v", err)
			}
			if _, err := gClient.Decide(context.Background(), Request{Email: sampleEmailState(), Question: q}); err != nil {
				t.Fatalf("GoogleClient.Decide: %v", err)
			}
			if observedGoogle != tc.want {
				t.Fatalf("Google wire instructions = %q, want %q", observedGoogle, tc.want)
			}
		})
	}
}
