//go:build devmode

package coach

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/ir"
)

func TestDevCoachImproveNodeAndSampleDeckOffline(t *testing.T) {
	t.Parallel()

	dc := NewDevCoach()
	ctx := context.Background()

	// 1. Choice decider improvement passes ir.Validate.
	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	// Strip examples/not_here so DevCoach expands and adds contrasts.
	n := wf.Nodes["n_dec_main"]
	n.Decider.Buckets[0].Description = "Receipts"
	n.Decider.Buckets[0].Example = ""
	n.Decider.Buckets[0].NotHere = ""

	prop, err := dc.ImproveNode(ctx, "dev-user", wf, "n_dec_main")
	if err != nil {
		t.Fatalf("DevCoach.ImproveNode(choice): %v", err)
	}
	if prop.After.Decider.Buckets[0].Example == "" || prop.After.Decider.Buckets[0].NotHere == "" {
		t.Fatalf("expected DevCoach to add example and not_here, got %+v", prop.After.Decider.Buckets[0])
	}
	if len(prop.Notes) == 0 {
		t.Fatal("expected non-empty improvement notes")
	}

	// 2. Yes/No decider improvement.
	propYN, err := dc.ImproveNode(ctx, "dev-user", wf, "n_dec_approve")
	if err != nil {
		t.Fatalf("DevCoach.ImproveNode(yesno): %v", err)
	}
	if propYN.After.Decider.YesCriteria == "" {
		t.Fatal("expected YesCriteria to remain populated")
	}

	// 3. Scale decider improvement.
	uWF, err := ir.Template("urgency_scale")
	if err != nil {
		t.Fatal(err)
	}
	propScale, err := dc.ImproveNode(ctx, "dev-user", uWF, "u_scale")
	if err != nil {
		t.Fatalf("DevCoach.ImproveNode(scale): %v", err)
	}
	if len(propScale.After.Decider.Levels) != 4 {
		t.Fatalf("expected 4 levels, got %d", len(propScale.After.Decider.Levels))
	}

	// 4. Reject non-decider.
	if _, err := dc.ImproveNode(ctx, "dev-user", wf, "n_boss"); !errors.Is(err, ErrNotDecider) {
		t.Fatalf("expected ErrNotDecider, got %v", err)
	}

	// 5. GenerateSampleDeck on empty workflow returns 2 starter emails.
	emptyWF, _ := ir.Template("empty")
	emptyDeck, err := dc.GenerateSampleDeck(ctx, "dev-user", emptyWF)
	if err != nil {
		t.Fatalf("GenerateSampleDeck(empty): %v", err)
	}
	if len(emptyDeck) != 2 {
		t.Fatalf("expected 2 starter emails for empty tree, got %d", len(emptyDeck))
	}

	// 6. GenerateSampleDeck on boss_jev and it_ops respects 12-email cap and covers bins.
	for _, tplID := range []string{"boss_jev", "urgency_scale", "it_ops"} {
		tpl, err := ir.Template(tplID)
		if err != nil {
			t.Fatal(err)
		}
		deck, err := dc.GenerateSampleDeck(ctx, "dev-user", tpl)
		if err != nil {
			t.Fatalf("GenerateSampleDeck(%s): %v", tplID, err)
		}
		if len(deck) == 0 || len(deck) > MaxSampleEmails {
			t.Fatalf("GenerateSampleDeck(%s) len=%d out of 1..%d", tplID, len(deck), MaxSampleEmails)
		}
	}
}

