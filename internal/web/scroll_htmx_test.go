package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
	"golang.org/x/net/html"
)

func hasHTMLClass(n *html.Node, want string) bool {
	cls, ok := htmlAttr(n, "class")
	if !ok {
		return false
	}
	for _, tok := range strings.Fields(cls) {
		if tok == want {
			return true
		}
	}
	return false
}

func hasElementWithID(doc *html.Node, wantID string) bool {
	found := false
	walkHTML(doc, func(n *html.Node) {
		if found || n.Type != html.ElementNode {
			return
		}
		if id, ok := htmlAttr(n, "id"); ok && id == wantID {
			found = true
		}
	})
	return found
}

func hasHTMLDoctype(raw string) bool {
	return strings.Contains(strings.ToLower(raw), "<!doctype html>")
}

func assertBoardCacheAndVaryHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("Cache-Control = %q, want %q", got, "private, no-store")
	}

	varyTokens := make(map[string]bool)
	for _, hdr := range rec.Header().Values("Vary") {
		for _, tok := range strings.Split(hdr, ",") {
			if clean := strings.ToLower(strings.TrimSpace(tok)); clean != "" {
				varyTokens[clean] = true
			}
		}
	}
	for _, want := range []string{"HX-Request", "HX-Request-Type", "HX-History-Restore-Request"} {
		if !varyTokens[strings.ToLower(want)] {
			t.Errorf("Vary header %v missing required token %q", rec.Header().Values("Vary"), want)
		}
	}
}

func assertFullBoardPage(t *testing.T, raw string) {
	t.Helper()
	if !hasHTMLDoctype(raw) {
		t.Errorf("expected full page containing <!doctype html>, got %.200q", raw)
	}
	doc := parseHTMLDoc(t, raw)
	if !hasElementWithID(doc, "board-fragment") {
		t.Errorf("expected #board-fragment inside full page response")
	}
}

func assertPartialBoardFragment(t *testing.T, raw string) {
	t.Helper()
	if hasHTMLDoctype(raw) {
		t.Errorf("partial response must not contain <!doctype html>")
	}
	doc := parseHTMLDoc(t, raw)
	if !hasElementWithID(doc, "board-fragment") {
		t.Errorf("expected #board-fragment in partial response, got %.200q", raw)
	}
}

func findPegTogglesByNodeID(t *testing.T, raw string) map[string]*html.Node {
	t.Helper()
	doc := parseHTMLDoc(t, raw)
	toggles := make(map[string]*html.Node)

	var walk func(n *html.Node, enclosingNodeID string)
	walk = func(n *html.Node, enclosingNodeID string) {
		if n == nil {
			return
		}
		if n.Type == html.ElementNode {
			if id, ok := htmlAttr(n, "id"); ok && strings.HasPrefix(id, "node-") {
				enclosingNodeID = strings.TrimPrefix(id, "node-")
			}
			if n.Data == "a" && hasHTMLClass(n, "peg-toggle") {
				nodeID := enclosingNodeID
				if nodeID == "" {
					if href, ok := htmlAttr(n, "href"); ok {
						if _, frag, cut := strings.Cut(href, "#node-"); cut && frag != "" {
							nodeID = frag
						}
					}
				}
				if nodeID != "" {
					toggles[nodeID] = n
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, enclosingNodeID)
		}
	}
	walk(doc, "")
	return toggles
}

func assertHTMLAttrEq(t *testing.T, n *html.Node, label, attr, want string) {
	t.Helper()
	got, ok := htmlAttr(n, attr)
	if !ok {
		t.Errorf("%s missing attribute %s (want %q)", label, attr, want)
		return
	}
	if got != want {
		t.Errorf("%s %s = %q, want %q", label, attr, got, want)
	}
}

func assertClosedPegToggle(t *testing.T, toggle *html.Node, nodeID string) {
	t.Helper()
	label := "closed .peg-toggle[" + nodeID + "]"
	assertHTMLAttrEq(t, toggle, label, "href", "/?edit="+nodeID+"#node-"+nodeID)
	assertHTMLAttrEq(t, toggle, label, "hx-get", "/?edit="+nodeID)
	if hxGet, ok := htmlAttr(toggle, "hx-get"); ok && strings.Contains(hxGet, "#") {
		t.Errorf("%s hx-get %q must not contain a fragment", label, hxGet)
	}
	assertHTMLAttrEq(t, toggle, label, "aria-expanded", "false")
	assertHTMLAttrEq(t, toggle, label, "hx-target", "#board-fragment")
	assertHTMLAttrEq(t, toggle, label, "hx-swap", "outerMorph")
	assertHTMLAttrEq(t, toggle, label, "hx-sync", "#board-fragment:replace")
}

func assertOpenPegToggle(t *testing.T, toggle *html.Node, nodeID string) {
	t.Helper()
	label := "open .peg-toggle[" + nodeID + "]"
	assertHTMLAttrEq(t, toggle, label, "href", "/?#node-"+nodeID)
	assertHTMLAttrEq(t, toggle, label, "hx-get", "/")
	assertHTMLAttrEq(t, toggle, label, "aria-expanded", "true")
	assertHTMLAttrEq(t, toggle, label, "hx-target", "#board-fragment")
	assertHTMLAttrEq(t, toggle, label, "hx-swap", "outerMorph")
	assertHTMLAttrEq(t, toggle, label, "hx-sync", "#board-fragment:replace")
}

func assertBoardFragmentFormsAligned(t *testing.T, raw string, requiredActionSubstrings []string) {
	t.Helper()
	doc := parseHTMLDoc(t, raw)
	var boardForms []*html.Node
	var actions []string

	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "form" {
			return
		}
		target, ok := htmlAttr(n, "hx-target")
		if !ok || target != "#board-fragment" {
			return
		}
		boardForms = append(boardForms, n)
		action, _ := htmlAttr(n, "action")
		hxPost, _ := htmlAttr(n, "hx-post")
		if action != "" {
			actions = append(actions, action)
		}
		if hxPost != "" && hxPost != action {
			actions = append(actions, hxPost)
		}
	})

	if len(boardForms) == 0 {
		t.Fatalf("expected at least one <form hx-target=\"#board-fragment\"> on board")
	}

	for _, req := range requiredActionSubstrings {
		matched := false
		for _, act := range actions {
			if strings.Contains(act, req) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("expected a #board-fragment form matching %q; saw actions=%v", req, actions)
		}
	}

	for _, form := range boardForms {
		action, _ := htmlAttr(form, "action")
		if action == "" {
			action, _ = htmlAttr(form, "hx-post")
		}
		label := "<form action=" + strconv.Quote(action) + ">"
		assertHTMLAttrEq(t, form, label, "hx-swap", "outerMorph")
		assertHTMLAttrEq(t, form, label, "hx-sync", "#board-fragment:replace")
	}
}

