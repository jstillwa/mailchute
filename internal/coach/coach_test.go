package coach

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/ir"
)

func TestBifrostURLValidationAndRedirectRefusal(t *testing.T) {
	t.Parallel()

	// Non-loopback http:// must be rejected.
	if _, err := NewBifrost(BifrostConfig{
		BaseURL: "http://llm.example.com",
		APIKey:  "secret-key",
	}); !errors.Is(err, ErrUntrustedURL) {
		t.Fatalf("expected ErrUntrustedURL for non-loopback http, got %v", err)
	}

	// Userinfo / query / fragment must be rejected.
	for _, bad := range []string{
		"https://user:pass@llm.example.com",
		"https://llm.example.com?foo=bar",
		"https://llm.example.com#frag",
		"https://llm.example.com/../secret",
	} {
		if _, err := NewBifrost(BifrostConfig{
			BaseURL: bad,
			APIKey:  "secret-key",
		}); !errors.Is(err, ErrUntrustedURL) {
			t.Fatalf("expected ErrUntrustedURL for %q, got %v", bad, err)
		}
	}

	// Redirect refusal: 302 must not be followed.
	redirectHit := false
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer redirSrv.Close()

	b, err := NewBifrost(BifrostConfig{
		BaseURL: redirSrv.URL,
		APIKey:  "secret-key",
	})
	if err != nil {
		t.Fatalf("NewBifrost: %v", err)
	}

	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main"); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("expected ErrRedirectRefused, got %v", err)
	}
	if redirectHit {
		t.Fatal("redirect target was contacted; CheckRedirect failed to refuse redirect")
	}
}

func TestBifrostImproveNodeValidAndStrictGates(t *testing.T) {
	t.Parallel()

	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	origNode := wf.Nodes["n_dec_main"].Clone()

	t.Run("valid improvement sends only single decider node", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer bifrost-secret" {
				t.Errorf("unexpected auth header %q", got)
			}

			var req chatCompletionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode request: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if req.Model != "anthropic/claude-sonnet-5-5" {
				t.Errorf("model = %q", req.Model)
			}
			if len(req.Messages) != 2 {
				t.Errorf("expected 2 messages, got %d", len(req.Messages))
				http.Error(w, "bad messages", http.StatusBadRequest)
				return
			}
			userJSON := req.Messages[1].Content
			if strings.Contains(userJSON, "n_boss") || strings.Contains(userJSON, "ir_version") {
				t.Errorf("ImproveNode must send ONLY the single decider node, got %s", userJSON)
				http.Error(w, "unexpected workflow payload", http.StatusBadRequest)
				return
			}
			var sent ir.Node
			if err := json.Unmarshal([]byte(userJSON), &sent); err != nil {
				t.Errorf("sent node JSON invalid: %v", err)
				http.Error(w, "invalid node json", http.StatusBadRequest)
				return
			}
			if sent.ID != "n_dec_main" || sent.Type != ir.TypeDecider {
				t.Errorf("unexpected sent node: %+v", sent)
				http.Error(w, "unexpected node", http.StatusBadRequest)
				return
			}

			improved := origNode.Clone()
			improved.Decider.Buckets[0].NotHere = "Pre-purchase hardware quotes or estimates."
			payload, _ := json.Marshal(map[string]any{
				"improved_node": improved,
				"notes":         []string{"Sharpened Receipts vs Quotes boundary."},
			})

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": string(payload)}},
				},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{
			BaseURL: srv.URL,
			APIKey:  "bifrost-secret",
			Model:   "anthropic/claude-sonnet-5-5",
		})
		if err != nil {
			t.Fatal(err)
		}

		prop, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main")
		if err != nil {
			t.Fatalf("ImproveNode: %v", err)
		}
		if prop.Before == nil || prop.After == nil {
			t.Fatalf("expected Before and After nodes, got %+v", prop)
		}
		if prop.After.Decider.Buckets[0].NotHere != "Pre-purchase hardware quotes or estimates." {
			t.Fatalf("unexpected After: %+v", prop.After.Decider.Buckets[0])
		}
		if len(prop.Notes) != 1 {
			t.Fatalf("unexpected Notes: %v", prop.Notes)
		}
	})

	t.Run("rejects node type change", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			content := `{"improved_node":{"id":"n_dec_main","type":"rule","title":"Hijacked","field":"from","value":"x@y.com","yes_next_id":null,"no_next_id":null},"notes":["changed type"]}`
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": content}}},
			})
		}))
		defer srv.Close()

		b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		_, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main")
		if !errors.Is(err, ErrBadProposal) {
			t.Fatalf("expected ErrBadProposal on type change, got %v", err)
		}
	})

	t.Run("rejects unknown fields in wrapper and node", func(t *testing.T) {
		validNodeBytes, err := json.Marshal(origNode)
		if err != nil {
			t.Fatal(err)
		}
		var nodeMap map[string]any
		if err := json.Unmarshal(validNodeBytes, &nodeMap); err != nil {
			t.Fatal(err)
		}
		nodeMap["sneaky"] = "field"
		nodeWithUnknownBytes, err := json.Marshal(map[string]any{
			"improved_node": nodeMap,
			"notes":         []string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		wrapperWithUnknownBytes, err := json.Marshal(map[string]any{
			"improved_node": json.RawMessage(validNodeBytes),
			"notes":         []string{},
			"extra":         123,
		})
		if err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name    string
			content string
		}{
			{"wrapper_unknown_field", string(wrapperWithUnknownBytes)},
			{"node_unknown_field", string(nodeWithUnknownBytes)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"choices": []map[string]any{{"message": map[string]any{"content": tc.content}}},
					})
				}))
				defer srv.Close()

				b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
				_, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main")
				if !errors.Is(err, ErrBadProposal) || !strings.Contains(err.Error(), "unknown field") {
					t.Fatalf("expected ErrBadProposal mentioning unknown field, got %v", err)
				}
			})
		}
	})

	t.Run("enforces ir.Validate gate", func(t *testing.T) {
		// Passes strict JSON decoding, type/mode/ID checks, and bucket count/ID
		// matching, then fails specifically inside ir.Validate(candidate) because
		// a merged bucket description is blank.
		bad := origNode.Clone()
		bad.Decider.Buckets[0].Description = ""
		contentBytes, _ := json.Marshal(map[string]any{
			"improved_node": bad,
			"notes":         []string{"broke invariants"},
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(contentBytes)}}},
			})
		}))
		defer srv.Close()

		b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		_, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main")
		if !errors.Is(err, ErrBadProposal) || !strings.Contains(err.Error(), "ir: invalid workflow") || !strings.Contains(err.Error(), "description") {
			t.Fatalf("expected ErrBadProposal from ir.Validate gate on empty description, got %v", err)
		}
	})

	t.Run("preserves branch pointers when coach tries to rewire", func(t *testing.T) {
		tampered := origNode.Clone()
		tampered.Decider.OtherNextID = "n_act_boss"
		tampered.Decider.Buckets[0].NextID = "n_act_news"
		tampered.Decider.Buckets[0].Description = "Updated concrete receipts description."
		contentBytes, _ := json.Marshal(map[string]any{
			"improved_node": tampered,
			"notes":         []string{"Updated wording."},
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(contentBytes)}}},
			})
		}))
		defer srv.Close()

		b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		prop, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main")
		if err != nil {
			t.Fatalf("ImproveNode failed: %v", err)
		}
		if prop.After.Decider.OtherNextID != origNode.Decider.OtherNextID {
			t.Fatalf("OtherNextID was rewired: got %q, want %q", prop.After.Decider.OtherNextID, origNode.Decider.OtherNextID)
		}
		if prop.After.Decider.Buckets[0].NextID != origNode.Decider.Buckets[0].NextID {
			t.Fatalf("bucket NextID was rewired: got %q, want %q", prop.After.Decider.Buckets[0].NextID, origNode.Decider.Buckets[0].NextID)
		}
		if prop.After.Decider.Buckets[0].Description != "Updated concrete receipts description." {
			t.Fatalf("expected wording update preserved, got %q", prop.After.Decider.Buckets[0].Description)
		}
	})

	t.Run("rejects non-decider and missing node", func(t *testing.T) {
		b, _ := NewBifrost(BifrostConfig{BaseURL: "https://llm.example.com", APIKey: "k"})
		if _, err := b.ImproveNode(context.Background(), "u1", wf, "n_boss"); !errors.Is(err, ErrNotDecider) {
			t.Fatalf("expected ErrNotDecider, got %v", err)
		}
		if _, err := b.ImproveNode(context.Background(), "u1", wf, "does_not_exist"); !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("expected ErrNodeNotFound, got %v", err)
		}
	})
}

