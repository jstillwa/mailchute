package ir

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// Op errors. Every op is pure: it returns a new Workflow and leaves its input
// untouched, and it fails rather than produce a document that breaks the
// structural invariants (single-parent acyclic tree, all nodes reachable,
// <= MaxNodes, <= MaxBytes).
var (
	ErrNodeNotFound       = errors.New("ir: node not found")
	ErrDuplicateID        = errors.New("ir: id already in use")
	ErrBranchOccupied     = errors.New("ir: lane already leads to a node")
	ErrNewNodeHasLanes    = errors.New("ir: new node must have only open lanes")
	ErrTerminalAction     = errors.New("ir: only a placement=none action can continue to another step")
	ErrNotChoiceDecider   = errors.New("ir: node is not a choice decider")
	ErrBucketNotFound     = errors.New("ir: bucket not found")
	ErrTooManyBuckets     = errors.New("ir: bucket limit reached")
	ErrPatchNotForType    = errors.New("ir: patch field does not apply to this node")
	ErrRootAlreadyExists  = errors.New("ir: workflow already has a root")
	ErrNotAndNode         = errors.New("ir: node is not an and node")
	ErrAndBranchNotFound  = errors.New("ir: and branch not found")
	ErrTooManyAndBranches = errors.New("ir: and branch limit reached")
	ErrTooFewAndBranches  = errors.New("ir: and node needs at least 2 branches")
)

// AddChild attaches node to an open lane of parentID. An empty parentID adds
// the root of an empty workflow. The new node's own lanes must be open.
func AddChild(w *Workflow, parentID NodeID, branchID string, node *Node) (*Workflow, error) {
	out := w.Clone()
	if err := admitNewNode(out, node); err != nil {
		return nil, err
	}
	if hasAnyLane(node) {
		return nil, ErrNewNodeHasLanes
	}
	if parentID == "" {
		if out.RootID != "" {
			return nil, ErrRootAlreadyExists
		}
		out.Nodes[node.ID] = node.Clone()
		out.RootID = node.ID
		return finish(out)
	}
	parent := out.Nodes[parentID]
	if parent == nil {
		return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, parentID)
	}
	lane, ok := findBranch(parent, branchID)
	if !ok {
		return nil, fmt.Errorf("%w %q on node %q", ErrUnknownBranch, branchID, parentID)
	}
	if lane.Next != "" {
		return nil, fmt.Errorf("%w: %q lane %q", ErrBranchOccupied, parentID, branchID)
	}
	out.Nodes[node.ID] = node.Clone()
	if err := parent.SetBranch(branchID, node.ID); err != nil {
		return nil, err
	}
	return finish(out)
}

// InsertBefore splices node above targetID: whatever led to the target now
// leads to node, and node's fallback lane (rule "no", choice "other", yesno
// "no", scale "low", or a placement=none action's continuation) leads to the
// target.
func InsertBefore(w *Workflow, targetID NodeID, node *Node) (*Workflow, error) {
	out := w.Clone()
	if err := admitNewNode(out, node); err != nil {
		return nil, err
	}
	if hasAnyLane(node) {
		return nil, ErrNewNodeHasLanes
	}
	if out.Nodes[targetID] == nil {
		return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, targetID)
	}
	inserted := node.Clone()
	switch inserted.Type {
	case TypeAnd:
		if inserted.And == nil || len(inserted.And.Branches) == 0 {
			return nil, ErrTooFewAndBranches
		}
		inserted.And.Branches[0].NextID = targetID
	case TypeAction:
		if inserted.Action != nil {
			if inserted.Action.Placement != PlacementNone {
				return nil, ErrTerminalAction
			}
			inserted.Action.ContinueNext = true
		}
		fallthrough
	default:
		fallback, ok := inserted.FallbackBranch()
		if !ok {
			return nil, ErrTerminalAction
		}
		if err := inserted.SetBranch(fallback, targetID); err != nil {
			return nil, err
		}
	}

	if out.RootID == targetID {
		out.RootID = inserted.ID
	} else if parent, branchID, ok := parentOf(out, targetID); ok {
		if err := parent.SetBranch(branchID, inserted.ID); err != nil {
			return nil, err
		}
	}
	out.Nodes[inserted.ID] = inserted
	return finish(out)
}