func TestDevCoachBuildRuleTurnMultiTurn(t *testing.T) {
	t.Parallel()

	dc := NewDevCoach()
	ctx := context.Background()
	wf, _ := ir.Template("boss_jev")
	gal := db.GALSummary{
		Departments: []db.GALDepartment{
			{Name: "Software Engineering", MemberCount: 5},
			{Name: "Clinical Ops", MemberCount: 3},
		},
		Groups: []db.GALGroup{
			{EntraID: "grp-software-team", DisplayName: "Software Team", MemberCount: 5},
		},
	}

	// Turn 1: user asks for software team + important -> returns needs_clarification with quick replies.
	turn1Msg := "If anyone from the software team sends me an email, and it is important, keep it in the inbox"
	r1, err := dc.BuildRuleTurn(ctx, "dev-u1", AssistantRequest{
		Workflow:   wf,
		GALSummary: gal,
		Message:    turn1Msg,
	})
	if err != nil {
		t.Fatalf("Turn 1 error: %v", err)
	}
	if r1.Status != AssistantStatusClarification || len(r1.Questions) != 2 {
		t.Fatalf("expected 2 clarifying questions on turn 1, got %+v", r1)
	}
	if !strings.Contains(r1.Reply, "Software Engineering") {
		t.Fatalf("expected reply to mention Software Engineering, got %q", r1.Reply)
	}

	// Turn 2: user picks AI Yes/No check + At top of tree -> returns ready valid branching subtree.
	r2, err := dc.BuildRuleTurn(ctx, "dev-u1", AssistantRequest{
		Workflow:   wf,
		GALSummary: gal,
		History: []AssistantTurn{
			{Role: "user", Content: turn1Msg},
			{Role: "assistant", Content: r1.Reply},
		},
		Message: "AI Yes/No check (Recommended), At top of tree",
	})
	if err != nil {
		t.Fatalf("Turn 2 error: %v", err)
	}
	if r2.Status != AssistantStatusReady || r2.Proposal == nil {
		t.Fatalf("expected ready proposal on turn 2, got %+v", r2)
	}
	if r2.Proposal.Mode != "top" {
		t.Fatalf("expected mode=top, got %q", r2.Proposal.Mode)
	}
	root := r2.Proposal.Nodes[r2.Proposal.SubRootID]
	if root == nil || root.Rule == nil || root.Rule.Field != ir.FieldFromGroup || root.Rule.Value != "dept:Software Engineering" {
		t.Fatalf("expected from_group=dept:Software Engineering root, got %+v", root)
	}
	spliced, err := ir.SpliceSubtree(wf, r2.Proposal.Mode, "", "", r2.Proposal.SubRootID, r2.Proposal.Nodes)
	if err != nil {
		t.Fatalf("SpliceSubtree failed: %v", err)
	}
	if spliced.RootID == wf.RootID {
		t.Fatal("expected spliced root at top of tree")
	}
}

func TestDevCoachGenerateSampleDeckWithAndAndIntegration(t *testing.T) {
	t.Parallel()

	dc := NewDevCoach()
	ctx := context.Background()

	t.Run("branching workflow with And and Integration covers branches cleanly", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_pager",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_pager": {
					ID: "r_pager", Type: ir.TypeRule, Title: "Pager alerts",
					Rule: &ir.Rule{Field: ir.FieldFrom, Value: "alerts@pager.example", YesNextID: "n_and", NoNextID: "n_other"},
				},
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Notify & File",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b_notify", Label: "Notify Slack", NextID: "n_int"},
						{ID: "b_file", Label: "File in Alerts", NextID: "n_alerts"},
					}},
				},
				"n_int": {
					ID: "n_int", Type: ir.TypeIntegration, Title: "Post to #ops",
					Integration: &ir.Integration{
						ConnectionID:    "conn_slack",
						TitleTemplate:   "Alert: {{subject}}",
						MessageTemplate: "Escalated from pager",
						Params:          map[string]string{"channel": "ops"},
					},
				},
				"n_alerts": {
					ID: "n_alerts", Type: ir.TypeAction, Title: "Move to Alerts",
					Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts", Category: "Ops", Flag: true},
				},
				"n_other": {
					ID: "n_other", Type: ir.TypeAction, Title: "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatalf("fixture workflow invalid: %v", err)
		}

		deck, err := dc.GenerateSampleDeck(ctx, "dev-user", wf)
		if err != nil {
			t.Fatalf("DevCoach.GenerateSampleDeck: %v", err)
		}
		if len(deck) < 2 || len(deck) > MaxSampleEmails {
			t.Fatalf("deck len = %d, want 2..%d", len(deck), MaxSampleEmails)
		}

		bins := make(map[string]bool)
		for i, em := range deck {
			if em.ID == "" || em.FromName == "" || em.FromEmail == "" || em.Subject == "" || em.Body == "" || em.ExpectedBin == "" {
				t.Fatalf("email %d has empty required fields: %+v", i, em)
			}
			bins[em.ExpectedBin] = true
		}
		if !bins["Alerts"] || !bins[ir.BinInbox] {
			t.Fatalf("expected deck to cover Alerts and Inbox bins, got bins=%v deck=%+v", bins, deck)
		}
	})

	t.Run("side-effect-only And with Integration produces valid Inbox samples", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Notify & Tag",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Create Ticket", NextID: "n_int"},
						{ID: "b2", Label: "Tag", NextID: "n_tag"},
					}},
				},
				"n_int": {
					ID: "n_int", Type: ir.TypeIntegration, Title: "Jira",
					Integration: &ir.Integration{ConnectionID: "conn_jira"},
				},
				"n_tag": {
					ID: "n_tag", Type: ir.TypeAction, Title: "Tag",
					Action: &ir.Action{Placement: ir.PlacementNone, Category: "Logged"},
				},
			},
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatalf("fixture workflow invalid: %v", err)
		}

		deck, err := dc.GenerateSampleDeck(ctx, "dev-user", wf)
		if err != nil {
			t.Fatalf("DevCoach.GenerateSampleDeck(side-effect-only): %v", err)
		}
		if len(deck) == 0 || len(deck) > MaxSampleEmails {
			t.Fatalf("deck len = %d, want 1..%d", len(deck), MaxSampleEmails)
		}
		for i, em := range deck {
			if em.ExpectedBin != ir.BinInbox {
				t.Fatalf("email %d ExpectedBin = %q, want %q", i, em.ExpectedBin, ir.BinInbox)
			}
		}
	})

	t.Run("ImproveNode rejects And and Integration with ErrNotDecider", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Both",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "L1", NextID: "n_int"},
						{ID: "b2", Label: "L2"},
					}},
				},
				"n_int": {
					ID: "n_int", Type: ir.TypeIntegration, Title: "Slack",
					Integration: &ir.Integration{ConnectionID: "conn_slack"},
				},
			},
		}
		if _, err := dc.ImproveNode(ctx, "dev-user", wf, "n_and"); !errors.Is(err, ErrNotDecider) {
			t.Fatalf("ImproveNode(And) err = %v, want ErrNotDecider", err)
		}
		if _, err := dc.ImproveNode(ctx, "dev-user", wf, "n_int"); !errors.Is(err, ErrNotDecider) {
			t.Fatalf("ImproveNode(Integration) err = %v, want ErrNotDecider", err)
		}
	})
}

