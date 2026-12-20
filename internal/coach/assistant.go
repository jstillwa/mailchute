package coach

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	AssistantStatusClarification = "needs_clarification"
	AssistantStatusReady         = "ready"
	maxAssistantQuestions        = 3
	maxAssistantQuickReplies     = 4
	maxAssistantReplyRunes       = 1200
	assistantMaxTokens           = 2048
	maxAssistantGALUsers         = 50
	maxAssistantGALDepts         = 100
	maxAssistantGALGroups        = 100
	maxAssistantHistoryTurns     = 12
	maxAssistantPromptBytes      = 64 << 10 // 64 KiB
)

// AssistantTurn is one message in a Rule Assistant conversation.
type AssistantTurn struct {
	Role    string `json:"role"` // "user" or "assistant"
	Content string `json:"content"`
}

// AssistantQuestion is one clarifying question with clickable quick-reply chips.
type AssistantQuestion struct {
	ID           string   `json:"id"`
	Prompt       string   `json:"prompt"`
	QuickReplies []string `json:"quick_replies,omitempty"`
}

// AssistantSubtree is a validated workflow subtree proposal ready to splice into Draft IR.
type AssistantSubtree struct {
	Mode           string                 `json:"mode"` // "top", "insert_before", "open_lane", "replace"
	TargetNodeID   ir.NodeID              `json:"target_node_id,omitempty"`
	TargetBranchID string                 `json:"target_branch_id,omitempty"`
	SubRootID      ir.NodeID              `json:"sub_root_id"`
	Nodes          map[ir.NodeID]*ir.Node `json:"nodes"`
	Summary        string                 `json:"summary"`
}

// AssistantResponse is the structured Rule Assistant turn response.
type AssistantResponse struct {
	Status    string              `json:"status"` // "needs_clarification" or "ready"
	Reply     string              `json:"reply"`
	Questions []AssistantQuestion `json:"questions,omitempty"`
	Proposal  *AssistantSubtree   `json:"proposal,omitempty"`
}

// AssistantState is the server-persisted per-user assistant session on workflow_drafts.
type AssistantState struct {
	Turns         []AssistantTurn     `json:"turns"`
	LastQuestions []AssistantQuestion `json:"last_questions,omitempty"`
	LastProposal  *AssistantSubtree   `json:"last_proposal,omitempty"`
}

// AssistantRequest carries the user's draft topology, cached GAL summary, and conversation.
type AssistantRequest struct {
	Workflow   *ir.Workflow
	GALSummary db.GALSummary
	History    []AssistantTurn
	Message    string
}

var assistantSystemPrompt = buildAssistantSystemPrompt()

