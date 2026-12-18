package coach

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
				t.Fatalf("decode request: %v", err)
			}
			if req.Model != "anthropic/claude-sonnet-5-5" {
				t.Errorf("model = %q", req.Model)
			}
			if len(req.Messages) != 2 {
				t.Fatalf("expected 2 messages, got %d", len(req.Messages))
			}
			userJSON := req.Messages[1].Content
			if strings.Contains(userJSON, "n_boss") || strings.Contains(userJSON, "ir_version") {
				t.Fatalf("ImproveNode must send ONLY the single decider node, got %s", userJSON)
			}
			var sent ir.Node
			if err := json.Unmarshal([]byte(userJSON), &sent); err != nil {
				t.Fatalf("sent node JSON invalid: %v", err)
			}
			if sent.ID != "n_dec_main" || sent.Type != ir.TypeDecider {
				t.Fatalf("unexpected sent node: %+v", sent)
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
		for _, content := range []string{
			`{"improved_node":{"id":"n_dec_main","type":"decider","mode":"choice","title":"X","caution":"balanced","buckets":[],"other_next_id":"n_act_other"},"notes":[],"extra":123}`,
			`{"improved_node":{"id":"n_dec_main","type":"decider","mode":"choice","title":"X","caution":"balanced","buckets":[],"other_next_id":"n_act_other","sneaky":"field"},"notes":[]}`,
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": content}}},
				})
			}))
			b, _ := NewBifrost(BifrostConfig{BaseURL: srv.URL, APIKey: "k"})
			_, err := b.ImproveNode(context.Background(), "u1", wf, "n_dec_main")
			srv.Close()
			if !errors.Is(err, ErrBadProposal) {
				t.Fatalf("expected ErrBadProposal for unknown fields, got %v", err)
			}
		}
	})

	t.Run("enforces ir.Validate gate", func(t *testing.T) {
		// Valid node type & schema fields, but invalid under ir.Validate (only 1 bucket & missing other_next_id).
		bad := origNode.Clone()
		bad.Decider.Buckets = bad.Decider.Buckets[:1]
		bad.Decider.OtherNextID = ""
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
		if !errors.Is(err, ErrBadProposal) {
			t.Fatalf("expected ErrBadProposal from ir.Validate gate, got %v", err)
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
			t.Fatal(err)
		}
		// Verify Draft IR JSON was sent.
		parsedWF, err := ir.Parse([]byte(req.Messages[1].Content))
		if err != nil || parsedWF.RootID != "n_boss" {
			t.Fatalf("expected valid Draft IR in user prompt, got err=%v", err)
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

	started := make(chan struct{})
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

	// Oversized (>1 MiB) response must be rejected cleanly.
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + strings.Repeat("x", MaxResponseBytes+64) + `"}}]}`))
	}))
	defer bigSrv.Close()

	b2, _ := NewBifrost(BifrostConfig{BaseURL: bigSrv.URL, APIKey: "k"})
	if _, err := b2.ImproveNode(context.Background(), "alice", wf, "n_dec_main"); err == nil {
		t.Fatal("expected error when response exceeds 1 MiB limit")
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
				t.Fatal(err)
			}
			if req.MaxTokens < 2048 {
				t.Fatalf("expected max_tokens >= 2048 for assistant calls, got %d", req.MaxTokens)
			}
			userPrompt := req.Messages[1].Content
			for _, want := range []string{
				"Software Engineering",
				"mchen@example.com",
				"Dept: Office of the CEO | Title: Chief Executive Officer | Country: United States",
			} {
				if !strings.Contains(userPrompt, want) {
					t.Fatalf("expected %q in assistant prompt, got %s", want, userPrompt)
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
