package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
)

type draftStore interface {
	Draft(ctx context.Context) (db.Draft, error)
	SaveDraft(ctx context.Context, expectedRevision int64, irJSON []byte, summary string) (int64, error)
	SetDraftDeck(ctx context.Context, deckJSON []byte) error
}

func (s *Server) ensureDraft(ctx context.Context, user db.User) (db.Draft, *ir.Workflow, error) {
	return s.ensureDraftWithStore(ctx, user, s.db.ForUser(user.ID))
}

func (s *Server) ensureDraftWithStore(ctx context.Context, user db.User, repo draftStore) (db.Draft, *ir.Workflow, error) {
	dr, err := repo.Draft(ctx)
	if errors.Is(err, db.ErrNotFound) {
		wf, tErr := ir.Template("boss_jev")
		if tErr != nil {
			return db.Draft{}, nil, tErr
		}
		irBytes, mErr := ir.Marshal(wf)
		if mErr != nil {
			return db.Draft{}, nil, mErr
		}
		_, sErr := repo.SaveDraft(ctx, 0, irBytes, "Starter workflow")
		lostRace := errors.Is(sErr, db.ErrRevisionConflict)
		if sErr != nil && !lostRace {
			return db.Draft{}, nil, sErr
		}
		dr, err = repo.Draft(ctx)
		if err != nil {
			return db.Draft{}, nil, err
		}
		wf, err = ir.Parse(dr.IRJSON)
		if err != nil {
			return db.Draft{}, nil, err
		}
		if !lostRace && len(dr.DeckJSON) == 0 && s.coach != nil {
			if emails, gErr := s.coach.GenerateSampleDeck(ctx, user.ID, wf); gErr == nil && len(emails) > 0 {
				deckBytes, _ := json.Marshal(storedDeckState{Emails: emails, Landings: map[string]string{}})
				if dErr := repo.SetDraftDeck(ctx, deckBytes); dErr != nil {
					logWarn(s.logger, "web: save starter deck failed", dErr)
				} else {
					dr.DeckJSON = deckBytes
				}
			}
		}
		return dr, wf, nil
	}
	if err != nil {
		return db.Draft{}, nil, err
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		return db.Draft{}, nil, err
	}
	return dr, wf, nil
}

func (s *Server) handleBoardGet(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	s.renderBoardView(w, r, user, sess, boardRenderOpts{
		Status: http.StatusOK,
		OKMsg:  s.verifiedBanner(r, sess, "ok"),
		ErrMsg: s.verifiedBanner(r, sess, "err"),
		Warn:   s.verifiedBanner(r, sess, "warn"),
		Toast:  s.verifiedBanner(r, sess, "toast"),
		Tpl:    strings.TrimSpace(r.URL.Query().Get("tpl")),
		Email:  strings.TrimSpace(r.URL.Query().Get("email")),
		Step:   parseIntQuery(r, "step", 0),
		Drop:   r.URL.Query().Get("drop") == "1",
		EditID: ir.NodeID(strings.TrimSpace(r.URL.Query().Get("edit"))),
	})
}

type boardRenderOpts struct {
	Status         int
	OKMsg          string
	ErrMsg         string
	ChuteErrMsg    string
	ChuteOpen      bool
	AssistantOpen  bool
	AssistantError string
	Warn           string
	Toast          string
	Tpl            string
	Email          string
	Step           int
	Drop           bool
	EditID         ir.NodeID
	OverrideWF     *ir.Workflow
	OverrideRev    *int64
	JiraEditor     *jiraEditorVM
	FieldErrors    map[string]string
}

func isHTMXPartial(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true" &&
		r.Header.Get("HX-Request-Type") != "full" &&
		r.Header.Get("HX-History-Restore-Request") != "true"
}

func (s *Server) renderBoardWithStatus(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	status int,
	okMsg, errMsg, warnMsg string,
) {
	s.renderBoardView(w, r, user, sess, boardRenderOpts{
		Status: status,
		OKMsg:  okMsg,
		ErrMsg: errMsg,
		Warn:   warnMsg,
		EditID: ir.NodeID(strings.TrimSpace(r.URL.Query().Get("edit"))),
	})
}

func (s *Server) buildBoardViewModel(
	ctx context.Context,
	r *http.Request,
	user db.User,
	sess db.Session,
	opts boardRenderOpts,
) (boardVM, error) {
	repo := s.db.ForUser(user.ID)

	dr, wf, err := s.ensureDraft(ctx, user)
	if err != nil {
		return boardVM{}, err
	}
	draftRev := dr.Revision
	if opts.OverrideWF != nil {
		wf = opts.OverrideWF
		if opts.OverrideRev != nil {
			draftRev = *opts.OverrideRev
		}
	}

	var pending *pendingCoachState
	if len(dr.PendingCoachJSON) > 0 {
		var pc pendingCoachState
		if json.Unmarshal(dr.PendingCoachJSON, &pc) == nil {
			pc.Digest = pendingCoachDigest(dr.PendingCoachJSON)
			pending = &pc
		}
	}

	versions, vErr := repo.ListVersions(ctx)
	if vErr != nil {
		logWarn(s.logger, "web: list workflow versions failed", vErr)
	}
	var activeVer *db.WorkflowVersion
	var prevVer *db.WorkflowVersion
	hasUnpublished := true
	for i := range versions {
		v := versions[i]
		if v.IsActive && activeVer == nil {
			activeVer = &v
			if bytes.Equal(bytes.TrimSpace(v.IRJSON), bytes.TrimSpace(dr.IRJSON)) {
				hasUnpublished = false
			}
		} else if !v.IsActive && prevVer == nil {
			prevVer = &v
		}
	}

	hist, hErr := repo.DraftHistory(ctx)
	if hErr != nil {
		logWarn(s.logger, "web: list draft history failed", hErr)
	}
	editID := opts.EditID
	csrfTok := s.sessions.CSRFToken(sess)

	deckState := decodeDeckState(dr.DeckJSON)
	binCounts := make(map[string]int)
	for _, dest := range deckState.Landings {
		binCounts[dest]++
	}

	binNames := ir.CollectBins(wf)
	binsVM := make([]binVM, 0, len(binNames))
	for _, bName := range binNames {
		binsVM = append(binsVM, binVM{Name: bName, Count: binCounts[bName]})
	}

	selectedID := opts.Email
	if selectedID == "" && deckState.LastDrop != nil {
		selectedID = deckState.LastDrop.Email.ID
	}
	if selectedID == "" && len(deckState.Emails) > 0 {
		selectedID = deckState.Emails[0].ID
	}

	deckItems := make([]deckItemVM, 0, len(deckState.Emails))
	for _, em := range deckState.Emails {
		deckItems = append(deckItems, deckItemVM{
			Email:     em,
			Selected:  em.ID == selectedID,
			LandedBin: deckState.Landings[em.ID],
		})
	}

	deckSummary := "Click Generate test emails to create path-coverage samples."
	if len(deckItems) > 0 {
		deckSummary = fmt.Sprintf("%d test emails covering your tree.", len(deckItems))
	}

	var lastDropVM *dropTraceVM
	shownSteps := 0
	nextStep := 1
	if deckState.LastDrop != nil {
		total := len(deckState.LastDrop.Steps)
		reqStep := opts.Step
		if reqStep <= 0 {
			reqStep = total
		}
		if reqStep > total {
			reqStep = total
		}
		shownSteps = reqStep
		if reqStep < total {
			nextStep = reqStep + 1
		} else {
			nextStep = 1
		}
		visible := deckState.LastDrop.Steps
		if shownSteps < total && total > 0 {
			visible = deckState.LastDrop.Steps[:shownSteps]
		}
		lastDropVM = &dropTraceVM{
			Email:               deckState.LastDrop.Email,
			VisibleSteps:        visible,
			Folder:              deckState.LastDrop.Folder,
			Summary:             deckState.LastDrop.Summary,
			IntegrationPreviews: deckState.LastDrop.IntegrationPreviews,
		}
	}

	var inspector *inspectorVM
	if inspectID := strings.TrimSpace(r.URL.Query().Get("inspect")); inspectID != "" {
		curDigest := draftIRDigest(dr.IRJSON)
		if deckState.LastDrop != nil &&
			deckState.LastDrop.Email.ID == inspectID &&
			deckState.LastDrop.DraftRevision == dr.Revision &&
			deckState.LastDrop.IRDigest == curDigest {
			inspector = buildInspectorVM(deckState.LastDrop.Email, deckState.LastDrop.Steps, deckState.LastDrop.Summary)
		} else {
			var target *coach.SampleEmail
			for i := range deckState.Emails {
				if deckState.Emails[i].ID == inspectID {
					target = &deckState.Emails[i]
					break
				}
			}
			if target == nil && deckState.LastDrop != nil && deckState.LastDrop.Email.ID == inspectID {
				em := deckState.LastDrop.Email
				target = &em
			}
			if target != nil {
				res, tErr := s.traceSampleEmail(ctx, user.ID, wf, *target)
				if tErr == nil {
					inspector = buildInspectorVM(*target, res.Steps, res.Summary)
				} else {
					inspector = buildInspectorVM(*target, nil, "Trace unavailable: "+tErr.Error())
				}
			}
		}
	}

	warnings := ir.PublishWarnings(wf)
	draftIssues := extractAllProblemMessages(ir.Validate(wf))
	connWarnings := s.activeWorkflowConnectionWarnings(ctx, repo, activeVer)
	userConns, cErr := repo.ListConnections(ctx)
	if cErr != nil {
		logWarn(s.logger, "web: list connections failed", cErr)
	}
	galSummary, gErr := s.db.ListGALSummary(ctx)
	if gErr != nil {
		logWarn(s.logger, "web: list GAL summary failed", gErr)
	}
	assistantOpen := opts.AssistantOpen || r.URL.Query().Get("assistant") == "open"
	chuteOpen := opts.ChuteOpen || opts.Drop || opts.Step > 0 || opts.ChuteErrMsg != "" ||
		r.URL.Query().Get("chute") == "open" || r.URL.Query().Get("drop") == "1" || r.URL.Query().Get("step") != ""
	var jiraEditor *jiraEditorVM
	if opts.JiraEditor != nil && opts.JiraEditor.NodeID == string(editID) {
		jiraEditor = opts.JiraEditor
	} else if editID != "" {
		if n := wf.Nodes[editID]; n != nil && n.Type == ir.TypeIntegration && n.Integration != nil {
			q := r.URL.Query()
			jiraRefresh := q.Get("jira_refresh") == "1" || strings.TrimSpace(q.Get("param_mode")) != ""
			origConnID := n.Integration.ConnectionID
			connID := origConnID
			if jiraRefresh && q.Has("connection_id") {
				connID = strings.TrimSpace(q.Get("connection_id"))
			}
			var selConn db.IntegrationConnection
			for _, c := range userConns {
				if c.ID == connID && c.Status != db.ConnDeleted {
					selConn = c
					break
				}
			}
			if jiraRefresh {
				if q.Has("draft_revision") {
					if v, pErr := strconv.ParseInt(strings.TrimSpace(q.Get("draft_revision")), 10, 64); pErr == nil {
						draftRev = v
					} else {
						draftRev = -1
					}
				}
				wf = wf.Clone()
				nCopy := wf.Nodes[editID]
				if q.Has("title") {
					nCopy.Title = strings.TrimSpace(q.Get("title"))
				}
				if q.Has("title_template") {
					nCopy.Integration.TitleTemplate = strings.TrimSpace(q.Get("title_template"))
				}
				if q.Has("message_template") {
					nCopy.Integration.MessageTemplate = strings.TrimSpace(q.Get("message_template"))
				}
				if q.Has("connection_id") {
					nCopy.Integration.ConnectionID = connID
				}
				if q.Has("include_body") {
					nCopy.Integration.IncludeBody = q.Get("include_body") == "1" && selConn.ID != "" && s.allowsBody(selConn.Provider)
				} else if selConn.ID == "" || !s.allowsBody(selConn.Provider) {
					nCopy.Integration.IncludeBody = false
				}
				if q.Has("continue_next") {
					nCopy.Integration.ContinueNext = q.Get("continue_next") == "1"
				}
			}
			if selConn.ID != "" && selConn.Provider == "jira" {
				var savedParams map[string]string
				if origConnID == selConn.ID {
					savedParams = n.Integration.Params
				}
				if jiraRefresh {
					jiraForm := parseJiraEditorForm(q, selConn.ID)
					if !s.allowJiraPickerRequest(user.ID) {
						jiraEditor = jiraForm.preserveVM(string(editID), selConn.ID, jiraRateLimitNoticeText, s.disableThreadComments)
					} else {
						jiraEditor = s.loadJiraEditorVM(ctx, jiraForm.editorInput(string(editID), selConn, user.ID, savedParams, opts.FieldErrors["params"]))
					}
				} else {
					jiraEditor = s.loadJiraEditorVM(ctx, jiraEditorInput{
						NodeID:      string(editID),
						Conn:        selConn,
						UserID:      user.ID,
						SavedParams: savedParams,
						FieldError:  opts.FieldErrors["params"],
					})
				}
			} else {
				jiraEditor = &jiraEditorVM{NodeID: string(editID)}
			}
		}
	}
	rootVM := buildTreeVM(wf, editID, opts.FieldErrors, pending, galSummary, draftRev, csrfTok, s.allowsBody, jiraEditor, userConns...)
	return boardVM{
		pageChrome: pageChrome{
			ShowTopbar:     true,
			SectionLabel:   "Sorting board",
			ActiveNav:      "board",
			DisableHistory: true,
			User:           user,
			CSRFToken:      csrfTok,
		},
		BoardError:             opts.ErrMsg,
		BoardWarn:              opts.Warn,
		BoardOK:                opts.OKMsg,
		ChuteError:             opts.ChuteErrMsg,
		ChuteOpen:              chuteOpen,
		Templates:              ir.Templates(),
		SelectedTemplate:       opts.Tpl,
		DraftRevision:          draftRev,
		HasUnpublishedChanges:  hasUnpublished,
		ActiveVersion:          activeVer,
		PreviousVersion:        prevVer,
		CanUndo:                len(hist) > 0,
		PublishWarnings:        buildPublishWarningVMs(wf, warnings, userConns),
		DraftIssues:            draftIssues,
		ConnectionWarnings:     connWarnings,
		Toast:                  opts.Toast,
		Assistant:              buildAssistantVM(dr, wf, csrfTok, assistantOpen, opts.AssistantError),
		Root:                   rootVM,
		Bins:                   binsVM,
		Deck:                   deckItems,
		DeckSummary:            deckSummary,
		SelectedEmailID:        selectedID,
		LastDrop:               lastDropVM,
		ShownSteps:             shownSteps,
		NextStep:               nextStep,
		AutoAnimate:            opts.Drop,
		Inspector:              inspector,
		ShowTutorial:           user.TutorialSeenAt == "" && inspector == nil,
		ThreadCommentsDisabled: s.disableThreadComments,
	}, nil
}