func TestDevCoachImproveScaleAllValidLevelCounts(t *testing.T) {
	t.Parallel()

	dc := NewDevCoach()
	ctx := context.Background()

	for n := ir.MinScaleLevels; n <= ir.MaxScaleLevels; n++ {
		for _, splitAt := range []int{2, n} {
			t.Run(fmt.Sprintf("levels_%d_split_%d", n, splitAt), func(t *testing.T) {
				levels := make([]string, n)
				for i := 0; i < n; i++ {
					levels[i] = fmt.Sprintf("Level %d description", i+1)
				}
				wf := &ir.Workflow{
					IRVersion: ir.Version,
					RootID:    "n_scale",
					Nodes: map[ir.NodeID]*ir.Node{
						"n_scale": {
							ID:    "n_scale",
							Type:  ir.TypeDecider,
							Title: "Priority Scale",
							Decider: &ir.Decider{
								Mode:       ir.ModeScale,
								Question:   "How urgent is this email",
								Levels:     levels,
								SplitAt:    splitAt,
								HighNextID: "n_high",
								LowNextID:  "n_low",
							},
						},
						"n_high": {
							ID: "n_high", Type: ir.TypeAction, Title: "Keep",
							Action: &ir.Action{Placement: ir.PlacementKeepInbox, Flag: true},
						},
						"n_low": {
							ID: "n_low", Type: ir.TypeAction, Title: "Archive",
							Action: &ir.Action{Placement: ir.PlacementArchive},
						},
					},
				}
				if err := ir.Validate(wf); err != nil {
					t.Fatalf("fixture workflow invalid: %v", err)
				}

				prop, err := dc.ImproveNode(ctx, "dev-scale", wf, "n_scale")
				if err != nil {
					t.Fatalf("ImproveNode(%d levels, split %d): %v", n, splitAt, err)
				}
				if len(prop.After.Decider.Levels) != n {
					t.Fatalf("len(Levels) = %d, want %d", len(prop.After.Decider.Levels), n)
				}
				if prop.After.Decider.SplitAt != splitAt {
					t.Fatalf("SplitAt = %d, want %d", prop.After.Decider.SplitAt, splitAt)
				}
				if !strings.HasSuffix(prop.After.Decider.Question, "?") {
					t.Fatalf("expected trailing '?' on question, got %q", prop.After.Decider.Question)
				}
				for i, lv := range prop.After.Decider.Levels {
					if strings.TrimSpace(lv) == "" || !utf8.ValidString(lv) {
						t.Fatalf("level %d invalid: %q", i+1, lv)
					}
				}
			})
		}
	}
}

