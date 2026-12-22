package engine

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/ir"
)

var now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func template(t *testing.T, id string) *ir.Workflow {
	t.Helper()
	w, err := ir.Template(id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// singleRule builds root rule -> yes: archive / no: keep_inbox.
func singleRule(field ir.RuleField, value string) *ir.Workflow {
	return &ir.Workflow{IRVersion: ir.Version, RootID: "r", Nodes: map[ir.NodeID]*ir.Node{
		"r":   {ID: "r", Type: ir.TypeRule, Title: "check", Rule: &ir.Rule{Field: field, Value: value, YesNextID: "yes", NoNextID: "no"}},
		"yes": {ID: "yes", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive}},
		"no":  {ID: "no", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
	}}
}

func fixedDecider(ans DeciderAnswer) DeciderFunc {
	return func(context.Context, *ir.Node, Email) (DeciderAnswer, error) { return ans, nil }
}

func mustTrace(t *testing.T, w *ir.Workflow, e Email, deps Deps) Result {
	t.Helper()
	res, err := Trace(context.Background(), w, e, deps)
	if err != nil {
		t.Fatalf("Trace: %v", err)
	}
	return res
}

func TestRuleFields(t *testing.T) {
	base := Email{
		FromAddress:    "Elena.Park@Mail.Example.com",
		To:             []string{"me@example.com"},
		Cc:             []string{"IT-Team@example.com"},
		Subject:        "Accepted: Invoice #4821 for Q3",
		Body:           "Thanks for your order. Click here to Unsubscribe from these notices.",
		HasAttachments: true,
		ReceivedAt:     now.Add(-10 * 24 * time.Hour),
		ConversationID: "conv-1",
	}
	route := ThreadRoute{OriginNodeID: "n_act", DestinationFolder: "Receipts", WorkflowVersionID: 3}
	lookup := func(_ context.Context, id string) (ThreadRoute, bool, error) {
		return route, id == "conv-1", nil
	}
	galLookup := func(_ context.Context, ref, sender string) (bool, error) {
		return ref == "dept:Leadership" && strings.EqualFold(sender, "Elena.Park@Mail.Example.com"), nil
	}
	cases := []struct {
		field ir.RuleField
		value string
		email func(e *Email)
		want  bool
		term  string
	}{
		{ir.FieldFrom, "nobody@x.y, elena.park@", nil, true, "elena.park@"},
		{ir.FieldFrom, "boss@example.com", nil, false, ""},
		{ir.FieldFromGroup, "dept:Leadership", nil, true, "Elena.Park@Mail.Example.com"},
		{ir.FieldFromGroup, "dept:Finance", nil, false, ""},
		{ir.FieldDomain, "example.com", nil, true, "example.com"},
		{ir.FieldDomain, "@mail.example.com", nil, true, "@mail.example.com"},
		{ir.FieldDomain, "ample.com", nil, false, ""},
		{ir.FieldToCc, "it-team@", nil, true, "it-team@"},
		{ir.FieldToCc, "ceo@", nil, false, ""},
		{ir.FieldSubjectContains, "receipt, invoice", nil, true, "invoice"},
		{ir.FieldSubjectContains, "receipt", nil, false, ""},
		{ir.FieldSubjectStarts, "accepted:", func(e *Email) { e.Subject = "  " + e.Subject }, true, "accepted:"},
		{ir.FieldSubjectStarts, "invoice", nil, false, ""},
		{ir.FieldSubjectRegex, `Invoice #\d+`, nil, true, "Invoice #4821"},
		{ir.FieldSubjectRegex, `(?i)^invoice`, nil, false, ""},
		{ir.FieldIsRSVP, "", nil, true, "Accepted"},
		{ir.FieldIsRSVP, "", func(e *Email) { e.Subject = "Re: Accepted: x" }, false, ""},
		{ir.FieldIsRSVP, "", func(e *Email) { e.Subject = "Tentatively Accepted: Sync" }, true, "Tentatively Accepted"},
		{ir.FieldHasAttachment, "", nil, true, ""},
		{ir.FieldHasAttachment, "", func(e *Email) { e.HasAttachments = false }, false, ""},
		{ir.FieldHasUnsubscribe, "", nil, true, "unsubscribe"},
		{ir.FieldHasUnsubscribe, "", func(e *Email) { e.Body = "hi"; e.HasListUnsubscribe = true }, true, ""},
		{ir.FieldHasUnsubscribe, "", func(e *Email) { e.Body = "hi" }, false, ""},
		{ir.FieldAgeDays, "7", nil, true, ""},
		{ir.FieldAgeDays, "11", nil, false, ""},
		{ir.FieldPreviewContains, "unsubscribe", nil, true, "unsubscribe"},
		{ir.FieldPreviewContains, "late word", func(e *Email) { e.Body = strings.Repeat("é", 400) + " late word" }, false, ""},
		{ir.FieldPreviewContains, "wire transfer", func(e *Email) { e.Subject = "Urgent wire"; e.Body = "transfer details inside" }, false, ""},
		{ir.FieldPreviewContains, "wire transfer", func(e *Email) { e.Subject = "Urgent wire transfer"; e.Body = "details" }, true, "wire transfer"},
		{ir.FieldPreviewContains, "wire transfer", func(e *Email) { e.Subject = "Hello"; e.Body = "Please send the wire transfer today" }, true, "wire transfer"},
		{ir.FieldKnownThread, "", nil, true, ""},
		{ir.FieldKnownThread, "", func(e *Email) { e.ConversationID = "conv-2" }, false, ""},
		{ir.FieldKnownThread, "", func(e *Email) { e.ConversationID = "" }, false, ""},
	}
	covered := map[ir.RuleField]bool{}
	for _, c := range cases {
		covered[c.field] = true
		e := base
		if c.email != nil {
			c.email(&e)
		}
		res := mustTrace(t, singleRule(c.field, c.value), e, Deps{Now: now, KnownThread: lookup, GALMemberLookup: galLookup})
		step := res.Steps[0]
		if got := step.BranchID == ir.BranchYes; got != c.want {
			t.Errorf("%s %q: matched=%v want %v (%s)", c.field, c.value, got, c.want, step.Reason)
			continue
		}
		if c.term != "" && !slices.Equal(step.MatchedTerms, []string{c.term}) {
			t.Errorf("%s %q: terms=%q want %q", c.field, c.value, step.MatchedTerms, c.term)
		}
		wantField := c.field
		if c.field == ir.FieldFromGroup && c.want {
			wantField = ir.FieldFrom
		}
		if step.MatchedField != wantField {
			t.Errorf("%s: matched_field=%q want %q", c.field, step.MatchedField, wantField)
		}
	}
	for _, f := range ir.RuleFields {
		if !covered[f] {
			t.Errorf("rule field %s not covered", f)
		}
	}
}

func TestMultiSenderFromAndFromGroupFailClosed(t *testing.T) {
	// Multi-address FieldFrom matches any listed sender and marks matched term.
	wMulti := singleRule(ir.FieldFrom, "alice@example.com, bob@example.com, carol@example.com")
	res := mustTrace(t, wMulti, Email{FromAddress: "Bob@Example.com"}, Deps{})
	if res.Steps[0].BranchID != ir.BranchYes || res.Steps[0].MatchedField != ir.FieldFrom ||
		!slices.Equal(res.Steps[0].MatchedTerms, []string{"bob@example.com"}) {
		t.Fatalf("unexpected multi-sender match: %+v", res.Steps[0])
	}
	spans := BuildMarkedText("Bob@Example.com", res.Steps[0].MatchedTerms)
	if len(spans) != 1 || !spans[0].Marked {
		t.Fatalf("expected From address marked, got %+v", spans)
	}

	// FieldFromGroup fails closed when GALMemberLookup is nil.
	wGrp := singleRule(ir.FieldFromGroup, "dept:Software Engineering")
	resNil := mustTrace(t, wGrp, Email{FromAddress: "dev@example.com"}, Deps{})
	if resNil.Steps[0].BranchID != ir.BranchNo {
		t.Fatalf("expected nil GALMemberLookup to fail closed to No, got %+v", resNil.Steps[0])
	}
}

func TestAgeDaysNeedsClock(t *testing.T) {
	_, err := Trace(context.Background(), singleRule(ir.FieldAgeDays, "1"), Email{ReceivedAt: now}, Deps{})
	if !errors.Is(err, ErrNoClock) {
		t.Fatalf("err = %v", err)
	}
}

func TestKnownThreadFollowsRouteOnOpenLane(t *testing.T) {
	w := singleRule(ir.FieldKnownThread, "")
	w.Nodes["r"].Rule.YesNextID = ""
	delete(w.Nodes, "yes")
	route := ThreadRoute{OriginNodeID: "n_old", DestinationFolder: "Projects/Alpha", WorkflowVersionID: 7}
	lookup := func(context.Context, string) (ThreadRoute, bool, error) { return route, true, nil }
	res := mustTrace(t, w, Email{ConversationID: "c"}, Deps{KnownThread: lookup})
	e := res.Effects
	if e.Placement != ir.PlacementMoveFolder || e.Folder != "Projects/Alpha" || e.FollowedThread == nil || *e.FollowedThread != route {
		t.Fatalf("effects = %+v", e)
	}
	if len(res.Steps) != 2 || res.Steps[1].BranchID != BranchFollowThread || res.Steps[0].Thread == nil {
		t.Fatalf("steps = %+v", res.Steps)
	}
	for folder, want := range map[string]ir.Placement{"Inbox": ir.PlacementKeepInbox, "archive": ir.PlacementArchive, "Deleted Items": ir.PlacementDelete} {
		route.DestinationFolder = folder
		if got := mustTrace(t, w, Email{ConversationID: "c"}, Deps{KnownThread: lookup}).Effects.Placement; got != want {
			t.Errorf("%s -> %s, want %s", folder, got, want)
		}
	}

	// A wired Yes lane wins over the route.
	wired := singleRule(ir.FieldKnownThread, "")
	res = mustTrace(t, wired, Email{ConversationID: "c"}, Deps{KnownThread: lookup})
	if res.Effects.Placement != ir.PlacementArchive || res.Effects.FollowedThread != nil {
		t.Fatalf("wired effects = %+v", res.Effects)
	}

	boom := errors.New("db down")
	failing := func(context.Context, string) (ThreadRoute, bool, error) { return ThreadRoute{}, false, boom }
	if _, err := Trace(context.Background(), w, Email{ConversationID: "c"}, Deps{KnownThread: failing}); !errors.Is(err, boom) {
		t.Fatalf("lookup error = %v", err)
	}
}

func TestEmptyWorkflowStaysInInbox(t *testing.T) {
	for _, w := range []*ir.Workflow{nil, template(t, "empty")} {
		res := mustTrace(t, w, Email{}, Deps{})
		if res.Effects.Placement != ir.PlacementKeepInbox || res.Effects.Folder != "Inbox" || len(res.Steps) != 0 {
			t.Fatalf("effects = %+v", res.Effects)
		}
		if !strings.Contains(res.Summary, "stays safely in Inbox") {
			t.Fatalf("summary = %q", res.Summary)
		}
	}
}

func TestChoiceDecider(t *testing.T) {
	w := template(t, "boss_jev")
	email := Email{FromAddress: "orders@amazon.com", Subject: "Your order shipped"}
	cases := []struct {
		name   string
		ans    DeciderAnswer
		branch string
		folder string
	}{
		{"confident bucket", DeciderAnswer{BucketID: "b_receipts", Confidence: 0.9}, "b_receipts", "Receipts & Bills"},
		{"below balanced cutoff", DeciderAnswer{BucketID: "b_receipts", Confidence: 0.49}, ir.BranchOther, "Inbox"},
		{"unknown bucket", DeciderAnswer{BucketID: "b_hacked", Confidence: 1}, ir.BranchOther, "Inbox"},
		{"explicit other", DeciderAnswer{BucketID: "other", Confidence: 1}, ir.BranchOther, "Inbox"},
		{"NaN confidence", DeciderAnswer{BucketID: "b_receipts", Confidence: math.NaN()}, ir.BranchOther, "Inbox"},
	}
	for _, c := range cases {
		res := mustTrace(t, w, email, Deps{Decide: fixedDecider(c.ans)})
		step := res.Steps[1]
		if step.BranchID != c.branch || res.Effects.Folder != c.folder {
			t.Errorf("%s: branch=%s folder=%s", c.name, step.BranchID, res.Effects.Folder)
		}
	}
	w.Nodes["n_dec_main"].Decider.Caution = ir.CautionAssertive
	res := mustTrace(t, w, email, Deps{Decide: fixedDecider(DeciderAnswer{BucketID: "b_news", Confidence: 0.4})})
	if res.Steps[1].BranchID != "b_news" {
		t.Fatalf("assertive cutoff: %s", res.Steps[1].BranchID)
	}
	w.Nodes["n_dec_main"].Decider.Caution = ir.CautionCautious
	res = mustTrace(t, w, email, Deps{Decide: fixedDecider(DeciderAnswer{BucketID: "b_news", Confidence: 0.69,
		Probabilities: map[string]float64{"b_news": 0.69, "b_receipts": 0.2, "b_quotes": 7}})})
	if res.Steps[1].BranchID != ir.BranchOther {
		t.Fatalf("cautious cutoff: %s", res.Steps[1].BranchID)
	}
	if s := res.Steps[1].Scores; len(s) != 2 || s[0].Name != "Newsletters" || s[0].Pct != 69 {
		t.Fatalf("scores = %+v (out-of-range probability must be dropped)", s)
	}
}

func TestYesNoAndScaleDeciders(t *testing.T) {
	w := template(t, "boss_jev")
	calls := 0
	decide := func(_ context.Context, n *ir.Node, _ Email) (DeciderAnswer, error) {
		calls++
		if n.Decider.Mode == ir.ModeChoice {
			return DeciderAnswer{BucketID: "b_quotes", Confidence: 0.8, Provider: "typesafe_jev", Model: "jev-1", InputTokens: 100, OutputTokens: 2}, nil
		}
		return DeciderAnswer{Probability: 0.55, Provider: "typesafe_jev", Model: "jev-1", InputTokens: 50, OutputTokens: 1}, nil
	}
	res := mustTrace(t, w, Email{Subject: "Quote"}, Deps{Decide: decide})
	if res.Effects.Placement != ir.PlacementKeepInbox || res.Steps[2].BranchID != ir.BranchYes {
		t.Fatalf("threshold 55 at p=0.55 must be yes: %+v", res.Steps[2])
	}
	if res.Usage.InputTokens != 150 || res.Usage.OutputTokens != 3 || res.Usage.Model != "jev-1" || calls != 2 {
		t.Fatalf("usage = %+v calls=%d", res.Usage, calls)
	}
	if !slices.Equal(res.Effects.Categories, []string{"Needs Approval"}) || !res.Effects.Flag {
		t.Fatalf("effects = %+v", res.Effects)
	}

	for _, p := range []float64{-0.1, 1.5, math.NaN()} {
		bad := func(_ context.Context, n *ir.Node, _ Email) (DeciderAnswer, error) {
			if n.Decider.Mode == ir.ModeChoice {
				return DeciderAnswer{BucketID: "b_quotes", Confidence: 0.8}, nil
			}
			return DeciderAnswer{Probability: p}, nil
		}
		res, err := Trace(context.Background(), w, Email{}, Deps{Decide: bad})
		var de *DeciderError
		if !errors.As(err, &de) || de.NodeID != "n_dec_approve" || !errors.Is(err, ErrInvalidAnswer) {
			t.Fatalf("p=%v err = %v", p, err)
		}
		if len(res.Steps) != 2 {
			t.Fatalf("partial steps = %d", len(res.Steps))
		}
	}

	scale := template(t, "urgency_scale")
	for rating, want := range map[int]string{1: "low", 2: "low", 3: "high", 4: "high"} {
		res, err := Trace(context.Background(), scale, Email{}, Deps{Decide: func(_ context.Context, n *ir.Node, _ Email) (DeciderAnswer, error) {
			if n.Decider.Mode == ir.ModeScale {
				return DeciderAnswer{Rating: rating}, nil
			}
			return DeciderAnswer{BucketID: "ub_fyi", Confidence: 0.9}, nil
		}})
		if err != nil || res.Steps[0].BranchID != want {
			t.Fatalf("rating %d: branch=%s err=%v", rating, res.Steps[0].BranchID, err)
		}
		if res.Steps[0].SureWord != "Rated "+string(rune('0'+rating))+" of 4" {
			t.Fatalf("sure word = %q", res.Steps[0].SureWord)
		}
	}
	for _, r := range []int{0, 5} {
		_, err := Trace(context.Background(), scale, Email{}, Deps{Decide: fixedDecider(DeciderAnswer{Rating: r})})
		if !errors.Is(err, ErrInvalidAnswer) {
			t.Fatalf("rating %d err = %v", r, err)
		}
	}
}

func TestDeciderFailures(t *testing.T) {
	w := template(t, "boss_jev")
	email := Email{FromAddress: "vendor@x.y"}
	_, err := Trace(context.Background(), w, email, Deps{})
	if !errors.Is(err, ErrNoDecider) {
		t.Fatalf("nil decider err = %v", err)
	}
	outage := errors.New("503")
	res, err := Trace(context.Background(), w, email, Deps{Decide: func(context.Context, *ir.Node, Email) (DeciderAnswer, error) {
		return DeciderAnswer{}, outage
	}})
	if !errors.Is(err, outage) || len(res.Steps) != 1 || res.Effects.Placement != ir.PlacementKeepInbox {
		t.Fatalf("outage: err=%v steps=%d effects=%+v", err, len(res.Steps), res.Effects)
	}
	// Deterministic rules alone never call the decider.
	res = mustTrace(t, w, Email{FromAddress: "elena@example.com"}, Deps{})
	if res.Effects.Placement != ir.PlacementKeepInbox || !res.Effects.Flag || !res.Effects.TrackThread || res.Effects.TrackNodeID != "n_act_boss" {
		t.Fatalf("boss effects = %+v", res.Effects)
	}
}

func TestStackableActions(t *testing.T) {
	w := &ir.Workflow{IRVersion: ir.Version, RootID: "tag1", Nodes: map[ir.NodeID]*ir.Node{
		"tag1": {ID: "tag1", Type: ir.TypeAction, Title: "Tag", Action: &ir.Action{Placement: ir.PlacementNone, Category: "Vendor", Flag: true, ContinueNext: true, NextID: "tag2"}},
		"tag2": {ID: "tag2", Type: ir.TypeAction, Title: "Tag", Action: &ir.Action{Placement: ir.PlacementNone, Category: "Vendor", MarkRead: true, ContinueNext: true, NextID: "tag3"}},
		"tag3": {ID: "tag3", Type: ir.TypeAction, Title: "Tag", Action: &ir.Action{Placement: ir.PlacementNone, Category: "Paid", ContinueNext: true, NextID: "move"}},
		"move": {ID: "move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Bills", TrackThread: true,
			ContinueNext: true, NextID: "never"}}, // invalid IR: placements stay terminal anyway
		"never": {ID: "never", Type: ir.TypeAction, Title: "Never", Action: &ir.Action{Placement: ir.PlacementDelete}},
	}}
	res := mustTrace(t, w, Email{}, Deps{})
	e := res.Effects
	if e.Placement != ir.PlacementMoveFolder || e.Folder != "Bills" || !e.Flag || !e.MarkRead || !e.TrackThread || e.TrackNodeID != "move" {
		t.Fatalf("effects = %+v", e)
	}
	if !slices.Equal(e.Categories, []string{"Vendor", "Paid"}) {
		t.Fatalf("categories = %v", e.Categories)
	}
	if len(res.Steps) != 4 || res.Steps[3].BranchID != BranchStop || res.Steps[0].BranchID != ir.BranchContinue {
		t.Fatalf("steps = %+v", res.Steps)
	}
	if res.Summary != "Moves to Bills · Tag: Vendor, Paid · Flagged · Marked read" {
		t.Fatalf("summary = %q", res.Summary)
	}

	// A modifier chain that ends on an open lane still stays in Inbox.
	w.Nodes["tag3"].Action.NextID = ""
	res = mustTrace(t, w, Email{}, Deps{})
	if res.Effects.Placement != ir.PlacementKeepInbox || len(res.Effects.Categories) != 2 {
		t.Fatalf("open-lane effects = %+v", res.Effects)
	}
}

func TestPlacementsAndSummaries(t *testing.T) {
	for p, want := range map[ir.Placement]string{
		ir.PlacementArchive:   "Archived",
		ir.PlacementDelete:    "Moved to Deleted Items",
		ir.PlacementKeepInbox: "Stays in Inbox",
	} {
		w := singleRule(ir.FieldHasAttachment, "")
		w.Nodes["yes"].Action.Placement = p
		res := mustTrace(t, w, Email{HasAttachments: true}, Deps{})
		if res.Summary != want || res.Effects.Placement != p {
			t.Errorf("%s: summary=%q placement=%s", p, res.Summary, res.Effects.Placement)
		}
	}
}

func TestCycleAndShapeGuards(t *testing.T) {
	w := &ir.Workflow{IRVersion: ir.Version, RootID: "a", Nodes: map[ir.NodeID]*ir.Node{
		"a": {ID: "a", Type: ir.TypeRule, Title: "a", Rule: &ir.Rule{Field: ir.FieldHasAttachment, YesNextID: "b", NoNextID: "b"}},
		"b": {ID: "b", Type: ir.TypeRule, Title: "b", Rule: &ir.Rule{Field: ir.FieldHasAttachment, YesNextID: "a", NoNextID: "a"}},
	}}
	if _, err := Trace(context.Background(), w, Email{}, Deps{}); !errors.Is(err, ErrCycle) {
		t.Fatalf("cycle err = %v", err)
	}
	bad := &ir.Workflow{IRVersion: ir.Version, RootID: "x", Nodes: map[ir.NodeID]*ir.Node{"x": {ID: "x", Type: ir.TypeDecider}}}
	if _, err := Trace(context.Background(), bad, Email{}, Deps{}); !errors.Is(err, ErrUnknownNodeShape) {
		t.Fatalf("shape err = %v", err)
	}
	dangling := singleRule(ir.FieldHasAttachment, "")
	delete(dangling.Nodes, "yes")
	res := mustTrace(t, dangling, Email{HasAttachments: true}, Deps{})
	if res.Effects.Placement != ir.PlacementKeepInbox {
		t.Fatalf("dangling lane effects = %+v", res.Effects)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Trace(ctx, template(t, "boss_jev"), Email{}, Deps{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v", err)
	}
}

func TestTemplatesTraceEndToEnd(t *testing.T) {
	w := template(t, "it_ops")
	res := mustTrace(t, w, Email{Subject: "Your payment was declined"}, Deps{})
	if res.Effects.Categories[0] != "Urgent Guard" || res.Steps[0].MatchedTerms[0] != "payment was declined" {
		t.Fatalf("guard: %+v", res)
	}
	res = mustTrace(t, w, Email{Subject: "Declined: Weekly sync"}, Deps{})
	if res.Effects.Folder != "Calendar Responses" || res.Effects.TrackThread {
		t.Fatalf("rsvp: %+v", res.Effects)
	}
	data, err := json.Marshal(res)
	if err != nil || !strings.Contains(string(data), `"matched_field":"is_rsvp"`) {
		t.Fatalf("trace json: %s %v", data, err)
	}
}

func spansText(spans []TextSpan) string {
	var b strings.Builder
	for _, s := range spans {
		b.WriteString(s.Text)
	}
	return b.String()
}

func marked(spans []TextSpan) []string {
	var out []string
	for _, s := range spans {
		if s.Marked {
			out = append(out, s.Text)
		}
	}
	return out
}

func TestBuildMarkedText(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		terms []string
		want  []string
	}{
		{"case-insensitive", "Invoice paid; INVOICE attached", []string{"invoice"}, []string{"Invoice", "INVOICE"}},
		{"longest term wins", "payment was declined", []string{"payment", "payment was declined"}, []string{"payment was declined"}},
		{"overlap merges", "abcdef", []string{"abcd", "cdef"}, []string{"abcdef"}},
		{"overlap unequal merges", "foobar", []string{"foob", "bar"}, []string{"foobar"}},
		{"self-overlap merges", "banana", []string{"ana"}, []string{"anana"}},
		{"triple overlap merges", "abcdefgh", []string{"abcd", "cdef", "efgh"}, []string{"abcdefgh"}},
		{"multibyte overlap merges", "Café crème", []string{"Café c", "é crè"}, []string{"Café crè"}},
		{"adjacent merges", "foobar", []string{"foo", "bar"}, []string{"foobar"}},
		{"empty and blank terms ignored", "anything", []string{"", "  ", "\t"}, nil},
		{"regex metachars literal", "cost (USD) $5.00?", []string{"(usd)", "$5.00?"}, []string{"(USD)", "$5.00?"}},
		{"multibyte", "Café crème — Ünïcödé 🚀 launch", []string{"crème", "ünïcödé", "🚀"}, []string{"crème", "Ünïcödé", "🚀"}},
		{"absent term", "hello", []string{"bye"}, nil},
		{"dotted capital I", "İstanbul office", []string{"office"}, []string{"office"}},
	}
	for _, c := range cases {
		spans := BuildMarkedText(c.text, c.terms)
		if got := marked(spans); !slices.Equal(got, c.want) {
			t.Errorf("%s: marked=%q want %q", c.name, got, c.want)
		}
		if spansText(spans) != c.text {
			t.Errorf("%s: spans do not reassemble text", c.name)
		}
	}
	if got := BuildMarkedText("", []string{"x"}); got != nil {
		t.Fatalf("empty text = %v", got)
	}
	invalid := "ok \xff\xfe bad"
	spans := BuildMarkedText(invalid, []string{"bad"})
	for _, s := range spans {
		if !utf8.ValidString(s.Text) {
			t.Fatalf("span %q is not valid UTF-8", s.Text)
		}
	}
	if marked(spans)[0] != "bad" {
		t.Fatalf("invalid utf8 spans = %v", spans)
	}
	many := make([]string, 100)
	for i := range many {
		many[i] = strings.Repeat("z", i+1)
	}
	if got := BuildMarkedText("zzz", many); len(got) != 1 || !got[0].Marked {
		t.Fatalf("term cap spans = %v", got)
	}
}

func FuzzBuildMarkedText(f *testing.F) {
	f.Add("Café crème 🚀", "crème")
	f.Add("aaaa", "")
	f.Add("\xff\xfeİ", "i")
	f.Fuzz(func(t *testing.T, text, term string) {
		spans := BuildMarkedText(text, []string{term, strings.ToUpper(term)})
		if spansText(spans) != strings.ToValidUTF8(text, "\uFFFD") {
			t.Fatalf("spans lost text")
		}
		for i, s := range spans {
			if s.Text == "" || !utf8.ValidString(s.Text) {
				t.Fatalf("bad span %q", s.Text)
			}
			if i > 0 && spans[i-1].Marked == s.Marked {
				t.Fatalf("adjacent spans with same mark state")
			}
		}
	})
}

func TestAndMultiBranchOrderAndPlannedIntegrations(t *testing.T) {
	w := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "r",
		Nodes: map[ir.NodeID]*ir.Node{
			"r": {
				ID: "r", Type: ir.TypeRule, Title: "From pager",
				Rule: &ir.Rule{Field: ir.FieldFrom, Value: "pager@example.com", YesNextID: "and1", NoNextID: ""},
			},
			"and1": {
				ID: "and1", Type: ir.TypeAnd, Title: "Notify & File",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b_slack", Label: "Ping Slack", NextID: "int1"},
					{ID: "b_jira", Label: "Open Ticket", NextID: "int2"},
					{ID: "b_file", Label: "Move to Alerts", NextID: "act_move"},
				}},
			},
			"int1": {
				ID: "int1", Type: ir.TypeIntegration, Title: "Post to #ops",
				Integration: &ir.Integration{
					ConnectionID:    "conn_slack",
					TitleTemplate:   "Alert: {{subject}}",
					MessageTemplate: "From {{from}}",
					IncludeBody:     false,
					Params:          map[string]string{"channel": "ops"},
				},
			},
			"int2": {
				ID: "int2", Type: ir.TypeIntegration, Title: "Create Jira Issue",
				Integration: &ir.Integration{
					ConnectionID:    "conn_jira",
					TitleTemplate:   "INC: {{subject}}",
					MessageTemplate: "Details",
					IncludeBody:     true,
					Params:          map[string]string{"project": "IT", "priority": "High"},
				},
			},
			"act_move": {
				ID: "act_move", Type: ir.TypeAction, Title: "Move Alerts",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts", Category: "Ops", Flag: true},
			},
		},
	}

	res := mustTrace(t, w, Email{FromAddress: "pager@example.com", Subject: "DB latency spike"}, Deps{})

	// Verify deterministic left-to-right visit order and And step BranchIDs.
	gotStepIDs := make([]ir.NodeID, 0, len(res.Steps))
	for _, s := range res.Steps {
		gotStepIDs = append(gotStepIDs, s.NodeID)
	}
	wantStepIDs := []ir.NodeID{"r", "and1", "int1", "int2", "act_move"}
	if !slices.Equal(gotStepIDs, wantStepIDs) {
		t.Fatalf("step order = %v, want %v", gotStepIDs, wantStepIDs)
	}
	andStep := res.Steps[1]
	if andStep.NodeType != ir.TypeAnd {
		t.Fatalf("and step NodeType = %q, want %q", andStep.NodeType, ir.TypeAnd)
	}
	if !slices.Equal(andStep.BranchIDs, []string{"b_slack", "b_jira", "b_file"}) {
		t.Fatalf("and step BranchIDs = %v, want [b_slack b_jira b_file]", andStep.BranchIDs)
	}

	// Verify planned integrations collected in deterministic left-to-right order.
	if len(res.Effects.Integrations) != 2 {
		t.Fatalf("planned integrations = %d, want 2: %+v", len(res.Effects.Integrations), res.Effects.Integrations)
	}
	p0, p1 := res.Effects.Integrations[0], res.Effects.Integrations[1]
	if p0.NodeID != "int1" || p0.Title != "Post to #ops" || p0.ConnectionID != "conn_slack" ||
		p0.TitleTemplate != "Alert: {{subject}}" || p0.MessageTemplate != "From {{from}}" ||
		p0.IncludeBody || p0.Params["channel"] != "ops" || p0.MatchedPath == "" {
		t.Fatalf("first PlannedIntegration = %+v", p0)
	}
	if p1.NodeID != "int2" || p1.Title != "Create Jira Issue" || p1.ConnectionID != "conn_jira" ||
		p1.TitleTemplate != "INC: {{subject}}" || p1.MessageTemplate != "Details" ||
		!p1.IncludeBody || p1.Params["project"] != "IT" || p1.Params["priority"] != "High" || p1.MatchedPath == "" {
		t.Fatalf("second PlannedIntegration = %+v", p1)
	}
	if p0.MatchedPath == p1.MatchedPath {
		t.Fatalf("expected distinct MatchedPath values for different lanes, both got %q", p0.MatchedPath)
	}

	// Params must be cloned so mutating Result never mutates workflow.
	res.Effects.Integrations[0].Params["channel"] = "mutated"
	res.Effects.Integrations[0].Params["injected"] = "bad"
	if w.Nodes["int1"].Integration.Params["channel"] != "ops" || len(w.Nodes["int1"].Integration.Params) != 1 {
		t.Fatalf("Trace aliased Integration.Params into workflow: %+v", w.Nodes["int1"].Integration.Params)
	}

	// Verify PlannedIntegration wire JSON contract.
	raw, err := json.Marshal(p1)
	if err != nil {
		t.Fatalf("marshal PlannedIntegration: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"node_id", "title", "connection_id", "title_template", "message_template", "include_body", "params", "matched_path"} {
		if _, ok := wire[key]; !ok {
			t.Fatalf("PlannedIntegration JSON missing key %q: %s", key, raw)
		}
	}
	minimalRaw, err := json.Marshal(PlannedIntegration{NodeID: "i", ConnectionID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	var minWire map[string]any
	if err := json.Unmarshal(minimalRaw, &minWire); err != nil {
		t.Fatal(err)
	}
	for _, omitted := range []string{"title", "title_template", "message_template", "include_body", "params", "matched_path"} {
		if _, exists := minWire[omitted]; exists {
			t.Fatalf("minimal PlannedIntegration must omit %q: %s", omitted, minimalRaw)
		}
	}
}

func TestAndMergesPlacementAndSideEffectsRegardlessOfLaneOrder(t *testing.T) {
	t.Run("integration in lane 1 and move_folder in lane 2 produces both", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "Both",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Notify", NextID: "i1"},
						{ID: "b2", Label: "Move", NextID: "m1"},
					}},
				},
				"i1": {ID: "i1", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: "conn_slack"}},
				"m1": {ID: "m1", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts", Category: "Ops", Flag: true}},
			},
		}
		res := mustTrace(t, w, Email{Subject: "Outage"}, Deps{})
		if res.Effects.Placement != ir.PlacementMoveFolder || res.Effects.Folder != "Alerts" ||
			!slices.Equal(res.Effects.Categories, []string{"Ops"}) || !res.Effects.Flag {
			t.Fatalf("unexpected effects = %+v", res.Effects)
		}
		if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].ConnectionID != "conn_slack" {
			t.Fatalf("unexpected integrations = %+v", res.Effects.Integrations)
		}
	})

	t.Run("move_folder in lane 1, integration in lane 2, modifier in lane 3 merges all", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "All three",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Move", NextID: "m1"},
						{ID: "b2", Label: "Notify", NextID: "i1"},
						{ID: "b3", Label: "Tag", NextID: "tag1"},
					}},
				},
				"m1":   {ID: "m1", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts", Category: "Ops"}},
				"i1":   {ID: "i1", Type: ir.TypeIntegration, Title: "Jira", Integration: &ir.Integration{ConnectionID: "conn_jira"}},
				"tag1": {ID: "tag1", Type: ir.TypeAction, Title: "Tag", Action: &ir.Action{Placement: ir.PlacementNone, Category: "Escalated", MarkRead: true, Flag: true}},
			},
		}
		res := mustTrace(t, w, Email{Subject: "Outage"}, Deps{})
		if res.Effects.Placement != ir.PlacementMoveFolder || res.Effects.Folder != "Alerts" ||
			!res.Effects.MarkRead || !res.Effects.Flag ||
			!slices.Equal(res.Effects.Categories, []string{"Ops", "Escalated"}) {
			t.Fatalf("unexpected merged effects = %+v", res.Effects)
		}
		if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].NodeID != "i1" {
			t.Fatalf("unexpected integrations = %+v", res.Effects.Integrations)
		}
	})

	t.Run("side-effect-only lanes stay in Inbox", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "Side effects",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Notify", NextID: "i1"},
						{ID: "b2", Label: "Tag", NextID: "tag1"},
					}},
				},
				"i1":   {ID: "i1", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: "conn_slack"}},
				"tag1": {ID: "tag1", Type: ir.TypeAction, Title: "Tag", Action: &ir.Action{Placement: ir.PlacementNone, Category: "Logged"}},
			},
		}
		res := mustTrace(t, w, Email{}, Deps{})
		if res.Effects.Placement != ir.PlacementKeepInbox || res.Effects.Folder != ir.BinInbox ||
			!slices.Equal(res.Effects.Categories, []string{"Logged"}) || len(res.Effects.Integrations) != 1 {
			t.Fatalf("unexpected side-effect-only effects = %+v", res.Effects)
		}
	})

	t.Run("conditional branches inside And lanes collect only reached integrations", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "Conditional",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Attachment?", NextID: "r1"},
						{ID: "b2", Label: "From CEO?", NextID: "r2"},
					}},
				},
				"r1": {ID: "r1", Type: ir.TypeRule, Title: "Has file", Rule: &ir.Rule{Field: ir.FieldHasAttachment, YesNextID: "i1"}},
				"i1": {ID: "i1", Type: ir.TypeIntegration, Title: "Archive File", Integration: &ir.Integration{ConnectionID: "conn_drive"}},
				"r2": {ID: "r2", Type: ir.TypeRule, Title: "CEO", Rule: &ir.Rule{Field: ir.FieldFrom, Value: "ceo@example.com", YesNextID: "i2"}},
				"i2": {ID: "i2", Type: ir.TypeIntegration, Title: "Page", Integration: &ir.Integration{ConnectionID: "conn_pager"}},
			},
		}
		res := mustTrace(t, w, Email{FromAddress: "vendor@example.com", HasAttachments: true}, Deps{})
		if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].NodeID != "i1" {
			t.Fatalf("expected only i1, got %+v", res.Effects.Integrations)
		}
	})

	t.Run("deciders across And lanes sum usage and return partial steps on error", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "Two AI lanes",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "L1", NextID: "d1"},
						{ID: "b2", Label: "L2", NextID: "d2"},
					}},
				},
				"d1": {ID: "d1", Type: ir.TypeDecider, Title: "D1", Decider: &ir.Decider{Mode: ir.ModeYesNo, Question: "q1?", YesCriteria: "y", NoCriteria: "n", Threshold: 50, YesNextID: "i1"}},
				"i1": {ID: "i1", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: "c1"}},
				"d2": {ID: "d2", Type: ir.TypeDecider, Title: "D2", Decider: &ir.Decider{Mode: ir.ModeYesNo, Question: "q2?", YesCriteria: "y", NoCriteria: "n", Threshold: 50, YesNextID: "m1"}},
				"m1": {ID: "m1", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts"}},
			},
		}
		res := mustTrace(t, w, Email{}, Deps{Decide: func(_ context.Context, n *ir.Node, _ Email) (DeciderAnswer, error) {
			return DeciderAnswer{Probability: 0.9, Provider: "jev", Model: "jev-1", InputTokens: 40, OutputTokens: 2}, nil
		}})
		if res.Usage.InputTokens != 80 || res.Usage.OutputTokens != 4 || len(res.Effects.Integrations) != 1 || res.Effects.Folder != "Alerts" {
			t.Fatalf("usage=%+v effects=%+v", res.Usage, res.Effects)
		}

		boom := errors.New("lane2 down")
		partial, err := Trace(context.Background(), w, Email{}, Deps{Decide: func(_ context.Context, n *ir.Node, _ Email) (DeciderAnswer, error) {
			if n.ID == "d2" {
				return DeciderAnswer{}, boom
			}
			return DeciderAnswer{Probability: 0.9}, nil
		}})
		if !errors.Is(err, boom) {
			t.Fatalf("expected lane2 error, got %v", err)
		}
		if len(partial.Effects.Integrations) != 1 {
			t.Fatalf("expected partial lane1 progress preserved, got %+v", partial)
		}
	})

	t.Run("open and dangling And lanes skipped cleanly", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "Sparse",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Open", NextID: ""},
						{ID: "b2", Label: "Dangling", NextID: "ghost"},
						{ID: "b3", Label: "Live", NextID: "i1"},
					}},
				},
				"i1": {ID: "i1", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: "c1"}},
			},
		}
		res := mustTrace(t, w, Email{}, Deps{})
		if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].NodeID != "i1" {
			t.Fatalf("expected i1 after open/dangling lanes, got %+v", res.Effects.Integrations)
		}
	})

	t.Run("shape, cycle, and cancel guards for And and Integration", func(t *testing.T) {
		nilAnd := &ir.Workflow{IRVersion: ir.Version, RootID: "a", Nodes: map[ir.NodeID]*ir.Node{"a": {ID: "a", Type: ir.TypeAnd}}}
		if _, err := Trace(context.Background(), nilAnd, Email{}, Deps{}); !errors.Is(err, ErrUnknownNodeShape) {
			t.Fatalf("nil And err = %v, want ErrUnknownNodeShape", err)
		}
		nilInt := &ir.Workflow{IRVersion: ir.Version, RootID: "i", Nodes: map[ir.NodeID]*ir.Node{"i": {ID: "i", Type: ir.TypeIntegration}}}
		if _, err := Trace(context.Background(), nilInt, Email{}, Deps{}); !errors.Is(err, ErrUnknownNodeShape) {
			t.Fatalf("nil Integration err = %v, want ErrUnknownNodeShape", err)
		}
		cyclic := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {ID: "a", Type: ir.TypeAnd, Title: "Cycle", And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Loop", NextID: "a"},
					{ID: "b2", Label: "Open"},
				}}},
			},
		}
		if _, err := Trace(context.Background(), cyclic, Email{}, Deps{}); !errors.Is(err, ErrCycle) {
			t.Fatalf("cycle err = %v, want ErrCycle", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := Trace(ctx, cyclic, Email{}, Deps{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v, want context.Canceled", err)
		}
	})
}