// NodePatch edits a node's own settings. Nil fields are unchanged. Lanes,
// ID, type, and decider mode are not patchable; use the structural ops.
type NodePatch struct {
	Title *string

	// rule
	Field *RuleField
	Value *string

	// decider
	Caution     *Caution
	Buckets     []BucketPatch
	Question    *string
	YesCriteria *string
	NoCriteria  *string
	Threshold   *int
	Levels      []string // nil = unchanged unless LevelsSet is true
	LevelsSet   bool
	SplitAt     *int
	HighLabel   *string
	LowLabel    *string

	// action
	Placement    *Placement
	Folder       *string
	Category     *string
	MarkRead     *bool
	Flag         *bool
	TrackThread  *bool
	ContinueNext *bool

	// and
	AndBranches []AndBranchPatch

	// integration
	Integration *IntegrationPatch
}

// BucketPatch edits one bucket's text by ID.
type BucketPatch struct {
	ID          string
	Name        *string
	Description *string
	Example     *string
	NotHere     *string
}

// AndBranchPatch edits one And branch label by ID.
type AndBranchPatch struct {
	ID    string
	Label *string
}

// IntegrationPatch edits an integration node's settings. Nil fields are unchanged.
type IntegrationPatch struct {
	ConnectionID    *string
	TitleTemplate   *string
	MessageTemplate *string
	IncludeBody     *bool
	ContinueNext    *bool
	Params          map[string]string
	ParamsSet       bool
}

// UpdateNode applies patch to nodeID. Setting a terminal placement forces
// continue_next off; either change fails with ErrBranchOccupied while the
// continuation lane still leads somewhere.
func UpdateNode(w *Workflow, nodeID NodeID, patch NodePatch) (*Workflow, error) {
	out := w.Clone()
	n := out.Nodes[nodeID]
	if n == nil {
		return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, nodeID)
	}
	set(&n.Title, patch.Title)
	ruleSet := patch.Field != nil || patch.Value != nil
	deciderSet := patch.Caution != nil || patch.Buckets != nil || patch.Question != nil ||
		patch.YesCriteria != nil || patch.NoCriteria != nil || patch.Threshold != nil ||
		patch.LevelsSet || patch.Levels != nil || patch.SplitAt != nil || patch.HighLabel != nil || patch.LowLabel != nil
	actionSet := patch.Placement != nil || patch.Folder != nil || patch.Category != nil ||
		patch.MarkRead != nil || patch.Flag != nil || patch.TrackThread != nil || patch.ContinueNext != nil
	andSet := patch.AndBranches != nil
	intSet := patch.Integration != nil
	if (ruleSet && n.Type != TypeRule) || (deciderSet && n.Type != TypeDecider) || (actionSet && n.Type != TypeAction) ||
		(andSet && n.Type != TypeAnd) || (intSet && n.Type != TypeIntegration) {
		return nil, fmt.Errorf("%w: node %q is a %s", ErrPatchNotForType, nodeID, n.Type)
	}

	switch n.Type {
	case TypeRule:
		set(&n.Rule.Field, patch.Field)
		set(&n.Rule.Value, patch.Value)
	case TypeDecider:
		d := n.Decider
		set(&d.Caution, patch.Caution)
		set(&d.Question, patch.Question)
		set(&d.YesCriteria, patch.YesCriteria)
		set(&d.NoCriteria, patch.NoCriteria)
		set(&d.Threshold, patch.Threshold)
		set(&d.SplitAt, patch.SplitAt)
		set(&d.HighLabel, patch.HighLabel)
		set(&d.LowLabel, patch.LowLabel)
		if patch.LevelsSet || patch.Levels != nil {
			d.Levels = append([]string(nil), patch.Levels...)
		}
		for _, bp := range patch.Buckets {
			b := bucketByID(d, bp.ID)
			if b == nil {
				return nil, fmt.Errorf("%w: %q on node %q", ErrBucketNotFound, bp.ID, nodeID)
			}
			set(&b.Name, bp.Name)
			set(&b.Description, bp.Description)
			set(&b.Example, bp.Example)
			set(&b.NotHere, bp.NotHere)
		}
	case TypeAction:
		a := n.Action
		set(&a.Placement, patch.Placement)
		set(&a.Folder, patch.Folder)
		set(&a.Category, patch.Category)
		set(&a.MarkRead, patch.MarkRead)
		set(&a.Flag, patch.Flag)
		set(&a.TrackThread, patch.TrackThread)
		if patch.ContinueNext != nil {
			if *patch.ContinueNext && a.Placement != PlacementNone {
				return nil, ErrTerminalAction
			}
			a.ContinueNext = *patch.ContinueNext
		}
		if a.Placement != PlacementNone {
			a.ContinueNext = false
		}
		if !a.ContinueNext && a.NextID != "" {
			return nil, fmt.Errorf("%w: delete the steps after %q first", ErrBranchOccupied, nodeID)
		}
	case TypeAnd:
		for _, bp := range patch.AndBranches {
			br := andBranchByID(n.And, bp.ID)
			if br == nil {
				return nil, fmt.Errorf("%w: %q on node %q", ErrAndBranchNotFound, bp.ID, nodeID)
			}
			set(&br.Label, bp.Label)
		}
	case TypeIntegration:
		if p := patch.Integration; p != nil {
			in := n.Integration
			set(&in.ConnectionID, p.ConnectionID)
			set(&in.TitleTemplate, p.TitleTemplate)
			set(&in.MessageTemplate, p.MessageTemplate)
			set(&in.IncludeBody, p.IncludeBody)
			if p.ContinueNext != nil {
				in.ContinueNext = *p.ContinueNext
			}
			if p.ParamsSet {
				if p.Params == nil {
					in.Params = nil
				} else {
					in.Params = make(map[string]string, len(p.Params))
					for k, v := range p.Params {
						in.Params[k] = v
					}
				}
			}
			if !in.ContinueNext && in.NextID != "" {
				return nil, fmt.Errorf("%w: delete the steps after %q first", ErrBranchOccupied, nodeID)
			}
		}
	}
	return finish(out)
}