func (s *Server) renderBoardView(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	opts boardRenderOpts,
) {
	vm, err := s.buildBoardViewModel(r.Context(), r, user, sess, opts)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "unable to load workflow draft", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", "private, no-store")

	status := opts.Status
	if status == 0 {
		status = http.StatusOK
	}
	if isHTMXPartial(r) {
		s.templates.renderBlock(w, status, "board.html", "board_fragment", vm)
		return
	}
	s.templates.render(w, status, "board.html", vm)
}

func (s *Server) respondBoardSuccess(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	opts boardRenderOpts,
	redirectTarget string,
) {
	if isHTMXPartial(r) {
		opts.Status = http.StatusOK
		s.renderBoardView(w, r, user, sess, opts)
		return
	}
	http.Redirect(w, r, redirectTarget, http.StatusSeeOther)
}

func (s *Server) existingDraftNodeID(ctx context.Context, user db.User, nodeID ir.NodeID) ir.NodeID {
	if nodeID == "" {
		return ""
	}
	if _, wf, err := s.ensureDraft(ctx, user); err == nil && wf.Nodes[nodeID] != nil {
		return nodeID
	}
	return ""
}

func (s *Server) renderNodeBoardError(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	status int,
	errMsg string,
	nodeID ir.NodeID,
	wf *ir.Workflow,
) {
	editID := ir.NodeID("")
	if nodeID != "" && wf != nil && wf.Nodes[nodeID] != nil {
		editID = nodeID
	}
	s.renderBoardView(w, r, user, sess, boardRenderOpts{
		Status: status,
		ErrMsg: errMsg,
		EditID: editID,
	})
}

func (s *Server) saveDraftOrConflict(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	expectedRev int64,
	nextWF *ir.Workflow,
	summary string,
	opts boardRenderOpts,
	redirectTarget string,
) {
	s.saveDraftOrConflictThen(w, r, user, sess, expectedRev, nextWF, summary, opts, redirectTarget, nil)
}

func (s *Server) saveDraftOrConflictThen(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	expectedRev int64,
	nextWF *ir.Workflow,
	summary string,
	opts boardRenderOpts,
	redirectTarget string,
	onSaved func(),
) {
	renderErr := func(status int, msg string) {
		editID := ir.NodeID(strings.TrimSpace(r.URL.Query().Get("edit")))
		if opts.EditID != "" {
			editID = s.existingDraftNodeID(r.Context(), user, opts.EditID)
		}
		s.renderBoardView(w, r, user, sess, boardRenderOpts{
			Status: status,
			ErrMsg: msg,
			EditID: editID,
		})
	}
	irBytes, err := ir.Marshal(nextWF)
	if err != nil {
		renderErr(http.StatusUnprocessableEntity, err.Error())
		return
	}
	repo := s.db.ForUser(user.ID)
	if _, err := repo.SaveDraft(r.Context(), expectedRev, irBytes, summary); err != nil {
		if errors.Is(err, db.ErrRevisionConflict) {
			renderErr(http.StatusConflict, "Another tab updated your draft — reloaded the latest version.")
			return
		}
		logWarn(s.logger, "web: save draft failed", err)
		renderErr(http.StatusInternalServerError, "Could not save draft.")
		return
	}
	if onSaved != nil {
		onSaved()
	}
	s.respondBoardSuccess(w, r, user, sess, opts, redirectTarget)
}

func parseDraftRevision(r *http.Request) int64 {
	raw := strings.TrimSpace(r.FormValue("draft_revision"))
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return -1
	}
	return v
}

func (s *Server) handleTemplateLoad(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	expectedRev := parseDraftRevision(r)
	tplID := strings.TrimSpace(r.FormValue("template"))
	wf, err := ir.Template(tplID)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusBadRequest, "", "Unknown template selected.", "")
		return
	}
	target := s.signedRedirectURL(sess, "/", url.Values{"tpl": {tplID}}, "toast", "Loaded template "+tplID)
	s.saveDraftOrConflictThen(w, r, user, sess, expectedRev, wf, "Load template "+tplID, boardRenderOpts{
		Tpl:   tplID,
		Toast: "Loaded template " + tplID,
	}, target, func() {
		if err := s.db.ForUser(user.ID).SetPendingCoach(r.Context(), nil); err != nil {
			logWarn(s.logger, "web: clear pending coach after template load failed", err)
		}
	})
}

func (s *Server) applyInitialIntegrationDefaults(ctx context.Context, userID string, node *ir.Node) {
	if node == nil || node.Type != ir.TypeIntegration || node.Integration == nil {
		return
	}
	conns, err := s.db.ForUser(userID).ListConnections(ctx)
	if err != nil {
		return
	}
	for _, c := range conns {
		if c.Status == db.ConnActive {
			node.Integration.ConnectionID = c.ID
			if c.Provider == "jira" && s.allowsBody(c.Provider) {
				node.Integration.IncludeBody = true
			}
			return
		}
	}
}

func (s *Server) handleNodeAdd(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	expectedRev := parseDraftRevision(r)
	if expectedRev == 0 {
		expectedRev = dr.Revision
	}

	parentID := ir.NodeID(strings.TrimSpace(r.FormValue("parent_id")))
	branchID := strings.TrimSpace(r.FormValue("branch_id"))
	kind := strings.TrimSpace(r.FormValue("kind"))

	node, err := newNodeForKind(kind, false)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusBadRequest, "", err.Error(), "")
		return
	}
	s.applyInitialIntegrationDefaults(r.Context(), user.ID, node)
	nextWF, err := ir.AddChild(wf, parentID, branchID, node)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", err.Error(), "")
		return
	}

	target := s.signedRedirectURL(sess, "/", url.Values{"edit": {string(node.ID)}}, "toast", "Added "+node.Title) + "#node-" + string(node.ID)
	s.saveDraftOrConflict(w, r, user, sess, expectedRev, nextWF, "Add "+node.Title, boardRenderOpts{
		EditID: node.ID,
		Toast:  "Added " + node.Title,
	}, target)
}

