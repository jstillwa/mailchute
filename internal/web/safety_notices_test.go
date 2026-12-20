package web

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
	"golang.org/x/net/html"
)

func htmlNodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur == nil {
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(b.String())
}

func findElementByID(doc *html.Node, wantID string) *html.Node {
	var found *html.Node
	walkHTML(doc, func(n *html.Node) {
		if found != nil || n.Type != html.ElementNode {
			return
		}
		if id, ok := htmlAttr(n, "id"); ok && id == wantID {
			found = n
		}
	})
	return found
}

func findElementsByClass(root *html.Node, cls string) []*html.Node {
	var out []*html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type == html.ElementNode && hasHTMLClass(n, cls) {
			out = append(out, n)
		}
	})
	return out
}

func saveDraftWorkflow(t *testing.T, srv *Server, userID string, wf *ir.Workflow) int64 {
	t.Helper()
	raw, err := ir.Marshal(wf)
	if err != nil {
		t.Fatalf("ir.Marshal: %v", err)
	}
	repo := srv.db.ForUser(userID)
	var rev int64
	if dr, err := repo.Draft(context.Background()); err == nil {
		rev = dr.Revision
	}
	savedRev, err := repo.SaveDraft(context.Background(), rev, raw, "seed safety notice test")
	if err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	return savedRev
}

func assertSafetyNoticeLink(t *testing.T, a *html.Node, wantID ir.NodeID, wantLabel string) {
	t.Helper()
	if a.Data != "a" {
		t.Fatalf("expected <a>, got <%s>", a.Data)
	}
	if got := htmlNodeText(a); got != wantLabel {
		t.Errorf("link text = %q, want %q", got, wantLabel)
	}
	wantAttrs := map[string]string{
		"href":           "/?edit=" + string(wantID) + "#node-" + string(wantID),
		"hx-get":         "/?edit=" + string(wantID),
		"hx-target":      "#board-fragment",
		"hx-swap":        "outerMorph",
		"hx-sync":        "#board-fragment:replace",
		"data-jump-node": string(wantID),
	}
	for k, want := range wantAttrs {
		got, ok := htmlAttr(a, k)
		if !ok || got != want {
			t.Errorf("link attr %s = %q (present=%v), want %q", k, got, ok, want)
		}
	}
}