func TestDevCoachLowerFirstASCIIUTF8Safe(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"Urgent request", "urgent request"},
		{"Über important update", "über important update"},
		{"Équipe Finance needs sign-off", "équipe Finance needs sign-off"},
		{"日本語の件名", "日本語の件名"},
	}
	for _, tc := range cases {
		got := lowerFirstASCII(tc.in)
		if !utf8.ValidString(got) || got != tc.want {
			t.Fatalf("lowerFirstASCII(%q) = %q (valid=%v), want %q", tc.in, got, utf8.ValidString(got), tc.want)
		}
	}

	if got := upperFirstASCII("émilie"); !utf8.ValidString(got) || got != "Émilie" {
		t.Fatalf("upperFirstASCII(\"émilie\") = %q, want \"Émilie\"", got)
	}

	// End-to-end Yes/No improvement with a multi-byte non-ASCII first rune must produce valid UTF-8 and pass ir.Validate.
	dc := NewDevCoach()
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_yn",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_yn": {
				ID:    "n_yn",
				Type:  ir.TypeDecider,
				Title: "UTF-8 Check",
				Decider: &ir.Decider{
					Mode:        ir.ModeYesNo,
					Question:    "Über urgent vendor invoice",
					YesCriteria: "Needs my approval",
					NoCriteria:  "FYI only",
					Threshold:   55,
					YesNextID:   "n_keep",
					NoNextID:    "n_arch",
				},
			},
			"n_keep": {ID: "n_keep", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
			"n_arch": {ID: "n_arch", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive}},
		},
	}
	prop, err := dc.ImproveNode(context.Background(), "dev-utf8", wf, "n_yn")
	if err != nil {
		t.Fatalf("ImproveNode(UTF-8 yesno): %v", err)
	}
	if !utf8.ValidString(prop.After.Decider.Question) {
		t.Fatalf("improved question is invalid UTF-8: %q", prop.After.Decider.Question)
	}
	if !strings.Contains(prop.After.Decider.Question, "über urgent vendor invoice?") {
		t.Fatalf("unexpected improved question: %q", prop.After.Decider.Question)
	}
}

func TestDevCoachSynonymFallbackDeterministic(t *testing.T) {
	t.Parallel()

	depts := []db.GALDepartment{
		{Name: "Leadership", MemberCount: 4},
		{Name: "Finance", MemberCount: 8},
		{Name: "Clinical Ops", MemberCount: 12},
		{Name: "Software Engineering", MemberCount: 15},
	}

	// Neither "Leadership" nor "Software Engineering" appears verbatim, so both
	// "leader" and "software" are evaluated via the synonym fallback; sorted key
	// order ("leader" < "software") picks "Leadership" deterministically every time.
	for i := 0; i < 100; i++ {
		gotName, gotCount := matchGALDepartment("emails from our software leader", depts)
		if gotName != "Leadership" || gotCount != 4 {
			t.Fatalf("iteration %d: matchGALDepartment = (%q, %d), want (\"Leadership\", 4)", i, gotName, gotCount)
		}
	}

	// "clinical", "engineer", "leader", "software" all hit the synonym fallback;
	// sorted key order picks "clinical" ("Clinical Ops") deterministically every time.
	for i := 0; i < 100; i++ {
		gotName, gotCount := matchGALDepartment("software engineer and clinical leader", depts)
		if gotName != "Clinical Ops" || gotCount != 12 {
			t.Fatalf("iteration %d: matchGALDepartment = (%q, %d), want (\"Clinical Ops\", 12)", i, gotName, gotCount)
		}
	}
}

