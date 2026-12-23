package web

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	webassets "github.com/jstillwa/mailchute/web"
)

func TestHelpFilmHasPlayerAndTranscript(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	req := httptest.NewRequest(http.MethodGet, "/help", nil)
	req.Host = "mailchute.example.com"
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /help status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`src="/static/js/help-film.js"`,
		`id="film-player" hidden`,
		"Read the story",
		"This is Sam. Sam has 4,812 unread emails.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /help missing %q", want)
		}
	}
	// help-film.js draws exactly 12 scenes and takes their timings from these rows.
	if got := strings.Count(body, "data-seconds="); got != 12 {
		t.Errorf("transcript scenes = %d, want 12", got)
	}
}

func TestHelpFilmScriptAvoidsForbiddenSinks(t *testing.T) {
	raw, err := fs.ReadFile(webassets.FS, "static/js/help-film.js")
	if err != nil {
		t.Fatal(err)
	}
	// The SVG namespace is an identifier, not a network address.
	js := strings.ReplaceAll(string(raw), "http://www.w3.org/2000/svg", "")
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "eval(", "new Function", "localStorage", "sessionStorage", "http://", "https://"} {
		if strings.Contains(js, bad) {
			t.Errorf("forbidden %q in help-film.js", bad)
		}
	}
}
