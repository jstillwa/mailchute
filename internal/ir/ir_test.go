package ir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func mustTemplate(t *testing.T, id string) *Workflow {
	t.Helper()
	w, err := Template(id)
	if err != nil {
		t.Fatalf("Template(%q): %v", id, err)
	}
	return w
}

func problemsOf(t *testing.T, err error) []Problem {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want *ValidationError, got %v", err)
	}
	return ve.Problems
}

func wantProblem(t *testing.T, err error, nodeID NodeID, field, substr string) {
	t.Helper()
	for _, p := range problemsOf(t, err) {
		if p.NodeID == nodeID && p.Field == field && strings.Contains(p.Message, substr) {
			return
		}
	}
	t.Fatalf("missing problem %s.%s %q in %v", nodeID, field, substr, err)
}

func TestTemplatesAllValidate(t *testing.T) {
	infos := Templates()
	var ids []string
	for _, info := range infos {
		ids = append(ids, info.ID)
		w := mustTemplate(t, info.ID)
		if err := Validate(w); err != nil {
			t.Errorf("template %s: %v", info.ID, err)
		}
	}
	if want := []string{"empty", "boss_jev", "urgency_scale", "it_ops"}; !slices.Equal(ids, want) {
		t.Fatalf("template ids = %v, want %v", ids, want)
	}
	if _, err := Template("nope"); !errors.Is(err, ErrUnknownTemplate) {
		t.Fatalf("unknown template err = %v", err)
	}
}

func TestTemplateReturnsFreshCopy(t *testing.T) {
	a := mustTemplate(t, "boss_jev")
	a.Nodes["n_boss"].Title = "changed"
	b := mustTemplate(t, "boss_jev")
	if b.Nodes["n_boss"].Title == "changed" {
		t.Fatal("Template shares state between calls")
	}
}

func TestCanonicalJSONRoundTrip(t *testing.T) {
	for _, info := range Templates() {
		w := mustTemplate(t, info.ID)
		data, err := Marshal(w)
		if err != nil {
			t.Fatalf("%s: marshal: %v", info.ID, err)
		}
		back, err := Parse(data)
		if err != nil {
			t.Fatalf("%s: parse: %v", info.ID, err)
		}
		if !reflect.DeepEqual(w, back) {
			t.Fatalf("%s: round trip changed workflow", info.ID)
		}
		again, _ := Marshal(back)
		if !bytes.Equal(data, again) {
			t.Fatalf("%s: encoding is not canonical", info.ID)
		}
	}
}

func TestCanonicalJSONShape(t *testing.T) {
	data, err := Marshal(mustTemplate(t, "boss_jev"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["ir_version"] != float64(1) || doc["root_id"] != "n_boss" {
		t.Fatalf("header = %v %v", doc["ir_version"], doc["root_id"])
	}
	nodes := doc["nodes"].(map[string]any)
	act := nodes["n_act_boss"].(map[string]any)
	if v, ok := act["next_id"]; !ok || v != nil {
		t.Fatalf("open lane must encode as null, got %#v", v)
	}
	choice := nodes["n_dec_main"].(map[string]any)
	if _, ok := choice["yes_next_id"]; ok {
		t.Fatal("choice decider must not encode yesno fields")
	}
	if choice["type"] != "decider" || choice["mode"] != "choice" {
		t.Fatalf("decider header = %v/%v", choice["type"], choice["mode"])
	}
	bucket := choice["buckets"].([]any)[0].(map[string]any)
	if _, ok := bucket["not_here"]; !ok {
		t.Fatal("bucket must use snake_case not_here")
	}
	empty, _ := Marshal(mustTemplate(t, "empty"))
	if string(empty) != `{"ir_version":1,"root_id":null,"nodes":{}}` {
		t.Fatalf("empty = %s", empty)
	}
}

func TestParseIsStrict(t *testing.T) {
	cases := map[string]string{
		"unknown top field":     `{"ir_version":1,"root_id":null,"nodes":{},"extra":1}`,
		"field from other kind": `{"ir_version":1,"root_id":"a","nodes":{"a":{"id":"a","type":"rule","title":"t","field":"from","value":"x","yes_next_id":null,"no_next_id":null,"placement":"archive"}}}`,
		"field from other mode": `{"ir_version":1,"root_id":"a","nodes":{"a":{"id":"a","type":"decider","mode":"yesno","title":"t","question":"q","buckets":[]}}}`,
		"unknown type":          `{"ir_version":1,"root_id":"a","nodes":{"a":{"id":"a","type":"jev","title":"t"}}}`,
		"unknown mode":          `{"ir_version":1,"root_id":"a","nodes":{"a":{"id":"a","type":"decider","mode":"vibes","title":"t"}}}`,
		"trailing data":         `{"ir_version":1,"root_id":null,"nodes":{}} {}`,
		"camelCase":             `{"irVersion":1,"rootId":null,"nodes":{}}`,
	}
	for name, doc := range cases {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: Parse accepted %s", name, doc)
		}
	}
	big := bytes.Repeat([]byte(" "), MaxBytes+1)
	if _, err := Parse(big); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize err = %v", err)
	}
}

func TestValidateStructure(t *testing.T) {
	t.Run("wrong version", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.IRVersion = 2
		wantProblem(t, Validate(w), "", "ir_version", "must be 1")
	})
	t.Run("missing ref", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["n_boss"].Rule.YesNextID = "ghost"
		wantProblem(t, Validate(w), "n_boss", "yes", "missing node")
	})
	t.Run("cycle back to root", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["n_dec_approve"].Decider.NoNextID = "n_boss"
		delete(w.Nodes, "n_act_quote_file")
		wantProblem(t, Validate(w), "n_dec_approve", "no", "root")
	})
	t.Run("shared child", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["n_dec_approve"].Decider.NoNextID = "n_act_news"
		err := Validate(w)
		wantProblem(t, err, "n_dec_main", "b_news", "already has parent")
	})
	t.Run("detached cycle", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["x1"] = ruleNode("x1", "x", FieldFrom, "a", "x2", "")
		w.Nodes["x2"] = ruleNode("x2", "x", FieldFrom, "a", "x1", "")
		wantProblem(t, Validate(w), "x1", "", "not reachable")
	})
	t.Run("orphan", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["lonely"] = actionNode("lonely", "x", keepInbox("", false, false))
		wantProblem(t, Validate(w), "lonely", "", "not reachable")
	})
	t.Run("key mismatch and bad id", func(t *testing.T) {
		w := mustTemplate(t, "empty")
		w.RootID = "a b"
		w.Nodes["a b"] = actionNode("other", "x", keepInbox("", false, false))
		err := Validate(w)
		wantProblem(t, err, "a b", "id", "map key")
		wantProblem(t, err, "a b", "id", "characters")
	})
	t.Run("payload mismatch", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["n_boss"].Action = &Action{Placement: PlacementArchive}
		wantProblem(t, Validate(w), "n_boss", "type", "payload")
	})
	t.Run("stray lane of other mode", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["n_dec_main"].Decider.YesNextID = "n_act_other"
		wantProblem(t, Validate(w), "n_dec_main", "yes_next_id", "does not use")
	})
	t.Run("root empty with nodes", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.RootID = ""
		wantProblem(t, Validate(w), "", "root_id", "empty")
	})
	t.Run("reserved bucket id", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["n_dec_main"].Decider.Buckets[0].ID = BranchOther
		wantProblem(t, Validate(w), "n_dec_main", "buckets", "reserved")
	})
}

// chain builds root -> ... rule nodes of the given length, ending in an
// archive action, so the path holds length+1 nodes.
func chain(rules int, deciderAt map[int]bool) *Workflow {
	w := newWorkflow("s0")
	for i := 0; i < rules; i++ {
		id := NodeID(fmt.Sprintf("s%d", i))
		next := NodeID(fmt.Sprintf("s%d", i+1))
		if deciderAt[i] {
			w.Nodes[id] = deciderNode(id, "yes no", Decider{
				Mode: ModeYesNo, Question: "q?", YesCriteria: "y", NoCriteria: "n", Threshold: 50, YesNextID: next,
			})
		} else {
			w.Nodes[id] = ruleNode(id, "rule", FieldFrom, "a@b.c", next, "")
		}
	}
	end := NodeID(fmt.Sprintf("s%d", rules))
	w.Nodes[end] = actionNode(end, "archive", Action{Placement: PlacementArchive})
	return w
}

func TestValidateCaps(t *testing.T) {
	if err := Validate(chain(MaxDepth-1, nil)); err != nil {
		t.Fatalf("depth %d should pass: %v", MaxDepth, err)
	}
	wantProblem(t, Validate(chain(MaxDepth, nil)), NodeID(fmt.Sprintf("s%d", MaxDepth)), "", fmt.Sprintf("deeper than %d", MaxDepth))

	if err := Validate(chain(4, map[int]bool{0: true, 1: true, 2: true})); err != nil {
		t.Fatalf("3 deciders should pass: %v", err)
	}
	wantProblem(t, Validate(chain(4, map[int]bool{0: true, 1: true, 2: true, 3: true})), "s3", "", "more than 3 AI steps")

	t.Run("node count", func(t *testing.T) {
		w := newWorkflow("r0")
		for i := 0; i <= MaxNodes; i++ {
			id := NodeID(fmt.Sprintf("r%d", i))
			w.Nodes[id] = actionNode(id, "x", keepInbox("", false, false))
		}
		wantProblem(t, Validate(w), "", "nodes", "limit is 200")
	})
	t.Run("byte size", func(t *testing.T) {
		w := mustTemplate(t, "empty")
		w.RootID = "a0"
		big := strings.Repeat("é", MaxTextRunes)
		for i := 0; i < 150; i++ {
			id := NodeID(fmt.Sprintf("a%d", i))
			a := &Action{Placement: PlacementNone, Folder: big, ContinueNext: i < 149}
			if a.ContinueNext {
				a.NextID = NodeID(fmt.Sprintf("a%d", i+1))
			}
			w.Nodes[id] = &Node{ID: id, Type: TypeAction, Title: "t", Action: a}
		}
		wantProblem(t, Validate(w), "", "", "limit is 262144")
	})
	t.Run("buckets", func(t *testing.T) {
		w := mustTemplate(t, "boss_jev")
		d := w.Nodes["n_dec_main"].Decider
		for i := len(d.Buckets); i <= MaxBuckets; i++ {
			d.Buckets = append(d.Buckets, Bucket{ID: fmt.Sprintf("bx%d", i), Name: fmt.Sprintf("B%d", i), Description: "d"})
		}
		wantProblem(t, Validate(w), "n_dec_main", "buckets", "has 21")

		one, err := DeleteBucket(mustTemplate(t, "boss_jev"), "n_dec_main", "b_quotes")
		if err == nil {
			one, err = DeleteBucket(one, "n_dec_main", "b_news")
		}
		if err != nil {
			t.Fatal(err)
		}
		wantProblem(t, Validate(one), "n_dec_main", "buckets", "has 1")
	})
	t.Run("scale levels", func(t *testing.T) {
		w := mustTemplate(t, "urgency_scale")
		d := w.Nodes["u_scale"].Decider
		for len(d.Levels) <= MaxScaleLevels {
			d.Levels = append(d.Levels, fmt.Sprintf("%d · more", len(d.Levels)+1))
		}
		wantProblem(t, Validate(w), "u_scale", "levels", "2–10 levels")
		d.Levels = d.Levels[:10]
		if err := Validate(w); err != nil {
			t.Fatalf("10 levels should pass: %v", err)
		}
		d.SplitAt = 11
		wantProblem(t, Validate(w), "u_scale", "split_at", "both lanes")
		d.SplitAt = 1
		wantProblem(t, Validate(w), "u_scale", "split_at", "both lanes")
	})
}

func TestValidateRules(t *testing.T) {
	setRule := func(field RuleField, value string) *Workflow {
		w := mustTemplate(t, "boss_jev")
		w.Nodes["n_boss"].Rule.Field = field
		w.Nodes["n_boss"].Rule.Value = value
		return w
	}
	ok := map[RuleField]string{
		FieldFrom: "a@b.c", FieldFromGroup: "dept:IT", FieldDomain: "b.c", FieldToCc: "team@b.c", FieldSubjectContains: "invoice, receipt",
		FieldSubjectStarts: "re:", FieldSubjectRegex: `(?i)^invoice #\d+`, FieldIsRSVP: "",
		FieldHasAttachment: "", FieldHasUnsubscribe: "", FieldAgeDays: "7", FieldPreviewContains: "urgent",
		FieldKnownThread: "",
	}
	if len(ok) != 13 || len(RuleFields) != 13 {
		t.Fatalf("expected 13 rule fields")
	}
	for field, value := range ok {
		if err := Validate(setRule(field, value)); err != nil {
			t.Errorf("%s=%q: %v", field, value, err)
		}
	}
	bad := []struct {
		field  RuleField
		value  string
		substr string
	}{
		{"subject_glob", "x", "unknown rule field"},
		{FieldFrom, " , ,", "at least one"},
		{FieldSubjectRegex, "a*", "empty string"},
		{FieldSubjectRegex, "^", "empty string"},
		{FieldSubjectRegex, "(foo)?", "empty string"},
		{FieldSubjectRegex, "(unclosed", "does not compile"},
		{FieldSubjectRegex, strings.Repeat("a", MaxRegexRunes+1), "longer than 256"},
		{FieldSubjectRegex, "", "required"},
		{FieldAgeDays, "seven", "whole number"},
		{FieldAgeDays, "-1", "whole number"},
		{FieldAgeDays, "3651", "whole number"},
		{FieldFrom, "a\x00b", "control"},
	}
	for _, c := range bad {
		err := Validate(setRule(c.field, c.value))
		found := false
		for _, p := range problemsOf(t, err) {
			if p.NodeID == "n_boss" && strings.Contains(p.Message, c.substr) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s=%q: want %q in %v", c.field, c.value, c.substr, err)
		}
	}
	if err := Validate(setRule(FieldSubjectRegex, strings.Repeat("é", MaxRegexRunes))); err != nil {
		t.Errorf("256-rune regex should pass: %v", err)
	}
}

func TestValidateDeciders(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	d := w.Nodes["n_dec_main"].Decider
	d.Caution = "reckless"
	d.Buckets[1].Name = " receipts & bills "
	d.Buckets[2].Description = ""
	err := Validate(w)
	wantProblem(t, err, "n_dec_main", "caution", "cautious")
	wantProblem(t, err, "n_dec_main", "buckets.b_quotes.name", "duplicate")
	wantProblem(t, err, "n_dec_main", "buckets.b_news.description", "required")

	w = mustTemplate(t, "boss_jev")
	w.Nodes["n_dec_main"].Decider.OtherNextID = ""
	delete(w.Nodes, "n_act_other")
	wantProblem(t, Validate(w), "n_dec_main", "other_next_id", "must lead")

	w = mustTemplate(t, "boss_jev")
	yn := w.Nodes["n_dec_approve"].Decider
	yn.Threshold = 95
	yn.Question = " "
	err = Validate(w)
	wantProblem(t, err, "n_dec_approve", "threshold", "30–90")
	wantProblem(t, err, "n_dec_approve", "question", "required")
}

func TestValidateActions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(a *Action)
		field  string
		substr string
	}{
		{"continue on placement", func(a *Action) { a.ContinueNext = true }, "continue_next", "only allowed when placement is none"},
		{"empty folder", func(a *Action) { a.Folder = "" }, "folder", "needs a folder"},
		{"inbox alias", func(a *Action) { a.Folder = "INBOX" }, "folder", "cannot target"},
		{"deleted items alias", func(a *Action) { a.Folder = "Deleted Items/Old" }, "folder", "cannot target"},
		{"deleteditems alias", func(a *Action) { a.Folder = "deleteditems" }, "folder", "cannot target"},
		{"dot segment", func(a *Action) { a.Folder = "Work/../Inbox" }, "folder", "segment"},
		{"empty segment", func(a *Action) { a.Folder = "Work//Bills" }, "folder", "segment"},
		{"control folder", func(a *Action) { a.Folder = "Bills\n" }, "folder", "control"},
		{"reserved category", func(a *Action) { a.Category = "triage:Processed" }, "category", "reserved"},
		{"comma category", func(a *Action) { a.Category = "a,b" }, "category", "commas"},
		{"bad placement", func(a *Action) { a.Placement = "shred" }, "placement", "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := mustTemplate(t, "boss_jev")
			c.mutate(w.Nodes["n_act_receipts"].Action)
			wantProblem(t, Validate(w), "n_act_receipts", c.field, c.substr)
		})
	}

	w := mustTemplate(t, "boss_jev")
	a := w.Nodes["n_act_other"].Action
	a.Placement = PlacementNone
	a.TrackThread = true
	wantProblem(t, Validate(w), "n_act_other", "track_thread", "needs a placement")

	w = mustTemplate(t, "boss_jev")
	w.Nodes["n_act_other"].Action.NextID = "n_act_news"
	wantProblem(t, Validate(w), "n_act_other", "next_id", "continue_next is false")

	w = mustTemplate(t, "boss_jev")
	w.Nodes["n_act_receipts"].Action.Folder = "Finance/Receipts & Bills"
	if err := Validate(w); err != nil {
		t.Fatalf("nested folder should pass: %v", err)
	}
}

