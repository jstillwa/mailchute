package graph

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AzureAD/microsoft-authentication-library-for-go/apps/confidential"
)

const (
	DefaultGraphScope    = "https://graph.microsoft.com/.default"
	DefaultAuthorityHost = "https://login.microsoftonline.com"
)

var (
	ErrForbiddenEntraRole   = errors.New("graph: forbidden Entra mail role present in access token")
	ErrMalformedAccessToken = errors.New("graph: malformed access token")
)

type CertAlertLevel string

const (
	CertAlertNone    CertAlertLevel = "none"
	CertAlertGap     CertAlertLevel = "validity_gap"
	CertAlert60Days  CertAlertLevel = "warn_60d"
	CertAlert30Days  CertAlertLevel = "warn_30d"
	CertAlert7Days   CertAlertLevel = "critical_7d"
	CertAlertExpired CertAlertLevel = "expired"
)

type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type TokenFunc func(ctx context.Context) (string, error)

func (f TokenFunc) Token(ctx context.Context) (string, error) {
	return f(ctx)
}

type CertAuthConfig struct {
	TenantID     string
	ClientID     string
	AuthorityURL string
	Scopes       []string

	CurrentCertPath string
	CurrentKeyPath  string
	CurrentCertPEM  []byte
	CurrentKeyPEM   []byte

	NextCertPath string
	NextKeyPath  string
	NextCertPEM  []byte
	NextKeyPEM   []byte

	HTTPClient               *http.Client
	DisableInstanceDiscovery bool
	SendX5C                  bool
	Now                      func() time.Time
}

type certSlot struct {
	name   string
	leaf   *x509.Certificate
	client confidential.Client
}

type CertAuthenticator struct {
	scopes     []string
	current    certSlot
	next       *certSlot
	now        func() time.Time
	preferNext atomic.Bool
}

func NewCertAuthenticator(cfg CertAuthConfig) (*CertAuthenticator, error) {
	tenantID := strings.TrimSpace(cfg.TenantID)
	clientID := strings.TrimSpace(cfg.ClientID)
	if tenantID == "" && strings.TrimSpace(cfg.AuthorityURL) == "" {
		return nil, errors.New("graph: tenant ID or authority URL is required")
	}
	if clientID == "" {
		return nil, errors.New("graph: client ID is required")
	}

	authorityURL := strings.TrimSpace(cfg.AuthorityURL)
	if authorityURL == "" {
		authorityURL = DefaultAuthorityHost + "/" + tenantID
	}

	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{DefaultGraphScope}
	} else {
		scopes = append([]string(nil), scopes...)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var msalOpts []confidential.Option
	if cfg.HTTPClient != nil {
		msalOpts = append(msalOpts, confidential.WithHTTPClient(cfg.HTTPClient))
	}
	if cfg.DisableInstanceDiscovery {
		msalOpts = append(msalOpts, confidential.WithInstanceDiscovery(false))
	}
	if cfg.SendX5C {
		msalOpts = append(msalOpts, confidential.WithX5C())
	}

	curPEM, err := loadCombinedPEM(cfg.CurrentCertPath, cfg.CurrentKeyPath, cfg.CurrentCertPEM, cfg.CurrentKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("graph: load current certificate: %w", err)
	}
	curSlot, err := buildCertSlot("current", authorityURL, clientID, curPEM, msalOpts)
	if err != nil {
		return nil, fmt.Errorf("graph: init current certificate: %w", err)
	}

	auth := &CertAuthenticator{
		scopes:  scopes,
		current: curSlot,
		now:     nowFn,
	}

	hasNext := strings.TrimSpace(cfg.NextCertPath) != "" || len(cfg.NextCertPEM) > 0
	if hasNext {
		nextPEM, err := loadCombinedPEM(cfg.NextCertPath, cfg.NextKeyPath, cfg.NextCertPEM, cfg.NextKeyPEM)
		if err != nil {
			return nil, fmt.Errorf("graph: load next certificate: %w", err)
		}
		nextSlot, err := buildCertSlot("next", authorityURL, clientID, nextPEM, msalOpts)
		if err != nil {
			return nil, fmt.Errorf("graph: init next certificate: %w", err)
		}
		auth.next = &nextSlot
	}

	return auth, nil
}

