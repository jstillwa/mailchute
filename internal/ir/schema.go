// Package ir defines the versioned Workflow IR (ir_version 1): the single
// canonical snake_case JSON tree that the board UI edits, the publish gate
// validates, and the engine evaluates.
package ir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Version is the only IR schema version this binary reads and writes.
const Version = 1

// NodeID names a node in Workflow.Nodes. The empty NodeID is an open lane and
// encodes as JSON null.
type NodeID string

// MarshalJSON encodes the empty NodeID as null.
func (id NodeID) MarshalJSON() ([]byte, error) {
	if id == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(id))
}

// NodeType discriminates the five node kinds.
type NodeType string

// Node kinds.
const (
	TypeRule        NodeType = "rule"
	TypeDecider     NodeType = "decider"
	TypeAction      NodeType = "action"
	TypeAnd         NodeType = "and"
	TypeIntegration NodeType = "integration"
)

// RuleField selects which deterministic matcher a rule node runs.
type RuleField string

// The 13 deterministic rule fields.
const (
	FieldFrom            RuleField = "from"
	FieldDomain          RuleField = "domain"
	FieldToCc            RuleField = "to_cc"
	FieldSubjectContains RuleField = "subject_contains"
	FieldSubjectStarts   RuleField = "subject_starts"
	FieldSubjectRegex    RuleField = "subject_regex"
	FieldIsRSVP          RuleField = "is_rsvp"
	FieldHasAttachment   RuleField = "has_attachment"
	FieldHasUnsubscribe  RuleField = "has_unsubscribe"
	FieldAgeDays         RuleField = "age_days"
	FieldPreviewContains RuleField = "preview_contains"
	FieldKnownThread     RuleField = "known_thread"
	FieldFromGroup       RuleField = "from_group"
)

// RuleFields lists every rule field in display order.
var RuleFields = []RuleField{
	FieldFrom, FieldFromGroup, FieldDomain, FieldToCc, FieldSubjectContains, FieldSubjectStarts,
	FieldSubjectRegex, FieldIsRSVP, FieldHasAttachment, FieldHasUnsubscribe,
	FieldAgeDays, FieldPreviewContains, FieldKnownThread,
}

// TakesValue reports whether the field reads Rule.Value. Flag-style fields
// (calendar reply, attachment, unsubscribe link, known thread) ignore it.
func (f RuleField) TakesValue() bool {
	switch f {
	case FieldIsRSVP, FieldHasAttachment, FieldHasUnsubscribe, FieldKnownThread:
		return false
	}
	return true
}

func (f RuleField) valid() bool {
	for _, known := range RuleFields {
		if f == known {
			return true
		}
	}
	return false
}

// DeciderMode selects the question shape a decider node asks.
type DeciderMode string

// Decider modes.
const (
	ModeChoice DeciderMode = "choice"
	ModeYesNo  DeciderMode = "yesno"
	ModeScale  DeciderMode = "scale"
)

// Caution sets how certain a choice decider must be before leaving "Other".
type Caution string

// Choice caution levels.
const (
	CautionCautious  Caution = "cautious"
	CautionBalanced  Caution = "balanced"
	CautionAssertive Caution = "assertive"
)

// Placement is where an action node puts the message.
type Placement string

// Action placements. Every placement except PlacementNone is terminal.
const (
	PlacementMoveFolder Placement = "move_folder"
	PlacementKeepInbox  Placement = "keep_inbox"
	PlacementArchive    Placement = "archive"
	PlacementDelete     Placement = "delete"
	PlacementNone       Placement = "none"
)

func (p Placement) valid() bool {
	switch p {
	case PlacementMoveFolder, PlacementKeepInbox, PlacementArchive, PlacementDelete, PlacementNone:
		return true
	}
	return false
}

// Destination bin names shown on the board for non-folder placements.
const (
	BinInbox        = "Inbox"
	BinArchive      = "Archive"
	BinDeletedItems = "Deleted Items"
)

// Bin returns the destination bin label for a placement, or "" for
// PlacementNone (which places nothing).
func (a *Action) Bin() string {
	switch a.Placement {
	case PlacementMoveFolder:
		return a.Folder
	case PlacementKeepInbox:
		return BinInbox
	case PlacementArchive:
		return BinArchive
	case PlacementDelete:
		return BinDeletedItems
	}
	return ""
}