func TestBifrostGenerateSampleDeckCapAndSanitization(t *testing.T) {
	t.Parallel()

	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// Verify Draft IR JSON was sent.
		parsedWF, err := ir.Parse([]byte(req.Messages[1].Content))
		if err != nil || parsedWF.RootID != "n_boss" {
			t.Errorf("expected valid Draft IR in user prompt, got err=%v", err)
			http.Error(w, "bad ir", http.StatusBadRequest)
			return
		}

		// Return 15 emails with over-long body/subject to verify 12-email cap and length caps.
		emails := make([]SampleEmail, 15)
		for i := range emails {
			emails[i] = SampleEmail{
				ID:          "",
				FromName:    strings.Repeat("N", 300),
				FromEmail:   "test@example.com",
				Subject:     "Subj\n" + strings.Repeat("S", 300),
				Body:        strings.Repeat("B", 3000),
				PathLabel:   "Boss: No -> Receipts",
				ExpectedBin: "Receipts & Bills",
			}
		}
		content, _ := json.Marshal(map[string]any{"emails": emails})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
		})
	}))
	defer srv.Close()

	b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}

	deck, err := b.GenerateSampleDeck(context.Background(), "u1", wf)
	if err != nil {
		t.Fatalf("GenerateSampleDeck: %v", err)
	}
	if len(deck) != MaxSampleEmails {
		t.Fatalf("expected deck capped at %d, got %d", MaxSampleEmails, len(deck))
	}
	for i, em := range deck {
		if em.ID == "" {
			t.Fatalf("email %d missing generated ID", i)
		}
		if len(em.FromName) > MaxSampleNameRunes {
			t.Fatalf("email %d FromName exceeded cap: %d", i, len(em.FromName))
		}
		if strings.ContainsAny(em.Subject, "\r\n") || len(em.Subject) > MaxSampleSubjectRunes {
			t.Fatalf("email %d Subject not sanitized/capped", i)
		}
		if len(em.Body) > MaxSampleBodyRunes {
			t.Fatalf("email %d Body exceeded cap: %d", i, len(em.Body))
		}
	}
}

func TestBifrostSingleFlightLockAndResponseLimit(t *testing.T) {
	t.Parallel()

	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	origNode := wf.Nodes["n_dec_main"].Clone()

	started := make(chan struct{}, 1)
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		content, _ := json.Marshal(map[string]any{
			"improved_node": origNode,
			"notes":         []string{"ok"},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
		})
	}))
	defer srv.Close()

	b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	var firstErr error
	go func() {
		defer wg.Done()
		_, firstErr = b.ImproveNode(context.Background(), "alice", wf, "n_dec_main")
	}()

	<-started

	// Concurrent call for same user must immediately fail with ErrCoachBusy.
	_, secondErr := b.GenerateSampleDeck(context.Background(), "alice", wf)
	if !errors.Is(secondErr, ErrCoachBusy) {
		close(release)
		wg.Wait()
		t.Fatalf("expected ErrCoachBusy for concurrent call on same user, got %v", secondErr)
	}

	close(release)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("first call failed: %v", firstErr)
	}

	// Oversized (>1 MiB) response must be rejected specifically by the response size cap.
	validContent, err := json.Marshal(map[string]any{
		"improved_node": origNode,
		"notes":         []string{"ok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	validEnvelope, err := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": string(validContent)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	paddedOversized := append([]byte(strings.Repeat(" ", MaxResponseBytes+64)), validEnvelope...)
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(paddedOversized)
	}))
	defer bigSrv.Close()

	b2, _ := NewBifrost(BifrostConfig{BaseURL: bigSrv.URL, APIKey: "k"})
	_, err = b2.ImproveNode(context.Background(), "alice", wf, "n_dec_main")
	if !errors.Is(err, ErrTransient) || !strings.Contains(err.Error(), fmt.Sprintf("exceeded %d-byte limit", MaxResponseBytes)) {
		t.Fatalf("expected ErrTransient size-limit error when response exceeds %d bytes, got %v", MaxResponseBytes, err)
	}
}