func buildAssistantSystemPrompt() string {
	allFields := make([]string, 0, len(ir.RuleFields))
	valueFields := make([]string, 0, len(ir.RuleFields))
	flagFields := make([]string, 0, len(ir.RuleFields))
	for _, f := range ir.RuleFields {
		s := string(f)
		allFields = append(allFields, s)
		if f.TakesValue() {
			valueFields = append(valueFields, s)
		} else {
			flagFields = append(flagFields, s)
		}
	}
	return fmt.Sprintf(`You are a plain-English Email Rule Assistant for Mailchute M365 Mail Sorter.
You receive:
1) The user's current Draft workflow summary and open lanes.
2) The organization's Global Address List (people, departments, groups).
3) Conversation history and the user's latest message.

Rules:
- Use field "from_group" with value "dept:<Exact Department Name>" or "group:<entra_id>" when referencing a team, department, or group from the GAL. Never invent a department or group ID not present in the GAL.
- Use field "from" with comma-separated email addresses when referencing multiple specific people.
- Valid rule fields (%d total):
  * Value-taking fields (require non-empty value): %s. ("age_days" must be a whole number 0..%d; "subject_regex" must be a valid non-empty regex <= %d chars that does not match empty string.)
  * Flag fields (take no value; set "value":""): %s.
- Use valid ir.Node JSON shapes and validator bounds:
  * rule: {"id":"...","type":"rule","title":"...","field":"%s","value":"...","yes_next_id":...,"no_next_id":...}
  * decider (yesno): {"id":"...","type":"decider","mode":"yesno","title":"...","question":"...","yes_criteria":"...","no_criteria":"...","threshold":55,"yes_next_id":...,"no_next_id":...} (threshold must be %d..%d)
  * decider (scale): {"id":"...","type":"decider","mode":"scale","title":"...","question":"...","levels":[...],"split_at":3,"high_label":"...","low_label":"...","high_next_id":...,"low_next_id":...} (levels must have %d..%d non-empty entries; split_at must be 2..len(levels))
  * decider (choice): {"id":"...","type":"decider","mode":"choice","title":"...","caution":"balanced","buckets":[{"id":"...","name":"...","description":"...","example":"...","not_here":"...","next_id":...}],"other_next_id":...} (caution: cautious|balanced|assertive; buckets must have %d..%d items with unique IDs != "other" and unique names; other_next_id must be non-null except on the root of "top"/"insert_before")
  * action: {"id":"...","type":"action","title":"...","placement":"move_folder|keep_inbox|archive|delete|none","folder":"...","category":"...","mark_read":false,"flag":false,"track_thread":false,"continue_next":false,"next_id":null}
- Placement modes for proposal.mode:
  * "top": splices your new subtree before the existing workflow root. IMPORTANT: leave the fallback lane (no_next_id on rule/yesno, other_next_id on choice, low_next_id on scale) as null — the server automatically attaches the existing workflow there! Never include existing workflow nodes in proposal.nodes and never put a placeholder Keep-in-Inbox action on the fallback lane.
  * "insert_before": splices your new subtree immediately before an existing node (set target_node_id to that existing node's ID) and leaves the fallback lane as null so the server attaches target_node_id there automatically! Use this when the user asks to place a rule "after X, before Y".
  * "open_lane": attaches your new subtree onto an existing empty lane (set target_node_id and target_branch_id from open_lanes).
  * "replace": replaces the entire Draft workflow.
- If the request is ambiguous (e.g. unclear how to define "important", or unclear where to splice), respond with status="needs_clarification" and 1-3 short questions with quick_replies.
- Otherwise respond with status="ready" and a valid proposal subtree.

Respond with STRICT JSON ONLY matching:
{
  "status": "needs_clarification" | "ready",
  "reply": "short plain-English explanation",
  "questions": [{"id":"q1","prompt":"...","quick_replies":["..."]}],
  "proposal": {"mode":"top|insert_before|open_lane|replace","target_node_id":"","target_branch_id":"","sub_root_id":"...","nodes":{...},"summary":"..."}
}`,
		len(ir.RuleFields),
		strings.Join(valueFields, ", "),
		ir.MaxAgeDays,
		ir.MaxRegexRunes,
		strings.Join(flagFields, ", "),
		strings.Join(allFields, "|"),
		ir.MinThreshold, ir.MaxThreshold,
		ir.MinScaleLevels, ir.MaxScaleLevels,
		ir.MinBuckets, ir.MaxBuckets,
	)
}

