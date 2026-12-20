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
	"strconv"
	"strings"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/ir"
)

func (s *Server) ensureDraft(ctx context.Context, user db.User) (db.Draft, *ir.Workflow, error) {
	repo := s.db.ForUser(user.ID)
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
		if _, sErr := repo.SaveDraft(ctx, 0, irBytes, "Starter workflow"); sErr != nil && !errors.Is(sErr, db.ErrRevisionConflict) {
			return db.Draft{}, nil, sErr
		}
		dr, err = repo.Draft(ctx)
		if err != nil {
			return db.Draft{}, nil, err
		}
		if len(dr.DeckJSON) == 0 && s.coach != nil {
			if emails, gErr := s.coach.GenerateSampleDeck(ctx, user.ID, wf); gErr == nil && len(emails) > 0 {
				deckBytes, _ := json.Marshal(storedDeckState{Emails: emails, Landings: map[string]string{}})
				_ = repo.SetDraftDeck(ctx, deckBytes)
				dr.DeckJSON = deckBytes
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
	Status      int
	OKMsg       string
	ErrMsg      string
	ChuteErrMsg string
	ChuteOpen   bool
	Warn        string
	Toast       string
	Tpl         string
	Email       string
	Step        int
	Drop        bool
	EditID      ir.NodeID
	OverrideWF  *ir.Workflow
	FieldErrors map[string]string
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
	if opts.OverrideWF != nil {
		wf = opts.OverrideWF
	}

	var pending *pendingCoachState
	if len(dr.PendingCoachJSON) > 0 {
		var pc pendingCoachState
		if json.Unmarshal(dr.PendingCoachJSON, &pc) == nil {
			pc.Digest = pendingCoachDigest(dr.PendingCoachJSON)
			pending = &pc
		}
	}

	versions, _ := repo.ListVersions(ctx)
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

	hist, _ := repo.DraftHistory(ctx)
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
		if deckState.LastDrop != nil && deckState.LastDrop.Email.ID == inspectID {
			inspector = buildInspectorVM(deckState.LastDrop.Email, deckState.LastDrop.Steps, deckState.LastDrop.Summary)
		} else {
			for _, em := range deckState.Emails {
				if em.ID == inspectID {
					res, tErr := s.traceSampleEmail(ctx, user.ID, wf, em)
					if tErr == nil {
						inspector = buildInspectorVM(em, res.Steps, res.Summary)
					} else {
						inspector = buildInspectorVM(em, nil, "Trace unavailable: "+tErr.Error())
					}
					break
				}
			}
		}
	}

	warnings := ir.PublishWarnings(wf)
	draftIssues := extractAllProblemMessages(ir.Validate(wf))
	connWarnings := s.activeWorkflowConnectionWarnings(ctx, repo, activeVer)
	userConns, _ := repo.ListConnections(ctx)
	galSummary, _ := s.db.ListGALSummary(ctx)
	assistantOpen := r.URL.Query().Get("assistant") == "open"
	chuteOpen := opts.ChuteOpen || opts.Drop || opts.Step > 0 || opts.ChuteErrMsg != "" ||
		r.URL.Query().Get("chute") == "open" || r.URL.Query().Get("drop") == "1" || r.URL.Query().Get("step") != ""
	rootVM := buildTreeVM(wf, editID, opts.FieldErrors, pending, galSummary, dr.Revision, csrfTok, s.integrationAllowBody, userConns...)
	return boardVM{
		pageChrome: pageChrome{
			ShowTopbar:     true,
			SectionLabel:   "Sorting board",
			ActiveNav:      "board",
			DisableHistory: true,
			User:           user,
			CSRFToken:      csrfTok,
		},
		BoardError:            opts.ErrMsg,
		BoardWarn:             opts.Warn,
		BoardOK:               opts.OKMsg,
		ChuteError:            opts.ChuteErrMsg,
		ChuteOpen:             chuteOpen,
		Templates:             ir.Templates(),
		SelectedTemplate:      opts.Tpl,
		DraftRevision:         dr.Revision,
		HasUnpublishedChanges: hasUnpublished,
		ActiveVersion:         activeVer,
		PreviousVersion:       prevVer,
		CanUndo:               len(hist) > 0,
		PublishWarnings:       warnings,
		DraftIssues:           draftIssues,
		ConnectionWarnings:    connWarnings,
		Toast:                 opts.Toast,
		Assistant:             buildAssistantVM(dr, wf, csrfTok, assistantOpen, ""),
		Root:                  rootVM,
		Bins:                  binsVM,
		Deck:                  deckItems,
		DeckSummary:           deckSummary,
		SelectedEmailID:       selectedID,
		LastDrop:              lastDropVM,
		ShownSteps:            shownSteps,
		NextStep:              nextStep,
		AutoAnimate:           opts.Drop,
		Inspector:             inspector,
		ShowTutorial:          user.TutorialSeenAt == "" && inspector == nil,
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
		renderErr(http.StatusInternalServerError, "Could not save draft.")
		return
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
	_ = s.db.ForUser(user.ID).SetPendingCoach(r.Context(), nil)
	s.saveDraftOrConflict(w, r, user, sess, expectedRev, wf, "Load template "+tplID, boardRenderOpts{
		Tpl:   tplID,
		Toast: "Loaded template " + tplID,
	}, target)
}

func (s *Server) handleNodeAdd(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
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
	if node.Type == ir.TypeIntegration && node.Integration != nil {
		if conns, cErr := s.db.ForUser(user.ID).ListConnections(r.Context()); cErr == nil {
			for _, c := range conns {
				if c.Status == db.ConnActive {
					node.Integration.ConnectionID = c.ID
					break
				}
			}
		}
	}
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
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	targetID := ir.NodeID(strings.TrimSpace(r.PathValue("id")))
	expectedRev := parseDraftRevision(r)
	kind := strings.TrimSpace(r.FormValue("kind"))

	if kind == "integration" {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", "Integration steps cannot be inserted above another step. Add them inside a branch instead.", "")
		return
	}

	node, err := newNodeForKind(kind, true)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusBadRequest, "", err.Error(), "")
		return
	}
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
		if fld == ir.FieldFromGroup && !strings.HasPrefix(val, "dept:") && !strings.HasPrefix(val, "group:") {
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
		incBody := r.FormValue("include_body") == "1" && s.integrationAllowBody
		pk := strings.TrimSpace(r.FormValue("param_project_key"))
		it := strings.TrimSpace(r.FormValue("param_issue_type"))

		submittedParams := make(map[string]string)
		if pk != "" {
			submittedParams["project_key"] = pk
		}
		if it != "" {
			submittedParams["issue_type"] = it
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
				n.Integration.Params = submittedParams
			}
			return ov
		}

		if connID == "" {
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status:      http.StatusUnprocessableEntity,
				ErrMsg:      "Select an active integration connection.",
				EditID:      nodeID,
				OverrideWF:  makeOverride(),
				FieldErrors: map[string]string{"connection_id": "Connection is required."},
			})
			return
		}
		conn, cErr := s.db.ForUser(user.ID).GetConnection(r.Context(), connID)
		if cErr != nil || conn.Status == db.ConnDeleted {
			s.renderBoardView(w, r, user, sess, boardRenderOpts{
				Status:      http.StatusUnprocessableEntity,
				ErrMsg:      "Selected connection was not found or has been deleted.",
				EditID:      nodeID,
				OverrideWF:  makeOverride(),
				FieldErrors: map[string]string{"connection_id": "Connection not available."},
			})
			return
		}

		params := make(map[string]string)
		if conn.Provider == "jira" {
			if pk != "" {
				params["project_key"] = pk
			}
			if it != "" {
				params["issue_type"] = it
			}
		}
		submittedParams = params

		if s.integrationRegistry != nil {
			if prov, ok := s.integrationRegistry.Get(conn.Provider); ok {
				if pErr := prov.ValidateNodeParams(params); pErr != nil {
					s.renderBoardView(w, r, user, sess, boardRenderOpts{
						Status:      http.StatusUnprocessableEntity,
						ErrMsg:      "Please check the integration parameters.",
						EditID:      nodeID,
						OverrideWF:  makeOverride(),
						FieldErrors: map[string]string{"params": pErr.Error()},
					})
					return
				}
			}
		}

		patch.Integration = &ir.IntegrationPatch{
			ConnectionID:    &connID,
			TitleTemplate:   &titleTmpl,
			MessageTemplate: &msgTmpl,
			IncludeBody:     &incBody,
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
					if p.ParamsSet {
						n.Integration.Params = p.Params
					}
				}
			}
		}
		fieldErrs := extractNodeFieldErrors(err, nodeID)
		s.renderBoardView(w, r, user, sess, boardRenderOpts{
			Status:      http.StatusUnprocessableEntity,
			ErrMsg:      "Please check the highlighted fields below.",
			EditID:      nodeID,
			OverrideWF:  override,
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
		s.renderBoardWithStatus(w, r, user, sess, http.StatusInternalServerError, "", "Undo failed.", "")
		return
	}
	_ = repo.SetPendingCoach(r.Context(), nil)
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{Toast: "Undid last change"}, s.signedRedirectURL(sess, "/", nil, "toast", "Undid last change"))
}