// TestTraceClearsTrackThreadOnTerminalActionAndFollowThread uses defensive
// invalid-IR workflows (valid IR forbids two placement lanes under And) to
// prove left-to-right terminal traceAction and followThread both clear any
// prior TrackThread and TrackNodeID.
func TestTraceClearsTrackThreadOnTerminalActionAndFollowThread(t *testing.T) {
	t.Run("traceAction without TrackThread clears prior TrackThread and TrackNodeID", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "Overwrite placement",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Tracked Move", NextID: "act1"},
						{ID: "b2", Label: "Untracked Archive", NextID: "act2"},
					}},
				},
				"act1": {ID: "act1", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Old", TrackThread: true}},
				"act2": {ID: "act2", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive, TrackThread: false}},
			},
		}
		res := mustTrace(t, w, Email{}, Deps{})
		if res.Effects.Placement != ir.PlacementArchive {
			t.Fatalf("Placement = %s, want archive", res.Effects.Placement)
		}
		if res.Effects.TrackThread || res.Effects.TrackNodeID != "" {
			t.Fatalf("stale TrackThread/TrackNodeID after untracked terminal action: %+v", res.Effects)
		}
	})

	t.Run("followThread clears prior TrackThread and TrackNodeID", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a",
			Nodes: map[ir.NodeID]*ir.Node{
				"a": {
					ID: "a", Type: ir.TypeAnd, Title: "Tracked then Follow",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Tracked Move", NextID: "act1"},
						{ID: "b2", Label: "Follow Thread", NextID: "kt"},
					}},
				},
				"act1": {ID: "act1", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Old", TrackThread: true}},
				"kt":   {ID: "kt", Type: ir.TypeRule, Title: "Known thread", Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: ""}},
			},
		}
		route := ThreadRoute{OriginNodeID: "orig_node", DestinationFolder: "Projects/Beta", WorkflowVersionID: 9}
		lookup := func(context.Context, string) (ThreadRoute, bool, error) { return route, true, nil }
		res := mustTrace(t, w, Email{ConversationID: "conv-9"}, Deps{KnownThread: lookup})
		if res.Effects.Placement != ir.PlacementMoveFolder || res.Effects.Folder != "Projects/Beta" || res.Effects.FollowedThread == nil {
			t.Fatalf("expected followThread placement, got %+v", res.Effects)
		}
		if res.Effects.TrackThread || res.Effects.TrackNodeID != "" {
			t.Fatalf("stale TrackThread/TrackNodeID after followThread: %+v", res.Effects)
		}
	})
}

