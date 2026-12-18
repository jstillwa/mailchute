package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/graph"
)

type fakeResolver struct {
	mu       sync.Mutex
	profiles map[string]graph.UserProfile
	inGroup  bool
}

func (f *fakeResolver) ResolveUser(_ context.Context, upn string) (graph.UserProfile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.profiles[upn]; ok {
		return p, nil
	}
	return graph.UserProfile{}, &graph.GraphError{Status: 404, Code: "ErrorItemNotFound"}
}

func (f *fakeResolver) CheckGroupMember(_ context.Context, _, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inGroup, nil
}

type mockOIDCServer struct {
	srv             *httptest.Server
	key             *rsa.PrivateKey
	kid             string
	mu              sync.Mutex
	issuedCodes     map[string]issuedAuthCode
	idTokenGroups   []string
	userInfoGroups  []string
	omitIDGroups    bool
	overrideSubject string
	now             func() time.Time
}

type issuedAuthCode struct {
	Nonce         string
	CodeChallenge string
	RedirectURI   string
	Subject       string
	Email         string
	Username      string
	Name          string
}

func newMockOIDCServer(t *testing.T, nowFn func() time.Time) *mockOIDCServer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	m := &mockOIDCServer{
		key:         key,
		kid:         "test-kid-1",
		issuedCodes: make(map[string]issuedAuthCode),
		now:         nowFn,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                m.srv.URL,
			"authorization_endpoint":                m.srv.URL + "/authorize",
			"token_endpoint":                        m.srv.URL + "/token",
			"userinfo_endpoint":                     m.srv.URL + "/userinfo",
			"jwks_uri":                              m.srv.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})

	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		nB64 := base64.RawURLEncoding.EncodeToString(m.key.N.Bytes())
		eB64 := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(m.key.E)).Bytes())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": "RSA",
					"use": "sig",
					"alg": "RS256",
					"kid": m.kid,
					"n":   nB64,
					"e":   eB64,
				},
			},
		})
	})

	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		code := r.FormValue("code")
		verifier := r.FormValue("code_verifier")
		redirectURI := r.FormValue("redirect_uri")

		m.mu.Lock()
		issued, ok := m.issuedCodes[code]
		delete(m.issuedCodes, code)
		idGroups := append([]string(nil), m.idTokenGroups...)
		omitID := m.omitIDGroups
		m.mu.Unlock()

		if !ok {
			http.Error(w, "invalid code", http.StatusBadRequest)
			return
		}
		if issued.RedirectURI != redirectURI {
			http.Error(w, "redirect_uri mismatch", http.StatusBadRequest)
			return
		}
		// Verify PKCE S256
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if gotChallenge != issued.CodeChallenge {
			http.Error(w, "pkce verifier mismatch", http.StatusBadRequest)
			return
		}

		now := m.now()
		claims := map[string]any{
			"iss":                m.srv.URL,
			"sub":                issued.Subject,
			"aud":                "test-client-id",
			"iat":                now.Unix(),
			"exp":                now.Add(15 * time.Minute).Unix(),
			"nonce":              issued.Nonce,
			"email":              issued.Email,
			"preferred_username": issued.Username,
			"name":               issued.Name,
		}
		if !omitID {
			claims["groups"] = idGroups
		}
		idToken := signRS256JWT(t, m.key, m.kid, claims)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "mock-access-" + code,
			"token_type":   "Bearer",
			"expires_in":   900,
			"id_token":     idToken,
		})
	})

	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		groups := append([]string(nil), m.userInfoGroups...)
		sub := m.overrideSubject
		m.mu.Unlock()
		if sub == "" {
			sub = "okta-sub-1"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sub":                sub,
			"email":              "alice@example.com",
			"preferred_username": "alice@example.com",
			"name":               "Alice Admin",
			"groups":             groups,
		})
	})

	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockOIDCServer) issueFromAuthorizeRedirect(t *testing.T, authRedirectURL string, subj, email, username, name string) string {
	t.Helper()
	u, err := url.Parse(authRedirectURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("missing PKCE S256 parameters in authorize URL: %s", authRedirectURL)
	}
	code := "auth-code-" + q.Get("state")[:8]
	m.mu.Lock()
	m.issuedCodes[code] = issuedAuthCode{
		Nonce:         q.Get("nonce"),
		CodeChallenge: q.Get("code_challenge"),
		RedirectURI:   q.Get("redirect_uri"),
		Subject:       subj,
		Email:         email,
		Username:      username,
		Name:          name,
	}
	m.mu.Unlock()
	return code
}