// BuildRuleTurn evaluates one conversational Rule Assistant turn via Bifrost,
// validating any proposed subtree against ir.Validate and the cached GAL summary.
func (b *Bifrost) BuildRuleTurn(ctx context.Context, userID string, req AssistantRequest) (*AssistantResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := b.flight.acquire(userID)
	if err != nil {
		return nil, err
	}
	defer release()

	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		return nil, fmt.Errorf("%w: message is required", ErrBadProposal)
	}

	userPrompt, err := buildAssistantUserPrompt(req)
	if err != nil {
		return nil, err
	}

	content, err := b.callChatCompletionsWithMaxTokens(ctx, assistantSystemPrompt, userPrompt, assistantMaxTokens)
	if err != nil {
		return nil, err
	}

	var resp AssistantResponse
	if err := decodeStrictJSON([]byte(content), &resp); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadProposal, err)
	}

	if err := validateAssistantResponse(req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func buildAssistantUserPrompt(req AssistantRequest) (string, error) {
	type openLaneInfo struct {
		ParentID    ir.NodeID `json:"parent_id"`
		ParentTitle string    `json:"parent_title"`
		BranchID    string    `json:"branch_id"`
		BranchLabel string    `json:"branch_label"`
	}

	var openLanes []openLaneInfo
	var wfJSON string
	if req.Workflow != nil {
		if raw, err := ir.Marshal(scrubWorkflowForCoach(req.Workflow)); err == nil {
			wfJSON = string(raw)
		}
		for _, n := range req.Workflow.Nodes {
			if n == nil {
				continue
			}
			for _, br := range n.Branches() {
				if br.Next == "" {
					openLanes = append(openLanes, openLaneInfo{
						ParentID:    n.ID,
						ParentTitle: n.Title,
						BranchID:    br.ID,
						BranchLabel: br.Label,
					})
				}
			}
		}
		sort.Slice(openLanes, func(i, j int) bool {
			if openLanes[i].ParentID != openLanes[j].ParentID {
				return openLanes[i].ParentID < openLanes[j].ParentID
			}
			return openLanes[i].BranchID < openLanes[j].BranchID
		})
	}

	history := req.History
	if len(history) > maxAssistantHistoryTurns {
		history = history[len(history)-maxAssistantHistoryTurns:]
	}

	latestMsg := strings.TrimSpace(req.Message)
	lowerMsg := strings.ToLower(latestMsg)
	msgKWs := extractAssistantKeywords(lowerMsg)
	var histText strings.Builder
	for _, h := range history {
		if h.Role == "user" {
			histText.WriteByte(' ')
			histText.WriteString(h.Content)
		}
	}
	histKWs := extractAssistantKeywords(strings.ToLower(histText.String()))

	depts := selectAssistantGALDepts(req.GALSummary.Departments, lowerMsg, msgKWs, histKWs, maxAssistantGALDepts)
	groups := selectAssistantGALGroups(req.GALSummary.Groups, lowerMsg, msgKWs, histKWs, maxAssistantGALGroups)
	users := selectAssistantGALUsers(req.GALSummary.Users, lowerMsg, msgKWs, histKWs, maxAssistantGALUsers)

	var galBuf strings.Builder
	galBuf.WriteString("Departments:\n")
	for _, d := range depts {
		fmt.Fprintf(&galBuf, "- %s (%d people)\n", d.Name, d.MemberCount)
	}
	if omitted := len(req.GALSummary.Departments) - len(depts); omitted > 0 {
		fmt.Fprintf(&galBuf, "... (%d more departments omitted)\n", omitted)
	}
	galBuf.WriteString("Groups:\n")
	for _, g := range groups {
		fmt.Fprintf(&galBuf, "- id=%s name=%s (%d members)\n", g.EntraID, g.DisplayName, g.MemberCount)
	}
	if omitted := len(req.GALSummary.Groups) - len(groups); omitted > 0 {
		fmt.Fprintf(&galBuf, "... (%d more groups omitted)\n", omitted)
	}
	galBuf.WriteString("People:\n")
	for _, u := range users {
		parts := []string{fmt.Sprintf("- %s <%s>", u.DisplayName, u.Email)}
		if d := strings.TrimSpace(u.Department); d != "" {
			parts = append(parts, "Dept: "+d)
		}
		if t := strings.TrimSpace(u.JobTitle); t != "" {
			parts = append(parts, "Title: "+t)
		}
		if c := strings.TrimSpace(u.Country); c != "" {
			parts = append(parts, "Country: "+c)
		}
		galBuf.WriteString(strings.Join(parts, " | "))
		galBuf.WriteByte('\n')
	}
	if omitted := len(req.GALSummary.Users) - len(users); omitted > 0 {
		fmt.Fprintf(&galBuf, "... (%d more people omitted)\n", omitted)
	}

	payload := struct {
		DraftWorkflowJSON string          `json:"draft_workflow_json"`
		OpenLanes         []openLaneInfo  `json:"open_lanes,omitempty"`
		GALRoster         string          `json:"gal_roster"`
		History           []AssistantTurn `json:"history,omitempty"`
		LatestMessage     string          `json:"latest_message"`
	}{
		DraftWorkflowJSON: wfJSON,
		OpenLanes:         openLanes,
		GALRoster:         galBuf.String(),
		History:           history,
		LatestMessage:     latestMsg,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("coach: marshal assistant prompt: %w", err)
	}
	if len(b) > maxAssistantPromptBytes {
		return "", fmt.Errorf("%w: %d bytes exceeds %d-byte limit", ErrPromptTooLarge, len(b), maxAssistantPromptBytes)
	}
	return string(b), nil
}

var assistantStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "from": true, "with": true, "that": true,
	"this": true, "into": true, "email": true, "emails": true, "mail": true, "rule": true,
	"keep": true, "move": true, "send": true, "inbox": true, "folder": true, "all": true,
	"any": true, "are": true, "our": true, "to": true, "in": true, "of": true, "is": true,
	"on": true, "at": true, "me": true, "my": true, "an": true, "by": true, "as": true,
	"it": true, "be": true, "we": true, "do": true, "so": true, "if": true, "or": true,
}