func (s *Server) handleNodeInsertBefore(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	_, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	targetID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	expectedRev := parseDraftRevision(r)
	kind := strings.TrimSpace(r.FormValue("kind"))

	node, err := newNodeForKind(kind, true)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusBadRequest, "", err.Error(), "")
		return
	}
	s.applyInitialIntegrationDefaults(r.Context(), user.ID, node)
	nextWF, err := ir.InsertBefore(wf, targetID, node)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", err.Error(), "")
		return
	}

	target := s.signedRedirectURL(sess, "/", url.Values{"edit": {string(node.ID)}}, "toast", "Inserted "+node.Title) + "#node-" + string(node.ID)
	s.saveDraftOrConflict(w, r, user, sess, expectedRev, nextWF, "Insert "+node.Title, boardRenderOpts{
		EditID: node.ID,
		Toast:  "Inserted " + node.Title,
	}, target)
}

func (s *Server) handleNodeUpdate(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	_, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	nodeID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	node := wf.Nodes[nodeID]
	if node == nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusNotFound, "", "Step not found.", "")
		return
	}
	expectedRev := parseDraftRevision(r)
	if err := r.ParseForm(); err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusBadRequest, "Invalid form input.", nodeID, wf)
		return
	}

	title := strings.TrimSpace(r.FormValue("title"))
	patch := ir.NodePatch{Title: &title}

	switch node.Type {
	case ir.TypeRule:
		fld := ir.RuleField(strings.TrimSpace(r.FormValue("field")))
		val := strings.TrimSpace(r.FormValue("value"))
		if !fld.TakesValue() {
			val = ""
		} else if fld == ir.FieldFromGroup && !strings.HasPrefix(val, "dept:") && !strings.HasPrefix(val, "group:") {
			if gr := strings.TrimSpace(r.FormValue("group_ref")); gr != "" {
				val = gr
			}
		}
		patch.Field = &fld
		patch.Value = &val

	case ir.TypeDecider:
		switch node.Decider.Mode {
		case ir.ModeChoice:
			caution := ir.Caution(strings.TrimSpace(r.FormValue("caution")))
			patch.Caution = &caution
			for _, bid := range r.Form["bucket_id"] {
				bName := strings.TrimSpace(r.FormValue("bucket_name_" + bid))
				bDesc := strings.TrimSpace(r.FormValue("bucket_desc_" + bid))
				bEx := strings.TrimSpace(r.FormValue("bucket_example_" + bid))
				bNot := strings.TrimSpace(r.FormValue("bucket_nothere_" + bid))
				patch.Buckets = append(patch.Buckets, ir.BucketPatch{
					ID:          bid,
					Name:        &bName,
					Description: &bDesc,
					Example:     &bEx,
					NotHere:     &bNot,
				})
			}

		case ir.ModeYesNo:
			q := strings.TrimSpace(r.FormValue("question"))
			yc := strings.TrimSpace(r.FormValue("yes_criteria"))
			nc := strings.TrimSpace(r.FormValue("no_criteria"))
			th, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("threshold")))
			patch.Question = &q
			patch.YesCriteria = &yc
			patch.NoCriteria = &nc
			patch.Threshold = &th

		case ir.ModeScale:
			q := strings.TrimSpace(r.FormValue("question"))
			hl := strings.TrimSpace(r.FormValue("high_label"))
			ll := strings.TrimSpace(r.FormValue("low_label"))
			sp, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("split_at")))
			levels := make([]string, 0)
			for _, line := range strings.Split(r.FormValue("levels"), "\n") {
				if t := strings.TrimSpace(line); t != "" {
					levels = append(levels, t)
				}
			}
			patch.Question = &q
			patch.HighLabel = &hl
			patch.LowLabel = &ll
			patch.SplitAt = &sp
			patch.Levels = levels
			patch.LevelsSet = true
		}

	case ir.TypeAction:
		pl := ir.Placement(strings.TrimSpace(r.FormValue("placement")))
		fld := strings.TrimSpace(r.FormValue("folder"))
		if pl != ir.PlacementMoveFolder {
			fld = ""
		}
		cat := strings.TrimSpace(r.FormValue("category"))
		mr := r.FormValue("mark_read") == "1"
		fl := r.FormValue("flag") == "1"
		tr := r.FormValue("track_thread") == "1"
		// "Modify only & continue" (PlacementNone) always continues rather than
		// silently becoming a terminal STOP card.
		cn := pl == ir.PlacementNone
		if cn {
			tr = false
		}
		patch.Placement = &pl
		patch.Folder = &fld
		patch.Category = &cat
		patch.MarkRead = &mr
		patch.Flag = &fl
		patch.TrackThread = &tr
		patch.ContinueNext = &cn

	case ir.TypeAnd:
		if node.And != nil {
			for _, bid := range r.Form["branch_id"] {
				lbl := strings.TrimSpace(r.FormValue("branch_label_" + bid))
				if lbl != "" {
					patch.AndBranches = append(patch.AndBranches, ir.AndBranchPatch{
						ID:    bid,
						Label: &lbl,
					})
				}
			}
		}

	case ir.TypeIntegration:
		connID := strings.TrimSpace(r.FormValue("connection_id"))
		titleTmpl := strings.TrimSpace(r.FormValue("title_template"))
		msgTmpl := strings.TrimSpace(r.FormValue("message_template"))
		rawIncBody := r.FormValue("include_body") == "1"
		incBody := false
		contNext := r.FormValue("continue_next") == "1"
		jiraForm := parseJiraEditorForm(r.Form, connID)

		submittedParams := make(map[string]string)
		if jiraForm.projectKey != "" {
			submittedParams["project_key"] = jiraForm.projectKey
		}
		if jiraForm.requestTypeID != "" || jiraForm.paramMode == "jsm" || jiraForm.serviceDeskID != "" {
			if jiraForm.serviceDeskID != "" {
				submittedParams["service_desk_id"] = jiraForm.serviceDeskID
			}
			if jiraForm.requestTypeID != "" {
				submittedParams["request_type_id"] = jiraForm.requestTypeID
			}
		} else if jiraForm.issueType != "" {
			submittedParams["issue_type"] = jiraForm.issueType
		}
		if jiraForm.threadComments {
			submittedParams["thread_comments"] = "1"
		}

		makeOverride := func() *ir.Workflow {
			ov := wf.Clone()
			if n := ov.Nodes[nodeID]; n != nil {
				n.Title = title
				if n.Integration == nil {
					n.Integration = &ir.Integration{}
				}
				n.Integration.ConnectionID = connID
				n.Integration.TitleTemplate = titleTmpl
				n.Integration.MessageTemplate = msgTmpl
				n.Integration.IncludeBody = incBody
				n.Integration.ContinueNext = contNext
				n.Integration.Params = submittedParams
			}
			return ov
		}

		if r.FormValue("jira_refresh") == "1" {
			var ovJira *jiraEditorVM
			status := http.StatusOK
			errMsg := ""
			if connID != "" {
				conn, cErr := s.db.ForUser(user.ID).GetConnection(r.Context(), connID)
				if cErr != nil && !errors.Is(cErr, db.ErrNotFound) {
					logWarn(s.logger, "web: load connection for jira refresh failed", cErr)
					status = http.StatusInternalServerError
					errMsg = "Could not load selected integration connection."
					ovJira = &jiraEditorVM{
						NodeID:      string(nodeID),
						ErrorNotice: errMsg,
					}
				} else if cErr != nil || conn.Status == db.ConnDeleted {
					ovJira = &jiraEditorVM{
						NodeID:      string(nodeID),
						ErrorNotice: "Selected connection was not found or has been deleted.",
					}
					errMsg = ovJira.ErrorNotice
				} else {
					incBody = rawIncBody && s.allowsBody(conn.Provider)
					if !rawIncBody && !r.Form.Has("include_body") &&
						conn.Provider == "jira" && s.allowsBody(conn.Provider) &&
						jiraForm.loadedConnID != conn.ID &&
						(node.Integration == nil || conn.ID != node.Integration.ConnectionID) {
						prevAllowsBody := false
						if node.Integration != nil && node.Integration.ConnectionID != "" {
							if prevConn, pErr := s.db.ForUser(user.ID).GetConnection(r.Context(), node.Integration.ConnectionID); pErr == nil && prevConn.Status != db.ConnDeleted {
								prevAllowsBody = s.allowsBody(prevConn.Provider)
							}
						}
						if !prevAllowsBody {
							incBody = true
						}
					}
					if conn.Provider == "jira" {
						if !s.allowJiraPickerRequest(user.ID) {
							status = http.StatusTooManyRequests
							errMsg = jiraRateLimitNoticeText
							ovJira = jiraForm.preserveVM(string(nodeID), conn.ID, jiraRateLimitNoticeText, s.disableThreadComments)
						} else {
							var savedParams map[string]string
							if node.Integration != nil && node.Integration.ConnectionID == conn.ID {
								savedParams = node.Integration.Params
							}
							ovJira = s.loadJiraEditorVM(r.Context(), jiraForm.editorInput(string(nodeID), conn, user.ID, savedParams, ""))
						}
					} else {
						ovJira = &jiraEditorVM{NodeID: string(nodeID)}
					}
				}
			} else {
				ovJira = &jiraEditorVM{NodeID: string(nodeID)}
			}
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status:      status,
				ErrMsg:      errMsg,
				EditID:      nodeID,
				OverrideWF:  makeOverride(),
				OverrideRev: &expectedRev,
				JiraEditor:  ovJira,
			})
			return
		}

		if connID == "" {
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status:      http.StatusUnprocessableEntity,
				ErrMsg:      "Select an active integration connection.",
				EditID:      nodeID,
				OverrideWF:  makeOverride(),
				OverrideRev: &expectedRev,
				FieldErrors: map[string]string{"connection_id": "Connection is required."},
			})
			return
		}
		conn, cErr := s.db.ForUser(user.ID).GetConnection(r.Context(), connID)
		if cErr != nil && !errors.Is(cErr, db.ErrNotFound) {
			logWarn(s.logger, "web: load connection for node update failed", cErr)
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status:      http.StatusInternalServerError,
				ErrMsg:      "Could not load selected integration connection.",
				EditID:      nodeID,
				OverrideWF:  makeOverride(),
				OverrideRev: &expectedRev,
			})
			return
		}
		if cErr != nil || conn.Status == db.ConnDeleted {
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status:      http.StatusUnprocessableEntity,
				ErrMsg:      "Selected connection was not found or has been deleted.",
				EditID:      nodeID,
				OverrideWF:  makeOverride(),
				OverrideRev: &expectedRev,
				FieldErrors: map[string]string{"connection_id": "Connection not available."},
			})
			return
		}
		incBody = rawIncBody && s.allowsBody(conn.Provider)

		params := make(map[string]string)
		isJSMMode := jiraForm.requestTypeID != "" || jiraForm.paramMode == "jsm" || jiraForm.serviceDeskID != "" || len(jiraForm.renderedIDs) > 0 || len(jiraForm.fieldValues) > 0
		var savedParams map[string]string
		if conn.Provider == "jira" && node.Integration != nil && node.Integration.ConnectionID == conn.ID {
			savedParams = node.Integration.Params
		}
		renderJiraErr := func(status int, msg string, invalidFields map[string]bool, skipUpstreamReload bool) {
			var ovJira *jiraEditorVM
			if conn.Provider == "jira" {
				if skipUpstreamReload {
					ovJira = jiraForm.preserveVM(string(nodeID), conn.ID, msg, s.disableThreadComments)
					ovJira.FieldError = msg
					applyInvalidFields(ovJira, invalidFields)
				} else {
					in := jiraForm.editorInput(string(nodeID), conn, user.ID, savedParams, msg)
					in.PreserveUnknownRT = true
					in.InvalidFields = invalidFields
					ovJira = s.loadJiraEditorVM(r.Context(), in)
				}
			}
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status:      status,
				ErrMsg:      msg,
				EditID:      nodeID,
				OverrideWF:  makeOverride(),
				OverrideRev: &expectedRev,
				JiraEditor:  ovJira,
				FieldErrors: map[string]string{"params": msg},
			})
		}

		if conn.Provider == "jira" {
			if !s.allowJiraPickerRequest(user.ID) {
				renderJiraErr(http.StatusTooManyRequests, jiraRateLimitNoticeText, nil, true)
				return
			}
			if jiraForm.unsupportedRequired {
				renderJiraErr(http.StatusUnprocessableEntity, "This JSM Request Type has required fields that Mailchute does not support yet.", map[string]bool{"request_type_id": true}, false)
				return
			}

			wantThreadComments := resolveThreadComments(jiraForm.threadComments, jiraForm.threadCommentsPresent, savedParams)
			if isJSMMode {
				jsmParams, vErrMsg, invalidFields, rawErr := s.verifyAndBuildJSMParams(r.Context(), user.ID, conn, jiraForm.projectKey, jiraForm.serviceDeskID, jiraForm.requestTypeID, jiraForm.unsupportedRequired, jiraForm.renderedIDs, jiraForm.fieldValues)
				if vErrMsg != "" {
					if isTransientUpstreamErr(rawErr) &&
						savedParams != nil &&
						savedParams["request_type_id"] != "" &&
						jiraForm.projectKey == savedParams["project_key"] &&
						jiraForm.serviceDeskID == savedParams["service_desk_id"] &&
						jiraForm.requestTypeID == savedParams["request_type_id"] &&
						jsmFieldValuesUnchanged(savedParams, jiraForm.renderedIDs, jiraForm.fieldValues) {
						for k, v := range savedParams {
							params[k] = v
						}
					} else {
						status := http.StatusUnprocessableEntity
						if errors.Is(rawErr, errJiraMetaRateLimited) {
							status = http.StatusTooManyRequests
						}
						renderJiraErr(status, vErrMsg, invalidFields, shouldSkipUpstreamReload(rawErr))
						return
					}
				} else {
					params = jsmParams
				}
			} else {
				if jiraForm.projectKey != "" {
					params["project_key"] = jiraForm.projectKey
				}
				if jiraForm.issueType != "" {
					params["issue_type"] = jiraForm.issueType
				}
				if vErrMsg, invalidFields, rawErr := s.verifyJiraCreateFields(r.Context(), user.ID, conn, jiraForm.projectKey, jiraForm.issueType); vErrMsg != "" {
					status := http.StatusUnprocessableEntity
					if errors.Is(rawErr, errJiraMetaRateLimited) {
						status = http.StatusTooManyRequests
					}
					renderJiraErr(status, vErrMsg, invalidFields, shouldSkipUpstreamReload(rawErr))
					return
				}
				if wantThreadComments {
					if vErrMsg, invalidFields, confirmedUnsafe, rawErr := s.verifyStandardJiraThreadCommentsAllowed(r.Context(), user.ID, conn, jiraForm.projectKey); vErrMsg != "" {
						unchangedThreaded := !confirmedUnsafe &&
							savedParams != nil &&
							savedParams["project_key"] == jiraForm.projectKey &&
							savedParams["request_type_id"] == "" &&
							savedParams["thread_comments"] == "1"
						if !unchangedThreaded {
							status := http.StatusUnprocessableEntity
							if errors.Is(rawErr, errJiraMetaRateLimited) {
								status = http.StatusTooManyRequests
							}
							renderJiraErr(status, vErrMsg, invalidFields, shouldSkipUpstreamReload(rawErr))
							return
						}
					}
				}
			}
			// Apply thread_comments after every branch, including transient-outage fallback.
			if wantThreadComments {
				params["thread_comments"] = "1"
			} else {
				delete(params, "thread_comments")
			}
		}
		submittedParams = params

		if s.integrationRegistry != nil {
			if prov, ok := s.integrationRegistry.Get(conn.Provider); ok {
				if pErr := prov.ValidateNodeParams(params); pErr != nil {
					msg := pErr.Error()
					var invalidFields map[string]bool
					if errors.Is(pErr, integration.ErrInvalidNodeParams) {
						if conn.Provider == "jira" {
							msg = "Select a valid Jira space and issue type or JSM Request Type."
							invalidFields = jiraInvalidFieldsFromParams(isJSMMode, jiraForm.projectKey, jiraForm.requestTypeID, jiraForm.issueType)
						} else {
							msg = "Please check the integration parameters."
						}
					}
					renderJiraErr(http.StatusUnprocessableEntity, msg, invalidFields, false)
					return
				}
			}
		}

		patch.Integration = &ir.IntegrationPatch{
			ConnectionID:    &connID,
			TitleTemplate:   &titleTmpl,
			MessageTemplate: &msgTmpl,
			IncludeBody:     &incBody,
			ContinueNext:    &contNext,
			Params:          params,
			ParamsSet:       true,
		}
	}

	nextWF, updateErr := ir.UpdateNode(wf, nodeID, patch)
	var valErr error
	if updateErr == nil {
		// Validate only the edited node on draft save so cross-node issues (such as
		// two placement lanes under an And node) remain editable with the checklist banner.
		valErr = ir.ValidateNode(nextWF, nodeID)
	}
	if updateErr != nil || valErr != nil {
		err := updateErr
		if err == nil {
			err = valErr
		}
		override := nextWF
		if override == nil {
			override = wf.Clone()
			if n := override.Nodes[nodeID]; n != nil {
				n.Title = title
				if n.Action != nil {
					if patch.Placement != nil {
						n.Action.Placement = *patch.Placement
					}
					if patch.Folder != nil {
						n.Action.Folder = *patch.Folder
					}
					if patch.Category != nil {
						n.Action.Category = *patch.Category
					}
					if patch.MarkRead != nil {
						n.Action.MarkRead = *patch.MarkRead
					}
					if patch.Flag != nil {
						n.Action.Flag = *patch.Flag
					}
					if patch.TrackThread != nil {
						n.Action.TrackThread = *patch.TrackThread
					}
					if patch.ContinueNext != nil {
						n.Action.ContinueNext = *patch.ContinueNext || r.FormValue("continue_next") == "1"
					}
				}
				if n.And != nil {
					for _, bp := range patch.AndBranches {
						if bp.Label == nil {
							continue
						}
						for i := range n.And.Branches {
							if n.And.Branches[i].ID == bp.ID {
								n.And.Branches[i].Label = *bp.Label
							}
						}
					}
				}
				if n.Integration != nil && patch.Integration != nil {
					p := patch.Integration
					if p.ConnectionID != nil {
						n.Integration.ConnectionID = *p.ConnectionID
					}
					if p.TitleTemplate != nil {
						n.Integration.TitleTemplate = *p.TitleTemplate
					}
					if p.MessageTemplate != nil {
						n.Integration.MessageTemplate = *p.MessageTemplate
					}
					if p.IncludeBody != nil {
						n.Integration.IncludeBody = *p.IncludeBody
					}
					if p.ContinueNext != nil {
						n.Integration.ContinueNext = *p.ContinueNext
					}
					if p.ParamsSet {
						n.Integration.Params = p.Params
					}
				}
			}
		}
		fieldErrs := extractNodeFieldErrors(err, nodeID)
		if errors.Is(err, ir.ErrBranchOccupied) {
			switch node.Type {
			case ir.TypeIntegration:
				fieldErrs = map[string]string{
					"continue_next": "Delete the steps after this integration before turning off Continue to next step.",
				}
			case ir.TypeAction:
				fieldErrs = map[string]string{
					"placement": "Delete the steps after this action before changing it to a final destination.",
				}
			}
		}
		s.renderBoardView(w, r, user, sess, boardRenderOpts{
			Status:      http.StatusUnprocessableEntity,
			ErrMsg:      "Please check the highlighted fields below.",
			EditID:      nodeID,
			OverrideWF:  override,
			OverrideRev: &expectedRev,
			FieldErrors: fieldErrs,
		})
		return
	}

	target := s.signedRedirectURL(sess, "/", url.Values{"edit": {string(nodeID)}}, "toast", "Saved "+title) + "#node-" + string(nodeID)
	s.saveDraftOrConflict(w, r, user, sess, expectedRev, nextWF, "Edit "+title, boardRenderOpts{
		EditID: nodeID,
		Toast:  "Saved " + title,
	}, target)
}