// DeleteSubtree removes nodeID and everything below it, opening the lane
// that led to it.
func DeleteSubtree(w *Workflow, nodeID NodeID) (*Workflow, error) {
	out := w.Clone()
	if out.Nodes[nodeID] == nil {
		return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, nodeID)
	}
	if out.RootID == nodeID {
		out.RootID = ""
	} else if parent, branchID, ok := parentOf(out, nodeID); ok {
		if err := parent.SetBranch(branchID, ""); err != nil {
			return nil, err
		}
	}
	removeSubtree(out, nodeID)
	return finish(out)
}

// AddBucket appends a bucket (with an open lane) to a choice decider.
func AddBucket(w *Workflow, nodeID NodeID, bucket Bucket) (*Workflow, error) {
	out := w.Clone()
	d, err := choiceDecider(out, nodeID)
	if err != nil {
		return nil, err
	}
	if bucket.NextID != "" {
		return nil, ErrNewNodeHasLanes
	}
	if len(d.Buckets) >= MaxBuckets {
		return nil, ErrTooManyBuckets
	}
	if bucketByID(d, bucket.ID) != nil {
		return nil, fmt.Errorf("%w: bucket %q", ErrDuplicateID, bucket.ID)
	}
	d.Buckets = append(d.Buckets, bucket)
	return finish(out)
}

// DeleteBucket removes a bucket and the subtree its lane led to.
func DeleteBucket(w *Workflow, nodeID NodeID, bucketID string) (*Workflow, error) {
	out := w.Clone()
	d, err := choiceDecider(out, nodeID)
	if err != nil {
		return nil, err
	}
	idx := -1
	for i, b := range d.Buckets {
		if b.ID == bucketID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("%w: %q on node %q", ErrBucketNotFound, bucketID, nodeID)
	}
	next := d.Buckets[idx].NextID
	d.Buckets = append(d.Buckets[:idx], d.Buckets[idx+1:]...)
	if next != "" {
		removeSubtree(out, next)
	}
	return finish(out)
}