func TestPublishWarnings(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	if got := PublishWarnings(w); len(got) != 0 {
		t.Fatalf("boss template warnings = %v", got)
	}
	w.Nodes["n_act_news"].Action = &Action{Placement: PlacementDelete}
	got := PublishWarnings(w)
	wantMsg := `AI step "AI Sort into Buckets" can send mail to Deleted Items through "Move to Newsletters + Mark Read"`
	if len(got) != 1 ||
		got[0].Kind != WarnAIDelete ||
		got[0].SourceNodeID != "n_dec_main" ||
		got[0].SourceNodeTitle != "AI Sort into Buckets" ||
		got[0].NodeID != "n_act_news" ||
		got[0].NodeTitle != "Move to Newsletters + Mark Read" ||
		got[0].Message != wantMsg {
		t.Fatalf("warnings = %+v", got)
	}
	t.Run("blank or whitespace title falls back to node ID", func(t *testing.T) {
		wb := mustTemplate(t, "boss_jev")
		wb.Nodes["n_dec_main"].Title = "   "
		wb.Nodes["n_act_news"].Title = ""
		wb.Nodes["n_act_news"].Action = &Action{Placement: PlacementDelete}
		got := PublishWarnings(wb)
		wantMsg := `AI step "n_dec_main" can send mail to Deleted Items through "n_act_news"`
		if len(got) != 1 ||
			got[0].Kind != WarnAIDelete ||
			got[0].SourceNodeID != "n_dec_main" ||
			got[0].SourceNodeTitle != "n_dec_main" ||
			got[0].NodeID != "n_act_news" ||
			got[0].NodeTitle != "n_act_news" ||
			got[0].Message != wantMsg {
			t.Fatalf("blank title warnings = %+v", got)
		}
	})
	// A delete reached only through deterministic rules is not warned.
	w = mustTemplate(t, "boss_jev")
	w.Nodes["n_act_boss"].Action = &Action{Placement: PlacementDelete}
	if got := PublishWarnings(w); len(got) != 0 {
		t.Fatalf("rule->delete should not warn: %v", got)
	}
}

func newAction(id NodeID, p Placement) *Node {
	return actionNode(id, "act "+string(id), Action{Placement: p, Folder: map[bool]string{true: "Bills"}[p == PlacementMoveFolder]})
}

func TestAddChild(t *testing.T) {
	w := mustTemplate(t, "empty")
	w1, err := AddChild(w, "", "", ruleNode("r", "from boss", FieldFrom, "boss@x.y", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Nodes) != 0 || w.RootID != "" {
		t.Fatal("AddChild mutated its input")
	}
	if w1.RootID != "r" {
		t.Fatalf("root = %q", w1.RootID)
	}
	w2, err := AddChild(w1, "r", BranchYes, newAction("keep", PlacementKeepInbox))
	if err != nil {
		t.Fatal(err)
	}
	if w2.Nodes["r"].Rule.YesNextID != "keep" || w1.Nodes["r"].Rule.YesNextID != "" {
		t.Fatal("lane not set on copy only")
	}
	if _, err := AddChild(w2, "r", BranchYes, newAction("x", PlacementArchive)); !errors.Is(err, ErrBranchOccupied) {
		t.Fatalf("occupied err = %v", err)
	}
	if _, err := AddChild(w2, "r", "maybe", newAction("x", PlacementArchive)); !errors.Is(err, ErrUnknownBranch) {
		t.Fatalf("unknown branch err = %v", err)
	}
	if _, err := AddChild(w2, "keep", BranchContinue, newAction("x", PlacementArchive)); !errors.Is(err, ErrUnknownBranch) {
		t.Fatalf("terminal action lane err = %v", err)
	}
	if _, err := AddChild(w2, "r", BranchNo, newAction("keep", PlacementArchive)); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("duplicate err = %v", err)
	}
	if _, err := AddChild(w2, "", "", newAction("x", PlacementArchive)); !errors.Is(err, ErrRootAlreadyExists) {
		t.Fatalf("second root err = %v", err)
	}
	if _, err := AddChild(w2, "ghost", BranchNo, newAction("x", PlacementArchive)); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("missing parent err = %v", err)
	}
	withLane := ruleNode("y", "t", FieldFrom, "a", "keep", "")
	if _, err := AddChild(w2, "r", BranchNo, withLane); !errors.Is(err, ErrNewNodeHasLanes) {
		t.Fatalf("lane err = %v", err)
	}
	if _, err := AddChild(w2, "r", BranchNo, &Node{ID: "bad", Type: TypeDecider}); err == nil {
		t.Fatal("payload-less node accepted")
	}
	if _, err := AddChild(w2, "r", BranchNo, newAction("bad id!", PlacementArchive)); err == nil {
		t.Fatal("invalid id accepted")
	}

	full := mustTemplate(t, "empty")
	full.RootID = "c0"
	for i := 0; i < MaxNodes; i++ {
		id := NodeID(fmt.Sprintf("c%d", i))
		full.Nodes[id] = &Node{ID: id, Type: TypeAction, Title: "t", Action: &Action{Placement: PlacementNone, ContinueNext: true}}
		if i > 0 {
			full.Nodes[NodeID(fmt.Sprintf("c%d", i-1))].Action.NextID = id
		}
	}
	if _, err := AddChild(full, "c199", BranchContinue, newAction("over", PlacementArchive)); err == nil {
		t.Fatal("AddChild exceeded MaxNodes")
	}
}

func TestInsertBefore(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	guard := ruleNode("guard", "VIP?", FieldDomain, "vip.example", "", "")
	w1, err := InsertBefore(w, "n_boss", guard)
	if err != nil {
		t.Fatal(err)
	}
	if w1.RootID != "guard" || w1.Nodes["guard"].Rule.NoNextID != "n_boss" || w.RootID != "n_boss" {
		t.Fatalf("root splice wrong: root=%q no=%q", w1.RootID, w1.Nodes["guard"].Rule.NoNextID)
	}

	choice := deciderNode("pick", "AI", Decider{Mode: ModeChoice, Caution: CautionBalanced})
	w2, err := InsertBefore(w, "n_act_news", choice)
	if err != nil {
		t.Fatal(err)
	}
	if next := w2.Nodes["n_dec_main"].Decider.Buckets[2].NextID; next != "pick" {
		t.Fatalf("parent lane = %q", next)
	}
	if w2.Nodes["pick"].Decider.OtherNextID != "n_act_news" {
		t.Fatal("choice fallback must be other lane")
	}

	scale := deciderNode("sc", "rate", Decider{Mode: ModeScale, SplitAt: 2, Levels: []string{"a", "b"}})
	w3, err := InsertBefore(w, "n_act_other", scale)
	if err != nil || w3.Nodes["sc"].Decider.LowNextID != "n_act_other" {
		t.Fatalf("scale fallback: %v", err)
	}

	yn := deciderNode("yn", "q", Decider{Mode: ModeYesNo, Threshold: 50})
	w4, err := InsertBefore(w, "n_act_other", yn)
	if err != nil || w4.Nodes["yn"].Decider.NoNextID != "n_act_other" {
		t.Fatalf("yesno fallback: %v", err)
	}

	tag := actionNode("tag", "Tag", Action{Placement: PlacementNone, Category: "Seen"})
	w5, err := InsertBefore(w, "n_act_other", tag)
	if err != nil {
		t.Fatal(err)
	}
	if a := w5.Nodes["tag"].Action; !a.ContinueNext || a.NextID != "n_act_other" {
		t.Fatalf("modifier action fallback = %+v", a)
	}
	if err := Validate(w5); err != nil {
		t.Fatalf("after inserting modifier: %v", err)
	}
	if _, err := InsertBefore(w, "n_act_other", newAction("arch", PlacementArchive)); !errors.Is(err, ErrTerminalAction) {
		t.Fatalf("terminal insert err = %v", err)
	}
	if _, err := InsertBefore(w, "ghost", newAction("t2", PlacementNone)); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("missing target err = %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestUpdateNode(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	w1, err := UpdateNode(w, "n_boss", NodePatch{Title: ptr("From the CEO?"), Value: ptr("ceo@example.com")})
	if err != nil {
		t.Fatal(err)
	}
	if w1.Nodes["n_boss"].Title != "From the CEO?" || w1.Nodes["n_boss"].Rule.Value != "ceo@example.com" {
		t.Fatal("patch not applied")
	}
	if w.Nodes["n_boss"].Title == "From the CEO?" {
		t.Fatal("UpdateNode mutated input")
	}
	if _, err := UpdateNode(w, "n_boss", NodePatch{Folder: ptr("x")}); !errors.Is(err, ErrPatchNotForType) {
		t.Fatalf("cross-type patch err = %v", err)
	}
	w2, err := UpdateNode(w, "n_dec_main", NodePatch{Buckets: []BucketPatch{{ID: "b_news", Name: ptr("Reading")}}})
	if err != nil || w2.Nodes["n_dec_main"].Decider.Buckets[2].Name != "Reading" {
		t.Fatalf("bucket patch: %v", err)
	}
	if w.Nodes["n_dec_main"].Decider.Buckets[2].Name != "Newsletters" {
		t.Fatal("bucket patch leaked into input")
	}
	if _, err := UpdateNode(w, "n_dec_main", NodePatch{Buckets: []BucketPatch{{ID: "zzz", Name: ptr("x")}}}); !errors.Is(err, ErrBucketNotFound) {
		t.Fatalf("missing bucket err = %v", err)
	}
	w3, err := UpdateNode(w, "n_dec_approve", NodePatch{Threshold: ptr(70)})
	if err != nil || w3.Nodes["n_dec_approve"].Decider.Threshold != 70 {
		t.Fatalf("threshold patch: %v", err)
	}
	w4, err := UpdateNode(mustTemplate(t, "urgency_scale"), "u_scale", NodePatch{Levels: []string{"low", "mid", "high"}, SplitAt: ptr(2)})
	if err != nil || len(w4.Nodes["u_scale"].Decider.Levels) != 3 {
		t.Fatalf("levels patch: %v", err)
	}

	// continue_next only with placement none.
	if _, err := UpdateNode(w, "n_act_other", NodePatch{ContinueNext: ptr(true)}); !errors.Is(err, ErrTerminalAction) {
		t.Fatalf("continue on keep_inbox err = %v", err)
	}
	w5, err := UpdateNode(w, "n_act_other", NodePatch{Placement: ptr(PlacementNone), ContinueNext: ptr(true)})
	if err != nil || !w5.Nodes["n_act_other"].Action.ContinueNext {
		t.Fatalf("modifier toggle: %v", err)
	}
	w6, err := AddChild(w5, "n_act_other", BranchContinue, newAction("then", PlacementArchive))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateNode(w6, "n_act_other", NodePatch{Placement: ptr(PlacementArchive)}); !errors.Is(err, ErrBranchOccupied) {
		t.Fatalf("terminal placement with continuation err = %v", err)
	}
	if _, err := UpdateNode(w6, "n_act_other", NodePatch{ContinueNext: ptr(false)}); !errors.Is(err, ErrBranchOccupied) {
		t.Fatalf("continue off with continuation err = %v", err)
	}
	w7, err := UpdateNode(w5, "n_act_other", NodePatch{Placement: ptr(PlacementArchive)})
	if err != nil || w7.Nodes["n_act_other"].Action.ContinueNext {
		t.Fatalf("terminal placement must clear continue_next: %v", err)
	}
	if _, err := UpdateNode(w, "ghost", NodePatch{}); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("missing node err = %v", err)
	}
}

func TestDeleteSubtree(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	w1, err := DeleteSubtree(w, "n_dec_main")
	if err != nil {
		t.Fatal(err)
	}
	if len(w1.Nodes) != 2 || w1.Nodes["n_boss"].Rule.NoNextID != "" {
		t.Fatalf("remaining = %d nodes, lane=%q", len(w1.Nodes), w1.Nodes["n_boss"].Rule.NoNextID)
	}
	if len(w.Nodes) != 9 {
		t.Fatal("DeleteSubtree mutated input")
	}
	w2, err := DeleteSubtree(w, "n_boss")
	if err != nil || w2.RootID != "" || len(w2.Nodes) != 0 {
		t.Fatalf("delete root: %v root=%q n=%d", err, w2.RootID, len(w2.Nodes))
	}
	if _, err := DeleteSubtree(w, "ghost"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("missing err = %v", err)
	}
}