func extractNodeFieldErrors(err error, nodeID ir.NodeID) map[string]string {
	out := make(map[string]string)
	var ve *ir.ValidationError
	if errors.As(err, &ve) {
		for _, p := range ve.Problems {
			if p.NodeID == nodeID && p.Field != "" {
				out[p.Field] = p.Message
			}
		}
	}
	if len(out) == 0 {
		out["title"] = err.Error()
	}
	return out
}

func (s *Server) handleNodeBuckets(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	_, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	nodeID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	expectedRev := parseDraftRevision(r)
	op := strings.TrimSpace(r.FormValue("op"))

	var nextWF *ir.Workflow
	var summary string
	switch op {
	case "add":
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			s.renderNodeBoardError(w, r, user, sess, http.StatusBadRequest, "Bucket name is required.", nodeID, wf)
			return
		}
		nextWF, err = ir.AddBucket(wf, nodeID, ir.Bucket{
			ID:          "b_" + randHex(4),
			Name:        name,
			Description: "Emails specifically belonging to " + name + ".",
		})
		summary = "Add bucket " + name
	case "delete":
		bid := strings.TrimSpace(r.FormValue("bucket_id"))
		nextWF, err = ir.DeleteBucket(wf, nodeID, bid)
		summary = "Remove bucket " + bid
	default:
		s.renderNodeBoardError(w, r, user, sess, http.StatusBadRequest, "Unknown bucket operation.", nodeID, wf)
		return
	}
	if err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusUnprocessableEntity, err.Error(), nodeID, wf)
		return
	}

	target := s.signedRedirectURL(sess, "/", url.Values{"edit": {string(nodeID)}}, "toast", summary) + "#node-" + string(nodeID)
	s.saveDraftOrConflict(w, r, user, sess, expectedRev, nextWF, summary, boardRenderOpts{
		EditID: nodeID,
		Toast:  summary,
	}, target)
}