func signRS256JWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	payBytes, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func openAuthTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestOIDCLoginPKCEGroupsImmutableBindingAndRotation(t *testing.T) {
	now := time.Now().UTC()
	mockIdP := newMockOIDCServer(t, func() time.Time { return now })
	mockIdP.idTokenGroups = []string{"Everyone", "Permission - mailsorter - Admin"}

	database := openAuthTestDB(t)
	baseURL, _ := url.Parse("https://mailchute.example.com")
	secret := []byte("0123456789abcdef0123456789abcdef")

	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  secret,
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	resolver := &fakeResolver{
		inGroup: true,
		profiles: map[string]graph.UserProfile{
			"alice@example.com": {
				ID:                    "entra-oid-alice",
				UserPrincipalName:     "alice@example.com",
				DisplayName:           "Alice Admin",
				OnPremisesImmutableID: "ad-imm-alice",
			},
		},
	}

	oidcHandler, err := NewOIDCHandler(context.Background(), OIDCConfig{
		IssuerURL:    mockIdP.srv.URL,
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		BaseURL:      baseURL,
		AdminGroup:   "Permission - mailsorter - Admin",
		RBACGroupID:  "grp-mailsorter",
		DB:           database,
		Sessions:     sessions,
		Resolver:     resolver,
		HTTPClient:   mockIdP.srv.Client(),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOIDCHandler: %v", err)
	}

	// 1. Unsafe redirect rejected on /auth/login
	for _, badNext := range []string{"//evil.com", "https://evil.com/x", "/\\evil.com", "/ok\r\nBad: 1"} {
		req := httptest.NewRequest(http.MethodGet, "/auth/login?next="+url.QueryEscape(badNext), nil)
		rec := httptest.NewRecorder()
		oidcHandler.HandleLogin(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for unsafe next %q, got %d", badNext, rec.Code)
		}
	}

	// 2. Valid login starts PKCE + sets __Host-mailsorter_oidc cookie
	loginReq := httptest.NewRequest(http.MethodGet, "/auth/login?next="+url.QueryEscape("/board?tab=1"), nil)
	loginRec := httptest.NewRecorder()
	oidcHandler.HandleLogin(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("expected 302 from HandleLogin, got %d", loginRec.Code)
	}
	stateCookies := loginRec.Result().Cookies()
	if len(stateCookies) != 1 || stateCookies[0].Name != secureOIDCCookie || !stateCookies[0].HttpOnly || !stateCookies[0].Secure {
		t.Fatalf("unexpected OIDC state cookie: %+v", stateCookies)
	}

	authLoc := loginRec.Header().Get("Location")
	authURL, _ := url.Parse(authLoc)
	stateParam := authURL.Query().Get("state")
	code := mockIdP.issueFromAuthorizeRedirect(t, authLoc, "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")

	// Seed an old session cookie to verify session rotation on login
	oldSess, err := sessions.CreateSession(context.Background(), httptest.NewRecorder(), func() string {
		// Create temporary dummy user? No, test rotation by logging in twice and verifying first session deleted!
		u, err := database.CreateUser(context.Background(), db.NewUser{
			OktaIssuer: "https://other", OktaSub: "pre-sub", ADImmutableID: "pre-ad", EntraOID: "pre-oid",
		})
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}())
	if err != nil {
		t.Fatal(err)
	}
	_ = oldSess

	// 3. Callback verifies PKCE, RS256, nonce, groups, binds Entra oid + AD immutable ID
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(stateParam), nil)
	cbReq.AddCookie(stateCookies[0])
	cbRec := httptest.NewRecorder()
	oidcHandler.HandleCallback(cbRec, cbReq)
	if cbRec.Code != http.StatusFound || cbRec.Header().Get("Location") != "/board?tab=1" {
		t.Fatalf("expected 302 -> /board?tab=1, got %d loc=%q body=%s", cbRec.Code, cbRec.Header().Get("Location"), cbRec.Body.String())
	}

	var sessionCookie1 *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == secureSessionCookieName {
			sessionCookie1 = c
		}
	}
	if sessionCookie1 == nil || !sessionCookie1.HttpOnly || !sessionCookie1.Secure || sessionCookie1.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected session cookie: %+v", sessionCookie1)
	}

	// Verify DB stored SHA-256 hex digest, NOT plaintext token
	sum := sha256.Sum256([]byte(sessionCookie1.Value))
	expectedHex := hex.EncodeToString(sum[:])
	if _, err := database.SessionByTokenHash(context.Background(), []byte(sessionCookie1.Value)); !errors.Is(err, db.ErrNotFound) {
		t.Fatal("plaintext session token must NEVER resolve in DB")
	}
	if _, err := database.SessionByTokenHash(context.Background(), []byte(expectedHex)); err != nil {
		t.Fatalf("expected SHA-256 hex digest in DB: %v", err)
	}

	// Verify user binding & IsAdmin
	boundUser, err := database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-sub-1")
	if err != nil {
		t.Fatal(err)
	}
	if boundUser.EntraOID != "entra-oid-alice" || boundUser.ADImmutableID != "ad-imm-alice" || !boundUser.IsAdmin || !boundUser.InRBACGroup {
		t.Fatalf("unexpected bound user: %+v", boundUser)
	}

	// 4. Re-login rotates session cookie and invalidates sessionCookie1; also verify UserInfo fallback for groups & admin demotion/promotion
	mockIdP.omitIDGroups = true
	mockIdP.userInfoGroups = []string{"Everyone"} // demote admin

	loginReq2 := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
	loginRec2 := httptest.NewRecorder()
	oidcHandler.HandleLogin(loginRec2, loginReq2)
	sc2 := loginRec2.Result().Cookies()[0]
	loc2 := loginRec2.Header().Get("Location")
	u2, _ := url.Parse(loc2)
	code2 := mockIdP.issueFromAuthorizeRedirect(t, loc2, "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")

	cbReq2 := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code2)+"&state="+url.QueryEscape(u2.Query().Get("state")), nil)
	cbReq2.AddCookie(sc2)
	cbReq2.AddCookie(sessionCookie1)
	cbRec2 := httptest.NewRecorder()
	oidcHandler.HandleCallback(cbRec2, cbReq2)
	if cbRec2.Code != http.StatusFound {
		t.Fatalf("second login failed: %d", cbRec2.Code)
	}
	// sessionCookie1 must have been rotated/deleted
	if _, err := database.SessionByTokenHash(context.Background(), []byte(expectedHex)); !errors.Is(err, db.ErrNotFound) {
		t.Fatal("expected old session to be destroyed on login rotation")
	}
	// Verify demotion took effect
	demotedUser, _ := database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-sub-1")
	if demotedUser.IsAdmin {
		t.Fatal("expected IsAdmin=false after demotion on re-login")
	}

	// Re-promote via UserInfo groups
	mockIdP.userInfoGroups = []string{"Permission - mailsorter - Admin"}
	loginReq2b := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
	loginRec2b := httptest.NewRecorder()
	oidcHandler.HandleLogin(loginRec2b, loginReq2b)
	sc2b := loginRec2b.Result().Cookies()[0]
	loc2b := loginRec2b.Header().Get("Location")
	u2b, _ := url.Parse(loc2b)
	code2b := mockIdP.issueFromAuthorizeRedirect(t, loc2b, "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")
	cbReq2b := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code2b)+"&state="+url.QueryEscape(u2b.Query().Get("state")), nil)
	cbReq2b.AddCookie(sc2b)
	cbRec2b := httptest.NewRecorder()
	oidcHandler.HandleCallback(cbRec2b, cbReq2b)
	if cbRec2b.Code != http.StatusFound {
		t.Fatalf("re-promotion login failed: %d", cbRec2b.Code)
	}
	promotedUser, _ := database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-sub-1")
	if !promotedUser.IsAdmin {
		t.Fatal("expected IsAdmin=true after promotion on re-login")
	}

	// 5. Immutable Entra OID mismatch MUST be refused with ErrIdentityMismatch
	resolver.mu.Lock()
	resolver.profiles["alice@example.com"] = graph.UserProfile{
		ID:                    "entra-oid-HIJACKED",
		UserPrincipalName:     "alice@example.com",
		OnPremisesImmutableID: "ad-imm-alice",
	}
	resolver.mu.Unlock()

	loginReq3 := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
	loginRec3 := httptest.NewRecorder()
	oidcHandler.HandleLogin(loginRec3, loginReq3)
	sc3 := loginRec3.Result().Cookies()[0]
	loc3 := loginRec3.Header().Get("Location")
	u3, _ := url.Parse(loc3)
	code3 := mockIdP.issueFromAuthorizeRedirect(t, loc3, "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")

	cbReq3 := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code3)+"&state="+url.QueryEscape(u3.Query().Get("state")), nil)
	cbReq3.AddCookie(sc3)
	_, err = oidcHandler.CompleteCallback(context.Background(), httptest.NewRecorder(), cbReq3)
	if !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch on Entra OID change, got %v", err)
	}

	// 6. Immutable AD immutable ID mismatch MUST also be refused with ErrIdentityMismatch
	resolver.mu.Lock()
	resolver.profiles["alice@example.com"] = graph.UserProfile{
		ID:                    "entra-oid-alice",
		UserPrincipalName:     "alice@example.com",
		OnPremisesImmutableID: "ad-imm-DIFFERENT",
	}
	resolver.mu.Unlock()

	loginReq4 := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
	loginRec4 := httptest.NewRecorder()
	oidcHandler.HandleLogin(loginRec4, loginReq4)
	sc4 := loginRec4.Result().Cookies()[0]
	loc4 := loginRec4.Header().Get("Location")
	u4, _ := url.Parse(loc4)
	code4 := mockIdP.issueFromAuthorizeRedirect(t, loc4, "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")

	cbReq4 := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code4)+"&state="+url.QueryEscape(u4.Query().Get("state")), nil)
	cbReq4.AddCookie(sc4)
	_, err = oidcHandler.CompleteCallback(context.Background(), httptest.NewRecorder(), cbReq4)
	if !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch on AD immutable ID change, got %v", err)
	}
}