func loadCombinedPEM(certPath, keyPath string, certPEM, keyPEM []byte) ([]byte, error) {
	var certBytes []byte
	var err error
	if len(certPEM) > 0 {
		certBytes = certPEM
	} else if strings.TrimSpace(certPath) != "" {
		certBytes, err = os.ReadFile(certPath)
		if err != nil {
			return nil, fmt.Errorf("read cert PEM: %w", err)
		}
	} else {
		return nil, errors.New("certificate PEM path or bytes required")
	}

	var keyBytes []byte
	if len(keyPEM) > 0 {
		keyBytes = keyPEM
	} else if strings.TrimSpace(keyPath) != "" {
		keyBytes, err = os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read key PEM: %w", err)
		}
	}

	if len(keyBytes) == 0 {
		return certBytes, nil
	}

	var combined bytes.Buffer
	combined.Grow(len(certBytes) + len(keyBytes) + 2)
	combined.Write(certBytes)
	if !bytes.HasSuffix(certBytes, []byte("\n")) {
		combined.WriteByte('\n')
	}
	combined.Write(keyBytes)
	return combined.Bytes(), nil
}

func buildCertSlot(name, authorityURL, clientID string, combinedPEM []byte, msalOpts []confidential.Option) (certSlot, error) {
	certs, priv, err := confidential.CertFromPEM(combinedPEM, "")
	if err != nil {
		return certSlot{}, err
	}
	rsaPriv, ok := priv.(*rsa.PrivateKey)
	if !ok {
		return certSlot{}, errors.New("private key must be an RSA key")
	}
	leaf := matchSigningCert(certs, rsaPriv)
	if leaf == nil {
		return certSlot{}, errors.New("private key does not match any certificate in PEM")
	}
	cred, err := confidential.NewCredFromCert(certs, priv)
	if err != nil {
		return certSlot{}, err
	}
	client, err := confidential.New(authorityURL, clientID, cred, msalOpts...)
	if err != nil {
		return certSlot{}, err
	}
	return certSlot{
		name:   name,
		leaf:   leaf,
		client: client,
	}, nil
}

func matchSigningCert(certs []*x509.Certificate, priv *rsa.PrivateKey) *x509.Certificate {
	for _, cert := range certs {
		if cert == nil {
			continue
		}
		pub, ok := cert.PublicKey.(*rsa.PublicKey)
		if ok && pub.E == priv.E && pub.N.Cmp(priv.N) == 0 {
			return cert
		}
	}
	return nil
}

func (s certSlot) isValidAt(t time.Time) bool {
	return !t.Before(s.leaf.NotBefore) && t.Before(s.leaf.NotAfter)
}

func (a *CertAuthenticator) candidateSlots(now time.Time) []certSlot {
	var slots []certSlot
	if a.preferNext.Load() && a.next != nil && a.next.isValidAt(now) {
		slots = append(slots, *a.next)
		if a.current.isValidAt(now) {
			slots = append(slots, a.current)
		}
		return slots
	}
	if a.current.isValidAt(now) {
		slots = append(slots, a.current)
	}
	if a.next != nil && a.next.isValidAt(now) {
		slots = append(slots, *a.next)
	}
	return slots
}

func (a *CertAuthenticator) Token(ctx context.Context) (string, error) {
	now := a.now()
	slots := a.candidateSlots(now)
	if len(slots) == 0 {
		return "", fmt.Errorf("graph: no valid client certificate available (expiry_days=%d)", a.CertExpiryDays())
	}

	var firstErr error
	for _, slot := range slots {
		res, err := slot.client.AcquireTokenByCredential(ctx, a.scopes)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("graph: acquire token with %s cert: %w", slot.name, err)
			}
			continue
		}
		if strings.TrimSpace(res.AccessToken) == "" {
			if firstErr == nil {
				firstErr = fmt.Errorf("graph: empty access token returned for %s cert", slot.name)
			}
			continue
		}
		// Never fail over across certs on a forbidden Entra role; over-scoped permissions are a hard invariant failure.
		if err := VerifyNoEntraMailRoles(res.AccessToken); err != nil {
			return "", err
		}
		a.preferNext.Store(slot.name == "next")
		return res.AccessToken, nil
	}

	return "", firstErr
}

// CertValidityGap reports whether a future validity gap exists between the
// current and next certificates (for example, next.NotBefore > current.NotAfter
// while current has not yet expired).
func (a *CertAuthenticator) CertValidityGap() (time.Duration, bool) {
	if a.next == nil {
		return 0, false
	}
	now := a.now()
	cur := a.current.leaf
	nxt := a.next.leaf
	if now.Before(cur.NotAfter) && nxt.NotBefore.After(cur.NotAfter) {
		return nxt.NotBefore.Sub(cur.NotAfter), true
	}
	if now.Before(nxt.NotAfter) && cur.NotBefore.After(nxt.NotAfter) {
		return cur.NotBefore.Sub(nxt.NotAfter), true
	}
	return 0, false
}

