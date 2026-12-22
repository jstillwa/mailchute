// Package engine is the deterministic workflow evaluator. It performs no I/O
// of its own: thread memory and AI deciders are injected through Deps, so the
// board testbench and the live runner trace a message the same way.
package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/ir"
)

// Email is the message view the engine evaluates. Body is plain text (the
// graph package strips HTML and caps it before tracing).
type Email struct {
	ImmutableID        string
	ConversationID     string
	ReplyTargetIDs     []string
	FromAddress        string
	FromName           string
	To                 []string
	Cc                 []string
	Subject            string
	Body               string
	HasAttachments     bool
	HasListUnsubscribe bool
	ReceivedAt         time.Time
}

// ThreadRoute is a conversation_routes row: where an earlier message in the
// conversation was placed, and by which node.
type ThreadRoute struct {
	OriginNodeID      ir.NodeID `json:"origin_node_id"`
	DestinationFolder string    `json:"destination_folder"`
	WorkflowVersionID int64     `json:"workflow_version_id"`
}

// KnownThreadLookup returns the tracked route for a conversation, if any.
type KnownThreadLookup func(ctx context.Context, conversationID string) (ThreadRoute, bool, error)

// JiraThreadFollowUpLookup returns active integration node IDs linked to a
// tracked Jira thread whose stored Message-ID matches replyTargetIDs.
type JiraThreadFollowUpLookup func(ctx context.Context, conversationID string, replyTargetIDs []string) ([]string, error)

// GALMemberLookup checks whether senderEmail belongs to a cached GAL ref
// ('dept:<name>' or 'group:<entra_id>').
type GALMemberLookup func(ctx context.Context, ref, senderEmail string) (bool, error)

// DeciderAnswer is a provider's raw answer for one decider node. The engine,
// not the provider, maps it onto a lane.
type DeciderAnswer struct {
	// choice: the chosen bucket ID ("" or "other" for unsure), the
	// provider's confidence in it (0–1), and optional per-bucket probabilities.
	BucketID      string
	Confidence    float64
	Probabilities map[string]float64

	// yesno: probability the answer is yes (0–1).
	Probability float64

	// scale: 1-based level index.
	Rating int

	Reason       string
	MatchedTerms []string
	Provider     string
	Model        string
	InputTokens  int
	OutputTokens int
}

// DeciderFunc asks an AI provider about one decider node.
type DeciderFunc func(ctx context.Context, node *ir.Node, email Email) (DeciderAnswer, error)

// Deps are the injected inputs that make Trace deterministic.
type Deps struct {
	Now                time.Time // required when the tree has an age_days rule
	KnownThread        KnownThreadLookup
	JiraThreadFollowUp JiraThreadFollowUpLookup
	GALMemberLookup    GALMemberLookup
	Decide             DeciderFunc
}

// Trace errors.
var (
	ErrNoClock          = errors.New("engine: age_days rule needs Deps.Now")
	ErrNoDecider        = errors.New("engine: tree reached a decider but Deps.Decide is nil")
	ErrInvalidAnswer    = errors.New("engine: decider answer out of range")
	ErrCycle            = errors.New("engine: workflow revisits a node")
	ErrUnknownNodeShape = errors.New("engine: node payload does not match its type")
)

// DeciderError wraps a provider failure with the node that asked. The runner
// defers the message; the testbench shows the partial trace.
type DeciderError struct {
	NodeID ir.NodeID
	Err    error
}

func (e *DeciderError) Error() string {
	return fmt.Sprintf("engine: decider at node %q: %v", e.NodeID, e.Err)
}

func (e *DeciderError) Unwrap() error { return e.Err }

// Score is one displayed probability bar.
type Score struct {
	Name string `json:"name"`
	Pct  int    `json:"pct"`
}

// DeciderUsage records which model answered and what it cost.
type DeciderUsage struct {
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
}