func TestSessionCSRFOriginLogoutAndMaxLifetime(t *testing.T) {
	now := time.Now().UTC()
	database := openAuthTestDB(t)
	baseURL, _ := url.Parse("http://127.0.0.1:8080")
	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if sessions.CookieName() != loopbackSessionCookieName {
		t.Fatalf("expected loopback cookie name %q, got %q", loopbackSessionCookieName, sessions.CookieName())
	}

	u, err := database.CreateUser(context.Background(), db.NewUser{
		OktaIssuer: "https://okta", OktaSub: "s1", ADImmutableID: "ad1", EntraOID: "oid1", InRBACGroup: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	sess, err := sessions.CreateSession(context.Background(), rec, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	cookie := rec.Result().Cookies()[0]
	if cookie.Secure {
		t.Fatal("loopback http cookie must not require Secure")
	}

	// Authenticate works
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	gotUser, gotSess, err := sessions.Authenticate(context.Background(), req)
	if err != nil || gotUser.ID != u.ID || string(gotSess.TokenHash) != string(sess.TokenHash) {
		t.Fatalf("Authenticate failed: %+v err=%v", gotUser, err)
	}

	// CSRF valid header & form
	csrf := sessions.CSRFToken(gotSess)
	postOK := httptest.NewRequest(http.MethodPost, "/action", nil)
	postOK.Header.Set("Origin", "http://127.0.0.1:8080")
	postOK.Header.Set("X-CSRF-Token", csrf)
	if err := sessions.VerifyCSRF(postOK, gotSess); err != nil {
		t.Fatalf("expected valid CSRF header to pass: %v", err)
	}

	postFormOK := httptest.NewRequest(http.MethodPost, "/action", strings.NewReader("csrf_token="+url.QueryEscape(csrf)))
	postFormOK.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postFormOK.Header.Set("Sec-Fetch-Site", "same-origin")
	if err := sessions.VerifyCSRF(postFormOK, gotSess); err != nil {
		t.Fatalf("expected valid CSRF form field to pass: %v", err)
	}

	// CSRF rejections: bad token, wrong Origin, cross-site Sec-Fetch-Site
	postBadTok := httptest.NewRequest(http.MethodPost, "/action", nil)
	postBadTok.Header.Set("X-CSRF-Token", "wrong")
	if err := sessions.VerifyCSRF(postBadTok, gotSess); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("expected ErrCSRFInvalid on wrong token, got %v", err)
	}

	postBadOrigin := httptest.NewRequest(http.MethodPost, "/action", nil)
	postBadOrigin.Header.Set("Origin", "https://evil.example")
	postBadOrigin.Header.Set("X-CSRF-Token", csrf)
	if err := sessions.VerifyCSRF(postBadOrigin, gotSess); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("expected ErrCSRFInvalid on foreign Origin, got %v", err)
	}

	postCrossSite := httptest.NewRequest(http.MethodPost, "/action", nil)
	postCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	postCrossSite.Header.Set("X-CSRF-Token", csrf)
	if err := sessions.VerifyCSRF(postCrossSite, gotSess); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("expected ErrCSRFInvalid on cross-site Sec-Fetch-Site, got %v", err)
	}

	// Chrome under no-referrer / privacy mode may send Origin: null with Sec-Fetch-Site: same-origin.
	postNullSameOrigin := httptest.NewRequest(http.MethodPost, "/action", nil)
	postNullSameOrigin.Header.Set("Origin", "null")
	postNullSameOrigin.Header.Set("Sec-Fetch-Site", "same-origin")
	postNullSameOrigin.Header.Set("X-CSRF-Token", csrf)
	if err := sessions.VerifyCSRF(postNullSameOrigin, gotSess); err != nil {
		t.Fatalf("expected Origin: null + Sec-Fetch-Site: same-origin to pass: %v", err)
	}

	postNullCrossSite := httptest.NewRequest(http.MethodPost, "/action", nil)
	postNullCrossSite.Header.Set("Origin", "null")
	postNullCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	postNullCrossSite.Header.Set("X-CSRF-Token", csrf)
	if err := sessions.VerifyCSRF(postNullCrossSite, gotSess); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("expected Origin: null + cross-site to fail, got %v", err)
	}

	postNullNoSFS := httptest.NewRequest(http.MethodPost, "/action", nil)
	postNullNoSFS.Header.Set("Origin", "null")
	postNullNoSFS.Header.Set("X-CSRF-Token", csrf)
	if err := sessions.VerifyCSRF(postNullNoSFS, gotSess); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("expected Origin: null without Sec-Fetch-Site to fail, got %v", err)
	}

	// Logout requires POST + valid CSRF
	getLogout := httptest.NewRequest(http.MethodGet, "/logout", nil)
	getLogoutRec := httptest.NewRecorder()
	if err := sessions.Logout(context.Background(), getLogoutRec, getLogout); err == nil || getLogoutRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET /logout, got %d err=%v", getLogoutRec.Code, err)
	}

	postLogout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	postLogout.AddCookie(cookie)
	postLogout.Header.Set("X-CSRF-Token", csrf)
	postLogoutRec := httptest.NewRecorder()
	if err := sessions.Logout(context.Background(), postLogoutRec, postLogout); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if _, _, err := sessions.Authenticate(context.Background(), req); !errors.Is(err, ErrNoSession) {
		t.Fatalf("expected ErrNoSession after logout, got %v", err)
	}

	// 24h max lifetime enforcement
	rec2 := httptest.NewRecorder()
	_, err = sessions.CreateSession(context.Background(), rec2, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	c2 := rec2.Result().Cookies()[0]
	now = now.Add(24*time.Hour + time.Minute)
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.AddCookie(c2)
	if _, _, err := sessions.Authenticate(context.Background(), req2); !errors.Is(err, ErrNoSession) {
		t.Fatalf("expected ErrNoSession after 24h max lifetime, got %v", err)
	}
}

