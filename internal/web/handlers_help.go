package web

import (
	"net/http"

	"github.com/jstillwa/mailchute/internal/db"
)

func (s *Server) handleHelpGet(w http.ResponseWriter, _ *http.Request, user db.User, sess db.Session) {
	s.templates.render(w, http.StatusOK, "help.html", struct {
		pageChrome
	}{
		pageChrome: pageChrome{
			ShowTopbar:     true,
			SectionLabel:   "Help",
			ActiveNav:      "help",
			DisableHistory: true,
			User:           user,
			CSRFToken:      s.sessions.CSRFToken(sess),
		},
	})
}

func (s *Server) handleTutorialDismiss(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	repo := s.db.ForUser(user.ID)
	if err := repo.MarkTutorialSeen(r.Context()); err != nil {
		http.Error(w, "could not save tutorial status", http.StatusInternalServerError)
		return
	}
	if updated, err := repo.User(r.Context()); err == nil {
		user = updated
	}
	s.respondBoardSuccess(w, r, user, sess, boardRenderOpts{
		Toast: "Welcome tour completed",
	}, s.signedRedirectURL(sess, "/", nil, "toast", "Welcome tour completed"))
}

func (s *Server) handleTutorialReset(w http.ResponseWriter, r *http.Request, user db.User, _ db.Session) {
	if err := s.db.ForUser(user.ID).ResetTutorial(r.Context()); err != nil {
		http.Error(w, "could not reset welcome tour", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