// TraceStep is one node visited, in order.
type TraceStep struct {
	NodeID       ir.NodeID      `json:"node_id"`
	NodeType     ir.NodeType    `json:"node_type"`
	Mode         ir.DeciderMode `json:"mode,omitempty"`
	Title        string         `json:"title"`
	BranchID     string         `json:"branch_id"`
	BranchIDs    []string       `json:"branch_ids,omitempty"`
	BranchLabel  string         `json:"branch_label"`
	SureWord     string         `json:"sure_word"`
	Reason       string         `json:"reason"`
	MatchedField ir.RuleField   `json:"matched_field,omitempty"`
	MatchedTerms []string       `json:"matched_terms,omitempty"`
	Scores       []Score        `json:"scores,omitempty"`
	Thread       *ThreadRoute   `json:"thread,omitempty"`
	Decider      *DeciderUsage  `json:"decider,omitempty"`
}

// Step branch IDs for actions.
const (
	BranchStop         = "stop"
	BranchFollowThread = "follow_thread"
)

// PlannedIntegration records a side-effect integration step reached during
// Trace without executing any network call or embedding email body content.
type PlannedIntegration struct {
	NodeID          ir.NodeID         `json:"node_id"`
	Title           string            `json:"title,omitempty"`
	ConnectionID    string            `json:"connection_id"`
	TitleTemplate   string            `json:"title_template,omitempty"`
	MessageTemplate string            `json:"message_template,omitempty"`
	IncludeBody     bool              `json:"include_body,omitempty"`
	Params          map[string]string `json:"params,omitempty"`
	MatchedPath     string            `json:"matched_path,omitempty"`
	FollowThread    bool              `json:"follow_thread,omitempty"`
}

// Effects is the net result of the path. Placement is keep_inbox whenever no
// terminal placement was reached.
type Effects struct {
	Placement   ir.Placement `json:"placement"`
	Folder      string       `json:"folder"`
	Categories  []string     `json:"categories"`
	MarkRead    bool         `json:"mark_read"`
	Flag        bool         `json:"flag"`
	TrackThread bool         `json:"track_thread"`
	// TrackNodeID is the placement node whose track_thread asks replies to
	// follow; it becomes conversation_routes.origin_node_id.
	TrackNodeID ir.NodeID `json:"track_node_id,omitempty"`
	// FollowedThread is set when a known_thread rule with an open Yes lane
	// placed the message where its conversation already lives.
	FollowedThread *ThreadRoute `json:"followed_thread,omitempty"`
	// Integrations lists side-effect integration steps reached on the trace.
	Integrations []PlannedIntegration `json:"integrations,omitempty"`
}

// Result is a full trace.
type Result struct {
	Steps   []TraceStep  `json:"steps"`
	Effects Effects      `json:"effects"`
	Summary string       `json:"summary"`
	Usage   DeciderUsage `json:"usage"`
}

// Trace walks w for email. A known_thread rule whose Yes lane is open follows
// the tracked folder route and any active Jira thread follow-up integrations,
// which is how "Replies follow here" and thread-linked Jira comments take
// effect. On a decider or lookup failure Trace returns the steps taken so far
// with the error.
func Trace(ctx context.Context, w *ir.Workflow, email Email, deps Deps) (Result, error) {
	res := Result{Effects: Effects{Placement: ir.PlacementKeepInbox, Folder: ir.BinInbox, Categories: []string{}}}
	if w == nil || w.RootID == "" || w.Nodes[w.RootID] == nil {
		res.Summary = "No steps in your tree yet — email stays safely in Inbox."
		return res, nil
	}

	visited := make(map[ir.NodeID]bool, len(w.Nodes))
	err := traceFrom(ctx, w, &res, visited, w.RootID, nil, email, deps)
	res.Summary = summarize(res.Effects)
	return res, err
}