func (s *Server) handleWorkflowPublish(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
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
	if connErr := s.verifyWorkflowConnections(r.Context(), s.db.ForUser(user.ID), wf); connErr != nil {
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
		warnMsg = warnings[0].Message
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
	if err := s.db.ForUser(user.ID).ActivateVersion(r.Context(), verID); err != nil {
		if errors.Is(err, db.ErrInvalidConnectionRef) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", "That version references a deleted or unavailable integration connection.", "")
			return
		}
		s.renderBoardWithStatus(w, r, user, sess, http.StatusNotFound, "", "Workflow version not found.", "")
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

func (s *Server) verifyWorkflowConnections(ctx context.Context, repo *db.UserRepo, wf *ir.Workflow) error {
	if s.integrationRegistry == nil {
		return nil
	}
	ids := collectWorkflowConnectionIDs(wf)
	if len(ids) == 0 {
		return nil
	}
	conns, err := repo.ListConnectionsByIDs(ctx, ids)
	if err != nil {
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
		if prov, ok := s.integrationRegistry.Get(c.Provider); ok {
			for _, n := range wf.Nodes {
				if n != nil && n.Type == ir.TypeIntegration && n.Integration != nil && n.Integration.ConnectionID == id {
					if pErr := prov.ValidateNodeParams(n.Integration.Params); pErr != nil {
						return fmt.Errorf("step %q: %w", n.Title, pErr)
					}
				}
			}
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
