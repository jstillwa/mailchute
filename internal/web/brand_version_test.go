package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"golang.org/x/net/html"
)

func TestFormatBrandVersionTip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		version     string
		releaseDate string
		want        string
	}{
		{
			name:        "version and release date",
			version:     "v1.2.1",
			releaseDate: "2026-12-20",
			want:        "Mailchute v1.2.1 · Released 2026-12-20",
		},
		{
			name:        "version only",
			version:     "v1.2.1",
			releaseDate: "",
			want:        "Mailchute v1.2.1",
		},
		{
			name:        "empty values default to dev",
			version:     "",
			releaseDate: "",
			want:        "Mailchute dev",
		},
		{
			name:        "whitespace trimmed",
			version:     "  v1.2.1 ",
			releaseDate: " 2026-12-20  ",
			want:        "Mailchute v1.2.1 · Released 2026-12-20",
		},
		{
			name:        "whitespace version defaults to dev with date",
			version:     "   ",
			releaseDate: "2026-12-20",
			want:        "Mailchute dev · Released 2026-12-20",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := formatBrandVersionTip(tc.version, tc.releaseDate); got != tc.want {
				t.Errorf("formatBrandVersionTip(%q, %q) = %q, want %q", tc.version, tc.releaseDate, got, tc.want)
			}
		})
	}
}

func newBrandTestServer(t *testing.T, version, releaseDate string) (*Server, *db.DB, *auth.SessionManager) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "brand-test.db")
	database, err := db.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	baseURL, err := url.Parse("http://localhost:8080")
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSessionManager(auth.SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{
		DB:           database,
		Sessions:     sessions,
		Coach:        stubCoach{},
		Decider:      stubDecider{},
		StormLimiter: decider.NewStormLimiter(500, nil),
		Version:      version,
		ReleaseDate:  releaseDate,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, database, sessions
}

func TestBrandVersionTooltipRendered(t *testing.T) {
	t.Run("configured version and date across topbar pages", func(t *testing.T) {
		const wantTip = "Mailchute v1.2.1 · Released 2026-12-20"
		srv, database, sessions := newBrandTestServer(t, "v1.2.1", "2026-12-20")
		_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

		for _, route := range []string{"/", "/integrations", "/activity", "/help"} {
			t.Run(route, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, route, nil)
				req.AddCookie(cookie)
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s status = %d, want 200", route, rec.Code)
				}

				body := rec.Body.String()
				wantSpan := `<span class="brand-tooltip" id="brand-version-tip" role="tooltip">` + wantTip + `</span>`
				if !strings.Contains(body, wantSpan) {
					t.Errorf("GET %s missing %s", route, wantSpan)
				}

				doc, err := html.Parse(strings.NewReader(body))
				if err != nil {
					t.Fatalf("html.Parse(%s): %v", route, err)
				}

				brands := findElementsByClass(doc, "brand")
				if len(brands) != 1 {
					t.Fatalf("GET %s found %d .brand elements, want 1", route, len(brands))
				}
				brand := brands[0]
				if got, ok := htmlAttr(brand, "aria-describedby"); !ok || got != "brand-version-tip" {
					t.Errorf("GET %s .brand aria-describedby = %q (present=%v), want %q", route, got, ok, "brand-version-tip")
				}
				if got, ok := htmlAttr(brand, "title"); ok {
					t.Errorf("GET %s .brand unexpectedly has title=%q", route, got)
				}

				tip := findElementByID(doc, "brand-version-tip")
				if tip == nil {
					t.Fatalf("GET %s missing #brand-version-tip", route)
				}
				if tip.Data != "span" {
					t.Errorf("GET %s #brand-version-tip tag = <%s>, want <span>", route, tip.Data)
				}
				if !hasHTMLClass(tip, "brand-tooltip") {
					t.Errorf("GET %s #brand-version-tip missing class brand-tooltip", route)
				}
				if got, ok := htmlAttr(tip, "role"); !ok || got != "tooltip" {
					t.Errorf("GET %s #brand-version-tip role = %q (present=%v), want %q", route, got, ok, "tooltip")
				}
				if got := htmlNodeText(tip); got != wantTip {
					t.Errorf("GET %s #brand-version-tip text = %q, want %q", route, got, wantTip)
				}
			})
		}
	})

	t.Run("default empty version and date renders Mailchute dev", func(t *testing.T) {
		srv, database, sessions := newBrandTestServer(t, "", "")
		_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rec.Code)
		}

		doc, err := html.Parse(strings.NewReader(rec.Body.String()))
		if err != nil {
			t.Fatalf("html.Parse(/): %v", err)
		}
		tip := findElementByID(doc, "brand-version-tip")
		if tip == nil {
			t.Fatalf("GET / missing #brand-version-tip")
		}
		if got := htmlNodeText(tip); got != "Mailchute dev" {
			t.Errorf("GET / #brand-version-tip text = %q, want %q", got, "Mailchute dev")
		}
	})
}