func traceFrom(ctx context.Context, w *ir.Workflow, res *Result, visited map[ir.NodeID]bool, startID ir.NodeID, path []string, email Email, deps Deps) error {
	cur := startID
	for cur != "" {
		node := w.Nodes[cur]
		if node == nil {
			break // dangling lane: treat as open
		}
		if visited[cur] {
			return fmt.Errorf("%w: %q", ErrCycle, cur)
		}
		visited[cur] = true
		if err := ctx.Err(); err != nil {
			return err
		}

		var next ir.NodeID
		var err error
		switch {
		case node.Type == ir.TypeRule && node.Rule != nil:
			next, err = traceRule(ctx, w, res, node, path, email, deps)
			if err == nil {
				last := res.Steps[len(res.Steps)-1]
				path = append(path, fmt.Sprintf("%s:%s", node.ID, last.BranchID))
			}
		case node.Type == ir.TypeDecider && node.Decider != nil:
			next, err = traceDecider(ctx, res, node, email, deps)
			if err == nil {
				last := res.Steps[len(res.Steps)-1]
				path = append(path, fmt.Sprintf("%s:%s", node.ID, last.BranchID))
			}
		case node.Type == ir.TypeAction && node.Action != nil:
			next = traceAction(res, node)
			path = append(path, string(node.ID))
		case node.Type == ir.TypeAnd && node.And != nil:
			branchIDs := make([]string, len(node.And.Branches))
			for i, b := range node.And.Branches {
				branchIDs[i] = b.ID
			}
			res.Steps = append(res.Steps, TraceStep{
				NodeID:      node.ID,
				NodeType:    ir.TypeAnd,
				Title:       node.Title,
				BranchIDs:   branchIDs,
				BranchLabel: "All branches",
				SureWord:    "And",
				Reason:      fmt.Sprintf("Runs %d branches in order.", len(node.And.Branches)),
			})
			for _, b := range node.And.Branches {
				if b.NextID == "" {
					continue
				}
				lanePath := make([]string, len(path), len(path)+1)
				copy(lanePath, path)
				lanePath = append(lanePath, fmt.Sprintf("%s:%s", node.ID, b.ID))
				if err := traceFrom(ctx, w, res, visited, b.NextID, lanePath, email, deps); err != nil {
					return err
				}
			}
			return nil
		case node.Type == ir.TypeIntegration && node.Integration != nil:
			next = traceIntegration(res, node, path)
			path = append(path, string(node.ID))
		default:
			err = fmt.Errorf("%w: %q", ErrUnknownNodeShape, cur)
		}
		if err != nil {
			return err
		}
		cur = next
	}
	return nil
}

func traceIntegration(res *Result, node *ir.Node, path []string) ir.NodeID {
	in := node.Integration
	matchedPath := strings.Join(append(append([]string(nil), path...), string(node.ID)), " > ")
	step := TraceStep{
		NodeID:      node.ID,
		NodeType:    ir.TypeIntegration,
		Title:       node.Title,
		BranchID:    BranchStop,
		BranchLabel: "Queued",
		SureWord:    "Integration",
		Reason:      fmt.Sprintf("Planned integration %q (%s).", node.Title, in.ConnectionID),
	}
	var next ir.NodeID
	if in.ContinueNext {
		step.BranchID = ir.BranchContinue
		step.BranchLabel = "Continue"
		next = in.NextID
	}
	res.Steps = append(res.Steps, step)
	if !hasPlannedIntegration(res.Effects.Integrations, node.ID) {
		res.Effects.Integrations = append(res.Effects.Integrations, plannedIntegrationForNode(node, matchedPath))
	}
	return next
}

func plannedIntegrationForNode(node *ir.Node, matchedPath string) PlannedIntegration {
	in := node.Integration
	return PlannedIntegration{
		NodeID:          node.ID,
		Title:           node.Title,
		ConnectionID:    in.ConnectionID,
		TitleTemplate:   in.TitleTemplate,
		MessageTemplate: in.MessageTemplate,
		IncludeBody:     in.IncludeBody,
		Params:          maps.Clone(in.Params),
		MatchedPath:     matchedPath,
	}
}

