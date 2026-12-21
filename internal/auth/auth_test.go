package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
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
	userInfoHandler func(http.ResponseWriter, *http.Request)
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
		customHandler := m.userInfoHandler
		groups := append([]string(nil), m.userInfoGroups...)
		sub := m.overrideSubject
		m.mu.Unlock()
		if customHandler != nil {
			customHandler(w, r)
			return
		}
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

func (m *mockOIDCServer) overrideIssuedNonce(code, nonce string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if issued, ok := m.issuedCodes[code]; ok {
		issued.Nonce = nonce
		m.issuedCodes[code] = issued
	}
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
	d, _ := openAuthTestDBWithPath(t)
	return d
}

func openAuthTestDBWithPath(t *testing.T) (*db.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.db")
	d, err := db.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, path
}

func assertHostPrefixedCookie(t *testing.T, c *http.Cookie, wantName string) {
	t.Helper()
	if c == nil {
		t.Fatalf("expected cookie %q, got nil", wantName)
	}
	if !strings.HasPrefix(c.Name, "__Host-") || c.Name != wantName {
		t.Fatalf("cookie Name = %q, want literal __Host- cookie %q", c.Name, wantName)
	}
	if c.Path != "/" {
		t.Fatalf("cookie %q Path = %q, want \"/\"", c.Name, c.Path)
	}
	if c.Domain != "" {
		t.Fatalf("cookie %q Domain = %q, want empty string for __Host- prefix", c.Name, c.Domain)
	}
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie %q flags = Secure:%v HttpOnly:%v SameSite:%v, want Secure:true HttpOnly:true SameSite:Lax", c.Name, c.Secure, c.HttpOnly, c.SameSite)
	}
}