func extractAssistantKeywords(lowerText string) []string {
	if lowerText == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if len([]rune(tok)) < 2 || assistantStopWords[tok] {
			return
		}
		if _, dup := seen[tok]; !dup {
			seen[tok] = struct{}{}
			out = append(out, tok)
		}
	}
	for _, r := range lowerText {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func scoreTextKeywords(fields []string, lowerMsg string, msgKWs, histKWs []string) int {
	score := 0
	for i, raw := range fields {
		low := strings.ToLower(strings.TrimSpace(raw))
		if low == "" {
			continue
		}
		if len(low) >= 3 && strings.Contains(lowerMsg, low) {
			if i <= 1 {
				score += 100
			} else {
				score += 40
			}
		}
		for _, kw := range msgKWs {
			if strings.Contains(low, kw) {
				if i <= 1 {
					score += 20
				} else {
					score += 10
				}
			}
		}
		for _, kw := range histKWs {
			if strings.Contains(low, kw) {
				score += 3
			}
		}
	}
	return score
}

func selectAssistantGALDepts(depts []db.GALDepartment, lowerMsg string, msgKWs, histKWs []string, capN int) []db.GALDepartment {
	if len(depts) <= capN {
		return depts
	}
	type scored struct {
		dept  db.GALDepartment
		score int
	}
	items := make([]scored, len(depts))
	for i, d := range depts {
		items[i] = scored{dept: d, score: scoreTextKeywords([]string{d.Name}, lowerMsg, msgKWs, histKWs)}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].score > items[j].score })
	out := make([]db.GALDepartment, capN)
	for i := 0; i < capN; i++ {
		out[i] = items[i].dept
	}
	return out
}

func selectAssistantGALGroups(groups []db.GALGroup, lowerMsg string, msgKWs, histKWs []string, capN int) []db.GALGroup {
	if len(groups) <= capN {
		return groups
	}
	type scored struct {
		group db.GALGroup
		score int
	}
	items := make([]scored, len(groups))
	for i, g := range groups {
		items[i] = scored{group: g, score: scoreTextKeywords([]string{g.DisplayName, g.EntraID}, lowerMsg, msgKWs, histKWs)}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].score > items[j].score })
	out := make([]db.GALGroup, capN)
	for i := 0; i < capN; i++ {
		out[i] = items[i].group
	}
	return out
}

func selectAssistantGALUsers(users []db.GALUser, lowerMsg string, msgKWs, histKWs []string, capN int) []db.GALUser {
	if len(users) <= capN {
		return users
	}
	type scored struct {
		user  db.GALUser
		score int
	}
	items := make([]scored, len(users))
	for i, u := range users {
		items[i] = scored{
			user:  u,
			score: scoreTextKeywords([]string{u.Email, u.DisplayName, u.Department, u.JobTitle, u.Country}, lowerMsg, msgKWs, histKWs),
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].score > items[j].score })
	out := make([]db.GALUser, capN)
	for i := 0; i < capN; i++ {
		out[i] = items[i].user
	}
	return out
}

