package web

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
)

func findElement(root *html.Node, match func(*html.Node) bool) *html.Node {
	var found *html.Node
	walkHTML(root, func(n *html.Node) {
		if found == nil && n.Type == html.ElementNode && match(n) {
			found = n
		}
	})
	return found
}

func hasAttr(n *html.Node, key string) bool {
	if n == nil {
		return false
	}
	_, ok := htmlAttr(n, key)
	return ok
}

func TestRuleEditorAll13FieldsSweep(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()

	if err := database.ReplaceGALSnapshot(ctx,
		[]db.GALUser{
			{EntraOID: "g1", Email: "elena@example.com", DisplayName: "Elena Vance", Department: "Engineering"},
		},
		[]db.GALGroup{
			{EntraID: "grp-eng", DisplayName: "Engineering Team", Mail: "eng@example.com", MemberCount: 1},
		},
		map[string][]string{"grp-eng": {"elena@example.com"}},
	); err != nil {
		t.Fatal(err)
	}

	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "rule-sweep", false)
	repo := database.ForUser(user.ID)

	// Bootstrap default draft.
	initRec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if initRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", initRec.Code)
	}

	cases := []struct {
		field       ir.RuleField
		mode        string
		label       string
		placeholder string
		hint        string
		saveVal     string
		wantSaved   string
		inputType   string
	}{
		{
			field:       ir.FieldFrom,
			mode:        "from",
			label:       "Sender addresses (comma-separated)",
			placeholder: "elena@example.com, billing@vendor.com",
			hint:        "Separate multiple addresses or partial matches with commas.",
			saveVal:     "elena@example.com, billing@vendor.com",
			wantSaved:   "elena@example.com, billing@vendor.com",
			inputType:   "text",
		},
		{
			field:       ir.FieldFromGroup,
			mode:        "from_group",
			label:       "Department or group (GAL)",
			placeholder: "dept:Software Engineering or group:...",
			hint:        "Matches emails sent by any member of this directory department or group.",
			saveVal:     "dept:Engineering",
			wantSaved:   "dept:Engineering",
		},
		{
			field:       ir.FieldDomain,
			mode:        "text",
			label:       "Sender domains (comma-separated)",
			placeholder: "vendor.com, newsletter.example.org",
			hint:        "Matches exact domains or subdomains (e.g., vendor.com matches mail.vendor.com).",
			saveVal:     "vendor.com",
			wantSaved:   "vendor.com",
			inputType:   "text",
		},
		{
			field:       ir.FieldToCc,
			mode:        "text",
			label:       "To / Cc addresses (comma-separated)",
			placeholder: "support@company.com, team-alias@company.com",
			hint:        "Matches if any To or Cc recipient contains one of these comma-separated terms.",
			saveVal:     "support@company.com",
			wantSaved:   "support@company.com",
			inputType:   "text",
		},
		{
			field:       ir.FieldSubjectContains,
			mode:        "text",
			label:       "Subject words or phrases (comma-separated)",
			placeholder: "invoice, receipt, order confirmation",
			hint:        "Case-insensitive. Matches if the subject contains any comma-separated term.",
			saveVal:     "invoice, receipt",
			wantSaved:   "invoice, receipt",
			inputType:   "text",
		},
		{
			field:       ir.FieldSubjectStarts,
			mode:        "text",
			label:       "Subject prefixes (comma-separated)",
			placeholder: "[Alert], Re: Quarterly, Action Required:",
			hint:        "Case-insensitive. Matches if the subject starts with any comma-separated prefix.",
			saveVal:     "URGENT:",
			wantSaved:   "URGENT:",
			inputType:   "text",
		},
		{
			field:       ir.FieldSubjectRegex,
			mode:        "text",
			label:       "Subject regular expression (RE2)",
			placeholder: "^\\[P[0-2]\\].+",
			hint:        "RE2 regular expression matched against the subject (cannot match empty text).",
			saveVal:     `^\[P[0-2]\].+`,
			wantSaved:   `^\[P[0-2]\].+`,
			inputType:   "text",
		},
		{
			field:     ir.FieldIsRSVP,
			mode:      "flag",
			hint:      "No value needed — automatically matches Accepted, Declined, or Tentative calendar replies.",
			saveVal:   "stale-value-must-clear",
			wantSaved: "",
		},
		{
			field:     ir.FieldHasAttachment,
			mode:      "flag",
			hint:      "No value needed — automatically matches any email with one or more file attachments.",
			saveVal:   "stale-attachment-text",
			wantSaved: "",
		},
		{
			field:     ir.FieldHasUnsubscribe,
			mode:      "flag",
			hint:      "No value needed — automatically matches emails with a List-Unsubscribe header or unsubscribe link.",
			saveVal:   "stale-unsub-text",
			wantSaved: "",
		},
		{
			field:       ir.FieldAgeDays,
			mode:        "age_days",
			label:       "Minimum age in days",
			placeholder: "14",
			hint:        "Whole number of days from 0 to 3650. Matches emails received at least this many days ago.",
			saveVal:     "30",
			wantSaved:   "30",
			inputType:   "number",
		},
		{
			field:       ir.FieldPreviewContains,
			mode:        "text",
			label:       "Subject or preview words (comma-separated)",
			placeholder: "wire transfer, action required, overdue",
			hint:        "Case-insensitive. Checks the subject and first 400 characters of the email body.",
			saveVal:     "wire transfer",
			wantSaved:   "wire transfer",
			inputType:   "text",
		},
		{
			field:     ir.FieldKnownThread,
			mode:      "flag",
			hint:      "No value needed — matches replies to an already-tracked conversation. Leave the Yes lane open to follow that folder automatically.",
			saveVal:   "stale-thread-text",
			wantSaved: "",
		},
	}

	if len(cases) != len(ir.RuleFields) {
		t.Fatalf("sweep has %d cases, ir.RuleFields has %d", len(cases), len(ir.RuleFields))
	}

	for i, tc := range cases {
		if ir.RuleFields[i] != tc.field {
			t.Fatalf("index %d: ir.RuleFields = %q, want %q", i, ir.RuleFields[i], tc.field)
		}
		t.Run(string(tc.field), func(t *testing.T) {
			dr, err := repo.Draft(ctx)
			if err != nil {
				t.Fatal(err)
			}
			saveRec := doUIFormPost(srv, "/draft/nodes/n_boss", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
				"title":          {"Rule " + string(tc.field)},
				"field":          {string(tc.field)},
				"value":          {tc.saveVal},
			}, true)
			if saveRec.Code != http.StatusOK {
				t.Fatalf("POST /draft/nodes/n_boss field=%s code=%d body=%.300s", tc.field, saveRec.Code, saveRec.Body.String())
			}

			dr, _ = repo.Draft(ctx)
			wf, err := ir.Parse(dr.IRJSON)
			if err != nil {
				t.Fatal(err)
			}
			rule := wf.Nodes["n_boss"].Rule
			if rule.Field != tc.field || rule.Value != tc.wantSaved {
				t.Fatalf("saved rule = (%q, %q), want (%q, %q)", rule.Field, rule.Value, tc.field, tc.wantSaved)
			}

			editRec := doUIRequest(srv, http.MethodGet, "/?edit=n_boss", cookie, "", nil)
			if editRec.Code != http.StatusOK {
				t.Fatalf("GET /?edit=n_boss code=%d", editRec.Code)
			}
			doc := parseHTMLDoc(t, editRec.Body.String())
			assertNoDanglingAriaErrorMessage(t, doc, "rule "+string(tc.field))

			sel := findElement(doc, func(n *html.Node) bool {
				id, _ := htmlAttr(n, "id")
				return n.Data == "select" && id == "field-n_boss"
			})
			if sel == nil {
				t.Fatal("missing #field-n_boss select")
			}
			if prev, _ := htmlAttr(sel, "data-prev-rule-mode"); prev != tc.mode {
				t.Fatalf("data-prev-rule-mode = %q, want %q", prev, tc.mode)
			}

			fromPanel := findElement(doc, func(n *html.Node) bool {
				v, _ := htmlAttr(n, "data-rule-panel")
				return v == "from"
			})
			valuePanel := findElement(doc, func(n *html.Node) bool {
				v, _ := htmlAttr(n, "data-rule-panel")
				return v == "value"
			})
			groupPanel := findElement(doc, func(n *html.Node) bool {
				v, _ := htmlAttr(n, "data-rule-panel")
				return v == "from_group"
			})
			flagPanel := findElement(doc, func(n *html.Node) bool {
				v, _ := htmlAttr(n, "data-rule-panel")
				return v == "flag"
			})
			if fromPanel == nil || valuePanel == nil || groupPanel == nil || flagPanel == nil {
				t.Fatal("missing one or more data-rule-panel containers")
			}

			if hasAttr(fromPanel, "hidden") != (tc.mode != "from") {
				t.Fatalf("from panel hidden=%v, want %v", hasAttr(fromPanel, "hidden"), tc.mode != "from")
			}
			wantValueHidden := tc.mode == "from_group" || tc.mode == "flag"
			if hasAttr(valuePanel, "hidden") != wantValueHidden {
				t.Fatalf("value panel hidden=%v, want %v", hasAttr(valuePanel, "hidden"), wantValueHidden)
			}
			if hasAttr(groupPanel, "hidden") != (tc.mode != "from_group") {
				t.Fatalf("from_group panel hidden=%v, want %v", hasAttr(groupPanel, "hidden"), tc.mode != "from_group")
			}
			if hasAttr(flagPanel, "hidden") != (tc.mode != "flag") {
				t.Fatalf("flag panel hidden=%v, want %v", hasAttr(flagPanel, "hidden"), tc.mode != "flag")
			}

			valInput := findElement(valuePanel, func(n *html.Node) bool {
				id, _ := htmlAttr(n, "id")
				return n.Data == "input" && id == "val-n_boss"
			})
			if valInput == nil {
				t.Fatal("missing #val-n_boss input")
			}
			if hasAttr(valInput, "disabled") != wantValueHidden {
				t.Fatalf("#val-n_boss disabled=%v, want %v", hasAttr(valInput, "disabled"), wantValueHidden)
			}
			if !wantValueHidden {
				gotType, _ := htmlAttr(valInput, "type")
				if gotType != tc.inputType {
					t.Fatalf("#val-n_boss type=%q, want %q", gotType, tc.inputType)
				}
				gotPH, _ := htmlAttr(valInput, "placeholder")
				if gotPH != tc.placeholder {
					t.Fatalf("#val-n_boss placeholder=%q, want %q", gotPH, tc.placeholder)
				}
				lbl := findElement(valuePanel, func(n *html.Node) bool {
					return n.Data == "label" && hasAttr(n, "data-rule-value-label")
				})
				if lbl == nil {
					t.Fatal("missing [data-rule-value-label] label")
				}
				if gotLbl := strings.TrimSpace(nodeText(lbl)); gotLbl != tc.label {
					t.Fatalf("value label = %q, want %q", gotLbl, tc.label)
				}
				valHint := findElement(valuePanel, func(n *html.Node) bool {
					return n.Data == "span" && hasAttr(n, "data-rule-value-hint")
				})
				if valHint == nil {
					t.Fatal("missing [data-rule-value-hint] span")
				}
				if gotHint := strings.TrimSpace(nodeText(valHint)); gotHint != tc.hint {
					t.Fatalf("value hint = %q, want %q", gotHint, tc.hint)
				}
			}

			groupCtrl := findElement(groupPanel, func(n *html.Node) bool {
				id, _ := htmlAttr(n, "id")
				return (n.Data == "select" || n.Data == "input") && id == "group-val-n_boss"
			})
			if groupCtrl == nil {
				t.Fatal("missing #group-val-n_boss control")
			}
			if hasAttr(groupCtrl, "disabled") != (tc.mode != "from_group") {
				t.Fatalf("#group-val-n_boss disabled=%v, want %v", hasAttr(groupCtrl, "disabled"), tc.mode != "from_group")
			}
			if tc.mode == "from_group" {
				if groupCtrl.Data != "select" {
					t.Fatalf("expected <select> for from_group when GAL groups exist, got <%s>", groupCtrl.Data)
				}
				groupHint := findElement(groupPanel, func(n *html.Node) bool {
					return n.Data == "span" && hasHTMLClass(n, "field-hint")
				})
				if groupHint == nil {
					t.Fatal("missing from_group .field-hint span")
				}
				if gotHint := strings.TrimSpace(nodeText(groupHint)); gotHint != tc.hint {
					t.Fatalf("from_group hint = %q, want %q", gotHint, tc.hint)
				}
			}

			if tc.mode == "flag" {
				flagHint := findElement(flagPanel, func(n *html.Node) bool {
					return n.Data == "p" && hasAttr(n, "data-rule-flag-hint")
				})
				if flagHint == nil {
					t.Fatal("missing [data-rule-flag-hint] paragraph")
				}
				if gotHint := strings.TrimSpace(nodeText(flagHint)); gotHint != tc.hint {
					t.Fatalf("flag hint = %q, want %q", gotHint, tc.hint)
				}
			}
		})
	}
}