// AddAndBranch appends an open branch to an And node up to MaxAndBranches.
func AddAndBranch(w *Workflow, nodeID NodeID, branch AndBranch) (*Workflow, error) {
	out := w.Clone()
	a, err := andNodePayload(out, nodeID)
	if err != nil {
		return nil, err
	}
	if branch.NextID != "" {
		return nil, ErrNewNodeHasLanes
	}
	if len(a.Branches) >= MaxAndBranches {
		return nil, ErrTooManyAndBranches
	}
	if !validID(branch.ID) {
		return nil, fmt.Errorf("ir: branch id %q must be 1–%d characters of A-Z a-z 0-9 _ -", branch.ID, MaxIDLen)
	}
	if andBranchByID(a, branch.ID) != nil {
		return nil, fmt.Errorf("%w: branch %q", ErrDuplicateID, branch.ID)
	}
	a.Branches = append(a.Branches, branch)
	return finish(out)
}

// DeleteAndBranch removes a branch and the subtree its lane led to, preserving
// at least MinAndBranches branches.
func DeleteAndBranch(w *Workflow, nodeID NodeID, branchID string) (*Workflow, error) {
	out := w.Clone()
	a, err := andNodePayload(out, nodeID)
	if err != nil {
		return nil, err
	}
	if len(a.Branches) <= MinAndBranches {
		return nil, ErrTooFewAndBranches
	}
	idx := -1
	for i, b := range a.Branches {
		if b.ID == branchID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("%w: %q on node %q", ErrAndBranchNotFound, branchID, nodeID)
	}
	next := a.Branches[idx].NextID
	a.Branches = append(a.Branches[:idx], a.Branches[idx+1:]...)
	if next != "" {
		removeSubtree(out, next)
	}
	return finish(out)
}

// CollectBins lists destination bins in tree order: Inbox first, then each
// distinct folder, Archive, or Deleted Items reachable from the root.
func CollectBins(w *Workflow) []string {
	bins := []string{BinInbox}
	seen := map[string]bool{BinInbox: true}
	walkTree(w, func(n *Node) {
		if n.Type != TypeAction {
			return
		}
		if bin := n.Action.Bin(); bin != "" && !seen[bin] {
			seen[bin] = true
			bins = append(bins, bin)
		}
	})
	return bins
}

// PathStep is one node on a root-to-bin path and the lane taken out of it.
// The final step's BranchID is "" when the path ends at a terminal action.
type PathStep struct {
	NodeID   NodeID
	BranchID string
}

const maxPathsIntoBin = 1024

// PathsIntoBin lists every root-to-leaf path that ends in bin, in tree
// order. For BinInbox that includes keep_inbox actions, open lanes, and
// terminal placement=none actions, since all of those leave mail in Inbox.
func PathsIntoBin(w *Workflow, bin string) [][]PathStep {
	var out [][]PathStep
	if w == nil || w.RootID == "" || w.Nodes[w.RootID] == nil {
		if bin == BinInbox {
			return [][]PathStep{{}}
		}
		return nil
	}
	var walk func(id NodeID, prefix []PathStep)
	walk = func(id NodeID, prefix []PathStep) {
		if len(out) >= maxPathsIntoBin {
			return
		}
		n := w.Nodes[id]
		if n == nil || len(prefix) > MaxNodes {
			return
		}
		if n.Type == TypeAnd && n.And != nil {
			branches := n.Branches()
			if bin == BinInbox {
				anyPlacement := false
				for _, b := range branches {
					if b.Next == "" {
						continue
					}
					if alwaysNonInbox(w, b.Next, 0) {
						return
					}
					if subtreeHasPlacement(w, b.Next, 0) {
						anyPlacement = true
					}
				}
				for _, b := range branches {
					if len(out) >= maxPathsIntoBin {
						return
					}
					if anyPlacement && (b.Next == "" || !subtreeHasPlacement(w, b.Next, 0)) {
						continue
					}
					path := appendStep(prefix, PathStep{NodeID: id, BranchID: b.ID})
					if b.Next == "" {
						out = append(out, path)
						continue
					}
					walk(b.Next, path)
				}
				return
			}
			for _, b := range branches {
				if len(out) >= maxPathsIntoBin || b.Next == "" {
					continue
				}
				walk(b.Next, appendStep(prefix, PathStep{NodeID: id, BranchID: b.ID}))
			}
			return
		}
		branches := n.Branches()
		if len(branches) == 0 {
			landed := BinInbox
			if n.Type == TypeAction && n.Action.Placement != PlacementNone {
				landed = n.Action.Bin()
			}
			if landed == bin && len(out) < maxPathsIntoBin {
				out = append(out, appendStep(prefix, PathStep{NodeID: id}))
			}
			return
		}
		for _, b := range branches {
			if len(out) >= maxPathsIntoBin {
				return
			}
			path := appendStep(prefix, PathStep{NodeID: id, BranchID: b.ID})
			if b.Next == "" {
				if bin == BinInbox {
					out = append(out, path)
				}
				continue
			}
			walk(b.Next, path)
		}
	}
	walk(w.RootID, nil)
	return out
}