func TestFaviconAndBrandMarks(t *testing.T) {
	srv, database, sessions := newBrandTestServer(t, "v1.5.0", "2026-12-20")
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	assertFaviconLink := func(t *testing.T, doc *html.Node, route string) {
		t.Helper()
		var found *html.Node
		walkHTML(doc, func(n *html.Node) {
			if found != nil || n.Type != html.ElementNode || n.Data != "link" {
				return
			}
			rel, _ := htmlAttr(n, "rel")
			if rel == "icon" {
				found = n
			}
		})
		if found == nil {
			t.Fatalf("GET %s missing <link rel=\"icon\">", route)
		}
		if got, _ := htmlAttr(found, "type"); got != "image/svg+xml" {
			t.Errorf("GET %s favicon link type = %q, want %q", route, got, "image/svg+xml")
		}
		if got, _ := htmlAttr(found, "href"); got != "/static/favicon.svg" {
			t.Errorf("GET %s favicon link href = %q, want %q", route, got, "/static/favicon.svg")
		}
	}

	assertPachinkoSVG := func(t *testing.T, svg *html.Node, wantSize, route, className string) {
		t.Helper()
		if svg == nil {
			t.Fatalf("GET %s missing .%s svg", route, className)
		}
		if svg.Data != "svg" {
			t.Fatalf("GET %s .%s tag = <%s>, want <svg>", route, className, svg.Data)
		}
		if got, _ := htmlAttr(svg, "viewBox"); got != "0 0 32 32" {
			t.Errorf("GET %s .%s viewBox = %q, want %q", route, className, got, "0 0 32 32")
		}
		if got, _ := htmlAttr(svg, "width"); got != wantSize {
			t.Errorf("GET %s .%s width = %q, want %q", route, className, got, wantSize)
		}
		if got, _ := htmlAttr(svg, "height"); got != wantSize {
			t.Errorf("GET %s .%s height = %q, want %q", route, className, got, wantSize)
		}
		if got, _ := htmlAttr(svg, "aria-hidden"); got != "true" {
			t.Errorf("GET %s .%s aria-hidden = %q, want %q", route, className, got, "true")
		}
	}

	t.Run("favicon.svg serves 200 SVG without aria-hidden", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/static/favicon.svg", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /static/favicon.svg status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
			t.Errorf("GET /static/favicon.svg Content-Type = %q, want image/svg+xml", ct)
		}
		body := rec.Body.String()
		for _, want := range []string{
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32" width="32" height="32"`,
			`fill="#181c22"`,
			`stroke="#f9f8f5"`,
			`stroke="#7c828c"`,
			`fill="#3730a3"`,
			`fill="#166534"`,
			`fill="#0f766e"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("favicon.svg missing %q", want)
			}
		}
		if strings.Contains(body, "aria-hidden") {
			t.Errorf("standalone favicon.svg must not contain aria-hidden")
		}
	})

	t.Run("base.html links favicon and renders 22x22 .brand-mark SVG with intact tooltip", func(t *testing.T) {
		for _, route := range []string{"/", "/integrations", "/activity", "/help"} {
			req := httptest.NewRequest(http.MethodGet, route, nil)
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", route, rec.Code)
			}
			doc, err := html.Parse(strings.NewReader(rec.Body.String()))
			if err != nil {
				t.Fatalf("html.Parse(%s): %v", route, err)
			}
			assertFaviconLink(t, doc, route)

			brands := findElementsByClass(doc, "brand")
			if len(brands) != 1 {
				t.Fatalf("GET %s found %d .brand elements, want 1", route, len(brands))
			}
			brand := brands[0]
			if got, ok := htmlAttr(brand, "aria-describedby"); !ok || got != "brand-version-tip" {
				t.Errorf("GET %s .brand aria-describedby = %q (present=%v), want %q", route, got, ok, "brand-version-tip")
			}
			marks := findElementsByClass(brand, "brand-mark")
			if len(marks) != 1 {
				t.Fatalf("GET %s found %d .brand-mark elements inside .brand, want 1", route, len(marks))
			}
			assertPachinkoSVG(t, marks[0], "22", route, "brand-mark")

			tip := findElementByID(doc, "brand-version-tip")
			if tip == nil || htmlNodeText(tip) != "Mailchute v1.5.0 · Released 2026-12-20" {
				t.Errorf("GET %s missing or altered #brand-version-tip", route)
			}
		}
	})

	t.Run("login.html links favicon and renders 48x48 .login-mark SVG", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /login status = %d, want 200", rec.Code)
		}
		doc, err := html.Parse(strings.NewReader(rec.Body.String()))
		if err != nil {
			t.Fatalf("html.Parse(/login): %v", err)
		}
		assertFaviconLink(t, doc, "/login")

		cards := findElementsByClass(doc, "login-card")
		if len(cards) != 1 {
			t.Fatalf("GET /login found %d .login-card elements, want 1", len(cards))
		}
		marks := findElementsByClass(cards[0], "login-mark")
		if len(marks) != 1 {
			t.Fatalf("GET /login found %d .login-mark elements inside .login-card, want 1", len(marks))
		}
		assertPachinkoSVG(t, marks[0], "48", "/login", "login-mark")
	})
}