func TestBifrostBuildRuleTurnClarificationReadyAndGALValidation(t *testing.T) {
	t.Parallel()

	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	gal := db.GALSummary{
		Departments: []db.GALDepartment{{Name: "Software Engineering", MemberCount: 5}},
		Groups:      []db.GALGroup{{EntraID: "grp-sw", DisplayName: "Software Team", MemberCount: 5}},
		Users: []db.GALUser{
			{EntraOID: "u1", Email: "mchen@example.com", DisplayName: "Maya Chen", Department: "Software Engineering", JobTitle: "Principal Engineer", Country: "United States"},
			{EntraOID: "u2", Email: "amercer@example.com", DisplayName: "Alex Mercer", Department: "Office of the CEO", JobTitle: "Chief Executive Officer", Country: "United States"},
		},
	}

	t.Run("clarification response includes GAL context with title and country and keeps long replies", func(t *testing.T) {
		longReply := strings.Repeat("Found Software Engineering (5 people) including Maya Chen and Alex Mercer. ", 11) // >800 runes, <=1200
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req chatCompletionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode request: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if req.MaxTokens < 2048 {
				t.Errorf("expected max_tokens >= 2048 for assistant calls, got %d", req.MaxTokens)
				http.Error(w, "bad max_tokens", http.StatusBadRequest)
				return
			}
			userPrompt := req.Messages[1].Content
			for _, want := range []string{
				"Software Engineering",
				"mchen@example.com",
				"Dept: Office of the CEO | Title: Chief Executive Officer | Country: United States",
			} {
				if !strings.Contains(userPrompt, want) {
					t.Errorf("expected %q in assistant prompt, got %s", want, userPrompt)
					http.Error(w, "missing prompt context", http.StatusBadRequest)
					return
				}
			}
			content, _ := json.Marshal(AssistantResponse{
				Status: AssistantStatusClarification,
				Reply:  longReply,
				Questions: []AssistantQuestion{
					{ID: "q1", Prompt: "Where should this rule go?", QuickReplies: []string{"At top of tree", "Replace draft"}},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		resp, err := b.BuildRuleTurn(context.Background(), "u1", AssistantRequest{
			Workflow:   wf,
			GALSummary: gal,
			Message:    "Keep important emails from software team",
		})
		if err != nil || resp.Status != AssistantStatusClarification || len(resp.Questions) != 1 {
			t.Fatalf("unexpected clarification response: %+v err=%v", resp, err)
		}
		if resp.Reply != strings.TrimSpace(longReply) {
			t.Fatalf("expected full %d-rune reply without mid-word truncation, got len=%d", len(strings.TrimSpace(longReply)), len(resp.Reply))
		}
	})

	t.Run("ready proposal validated against ir.Validate and GAL summary", func(t *testing.T) {
		goodProp := AssistantResponse{
			Status: AssistantStatusReady,
			Reply:  "Created Software Engineering rule at top of tree.",
			Proposal: &AssistantSubtree{
				Mode:      "top",
				SubRootID: "ast_r",
				Nodes: map[ir.NodeID]*ir.Node{
					"ast_r": {ID: "ast_r", Type: ir.TypeRule, Title: "Software Team", Rule: &ir.Rule{Field: ir.FieldFromGroup, Value: "dept:Software Engineering", YesNextID: "ast_a"}},
					"ast_a": {ID: "ast_a", Type: ir.TypeAction, Title: "Keep in Inbox", Action: &ir.Action{Placement: ir.PlacementKeepInbox, Flag: true}},
				},
				Summary: "Software Engineering -> Keep in Inbox",
			},
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			content, _ := json.Marshal(goodProp)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		resp, err := b.BuildRuleTurn(context.Background(), "u1", AssistantRequest{
			Workflow:   wf,
			GALSummary: gal,
			Message:    "At top of tree",
		})
		if err != nil || resp.Status != AssistantStatusReady || resp.Proposal == nil {
			t.Fatalf("unexpected ready response: %+v err=%v", resp, err)
		}
	})

	t.Run("rejects unknown GAL dept/group ref", func(t *testing.T) {
		badProp := AssistantResponse{
			Status: AssistantStatusReady,
			Reply:  "Bad dept",
			Proposal: &AssistantSubtree{
				Mode:      "top",
				SubRootID: "ast_r",
				Nodes: map[ir.NodeID]*ir.Node{
					"ast_r": {ID: "ast_r", Type: ir.TypeRule, Title: "Unknown Dept", Rule: &ir.Rule{Field: ir.FieldFromGroup, Value: "dept:NonExistent", YesNextID: "ast_a"}},
					"ast_a": {ID: "ast_a", Type: ir.TypeAction, Title: "Keep in Inbox", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
				},
			},
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			content, _ := json.Marshal(badProp)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if _, err := b.BuildRuleTurn(context.Background(), "u1", AssistantRequest{
			Workflow:   wf,
			GALSummary: gal,
			Message:    "Add rule",
		}); !errors.Is(err, ErrBadProposal) {
			t.Fatalf("expected ErrBadProposal for unknown GAL ref, got %v", err)
		}
	})
}

func TestBifrostScrubsIntegrationTemplatesAndParamsINV1(t *testing.T) {
	t.Parallel()

	const (
		canaryTitle    = "CANARY_TITLE_TEMPLATE_8812"
		canaryMessage  = "CANARY_MESSAGE_TEMPLATE_9934"
		canaryParamKey = "canary_param_key_4421"
		canaryParamVal = "CANARY_PARAM_VALUE_7756"
		canaryChanVal  = "CANARY_CHANNEL_SECRET_6610"
	)
	canaries := []string{canaryTitle, canaryMessage, canaryParamKey, canaryParamVal, canaryChanVal}

	newWorkflowWithIntegration := func() *ir.Workflow {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_rule",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_rule": {
					ID: "n_rule", Type: ir.TypeRule, Title: "Pager alerts",
					Rule: &ir.Rule{Field: ir.FieldFrom, Value: "pager@example.com", YesNextID: "n_and", NoNextID: "n_keep"},
				},
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Notify and File",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b_notify", Label: "Notify", NextID: "n_int"},
						{ID: "b_file", Label: "File", NextID: "n_move"},
					}},
				},
				"n_int": {
					ID: "n_int", Type: ir.TypeIntegration, Title: "Slack Ops",
					Integration: &ir.Integration{
						ConnectionID:    "conn_slack_ops",
						TitleTemplate:   canaryTitle + " {{subject}}",
						MessageTemplate: canaryMessage + " escalation details",
						IncludeBody:     true,
						Params: map[string]string{
							"channel_id":   canaryChanVal,
							canaryParamKey: canaryParamVal,
						},
					},
				},
				"n_move": {
					ID: "n_move", Type: ir.TypeAction, Title: "Move to Alerts",
					Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts"},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatalf("fixture workflow invalid: %v", err)
		}
		return wf
	}

	assertUnmutated := func(t *testing.T, wf *ir.Workflow) {
		t.Helper()
		in := wf.Nodes["n_int"].Integration
		if in.TitleTemplate != canaryTitle+" {{subject}}" {
			t.Fatalf("caller workflow TitleTemplate mutated: got %q", in.TitleTemplate)
		}
		if in.MessageTemplate != canaryMessage+" escalation details" {
			t.Fatalf("caller workflow MessageTemplate mutated: got %q", in.MessageTemplate)
		}
		wantParams := map[string]string{"channel_id": canaryChanVal, canaryParamKey: canaryParamVal}
		if !reflect.DeepEqual(in.Params, wantParams) {
			t.Fatalf("caller workflow Params mutated: got %+v, want %+v", in.Params, wantParams)
		}
	}

	t.Run("GenerateSampleDeck scrubs integration templates and params without mutating workflow", func(t *testing.T) {
		wf := newWorkflowWithIntegration()
		var capturedBody string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			capturedBody = string(raw)

			var req chatCompletionRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Errorf("decode chat request: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if _, err := ir.Parse([]byte(req.Messages[1].Content)); err != nil {
				t.Errorf("scrubbed Draft IR must still parse: %v", err)
				http.Error(w, "invalid ir", http.StatusBadRequest)
				return
			}

			content, _ := json.Marshal(map[string]any{
				"emails": []SampleEmail{
					{ID: "s1", FromName: "Pager", FromEmail: "pager@example.com", Subject: "Alert", Body: "Down", PathLabel: "Pager -> File", ExpectedBin: "Alerts"},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.GenerateSampleDeck(context.Background(), "u1", wf); err != nil {
			t.Fatalf("GenerateSampleDeck: %v", err)
		}
		for _, c := range canaries {
			if strings.Contains(capturedBody, c) {
				t.Errorf("INV-1 violation: canary %q leaked into GenerateSampleDeck outbound request body", c)
			}
		}
		assertUnmutated(t, wf)
	})

	t.Run("BuildRuleTurn scrubs integration templates and params without mutating workflow", func(t *testing.T) {
		wf := newWorkflowWithIntegration()
		var capturedBody string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			capturedBody = string(raw)

			content, _ := json.Marshal(AssistantResponse{
				Status: AssistantStatusClarification,
				Reply:  "Where should the new rule go?",
				Questions: []AssistantQuestion{
					{ID: "q1", Prompt: "Where?", QuickReplies: []string{"At top of tree"}},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.BuildRuleTurn(context.Background(), "u1", AssistantRequest{
			Workflow:   wf,
			GALSummary: db.GALSummary{Departments: []db.GALDepartment{{Name: "Finance", MemberCount: 4}}},
			Message:    "Sort emails from Finance",
		})
		if err != nil {
			t.Fatalf("BuildRuleTurn: %v", err)
		}
		for _, c := range canaries {
			if strings.Contains(capturedBody, c) {
				t.Errorf("INV-1 violation: canary %q leaked into BuildRuleTurn outbound request body", c)
			}
		}
		assertUnmutated(t, wf)
	})
}

func TestBifrostBuildRuleTurnRejectsIntegrationProposalsINV1(t *testing.T) {
	t.Parallel()

	baseWF, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	gal := db.GALSummary{
		Departments: []db.GALDepartment{{Name: "Software Engineering", MemberCount: 5}},
	}

	cases := []struct {
		name     string
		proposal *AssistantSubtree
	}{
		{
			name: "direct integration node in top proposal",
			proposal: &AssistantSubtree{
				Mode:      "top",
				SubRootID: "ast_r",
				Nodes: map[ir.NodeID]*ir.Node{
					"ast_r": {
						ID: "ast_r", Type: ir.TypeRule, Title: "Pager",
						Rule: &ir.Rule{Field: ir.FieldFrom, Value: "pager@example.com", YesNextID: "ast_int"},
					},
					"ast_int": {
						ID: "ast_int", Type: ir.TypeIntegration, Title: "Notify Slack",
						Integration: &ir.Integration{ConnectionID: "conn_slack"},
					},
				},
				Summary: "Pager -> Slack",
			},
		},
		{
			name: "integration node inside And subtree proposal",
			proposal: &AssistantSubtree{
				Mode:      "top",
				SubRootID: "ast_r",
				Nodes: map[ir.NodeID]*ir.Node{
					"ast_r": {
						ID: "ast_r", Type: ir.TypeRule, Title: "Pager",
						Rule: &ir.Rule{Field: ir.FieldFrom, Value: "pager@example.com", YesNextID: "ast_and"},
					},
					"ast_and": {
						ID: "ast_and", Type: ir.TypeAnd, Title: "Notify and Keep",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Notify", NextID: "ast_int"},
							{ID: "b2", Label: "Keep", NextID: "ast_act"},
						}},
					},
					"ast_int": {
						ID: "ast_int", Type: ir.TypeIntegration, Title: "Create Jira",
						Integration: &ir.Integration{ConnectionID: "conn_jira"},
					},
					"ast_act": {
						ID: "ast_act", Type: ir.TypeAction, Title: "Keep",
						Action: &ir.Action{Placement: ir.PlacementKeepInbox},
					},
				},
				Summary: "Pager -> Jira + Keep",
			},
		},
		{
			name: "single integration node in replace proposal",
			proposal: &AssistantSubtree{
				Mode:      "replace",
				SubRootID: "ast_int",
				Nodes: map[ir.NodeID]*ir.Node{
					"ast_int": {
						ID: "ast_int", Type: ir.TypeIntegration, Title: "Webhook",
						Integration: &ir.Integration{ConnectionID: "conn_webhook"},
					},
				},
				Summary: "Webhook",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Sanity-check that the proposal itself would otherwise splice cleanly into baseWF,
			// ensuring rejection comes specifically from forbidding TypeIntegration in assistant proposals.
			if _, err := ir.SpliceSubtree(baseWF, tc.proposal.Mode, tc.proposal.TargetNodeID, tc.proposal.TargetBranchID, tc.proposal.SubRootID, tc.proposal.Nodes); err != nil {
				t.Fatalf("fixture proposal failed SpliceSubtree unexpectedly: %v", err)
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				content, _ := json.Marshal(AssistantResponse{
					Status:   AssistantStatusReady,
					Reply:    "Created integration rule.",
					Proposal: tc.proposal,
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
				})
			}))
			defer srv.Close()

			b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.BuildRuleTurn(context.Background(), "u1", AssistantRequest{
				Workflow:   baseWF,
				GALSummary: gal,
				Message:    "Send pager emails to Slack",
			}); !errors.Is(err, ErrBadProposal) {
				t.Fatalf("expected ErrBadProposal when proposal contains TypeIntegration, got %v", err)
			}
		})
	}
}

func TestNewBifrostBaseURLNormalization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		baseURL string
		want    string
	}{
		{"origin_only", "https://llm.example.com", "https://llm.example.com/v1/chat/completions"},
		{"origin_trailing_slash", "https://llm.example.com/", "https://llm.example.com/v1/chat/completions"},
		{"with_v1", "https://llm.example.com/v1", "https://llm.example.com/v1/chat/completions"},
		{"with_v1_trailing_slash", "https://llm.example.com/v1/", "https://llm.example.com/v1/chat/completions"},
		{"prefixed_v1", "https://llm.example.com/openai/v1", "https://llm.example.com/openai/v1/chat/completions"},
		{"full_endpoint", "https://llm.example.com/v1/chat/completions", "https://llm.example.com/v1/chat/completions"},
		{"full_endpoint_trailing_slash", "https://llm.example.com/v1/chat/completions/", "https://llm.example.com/v1/chat/completions"},
		{"prefixed_full_endpoint", "https://llm.example.com/openai/v1/chat/completions", "https://llm.example.com/openai/v1/chat/completions"},
		{"non_v1_suffix_myv1", "https://llm.example.com/myv1", "https://llm.example.com/myv1/v1/chat/completions"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBifrost(BifrostConfig{BaseURL: tc.baseURL, APIKey: "k"})
			if err != nil {
				t.Fatalf("NewBifrost(%q): %v", tc.baseURL, err)
			}
			if b.endpointURL != tc.want {
				t.Fatalf("endpointURL(%q) = %q, want %q", tc.baseURL, b.endpointURL, tc.want)
			}
		})
	}

	t.Run("v1_base_url_hits_single_v1_chat_completions_over_http", func(t *testing.T) {
		wf, err := ir.Template("boss_jev")
		if err != nil {
			t.Fatal(err)
		}
		origNode := wf.Nodes["n_dec_main"].Clone()
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			content, _ := json.Marshal(map[string]any{"improved_node": origNode, "notes": []string{"ok"}})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL + "/v1", APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main"); err != nil {
			t.Fatalf("ImproveNode with /v1 BaseURL: %v", err)
		}
		if gotPath != "/v1/chat/completions" {
			t.Fatalf("request path = %q, want /v1/chat/completions", gotPath)
		}
	})
}

