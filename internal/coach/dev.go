//go:build devmode

package coach

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/ir"
)

// DevCoach is a deterministic offline port of mocks/shared/tree-engine.js
// compiled only under -tags devmode so DEV_MODE=1 works with zero network.
type DevCoach struct {
	flight userFlight
}

var _ Coach = (*DevCoach)(nil)

// NewDevCoach returns the offline devmode coach.
func NewDevCoach() *DevCoach {
	return &DevCoach{flight: newUserFlight()}
}

// ImproveNode deterministically applies Jev/Decisions best-practice wording
// improvements offline and validates the resulting workflow with ir.Validate.
func (c *DevCoach) ImproveNode(ctx context.Context, userID string, wf *ir.Workflow, nodeID ir.NodeID) (Proposal, error) {
	if err := ctx.Err(); err != nil {
		return Proposal{}, err
	}
	release, err := c.flight.acquire(userID)
	if err != nil {
		return Proposal{}, err
	}
	defer release()

	orig, err := validateImproveTarget(wf, nodeID)
	if err != nil {
		return Proposal{}, err
	}

	after := orig.Clone()
	var notes []string

	switch after.Decider.Mode {
	case ir.ModeChoice:
		notes = improveChoiceDecider(after.Decider)
	case ir.ModeYesNo:
		notes = improveYesNoDecider(after.Decider)
	case ir.ModeScale:
		notes = improveScaleDecider(after.Decider)
	}

	return buildAndValidateProposal(wf, orig, after, notes)
}