func TestTraceNeverLeaksEmailBodyIntoResultINV2(t *testing.T) {
	const canaryBody = "TOP_SECRET_EMAIL_BODY_CANARY_9f3a8c2d_NEVER_SERIALIZE"
	w := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a",
		Nodes: map[ir.NodeID]*ir.Node{
			"a": {
				ID: "a", Type: ir.TypeAnd, Title: "Escalate & File",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Jira", NextID: "i1"},
					{ID: "b2", Label: "File", NextID: "m1"},
				}},
			},
			"i1": {
				ID: "i1", Type: ir.TypeIntegration, Title: "Create Ticket",
				Integration: &ir.Integration{
					ConnectionID:    "conn_jira",
					TitleTemplate:   "Ticket: {{subject}}",
					MessageTemplate: "Body forwarded by runner",
					IncludeBody:     true,
					Params:          map[string]string{"project": "OPS"},
				},
			},
			"m1": {
				ID: "m1", Type: ir.TypeAction, Title: "Move",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts"},
			},
		},
	}

	res := mustTrace(t, w, Email{
		FromAddress: "ops@example.com",
		Subject:     "Production incident",
		Body:        canaryBody,
	}, Deps{})

	if len(res.Effects.Integrations) != 1 || !res.Effects.Integrations[0].IncludeBody {
		t.Fatalf("expected planned integration with IncludeBody=true, got %+v", res.Effects.Integrations)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(Result): %v", err)
	}
	if strings.Contains(string(raw), canaryBody) {
		t.Fatalf("INV-2 violation: email body canary leaked into serialized Trace Result: %s", raw)
	}
}