func traceRule(ctx context.Context, w *ir.Workflow, res *Result, node *ir.Node, path []string, email Email, deps Deps) (ir.NodeID, error) {
	out, err := evalRule(ctx, w, node.Rule, email, deps)
	if err != nil {
		return "", err
	}
	matchedField := node.Rule.Field
	if out.matched && out.matchedField != "" {
		matchedField = out.matchedField
	}
	step := TraceStep{
		NodeID:       node.ID,
		NodeType:     ir.TypeRule,
		Title:        node.Title,
		SureWord:     "Rule match",
		Reason:       out.reason,
		MatchedField: matchedField,
		MatchedTerms: out.terms,
		Thread:       out.thread,
	}
	next := node.Rule.NoNextID
	step.BranchID, step.BranchLabel = ir.BranchNo, "No"
	if out.matched {
		next = node.Rule.YesNextID
		step.BranchID, step.BranchLabel = ir.BranchYes, "Yes"
	}
	res.Steps = append(res.Steps, step)

	if out.matched && next == "" && (out.thread != nil || len(out.jiraNodeIDs) > 0) {
		followThread(w, res, node, path, out.thread, out.jiraNodeIDs)
	}
	return next, nil
}

func followThread(w *ir.Workflow, res *Result, node *ir.Node, path []string, route *ThreadRoute, jiraNodeIDs []string) {
	if route != nil {
		r := *route
		placement, folder := placementForFolder(r.DestinationFolder)
		res.Effects.Placement = placement
		res.Effects.Folder = folder
		res.Effects.TrackThread = false
		res.Effects.TrackNodeID = ""
		res.Effects.FollowedThread = &r
		res.Steps = append(res.Steps, TraceStep{
			NodeID:      node.ID,
			NodeType:    ir.TypeRule,
			Title:       node.Title,
			BranchID:    BranchFollowThread,
			BranchLabel: "Follow thread",
			SureWord:    "Thread memory",
			Reason:      "Reply follows its conversation to " + folder + ".",
			Thread:      &r,
		})
	}
	if w == nil || len(jiraNodeIDs) == 0 {
		return
	}
	for _, nodeID := range jiraNodeIDs {
		if len(res.Effects.Integrations) >= ir.MaxIntegrationsPerPath {
			break
		}
		n := w.Nodes[ir.NodeID(nodeID)]
		if !isActiveThreadedIntegration(n) || hasPlannedIntegration(res.Effects.Integrations, n.ID) {
			continue
		}
		matchedPath := strings.Join(append(append([]string(nil), path...), fmt.Sprintf("%s:%s", node.ID, BranchFollowThread), string(n.ID)), " > ")
		pi := plannedIntegrationForNode(n, matchedPath)
		pi.FollowThread = true
		res.Effects.Integrations = append(res.Effects.Integrations, pi)
		res.Steps = append(res.Steps, TraceStep{
			NodeID:      n.ID,
			NodeType:    ir.TypeIntegration,
			Title:       n.Title,
			BranchID:    BranchFollowThread,
			BranchLabel: "Follow thread",
			SureWord:    "Thread memory",
			Reason:      fmt.Sprintf("Reply follows its Jira thread via %q (%s).", n.Title, n.Integration.ConnectionID),
		})
	}
}

func hasPlannedIntegration(planned []PlannedIntegration, id ir.NodeID) bool {
	for _, pi := range planned {
		if pi.NodeID == id {
			return true
		}
	}
	return false
}

func placementForFolder(folder string) (ir.Placement, string) {
	switch strings.ToLower(strings.TrimSpace(folder)) {
	case "", "inbox":
		return ir.PlacementKeepInbox, ir.BinInbox
	case "archive":
		return ir.PlacementArchive, ir.BinArchive
	case "deleted items", "deleteditems":
		return ir.PlacementDelete, ir.BinDeletedItems
	}
	return ir.PlacementMoveFolder, folder
}

// choiceCutoff is the minimum confidence per caution level before a bucket
// beats Other / Unsure.
var choiceCutoff = map[ir.Caution]float64{
	ir.CautionCautious:  0.70,
	ir.CautionBalanced:  0.50,
	ir.CautionAssertive: 0.35,
}

