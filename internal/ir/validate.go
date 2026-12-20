package ir

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Publish-time caps. Each is the intersection of every Decider provider's
// limits, so switching DECIDER_PROVIDER never invalidates a published workflow.
const (
	MaxNodes               = 200
	MaxBytes               = 256 * 1024
	MaxDepth               = 12 // nodes on any root-to-leaf path (AI deciders remain capped at MaxDecidersPerPath)
	MaxDecidersPerPath     = 3
	MaxIntegrationsPerPath = 4
	MinAndBranches         = 2
	MaxAndBranches         = 4
	MaxIntegrationParams   = 6
	MaxParamValueRunes     = 4096
	MinBuckets             = 2
	MaxBuckets             = 20
	MinScaleLevels         = 2
	MaxScaleLevels         = 10
	MinThreshold           = 30
	MaxThreshold           = 90
	MaxRegexRunes          = 256
	MaxAgeDays             = 3650
	MaxIDLen               = 64
	MaxTitleRunes          = 200
	MaxTextRunes           = 1000
	MaxFromGroupRunes      = 160
	MaxFolderRunes         = 255
	MaxFolderDepth         = 32
)

// ValidRuleField reports whether f is one of the supported deterministic rule fields.
func ValidRuleField(f RuleField) bool {
	return f.valid()
}

// ReservedCategoryPrefix marks categories the runner stamps itself
// (for example "Triage:Processed"); workflows may not set them.
const ReservedCategoryPrefix = "Triage:"

var (
	idPattern       = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	paramKeyPattern = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
)

// Problem is one validation failure. NodeID is empty for document-level
// problems.
type Problem struct {
	NodeID  NodeID
	Field   string
	Message string
}

func (p Problem) String() string {
	switch {
	case p.NodeID == "" && p.Field == "":
		return p.Message
	case p.NodeID == "":
		return p.Field + ": " + p.Message
	case p.Field == "":
		return string(p.NodeID) + ": " + p.Message
	}
	return string(p.NodeID) + "." + p.Field + ": " + p.Message
}

// ValidationError lists every problem found.
type ValidationError struct {
	Problems []Problem
}

func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		parts[i] = p.String()
	}
	return "ir: invalid workflow: " + strings.Join(parts, "; ")
}

type problems []Problem

func (ps *problems) add(id NodeID, field, format string, args ...any) {
	*ps = append(*ps, Problem{NodeID: id, Field: field, Message: fmt.Sprintf(format, args...)})
}

func (ps problems) err() error {
	if len(ps) == 0 {
		return nil
	}
	return &ValidationError{Problems: ps}
}

// Validate is the strict publish gate: structure (ids, refs, single-parent
// acyclic tree with every node reachable), size caps, and every per-node
// rule. It returns *ValidationError listing all problems.
func Validate(w *Workflow) error {
	ps := structureProblems(w)
	if len(ps) > 0 {
		return ps.err()
	}
	for _, id := range sortedIDs(w) {
		validateNode(&ps, w.Nodes[id])
	}
	if w.RootID != "" {
		validatePaths(&ps, w, w.RootID, 0, 0, 0, false)
	}
	return ps.err()
}

// ValidateNode checks structural integrity across w and validates only node id
// without running cross-node path checks.
func ValidateNode(w *Workflow, id NodeID) error {
	ps := structureProblems(w)
	if len(ps) > 0 {
		return ps.err()
	}
	if n := w.Nodes[id]; n != nil {
		validateNode(&ps, n)
	}
	return ps.err()
}

// checkStructure is the invariant every op preserves.
func checkStructure(w *Workflow) error {
	return structureProblems(w).err()
}

