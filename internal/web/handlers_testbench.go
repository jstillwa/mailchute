package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
)

func (s *Server) handleTestGenerate(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if s.coach == nil {
		if isHTMXPartial(r) {
			if vm, err := s.buildBoardViewModel(r.Context(), r, user, sess, boardRenderOpts{ChuteErrMsg: "Coach is not configured."}); err == nil {
				s.templates.renderBlock(w, http.StatusServiceUnavailable, "board.html", "chute", vm)
				return
			}
		}
		s.renderBoardWithStatus(w, r, user, sess, http.StatusServiceUnavailable, "", "Coach is not configured.", "")
		return
	}
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft for test generate failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	emails, err := s.coach.GenerateSampleDeck(r.Context(), user.ID, wf)
	if err != nil {
		if isHTMXPartial(r) {
			if vm, vmErr := s.buildBoardViewModel(r.Context(), r, user, sess, boardRenderOpts{ChuteErrMsg: "Generate test emails failed: " + err.Error()}); vmErr == nil {
				s.templates.renderBlock(w, http.StatusUnprocessableEntity, "board.html", "chute", vm)
				return
			}
		}
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", "Generate test emails failed: "+err.Error(), "")
		return
	}
	st := decodeDeckState(dr.DeckJSON)
	st.Emails = emails
	st.Landings = map[string]string{}
	st.LastDrop = nil

	deckBytes, err := json.Marshal(st)
	if err != nil {
		http.Error(w, "marshal deck failed", http.StatusInternalServerError)
		return
	}
	if err := s.db.ForUser(user.ID).SetDraftDeck(r.Context(), deckBytes); err != nil {
		logWarn(s.logger, "web: save test deck failed", err)
		http.Error(w, "save deck failed", http.StatusInternalServerError)
		return
	}
	if isHTMXPartial(r) {
		vm, err := s.buildBoardViewModel(r.Context(), r, user, sess, boardRenderOpts{
			Toast:     "Generated fresh test emails",
			ChuteOpen: true,
		})
		if err != nil {
			logWarn(s.logger, "web: load draft after test generate failed", err)
			http.Error(w, "load draft failed", http.StatusInternalServerError)
			return
		}
		s.templates.renderBlock(w, http.StatusOK, "board.html", "chute", vm)
		return
	}
	http.Redirect(w, r, s.signedRedirectURL(sess, "/", url.Values{"chute": {"open"}}, "toast", "Generated fresh test emails"), http.StatusSeeOther)
}

func (s *Server) renderDropError(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	status int,
	msg string,
) {
	s.renderBoardView(w, r, user, sess, boardRenderOpts{
		Status:      status,
		ChuteErrMsg: msg,
		ChuteOpen:   true,
		EditID:      ir.NodeID(strings.TrimSpace(r.URL.Query().Get("edit"))),
	})
}