func TestOIDCLoginPKCEGroupsImmutableBindingAndRotation(t *testing.T) {
	now := time.Now().UTC()
	mockIdP := newMockOIDCServer(t, func() time.Time { return now })
	mockIdP.idTokenGroups = []string{"Everyone", "Permission - mailchute - Admin"}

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
		AdminGroup:   "Permission - mailchute - Admin",
		RBACGroupID:  "grp-mailchute",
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

	// 2. Valid login starts PKCE + sets __Host-mailchute_oidc cookie
	loginReq := httptest.NewRequest(http.MethodGet, "/auth/login?next="+url.QueryEscape("/board?tab=1"), nil)
	loginRec := httptest.NewRecorder()
	oidcHandler.HandleLogin(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("expected 302 from HandleLogin, got %d", loginRec.Code)
	}
	stateCookies := loginRec.Result().Cookies()
	if len(stateCookies) != 1 {
		t.Fatalf("expected 1 OIDC state cookie, got %+v", stateCookies)
	}
	assertHostPrefixedCookie(t, stateCookies[0], "__Host-mailchute_oidc")

	authLoc := loginRec.Header().Get("Location")
	authURL, _ := url.Parse(authLoc)
	stateParam := authURL.Query().Get("state")
	code := mockIdP.issueFromAuthorizeRedirect(t, authLoc, "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")

	// 3. Callback verifies PKCE, RS256, nonce, groups, binds Entra oid + AD immutable ID
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(stateParam), nil)
	cbReq.AddCookie(stateCookies[0])
	cbRec := httptest.NewRecorder()
	oidcHandler.HandleCallback(cbRec, cbReq)
	if cbRec.Code != http.StatusFound || cbRec.Header().Get("Location") != "/board?tab=1" {
		t.Fatalf("expected 302 -> /board?tab=1, got %d loc=%q body=%s", cbRec.Code, cbRec.Header().Get("Location"), cbRec.Body.String())
	}

	var sessionCookie1, clearedOIDCCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		switch c.Name {
		case "__Host-mailchute_session":
			sessionCookie1 = c
		case "__Host-mailchute_oidc":
			clearedOIDCCookie = c
		}
	}
	assertHostPrefixedCookie(t, sessionCookie1, "__Host-mailchute_session")
	assertHostPrefixedCookie(t, clearedOIDCCookie, "__Host-mailchute_oidc")
	if clearedOIDCCookie.MaxAge >= 0 || clearedOIDCCookie.Value != "" {
		t.Fatalf("expected OIDC cookie to be cleared after matching callback, got %+v", clearedOIDCCookie)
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
	mockIdP.userInfoGroups = []string{"Permission - mailchute - Admin"}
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
	if cookie.Path != "/" || cookie.Domain != "" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected loopback cookie attributes: %+v", cookie)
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
	if err != nil || !strings.HasPrefix(u.EntraOID, "dev-oid-") || !u.InRBACGroup || !u.IsAdmin || u.DisplayName != "Dev" {
		t.Fatalf("unexpected dev authenticated user: %+v err=%v", u, err)
	}

	// F-012: Returning dev user updates DisplayName and IsAdmin to match submitted form.
	reloginReq := httptest.NewRequest(http.MethodPost, "/dev/login", strings.NewReader("email=dev@example.com&display_name=Renamed+User"))
	reloginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reloginReq.AddCookie(devCookie)
	reloginRec := httptest.NewRecorder()
	mux.ServeHTTP(reloginRec, reloginReq)
	if reloginRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on returning POST /dev/login, got %d body=%s", reloginRec.Code, reloginRec.Body.String())
	}
	var devCookie2 *http.Cookie
	for _, c := range reloginRec.Result().Cookies() {
		if c.Name == loopbackSessionCookieName {
			devCookie2 = c
		}
	}
	if devCookie2 == nil {
		t.Fatal("expected rotated session cookie from returning /dev/login")
	}
	authReq2 := httptest.NewRequest(http.MethodGet, "/", nil)
	authReq2.AddCookie(devCookie2)
	u2, _, err := sessions.Authenticate(context.Background(), authReq2)
	if err != nil {
		t.Fatalf("Authenticate after returning dev login: %v", err)
	}
	if u2.ID != u.ID {
		t.Fatalf("expected same user ID %q, got %q", u.ID, u2.ID)
	}
	if u2.DisplayName != "Renamed User" {
		t.Fatalf("returning dev user DisplayName = %q, want %q", u2.DisplayName, "Renamed User")
	}
	if u2.IsAdmin {
		t.Fatal("returning dev user IsAdmin = true, want false after unchecking admin")
	}

	// Re-promote and blank display_name falls back to email.
	promoteReq := httptest.NewRequest(http.MethodPost, "/dev/login", strings.NewReader("email=dev@example.com&display_name=&is_admin=1"))
	promoteReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	promoteReq.AddCookie(devCookie2)
	promoteRec := httptest.NewRecorder()
	mux.ServeHTTP(promoteRec, promoteReq)
	if promoteRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on re-promote POST /dev/login, got %d", promoteRec.Code)
	}
	gotPromoted, err := database.UserByID(context.Background(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPromoted.DisplayName != "dev@example.com" || !gotPromoted.IsAdmin {
		t.Fatalf("re-promoted dev user = {DisplayName:%q IsAdmin:%v}, want {dev@example.com, true}", gotPromoted.DisplayName, gotPromoted.IsAdmin)
	}
}

func TestOIDCCallbackDoesNotClearNewerTabStateCookieOnStaleState(t *testing.T) {
	now := time.Now().UTC()
	mockIdP := newMockOIDCServer(t, func() time.Time { return now })
	mockIdP.idTokenGroups = []string{"Everyone"}

	database := openAuthTestDB(t)
	baseURL, _ := url.Parse("https://mailchute.example.com")
	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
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
				DisplayName:           "Alice",
				OnPremisesImmutableID: "ad-imm-alice",
			},
		},
	}
	oidcHandler, err := NewOIDCHandler(context.Background(), OIDCConfig{
		IssuerURL:    mockIdP.srv.URL,
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		BaseURL:      baseURL,
		AdminGroup:   "Permission - mailchute - Admin",
		RBACGroupID:  "grp-mailchute",
		DB:           database,
		Sessions:     sessions,
		Resolver:     resolver,
		HTTPClient:   mockIdP.srv.Client(),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Tab 1 starts login.
	tab1Login := httptest.NewRecorder()
	oidcHandler.HandleLogin(tab1Login, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	tab1AuthURL, _ := url.Parse(tab1Login.Header().Get("Location"))
	tab1State := tab1AuthURL.Query().Get("state")
	tab1Code := mockIdP.issueFromAuthorizeRedirect(t, tab1Login.Header().Get("Location"), "okta-sub-1", "alice@example.com", "alice@example.com", "Alice")

	// Tab 2 starts a newer login, overwriting the browser's OIDC cookie.
	tab2Login := httptest.NewRecorder()
	oidcHandler.HandleLogin(tab2Login, httptest.NewRequest(http.MethodGet, "/auth/login?next=/activity", nil))
	tab2Cookie := tab2Login.Result().Cookies()[0]
	tab2AuthURL, _ := url.Parse(tab2Login.Header().Get("Location"))
	tab2State := tab2AuthURL.Query().Get("state")
	tab2Code := mockIdP.issueFromAuthorizeRedirect(t, tab2Login.Header().Get("Location"), "okta-sub-1", "alice@example.com", "alice@example.com", "Alice")

	// Stale callbacks (code with old state, error with old state, missing state) must NOT clear Tab 2's cookie.
	staleURLs := []string{
		"/auth/callback?code=" + url.QueryEscape(tab1Code) + "&state=" + url.QueryEscape(tab1State),
		"/auth/callback?error=access_denied&state=" + url.QueryEscape(tab1State),
		"/auth/callback?code=" + url.QueryEscape(tab1Code),
		"/auth/callback?error=access_denied",
	}
	for _, cbURL := range staleURLs {
		req := httptest.NewRequest(http.MethodGet, cbURL, nil)
		req.AddCookie(tab2Cookie)
		rec := httptest.NewRecorder()
		oidcHandler.HandleCallback(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("stale callback %q status = %d, want 400", cbURL, rec.Code)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == "__Host-mailchute_oidc" {
				t.Fatalf("stale callback %q wiped newer tab's OIDC cookie: %+v", cbURL, c)
			}
		}
	}

	// Tab 2 callback still succeeds with its untouched cookie, and DOES clear the cookie once consumed.
	tab2Req := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(tab2Code)+"&state="+url.QueryEscape(tab2State), nil)
	tab2Req.AddCookie(tab2Cookie)
	tab2Rec := httptest.NewRecorder()
	oidcHandler.HandleCallback(tab2Rec, tab2Req)
	if tab2Rec.Code != http.StatusFound || tab2Rec.Header().Get("Location") != "/activity" {
		t.Fatalf("tab2 callback = %d loc=%q, want 302 -> /activity", tab2Rec.Code, tab2Rec.Header().Get("Location"))
	}
	var cleared *http.Cookie
	for _, c := range tab2Rec.Result().Cookies() {
		if c.Name == "__Host-mailchute_oidc" {
			cleared = c
		}
	}
	assertHostPrefixedCookie(t, cleared, "__Host-mailchute_oidc")
	if cleared.MaxAge >= 0 {
		t.Fatalf("expected OIDC cookie cleared after tab2 success, got MaxAge=%d", cleared.MaxAge)
	}

	// Matching state with IdP error=access_denied DOES clear the cookie and returns 401.
	tab3Login := httptest.NewRecorder()
	oidcHandler.HandleLogin(tab3Login, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	tab3Cookie := tab3Login.Result().Cookies()[0]
	tab3AuthURL, _ := url.Parse(tab3Login.Header().Get("Location"))
	tab3State := tab3AuthURL.Query().Get("state")

	errReq := httptest.NewRequest(http.MethodGet, "/auth/callback?error=access_denied&state="+url.QueryEscape(tab3State), nil)
	errReq.AddCookie(tab3Cookie)
	errRec := httptest.NewRecorder()
	oidcHandler.HandleCallback(errRec, errReq)
	if errRec.Code != http.StatusUnauthorized {
		t.Fatalf("matching IdP error callback status = %d, want 401", errRec.Code)
	}
	var errCleared *http.Cookie
	for _, c := range errRec.Result().Cookies() {
		if c.Name == "__Host-mailchute_oidc" {
			errCleared = c
		}
	}
	assertHostPrefixedCookie(t, errCleared, "__Host-mailchute_oidc")
	if errCleared.MaxAge >= 0 {
		t.Fatalf("expected OIDC cookie cleared after matching IdP error, got MaxAge=%d", errCleared.MaxAge)
	}
}

func TestOIDCUserInfoFailureDoesNotDemoteAdmin(t *testing.T) {
	now := time.Now().UTC()
	mockIdP := newMockOIDCServer(t, func() time.Time { return now })
	mockIdP.idTokenGroups = []string{"Everyone", "Permission - mailchute - Admin"}

	database := openAuthTestDB(t)
	baseURL, _ := url.Parse("https://mailchute.example.com")
	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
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
		AdminGroup:   "Permission - mailchute - Admin",
		RBACGroupID:  "grp-mailchute",
		DB:           database,
		Sessions:     sessions,
		Resolver:     resolver,
		HTTPClient:   mockIdP.srv.Client(),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Initial login establishes Alice as admin.
	l1 := httptest.NewRecorder()
	oidcHandler.HandleLogin(l1, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	c1 := l1.Result().Cookies()[0]
	u1, _ := url.Parse(l1.Header().Get("Location"))
	code1 := mockIdP.issueFromAuthorizeRedirect(t, l1.Header().Get("Location"), "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")
	cb1 := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code1)+"&state="+url.QueryEscape(u1.Query().Get("state")), nil)
	cb1.AddCookie(c1)
	cb1Rec := httptest.NewRecorder()
	oidcHandler.HandleCallback(cb1Rec, cb1)
	if cb1Rec.Code != http.StatusFound {
		t.Fatalf("initial admin login failed: %d", cb1Rec.Code)
	}

	// Now ID token omits groups and UserInfo fails in multiple ways.
	mockIdP.mu.Lock()
	mockIdP.omitIDGroups = true
	mockIdP.mu.Unlock()

	failureCases := []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{
			name: "http_500",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "idp error", http.StatusInternalServerError)
			},
		},
		{
			name: "http_503",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "idp unavailable", http.StatusServiceUnavailable)
			},
		},
		{
			name: "malformed_json",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{broken"))
			},
		},
		{
			name: "decode_groups_type_mismatch",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"sub":"okta-sub-1","email":"alice@example.com","groups":"not-an-array"}`))
			},
		},
		{
			name: "connection_reset",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
				http.Error(w, "fallback 503", http.StatusServiceUnavailable)
			},
		},
	}

	for _, tc := range failureCases {
		t.Run(tc.name, func(t *testing.T) {
			mockIdP.mu.Lock()
			mockIdP.userInfoHandler = tc.handler
			mockIdP.mu.Unlock()

			lr := httptest.NewRecorder()
			oidcHandler.HandleLogin(lr, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
			sc := lr.Result().Cookies()[0]
			au, _ := url.Parse(lr.Header().Get("Location"))
			code := mockIdP.issueFromAuthorizeRedirect(t, lr.Header().Get("Location"), "okta-sub-1", "alice@example.com", "alice@example.com", "Alice Admin")

			cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(au.Query().Get("state")), nil)
			cbReq.AddCookie(sc)
			cbRec := httptest.NewRecorder()
			oidcHandler.HandleCallback(cbRec, cbReq)
			if cbRec.Code != http.StatusBadGateway && cbRec.Code != http.StatusServiceUnavailable {
				t.Fatalf("UserInfo failure (%s) status = %d, want 502 or 503", tc.name, cbRec.Code)
			}
			for _, c := range cbRec.Result().Cookies() {
				if c.Name == "__Host-mailchute_session" {
					t.Fatalf("UserInfo failure (%s) must not mint session cookie: %+v", tc.name, c)
				}
			}
			alice, err := database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-sub-1")
			if err != nil {
				t.Fatal(err)
			}
			if !alice.IsAdmin {
				t.Fatalf("UserInfo failure (%s) demoted existing admin to IsAdmin=false", tc.name)
			}
		})
	}
}

func TestRotateSessionAndLogoutPropagateDeleteSessionErrors(t *testing.T) {
	database, dbPath := openAuthTestDBWithPath(t)
	baseURL, _ := url.Parse("https://mailchute.example.com")
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
		Logger:  logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	u, err := database.CreateUser(context.Background(), db.NewUser{
		OktaIssuer: "https://okta", OktaSub: "s-del", ADImmutableID: "ad-del", EntraOID: "oid-del", InRBACGroup: true,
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
	assertHostPrefixedCookie(t, cookie, "__Host-mailchute_session")
	csrf := sessions.CSRFToken(sess)

	// Install a BEFORE DELETE trigger on sessions so SessionByTokenHash succeeds
	// while DeleteSession fails deterministically.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.Exec(`CREATE TRIGGER fail_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'simulated delete failure'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	// F-015: RotateSession must propagate DeleteSession error and not mint a replacement cookie.
	rotReq := httptest.NewRequest(http.MethodPost, "/auth/callback", nil)
	rotReq.AddCookie(cookie)
	rotRec := httptest.NewRecorder()
	if _, err := sessions.RotateSession(context.Background(), rotRec, rotReq, u.ID); err == nil || !strings.Contains(err.Error(), "simulated delete failure") {
		t.Fatalf("RotateSession err = %v, want error wrapping simulated delete failure", err)
	}
	if len(rotRec.Result().Cookies()) != 0 {
		t.Fatalf("RotateSession must not set new cookie on delete failure, got %+v", rotRec.Result().Cookies())
	}

	// F-016: Logout must clear browser cookie even when DB DeleteSession fails, return 500, and return error.
	logoutReq := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	logoutReq.AddCookie(cookie)
	logoutReq.Header.Set("Origin", "https://mailchute.example.com")
	logoutReq.Header.Set("X-CSRF-Token", csrf)
	logoutRec := httptest.NewRecorder()
	logoutErr := sessions.Logout(context.Background(), logoutRec, logoutReq)
	if logoutErr == nil || !strings.Contains(logoutErr.Error(), "simulated delete failure") {
		t.Fatalf("Logout err = %v, want error wrapping simulated delete failure", logoutErr)
	}
	if logoutRec.Code != http.StatusInternalServerError {
		t.Fatalf("Logout status on DB delete failure = %d, want 500", logoutRec.Code)
	}
	var clearedCookie *http.Cookie
	for _, c := range logoutRec.Result().Cookies() {
		if c.Name == "__Host-mailchute_session" {
			clearedCookie = c
		}
	}
	assertHostPrefixedCookie(t, clearedCookie, "__Host-mailchute_session")
	if clearedCookie.MaxAge >= 0 || clearedCookie.Value != "" {
		t.Fatalf("Logout must clear browser cookie even on DB delete failure, got %+v", clearedCookie)
	}
	if !strings.Contains(logBuf.String(), "simulated delete failure") {
		t.Fatalf("Logout must log storage failure, got logs: %s", logBuf.String())
	}

	// Closed DB during Logout also clears browser cookie, logs error, returns 500 and error.
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	closedReq := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	closedReq.AddCookie(cookie)
	closedReq.Header.Set("Origin", "https://mailchute.example.com")
	closedReq.Header.Set("X-CSRF-Token", csrf)
	closedRec := httptest.NewRecorder()
	if err := sessions.Logout(context.Background(), closedRec, closedReq); err == nil {
		t.Fatal("expected Logout error when DB is closed")
	}
	if closedRec.Code != http.StatusInternalServerError {
		t.Fatalf("Logout status with closed DB = %d, want 500", closedRec.Code)
	}
	var closedCleared *http.Cookie
	for _, c := range closedRec.Result().Cookies() {
		if c.Name == "__Host-mailchute_session" {
			closedCleared = c
		}
	}
	assertHostPrefixedCookie(t, closedCleared, "__Host-mailchute_session")
	if closedCleared.MaxAge >= 0 {
		t.Fatalf("Logout with closed DB must still clear browser cookie, got %+v", closedCleared)
	}
}