func TestBucketOps(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	w1, err := AddBucket(w, "n_dec_main", Bucket{ID: "b_travel", Name: "Travel", Description: "Flights"})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(w1.Nodes["n_dec_main"].Decider.Buckets); n != 4 || len(w.Nodes["n_dec_main"].Decider.Buckets) != 3 {
		t.Fatalf("bucket count = %d", n)
	}
	if _, err := AddBucket(w1, "n_dec_main", Bucket{ID: "b_travel", Name: "Dup"}); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("dup bucket err = %v", err)
	}
	if _, err := AddBucket(w1, "n_dec_main", Bucket{ID: BranchOther, Name: "Other2"}); err == nil {
		t.Fatal("reserved bucket id accepted")
	}
	if _, err := AddBucket(w1, "n_boss", Bucket{ID: "x", Name: "x"}); !errors.Is(err, ErrNotChoiceDecider) {
		t.Fatalf("non-choice err = %v", err)
	}
	if _, err := AddBucket(w1, "n_dec_main", Bucket{ID: "x", Name: "x", NextID: "n_boss"}); !errors.Is(err, ErrNewNodeHasLanes) {
		t.Fatalf("bucket with lane err = %v", err)
	}
	cur := w1
	for i := 4; i < MaxBuckets; i++ {
		cur, err = AddBucket(cur, "n_dec_main", Bucket{ID: fmt.Sprintf("bb%d", i), Name: fmt.Sprintf("B%d", i), Description: "d"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := AddBucket(cur, "n_dec_main", Bucket{ID: "one_more", Name: "x"}); !errors.Is(err, ErrTooManyBuckets) {
		t.Fatalf("bucket cap err = %v", err)
	}

	w2, err := DeleteBucket(w, "n_dec_main", "b_quotes")
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []NodeID{"n_dec_approve", "n_act_quote_inbox", "n_act_quote_file"} {
		if w2.Nodes[gone] != nil {
			t.Fatalf("%s survived bucket delete", gone)
		}
	}
	if err := Validate(w2); err != nil {
		t.Fatalf("after bucket delete: %v", err)
	}
	if _, err := DeleteBucket(w, "n_dec_main", "nope"); !errors.Is(err, ErrBucketNotFound) {
		t.Fatalf("missing bucket err = %v", err)
	}
}

func TestCollectBins(t *testing.T) {
	got := CollectBins(mustTemplate(t, "boss_jev"))
	want := []string{"Inbox", "Receipts & Bills", "Quotes & Estimates", "Newsletters"}
	if !slices.Equal(got, want) {
		t.Fatalf("bins = %v, want %v", got, want)
	}
	w := mustTemplate(t, "boss_jev")
	w.Nodes["n_act_other"].Action.Placement = PlacementArchive
	w.Nodes["n_act_boss"].Action.Placement = PlacementDelete
	got = CollectBins(w)
	want = []string{"Inbox", "Deleted Items", "Receipts & Bills", "Quotes & Estimates", "Newsletters", "Archive"}
	if !slices.Equal(got, want) {
		t.Fatalf("bins = %v, want %v", got, want)
	}
	if got := CollectBins(mustTemplate(t, "empty")); !slices.Equal(got, []string{"Inbox"}) {
		t.Fatalf("empty bins = %v", got)
	}
}

func TestPathsIntoBin(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	got := PathsIntoBin(w, "Quotes & Estimates")
	want := [][]PathStep{{
		{"n_boss", BranchNo}, {"n_dec_main", "b_quotes"}, {"n_dec_approve", BranchNo}, {"n_act_quote_file", ""},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths = %v", got)
	}
	inbox := PathsIntoBin(w, BinInbox)
	if len(inbox) != 3 {
		t.Fatalf("inbox paths = %v", inbox)
	}
	// An open lane leaves mail in Inbox.
	w1, _ := DeleteSubtree(w, "n_act_news")
	if n := len(PathsIntoBin(w1, BinInbox)); n != 4 {
		t.Fatalf("inbox paths with open lane = %d", n)
	}
	if got := PathsIntoBin(w, "Nowhere"); got != nil {
		t.Fatalf("unknown bin = %v", got)
	}
	if got := PathsIntoBin(mustTemplate(t, "empty"), BinInbox); len(got) != 1 {
		t.Fatalf("empty workflow inbox paths = %v", got)
	}
}

func TestBranchesAndSetBranch(t *testing.T) {
	w := mustTemplate(t, "boss_jev")
	b := w.Nodes["n_dec_main"].Branches()
	if len(b) != 4 || b[3].ID != BranchOther || b[0].Label != "Receipts & Bills" {
		t.Fatalf("choice branches = %v", b)
	}
	if got := w.Nodes["n_act_boss"].Branches(); got != nil {
		t.Fatalf("terminal action branches = %v", got)
	}
	sc := mustTemplate(t, "urgency_scale").Nodes["u_scale"]
	sc.Decider.HighLabel, sc.Decider.LowLabel = "", ""
	if got := sc.Branches(); got[0].Label != "High (3+)" || got[1].Label != "Low (1–2)" {
		t.Fatalf("default scale labels = %v", got)
	}
	if err := w.Nodes["n_boss"].SetBranch("high", "x"); !errors.Is(err, ErrUnknownBranch) {
		t.Fatalf("SetBranch err = %v", err)
	}
}

func TestFolderPathDepthLimitShared(t *testing.T) {
	okSegs := make([]string, MaxFolderDepth)
	for i := range okSegs {
		okSegs[i] = "f"
	}
	if segs, err := SplitFolderPath(strings.Join(okSegs, "/")); err != nil || len(segs) != MaxFolderDepth {
		t.Fatalf("expected %d segments to pass, got len=%d err=%v", MaxFolderDepth, len(segs), err)
	}
	tooDeep := make([]string, MaxFolderDepth+1)
	for i := range tooDeep {
		tooDeep[i] = "f"
	}
	if _, err := SplitFolderPath(strings.Join(tooDeep, "/")); err == nil {
		t.Fatalf("expected error when exceeding MaxFolderDepth=%d", MaxFolderDepth)
	}
}

func TestFromGroupValidationAndSpliceSubtree(t *testing.T) {
	if !ValidRuleField(FieldFromGroup) || ValidRuleField("bogus") {
		t.Fatal("ValidRuleField mismatch")
	}
	for _, good := range []string{"dept:Software Engineering", "group:grp-123"} {
		w := newWorkflow("r", ruleNode("r", "Team", FieldFromGroup, good, "", ""))
		if err := Validate(w); err != nil {
			t.Fatalf("expected valid from_group %q, got %v", good, err)
		}
	}
	for _, bad := range []string{"", "dept:", "group:", "team:sw", "dept:" + strings.Repeat("a", 160)} {
		w := newWorkflow("r", ruleNode("r", "Team", FieldFromGroup, bad, "", ""))
		if err := Validate(w); err == nil {
			t.Fatalf("expected invalid from_group %q", bad)
		}
	}

	// SpliceSubtree mode == "top" with colliding ID ("n_boss") re-IDs safely and links old root to fallback.
	base := mustTemplate(t, "boss_jev")
	sub := map[NodeID]*Node{
		"n_boss":  ruleNode("n_boss", "Software Team", FieldFromGroup, "dept:Software Engineering", "sub_act", ""),
		"sub_act": actionNode("sub_act", "Keep in Inbox", keepInbox("Team", true, false)),
	}
	mergedTop, err := SpliceSubtree(base, "top", "", "", "n_boss", sub)
	if err != nil {
		t.Fatalf("SpliceSubtree(top): %v", err)
	}
	if mergedTop.RootID == "n_boss" {
		t.Fatal("expected colliding subRootID n_boss to be re-IDed")
	}
	newRoot := mergedTop.Nodes[mergedTop.RootID]
	if newRoot == nil || newRoot.Rule == nil || newRoot.Rule.NoNextID != "n_boss" {
		t.Fatalf("expected old root n_boss attached to new root No lane, got %+v", newRoot)
	}

	// SpliceSubtree mode == "open_lane" attaches onto an open lane.
	openBase := newWorkflow("r", ruleNode("r", "Root", FieldFrom, "a@b.c", "", ""))
	splicedLane, err := SpliceSubtree(openBase, "open_lane", "r", BranchYes, "n_leaf", map[NodeID]*Node{
		"n_leaf": actionNode("n_leaf", "Archive", Action{Placement: PlacementArchive}),
	})
	if err != nil {
		t.Fatalf("SpliceSubtree(open_lane): %v", err)
	}
	if splicedLane.Nodes["r"].Rule.YesNextID != "n_leaf" {
		t.Fatalf("expected YesNextID=n_leaf, got %q", splicedLane.Nodes["r"].Rule.YesNextID)
	}

	// Occupied lane fails.
	if _, err := SpliceSubtree(splicedLane, "open_lane", "r", BranchYes, "n_leaf2", map[NodeID]*Node{
		"n_leaf2": actionNode("n_leaf2", "Archive", Action{Placement: PlacementArchive}),
	}); !errors.Is(err, ErrBranchOccupied) {
		t.Fatalf("expected ErrBranchOccupied, got %v", err)
	}

	// SpliceSubtree mode == "replace" replaces workflow completely.
	replaced, err := SpliceSubtree(base, "replace", "", "", "only", map[NodeID]*Node{
		"only": actionNode("only", "Keep", keepInbox("", false, false)),
	})
	if err != nil || replaced.RootID != "only" || len(replaced.Nodes) != 1 {
		t.Fatalf("SpliceSubtree(replace) failed: %+v err=%v", replaced, err)
	}

	// Regression [herdr-c3ui]: LLM sets no_next_id directly to existing root on mode=top.
	alreadyLinked := map[NodeID]*Node{
		"exec_rule": ruleNode("exec_rule", "From Executives", FieldFrom, "amercer@example.com, jvance@example.com", "exec_act", "n_boss"),
		"exec_act":  actionNode("exec_act", "Keep in Inbox + Executive", keepInbox("Executive", true, false)),
	}
	mergedLinked, err := SpliceSubtree(base, "top", "", "", "exec_rule", alreadyLinked)
	if err != nil {
		t.Fatalf("SpliceSubtree(top already-linked): %v", err)
	}
	if mergedLinked.RootID != "exec_rule" || mergedLinked.Nodes["exec_rule"].Rule.NoNextID != "n_boss" {
		t.Fatalf("expected exec_rule -> No -> n_boss, got root=%q no=%q", mergedLinked.RootID, mergedLinked.Nodes["exec_rule"].Rule.NoNextID)
	}

	// Regression [herdr-c3ui]: LLM attaches a plain Keep-in-Inbox placeholder on no_next_id on mode=top.
	withPlaceholder := map[NodeID]*Node{
		"exec_rule":  ruleNode("exec_rule", "From Executives", FieldFrom, "amercer@example.com", "exec_act", "dummy_keep"),
		"exec_act":   actionNode("exec_act", "Keep in Inbox + Executive", keepInbox("Executive", true, false)),
		"dummy_keep": actionNode("dummy_keep", "Keep in Inbox", keepInbox("", false, false)),
	}
	mergedClean, err := SpliceSubtree(base, "top", "", "", "exec_rule", withPlaceholder)
	if err != nil {
		t.Fatalf("SpliceSubtree(top placeholder): %v", err)
	}
	if mergedClean.Nodes["exec_rule"].Rule.NoNextID != "n_boss" {
		t.Fatalf("expected placeholder replaced with n_boss, got %q", mergedClean.Nodes["exec_rule"].Rule.NoNextID)
	}
	if _, exists := mergedClean.Nodes["dummy_keep"]; exists {
		t.Fatal("expected redundant dummy_keep placeholder to be pruned")
	}

	// Regression [herdr-c3ui]: mode == "insert_before" splices between two existing nodes.
	itBase := mustTemplate(t, "it_ops")
	beforeSub := map[NodeID]*Node{
		"exec_rule": ruleNode("exec_rule", "From Executives", FieldFrom, "amercer@example.com", "exec_act", ""),
		"exec_act":  actionNode("exec_act", "Keep in Inbox + Executive", keepInbox("Executive", true, false)),
	}
	splicedMid, err := SpliceSubtree(itBase, "insert_before", "it_rsvp", "", "exec_rule", beforeSub)
	if err != nil {
		t.Fatalf("SpliceSubtree(insert_before): %v", err)
	}
	if splicedMid.Nodes["it_guard"].Rule.NoNextID != "exec_rule" {
		t.Fatalf("expected it_guard.No -> exec_rule, got %q", splicedMid.Nodes["it_guard"].Rule.NoNextID)
	}
	if splicedMid.Nodes["exec_rule"].Rule.NoNextID != "it_rsvp" {
		t.Fatalf("expected exec_rule.No -> it_rsvp, got %q", splicedMid.Nodes["exec_rule"].Rule.NoNextID)
	}
}

func TestCanonicalFallbackEnforcementInSpliceSubtree(t *testing.T) {
	base := mustTemplate(t, "boss_jev")

	// Verify FallbackBranch() canonical mapping across all node types.
	if fb, ok := ruleNode("r", "R", FieldFrom, "a@b.c", "", "").FallbackBranch(); !ok || fb != BranchNo {
		t.Fatalf("rule FallbackBranch = (%q, %v)", fb, ok)
	}
	if fb, ok := mustTemplate(t, "urgency_scale").Nodes["u_scale"].FallbackBranch(); !ok || fb != BranchLow {
		t.Fatalf("scale FallbackBranch = (%q, %v)", fb, ok)
	}
	if fb, ok := base.Nodes["n_dec_main"].FallbackBranch(); !ok || fb != BranchOther {
		t.Fatalf("choice FallbackBranch = (%q, %v)", fb, ok)
	}
	if fb, ok := base.Nodes["n_act_boss"].FallbackBranch(); ok || fb != "" {
		t.Fatalf("terminal action FallbackBranch = (%q, %v)", fb, ok)
	}

	// (a) Open canonical fallback on Scale (Low) and Choice (Other) succeed.
	scaleSub := map[NodeID]*Node{
		"sc": deciderNode("sc", "Urgency", Decider{
			Mode: ModeScale, Question: "Urgent?", Levels: []string{"Low", "High"}, SplitAt: 2,
			HighNextID: "sc_act",
		}),
		"sc_act": actionNode("sc_act", "Keep", keepInbox("Urgent", true, false)),
	}
	if merged, err := SpliceSubtree(base, "top", "", "", "sc", scaleSub); err != nil || merged.Nodes["sc"].Decider.LowNextID != "n_boss" {
		t.Fatalf("scale open Low lane failed: err=%v", err)
	}

	choiceSub := map[NodeID]*Node{
		"ch": deciderNode("ch", "Topic", Decider{
			Mode: ModeChoice, Caution: CautionBalanced,
			Buckets: []Bucket{
				{ID: "b1", Name: "VIP", Description: "VIP mail", NextID: "ch_act"},
				{ID: "b2", Name: "Billing", Description: "Bills", NextID: "ch_act2"},
			},
		}),
		"ch_act":  actionNode("ch_act", "Keep", keepInbox("VIP", true, false)),
		"ch_act2": actionNode("ch_act2", "Archive", Action{Placement: PlacementArchive}),
	}
	if merged, err := SpliceSubtree(base, "top", "", "", "ch", choiceSub); err != nil || merged.Nodes["ch"].Decider.OtherNextID != "n_boss" {
		t.Fatalf("choice open Other lane failed: err=%v", err)
	}

	// (b) Prelinked canonical fallback on Scale (Low -> n_boss) and Choice (Other -> n_boss) succeed.
	scalePre := map[NodeID]*Node{
		"sc": deciderNode("sc", "Urgency", Decider{
			Mode: ModeScale, Question: "Urgent?", Levels: []string{"Low", "High"}, SplitAt: 2,
			HighNextID: "sc_act", LowNextID: "n_boss",
		}),
		"sc_act": actionNode("sc_act", "Keep", keepInbox("Urgent", true, false)),
	}
	if _, err := SpliceSubtree(base, "top", "", "", "sc", scalePre); err != nil {
		t.Fatalf("scale prelinked Low lane failed: %v", err)
	}

	choicePre := map[NodeID]*Node{
		"ch": deciderNode("ch", "Topic", Decider{
			Mode: ModeChoice, Caution: CautionBalanced,
			Buckets: []Bucket{
				{ID: "b1", Name: "VIP", Description: "VIP mail", NextID: "ch_act"},
				{ID: "b2", Name: "Billing", Description: "Bills", NextID: "ch_act2"},
			},
			OtherNextID: "n_boss",
		}),
		"ch_act":  actionNode("ch_act", "Keep", keepInbox("VIP", true, false)),
		"ch_act2": actionNode("ch_act2", "Archive", Action{Placement: PlacementArchive}),
	}
	if _, err := SpliceSubtree(base, "top", "", "", "ch", choicePre); err != nil {
		t.Fatalf("choice prelinked Other lane failed: %v", err)
	}

	// (d) Rejected when target (n_boss) is linked ONLY through Yes, High, or a named Choice bucket,
	// whether the canonical fallback is open OR dead-ends elsewhere.
	badCases := []struct {
		name string
		sub  map[NodeID]*Node
	}{
		{
			name: "rule_yes_only_open_no",
			sub: map[NodeID]*Node{
				"r": ruleNode("r", "Bad", FieldFrom, "x@y.z", "n_boss", ""),
			},
		},
		{
			name: "rule_yes_only_deadend_no",
			sub: map[NodeID]*Node{
				"r":      ruleNode("r", "Bad", FieldFrom, "x@y.z", "n_boss", "r_arch"),
				"r_arch": actionNode("r_arch", "Archive", Action{Placement: PlacementArchive}),
			},
		},
		{
			name: "scale_high_only_open_low",
			sub: map[NodeID]*Node{
				"sc": deciderNode("sc", "Bad Scale", Decider{
					Mode: ModeScale, Question: "Urgent?", Levels: []string{"Low", "High"}, SplitAt: 2,
					HighNextID: "n_boss",
				}),
			},
		},
		{
			name: "scale_high_only_deadend_low",
			sub: map[NodeID]*Node{
				"sc": deciderNode("sc", "Bad Scale", Decider{
					Mode: ModeScale, Question: "Urgent?", Levels: []string{"Low", "High"}, SplitAt: 2,
					HighNextID: "n_boss", LowNextID: "sc_arch",
				}),
				"sc_arch": actionNode("sc_arch", "Archive", Action{Placement: PlacementArchive}),
			},
		},
		{
			name: "choice_bucket_only_deadend_other",
			sub: map[NodeID]*Node{
				"ch": deciderNode("ch", "Bad Choice", Decider{
					Mode: ModeChoice, Caution: CautionBalanced,
					Buckets: []Bucket{
						{ID: "b1", Name: "VIP", Description: "VIP", NextID: "n_boss"},
						{ID: "b2", Name: "Billing", Description: "Bills", NextID: "ch_act2"},
					},
					OtherNextID: "ch_arch",
				}),
				"ch_act2": actionNode("ch_act2", "Keep", keepInbox("Billing", false, false)),
				"ch_arch": actionNode("ch_arch", "Archive", Action{Placement: PlacementArchive}),
			},
		},
	}
	for _, tc := range badCases {
		if _, err := SpliceSubtree(base, "top", "", "", sortedNodeMapKeys(tc.sub)[0], tc.sub); err == nil {
			t.Fatalf("%s: expected SpliceSubtree to reject non-fallback linkage to existing root", tc.name)
		}
	}
}

func andNode(id NodeID, title string, branches ...AndBranch) *Node {
	return &Node{ID: id, Type: TypeAnd, Title: title, And: &And{Branches: branches}}
}

func integrationNode(id NodeID, title string, cfg Integration) *Node {
	return &Node{ID: id, Type: TypeIntegration, Title: title, Integration: &cfg}
}

func wantProblemMatching(t *testing.T, err error, desc string, match func(Problem) bool) {
	t.Helper()
	for _, p := range problemsOf(t, err) {
		if match(p) {
			return
		}
	}
	t.Fatalf("missing problem (%s) in %v", desc, err)
}

func containsAnyCI(s string, subs ...string) bool {
	low := strings.ToLower(s)
	for _, sub := range subs {
		if strings.Contains(low, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

func TestAndAndIntegrationConstants(t *testing.T) {
	if TypeAnd != "and" {
		t.Fatalf("TypeAnd = %q, want %q", TypeAnd, "and")
	}
	if TypeIntegration != "integration" {
		t.Fatalf("TypeIntegration = %q, want %q", TypeIntegration, "integration")
	}
	if MinAndBranches != 2 || MaxAndBranches != 4 {
		t.Fatalf("And branch bounds = %d..%d, want 2..4", MinAndBranches, MaxAndBranches)
	}
	if MaxIntegrationsPerPath != 4 {
		t.Fatalf("MaxIntegrationsPerPath = %d, want 4", MaxIntegrationsPerPath)
	}
	if MaxIntegrationParams != 6 {
		t.Fatalf("MaxIntegrationParams = %d, want 6", MaxIntegrationParams)
	}
	if MaxParamValueRunes != 4096 {
		t.Fatalf("MaxParamValueRunes = %d, want 4096", MaxParamValueRunes)
	}
}

func TestAndAndIntegrationWireJSONAndRoundTrip(t *testing.T) {
	t.Run("canonical round-trip preserves all fields", func(t *testing.T) {
		w := newWorkflow("n_and",
			andNode("n_and", "Notify & File",
				AndBranch{ID: "b_full", Label: "Create Jira ticket", NextID: "n_int_full"},
				AndBranch{ID: "b_min", Label: "Ping Slack", NextID: "n_int_min"},
				AndBranch{ID: "b_move", Label: "File mail", NextID: "n_act_move"},
				AndBranch{ID: "b_open", Label: "Future step", NextID: ""},
			),
			integrationNode("n_int_full", "Create IT Ticket", Integration{
				ConnectionID:    "conn_jira_1",
				TitleTemplate:   "Alert: {{subject}}",
				MessageTemplate: "From {{from}}\nDetails attached",
				IncludeBody:     true,
				Params:          map[string]string{"project_key": "ITOPS", "priority": "High"},
			}),
			integrationNode("n_int_min", "Ping Ops", Integration{
				ConnectionID: "conn_slack_1",
			}),
			actionNode("n_act_move", "Move to Alerts", moveTo("Alerts", "Ops", false, true)),
		)
		if err := Validate(w); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		data, err := Marshal(w)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		back, err := Parse(data)
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if !reflect.DeepEqual(w, back) {
			t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", back, w)
		}
		again, err := Marshal(back)
		if err != nil {
			t.Fatalf("re-Marshal: %v", err)
		}
		if !bytes.Equal(data, again) {
			t.Fatalf("encoding is not canonical:\n1: %s\n2: %s", data, again)
		}
	})

	t.Run("flat snake_case wire shape", func(t *testing.T) {
		w := newWorkflow("n_and",
			andNode("n_and", "Do Both",
				AndBranch{ID: "b1", Label: "Notify", NextID: "n_int"},
				AndBranch{ID: "b2", Label: "Open", NextID: ""},
			),
			integrationNode("n_int", "Slack", Integration{
				ConnectionID:    "conn_slack",
				TitleTemplate:   "Hi {{subject}}",
				MessageTemplate: "Body",
				IncludeBody:     true,
				Params:          map[string]string{"channel": "ops"},
			}),
		)
		data, err := Marshal(w)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("unmarshal doc: %v", err)
		}
		nodes := doc["nodes"].(map[string]any)

		andWire := nodes["n_and"].(map[string]any)
		if andWire["id"] != "n_and" || andWire["type"] != "and" || andWire["title"] != "Do Both" {
			t.Fatalf("and header = %v", andWire)
		}
		branches := andWire["branches"].([]any)
		if len(branches) != 2 {
			t.Fatalf("and branches len = %d", len(branches))
		}
		b0 := branches[0].(map[string]any)
		if b0["id"] != "b1" || b0["label"] != "Notify" || b0["next_id"] != "n_int" {
			t.Fatalf("branch 0 = %v", b0)
		}
		b1 := branches[1].(map[string]any)
		if v, ok := b1["next_id"]; !ok || v != nil {
			t.Fatalf("open and branch next_id must encode as null, got %#v", v)
		}

		intWire := nodes["n_int"].(map[string]any)
		if intWire["id"] != "n_int" || intWire["type"] != "integration" || intWire["title"] != "Slack" ||
			intWire["connection_id"] != "conn_slack" || intWire["title_template"] != "Hi {{subject}}" ||
			intWire["message_template"] != "Body" || intWire["include_body"] != true {
			t.Fatalf("integration wire = %v", intWire)
		}
		params := intWire["params"].(map[string]any)
		if params["channel"] != "ops" {
			t.Fatalf("integration params = %v", params)
		}

		// Optional integration fields are omitted when empty/false.
		minData, err := Marshal(newWorkflow("i", integrationNode("i", "Min", Integration{ConnectionID: "c1"})))
		if err != nil {
			t.Fatalf("Marshal minimal: %v", err)
		}
		var minDoc map[string]any
		if err := json.Unmarshal(minData, &minDoc); err != nil {
			t.Fatal(err)
		}
		minNode := minDoc["nodes"].(map[string]any)["i"].(map[string]any)
		for _, omitted := range []string{"title_template", "message_template", "include_body", "params"} {
			if _, exists := minNode[omitted]; exists {
				t.Fatalf("minimal integration must omit %q, got %v", omitted, minNode)
			}
		}
	})

	t.Run("strict parse rejects unknown and provider-specific fields", func(t *testing.T) {
		cases := map[string]string{
			"integration provider field project_key": `{"ir_version":1,"root_id":"i","nodes":{"i":{"id":"i","type":"integration","title":"Jira","connection_id":"c1","project_key":"IT"}}}`,
			"integration provider field channel":     `{"ir_version":1,"root_id":"i","nodes":{"i":{"id":"i","type":"integration","title":"Slack","connection_id":"c1","channel":"#ops"}}}`,
			"integration with action placement":      `{"ir_version":1,"root_id":"i","nodes":{"i":{"id":"i","type":"integration","title":"Slack","connection_id":"c1","placement":"archive"}}}`,
			"and with integration connection_id":     `{"ir_version":1,"root_id":"a","nodes":{"a":{"id":"a","type":"and","title":"Both","branches":[{"id":"b1","label":"L1","next_id":null},{"id":"b2","label":"L2","next_id":null}],"connection_id":"c1"}}}`,
			"and with rule field":                    `{"ir_version":1,"root_id":"a","nodes":{"a":{"id":"a","type":"and","title":"Both","branches":[{"id":"b1","label":"L1","next_id":null},{"id":"b2","label":"L2","next_id":null}],"field":"from"}}}`,
			"and branch with unknown field":          `{"ir_version":1,"root_id":"a","nodes":{"a":{"id":"a","type":"and","title":"Both","branches":[{"id":"b1","label":"L1","next_id":null,"extra":1},{"id":"b2","label":"L2","next_id":null}]}}}`,
		}
		for name, raw := range cases {
			if _, err := Parse([]byte(raw)); err == nil {
				t.Errorf("%s: Parse accepted %s", name, raw)
			}
		}
	})

	t.Run("marshal rejects nil payload", func(t *testing.T) {
		if _, err := Marshal(newWorkflow("a", &Node{ID: "a", Type: TypeAnd, Title: "And"})); err == nil {
			t.Fatal("expected error marshaling TypeAnd with nil And payload")
		}
		if _, err := Marshal(newWorkflow("i", &Node{ID: "i", Type: TypeIntegration, Title: "Int"})); err == nil {
			t.Fatal("expected error marshaling TypeIntegration with nil Integration payload")
		}
	})
}

func TestAndAndIntegrationNodeMethods(t *testing.T) {
	t.Run("Clone deep-copies And.Branches and Integration.Params", func(t *testing.T) {
		origAnd := andNode("a", "Both",
			AndBranch{ID: "b1", Label: "One", NextID: "n1"},
			AndBranch{ID: "b2", Label: "Two", NextID: "n2"},
		)
		clonedAnd := origAnd.Clone()
		clonedAnd.And.Branches[0].Label = "Changed"
		clonedAnd.And.Branches[0].NextID = "n99"
		clonedAnd.And.Branches = append(clonedAnd.And.Branches, AndBranch{ID: "b3", Label: "Three"})
		if origAnd.And.Branches[0].Label != "One" || origAnd.And.Branches[0].NextID != "n1" || len(origAnd.And.Branches) != 2 {
			t.Fatalf("And.Clone aliased Branches: %+v", origAnd.And.Branches)
		}

		origInt := integrationNode("i", "Jira", Integration{
			ConnectionID:    "conn_jira",
			TitleTemplate:   "T",
			MessageTemplate: "M",
			IncludeBody:     true,
			Params:          map[string]string{"project": "IT"},
		})
		clonedInt := origInt.Clone()
		clonedInt.Integration.ConnectionID = "conn_other"
		clonedInt.Integration.Params["project"] = "HACKED"
		clonedInt.Integration.Params["extra"] = "added"
		if origInt.Integration.ConnectionID != "conn_jira" || origInt.Integration.Params["project"] != "IT" || len(origInt.Integration.Params) != 1 {
			t.Fatalf("Integration.Clone aliased payload/Params: %+v", origInt.Integration)
		}
	})

	t.Run("Branches returns And lanes in order and nil for Integration", func(t *testing.T) {
		a := andNode("a", "Both",
			AndBranch{ID: "b_first", Label: "First", NextID: "n1"},
			AndBranch{ID: "b_second", Label: "Second", NextID: ""},
			AndBranch{ID: "b_third", Label: "Third", NextID: "n3"},
		)
		got := a.Branches()
		want := []Branch{
			{ID: "b_first", Label: "First", Next: "n1"},
			{ID: "b_second", Label: "Second", Next: ""},
			{ID: "b_third", Label: "Third", Next: "n3"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("And.Branches() = %+v, want %+v", got, want)
		}

		in := integrationNode("i", "Slack", Integration{ConnectionID: "c1"})
		if got := in.Branches(); got != nil {
			t.Fatalf("Integration.Branches() = %+v, want nil", got)
		}
	})

	t.Run("FallbackBranch returns empty false for And and Integration", func(t *testing.T) {
		a := andNode("a", "Both",
			AndBranch{ID: "b1", Label: "One"},
			AndBranch{ID: "b2", Label: "Two"},
		)
		if fb, ok := a.FallbackBranch(); ok || fb != "" {
			t.Fatalf("And.FallbackBranch() = (%q, %v), want (\"\", false)", fb, ok)
		}
		in := integrationNode("i", "Slack", Integration{ConnectionID: "c1"})
		if fb, ok := in.FallbackBranch(); ok || fb != "" {
			t.Fatalf("Integration.FallbackBranch() = (%q, %v), want (\"\", false)", fb, ok)
		}
	})

	t.Run("SetBranch updates And branch and rejects unknown or Integration", func(t *testing.T) {
		a := andNode("a", "Both",
			AndBranch{ID: "b1", Label: "One"},
			AndBranch{ID: "b2", Label: "Two"},
		)
		if err := a.SetBranch("b2", "target_2"); err != nil {
			t.Fatalf("SetBranch(b2): %v", err)
		}
		if a.And.Branches[1].NextID != "target_2" || a.And.Branches[0].NextID != "" {
			t.Fatalf("unexpected branches after SetBranch: %+v", a.And.Branches)
		}
		if err := a.SetBranch("b2", ""); err != nil {
			t.Fatalf("SetBranch clear: %v", err)
		}
		if a.And.Branches[1].NextID != "" {
			t.Fatalf("branch not cleared: %+v", a.And.Branches)
		}
		if err := a.SetBranch("no_such_lane", "x"); !errors.Is(err, ErrUnknownBranch) {
			t.Fatalf("unknown And branch err = %v, want ErrUnknownBranch", err)
		}

		in := integrationNode("i", "Slack", Integration{ConnectionID: "c1"})
		if err := in.SetBranch(BranchContinue, "x"); err != nil {
			t.Fatalf("Integration.SetBranch(%q): %v", BranchContinue, err)
		}
		if in.Integration.NextID != "x" {
			t.Fatalf("Integration.NextID = %q, want %q", in.Integration.NextID, "x")
		}
		if err := in.SetBranch(BranchContinue, ""); err != nil {
			t.Fatalf("Integration.SetBranch(%q, \"\"): %v", BranchContinue, err)
		}
		if in.Integration.NextID != "" {
			t.Fatalf("Integration.NextID not cleared: %q", in.Integration.NextID)
		}
		for _, br := range []string{BranchYes, "b1", ""} {
			if err := in.SetBranch(br, "x"); !errors.Is(err, ErrUnknownBranch) {
				t.Fatalf("Integration.SetBranch(%q) err = %v, want ErrUnknownBranch", br, err)
			}
		}
	})
}

func TestAndBranchOps(t *testing.T) {
	base := newWorkflow("a",
		andNode("a", "Do Both",
			AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
			AndBranch{ID: "b2", Label: "File", NextID: "r1"},
		),
		integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
		ruleNode("r1", "Urgent?", FieldFrom, "boss@example.com", "act1", ""),
		actionNode("act1", "Move", moveTo("Alerts", "", false, false)),
	)

	t.Run("AddAndBranch appends open branch up to cap without mutating input", func(t *testing.T) {
		w1, err := AddAndBranch(base, "a", AndBranch{ID: "b3", Label: "Audit"})
		if err != nil {
			t.Fatalf("AddAndBranch b3: %v", err)
		}
		if len(w1.Nodes["a"].And.Branches) != 3 || len(base.Nodes["a"].And.Branches) != 2 {
			t.Fatalf("AddAndBranch count=%d orig=%d", len(w1.Nodes["a"].And.Branches), len(base.Nodes["a"].And.Branches))
		}
		w2, err := AddAndBranch(w1, "a", AndBranch{ID: "b4", Label: "Log"})
		if err != nil {
			t.Fatalf("AddAndBranch b4: %v", err)
		}
		if len(w2.Nodes["a"].And.Branches) != MaxAndBranches {
			t.Fatalf("got %d branches, want %d", len(w2.Nodes["a"].And.Branches), MaxAndBranches)
		}
		if _, err := AddAndBranch(w2, "a", AndBranch{ID: "b5", Label: "Too many"}); !errors.Is(err, ErrTooManyAndBranches) {
			t.Fatalf("5th branch err = %v, want ErrTooManyAndBranches", err)
		}
	})

	t.Run("AddAndBranch error cases", func(t *testing.T) {
		if _, err := AddAndBranch(base, "a", AndBranch{ID: "b3", Label: "Wired", NextID: "i1"}); !errors.Is(err, ErrNewNodeHasLanes) {
			t.Fatalf("non-open branch err = %v, want ErrNewNodeHasLanes", err)
		}
		if _, err := AddAndBranch(base, "a", AndBranch{ID: "b1", Label: "Dup"}); !errors.Is(err, ErrDuplicateID) {
			t.Fatalf("duplicate branch err = %v, want ErrDuplicateID", err)
		}
		if _, err := AddAndBranch(base, "r1", AndBranch{ID: "b3", Label: "X"}); !errors.Is(err, ErrNotAndNode) {
			t.Fatalf("rule node err = %v, want ErrNotAndNode", err)
		}
		if _, err := AddAndBranch(base, "i1", AndBranch{ID: "b3", Label: "X"}); !errors.Is(err, ErrNotAndNode) {
			t.Fatalf("integration node err = %v, want ErrNotAndNode", err)
		}
		if _, err := AddAndBranch(base, "ghost", AndBranch{ID: "b3", Label: "X"}); !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("missing node err = %v, want ErrNodeNotFound", err)
		}
		if _, err := AddAndBranch(base, "a", AndBranch{ID: "bad id!", Label: "X"}); err == nil {
			t.Fatal("expected invalid branch id to fail")
		}
	})

	t.Run("DeleteAndBranch removes branch and entire subtree", func(t *testing.T) {
		w3, err := AddAndBranch(base, "a", AndBranch{ID: "b3", Label: "Open"})
		if err != nil {
			t.Fatal(err)
		}
		// Deleting b2 must delete r1 AND its child act1.
		wDel, err := DeleteAndBranch(w3, "a", "b2")
		if err != nil {
			t.Fatalf("DeleteAndBranch(b2): %v", err)
		}
		if len(wDel.Nodes["a"].And.Branches) != 2 {
			t.Fatalf("remaining branches = %d, want 2", len(wDel.Nodes["a"].And.Branches))
		}
		if wDel.Nodes["r1"] != nil || wDel.Nodes["act1"] != nil {
			t.Fatalf("subtree under deleted branch survived: r1=%v act1=%v", wDel.Nodes["r1"], wDel.Nodes["act1"])
		}
		if w3.Nodes["r1"] == nil || len(w3.Nodes["a"].And.Branches) != 3 {
			t.Fatal("DeleteAndBranch mutated input")
		}
		if err := Validate(wDel); err != nil {
			t.Fatalf("after DeleteAndBranch: %v", err)
		}

		// Deleting open branch from 3-branch And succeeds cleanly.
		wOpenDel, err := DeleteAndBranch(w3, "a", "b3")
		if err != nil {
			t.Fatalf("DeleteAndBranch(b3): %v", err)
		}
		if len(wOpenDel.Nodes["a"].And.Branches) != 2 {
			t.Fatalf("remaining branches = %d", len(wOpenDel.Nodes["a"].And.Branches))
		}
	})

	t.Run("DeleteAndBranch error cases", func(t *testing.T) {
		if _, err := DeleteAndBranch(base, "a", "b1"); !errors.Is(err, ErrTooFewAndBranches) {
			t.Fatalf("<=2 branches err = %v, want ErrTooFewAndBranches", err)
		}
		w3, err := AddAndBranch(base, "a", AndBranch{ID: "b3", Label: "Extra"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DeleteAndBranch(w3, "a", "unknown"); !errors.Is(err, ErrAndBranchNotFound) {
			t.Fatalf("unknown branch err = %v, want ErrAndBranchNotFound", err)
		}
		if _, err := DeleteAndBranch(w3, "r1", "b1"); !errors.Is(err, ErrNotAndNode) {
			t.Fatalf("non-and err = %v, want ErrNotAndNode", err)
		}
		if _, err := DeleteAndBranch(w3, "ghost", "b1"); !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("missing node err = %v, want ErrNodeNotFound", err)
		}
	})

	t.Run("AddChild and DeleteSubtree work with And and Integration", func(t *testing.T) {
		empty := mustTemplate(t, "empty")
		w1, err := AddChild(empty, "", "", andNode("a", "Both",
			AndBranch{ID: "b1", Label: "L1"},
			AndBranch{ID: "b2", Label: "L2"},
		))
		if err != nil {
			t.Fatalf("AddChild root And: %v", err)
		}
		w2, err := AddChild(w1, "a", "b1", integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}))
		if err != nil {
			t.Fatalf("AddChild Integration under And: %v", err)
		}
		if w2.Nodes["a"].And.Branches[0].NextID != "i1" {
			t.Fatalf("And lane b1 not wired: %+v", w2.Nodes["a"].And.Branches)
		}
		if _, err := AddChild(w2, "i1", BranchContinue, newAction("x", PlacementArchive)); !errors.Is(err, ErrUnknownBranch) {
			t.Fatalf("AddChild under Integration err = %v, want ErrUnknownBranch", err)
		}
		withLane := andNode("a2", "Wired",
			AndBranch{ID: "x1", Label: "L1", NextID: "i1"},
			AndBranch{ID: "x2", Label: "L2"},
		)
		if _, err := AddChild(w2, "a", "b2", withLane); !errors.Is(err, ErrNewNodeHasLanes) {
			t.Fatalf("AddChild And with occupied lane err = %v, want ErrNewNodeHasLanes", err)
		}

		// DeleteSubtree on child under And opens the lane; DeleteSubtree on And clears all lanes.
		w3, err := DeleteSubtree(w2, "i1")
		if err != nil || w3.Nodes["a"].And.Branches[0].NextID != "" {
			t.Fatalf("DeleteSubtree(i1): err=%v branches=%+v", err, w3.Nodes["a"].And.Branches)
		}
		w4, err := DeleteSubtree(base, "a")
		if err != nil || w4.RootID != "" || len(w4.Nodes) != 0 {
			t.Fatalf("DeleteSubtree(root And): err=%v root=%q len=%d", err, w4.RootID, len(w4.Nodes))
		}
	})
}

func TestUpdateNodeAndAndIntegration(t *testing.T) {
	w := newWorkflow("a",
		andNode("a", "Do Both",
			AndBranch{ID: "b1", Label: "First", NextID: "i1"},
			AndBranch{ID: "b2", Label: "Second", NextID: "act1"},
		),
		integrationNode("i1", "Create Ticket", Integration{
			ConnectionID:    "conn_jira",
			TitleTemplate:   "Old Title",
			MessageTemplate: "Old Message",
			IncludeBody:     false,
			Params:          map[string]string{"project": "IT"},
		}),
		actionNode("act1", "Move", moveTo("Alerts", "", false, false)),
	)

	t.Run("updates And title and branch labels", func(t *testing.T) {
		w1, err := UpdateNode(w, "a", NodePatch{
			Title:       ptr("Notify and File"),
			AndBranches: []AndBranchPatch{{ID: "b2", Label: ptr("File in Alerts")}},
		})
		if err != nil {
			t.Fatalf("UpdateNode(And): %v", err)
		}
		if w1.Nodes["a"].Title != "Notify and File" || w1.Nodes["a"].And.Branches[1].Label != "File in Alerts" || w1.Nodes["a"].And.Branches[0].Label != "First" {
			t.Fatalf("unexpected updated And: %+v", w1.Nodes["a"].And)
		}
		if w.Nodes["a"].And.Branches[1].Label != "Second" {
			t.Fatal("UpdateNode mutated input And")
		}
		if _, err := UpdateNode(w, "a", NodePatch{AndBranches: []AndBranchPatch{{ID: "nope", Label: ptr("X")}}}); !errors.Is(err, ErrAndBranchNotFound) {
			t.Fatalf("unknown AndBranchPatch err = %v, want ErrAndBranchNotFound", err)
		}
	})

	t.Run("updates Integration fields partially and handles ParamsSet", func(t *testing.T) {
		w1, err := UpdateNode(w, "i1", NodePatch{
			Title: ptr("Create P1 Ticket"),
			Integration: &IntegrationPatch{
				TitleTemplate: ptr("P1: {{subject}}"),
				IncludeBody:   ptr(true),
			},
		})
		if err != nil {
			t.Fatalf("UpdateNode(Integration partial): %v", err)
		}
		in1 := w1.Nodes["i1"].Integration
		if w1.Nodes["i1"].Title != "Create P1 Ticket" || in1.ConnectionID != "conn_jira" ||
			in1.TitleTemplate != "P1: {{subject}}" || in1.MessageTemplate != "Old Message" ||
			!in1.IncludeBody || in1.Params["project"] != "IT" {
			t.Fatalf("unexpected partial Integration update: %+v", in1)
		}
		if w.Nodes["i1"].Integration.TitleTemplate != "Old Title" {
			t.Fatal("UpdateNode mutated input Integration")
		}

		// ParamsSet replaces Params and deep-copies input map.
		newParams := map[string]string{"project": "SEC", "priority": "Urgent"}
		w2, err := UpdateNode(w1, "i1", NodePatch{
			Integration: &IntegrationPatch{
				ConnectionID:    ptr("conn_jira_2"),
				MessageTemplate: ptr("New body"),
				Params:          newParams,
				ParamsSet:       true,
			},
		})
		if err != nil {
			t.Fatalf("UpdateNode(Integration params): %v", err)
		}
		newParams["project"] = "MUTATED"
		in2 := w2.Nodes["i1"].Integration
		if in2.ConnectionID != "conn_jira_2" || in2.MessageTemplate != "New body" ||
			in2.Params["project"] != "SEC" || in2.Params["priority"] != "Urgent" {
			t.Fatalf("unexpected ParamsSet Integration update: %+v", in2)
		}

		// ParamsSet with nil map clears Params.
		w3, err := UpdateNode(w2, "i1", NodePatch{
			Integration: &IntegrationPatch{Params: nil, ParamsSet: true},
		})
		if err != nil {
			t.Fatalf("UpdateNode(Integration clear params): %v", err)
		}
		if len(w3.Nodes["i1"].Integration.Params) != 0 {
			t.Fatalf("expected cleared params, got %+v", w3.Nodes["i1"].Integration.Params)
		}
	})

	t.Run("rejects cross-type patches with ErrPatchNotForType", func(t *testing.T) {
		crossCases := []struct {
			name   string
			nodeID NodeID
			patch  NodePatch
		}{
			{"AndBranches on Action", "act1", NodePatch{AndBranches: []AndBranchPatch{{ID: "b1", Label: ptr("X")}}}},
			{"AndBranches on Integration", "i1", NodePatch{AndBranches: []AndBranchPatch{{ID: "b1", Label: ptr("X")}}}},
			{"Integration patch on And", "a", NodePatch{Integration: &IntegrationPatch{ConnectionID: ptr("c")}}},
			{"Integration patch on Action", "act1", NodePatch{Integration: &IntegrationPatch{ConnectionID: ptr("c")}}},
			{"Action folder on And", "a", NodePatch{Folder: ptr("Bills")}},
			{"Action folder on Integration", "i1", NodePatch{Folder: ptr("Bills")}},
			{"Rule value on And", "a", NodePatch{Value: ptr("x@y.z")}},
			{"Decider threshold on Integration", "i1", NodePatch{Threshold: ptr(60)}},
		}
		for _, tc := range crossCases {
			if _, err := UpdateNode(w, tc.nodeID, tc.patch); !errors.Is(err, ErrPatchNotForType) {
				t.Errorf("%s: err = %v, want ErrPatchNotForType", tc.name, err)
			}
		}
	})
}

func TestInsertBeforeAndAndIntegration(t *testing.T) {
	w := mustTemplate(t, "boss_jev")

	t.Run("And inserted before root attaches old root to Branches[0]", func(t *testing.T) {
		split := andNode("split_root", "Split at root",
			AndBranch{ID: "b_main", Label: "Main flow"},
			AndBranch{ID: "b_side", Label: "Side effect"},
		)
		w1, err := InsertBefore(w, "n_boss", split)
		if err != nil {
			t.Fatalf("InsertBefore(root, And): %v", err)
		}
		if w1.RootID != "split_root" || w.RootID != "n_boss" {
			t.Fatalf("root = %q (orig %q)", w1.RootID, w.RootID)
		}
		br := w1.Nodes["split_root"].And.Branches
		if br[0].NextID != "n_boss" || br[1].NextID != "" {
			t.Fatalf("inserted And branches = %+v", br)
		}
		if err := Validate(w1); err != nil {
			t.Fatalf("Validate after root And insert: %v", err)
		}
	})

	t.Run("And inserted before child rewires parent lane and attaches target to Branches[0]", func(t *testing.T) {
		split := andNode("split_child", "Notify & Keep",
			AndBranch{ID: "b_keep", Label: "Keep"},
			AndBranch{ID: "b_ping", Label: "Ping"},
		)
		w1, err := InsertBefore(w, "n_act_boss", split)
		if err != nil {
			t.Fatalf("InsertBefore(child, And): %v", err)
		}
		if w1.Nodes["n_boss"].Rule.YesNextID != "split_child" {
			t.Fatalf("parent lane = %q, want split_child", w1.Nodes["n_boss"].Rule.YesNextID)
		}
		br := w1.Nodes["split_child"].And.Branches
		if br[0].NextID != "n_act_boss" || br[1].NextID != "" {
			t.Fatalf("child And branches = %+v", br)
		}
		if err := Validate(w1); err != nil {
			t.Fatalf("Validate after child And insert: %v", err)
		}
	})

	t.Run("And with occupied branch rejected", func(t *testing.T) {
		wired := andNode("bad_and", "Bad",
			AndBranch{ID: "b1", Label: "L1", NextID: "n_boss"},
			AndBranch{ID: "b2", Label: "L2"},
		)
		if _, err := InsertBefore(w, "n_act_boss", wired); !errors.Is(err, ErrNewNodeHasLanes) {
			t.Fatalf("occupied And err = %v, want ErrNewNodeHasLanes", err)
		}
	})

	t.Run("Integration rejected with ErrTerminalAction", func(t *testing.T) {
		in := integrationNode("n_int", "Slack", Integration{ConnectionID: "conn_slack"})
		if _, err := InsertBefore(w, "n_boss", in); !errors.Is(err, ErrTerminalAction) {
			t.Fatalf("InsertBefore(root, Integration) err = %v, want ErrTerminalAction", err)
		}
		if _, err := InsertBefore(w, "n_act_boss", in); !errors.Is(err, ErrTerminalAction) {
			t.Fatalf("InsertBefore(child, Integration) err = %v, want ErrTerminalAction", err)
		}
	})
}

func TestSpliceSubtreeWithAndAndIntegration(t *testing.T) {
	t.Run("open_lane remaps colliding And branch targets", func(t *testing.T) {
		base := newWorkflow("r",
			ruleNode("r", "Root", FieldFrom, "a@b.c", "", "keep"),
			actionNode("keep", "Keep", keepInbox("", false, false)),
		)
		// Subtree collides on ID "keep" inside an And branch target.
		sub := map[NodeID]*Node{
			"r": andNode("r", "Do Both",
				AndBranch{ID: "b1", Label: "Notify", NextID: "keep"},
				AndBranch{ID: "b2", Label: "Archive", NextID: "sub_arch"},
			),
			"keep":     integrationNode("keep", "Slack", Integration{ConnectionID: "conn_slack"}),
			"sub_arch": actionNode("sub_arch", "Archive", Action{Placement: PlacementArchive}),
		}
		merged, err := SpliceSubtree(base, "open_lane", "r", BranchYes, "r", sub)
		if err != nil {
			t.Fatalf("SpliceSubtree(open_lane And): %v", err)
		}
		andID := merged.Nodes["r"].Rule.YesNextID
		if andID == "" || andID == "r" {
			t.Fatalf("expected re-IDed And node on r.Yes, got %q", andID)
		}
		remappedAnd := merged.Nodes[andID]
		if remappedAnd == nil || remappedAnd.Type != TypeAnd {
			t.Fatalf("expected And node at %q, got %+v", andID, remappedAnd)
		}
		intID := remappedAnd.And.Branches[0].NextID
		if intID == "keep" || merged.Nodes[intID] == nil || merged.Nodes[intID].Type != TypeIntegration {
			t.Fatalf("And branch 0 target not properly remapped: %q -> %+v", intID, merged.Nodes[intID])
		}
		if merged.Nodes["keep"].Type != TypeAction {
			t.Fatal("existing base node 'keep' was overwritten")
		}
	})

	t.Run("top remaps And inside non-fallback subtree while attaching old root to Rule No", func(t *testing.T) {
		base := mustTemplate(t, "boss_jev")
		sub := map[NodeID]*Node{
			"n_boss": ruleNode("n_boss", "Pager", FieldFrom, "pager@example.com", "n_act_boss", ""),
			"n_act_boss": andNode("n_act_boss", "Alert & File",
				AndBranch{ID: "b1", Label: "Slack", NextID: "sub_int"},
				AndBranch{ID: "b2", Label: "Move", NextID: "sub_move"},
			),
			"sub_int":  integrationNode("sub_int", "Slack", Integration{ConnectionID: "conn_slack"}),
			"sub_move": actionNode("sub_move", "Move", moveTo("Alerts", "", false, false)),
		}
		merged, err := SpliceSubtree(base, "top", "", "", "n_boss", sub)
		if err != nil {
			t.Fatalf("SpliceSubtree(top with nested And): %v", err)
		}
		newRoot := merged.Nodes[merged.RootID]
		if newRoot.Rule.NoNextID != "n_boss" {
			t.Fatalf("expected old root n_boss on No lane, got %q", newRoot.Rule.NoNextID)
		}
		andNodeRef := merged.Nodes[newRoot.Rule.YesNextID]
		if andNodeRef == nil || andNodeRef.Type != TypeAnd || andNodeRef.And.Branches[0].NextID != "sub_int" {
			t.Fatalf("unexpected And node after top splice: %+v", andNodeRef)
		}
	})

	t.Run("never treats And lane or Integration as exclusive fallback", func(t *testing.T) {
		base := mustTemplate(t, "boss_jev")
		cases := []struct {
			name    string
			mode    string
			target  NodeID
			subRoot NodeID
			sub     map[NodeID]*Node
		}{
			{
				name: "top with open And root", mode: "top", subRoot: "a",
				sub: map[NodeID]*Node{
					"a": andNode("a", "Both",
						AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
						AndBranch{ID: "b2", Label: "L2"},
					),
					"i1": integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
				},
			},
			{
				name: "top with prelinked And lane to old root", mode: "top", subRoot: "a",
				sub: map[NodeID]*Node{
					"a": andNode("a", "Both",
						AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
						AndBranch{ID: "b2", Label: "L2", NextID: "n_boss"},
					),
					"i1": integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
				},
			},
			{
				name: "insert_before with open And root", mode: "insert_before", target: "n_act_boss", subRoot: "a",
				sub: map[NodeID]*Node{
					"a": andNode("a", "Both",
						AndBranch{ID: "b1", Label: "L1"},
						AndBranch{ID: "b2", Label: "L2"},
					),
				},
			},
			{
				name: "top where Rule fallback leads into And", mode: "top", subRoot: "r",
				sub: map[NodeID]*Node{
					"r":    ruleNode("r", "Check", FieldFrom, "a@b.c", "act1", "a"),
					"act1": actionNode("act1", "Archive", Action{Placement: PlacementArchive}),
					"a": andNode("a", "Both",
						AndBranch{ID: "b1", Label: "L1"},
						AndBranch{ID: "b2", Label: "L2"},
					),
				},
			},
			{
				name: "top with Integration root", mode: "top", subRoot: "i1",
				sub: map[NodeID]*Node{
					"i1": integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
				},
			},
		}
		for _, tc := range cases {
			if _, err := SpliceSubtree(base, tc.mode, tc.target, "", tc.subRoot, tc.sub); err == nil {
				t.Errorf("%s: expected SpliceSubtree to reject subtree without exclusive fallback", tc.name)
			}
		}
	})
}

func TestPathsIntoBinWithAndAndIntegration(t *testing.T) {
	t.Run("side-effect integration lane does not fabricate Inbox path when sibling sets placement", func(t *testing.T) {
		w := newWorkflow("a",
			andNode("a", "Alert & File",
				AndBranch{ID: "b_int", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b_move", Label: "File", NextID: "m1"},
			),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
			actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
		)
		if got := CollectBins(w); !slices.Equal(got, []string{BinInbox, "Alerts"}) {
			t.Fatalf("CollectBins = %v", got)
		}
		if got := PathsIntoBin(w, "Alerts"); len(got) != 1 {
			t.Fatalf("PathsIntoBin(Alerts) = %v, want 1 path", got)
		}
		if got := PathsIntoBin(w, BinInbox); len(got) != 0 {
			t.Fatalf("PathsIntoBin(Inbox) = %v, want 0 (integration lane must not fabricate Inbox path)", got)
		}
	})

	t.Run("placement=none modifier lane or open lane does not fabricate Inbox path when sibling sets placement", func(t *testing.T) {
		w := newWorkflow("a",
			andNode("a", "Tag & File",
				AndBranch{ID: "b_tag", Label: "Tag", NextID: "tag1"},
				AndBranch{ID: "b_open", Label: "Open", NextID: ""},
				AndBranch{ID: "b_move", Label: "File", NextID: "m1"},
			),
			actionNode("tag1", "Tag", Action{Placement: PlacementNone, Category: "Urgent", Flag: true}),
			actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
		)
		if got := PathsIntoBin(w, "Alerts"); len(got) != 1 {
			t.Fatalf("PathsIntoBin(Alerts) = %v, want 1 path", got)
		}
		if got := PathsIntoBin(w, BinInbox); len(got) != 0 {
			t.Fatalf("PathsIntoBin(Inbox) = %v, want 0", got)
		}
	})

	t.Run("reports Inbox when no lane sets a non-Inbox placement or when lane explicitly uses keep_inbox", func(t *testing.T) {
		sideEffectOnly := newWorkflow("a",
			andNode("a", "Notify & Tag",
				AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b2", Label: "Tag", NextID: "tag1"},
			),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
			actionNode("tag1", "Tag", Action{Placement: PlacementNone, Category: "Seen"}),
		)
		if got := PathsIntoBin(sideEffectOnly, BinInbox); len(got) == 0 {
			t.Fatal("expected Inbox path when no lane under And sets a non-Inbox placement")
		}

		explicitKeep := newWorkflow("a",
			andNode("a", "Notify & Keep",
				AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b2", Label: "Keep", NextID: "k1"},
			),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
			actionNode("k1", "Keep", keepInbox("VIP", true, false)),
		)
		if got := PathsIntoBin(explicitKeep, BinInbox); len(got) == 0 {
			t.Fatal("expected Inbox path when sibling lane explicitly lands in keep_inbox")
		}
	})

	t.Run("conditional placement lane under And distinguishes partial vs complete non-Inbox coverage", func(t *testing.T) {
		partial := newWorkflow("a",
			andNode("a", "Notify & Sort",
				AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b2", Label: "Sort", NextID: "r1"},
			),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
			ruleNode("r1", "Important?", FieldFrom, "a@b.c", "m1", "k1"),
			actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
			actionNode("k1", "Keep", keepInbox("", false, false)),
		)
		if got := PathsIntoBin(partial, "Alerts"); len(got) != 1 {
			t.Fatalf("partial Alerts paths = %v, want 1", got)
		}
		if got := PathsIntoBin(partial, BinInbox); len(got) != 1 {
			t.Fatalf("partial Inbox paths = %v, want 1 (from r1.No -> k1 only)", got)
		}

		complete := newWorkflow("a",
			andNode("a", "Notify & Always File",
				AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b2", Label: "Sort", NextID: "r1"},
			),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack"}),
			ruleNode("r1", "Important?", FieldFrom, "a@b.c", "m1", "arch1"),
			actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
			actionNode("arch1", "Archive", Action{Placement: PlacementArchive}),
		)
		if got := PathsIntoBin(complete, "Alerts"); len(got) != 1 {
			t.Fatalf("complete Alerts paths = %v, want 1", got)
		}
		if got := PathsIntoBin(complete, BinArchive); len(got) != 1 {
			t.Fatalf("complete Archive paths = %v, want 1", got)
		}
		if got := PathsIntoBin(complete, BinInbox); len(got) != 0 {
			t.Fatalf("complete Inbox paths = %v, want 0", got)
		}
	})

	t.Run("bounds enumerated paths against combinatorial explosion across And lanes", func(t *testing.T) {
		// 4 lanes each holding a depth-5 full binary rule tree = 32 open leaves per lane.
		// Cartesian product would be 32^4 = 1,048,576 paths; linear/bounded traversal stays small.
		w := newWorkflow("root_and")
		var branches []AndBranch
		for lane := 0; lane < MaxAndBranches; lane++ {
			rootLaneID := NodeID(fmt.Sprintf("l%d_1", lane))
			branches = append(branches, AndBranch{
				ID:     fmt.Sprintf("b%d", lane),
				Label:  fmt.Sprintf("Lane %d", lane),
				NextID: rootLaneID,
			})
			// Complete binary tree of 31 rule nodes (indices 1..31; 16..31 have open lanes).
			for idx := 1; idx <= 31; idx++ {
				id := NodeID(fmt.Sprintf("l%d_%d", lane, idx))
				var yesID, noID NodeID
				if idx*2 <= 31 {
					yesID = NodeID(fmt.Sprintf("l%d_%d", lane, idx*2))
					noID = NodeID(fmt.Sprintf("l%d_%d", lane, idx*2+1))
				}
				w.Nodes[id] = ruleNode(id, "Check", FieldFrom, "a@b.c", yesID, noID)
			}
		}
		w.Nodes["root_and"] = andNode("root_and", "Wide Fanout", branches...)
		if err := Validate(w); err != nil {
			t.Fatalf("stress workflow should be valid: %v", err)
		}
		got := PathsIntoBin(w, BinInbox)
		if len(got) == 0 || len(got) > 1024 {
			t.Fatalf("PathsIntoBin returned %d paths, expected bounded 1..1024", len(got))
		}
	})
}

func TestValidateAndNode(t *testing.T) {
	wantAndBranchesProblem := func(t *testing.T, err error, desc string) {
		t.Helper()
		wantProblemMatching(t, err, desc, func(p Problem) bool {
			return p.NodeID == "a" && (p.Field == "branches" || strings.HasPrefix(p.Field, "branches.") || containsAnyCI(p.Message, "branch", "lane"))
		})
	}

	t.Run("branch count bounds 2..4", func(t *testing.T) {
		wantAndBranchesProblem(t, Validate(newWorkflow("a", andNode("a", "Empty"))), "0-branch And")
		wantAndBranchesProblem(t, Validate(newWorkflow("a", andNode("a", "One", AndBranch{ID: "b1", Label: "L1"}))), "1-branch And")
		if err := Validate(newWorkflow("a", andNode("a", "Two",
			AndBranch{ID: "b1", Label: "L1"},
			AndBranch{ID: "b2", Label: "L2"},
		))); err != nil {
			t.Fatalf("2-branch And should pass: %v", err)
		}
		if err := Validate(newWorkflow("a", andNode("a", "Four",
			AndBranch{ID: "b1", Label: "L1"},
			AndBranch{ID: "b2", Label: "L2"},
			AndBranch{ID: "b3", Label: "L3"},
			AndBranch{ID: "b4", Label: "L4"},
		))); err != nil {
			t.Fatalf("4-branch And should pass: %v", err)
		}
		wantAndBranchesProblem(t, Validate(newWorkflow("a", andNode("a", "Five",
			AndBranch{ID: "b1", Label: "L1"},
			AndBranch{ID: "b2", Label: "L2"},
			AndBranch{ID: "b3", Label: "L3"},
			AndBranch{ID: "b4", Label: "L4"},
			AndBranch{ID: "b5", Label: "L5"},
		))), "5-branch And")
	})

	t.Run("branch ID validity and uniqueness", func(t *testing.T) {
		badIDs := []string{"", "bad id", "a/b", strings.Repeat("a", MaxIDLen+1)}
		for _, id := range badIDs {
			w := newWorkflow("a", andNode("a", "Bad ID",
				AndBranch{ID: id, Label: "L1"},
				AndBranch{ID: "b2", Label: "L2"},
			))
			wantProblemMatching(t, Validate(w), fmt.Sprintf("invalid branch id %q", id), func(p Problem) bool {
				return p.NodeID == "a" && (p.Field == "branches" || strings.HasPrefix(p.Field, "branches.") || containsAnyCI(p.Message, "branch", "id"))
			})
		}
		dup := newWorkflow("a", andNode("a", "Dup ID",
			AndBranch{ID: "same", Label: "L1"},
			AndBranch{ID: "same", Label: "L2"},
		))
		wantProblemMatching(t, Validate(dup), "duplicate branch id", func(p Problem) bool {
			return p.NodeID == "a" &&
				(p.Field == "branches" || strings.HasPrefix(p.Field, "branches.") || containsAnyCI(p.Message, "branch")) &&
				containsAnyCI(p.Message, "dup", "unique", "same")
		})
	})

	t.Run("nested And forbidden directly and deeply, exclusive sibling And allowed", func(t *testing.T) {
		wantNestedAnd := func(t *testing.T, err error, desc string) {
			t.Helper()
			wantProblemMatching(t, err, desc, func(p Problem) bool {
				return (p.NodeID == "a1" || p.NodeID == "a2") && containsAnyCI(p.Message, "nest", "inside", "and")
			})
		}

		direct := newWorkflow("a1",
			andNode("a1", "Outer",
				AndBranch{ID: "b1", Label: "L1", NextID: "a2"},
				AndBranch{ID: "b2", Label: "L2"},
			),
			andNode("a2", "Inner",
				AndBranch{ID: "c1", Label: "C1"},
				AndBranch{ID: "c2", Label: "C2"},
			),
		)
		wantNestedAnd(t, Validate(direct), "direct nested And")

		deep := newWorkflow("a1",
			andNode("a1", "Outer",
				AndBranch{ID: "b1", Label: "L1", NextID: "r1"},
				AndBranch{ID: "b2", Label: "L2"},
			),
			ruleNode("r1", "Check", FieldFrom, "a@b.c", "a2", ""),
			andNode("a2", "Inner",
				AndBranch{ID: "c1", Label: "C1"},
				AndBranch{ID: "c2", Label: "C2"},
			),
		)
		wantNestedAnd(t, Validate(deep), "deep nested And")

		// Mutually exclusive And nodes under Rule.Yes and Rule.No are NOT nested.
		exclusive := newWorkflow("r1",
			ruleNode("r1", "Check", FieldFrom, "a@b.c", "a1", "a2"),
			andNode("a1", "Yes And",
				AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "act1"},
			),
			integrationNode("i1", "Slack", Integration{ConnectionID: "c1"}),
			actionNode("act1", "Move", moveTo("Alerts", "", false, false)),
			andNode("a2", "No And",
				AndBranch{ID: "c1", Label: "L1", NextID: "i2"},
				AndBranch{ID: "c2", Label: "L2", NextID: "act2"},
			),
			integrationNode("i2", "Jira", Integration{ConnectionID: "c2"}),
			actionNode("act2", "Archive", Action{Placement: PlacementArchive}),
		)
		if err := Validate(exclusive); err != nil {
			t.Fatalf("exclusive And nodes under Rule should pass: %v", err)
		}
	})

	t.Run("structural integrity and payload matching", func(t *testing.T) {
		missingRef := newWorkflow("a", andNode("a", "A",
			AndBranch{ID: "b1", Label: "L1", NextID: "ghost"},
			AndBranch{ID: "b2", Label: "L2"},
		))
		wantProblem(t, Validate(missingRef), "a", "b1", "missing node")

		sharedChild := newWorkflow("a",
			andNode("a", "A",
				AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "i1"},
			),
			integrationNode("i1", "Slack", Integration{ConnectionID: "c1"}),
		)
		wantProblem(t, Validate(sharedChild), "a", "b2", "already has parent")

		cycleRoot := newWorkflow("a", andNode("a", "A",
			AndBranch{ID: "b1", Label: "L1", NextID: "a"},
			AndBranch{ID: "b2", Label: "L2"},
		))
		wantProblem(t, Validate(cycleRoot), "a", "b1", "root")

		nilPayload := newWorkflow("a", &Node{ID: "a", Type: TypeAnd, Title: "A"})
		wantProblem(t, Validate(nilPayload), "a", "type", "payload")

		dualPayload := newWorkflow("a", &Node{
			ID: "a", Type: TypeAnd, Title: "A",
			And:    &And{Branches: []AndBranch{{ID: "b1", Label: "L1"}, {ID: "b2", Label: "L2"}}},
			Action: &Action{Placement: PlacementArchive},
		})
		wantProblem(t, Validate(dualPayload), "a", "type", "payload")
	})
}

func TestValidateAndSinglePlacementInvariant(t *testing.T) {
	t.Run("valid single or zero placement lane combinations", func(t *testing.T) {
		cases := map[string]*Workflow{
			"move_folder + integration": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "i1"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				integrationNode("i1", "Slack", Integration{ConnectionID: "c1"}),
			),
			"move_folder + placement_none modifier": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "tag1"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				actionNode("tag1", "Tag", Action{Placement: PlacementNone, Category: "Ops", Flag: true}),
			),
			"move_folder + open lane": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
			),
			"zero placements (two integrations)": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "i2"},
				),
				integrationNode("i1", "Slack", Integration{ConnectionID: "c1"}),
				integrationNode("i2", "Jira", Integration{ConnectionID: "c2"}),
			),
			"multiple exclusive placements inside same single lane": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "r1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "i1"},
				),
				ruleNode("r1", "Urgent?", FieldFrom, "a@b.c", "m1", "arch1"),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				actionNode("arch1", "Archive", Action{Placement: PlacementArchive}),
				integrationNode("i1", "Slack", Integration{ConnectionID: "c1"}),
			),
			"move_folder + closed-Yes known_thread with side-effect integration only": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "kt"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				ruleNode("kt", "Known thread?", FieldKnownThread, "", "i1", ""),
				integrationNode("i1", "Slack", Integration{ConnectionID: "c1"}),
			),
		}
		for name, w := range cases {
			if err := Validate(w); err != nil {
				t.Errorf("%s should pass Validate, got: %v", name, err)
			}
		}
	})

	t.Run("rejects two or more lanes reaching any placement", func(t *testing.T) {
		cases := map[string]*Workflow{
			"two move_folder": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "m2"},
				),
				actionNode("m1", "Move1", moveTo("A", "", false, false)),
				actionNode("m2", "Move2", moveTo("B", "", false, false)),
			),
			"move_folder + keep_inbox": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "k1"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				actionNode("k1", "Keep", keepInbox("", false, false)),
			),
			"move_folder + archive": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "arch1"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				actionNode("arch1", "Archive", Action{Placement: PlacementArchive}),
			),
			"move_folder + delete": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "del1"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				actionNode("del1", "Delete", Action{Placement: PlacementDelete}),
			),
			"keep_inbox + archive": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "k1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "arch1"},
				),
				actionNode("k1", "Keep", keepInbox("", false, false)),
				actionNode("arch1", "Archive", Action{Placement: PlacementArchive}),
			),
			"placements buried under rules in both lanes": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "r1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "r2"},
				),
				ruleNode("r1", "R1", FieldFrom, "a@b.c", "m1", ""),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				ruleNode("r2", "R2", FieldDomain, "x.y", "", "arch1"),
				actionNode("arch1", "Archive", Action{Placement: PlacementArchive}),
			),
			"move_folder + open-Yes known_thread": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "kt"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				ruleNode("kt", "Follow thread", FieldKnownThread, "", "", ""),
			),
			"two open-Yes known_thread lanes": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "kt1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "kt2"},
				),
				ruleNode("kt1", "Follow 1", FieldKnownThread, "", "", ""),
				ruleNode("kt2", "Follow 2", FieldKnownThread, "", "", ""),
			),
			"3-lane And with placements in lane 1 and lane 3": newWorkflow("a",
				andNode("a", "A",
					AndBranch{ID: "b1", Label: "L1", NextID: "m1"},
					AndBranch{ID: "b2", Label: "L2", NextID: "i1"},
					AndBranch{ID: "b3", Label: "L3", NextID: "k1"},
				),
				actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
				integrationNode("i1", "Slack", Integration{ConnectionID: "c1"}),
				actionNode("k1", "Keep", keepInbox("", false, false)),
			),
		}
		for name, w := range cases {
			t.Run(name, func(t *testing.T) {
				wantProblemMatching(t, Validate(w), "And single-placement conflict on node a", func(p Problem) bool {
					return p.NodeID == "a" &&
						(p.Field == "branches" || strings.HasPrefix(p.Field, "branches.") ||
							containsAnyCI(p.Message, "place", "destination", "bin", "conflict", "only one", "at most one", "multiple"))
				})
			})
		}
	})
}