func subtreeHasPlacement(w *Workflow, id NodeID, depth int) bool {
	if depth > MaxNodes {
		return false
	}
	n := w.Nodes[id]
	if n == nil {
		return false
	}
	if n.Type == TypeAction && n.Action != nil && n.Action.Placement != PlacementNone {
		return true
	}
	if n.Type == TypeRule && n.Rule != nil && n.Rule.Field == FieldKnownThread && n.Rule.YesNextID == "" {
		return true
	}
	for _, b := range n.Branches() {
		if b.Next != "" && subtreeHasPlacement(w, b.Next, depth+1) {
			return true
		}
	}
	return false
}

func alwaysNonInbox(w *Workflow, id NodeID, depth int) bool {
	if depth > MaxNodes {
		return false
	}
	n := w.Nodes[id]
	if n == nil {
		return false
	}
	if n.Type == TypeAnd && n.And != nil {
		for _, b := range n.Branches() {
			if b.Next != "" && alwaysNonInbox(w, b.Next, depth+1) {
				return true
			}
		}
		return false
	}
	branches := n.Branches()
	if len(branches) == 0 {
		return n.Type == TypeAction && n.Action != nil &&
			n.Action.Placement != PlacementNone && n.Action.Placement != PlacementKeepInbox
	}
	for _, b := range branches {
		if b.Next == "" || !alwaysNonInbox(w, b.Next, depth+1) {
			return false
		}
	}
	return true
}

func appendStep(prefix []PathStep, step PathStep) []PathStep {
	path := make([]PathStep, len(prefix), len(prefix)+1)
	copy(path, prefix)
	return append(path, step)
}

func walkTree(w *Workflow, visit func(*Node)) {
	if w == nil || w.RootID == "" {
		return
	}
	seen := map[NodeID]bool{}
	var walk func(id NodeID)
	walk = func(id NodeID) {
		n := w.Nodes[id]
		if n == nil || seen[id] {
			return
		}
		seen[id] = true
		visit(n)
		for _, b := range n.Branches() {
			if b.Next != "" {
				walk(b.Next)
			}
		}
	}
	walk(w.RootID)
}

func admitNewNode(w *Workflow, node *Node) error {
	if node == nil {
		return fmt.Errorf("%w: node is nil", ErrNodeNotFound)
	}
	if w.Nodes == nil {
		w.Nodes = map[NodeID]*Node{}
	}
	if _, exists := w.Nodes[node.ID]; exists {
		return fmt.Errorf("%w: node %q", ErrDuplicateID, node.ID)
	}
	var ps problems
	payloadProblems(&ps, node)
	return ps.err()
}

// hasAnyLane reports whether any lane field, live or not, is set.
func hasAnyLane(n *Node) bool {
	switch {
	case n.Rule != nil:
		return n.Rule.YesNextID != "" || n.Rule.NoNextID != ""
	case n.Action != nil:
		return n.Action.NextID != ""
	case n.Integration != nil:
		return n.Integration.NextID != ""
	case n.Decider != nil:
		d := n.Decider
		if d.OtherNextID != "" || d.YesNextID != "" || d.NoNextID != "" || d.HighNextID != "" || d.LowNextID != "" {
			return true
		}
		for _, b := range d.Buckets {
			if b.NextID != "" {
				return true
			}
		}
	case n.And != nil:
		for _, b := range n.And.Branches {
			if b.NextID != "" {
				return true
			}
		}
	}
	return false
}

