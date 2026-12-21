package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/graph"
	"golang.org/x/oauth2"
)

const (
	oidcStateTTL        = 10 * time.Minute
	oidcStatePrefix     = "mailchute-oidc-state-v1|"
	secureOIDCCookie    = "__Host-mailchute_oidc"
	loopbackOIDCCookie  = "mailchute_oidc"
	oidcRequestTimeout  = 15 * time.Second
	defaultPostLoginURL = "/"
)

var (
	ErrIdentityMismatch = errors.New("auth: immutable directory identity mismatch")
	ErrInvalidAuthState = errors.New("auth: invalid OIDC login state")
	ErrOIDCFailed       = errors.New("auth: OIDC verification failed")
	ErrOIDCUpstream     = errors.New("auth: OIDC upstream unavailable")
	ErrUnsafeRedirect   = errors.New("auth: unsafe redirect target")
)

// UserResolver resolves live directory identity and RBAC group membership.
// *graph.Client satisfies this interface.
type UserResolver interface {
	ResolveUser(ctx context.Context, userIDOrUPN string) (graph.UserProfile, error)
	CheckGroupMember(ctx context.Context, userOID, groupID string) (bool, error)
}

// OIDCConfig configures the Okta OIDC relying party.
type OIDCConfig struct {
	IssuerURL    string
	ClientID     string
	ClientSecret string
	BaseURL      *url.URL
	AdminGroup   string
	RBACGroupID  string
	DB           *db.DB
	Sessions     *SessionManager
	Resolver     UserResolver
	HTTPClient   *http.Client
	Provider     *oidc.Provider // optional pre-built provider (tests)
	Now          func() time.Time
}

// OIDCHandler handles Okta OIDC Authorization Code + PKCE login and callback.
type OIDCHandler struct {
	db           *db.DB
	sessions     *SessionManager
	resolver     UserResolver
	provider     *oidc.Provider
	verifier     *oidc.IDTokenVerifier
	oauth2Config oauth2.Config
	adminGroup   string
	rbacGroupID  string
	httpClient   *http.Client
	isHTTPS      bool
	secret       []byte
	now          func() time.Time
}

type pendingAuthState struct {
	State        string `json:"state"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"code_verifier"`
	Next         string `json:"next"`
	ExpiresAt    int64  `json:"expires_at"`
}

// NewOIDCHandler initializes the OIDC provider, verifier, and OAuth2 config.
func NewOIDCHandler(ctx context.Context, cfg OIDCConfig) (*OIDCHandler, error) {
	if cfg.DB == nil {
		return nil, errors.New("auth: DB is required")
	}
	if cfg.Sessions == nil {
		return nil, errors.New("auth: SessionManager is required")
	}
	if cfg.Resolver == nil {
		return nil, errors.New("auth: UserResolver is required")
	}
	if cfg.BaseURL == nil {
		return nil, errors.New("auth: BaseURL is required")
	}
	if strings.TrimSpace(cfg.IssuerURL) == "" || strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" {
		return nil, errors.New("auth: IssuerURL, ClientID, and ClientSecret are required")
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: oidcRequestTimeout,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				ForceAttemptHTTP2:   true,
				TLSHandshakeTimeout: 10 * time.Second,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	provider := cfg.Provider
	if provider == nil {
		pCtx := oidc.ClientContext(ctx, hc)
		var err error
		provider, err = oidc.NewProvider(pCtx, strings.TrimRight(cfg.IssuerURL, "/"))
		if err != nil {
			return nil, fmt.Errorf("auth: OIDC discovery: %w", err)
		}
	}

	redirectURI := strings.TrimRight(cfg.BaseURL.String(), "/") + "/auth/callback"
	verifier := provider.Verifier(&oidc.Config{
		ClientID:             cfg.ClientID,
		SupportedSigningAlgs: []string{oidc.RS256},
		Now:                  nowFn,
	})

	return &OIDCHandler{
		db:       cfg.DB,
		sessions: cfg.Sessions,
		resolver: cfg.Resolver,
		provider: provider,
		verifier: verifier,
		oauth2Config: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  redirectURI,
			Endpoint:     provider.Endpoint(),
			Scopes:       []string{oidc.ScopeOpenID, oidc.ScopeProfile, oidc.ScopeEmail, "groups"},
		},
		adminGroup:  strings.TrimSpace(cfg.AdminGroup),
		rbacGroupID: strings.TrimSpace(cfg.RBACGroupID),
		httpClient:  hc,
		isHTTPS:     strings.EqualFold(cfg.BaseURL.Scheme, "https"),
		secret:      cfg.Sessions.secret,
		now:         nowFn,
	}, nil
}