func structureProblems(w *Workflow) problems {
	var ps problems
	if w == nil {
		ps.add("", "", "workflow is nil")
		return ps
	}
	if w.IRVersion != Version {
		ps.add("", "ir_version", "must be %d, got %d", Version, w.IRVersion)
	}
	if len(w.Nodes) > MaxNodes {
		ps.add("", "nodes", "has %d nodes, limit is %d", len(w.Nodes), MaxNodes)
		return ps
	}
	ids := sortedIDs(w)
	for _, key := range ids {
		n := w.Nodes[key]
		if n == nil {
			ps.add(key, "", "node is null")
			continue
		}
		if n.ID != key {
			ps.add(key, "id", "does not match its map key")
		}
		if !validID(string(key)) {
			ps.add(key, "id", "must be 1–%d characters of A-Z a-z 0-9 _ -", MaxIDLen)
		}
		payloadProblems(&ps, n)
	}
	if len(ps) > 0 {
		return ps
	}

	if w.RootID == "" {
		if len(w.Nodes) > 0 {
			ps.add("", "root_id", "is empty but the workflow has nodes")
		}
	} else if w.Nodes[w.RootID] == nil {
		ps.add("", "root_id", "references missing node %q", w.RootID)
	}

	parents := make(map[NodeID]NodeID, len(w.Nodes))
	for _, id := range ids {
		n := w.Nodes[id]
		for _, b := range n.Branches() {
			if b.Next == "" {
				continue
			}
			if w.Nodes[b.Next] == nil {
				ps.add(id, b.ID, "references missing node %q", b.Next)
				continue
			}
			if b.Next == w.RootID {
				ps.add(id, b.ID, "points back at the root")
				continue
			}
			if prev, dup := parents[b.Next]; dup {
				ps.add(id, b.ID, "node %q already has parent %q", b.Next, prev)
				continue
			}
			parents[b.Next] = id
		}
		strayRefProblems(&ps, n)
	}
	if len(ps) > 0 || w.RootID == "" {
		return ps
	}

	// Single parent everywhere plus root having none means any cycle is
	// disconnected from the root, so reachability also proves acyclicity.
	seen := make(map[NodeID]bool, len(w.Nodes))
	stack := []NodeID{w.RootID}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		for _, b := range w.Nodes[id].Branches() {
			if b.Next != "" {
				stack = append(stack, b.Next)
			}
		}
	}
	for _, id := range ids {
		if !seen[id] {
			ps.add(id, "", "is not reachable from the root")
		}
	}
	if len(ps) > 0 {
		return ps
	}

	data, err := Marshal(w)
	if err != nil {
		ps.add("", "", "cannot encode: %v", err)
	} else if len(data) > MaxBytes {
		ps.add("", "", "encodes to %d bytes, limit is %d", len(data), MaxBytes)
	}
	return ps
}

func payloadProblems(ps *problems, n *Node) {
	count := 0
	if n.Rule != nil {
		count++
	}
	if n.Decider != nil {
		count++
	}
	if n.Action != nil {
		count++
	}
	if n.And != nil {
		count++
	}
	if n.Integration != nil {
		count++
	}
	ok := count == 1
	switch n.Type {
	case TypeRule:
		ok = ok && n.Rule != nil
	case TypeDecider:
		ok = ok && n.Decider != nil
		if ok {
			switch n.Decider.Mode {
			case ModeChoice, ModeYesNo, ModeScale:
			default:
				ps.add(n.ID, "mode", "unknown decider mode %q", n.Decider.Mode)
			}
		}
	case TypeAction:
		ok = ok && n.Action != nil
	case TypeAnd:
		ok = ok && n.And != nil
	case TypeIntegration:
		ok = ok && n.Integration != nil
	default:
		ps.add(n.ID, "type", "unknown node type %q", n.Type)
		return
	}
	if !ok {
		ps.add(n.ID, "type", "payload does not match type %q", n.Type)
	}
	if n.Decider != nil && n.Decider.Mode == ModeChoice {
		seen := map[string]bool{}
		for _, b := range n.Decider.Buckets {
			switch {
			case !validID(b.ID):
				ps.add(n.ID, "buckets", "bucket id %q must be 1–%d characters of A-Z a-z 0-9 _ -", b.ID, MaxIDLen)
			case b.ID == BranchOther:
				ps.add(n.ID, "buckets", "bucket id %q is reserved", b.ID)
			case seen[b.ID]:
				ps.add(n.ID, "buckets", "duplicate bucket id %q", b.ID)
			}
			seen[b.ID] = true
		}
	}
	if n.And != nil {
		seen := map[string]bool{}
		for _, b := range n.And.Branches {
			switch {
			case !validID(b.ID):
				ps.add(n.ID, "branches", "branch id %q must be 1–%d characters of A-Z a-z 0-9 _ -", b.ID, MaxIDLen)
			case seen[b.ID]:
				ps.add(n.ID, "branches", "duplicate branch id %q", b.ID)
			}
			seen[b.ID] = true
		}
	}
}