func (s *Server) handleTestDrop(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft for test drop failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	st := decodeDeckState(dr.DeckJSON)
	curDigest := draftIRDigest(dr.IRJSON)
	mode := strings.TrimSpace(r.FormValue("mode"))

	switch mode {
	case "all":
		if len(st.Emails) == 0 {
			s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{Toast: "Generate test emails first"}, s.signedRedirectURL(sess, "/", nil, "toast", "Generate test emails first"))
			return
		}
		var lastEmail coach.SampleEmail
		var lastRes engine.Result
		for _, em := range st.Emails {
			res, tErr := s.traceSampleEmail(r.Context(), user.ID, wf, em)
			if tErr != nil {
				s.renderDropError(w, r, user, sess, http.StatusUnprocessableEntity, "Test drop failed: "+tErr.Error())
				return
			}
			st.Landings[em.ID] = res.Effects.Folder
			lastEmail = em
			lastRes = res
		}
		st.LastDrop = &storedDropTrace{
			DraftRevision:       dr.Revision,
			IRDigest:            curDigest,
			Email:               lastEmail,
			Steps:               lastRes.Steps,
			Folder:              lastRes.Effects.Folder,
			Summary:             lastRes.Summary,
			IntegrationPreviews: s.buildIntegrationPreviews(r.Context(), user.ID, lastEmail, lastRes),
		}
		if err := s.saveDeckState(r.Context(), user.ID, st); err != nil {
			logWarn(s.logger, "web: save test trace failed", err)
			http.Error(w, "save test trace failed", http.StatusInternalServerError)
			return
		}
		s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
			Email: lastEmail.ID,
			Drop:  true,
		}, "/?drop=1&email="+url.QueryEscape(lastEmail.ID))

	case "custom":
		em := coach.SampleEmail{
			ID:        "custom_" + randHex(4),
			FromName:  strings.TrimSpace(r.FormValue("from_name")),
			FromEmail: strings.TrimSpace(r.FormValue("from_email")),
			Subject:   strings.TrimSpace(r.FormValue("subject")),
			Body:      strings.TrimSpace(r.FormValue("body")),
			PathLabel: "Custom email",
		}
		if em.FromEmail == "" {
			em.FromEmail = "sender@example.com"
		}
		if em.Subject == "" {
			em.Subject = "Custom test email"
		}
		res, tErr := s.traceSampleEmail(r.Context(), user.ID, wf, em)
		if tErr != nil {
			s.renderDropError(w, r, user, sess, http.StatusUnprocessableEntity, "Test drop failed: "+tErr.Error())
			return
		}
		st.Emails = append([]coach.SampleEmail{em}, st.Emails...)
		if len(st.Emails) > coach.MaxSampleEmails {
			st.Emails = st.Emails[:coach.MaxSampleEmails]
		}
		st.Landings[em.ID] = res.Effects.Folder
		pruneDeckLandings(&st)
		st.LastDrop = &storedDropTrace{
			DraftRevision:       dr.Revision,
			IRDigest:            curDigest,
			Email:               em,
			Steps:               res.Steps,
			Folder:              res.Effects.Folder,
			Summary:             res.Summary,
			IntegrationPreviews: s.buildIntegrationPreviews(r.Context(), user.ID, em, res),
		}
		if err := s.saveDeckState(r.Context(), user.ID, st); err != nil {
			logWarn(s.logger, "web: save test trace failed", err)
			http.Error(w, "save test trace failed", http.StatusInternalServerError)
			return
		}
		s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
			Email: em.ID,
			Drop:  true,
		}, "/?drop=1&email="+url.QueryEscape(em.ID))

	case "step", "one":
		targetID := strings.TrimSpace(r.FormValue("email_id"))
		var picked *coach.SampleEmail
		for i := range st.Emails {
			if st.Emails[i].ID == targetID {
				picked = &st.Emails[i]
				break
			}
		}
		if picked == nil && len(st.Emails) > 0 {
			picked = &st.Emails[0]
		}
		if picked == nil {
			s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{Toast: "Generate test emails first"}, s.signedRedirectURL(sess, "/", nil, "toast", "Generate test emails first"))
			return
		}

		// On "step", advance over stored st.LastDrop.Steps only when this email was
		// already traced against the current draft revision and IR, avoiding
		// duplicate decider calls without replaying an obsolete trace.
		traceMatchesDraft := st.LastDrop != nil &&
			st.LastDrop.Email.ID == picked.ID &&
			st.LastDrop.DraftRevision == dr.Revision &&
			st.LastDrop.IRDigest == curDigest
		reevaluated := false
		if mode != "step" || !traceMatchesDraft {
			if mode == "step" && st.LastDrop != nil && st.LastDrop.Email.ID == picked.ID {
				reevaluated = true
			}
			res, tErr := s.traceSampleEmail(r.Context(), user.ID, wf, *picked)
			if tErr != nil {
				s.renderDropError(w, r, user, sess, http.StatusUnprocessableEntity, "Test drop failed: "+tErr.Error())
				return
			}
			st.Landings[picked.ID] = res.Effects.Folder
			st.LastDrop = &storedDropTrace{
				DraftRevision:       dr.Revision,
				IRDigest:            curDigest,
				Email:               *picked,
				Steps:               res.Steps,
				Folder:              res.Effects.Folder,
				Summary:             res.Summary,
				IntegrationPreviews: s.buildIntegrationPreviews(r.Context(), user.ID, *picked, res),
			}
			if err := s.saveDeckState(r.Context(), user.ID, st); err != nil {
				http.Error(w, "save test trace failed", http.StatusInternalServerError)
				return
			}
		}

		q := url.Values{}
		q.Set("email", picked.ID)
		stepNum := 0
		dropAnim := true
		toastMsg := ""
		if mode == "step" {
			stepNum, _ = strconv.Atoi(strings.TrimSpace(r.FormValue("step")))
			if reevaluated || stepNum < 1 {
				stepNum = 1
			}
			q.Set("step", strconv.Itoa(stepNum))
			dropAnim = false
			if reevaluated {
				toastMsg = "Draft changed — restarted step trace against latest draft"
			}
		} else {
			q.Set("drop", "1")
		}
		redirectURL := "/?" + q.Encode()
		if toastMsg != "" {
			redirectURL = s.signedRedirectURL(sess, "/", q, "toast", toastMsg)
		}
		s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
			Email: picked.ID,
			Step:  stepNum,
			Drop:  dropAnim,
			Toast: toastMsg,
		}, redirectURL)

	default:
		s.renderDropError(w, r, user, sess, http.StatusBadRequest, "Unknown test drop mode.")
	}
}

