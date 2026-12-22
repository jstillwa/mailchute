package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/ir"
	webassets "github.com/jstillwa/mailchute/web"
)

type templateSet struct {
	pages  map[string]*template.Template
	logger *slog.Logger
}

func formatBrandVersionTip(version, releaseDate string) string {
	v := strings.TrimSpace(version)
	if v == "" {
		v = "dev"
	}
	d := strings.TrimSpace(releaseDate)
	if d != "" {
		return fmt.Sprintf("Mailchute %s · Released %s", v, d)
	}
	return fmt.Sprintf("Mailchute %s", v)
}

func loadTemplates(appVersion, appReleaseDate string) (*templateSet, error) {
	brandTip := formatBrandVersionTip(appVersion, appReleaseDate)
	funcs := template.FuncMap{
		"brandVersionTip": func() string {
			return brandTip
		},
		"eq": func(a, b any) bool {
			return fmt.Sprint(a) == fmt.Sprint(b)
		},
		"bucketErr": func(errs map[string]string, bucketID, field string) string {
			if len(errs) == 0 {
				return ""
			}
			return errs["buckets."+bucketID+"."+field]
		},
		"joinLanes": func(st engine.TraceStep) string {
			if len(st.BranchIDs) > 0 {
				return strings.Join(st.BranchIDs, "\x1f")
			}
			return st.BranchID
		},
		"condStr": func(cond any, a, b string) string {
			if s, ok := cond.(string); ok {
				if s != "" {
					return a
				}
				return b
			}
			if bv, ok := cond.(bool); ok && bv {
				return a
			}
			return b
		},
	}

	pageNames := []string{
		"login.html",
		"board.html",
		"integrations.html",
		"activity.html",
		"admin.html",
		"help.html",
	}

	pages := make(map[string]*template.Template, len(pageNames))
	for _, name := range pageNames {
		t, err := template.New("base").Funcs(funcs).ParseFS(
			webassets.FS,
			"templates/base.html",
			"templates/"+name,
			"templates/partials/*.html",
		)
		if err != nil {
			return nil, fmt.Errorf("web: parse template %s: %w", name, err)
		}
		pages[name] = t
	}
	return &templateSet{pages: pages}, nil
}

func (ts *templateSet) render(w http.ResponseWriter, status int, pageName string, data any) {
	ts.renderBlock(w, status, pageName, "base", data)
}

func (ts *templateSet) log() *slog.Logger {
	if ts != nil && ts.logger != nil {
		return ts.logger
	}
	return slog.Default()
}