func TestDevCoachImproveChoiceConcreteExamplesNoPlaceholders(t *testing.T) {
	t.Parallel()

	dc := NewDevCoach()
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_choice",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_choice": {
				ID:    "n_choice",
				Type:  ir.TypeDecider,
				Title: "Sort Mail",
				Decider: &ir.Decider{
					Mode:    ir.ModeChoice,
					Caution: ir.CautionBalanced,
					Buckets: []ir.Bucket{
						{ID: "b1", Name: "Newsletters", Description: "Digests", NextID: "a1"},
						{ID: "b2", Name: "Security Alerts", Description: "Alerts", NextID: "a2"},
						{ID: "b3", Name: "Support Tickets", Description: "Tickets", NextID: "a3"},
						{ID: "b4", Name: "Lab Equipment", Description: "Lab", NextID: "a4"},
					},
					OtherNextID: "a5",
				},
			},
			"a1": {ID: "a1", Type: ir.TypeAction, Title: "News", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Newsletters"}},
			"a2": {ID: "a2", Type: ir.TypeAction, Title: "Sec", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Security"}},
			"a3": {ID: "a3", Type: ir.TypeAction, Title: "Sup", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Support"}},
			"a4": {ID: "a4", Type: ir.TypeAction, Title: "Lab", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Lab"}},
			"a5": {ID: "a5", Type: ir.TypeAction, Title: "Inbox", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
		},
	}

	prop, err := dc.ImproveNode(context.Background(), "dev-f028", wf, "n_choice")
	if err != nil {
		t.Fatalf("ImproveNode: %v", err)
	}

	bannedPlaceholders := []string{
		"clear real-world subject",
		"opening sentence",
		"unmistakably belongs",
		"concrete emails specifically belonging",
	}
	for _, b := range prop.After.Decider.Buckets {
		if strings.TrimSpace(b.Example) == "" || strings.TrimSpace(b.Description) == "" {
			t.Fatalf("bucket %q missing example or description: %+v", b.Name, b)
		}
		combined := strings.ToLower(b.Description + " " + b.Example)
		for _, bad := range bannedPlaceholders {
			if strings.Contains(combined, bad) {
				t.Errorf("bucket %q still contains placeholder instruction %q: desc=%q example=%q", b.Name, bad, b.Description, b.Example)
			}
		}
	}
}

func TestDevCoachGenerateSampleDeckScalePreservesSenderConstraints(t *testing.T) {
	t.Parallel()

	dc := NewDevCoach()
	ctx := context.Background()

	t.Run("from_rule_then_scale_preserves_exact_sender_on_high_and_low", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_ceo",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_ceo": {
					ID:    "r_ceo",
					Type:  ir.TypeRule,
					Title: "From CEO",
					Rule:  &ir.Rule{Field: ir.FieldFrom, Value: "ceo@acme.example", YesNextID: "d_scale", NoNextID: "a_other"},
				},
				"d_scale": {
					ID:    "d_scale",
					Type:  ir.TypeDecider,
					Title: "Urgency",
					Decider: &ir.Decider{
						Mode:       ir.ModeScale,
						Question:   "How urgent is this email?",
						Levels:     []string{"1 · FYI", "2 · Normal", "3 · Today", "4 · Critical"},
						SplitAt:    3,
						HighLabel:  "Urgent",
						LowLabel:   "Normal",
						HighNextID: "a_high",
						LowNextID:  "a_low",
					},
				},
				"a_high":  {ID: "a_high", Type: ir.TypeAction, Title: "Flag", Action: &ir.Action{Placement: ir.PlacementKeepInbox, Flag: true}},
				"a_low":   {ID: "a_low", Type: ir.TypeAction, Title: "File CEO", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "CEO Updates"}},
				"a_other": {ID: "a_other", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive}},
			},
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatal(err)
		}

		deck, err := dc.GenerateSampleDeck(ctx, "dev-f030-from", wf)
		if err != nil {
			t.Fatalf("GenerateSampleDeck: %v", err)
		}
		if len(deck) != 3 {
			t.Fatalf("deck len = %d, want 3 (high, low, no): %+v", len(deck), deck)
		}
		var sawHighCEO, sawLowCEO, sawNonCEO bool
		for _, em := range deck {
			switch em.ExpectedBin {
			case ir.BinInbox:
				if em.FromEmail != "ceo@acme.example" {
					t.Errorf("High scale sample overwrote sender constraint: got %q, want ceo@acme.example", em.FromEmail)
				} else {
					sawHighCEO = true
				}
			case "CEO Updates":
				if em.FromEmail != "ceo@acme.example" {
					t.Errorf("Low scale sample overwrote sender constraint: got %q, want ceo@acme.example", em.FromEmail)
				} else {
					sawLowCEO = true
				}
			case ir.BinArchive:
				if em.FromEmail == "ceo@acme.example" {
					t.Errorf("No-branch sample should not use ceo@acme.example")
				} else {
					sawNonCEO = true
				}
			}
			// Verify engine.Trace actually matches the From CEO rule on High and Low samples.
			if em.ExpectedBin == ir.BinInbox || em.ExpectedBin == "CEO Updates" {
				res, err := engine.Trace(ctx, wf, engine.Email{
					FromAddress: em.FromEmail,
					FromName:    em.FromName,
					Subject:     em.Subject,
					Body:        em.Body,
				}, engine.Deps{
					Decide: func(_ context.Context, _ *ir.Node, _ engine.Email) (engine.DeciderAnswer, error) {
						if em.ExpectedBin == ir.BinInbox {
							return engine.DeciderAnswer{Rating: 4}, nil
						}
						return engine.DeciderAnswer{Rating: 1}, nil
					},
				})
				if err != nil {
					t.Fatalf("Trace(%s): %v", em.ID, err)
				}
				if len(res.Steps) == 0 || res.Steps[0].BranchID != ir.BranchYes {
					t.Fatalf("sample %s (%q) failed to take r_ceo Yes branch: steps=%+v", em.ID, em.FromEmail, res.Steps)
				}
			}
		}
		if !sawHighCEO || !sawLowCEO || !sawNonCEO {
			t.Fatalf("missing expected samples (high=%v low=%v nonCEO=%v): %+v", sawHighCEO, sawLowCEO, sawNonCEO, deck)
		}
	})

	t.Run("domain_rule_then_scale_preserves_domain_constraint", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_dom",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_dom": {
					ID:    "r_dom",
					Type:  ir.TypeRule,
					Title: "From Vendor Domain",
					Rule:  &ir.Rule{Field: ir.FieldDomain, Value: "vendor.example", YesNextID: "d_scale", NoNextID: "a_other"},
				},
				"d_scale": {
					ID:    "d_scale",
					Type:  ir.TypeDecider,
					Title: "Urgency",
					Decider: &ir.Decider{
						Mode:       ir.ModeScale,
						Question:   "How urgent?",
						Levels:     []string{"1 · FYI", "2 · Normal", "3 · Urgent", "4 · Critical"},
						SplitAt:    3,
						HighNextID: "a_high",
						LowNextID:  "a_low",
					},
				},
				"a_high":  {ID: "a_high", Type: ir.TypeAction, Title: "Escalation", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Vendor Urgent"}},
				"a_low":   {ID: "a_low", Type: ir.TypeAction, Title: "Routine", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Vendor Routine"}},
				"a_other": {ID: "a_other", Type: ir.TypeAction, Title: "Inbox", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
			},
		}
		deck, err := dc.GenerateSampleDeck(ctx, "dev-f030-dom", wf)
		if err != nil {
			t.Fatalf("GenerateSampleDeck: %v", err)
		}
		for _, em := range deck {
			if em.ExpectedBin == "Vendor Urgent" || em.ExpectedBin == "Vendor Routine" {
				if !strings.HasSuffix(strings.ToLower(em.FromEmail), "@vendor.example") {
					t.Errorf("scale sample for %s overwrote domain constraint: got %q, want *@vendor.example", em.ExpectedBin, em.FromEmail)
				}
			}
		}
	})
}