func TestActionEditorVisibilityAndFolderClearing(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "action-sweep", false)
	repo := database.ForUser(user.ID)

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", rec.Code)
	}

	// Save move_folder with folder name.
	dr, _ := repo.Draft(ctx)
	moveRec := doUIFormPost(srv, "/draft/nodes/n_act_boss", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"File Boss"},
		"placement":      {"move_folder"},
		"folder":         {"VIP/Boss"},
		"track_thread":   {"1"},
	}, true)
	if moveRec.Code != http.StatusOK {
		t.Fatalf("save move_folder failed: %d", moveRec.Code)
	}
	doc := parseHTMLDoc(t, moveRec.Body.String())
	assertNoDanglingAriaErrorMessage(t, doc, "action move_folder")
	folderPanel := findElement(doc, func(n *html.Node) bool {
		v, _ := htmlAttr(n, "data-action-panel")
		return v == "folder"
	})
	if folderPanel == nil {
		t.Fatal("missing [data-action-panel=folder] for move_folder")
	}
	folderInput := findElement(folderPanel, func(n *html.Node) bool {
		return n.Data == "input"
	})
	if folderInput == nil {
		t.Fatal("missing folder <input> for move_folder")
	}
	trackPanel := findElement(doc, func(n *html.Node) bool {
		v, _ := htmlAttr(n, "data-action-panel")
		return v == "track_thread"
	})
	if trackPanel == nil {
		t.Fatal("missing [data-action-panel=track_thread] for move_folder")
	}
	trackInput := findElement(trackPanel, func(n *html.Node) bool {
		return n.Data == "input"
	})
	if trackInput == nil {
		t.Fatal("missing track_thread <input> for move_folder")
	}
	hintEl := findElement(doc, func(n *html.Node) bool {
		return hasAttr(n, "data-action-continue-hint")
	})
	if hintEl == nil {
		t.Fatal("missing [data-action-continue-hint] for move_folder")
	}
	if hasAttr(folderPanel, "hidden") || hasAttr(folderInput, "disabled") {
		t.Fatal("folder panel/input must be visible and enabled for move_folder")
	}
	if hasAttr(trackPanel, "hidden") || hasAttr(trackInput, "disabled") {
		t.Fatal("track_thread panel/input must be visible and enabled for move_folder")
	}
	if !strings.Contains(nodeText(hintEl), "STOP") {
		t.Fatalf("expected STOP hint for move_folder, got %q", nodeText(hintEl))
	}

	// Switch to archive -> clears stale folder and hides/disables folder input.
	dr, err := repo.Draft(ctx)
	if err != nil {
		t.Fatal(err)
	}
	archRec := doUIFormPost(srv, "/draft/nodes/n_act_boss", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"Archive Boss"},
		"placement":      {"archive"},
		"folder":         {"Stale/Folder"},
	}, true)
	if archRec.Code != http.StatusOK {
		t.Fatalf("save archive failed: %d", archRec.Code)
	}
	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatal(err)
	}
	if wf.Nodes["n_act_boss"].Action.Folder != "" {
		t.Fatalf("expected stale folder cleared on archive, got %q", wf.Nodes["n_act_boss"].Action.Folder)
	}
	archDoc := parseHTMLDoc(t, archRec.Body.String())
	archFolderPanel := findElement(archDoc, func(n *html.Node) bool {
		v, _ := htmlAttr(n, "data-action-panel")
		return v == "folder"
	})
	if archFolderPanel == nil {
		t.Fatal("missing [data-action-panel=folder] for archive")
	}
	archFolderInput := findElement(archFolderPanel, func(n *html.Node) bool {
		return n.Data == "input"
	})
	if archFolderInput == nil {
		t.Fatal("missing folder <input> for archive")
	}
	if !hasAttr(archFolderPanel, "hidden") || !hasAttr(archFolderInput, "disabled") {
		t.Fatal("folder panel/input must be hidden and disabled for archive")
	}

	// Switch to none -> forces TrackThread=false & ContinueNext=true, hides/disables track_thread, and shows auto-continue hint.
	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatal(err)
	}
	noneRec := doUIFormPost(srv, "/draft/nodes/n_act_boss", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"Tag Only"},
		"placement":      {"none"},
		"category":       {"VIP"},
		"track_thread":   {"1"},
	}, true)
	if noneRec.Code != http.StatusOK {
		t.Fatalf("save none failed: %d", noneRec.Code)
	}
	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wf, err = ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatal(err)
	}
	noneAct := wf.Nodes["n_act_boss"].Action
	if noneAct == nil || noneAct.Placement != ir.PlacementNone || noneAct.TrackThread || !noneAct.ContinueNext {
		t.Fatalf("saved placement=none action = %+v, want Placement=none TrackThread=false ContinueNext=true", noneAct)
	}
	noneDoc := parseHTMLDoc(t, noneRec.Body.String())
	noneTrackPanel := findElement(noneDoc, func(n *html.Node) bool {
		v, _ := htmlAttr(n, "data-action-panel")
		return v == "track_thread"
	})
	if noneTrackPanel == nil {
		t.Fatal("missing [data-action-panel=track_thread] for placement=none")
	}
	noneTrackInput := findElement(noneTrackPanel, func(n *html.Node) bool {
		return n.Data == "input"
	})
	if noneTrackInput == nil {
		t.Fatal("missing track_thread <input> for placement=none")
	}
	noneHint := findElement(noneDoc, func(n *html.Node) bool {
		return hasAttr(n, "data-action-continue-hint")
	})
	if noneHint == nil {
		t.Fatal("missing [data-action-continue-hint] for placement=none")
	}
	if !hasAttr(noneTrackPanel, "hidden") || !hasAttr(noneTrackInput, "disabled") {
		t.Fatal("track_thread must be hidden and disabled for placement=none")
	}
	if !strings.Contains(nodeText(noneHint), "automatically continue") {
		t.Fatalf("expected auto-continue hint for none, got %q", nodeText(noneHint))
	}
}