func (s *Server) traceSampleEmail(ctx context.Context, userID string, wf *ir.Workflow, em coach.SampleEmail) (engine.Result, error) {
	var decFn engine.DeciderFunc
	if s.decider != nil {
		decFn = decider.ToEngineFunc(s.decider, userID, s.stormLimiter)
	}
	engEmail := engine.Email{
		ImmutableID:        em.ID,
		FromAddress:        em.FromEmail,
		FromName:           em.FromName,
		Subject:            em.Subject,
		Body:               em.Body,
		HasListUnsubscribe: strings.Contains(strings.ToLower(em.Body), "unsubscribe"),
		ReceivedAt:         s.now(),
	}
	return engine.Trace(ctx, wf, engEmail, engine.Deps{
		Now:             s.now(),
		GALMemberLookup: s.db.IsGALMember,
		Decide:          decFn,
	})
}

func (s *Server) buildIntegrationPreviews(ctx context.Context, userID string, em coach.SampleEmail, res engine.Result) []integrationPreviewVM {
	if len(res.Effects.Integrations) == 0 {
		return nil
	}
	ids := make([]string, 0, len(res.Effects.Integrations))
	for _, pi := range res.Effects.Integrations {
		if pi.ConnectionID != "" {
			ids = append(ids, pi.ConnectionID)
		}
	}
	connByID := make(map[string]db.IntegrationConnection, len(ids))
	if conns, err := s.db.ForUser(userID).ListConnectionsByIDs(ctx, ids); err == nil {
		for _, c := range conns {
			connByID[c.ID] = c
		}
	}

	preview := em.Body
	if runes := []rune(preview); len(runes) > 240 {
		preview = string(runes[:240])
	}

	out := make([]integrationPreviewVM, 0, len(res.Effects.Integrations))
	for _, pi := range res.Effects.Integrations {
		allowBody := pi.IncludeBody && s.integrationAllowBody
		body := ""
		if allowBody {
			body = em.Body
		}
		emCtx := integration.EmailContext{
			From:         em.FromEmail,
			FromName:     em.FromName,
			Subject:      em.Subject,
			BodyPreview:  preview,
			Body:         body,
			Folder:       res.Effects.Folder,
			MatchedPath:  pi.MatchedPath,
			ReceivedAt:   s.now(),
			WorkflowName: "Draft",
			NodeTitle:    pi.Title,
			IncludeBody:  allowBody,
		}
		connName := pi.ConnectionID
		provider := ""
		if c, ok := connByID[pi.ConnectionID]; ok {
			connName = c.Name
			provider = c.Provider
		}
		out = append(out, integrationPreviewVM{
			NodeTitle: pi.Title,
			ConnName:  connName,
			Provider:  provider,
			Title:     integration.ExpandTemplate(pi.TitleTemplate, emCtx),
			Message:   integration.ExpandTemplate(pi.MessageTemplate, emCtx),
		})
	}
	return out
}

func pruneDeckLandings(st *storedDeckState) {
	if len(st.Landings) == 0 {
		return
	}
	active := make(map[string]struct{}, len(st.Emails))
	for _, em := range st.Emails {
		active[em.ID] = struct{}{}
	}
	for id := range st.Landings {
		if _, ok := active[id]; !ok {
			delete(st.Landings, id)
		}
	}
}

func draftIRDigest(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func (s *Server) saveDeckState(ctx context.Context, userID string, st storedDeckState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.db.ForUser(userID).SetDraftDeck(ctx, raw)
}