func sortedWorkflowNodeIDs(t *testing.T, database *db.DB, userID string) []string {
	t.Helper()
	dr, err := database.ForUser(userID).Draft(context.Background())
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse draft IR: %v", err)
	}
	ids := make([]string, 0, len(wf.Nodes))
	for id := range wf.Nodes {
		ids = append(ids, string(id))
	}
	sort.Strings(ids)
	if len(ids) < 2 {
		t.Fatalf("expected at least 2 nodes in starter workflow, got %v", ids)
	}
	return ids
}

func seedTwoLaneAndDraft(t *testing.T, database *db.DB, userID string) int64 {
	t.Helper()
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Parallel lanes",
				And: &ir.And{
					Branches: []ir.AndBranch{
						{ID: "b1", Label: "Lane One", NextID: "n_act1"},
						{ID: "b2", Label: "Lane Two", NextID: "n_act2"},
					},
				},
			},
			"n_act1": {
				ID:     "n_act1",
				Type:   ir.TypeAction,
				Title:  "Move to Urgent",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Urgent"},
			},
			"n_act2": {
				ID:     "n_act2",
				Type:   ir.TypeAction,
				Title:  "Move to Finance",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Finance"},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatalf("marshal IR: %v", err)
	}
	rev, err := database.ForUser(userID).SaveDraft(context.Background(), 0, rawIR, "seed two-lane And draft")
	if err != nil {
		t.Fatalf("save draft: %v", err)
	}
	return rev
}

// -----------------------------------------------------------------------------
// 1. Card toggle links (.peg-toggle) HTML-first and HTMX 4 parity
// -----------------------------------------------------------------------------

func TestBoardScroll_ClosedCardToggleAttributes(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	doc := parseHTMLDoc(t, body)
	toggles := findPegTogglesByNodeID(t, body)
	nodeIDs := sortedWorkflowNodeIDs(t, database, user.ID)

	for _, id := range nodeIDs {
		if !hasElementWithID(doc, "node-"+id) {
			t.Errorf("missing card anchor element id=%q", "node-"+id)
		}
		toggle, ok := toggles[id]
		if !ok {
			t.Errorf("missing .peg-toggle link for node %q", id)
			continue
		}
		assertClosedPegToggle(t, toggle, id)
	}
}

