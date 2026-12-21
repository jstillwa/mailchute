package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	maxAssistantHistoryTurns         = 20
	maxAssistantProposalSummaryRunes = 600
)

type persistedAssistantState struct {
	SourceRevision int64                     `json:"source_revision"`
	Turns          []coach.AssistantTurn     `json:"turns"`
	LastQuestions  []coach.AssistantQuestion `json:"last_questions,omitempty"`
	LastProposal   *coach.AssistantSubtree   `json:"last_proposal,omitempty"`
}

func trimAssistantTurns(turns []coach.AssistantTurn) []coach.AssistantTurn {
	if len(turns) <= maxAssistantHistoryTurns {
		return turns
	}
	trimmed := make([]coach.AssistantTurn, maxAssistantHistoryTurns)
	copy(trimmed, turns[len(turns)-maxAssistantHistoryTurns:])
	return trimmed
}

func decodeAssistantState(raw []byte) persistedAssistantState {
	if len(raw) == 0 {
		return persistedAssistantState{}
	}
	var st persistedAssistantState
	if json.Unmarshal(raw, &st) != nil {
		return persistedAssistantState{}
	}
	st.Turns = trimAssistantTurns(st.Turns)
	return st
}

func assistantProposalID(p *coach.AssistantSubtree) string {
	if p == nil {
		return ""
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func formatAssistantTurnContent(resp *coach.AssistantResponse) string {
	if resp == nil {
		return ""
	}
	var parts []string
	if reply := strings.TrimSpace(resp.Reply); reply != "" {
		parts = append(parts, reply)
	}
	if len(resp.Questions) > 0 {
		qParts := make([]string, 0, len(resp.Questions))
		for _, q := range resp.Questions {
			prompt := strings.TrimSpace(q.Prompt)
			if prompt == "" {
				continue
			}
			var opts []string
			for _, qr := range q.QuickReplies {
				if trimmed := strings.TrimSpace(qr); trimmed != "" {
					opts = append(opts, trimmed)
				}
			}
			if len(opts) > 0 {
				prompt += " [" + strings.Join(opts, " / ") + "]"
			}
			qParts = append(qParts, prompt)
		}
		if len(qParts) > 0 {
			parts = append(parts, "Questions: "+strings.Join(qParts, "; "))
		}
	}
	if resp.Proposal != nil {
		if pSummary := summarizeAssistantProposal(resp.Proposal); pSummary != "" {
			parts = append(parts, "Proposed rule: "+pSummary)
		}
	}
	return strings.Join(parts, "\n")
}

func summarizeAssistantProposal(p *coach.AssistantSubtree) string {
	if p == nil {
		return ""
	}
	var details []string
	if mode := strings.TrimSpace(p.Mode); mode != "" {
		placement := mode
		if p.TargetNodeID != "" {
			placement += " " + string(p.TargetNodeID)
			if p.TargetBranchID != "" {
				placement += ":" + p.TargetBranchID
			}
		}
		details = append(details, "placement: "+placement)
	}
	if len(p.Nodes) > 0 {
		ids := make([]string, 0, len(p.Nodes))
		for id := range p.Nodes {
			ids = append(ids, string(id))
		}
		sort.Strings(ids)
		steps := make([]string, 0, len(ids))
		for _, idStr := range ids {
			n := p.Nodes[ir.NodeID(idStr)]
			if n == nil {
				continue
			}
			title := strings.TrimSpace(n.Title)
			nodeSum := strings.TrimSpace(summarizeNode(n, db.GALSummary{}))
			switch {
			case title != "" && nodeSum != "":
				steps = append(steps, title+" ("+nodeSum+")")
			case title != "":
				steps = append(steps, title)
			case nodeSum != "":
				steps = append(steps, nodeSum)
			}
		}
		if len(steps) > 0 {
			details = append(details, "steps: "+strings.Join(steps, "; "))
		}
	}

	out := strings.TrimSpace(p.Summary)
	if len(details) > 0 {
		detailText := strings.Join(details, "; ")
		if out != "" {
			out += " (" + detailText + ")"
		} else {
			out = detailText
		}
	}
	if runes := []rune(out); len(runes) > maxAssistantProposalSummaryRunes {
		out = string(runes[:maxAssistantProposalSummaryRunes-1]) + "…"
	}
	return out
}

func (s *Server) handleAssistantMessage(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if s.coach == nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusServiceUnavailable, "", "Rule Assistant is not configured.", "")
		return
	}

	prompt := strings.TrimSpace(r.FormValue("prompt"))
	if prompt == "" {
		if isHTMXPartial(r) {
			s.renderAssistantOnly(w, r, user, sess, "Please describe the rule you want to build.")
			return
		}
		http.Redirect(w, r, s.signedRedirectURL(sess, "/", url.Values{"assistant": {"open"}}, "err", "Please describe the rule you want to build.")+"#assistant-panel", http.StatusSeeOther)
		return
	}

	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft for assistant message failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	galSummary, err := s.db.ListGALSummary(r.Context())
	if err != nil {
		logWarn(s.logger, "web: load GAL summary for assistant failed", err)
		http.Error(w, "load GAL directory failed", http.StatusInternalServerError)
		return
	}

	st := decodeAssistantState(dr.AssistantStateJSON)
	resp, err := s.coach.BuildRuleTurn(r.Context(), user.ID, coach.AssistantRequest{
		Workflow:   wf,
		GALSummary: galSummary,
		History:    st.Turns,
		Message:    prompt,
	})
	if err != nil {
		if isHTMXPartial(r) {
			s.renderAssistantOnly(w, r, user, sess, "Assistant could not process that request: "+err.Error())
			return
		}
		http.Redirect(w, r, s.signedRedirectURL(sess, "/", url.Values{"assistant": {"open"}}, "err", "Assistant error: "+err.Error())+"#assistant-panel", http.StatusSeeOther)
		return
	}

	st.Turns = append(st.Turns,
		coach.AssistantTurn{Role: "user", Content: prompt},
		coach.AssistantTurn{Role: "assistant", Content: formatAssistantTurnContent(resp)},
	)
	st.Turns = trimAssistantTurns(st.Turns)
	st.LastQuestions = resp.Questions
	st.LastProposal = resp.Proposal
	st.SourceRevision = dr.Revision

	raw, err := json.Marshal(st)
	if err != nil {
		logWarn(s.logger, "web: encode assistant state failed", err)
		http.Error(w, "encode assistant state failed", http.StatusInternalServerError)
		return
	}
	if err := s.db.ForUser(user.ID).SaveAssistantState(r.Context(), string(raw)); err != nil {
		logWarn(s.logger, "web: save assistant state failed", err)
		http.Error(w, "save assistant state failed", http.StatusInternalServerError)
		return
	}

	if isHTMXPartial(r) {
		s.renderAssistantOnly(w, r, user, sess, "")
		return
	}
	http.Redirect(w, r, "/?assistant=open#assistant-panel", http.StatusSeeOther)
}