func TestValidateCostAccountingAndDepth(t *testing.T) {
	ynDecider := func(id NodeID, yes, no NodeID) *Node {
		return deciderNode(id, "AI "+string(id), Decider{
			Mode: ModeYesNo, Question: "q?", YesCriteria: "y", NoCriteria: "n", Threshold: 50,
			YesNextID: yes, NoNextID: no,
		})
	}
	wantDeciderCap := func(p Problem) bool {
		return containsAnyCI(p.Message, "ai", "decider") &&
			containsAnyCI(p.Message, "3", "max", "most", "more than", "limit", "exceed")
	}
	wantIntegrationCap := func(p Problem) bool {
		return containsAnyCI(p.Message, "integration") &&
			containsAnyCI(p.Message, "4", "max", "most", "more than", "limit", "exceed")
	}

	t.Run("deciders sum across And lanes and max across exclusive branches", func(t *testing.T) {
		// 2 in lane A + 2 in lane B = 4 > 3 -> FAIL
		overAnd := newWorkflow("a",
			andNode("a", "A",
				AndBranch{ID: "b1", Label: "L1", NextID: "d1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "d3"},
			),
			ynDecider("d1", "d2", ""),
			ynDecider("d2", "", ""),
			ynDecider("d3", "d4", ""),
			ynDecider("d4", "", ""),
		)
		wantProblemMatching(t, Validate(overAnd), "decider limit > 3", wantDeciderCap)

		// 2 in lane A + 1 in lane B = 3 <= 3 -> PASS
		atCapAnd := newWorkflow("a",
			andNode("a", "A",
				AndBranch{ID: "b1", Label: "L1", NextID: "d1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "d3"},
			),
			ynDecider("d1", "d2", ""),
			ynDecider("d2", "", ""),
			ynDecider("d3", "", ""),
		)
		if err := Validate(atCapAnd); err != nil {
			t.Fatalf("2+1=3 deciders across And should pass: %v", err)
		}

		// 1 above And + 1 in lane A + 1 in lane B = 3 -> PASS
		aboveOK := newWorkflow("d0",
			ynDecider("d0", "a", ""),
			andNode("a", "A",
				AndBranch{ID: "b1", Label: "L1", NextID: "d1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "d2"},
			),
			ynDecider("d1", "", ""),
			ynDecider("d2", "", ""),
		)
		if err := Validate(aboveOK); err != nil {
			t.Fatalf("1+(1+1)=3 deciders should pass: %v", err)
		}

		// 1 above And + 2 in lane A + 1 in lane B = 4 > 3 -> FAIL
		aboveOver := newWorkflow("d0",
			ynDecider("d0", "a", ""),
			andNode("a", "A",
				AndBranch{ID: "b1", Label: "L1", NextID: "d1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "d3"},
			),
			ynDecider("d1", "d2", ""),
			ynDecider("d2", "", ""),
			ynDecider("d3", "", ""),
		)
		wantProblemMatching(t, Validate(aboveOver), "decider limit > 3", wantDeciderCap)

		// Exclusive rule: 2 in Yes + 2 in No -> max(2,2)=2 <= 3 -> PASS
		exclRule := newWorkflow("r",
			ruleNode("r", "Check", FieldFrom, "a@b.c", "dy1", "dn1"),
			ynDecider("dy1", "dy2", ""),
			ynDecider("dy2", "", ""),
			ynDecider("dn1", "dn2", ""),
			ynDecider("dn2", "", ""),
		)
		if err := Validate(exclRule); err != nil {
			t.Fatalf("exclusive rule max(2,2)=2 deciders should pass: %v", err)
		}

		// Nested exclusive inside And: lane A has Rule(Yes:2, No:1) => max=2; lane B has 1 => 2+1=3 PASS; lane B has 2 => 2+2=4 FAIL
		mixedOK := newWorkflow("a",
			andNode("a", "A",
				AndBranch{ID: "b1", Label: "L1", NextID: "r1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "db1"},
			),
			ruleNode("r1", "Check", FieldFrom, "a@b.c", "da1", "da3"),
			ynDecider("da1", "da2", ""),
			ynDecider("da2", "", ""),
			ynDecider("da3", "", ""),
			ynDecider("db1", "", ""),
		)
		if err := Validate(mixedOK); err != nil {
			t.Fatalf("max(2,1)+1=3 deciders should pass: %v", err)
		}
		mixedOver := mixedOK.Clone()
		mixedOver.Nodes["db1"].Decider.YesNextID = "db2"
		mixedOver.Nodes["db2"] = ynDecider("db2", "", "")
		wantProblemMatching(t, Validate(mixedOver), "decider limit > 3", wantDeciderCap)
	})

	t.Run("integrations sum across And lanes and max across exclusive branches", func(t *testing.T) {
		// 4 across And lanes = 4 <= MaxIntegrationsPerPath -> PASS
		fourOK := newWorkflow("a",
			andNode("a", "Four",
				AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "i2"},
				AndBranch{ID: "b3", Label: "L3", NextID: "i3"},
				AndBranch{ID: "b4", Label: "L4", NextID: "i4"},
			),
			integrationNode("i1", "I1", Integration{ConnectionID: "c1"}),
			integrationNode("i2", "I2", Integration{ConnectionID: "c2"}),
			integrationNode("i3", "I3", Integration{ConnectionID: "c3"}),
			integrationNode("i4", "I4", Integration{ConnectionID: "c4"}),
		)
		if err := Validate(fourOK); err != nil {
			t.Fatalf("4 integrations across And should pass: %v", err)
		}

		// Exclusive Rule: 3 in Yes + 3 in No -> max(3,3)=3 <= 4 -> PASS
		exclInts := newWorkflow("r",
			ruleNode("r", "Split", FieldFrom, "a@b.c", "ay", "an"),
			andNode("ay", "Yes And",
				AndBranch{ID: "y1", Label: "Y1", NextID: "iy1"},
				AndBranch{ID: "y2", Label: "Y2", NextID: "iy2"},
				AndBranch{ID: "y3", Label: "Y3", NextID: "iy3"},
			),
			integrationNode("iy1", "IY1", Integration{ConnectionID: "c1"}),
			integrationNode("iy2", "IY2", Integration{ConnectionID: "c2"}),
			integrationNode("iy3", "IY3", Integration{ConnectionID: "c3"}),
			andNode("an", "No And",
				AndBranch{ID: "n1", Label: "N1", NextID: "in1"},
				AndBranch{ID: "n2", Label: "N2", NextID: "in2"},
				AndBranch{ID: "n3", Label: "N3", NextID: "in3"},
			),
			integrationNode("in1", "IN1", Integration{ConnectionID: "c4"}),
			integrationNode("in2", "IN2", Integration{ConnectionID: "c5"}),
			integrationNode("in3", "IN3", Integration{ConnectionID: "c6"}),
		)
		if err := Validate(exclInts); err != nil {
			t.Fatalf("max(3,3)=3 integrations on exclusive Rule should pass: %v", err)
		}

		// Because TypeIntegration is a leaf node, nested And is forbidden, and MaxAndBranches is 4,
		// any 5-integration fixture necessarily triggers either nested-And or >MaxAndBranches as well.
		// validateNode and validatePaths both append problems after structureProblems passes, so we
		// assert explicitly that the integration cap problem is emitted and not masked by those rules.
		fiveNested := newWorkflow("a",
			andNode("a", "Outer",
				AndBranch{ID: "b1", Label: "L1", NextID: "aa"},
				AndBranch{ID: "b2", Label: "L2", NextID: "ab"},
			),
			andNode("aa", "Lane A",
				AndBranch{ID: "a1", Label: "A1", NextID: "i1"},
				AndBranch{ID: "a2", Label: "A2", NextID: "i2"},
				AndBranch{ID: "a3", Label: "A3", NextID: "i3"},
			),
			integrationNode("i1", "I1", Integration{ConnectionID: "c1"}),
			integrationNode("i2", "I2", Integration{ConnectionID: "c2"}),
			integrationNode("i3", "I3", Integration{ConnectionID: "c3"}),
			andNode("ab", "Lane B",
				AndBranch{ID: "b1", Label: "B1", NextID: "i4"},
				AndBranch{ID: "b2", Label: "B2", NextID: "i5"},
			),
			integrationNode("i4", "I4", Integration{ConnectionID: "c4"}),
			integrationNode("i5", "I5", Integration{ConnectionID: "c5"}),
		)
		wantProblemMatching(t, Validate(fiveNested), "integration limit > 4 (nested And)", wantIntegrationCap)

		fiveFlat := newWorkflow("a",
			andNode("a", "Five",
				AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "i2"},
				AndBranch{ID: "b3", Label: "L3", NextID: "i3"},
				AndBranch{ID: "b4", Label: "L4", NextID: "i4"},
				AndBranch{ID: "b5", Label: "L5", NextID: "i5"},
			),
			integrationNode("i1", "I1", Integration{ConnectionID: "c1"}),
			integrationNode("i2", "I2", Integration{ConnectionID: "c2"}),
			integrationNode("i3", "I3", Integration{ConnectionID: "c3"}),
			integrationNode("i4", "I4", Integration{ConnectionID: "c4"}),
			integrationNode("i5", "I5", Integration{ConnectionID: "c5"}),
		)
		wantProblemMatching(t, Validate(fiveFlat), "integration limit > 4 (5-branch And)", wantIntegrationCap)
	})

	t.Run("depth bound MaxDepth enforced through And and Integration", func(t *testing.T) {
		buildDepth := func(totalNodes int) *Workflow {
			// totalNodes-2 rules -> And -> Integration
			w := newWorkflow("r0")
			rules := totalNodes - 2
			for i := 0; i < rules; i++ {
				id := NodeID(fmt.Sprintf("r%d", i))
				next := NodeID(fmt.Sprintf("r%d", i+1))
				if i == rules-1 {
					next = "n_and"
				}
				w.Nodes[id] = ruleNode(id, "Rule", FieldFrom, "a@b.c", next, "")
			}
			w.Nodes["n_and"] = andNode("n_and", "And",
				AndBranch{ID: "b1", Label: "L1", NextID: "n_int"},
				AndBranch{ID: "b2", Label: "L2"},
			)
			w.Nodes["n_int"] = integrationNode("n_int", "Int", Integration{ConnectionID: "c1"})
			return w
		}
		if err := Validate(buildDepth(MaxDepth)); err != nil {
			t.Fatalf("depth %d through And+Integration should pass: %v", MaxDepth, err)
		}
		wantProblemMatching(t, Validate(buildDepth(MaxDepth+1)), "depth limit > 12", func(p Problem) bool {
			return containsAnyCI(p.Message, "deep", "depth") && strings.Contains(p.Message, fmt.Sprintf("%d", MaxDepth))
		})
	})
}

func TestValidateIntegrationNode(t *testing.T) {
	t.Run("valid minimal and boundary-max integration pass", func(t *testing.T) {
		minW := newWorkflow("i", integrationNode("i", "Ping", Integration{ConnectionID: "conn_1"}))
		if err := Validate(minW); err != nil {
			t.Fatalf("minimal integration failed: %v", err)
		}

		params := map[string]string{
			"k1":                    strings.Repeat("é", MaxParamValueRunes),
			"k2_with_digits_09":     "ok",
			"k3":                    "v3",
			"k4":                    "v4",
			"k5":                    "v5",
			strings.Repeat("a", 32): "max-len-key",
		}
		maxW := newWorkflow("i", integrationNode("i", "Full", Integration{
			ConnectionID:    strings.Repeat("c", MaxIDLen),
			TitleTemplate:   strings.Repeat("é", MaxTitleRunes),
			MessageTemplate: "line1\n" + strings.Repeat("é", MaxTextRunes-6),
			IncludeBody:     true,
			Params:          params,
		}))
		if err := Validate(maxW); err != nil {
			t.Fatalf("boundary-valid integration failed: %v", err)
		}
	})

	t.Run("rejects invalid integration fields", func(t *testing.T) {
		sevenParams := map[string]string{"k1": "1", "k2": "2", "k3": "3", "k4": "4", "k5": "5", "k6": "6", "k7": "7"}
		cases := []struct {
			name  string
			field string
			node  *Node
		}{
			{"empty connection_id", "connection_id", integrationNode("i", "T", Integration{ConnectionID: ""})},
			{"space in connection_id", "connection_id", integrationNode("i", "T", Integration{ConnectionID: "conn 1"})},
			{"slash in connection_id", "connection_id", integrationNode("i", "T", Integration{ConnectionID: "conn/1"})},
			{"overlong connection_id", "connection_id", integrationNode("i", "T", Integration{ConnectionID: strings.Repeat("c", MaxIDLen+1)})},
			{"empty title", "title", integrationNode("i", " ", Integration{ConnectionID: "c1"})},
			{"title_template too long", "title_template", integrationNode("i", "T", Integration{ConnectionID: "c1", TitleTemplate: strings.Repeat("é", MaxTitleRunes+1)})},
			{"title_template control char", "title_template", integrationNode("i", "T", Integration{ConnectionID: "c1", TitleTemplate: "bad\x00title"})},
			{"message_template too long", "message_template", integrationNode("i", "T", Integration{ConnectionID: "c1", MessageTemplate: strings.Repeat("é", MaxTextRunes+1)})},
			{"message_template control char", "message_template", integrationNode("i", "T", Integration{ConnectionID: "c1", MessageTemplate: "bad\x00msg"})},
			{"too many params (7)", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: sevenParams})},
			{"param key empty", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{"": "v"}})},
			{"param key uppercase", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{"Project": "IT"}})},
			{"param key hyphen", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{"my-key": "v"}})},
			{"param key space", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{"my key": "v"}})},
			{"param key 33 chars", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{strings.Repeat("a", 33): "v"}})},
			{"param value 4097 runes", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{"k": strings.Repeat("é", MaxParamValueRunes+1)}})},
			{"param value nul control char", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{"k": "v\x00x"}})},
			{"param value esc control char", "params", integrationNode("i", "T", Integration{ConnectionID: "c1", Params: map[string]string{"k": "v\x1bx"}})},
			{"nil Integration payload", "type", &Node{ID: "i", Type: TypeIntegration, Title: "T"}},
			{"dual payload on Integration", "type", &Node{
				ID: "i", Type: TypeIntegration, Title: "T",
				Integration: &Integration{ConnectionID: "c1"},
				Action:      &Action{Placement: PlacementArchive},
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				wantProblemMatching(t, Validate(newWorkflow("i", tc.node)), "node i field "+tc.field, func(p Problem) bool {
					return p.NodeID == "i" && (p.Field == tc.field || strings.HasPrefix(p.Field, tc.field+"."))
				})
			})
		}
	})
}