func TestBoardScroll_OpenCardToggleAttributes(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	initRec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if initRec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", initRec.Code)
	}
	nodeIDs := sortedWorkflowNodeIDs(t, database, user.ID)
	targetID := nodeIDs[0]

	rec := doUIRequest(srv, http.MethodGet, "/?edit="+url.QueryEscape(targetID), cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=%s status = %d, want 200", targetID, rec.Code)
	}

	toggles := findPegTogglesByNodeID(t, rec.Body.String())
	toggle, ok := toggles[targetID]
	if !ok {
		t.Fatalf("missing .peg-toggle link for open node %q", targetID)
	}
	assertOpenPegToggle(t, toggle, targetID)
}

func TestBoardScroll_OpenCardLeavesOtherCardTogglesClosed(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", rec.Code)
	}
	nodeIDs := sortedWorkflowNodeIDs(t, database, user.ID)
	openID := nodeIDs[0]

	rec := doUIRequest(srv, http.MethodGet, "/?edit="+url.QueryEscape(openID), cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=%s status = %d, want 200", openID, rec.Code)
	}

	toggles := findPegTogglesByNodeID(t, rec.Body.String())
	for _, otherID := range nodeIDs[1:] {
		toggle, ok := toggles[otherID]
		if !ok {
			t.Errorf("missing .peg-toggle link for sibling node %q", otherID)
			continue
		}
		assertClosedPegToggle(t, toggle, otherID)
	}
}

func TestBoardScroll_EditUnknownNodeLeavesAllTogglesClosed(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", rec.Code)
	}
	nodeIDs := sortedWorkflowNodeIDs(t, database, user.ID)

	rec := doUIRequest(srv, http.MethodGet, "/?edit=nonexistent_node_id", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=nonexistent_node_id status = %d, want 200", rec.Code)
	}

	toggles := findPegTogglesByNodeID(t, rec.Body.String())
	for _, id := range nodeIDs {
		toggle, ok := toggles[id]
		if !ok {
			t.Errorf("missing .peg-toggle link for node %q", id)
			continue
		}
		assertClosedPegToggle(t, toggle, id)
	}
}

// -----------------------------------------------------------------------------
// 2. Board mutation forms alignment
// -----------------------------------------------------------------------------

func TestBoardScroll_ClosedBoardFormsUseOuterMorphAndSyncReplace(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)
	ctx := context.Background()

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", rec.Code)
	}
	dr, err := repo.Draft(ctx)
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}

	// Publish v1, edit, publish v2, and diverge the draft so publish, undo, revert, toggle, template, and insert-before forms render.
	pub1Rec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, false)
	if pub1Rec.Code != http.StatusSeeOther {
		t.Fatalf("first POST /workflow/publish status = %d, want 303; body=%.200s", pub1Rec.Code, pub1Rec.Body.String())
	}

	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatalf("load draft after first publish: %v", err)
	}
	insRec := doUIFormPost(srv, "/draft/nodes/n_boss/insert-before", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"kind":           {"rule"},
	}, false)
	if insRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /draft/nodes/n_boss/insert-before status = %d, want 303; body=%.200s", insRec.Code, insRec.Body.String())
	}

	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatalf("load draft before second publish: %v", err)
	}
	pub2Rec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, false)
	if pub2Rec.Code != http.StatusSeeOther {
		t.Fatalf("second POST /workflow/publish status = %d, want 303; body=%.200s", pub2Rec.Code, pub2Rec.Body.String())
	}

	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatalf("load draft after second publish: %v", err)
	}
	updRec := doUIFormPost(srv, "/draft/nodes/n_boss", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"title":          {"Boss rule updated"},
		"field":          {"subject_contains"},
		"value":          {"urgent"},
	}, false)
	if updRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /draft/nodes/n_boss status = %d, want 303; body=%.200s", updRec.Code, updRec.Body.String())
	}

	rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}

	assertBoardFragmentFormsAligned(t, rec.Body.String(), []string{
		"/templates/load",
		"/workflow/publish",
		"/draft/undo",
		"/workflow/revert",
		"/workflow/toggle",
		"/insert-before",
	})
}