func (s *Server) handleAssistantApply(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft for assistant apply failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	expectedRev := parseDraftRevision(r)
	st := decodeAssistantState(dr.AssistantStateJSON)
	if st.LastProposal == nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusBadRequest, "", "No assistant rule proposal to apply.", "")
		return
	}
	if expectedRev != dr.Revision || (st.SourceRevision != 0 && st.SourceRevision != dr.Revision) {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusConflict, "", "Draft changed after the assistant built this rule — please ask again or reset.", "")
		return
	}
	submittedProposalID := strings.TrimSpace(r.FormValue("proposal_id"))
	actualProposalID := assistantProposalID(st.LastProposal)
	if submittedProposalID == "" || subtle.ConstantTimeCompare([]byte(submittedProposalID), []byte(actualProposalID)) != 1 {
		const conflictMsg = "A newer assistant rule proposal replaced this one — review the current proposal below and click Apply again."
		s.renderBoardView(w, r, user, sess, boardRenderOpts{
			Status:         http.StatusConflict,
			ErrMsg:         conflictMsg,
			AssistantOpen:  true,
			AssistantError: conflictMsg,
		})
		return
	}

	mode := strings.TrimSpace(r.FormValue("mode"))
	if mode == "" {
		mode = st.LastProposal.Mode
	}
	targetNodeID := st.LastProposal.TargetNodeID
	targetBranchID := st.LastProposal.TargetBranchID
	if mode == "open_lane" {
		if rawLane := strings.TrimSpace(r.FormValue("target_lane")); rawLane != "" {
			if nid, bid, ok := strings.Cut(rawLane, ":"); ok {
				targetNodeID = ir.NodeID(nid)
				targetBranchID = bid
			}
		}
	}

	nextWF, err := ir.SpliceSubtree(wf, mode, targetNodeID, targetBranchID, st.LastProposal.SubRootID, st.LastProposal.Nodes)
	if err != nil {
		s.renderBoardWithStatus(w, r, user, sess, http.StatusUnprocessableEntity, "", "Could not apply assistant rule: "+err.Error(), "")
		return
	}

	irBytes, err := ir.Marshal(nextWF)
	if err != nil {
		http.Error(w, "marshal draft failed", http.StatusInternalServerError)
		return
	}

	repo := s.db.ForUser(user.ID)
	summary := "Assistant: " + st.LastProposal.Summary
	if strings.TrimSpace(st.LastProposal.Summary) == "" {
		summary = "Assistant rule"
	}
	if _, err := repo.SaveDraft(r.Context(), expectedRev, irBytes, summary); err != nil {
		if errors.Is(err, db.ErrRevisionConflict) {
			s.renderBoardWithStatus(w, r, user, sess, http.StatusConflict, "", "Another tab updated your draft — reloaded the latest version.", "")
			return
		}
		logWarn(s.logger, "web: save assistant rule draft failed", err)
		s.renderBoardWithStatus(w, r, user, sess, http.StatusInternalServerError, "", "Could not save assistant rule.", "")
		return
	}
	if err := repo.ClearAssistantState(r.Context()); err != nil {
		logWarn(s.logger, "web: clear assistant state after apply failed", err)
	}

	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
		Toast: "Applied assistant rule to draft",
	}, s.signedRedirectURL(sess, "/", nil, "toast", "Applied assistant rule to draft"))
}

func (s *Server) handleAssistantReset(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if err := s.db.ForUser(user.ID).ClearAssistantState(r.Context()); err != nil {
		logWarn(s.logger, "web: reset assistant state failed", err)
		http.Error(w, "reset assistant failed", http.StatusInternalServerError)
		return
	}
	if isHTMXPartial(r) {
		s.renderAssistantOnly(w, r, user, sess, "")
		return
	}
	http.Redirect(w, r, "/?assistant=open#assistant-panel", http.StatusSeeOther)
}

func (s *Server) renderAssistantOnly(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session, errMsg string) {
	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft for assistant render failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}
	vm := buildAssistantVM(dr, wf, s.sessions.CSRFToken(sess), true, errMsg)
	s.templates.renderBlock(w, http.StatusOK, "board.html", "assistant", vm)
}