func improveChoiceDecider(d *ir.Decider) []string {
	var notes []string
	buckets := d.Buckets
	for i := range buckets {
		b := &buckets[i]
		nameLower := strings.ToLower(b.Name)
		desc := strings.TrimSpace(b.Description)
		if len(desc) < 36 {
			switch {
			case containsAny(nameLower, "travel", "flight", "trip", "hotel"):
				b.Description = "Flight confirmations, boarding passes, hotel bookings, car rentals, and trip itineraries."
			case containsAny(nameLower, "receipt", "bill", "invoice", "purchas", "order"):
				b.Description = "Completed orders, paid invoices, receipts, monthly statements, and shipping confirmations."
			case containsAny(nameLower, "quote", "estimat", "proposal"):
				b.Description = "Pre-purchase vendor price quotes, hardware estimates, and renewal proposals before buying."
			case containsAny(nameLower, "news", "digest", "read", "brief"):
				b.Description = "Subscribed weekly digests, industry briefings, articles, and curated reading."
			case containsAny(nameLower, "alert", "monitor", "incident", "outage", "pager", "security", "ops"):
				b.Description = "Automated system alerts, monitoring alarms, outage notices, and security warnings from infrastructure tools."
			case containsAny(nameLower, "support", "ticket", "help", "bug", "issue"):
				b.Description = "Customer or internal help-desk requests, bug reports, and support ticket updates requiring triage."
			case containsAny(nameLower, "hr", "recruit", "hiring", "candidat", "people", "benefit", "payroll"):
				b.Description = "Recruiting updates, interview schedules, onboarding checklists, benefits notices, and HR policy emails."
			case containsAny(nameLower, "legal", "contract", "nda", "compliance", "audit"):
				b.Description = "Contract redlines, NDA reviews, compliance questionnaires, and legal sign-off requests."
			default:
				prefix := ""
				if desc != "" {
					prefix = strings.TrimSuffix(desc, ".") + ": "
				}
				name := strings.TrimSpace(b.Name)
				b.Description = prefix + fmt.Sprintf("Direct messages, status updates, and requests about %s — look for %s-related subjects, senders, and details.", name, name)
			}
			notes = append(notes, fmt.Sprintf("Expanded %q into a concrete boundary description.", b.Name))
		}
		if strings.TrimSpace(b.Example) == "" {
			switch {
			case containsAny(nameLower, "travel", "flight", "trip", "hotel"):
				b.Example = "United Airlines confirmation UA 418 to Denver with boarding pass and hotel itinerary."
			case containsAny(nameLower, "receipt", "bill", "invoice", "purchas", "order"):
				b.Example = "Your Amazon Business order #114-8921 has shipped — paid receipt attached."
			case containsAny(nameLower, "quote", "estimat", "proposal"):
				b.Example = "CDW Quote #Q-44108 for 6 monitors — pricing valid 30 days."
			case containsAny(nameLower, "news", "digest", "read", "brief"):
				b.Example = "Subject: Morning Tech Briefing — Top 5 cloud security stories this week. Weekly roundup with curated links."
			case containsAny(nameLower, "alert", "monitor", "incident", "outage", "pager", "security", "ops"):
				b.Example = "Subject: [Alert] Prod API latency > 2s in us-east-1 — Automated check triggered at 09:14 UTC; inspect service dashboard."
			case containsAny(nameLower, "support", "ticket", "help", "bug", "issue"):
				b.Example = "Subject: Ticket #4821 — VPN login failing after password reset. Hi team, I cannot connect to the corporate VPN since this morning."
			case containsAny(nameLower, "hr", "recruit", "hiring", "candidat", "people", "benefit", "payroll"):
				b.Example = "Subject: Interview schedule for Senior Backend Engineer — Candidate resume and 2:00 PM panel invite enclosed."
			case containsAny(nameLower, "legal", "contract", "nda", "compliance", "audit"):
				b.Example = "Subject: MSA redlines for Acme Corp — Please review Section 7 liability cap changes before Friday's signature deadline."
			default:
				name := strings.TrimSpace(b.Name)
				b.Example = fmt.Sprintf("Subject: %s update — Q3 action items and next steps. Hi team, sharing the latest %s status and deliverables for review.", name, name)
			}
			notes = append(notes, fmt.Sprintf("Added a concrete example to %q (Jev's top accuracy lever).", b.Name))
		}
		if strings.TrimSpace(b.NotHere) == "" {
			var neighbors []string
			for _, other := range buckets {
				if other.ID != b.ID && strings.TrimSpace(other.Name) != "" {
					neighbors = append(neighbors, other.Name)
					if len(neighbors) == 2 {
						break
					}
				}
			}
			if len(neighbors) > 0 {
				b.NotHere = "Emails that belong in " + strings.Join(neighbors, " or ") + ", or direct urgent asks."
			} else {
				b.NotHere = "Urgent personal requests that belong in Inbox."
			}
			notes = append(notes, fmt.Sprintf("Added explicit \"Not this bucket\" contrast to %q.", b.Name))
		}
	}
	if len(notes) == 0 {
		notes = append(notes, fmt.Sprintf("Sharpened neighbor boundaries and ensured consistent concrete phrasing across all %d buckets.", len(buckets)))
		for i := range buckets {
			if buckets[i].NotHere != "" && !strings.Contains(buckets[i].NotHere, "belongs in") {
				buckets[i].NotHere = strings.TrimSuffix(buckets[i].NotHere, ".") + " (keep those out of " + buckets[i].Name + ")."
			}
		}
	}
	return notes
}

func improveYesNoDecider(d *ir.Decider) []string {
	var notes []string
	q := strings.TrimSpace(d.Question)
	if q != "" && !strings.HasSuffix(q, "?") {
		d.Question = "Does this email clearly show that " + lowerFirstASCII(q) + "?"
		notes = append(notes, "Rewrote statement as a direct literal Yes/No question.")
	} else if q == "" {
		d.Question = "Does this email require me personally to reply, approve, or pay?"
		notes = append(notes, "Wrote a clear, literal Yes/No question.")
	}
	if strings.TrimSpace(d.YesCriteria) == "" || len(d.YesCriteria) < 30 {
		d.YesCriteria = "The sender explicitly asks me to reply, approve, sign, pay, or fix something."
		notes = append(notes, "Defined a concrete Yes boundary.")
	}
	if strings.TrimSpace(d.NoCriteria) == "" || len(d.NoCriteria) < 30 {
		d.NoCriteria = "FYI updates, automated notices, or receipts where no personal action is needed."
		notes = append(notes, "Aligned the No boundary to remove ambiguity.")
	}
	if len(notes) == 0 {
		d.YesCriteria = strings.TrimSuffix(strings.TrimSpace(d.YesCriteria), ".") + " Direct personal ask only."
		notes = append(notes, "Tightened Yes/No boundary criteria against edge cases.")
	}
	return notes
}