// strayRefProblems rejects lane references that Branches does not expose
// (another decider mode's lanes, or next_id on a terminal action): they would
// silently vanish on encode.
func strayRefProblems(ps *problems, n *Node) {
	switch {
	case n.Action != nil:
		if n.Action.NextID != "" && !n.Action.ContinueNext {
			ps.add(n.ID, "next_id", "is set but continue_next is false")
		}
	case n.Integration != nil:
		if n.Integration.NextID != "" && !n.Integration.ContinueNext {
			ps.add(n.ID, "next_id", "is set but continue_next is false")
		}
	case n.Decider != nil:
		d := n.Decider
		lanes := []struct {
			field string
			ref   NodeID
			live  bool
		}{
			{"other_next_id", d.OtherNextID, d.Mode == ModeChoice},
			{"yes_next_id", d.YesNextID, d.Mode == ModeYesNo},
			{"no_next_id", d.NoNextID, d.Mode == ModeYesNo},
			{"high_next_id", d.HighNextID, d.Mode == ModeScale},
			{"low_next_id", d.LowNextID, d.Mode == ModeScale},
		}
		for _, l := range lanes {
			if l.ref != "" && !l.live {
				ps.add(n.ID, l.field, "is set but mode %q does not use it", d.Mode)
			}
		}
		if d.Mode != ModeChoice {
			for _, b := range d.Buckets {
				if b.NextID != "" {
					ps.add(n.ID, "buckets", "bucket %q has a lane but mode is %q", b.ID, d.Mode)
				}
			}
		}
	}
}

func validateNode(ps *problems, n *Node) {
	checkLine(ps, n.ID, "title", n.Title, MaxTitleRunes, true)
	switch n.Type {
	case TypeRule:
		validateRule(ps, n.ID, n.Rule)
	case TypeDecider:
		validateDecider(ps, n.ID, n.Decider)
	case TypeAction:
		validateAction(ps, n.ID, n.Action)
	case TypeAnd:
		validateAnd(ps, n.ID, n.And)
	case TypeIntegration:
		validateIntegration(ps, n.ID, n.Integration)
	}
}

func validateAnd(ps *problems, id NodeID, a *And) {
	if len(a.Branches) < MinAndBranches || len(a.Branches) > MaxAndBranches {
		ps.add(id, "branches", "needs %d–%d branches, has %d", MinAndBranches, MaxAndBranches, len(a.Branches))
	}
	for _, b := range a.Branches {
		checkLine(ps, id, "branches."+b.ID+".label", b.Label, MaxTitleRunes, false)
	}
}