func TestBoardScroll_OpenNodeEditorFormsUseOuterMorphAndSyncReplace(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) (*Server, *http.Cookie, string, []string)
	}{
		{
			name: "rule",
			setup: func(t *testing.T) (*Server, *http.Cookie, string, []string) {
				srv, database, sessions, _ := newTestServer(t, false)
				_, cookie, _ := seedLoggedInUser(t, database, sessions, false)
				if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
					t.Fatalf("initial GET / status = %d, want 200", rec.Code)
				}
				return srv, cookie, "n_boss", []string{
					"/draft/nodes/n_boss",
					"/draft/nodes/n_boss/delete",
				}
			},
		},
		{
			name: "choice",
			setup: func(t *testing.T) (*Server, *http.Cookie, string, []string) {
				srv, database, sessions, _ := newTestServer(t, false)
				_, cookie, _ := seedLoggedInUser(t, database, sessions, false)
				if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
					t.Fatalf("initial GET / status = %d, want 200", rec.Code)
				}
				return srv, cookie, "n_dec_main", []string{
					"/draft/nodes/n_dec_main",
					"/draft/nodes/n_dec_main/buckets",
					"/draft/nodes/n_dec_main/improve",
					"/draft/nodes/n_dec_main/delete",
				}
			},
		},
		{
			name: "yesno",
			setup: func(t *testing.T) (*Server, *http.Cookie, string, []string) {
				srv, database, sessions, _ := newTestServer(t, false)
				_, cookie, _ := seedLoggedInUser(t, database, sessions, false)
				if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
					t.Fatalf("initial GET / status = %d, want 200", rec.Code)
				}
				return srv, cookie, "n_dec_approve", []string{
					"/draft/nodes/n_dec_approve",
					"/draft/nodes/n_dec_approve/delete",
				}
			},
		},
		{
			name: "scale",
			setup: func(t *testing.T) (*Server, *http.Cookie, string, []string) {
				srv, database, sessions, _ := newTestServer(t, false)
				user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
				if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
					t.Fatalf("initial GET / status = %d, want 200", rec.Code)
				}
				dr, err := database.ForUser(user.ID).Draft(context.Background())
				if err != nil {
					t.Fatalf("load draft: %v", err)
				}
				loadRec := doUIFormPost(srv, "/templates/load", cookie, csrfTok, url.Values{
					"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
					"template":       {"urgency_scale"},
				}, false)
				if loadRec.Code != http.StatusSeeOther {
					t.Fatalf("load urgency_scale status = %d, want 303; body=%.200s", loadRec.Code, loadRec.Body.String())
				}
				return srv, cookie, "u_scale", []string{
					"/draft/nodes/u_scale",
					"/draft/nodes/u_scale/improve",
					"/draft/nodes/u_scale/delete",
				}
			},
		},
		{
			name: "action",
			setup: func(t *testing.T) (*Server, *http.Cookie, string, []string) {
				srv, database, sessions, _ := newTestServer(t, false)
				_, cookie, _ := seedLoggedInUser(t, database, sessions, false)
				if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
					t.Fatalf("initial GET / status = %d, want 200", rec.Code)
				}
				return srv, cookie, "n_act_boss", []string{
					"/draft/nodes/n_act_boss",
					"/draft/nodes/n_act_boss/delete",
				}
			},
		},
		{
			name: "and",
			setup: func(t *testing.T) (*Server, *http.Cookie, string, []string) {
				srv, database, sessions, _ := newTestServer(t, false)
				user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
				repo := database.ForUser(user.ID)
				ctx := context.Background()

				if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
					t.Fatalf("initial GET / status = %d, want 200", rec.Code)
				}
				dr, err := repo.Draft(ctx)
				if err != nil {
					t.Fatalf("load draft: %v", err)
				}
				insRec := doUIFormPost(srv, "/draft/nodes/n_boss/insert-before", cookie, csrfTok, url.Values{
					"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
					"kind":           {"and"},
				}, false)
				if insRec.Code != http.StatusSeeOther {
					t.Fatalf("insert-before kind=and status = %d, want 303; body=%.200s", insRec.Code, insRec.Body.String())
				}
				dr, err = repo.Draft(ctx)
				if err != nil {
					t.Fatalf("load draft after insert-before: %v", err)
				}
				wf, err := ir.Parse(dr.IRJSON)
				if err != nil {
					t.Fatalf("parse draft IR: %v", err)
				}
				andID := string(wf.RootID)
				if wf.Nodes[wf.RootID] == nil || wf.Nodes[wf.RootID].Type != ir.TypeAnd {
					t.Fatalf("expected root And node after insert-before, got %+v", wf.Nodes[wf.RootID])
				}

				// Add a third branch so both branch-add and branch-delete forms render alongside open-lane /draft/nodes forms.
				addBranchRec := doUIFormPost(srv, "/draft/nodes/"+andID+"/branches", cookie, csrfTok, url.Values{
					"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
					"op":             {"add"},
					"label":          {"Lane 3"},
				}, false)
				if addBranchRec.Code != http.StatusSeeOther {
					t.Fatalf("add third branch status = %d, want 303; body=%.200s", addBranchRec.Code, addBranchRec.Body.String())
				}
				return srv, cookie, andID, []string{
					"/draft/nodes/" + andID,
					"/draft/nodes/" + andID + "/branches",
					"/draft/nodes/" + andID + "/delete",
					"/draft/nodes",
				}
			},
		},
		{
			name: "integration",
			setup: func(t *testing.T) (*Server, *http.Cookie, string, []string) {
				srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, nil)
				user, cookie, csrfTok := seedNamedUser(t, database, sessions, "open-int-forms", false)
				repo := database.ForUser(user.ID)
				ctx := context.Background()

				seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Active Slack", integration.ConnectionInput{
					URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/ACTIVE999"),
				})
				if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
					t.Fatalf("initial GET / status = %d, want 200", rec.Code)
				}
				dr, err := repo.Draft(ctx)
				if err != nil {
					t.Fatalf("load draft: %v", err)
				}
				loadEmpty := doUIFormPost(srv, "/templates/load", cookie, csrfTok, url.Values{
					"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
					"template":       {"empty"},
				}, false)
				if loadEmpty.Code != http.StatusSeeOther {
					t.Fatalf("load empty template status = %d, want 303; body=%.200s", loadEmpty.Code, loadEmpty.Body.String())
				}
				dr, err = repo.Draft(ctx)
				if err != nil {
					t.Fatalf("load empty draft: %v", err)
				}
				addInt := doUIFormPost(srv, "/draft/nodes", cookie, csrfTok, url.Values{
					"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
					"parent_id":      {""},
					"branch_id":      {""},
					"kind":           {"integration"},
				}, false)
				if addInt.Code != http.StatusSeeOther {
					t.Fatalf("add kind=integration status = %d, want 303; body=%.200s", addInt.Code, addInt.Body.String())
				}
				dr, err = repo.Draft(ctx)
				if err != nil {
					t.Fatalf("load draft after integration add: %v", err)
				}
				wf, err := ir.Parse(dr.IRJSON)
				if err != nil {
					t.Fatalf("parse draft IR: %v", err)
				}
				intID := string(wf.RootID)
				if wf.Nodes[wf.RootID] == nil || wf.Nodes[wf.RootID].Type != ir.TypeIntegration {
					t.Fatalf("expected root Integration node, got %+v", wf.Nodes[wf.RootID])
				}
				return srv, cookie, intID, []string{
					"/draft/nodes/" + intID,
					"/draft/nodes/" + intID + "/delete",
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, cookie, nodeID, reqActions := tc.setup(t)
			rec := doUIRequest(srv, http.MethodGet, "/?edit="+url.QueryEscape(nodeID), cookie, "", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /?edit=%s status = %d, want 200", nodeID, rec.Code)
			}
			assertBoardFragmentFormsAligned(t, rec.Body.String(), reqActions)
		})
	}
}

