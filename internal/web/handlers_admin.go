package web

import (
	"fmt"
	"net/http"
	"net/url"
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
	}

	s.templates.render(w, http.StatusOK, "admin.html", adminVM{
		pageChrome: pageChrome{
			ShowTopbar:     true,
			SectionLabel:   "Admin",
			ActiveNav:      "admin",
			DisableHistory: true,
			User:           user,
			CSRFToken:      s.sessions.CSRFToken(sess),
			OKBanner:       strings.TrimSpace(r.URL.Query().Get("ok")),
			ErrorBanner:    strings.TrimSpace(r.URL.Query().Get("err")),
		},
		HealthSummary: healthSummary,
		Metrics:       metrics,
	})
}

func (s *Server) handleAdminKillSwitch(w http.ResponseWriter, r *http.Request, _ db.User, _ db.Session) {
	targetUserID := strings.TrimSpace(r.FormValue("user_id"))
	ctx := r.Context()

	if targetUserID != "" {
		if err := s.db.ForUser(targetUserID).SetSortingEnabled(ctx, false); err != nil {
			http.Redirect(w, r, "/admin?err="+url.QueryEscape("User not found."), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin?ok="+url.QueryEscape("Paused sorting for user "+targetUserID+"."), http.StatusSeeOther)
		return
	}

	if r.FormValue("confirm_kill") != "1" {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Confirm global pause before triggering kill switch."), http.StatusSeeOther)
		return
	}

	users, err := s.db.ListUsers(ctx)
	if err != nil {
		http.Error(w, "list users failed", http.StatusInternalServerError)
		return
	}
	paused := 0
	for _, u := range users {
		if u.SortingEnabled {
			if err := s.db.ForUser(u.ID).SetSortingEnabled(ctx, false); err == nil {
				paused++
			}
		}
	}
	http.Redirect(w, r, "/admin?ok="+url.QueryEscape(fmt.Sprintf("Kill switch executed: paused %d active user(s).", paused)), http.StatusSeeOther)
}
