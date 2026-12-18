package ir

import (
	"errors"
	"fmt"
)

// TemplateInfo describes a starter template for the template picker.
type TemplateInfo struct {
	ID      string
	Label   string
	Summary string
}

// ErrUnknownTemplate reports a template ID not in Templates().
var ErrUnknownTemplate = errors.New("ir: unknown template")

type starterTemplate struct {
	info  TemplateInfo
	build func() *Workflow
}

var templates = []starterTemplate{
	{TemplateInfo{"empty", "Start Empty", "Blank root node — add your first rule or AI step from scratch."}, emptyTemplate},
	{TemplateInfo{"boss_jev", "Boss + AI Branching Flow", "Boss check → Keep in Inbox, otherwise AI picks Receipts / Quotes / Newsletters / Other, with a nested approval check on Quotes."}, bossTemplate},
	{TemplateInfo{"urgency_scale", "Urgency Scale + Filing", "Uses AI Urgency Rating (1–4) first: High urgency gets flagged in Inbox; normal mail branches into AI folders."}, urgencyTemplate},
	{TemplateInfo{"it_ops", "IT Ops Branching Flow", "Urgent alerts & declined payments stay in Inbox → Calendar replies file without thread hijack → AI splits IT Helpdesk, Monitoring, Quotes, Receipts."}, itOpsTemplate},
}

// Templates lists the starter templates in picker order.
func Templates() []TemplateInfo {
	out := make([]TemplateInfo, len(templates))
	for i, t := range templates {
		out[i] = t.info
	}
	return out
}