// Branch IDs that are not bucket IDs.
const (
	BranchYes      = "yes"
	BranchNo       = "no"
	BranchOther    = "other"
	BranchHigh     = "high"
	BranchLow      = "low"
	BranchContinue = "next"
)

// Workflow is one user's IR document.
type Workflow struct {
	IRVersion int              `json:"ir_version"`
	RootID    NodeID           `json:"root_id"`
	Nodes     map[NodeID]*Node `json:"nodes"`
}

// Node is one step of the tree. Exactly one payload field is set, matching
// Type. The JSON form is flat (see MarshalJSON).
type Node struct {
	ID          NodeID
	Type        NodeType
	Title       string
	Rule        *Rule
	Decider     *Decider
	Action      *Action
	And         *And
	Integration *Integration
}

// Rule is a deterministic yes/no check.
type Rule struct {
	Field     RuleField `json:"field"`
	Value     string    `json:"value"`
	YesNextID NodeID    `json:"yes_next_id"`
	NoNextID  NodeID    `json:"no_next_id"`
}

// Decider is an AI step. Only the fields of its Mode are meaningful and only
// those are encoded.
type Decider struct {
	Mode DeciderMode

	// choice
	Caution     Caution
	Buckets     []Bucket
	OtherNextID NodeID

	// yesno and scale
	Question string

	// yesno
	YesCriteria string
	NoCriteria  string
	Threshold   int // percent, 30–90
	YesNextID   NodeID
	NoNextID    NodeID

	// scale
	Levels     []string
	SplitAt    int // ratings >= SplitAt take the high lane
	HighLabel  string
	LowLabel   string
	HighNextID NodeID
	LowNextID  NodeID
}

// Bucket is one named lane of a choice decider.
type Bucket struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Example     string `json:"example"`
	NotHere     string `json:"not_here"`
	NextID      NodeID `json:"next_id"`
}

// Action places and/or modifies the message.
type Action struct {
	Placement    Placement `json:"placement"`
	Folder       string    `json:"folder"`
	Category     string    `json:"category"`
	MarkRead     bool      `json:"mark_read"`
	Flag         bool      `json:"flag"`
	TrackThread  bool      `json:"track_thread"`
	ContinueNext bool      `json:"continue_next"`
	NextID       NodeID    `json:"next_id"`
}

// And runs 2–4 child lanes left-to-right for the same email.
type And struct {
	Branches []AndBranch `json:"branches"`
}

// AndBranch is one lane of an And node.
type AndBranch struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	NextID NodeID `json:"next_id"`
}

// Integration is a side-effect node referencing an opaque connection_id.
// It stops the path unless ContinueNext is true.
type Integration struct {
	ConnectionID    string            `json:"connection_id"`
	TitleTemplate   string            `json:"title_template,omitempty"`
	MessageTemplate string            `json:"message_template,omitempty"`
	IncludeBody     bool              `json:"include_body,omitempty"`
	Params          map[string]string `json:"params,omitempty"`
	ContinueNext    bool              `json:"continue_next,omitempty"`
	NextID          NodeID            `json:"next_id,omitempty"`
}

type nodeHeader struct {
	ID    NodeID   `json:"id"`
	Type  NodeType `json:"type"`
	Title string   `json:"title"`
}

type ruleWire struct {
	nodeHeader
	Rule
}

type actionWire struct {
	nodeHeader
	Action
}

type andWire struct {
	nodeHeader
	And
}

type integrationWire struct {
	nodeHeader
	Integration
}

type deciderHeader struct {
	nodeHeader
	Mode DeciderMode `json:"mode"`
}

type choiceWire struct {
	deciderHeader
	Caution     Caution  `json:"caution"`
	Buckets     []Bucket `json:"buckets"`
	OtherNextID NodeID   `json:"other_next_id"`
}

type yesNoWire struct {
	deciderHeader
	Question    string `json:"question"`
	YesCriteria string `json:"yes_criteria"`
	NoCriteria  string `json:"no_criteria"`
	Threshold   int    `json:"threshold"`
	YesNextID   NodeID `json:"yes_next_id"`
	NoNextID    NodeID `json:"no_next_id"`
}

type scaleWire struct {
	deciderHeader
	Question   string   `json:"question"`
	Levels     []string `json:"levels"`
	SplitAt    int      `json:"split_at"`
	HighLabel  string   `json:"high_label"`
	LowLabel   string   `json:"low_label"`
	HighNextID NodeID   `json:"high_next_id"`
	LowNextID  NodeID   `json:"low_next_id"`
}