func TestValidateRelativeRedirect(t *testing.T) {
	for _, okPath := range []string{"", "/", "/activity", "/board?x=1&y=2#top"} {
		if _, err := ValidateRelativeRedirect(okPath); err != nil {
			t.Fatalf("expected %q valid, got %v", okPath, err)
		}
	}
	for _, badPath := range []string{"//evil.com", "https://evil.com", "http://evil.com", "/\\evil", "relative/path", "/bad\nheader"} {
		if _, err := ValidateRelativeRedirect(badPath); !errors.Is(err, ErrUnsafeRedirect) {
			t.Fatalf("expected %q rejected with ErrUnsafeRedirect, got %v", badPath, err)
		}
	}
}

func TestDevRoutesBuildTagIsolation(t *testing.T) {
	database := openAuthTestDB(t)
	baseURL, _ := url.Parse("http://127.0.0.1:8080")
	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	RegisterDevRoutes(mux, database, sessions, slog.New(slog.NewTextHandler(io.Discard, nil)))

	getReq := httptest.NewRequest(http.MethodGet, "/dev/login", nil)
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)

	if !config.IsDevBuild {
		if getRec.Code != http.StatusNotFound {
			t.Fatalf("production build MUST return 404 for GET /dev/login, got %d", getRec.Code)
		}
		postReq := httptest.NewRequest(http.MethodPost, "/dev/login", strings.NewReader("email=a@b.c"))
		postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		postRec := httptest.NewRecorder()
		mux.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusNotFound {
			t.Fatalf("production build MUST return 404 for POST /dev/login, got %d", postRec.Code)
		}
		return
	}

	// Devmode build assertions:
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /dev/login in devmode, got %d", getRec.Code)
	}
	postReq := httptest.NewRequest(http.MethodPost, "/dev/login", strings.NewReader("email=dev@example.com&display_name=Dev&is_admin=1"))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on POST /dev/login, got %d body=%s", postRec.Code, postRec.Body.String())
	}
	var devCookie *http.Cookie
	for _, c := range postRec.Result().Cookies() {
		if c.Name == loopbackSessionCookieName {
			devCookie = c
		}
	}
	if devCookie == nil {
		t.Fatal("expected session cookie from /dev/login")
	}
	authReq := httptest.NewRequest(http.MethodGet, "/", nil)
	authReq.AddCookie(devCookie)
	u, _, err := sessions.Authenticate(context.Background(), authReq)
	if err != nil || !strings.HasPrefix(u.EntraOID, "dev-oid-") || !u.InRBACGroup || !u.IsAdmin {
		t.Fatalf("unexpected dev authenticated user: %+v err=%v", u, err)
	}
}