func (o *OIDCHandler) stateCookieName() string {
	if o.isHTTPS {
		return secureOIDCCookie
	}
	return loopbackOIDCCookie
}

// ValidateRelativeRedirect allows only local relative paths ("/...", not "//..."
// or "/\...") with no URL scheme, userinfo, or control characters.
func ValidateRelativeRedirect(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultPostLoginURL, nil
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", ErrUnsafeRedirect
		}
	}
	if !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/\\") {
		return "", ErrUnsafeRedirect
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "", ErrUnsafeRedirect
	}
	return trimmed, nil
}

// HandleLogin starts the Okta Authorization Code + PKCE (S256) flow.
func (o *OIDCHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	nextPath := defaultPostLoginURL
	if rawNext := r.URL.Query().Get("next"); rawNext != "" {
		validated, err := ValidateRelativeRedirect(rawNext)
		if err != nil {
			http.Error(w, "invalid redirect target", http.StatusBadRequest)
			return
		}
		nextPath = validated
	}

	state, err := randomToken32()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	nonce, err := randomToken32()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	codeVerifier := oauth2.GenerateVerifier()

	cookieVal, err := o.encodePendingState(pendingAuthState{
		State:        state,
		Nonce:        nonce,
		CodeVerifier: codeVerifier,
		Next:         nextPath,
		ExpiresAt:    o.now().Add(oidcStateTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     o.stateCookieName(),
		Value:    cookieVal,
		Path:     "/",
		MaxAge:   int(oidcStateTTL.Seconds()),
		HttpOnly: true,
		Secure:   o.isHTTPS,
		SameSite: http.SameSiteLaxMode,
	})

	authURL := o.oauth2Config.AuthCodeURL(
		state,
		oidc.Nonce(nonce),
		oauth2.S256ChallengeOption(codeVerifier),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// HandleCallback completes the OIDC login, verifies state/nonce/ID token/groups,
// enforces immutable Okta->Entra identity binding, and rotates the session.
func (o *OIDCHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	nextPath, err := o.CompleteCallback(r.Context(), w, r)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidAuthState):
			http.Error(w, "invalid login state", http.StatusBadRequest)
		case errors.Is(err, ErrIdentityMismatch):
			http.Error(w, "directory identity mismatch", http.StatusForbidden)
		case errors.Is(err, ErrOIDCUpstream):
			http.Error(w, "identity provider unavailable", http.StatusBadGateway)
		default:
			http.Error(w, "authentication failed", http.StatusUnauthorized)
		}
		return
	}
	http.Redirect(w, r, nextPath, http.StatusFound)
}