func findBranch(n *Node, branchID string) (Branch, bool) {
	for _, b := range n.Branches() {
		if b.ID == branchID {
			return b, true
		}
	}
	return Branch{}, false
}

func parentOf(w *Workflow, child NodeID) (*Node, string, bool) {
	for _, id := range sortedIDs(w) {
		n := w.Nodes[id]
		for _, b := range n.Branches() {
			if b.Next == child {
				return n, b.ID, true
			}
		}
	}
	return nil, "", false
}

func removeSubtree(w *Workflow, id NodeID) {
	stack := []NodeID{id}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		n := w.Nodes[cur]
		if n == nil {
			continue
		}
		delete(w.Nodes, cur)
		for _, b := range n.Branches() {
			if b.Next != "" {
				stack = append(stack, b.Next)
			}
		}
	}
}

func choiceDecider(w *Workflow, nodeID NodeID) (*Decider, error) {
	n := w.Nodes[nodeID]
	if n == nil {
		return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, nodeID)
	}
	if n.Type != TypeDecider || n.Decider == nil || n.Decider.Mode != ModeChoice {
		return nil, fmt.Errorf("%w: %q", ErrNotChoiceDecider, nodeID)
	}
	return n.Decider, nil
}

func bucketByID(d *Decider, id string) *Bucket {
	for i := range d.Buckets {
		if d.Buckets[i].ID == id {
			return &d.Buckets[i]
		}
	}
	return nil
}

func andNodePayload(w *Workflow, nodeID NodeID) (*And, error) {
	n := w.Nodes[nodeID]
	if n == nil {
		return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, nodeID)
	}
	if n.Type != TypeAnd || n.And == nil {
		return nil, fmt.Errorf("%w: %q", ErrNotAndNode, nodeID)
	}
	return n.And, nil
}

func andBranchByID(a *And, id string) *AndBranch {
	for i := range a.Branches {
		if a.Branches[i].ID == id {
			return &a.Branches[i]
		}
	}
	return nil
}