func TestCoachPromptsMatchValidatorAndMergeContracts(t *testing.T) {
	t.Parallel()

	// Assistant system prompt lists all 13 ir.RuleFields with value vs flag guidance and validator bounds.
	if len(ir.RuleFields) != 13 {
		t.Fatalf("expected 13 ir.RuleFields, got %d", len(ir.RuleFields))
	}
	for _, f := range ir.RuleFields {
		if !strings.Contains(assistantSystemPrompt, string(f)) {
			t.Errorf("assistantSystemPrompt missing rule field %q", f)
		}
	}
	for _, want := range []string{
		"Value-taking fields",
		"Flag fields",
		fmt.Sprintf("%d..%d", ir.MinThreshold, ir.MaxThreshold),
		fmt.Sprintf("%d..%d", ir.MinScaleLevels, ir.MaxScaleLevels),
		fmt.Sprintf("%d..%d", ir.MinBuckets, ir.MaxBuckets),
		"split_at must be 2..len(levels)",
	} {
		if !strings.Contains(assistantSystemPrompt, want) {
			t.Errorf("assistantSystemPrompt missing %q", want)
		}
	}

	// Improve prompt forbids changing threshold, split_at, and scale level count.
	for _, want := range []string{
		"do NOT change threshold",
		"do NOT change split_at",
		"scale level count",
		"exact same number of levels",
	} {
		if !strings.Contains(improveSystemPrompt, want) {
			t.Errorf("improveSystemPrompt missing %q", want)
		}
	}

	// Sample deck prompt allows reusing exact from/domain rule addresses for Yes branches while keeping .example elsewhere.
	for _, want := range []string{
		`"from" or "domain"`,
		"reuse the exact sender address or domain",
		".example",
	} {
		if !strings.Contains(sampleDeckSystemPrompt, want) {
			t.Errorf("sampleDeckSystemPrompt missing %q", want)
		}
	}
}