func TestBoardScroll_EmptyTreeRootFormUsesOuterMorphAndSyncReplace(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)
	ctx := context.Background()

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", rec.Code)
	}
	dr, err := repo.Draft(ctx)
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}
	loadEmpty := doUIFormPost(srv, "/templates/load", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		"template":       {"empty"},
	}, false)
	if loadEmpty.Code != http.StatusSeeOther {
		t.Fatalf("load empty template status = %d, want 303; body=%.200s", loadEmpty.Code, loadEmpty.Body.String())
	}

	dr, err = repo.Draft(ctx)
	if err != nil {
		t.Fatalf("load empty draft: %v", err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse empty draft IR: %v", err)
	}
	if len(wf.Nodes) != 0 {
		t.Fatalf("expected 0 nodes in empty template draft, got %d", len(wf.Nodes))
	}

	rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / on empty tree status = %d, want 200", rec.Code)
	}

	assertBoardFragmentFormsAligned(t, rec.Body.String(), []string{
		"/draft/nodes",
	})
}

// -----------------------------------------------------------------------------
// 3. Board response headers and HTMX partial/full routing
// -----------------------------------------------------------------------------

func TestBoardScroll_PlainGetBoardReturnsFullPageWithHeaders(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}

	assertFullBoardPage(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_PlainGetBoardEditReturnsFullPageWithHeaders(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", rec.Code)
	}

	rec := doUIRequest(srv, http.MethodGet, "/?edit=n_boss", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=n_boss status = %d, want 200", rec.Code)
	}

	assertFullBoardPage(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)

	toggles := findPegTogglesByNodeID(t, rec.Body.String())
	toggle, ok := toggles["n_boss"]
	if !ok {
		t.Fatalf("missing .peg-toggle link for open node n_boss")
	}
	assertOpenPegToggle(t, toggle, "n_boss")
}