func TestSafetyNoticesCollapsibleTitlesDetailsAndLinks(t *testing.T) {
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, true, nil)
	user, cookie, csrf := seedLoggedInUser(t, database, sessions, false)

	jiraConn := seedConnectionDirect(t, database, ks, reg, user.ID, "jira", "ITSM Cloud", integration.ConnectionInput{
		SiteHost: "acme.atlassian.net",
		Email:    "bot@acme.com",
		APIToken: config.Secret("JIRA_TEST_TOKEN"),
	})
	slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Ops Escalation", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/SECRET123"),
	})

	t.Run("single ai_integration notice starts collapsed with human-readable labels, Jira detail, and links", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "erp_decider",
			Nodes: map[ir.NodeID]*ir.Node{
				"erp_decider": {
					ID:    "erp_decider",
					Type:  ir.TypeDecider,
					Title: "Classify ERP Alerts",
					Decider: &ir.Decider{
						Mode:        ir.ModeYesNo,
						Question:    "Is this an ERP failure?",
						YesCriteria: "Failure or outage alert.",
						NoCriteria:  "Routine digest.",
						Threshold:   60,
						YesNextID:   "n_255266b9",
						NoNextID:    "n_keep",
					},
				},
				"n_255266b9": {
					ID:    "n_255266b9",
					Type:  ir.TypeIntegration,
					Title: "Open ERP Incident",
					Integration: &ir.Integration{
						ConnectionID:    jiraConn.ID,
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "Alert",
						Params: map[string]string{
							"project_key":       "ITSM",
							"service_desk_id":   "4",
							"request_type_id":   "17",
							"request_type_name": "ERP Support",
						},
					},
				},
				"n_keep": {
					ID:     "n_keep",
					Type:   ir.TypeAction,
					Title:  "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
		rev := saveDraftWorkflow(t, srv, user.ID, wf)

		rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d", rec.Code)
		}
		body := rec.Body.String()
		doc := parseHTMLDoc(t, body)

		details := findElementByID(doc, "safety-notices-details")
		if details == nil {
			t.Fatalf("missing #safety-notices-details")
		}
		if _, isOpen := htmlAttr(details, "open"); isOpen {
			t.Fatalf("#safety-notices-details must be collapsed by default")
		}
		summary := findElementByID(doc, "safety-notices-summary")
		if summary == nil {
			t.Fatalf("missing #safety-notices-summary")
		}
		summaryTitles := findElementsByClass(summary, "safety-notices-title")
		if len(summaryTitles) == 0 {
			t.Fatalf("missing .safety-notices-title inside #safety-notices-summary")
		}
		if got := htmlNodeText(summaryTitles[0]); got != "Safety notice on your sorting tree" {
			t.Errorf("summary title = %q, want singular phrasing", got)
		}
		summaryCounts := findElementsByClass(summary, "safety-notices-count")
		if len(summaryCounts) == 0 {
			t.Fatalf("missing .safety-notices-count inside #safety-notices-summary")
		}
		if got := htmlNodeText(summaryCounts[0]); got != "1" {
			t.Errorf("summary count = %q, want 1", got)
		}

		list := findElementsByClass(details, "safety-notices-list")
		if len(list) != 1 {
			t.Fatalf("expected 1 .safety-notices-list, got %d", len(list))
		}
		liText := htmlNodeText(list[0])
		for _, rawID := range []string{"erp_decider", "n_255266b9"} {
			if strings.Contains(liText, rawID) {
				t.Errorf("notice text leaked raw node ID %q: %q", rawID, liText)
			}
		}
		if !strings.Contains(liText, "ITSM Cloud · ITSM · ERP Support") {
			t.Errorf("notice text missing Jira/JSM detail: %q", liText)
		}

		links := findElementsByClass(list[0], "safety-notice-link")
		if len(links) != 2 {
			t.Fatalf("expected 2 links for ai_integration, got %d", len(links))
		}
		assertSafetyNoticeLink(t, links[0], "erp_decider", "Classify ERP Alerts")
		assertSafetyNoticeLink(t, links[1], "n_255266b9", "Open ERP Incident")

		// Clicking either notice link works with and without HX-Request.
		for _, htmx := range []bool{false, true} {
			hdrs := map[string]string{}
			if htmx {
				hdrs["HX-Request"] = "true"
			}
			jumpRec := doUIRequest(srv, http.MethodGet, "/?edit=n_255266b9", cookie, "", hdrs)
			if jumpRec.Code != http.StatusOK {
				t.Fatalf("GET /?edit=n_255266b9 (htmx=%v) = %d", htmx, jumpRec.Code)
			}
			jumpDoc := parseHTMLDoc(t, jumpRec.Body.String())
			card := findElementByID(jumpDoc, "node-n_255266b9")
			if card == nil || !hasHTMLClass(card, "peg") || !hasHTMLClass(card, "is-open") {
				t.Fatalf("GET /?edit=n_255266b9 (htmx=%v) did not open target card .peg.is-open#node-n_255266b9", htmx)
			}
		}

		// Publishing a single warning displays the human-readable plain text with detail.
		pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrf, url.Values{
			"draft_revision": {strconv.FormatInt(rev, 10)},
		}, true)
		if pubRec.Code != http.StatusOK {
			t.Fatalf("POST /workflow/publish = %d: %s", pubRec.Code, pubRec.Body.String())
		}
		pubBody := pubRec.Body.String()
		pubDoc := parseHTMLDoc(t, pubBody)
		wantWarn := `AI step "Classify ERP Alerts" can trigger integration "Open ERP Incident" (ITSM Cloud · ITSM · ERP Support)`
		if !strings.Contains(htmlNodeText(pubDoc), wantWarn) {
			t.Errorf("publish warning missing %q", wantWarn)
		}
		warnBanners := findElementsByClass(pubDoc, "banner--warn")
		if len(warnBanners) == 0 {
			t.Fatalf("missing .banner--warn on publish response")
		}
		if strings.Contains(htmlNodeText(warnBanners[0]), "erp_decider") {
			t.Errorf("publish warning banner leaked raw node ID erp_decider")
		}
	})

	t.Run("multiple notices show plural summary, all warning kinds, and publish count summary", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "dec_multi",
			Nodes: map[ir.NodeID]*ir.Node{
				"dec_multi": {
					ID:    "dec_multi",
					Type:  ir.TypeDecider,
					Title: "Sort Incidents",
					Decider: &ir.Decider{
						Mode:        ir.ModeYesNo,
						Question:    "Needs action?",
						YesCriteria: "Yes",
						NoCriteria:  "No",
						Threshold:   50,
						YesNextID:   "and_both",
						NoNextID:    "act_del",
					},
				},
				"and_both": {
					ID:    "and_both",
					Type:  ir.TypeAnd,
					Title: "Notify and File",
					And: &ir.And{
						Branches: []ir.AndBranch{
							{ID: "b1", Label: "Slack", NextID: "int_slack"},
							{ID: "b2", Label: "Keep", NextID: "act_keep"},
						},
					},
				},
				"int_slack": {
					ID:    "int_slack",
					Type:  ir.TypeIntegration,
					Title: "Ops Escalation",
					Integration: &ir.Integration{
						ConnectionID:    slackConn.ID,
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "Ping",
						IncludeBody:     true,
					},
				},
				"act_keep": {
					ID:     "act_keep",
					Type:   ir.TypeAction,
					Title:  "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
				"act_del": {
					ID:     "act_del",
					Type:   ir.TypeAction,
					Title:  "Remove Spam",
					Action: &ir.Action{Placement: ir.PlacementDelete},
				},
			},
		}
		rev := saveDraftWorkflow(t, srv, user.ID, wf)

		rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d", rec.Code)
		}
		doc := parseHTMLDoc(t, rec.Body.String())
		details := findElementByID(doc, "safety-notices-details")
		if details == nil {
			t.Fatalf("missing #safety-notices-details")
		}
		if _, isOpen := htmlAttr(details, "open"); isOpen {
			t.Fatalf("#safety-notices-details must start collapsed")
		}
		summary := findElementByID(doc, "safety-notices-summary")
		if summary == nil {
			t.Fatalf("missing #safety-notices-summary")
		}
		summaryTitles := findElementsByClass(summary, "safety-notices-title")
		if len(summaryTitles) == 0 {
			t.Fatalf("missing .safety-notices-title inside #safety-notices-summary")
		}
		if got := htmlNodeText(summaryTitles[0]); got != "Safety notices on your sorting tree" {
			t.Errorf("summary title = %q, want plural phrasing", got)
		}
		summaryCounts := findElementsByClass(summary, "safety-notices-count")
		if len(summaryCounts) == 0 {
			t.Fatalf("missing .safety-notices-count inside #safety-notices-summary")
		}
		if got := htmlNodeText(summaryCounts[0]); got != "3" {
			t.Errorf("summary count = %q, want 3", got)
		}

		lists := findElementsByClass(details, "safety-notices-list")
		if len(lists) != 1 {
			t.Fatalf("expected 1 .safety-notices-list, got %d", len(lists))
		}
		items := []*html.Node{}
		walkHTML(lists[0], func(n *html.Node) {
			if n.Type == html.ElementNode && n.Data == "li" {
				items = append(items, n)
			}
		})
		if len(items) != 3 {
			t.Fatalf("expected 3 notice items, got %d", len(items))
		}

		// ai_integration + include_body on int_slack, ai_delete on act_del.
		intLinks := findElementsByClass(items[0], "safety-notice-link")
		if len(intLinks) != 2 {
			t.Fatalf("item 0 expected 2 links, got %d", len(intLinks))
		}
		assertSafetyNoticeLink(t, intLinks[0], "dec_multi", "Sort Incidents")
		assertSafetyNoticeLink(t, intLinks[1], "int_slack", "Ops Escalation")
		// Step title matches connection name "Ops Escalation", so it must not be duplicated.
		if strings.Contains(htmlNodeText(items[0]), "(Ops Escalation)") {
			t.Errorf("duplicate connection name should be omitted: %q", htmlNodeText(items[0]))
		}
		if !strings.Contains(htmlNodeText(items[0]), "(slack)") {
			t.Errorf("expected provider fallback detail (slack) when conn name matches title: %q", htmlNodeText(items[0]))
		}

		bodyLinks := findElementsByClass(items[1], "safety-notice-link")
		if len(bodyLinks) != 1 {
			t.Fatalf("item 1 (include_body) expected 1 link, got %d", len(bodyLinks))
		}
		assertSafetyNoticeLink(t, bodyLinks[0], "int_slack", "Ops Escalation")
		if strings.Contains(htmlNodeText(items[1]), "(Ops Escalation)") {
			t.Errorf("duplicate connection name should be omitted on include_body: %q", htmlNodeText(items[1]))
		}

		delLinks := findElementsByClass(items[2], "safety-notice-link")
		if len(delLinks) != 2 {
			t.Fatalf("item 2 (ai_delete) expected 2 links, got %d", len(delLinks))
		}
		assertSafetyNoticeLink(t, delLinks[0], "dec_multi", "Sort Incidents")
		assertSafetyNoticeLink(t, delLinks[1], "act_del", "Remove Spam")

		pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrf, url.Values{
			"draft_revision": {strconv.FormatInt(rev, 10)},
		}, true)
		if pubRec.Code != http.StatusOK {
			t.Fatalf("POST /workflow/publish = %d: %s", pubRec.Code, pubRec.Body.String())
		}
		pubText := htmlNodeText(parseHTMLDoc(t, pubRec.Body.String()))
		wantCountMsg := "Published with 3 safety notices — expand Safety notices below to review."
		if !strings.Contains(pubText, wantCountMsg) {
			t.Errorf("publish multi-warning flash missing %q", wantCountMsg)
		}
	})

	t.Run("blank or whitespace titles fall back gracefully to node IDs", func(t *testing.T) {
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "dec_blank",
			Nodes: map[ir.NodeID]*ir.Node{
				"dec_blank": {
					ID:    "dec_blank",
					Type:  ir.TypeDecider,
					Title: "   ",
					Decider: &ir.Decider{
						Mode:        ir.ModeYesNo,
						Question:    "Delete?",
						YesCriteria: "Yes",
						NoCriteria:  "No",
						Threshold:   50,
						YesNextID:   "act_blank_del",
					},
				},
				"act_blank_del": {
					ID:     "act_blank_del",
					Type:   ir.TypeAction,
					Title:  "",
					Action: &ir.Action{Placement: ir.PlacementDelete},
				},
			},
		}
		saveDraftWorkflow(t, srv, user.ID, wf)

		rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d", rec.Code)
		}
		doc := parseHTMLDoc(t, rec.Body.String())
		details := findElementByID(doc, "safety-notices-details")
		if details == nil {
			t.Fatalf("missing #safety-notices-details")
		}
		links := findElementsByClass(details, "safety-notice-link")
		if len(links) != 2 {
			t.Fatalf("expected 2 fallback links, got %d", len(links))
		}
		assertSafetyNoticeLink(t, links[0], "dec_blank", "dec_blank")
		assertSafetyNoticeLink(t, links[1], "act_blank_del", "act_blank_del")
	})

	t.Run("detail omits duplicate connection name for Jira and handles missing connections", func(t *testing.T) {
		connByID := map[string]db.IntegrationConnection{
			"c_jira": {ID: "c_jira", Name: "ERP Desk", Provider: "jira"},
			"c_wh":   {ID: "c_wh", Name: "Pager Webhook", Provider: "webhook"},
		}
		jiraNode := &ir.Node{
			Type:  ir.TypeIntegration,
			Title: "ERP Desk Ticket",
			Integration: &ir.Integration{
				ConnectionID: "c_jira",
				Params: map[string]string{
					"project_key": "ERP",
					"issue_type":  "Bug",
				},
			},
		}
		if got := integrationWarningDetail(jiraNode, jiraNode.Title, connByID); got != "ERP · Bug" {
			t.Errorf("jira dup-name detail = %q, want %q", got, "ERP · Bug")
		}
		jiraProjectOnly := jiraNode.Clone()
		jiraProjectOnly.Integration.Params = map[string]string{"project_key": "ERP"}
		if got := integrationWarningDetail(jiraProjectOnly, "Create Ticket", connByID); got != "ERP Desk · ERP" {
			t.Errorf("jira project-only detail = %q, want %q", got, "ERP Desk · ERP")
		}
		jiraRTFallback := jiraNode.Clone()
		jiraRTFallback.Integration.Params = map[string]string{"project_key": "ERP", "request_type_id": "42"}
		if got := integrationWarningDetail(jiraRTFallback, "Create Ticket", connByID); got != "ERP Desk · ERP · 42" {
			t.Errorf("jira rt-id fallback detail = %q, want %q", got, "ERP Desk · ERP · 42")
		}
		whNode := &ir.Node{
			Type:        ir.TypeIntegration,
			Title:       "Pager Webhook",
			Integration: &ir.Integration{ConnectionID: "c_wh"},
		}
		if got := integrationWarningDetail(whNode, whNode.Title, connByID); got != "" {
			t.Errorf("webhook dup conn+provider detail = %q, want empty", got)
		}
		missingNode := &ir.Node{
			Type:        ir.TypeIntegration,
			Title:       "Orphan",
			Integration: &ir.Integration{ConnectionID: "c_missing"},
		}
		if got := integrationWarningDetail(missingNode, missingNode.Title, connByID); got != "" {
			t.Errorf("missing conn detail = %q, want empty", got)
		}
	})
}