func validateIntegration(ps *problems, id NodeID, in *Integration) {
	if !validID(in.ConnectionID) {
		ps.add(id, "connection_id", "must be 1–%d characters of A-Z a-z 0-9 _ -", MaxIDLen)
	}
	checkLine(ps, id, "title_template", in.TitleTemplate, MaxTitleRunes, false)
	checkText(ps, id, "message_template", in.MessageTemplate, false)
	if len(in.Params) > MaxIntegrationParams {
		ps.add(id, "params", "has %d params, limit is %d", len(in.Params), MaxIntegrationParams)
		return
	}
	keys := make([]string, 0, len(in.Params))
	for k := range in.Params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !paramKeyPattern.MatchString(k) {
			ps.add(id, "params", "param key %q must match ^[a-z0-9_]{1,32}$", k)
			continue
		}
		v := in.Params[k]
		if utf8.RuneCountInString(v) > MaxParamValueRunes {
			ps.add(id, "params."+k, "is longer than %d characters", MaxParamValueRunes)
		} else if hasControl(v, false) {
			ps.add(id, "params."+k, "contains control characters")
		}
	}
}

func validateRule(ps *problems, id NodeID, r *Rule) {
	if !r.Field.valid() {
		ps.add(id, "field", "unknown rule field %q", r.Field)
		return
	}
	if utf8.RuneCountInString(r.Value) > MaxTextRunes {
		ps.add(id, "value", "is longer than %d characters", MaxTextRunes)
		return
	}
	if hasControl(r.Value, false) {
		ps.add(id, "value", "contains control characters")
		return
	}
	switch r.Field {
	case FieldSubjectRegex:
		if utf8.RuneCountInString(r.Value) > MaxRegexRunes {
			ps.add(id, "value", "regex is longer than %d characters", MaxRegexRunes)
			return
		}
		if strings.TrimSpace(r.Value) == "" {
			ps.add(id, "value", "regex is required")
			return
		}
		re, err := regexp.Compile(r.Value)
		if err != nil {
			ps.add(id, "value", "regex does not compile: %v", err)
			return
		}
		if re.MatchString("") {
			ps.add(id, "value", "regex matches the empty string")
		}
	case FieldAgeDays:
		days, err := strconv.Atoi(strings.TrimSpace(r.Value))
		if err != nil || days < 0 || days > MaxAgeDays {
			ps.add(id, "value", "must be a whole number of days from 0 to %d", MaxAgeDays)
		}
	case FieldFromGroup:
		if utf8.RuneCountInString(r.Value) > MaxFromGroupRunes {
			ps.add(id, "value", "is longer than %d characters", MaxFromGroupRunes)
			return
		}
		trimmed := strings.TrimSpace(r.Value)
		switch {
		case strings.HasPrefix(trimmed, "dept:"):
			if strings.TrimSpace(trimmed[len("dept:"):]) == "" {
				ps.add(id, "value", "department name after dept: is required")
			}
		case strings.HasPrefix(trimmed, "group:"):
			if strings.TrimSpace(trimmed[len("group:"):]) == "" {
				ps.add(id, "value", "group ID after group: is required")
			}
		default:
			ps.add(id, "value", "must start with dept: or group:")
		}
	default:
		if r.Field.TakesValue() && len(SplitTerms(r.Value)) == 0 {
			ps.add(id, "value", "needs at least one comma-separated term")
		}
	}
}