func TestBoardScroll_HTMXPartialGetBoardReturnsFragmentWithHeaders(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", map[string]string{
		"HX-Request":      "true",
		"HX-Request-Type": "partial",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTMX partial GET / status = %d, want 200", rec.Code)
	}

	assertPartialBoardFragment(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_HTMXFullGetBoardReturnsFullPageWithHeaders(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", map[string]string{
		"HX-Request":      "true",
		"HX-Request-Type": "full",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTMX full GET / status = %d, want 200", rec.Code)
	}

	assertFullBoardPage(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_HTMXHistoryRestoreGetBoardReturnsFullPageWithHeaders(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", map[string]string{
		"HX-Request":                 "true",
		"HX-History-Restore-Request": "true",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTMX history-restore GET / status = %d, want 200", rec.Code)
	}

	assertFullBoardPage(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_HTMXHistoryRestoreOverridesPartialRequestType(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", rec.Code)
	}

	rec := doUIRequest(srv, http.MethodGet, "/?edit=n_boss", cookie, "", map[string]string{
		"HX-Request":                 "true",
		"HX-Request-Type":            "partial",
		"HX-History-Restore-Request": "true",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTMX history-restore GET /?edit=n_boss status = %d, want 200", rec.Code)
	}

	assertFullBoardPage(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_HTMXPartialEditExpandAndCollapse(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	if rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET / status = %d, want 200", rec.Code)
	}
	nodeIDs := sortedWorkflowNodeIDs(t, database, user.ID)
	targetID := nodeIDs[0]
	siblingID := nodeIDs[1]

	partialHdrs := map[string]string{
		"HX-Request":      "true",
		"HX-Request-Type": "partial",
	}

	openRec := doUIRequest(srv, http.MethodGet, "/?edit="+url.QueryEscape(targetID), cookie, "", partialHdrs)
	if openRec.Code != http.StatusOK {
		t.Fatalf("HTMX partial GET /?edit=%s status = %d, want 200", targetID, openRec.Code)
	}
	assertPartialBoardFragment(t, openRec.Body.String())
	assertBoardCacheAndVaryHeaders(t, openRec)

	openToggles := findPegTogglesByNodeID(t, openRec.Body.String())
	if toggle, ok := openToggles[targetID]; !ok {
		t.Fatalf("missing .peg-toggle for %q in partial expand response", targetID)
	} else {
		assertOpenPegToggle(t, toggle, targetID)
	}
	if siblingToggle, ok := openToggles[siblingID]; !ok {
		t.Errorf("missing .peg-toggle for sibling %q in partial expand response", siblingID)
	} else {
		assertClosedPegToggle(t, siblingToggle, siblingID)
	}

	closeRec := doUIRequest(srv, http.MethodGet, "/", cookie, "", partialHdrs)
	if closeRec.Code != http.StatusOK {
		t.Fatalf("HTMX partial GET / status = %d, want 200", closeRec.Code)
	}
	assertPartialBoardFragment(t, closeRec.Body.String())
	assertBoardCacheAndVaryHeaders(t, closeRec)

	closedToggles := findPegTogglesByNodeID(t, closeRec.Body.String())
	if toggle, ok := closedToggles[targetID]; !ok {
		t.Fatalf("missing .peg-toggle for %q in partial collapse response", targetID)
	} else {
		assertClosedPegToggle(t, toggle, targetID)
	}
}

func TestBoardScroll_HTMXNodeMutation422ReturnsPartialWithHeaders(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	rev := seedTwoLaneAndDraft(t, database, user.ID)

	// Deleting a branch from a 2-lane And node violates minimum-2-branches validation and returns 422.
	rec := doUIFormPost(srv, "/draft/nodes/n_and/branches", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(rev, 10)},
		"op":             {"delete"},
		"branch_id":      {"b2"},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /draft/nodes/n_and/branches at min=2 status = %d, want 422; body=%.200s", rec.Code, rec.Body.String())
	}

	assertPartialBoardFragment(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_HTMXPublish422ReturnsPartialWithHeaders(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	rev := seedTwoLaneAndDraft(t, database, user.ID)

	// Two parallel placement lanes fail publish validation with 422.
	rec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(rev, 10)},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /workflow/publish on invalid draft status = %d, want 422; body=%.200s", rec.Code, rec.Body.String())
	}

	assertPartialBoardFragment(t, rec.Body.String())
	assertBoardCacheAndVaryHeaders(t, rec)
}

// -----------------------------------------------------------------------------
// 4. Expired or missing session and RBAC revocation on HTMX vs non-HTMX
// -----------------------------------------------------------------------------

func TestBoardScroll_UnauthenticatedGetBoardRedirects303WithoutHXRedirect(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)

	rec := doUIRequest(srv, http.MethodGet, "/", nil, "", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated GET / status = %d, want 303", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/login" {
		t.Errorf("Location = %q, want %q", got, "/login")
	}
	if got := rec.Header().Get("HX-Redirect"); got != "" {
		t.Errorf("HX-Redirect = %q, want empty on non-HTMX redirect", got)
	}
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_UnauthenticatedHXRequestFalseRedirects303(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)

	rec := doUIRequest(srv, http.MethodGet, "/", nil, "", map[string]string{
		"HX-Request": "false",
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated GET / with HX-Request: false status = %d, want 303", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/login" {
		t.Errorf("Location = %q, want %q", got, "/login")
	}
	if got := rec.Header().Get("HX-Redirect"); got != "" {
		t.Errorf("HX-Redirect = %q, want empty when HX-Request is false", got)
	}
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_UnauthenticatedHTMXGetBoardReturns204HXRedirect(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)

	rec := doUIRequest(srv, http.MethodGet, "/", nil, "", map[string]string{
		"HX-Request": "true",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("unauthenticated HTMX GET / status = %d, want 204; body=%.200s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("HX-Redirect"); got != "/login" {
		t.Errorf("HX-Redirect = %q, want %q", got, "/login")
	}
	if got := rec.Header().Get("Location"); got != "" {
		t.Errorf("Location = %q, want empty on 204 HTMX response", got)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("unauthenticated HTMX GET / body len = %d (%q), want empty body", rec.Body.Len(), rec.Body.String())
	}
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_InvalidSessionCookieHTMXEditReturns204HXRedirect(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, realCookie, _ := seedLoggedInUser(t, database, sessions, false)
	invalidCookie := &http.Cookie{Name: realCookie.Name, Value: "expired-or-invalid-session-token"}

	rec := doUIRequest(srv, http.MethodGet, "/?edit=n1", invalidCookie, "", map[string]string{
		"HX-Request":      "true",
		"HX-Request-Type": "partial",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("invalid-cookie HTMX GET /?edit=n1 status = %d, want 204; body=%.200s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("HX-Redirect"); got != "/login" {
		t.Errorf("HX-Redirect = %q, want %q", got, "/login")
	}
	if got := rec.Header().Get("Location"); got != "" {
		t.Errorf("Location = %q, want empty on 204 HTMX response", got)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("invalid-cookie HTMX GET /?edit=n1 body len = %d (%q), want empty body", rec.Body.Len(), rec.Body.String())
	}
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_InvalidSessionCookieNonHTMXEditRedirects303(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, realCookie, _ := seedLoggedInUser(t, database, sessions, false)
	invalidCookie := &http.Cookie{Name: realCookie.Name, Value: "expired-or-invalid-session-token"}

	rec := doUIRequest(srv, http.MethodGet, "/?edit=n1", invalidCookie, "", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("invalid-cookie non-HTMX GET /?edit=n1 status = %d, want 303", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/login" {
		t.Errorf("Location = %q, want %q", got, "/login")
	}
	if got := rec.Header().Get("HX-Redirect"); got != "" {
		t.Errorf("HX-Redirect = %q, want empty on non-HTMX redirect", got)
	}
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestBoardScroll_UnauthenticatedHTMXPostDraftNodesReturns204HXRedirect(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, realCookie, _ := seedLoggedInUser(t, database, sessions, false)

	cases := []struct {
		name   string
		cookie *http.Cookie
	}{
		{name: "missing_cookie", cookie: nil},
		{name: "invalid_cookie", cookie: &http.Cookie{Name: realCookie.Name, Value: "expired-or-invalid-session-token"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doUIRequest(srv, http.MethodPost, "/draft/nodes", tc.cookie, url.Values{
				"kind": {"rule"},
			}.Encode(), map[string]string{
				"Content-Type": "application/x-www-form-urlencoded",
				"HX-Request":   "true",
			})
			if rec.Code != http.StatusNoContent {
				t.Fatalf("HTMX POST /draft/nodes status = %d, want 204; body=%.200s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("HX-Redirect"); got != "/login" {
				t.Errorf("HX-Redirect = %q, want %q", got, "/login")
			}
			if got := rec.Header().Get("Location"); got != "" {
				t.Errorf("Location = %q, want empty on 204 HTMX response", got)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("HTMX POST /draft/nodes body len = %d (%q), want empty body", rec.Body.Len(), rec.Body.String())
			}
			assertBoardCacheAndVaryHeaders(t, rec)
		})
	}
}

func TestBoardScroll_UnauthenticatedNonHTMXPostDraftNodesReturns401(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, realCookie, _ := seedLoggedInUser(t, database, sessions, false)

	cases := []struct {
		name   string
		cookie *http.Cookie
	}{
		{name: "missing_cookie", cookie: nil},
		{name: "invalid_cookie", cookie: &http.Cookie{Name: realCookie.Name, Value: "expired-or-invalid-session-token"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doUIRequest(srv, http.MethodPost, "/draft/nodes", tc.cookie, url.Values{
				"kind": {"rule"},
			}.Encode(), map[string]string{
				"Content-Type": "application/x-www-form-urlencoded",
			})
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("non-HTMX POST /draft/nodes status = %d, want 401; body=%.200s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("HX-Redirect"); got != "" {
				t.Errorf("HX-Redirect = %q, want empty on non-HTMX 401", got)
			}
		})
	}
}

func TestBoardScroll_UnauthenticatedHTMXGalSearchReturns204HXRedirect(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, realCookie, _ := seedLoggedInUser(t, database, sessions, false)

	cases := []struct {
		name   string
		cookie *http.Cookie
	}{
		{name: "missing_cookie", cookie: nil},
		{name: "invalid_cookie", cookie: &http.Cookie{Name: realCookie.Name, Value: "expired-or-invalid-session-token"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doUIRequest(srv, http.MethodGet, "/gal/search?mode=from&node=n_boss&q=a", tc.cookie, "", map[string]string{
				"HX-Request": "true",
			})
			if rec.Code != http.StatusNoContent {
				t.Fatalf("HTMX GET /gal/search status = %d, want 204; body=%.200s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("HX-Redirect"); got != "/login" {
				t.Errorf("HX-Redirect = %q, want %q", got, "/login")
			}
			if got := rec.Header().Get("Location"); got != "" {
				t.Errorf("Location = %q, want empty on 204 HTMX response", got)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("HTMX GET /gal/search body len = %d (%q), want empty body", rec.Body.Len(), rec.Body.String())
			}
		})
	}
}

func TestBoardScroll_UnauthenticatedNonHTMXGalSearchReturns401(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, realCookie, _ := seedLoggedInUser(t, database, sessions, false)

	cases := []struct {
		name   string
		cookie *http.Cookie
	}{
		{name: "missing_cookie", cookie: nil},
		{name: "invalid_cookie", cookie: &http.Cookie{Name: realCookie.Name, Value: "expired-or-invalid-session-token"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doUIRequest(srv, http.MethodGet, "/gal/search?mode=from&node=n_boss&q=a", tc.cookie, "", nil)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("non-HTMX GET /gal/search status = %d, want 401; body=%.200s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("HX-Redirect"); got != "" {
				t.Errorf("HX-Redirect = %q, want empty on non-HTMX 401", got)
			}
		})
	}
}

func TestBoardScroll_RBACRevokedHTMXGetBoardReturns403HXRedirectAndClearsCookie(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	ctx := context.Background()

	u, err := database.CreateUser(ctx, db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       "sub-" + t.Name(),
		ADImmutableID: "ad-" + t.Name(),
		EntraOID:      "oid-" + t.Name(),
		Email:         "revoked@example.com",
		DisplayName:   "Revoked User",
		IsAdmin:       false,
		InRBACGroup:   false,
	})
	if err != nil {
		t.Fatalf("create RBAC-revoked user: %v", err)
	}
	sessRec := httptest.NewRecorder()
	if _, err := sessions.CreateSession(ctx, sessRec, u.ID); err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionCookie := sessRec.Result().Cookies()[0]

	rec := doUIRequest(srv, http.MethodGet, "/", sessionCookie, "", map[string]string{
		"HX-Request": "true",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("RBAC-revoked HTMX GET / status = %d, want 403; body=%.200s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("HX-Redirect"); got != "/login?err=missing_rbac" {
		t.Errorf("HX-Redirect = %q, want %q", got, "/login?err=missing_rbac")
	}
	if rec.Body.Len() != 0 {
		t.Errorf("RBAC-revoked HTMX GET / body len = %d (%q), want empty body", rec.Body.Len(), rec.Body.String())
	}

	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie.Name && (c.MaxAge < 0 || c.Value == "") {
			cleared = true
			break
		}
	}
	if !cleared {
		t.Errorf("expected session cookie %q to be cleared (MaxAge < 0 or empty value), got Set-Cookie=%v", sessionCookie.Name, rec.Header().Values("Set-Cookie"))
	}
}
