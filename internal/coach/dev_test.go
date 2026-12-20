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