// SplitTerms splits a rule value on commas into trimmed, lowercased,
// non-empty terms.
func SplitTerms(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if t := strings.ToLower(strings.TrimSpace(part)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func validateDecider(ps *problems, id NodeID, d *Decider) {
	switch d.Mode {
	case ModeChoice:
		switch d.Caution {
		case CautionCautious, CautionBalanced, CautionAssertive:
		default:
			ps.add(id, "caution", "must be cautious, balanced, or assertive")
		}
		if len(d.Buckets) < MinBuckets || len(d.Buckets) > MaxBuckets {
			ps.add(id, "buckets", "needs %d–%d buckets, has %d", MinBuckets, MaxBuckets, len(d.Buckets))
		}
		names := map[string]bool{}
		for _, b := range d.Buckets {
			field := "buckets." + b.ID
			checkLine(ps, id, field+".name", b.Name, MaxTitleRunes, true)
			key := strings.ToLower(strings.TrimSpace(b.Name))
			if key != "" && names[key] {
				ps.add(id, field+".name", "duplicate bucket name %q", b.Name)
			}
			names[key] = true
			checkText(ps, id, field+".description", b.Description, true)
			checkText(ps, id, field+".example", b.Example, false)
			checkText(ps, id, field+".not_here", b.NotHere, false)
		}
		if d.OtherNextID == "" {
			ps.add(id, "other_next_id", "the Other / Unsure lane must lead somewhere")
		}
	case ModeYesNo:
		checkText(ps, id, "question", d.Question, true)
		checkText(ps, id, "yes_criteria", d.YesCriteria, true)
		checkText(ps, id, "no_criteria", d.NoCriteria, true)
		if d.Threshold < MinThreshold || d.Threshold > MaxThreshold {
			ps.add(id, "threshold", "must be %d–%d, got %d", MinThreshold, MaxThreshold, d.Threshold)
		}
	case ModeScale:
		checkText(ps, id, "question", d.Question, true)
		if len(d.Levels) < MinScaleLevels || len(d.Levels) > MaxScaleLevels {
			ps.add(id, "levels", "needs %d–%d levels, has %d", MinScaleLevels, MaxScaleLevels, len(d.Levels))
		}
		for i, lv := range d.Levels {
			checkText(ps, id, fmt.Sprintf("levels.%d", i+1), lv, true)
		}
		if d.SplitAt < 2 || d.SplitAt > len(d.Levels) {
			ps.add(id, "split_at", "must be 2–%d so both lanes are reachable, got %d", max(len(d.Levels), 2), d.SplitAt)
		}
		checkLine(ps, id, "high_label", d.HighLabel, MaxTitleRunes, false)
		checkLine(ps, id, "low_label", d.LowLabel, MaxTitleRunes, false)
	}
}

func validateAction(ps *problems, id NodeID, a *Action) {
	if !a.Placement.valid() {
		ps.add(id, "placement", "unknown placement %q", a.Placement)
		return
	}
	if a.Placement == PlacementMoveFolder {
		if msg := folderProblem(a.Folder); msg != "" {
			ps.add(id, "folder", "%s", msg)
		}
	}
	if a.Category != "" {
		switch {
		case strings.TrimSpace(a.Category) != a.Category:
			ps.add(id, "category", "has leading or trailing spaces")
		case strings.ContainsRune(a.Category, ','):
			ps.add(id, "category", "may not contain commas")
		case strings.HasPrefix(strings.ToLower(a.Category), strings.ToLower(ReservedCategoryPrefix)):
			ps.add(id, "category", "may not start with the reserved prefix %q", ReservedCategoryPrefix)
		default:
			checkLine(ps, id, "category", a.Category, MaxFolderRunes, false)
		}
	}
	if a.ContinueNext && a.Placement != PlacementNone {
		ps.add(id, "continue_next", "is only allowed when placement is none; placements are terminal")
	}
	if a.TrackThread && a.Placement == PlacementNone {
		ps.add(id, "track_thread", "needs a placement to follow")
	}
}

var reservedFolderNames = map[string]bool{
	"inbox": true, "deleted items": true, "deleteditems": true,
}

// SplitFolderPath validates a slash-separated folder path against length,
// depth, control-character, and segment rules before any Graph calls run.
func SplitFolderPath(folder string) ([]string, error) {
	switch {
	case strings.TrimSpace(folder) == "":
		return nil, errors.New("folder name is required")
	case utf8.RuneCountInString(folder) > MaxFolderRunes:
		return nil, fmt.Errorf("is longer than %d characters", MaxFolderRunes)
	case hasControl(folder, false):
		return nil, errors.New("contains control characters")
	}
	segments := strings.Split(folder, "/")
	if len(segments) > MaxFolderDepth {
		return nil, fmt.Errorf("cannot have more than %d nested segments", MaxFolderDepth)
	}
	for _, seg := range segments {
		if strings.TrimSpace(seg) != seg || seg == "" || seg == "." || seg == ".." || strings.ContainsRune(seg, '\\') {
			return nil, errors.New("each /-separated folder segment must be non-empty without surrounding spaces")
		}
	}
	return segments, nil
}

func folderProblem(folder string) string {
	if strings.TrimSpace(folder) == "" {
		return "move_folder needs a folder name"
	}
	segments, err := SplitFolderPath(folder)
	if err != nil {
		return err.Error()
	}
	if reservedFolderNames[strings.ToLower(segments[0])] {
		return fmt.Sprintf("cannot target %q; use the keep_inbox or delete placement", segments[0])
	}
	return ""
}

type pathStats struct {
	deciders     int
	integrations int
	hasPlacement bool
}

func validatePaths(ps *problems, w *Workflow, id NodeID, depth, deciders, integrations int, insideAnd bool) pathStats {
	n := w.Nodes[id]
	if n == nil {
		return pathStats{}
	}
	depth++
	if depth == MaxDepth+1 {
		ps.add(id, "", "path is deeper than %d steps", MaxDepth)
	}
	if n.Type == TypeAnd {
		if insideAnd {
			ps.add(id, "", "nested And node is not allowed inside another And node")
		}
		var sumDeciders, sumIntegrations, placementLanes int
		for _, b := range n.Branches() {
			if b.Next == "" {
				continue
			}
			st := validatePaths(ps, w, b.Next, depth, 0, 0, true)
			sumDeciders += st.deciders
			sumIntegrations += st.integrations
			if st.hasPlacement {
				placementLanes++
			}
		}
		if placementLanes > 1 {
			ps.add(id, "branches", "at most one lane of an And node may reach a placement")
		}
		if !insideAnd && deciders+sumDeciders > MaxDecidersPerPath {
			ps.add(id, "", "path has more than %d AI steps", MaxDecidersPerPath)
		}
		if !insideAnd && integrations+sumIntegrations > MaxIntegrationsPerPath {
			ps.add(id, "", "path has more than %d integration steps", MaxIntegrationsPerPath)
		}
		return pathStats{
			deciders:     sumDeciders,
			integrations: sumIntegrations,
			hasPlacement: placementLanes > 0,
		}
	}

	selfDecider := 0
	if n.Type == TypeDecider {
		selfDecider = 1
		deciders++
		if !insideAnd && deciders == MaxDecidersPerPath+1 {
			ps.add(id, "", "path has more than %d AI steps", MaxDecidersPerPath)
		}
	}
	selfIntegration := 0
	if n.Type == TypeIntegration {
		selfIntegration = 1
		integrations++
		if !insideAnd && integrations == MaxIntegrationsPerPath+1 {
			ps.add(id, "", "path has more than %d integration steps", MaxIntegrationsPerPath)
		}
	}
	selfPlacement := (n.Type == TypeAction && n.Action != nil && n.Action.Placement != PlacementNone) ||
		(n.Type == TypeRule && n.Rule != nil && n.Rule.Field == FieldKnownThread && n.Rule.YesNextID == "")

	var maxDeciders, maxIntegrations int
	anyPlacement := false
	for _, b := range n.Branches() {
		if b.Next == "" {
			continue
		}
		st := validatePaths(ps, w, b.Next, depth, deciders, integrations, insideAnd)
		maxDeciders = max(maxDeciders, st.deciders)
		maxIntegrations = max(maxIntegrations, st.integrations)
		if st.hasPlacement {
			anyPlacement = true
		}
	}
	return pathStats{
		deciders:     selfDecider + maxDeciders,
		integrations: selfIntegration + maxIntegrations,
		hasPlacement: selfPlacement || anyPlacement,
	}
}

func checkLine(ps *problems, id NodeID, field, s string, limit int, required bool) {
	switch {
	case required && strings.TrimSpace(s) == "":
		ps.add(id, field, "is required")
	case utf8.RuneCountInString(s) > limit:
		ps.add(id, field, "is longer than %d characters", limit)
	case hasControl(s, false):
		ps.add(id, field, "contains control characters")
	}
}

func checkText(ps *problems, id NodeID, field, s string, required bool) {
	switch {
	case required && strings.TrimSpace(s) == "":
		ps.add(id, field, "is required")
	case utf8.RuneCountInString(s) > MaxTextRunes:
		ps.add(id, field, "is longer than %d characters", MaxTextRunes)
	case hasControl(s, true):
		ps.add(id, field, "contains control characters")
	}
}

func hasControl(s string, allowWhitespace bool) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if allowWhitespace && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validID(s string) bool {
	return len(s) > 0 && len(s) <= MaxIDLen && idPattern.MatchString(s)
}

// WarningKind identifies the category of a non-blocking publish notice.
type WarningKind string

const (
	WarnAIDelete      WarningKind = "ai_delete"
	WarnAIIntegration WarningKind = "ai_integration"
	WarnIncludeBody   WarningKind = "include_body"
)

// Warning is a non-blocking publish notice.
type Warning struct {
	Kind            WarningKind
	NodeID          NodeID
	NodeTitle       string
	SourceNodeID    NodeID
	SourceNodeTitle string
	Message         string
}

func nodeDisplayTitle(n *Node, fallback NodeID) string {
	if n != nil {
		if title := strings.TrimSpace(n.Title); title != "" {
			return title
		}
	}
	return string(fallback)
}

// PublishWarnings lists risky-but-valid shapes the publish screen asks the
// user to confirm: delete actions or integrations reachable through an AI step,
// and reachable integrations that set include_body. Call it on a workflow that
// passed Validate.
func PublishWarnings(w *Workflow) []Warning {
	var out []Warning
	if w == nil || w.RootID == "" || w.Nodes[w.RootID] == nil {
		return nil
	}
	var walk func(id NodeID, viaDecider NodeID, depth int)
	walk = func(id NodeID, viaDecider NodeID, depth int) {
		n := w.Nodes[id]
		if n == nil || depth > MaxNodes {
			return
		}
		if n.Type == TypeDecider && viaDecider == "" {
			viaDecider = id
		}
		if n.Type == TypeAction && n.Action.Placement == PlacementDelete && viaDecider != "" {
			sourceTitle := nodeDisplayTitle(w.Nodes[viaDecider], viaDecider)
			targetTitle := nodeDisplayTitle(n, id)
			out = append(out, Warning{
				Kind:            WarnAIDelete,
				NodeID:          id,
				NodeTitle:       targetTitle,
				SourceNodeID:    viaDecider,
				SourceNodeTitle: sourceTitle,
				Message:         fmt.Sprintf("AI step %q can send mail to Deleted Items through %q", sourceTitle, targetTitle),
			})
		}
		if n.Type == TypeIntegration && n.Integration != nil {
			targetTitle := nodeDisplayTitle(n, id)
			if viaDecider != "" {
				sourceTitle := nodeDisplayTitle(w.Nodes[viaDecider], viaDecider)
				out = append(out, Warning{
					Kind:            WarnAIIntegration,
					NodeID:          id,
					NodeTitle:       targetTitle,
					SourceNodeID:    viaDecider,
					SourceNodeTitle: sourceTitle,
					Message:         fmt.Sprintf("AI step %q can trigger integration %q", sourceTitle, targetTitle),
				})
			}
			if n.Integration.IncludeBody {
				out = append(out, Warning{
					Kind:      WarnIncludeBody,
					NodeID:    id,
					NodeTitle: targetTitle,
					Message:   fmt.Sprintf("Integration %q sets include_body and sends the email body externally", targetTitle),
				})
			}
		}
		for _, b := range n.Branches() {
			if b.Next != "" {
				walk(b.Next, viaDecider, depth+1)
			}
		}
	}
	walk(w.RootID, "", 0)
	return out
}

func sortedIDs(w *Workflow) []NodeID {
	ids := make([]NodeID, 0, len(w.Nodes))
	for id := range w.Nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