func TestBuildAssistantUserPromptBoundsAndPrioritization(t *testing.T) {
	t.Parallel()

	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("caps_gal_and_prioritizes_keyword_matches_and_caps_history", func(t *testing.T) {
		depts := make([]db.GALDepartment, maxAssistantGALDepts+25)
		for i := range depts {
			depts[i] = db.GALDepartment{Name: fmt.Sprintf("Dept_%03d", i), MemberCount: i + 1}
		}
		depts[len(depts)-1] = db.GALDepartment{Name: "Quantum Photonics", MemberCount: 7}

		groups := make([]db.GALGroup, maxAssistantGALGroups+25)
		for i := range groups {
			groups[i] = db.GALGroup{EntraID: fmt.Sprintf("grp-%03d", i), DisplayName: fmt.Sprintf("Group_%03d", i), MemberCount: 3}
		}
		groups[len(groups)-1] = db.GALGroup{EntraID: "grp-quantum", DisplayName: "Quantum Reviewers", MemberCount: 4}

		users := make([]db.GALUser, maxAssistantGALUsers+150)
		for i := range users {
			users[i] = db.GALUser{
				EntraOID:    fmt.Sprintf("oid-%03d", i),
				Email:       fmt.Sprintf("person%03d@example.com", i),
				DisplayName: fmt.Sprintf("Person %03d", i),
				Department:  "General",
			}
		}
		users[len(users)-1] = db.GALUser{
			EntraOID:    "oid-zoe",
			Email:       "zquantum@example.com",
			DisplayName: "Zoe Quantum",
			Department:  "Quantum Photonics",
			JobTitle:    "Lead Physicist",
		}

		history := make([]AssistantTurn, maxAssistantHistoryTurns+10)
		for i := range history {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			history[i] = AssistantTurn{Role: role, Content: fmt.Sprintf("turn_marker_%02d", i)}
		}

		raw, err := buildAssistantUserPrompt(AssistantRequest{
			Workflow:   wf,
			GALSummary: db.GALSummary{Departments: depts, Groups: groups, Users: users},
			History:    history,
			Message:    "Keep urgent emails from Zoe Quantum in Quantum Photonics",
		})
		if err != nil {
			t.Fatalf("buildAssistantUserPrompt: %v", err)
		}
		if len(raw) > maxAssistantPromptBytes {
			t.Fatalf("prompt size = %d exceeds budget %d", len(raw), maxAssistantPromptBytes)
		}

		var decoded struct {
			GALRoster string          `json:"gal_roster"`
			History   []AssistantTurn `json:"history"`
		}
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
			t.Fatalf("unmarshal prompt JSON: %v", err)
		}

		// Keyword-matched tail entries must be prioritized into the capped roster.
		for _, want := range []string{
			"Zoe Quantum <zquantum@example.com>",
			"Quantum Photonics",
			"Quantum Reviewers",
			"more people omitted",
			"more departments omitted",
			"more groups omitted",
		} {
			if !strings.Contains(decoded.GALRoster, want) {
				t.Errorf("expected GALRoster to contain %q", want)
			}
		}
		// Unmatched tail user must be omitted by the user cap.
		if strings.Contains(decoded.GALRoster, "person180@example.com") {
			t.Errorf("expected unmatched tail user person180@example.com to be capped out")
		}

		// History must keep only the most recent maxAssistantHistoryTurns turns.
		if len(decoded.History) != maxAssistantHistoryTurns {
			t.Fatalf("history len = %d, want %d", len(decoded.History), maxAssistantHistoryTurns)
		}
		if decoded.History[0].Content != "turn_marker_10" || decoded.History[len(decoded.History)-1].Content != "turn_marker_21" {
			t.Fatalf("history kept [%q .. %q], want [turn_marker_10 .. turn_marker_21]",
				decoded.History[0].Content, decoded.History[len(decoded.History)-1].Content)
		}
	})

	t.Run("returns_ErrPromptTooLarge_when_byte_budget_exceeded_without_http_call", func(t *testing.T) {
		var called bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.BuildRuleTurn(context.Background(), "u1", AssistantRequest{
			Workflow: wf,
			Message:  strings.Repeat("oversized prompt text ", maxAssistantPromptBytes/10),
		})
		if !errors.Is(err, ErrPromptTooLarge) {
			t.Fatalf("expected ErrPromptTooLarge, got %v", err)
		}
		if called {
			t.Fatal("oversized prompt must fail before issuing an outbound HTTP request")
		}
	})
}