func set[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

func finish(w *Workflow) (*Workflow, error) {
	if err := checkStructure(w); err != nil {
		return nil, err
	}
	return w, nil
}

// SpliceSubtree merges subNodes (rooted at subRootID) into w according to mode:
//   - "top": inserts the subtree as the new root and attaches the existing root
//     onto the first open fallback lane of the subtree (No / Other / Low / Continue).
//   - "insert_before": splices the subtree immediately before targetNodeID and
//     attaches targetNodeID onto the subtree's canonical fallback lane.
//   - "open_lane": attaches subRootID onto (targetNodeID, targetBranchID) if open.
//   - "replace": replaces w entirely with the subtree.
//
// Colliding node IDs are safely re-IDed for "top" and "open_lane", and Validate
// runs on the resulting workflow before returning.
func SpliceSubtree(
	w *Workflow,
	mode string,
	targetNodeID NodeID,
	targetBranchID string,
	subRootID NodeID,
	subNodes map[NodeID]*Node,
) (*Workflow, error) {
	if subRootID == "" || len(subNodes) == 0 || subNodes[subRootID] == nil {
		return nil, fmt.Errorf("%w: empty subtree", ErrNodeNotFound)
	}

	var out *Workflow
	if w == nil {
		out = &Workflow{IRVersion: Version, Nodes: map[NodeID]*Node{}}
	} else {
		out = w.Clone()
		if out.IRVersion == 0 {
			out.IRVersion = Version
		}
	}

	if mode == "replace" {
		replaced := &Workflow{
			IRVersion: Version,
			RootID:    subRootID,
			Nodes:     make(map[NodeID]*Node, len(subNodes)),
		}
		for id, n := range subNodes {
			if n == nil {
				return nil, fmt.Errorf("%w: nil node %q", ErrNodeNotFound, id)
			}
			c := n.Clone()
			c.ID = id
			replaced.Nodes[id] = c
		}
		if err := Validate(replaced); err != nil {
			return nil, err
		}
		return replaced, nil
	}

	if mode != "top" && mode != "open_lane" && mode != "insert_before" {
		return nil, fmt.Errorf("ir: unknown splice mode %q", mode)
	}

	// Build collision-free ID mapping for every node in subNodes.
	used := make(map[NodeID]bool, len(out.Nodes)+len(subNodes))
	for id := range out.Nodes {
		used[id] = true
	}
	idMap := make(map[NodeID]NodeID, len(subNodes))
	for _, oldID := range sortedNodeMapKeys(subNodes) {
		newID := oldID
		if used[newID] {
			base := string(oldID)
			for i := 1; ; i++ {
				suffix := "_" + strconv.Itoa(i)
				prefix := base
				if len(prefix)+len(suffix) > MaxIDLen {
					prefix = prefix[:MaxIDLen-len(suffix)]
				}
				cand := NodeID(prefix + suffix)
				if !used[cand] {
					newID = cand
					break
				}
			}
		}
		used[newID] = true
		idMap[oldID] = newID
	}

	// Clone subtree nodes and remap internal references.
	clonedSub := make(map[NodeID]*Node, len(subNodes))
	for _, oldID := range sortedNodeMapKeys(subNodes) {
		src := subNodes[oldID]
		if src == nil {
			return nil, fmt.Errorf("%w: nil node %q", ErrNodeNotFound, oldID)
		}
		c := src.Clone()
		newID := idMap[oldID]
		c.ID = newID
		remapNodeRefs(c, idMap)
		clonedSub[newID] = c
		out.Nodes[newID] = c
	}

	mappedRoot := idMap[subRootID]
	switch mode {
	case "top":
		if out.RootID != "" {
			oldRoot := out.RootID
			if !attachFallback(out.Nodes, clonedSub, mappedRoot, oldRoot) {
				return nil, fmt.Errorf("%w: subtree has no open fallback lane for existing root", ErrBranchOccupied)
			}
		}
		out.RootID = mappedRoot

	case "insert_before":
		if targetNodeID == "" || out.Nodes[targetNodeID] == nil {
			return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, targetNodeID)
		}
		if !attachFallback(out.Nodes, clonedSub, mappedRoot, targetNodeID) {
			return nil, fmt.Errorf("%w: subtree has no open fallback lane for target %q", ErrBranchOccupied, targetNodeID)
		}
		if out.RootID == targetNodeID {
			out.RootID = mappedRoot
		} else {
			relinked := false
			for _, id := range sortedNodeMapKeys(out.Nodes) {
				if clonedSub[id] != nil {
					continue
				}
				parent := out.Nodes[id]
				if parent == nil {
					continue
				}
				for _, br := range parent.Branches() {
					if br.Next == targetNodeID {
						if err := parent.SetBranch(br.ID, mappedRoot); err != nil {
							return nil, err
						}
						relinked = true
						break
					}
				}
				if relinked {
					break
				}
			}
			if !relinked {
				return nil, fmt.Errorf("%w: parent for %q not found", ErrNodeNotFound, targetNodeID)
			}
		}

	case "open_lane":
		parent := out.Nodes[targetNodeID]
		if parent == nil {
			return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, targetNodeID)
		}
		lane, ok := findBranch(parent, targetBranchID)
		if !ok {
			return nil, fmt.Errorf("%w %q on node %q", ErrUnknownBranch, targetBranchID, targetNodeID)
		}
		if lane.Next != "" {
			return nil, fmt.Errorf("%w: %q lane %q", ErrBranchOccupied, targetNodeID, targetBranchID)
		}
		if err := parent.SetBranch(targetBranchID, mappedRoot); err != nil {
			return nil, err
		}
	}

	if err := Validate(out); err != nil {
		return nil, err
	}
	return out, nil
}