func (s *Server) handleNodeAndBranches(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	_, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	nodeID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	expectedRev := parseDraftRevision(r)
	op := strings.TrimSpace(r.FormValue("op"))

	var nextWF *ir.Workflow
	var summary string
	switch op {
	case "add":
		lbl := strings.TrimSpace(r.FormValue("label"))
		if lbl == "" {
			if n := wf.Nodes[nodeID]; n != nil && n.And != nil {
				lbl = fmt.Sprintf("Lane %d", len(n.And.Branches)+1)
			} else {
				lbl = "New lane"
			}
		}
		nextWF, err = ir.AddAndBranch(wf, nodeID, ir.AndBranch{
			ID:    "b_" + randHex(3),
			Label: lbl,
		})
		summary = "Add branch " + lbl
	case "delete":
		bid := strings.TrimSpace(r.FormValue("branch_id"))
		nextWF, err = ir.DeleteAndBranch(wf, nodeID, bid)
		summary = "Remove branch " + bid
	default:
		s.renderNodeBoardError(w, r, user, sess, http.StatusBadRequest, "Unknown branch operation.", nodeID, wf)
		return
	}
	if err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusUnprocessableEntity, err.Error(), nodeID, wf)
		return
	}

	target := s.signedRedirectURL(sess, "/", url.Values{"edit": {string(nodeID)}}, "toast", summary) + "#node-" + string(nodeID)
	s.saveDraftOrConflict(w, r, user, sess, expectedRev, nextWF, summary, boardRenderOpts{
		EditID: nodeID,
		Toast:  summary,
	}, target)
}

func (s *Server) handleNodeImprove(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	nodeID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	if s.coach == nil {
		s.renderBoardView(w, r, user, sess, boardRenderOpts{
			Status: http.StatusServiceUnavailable,
			ErrMsg: "Coach is not configured.",
			EditID: s.existingDraftNodeID(r.Context(), user, nodeID),
		})
		return
	}
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}

	prop, err := s.coach.ImproveNode(r.Context(), user.ID, wf, nodeID)
	if err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusUnprocessableEntity, "Coach error: "+err.Error(), nodeID, wf)
		return
	}

	pcBytes, err := json.Marshal(pendingCoachState{
		NodeID:         nodeID,
		SourceRevision: dr.Revision,
		Proposal:       prop,
	})
	if err != nil {
		http.Error(w, "marshal coach proposal failed", http.StatusInternalServerError)
		return
	}
	if err := s.db.ForUser(user.ID).SetPendingCoach(r.Context(), pcBytes); err != nil {
		logWarn(s.logger, "web: save coach proposal failed", err)
		http.Error(w, "save coach proposal failed", http.StatusInternalServerError)
		return
	}

	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
		EditID: nodeID,
		Toast:  "Coach suggestions ready",
	}, s.signedRedirectURL(sess, "/", url.Values{"edit": {string(nodeID)}}, "toast", "Coach suggestions ready")+"#node-"+string(nodeID))
}

func pendingCoachDigest(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Server) handleNodeImproveApply(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	nodeID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	expectedRev := parseDraftRevision(r)
	submittedDigest := strings.TrimSpace(r.FormValue("proposal_digest"))

	var pc pendingCoachState
	if len(dr.PendingCoachJSON) == 0 || json.Unmarshal(dr.PendingCoachJSON, &pc) != nil || pc.NodeID != nodeID || pc.Proposal.After == nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusBadRequest, "No pending coach proposal for this step.", nodeID, wf)
		return
	}
	if pc.SourceRevision != dr.Revision || expectedRev != pc.SourceRevision {
		s.renderNodeBoardError(w, r, user, sess, http.StatusConflict, "Coach suggestions are out of date because your draft changed — run Make this better again.", nodeID, wf)
		return
	}
	actualDigest := pendingCoachDigest(dr.PendingCoachJSON)
	if submittedDigest == "" || subtle.ConstantTimeCompare([]byte(submittedDigest), []byte(actualDigest)) != 1 {
		s.renderNodeBoardError(w, r, user, sess, http.StatusConflict, "Coach suggestions changed because a newer suggestion was generated — review the latest suggestion and apply again.", nodeID, wf)
		return
	}

	nextWF := wf.Clone()
	nextWF.Nodes[nodeID] = pc.Proposal.After.Clone()
	if err := ir.Validate(nextWF); err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusUnprocessableEntity, err.Error(), nodeID, wf)
		return
	}

	irBytes, err := ir.Marshal(nextWF)
	if err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusUnprocessableEntity, err.Error(), nodeID, wf)
		return
	}
	if _, err := s.db.ForUser(user.ID).ApplyCoachProposal(r.Context(), expectedRev, dr.PendingCoachJSON, irBytes, "Apply coach suggestions"); err != nil {
		editID := s.existingDraftNodeID(r.Context(), user, nodeID)
		if errors.Is(err, db.ErrRevisionConflict) || errors.Is(err, db.ErrStaleProposal) {
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status: http.StatusConflict,
				ErrMsg: "Coach suggestions are out of date because your draft changed — run Make this better again.",
				EditID: editID,
			})
			return
		}
		logWarn(s.logger, "web: apply coach proposal failed", err)
		s.renderBoardView(w, r, user, sess, boardRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not apply coach suggestions.",
			EditID: editID,
		})
		return
	}

	target := s.signedRedirectURL(sess, "/", url.Values{"edit": {string(nodeID)}}, "toast", "Applied coach suggestions") + "#node-" + string(nodeID)
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
		EditID: nodeID,
		Toast:  "Applied coach suggestions",
	}, target)
}

func (s *Server) handleNodeDelete(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	_, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	nodeID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	expectedRev := parseDraftRevision(r)

	nextWF, err := ir.DeleteSubtree(wf, nodeID)
	if err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusUnprocessableEntity, err.Error(), nodeID, wf)
		return
	}
	irBytes, err := ir.Marshal(nextWF)
	if err != nil {
		s.renderNodeBoardError(w, r, user, sess, http.StatusUnprocessableEntity, err.Error(), nodeID, wf)
		return
	}
	if _, err := s.db.ForUser(user.ID).SaveDraft(r.Context(), expectedRev, irBytes, "Delete step "+string(nodeID)); err != nil {
		editID := s.existingDraftNodeID(r.Context(), user, nodeID)
		if errors.Is(err, db.ErrRevisionConflict) {
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status: http.StatusConflict,
				ErrMsg: "Another tab updated your draft — reloaded the latest version.",
				EditID: editID,
			})
			return
		}
		logWarn(s.logger, "web: delete step save draft failed", err)
		s.renderBoardView(w, r, user, sess, boardRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not save draft.",
			EditID: editID,
		})
		return
	}
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
		Toast: "Removed step",
	}, s.signedRedirectURL(sess, "/", nil, "toast", "Removed step"))
}

func (s *Server) handleDraftUndo(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	expectedRev := parseDraftRevision(r)
	repo := s.db.ForUser(user.ID)
	if _, err := repo.UndoDraft(r.Context(), expectedRev); err != nil {
		if errors.Is(err, db.ErrRevisionConflict) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusConflict, "", "Another tab updated your draft — reloaded the latest version.", "")
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{Toast: "Nothing to undo"}, s.signedRedirectURL(sess, "/", nil, "toast", "Nothing to undo"))
			return
		}
		logWarn(s.logger, "web: undo draft failed", err)
		s.renderBoardWithStatus(w, r, user, sess, http.StatusInternalServerError, "", "Undo failed.", "")
		return
	}
	if err := repo.SetPendingCoach(r.Context(), nil); err != nil {
		logWarn(s.logger, "web: clear pending coach after undo failed", err)
	}
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{Toast: "Undid last change"}, s.signedRedirectURL(sess, "/", nil, "toast", "Undid last change"))
}

func (s *Server) handleWorkflowPublish(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	expectedRev := parseDraftRevision(r)
	if expectedRev > 0 && dr.Revision != expectedRev {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusConflict, "", "Draft changed before publish — reloaded the latest version.", "")
		return
	}

	if vErr := ir.Validate(wf); vErr != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", vErr.Error(), "")
		return
	}
	if connErr := s.verifyWorkflowConnections(r.Context(), user.ID, s.db.ForUser(user.ID), wf, false); connErr != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", connErr.Error(), "")
		return
	}

	ver, err := s.db.ForUser(user.ID).PublishDraft(r.Context(), expectedRev)
	if err != nil {
		if errors.Is(err, db.ErrRevisionConflict) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusConflict, "", "Draft changed before publish — reloaded the latest version.", "")
			return
		}
		if errors.Is(err, db.ErrInvalidConnectionRef) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", "Workflow references a missing or deleted integration connection.", "")
			return
		}
		logWarn(s.logger, "web: publish draft failed", err)
		s.renderBoardWithStatus(w, r, user, sess, http.StatusInternalServerError, "", "Publish failed.", "")
		return
	}

	warnings := ir.PublishWarnings(wf)
	q := url.Values{}
	okMsg := fmt.Sprintf("Published version %d.", ver.VersionNum)
	toastMsg := fmt.Sprintf("Published v%d", ver.VersionNum)
	warnMsg := ""
	q.Set("ok", okMsg)
	q.Set("bmac_ok", s.signBanner(sess, "ok", okMsg))
	q.Set("toast", toastMsg)
	q.Set("bmac_toast", s.signBanner(sess, "toast", toastMsg))
	if len(warnings) > 0 {
		userConns, _ := s.db.ForUser(user.ID).ListConnections(r.Context())
		warningVMs := buildPublishWarningVMs(wf, warnings, userConns)
		if len(warningVMs) == 1 {
			warnMsg = warningVMs[0].PlainText
		} else {
			warnMsg = fmt.Sprintf("Published with %d safety notices — expand Safety notices below to review.", len(warningVMs))
		}
		q.Set("warn", warnMsg)
		q.Set("bmac_warn", s.signBanner(sess, "warn", warnMsg))
	}
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
		OKMsg: okMsg,
		Warn:  warnMsg,
		Toast: toastMsg,
	}, "/?"+q.Encode())
}

