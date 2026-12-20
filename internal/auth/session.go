// Package auth implements Okta OIDC login (Authorization Code + PKCE + RS256),
// immutable Okta->Entra identity binding, SHA-256 hashed session cookies, and
// domain-separated CSRF protection.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
)

const (
	IdleSessionTimeout = 12 * time.Hour
	MaxSessionLifetime = 24 * time.Hour
	minSecretBytes     = 32

	secureSessionCookieName   = "__Host-mailchute_session"
	loopbackSessionCookieName = "mailchute_session"
	csrfDomainPrefix          = "mailchute-csrf-v1|"
)

var (
	ErrNoSession   = errors.New("auth: no valid session")
	ErrCSRFInvalid = errors.New("auth: invalid CSRF token or origin")
)

// SessionConfig configures SessionManager.
type SessionConfig struct {
	DB         *db.DB
	BaseURL    *url.URL
	Secret     []byte // >= 32 bytes (used for signed OIDC state cookies and fallback CSRF HMAC)
	CSRFSecret []byte // optional; when set, must be >= 32 bytes and keys CSRFToken HMAC
	Logger     *slog.Logger
	Now        func() time.Time
}

// SessionManager manages CSPRNG cookie sessions and per-session CSRF tokens.
type SessionManager struct {
	db             *db.DB
	isHTTPS        bool
	expectedOrigin string
	secret         []byte
	csrfSecret     []byte
	logger         *slog.Logger
	now            func() time.Time
}

// NewSessionManager creates a hardened SessionManager.
func NewSessionManager(cfg SessionConfig) (*SessionManager, error) {
	if cfg.DB == nil {
		return nil, errors.New("auth: DB is required")
	}
	if cfg.BaseURL == nil {
		return nil, errors.New("auth: BaseURL is required")
	}
	if len(cfg.Secret) < minSecretBytes {
		return nil, fmt.Errorf("auth: session secret must be at least %d bytes", minSecretBytes)
	}
	if len(cfg.CSRFSecret) > 0 && len(cfg.CSRFSecret) < minSecretBytes {
		return nil, fmt.Errorf("auth: CSRF secret must be at least %d bytes", minSecretBytes)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	secretCopy := make([]byte, len(cfg.Secret))
	copy(secretCopy, cfg.Secret)

	csrfSecretCopy := secretCopy
	if len(cfg.CSRFSecret) > 0 {
		csrfSecretCopy = make([]byte, len(cfg.CSRFSecret))
		copy(csrfSecretCopy, cfg.CSRFSecret)
	}

	return &SessionManager{
		db:             cfg.DB,
		isHTTPS:        strings.EqualFold(cfg.BaseURL.Scheme, "https"),
		expectedOrigin: normalizedOrigin(cfg.BaseURL),
		secret:         secretCopy,
		csrfSecret:     csrfSecretCopy,
		logger:         logger,
		now:            nowFn,
	}, nil
}

// CookieName returns __Host-mailchute_session over HTTPS, or mailchute_session
// on loopback HTTP.
func (m *SessionManager) CookieName() string {
	if m.isHTTPS {
		return secureSessionCookieName
	}
	return loopbackSessionCookieName
}

// CreateSession generates a fresh 256-bit CSPRNG token, stores only its
// SHA-256 hex digest in SQLite, and sets the hardened session cookie.
func (m *SessionManager) CreateSession(ctx context.Context, w http.ResponseWriter, userID string) (db.Session, error) {
	rawToken, err := randomToken32()
	if err != nil {
		return db.Session{}, err
	}
	tokenHash := hashSessionToken(rawToken)
	expiresAt := m.now().Add(IdleSessionTimeout)

	if err := m.db.ForUser(userID).CreateSession(ctx, tokenHash, expiresAt); err != nil {
		return db.Session{}, err
	}
	sess, err := m.db.SessionByTokenHash(ctx, tokenHash)
	if err != nil {
		return db.Session{}, err
	}

	http.SetCookie(w, &http.Cookie{
		Name:     m.CookieName(),
		Value:    rawToken,
		Path:     "/",
		MaxAge:   int(MaxSessionLifetime.Seconds()),
		HttpOnly: true,
		Secure:   m.isHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
	return sess, nil
}

// RotateSession deletes any prior session carried on r before minting a fresh
// session for userID.
func (m *SessionManager) RotateSession(ctx context.Context, w http.ResponseWriter, r *http.Request, userID string) (db.Session, error) {
	if r != nil {
		if c, err := r.Cookie(m.CookieName()); err == nil && strings.TrimSpace(c.Value) != "" {
			if err := m.db.DeleteSession(ctx, hashSessionToken(c.Value)); err != nil {
				return db.Session{}, fmt.Errorf("auth: delete prior session: %w", err)
			}
		}
	}
	return m.CreateSession(ctx, w, userID)
}

// Authenticate resolves the request cookie, enforces the 24h max session
// lifetime and 12h idle window, and performs rate-limited TouchSession (5m).
func (m *SessionManager) Authenticate(ctx context.Context, r *http.Request) (db.User, db.Session, error) {
	c, err := r.Cookie(m.CookieName())
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return db.User{}, db.Session{}, ErrNoSession
	}
	tokenHash := hashSessionToken(c.Value)
	sess, err := m.db.SessionByTokenHash(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.User{}, db.Session{}, ErrNoSession
		}
		return db.User{}, db.Session{}, err
	}

	now := m.now()
	maxExpires := sess.CreatedAt.Add(MaxSessionLifetime)
	if !now.Before(maxExpires) {
		_ = m.db.DeleteSession(ctx, tokenHash)
		return db.User{}, db.Session{}, ErrNoSession
	}

	newExpires := now.Add(IdleSessionTimeout)
	if maxExpires.Before(newExpires) {
		newExpires = maxExpires
	}
	_, _ = m.db.TouchSession(ctx, sess, newExpires)

	user, err := m.db.UserByID(ctx, sess.UserID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.User{}, db.Session{}, ErrNoSession
		}
		return db.User{}, db.Session{}, err
	}
	return user, sess, nil
}