func sortedNodeMapKeys(m map[NodeID]*Node) []NodeID {
	keys := make([]NodeID, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func remapNodeRefs(n *Node, idMap map[NodeID]NodeID) {
	remap := func(id NodeID) NodeID {
		if id == "" {
			return ""
		}
		if mapped, ok := idMap[id]; ok {
			return mapped
		}
		return id
	}
	switch {
	case n.Rule != nil:
		n.Rule.YesNextID = remap(n.Rule.YesNextID)
		n.Rule.NoNextID = remap(n.Rule.NoNextID)
	case n.Decider != nil:
		d := n.Decider
		d.OtherNextID = remap(d.OtherNextID)
		d.YesNextID = remap(d.YesNextID)
		d.NoNextID = remap(d.NoNextID)
		d.HighNextID = remap(d.HighNextID)
		d.LowNextID = remap(d.LowNextID)
		for i := range d.Buckets {
			d.Buckets[i].NextID = remap(d.Buckets[i].NextID)
		}
	case n.Action != nil:
		n.Action.NextID = remap(n.Action.NextID)
	case n.Integration != nil:
		n.Integration.NextID = remap(n.Integration.NextID)
	case n.And != nil:
		for i := range n.And.Branches {
			n.And.Branches[i].NextID = remap(n.And.Branches[i].NextID)
		}
	}
}

func attachFallback(allNodes, sub map[NodeID]*Node, startID, target NodeID) bool {
	// Reject proposals that link target through a non-fallback branch (e.g. Yes,
	// High, or a named Choice bucket) instead of the canonical fallback chain.
	if nonFallbackTargets(sub, target) {
		return false
	}

	// Pass 1: accept only if target is already reachable along canonical fallback edges.
	if fallbackAlreadyTargets(sub, startID, target) {
		return true
	}

	// Pass 2: walk canonical fallback edges from startID to find an open fallback leaf.
	visited := make(map[NodeID]bool, len(sub))
	cur := startID
	for cur != "" && !visited[cur] {
		visited[cur] = true
		n := sub[cur]
		if n == nil {
			break
		}
		if n.Type == TypeAction && n.Action != nil && n.Action.Placement == PlacementNone {
			n.Action.ContinueNext = true
		}
		fb, ok := n.FallbackBranch()
		if !ok {
			break
		}
		br, found := findBranch(n, fb)
		if !found {
			break
		}
		if br.Next == "" {
			return n.SetBranch(fb, target) == nil
		}
		if sub[br.Next] == nil {
			break
		}
		cur = br.Next
	}

	// Pass 3: if the LLM put a redundant plain Keep-in-Inbox leaf (or unknown ref)
	// on the root's canonical fallback lane, replace that placeholder with target cleanly.
	return replacePlaceholderFallback(allNodes, sub, startID, target)
}

func nonFallbackTargets(sub map[NodeID]*Node, target NodeID) bool {
	for _, n := range sub {
		if n == nil {
			continue
		}
		fb, hasFB := n.FallbackBranch()
		for _, br := range n.Branches() {
			if hasFB && br.ID == fb {
				continue
			}
			if br.Next == target {
				return true
			}
		}
	}
	return false
}

func fallbackAlreadyTargets(sub map[NodeID]*Node, startID, target NodeID) bool {
	visited := make(map[NodeID]bool, len(sub))
	cur := startID
	for cur != "" && !visited[cur] {
		visited[cur] = true
		n := sub[cur]
		if n == nil {
			break
		}
		fb, ok := n.FallbackBranch()
		if !ok {
			break
		}
		br, found := findBranch(n, fb)
		if !found {
			break
		}
		if br.Next == target {
			return true
		}
		cur = br.Next
	}
	return false
}

func isPlainKeepInboxLeaf(n *Node) bool {
	if n == nil || n.Type != TypeAction || n.Action == nil {
		return false
	}
	a := n.Action
	return a.Placement == PlacementKeepInbox && a.Category == "" && !a.Flag && !a.MarkRead && !a.ContinueNext
}

func replacePlaceholderFallback(allNodes, sub map[NodeID]*Node, startID, target NodeID) bool {
	root := sub[startID]
	if root == nil {
		return false
	}
	fallbackBranch, ok := root.FallbackBranch()
	if !ok {
		return false
	}
	br, found := findBranch(root, fallbackBranch)
	if !found {
		return false
	}
	curNext := br.Next
	if curNext == "" || allNodes[curNext] == nil || isPlainKeepInboxLeaf(sub[curNext]) {
		if err := root.SetBranch(fallbackBranch, target); err != nil {
			return false
		}
		if curNext != "" && sub[curNext] != nil {
			delete(sub, curNext)
			delete(allNodes, curNext)
		}
		return true
	}
	return false
}