func TestBifrostGenerateSampleDeckCoverageAndRetry(t *testing.T) {
	t.Parallel()

	newRuleWorkflow := func(t *testing.T) *ir.Workflow {
		t.Helper()
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_boss",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_boss": {
					ID:    "r_boss",
					Type:  ir.TypeRule,
					Title: "From Boss",
					Rule:  &ir.Rule{Field: ir.FieldFrom, Value: "boss@acme.example", YesNextID: "a_boss", NoNextID: "r_inv"},
				},
				"a_boss": {
					ID:     "a_boss",
					Type:   ir.TypeAction,
					Title:  "Keep Boss Mail",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox, Flag: true},
				},
				"r_inv": {
					ID:    "r_inv",
					Type:  ir.TypeRule,
					Title: "Invoice Subject",
					Rule:  &ir.Rule{Field: ir.FieldSubjectContains, Value: "invoice", YesNextID: "a_inv", NoNextID: "a_other"},
				},
				"a_inv": {
					ID:     "a_inv",
					Type:   ir.TypeAction,
					Title:  "Move to Receipts",
					Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts"},
				},
				"a_other": {
					ID:     "a_other",
					Type:   ir.TypeAction,
					Title:  "Archive Rest",
					Action: &ir.Action{Placement: ir.PlacementArchive},
				},
			},
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatalf("fixture workflow invalid: %v", err)
		}
		return wf
	}

	t.Run("full_coverage_on_first_attempt_does_not_retry", func(t *testing.T) {
		wf := newRuleWorkflow(t)
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			content, _ := json.Marshal(map[string]any{
				"emails": []SampleEmail{
					{ID: "s1", FromName: "Boss", FromEmail: "boss@acme.example", Subject: "Q3 priorities", Body: "Please review.", PathLabel: "From Boss: Yes", ExpectedBin: ir.BinInbox},
					{ID: "s2", FromName: "Billing", FromEmail: "billing@vendor.example", Subject: "Monthly invoice #104", Body: "Attached invoice.", PathLabel: "From Boss: No -> Invoice Subject: Yes", ExpectedBin: "Receipts"},
					{ID: "s3", FromName: "Newsletter", FromEmail: "news@digest.example", Subject: "Weekly update", Body: "Read our blog.", PathLabel: "From Boss: No -> Invoice Subject: No", ExpectedBin: ir.BinArchive},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		deck, err := b.GenerateSampleDeck(context.Background(), "u1", wf)
		if err != nil {
			t.Fatalf("GenerateSampleDeck: %v", err)
		}
		if calls != 1 {
			t.Fatalf("HTTP calls = %d, want 1 when attempt 1 already covers every reachable outcome", calls)
		}
		if len(deck) != 3 {
			t.Fatalf("deck len = %d, want 3", len(deck))
		}
	})

	t.Run("retries_once_with_missing_rule_branch_feedback_when_sender_mismatches_rule", func(t *testing.T) {
		wf := newRuleWorkflow(t)
		var calls int
		var feedbackMsg string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			var req chatCompletionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode request: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			// Messages[1] must remain valid Draft IR JSON on both attempt 1 and retry.
			if _, err := ir.Parse([]byte(req.Messages[1].Content)); err != nil {
				t.Errorf("attempt %d: Messages[1] must remain valid Draft IR: %v", calls, err)
				http.Error(w, "bad ir", http.StatusBadRequest)
				return
			}
			if calls == 1 {
				// Attempt 1 claims PathLabel "From Boss: Yes", but uses the wrong sender
				// so engine.Trace actually sends it down the No branch, leaving a_boss uncovered!
				content, _ := json.Marshal(map[string]any{
					"emails": []SampleEmail{
						{ID: "s1", FromName: "Wrong Sender", FromEmail: "someone@other.example", Subject: "Hi", Body: "General message.", PathLabel: "From Boss: Yes", ExpectedBin: ir.BinInbox},
						{ID: "s2", FromName: "Billing", FromEmail: "billing@vendor.example", Subject: "Monthly invoice #104", Body: "Attached.", PathLabel: "Invoice Subject: Yes", ExpectedBin: "Receipts"},
					},
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
				})
				return
			}
			if len(req.Messages) < 4 {
				t.Errorf("retry expected 4 messages (system, ir, assistant, feedback), got %d", len(req.Messages))
				http.Error(w, "missing feedback", http.StatusBadRequest)
				return
			}
			feedbackMsg = req.Messages[3].Content
			content, _ := json.Marshal(map[string]any{
				"emails": []SampleEmail{
					{ID: "s1", FromName: "Boss", FromEmail: "boss@acme.example", Subject: "Q3 priorities", Body: "Please review.", PathLabel: "From Boss: Yes", ExpectedBin: ir.BinInbox},
					{ID: "s2", FromName: "Billing", FromEmail: "billing@vendor.example", Subject: "Monthly invoice #104", Body: "Attached invoice.", PathLabel: "From Boss: No -> Invoice Subject: Yes", ExpectedBin: "Receipts"},
					{ID: "s3", FromName: "Newsletter", FromEmail: "news@digest.example", Subject: "Weekly update", Body: "Read our blog.", PathLabel: "From Boss: No -> Invoice Subject: No", ExpectedBin: ir.BinArchive},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		deck, err := b.GenerateSampleDeck(context.Background(), "u1", wf)
		if err != nil {
			t.Fatalf("GenerateSampleDeck: %v", err)
		}
		if calls != 2 {
			t.Fatalf("HTTP calls = %d, want 2 (1 initial + 1 coverage retry)", calls)
		}
		if !strings.Contains(feedbackMsg, "From Boss") || !strings.Contains(feedbackMsg, "boss@acme.example") {
			t.Fatalf("expected retry feedback to name missing From Boss branch and constraint, got:\n%s", feedbackMsg)
		}
		var sawBoss bool
		for _, em := range deck {
			if em.FromEmail == "boss@acme.example" {
				sawBoss = true
			}
		}
		if !sawBoss {
			t.Fatalf("expected retried deck to include boss@acme.example sample, got %+v", deck)
		}
	})

	t.Run("retries_once_for_multi_leaf_decider_and_merges_supplemental_retry", func(t *testing.T) {
		wf, err := ir.Template("boss_jev")
		if err != nil {
			t.Fatal(err)
		}
		var calls int
		var feedbackMsg string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			var req chatCompletionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if calls == 1 {
				// Covers only 2 of the boss_jev branches (Boss Yes + Receipts).
				content, _ := json.Marshal(map[string]any{
					"emails": []SampleEmail{
						{ID: "s1", FromName: "Boss", FromEmail: "elena@example.com", Subject: "Quick sync", Body: "Let's chat.", PathLabel: "Is this from my boss?: Yes", ExpectedBin: ir.BinInbox},
						{ID: "s2", FromName: "Stripe", FromEmail: "receipts@stripe.example", Subject: "Paid receipt", Body: "Order paid.", PathLabel: "Receipts & Bills", ExpectedBin: "Receipts & Bills"},
					},
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
				})
				return
			}
			feedbackMsg = req.Messages[len(req.Messages)-1].Content
			// Simulate model returning ONLY supplemental missing emails instead of repeating attempt 1.
			content, _ := json.Marshal(map[string]any{
				"emails": []SampleEmail{
					{ID: "s1", FromName: "CDW", FromEmail: "quotes@cdw.example", Subject: "Monitor Quote #Q-1", Body: "Approve quote?", PathLabel: "Quotes & Estimates -> Yes", ExpectedBin: ir.BinInbox},
					{ID: "s2", FromName: "TechDigest", FromEmail: "news@digest.example", Subject: "Weekly tech roundup", Body: "Unsubscribe anytime.", PathLabel: "Newsletters", ExpectedBin: "Newsletters"},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		deck, err := b.GenerateSampleDeck(context.Background(), "u1", wf)
		if err != nil {
			t.Fatalf("GenerateSampleDeck: %v", err)
		}
		if calls != 2 {
			t.Fatalf("HTTP calls = %d, want 2", calls)
		}
		if !strings.Contains(feedbackMsg, "Newsletters") || !strings.Contains(feedbackMsg, "Quotes") {
			t.Fatalf("expected retry feedback to list missing decider branches, got:\n%s", feedbackMsg)
		}
		bins := make(map[string]bool)
		ids := make(map[string]bool)
		for _, em := range deck {
			bins[em.ExpectedBin] = true
			if ids[em.ID] {
				t.Fatalf("merged deck contains duplicate ID %q: %+v", em.ID, deck)
			}
			ids[em.ID] = true
		}
		if !bins["Receipts & Bills"] || !bins["Newsletters"] || !bins[ir.BinInbox] {
			t.Fatalf("expected merged deck to retain attempt 1 + supplemental attempt 2 bins, got bins=%v deck=%+v", bins, deck)
		}
	})

	t.Run("degrades_gracefully_to_attempt_1_when_retry_fails", func(t *testing.T) {
		wf := newRuleWorkflow(t)
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				content, _ := json.Marshal(map[string]any{
					"emails": []SampleEmail{
						{ID: "s1", FromName: "Boss", FromEmail: "boss@acme.example", Subject: "Hi", Body: "Need review.", PathLabel: "From Boss: Yes", ExpectedBin: ir.BinInbox},
					},
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
				})
				return
			}
			http.Error(w, "transient retry failure", http.StatusInternalServerError)
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		deck, err := b.GenerateSampleDeck(context.Background(), "u1", wf)
		if err != nil {
			t.Fatalf("expected graceful fallback to attempt 1 deck on retry error, got err=%v", err)
		}
		if calls != 2 || len(deck) != 1 || deck[0].FromEmail != "boss@acme.example" {
			t.Fatalf("calls=%d deck=%+v, want 2 calls and attempt 1 fallback deck", calls, deck)
		}
	})
}

func TestBifrostScrubsIntegrationConnectionIDIncludeBodyThreadCommentsAndBodyTemplate(t *testing.T) {
	t.Parallel()

	const (
		secretConnID    = "conn_jira_secret_4242"
		titleTmpl       = "Escalation {{subject}} {{body}}"
		messageTmpl     = "Full body:\n{{body}}"
		projectKeyParam = "ITHELP_SECRET_PROJ"
	)

	newFixtureWF := func(t *testing.T) *ir.Workflow {
		t.Helper()
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_rule",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_rule": {
					ID: "n_rule", Type: ir.TypeRule, Title: "Helpdesk mail",
					Rule: &ir.Rule{Field: ir.FieldFrom, Value: "alerts@example.com", YesNextID: "n_and", NoNextID: "n_keep"},
				},
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Create Jira and File",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b_jira", Label: "Jira", NextID: "n_int"},
						{ID: "b_file", Label: "File", NextID: "n_move"},
					}},
				},
				"n_int": {
					ID: "n_int", Type: ir.TypeIntegration, Title: "Jira Helpdesk",
					Integration: &ir.Integration{
						ConnectionID:    secretConnID,
						TitleTemplate:   titleTmpl,
						MessageTemplate: messageTmpl,
						IncludeBody:     true,
						Params: map[string]string{
							"project_key":     projectKeyParam,
							"thread_comments": "1",
						},
					},
				},
				"n_move": {
					ID: "n_move", Type: ir.TypeAction, Title: "Move to Tickets",
					Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Tickets"},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatalf("fixture workflow invalid: %v", err)
		}
		return wf
	}

	assertCallerUnmutated := func(t *testing.T, wf *ir.Workflow) {
		t.Helper()
		in := wf.Nodes["n_int"].Integration
		if in.ConnectionID != secretConnID {
			t.Fatalf("caller ConnectionID mutated: got %q, want %q", in.ConnectionID, secretConnID)
		}
		if !in.IncludeBody {
			t.Fatal("caller IncludeBody mutated to false, want true")
		}
		if in.TitleTemplate != titleTmpl {
			t.Fatalf("caller TitleTemplate mutated: got %q", in.TitleTemplate)
		}
		if in.MessageTemplate != messageTmpl {
			t.Fatalf("caller MessageTemplate mutated: got %q", in.MessageTemplate)
		}
		wantParams := map[string]string{
			"project_key":     projectKeyParam,
			"thread_comments": "1",
		}
		if !reflect.DeepEqual(in.Params, wantParams) {
			t.Fatalf("caller Params mutated: got %+v, want %+v", in.Params, wantParams)
		}
	}

	assertScrubbedIntegration := func(t *testing.T, label, rawBody string, sentWF *ir.Workflow) {
		t.Helper()
		for _, forbidden := range []string{secretConnID, "thread_comments", "{{body}}", `"include_body":true`, projectKeyParam} {
			if strings.Contains(rawBody, forbidden) {
				t.Errorf("%s leaked %q in outbound HTTP request body", label, forbidden)
			}
		}
		node := sentWF.Nodes["n_int"]
		if node == nil || node.Integration == nil {
			t.Fatalf("%s missing n_int integration node in scrubbed workflow", label)
		}
		in := node.Integration
		if in.ConnectionID != "" {
			t.Errorf("%s scrubbed ConnectionID = %q, want empty", label, in.ConnectionID)
		}
		if in.IncludeBody {
			t.Errorf("%s scrubbed IncludeBody = true, want false", label)
		}
		if in.TitleTemplate != "" {
			t.Errorf("%s scrubbed TitleTemplate = %q, want empty", label, in.TitleTemplate)
		}
		if in.MessageTemplate != "" {
			t.Errorf("%s scrubbed MessageTemplate = %q, want empty", label, in.MessageTemplate)
		}
		if len(in.Params) != 0 {
			t.Errorf("%s scrubbed Params = %+v, want empty", label, in.Params)
		}
	}

	t.Run("GenerateSampleDeck_scrubs_all_sensitive_integration_fields", func(t *testing.T) {
		wf := newFixtureWF(t)
		var capturedBody string
		var sentWF *ir.Workflow

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			capturedBody = string(raw)

			var req chatCompletionRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Errorf("unmarshal request: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			parsed, err := ir.Parse([]byte(req.Messages[1].Content))
			if err != nil {
				t.Errorf("scrubbed workflow failed ir.Parse: %v", err)
				http.Error(w, "bad ir", http.StatusBadRequest)
				return
			}
			sentWF = parsed

			content, _ := json.Marshal(map[string]any{
				"emails": []SampleEmail{
					{ID: "s1", FromName: "Alerts", FromEmail: "alerts@example.com", Subject: "Down", Body: "Service down", PathLabel: "Helpdesk -> File", ExpectedBin: "Tickets"},
					{ID: "s2", FromName: "Other", FromEmail: "other@example.com", Subject: "Hello", Body: "Normal mail", PathLabel: "Helpdesk: No", ExpectedBin: ir.BinInbox},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.GenerateSampleDeck(context.Background(), "u1", wf); err != nil {
			t.Fatalf("GenerateSampleDeck: %v", err)
		}
		assertScrubbedIntegration(t, "GenerateSampleDeck", capturedBody, sentWF)
		assertCallerUnmutated(t, wf)
	})

	t.Run("BuildRuleTurn_scrubs_all_sensitive_integration_fields", func(t *testing.T) {
		wf := newFixtureWF(t)
		var capturedBody string
		var sentWF *ir.Workflow

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			capturedBody = string(raw)

			var req chatCompletionRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Errorf("unmarshal request: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			var promptPayload struct {
				DraftWorkflowJSON string `json:"draft_workflow_json"`
			}
			if err := json.Unmarshal([]byte(req.Messages[1].Content), &promptPayload); err != nil {
				t.Errorf("unmarshal assistant payload: %v", err)
				http.Error(w, "bad payload", http.StatusBadRequest)
				return
			}
			parsed, err := ir.Parse([]byte(promptPayload.DraftWorkflowJSON))
			if err != nil {
				t.Errorf("scrubbed assistant workflow failed ir.Parse: %v", err)
				http.Error(w, "bad ir", http.StatusBadRequest)
				return
			}
			sentWF = parsed

			content, _ := json.Marshal(AssistantResponse{
				Status: AssistantStatusClarification,
				Reply:  "Where should the new rule go?",
				Questions: []AssistantQuestion{
					{ID: "q1", Prompt: "Where?", QuickReplies: []string{"At top of tree"}},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": string(content)}}},
			})
		}))
		defer srv.Close()

		b, err := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.BuildRuleTurn(context.Background(), "u1", AssistantRequest{
			Workflow:   wf,
			GALSummary: db.GALSummary{Departments: []db.GALDepartment{{Name: "IT", MemberCount: 3}}},
			Message:    "Add a rule for billing",
		}); err != nil {
			t.Fatalf("BuildRuleTurn: %v", err)
		}
		assertScrubbedIntegration(t, "BuildRuleTurn", capturedBody, sentWF)
		assertCallerUnmutated(t, wf)
	})
}