func (s *Server) handleWorkflowRevert(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	verID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("version_id")), 10, 64)
	if err != nil || verID <= 0 {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusBadRequest, "", "Invalid version selected.", "")
		return
	}
	repo := s.db.ForUser(user.ID)
	ver, err := repo.Version(r.Context(), verID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusNotFound, "", "Workflow version not found.", "")
			return
		}
		logWarn(s.logger, "web: load workflow version for revert failed", err)
		s.renderBoardWithStatus(w, r, user, sess, http.StatusInternalServerError, "", "Could not load workflow version.", "")
		return
	}
	wf, err := ir.Parse(ver.IRJSON)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", "Workflow version is invalid.", "")
		return
	}
	if connErr := s.verifyWorkflowConnections(r.Context(), user.ID, repo, wf, true); connErr != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", connErr.Error(), "")
		return
	}
	if err := repo.ActivateVersion(r.Context(), verID); err != nil {
		if errors.Is(err, db.ErrInvalidConnectionRef) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", "That version references a deleted or unavailable integration connection.", "")
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusNotFound, "", "Workflow version not found.", "")
			return
		}
		logWarn(s.logger, "web: revert workflow version failed", err)
		s.renderBoardWithStatus(w, r, user, sess, http.StatusInternalServerError, "", "Could not revert workflow version.", "")
		return
	}
	rq := url.Values{
		"ok":         {"Reverted live workflow version."},
		"bmac_ok":    {s.signBanner(sess, "ok", "Reverted live workflow version.")},
		"toast":      {"Reverted active version"},
		"bmac_toast": {s.signBanner(sess, "toast", "Reverted active version")},
	}
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
		OKMsg: "Reverted live workflow version.",
		Toast: "Reverted active version",
	}, "/?"+rq.Encode())
}

func (s *Server) handleWorkflowToggle(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	field := strings.TrimSpace(r.FormValue("field"))
	val := strings.TrimSpace(r.FormValue("value")) == "1"
	repo := s.db.ForUser(user.ID)

	var toastMsg string
	switch field {
	case "sorting_enabled":
		if err := repo.SetSortingEnabled(r.Context(), val); err != nil {
			logWarn(s.logger, "web: update sorting status failed", err)
			http.Error(w, "update sorting status failed", http.StatusInternalServerError)
			return
		}
		if val {
			toastMsg = "Sorting enabled"
		} else {
			toastMsg = "Sorting paused"
		}
		if s.onSortingChanged != nil {
			s.onSortingChanged(user.ID, val)
		}
	case "dry_run_only":
		if err := repo.SetDryRunOnly(r.Context(), val); err != nil {
			logWarn(s.logger, "web: update practice mode failed", err)
			http.Error(w, "update practice mode failed", http.StatusInternalServerError)
			return
		}
		if val {
			toastMsg = "Practice mode enabled"
		} else {
			toastMsg = "Live moves enabled"
		}
	default:
		http.Error(w, "unknown toggle field", http.StatusBadRequest)
		return
	}
	updatedUser, uErr := repo.User(r.Context())
	if uErr == nil {
		user = updatedUser
	}
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{Toast: toastMsg}, s.signedRedirectURL(sess, "/", nil, "toast", toastMsg))
}

func newNodeForKind(kind string, forInsertBefore bool) (*ir.Node, error) {
	id := ir.NodeID("n_" + randHex(4))
	switch kind {
	case "rule":
		return &ir.Node{
			ID: id, Type: ir.TypeRule, Title: "Check sender or subject",
			Rule: &ir.Rule{Field: ir.FieldFrom, Value: "boss@example.com"},
		}, nil
	case "choice":
		return &ir.Node{
			ID: id, Type: ir.TypeDecider, Title: "AI Pick One Folder",
			Decider: &ir.Decider{
				Mode:    ir.ModeChoice,
				Caution: ir.CautionBalanced,
				Buckets: []ir.Bucket{
					{ID: "b_" + randHex(3), Name: "Receipts & Bills", Description: "Order receipts, paid invoices, and shipping confirmations."},
					{ID: "b_" + randHex(3), Name: "Newsletters", Description: "Weekly digests, articles, and subscribed briefings."},
				},
			},
		}, nil
	case "yesno":
		return &ir.Node{
			ID: id, Type: ir.TypeDecider, Title: "AI Yes / No Check",
			Decider: &ir.Decider{
				Mode:        ir.ModeYesNo,
				Question:    "Does this email ask me personally to approve, pay, or reply?",
				YesCriteria: "Someone is asking me directly for a decision, approval, or reply.",
				NoCriteria:  "Informational update, receipt, or automated notice needing no reply.",
				Threshold:   55,
			},
		}, nil
	case "scale":
		return &ir.Node{
			ID: id, Type: ir.TypeDecider, Title: "AI Urgency Rating",
			Decider: &ir.Decider{
				Mode:     ir.ModeScale,
				Question: "How urgent is this email?",
				Levels: []string{
					"1 · Routine FYI or newsletter; can wait days",
					"2 · Normal work message; handle this week",
					"3 · Time-sensitive request or deadline today",
					"4 · Outage, declined payment, or urgent escalation right now",
				},
				SplitAt:   3,
				HighLabel: "Urgent (3–4)",
				LowLabel:  "Normal (1–2)",
			},
		}, nil
	case "action":
		if forInsertBefore {
			return &ir.Node{
				ID: id, Type: ir.TypeAction, Title: "Tag & Continue",
				Action: &ir.Action{Placement: ir.PlacementNone, Category: "Reviewed", ContinueNext: true},
			}, nil
		}
		return &ir.Node{
			ID: id, Type: ir.TypeAction, Title: "Keep in Inbox",
			Action: &ir.Action{Placement: ir.PlacementKeepInbox},
		}, nil
	case "and":
		return &ir.Node{
			ID: id, Type: ir.TypeAnd, Title: "Do All (AND)",
			And: &ir.And{
				Branches: []ir.AndBranch{
					{ID: "b1", Label: "Lane 1"},
					{ID: "b2", Label: "Lane 2"},
				},
			},
		}, nil
	case "integration":
		return &ir.Node{
			ID: id, Type: ir.TypeIntegration, Title: "Send Integration",
			Integration: &ir.Integration{
				TitleTemplate:   "{{subject}}",
				MessageTemplate: "{{body_preview}}",
				ContinueNext:    forInsertBefore,
			},
		}, nil
	default:
		return nil, fmt.Errorf("unknown step kind %q", kind)
	}
}

func extractAllProblemMessages(err error) []string {
	if err == nil {
		return nil
	}
	var ve *ir.ValidationError
	if errors.As(err, &ve) {
		out := make([]string, 0, len(ve.Problems))
		for _, p := range ve.Problems {
			out = append(out, p.Message)
		}
		return out
	}
	return []string{err.Error()}
}

func collectWorkflowConnectionIDs(wf *ir.Workflow) []string {
	if wf == nil {
		return nil
	}
	seen := make(map[string]bool)
	var ids []string
	for _, n := range wf.Nodes {
		if n != nil && n.Type == ir.TypeIntegration && n.Integration != nil && n.Integration.ConnectionID != "" {
			if !seen[n.Integration.ConnectionID] {
				seen[n.Integration.ConnectionID] = true
				ids = append(ids, n.Integration.ConnectionID)
			}
		}
	}
	return ids
}

func (s *Server) verifyWorkflowConnections(ctx context.Context, userID string, repo *db.UserRepo, wf *ir.Workflow, isRevert bool) error {
	ids := collectWorkflowConnectionIDs(wf)
	if len(ids) == 0 {
		return nil
	}
	conns, err := repo.ListConnectionsByIDs(ctx, ids)
	if err != nil {
		logWarn(s.logger, "web: verify workflow connections failed", err)
		return errors.New("could not verify integration connections")
	}
	byID := make(map[string]db.IntegrationConnection, len(conns))
	for _, c := range conns {
		byID[c.ID] = c
	}
	for _, id := range ids {
		c, ok := byID[id]
		if !ok || c.Status == db.ConnDeleted {
			continue
		}
		var (
			prov    integration.Provider
			hasProv bool
		)
		if s.integrationRegistry != nil {
			prov, hasProv = s.integrationRegistry.Get(c.Provider)
		}
		for _, n := range wf.Nodes {
			if n == nil || n.Type != ir.TypeIntegration || n.Integration == nil || n.Integration.ConnectionID != id {
				continue
			}
			if !isRevert && n.Integration.IncludeBody && !s.allowsBody(c.Provider) {
				return fmt.Errorf("step %q: full email bodies are not allowed for %s connections — disable \"Include full email body\" on this step", n.Title, c.Provider)
			}
			if !hasProv {
				continue
			}
			if pErr := prov.ValidateNodeParams(n.Integration.Params); pErr != nil {
				return fmt.Errorf("step %q: %w", n.Title, pErr)
			}
			if c.Provider == "jira" {
				if n.Integration.Params["request_type_id"] != "" {
					if !isRevert && s.keystore != nil && s.integrationClient != nil {
						if jErr := s.verifyPublishedJSMNode(ctx, userID, c, n); jErr != nil {
							return jErr
						}
					}
				} else {
					if !isRevert && s.keystore != nil && s.integrationClient != nil {
						if vErrMsg, _, _ := s.verifyJiraCreateFields(ctx, userID, c, n.Integration.Params["project_key"], n.Integration.Params["issue_type"]); vErrMsg != "" {
							return fmt.Errorf("step %q: %s", n.Title, vErrMsg)
						}
					}
					if n.Integration.Params["thread_comments"] == "1" {
						if vErrMsg, _, confirmedUnsafe, _ := s.verifyStandardJiraThreadCommentsAllowed(ctx, userID, c, n.Integration.Params["project_key"]); vErrMsg != "" && confirmedUnsafe {
							return fmt.Errorf("step %q: %s", n.Title, vErrMsg)
						}
					}
				}
			}
		}
	}
	return nil
}