func improveScaleDecider(d *ir.Decider) []string {
	q := strings.TrimSpace(d.Question)
	if q == "" {
		q = "How urgent is this email?"
	}
	if !strings.HasSuffix(q, "?") {
		q += "?"
	}
	d.Question = q

	n := len(d.Levels)
	if n < ir.MinScaleLevels || n > ir.MaxScaleLevels {
		n = 4
	}
	if n == 4 {
		d.Levels = []string{
			"1 · Routine FYI, digest, or newsletter with no deadline",
			"2 · Normal work message that can wait 1–3 business days",
			"3 · Time-sensitive ask, approval, or deadline due today",
			"4 · Active outage, declined payment, or urgent leadership escalation right now",
		}
		if d.SplitAt < 2 || d.SplitAt > len(d.Levels) {
			d.SplitAt = 3
		}
		return []string{"Made all 4 scale levels concrete, standalone, and non-overlapping."}
	}

	splitAt := d.SplitAt
	if splitAt < 2 || splitAt > n {
		splitAt = (n / 2) + 1
	}
	improved := make([]string, n)
	for i := 0; i < n; i++ {
		rank := i + 1
		core := stripLeadingScalePrefix(d.Levels[i])
		if idx := strings.Index(core, " — "); idx > 0 {
			core = strings.TrimSpace(core[:idx])
		}
		var band string
		switch {
		case rank == 1:
			band = "lowest priority: routine FYI, digest, or automated notice with no deadline"
		case rank == n:
			band = "highest priority: active outage, declined payment, or urgent escalation needing action right now"
		case rank < splitAt:
			band = "below split threshold: normal work message that can wait without immediate action"
		case rank == splitAt:
			band = "at split threshold: time-sensitive ask, approval, or deadline requiring prompt attention"
		default:
			band = "above split threshold: elevated priority issue requiring timely handling today"
		}
		var line string
		if core == "" {
			line = fmt.Sprintf("%d · %s", rank, upperFirstASCII(band))
		} else {
			line = fmt.Sprintf("%d · %s — %s", rank, core, band)
		}
		improved[i] = truncateRunes(line, ir.MaxTextRunes)
	}
	d.Levels = improved
	return []string{fmt.Sprintf("Made all %d scale levels concrete, standalone, and non-overlapping.", n)}
}

func stripLeadingScalePrefix(s string) string {
	trimmed := strings.TrimSpace(s)
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i == 0 {
		return trimmed
	}
	rest := strings.TrimSpace(trimmed[i:])
	for _, sep := range []string{"·", "-", "–", ":", "."} {
		if strings.HasPrefix(rest, sep) {
			return strings.TrimSpace(strings.TrimPrefix(rest, sep))
		}
	}
	return trimmed
}