func TestTraceIsPureZeroNetworkIOINV3(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	w := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a",
		Nodes: map[ir.NodeID]*ir.Node{
			"a": {
				ID: "a", Type: ir.TypeAnd, Title: "Webhook & Move",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Notify", NextID: "i1"},
					{ID: "b2", Label: "Keep", NextID: "k1"},
				}},
			},
			"i1": {
				ID: "i1", Type: ir.TypeIntegration, Title: "Webhook",
				Integration: &ir.Integration{
					ConnectionID:    "conn_webhook",
					TitleTemplate:   "Alert",
					MessageTemplate: srv.URL,
					Params:          map[string]string{"target_url": srv.URL},
				},
			},
			"k1": {ID: "k1", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
		},
	}

	res := mustTrace(t, w, Email{Subject: "Test"}, Deps{})
	if hit {
		t.Fatal("INV-3 violation: Trace performed network I/O to integration endpoint")
	}
	if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].ConnectionID != "conn_webhook" {
		t.Fatalf("expected planned integration recorded offline, got %+v", res.Effects.Integrations)
	}
}

func TestIntegrationContinueNextAndStop(t *testing.T) {
	t.Run("continue_next=true records integration and continues to downstream action", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r1",
			Nodes: map[ir.NodeID]*ir.Node{
				"r1": {
					ID: "r1", Type: ir.TypeRule, Title: "Urgent alerts",
					Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "alert", YesNextID: "i1"},
				},
				"i1": {
					ID: "i1", Type: ir.TypeIntegration, Title: "Notify Slack",
					Integration: &ir.Integration{
						ConnectionID:  "conn_slack",
						TitleTemplate: "{{subject}}",
						ContinueNext:  true,
						NextID:        "a1",
					},
				},
				"a1": {
					ID: "a1", Type: ir.TypeAction, Title: "File & tag",
					Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Alerts", Category: "Notified"},
				},
			},
		}

		res := mustTrace(t, w, Email{Subject: "ALERT: disk full"}, Deps{})
		if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].NodeID != "i1" {
			t.Fatalf("planned integrations = %+v, want i1", res.Effects.Integrations)
		}
		if res.Effects.Placement != ir.PlacementMoveFolder || res.Effects.Folder != "Alerts" {
			t.Fatalf("placement/folder = %s/%q, want move_folder/Alerts", res.Effects.Placement, res.Effects.Folder)
		}
		if !slices.Equal(res.Effects.Categories, []string{"Notified"}) {
			t.Fatalf("categories = %v, want [Notified]", res.Effects.Categories)
		}
		if len(res.Steps) != 3 {
			t.Fatalf("steps len = %d, want 3: %+v", len(res.Steps), res.Steps)
		}
		if res.Steps[1].NodeID != "i1" || res.Steps[1].BranchID != ir.BranchContinue || res.Steps[1].BranchLabel != "Continue" {
			t.Fatalf("integration TraceStep = %+v, want BranchID=%q BranchLabel=%q", res.Steps[1], ir.BranchContinue, "Continue")
		}
	})

	t.Run("continue_next=false stops at integration and leaves mail in Inbox", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r1",
			Nodes: map[ir.NodeID]*ir.Node{
				"r1": {
					ID: "r1", Type: ir.TypeRule, Title: "Urgent alerts",
					Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "alert", YesNextID: "i1"},
				},
				"i1": {
					ID: "i1", Type: ir.TypeIntegration, Title: "Notify Slack",
					Integration: &ir.Integration{
						ConnectionID: "conn_slack",
						ContinueNext: false,
					},
				},
			},
		}

		res := mustTrace(t, w, Email{Subject: "ALERT: disk full"}, Deps{})
		if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].NodeID != "i1" {
			t.Fatalf("planned integrations = %+v, want i1", res.Effects.Integrations)
		}
		if res.Effects.Placement != ir.PlacementKeepInbox || res.Effects.Folder != ir.BinInbox {
			t.Fatalf("placement/folder = %s/%q, want keep_inbox/Inbox", res.Effects.Placement, res.Effects.Folder)
		}
		if res.Steps[1].BranchID != BranchStop || res.Steps[1].BranchLabel != "Queued" {
			t.Fatalf("stop integration TraceStep = %+v, want BranchID=%q BranchLabel=%q", res.Steps[1], BranchStop, "Queued")
		}
	})
}