func (s *Server) verifyPublishedJSMNode(ctx context.Context, userID string, conn db.IntegrationConnection, n *ir.Node) error {
	pk := strings.TrimSpace(n.Integration.Params["project_key"])
	sdID := strings.TrimSpace(n.Integration.Params["service_desk_id"])
	rtID := strings.TrimSpace(n.Integration.Params["request_type_id"])
	secrets, err := s.decryptConnectionSecrets(userID, conn)
	if err != nil {
		return nil
	}
	verifyCtx, cancel := context.WithTimeout(ctx, jiraMetaRequestTimeout)
	defer cancel()

	spacesRes, err := s.jiraMetaCache.getSpaces(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets)
	if err != nil || spacesRes.JSMScopeDenied || len(spacesRes.Spaces) == 0 {
		return nil
	}
	var matchedSpace *integration.JiraSpace
	for i := range spacesRes.Spaces {
		if spacesRes.Spaces[i].Key == pk {
			sp := spacesRes.Spaces[i]
			matchedSpace = &sp
			break
		}
	}
	if matchedSpace != nil {
		if !matchedSpace.IsJSM || matchedSpace.ServiceDeskID != sdID {
			return fmt.Errorf("step %q: selected service desk does not match JSM space %s", n.Title, pk)
		}
	} else if !spacesRes.Truncated {
		return fmt.Errorf("step %q: Jira space %s was not found", n.Title, pk)
	} else {
		for _, sp := range spacesRes.Spaces {
			if sp.ServiceDeskID == sdID && sp.Key != pk {
				return fmt.Errorf("step %q: selected service desk does not match JSM space %s", n.Title, pk)
			}
		}
		if sdSpace, found, lErr := s.jiraMetaCache.getLookupJSMServiceDesk(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, sdID); lErr == nil {
			if !found || sdSpace.Key != pk {
				return fmt.Errorf("step %q: selected service desk does not match JSM space %s", n.Title, pk)
			}
		}
	}

	reqTypes, err := s.jiraMetaCache.getJSMRequestTypes(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, sdID)
	if err != nil || len(reqTypes) == 0 {
		return nil
	}
	matchedRT := false
	for i := range reqTypes {
		if reqTypes[i].ID == rtID {
			matchedRT = true
			break
		}
	}
	if !matchedRT {
		return fmt.Errorf("step %q: selected JSM Request Type does not belong to service desk %s", n.Title, sdID)
	}

	rtFields, err := s.jiraMetaCache.getJSMRequestTypeFields(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, sdID, rtID)
	if err != nil {
		return nil
	}
	var unsupportedNames []string
	reqByID := make(map[string]integration.JSMRequiredField, len(rtFields.RequiredFields))
	for _, rf := range rtFields.RequiredFields {
		if rf.Unsupported {
			name := strings.TrimSpace(rf.Name)
			if name == "" {
				name = rf.FieldID
			}
			unsupportedNames = append(unsupportedNames, name)
			continue
		}
		reqByID[rf.FieldID] = rf
	}
	if len(unsupportedNames) > 0 {
		return fmt.Errorf("step %q: JSM Request Type requires unsupported fields: %s", n.Title, strings.Join(unsupportedNames, ", "))
	}

	var payload integration.JSMFieldPayload
	if rawFields := strings.TrimSpace(n.Integration.Params["jsm_fields"]); rawFields != "" {
		parsed, pErr := integration.ParseJSMFieldPayload(rawFields)
		if pErr != nil {
			return fmt.Errorf("step %q: invalid JSM field configuration: %w", n.Title, pErr)
		}
		payload = parsed
	}
	byID := make(map[string]integration.JSMFieldEntry, len(payload.Fields))
	for _, entry := range payload.Fields {
		if _, ok := reqByID[entry.ID]; !ok {
			return fmt.Errorf("step %q: JSM field %s does not belong to the selected Request Type", n.Title, entry.ID)
		}
		byID[entry.ID] = entry
	}
	for _, rf := range rtFields.RequiredFields {
		label := strings.TrimSpace(rf.Name)
		if label == "" {
			label = rf.FieldID
		}
		entry, ok := byID[rf.FieldID]
		if !ok {
			return fmt.Errorf("step %q: required JSM field %s is missing", n.Title, label)
		}
		if entry.Kind != string(rf.Kind) {
			return fmt.Errorf("step %q: JSM field %s kind does not match the Request Type", n.Title, label)
		}
		switch rf.Kind {
		case integration.JSMFieldOption:
			valid := false
			for _, vv := range rf.ValidValues {
				if entry.Value == vv.Value {
					valid = true
					break
				}
			}
			if !valid {
				return fmt.Errorf("step %q: invalid option selected for required JSM field %s", n.Title, label)
			}
		case integration.JSMFieldArrayID:
			if len(entry.Values) == 0 {
				return fmt.Errorf("step %q: required JSM field %s has no selected values", n.Title, label)
			}
			validSet := make(map[string]bool, len(rf.ValidValues))
			for _, vv := range rf.ValidValues {
				validSet[vv.Value] = true
			}
			for _, v := range entry.Values {
				if !validSet[v] {
					return fmt.Errorf("step %q: invalid option selected for required JSM field %s", n.Title, label)
				}
			}
		case integration.JSMFieldTextField, integration.JSMFieldTextArea, integration.JSMFieldDate, integration.JSMFieldNumber:
			if strings.TrimSpace(entry.Value) == "" {
				return fmt.Errorf("step %q: required JSM field %s cannot be empty", n.Title, label)
			}
		default:
			return fmt.Errorf("step %q: JSM Request Type requires unsupported field %s", n.Title, label)
		}
	}
	return nil
}