func validateAssistantResponse(req AssistantRequest, resp *AssistantResponse) error {
	if resp == nil {
		return fmt.Errorf("%w: nil assistant response", ErrBadProposal)
	}
	resp.Reply = sanitizeSingleLine(resp.Reply, maxAssistantReplyRunes)

	switch resp.Status {
	case AssistantStatusClarification:
		resp.Proposal = nil
		if len(resp.Questions) == 0 || len(resp.Questions) > maxAssistantQuestions {
			return fmt.Errorf("%w: needs_clarification requires 1-%d questions", ErrBadProposal, maxAssistantQuestions)
		}
		for i := range resp.Questions {
			q := &resp.Questions[i]
			q.ID = sanitizeIdentifier(q.ID)
			if q.ID == "" {
				q.ID = fmt.Sprintf("q%d", i+1)
			}
			q.Prompt = sanitizeSingleLine(q.Prompt, MaxNoteRunes)
			if q.Prompt == "" {
				return fmt.Errorf("%w: empty question prompt", ErrBadProposal)
			}
			if len(q.QuickReplies) > maxAssistantQuickReplies {
				q.QuickReplies = q.QuickReplies[:maxAssistantQuickReplies]
			}
			for j := range q.QuickReplies {
				q.QuickReplies[j] = sanitizeSingleLine(q.QuickReplies[j], 120)
			}
		}
		return nil

	case AssistantStatusReady:
		resp.Questions = nil
		p := resp.Proposal
		if p == nil || p.SubRootID == "" || len(p.Nodes) == 0 {
			return fmt.Errorf("%w: ready status requires a non-empty subtree proposal", ErrBadProposal)
		}
		p.Summary = sanitizeSingleLine(p.Summary, MaxNoteRunes)

		// Verify every from_group ref in proposed nodes exists in the cached GAL summary.
		knownDepts := make(map[string]bool, len(req.GALSummary.Departments))
		for _, d := range req.GALSummary.Departments {
			knownDepts[strings.ToLower(strings.TrimSpace(d.Name))] = true
		}
		knownGroups := make(map[string]bool, len(req.GALSummary.Groups))
		for _, g := range req.GALSummary.Groups {
			knownGroups[strings.ToLower(strings.TrimSpace(g.EntraID))] = true
		}
		for _, n := range p.Nodes {
			if n == nil {
				continue
			}
			if n.Type == ir.TypeIntegration {
				return fmt.Errorf("%w: integration nodes are not allowed in assistant proposals", ErrBadProposal)
			}
			if n.Type != ir.TypeRule || n.Rule == nil || n.Rule.Field != ir.FieldFromGroup {
				continue
			}
			val := strings.TrimSpace(n.Rule.Value)
			low := strings.ToLower(val)
			switch {
			case strings.HasPrefix(low, "dept:"):
				name := strings.ToLower(strings.TrimSpace(val[len("dept:"):]))
				if !knownDepts[name] {
					return fmt.Errorf("%w: unknown GAL department %q", ErrBadProposal, sanitizeIdentifier(val))
				}
			case strings.HasPrefix(low, "group:"):
				gid := strings.ToLower(strings.TrimSpace(val[len("group:"):]))
				if !knownGroups[gid] {
					return fmt.Errorf("%w: unknown GAL group %q", ErrBadProposal, sanitizeIdentifier(val))
				}
			default:
				return fmt.Errorf("%w: invalid from_group prefix", ErrBadProposal)
			}
		}

		// Verify the subtree splices and passes ir.Validate cleanly.
		if _, err := ir.SpliceSubtree(req.Workflow, p.Mode, p.TargetNodeID, p.TargetBranchID, p.SubRootID, p.Nodes); err != nil {
			return fmt.Errorf("%w: %v", ErrBadProposal, err)
		}
		return nil

	default:
		return fmt.Errorf("%w: unknown assistant status %q", ErrBadProposal, sanitizeIdentifier(resp.Status))
	}
}
