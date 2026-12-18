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
	if len(got) != 1 || got[0].NodeID != "n_act_news" || !strings.Contains(got[0].Message, "n_dec_main") {
		t.Fatalf("warnings = %v", got)
	}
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