func TestIntegrationEditorContinueNextLifecycle(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "int-cont-ui", false)
	repo := database.ForUser(user.ID)

	conn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Ops Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/OPS123"),
	})

	// Seed an integration node directly so we can test Stop -> Continue -> add child -> 422 turn off -> delete child -> turn off.
	seedWF := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_int",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_int": {
				ID:    "n_int",
				Type:  ir.TypeIntegration,
				Title: "Post Slack",
				Integration: &ir.Integration{
					ConnectionID:  conn.ID,
					TitleTemplate: "{{subject}}",
				},
			},
		},
	}
	raw, err := ir.Marshal(seedWF)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveDraft(ctx, 0, raw, "seed integration"); err != nil {
		t.Fatal(err)
	}

	// 1. Toggle continue_next ON -> renders "Then continue" lane with + Add step.
	dr, _ := repo.Draft(ctx)
	onRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"Post Slack"},
		"connection_id":  {conn.ID},
		"title_template": {"{{subject}}"},
		"continue_next":  {"1"},
	}, true)
	if onRec.Code != http.StatusOK {
		t.Fatalf("enable continue_next failed: %d body=%.300s", onRec.Code, onRec.Body.String())
	}
	onBody := onRec.Body.String()
	if !strings.Contains(onBody, "Then continue") || !strings.Contains(onBody, `data-branch-id="next"`) {
		t.Fatalf("expected Then continue lane after enabling continue_next")
	}

	// 2. Attach a child Action onto BranchContinue.
	dr, _ = repo.Draft(ctx)
	addRec := doUIFormPost(srv, "/draft/nodes", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"parent_id":      {"n_int"},
		"branch_id":      {ir.BranchContinue},
		"kind":           {"action"},
	}, true)
	if addRec.Code != http.StatusOK {
		t.Fatalf("attach child action to integration failed: %d", addRec.Code)
	}
	dr, _ = repo.Draft(ctx)
	wf, _ := ir.Parse(dr.IRJSON)
	childID := wf.Nodes["n_int"].Integration.NextID
	if childID == "" {
		t.Fatal("expected child attached to integration NextID")
	}

	// 3. Turning continue_next OFF while child exists returns 422 with err-cont-n_int and preserves child.
	offFail := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"Post Slack"},
		"connection_id":  {conn.ID},
		"title_template": {"{{subject}}"},
	}, true)
	if offFail.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 turning off continue_next with child, got %d", offFail.Code)
	}
	failDoc := parseHTMLDoc(t, offFail.Body.String())
	assertNoDanglingAriaErrorMessage(t, failDoc, "integration continue_next 422")
	errEl := findElement(failDoc, func(n *html.Node) bool {
		id, _ := htmlAttr(n, "id")
		return n.Data == "p" && id == "err-cont-n_int"
	})
	if errEl == nil || !strings.Contains(nodeText(errEl), "Delete the steps after this integration") {
		t.Fatalf("expected #err-cont-n_int message, got %v", errEl)
	}
	dr, _ = repo.Draft(ctx)
	wf, _ = ir.Parse(dr.IRJSON)
	if wf.Nodes["n_int"].Integration.NextID != childID || !wf.Nodes["n_int"].Integration.ContinueNext {
		t.Fatal("422 error must not lose child or turn off continue_next in stored draft")
	}

	// 4. Delete child then turn continue_next OFF succeeds (200).
	delRec := doUIFormPost(srv, "/draft/nodes/"+string(childID)+"/delete", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, true)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete child failed: %d", delRec.Code)
	}
	dr, _ = repo.Draft(ctx)
	offOK := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"Post Slack"},
		"connection_id":  {conn.ID},
		"title_template": {"{{subject}}"},
	}, true)
	if offOK.Code != http.StatusOK {
		t.Fatalf("turn off continue_next after deleting child failed: %d", offOK.Code)
	}
	if strings.Contains(offOK.Body.String(), `data-branch-id="next"`) {
		t.Fatal("Then continue lane should disappear after turning continue_next OFF")
	}
}