func TestPublishWarningsAndAndIntegration(t *testing.T) {
	yn := func(yes, no NodeID) *Node {
		return deciderNode("dec1", "Urgent?", Decider{
			Mode: ModeYesNo, Question: "Urgent?", YesCriteria: "Yes", NoCriteria: "No", Threshold: 55,
			YesNextID: yes, NoNextID: no,
		})
	}

	t.Run("rule -> integration without IncludeBody emits no warning", func(t *testing.T) {
		w := newWorkflow("r",
			ruleNode("r", "From pager", FieldFrom, "pager@example.com", "i1", ""),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack", IncludeBody: false}),
		)
		if got := PublishWarnings(w); len(got) != 0 {
			t.Fatalf("expected 0 warnings, got %+v", got)
		}
	})

	t.Run("AI decider -> integration emits warning", func(t *testing.T) {
		w := newWorkflow("dec1",
			yn("i1", ""),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack", IncludeBody: false}),
		)
		got := PublishWarnings(w)
		wantMsg := `AI step "Urgent?" can trigger integration "Slack"`
		if len(got) != 1 ||
			got[0].Kind != WarnAIIntegration ||
			got[0].SourceNodeID != "dec1" ||
			got[0].SourceNodeTitle != "Urgent?" ||
			got[0].NodeID != "i1" ||
			got[0].NodeTitle != "Slack" ||
			got[0].Message != wantMsg {
			t.Fatalf("warnings = %+v, want 1 structured ai_integration warning for i1", got)
		}
	})

	t.Run("AI decider -> And -> integration emits warning", func(t *testing.T) {
		w := newWorkflow("dec1",
			yn("a1", ""),
			andNode("a1", "Alert & File",
				AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b2", Label: "Move", NextID: "m1"},
			),
			integrationNode("i1", "Jira", Integration{ConnectionID: "conn_jira", IncludeBody: false}),
			actionNode("m1", "Move", moveTo("Alerts", "", false, false)),
		)
		got := PublishWarnings(w)
		wantMsg := `AI step "Urgent?" can trigger integration "Jira"`
		if len(got) != 1 ||
			got[0].Kind != WarnAIIntegration ||
			got[0].SourceNodeID != "dec1" ||
			got[0].SourceNodeTitle != "Urgent?" ||
			got[0].NodeID != "i1" ||
			got[0].NodeTitle != "Jira" ||
			got[0].Message != wantMsg {
			t.Fatalf("warnings = %+v, want 1 structured ai_integration warning for i1", got)
		}
	})

	t.Run("reachable integration with IncludeBody emits warning even under deterministic rule", func(t *testing.T) {
		w := newWorkflow("r",
			ruleNode("r", "From pager", FieldFrom, "pager@example.com", "a1", ""),
			andNode("a1", "Both",
				AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b2", Label: "Keep", NextID: "k1"},
			),
			integrationNode("i1", "Jira", Integration{ConnectionID: "conn_jira", IncludeBody: true}),
			actionNode("k1", "Keep", keepInbox("", false, false)),
		)
		got := PublishWarnings(w)
		wantMsg := `Integration "Jira" sets include_body and sends the email body externally`
		if len(got) != 1 ||
			got[0].Kind != WarnIncludeBody ||
			got[0].SourceNodeID != "" ||
			got[0].SourceNodeTitle != "" ||
			got[0].NodeID != "i1" ||
			got[0].NodeTitle != "Jira" ||
			got[0].Message != wantMsg {
			t.Fatalf("warnings = %+v, want 1 structured include_body warning for i1", got)
		}
	})

	t.Run("AI decider -> And -> integration with IncludeBody flags both risks", func(t *testing.T) {
		w := newWorkflow("dec1",
			yn("a1", ""),
			andNode("a1", "Both",
				AndBranch{ID: "b1", Label: "Notify", NextID: "i1"},
				AndBranch{ID: "b2", Label: "Delete", NextID: "del1"},
			),
			integrationNode("i1", "Jira", Integration{ConnectionID: "conn_jira", IncludeBody: true}),
			actionNode("del1", "Delete", Action{Placement: PlacementDelete}),
		)
		got := PublishWarnings(w)
		var sawAIInt, sawBody, sawAIDel bool
		for _, warn := range got {
			switch warn.Kind {
			case WarnAIIntegration:
				if warn.SourceNodeID == "dec1" && warn.SourceNodeTitle == "Urgent?" && warn.NodeID == "i1" && warn.NodeTitle == "Jira" {
					sawAIInt = true
				}
			case WarnIncludeBody:
				if warn.SourceNodeID == "" && warn.SourceNodeTitle == "" && warn.NodeID == "i1" && warn.NodeTitle == "Jira" {
					sawBody = true
				}
			case WarnAIDelete:
				if warn.SourceNodeID == "dec1" && warn.SourceNodeTitle == "Urgent?" && warn.NodeID == "del1" && warn.NodeTitle == "Delete" {
					sawAIDel = true
				}
			}
		}
		if len(got) != 3 || !sawAIInt || !sawBody || !sawAIDel {
			t.Fatalf("expected structured ai_integration + include_body on i1 and ai_delete on del1, got %+v", got)
		}
	})
}