func (ts *templateSet) renderBlock(w http.ResponseWriter, status int, pageName, blockName string, data any) {
	tmpl, ok := ts.pages[pageName]
	if !ok {
		ts.log().Error("web: unknown template page", "page", pageName, "block", blockName)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, blockName, data); err != nil {
		ts.log().Error("web: render template failed", "page", pageName, "block", blockName, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

type pageChrome struct {
	ShowTopbar     bool
	SectionLabel   string
	ActiveNav      string
	DisableHistory bool
	User           db.User
	CSRFToken      string
	ErrorBanner    string
	WarnBanner     string
	OKBanner       string
}

type loginVM struct {
	pageChrome
	OrgName         string
	OIDCEnabled     bool
	DevLoginEnabled bool
}

type boardVM struct {
	pageChrome
	BoardError             string
	BoardWarn              string
	BoardOK                string
	ChuteError             string
	ChuteOpen              bool
	Templates              []ir.TemplateInfo
	SelectedTemplate       string
	DraftRevision          int64
	HasUnpublishedChanges  bool
	ActiveVersion          *db.WorkflowVersion
	PreviousVersion        *db.WorkflowVersion
	CanUndo                bool
	PublishWarnings        []publishWarningVM
	DraftIssues            []string
	ConnectionWarnings     []connectionWarningVM
	Toast                  string
	Assistant              assistantPanelVM
	Root                   *treeNodeVM
	Bins                   []binVM
	Deck                   []deckItemVM
	DeckSummary            string
	SelectedEmailID        string
	LastDrop               *dropTraceVM
	ShownSteps             int
	NextStep               int
	AutoAnimate            bool
	Inspector              *inspectorVM
	ShowTutorial           bool
	ThreadCommentsDisabled bool
}

type publishWarningVM struct {
	Kind         ir.WarningKind
	SourceNodeID ir.NodeID
	SourceLabel  string
	TargetNodeID ir.NodeID
	TargetLabel  string
	TargetDetail string
	PlainText    string
}

type connectionWarningVM struct {
	Name      string
	Status    string
	LastError string
}

type connOptionVM struct {
	ID    string
	Label string
}

type integrationPreviewVM struct {
	NodeTitle string
	ConnName  string
	Provider  string
	Title     string
	Message   string
}

type binVM struct {
	Name  string
	Count int
}

type deckItemVM struct {
	Email     coach.SampleEmail
	Selected  bool
	LandedBin string
}

type dropTraceVM struct {
	Email               coach.SampleEmail
	VisibleSteps        []engine.TraceStep
	Folder              string
	Summary             string
	IntegrationPreviews []integrationPreviewVM
}

type inspectorVM struct {
	Email        coach.SampleEmail
	SubjectSpans []engine.TextSpan
	BodySpans    []engine.TextSpan
	Steps        []engine.TraceStep
	Summary      string
}

type ruleFieldOption struct {
	Value       ir.RuleField
	Label       string
	Mode        string // "from", "from_group", "text", "age_days", "flag"
	InputLabel  string
	Placeholder string
	Hint        string
}

type coachDiffRow struct {
	Label  string
	Before string
	After  string
}

type coachDiffVM struct {
	Digest  string
	Notes   []string
	Changes []coachDiffRow
}

type integrationBodyOptVM struct {
	NodeID      string
	AllowBody   bool
	IncludeBody bool
	OOB         bool
}

type jiraEditorResponseVM struct {
	JiraEditor *jiraEditorVM
	BodyOpt    *integrationBodyOptVM
}

type treeNodeVM struct {
	Node                   *ir.Node
	CSRFToken              string
	DraftRevision          int64
	Family                 string
	KindLabel              string
	Summary                string
	IsOpen                 bool
	IsRule                 bool
	IsDecider              bool
	IsChoice               bool
	IsYesNo                bool
	IsScale                bool
	IsAction               bool
	IsTerminalAction       bool
	IsAnd                  bool
	IsIntegration          bool
	IntegrationConnOptions []connOptionVM
	BodyOpt                *integrationBodyOptVM
	JiraEditor             *jiraEditorVM
	StopBin                string
	StopClass              string
	BinPathsAttr           string
	RuleFields             []ruleFieldOption
	RuleFieldMeta          ruleFieldOption
	FromChips              []fromChipVM
	GALUsers               []db.GALUser
	GALGroupOptions        []galGroupOption
	LevelsText             string
	FieldErrors            map[string]string
	CoachDiff              *coachDiffVM
	Branches               []branchVM
}

type fromChipVM struct {
	Email       string
	DisplayName string
}

type galGroupOption struct {
	Value string
	Label string
}

type openLaneOption struct {
	Value string // "<nodeID>:<branchID>"
	Label string
}

type assistantNodeSummaryVM struct {
	ID      ir.NodeID
	Title   string
	Summary string
}

type assistantPanelVM struct {
	CSRFToken           string
	DraftRevision       int64
	Open                bool
	Error               string
	Turns               []coach.AssistantTurn
	Questions           []coach.AssistantQuestion
	HasProposal         bool
	ProposalID          string
	ProposalMode        string
	ProposalTargetTitle string
	ProposalSum         string
	ProposalNodes       []assistantNodeSummaryVM
	OpenLanes           []openLaneOption
	StaleRevision       bool
}

type branchVM struct {
	ID           string
	Label        string
	LabelClass   string
	BinPathsAttr string
	Child        *treeNodeVM
}

type activityVM struct {
	pageChrome
	Query                 activityQueryVM
	TSVExportURL          string
	DeliveryStatusWarning string
	Decisions             []activityRowVM
	HasRestorableLive     bool
	TotalCount            int64
	StartRow              int
	EndRow                int
	Page                  int
	TotalPages            int
	HasPrev               bool
	HasNext               bool
	PrevURL               string
	NextURL               string
}

type activityQueryVM struct {
	Sort           string
	Search         string
	LiveOnly       bool
	UnrestoredOnly bool
	Limit          int
}

type activityRowVM struct {
	ID                int64
	DecidedLabel      string
	Sender            string
	Subject           string
	DestinationFolder string
	DryRun            bool
	Restored          bool
	Deliveries        []activityDeliveryVM
}

type activityDeliveryVM struct {
	BadgeClass    string
	StatusText    string
	ErrorText     string
	ExternalURL   string
	ExternalLabel string
}

type adminVM struct {
	pageChrome
	HealthSummary string
	Metrics       []db.UserMetrics
}

var ruleFieldOptions = []ruleFieldOption{
	{
		Value:       ir.FieldFrom,
		Label:       "From (sender address)",
		Mode:        "from",
		InputLabel:  "Sender addresses (comma-separated)",
		Placeholder: "elena@example.com, billing@vendor.com",
		Hint:        "Separate multiple addresses or partial matches with commas.",
	},
	{
		Value:       ir.FieldFromGroup,
		Label:       "From team / group (GAL)",
		Mode:        "from_group",
		InputLabel:  "Department or group (GAL)",
		Placeholder: "dept:Software Engineering or group:...",
		Hint:        "Matches emails sent by any member of this directory department or group.",
	},
	{
		Value:       ir.FieldDomain,
		Label:       "Sender domain",
		Mode:        "text",
		InputLabel:  "Sender domains (comma-separated)",
		Placeholder: "vendor.com, newsletter.example.org",
		Hint:        "Matches exact domains or subdomains (e.g., vendor.com matches mail.vendor.com).",
	},
	{
		Value:       ir.FieldToCc,
		Label:       "To / Cc contains",
		Mode:        "text",
		InputLabel:  "To / Cc addresses (comma-separated)",
		Placeholder: "support@company.com, team-alias@company.com",
		Hint:        "Matches if any To or Cc recipient contains one of these comma-separated terms.",
	},
	{
		Value:       ir.FieldSubjectContains,
		Label:       "Subject contains",
		Mode:        "text",
		InputLabel:  "Subject words or phrases (comma-separated)",
		Placeholder: "invoice, receipt, order confirmation",
		Hint:        "Case-insensitive. Matches if the subject contains any comma-separated term.",
	},
	{
		Value:       ir.FieldSubjectStarts,
		Label:       "Subject starts with",
		Mode:        "text",
		InputLabel:  "Subject prefixes (comma-separated)",
		Placeholder: "[Alert], Re: Quarterly, Action Required:",
		Hint:        "Case-insensitive. Matches if the subject starts with any comma-separated prefix.",
	},
	{
		Value:       ir.FieldSubjectRegex,
		Label:       "Subject matches pattern (regex)",
		Mode:        "text",
		InputLabel:  "Subject regular expression (RE2)",
		Placeholder: "^\\[P[0-2]\\].+",
		Hint:        "RE2 regular expression matched against the subject (cannot match empty text).",
	},
	{
		Value:       ir.FieldIsRSVP,
		Label:       "Calendar reply (Accepted / Declined / Tentative)",
		Mode:        "flag",
		InputLabel:  "",
		Placeholder: "",
		Hint:        "No value needed — automatically matches Accepted, Declined, or Tentative calendar replies.",
	},
	{
		Value:       ir.FieldHasAttachment,
		Label:       "Has an attachment",
		Mode:        "flag",
		InputLabel:  "",
		Placeholder: "",
		Hint:        "No value needed — automatically matches any email with one or more file attachments.",
	},
	{
		Value:       ir.FieldHasUnsubscribe,
		Label:       "Has an unsubscribe link",
		Mode:        "flag",
		InputLabel:  "",
		Placeholder: "",
		Hint:        "No value needed — automatically matches emails with a List-Unsubscribe header or unsubscribe link.",
	},
	{
		Value:       ir.FieldAgeDays,
		Label:       "Older than (days)",
		Mode:        "age_days",
		InputLabel:  "Minimum age in days",
		Placeholder: "14",
		Hint:        "Whole number of days from 0 to 3650. Matches emails received at least this many days ago.",
	},
	{
		Value:       ir.FieldPreviewContains,
		Label:       "Subject or preview contains",
		Mode:        "text",
		InputLabel:  "Subject or preview words (comma-separated)",
		Placeholder: "wire transfer, action required, overdue",
		Hint:        "Case-insensitive. Checks the subject and first 400 characters of the email body.",
	},
	{
		Value:       ir.FieldKnownThread,
		Label:       "Known conversation thread",
		Mode:        "flag",
		InputLabel:  "",
		Placeholder: "",
		Hint:        "No value needed — matches replies to an already-tracked conversation. Leave the Yes lane open to follow that folder automatically.",
	},
}

func ruleFieldOptionFor(field ir.RuleField) ruleFieldOption {
	for _, opt := range ruleFieldOptions {
		if opt.Value == field {
			return opt
		}
	}
	return ruleFieldOption{
		Value:       field,
		Label:       string(field),
		Mode:        "text",
		InputLabel:  "Matches",
		Placeholder: "",
		Hint:        "",
	}
}

func buildPublishWarningVMs(wf *ir.Workflow, warnings []ir.Warning, conns []db.IntegrationConnection) []publishWarningVM {
	if len(warnings) == 0 {
		return nil
	}
	connByID := make(map[string]db.IntegrationConnection, len(conns))
	for _, c := range conns {
		connByID[c.ID] = c
	}
	out := make([]publishWarningVM, 0, len(warnings))
	for _, w := range warnings {
		sourceLabel := strings.TrimSpace(w.SourceNodeTitle)
		if sourceLabel == "" {
			sourceLabel = string(w.SourceNodeID)
		}
		targetLabel := strings.TrimSpace(w.NodeTitle)
		if targetLabel == "" {
			targetLabel = string(w.NodeID)
		}
		var node *ir.Node
		if wf != nil {
			node = wf.Nodes[w.NodeID]
		}
		vm := publishWarningVM{
			Kind:         w.Kind,
			SourceNodeID: w.SourceNodeID,
			SourceLabel:  sourceLabel,
			TargetNodeID: w.NodeID,
			TargetLabel:  targetLabel,
			TargetDetail: integrationWarningDetail(node, targetLabel, connByID),
		}
		switch w.Kind {
		case ir.WarnAIDelete:
			vm.PlainText = fmt.Sprintf("AI step %q can send mail to Deleted Items through %q", vm.SourceLabel, vm.TargetLabel)
		case ir.WarnAIIntegration:
			if vm.TargetDetail != "" {
				vm.PlainText = fmt.Sprintf("AI step %q can trigger integration %q (%s)", vm.SourceLabel, vm.TargetLabel, vm.TargetDetail)
			} else {
				vm.PlainText = fmt.Sprintf("AI step %q can trigger integration %q", vm.SourceLabel, vm.TargetLabel)
			}
		case ir.WarnIncludeBody:
			if vm.TargetDetail != "" {
				vm.PlainText = fmt.Sprintf("Integration %q (%s) sends the full email body externally", vm.TargetLabel, vm.TargetDetail)
			} else {
				vm.PlainText = fmt.Sprintf("Integration %q sends the full email body externally", vm.TargetLabel)
			}
		default:
			vm.PlainText = w.Message
		}
		out = append(out, vm)
	}
	return out
}

func integrationWarningDetail(n *ir.Node, targetLabel string, connByID map[string]db.IntegrationConnection) string {
	if n == nil || n.Type != ir.TypeIntegration || n.Integration == nil {
		return ""
	}
	conn, ok := connByID[n.Integration.ConnectionID]
	if !ok {
		return ""
	}
	var parts []string
	connName := strings.TrimSpace(conn.Name)
	if connName != "" && !strings.Contains(strings.ToLower(targetLabel), strings.ToLower(connName)) {
		parts = append(parts, connName)
	}
	if conn.Provider == "jira" && n.Integration.Params != nil {
		pk := strings.TrimSpace(n.Integration.Params["project_key"])
		rtID := strings.TrimSpace(n.Integration.Params["request_type_id"])
		rtName := strings.TrimSpace(n.Integration.Params["request_type_name"])
		it := strings.TrimSpace(n.Integration.Params["issue_type"])
		if pk != "" && rtID != "" {
			label := rtName
			if label == "" {
				label = rtID
			}
			parts = append(parts, pk+" · "+label)
		} else if pk != "" && it != "" {
			parts = append(parts, pk+" · "+it)
		} else if pk != "" {
			parts = append(parts, pk)
		}
	} else if len(parts) == 0 && conn.Provider != "" && !strings.Contains(strings.ToLower(targetLabel), strings.ToLower(conn.Provider)) {
		parts = append(parts, conn.Provider)
	}
	return strings.Join(parts, " · ")
}

func allRuleFieldOptions() []ruleFieldOption {
	out := make([]ruleFieldOption, len(ruleFieldOptions))
	copy(out, ruleFieldOptions)
	return out
}

func buildTreeVM(
	wf *ir.Workflow,
	editNodeID ir.NodeID,
	fieldErrors map[string]string,
	pending *pendingCoachState,
	gal db.GALSummary,
	draftRev int64,
	csrfToken string,
	allowsBody func(providerID string) bool,
	jiraEditor *jiraEditorVM,
	conns ...db.IntegrationConnection,
) *treeNodeVM {
	if wf == nil || wf.RootID == "" || wf.Nodes[wf.RootID] == nil {
		return nil
	}

	connByID := make(map[string]db.IntegrationConnection, len(conns))
	connOpts := make([]connOptionVM, 0, len(conns))
	for _, c := range conns {
		connByID[c.ID] = c
		label := c.Name + " (" + c.Provider + ")"
		if c.Status != db.ConnActive {
			label += " — " + string(c.Status)
		}
		connOpts = append(connOpts, connOptionVM{
			ID:    c.ID,
			Label: label,
		})
	}

	userByEmail := make(map[string]db.GALUser, len(gal.Users))
	for _, u := range gal.Users {
		userByEmail[strings.ToLower(strings.TrimSpace(u.Email))] = u
	}
	groupOptions := buildGALGroupOptions(gal)

	// Precompute which bins are reachable through each node & branch for path highlighting.
	nodeBins := make(map[ir.NodeID]map[string]bool)
	branchBins := make(map[string]map[string]bool)

	for _, bin := range ir.CollectBins(wf) {
		for _, path := range ir.PathsIntoBin(wf, bin) {
			for _, st := range path {
				if nodeBins[st.NodeID] == nil {
					nodeBins[st.NodeID] = make(map[string]bool)
				}
				nodeBins[st.NodeID][bin] = true
				if st.BranchID != "" {
					key := string(st.NodeID) + ":" + st.BranchID
					if branchBins[key] == nil {
						branchBins[key] = make(map[string]bool)
					}
					branchBins[key][bin] = true
				}
			}
		}
	}

	opts := allRuleFieldOptions()

	var build func(id ir.NodeID, depth int) *treeNodeVM
	build = func(id ir.NodeID, depth int) *treeNodeVM {
		if id == "" || depth > ir.MaxNodes {
			return nil
		}
		n := wf.Nodes[id]
		if n == nil {
			return nil
		}

		vm := &treeNodeVM{
			Node:            n,
			CSRFToken:       csrfToken,
			DraftRevision:   draftRev,
			IsOpen:          editNodeID != "" && n.ID == editNodeID,
			Summary:         summarizeNode(n, gal),
			BinPathsAttr:    joinBinSet(nodeBins[n.ID]),
			RuleFields:      opts,
			GALUsers:        gal.Users,
			GALGroupOptions: groupOptions,
		}
		if n.Type == ir.TypeRule && n.Rule != nil {
			vm.RuleFieldMeta = ruleFieldOptionFor(n.Rule.Field)
			if n.Rule.Field == ir.FieldFrom {
				for _, term := range ir.SplitTerms(n.Rule.Value) {
					chip := fromChipVM{Email: term}
					if u, ok := userByEmail[strings.ToLower(term)]; ok {
						chip.DisplayName = u.DisplayName
					}
					vm.FromChips = append(vm.FromChips, chip)
				}
			}
		}
		if vm.IsOpen && len(fieldErrors) > 0 {
			vm.FieldErrors = fieldErrors
		}

		switch n.Type {
		case ir.TypeRule:
			vm.Family = "rule"
			vm.KindLabel = "Rule Check"
			vm.IsRule = true
		case ir.TypeDecider:
			vm.Family = "ai"
			vm.IsDecider = true
			if n.Decider != nil {
				switch n.Decider.Mode {
				case ir.ModeChoice:
					vm.KindLabel = "AI Pick One"
					vm.IsChoice = true
				case ir.ModeYesNo:
					vm.KindLabel = "AI Yes / No"
					vm.IsYesNo = true
				case ir.ModeScale:
					vm.KindLabel = "AI Urgency Scale"
					vm.IsScale = true
					vm.LevelsText = strings.Join(n.Decider.Levels, "\n")
				}
			}
			if pending != nil && pending.NodeID == n.ID && pending.SourceRevision == draftRev {
				vm.CoachDiff = buildCoachDiffVM(pending.Proposal, pending.Digest)
			}
		case ir.TypeAction:
			vm.Family = "action"
			vm.KindLabel = "Action"
			vm.IsAction = true
			if n.Action != nil && !n.Action.ContinueNext {
				vm.IsTerminalAction = true
				vm.StopBin = n.Action.Bin()
				if vm.StopBin == "" {
					vm.StopBin = ir.BinInbox
				}
				switch n.Action.Placement {
				case ir.PlacementDelete:
					vm.StopClass = "stop-cap--delete"
				case ir.PlacementArchive:
					vm.StopClass = "stop-cap--archive"
				}
			}
		case ir.TypeAnd:
			vm.Family = "and"
			vm.KindLabel = "Do All (AND)"
			vm.IsAnd = true
		case ir.TypeIntegration:
			vm.Family = "int"
			vm.KindLabel = "Integration"
			vm.IsIntegration = true
			vm.IntegrationConnOptions = connOpts
			var connProvider string
			if n.Integration != nil {
				if c, ok := connByID[n.Integration.ConnectionID]; ok && c.Status != db.ConnDeleted {
					connProvider = c.Provider
				}
				vm.Summary = summarizeIntegrationNode(n, connProvider)
			}
			providerAllowsBody := allowsBody != nil && connProvider != "" && allowsBody(connProvider)
			if vm.IsOpen {
				incBody := false
				if n.Integration != nil && providerAllowsBody {
					incBody = n.Integration.IncludeBody
				}
				vm.BodyOpt = &integrationBodyOptVM{
					NodeID:      string(n.ID),
					AllowBody:   providerAllowsBody,
					IncludeBody: incBody,
				}
				if jiraEditor != nil && jiraEditor.NodeID == string(n.ID) {
					vm.JiraEditor = jiraEditor
				} else {
					vm.JiraEditor = &jiraEditorVM{NodeID: string(n.ID)}
				}
			}
		}

		for _, br := range n.Branches() {
			bvm := branchVM{
				ID:           br.ID,
				Label:        br.Label,
				LabelClass:   branchLabelClass(n, br.ID),
				BinPathsAttr: joinBinSet(branchBins[string(n.ID)+":"+br.ID]),
			}
			if br.Next != "" {
				bvm.Child = build(br.Next, depth+1)
			}
			vm.Branches = append(vm.Branches, bvm)
		}
		return vm
	}

	return build(wf.RootID, 0)
}

func joinBinSet(set map[string]bool) string {
	if len(set) == 0 {
		return ""
	}
	items := make([]string, 0, len(set))
	for k := range set {
		items = append(items, k)
	}
	sort.Strings(items)
	return strings.Join(items, "\x1f")
}

func branchLabelClass(n *ir.Node, branchID string) string {
	switch branchID {
	case ir.BranchYes:
		return "lane-label--yes"
	case ir.BranchNo:
		return "lane-label--no"
	case ir.BranchOther:
		return "lane-label--other"
	case ir.BranchHigh:
		return "lane-label--high"
	case ir.BranchLow:
		return "lane-label--low"
	default:
		if n != nil && n.Type == ir.TypeAnd {
			return "lane-label--and"
		}
		if n != nil && n.Type == ir.TypeDecider {
			return "lane-label--bucket"
		}
		return "lane-label--no"
	}
}

func summarizeNode(n *ir.Node, gal db.GALSummary) string {
	switch {
	case n.Type == ir.TypeRule && n.Rule != nil:
		if n.Rule.Field == ir.FieldFromGroup {
			return summarizeFromGroup(n.Rule.Value, gal)
		}
		lbl := ruleFieldOptionFor(n.Rule.Field).Label
		if n.Rule.Field.TakesValue() {
			return lbl + ": " + n.Rule.Value
		}
		return lbl
	case n.Type == ir.TypeDecider && n.Decider != nil:
		switch n.Decider.Mode {
		case ir.ModeChoice:
			names := make([]string, 0, len(n.Decider.Buckets)+1)
			for _, b := range n.Decider.Buckets {
				names = append(names, b.Name)
			}
			names = append(names, "Other / Unsure")
			return strings.Join(names, " · ")
		case ir.ModeYesNo, ir.ModeScale:
			return n.Decider.Question
		}
	case n.Type == ir.TypeAction && n.Action != nil:
		a := n.Action
		var parts []string
		switch a.Placement {
		case ir.PlacementKeepInbox:
			parts = append(parts, "Keep in Inbox")
		case ir.PlacementArchive:
			parts = append(parts, "Archive")
		case ir.PlacementDelete:
			parts = append(parts, "Delete (Deleted Items)")
		case ir.PlacementMoveFolder:
			parts = append(parts, "Move to "+a.Folder)
		case ir.PlacementNone:
			parts = append(parts, "Modify only")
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
		if a.TrackThread {
			parts = append(parts, "Replies follow here")
		}
		if a.ContinueNext {
			parts = append(parts, "Continue")
		} else {
			parts = append(parts, "Stop")
		}
		return strings.Join(parts, " · ")
	case n.Type == ir.TypeAnd && n.And != nil:
		return fmt.Sprintf("Runs all %d branches", len(n.And.Branches))
	case n.Type == ir.TypeIntegration && n.Integration != nil:
		return summarizeIntegrationNode(n, "")
	}
	return ""
}

func summarizeIntegrationNode(n *ir.Node, connProvider string) string {
	if n == nil || n.Integration == nil {
		return "Send outbound action"
	}
	base := "Send outbound action"
	if connProvider == "jira" && n.Integration.Params != nil {
		pk := strings.TrimSpace(n.Integration.Params["project_key"])
		rtID := strings.TrimSpace(n.Integration.Params["request_type_id"])
		rtName := strings.TrimSpace(n.Integration.Params["request_type_name"])
		it := strings.TrimSpace(n.Integration.Params["issue_type"])
		if pk != "" && rtID != "" {
			label := rtName
			if label == "" {
				label = rtID
			}
			base = "JSM · " + pk + " · " + label
		} else if pk != "" && it != "" {
			base = "Jira · " + pk + " · " + it
		}
	} else if n.Integration.TitleTemplate != "" {
		base = n.Integration.TitleTemplate
	} else if n.Integration.MessageTemplate != "" {
		base = n.Integration.MessageTemplate
	}
	if n.Integration.ContinueNext {
		return base + " · Continue"
	}
	return base + " · Stop"
}

func summarizeFromGroup(val string, gal db.GALSummary) string {
	trimmed := strings.TrimSpace(val)
	low := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(low, "dept:"):
		deptName := strings.TrimSpace(trimmed[len("dept:"):])
		for _, d := range gal.Departments {
			if strings.EqualFold(d.Name, deptName) {
				return fmt.Sprintf("From group: %s (%d people)", d.Name, d.MemberCount)
			}
		}
		return "From group: " + deptName
	case strings.HasPrefix(low, "group:"):
		gid := strings.TrimSpace(trimmed[len("group:"):])
		for _, g := range gal.Groups {
			if strings.EqualFold(g.EntraID, gid) {
				return fmt.Sprintf("From group: %s (%d people)", g.DisplayName, g.MemberCount)
			}
		}
		return "From group: " + gid
	default:
		return "From group: " + trimmed
	}
}

func buildGALGroupOptions(gal db.GALSummary) []galGroupOption {
	out := make([]galGroupOption, 0, len(gal.Departments)+len(gal.Groups))
	for _, d := range gal.Departments {
		out = append(out, galGroupOption{
			Value: "dept:" + d.Name,
			Label: fmt.Sprintf("%s — %d people (Department)", d.Name, d.MemberCount),
		})
	}
	for _, g := range gal.Groups {
		out = append(out, galGroupOption{
			Value: "group:" + g.EntraID,
			Label: fmt.Sprintf("%s — %d members (Group)", g.DisplayName, g.MemberCount),
		})
	}
	return out
}

func buildAssistantVM(dr db.Draft, wf *ir.Workflow, csrfTok string, forceOpen bool, errMsg string) assistantPanelVM {
	st := decodeAssistantState(dr.AssistantStateJSON)
	vm := assistantPanelVM{
		CSRFToken:     csrfTok,
		DraftRevision: dr.Revision,
		Open:          forceOpen || len(st.Turns) > 0 || st.LastProposal != nil || len(st.LastQuestions) > 0 || errMsg != "",
		Error:         errMsg,
		Turns:         st.Turns,
		Questions:     st.LastQuestions,
		StaleRevision: st.SourceRevision != 0 && st.SourceRevision != dr.Revision,
	}

	if wf != nil {
		for _, n := range wf.Nodes {
			if n == nil {
				continue
			}
			for _, br := range n.Branches() {
				if br.Next == "" {
					vm.OpenLanes = append(vm.OpenLanes, openLaneOption{
						Value: string(n.ID) + ":" + br.ID,
						Label: n.Title + " → " + br.Label,
					})
				}
			}
		}
		sort.Slice(vm.OpenLanes, func(i, j int) bool {
			return vm.OpenLanes[i].Label < vm.OpenLanes[j].Label
		})
	}

	if st.LastProposal != nil {
		vm.HasProposal = true
		vm.ProposalID = assistantProposalID(st.LastProposal)
		vm.ProposalMode = st.LastProposal.Mode
		if vm.ProposalMode == "" {
			vm.ProposalMode = "top"
		}
		if vm.ProposalMode == "insert_before" && wf != nil && wf.Nodes[st.LastProposal.TargetNodeID] != nil {
			vm.ProposalTargetTitle = wf.Nodes[st.LastProposal.TargetNodeID].Title
		}
		vm.ProposalSum = st.LastProposal.Summary
		ids := make([]string, 0, len(st.LastProposal.Nodes))
		for id := range st.LastProposal.Nodes {
			ids = append(ids, string(id))
		}
		sort.Strings(ids)
		for _, idStr := range ids {
			n := st.LastProposal.Nodes[ir.NodeID(idStr)]
			if n == nil {
				continue
			}
			vm.ProposalNodes = append(vm.ProposalNodes, assistantNodeSummaryVM{
				ID:      n.ID,
				Title:   n.Title,
				Summary: summarizeNode(n, db.GALSummary{}),
			})
		}
	}
	return vm
}

func buildCoachDiffVM(p coach.Proposal, digest string) *coachDiffVM {
	if p.Before == nil || p.After == nil || p.Before.Decider == nil || p.After.Decider == nil {
		return nil
	}
	vm := &coachDiffVM{Digest: digest, Notes: p.Notes}
	b := p.Before.Decider
	a := p.After.Decider

	addDiff := func(label, before, after string) {
		if strings.TrimSpace(before) != strings.TrimSpace(after) {
			vm.Changes = append(vm.Changes, coachDiffRow{
				Label:  label,
				Before: before,
				After:  after,
			})
		}
	}

	switch a.Mode {
	case ir.ModeChoice:
		afterByID := make(map[string]ir.Bucket, len(a.Buckets))
		for _, bk := range a.Buckets {
			afterByID[bk.ID] = bk
		}
		for _, bk := range b.Buckets {
			ab, ok := afterByID[bk.ID]
			if !ok {
				continue
			}
			addDiff(bk.Name+" · What belongs here", bk.Description, ab.Description)
			addDiff(bk.Name+" · Example", bk.Example, ab.Example)
			addDiff(bk.Name+" · Doesn't belong here", bk.NotHere, ab.NotHere)
		}
	case ir.ModeYesNo:
		addDiff("Question", b.Question, a.Question)
		addDiff("What counts as Yes", b.YesCriteria, a.YesCriteria)
		addDiff("What counts as No", b.NoCriteria, a.NoCriteria)
	case ir.ModeScale:
		addDiff("Question", b.Question, a.Question)
		addDiff("Levels", strings.Join(b.Levels, " | "), strings.Join(a.Levels, " | "))
	}
	return vm
}

func buildInspectorVM(em coach.SampleEmail, steps []engine.TraceStep, summary string) *inspectorVM {
	var terms []string
	for _, st := range steps {
		terms = append(terms, st.MatchedTerms...)
	}
	return &inspectorVM{
		Email:        em,
		SubjectSpans: engine.BuildMarkedText(em.Subject, terms),
		BodySpans:    engine.BuildMarkedText(em.Body, terms),
		Steps:        steps,
		Summary:      summary,
	}
}

type storedDeckState struct {
	Emails   []coach.SampleEmail `json:"emails"`
	Landings map[string]string   `json:"landings,omitempty"`
	LastDrop *storedDropTrace    `json:"last_drop,omitempty"`
}

type storedDropTrace struct {
	DraftRevision       int64                  `json:"draft_revision,omitempty"`
	IRDigest            string                 `json:"ir_digest,omitempty"`
	Email               coach.SampleEmail      `json:"email"`
	Steps               []engine.TraceStep     `json:"steps"`
	Folder              string                 `json:"folder"`
	Summary             string                 `json:"summary"`
	IntegrationPreviews []integrationPreviewVM `json:"integration_previews,omitempty"`
}

type pendingCoachState struct {
	NodeID         ir.NodeID      `json:"node_id"`
	SourceRevision int64          `json:"source_revision"`
	Proposal       coach.Proposal `json:"proposal"`
	Digest         string         `json:"-"`
}

func decodeDeckState(raw []byte) storedDeckState {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return storedDeckState{Landings: map[string]string{}}
	}
	if trimmed[0] == '[' {
		var emails []coach.SampleEmail
		if json.Unmarshal(trimmed, &emails) == nil {
			return storedDeckState{Emails: emails, Landings: map[string]string{}}
		}
	}
	var st storedDeckState
	if json.Unmarshal(trimmed, &st) == nil {
		if st.Landings == nil {
			st.Landings = map[string]string{}
		}
		return st
	}
	return storedDeckState{Landings: map[string]string{}}
}

func parseIntQuery(r *http.Request, name string, def int) int {
	val := strings.TrimSpace(r.URL.Query().Get(name))
	if val == "" {
		return def
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return def
	}
	return n
}