// CertExpiryDays returns whole days remaining until continuous active certificate
// coverage from now expires. Coverage extends across current and next only when
// their validity windows overlap or meet without a gap.
func (a *CertAuthenticator) CertExpiryDays() int {
	now := a.now()
	var active []certSlot
	if a.current.isValidAt(now) {
		active = append(active, a.current)
	}
	if a.next != nil && a.next.isValidAt(now) {
		active = append(active, *a.next)
	}
	if len(active) == 0 {
		latestExpired := a.current.leaf.NotAfter
		hasExpired := !now.Before(a.current.leaf.NotAfter)
		if a.next != nil && !now.Before(a.next.leaf.NotAfter) {
			if !hasExpired || a.next.leaf.NotAfter.After(latestExpired) {
				latestExpired = a.next.leaf.NotAfter
				hasExpired = true
			}
		}
		if hasExpired {
			return min(daysUntil(now, latestExpired), -1)
		}
		return -1
	}

	horizon := active[0].leaf.NotAfter
	for _, s := range active[1:] {
		if s.leaf.NotAfter.After(horizon) {
			horizon = s.leaf.NotAfter
		}
	}

	for _, s := range []*certSlot{&a.current, a.next} {
		if s == nil {
			continue
		}
		if !s.leaf.NotBefore.After(horizon) && s.leaf.NotAfter.After(horizon) {
			horizon = s.leaf.NotAfter
		}
	}

	return daysUntil(now, horizon)
}

func (a *CertAuthenticator) CurrentCertExpiryDays() int {
	return daysUntil(a.now(), a.current.leaf.NotAfter)
}

func (a *CertAuthenticator) NextCertExpiryDays() (int, bool) {
	if a.next == nil {
		return 0, false
	}
	return daysUntil(a.now(), a.next.leaf.NotAfter), true
}

func (a *CertAuthenticator) CertExpiryAlert() (int, CertAlertLevel) {
	days := a.CertExpiryDays()
	switch {
	case days < 0:
		return days, CertAlertExpired
	case days <= 7:
		return days, CertAlert7Days
	case days <= 30:
		return days, CertAlert30Days
	case days <= 60:
		return days, CertAlert60Days
	default:
		if _, hasGap := a.CertValidityGap(); hasGap {
			return days, CertAlertGap
		}
		return days, CertAlertNone
	}
}

func daysUntil(now, expiry time.Time) int {
	return int(math.Floor(expiry.Sub(now).Hours() / 24))
}

type entraAccessTokenClaims struct {
	Roles []string `json:"roles"`
	SCP   string   `json:"scp"`
}

// VerifyNoEntraMailRoles decodes the JWT access token payload and rejects any tenant-wide
// Entra Mail.*, MailboxSettings.*, Mail.ReadWrite.Shared, or full_access_as_app grant.
func VerifyNoEntraMailRoles(accessToken string) error {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("%w: invalid JWT structure", ErrMalformedAccessToken)
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("%w: invalid base64url JWT payload", ErrMalformedAccessToken)
	}

	var claims entraAccessTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return fmt.Errorf("%w: invalid JSON payload", ErrMalformedAccessToken)
	}

	for _, role := range claims.Roles {
		if isForbiddenEntraMailPermission(role) {
			return fmt.Errorf("%w: %q", ErrForbiddenEntraRole, sanitizeIdentifier(role))
		}
	}

	if claims.SCP != "" {
		for _, scope := range strings.Fields(claims.SCP) {
			if isForbiddenEntraMailPermission(scope) {
				return fmt.Errorf("%w: delegated scope %q", ErrForbiddenEntraRole, sanitizeIdentifier(scope))
			}
		}
	}

	return nil
}

func isForbiddenEntraMailPermission(perm string) bool {
	p := strings.ToLower(strings.TrimSpace(perm))
	if p == "" {
		return false
	}
	return strings.HasPrefix(p, "mail.") ||
		strings.HasPrefix(p, "mailboxsettings.") ||
		strings.HasPrefix(p, "mailboxfolder.") ||
		strings.HasPrefix(p, "mailboxitem.") ||
		p == "mail" ||
		p == "mailboxsettings" ||
		p == "full_access_as_app"
}

func sanitizeIdentifier(s string) string {
	const maxLen = 128
	var b strings.Builder
	b.Grow(min(len(s), maxLen))
	for _, r := range s {
		if b.Len() >= maxLen {
			break
		}
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return b.String()
}
