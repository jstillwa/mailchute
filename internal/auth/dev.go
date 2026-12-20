//go:build devmode

package auth

import (
	"errors"
	"html"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jstillwa/mailchute/internal/db"
)

const devOktaIssuer = "https://dev.local"

const devLoginHTML = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Dev Login · Mailchute</title></head>
<body>
  <main>
    <h1>Development User Switcher</h1>
    <form method="post" action="/dev/login">
      <label for="email">Email</label>
      <input id="email" name="email" type="email" value="dev@example.com" required>
      <label for="display_name">Display Name</label>
      <input id="display_name" name="display_name" type="text" value="Dev User">
      <label><input type="checkbox" name="is_admin" value="1"> Admin</label>
      <input type="hidden" name="next" value="%s">
      <button type="submit">Sign in (devmode)</button>
    </form>
  </main>
</body>
</html>`

// RegisterDevRoutes mounts GET/POST /dev/login exclusively in -tags devmode builds.
func RegisterDevRoutes(mux *http.ServeMux, database *db.DB, sessions *SessionManager, logger *slog.Logger) {
	if mux == nil || database == nil || sessions == nil {
		return
	}

	mux.HandleFunc("GET /dev/login", func(w http.ResponseWriter, r *http.Request) {
		nextPath, err := ValidateRelativeRedirect(r.URL.Query().Get("next"))
		if err != nil {
			nextPath = "/"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(strings.Replace(devLoginHTML, "%s", html.EscapeString(nextPath), 1)))
	})

	mux.HandleFunc("POST /dev/login", func(w http.ResponseWriter, r *http.Request) {
		if err := sessions.verifyRequestOrigin(r); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
		if email == "" || !strings.Contains(email, "@") {
			http.Error(w, "valid email is required", http.StatusBadRequest)
			return
		}
		displayName := strings.TrimSpace(r.FormValue("display_name"))
		if displayName == "" {
			displayName = email
		}
		isAdmin := r.FormValue("is_admin") == "1"

		sub := "dev-" + email
		user, err := database.UserByOkta(r.Context(), devOktaIssuer, sub)
		switch {
		case errors.Is(err, db.ErrNotFound):
			user, err = database.CreateUser(r.Context(), db.NewUser{
				OktaIssuer:    devOktaIssuer,
				OktaSub:       sub,
				ADImmutableID: "dev-ad-" + email,
				EntraOID:      "dev-oid-" + email,
				Email:         email,
				DisplayName:   displayName,
				IsAdmin:       isAdmin,
				InRBACGroup:   true,
			})
		case err == nil:
			repo := database.ForUser(user.ID)
			if err = repo.SetDisplayName(r.Context(), displayName); err == nil {
				err = repo.SetIsAdmin(r.Context(), isAdmin)
			}
		}
		if err != nil {
			if logger != nil {
				logger.Error("auth: dev login failed", "error", err.Error())
			}
			http.Error(w, "dev login failed", http.StatusInternalServerError)
			return
		}

		if _, err := sessions.RotateSession(r.Context(), w, r, user.ID); err != nil {
			http.Error(w, "session creation failed", http.StatusInternalServerError)
			return
		}

		nextPath, err := ValidateRelativeRedirect(r.FormValue("next"))
		if err != nil {
			nextPath = "/"
		}
		http.Redirect(w, r, nextPath, http.StatusSeeOther)
	})
}