// GenerateSampleDeck deterministically synthesizes up to 12 test emails
// covering reachable paths of wf offline.
func (c *DevCoach) GenerateSampleDeck(ctx context.Context, userID string, wf *ir.Workflow) ([]SampleEmail, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := c.flight.acquire(userID)
	if err != nil {
		return nil, err
	}
	defer release()

	if wf == nil {
		return nil, ErrInvalidWorkflow
	}
	if wf.RootID == "" || wf.Nodes[wf.RootID] == nil {
		return sanitizeSampleDeck([]SampleEmail{
			{
				ID:          "sample_default_1",
				FromName:    "Elena Park",
				FromEmail:   "elena@example.com",
				Subject:     "Can you review the Q3 budget before Friday?",
				Body:        "Hi, please review the sheet and reply with your sign-off.",
				PathLabel:   "Starter email",
				ExpectedBin: ir.BinInbox,
			},
			{
				ID:          "sample_default_2",
				FromName:    "United Airlines",
				FromEmail:   "confirm@united.com",
				Subject:     "Flight confirmation UA 418 to Denver — Boarding pass & hotel itinerary",
				Body:        "Your flight to Denver and hotel booking are confirmed. Check in online for your boarding pass.",
				PathLabel:   "Travel sample",
				ExpectedBin: ir.BinInbox,
			},
		}), nil
	}

	type pathStep struct {
		node   *ir.Node
		branch ir.Branch
	}

	var paths [][]pathStep
	var dfs func(nodeID ir.NodeID, acc []pathStep, visited map[ir.NodeID]bool, depth int)
	dfs = func(nodeID ir.NodeID, acc []pathStep, visited map[ir.NodeID]bool, depth int) {
		if len(paths) >= MaxSampleEmails || depth > ir.MaxDepth+2 {
			return
		}
		if nodeID == "" || wf.Nodes[nodeID] == nil {
			if len(acc) > 0 {
				cp := make([]pathStep, len(acc))
				copy(cp, acc)
				paths = append(paths, cp)
			}
			return
		}
		if visited[nodeID] {
			return
		}
		node := wf.Nodes[nodeID]
		branches := node.Branches()
		if len(branches) == 0 {
			cp := make([]pathStep, len(acc)+1)
			copy(cp, acc)
			cp[len(acc)] = pathStep{node: node, branch: ir.Branch{ID: "stop", Label: node.Title}}
			paths = append(paths, cp)
			return
		}
		visited[nodeID] = true
		for _, br := range branches {
			if len(paths) >= MaxSampleEmails {
				break
			}
			nextAcc := append(append([]pathStep(nil), acc...), pathStep{node: node, branch: br})
			dfs(br.Next, nextAcc, visited, depth+1)
		}
		delete(visited, nodeID)
	}

	dfs(wf.RootID, nil, make(map[ir.NodeID]bool), 0)
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: no reachable paths in workflow", ErrInvalidWorkflow)
	}

	emails := make([]SampleEmail, 0, len(paths))
	for i, p := range paths {
		fromName := "Alex Vendor"
		fromEmail := "notifications@vendor.example"
		senderPinned := false
		subject := "Update regarding your account"
		body := "Hello, here is a general update for your review."
		targetLabel := ir.BinInbox

		for _, st := range p {
			n := st.node
			br := st.branch
			switch n.Type {
			case ir.TypeRule:
				firstVal := strings.TrimSpace(strings.Split(n.Rule.Value, ",")[0])
				if br.ID == ir.BranchYes {
					switch n.Rule.Field {
					case ir.FieldFrom:
						if strings.Contains(firstVal, "@") {
							fromEmail = firstVal
						} else {
							dom := firstVal
							if dom == "" {
								dom = "example.com"
							}
							fromEmail = "leader@" + dom
						}
						local := strings.Split(fromEmail, "@")[0]
						fromName = upperFirstASCII(local)
						senderPinned = true
						subject = "Quick review on Q3 plan before 4pm?"
						body = "Hi, can you take a quick look at the slides and reply before 4pm today?"
					case ir.FieldDomain:
						dom := firstVal
						if dom == "" {
							dom = "github.com"
						}
						fromEmail = "alerts@" + dom
						fromName = dom
						senderPinned = true
						subject = "Automated update from " + dom
						body = "Routine status notification from " + fromEmail + "."
					case ir.FieldIsRSVP:
						if !senderPinned {
							fromName = "Maya Patel"
							fromEmail = "mpatel@example.com"
						}
						subject = "Accepted: Weekly Team Sync"
						body = "Maya Patel has accepted this meeting invitation for Tuesday at 10:00 AM."
					case ir.FieldHasUnsubscribe:
						if !senderPinned {
							fromName = "CloudScale Promo"
							fromEmail = "hello@cloudscale.example"
						}
						subject = "Special webinar invite for your team"
						body = "Join our free webinar next week. Unsubscribe anytime at the link below."
					default:
						label := firstVal
						if label == "" {
							label = "Alert"
						}
						if !senderPinned {
							fromName = "Billing & Alerts"
							fromEmail = "alerts@service.example"
						}
						subject = "Action Required: " + label
						body = "Important notice: " + label + ". Please check right away."
					}
				} else if !senderPinned {
					if n.Rule.Field == ir.FieldFrom && strings.EqualFold(fromEmail, firstVal) {
						fromEmail = "team@external.example"
						fromName = "External Sender"
					} else if n.Rule.Field == ir.FieldDomain && firstVal != "" && strings.HasSuffix(strings.ToLower(fromEmail), "@"+strings.ToLower(strings.TrimPrefix(firstVal, "@"))) {
						fromEmail = "team@external.example"
						fromName = "External Sender"
					}
				}

			case ir.TypeDecider:
				switch n.Decider.Mode {
				case ir.ModeChoice:
					if br.ID == ir.BranchOther {
						if !senderPinned {
							fromName = "Jordan Casey"
							fromEmail = "jordan@partner.example"
						}
						subject = "Checking in about next quarter's lab visit"
						body = "Hi, wanted to touch base about dates when you might be free next month."
					} else {
						for _, b := range n.Decider.Buckets {
							if b.ID == br.ID {
								nm := strings.TrimSpace(b.Name)
								if nm == "" {
									nm = "Bucket"
								}
								if !senderPinned {
									fromName = nm + " Sender"
									fromEmail = alphaNumLower(nm) + "@sender.example"
								}
								if strings.TrimSpace(b.Example) != "" {
									subject = truncateRunes(b.Example, 72)
								} else {
									subject = nm + " update"
								}
								body = strings.TrimSpace(b.Description + " " + b.Example)
								break
							}
						}
					}
				case ir.ModeYesNo:
					if br.ID == ir.BranchYes {
						subject = "Approval needed: " + subject
						body = body + " Please approve this purchase order and reply with your sign-off today."
					} else {
						subject = "Reference sheet: " + subject
						body = body + " Routine pricing sheet for reference only — no reply or approval needed."
					}
				case ir.ModeScale:
					if br.ID == ir.BranchHigh {
						if !senderPinned {
							fromName = "Operations Alert"
							fromEmail = "ops-alert@service.example"
						}
						subject = "Urgent: Production issue — deadline today"
						if lvCount := len(n.Decider.Levels); lvCount > 0 {
							body = n.Decider.Levels[lvCount-1]
						} else {
							body = "Urgent outage or declined payment needing action right now."
						}
					} else {
						if !senderPinned {
							fromName = "Office Info"
							fromEmail = "info@example.com"
						}
						subject = "Routine weekly update"
						if len(n.Decider.Levels) > 0 {
							body = n.Decider.Levels[0]
						} else {
							body = "Routine FYI that can wait."
						}
					}
				}

			case ir.TypeAction:
				if bin := n.Action.Bin(); bin != "" {
					targetLabel = bin
				}
			}
		}

		var trail []string
		for _, st := range p {
			if st.node.Type != ir.TypeAction && st.branch.Label != "" {
				trail = append(trail, st.branch.Label)
			}
		}
		pathLabel := strings.Join(trail, " → ")
		if pathLabel == "" {
			pathLabel = "Root"
		}

		emails = append(emails, SampleEmail{
			ID:          fmt.Sprintf("sample_%d", i+1),
			FromName:    fromName,
			FromEmail:   fromEmail,
			Subject:     subject,
			Body:        body,
			PathLabel:   pathLabel,
			ExpectedBin: targetLabel,
		})
	}

	return sanitizeSampleDeck(emails), nil
}