func traceDecider(ctx context.Context, res *Result, node *ir.Node, email Email, deps Deps) (ir.NodeID, error) {
	if deps.Decide == nil {
		return "", &DeciderError{NodeID: node.ID, Err: ErrNoDecider}
	}
	ans, err := deps.Decide(ctx, node.Clone(), email) // a provider cannot mutate the workflow
	if err != nil {
		return "", &DeciderError{NodeID: node.ID, Err: err}
	}
	usage := &DeciderUsage{Provider: ans.Provider, Model: ans.Model, InputTokens: ans.InputTokens, OutputTokens: ans.OutputTokens}
	res.Usage.InputTokens += ans.InputTokens
	res.Usage.OutputTokens += ans.OutputTokens
	if ans.Provider != "" {
		res.Usage.Provider = ans.Provider
	}
	if ans.Model != "" {
		res.Usage.Model = ans.Model
	}

	d := node.Decider
	step := TraceStep{
		NodeID:       node.ID,
		NodeType:     ir.TypeDecider,
		Mode:         d.Mode,
		Title:        node.Title,
		Reason:       ans.Reason,
		MatchedTerms: nonEmpty(ans.MatchedTerms),
		Decider:      usage,
	}
	var next ir.NodeID
	switch d.Mode {
	case ir.ModeChoice:
		next = decideChoice(&step, d, ans)
	case ir.ModeYesNo:
		if !unitInterval(ans.Probability) {
			return "", &DeciderError{NodeID: node.ID, Err: fmt.Errorf("%w: yes probability %v", ErrInvalidAnswer, ans.Probability)}
		}
		pct := int(math.Round(ans.Probability * 100))
		step.Scores = []Score{{Name: "Yes", Pct: pct}, {Name: "No", Pct: 100 - pct}}
		step.SureWord = "Sure"
		if abs(pct-50) >= 25 {
			step.SureWord = "Very sure"
		}
		if pct >= d.Threshold {
			step.BranchID, step.BranchLabel, next = ir.BranchYes, "Yes", d.YesNextID
		} else {
			step.BranchID, step.BranchLabel, next = ir.BranchNo, "No", d.NoNextID
			step.MatchedTerms = nil
		}
		if step.Reason == "" {
			step.Reason = fmt.Sprintf("Answered %s (%d%% yes, threshold %d%%).", step.BranchLabel, pct, d.Threshold)
		}
	case ir.ModeScale:
		levels := len(d.Levels)
		if ans.Rating < 1 || ans.Rating > levels {
			return "", &DeciderError{NodeID: node.ID, Err: fmt.Errorf("%w: rating %d of %d", ErrInvalidAnswer, ans.Rating, levels)}
		}
		step.SureWord = fmt.Sprintf("Rated %d of %d", ans.Rating, levels)
		if ans.Rating >= d.SplitAt {
			step.BranchID, step.BranchLabel, next = ir.BranchHigh, d.HighLaneLabel(), d.HighNextID
		} else {
			step.BranchID, step.BranchLabel, next = ir.BranchLow, d.LowLaneLabel(), d.LowNextID
		}
		if step.Reason == "" {
			step.Reason = fmt.Sprintf("Rated %d/%d (%s).", ans.Rating, levels, d.Levels[ans.Rating-1])
		}
	default:
		return "", fmt.Errorf("%w: %q", ErrUnknownNodeShape, node.ID)
	}
	res.Steps = append(res.Steps, step)
	return next, nil
}

// decideChoice routes an unknown bucket, an explicit "other", or a
// confidence below the caution cutoff to the Other / Unsure lane.
func decideChoice(step *TraceStep, d *ir.Decider, ans DeciderAnswer) ir.NodeID {
	for _, b := range d.Buckets {
		if p, ok := ans.Probabilities[b.ID]; ok && unitInterval(p) {
			step.Scores = append(step.Scores, Score{Name: b.Name, Pct: int(math.Round(p * 100))})
		}
	}
	slices.SortStableFunc(step.Scores, func(a, b Score) int { return b.Pct - a.Pct })

	cutoff, ok := choiceCutoff[d.Caution]
	if !ok {
		cutoff = choiceCutoff[ir.CautionBalanced]
	}
	var chosen *ir.Bucket
	for i := range d.Buckets {
		if d.Buckets[i].ID == ans.BucketID {
			chosen = &d.Buckets[i]
		}
	}
	other := func(word, reason string) ir.NodeID {
		step.BranchID, step.BranchLabel, step.SureWord = ir.BranchOther, "Other / Unsure", word
		step.MatchedTerms = nil
		if step.Reason == "" {
			step.Reason = reason
		}
		return d.OtherNextID
	}
	switch {
	case chosen == nil:
		return other("Not sure", "No bucket fit well enough, routed to Other / Unsure.")
	case !unitInterval(ans.Confidence) || ans.Confidence < cutoff:
		return other("Not sure", fmt.Sprintf("%s was closest but below the %s cutoff, routed to Other / Unsure.", chosen.Name, d.Caution))
	}
	step.BranchID, step.BranchLabel = chosen.ID, chosen.Name
	step.SureWord = "Sure"
	if ans.Confidence >= 0.75 {
		step.SureWord = "Very sure"
	}
	if step.Reason == "" {
		step.Reason = "Matched " + chosen.Name + "."
	}
	return chosen.NextID
}