func TestKnownThreadOpenYesAppliesFolderRouteAndJiraThreadFollowUp(t *testing.T) {
	w := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "r_known",
		Nodes: map[ir.NodeID]*ir.Node{
			"r_known": {
				ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
				Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "a_fallback"},
			},
			"a_fallback": {
				ID: "a_fallback", Type: ir.TypeAction, Title: "Fallback Archive",
				Action: &ir.Action{Placement: ir.PlacementArchive},
			},
			"n_jira": {
				ID: "n_jira", Type: ir.TypeIntegration, Title: "Escalate to Jira",
				Integration: &ir.Integration{
					ConnectionID:    "conn_jira",
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
					Params:          map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
				},
			},
		},
	}

	route := ThreadRoute{OriginNodeID: "a_prev", DestinationFolder: "Projects/Alpha", WorkflowVersionID: 5}
	var gotConv string
	var gotReplyIDs []string
	res := mustTrace(t, w, Email{
		ConversationID: "conv-both-1",
		ReplyTargetIDs: []string{"<root-msg@example.com>", "<prev-msg@example.com>"},
		Subject:        "Re: Production rollout",
	}, Deps{
		KnownThread: func(_ context.Context, convID string) (ThreadRoute, bool, error) {
			return route, convID == "conv-both-1", nil
		},
		JiraThreadFollowUp: func(_ context.Context, convID string, replyTargetIDs []string) ([]string, error) {
			gotConv = convID
			gotReplyIDs = append([]string(nil), replyTargetIDs...)
			return []string{"n_jira"}, nil
		},
	})

	if gotConv != "conv-both-1" || !slices.Equal(gotReplyIDs, []string{"<root-msg@example.com>", "<prev-msg@example.com>"}) {
		t.Fatalf("JiraThreadFollowUp args = (%q, %v), want conv-both-1 + ReplyTargetIDs", gotConv, gotReplyIDs)
	}
	if res.Effects.Placement != ir.PlacementMoveFolder || res.Effects.Folder != "Projects/Alpha" || res.Effects.FollowedThread == nil || *res.Effects.FollowedThread != route {
		t.Fatalf("expected folder route applied, got effects=%+v", res.Effects)
	}
	if len(res.Effects.Integrations) != 1 {
		t.Fatalf("expected 1 PlannedIntegration, got %+v", res.Effects.Integrations)
	}
	pi := res.Effects.Integrations[0]
	if pi.NodeID != "n_jira" || pi.ConnectionID != "conn_jira" || !pi.IncludeBody || pi.Params["thread_comments"] != "1" {
		t.Fatalf("unexpected PlannedIntegration: %+v", pi)
	}
	// Mutating PlannedIntegration.Params must not mutate workflow IR.
	pi.Params["thread_comments"] = "mutated"
	if w.Nodes["n_jira"].Integration.Params["thread_comments"] != "1" {
		t.Fatal("JiraThreadFollowUp aliased Integration.Params into workflow")
	}

	var sawFollowStep, sawIntStep bool
	for _, s := range res.Steps {
		if s.BranchID == BranchFollowThread {
			sawFollowStep = true
		}
		if s.NodeID == "n_jira" && s.NodeType == ir.TypeIntegration {
			sawIntStep = true
		}
	}
	if !sawFollowStep || !sawIntStep {
		t.Fatalf("expected both follow_thread and integration TraceSteps, got %+v", res.Steps)
	}
}

