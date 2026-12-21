package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/db"
)

const maxUIBodyBytes = 256 << 10 // 256 KB

type ctxKey int

const (
	ctxUserKey ctxKey = iota + 1
	ctxSessionKey
)

func buildCSPHeader(oktaOrigin string) string {
	formAction := "'self'"
	if clean := sanitizeOriginForCSP(oktaOrigin); clean != "" {
		formAction = "'self' " + clean
	}
	return "default-src 'self'; script-src 'self'; object-src 'none'; form-action " + formAction + "; base-uri 'none'; frame-ancestors 'none'"
}

func sanitizeOriginForCSP(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	if strings.ContainsAny(u.Host, "; \t\r\n") {
		return ""
	}
	return "https://" + strings.ToLower(u.Host)
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.status = http.StatusOK
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(p)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (s *Server) withAccessLog(surface string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		method := r.Method
		path := r.URL.Path
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		logger := s.logger
		if logger == nil {
			logger = slog.Default()
		}
		durationMS := time.Since(start).Milliseconds()
		if path == "/health" || path == "/readyz" {
			logger.Debug("http request",
				"surface", surface,
				"method", method,
				"path", path,
				"status", rec.status,
				"duration_ms", durationMS,
			)
			return
		}
		logger.Info("http request",
			"surface", surface,
			"method", method,
			"path", path,
			"status", rec.status,
			"duration_ms", durationMS,
		)
	})
}

func (s *Server) withSecurityAndRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logger := s.logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.Error("web: recovered panic", "path", r.URL.Path, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()

		h := w.Header()
		h.Set("Content-Security-Policy", s.cspHeader)
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")

		isStatic := strings.HasPrefix(r.URL.Path, "/static/")
		if !isStatic {
			h.Set("Vary", "HX-Request, HX-Request-Type, HX-History-Restore-Request")
			h.Set("Cache-Control", "no-store")
		}

		isNonSafe := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
		if isNonSafe {
			r.Body = http.MaxBytesReader(w, r.Body, maxUIBodyBytes)
			if r.URL.Path != "/dev/login" {
				user, sess, err := s.sessions.Authenticate(r.Context(), r)
				if err != nil {
					if errors.Is(err, auth.ErrNoSession) && r.Header.Get("HX-Request") == "true" {
						w.Header().Set("Cache-Control", "private, no-store")
						w.Header().Set("HX-Redirect", "/login")
						w.WriteHeader(http.StatusNoContent)
						return
					}
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				if err := s.sessions.VerifyCSRF(r, sess); err != nil {
					http.Error(w, "invalid csrf token", http.StatusForbidden)
					return
				}
				ctx := context.WithValue(r.Context(), ctxUserKey, user)
				ctx = context.WithValue(ctx, ctxSessionKey, sess)
				r = r.WithContext(ctx)
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleMissingRBAC(w http.ResponseWriter, r *http.Request, userID string) {
	_ = s.sessions.DestroyAllSessions(r.Context(), userID)
	cookieName := s.sessions.CookieName()
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   strings.HasPrefix(cookieName, "__Host-"),
		SameSite: http.SameSiteLaxMode,
	})
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("HX-Redirect", "/login?err=missing_rbac")
		w.WriteHeader(http.StatusForbidden)
		return
	}
	http.Error(w, "forbidden: missing RBAC group membership", http.StatusForbidden)
}

func (s *Server) requireSession(next func(http.ResponseWriter, *http.Request, db.User, db.Session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if user, ok := r.Context().Value(ctxUserKey).(db.User); ok {
			if sess, ok2 := r.Context().Value(ctxSessionKey).(db.Session); ok2 {
				if !user.InRBACGroup && r.URL.Path != "/auth/logout" {
					s.handleMissingRBAC(w, r, user.ID)
					return
				}
				next(w, r, user, sess)
				return
			}
		}

		user, sess, err := s.sessions.Authenticate(r.Context(), r)
		if err != nil {
			if errors.Is(err, auth.ErrNoSession) {
				w.Header().Set("Cache-Control", "private, no-store")
				if r.Header.Get("HX-Request") == "true" {
					// 204 with HX-Redirect avoids swapping the login page into an HTMX target.
					w.Header().Set("HX-Redirect", "/login")
					w.WriteHeader(http.StatusNoContent)
					return
				}
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !user.InRBACGroup && r.URL.Path != "/auth/logout" {
			s.handleMissingRBAC(w, r, user.ID)
			return
		}
		next(w, r, user, sess)
	}
}

func (s *Server) requireAdmin(next func(http.ResponseWriter, *http.Request, db.User, db.Session)) http.HandlerFunc {
	return s.requireSession(func(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
		if !user.IsAdmin {
			http.Error(w, "forbidden: admin required", http.StatusForbidden)
			return
		}
		next(w, r, user, sess)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(payload))
}

func (s *Server) signBanner(sess db.Session, param, msg string) string {
	mac := hmac.New(sha256.New, sess.TokenHash)
	_, _ = mac.Write([]byte("banner\x00" + param + "\x00" + msg))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

func (s *Server) signedRedirectURL(sess db.Session, basePath string, params url.Values, bannerParam, bannerMsg string) string {
	q := url.Values{}
	for k, vals := range params {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if bannerParam != "" && bannerMsg != "" {
		q.Set(bannerParam, bannerMsg)
		q.Set("bmac", s.signBanner(sess, bannerParam, bannerMsg))
	}
	if encoded := q.Encode(); encoded != "" {
		return basePath + "?" + encoded
	}
	return basePath
}

func (s *Server) verifiedBanner(r *http.Request, sess db.Session, param string) string {
	q := r.URL.Query()
	msg := q.Get(param)
	if msg == "" {
		return ""
	}
	want := s.signBanner(sess, param, msg)
	got := q.Get("bmac_" + param)
	if got == "" {
		got = q.Get("bmac")
	}
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return ""
	}
	return strings.TrimSpace(msg)
}

func logWarn(logger *slog.Logger, msg string, err error) {
	if logger != nil && err != nil {
		logger.Warn(msg, "error", err.Error())
	}
}