func traceAction(res *Result, node *ir.Node) ir.NodeID {
	a := node.Action
	e := &res.Effects
	if a.Category != "" && !slices.Contains(e.Categories, a.Category) {
		e.Categories = append(e.Categories, a.Category)
	}
	e.MarkRead = e.MarkRead || a.MarkRead
	e.Flag = e.Flag || a.Flag

	var parts []string
	switch a.Placement {
	case ir.PlacementKeepInbox:
		parts = append(parts, "Keep in Inbox")
	case ir.PlacementArchive:
		parts = append(parts, "Archive")
	case ir.PlacementDelete:
		parts = append(parts, "Delete (move to Deleted Items)")
	case ir.PlacementMoveFolder:
		parts = append(parts, "Move to "+a.Folder)
	}
	if a.Category != "" {
		parts = append(parts, "Tag "+a.Category)
	}
	if a.Flag {
		parts = append(parts, "Flag")
	}
	if a.MarkRead {
		parts = append(parts, "Mark read")
	}

	terminal := a.Placement != ir.PlacementNone
	if terminal {
		e.Placement = a.Placement
		e.Folder = a.Bin()
		e.TrackThread = false
		e.TrackNodeID = ""
		e.FollowedThread = nil
		if a.TrackThread {
			e.TrackThread, e.TrackNodeID = true, node.ID
			parts = append(parts, "Replies follow here")
		}
	}
	reason := strings.Join(parts, " · ")
	if reason == "" {
		reason = "No change"
	}
	step := TraceStep{
		NodeID:      node.ID,
		NodeType:    ir.TypeAction,
		Title:       node.Title,
		BranchID:    BranchStop,
		BranchLabel: "Done",
		SureWord:    "Action",
		Reason:      reason,
	}
	var next ir.NodeID
	if !terminal && a.ContinueNext {
		step.BranchID, step.BranchLabel = ir.BranchContinue, "Continue"
		next = a.NextID
	}
	res.Steps = append(res.Steps, step)
	return next
}

func summarize(e Effects) string {
	var b strings.Builder
	switch e.Placement {
	case ir.PlacementArchive:
		b.WriteString("Archived")
	case ir.PlacementDelete:
		b.WriteString("Moved to Deleted Items")
	case ir.PlacementMoveFolder:
		b.WriteString("Moves to " + e.Folder)
	default:
		b.WriteString("Stays in Inbox")
	}
	if len(e.Categories) > 0 {
		b.WriteString(" · Tag: " + strings.Join(e.Categories, ", "))
	}
	if e.Flag {
		b.WriteString(" · Flagged")
	}
	if e.MarkRead {
		b.WriteString(" · Marked read")
	}
	if n := len(e.Integrations); n == 1 {
		b.WriteString(" · 1 integration")
	} else if n > 1 {
		fmt.Fprintf(&b, " · %d integrations", n)
	}
	return b.String()
}

func unitInterval(f float64) bool {
	return !math.IsNaN(f) && f >= 0 && f <= 1
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func nonEmpty(terms []string) []string {
	var out []string
	for _, t := range terms {
		if strings.TrimSpace(t) != "" {
			out = append(out, t)
		}
	}
	return out
}