func TestKnownThreadOpenYesMatchesJiraThreadFollowUpWithoutFolderRoute(t *testing.T) {
	// "Jira, then stop" workflow: no folder route was tracked, only a threaded Jira node.
	w := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "r_known",
		Nodes: map[ir.NodeID]*ir.Node{
			"r_known": {
				ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
				Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "a_archive"},
			},
			"a_archive": {
				ID: "a_archive", Type: ir.TypeAction, Title: "Archive unmatched",
				Action: &ir.Action{Placement: ir.PlacementArchive},
			},
			"n_jira": {
				ID: "n_jira", Type: ir.TypeIntegration, Title: "IT Helpdesk Ticket",
				Integration: &ir.Integration{
					ConnectionID:    "conn_jsm",
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
					Params:          map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"},
				},
			},
		},
	}

	res := mustTrace(t, w, Email{
		ConversationID: "conv-jira-only",
		ReplyTargetIDs: []string{"<root-jsm@example.com>"},
		Subject:        "Re: VPN access",
	}, Deps{
		KnownThread: func(context.Context, string) (ThreadRoute, bool, error) {
			return ThreadRoute{}, false, nil
		},
		JiraThreadFollowUp: func(_ context.Context, convID string, replyTargetIDs []string) ([]string, error) {
			if convID == "conv-jira-only" && len(replyTargetIDs) == 1 {
				return []string{"n_jira"}, nil
			}
			return nil, nil
		},
	})

	if res.Effects.Placement != ir.PlacementKeepInbox || res.Effects.Folder != ir.BinInbox {
		t.Fatalf("expected Inbox placement when KnownThread=false + JiraThreadFollowUp hit, got %+v", res.Effects)
	}
	if len(res.Effects.Integrations) != 1 || res.Effects.Integrations[0].NodeID != "n_jira" || res.Effects.Integrations[0].ConnectionID != "conn_jsm" {
		t.Fatalf("expected PlannedIntegration for n_jira, got %+v", res.Effects.Integrations)
	}
	if len(res.Steps) < 2 || res.Steps[0].NodeID != "r_known" || res.Steps[0].BranchID != ir.BranchYes {
		t.Fatalf("expected known_thread step BranchYes, got %+v", res.Steps)
	}
	var sawIntStep bool
	for _, s := range res.Steps {
		if s.NodeID == "n_jira" && s.NodeType == ir.TypeIntegration {
			sawIntStep = true
		}
	}
	if !sawIntStep {
		t.Fatalf("expected TraceStep for n_jira, got %+v", res.Steps)
	}
}