// MarshalJSON writes the flat canonical form: header fields plus only the
// fields of the node's kind (and, for deciders, its mode).
func (n Node) MarshalJSON() ([]byte, error) {
	h := nodeHeader{ID: n.ID, Type: n.Type, Title: n.Title}
	switch n.Type {
	case TypeRule:
		if n.Rule == nil {
			return nil, fmt.Errorf("ir: rule node %q has no rule payload", n.ID)
		}
		return json.Marshal(ruleWire{h, *n.Rule})
	case TypeAction:
		if n.Action == nil {
			return nil, fmt.Errorf("ir: action node %q has no action payload", n.ID)
		}
		return json.Marshal(actionWire{h, *n.Action})
	case TypeAnd:
		if n.And == nil {
			return nil, fmt.Errorf("ir: and node %q has no and payload", n.ID)
		}
		branches := n.And.Branches
		if branches == nil {
			branches = []AndBranch{}
		}
		return json.Marshal(andWire{h, And{Branches: branches}})
	case TypeIntegration:
		if n.Integration == nil {
			return nil, fmt.Errorf("ir: integration node %q has no integration payload", n.ID)
		}
		return json.Marshal(integrationWire{h, *n.Integration})
	case TypeDecider:
		d := n.Decider
		if d == nil {
			return nil, fmt.Errorf("ir: decider node %q has no decider payload", n.ID)
		}
		dh := deciderHeader{h, d.Mode}
		switch d.Mode {
		case ModeChoice:
			buckets := d.Buckets
			if buckets == nil {
				buckets = []Bucket{}
			}
			return json.Marshal(choiceWire{dh, d.Caution, buckets, d.OtherNextID})
		case ModeYesNo:
			return json.Marshal(yesNoWire{dh, d.Question, d.YesCriteria, d.NoCriteria, d.Threshold, d.YesNextID, d.NoNextID})
		case ModeScale:
			levels := d.Levels
			if levels == nil {
				levels = []string{}
			}
			return json.Marshal(scaleWire{dh, d.Question, levels, d.SplitAt, d.HighLabel, d.LowLabel, d.HighNextID, d.LowNextID})
		}
		return nil, fmt.Errorf("ir: decider node %q has unknown mode %q", n.ID, d.Mode)
	}
	return nil, fmt.Errorf("ir: node %q has unknown type %q", n.ID, n.Type)
}