// CompleteCallback executes the callback verification and returns the validated
// relative post-login path. Separated from HandleCallback so callers and tests
// can inspect typed errors directly.
func (o *OIDCHandler) CompleteCallback(ctx context.Context, w http.ResponseWriter, r *http.Request) (string, error) {
	stateCookie, err := r.Cookie(o.stateCookieName())
	if err != nil || strings.TrimSpace(stateCookie.Value) == "" {
		return "", ErrInvalidAuthState
	}

	pending, err := o.decodePendingState(stateCookie.Value)
	if err != nil {
		o.sessions.clearCookie(w, o.stateCookieName())
		return "", ErrInvalidAuthState
	}

	q := r.URL.Query()
	gotState := q.Get("state")
	if gotState == "" || subtle.ConstantTimeCompare([]byte(gotState), []byte(pending.State)) != 1 {
		return "", ErrInvalidAuthState
	}

	// Consume the one-time pending state cookie only after the callback state matches.
	o.sessions.clearCookie(w, o.stateCookieName())

	if q.Get("error") != "" {
		return "", ErrOIDCFailed
	}

	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		return "", ErrInvalidAuthState
	}

	oidcCtx := oidc.ClientContext(ctx, o.httpClient)
	oauthToken, err := o.oauth2Config.Exchange(oidcCtx, code, oauth2.VerifierOption(pending.CodeVerifier))
	if err != nil {
		return "", fmt.Errorf("%w: token exchange: %w", ErrOIDCFailed, err)
	}

	rawIDToken, ok := oauthToken.Extra("id_token").(string)
	if !ok || strings.TrimSpace(rawIDToken) == "" {
		return "", fmt.Errorf("%w: missing id_token", ErrOIDCFailed)
	}

	idToken, err := o.verifier.Verify(oidcCtx, rawIDToken)
	if err != nil {
		return "", fmt.Errorf("%w: verify id_token: %w", ErrOIDCFailed, err)
	}

	if idToken.Nonce == "" || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(pending.Nonce)) != 1 {
		return "", fmt.Errorf("%w: nonce mismatch", ErrOIDCFailed)
	}

	var claims struct {
		Email             string   `json:"email"`
		PreferredUsername string   `json:"preferred_username"`
		Name              string   `json:"name"`
		Groups            []string `json:"groups"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return "", fmt.Errorf("%w: decode claims: %w", ErrOIDCFailed, err)
	}

	// Fallback to UserInfo when groups (or profile attributes) are omitted from the ID token.
	if len(claims.Groups) == 0 || (claims.Email == "" && claims.PreferredUsername == "") {
		ui, uiErr := o.provider.UserInfo(oidcCtx, oauth2.StaticTokenSource(oauthToken))
		if uiErr != nil {
			return "", fmt.Errorf("%w: userinfo request: %w", ErrOIDCUpstream, uiErr)
		}
		var uiClaims struct {
			Email             string   `json:"email"`
			PreferredUsername string   `json:"preferred_username"`
			Name              string   `json:"name"`
			Groups            []string `json:"groups"`
		}
		if cErr := ui.Claims(&uiClaims); cErr != nil {
			return "", fmt.Errorf("%w: decode userinfo claims: %w", ErrOIDCUpstream, cErr)
		}
		if len(claims.Groups) == 0 {
			claims.Groups = uiClaims.Groups
		}
		if claims.Email == "" {
			claims.Email = uiClaims.Email
		}
		if claims.PreferredUsername == "" {
			claims.PreferredUsername = uiClaims.PreferredUsername
		}
		if claims.Name == "" {
			claims.Name = uiClaims.Name
		}
	}

	lookupUPN := strings.TrimSpace(claims.PreferredUsername)
	if lookupUPN == "" {
		lookupUPN = strings.TrimSpace(claims.Email)
	}
	if lookupUPN == "" {
		return "", fmt.Errorf("%w: missing email/preferred_username claim", ErrOIDCFailed)
	}

	profile, err := o.resolver.ResolveUser(ctx, lookupUPN)
	if err != nil {
		return "", fmt.Errorf("auth: resolve directory user: %w", err)
	}
	profileID := strings.TrimSpace(profile.ID)
	if profileID == "" {
		return "", fmt.Errorf("%w: directory profile missing Entra oid", ErrIdentityMismatch)
	}

	inRBAC := true
	if o.rbacGroupID != "" {
		member, gErr := o.resolver.CheckGroupMember(ctx, profileID, o.rbacGroupID)
		if gErr != nil {
			return "", fmt.Errorf("auth: check RBAC group: %w", gErr)
		}
		inRBAC = member
	}

	isAdmin := o.adminGroup != "" && slices.Contains(claims.Groups, o.adminGroup)

	user, err := o.db.UserByOkta(ctx, idToken.Issuer, idToken.Subject)
	switch {
	case errors.Is(err, db.ErrNotFound):
		adImmutable := strings.TrimSpace(profile.OnPremisesImmutableID)
		email := strings.TrimSpace(claims.Email)
		if email == "" {
			email = lookupUPN
		}
		display := strings.TrimSpace(claims.Name)
		if display == "" {
			display = strings.TrimSpace(profile.DisplayName)
		}
		user, err = o.db.CreateUser(ctx, db.NewUser{
			OktaIssuer:    idToken.Issuer,
			OktaSub:       idToken.Subject,
			ADImmutableID: adImmutable,
			EntraOID:      profileID,
			Email:         email,
			DisplayName:   display,
			IsAdmin:       isAdmin,
			InRBACGroup:   inRBAC,
		})
		if err != nil {
			return "", fmt.Errorf("auth: create user: %w", err)
		}

	case err != nil:
		return "", err

	default:
		// Enforce immutable Okta (issuer, sub) -> Entra oid + onPremisesImmutableId binding.
		if user.EntraOID == "" || profileID != user.EntraOID {
			return "", fmt.Errorf("%w: Entra oid changed", ErrIdentityMismatch)
		}
		repo := o.db.ForUser(user.ID)
		liveAD := strings.TrimSpace(profile.OnPremisesImmutableID)
		if liveAD != "" {
			switch {
			case user.ADImmutableID == "" || user.ADImmutableID == user.EntraOID:
				if err := repo.BindADImmutableID(ctx, liveAD); err != nil {
					if errors.Is(err, db.ErrADImmutableIDConflict) {
						return "", fmt.Errorf("%w: AD immutable id conflict", ErrIdentityMismatch)
					}
					return "", err
				}
			case liveAD != user.ADImmutableID:
				return "", fmt.Errorf("%w: AD immutable id changed", ErrIdentityMismatch)
			}
		}
		if err := repo.SetIsAdmin(ctx, isAdmin); err != nil {
			return "", err
		}
		if err := repo.SetInRBACGroup(ctx, inRBAC); err != nil {
			return "", err
		}
		if !inRBAC {
			_ = o.sessions.DestroyAllSessions(ctx, user.ID)
		}
	}

	if _, err := o.sessions.RotateSession(ctx, w, r, user.ID); err != nil {
		return "", err
	}

	nextPath, err := ValidateRelativeRedirect(pending.Next)
	if err != nil {
		return defaultPostLoginURL, nil
	}
	return nextPath, nil
}

func (o *OIDCHandler) encodePendingState(st pendingAuthState) (string, error) {
	payloadBytes, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadBytes)
	sig := o.signState(payloadB64)
	return payloadB64 + "." + sig, nil
}

func (o *OIDCHandler) decodePendingState(raw string) (pendingAuthState, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return pendingAuthState{}, ErrInvalidAuthState
	}
	expectedSig := o.signState(parts[0])
	if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(expectedSig)) != 1 {
		return pendingAuthState{}, ErrInvalidAuthState
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return pendingAuthState{}, ErrInvalidAuthState
	}
	var st pendingAuthState
	if err := json.Unmarshal(payloadBytes, &st); err != nil {
		return pendingAuthState{}, ErrInvalidAuthState
	}
	if o.now().Unix() > st.ExpiresAt {
		return pendingAuthState{}, ErrInvalidAuthState
	}
	return st, nil
}

func (o *OIDCHandler) signState(payloadB64 string) string {
	mac := hmac.New(sha256.New, o.secret)
	mac.Write([]byte(oidcStatePrefix))
	mac.Write([]byte(payloadB64))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
