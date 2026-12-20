package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
)

func (s *Server) handleAdminGet(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	since := s.now().Add(-30 * 24 * time.Hour)
	metrics, err := s.db.AdminMetrics(r.Context(), since)
	if err != nil {
		http.Error(w, "failed to load admin metrics", http.StatusInternalServerError)
		return
	}

	healthSummary := "Healthy"
	if err := s.db.ReadyCheck(r.Context()); err != nil {
		healthSummary = "Degraded"
	} else if s.canaryHalted != nil && s.canaryHalted() {
		healthSummary = "Halted (RBAC canary)"
	}

	s.templates.render(w, http.StatusOK, "admin.html", adminVM{
		pageChrome: pageChrome{
			ShowTopbar:     true,
			SectionLabel:   "Admin",
			ActiveNav:      "admin",
			DisableHistory: true,
			User:           user,
			CSRFToken:      s.sessions.CSRFToken(sess),
			OKBanner:       s.verifiedBanner(r, sess, "ok"),
			ErrorBanner:    s.verifiedBanner(r, sess, "err"),
		},
		HealthSummary: healthSummary,
		Metrics:       metrics,
	})
}

func (s *Server) handleAdminKillSwitch(w http.ResponseWriter, r *http.Request, actor db.User, sess db.Session) {
	targetUserID := strings.TrimSpace(r.FormValue("user_id"))
	ctx := r.Context()

	if targetUserID != "" {
		repo := s.db.ForUser(targetUserID)
		if _, err := repo.PauseUserAndConnections(ctx); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				http.Redirect(w, r, s.signedRedirectURL(sess, "/admin", nil, "err", "User not found."), http.StatusSeeOther)
				return
			}
			logWarn(s.logger, "web: pause user kill switch failed", err)
			http.Redirect(w, r, s.signedRedirectURL(sess, "/admin", nil, "err", "Failed to pause user."), http.StatusSeeOther)
			return
		}
		if s.logger != nil {
			s.logger.Warn("web: admin paused user sorting",
				"actor_user_id", actor.ID,
				"actor_email", actor.Email,
				"target_user_id", targetUserID,
			)
		}
		s.jiraMetaCache.evictUser(targetUserID)
		http.Redirect(w, r, s.signedRedirectURL(sess, "/admin", nil, "ok", "Paused sorting and integrations for user "+targetUserID+"."), http.StatusSeeOther)
		return
	}

	if r.FormValue("confirm_kill") != "1" {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/admin", nil, "err", "Confirm global pause before triggering kill switch."), http.StatusSeeOther)
		return
	}

	paused, pausedConns, err := s.db.ExecuteGlobalKillSwitch(ctx)
	if err != nil {
		logWarn(s.logger, "web: global kill switch failed", err)
		http.Redirect(w, r, s.signedRedirectURL(sess, "/admin", nil, "err", "Global kill switch failed."), http.StatusSeeOther)
		return
	}
	if s.logger != nil {
		s.logger.Warn("web: admin executed global kill switch",
			"actor_user_id", actor.ID,
			"actor_email", actor.Email,
			"scope", "global",
			"paused_users", paused,
			"paused_connections", pausedConns,
		)
	}
	s.jiraMetaCache.evictAll()
	http.Redirect(w, r, s.signedRedirectURL(sess, "/admin", nil, "ok", fmt.Sprintf("Kill switch executed: paused %d active user(s) and %d active connection(s).", paused, pausedConns)), http.StatusSeeOther)
}