func TestSessionManagerDedicatedCSRFSecretAndFallback(t *testing.T) {
	database := openAuthTestDB(t)
	baseURL, _ := url.Parse("https://mailchute.example.com")
	sessionSecret := []byte("session-secret-0123456789abcdef!")
	csrfSecretA := []byte("csrf-secret-aaaa-0123456789abcde")
	csrfSecretB := []byte("csrf-secret-bbbb-0123456789abcde")

	// Short non-empty CSRFSecret is rejected.
	if _, err := NewSessionManager(SessionConfig{
		DB:         database,
		BaseURL:    baseURL,
		Secret:     sessionSecret,
		CSRFSecret: []byte("too-short"),
	}); err == nil {
		t.Fatal("expected error for CSRFSecret shorter than 32 bytes")
	}

	// Empty CSRFSecret falls back cleanly and matches nil CSRFSecret identically.
	smNil, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  sessionSecret,
	})
	if err != nil {
		t.Fatal(err)
	}
	smEmpty, err := NewSessionManager(SessionConfig{
		DB:         database,
		BaseURL:    baseURL,
		Secret:     sessionSecret,
		CSRFSecret: []byte{},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Distinct CSRFSecret produces distinct CSRF tokens and copies caller's slice.
	csrfCopy := append([]byte(nil), csrfSecretA...)
	smA, err := NewSessionManager(SessionConfig{
		DB:         database,
		BaseURL:    baseURL,
		Secret:     sessionSecret,
		CSRFSecret: csrfCopy,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range csrfCopy {
		csrfCopy[i] = 'X'
	}
	smB, err := NewSessionManager(SessionConfig{
		DB:         database,
		BaseURL:    baseURL,
		Secret:     sessionSecret,
		CSRFSecret: csrfSecretB,
	})
	if err != nil {
		t.Fatal(err)
	}

	sess := db.Session{TokenHash: []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")}
	tokNil := smNil.CSRFToken(sess)
	tokEmpty := smEmpty.CSRFToken(sess)
	tokA := smA.CSRFToken(sess)
	tokB := smB.CSRFToken(sess)

	if tokNil != tokEmpty {
		t.Fatalf("empty CSRFSecret fallback mismatch: nil=%q empty=%q", tokNil, tokEmpty)
	}
	if tokA == tokNil {
		t.Fatalf("dedicated CSRFSecret must produce a distinct token from SESSION_SECRET fallback (%q)", tokA)
	}
	if tokA == tokB {
		t.Fatalf("distinct CSRFSecrets must produce distinct tokens (%q)", tokA)
	}

	// VerifyCSRF accepts token minted by same CSRFSecret and rejects fallback/other token.
	reqOK := httptest.NewRequest(http.MethodPost, "/action", nil)
	reqOK.Header.Set("Origin", "https://mailchute.example.com")
	reqOK.Header.Set("X-CSRF-Token", tokA)
	if err := smA.VerifyCSRF(reqOK, sess); err != nil {
		t.Fatalf("VerifyCSRF with dedicated CSRFSecret failed: %v", err)
	}

	reqFallback := httptest.NewRequest(http.MethodPost, "/action", nil)
	reqFallback.Header.Set("Origin", "https://mailchute.example.com")
	reqFallback.Header.Set("X-CSRF-Token", tokNil)
	if err := smA.VerifyCSRF(reqFallback, sess); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("VerifyCSRF accepted SESSION_SECRET fallback token when dedicated CSRFSecret configured: err=%v", err)
	}
}

func TestOIDCCloudOnlyUserAndOneTimeADImmutableIDBinding(t *testing.T) {
	now := time.Now().UTC()
	mockIdP := newMockOIDCServer(t, func() time.Time { return now })
	mockIdP.idTokenGroups = []string{"Everyone"}

	database := openAuthTestDB(t)
	baseURL, _ := url.Parse("https://mailchute.example.com")
	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	resolver := &fakeResolver{
		inGroup: true,
		profiles: map[string]graph.UserProfile{
			"cloud1@example.com": {
				ID:                    "entra-oid-cloud-1",
				UserPrincipalName:     "cloud1@example.com",
				DisplayName:           "Cloud One",
				OnPremisesImmutableID: "",
			},
			"cloud2@example.com": {
				ID:                    "entra-oid-cloud-2",
				UserPrincipalName:     "cloud2@example.com",
				DisplayName:           "Cloud Two",
				OnPremisesImmutableID: "",
			},
			"legacy@example.com": {
				ID:                    "entra-oid-legacy",
				UserPrincipalName:     "legacy@example.com",
				DisplayName:           "Legacy Cloud",
				OnPremisesImmutableID: "ad-imm-legacy-synced",
			},
		},
	}

	oidcHandler, err := NewOIDCHandler(context.Background(), OIDCConfig{
		IssuerURL:    mockIdP.srv.URL,
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		BaseURL:      baseURL,
		AdminGroup:   "Permission - mailchute - Admin",
		RBACGroupID:  "grp-mailchute",
		DB:           database,
		Sessions:     sessions,
		Resolver:     resolver,
		HTTPClient:   mockIdP.srv.Client(),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	doLogin := func(sub, email, name string) *httptest.ResponseRecorder {
		lr := httptest.NewRecorder()
		oidcHandler.HandleLogin(lr, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
		sc := lr.Result().Cookies()[0]
		au, _ := url.Parse(lr.Header().Get("Location"))
		code := mockIdP.issueFromAuthorizeRedirect(t, lr.Header().Get("Location"), sub, email, email, name)
		cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(au.Query().Get("state")), nil)
		cbReq.AddCookie(sc)
		cbRec := httptest.NewRecorder()
		oidcHandler.HandleCallback(cbRec, cbReq)
		return cbRec
	}

	// 1. Two cloud-only users log in with empty onPremisesImmutableId; both succeed
	//    with ADImmutableID left empty (never overwritten with entra_oid).
	if rec := doLogin("okta-cloud-1", "cloud1@example.com", "Cloud One"); rec.Code != http.StatusFound {
		t.Fatalf("cloud1 initial login status = %d, want 302", rec.Code)
	}
	if rec := doLogin("okta-cloud-2", "cloud2@example.com", "Cloud Two"); rec.Code != http.StatusFound {
		t.Fatalf("cloud2 initial login status = %d, want 302", rec.Code)
	}

	u1, err := database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-cloud-1")
	if err != nil {
		t.Fatal(err)
	}
	if u1.EntraOID != "entra-oid-cloud-1" || u1.ADImmutableID != "" {
		t.Fatalf("cloud1 user = {EntraOID:%q ADImmutableID:%q}, want {entra-oid-cloud-1, \"\"}", u1.EntraOID, u1.ADImmutableID)
	}
	u2, err := database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-cloud-2")
	if err != nil {
		t.Fatal(err)
	}
	if u2.EntraOID != "entra-oid-cloud-2" || u2.ADImmutableID != "" {
		t.Fatalf("cloud2 user = {EntraOID:%q ADImmutableID:%q}, want {entra-oid-cloud-2, \"\"}", u2.EntraOID, u2.ADImmutableID)
	}

	// 2. Re-login while still cloud-only succeeds and keeps ADImmutableID empty.
	if rec := doLogin("okta-cloud-1", "cloud1@example.com", "Cloud One"); rec.Code != http.StatusFound {
		t.Fatalf("cloud1 re-login status = %d, want 302", rec.Code)
	}
	u1, _ = database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-cloud-1")
	if u1.ADImmutableID != "" {
		t.Fatalf("cloud1 ADImmutableID after cloud-only re-login = %q, want empty", u1.ADImmutableID)
	}

	// 3. Entra OID mismatch for cloud-only user is strictly rejected with 403.
	resolver.mu.Lock()
	resolver.profiles["cloud1@example.com"] = graph.UserProfile{
		ID:                    "entra-oid-HIJACKED",
		UserPrincipalName:     "cloud1@example.com",
		DisplayName:           "Cloud One",
		OnPremisesImmutableID: "",
	}
	resolver.mu.Unlock()
	if rec := doLogin("okta-cloud-1", "cloud1@example.com", "Cloud One"); rec.Code != http.StatusForbidden {
		t.Fatalf("cloud1 Entra OID hijack status = %d, want 403", rec.Code)
	}

	// 4. Cloud-only user transitions to AD-synced ("": -> "ad-imm-cloud-1"): succeeds once and binds.
	resolver.mu.Lock()
	resolver.profiles["cloud1@example.com"] = graph.UserProfile{
		ID:                    "entra-oid-cloud-1",
		UserPrincipalName:     "cloud1@example.com",
		DisplayName:           "Cloud One",
		OnPremisesImmutableID: "ad-imm-cloud-1",
	}
	resolver.mu.Unlock()
	if rec := doLogin("okta-cloud-1", "cloud1@example.com", "Cloud One"); rec.Code != http.StatusFound {
		t.Fatalf("cloud1 transition to AD-synced status = %d, want 302", rec.Code)
	}
	u1, _ = database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-cloud-1")
	if u1.ADImmutableID != "ad-imm-cloud-1" {
		t.Fatalf("cloud1 ADImmutableID after one-time binding = %q, want ad-imm-cloud-1", u1.ADImmutableID)
	}

	// 5. Re-login with same bound AD immutable ID succeeds.
	if rec := doLogin("okta-cloud-1", "cloud1@example.com", "Cloud One"); rec.Code != http.StatusFound {
		t.Fatalf("cloud1 re-login with same AD immutable ID status = %d, want 302", rec.Code)
	}

	// 6. Once bound, any different AD immutable ID is strictly rejected with 403 and no session cookie.
	resolver.mu.Lock()
	resolver.profiles["cloud1@example.com"] = graph.UserProfile{
		ID:                    "entra-oid-cloud-1",
		UserPrincipalName:     "cloud1@example.com",
		DisplayName:           "Cloud One",
		OnPremisesImmutableID: "ad-imm-DIFFERENT",
	}
	resolver.mu.Unlock()
	mismatchRec := doLogin("okta-cloud-1", "cloud1@example.com", "Cloud One")
	if mismatchRec.Code != http.StatusForbidden {
		t.Fatalf("cloud1 post-bind AD mismatch status = %d, want 403", mismatchRec.Code)
	}
	for _, c := range mismatchRec.Result().Cookies() {
		if c.Name == "__Host-mailchute_session" {
			t.Fatalf("AD mismatch must not mint session cookie: %+v", c)
		}
	}

	// 7. Another cloud-only user cannot bind an AD immutable ID already owned by cloud1.
	resolver.mu.Lock()
	resolver.profiles["cloud2@example.com"] = graph.UserProfile{
		ID:                    "entra-oid-cloud-2",
		UserPrincipalName:     "cloud2@example.com",
		DisplayName:           "Cloud Two",
		OnPremisesImmutableID: "ad-imm-cloud-1",
	}
	resolver.mu.Unlock()
	if rec := doLogin("okta-cloud-2", "cloud2@example.com", "Cloud Two"); rec.Code != http.StatusForbidden {
		t.Fatalf("cloud2 colliding AD immutable ID status = %d, want 403", rec.Code)
	}

	// 8. Legacy pre-fix cloud-only row (where entra_oid was stored into ad_immutable_id)
	//    transitions cleanly on first AD-synced login and then enforces strict immutability.
	if _, err := database.CreateUser(context.Background(), db.NewUser{
		OktaIssuer:    mockIdP.srv.URL,
		OktaSub:       "okta-legacy",
		ADImmutableID: "entra-oid-legacy",
		EntraOID:      "entra-oid-legacy",
		Email:         "legacy@example.com",
		DisplayName:   "Legacy Cloud",
		InRBACGroup:   true,
	}); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}
	if rec := doLogin("okta-legacy", "legacy@example.com", "Legacy Cloud"); rec.Code != http.StatusFound {
		t.Fatalf("legacy cloud-only row upgrade status = %d, want 302", rec.Code)
	}
	uLeg, _ := database.UserByOkta(context.Background(), mockIdP.srv.URL, "okta-legacy")
	if uLeg.ADImmutableID != "ad-imm-legacy-synced" {
		t.Fatalf("legacy user ADImmutableID = %q, want ad-imm-legacy-synced", uLeg.ADImmutableID)
	}
	resolver.mu.Lock()
	resolver.profiles["legacy@example.com"] = graph.UserProfile{
		ID:                    "entra-oid-legacy",
		UserPrincipalName:     "legacy@example.com",
		DisplayName:           "Legacy Cloud",
		OnPremisesImmutableID: "ad-imm-legacy-WRONG",
	}
	resolver.mu.Unlock()
	if rec := doLogin("okta-legacy", "legacy@example.com", "Legacy Cloud"); rec.Code != http.StatusForbidden {
		t.Fatalf("legacy user post-upgrade mismatch status = %d, want 403", rec.Code)
	}
}

func TestOIDCCallbackRejectsStateAndNonceMismatch(t *testing.T) {
	now := time.Now().UTC()
	mockIdP := newMockOIDCServer(t, func() time.Time { return now })
	mockIdP.idTokenGroups = []string{"Everyone"}

	database, dbPath := openAuthTestDBWithPath(t)
	baseURL, _ := url.Parse("https://mailchute.example.com")
	sessions, err := NewSessionManager(SessionConfig{
		DB:      database,
		BaseURL: baseURL,
		Secret:  []byte("0123456789abcdef0123456789abcdef"),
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
				DisplayName:           "Alice",
				OnPremisesImmutableID: "ad-imm-alice",
			},
		},
	}
	oidcHandler, err := NewOIDCHandler(context.Background(), OIDCConfig{
		IssuerURL:    mockIdP.srv.URL,
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		BaseURL:      baseURL,
		AdminGroup:   "Permission - mailchute - Admin",
		RBACGroupID:  "grp-mailchute",
		DB:           database,
		Sessions:     sessions,
		Resolver:     resolver,
		HTTPClient:   mockIdP.srv.Client(),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	countSessions := func(t *testing.T) int {
		t.Helper()
		var n int
		if err := rawDB.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		return n
	}

	assertNoSessionCookie := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		for _, c := range rec.Result().Cookies() {
			if c.Name == "__Host-mailchute_session" {
				t.Fatalf("rejected callback must not set session cookie: %+v", c)
			}
		}
	}

	t.Run("state_mismatch_returns_400_and_creates_no_session", func(t *testing.T) {
		lr := httptest.NewRecorder()
		oidcHandler.HandleLogin(lr, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
		sc := lr.Result().Cookies()[0]
		code := mockIdP.issueFromAuthorizeRedirect(t, lr.Header().Get("Location"), "okta-sub-1", "alice@example.com", "alice@example.com", "Alice")

		cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code)+"&state=forged-state-value", nil)
		cbReq.AddCookie(sc)
		cbRec := httptest.NewRecorder()
		oidcHandler.HandleCallback(cbRec, cbReq)
		if cbRec.Code != http.StatusBadRequest {
			t.Fatalf("state mismatch status = %d, want 400", cbRec.Code)
		}
		assertNoSessionCookie(t, cbRec)

		// Also verify typed error via CompleteCallback.
		cbReq2 := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code)+"&state=forged-state-value", nil)
		cbReq2.AddCookie(sc)
		if _, err := oidcHandler.CompleteCallback(context.Background(), httptest.NewRecorder(), cbReq2); !errors.Is(err, ErrInvalidAuthState) {
			t.Fatalf("CompleteCallback(state mismatch) err = %v, want ErrInvalidAuthState", err)
		}
		if got := countSessions(t); got != 0 {
			t.Fatalf("sessions count after state mismatch = %d, want 0", got)
		}
		if users, err := database.ListUsers(context.Background()); err != nil || len(users) != 0 {
			t.Fatalf("users after state mismatch = %d (err=%v), want 0", len(users), err)
		}
	})

	for _, tc := range []struct {
		name        string
		tamperNonce string
	}{
		{name: "id_token_wrong_nonce", tamperNonce: "wrong-nonce-from-attacker"},
		{name: "id_token_empty_nonce", tamperNonce: ""},
	} {
		t.Run(tc.name+"_returns_401_and_creates_no_session", func(t *testing.T) {
			lr := httptest.NewRecorder()
			oidcHandler.HandleLogin(lr, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
			sc := lr.Result().Cookies()[0]
			au, _ := url.Parse(lr.Header().Get("Location"))
			code := mockIdP.issueFromAuthorizeRedirect(t, lr.Header().Get("Location"), "okta-sub-1", "alice@example.com", "alice@example.com", "Alice")
			mockIdP.overrideIssuedNonce(code, tc.tamperNonce)

			cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(au.Query().Get("state")), nil)
			cbReq.AddCookie(sc)
			cbRec := httptest.NewRecorder()
			oidcHandler.HandleCallback(cbRec, cbReq)
			if cbRec.Code != http.StatusUnauthorized {
				t.Fatalf("%s status = %d, want 401", tc.name, cbRec.Code)
			}
			assertNoSessionCookie(t, cbRec)

			// Verify typed error via CompleteCallback with a fresh login state.
			lr2 := httptest.NewRecorder()
			oidcHandler.HandleLogin(lr2, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
			sc2 := lr2.Result().Cookies()[0]
			au2, _ := url.Parse(lr2.Header().Get("Location"))
			code2 := mockIdP.issueFromAuthorizeRedirect(t, lr2.Header().Get("Location"), "okta-sub-1", "alice@example.com", "alice@example.com", "Alice")
			mockIdP.overrideIssuedNonce(code2, tc.tamperNonce)

			cbReq2 := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+url.QueryEscape(code2)+"&state="+url.QueryEscape(au2.Query().Get("state")), nil)
			cbReq2.AddCookie(sc2)
			if _, err := oidcHandler.CompleteCallback(context.Background(), httptest.NewRecorder(), cbReq2); !errors.Is(err, ErrOIDCFailed) {
				t.Fatalf("CompleteCallback(%s) err = %v, want ErrOIDCFailed", tc.name, err)
			}
			if got := countSessions(t); got != 0 {
				t.Fatalf("sessions count after %s = %d, want 0", tc.name, got)
			}
			if users, err := database.ListUsers(context.Background()); err != nil || len(users) != 0 {
				t.Fatalf("users after %s = %d (err=%v), want 0", tc.name, len(users), err)
			}
		})
	}
}