func TestIntegrationContinueNextSupport(t *testing.T) {
	t.Run("legacy JSON without continue_next or next_id stays stop step and omits fields", func(t *testing.T) {
		raw := `{"ir_version":1,"root_id":"i1","nodes":{"i1":{"id":"i1","type":"integration","title":"Slack","connection_id":"conn_slack"}}}`
		w, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse legacy integration: %v", err)
		}
		in := w.Nodes["i1"].Integration
		if in.ContinueNext || in.NextID != "" {
			t.Fatalf("legacy integration = %+v, want ContinueNext=false NextID=\"\"", in)
		}
		if br := w.Nodes["i1"].Branches(); len(br) != 0 {
			t.Fatalf("stop integration Branches() = %+v, want empty", br)
		}
		if _, ok := w.Nodes["i1"].FallbackBranch(); ok {
			t.Fatal("stop integration FallbackBranch() should return false")
		}
		enc, err := Marshal(w)
		if err != nil {
			t.Fatalf("Marshal legacy integration: %v", err)
		}
		if strings.Contains(string(enc), "continue_next") || strings.Contains(string(enc), "next_id") {
			t.Fatalf("expected legacy stop integration to omit continue_next/next_id, got %s", enc)
		}
	})

	t.Run("round-trip, Branches, FallbackBranch, SetBranch, AddChild", func(t *testing.T) {
		w := newWorkflow("i1",
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack", ContinueNext: true}),
		)
		if err := Validate(w); err != nil {
			t.Fatalf("Validate open continuing integration: %v", err)
		}
		br := w.Nodes["i1"].Branches()
		if len(br) != 1 || br[0].ID != BranchContinue || br[0].Label != "Then continue" || br[0].Next != "" {
			t.Fatalf("Branches() = %+v", br)
		}
		if fb, ok := w.Nodes["i1"].FallbackBranch(); !ok || fb != BranchContinue {
			t.Fatalf("FallbackBranch() = (%q, %v), want (%q, true)", fb, ok, BranchContinue)
		}

		child := actionNode("a1", "Move", moveTo("Alerts", "OPS", false, false))
		w1, err := AddChild(w, "i1", BranchContinue, child)
		if err != nil {
			t.Fatalf("AddChild onto integration BranchContinue: %v", err)
		}
		if w1.Nodes["i1"].Integration.NextID != "a1" {
			t.Fatalf("NextID = %q, want a1", w1.Nodes["i1"].Integration.NextID)
		}
		enc, err := Marshal(w1)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		rt, err := Parse(enc)
		if err != nil {
			t.Fatalf("Parse round-trip: %v", err)
		}
		if !rt.Nodes["i1"].Integration.ContinueNext || rt.Nodes["i1"].Integration.NextID != "a1" {
			t.Fatalf("round-trip integration = %+v", rt.Nodes["i1"].Integration)
		}
		if err := rt.Nodes["i1"].SetBranch(BranchContinue, ""); err != nil {
			t.Fatalf("SetBranch(BranchContinue, \"\"): %v", err)
		}
		if rt.Nodes["i1"].Integration.NextID != "" {
			t.Fatalf("expected cleared NextID, got %q", rt.Nodes["i1"].Integration.NextID)
		}
	})

	t.Run("InsertBefore succeeds when ContinueNext is true and refuses when false", func(t *testing.T) {
		base := mustTemplate(t, "boss_jev")
		stopInt := integrationNode("i_stop", "Stop Slack", Integration{ConnectionID: "conn_slack"})
		if _, err := InsertBefore(base, "n_boss", stopInt); !errors.Is(err, ErrTerminalAction) {
			t.Fatalf("InsertBefore(stop integration) err = %v, want ErrTerminalAction", err)
		}
		contInt := integrationNode("i_cont", "Cont Slack", Integration{ConnectionID: "conn_slack", ContinueNext: true})
		w1, err := InsertBefore(base, "n_boss", contInt)
		if err != nil {
			t.Fatalf("InsertBefore(continuing integration): %v", err)
		}
		if w1.RootID != "i_cont" || w1.Nodes["i_cont"].Integration.NextID != "n_boss" {
			t.Fatalf("root=%q next=%q, want i_cont -> n_boss", w1.RootID, w1.Nodes["i_cont"].Integration.NextID)
		}
		if err := Validate(w1); err != nil {
			t.Fatalf("Validate after InsertBefore(continuing integration): %v", err)
		}
	})

	t.Run("UpdateNode refuses turning off ContinueNext while NextID is occupied", func(t *testing.T) {
		w := newWorkflow("i1",
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack", ContinueNext: true, NextID: "a1"}),
			actionNode("a1", "Keep", keepInbox("", false, false)),
		)
		off := false
		if _, err := UpdateNode(w, "i1", NodePatch{Integration: &IntegrationPatch{ContinueNext: &off}}); !errors.Is(err, ErrBranchOccupied) {
			t.Fatalf("UpdateNode(ContinueNext=false with child) err = %v, want ErrBranchOccupied", err)
		}
		wNoChild, err := DeleteSubtree(w, "a1")
		if err != nil {
			t.Fatalf("DeleteSubtree: %v", err)
		}
		wOff, err := UpdateNode(wNoChild, "i1", NodePatch{Integration: &IntegrationPatch{ContinueNext: &off}})
		if err != nil {
			t.Fatalf("UpdateNode(ContinueNext=false after delete): %v", err)
		}
		if wOff.Nodes["i1"].Integration.ContinueNext {
			t.Fatal("expected ContinueNext=false after update")
		}
	})

	t.Run("strayRefProblems rejects NextID when ContinueNext is false", func(t *testing.T) {
		w := newWorkflow("i1",
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack", ContinueNext: false, NextID: "a1"}),
			actionNode("a1", "Keep", keepInbox("", false, false)),
		)
		wantProblem(t, Validate(w), "i1", "next_id", "continue_next is false")
	})

	t.Run("hasAnyLane rejects pre-wired Integration.NextID", func(t *testing.T) {
		base := newWorkflow("r", ruleNode("r", "Root", FieldFrom, "a@b.c", "", ""))
		wired := integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack", ContinueNext: true, NextID: "missing"})
		if _, err := AddChild(base, "r", BranchYes, wired); !errors.Is(err, ErrNewNodeHasLanes) {
			t.Fatalf("AddChild(pre-wired integration) err = %v, want ErrNewNodeHasLanes", err)
		}
	})

	t.Run("SpliceSubtree remaps Integration.NextID", func(t *testing.T) {
		base := newWorkflow("r",
			ruleNode("r", "Root", FieldFrom, "a@b.c", "", "keep"),
			actionNode("keep", "Keep", keepInbox("", false, false)),
		)
		sub := map[NodeID]*Node{
			"r":    integrationNode("r", "Slack", Integration{ConnectionID: "conn_slack", ContinueNext: true, NextID: "keep"}),
			"keep": actionNode("keep", "Archive", Action{Placement: PlacementArchive}),
		}
		merged, err := SpliceSubtree(base, "open_lane", "r", BranchYes, "r", sub)
		if err != nil {
			t.Fatalf("SpliceSubtree: %v", err)
		}
		intID := merged.Nodes["r"].Rule.YesNextID
		if intID == "" || intID == "r" {
			t.Fatalf("expected remapped integration ID, got %q", intID)
		}
		nextID := merged.Nodes[intID].Integration.NextID
		if nextID == "" || nextID == "keep" || merged.Nodes[nextID].Action.Placement != PlacementArchive {
			t.Fatalf("expected remapped Archive target, got %q (%+v)", nextID, merged.Nodes[nextID])
		}
		if merged.Nodes["keep"].Action.Placement != PlacementKeepInbox {
			t.Fatal("base node keep was overwritten")
		}
	})

	t.Run("MaxIntegrationsPerPath enforced across linear chains and mixed Integration+And", func(t *testing.T) {
		buildChain := func(n int) *Workflow {
			w := newWorkflow("i1")
			for i := 1; i <= n; i++ {
				id := NodeID(fmt.Sprintf("i%d", i))
				var next NodeID
				if i < n {
					next = NodeID(fmt.Sprintf("i%d", i+1))
				}
				w.Nodes[id] = integrationNode(id, fmt.Sprintf("I%d", i), Integration{
					ConnectionID: "conn_slack",
					ContinueNext: i < n,
					NextID:       next,
				})
			}
			return w
		}
		if err := Validate(buildChain(4)); err != nil {
			t.Fatalf("linear chain of 4 integrations should pass: %v", err)
		}
		wantProblemMatching(t, Validate(buildChain(5)), "linear chain of 5 integrations", func(p Problem) bool {
			return strings.Contains(p.Message, "more than 4 integration steps")
		})

		mixed := newWorkflow("i0",
			integrationNode("i0", "Pre", Integration{ConnectionID: "conn_slack", ContinueNext: true, NextID: "a1"}),
			andNode("a1", "Fanout",
				AndBranch{ID: "b1", Label: "L1", NextID: "i1"},
				AndBranch{ID: "b2", Label: "L2", NextID: "i2"},
				AndBranch{ID: "b3", Label: "L3", NextID: "i3"},
				AndBranch{ID: "b4", Label: "L4", NextID: "i4"},
			),
			integrationNode("i1", "I1", Integration{ConnectionID: "c1"}),
			integrationNode("i2", "I2", Integration{ConnectionID: "c2"}),
			integrationNode("i3", "I3", Integration{ConnectionID: "c3"}),
			integrationNode("i4", "I4", Integration{ConnectionID: "c4"}),
		)
		wantProblemMatching(t, Validate(mixed), "1 linear + 4 And integrations = 5 > 4", func(p Problem) bool {
			return strings.Contains(p.Message, "more than 4 integration steps")
		})
	})

	t.Run("PublishWarnings walks through continuing integration to downstream risks", func(t *testing.T) {
		w := newWorkflow("dec1",
			deciderNode("dec1", "Urgent?", Decider{
				Mode:        ModeYesNo,
				Question:    "Is this urgent?",
				YesCriteria: "Yes",
				NoCriteria:  "No",
				Threshold:   50,
				YesNextID:   "i1",
			}),
			integrationNode("i1", "Slack", Integration{ConnectionID: "conn_slack", ContinueNext: true, NextID: "del1"}),
			actionNode("del1", "Delete", Action{Placement: PlacementDelete}),
		)
		got := PublishWarnings(w)
		var sawInt, sawDel bool
		for _, warn := range got {
			if warn.Kind == WarnAIIntegration && warn.NodeID == "i1" {
				sawInt = true
			}
			if warn.Kind == WarnAIDelete && warn.NodeID == "del1" {
				sawDel = true
			}
		}
		if len(got) != 2 || !sawInt || !sawDel {
			t.Fatalf("expected ai_integration on i1 and ai_delete on del1, got %+v", got)
		}
	})
}