func TestKnownThreadIgnoresInactiveOrMissingJiraThreadFollowUpNodes(t *testing.T) {
	w := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "r_known",
		Nodes: map[ir.NodeID]*ir.Node{
			"r_known": {
				ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
				Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "a_no"},
			},
			"a_no": {
				ID: "a_no", Type: ir.TypeAction, Title: "No lane archive",
				Action: &ir.Action{Placement: ir.PlacementArchive},
			},
			"n_jira_omitted": {
				ID: "n_jira_omitted", Type: ir.TypeIntegration, Title: "Jira no param",
				Integration: &ir.Integration{
					ConnectionID: "conn_jira",
					Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
				},
			},
			"n_jira_disabled": {
				ID: "n_jira_disabled", Type: ir.TypeIntegration, Title: "Jira param empty",
				Integration: &ir.Integration{
					ConnectionID: "conn_jira",
					Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": ""},
				},
			},
		},
	}

	staleLookup := func(context.Context, string, []string) ([]string, error) {
		return []string{"n_jira_omitted", "n_jira_disabled", "n_does_not_exist", "a_no"}, nil
	}

	t.Run("no_folder_route_falls_through_to_No_lane", func(t *testing.T) {
		res := mustTrace(t, w, Email{
			ConversationID: "conv-stale-1",
			ReplyTargetIDs: []string{"<r1@example.com>"},
		}, Deps{
			KnownThread:        func(context.Context, string) (ThreadRoute, bool, error) { return ThreadRoute{}, false, nil },
			JiraThreadFollowUp: staleLookup,
		})
		if res.Effects.Placement != ir.PlacementArchive {
			t.Fatalf("expected fallthrough to NoNextID (Archive), got %+v", res.Effects)
		}
		if len(res.Effects.Integrations) != 0 {
			t.Fatalf("expected 0 integrations for inactive/missing nodes, got %+v", res.Effects.Integrations)
		}
	})

	t.Run("with_folder_route_applies_folder_only_and_emits_zero_integrations", func(t *testing.T) {
		route := ThreadRoute{OriginNodeID: "a_old", DestinationFolder: "Support", WorkflowVersionID: 2}
		res := mustTrace(t, w, Email{
			ConversationID: "conv-stale-2",
			ReplyTargetIDs: []string{"<r2@example.com>"},
		}, Deps{
			KnownThread:        func(context.Context, string) (ThreadRoute, bool, error) { return route, true, nil },
			JiraThreadFollowUp: staleLookup,
		})
		if res.Effects.Placement != ir.PlacementMoveFolder || res.Effects.Folder != "Support" {
			t.Fatalf("expected folder route Support, got %+v", res.Effects)
		}
		if len(res.Effects.Integrations) != 0 {
			t.Fatalf("expected 0 integrations for inactive/missing nodes, got %+v", res.Effects.Integrations)
		}
	})
}

func TestHigherPriorityRuleAboveKnownThreadNotBypassedByJiraThreadFollowUp(t *testing.T) {
	w := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "r_ooo",
		Nodes: map[ir.NodeID]*ir.Node{
			"r_ooo": {
				ID: "r_ooo", Type: ir.TypeRule, Title: "Out of Office",
				Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "Out of Office", YesNextID: "a_archive", NoNextID: "r_known"},
			},
			"a_archive": {
				ID: "a_archive", Type: ir.TypeAction, Title: "Archive OOO",
				Action: &ir.Action{Placement: ir.PlacementArchive},
			},
			"r_known": {
				ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
				Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "a_keep"},
			},
			"a_keep": {
				ID: "a_keep", Type: ir.TypeAction, Title: "Keep",
				Action: &ir.Action{Placement: ir.PlacementKeepInbox},
			},
			"n_jira": {
				ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira",
				Integration: &ir.Integration{
					ConnectionID: "conn_jira",
					Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
				},
			},
		},
	}

	followUpCalls := 0
	res := mustTrace(t, w, Email{
		Subject:        "Automatic reply: Out of Office: Re: Server down",
		ConversationID: "conv-ooo-1",
		ReplyTargetIDs: []string{"<root-ooo@example.com>"},
	}, Deps{
		JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
			followUpCalls++
			return []string{"n_jira"}, nil
		},
	})

	if res.Effects.Placement != ir.PlacementArchive {
		t.Fatalf("higher-priority OOO rule bypassed: Placement=%s, want archive", res.Effects.Placement)
	}
	if len(res.Effects.Integrations) != 0 {
		t.Fatalf("expected 0 integrations when higher-priority rule matched, got %+v", res.Effects.Integrations)
	}
	if followUpCalls != 0 {
		t.Fatalf("JiraThreadFollowUp called %d times despite higher-priority rule matching first, want 0", followUpCalls)
	}
}