func containsAny(s string, substrs ...string) bool {
	for _, sub := range substrs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func lowerFirstASCII(s string) string {
	if s == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size <= 1 {
		return s
	}
	return string(unicode.ToLower(r)) + s[size:]
}

func upperFirstASCII(s string) string {
	if s == "" {
		return "User"
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size <= 1 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

func alphaNumLower(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if unicode.IsLetter(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	if b.Len() == 0 {
		return "bucket"
	}
	return b.String()
}

// BuildRuleTurn provides a deterministic multi-turn offline Rule Assistant in
// -tags devmode builds.
func (c *DevCoach) BuildRuleTurn(ctx context.Context, userID string, req AssistantRequest) (*AssistantResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := c.flight.acquire(userID)
	if err != nil {
		return nil, err
	}
	defer release()

	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		return nil, fmt.Errorf("%w: message is required", ErrBadProposal)
	}

	var combined strings.Builder
	userTurns := make([]string, 0, len(req.History)+1)
	for _, t := range req.History {
		if t.Role == "user" {
			userTurns = append(userTurns, t.Content)
			combined.WriteString(" ")
			combined.WriteString(t.Content)
		}
	}
	userTurns = append(userTurns, msg)
	combined.WriteString(" ")
	combined.WriteString(msg)
	allText := strings.ToLower(combined.String())

	// 1. Resolve target department, group, or people from the cached GAL summary.
	deptName, deptCount := matchGALDepartmentTurns(allText, userTurns, req.GALSummary.Departments)
	groupID, groupName, groupCount := matchGALGroup(allText, req.GALSummary.Groups)
	matchedEmails := matchGALPeople(allText, req.GALSummary.Users)

	// 2. Detect importance condition and placement intent.
	mentionsImportant := containsAny(allText, "important", "urgent", "priority", "critical")
	pickedYesNo := containsAny(allText, "yes/no", "yesno", "ai yes", "yes or no")
	pickedScale := containsAny(allText, "scale", "3+", "rating", "urgency 3")

	mode := ""
	switch {
	case containsAny(allText, "top of tree", "at top", "at the top", "insert at top", "first"):
		mode = "top"
	case containsAny(allText, "replace", "overwrite"):
		mode = "replace"
	case req.Workflow == nil || req.Workflow.RootID == "":
		mode = "replace"
	}

	var questions []AssistantQuestion
	if deptName == "" && groupID == "" && len(matchedEmails) == 0 {
		var deptOptions []string
		for _, d := range req.GALSummary.Departments {
			deptOptions = append(deptOptions, d.Name)
			if len(deptOptions) >= 3 {
				break
			}
		}
		questions = append(questions, AssistantQuestion{
			ID:           "q_sender",
			Prompt:       "Which person, department, or group from your directory should this rule match?",
			QuickReplies: deptOptions,
		})
	}
	if mentionsImportant && !pickedYesNo && !pickedScale {
		questions = append(questions, AssistantQuestion{
			ID:           "q_importance",
			Prompt:       "How should I judge whether an email is important?",
			QuickReplies: []string{"AI Yes/No check (Recommended)", "AI Urgency Scale (3+)"},
		})
	}
	if mode == "" {
		questions = append(questions, AssistantQuestion{
			ID:           "q_placement",
			Prompt:       "Where should this rule go in your sorting tree?",
			QuickReplies: []string{"At top of tree", "Replace current draft"},
		})
	}

	if len(questions) > 0 {
		var intro string
		switch {
		case deptName != "":
			intro = fmt.Sprintf("I found %s (%d people) in your directory.", deptName, deptCount)
		case groupID != "":
			intro = fmt.Sprintf("I found group %s (%d members) in your directory.", groupName, groupCount)
		case len(matchedEmails) > 0:
			intro = fmt.Sprintf("I found %d matching people (%s).", len(matchedEmails), strings.Join(matchedEmails, ", "))
		default:
			intro = "I can build that sorting rule with you."
		}
		resp := &AssistantResponse{
			Status:    AssistantStatusClarification,
			Reply:     intro + " A quick detail before I build it:",
			Questions: questions,
		}
		if err := validateAssistantResponse(req, resp); err != nil {
			return nil, err
		}
		return resp, nil
	}

	// Build the concrete branching subtree.
	nodes := make(map[ir.NodeID]*ir.Node)
	rootID := ir.NodeID("ast_sender")
	actID := ir.NodeID("ast_action")

	var ruleTitle, ruleValue string
	var ruleField ir.RuleField
	switch {
	case deptName != "":
		ruleField = ir.FieldFromGroup
		ruleValue = "dept:" + deptName
		ruleTitle = "From " + deptName
	case groupID != "":
		ruleField = ir.FieldFromGroup
		ruleValue = "group:" + groupID
		ruleTitle = "From " + groupName
	default:
		ruleField = ir.FieldFrom
		ruleValue = strings.Join(matchedEmails, ", ")
		ruleTitle = "From selected people"
	}

	placement := ir.PlacementKeepInbox
	actTitle := "Keep in Inbox + Flag"
	flag := true
	if containsAny(allText, "archive") {
		placement = ir.PlacementArchive
		actTitle = "Archive"
		flag = false
	}

	nodes[actID] = &ir.Node{
		ID:    actID,
		Type:  ir.TypeAction,
		Title: actTitle,
		Action: &ir.Action{
			Placement: placement,
			Flag:      flag,
		},
	}

	yesTarget := actID
	if mentionsImportant {
		decID := ir.NodeID("ast_important")
		yesTarget = decID
		if pickedScale {
			nodes[decID] = &ir.Node{
				ID:    decID,
				Type:  ir.TypeDecider,
				Title: "AI Urgency Rating",
				Decider: &ir.Decider{
					Mode:     ir.ModeScale,
					Question: "How urgent or important is this email?",
					Levels: []string{
						"1 · Routine FYI",
						"2 · Normal update",
						"3 · Important or time-sensitive",
						"4 · Urgent escalation right now",
					},
					SplitAt:    3,
					HighLabel:  "Important (3–4)",
					LowLabel:   "Normal (1–2)",
					HighNextID: actID,
				},
			}
		} else {
			nodes[decID] = &ir.Node{
				ID:    decID,
				Type:  ir.TypeDecider,
				Title: "Is it important?",
				Decider: &ir.Decider{
					Mode:        ir.ModeYesNo,
					Question:    "Is this email important or urgent for me to act on?",
					YesCriteria: "Requires my attention, approval, reply, or addresses a time-sensitive issue.",
					NoCriteria:  "Routine FYI, automated notice, or casual update needing no action.",
					Threshold:   55,
					YesNextID:   actID,
				},
			}
		}
	}

	nodes[rootID] = &ir.Node{
		ID:    rootID,
		Type:  ir.TypeRule,
		Title: ruleTitle,
		Rule: &ir.Rule{
			Field:     ruleField,
			Value:     ruleValue,
			YesNextID: yesTarget,
		},
	}

	resp := &AssistantResponse{
		Status: AssistantStatusReady,
		Reply:  fmt.Sprintf("Built a rule for %s (%s) ready to apply.", ruleTitle, mode),
		Proposal: &AssistantSubtree{
			Mode:      mode,
			SubRootID: rootID,
			Nodes:     nodes,
			Summary:   ruleTitle + " → " + actTitle,
		},
	}
	if err := validateAssistantResponse(req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func matchGALDepartment(allText string, depts []db.GALDepartment) (string, int) {
	return matchGALDepartmentTurns(allText, nil, depts)
}

func matchGALDepartmentTurns(allText string, userTurns []string, depts []db.GALDepartment) (string, int) {
	// Prefer exact longest department matches first; require either an explicit
	// quick-reply/segment match, uppercase acronym token, or contextual phrase
	// for 2-letter acronyms like "it" so common pronouns ("if it is important")
	// never shadow longer matches or trigger false positives.
	bestName, bestCount, bestLen := "", 0, 0
	for _, d := range depts {
		low := strings.ToLower(strings.TrimSpace(d.Name))
		if low == "" {
			continue
		}
		if len(low) <= 2 {
			if matchesShortDept(allText, userTurns, d.Name, low) {
				if len(low) > bestLen {
					bestName, bestCount, bestLen = d.Name, d.MemberCount, len(low)
				}
			}
			continue
		}
		if strings.Contains(allText, low) && len(low) > bestLen {
			bestName, bestCount, bestLen = d.Name, d.MemberCount, len(low)
		}
	}
	if bestName != "" {
		return bestName, bestCount
	}
	// Friendly team synonyms (iterated in sorted key order for determinism).
	synonyms := map[string]string{
		"software": "Software Engineering",
		"engineer": "Software Engineering",
		"clinical": "Clinical Ops",
		"finance":  "Finance",
		"leader":   "Leadership",
	}
	keys := make([]string, 0, len(synonyms))
	for kw := range synonyms {
		keys = append(keys, kw)
	}
	sort.Strings(keys)
	for _, kw := range keys {
		target := synonyms[kw]
		if strings.Contains(allText, kw) {
			for _, d := range depts {
				if strings.EqualFold(d.Name, target) {
					return d.Name, d.MemberCount
				}
			}
		}
	}
	return "", 0
}

func matchesShortDept(allText string, userTurns []string, rawName, low string) bool {
	// 1. Contextual phrases with word boundaries (handles end-of-string "from it").
	for _, phrase := range []string{
		low + " team",
		low + " department",
		low + " dept",
		"from " + low,
		"the " + low,
		"dept:" + low,
	} {
		if containsWordPhrase(allText, phrase) {
			return true
		}
	}

	// 2. Standalone quick-reply turn or comma/semicolon/newline-separated segment
	//    (e.g. "IT", "it", "HR, At top of tree", "At top of tree, QA").
	upper := strings.ToUpper(strings.TrimSpace(rawName))
	for _, turn := range userTurns {
		trimmed := strings.TrimSpace(turn)
		if strings.EqualFold(trimmed, low) {
			return true
		}
		for _, seg := range strings.FieldsFunc(trimmed, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n'
		}) {
			if strings.EqualFold(strings.TrimSpace(seg), low) {
				return true
			}
		}
		// 3. Explicit ALL-CAPS acronym token inside a mixed-case sentence
		//    (e.g. "Archive QA notifications"), while ignoring all-caps shouting.
		if upper != "" && hasLowerRune(trimmed) {
			for _, tok := range strings.FieldsFunc(trimmed, func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r)
			}) {
				if tok == upper {
					return true
				}
			}
		}
	}
	return false
}

func containsWordPhrase(text, phrase string) bool {
	if phrase == "" {
		return false
	}
	start := 0
	for {
		idx := strings.Index(text[start:], phrase)
		if idx < 0 {
			return false
		}
		abs := start + idx
		end := abs + len(phrase)
		leftOK := abs == 0
		if !leftOK {
			r, _ := utf8.DecodeLastRuneInString(text[:abs])
			leftOK = !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}
		rightOK := end == len(text)
		if !rightOK {
			r, _ := utf8.DecodeRuneInString(text[end:])
			rightOK = !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}
		if leftOK && rightOK {
			return true
		}
		start = abs + 1
	}
}

func hasLowerRune(s string) bool {
	for _, r := range s {
		if unicode.IsLower(r) {
			return true
		}
	}
	return false
}

func matchGALGroup(allText string, groups []db.GALGroup) (string, string, int) {
	for _, g := range groups {
		if strings.Contains(allText, strings.ToLower(g.DisplayName)) || strings.Contains(allText, strings.ToLower(g.EntraID)) {
			return g.EntraID, g.DisplayName, g.MemberCount
		}
	}
	return "", "", 0
}

func matchGALPeople(allText string, users []db.GALUser) []string {
	var out []string
	for _, u := range users {
		if strings.Contains(allText, strings.ToLower(u.Email)) ||
			(len(u.DisplayName) >= 3 && strings.Contains(allText, strings.ToLower(u.DisplayName))) {
			out = append(out, u.Email)
		}
	}
	return out
}