func (s *Server) activeWorkflowConnectionWarnings(ctx context.Context, repo *db.UserRepo, activeVer *db.WorkflowVersion) []connectionWarningVM {
	if activeVer == nil || len(activeVer.IRJSON) == 0 {
		return nil
	}
	wf, err := ir.Parse(activeVer.IRJSON)
	if err != nil {
		return nil
	}
	ids := collectWorkflowConnectionIDs(wf)
	if len(ids) == 0 {
		return nil
	}
	conns, err := repo.ListConnectionsByIDs(ctx, ids)
	if err != nil {
		return nil
	}
	byID := make(map[string]db.IntegrationConnection, len(conns))
	for _, c := range conns {
		byID[c.ID] = c
	}
	var out []connectionWarningVM
	for _, id := range ids {
		c, ok := byID[id]
		if !ok {
			out = append(out, connectionWarningVM{
				Name:   id,
				Status: "deleted",
			})
			continue
		}
		if c.Status == db.ConnPaused || c.Status == db.ConnDeleted {
			out = append(out, connectionWarningVM{
				Name:      c.Name,
				Status:    string(c.Status),
				LastError: c.LastError,
			})
		}
	}
	return out
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func jiraInvalidFieldsFromParams(isJSMMode bool, pk, rtID, it string) map[string]bool {
	if !integration.IsValidJiraProjectKey(pk) {
		return map[string]bool{"project_key": true}
	}
	if isJSMMode && !integration.IsValidJiraNumericID(rtID) {
		return map[string]bool{"request_type_id": true}
	}
	if !isJSMMode && strings.TrimSpace(it) == "" {
		return map[string]bool{"issue_type": true}
	}
	return map[string]bool{"project_key": true}
}

func jsmFieldValuesUnchanged(savedParams map[string]string, renderedIDs []string, submitted map[string][]string) bool {
	if len(renderedIDs) == 0 && len(submitted) == 0 {
		return true
	}
	savedVals := decodeSavedJSMFieldValues(savedParams)
	if len(submitted) != len(savedVals) {
		return false
	}
	for fid, wantRaw := range savedVals {
		gotRaw, ok := submitted[fid]
		if !ok {
			return false
		}
		want := normalizeFieldSlice(wantRaw)
		got := normalizeFieldSlice(gotRaw)
		if len(want) != len(got) {
			return false
		}
		for i := range want {
			if want[i] != got[i] {
				return false
			}
		}
	}
	return true
}

func normalizeFieldSlice(vals []string) []string {
	out := make([]string, 0, len(vals))
	seen := make(map[string]bool, len(vals))
	for _, raw := range vals {
		v := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Server) verifyAndBuildJSMParams(
	ctx context.Context,
	userID string,
	conn db.IntegrationConnection,
	projectKey, serviceDeskID, requestTypeID string,
	unsupportedFlag bool,
	renderedIDs []string,
	submittedFieldVals map[string][]string,
) (map[string]string, string, map[string]bool, error) {
	if unsupportedFlag {
		return nil, "This JSM Request Type has required fields that Mailchute does not support yet.", map[string]bool{"request_type_id": true}, nil
	}
	if !integration.IsValidJiraProjectKey(projectKey) {
		return nil, "Select a valid Jira project key.", map[string]bool{"project_key": true}, nil
	}
	if !integration.IsValidJiraNumericID(serviceDeskID) {
		return nil, "Select a valid JSM service desk.", map[string]bool{"request_type_id": true}, nil
	}
	if !integration.IsValidJiraNumericID(requestTypeID) {
		return nil, "Select a valid JSM Request Type.", map[string]bool{"request_type_id": true}, nil
	}
	if s.keystore == nil || s.integrationClient == nil {
		return nil, "Could not verify JSM metadata — service is temporarily unavailable.", nil, integration.ErrUpstreamUnavailable
	}
	secrets, err := s.decryptConnectionSecrets(userID, conn)
	if err != nil {
		return nil, "Could not read Jira connection credentials.", nil, err
	}

	verifyCtx, cancel := context.WithTimeout(ctx, jiraMetaRequestTimeout)
	defer cancel()

	spacesRes, err := s.jiraMetaCache.getSpaces(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets)
	if err != nil {
		return nil, jiraMetaErrorNotice(err, false), nil, err
	}
	if spacesRes.JSMScopeDenied {
		return nil, jiraJSMScopeNoticeText, nil, integration.ErrJSMScopeOrPermission
	}
	var matchedSpace *integration.JiraSpace
	for i := range spacesRes.Spaces {
		if spacesRes.Spaces[i].Key == projectKey {
			sp := spacesRes.Spaces[i]
			matchedSpace = &sp
			break
		}
	}
	if matchedSpace == nil && !spacesRes.Truncated {
		return nil, "Selected Jira space was not found.", map[string]bool{"project_key": true}, nil
	}
	if matchedSpace != nil && (!matchedSpace.IsJSM || matchedSpace.ServiceDeskID != serviceDeskID) {
		return nil, "Selected service desk ID does not match the chosen JSM space.", map[string]bool{"request_type_id": true}, nil
	}
	if matchedSpace == nil && spacesRes.Truncated {
		for _, sp := range spacesRes.Spaces {
			if sp.ServiceDeskID == serviceDeskID && sp.Key != projectKey {
				return nil, "Selected service desk ID does not match the chosen JSM space.", map[string]bool{"request_type_id": true}, nil
			}
		}
		sdSpace, found, sdErr := s.jiraMetaCache.getLookupJSMServiceDesk(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, serviceDeskID)
		if sdErr != nil {
			return nil, jiraMetaErrorNotice(sdErr, true), map[string]bool{"request_type_id": true}, sdErr
		}
		if !found || sdSpace.Key != projectKey {
			return nil, "Selected service desk ID does not match the chosen JSM space.", map[string]bool{"request_type_id": true}, nil
		}
	}

	reqTypes, err := s.jiraMetaCache.getJSMRequestTypes(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, serviceDeskID)
	if err != nil {
		return nil, jiraMetaErrorNotice(err, true), nil, err
	}
	var matchedRT *integration.JSMRequestType
	for i := range reqTypes {
		if reqTypes[i].ID == requestTypeID {
			rt := reqTypes[i]
			matchedRT = &rt
			break
		}
	}
	if matchedRT == nil {
		return nil, "Selected Request Type does not belong to this service desk.", map[string]bool{"request_type_id": true}, nil
	}

	rtFields, err := s.jiraMetaCache.getJSMRequestTypeFields(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, serviceDeskID, requestTypeID)
	if err != nil {
		return nil, jiraMetaErrorNotice(err, true), nil, err
	}

	var unsupportedNames []string
	reqByID := make(map[string]integration.JSMRequiredField, len(rtFields.RequiredFields))
	for _, rf := range rtFields.RequiredFields {
		if rf.Unsupported {
			name := strings.TrimSpace(rf.Name)
			if name == "" {
				name = rf.FieldID
			}
			unsupportedNames = append(unsupportedNames, name)
			continue
		}
		reqByID[rf.FieldID] = rf
	}
	if len(unsupportedNames) > 0 {
		return nil, "Cannot save this Request Type because these required fields are not supported: " + strings.Join(unsupportedNames, ", ") + ".", map[string]bool{"request_type_id": true}, nil
	}

	submittedKeys := make([]string, 0, len(submittedFieldVals))
	for fid := range submittedFieldVals {
		submittedKeys = append(submittedKeys, fid)
	}
	sort.Strings(submittedKeys)
	for _, fid := range submittedKeys {
		if _, ok := reqByID[fid]; !ok {
			return nil, "Submitted field " + fid + " does not match the selected Request Type. Reload options and try again.", map[string]bool{fid: true}, nil
		}
	}
	for _, fid := range renderedIDs {
		if _, ok := reqByID[fid]; !ok {
			return nil, "Submitted field " + fid + " does not match the selected Request Type. Reload options and try again.", map[string]bool{"request_type_id": true}, nil
		}
	}

	var entries []integration.JSMFieldEntry
	for _, rf := range rtFields.RequiredFields {
		vals := submittedFieldVals[rf.FieldID]
		label := strings.TrimSpace(rf.Name)
		if label == "" {
			label = rf.FieldID
		}
		validSet := make(map[string]bool, len(rf.ValidValues))
		for _, vv := range rf.ValidValues {
			validSet[vv.Value] = true
		}

		switch rf.Kind {
		case integration.JSMFieldOption:
			if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
				return nil, "Required field " + label + " must be selected.", map[string]bool{rf.FieldID: true}, nil
			}
			v := strings.TrimSpace(vals[0])
			if !validSet[v] {
				return nil, "Invalid option selected for " + label + ".", map[string]bool{rf.FieldID: true}, nil
			}
			entries = append(entries, integration.JSMFieldEntry{ID: rf.FieldID, Kind: string(rf.Kind), Value: v})
		case integration.JSMFieldArrayID:
			if len(vals) == 0 {
				return nil, "Select at least one value for required field " + label + ".", map[string]bool{rf.FieldID: true}, nil
			}
			seen := make(map[string]bool, len(vals))
			clean := make([]string, 0, len(vals))
			for _, raw := range vals {
				v := strings.TrimSpace(raw)
				if v == "" || !validSet[v] {
					return nil, "Invalid option selected for " + label + ".", map[string]bool{rf.FieldID: true}, nil
				}
				if !seen[v] {
					seen[v] = true
					clean = append(clean, v)
				}
			}
			entries = append(entries, integration.JSMFieldEntry{ID: rf.FieldID, Kind: string(rf.Kind), Values: clean})
		case integration.JSMFieldTextField, integration.JSMFieldDate, integration.JSMFieldNumber:
			if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
				return nil, "Required field " + label + " cannot be empty.", map[string]bool{rf.FieldID: true}, nil
			}
			entries = append(entries, integration.JSMFieldEntry{ID: rf.FieldID, Kind: string(rf.Kind), Value: strings.TrimSpace(vals[0])})
		case integration.JSMFieldTextArea:
			if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
				return nil, "Required field " + label + " cannot be empty.", map[string]bool{rf.FieldID: true}, nil
			}
			norm := strings.TrimSpace(strings.ReplaceAll(vals[0], "\r\n", "\n"))
			entries = append(entries, integration.JSMFieldEntry{ID: rf.FieldID, Kind: string(rf.Kind), Value: norm})
		default:
			return nil, "Unsupported required field: " + label + ".", map[string]bool{"request_type_id": true}, nil
		}
	}

	var omit []string
	if !rtFields.HasSummary {
		omit = append(omit, "summary")
	}
	if !rtFields.HasDescription {
		omit = append(omit, "description")
	}

	params := map[string]string{
		"project_key":     projectKey,
		"service_desk_id": serviceDeskID,
		"request_type_id": requestTypeID,
	}
	if rtName := sanitizeRequestTypeName(matchedRT.Name); rtName != "" {
		params["request_type_name"] = rtName
	}
	if len(omit) > 0 || len(entries) > 0 {
		encoded, encErr := integration.EncodeJSMFieldPayload(integration.JSMFieldPayload{
			Omit:   omit,
			Fields: entries,
		})
		if encErr != nil {
			return nil, "One or more JSM field values are invalid.", nil, encErr
		}
		params["jsm_fields"] = encoded
	}
	return params, "", nil, nil
}

func (s *Server) verifyJiraCreateFields(
	ctx context.Context,
	userID string,
	conn db.IntegrationConnection,
	projectKey, issueType string,
) (string, map[string]bool, error) {
	if !integration.IsValidJiraProjectKey(projectKey) || issueType == "" {
		return "", nil, nil
	}
	if s.keystore == nil || s.integrationClient == nil {
		return "", nil, nil
	}
	secrets, err := s.decryptConnectionSecrets(userID, conn)
	if err != nil {
		return "", nil, nil
	}
	verifyCtx, cancel := context.WithTimeout(ctx, jiraMetaRequestTimeout)
	defer cancel()

	issueTypes, err := s.jiraMetaCache.getIssueTypes(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, projectKey)
	if err != nil {
		if errors.Is(err, errJiraMetaRateLimited) {
			return jiraRateLimitNoticeText, nil, err
		}
		return "", nil, nil
	}
	if len(issueTypes) == 0 {
		return "", nil, nil
	}
	var matchedID string
	for _, it := range issueTypes {
		if strings.EqualFold(it.Name, issueType) {
			matchedID = strings.TrimSpace(it.ID)
			break
		}
	}
	if matchedID == "" || !integration.IsValidJiraNumericID(matchedID) {
		return "", nil, nil
	}
	check, err := s.jiraMetaCache.getCreateFields(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, projectKey, matchedID)
	if err != nil {
		if errors.Is(err, errJiraMetaRateLimited) {
			return jiraRateLimitNoticeText, nil, err
		}
		return "", nil, nil
	}
	if len(check.UnsupportedRequiredFields) == 0 {
		return "", nil, nil
	}
	return "Issue type requires unsupported fields on the Create screen: " + strings.Join(check.UnsupportedRequiredFields, ", ") + ".", map[string]bool{"issue_type": true}, nil
}

func (s *Server) verifyStandardJiraThreadCommentsAllowed(
	ctx context.Context,
	userID string,
	conn db.IntegrationConnection,
	projectKey string,
) (string, map[string]bool, bool, error) {
	pk := strings.TrimSpace(projectKey)
	if !integration.IsValidJiraProjectKey(pk) {
		return "Select a valid Jira space before enabling thread comments.", map[string]bool{"project_key": true}, true, nil
	}
	if s.keystore == nil || s.integrationClient == nil {
		return "Could not verify Jira space type to enable thread comments safely. Please try again.", map[string]bool{"project_key": true}, false, integration.ErrUpstreamUnavailable
	}
	secrets, err := s.decryptConnectionSecrets(userID, conn)
	if err != nil {
		return "Could not read Jira connection credentials to verify thread comments.", map[string]bool{"project_key": true}, false, err
	}
	verifyCtx, cancel := context.WithTimeout(ctx, jiraMetaRequestTimeout)
	defer cancel()

	spacesRes, err := s.jiraMetaCache.getSpaces(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets)
	if err != nil {
		return "Could not verify Jira space type to enable thread comments safely. Please try again.", map[string]bool{"project_key": true}, false, err
	}
	var matched integration.JiraSpace
	found := false
	for _, sp := range spacesRes.Spaces {
		if sp.Key == pk {
			matched = sp
			found = true
			break
		}
	}
	if !found {
		if !spacesRes.Truncated && len(spacesRes.Spaces) > 0 {
			return "Selected Jira space was not found; cannot enable thread comments without verifying project type.", map[string]bool{"project_key": true}, false, nil
		}
		sp, ok, lErr := s.jiraMetaCache.getLookupJiraSpace(verifyCtx, s.integrationClient, userID, conn, conn.ConfigJSON, secrets, pk)
		if lErr != nil {
			return "Could not verify Jira space type to enable thread comments safely. Please try again.", map[string]bool{"project_key": true}, false, lErr
		}
		if !ok {
			return "Selected Jira space was not found; cannot enable thread comments without verifying project type.", map[string]bool{"project_key": true}, false, nil
		}
		matched = sp
	}

	pt := strings.TrimSpace(matched.ProjectTypeKey)
	if matched.IsJSM || strings.EqualFold(pt, "service_desk") {
		return "Thread comments cannot be enabled in legacy Jira Issue mode on a Jira Service Management service desk. Switch to JSM Request Type mode so replies are posted as internal notes.", map[string]bool{"project_key": true}, true, nil
	}
	if pt == "" {
		return "Could not verify Jira space type to enable thread comments safely. Please try again.", map[string]bool{"project_key": true}, false, integration.ErrUpstreamUnavailable
	}
	return "", nil, false, nil
}