func TestKnownThreadJiraFollowUpPreventsDuplicatesAndRespectsMaxIntegrationsPerPath(t *testing.T) {
	t.Run("does_not_duplicate_already_planned_or_repeated_node_ids", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"a_and": {
					ID: "a_and", Type: ir.TypeAnd, Title: "Direct + KnownThread",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Direct Jira", NextID: "n_jira_1"},
						{ID: "b2", Label: "Known Thread", NextID: "r_known"},
					}},
				},
				"n_jira_1": {
					ID: "n_jira_1", Type: ir.TypeIntegration, Title: "Jira 1",
					Integration: &ir.Integration{
						ConnectionID: "conn_jira",
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
				"n_jira_2": {
					ID: "n_jira_2", Type: ir.TypeIntegration, Title: "Jira 2",
					Integration: &ir.Integration{
						ConnectionID: "conn_jira",
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Bug", "thread_comments": "1"},
					},
				},
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: ""},
				},
			},
		}

		res := mustTrace(t, w, Email{
			ConversationID: "conv-dedup",
			ReplyTargetIDs: []string{"<dup@example.com>"},
		}, Deps{
			JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
				return []string{"n_jira_1", "n_jira_2", "n_jira_2", "n_jira_1"}, nil
			},
		})
		if len(res.Effects.Integrations) != 2 {
			t.Fatalf("expected 2 unique integrations [n_jira_1, n_jira_2], got %+v", res.Effects.Integrations)
		}
		if res.Effects.Integrations[0].NodeID != "n_jira_1" || res.Effects.Integrations[1].NodeID != "n_jira_2" {
			t.Fatalf("unexpected integration IDs: %+v", res.Effects.Integrations)
		}
	})

	t.Run("caps_total_planned_integrations_at_MaxIntegrationsPerPath", func(t *testing.T) {
		nodes := map[ir.NodeID]*ir.Node{
			"r_known": {
				ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
				Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: ""},
			},
		}
		returnedIDs := make([]string, 0, ir.MaxIntegrationsPerPath+3)
		for i := 1; i <= ir.MaxIntegrationsPerPath+3; i++ {
			id := ir.NodeID("n_j" + string(rune('0'+i)))
			nodes[id] = &ir.Node{
				ID: id, Type: ir.TypeIntegration, Title: "Jira " + string(id),
				Integration: &ir.Integration{
					ConnectionID: "conn_jira",
					Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
				},
			}
			returnedIDs = append(returnedIDs, string(id))
		}
		w := &ir.Workflow{IRVersion: ir.Version, RootID: "r_known", Nodes: nodes}

		res := mustTrace(t, w, Email{
			ConversationID: "conv-cap",
			ReplyTargetIDs: []string{"<cap@example.com>"},
		}, Deps{
			JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
				return returnedIDs, nil
			},
		})
		if len(res.Effects.Integrations) != ir.MaxIntegrationsPerPath {
			t.Fatalf("len(Integrations) = %d, want capped at ir.MaxIntegrationsPerPath (%d)", len(res.Effects.Integrations), ir.MaxIntegrationsPerPath)
		}
	})

	t.Run("propagates_JiraThreadFollowUp_error", func(t *testing.T) {
		w := singleRule(ir.FieldKnownThread, "")
		w.Nodes["r"].Rule.YesNextID = ""
		delete(w.Nodes, "yes")
		boom := errors.New("thread link db error")
		_, err := Trace(context.Background(), w, Email{
			ConversationID: "conv-err",
			ReplyTargetIDs: []string{"<err@example.com>"},
		}, Deps{
			JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
				return nil, boom
			},
		})
		if !errors.Is(err, boom) {
			t.Fatalf("Trace err = %v, want %v", err, boom)
		}
	})

	t.Run("closed_YesNextID_routes_to_YesNextID_without_auto_injecting_followThread_integrations", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_known",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread wired",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "a_custom", NoNextID: "a_keep"},
				},
				"a_custom": {
					ID: "a_custom", Type: ir.TypeAction, Title: "Custom Archive",
					Action: &ir.Action{Placement: ir.PlacementArchive},
				},
				"a_keep": {
					ID: "a_keep", Type: ir.TypeAction, Title: "Keep Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Threaded Jira",
					Integration: &ir.Integration{
						ConnectionID: "conn_jira",
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
			},
		}

		route := ThreadRoute{OriginNodeID: "a_prev", DestinationFolder: "Projects/Alpha", WorkflowVersionID: 5}
		for _, hasRoute := range []bool{true, false} {
			name := "without_folder_route"
			if hasRoute {
				name = "with_folder_route"
			}
			t.Run(name, func(t *testing.T) {
				res := mustTrace(t, w, Email{
					ConversationID: "conv-closed-yes",
					ReplyTargetIDs: []string{"<closed-yes@example.com>"},
				}, Deps{
					KnownThread: func(context.Context, string) (ThreadRoute, bool, error) {
						return route, hasRoute, nil
					},
					JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
						return []string{"n_jira"}, nil
					},
				})
				if hasRoute {
					if res.Steps[0].BranchID != ir.BranchYes || len(res.Steps) < 2 || res.Steps[1].NodeID != "a_custom" {
						t.Fatalf("with_folder_route: expected Yes -> a_custom, got steps=%+v", res.Steps)
					}
					if res.Effects.Placement != ir.PlacementArchive || res.Effects.FollowedThread != nil {
						t.Fatalf("with_folder_route: closed YesNextID must route to a_custom (Archive) without followThread, got %+v", res.Effects)
					}
					if len(res.Effects.Integrations) != 0 {
						t.Fatalf("with_folder_route: closed YesNextID must not auto-inject open-lane Jira follow-up integrations, got %+v", res.Effects.Integrations)
					}
					return
				}
				if res.Steps[0].BranchID != ir.BranchNo || len(res.Steps) < 2 || res.Steps[1].NodeID != "a_keep" {
					t.Fatalf("without_folder_route: closed YesNextID must not match JiraThreadFollowUp and must route to NoNextID (a_keep), got steps=%+v", res.Steps)
				}
				if res.Effects.Placement != ir.PlacementKeepInbox || res.Effects.FollowedThread != nil {
					t.Fatalf("without_folder_route: closed YesNextID must route to NoNextID (KeepInbox) without followThread, got %+v", res.Effects)
				}
				if len(res.Effects.Integrations) != 0 {
					t.Fatalf("without_folder_route: closed YesNextID must not inject Jira follow-up integrations, got %+v", res.Effects.Integrations)
				}
			})
		}
	})
}

func TestKnownThreadFollowThreadMarksPlannedIntegrationFollowThread(t *testing.T) {
	t.Run("distinguishes_follow_thread_from_direct_integration", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"a_and": {
					ID: "a_and", Type: ir.TypeAnd, Title: "Direct + KnownThread",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Direct Jira", NextID: "n_jira_direct"},
						{ID: "b2", Label: "Known Thread", NextID: "r_known"},
					}},
				},
				"n_jira_direct": {
					ID: "n_jira_direct", Type: ir.TypeIntegration, Title: "Direct Jira",
					Integration: &ir.Integration{
						ConnectionID: "conn_jira",
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
				"n_jira_follow": {
					ID: "n_jira_follow", Type: ir.TypeIntegration, Title: "Follow-up Jira",
					Integration: &ir.Integration{
						ConnectionID: "conn_jira",
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Bug", "thread_comments": "1"},
					},
				},
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: ""},
				},
			},
		}

		res := mustTrace(t, w, Email{
			ConversationID: "conv-ft-mark",
			ReplyTargetIDs: []string{"<root-ft@example.com>"},
		}, Deps{
			JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
				return []string{"n_jira_follow"}, nil
			},
		})

		if len(res.Effects.Integrations) != 2 {
			t.Fatalf("expected 2 PlannedIntegrations, got %+v", res.Effects.Integrations)
		}
		byID := make(map[ir.NodeID]PlannedIntegration, 2)
		for _, pi := range res.Effects.Integrations {
			byID[pi.NodeID] = pi
		}
		direct, ok := byID["n_jira_direct"]
		if !ok {
			t.Fatalf("missing n_jira_direct in %+v", res.Effects.Integrations)
		}
		if direct.FollowThread {
			t.Fatalf("directly-reached integration n_jira_direct has FollowThread=true, want false: %+v", direct)
		}
		follow, ok := byID["n_jira_follow"]
		if !ok {
			t.Fatalf("missing n_jira_follow in %+v", res.Effects.Integrations)
		}
		if !follow.FollowThread {
			t.Fatalf("followThread-produced integration n_jira_follow has FollowThread=false, want true: %+v", follow)
		}
	})

	t.Run("standalone_open_known_thread_sets_true_and_no_lane_direct_sets_false", func(t *testing.T) {
		w := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_known",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "n_jira"},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Threaded Jira",
					Integration: &ir.Integration{
						ConnectionID: "conn_jira",
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
			},
		}

		resFollow := mustTrace(t, w, Email{
			ConversationID: "conv-ft-standalone",
			ReplyTargetIDs: []string{"<root-standalone@example.com>"},
		}, Deps{
			JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
				return []string{"n_jira"}, nil
			},
		})
		if len(resFollow.Effects.Integrations) != 1 || !resFollow.Effects.Integrations[0].FollowThread {
			t.Fatalf("followThread PlannedIntegration = %+v, want 1 item with FollowThread=true", resFollow.Effects.Integrations)
		}

		resDirect := mustTrace(t, w, Email{
			ConversationID: "conv-ft-direct",
		}, Deps{
			JiraThreadFollowUp: func(context.Context, string, []string) ([]string, error) {
				return nil, nil
			},
		})
		if len(resDirect.Effects.Integrations) != 1 || resDirect.Effects.Integrations[0].FollowThread {
			t.Fatalf("direct No-lane PlannedIntegration = %+v, want 1 item with FollowThread=false", resDirect.Effects.Integrations)
		}
	})
}