func TestDevCoachBuildRuleTurnTwoLetterDeptQuickReplies(t *testing.T) {
	t.Parallel()

	dc := NewDevCoach()
	ctx := context.Background()
	wf, _ := ir.Template("boss_jev")
	gal := db.GALSummary{
		Departments: []db.GALDepartment{
			{Name: "IT", MemberCount: 6},
			{Name: "HR", MemberCount: 4},
			{Name: "QA", MemberCount: 5},
			{Name: "Software Engineering", MemberCount: 10},
		},
	}

	t.Run("IT_quick_reply_resolves_without_looping", func(t *testing.T) {
		r1, err := dc.BuildRuleTurn(ctx, "dev-f032-1", AssistantRequest{
			Workflow:   wf,
			GALSummary: gal,
			Message:    "Archive messages",
		})
		if err != nil || r1.Status != AssistantStatusClarification {
			t.Fatalf("Turn 1 = (%+v, %v), want clarification", r1, err)
		}
		var sawSenderQ bool
		for _, q := range r1.Questions {
			if q.ID == "q_sender" {
				sawSenderQ = true
			}
		}
		if !sawSenderQ {
			t.Fatalf("Turn 1 expected q_sender clarification, got %+v", r1.Questions)
		}

		// Turn 2: user clicks the "IT" quick reply chip.
		r2, err := dc.BuildRuleTurn(ctx, "dev-f032-1", AssistantRequest{
			Workflow:   wf,
			GALSummary: gal,
			History: []AssistantTurn{
				{Role: "user", Content: "Archive messages"},
				{Role: "assistant", Content: r1.Reply},
			},
			Message: "IT",
		})
		if err != nil {
			t.Fatalf("Turn 2 error: %v", err)
		}
		if r2.Status != AssistantStatusClarification {
			t.Fatalf("Turn 2 expected placement clarification, got %+v", r2)
		}
		for _, q := range r2.Questions {
			if q.ID == "q_sender" {
				t.Fatalf("Turn 2 looped q_sender after user clicked IT quick reply: %+v", r2)
			}
		}
		if !strings.Contains(r2.Reply, "IT (6 people)") {
			t.Fatalf("Turn 2 reply = %q, want mention of IT (6 people)", r2.Reply)
		}

		// Turn 3: user answers placement -> ready with dept:IT.
		r3, err := dc.BuildRuleTurn(ctx, "dev-f032-1", AssistantRequest{
			Workflow:   wf,
			GALSummary: gal,
			History: []AssistantTurn{
				{Role: "user", Content: "Archive messages"},
				{Role: "assistant", Content: r1.Reply},
				{Role: "user", Content: "IT"},
				{Role: "assistant", Content: r2.Reply},
			},
			Message: "At top of tree",
		})
		if err != nil || r3.Status != AssistantStatusReady || r3.Proposal == nil {
			t.Fatalf("Turn 3 = (%+v, %v), want ready proposal", r3, err)
		}
		root := r3.Proposal.Nodes[r3.Proposal.SubRootID]
		if root == nil || root.Rule == nil || root.Rule.Value != "dept:IT" {
			t.Fatalf("Turn 3 root rule = %+v, want dept:IT", root)
		}
	})

	for _, tc := range []struct {
		name     string
		message  string
		wantDept string
	}{
		{name: "combined_HR_quick_reply", message: "HR, At top of tree", wantDept: "dept:HR"},
		{name: "combined_QA_quick_reply", message: "QA, Replace current draft", wantDept: "dept:QA"},
		{name: "end_of_sentence_from_IT", message: "At top of tree, archive emails from it", wantDept: "dept:IT"},
		{name: "uppercase_QA_token", message: "Archive QA notifications at top of tree", wantDept: "dept:QA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := dc.BuildRuleTurn(ctx, "dev-f032-"+tc.name, AssistantRequest{
				Workflow:   wf,
				GALSummary: gal,
				Message:    tc.message,
			})
			if err != nil || resp.Status != AssistantStatusReady || resp.Proposal == nil {
				t.Fatalf("%s = (%+v, %v), want ready", tc.name, resp, err)
			}
			root := resp.Proposal.Nodes[resp.Proposal.SubRootID]
			if root == nil || root.Rule == nil || root.Rule.Value != tc.wantDept {
				t.Fatalf("%s root rule = %+v, want %q", tc.name, root, tc.wantDept)
			}
		})
	}

	t.Run("pronoun_it_in_sentence_does_not_falsely_match_IT_dept", func(t *testing.T) {
		resp, err := dc.BuildRuleTurn(ctx, "dev-f032-pronoun", AssistantRequest{
			Workflow:   wf,
			GALSummary: gal,
			Message:    "Keep it in the inbox at top of tree",
		})
		if err != nil || resp.Status != AssistantStatusClarification {
			t.Fatalf("pronoun 'it' should ask q_sender instead of matching IT dept: %+v err=%v", resp, err)
		}
		var sawSenderQ bool
		for _, q := range resp.Questions {
			if q.ID == "q_sender" {
				sawSenderQ = true
			}
		}
		if !sawSenderQ {
			t.Fatalf("expected q_sender when only pronoun 'it' appeared, got %+v", resp.Questions)
		}
	})
}