// DestroyAllSessions revokes every session belonging to userID (e.g. on RBAC loss).
func (m *SessionManager) DestroyAllSessions(ctx context.Context, userID string) error {
	return m.db.ForUser(userID).DeleteSessions(ctx)
}

// Logout revokes the current session and clears the session cookie (POST only).
func (m *SessionManager) Logout(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return errors.New("auth: logout requires POST")
	}

	if err := m.verifyRequestOrigin(r); err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return err
	}

	var deleteErr error
	if c, err := r.Cookie(m.CookieName()); err == nil && strings.TrimSpace(c.Value) != "" {
		tokenHash := hashSessionToken(c.Value)
		sess, sErr := m.db.SessionByTokenHash(ctx, tokenHash)
		switch {
		case sErr == nil:
			if csrfErr := m.VerifyCSRF(r, sess); csrfErr != nil {
				http.Error(w, "forbidden", http.StatusForbidden)
				return csrfErr
			}
		case !errors.Is(sErr, db.ErrNotFound):
			deleteErr = fmt.Errorf("auth: lookup session: %w", sErr)
		}
		if deleteErr == nil {
			if err := m.db.DeleteSession(ctx, tokenHash); err != nil {
				deleteErr = fmt.Errorf("auth: delete session: %w", err)
			}
		}
	}

	m.clearCookie(w, m.CookieName())
	if deleteErr != nil {
		m.logger.Error("auth: failed to revoke session on logout", "error", deleteErr.Error())
		http.Error(w, "logout failed", http.StatusInternalServerError)
		return deleteErr
	}
	return nil
}

func (m *SessionManager) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   m.isHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
}

// CSRFToken derives a per-session CSRF token via HMAC-SHA256 with a distinct
// domain prefix ("mailchute-csrf-v1|") over the session token hash.
func (m *SessionManager) CSRFToken(sess db.Session) string {
	mac := hmac.New(sha256.New, m.csrfSecret)
	mac.Write([]byte(csrfDomainPrefix))
	mac.Write(sess.TokenHash)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyCSRF checks Origin / Sec-Fetch-Site headers (defense in depth) and
// compares the submitted token (X-CSRF-Token header or csrf_token form field)
// in constant time against CSRFToken(sess).
func (m *SessionManager) VerifyCSRF(r *http.Request, sess db.Session) error {
	if err := m.verifyRequestOrigin(r); err != nil {
		return err
	}
	if len(sess.TokenHash) == 0 {
		return ErrCSRFInvalid
	}

	submitted := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if submitted == "" {
		submitted = strings.TrimSpace(r.FormValue("csrf_token"))
	}
	if submitted == "" {
		return ErrCSRFInvalid
	}

	expected := m.CSRFToken(sess)
	if subtle.ConstantTimeCompare([]byte(submitted), []byte(expected)) != 1 {
		return ErrCSRFInvalid
	}
	return nil
}

func (m *SessionManager) verifyRequestOrigin(r *http.Request) error {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if origin != "" {
		if strings.EqualFold(origin, "null") {
			if sfs == "same-origin" {
				return nil
			}
			return ErrCSRFInvalid
		}
		u, err := url.Parse(origin)
		if err != nil || normalizedOrigin(u) != m.expectedOrigin {
			return ErrCSRFInvalid
		}
		return nil
	}
	if sfs != "" {
		switch sfs {
		case "same-origin", "none":
		default:
			return ErrCSRFInvalid
		}
	}
	return nil
}

func hashSessionToken(rawToken string) []byte {
	sum := sha256.Sum256([]byte(rawToken))
	return []byte(hex.EncodeToString(sum[:]))
}

func randomToken32() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("auth: generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func normalizedOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + host + ":" + port
}