// Template returns a fresh copy of the named starter workflow.
func Template(id string) (*Workflow, error) {
	for _, t := range templates {
		if t.info.ID == id {
			return t.build(), nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrUnknownTemplate, id)
}

func newWorkflow(root NodeID, nodes ...*Node) *Workflow {
	w := &Workflow{IRVersion: Version, RootID: root, Nodes: make(map[NodeID]*Node, len(nodes))}
	for _, n := range nodes {
		w.Nodes[n.ID] = n
	}
	return w
}

func ruleNode(id NodeID, title string, field RuleField, value string, yes, no NodeID) *Node {
	return &Node{ID: id, Type: TypeRule, Title: title, Rule: &Rule{Field: field, Value: value, YesNextID: yes, NoNextID: no}}
}

func actionNode(id NodeID, title string, a Action) *Node {
	return &Node{ID: id, Type: TypeAction, Title: title, Action: &a}
}

func deciderNode(id NodeID, title string, d Decider) *Node {
	return &Node{ID: id, Type: TypeDecider, Title: title, Decider: &d}
}

func keepInbox(category string, flag, track bool) Action {
	return Action{Placement: PlacementKeepInbox, Category: category, Flag: flag, TrackThread: track}
}

func moveTo(folder, category string, markRead, track bool) Action {
	return Action{Placement: PlacementMoveFolder, Folder: folder, Category: category, MarkRead: markRead, TrackThread: track}
}

func emptyTemplate() *Workflow {
	return newWorkflow("")
}

func bossTemplate() *Workflow {
	return newWorkflow("n_boss",
		ruleNode("n_boss", "Is this from my boss?", FieldFrom, "elena@example.com", "n_act_boss", "n_dec_main"),
		actionNode("n_act_boss", "Keep in Inbox + Flag", keepInbox("Leadership", true, true)),
		deciderNode("n_dec_main", "AI Sort into Buckets", Decider{
			Mode:    ModeChoice,
			Caution: CautionBalanced,
			Buckets: []Bucket{
				{
					ID: "b_receipts", Name: "Receipts & Bills",
					Description: "Completed orders, paid invoices, receipts, and shipping confirmations.",
					Example:     "Amazon Business order #114-8921 shipped — receipt attached.",
					NotHere:     "Pre-purchase price quotes or estimates.",
					NextID:      "n_act_receipts",
				},
				{
					ID: "b_quotes", Name: "Quotes & Estimates",
					Description: "Vendor pricing quotes, hardware estimates, and renewal proposals before buying.",
					Example:     "CDW Quote #Q-44108 for 6 monitors — valid 30 days.",
					NotHere:     "Final paid receipts or completed order invoices.",
					NextID:      "n_dec_approve",
				},
				{
					ID: "b_news", Name: "Newsletters",
					Description: "Weekly digests, industry articles, briefings, and subscribed updates.",
					Example:     "Morning Health Briefing: 5 biotech stories this week.",
					NotHere:     "Direct emails from coworkers or vendors.",
					NextID:      "n_act_news",
				},
			},
			OtherNextID: "n_act_other",
		}),
		actionNode("n_act_receipts", "Move to Receipts & Bills", moveTo("Receipts & Bills", "Paid", false, true)),
		deciderNode("n_dec_approve", "Needs my sign-off or budget approval?", Decider{
			Mode:        ModeYesNo,
			Question:    "Does this quote ask me personally to approve a purchase or reply with a PO?",
			YesCriteria: "Vendor or colleague is asking me to approve, sign off, or issue a purchase order.",
			NoCriteria:  "Routine pricing sheet or optional estimate for reference only.",
			Threshold:   55,
			YesNextID:   "n_act_quote_inbox",
			NoNextID:    "n_act_quote_file",
		}),
		actionNode("n_act_quote_inbox", "Keep in Inbox + Tag Approval", keepInbox("Needs Approval", true, true)),
		actionNode("n_act_quote_file", "Move to Quotes & Estimates", moveTo("Quotes & Estimates", "", false, true)),
		actionNode("n_act_news", "Move to Newsletters + Mark Read", moveTo("Newsletters", "Reading", true, true)),
		actionNode("n_act_other", "Keep in Inbox", keepInbox("", false, false)),
	)
}

func urgencyTemplate() *Workflow {
	return newWorkflow("u_scale",
		deciderNode("u_scale", "AI Urgency Rating (1–4)", Decider{
			Mode:     ModeScale,
			Question: "How urgent is this email?",
			Levels: []string{
				"1 · Routine FYI or newsletter; can wait days",
				"2 · Normal work message; handle this week",
				"3 · Time-sensitive deadline or approval today",
				"4 · Outage, declined payment, or urgent escalation right now",
			},
			SplitAt:    3,
			HighLabel:  "Urgent (3–4)",
			LowLabel:   "Normal (1–2)",
			HighNextID: "u_tag_urgent",
			LowNextID:  "u_pick",
		}),
		actionNode("u_tag_urgent", "Tag Urgent + Flag in Inbox", keepInbox("Urgent", true, true)),
		deciderNode("u_pick", "AI File Normal Mail", Decider{
			Mode:    ModeChoice,
			Caution: CautionBalanced,
			Buckets: []Bucket{
				{
					ID: "ub_bills", Name: "Receipts & Bills",
					Description: "Order receipts, paid invoices, and shipping notices.",
					Example:     "Invoice #8842 paid cleanly.",
					NotHere:     "Payment declined or failed billing alerts.",
					NextID:      "u_act_bills",
				},
				{
					ID: "ub_fyi", Name: "Team Updates",
					Description: "Office announcements and FYI updates needing no reply.",
					Example:     "FYI: Parking lot striping Saturday morning.",
					NotHere:     "Requests asking me directly to act.",
					NextID:      "u_act_fyi",
				},
			},
			OtherNextID: "u_act_inbox",
		}),
		actionNode("u_act_bills", "Move to Receipts & Bills", moveTo("Receipts & Bills", "", false, true)),
		actionNode("u_act_fyi", "Move to Team Updates", moveTo("Team Updates", "", true, true)),
		actionNode("u_act_inbox", "Keep in Inbox", keepInbox("", false, false)),
	)
}

func itOpsTemplate() *Workflow {
	return newWorkflow("it_guard",
		ruleNode("it_guard", "Urgent payment, code, or backup failure?", FieldPreviewContains,
			"payment was declined, verification code, check is overdue, backup failed", "it_keep_urgent", "it_rsvp"),
		actionNode("it_keep_urgent", "Keep in Inbox + Flag Urgent", keepInbox("Urgent Guard", true, true)),
		ruleNode("it_rsvp", "Calendar meeting reply?", FieldIsRSVP, "", "it_move_rsvp", "it_helpdesk"),
		actionNode("it_move_rsvp", "Move to Calendar Responses", moveTo("Calendar Responses", "", true, false)),
		deciderNode("it_helpdesk", "Colleague asking for IT help?", Decider{
			Mode:        ModeYesNo,
			Question:    "Is an internal colleague asking for hands-on IT help, laptop setup, software, or folder access?",
			YesCriteria: "Colleague needs access, permissions, hardware, or troubleshooting.",
			NoCriteria:  "Vendor mail, alerts, invoices, or announcements.",
			Threshold:   50,
			YesNextID:   "it_move_help",
			NoNextID:    "it_buckets",
		}),
		actionNode("it_move_help", "Move to IT Helpdesk", moveTo("IT Helpdesk", "Ticket", false, true)),
		deciderNode("it_buckets", "AI Sort Remaining Mail", Decider{
			Mode:    ModeChoice,
			Caution: CautionBalanced,
			Buckets: []Bucket{
				{
					ID: "itb_mon", Name: "IT Monitoring",
					Description: "Routine green backup digests, CI build passes, and normal server telemetry.",
					Example:     "GitHub Actions build passed cleanly on main.",
					NotHere:     "Overdue or failed backups.",
					NextID:      "it_act_mon",
				},
				{
					ID: "itb_purch", Name: "Receipts & Orders",
					Description: "Completed purchase orders, paid invoices, and shipping receipts.",
					Example:     "Invoice #8842 paid via ACH.",
					NotHere:     "Pre-purchase hardware quotes.",
					NextID:      "it_act_purch",
				},
				{
					ID: "itb_promo", Name: "Sales & Promos",
					Description: "Cold vendor sales pitches, webinar promos, and demo requests.",
					Example:     "15 minutes to cut your cloud bill by 40%?",
					NotHere:     "Active vendor operational notices.",
					NextID:      "it_act_promo",
				},
			},
			OtherNextID: "it_act_other",
		}),
		actionNode("it_act_mon", "Move to IT Monitoring", moveTo("IT Monitoring", "", true, true)),
		actionNode("it_act_purch", "Move to Receipts & Orders", moveTo("Receipts & Orders", "", false, true)),
		actionNode("it_act_promo", "Move to Sales & Promos", moveTo("Sales & Promos", "", true, true)),
		actionNode("it_act_other", "Keep in Inbox", keepInbox("", false, false)),
	)
}