// UnmarshalJSON reads the flat form strictly: a field that does not belong to
// the node's kind (or decider mode) is an error.
func (n *Node) UnmarshalJSON(data []byte) error {
	var probe struct {
		Type NodeType    `json:"type"`
		Mode DeciderMode `json:"mode"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	switch probe.Type {
	case TypeRule:
		var w ruleWire
		if err := decodeStrict(data, &w); err != nil {
			return err
		}
		rule := w.Rule
		*n = Node{ID: w.ID, Type: w.Type, Title: w.Title, Rule: &rule}
	case TypeAction:
		var w actionWire
		if err := decodeStrict(data, &w); err != nil {
			return err
		}
		action := w.Action
		*n = Node{ID: w.ID, Type: w.Type, Title: w.Title, Action: &action}
	case TypeAnd:
		var w andWire
		if err := decodeStrict(data, &w); err != nil {
			return err
		}
		and := w.And
		*n = Node{ID: w.ID, Type: w.Type, Title: w.Title, And: &and}
	case TypeIntegration:
		var w integrationWire
		if err := decodeStrict(data, &w); err != nil {
			return err
		}
		integration := w.Integration
		*n = Node{ID: w.ID, Type: w.Type, Title: w.Title, Integration: &integration}
	case TypeDecider:
		switch probe.Mode {
		case ModeChoice:
			var w choiceWire
			if err := decodeStrict(data, &w); err != nil {
				return err
			}
			*n = Node{ID: w.ID, Type: w.Type, Title: w.Title, Decider: &Decider{
				Mode: w.Mode, Caution: w.Caution, Buckets: w.Buckets, OtherNextID: w.OtherNextID,
			}}
		case ModeYesNo:
			var w yesNoWire
			if err := decodeStrict(data, &w); err != nil {
				return err
			}
			*n = Node{ID: w.ID, Type: w.Type, Title: w.Title, Decider: &Decider{
				Mode: w.Mode, Question: w.Question, YesCriteria: w.YesCriteria, NoCriteria: w.NoCriteria,
				Threshold: w.Threshold, YesNextID: w.YesNextID, NoNextID: w.NoNextID,
			}}
		case ModeScale:
			var w scaleWire
			if err := decodeStrict(data, &w); err != nil {
				return err
			}
			*n = Node{ID: w.ID, Type: w.Type, Title: w.Title, Decider: &Decider{
				Mode: w.Mode, Question: w.Question, Levels: w.Levels, SplitAt: w.SplitAt,
				HighLabel: w.HighLabel, LowLabel: w.LowLabel, HighNextID: w.HighNextID, LowNextID: w.LowNextID,
			}}
		default:
			return fmt.Errorf("ir: unknown decider mode %q", probe.Mode)
		}
	default:
		return fmt.Errorf("ir: unknown node type %q", probe.Type)
	}
	return nil
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("ir: trailing data after JSON value")
	}
	return nil
}

// ErrTooLarge reports an IR document above MaxBytes.
var ErrTooLarge = errors.New("ir: workflow exceeds size limit")

// Parse decodes an IR document strictly (unknown fields and trailing data are
// errors) after checking the raw size cap. It does not run Validate.
func Parse(data []byte) (*Workflow, error) {
	if len(data) > MaxBytes {
		return nil, ErrTooLarge
	}
	var w Workflow
	if err := decodeStrict(data, &w); err != nil {
		return nil, fmt.Errorf("ir: decode workflow: %w", err)
	}
	if w.Nodes == nil {
		w.Nodes = map[NodeID]*Node{}
	}
	return &w, nil
}

// Marshal encodes the canonical JSON form. Map keys are sorted by
// encoding/json, so equal workflows encode to equal bytes.
func Marshal(w *Workflow) ([]byte, error) {
	if w.Nodes == nil {
		cp := *w
		cp.Nodes = map[NodeID]*Node{}
		return json.Marshal(&cp)
	}
	return json.Marshal(w)
}

// Clone returns a deep copy.
func (w *Workflow) Clone() *Workflow {
	out := &Workflow{IRVersion: w.IRVersion, RootID: w.RootID, Nodes: make(map[NodeID]*Node, len(w.Nodes))}
	for id, n := range w.Nodes {
		out.Nodes[id] = n.Clone()
	}
	return out
}

// Clone returns a deep copy.
func (n *Node) Clone() *Node {
	if n == nil {
		return nil
	}
	out := &Node{ID: n.ID, Type: n.Type, Title: n.Title}
	if n.Rule != nil {
		r := *n.Rule
		out.Rule = &r
	}
	if n.Action != nil {
		a := *n.Action
		out.Action = &a
	}
	if n.And != nil {
		a := *n.And
		if n.And.Branches != nil {
			a.Branches = append([]AndBranch(nil), n.And.Branches...)
		}
		out.And = &a
	}
	if n.Integration != nil {
		in := *n.Integration
		if n.Integration.Params != nil {
			in.Params = make(map[string]string, len(n.Integration.Params))
			for k, v := range n.Integration.Params {
				in.Params[k] = v
			}
		}
		out.Integration = &in
	}
	if n.Decider != nil {
		d := *n.Decider
		if n.Decider.Buckets != nil {
			d.Buckets = append([]Bucket(nil), n.Decider.Buckets...)
		}
		if n.Decider.Levels != nil {
			d.Levels = append([]string(nil), n.Decider.Levels...)
		}
		out.Decider = &d
	}
	return out
}

// Branch is one outgoing lane of a node.
type Branch struct {
	ID    string // BranchYes, BranchNo, bucket ID, BranchOther, BranchHigh, BranchLow, BranchContinue
	Label string
	Next  NodeID
}

// Branches lists a node's outgoing lanes in display order. Terminal actions
// (continue_next=false) have none.
func (n *Node) Branches() []Branch {
	switch {
	case n.Type == TypeRule && n.Rule != nil:
		return []Branch{
			{ID: BranchYes, Label: "Yes", Next: n.Rule.YesNextID},
			{ID: BranchNo, Label: "No", Next: n.Rule.NoNextID},
		}
	case n.Type == TypeDecider && n.Decider != nil:
		d := n.Decider
		switch d.Mode {
		case ModeChoice:
			out := make([]Branch, 0, len(d.Buckets)+1)
			for _, b := range d.Buckets {
				out = append(out, Branch{ID: b.ID, Label: b.Name, Next: b.NextID})
			}
			return append(out, Branch{ID: BranchOther, Label: "Other / Unsure", Next: d.OtherNextID})
		case ModeYesNo:
			return []Branch{
				{ID: BranchYes, Label: "Yes", Next: d.YesNextID},
				{ID: BranchNo, Label: "No", Next: d.NoNextID},
			}
		case ModeScale:
			return []Branch{
				{ID: BranchHigh, Label: d.HighLaneLabel(), Next: d.HighNextID},
				{ID: BranchLow, Label: d.LowLaneLabel(), Next: d.LowNextID},
			}
		}
	case n.Type == TypeAction && n.Action != nil && n.Action.ContinueNext:
		return []Branch{{ID: BranchContinue, Label: "Then continue", Next: n.Action.NextID}}
	case n.Type == TypeIntegration && n.Integration != nil && n.Integration.ContinueNext:
		return []Branch{{ID: BranchContinue, Label: "Then continue", Next: n.Integration.NextID}}
	case n.Type == TypeAnd && n.And != nil:
		out := make([]Branch, 0, len(n.And.Branches))
		for _, b := range n.And.Branches {
			out = append(out, Branch{ID: b.ID, Label: b.Label, Next: b.NextID})
		}
		return out
	}
	return nil
}

// HighLaneLabel returns HighLabel or a default naming the split.
func (d *Decider) HighLaneLabel() string {
	if d.HighLabel != "" {
		return d.HighLabel
	}
	return fmt.Sprintf("High (%d+)", d.SplitAt)
}

// LowLaneLabel returns LowLabel or a default naming the split.
func (d *Decider) LowLaneLabel() string {
	if d.LowLabel != "" {
		return d.LowLabel
	}
	return fmt.Sprintf("Low (1–%d)", d.SplitAt-1)
}

// ErrUnknownBranch reports a branch ID the node does not have.
var ErrUnknownBranch = errors.New("ir: unknown branch")

// FallbackBranch returns the single canonical fallback branch ID for n, or
// ("", false) when n is a terminal action without continuation.
func (n *Node) FallbackBranch() (string, bool) {
	if n == nil {
		return "", false
	}
	switch {
	case n.Type == TypeRule && n.Rule != nil:
		return BranchNo, true
	case n.Type == TypeDecider && n.Decider != nil:
		switch n.Decider.Mode {
		case ModeChoice:
			return BranchOther, true
		case ModeYesNo:
			return BranchNo, true
		case ModeScale:
			return BranchLow, true
		}
	case n.Type == TypeAction && n.Action != nil && n.Action.ContinueNext:
		return BranchContinue, true
	case n.Type == TypeIntegration && n.Integration != nil && n.Integration.ContinueNext:
		return BranchContinue, true
	}
	return "", false
}

// SetBranch points one of the node's lanes at target ("" opens the lane).
func (n *Node) SetBranch(branchID string, target NodeID) error {
	switch {
	case n.Type == TypeRule && n.Rule != nil:
		switch branchID {
		case BranchYes:
			n.Rule.YesNextID = target
			return nil
		case BranchNo:
			n.Rule.NoNextID = target
			return nil
		}
	case n.Type == TypeDecider && n.Decider != nil:
		d := n.Decider
		switch d.Mode {
		case ModeChoice:
			if branchID == BranchOther {
				d.OtherNextID = target
				return nil
			}
			for i := range d.Buckets {
				if d.Buckets[i].ID == branchID {
					d.Buckets[i].NextID = target
					return nil
				}
			}
		case ModeYesNo:
			switch branchID {
			case BranchYes:
				d.YesNextID = target
				return nil
			case BranchNo:
				d.NoNextID = target
				return nil
			}
		case ModeScale:
			switch branchID {
			case BranchHigh:
				d.HighNextID = target
				return nil
			case BranchLow:
				d.LowNextID = target
				return nil
			}
		}
	case n.Type == TypeAction && n.Action != nil:
		if branchID == BranchContinue {
			n.Action.NextID = target
			return nil
		}
	case n.Type == TypeIntegration && n.Integration != nil:
		if branchID == BranchContinue {
			n.Integration.NextID = target
			return nil
		}
	case n.Type == TypeAnd && n.And != nil:
		for i := range n.And.Branches {
			if n.And.Branches[i].ID == branchID {
				n.And.Branches[i].NextID = target
				return nil
			}
		}
	}
	return fmt.Errorf("%w %q on node %q", ErrUnknownBranch, branchID, n.ID)
}
