package graph

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/ir"
)

func makeUnsignedTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdrBytes, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal jwt header: %v", err)
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal jwt claims: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(payloadBytes) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("sig-bytes"))
}

func generateTestCertPEM(t *testing.T, cn string, notBefore, notAfter time.Time) (certPEM []byte, keyPEM []byte) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	return certPEM, keyPEM
}

func newTestClient(t *testing.T, srv *httptest.Server, configure func(*ClientConfig)) *Client {
	t.Helper()
	jwt := makeUnsignedTestJWT(t, map[string]any{
		"roles": []string{"User.Read.All", "GroupMember.Read.All"},
	})
	cfg := ClientConfig{
		TokenSource:       TokenFunc(func(context.Context) (string, error) { return jwt, nil }),
		BaseURL:           srv.URL,
		AllowInsecureHTTP: srv.TLS == nil,
		HTTPClient:        srv.Client(),
		BaseRetryDelay:    1 * time.Millisecond,
		MaxRetryDelay:     5 * time.Millisecond,
		Sleep:             func(context.Context, time.Duration) error { return nil },
	}
	if configure != nil {
		configure(&cfg)
	}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestVerifyNoEntraMailRoles(t *testing.T) {
	t.Parallel()

	allowedCases := []struct {
		name   string
		claims map[string]any
	}{
		{
			name:   "no_roles_claim",
			claims: map[string]any{"aud": "https://graph.microsoft.com"},
		},
		{
			name:   "empty_roles",
			claims: map[string]any{"roles": []string{}},
		},
		{
			name:   "directory_only_roles",
			claims: map[string]any{"roles": []string{"User.Read.All", "GroupMember.Read.All"}},
		},
	}

	for _, tc := range allowedCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			tok := makeUnsignedTestJWT(t, tc.claims)
			if err := VerifyNoEntraMailRoles(tok); err != nil {
				t.Fatalf("expected token to pass, got %v", err)
			}
		})
	}

	rejectedRoles := []string{
		"Mail.Read",
		"Mail.ReadWrite",
		"mail.send",
		"Mail.ReadBasic",
		"Mail.ReadBasic.All",
		"Mail.ReadWrite.Shared",
		"Mail.Read.Shared",
		"MailboxSettings.Read",
		"MailboxSettings.ReadWrite",
		"MailboxFolder.Read.All",
		"MailboxItem.Read.All",
		"full_access_as_app",
	}

	for _, badRole := range rejectedRoles {
		t.Run("reject_role_"+badRole, func(t *testing.T) {
			tok := makeUnsignedTestJWT(t, map[string]any{
				"roles": []string{"User.Read.All", badRole},
			})
			err := VerifyNoEntraMailRoles(tok)
			if !errors.Is(err, ErrForbiddenEntraRole) {
				t.Fatalf("expected ErrForbiddenEntraRole for %q, got %v", badRole, err)
			}
			if strings.Contains(err.Error(), tok) {
				t.Fatalf("error leaked raw JWT token")
			}
		})
	}

	t.Run("reject_delegated_mail_scp", func(t *testing.T) {
		tok := makeUnsignedTestJWT(t, map[string]any{
			"scp": "User.Read Mail.ReadWrite.Shared",
		})
		if err := VerifyNoEntraMailRoles(tok); !errors.Is(err, ErrForbiddenEntraRole) {
			t.Fatalf("expected ErrForbiddenEntraRole for scp, got %v", err)
		}
	})

	t.Run("reject_malformed_tokens", func(t *testing.T) {
		for _, bad := range []string{"", "not-a-jwt", "a.b", "a.!!!.c", "a." + base64.RawURLEncoding.EncodeToString([]byte(`{"roles":123}`)) + ".c"} {
			if err := VerifyNoEntraMailRoles(bad); err == nil {
				t.Fatalf("expected error for malformed token %q", bad)
			}
		}
	})
}

func TestCertAuthenticatorDualCertOverlapAndExpiry(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	writePEMPair := func(prefix string, notBefore, notAfter time.Time) (string, string) {
		cPEM, kPEM := generateTestCertPEM(t, prefix, notBefore, notAfter)
		cPath := filepath.Join(dir, prefix+".crt.pem")
		kPath := filepath.Join(dir, prefix+".key.pem")
		if err := os.WriteFile(cPath, cPEM, 0o600); err != nil {
			t.Fatalf("write cert: %v", err)
		}
		if err := os.WriteFile(kPath, kPEM, 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}
		return cPath, kPath
	}

	var rejectFirstAssertion atomic.Bool
	var returnForbiddenRole atomic.Bool
	var tokenCalls atomic.Int32

	var stsURL string
	sts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v2.0/.well-known/openid-configuration") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 stsURL + "/00000000-0000-0000-0000-000000000001/v2.0",
				"token_endpoint":         stsURL + "/00000000-0000-0000-0000-000000000001/oauth2/v2.0/token",
				"authorization_endpoint": stsURL + "/00000000-0000-0000-0000-000000000001/oauth2/v2.0/authorize",
			})
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token") {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		gotScopes := strings.Fields(r.Form.Get("scope"))
		hasGraphScope := false
		for _, s := range gotScopes {
			if s == DefaultGraphScope {
				hasGraphScope = true
				break
			}
		}
		if !hasGraphScope {
			http.Error(w, "unexpected scope: "+r.Form.Get("scope"), http.StatusBadRequest)
			return
		}
		if r.Form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" ||
			r.Form.Get("client_assertion") == "" {
			http.Error(w, "missing client_assertion", http.StatusBadRequest)
			return
		}

		callNum := tokenCalls.Add(1)
		if rejectFirstAssertion.Load() && callNum == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"AADSTS700027: key thumbprint retired"}`))
			return
		}

		roles := []string{"User.Read.All"}
		if returnForbiddenRole.Load() {
			roles = append(roles, "Mail.ReadWrite")
		}
		tok := makeUnsignedTestJWT(t, map[string]any{"roles": roles})

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token_type":   "Bearer",
			"expires_in":   3600,
			"access_token": tok,
		})
	}))
	defer sts.Close()
	stsURL = sts.URL

	curCert, curKey := writePEMPair("cur-5d", fixedNow.Add(-24*time.Hour), fixedNow.Add(5*24*time.Hour+2*time.Hour))
	nextCert, nextKey := writePEMPair("next-180d", fixedNow.Add(-1*time.Hour), fixedNow.Add(180*24*time.Hour+2*time.Hour))

	// Single cert expiring in 5 days -> critical_7d alert.
	singleAuth, err := NewCertAuthenticator(CertAuthConfig{
		TenantID:                 "00000000-0000-0000-0000-000000000001",
		ClientID:                 "00000000-0000-0000-0000-000000000002",
		AuthorityURL:             sts.URL + "/00000000-0000-0000-0000-000000000001",
		CurrentCertPath:          curCert,
		CurrentKeyPath:           curKey,
		HTTPClient:               sts.Client(),
		DisableInstanceDiscovery: true,
		Now:                      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewCertAuthenticator single: %v", err)
	}
	days, level := singleAuth.CertExpiryAlert()
	if days != 5 || level != CertAlert7Days {
		t.Fatalf("expected 5d / CertAlert7Days, got %dd / %s", days, level)
	}

	// Alert thresholds check: 45d -> warn_60d, 20d -> warn_30d, -1d -> expired.
	c45, k45 := generateTestCertPEM(t, "c45", fixedNow.Add(-time.Hour), fixedNow.Add(45*24*time.Hour+time.Hour))
	auth45, err := NewCertAuthenticator(CertAuthConfig{
		AuthorityURL:             sts.URL + "/00000000-0000-0000-0000-000000000001",
		ClientID:                 "00000000-0000-0000-0000-000000000002",
		CurrentCertPEM:           c45,
		CurrentKeyPEM:            k45,
		HTTPClient:               sts.Client(),
		DisableInstanceDiscovery: true,
		Now:                      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("auth45: %v", err)
	}
	if _, lvl := auth45.CertExpiryAlert(); lvl != CertAlert60Days {
		t.Fatalf("expected CertAlert60Days, got %s", lvl)
	}

	c20, k20 := generateTestCertPEM(t, "c20", fixedNow.Add(-time.Hour), fixedNow.Add(20*24*time.Hour+time.Hour))
	auth20, err := NewCertAuthenticator(CertAuthConfig{
		AuthorityURL:             sts.URL + "/00000000-0000-0000-0000-000000000001",
		ClientID:                 "00000000-0000-0000-0000-000000000002",
		CurrentCertPEM:           c20,
		CurrentKeyPEM:            k20,
		HTTPClient:               sts.Client(),
		DisableInstanceDiscovery: true,
		Now:                      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("auth20: %v", err)
	}
	if _, lvl := auth20.CertExpiryAlert(); lvl != CertAlert30Days {
		t.Fatalf("expected CertAlert30Days, got %s", lvl)
	}

	// Dual-cert overlap: extends expiry horizon to 180d and fails over seamlessly when current cert is retired in Entra.
	rejectFirstAssertion.Store(true)
	tokenCalls.Store(0)
	dualAuth, err := NewCertAuthenticator(CertAuthConfig{
		AuthorityURL:             sts.URL + "/00000000-0000-0000-0000-000000000001",
		ClientID:                 "00000000-0000-0000-0000-000000000002",
		CurrentCertPath:          curCert,
		CurrentKeyPath:           curKey,
		NextCertPath:             nextCert,
		NextKeyPath:              nextKey,
		HTTPClient:               sts.Client(),
		DisableInstanceDiscovery: true,
		Now:                      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewCertAuthenticator dual: %v", err)
	}
	if dualDays, dualLvl := dualAuth.CertExpiryAlert(); dualDays != 180 || dualLvl != CertAlertNone {
		t.Fatalf("expected dual overlap horizon 180d / CertAlertNone, got %dd / %s", dualDays, dualLvl)
	}

	tok, err := dualAuth.Token(context.Background())
	if err != nil {
		t.Fatalf("dualAuth.Token failover failed: %v", err)
	}
	if tok == "" || tokenCalls.Load() != 2 {
		t.Fatalf("expected failover on 2nd STS call, got calls=%d", tokenCalls.Load())
	}

	// Forbidden Entra Mail.* role returned by STS must fail hard without failover.
	rejectFirstAssertion.Store(false)
	returnForbiddenRole.Store(true)
	tokenCalls.Store(0)
	forbiddenAuth, err := NewCertAuthenticator(CertAuthConfig{
		AuthorityURL:             sts.URL + "/00000000-0000-0000-0000-000000000001",
		ClientID:                 "00000000-0000-0000-0000-000000000002",
		CurrentCertPath:          curCert,
		CurrentKeyPath:           curKey,
		NextCertPath:             nextCert,
		NextKeyPath:              nextKey,
		HTTPClient:               sts.Client(),
		DisableInstanceDiscovery: true,
		Now:                      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("forbiddenAuth: %v", err)
	}
	if _, err := forbiddenAuth.Token(context.Background()); !errors.Is(err, ErrForbiddenEntraRole) {
		t.Fatalf("expected ErrForbiddenEntraRole, got %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected immediate abort without failover on forbidden role, got calls=%d", tokenCalls.Load())
	}
}

func TestImmutableIDHeaderOnAllMailAndSubscriptionCalls(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var recordedPaths []string
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefer := r.Header.Get("Prefer")
		wantPrefer := ImmutableIDPreferHeader
		if strings.HasSuffix(r.URL.Path, "/messages/delta") {
			wantPrefer = ImmutableIDPreferHeader + ", " + DeltaMaxPageSizePreferHeader
		}
		if prefer != wantPrefer {
			t.Errorf("request %s %s missing exact Prefer header: got %q, want %q", r.Method, r.URL.Path, prefer, wantPrefer)
		}
		mu.Lock()
		recordedPaths = append(recordedPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1.0/users/u1/mailFolders/deleteditems":
			_, _ = w.Write([]byte(`{"id":"fld-del","displayName":"Deleted Items"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders":
			_, _ = w.Write([]byte(`{"value":[{"id":"fld-in","displayName":"Inbox","childFolderCount":0}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/users/u1/mailFolders":
			_, _ = w.Write([]byte(`{"id":"fld-new","displayName":"Receipts"}`))
		case r.URL.Path == "/v1.0/users/u1/mailFolders/Inbox/messages/delta" && r.URL.Query().Get("page") == "":
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"m1","subject":"S1"}],"@odata.nextLink":%q}`, srvURL+"/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=2")
		case r.URL.Path == "/v1.0/users/u1/mailFolders/Inbox/messages/delta" && r.URL.Query().Get("page") == "2":
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"m2","subject":"S2"}],"@odata.deltaLink":%q}`, srvURL+"/v1.0/users/u1/mailFolders/Inbox/messages/delta?token=done")
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/messages/m1":
			switch {
			case strings.Contains(r.URL.RawQuery, "body"):
				_, _ = w.Write([]byte(`{"id":"m1","body":{"contentType":"html","content":"<p>Hello</p>"}}`))
			case strings.Contains(r.URL.RawQuery, "webLink"):
				_, _ = w.Write([]byte(`{"id":"m1","webLink":"https://outlook.office.com/mail/id/m1"}`))
			default:
				_, _ = w.Write([]byte(`{"id":"m1","subject":"S1","categories":["Existing"]}`))
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/messages":
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","internetMessageId":"<id@ex.com>"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/users/u1/messages/m1/move":
			_, _ = w.Write([]byte(`{"id":"m1-moved"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1.0/users/u1/messages/m1":
			_, _ = w.Write([]byte(`{"id":"m1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/subscriptions":
			_, _ = w.Write([]byte(`{"id":"sub-1","resource":"users/u1/mailFolders('Inbox')/messages","changeType":"created","notificationUrl":"https://mailchute-hooks.example.com/webhooks/graph","expirationDateTime":"2026-12-20T00:00:00Z"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1.0/subscriptions/sub-1":
			_, _ = w.Write([]byte(`{"id":"sub-1","expirationDateTime":"2026-12-21T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/subscriptions":
			_, _ = w.Write([]byte(`{"value":[{"id":"sub-1"}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1.0/subscriptions/sub-1":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/v1.0/users/canary"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorAccessDenied","message":"Access is denied."}}`))
		default:
			t.Errorf("unexpected endpoint: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := newTestClient(t, srv, nil)
	ctx := context.Background()

	if _, err := c.WalkFolders(ctx, "u1"); err != nil {
		t.Fatalf("WalkFolders: %v", err)
	}
	if _, err := c.CreateFolder(ctx, "u1", "Receipts"); err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	if _, err := c.DeltaInbox(ctx, "u1", ""); err != nil {
		t.Fatalf("DeltaInbox: %v", err)
	}
	if _, err := c.GetMessage(ctx, "u1", "m1"); err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if _, err := c.GetBodyPlainText(ctx, "u1", "m1"); err != nil {
		t.Fatalf("GetBodyPlainText: %v", err)
	}
	if _, err := c.GetWebLink(ctx, "u1", "m1"); err != nil {
		t.Fatalf("GetWebLink: %v", err)
	}
	if _, err := c.FindByInternetMessageID(ctx, "u1", "<id@ex.com>"); err != nil {
		t.Fatalf("FindByInternetMessageID: %v", err)
	}
	if _, err := c.MoveMessage(ctx, "u1", "m1", "archive"); err != nil {
		t.Fatalf("MoveMessage: %v", err)
	}
	if err := c.PatchMessage(ctx, "u1", "m1", MessagePatch{AddCategories: []string{"Triage:Processed"}}); err != nil {
		t.Fatalf("PatchMessage: %v", err)
	}
	if _, err := c.CreateSubscription(ctx, CreateSubscriptionRequest{
		Resource:           "users/u1/mailFolders('Inbox')/messages",
		ChangeType:         "created",
		NotificationURL:    "https://mailchute-hooks.example.com/webhooks/graph",
		ExpirationDateTime: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
		ClientState:        "state-token",
	}); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	if _, err := c.RenewSubscription(ctx, "sub-1", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("RenewSubscription: %v", err)
	}
	if _, err := c.ListSubscriptions(ctx); err != nil {
		t.Fatalf("ListSubscriptions: %v", err)
	}
	if err := c.DeleteSubscription(ctx, "sub-1"); err != nil {
		t.Fatalf("DeleteSubscription: %v", err)
	}
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); err != nil {
		t.Fatalf("RBACCanaryCheck: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recordedPaths) < 16 {
		t.Fatalf("expected >=16 requests verified for ImmutableId header, got %d", len(recordedPaths))
	}
}

func TestNextLinkAndDeltaLinkSSRFRejection(t *testing.T) {
	t.Parallel()

	// Production default must reject http:// BaseURL unless AllowInsecureHTTP is explicitly set.
	_, err := NewClient(ClientConfig{
		TokenSource: TokenFunc(func(context.Context) (string, error) { return "tok", nil }),
		BaseURL:     "http://graph.microsoft.com",
	})
	if !errors.Is(err, ErrUntrustedGraphURL) {
		t.Fatalf("expected ErrUntrustedGraphURL on plain http BaseURL, got %v", err)
	}

	// Production default client only trusts https://graph.microsoft.com.
	prodClient, err := NewClient(ClientConfig{
		TokenSource: TokenFunc(func(context.Context) (string, error) { return "tok", nil }),
	})
	if err != nil {
		t.Fatalf("NewClient default: %v", err)
	}
	if _, err := prodClient.validateGraphURL("https://graph.microsoft.com/v1.0/users/u1/messages"); err != nil {
		t.Fatalf("expected graph.microsoft.com https URL to pass, got %v", err)
	}
	for _, bad := range []string{
		"http://graph.microsoft.com/v1.0/users/u1/messages",
		"https://graph.microsoft.com:8443/v1.0/users/u1/messages",
		"https://graph.microsoft.com.evil.example/v1.0/users/u1/messages",
		"https://graph.microsoft.com@evil.example/v1.0/users/u1/messages",
		"https://169.254.169.254/latest/meta-data/",
		"https://localhost/v1.0/users/u1/messages",
		"file:///etc/passwd",
		"https://graph.microsoft.com//evil.example/path",
	} {
		if _, err := prodClient.validateGraphURL(bad); !errors.Is(err, ErrUntrustedGraphURL) {
			t.Fatalf("expected ErrUntrustedGraphURL for %q, got %v", bad, err)
		}
	}

	// Verify live @odata.nextLink and @odata.deltaLink SSRF rejection against a trap server.
	var trapHits atomic.Int32
	trap := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer trap.Close()

	var maliciousLink atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"value":[{"id":"m1"}],"@odata.nextLink":%q}`, maliciousLink.Load().(string))
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	for _, link := range []string{
		trap.URL + "/v1.0/steal-token",
		"http://169.254.169.254/latest/meta-data/",
		"https://evil.example.com/v1.0/messages",
		strings.Replace(srv.URL, "https://", "http://", 1) + "/v1.0/downgrade",
	} {
		maliciousLink.Store(link)
		if _, err := c.DeltaInbox(context.Background(), "u1", ""); !errors.Is(err, ErrUntrustedGraphURL) {
			t.Fatalf("expected DeltaInbox to reject nextLink %q with ErrUntrustedGraphURL, got %v", link, err)
		}
		if _, err := c.DeltaInbox(context.Background(), "u1", link); !errors.Is(err, ErrUntrustedGraphURL) {
			t.Fatalf("expected DeltaInbox to reject stored deltaLink %q with ErrUntrustedGraphURL, got %v", link, err)
		}
	}
	if trapHits.Load() != 0 {
		t.Fatalf("SSRF trap server received %d requests, expected 0", trapHits.Load())
	}
}

func TestRedirectRefusal(t *testing.T) {
	t.Parallel()

	var trapHits atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer trap.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", trap.URL+"/capture")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	_, err := c.GetMessage(context.Background(), "u1", "m1")
	if !errors.Is(err, ErrUnexpectedRedirect) {
		t.Fatalf("expected ErrUnexpectedRedirect, got %v", err)
	}
	if trapHits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times, expected 0", trapHits.Load())
	}
}

func TestDeltaInboxSkipsRemovedAnd410Resync(t *testing.T) {
	t.Parallel()

	var mode atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case 0:
			if r.URL.Query().Get("page") == "" {
				if strings.Contains(r.URL.RawQuery, " ") {
					t.Errorf("delta query contained literal space: %s", r.URL.RawQuery)
				}
				_, _ = fmt.Fprintf(w, `{
					"value":[
						{"id":"m1","subject":"Invoice 1","from":{"emailAddress":{"name":"Vendor","address":"billing@vendor.com"}},"internetMessageHeaders":[{"name":"List-Unsubscribe","value":"<https://vendor.com/unsub>"}]},
						{"id":"m-del-1","@removed":{"reason":"deleted"}}
					],
					"@odata.nextLink":%q
				}`, srvURL+"/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=2")
				return
			}
			_, _ = fmt.Fprintf(w, `{
				"value":[
					{"id":"m-del-2","@removed":{}},
					{"id":"m2","subject":"Update 2","flag":{"flagStatus":"flagged"}}
				],
				"@odata.deltaLink":%q
			}`, srvURL+"/v1.0/users/u1/mailFolders/Inbox/messages/delta?deltatoken=tok123")
		case 1:
			w.Header().Set("request-id", "req-410")
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"error":{"code":"syncStateNotFound","message":"Sync state expired for user@secret.com"}}`))
		case 2:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"BadRequest","message":"Sensitive detail","innerError":{"code":"syncStateInvalid","request-id":"req-inner"}}}`))
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := newTestClient(t, srv, nil)
	res, err := c.DeltaInbox(context.Background(), "u1", "")
	if err != nil {
		t.Fatalf("DeltaInbox: %v", err)
	}
	if len(res.Messages) != 2 || res.Messages[0].ID != "m1" || res.Messages[1].ID != "m2" {
		t.Fatalf("expected [m1, m2] with @removed skipped, got %+v", res.Messages)
	}
	if len(res.RemovedIDs) != 2 {
		t.Fatalf("expected 2 RemovedIDs, got %+v", res.RemovedIDs)
	}
	if !res.Messages[0].HasUnsubscribeHeader() || res.Messages[0].FromAddress() != "billing@vendor.com" {
		t.Fatalf("expected List-Unsubscribe header and sender address parsed on m1")
	}
	if !res.Messages[1].IsFlagged() {
		t.Fatalf("expected m2 IsFlagged() == true")
	}
	if res.DeltaLink == "" || res.SelectFingerprint == "" {
		t.Fatalf("expected DeltaLink and SelectFingerprint populated")
	}

	// 410 Gone -> ErrResyncRequired + IsNeedsResync + scrubbed error string.
	mode.Store(1)
	_, err = c.DeltaInbox(context.Background(), "u1", res.DeltaLink)
	if !errors.Is(err, ErrResyncRequired) || !IsNeedsResync(err) {
		t.Fatalf("expected ErrResyncRequired and IsNeedsResync on 410, got %v", err)
	}
	if strings.Contains(err.Error(), "user@secret.com") || strings.Contains(err.Error(), "tok123") {
		t.Fatalf("GraphError leaked sensitive OData message or delta query token: %s", err.Error())
	}

	// 400 with innerError.code == syncStateInvalid -> ErrResyncRequired.
	mode.Store(2)
	_, err = c.DeltaInbox(context.Background(), "u1", res.DeltaLink)
	if !errors.Is(err, ErrResyncRequired) || !IsNeedsResync(err) {
		t.Fatalf("expected ErrResyncRequired on syncStateInvalid innerError, got %v", err)
	}
}

func TestWalkFoldersNestedDeletedItemsParentChainAndCreateFolder(t *testing.T) {
	t.Parallel()

	var createAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/deleteditems":
			// Localized display name ("פריטים שנמחקו") resolved via well-known endpoint!
			_, _ = w.Write([]byte(`{"id":"fld-trash-root","displayName":"פריטים שנמחקו","parentFolderId":"root"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"fld-inbox","displayName":"Inbox","parentFolderId":"root","childFolderCount":1,"totalItemCount":12},
				{"id":"fld-trash-root","displayName":"פריטים שנמחקו","parentFolderId":"root","childFolderCount":1,"totalItemCount":0},
				{"id":"fld-archive","displayName":"Archive","parentFolderId":"root","childFolderCount":0,"totalItemCount":99}
			]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/fld-inbox/childFolders":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"fld-fin","displayName":"Finance","parentFolderId":"fld-inbox","childFolderCount":0,"totalItemCount":5}
			]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/fld-trash-root/childFolders":
			// Zero-item intermediate folder inside Deleted Items holding nested children!
			_, _ = w.Write([]byte(`{"value":[
				{"id":"fld-trash-l1","displayName":"2025","parentFolderId":"fld-trash-root","childFolderCount":1,"totalItemCount":0}
			]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/fld-trash-l1/childFolders":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"fld-trash-l2","displayName":"Vendors","parentFolderId":"fld-trash-l1","childFolderCount":1,"totalItemCount":3}
			]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/fld-trash-l2/childFolders":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"fld-trash-l3","displayName":"Invoices","parentFolderId":"fld-trash-l2","childFolderCount":0,"totalItemCount":7}
			]}`))

		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/users/u1/mailFolders/fld-inbox/childFolders":
			n := createAttempts.Add(1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"id":"fld-rec","displayName":"Receipts","parentFolderId":"fld-inbox"}`))
				return
			}
			http.NotFound(w, r)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	folders, err := c.WalkFolders(context.Background(), "u1")
	if err != nil {
		t.Fatalf("WalkFolders: %v", err)
	}

	byID := make(map[string]Folder, len(folders))
	for _, f := range folders {
		byID[f.ID] = f
	}

	for _, id := range []string{"fld-trash-root", "fld-trash-l1", "fld-trash-l2", "fld-trash-l3"} {
		f, ok := byID[id]
		if !ok {
			t.Fatalf("missing expected folder %s", id)
		}
		if !f.IsUnderDeletedItems {
			t.Fatalf("expected folder %s (%s) IsUnderDeletedItems=true across parent chain", id, f.Path)
		}
	}
	if byID["fld-trash-l3"].Path != "פריטים שנמחקו/2025/Vendors/Invoices" {
		t.Fatalf("unexpected nested path: %q", byID["fld-trash-l3"].Path)
	}
	for _, safeID := range []string{"fld-inbox", "fld-fin", "fld-archive"} {
		if byID[safeID].IsUnderDeletedItems {
			t.Fatalf("expected folder %s IsUnderDeletedItems=false", safeID)
		}
	}

	// CreateFolder resolves existing parent "Inbox" and creates child "Receipts" without creating a slash-named root folder.
	created, err := c.CreateFolder(context.Background(), "u1", "Inbox/Receipts")
	if err != nil {
		t.Fatalf("CreateFolder Inbox/Receipts: %v", err)
	}
	if created.ID != "fld-rec" || created.Path != "Inbox/Receipts" {
		t.Fatalf("unexpected created folder: %+v", created)
	}

	// Refuses creating folders under Deleted Items (both English name and localized root!).
	if _, err := c.CreateFolder(context.Background(), "u1", "Deleted Items/Sub"); !errors.Is(err, ErrDeletedItemsDestination) {
		t.Fatalf("expected ErrDeletedItemsDestination, got %v", err)
	}
	if _, err := c.CreateFolder(context.Background(), "u1", "פריטים שנמחקו/Sub"); !errors.Is(err, ErrDeletedItemsDestination) {
		t.Fatalf("expected ErrDeletedItemsDestination for localized Deleted Items root, got %v", err)
	}
}

func TestGetBodyPlainTextStreamingHTMLStripAndCaps(t *testing.T) {
	t.Parallel()

	// Build a multi-byte UTF-8 body exceeding 4,000 runes with <head>, <style>, <script>, comments, and malformed tag nesting.
	repeated := strings.Repeat("שלום🚀", 1000) // 5,000 runes (each rune is 2-4 UTF-8 bytes)
	htmlContent := `<!DOCTYPE html><html>
		<head><title>Hidden Title</title><style>.x{display:none;} /* noise */</style><script>window.alert("PROMPT_INJECT_1");</script></head>
		<body>
			<!--[if mso]><style>PROMPT_INJECT_2</style><![endif]-->
			<style></head>PROMPT_INJECT_3</style>
			<script></div>PROMPT_INJECT_4</script>
			<div>Order &amp; Receipt</div>
			<table><tr><td>Amount:</td><td>$99.00</td></tr></table>
			<p>` + repeated + `</p>
		</body></html>`

	// Also build an oversized >2.5 MiB Graph JSON body to prove io.LimitReader(2<<20) truncates safely and still extracts text.
	hugePadding := strings.Repeat("<span>A</span>", 200_000) // ~2.8 MB of HTML

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1.0/users/u1/messages/msg-html":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-html",
				"body": map[string]string{
					"contentType": "html",
					"content":     htmlContent,
				},
			})
		case "/v1.0/users/u1/messages/msg-huge":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-huge",
				"body": map[string]string{
					"contentType": "html",
					"content":     "<head><style>" + strings.Repeat("b{color:red}", 40_000) + "</style></head><body>VisibleStart " + hugePadding + "</body>",
				},
			})
		case "/v1.0/users/u1/messages/msg-text":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-text",
				"body": map[string]string{
					"contentType": "text",
					"content":     "Plain reply from <alice@example.com> " + strings.Repeat("ב", 4500),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)

	gotHTML, err := c.GetBodyPlainText(context.Background(), "u1", "msg-html")
	if err != nil {
		t.Fatalf("GetBodyPlainText html: %v", err)
	}
	for _, forbidden := range []string{"Hidden Title", "PROMPT_INJECT_1", "PROMPT_INJECT_2", "PROMPT_INJECT_3", "PROMPT_INJECT_4", "display:none"} {
		if strings.Contains(gotHTML, forbidden) {
			t.Fatalf("stripped HTML leaked %q in output", forbidden)
		}
	}
	if !strings.HasPrefix(gotHTML, "Order & Receipt\nAmount: $99.00\nשלום🚀") {
		t.Fatalf("unexpected extracted prefix: %q", gotHTML[:min(len(gotHTML), 80)])
	}
	if !utf8.ValidString(gotHTML) {
		t.Fatalf("output contains invalid split UTF-8 rune")
	}
	if rc := utf8.RuneCountInString(gotHTML); rc != MaxBodyRunes {
		t.Fatalf("expected exact %d runes cap, got %d", MaxBodyRunes, rc)
	}

	gotHuge, err := c.GetBodyPlainText(context.Background(), "u1", "msg-huge")
	if err != nil {
		t.Fatalf("GetBodyPlainText >2MiB huge: %v", err)
	}
	if !strings.HasPrefix(gotHuge, "VisibleStart ") || utf8.RuneCountInString(gotHuge) != MaxBodyRunes {
		t.Fatalf("unexpected >2MiB extracted result: len_runes=%d prefix=%q", utf8.RuneCountInString(gotHuge), gotHuge[:min(len(gotHuge), 40)])
	}

	gotText, err := c.GetBodyPlainText(context.Background(), "u1", "msg-text")
	if err != nil {
		t.Fatalf("GetBodyPlainText text: %v", err)
	}
	if !strings.Contains(gotText, "<alice@example.com>") {
		t.Fatalf("plain-text mode stripped angle-bracket email address: %q", gotText[:40])
	}
	if rc := utf8.RuneCountInString(gotText); rc != MaxBodyRunes {
		t.Fatalf("expected %d runes cap on plain text, got %d", MaxBodyRunes, rc)
	}
}

func TestEdgeCasesSalvage409AndExpiredCert(t *testing.T) {
	t.Parallel()

	// 1. Expired certificate alert & Token() refusal.
	fixedNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	expCert, expKey := generateTestCertPEM(t, "expired", fixedNow.Add(-10*24*time.Hour), fixedNow.Add(-2*24*time.Hour))
	expAuth, err := NewCertAuthenticator(CertAuthConfig{
		TenantID:                 "00000000-0000-0000-0000-000000000001",
		ClientID:                 "00000000-0000-0000-0000-000000000002",
		CurrentCertPEM:           expCert,
		CurrentKeyPEM:            expKey,
		DisableInstanceDiscovery: true,
		Now:                      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewCertAuthenticator expired: %v", err)
	}
	if days, lvl := expAuth.CertExpiryAlert(); days >= 0 || lvl != CertAlertExpired {
		t.Fatalf("expected negative days and CertAlertExpired, got %d / %s", days, lvl)
	}
	if _, err := expAuth.Token(context.Background()); err == nil {
		t.Fatalf("expected error acquiring token with expired certificate")
	}
	if _, ok := expAuth.NextCertExpiryDays(); ok {
		t.Fatalf("expected NextCertExpiryDays ok=false when no next cert configured")
	}

	// 2. Truncated JSON salvage with escape sequences (\n, \", surrogate pair \uD83D\uDE80).
	rawPrefix := []byte(`{"id":"m","body":{"contentType":"html","content":"<p>Line1\n\"Quoted\" \uD83D\uDE80</p>`)
	ct, salvaged, ok := salvageTruncatedBodyJSON(rawPrefix)
	if !ok || ct != "html" {
		t.Fatalf("expected salvageTruncatedBodyJSON success, got ok=%v ct=%q", ok, ct)
	}
	plain := ExtractPlainTextFromHTML(strings.NewReader(salvaged), MaxBodyRunes)
	if plain != "Line1\n\"Quoted\" 🚀" {
		t.Fatalf("unexpected salvaged plain text: %q", plain)
	}

	// 3. Flat out-of-order parent-chain propagation for Deleted Items + CreateFolder 409 race recovery + ListSubscriptions nextLink.
	var createCalls atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1.0/users/u1/mailFolders/deleteditems":
			_, _ = w.Write([]byte(`{"id":"f-del","displayName":"Deleted Items","parentFolderId":"root"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders":
			if createCalls.Load() == 0 {
				_, _ = w.Write([]byte(`{"value":[
					{"id":"f-grandchild","displayName":"GrandChild","parentFolderId":"f-child"},
					{"id":"f-child","displayName":"Child","parentFolderId":"f-del"},
					{"id":"f-del","displayName":"Deleted Items","parentFolderId":"root"}
				]}`))
				return
			}
			_, _ = w.Write([]byte(`{"value":[{"id":"f-projects","displayName":"Projects","parentFolderId":"root"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/users/u1/mailFolders":
			createCalls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorFolderExists"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/subscriptions":
			if r.URL.Query().Get("page") == "" {
				_, _ = fmt.Fprintf(w, `{"value":[{"id":"s1"}],"@odata.nextLink":%q}`, srvURL+"/v1.0/subscriptions?page=2")
				return
			}
			_, _ = w.Write([]byte(`{"value":[{"id":"s2"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := newTestClient(t, srv, nil)
	folders, err := c.WalkFolders(context.Background(), "u1")
	if err != nil {
		t.Fatalf("WalkFolders flat chain: %v", err)
	}
	for _, f := range folders {
		if !f.IsUnderDeletedItems {
			t.Fatalf("expected out-of-order descendant %s (%s) IsUnderDeletedItems=true", f.ID, f.Path)
		}
	}

	adopted, err := c.CreateFolder(context.Background(), "u1", "Projects")
	if err != nil || adopted.ID != "f-projects" {
		t.Fatalf("expected 409 ErrorFolderExists to adopt existing folder, got %+v err=%v", adopted, err)
	}

	subs, err := c.ListSubscriptions(context.Background())
	if err != nil || len(subs) != 2 {
		t.Fatalf("expected 2 paginated subscriptions, got %+v err=%v", subs, err)
	}
}

func TestMovePatchAndFindByInternetMessageID(t *testing.T) {
	t.Parallel()

	var lastPatchBody patchMessageWirePayload
	var observedRawQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/users/u1/messages/orig-imm-id/move":
			var body struct {
				DestinationID string `json:"destinationId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.DestinationID == "stale-folder" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"ErrorFolderNotFound","message":"Target folder deleted"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"new-archive-imm-id","parentFolderId":"archive"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/messages/new-archive-imm-id":
			_, _ = w.Write([]byte(`{"id":"new-archive-imm-id","categories":["VIP","Customer"]}`))

		case r.Method == http.MethodPatch && r.URL.Path == "/v1.0/users/u1/messages/new-archive-imm-id":
			if err := json.NewDecoder(r.Body).Decode(&lastPatchBody); err != nil {
				t.Errorf("decode patch body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"new-archive-imm-id"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/messages":
			observedRawQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"value":[{"id":"new-archive-imm-id","parentFolderId":"archive","internetMessageId":"<o'brien@example.com>"}]}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	ctx := context.Background()

	// MoveMessage returns the new ID and WebLink from Graph move response.
	moved, err := c.MoveMessage(ctx, "u1", "orig-imm-id", "archive")
	if err != nil {
		t.Fatalf("MoveMessage: %v", err)
	}
	if moved.ID != "new-archive-imm-id" {
		t.Fatalf("expected new-archive-imm-id, got %q", moved.ID)
	}
	newID := moved.ID

	// MoveMessage to deleted destination folder classifies as IsStaleDestination (and NOT IsNotFound!).
	_, err = c.MoveMessage(ctx, "u1", "orig-imm-id", "stale-folder")
	if !IsStaleDestination(err) || IsNotFound(err) {
		t.Fatalf("expected IsStaleDestination=true and IsNotFound=false, got err=%v", err)
	}

	// PatchMessage fetches and preserves existing categories ("VIP", "Customer") while deduplicating case-insensitively.
	markRead := true
	err = c.PatchMessage(ctx, "u1", newID, MessagePatch{
		IsRead:        &markRead,
		AddCategories: []string{"vip", "Paid", "Triage:Processed"},
	})
	if err != nil {
		t.Fatalf("PatchMessage add: %v", err)
	}
	if lastPatchBody.Categories == nil || strings.Join(*lastPatchBody.Categories, ",") != "VIP,Customer,Paid,Triage:Processed" {
		t.Fatalf("unexpected merged categories: %+v", lastPatchBody.Categories)
	}

	// Bulk Undo removing all categories must serialize an explicit empty JSON array ("categories": []), not omit it.
	err = c.PatchMessage(ctx, "u1", newID, MessagePatch{
		ExistingCategories: []string{"Paid"},
		RemoveCategories:   []string{"Paid"},
	})
	if err != nil {
		t.Fatalf("PatchMessage clear: %v", err)
	}
	if lastPatchBody.Categories == nil || len(*lastPatchBody.Categories) != 0 {
		t.Fatalf("expected explicit empty categories slice, got %+v", lastPatchBody.Categories)
	}

	// FindByInternetMessageID escapes OData single quotes and encodes spaces as %20 with zero literal spaces.
	matches, err := c.FindByInternetMessageID(ctx, "u1", "<o'brien@example.com>")
	if err != nil {
		t.Fatalf("FindByInternetMessageID: %v", err)
	}
	if len(matches) != 1 || matches[0].ID != "new-archive-imm-id" {
		t.Fatalf("unexpected matches: %+v", matches)
	}
	if strings.Contains(observedRawQuery, " ") || strings.Contains(observedRawQuery, "+") {
		t.Fatalf("raw query contained literal space or '+': %s", observedRawQuery)
	}
	if !strings.Contains(observedRawQuery, "o%27%27brien") {
		t.Fatalf("expected doubled single-quote OData escaping in raw query: %s", observedRawQuery)
	}
}

func TestRBACCanaryCheck(t *testing.T) {
	t.Parallel()

	responses := map[string]struct {
		status int
		body   string
	}{}
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1.0/users/"), "/")
		upn := parts[0]
		mu.Lock()
		cfg, ok := responses[upn]
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorItemNotFound"}}`))
			return
		}
		w.WriteHeader(cfg.status)
		_, _ = w.Write([]byte(cfg.body))
	}))
	defer srv.Close()

	c := newTestClient(t, srv, func(cfg *ClientConfig) {
		cfg.MaxAttempts = 2
	})
	ctx := context.Background()

	// Fewer than 2 distinct canary mailboxes must fail closed.
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed for 1 canary, got %v", err)
	}
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "CANARY1@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed for duplicate canary UPNs, got %v", err)
	}

	// Exact 403 ErrorAccessDenied + 403 ErrorAccessDenied -> PASS.
	mu.Lock()
	responses["canary1@example.com"] = struct {
		status int
		body   string
	}{http.StatusForbidden, `{"error":{"code":"ErrorAccessDenied","message":"Access is denied."}}`}
	responses["canary2@example.com"] = struct {
		status int
		body   string
	}{http.StatusForbidden, `{"error":{"code":"ErrorAccessDenied","message":"Access is denied."}}`}
	mu.Unlock()

	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); err != nil {
		t.Fatalf("expected 403+403 ErrorAccessDenied to pass, got %v", err)
	}

	// 403 + 200 -> fatal ErrCanaryFailed.
	mu.Lock()
	responses["canary2@example.com"] = struct {
		status int
		body   string
	}{http.StatusOK, `{"value":[{"id":"breach-msg"}]}`}
	mu.Unlock()
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed on 200 breach, got %v", err)
	}

	// 403 + 404 -> fatal ErrCanaryFailed.
	mu.Lock()
	responses["canary2@example.com"] = struct {
		status int
		body   string
	}{http.StatusNotFound, `{"error":{"code":"ErrorItemNotFound","message":"Not found"}}`}
	mu.Unlock()
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed on 404 broken canary, got %v", err)
	}

	// 403 with wrong OData error code (not ErrorAccessDenied) -> fatal ErrCanaryFailed.
	mu.Lock()
	responses["canary2@example.com"] = struct {
		status int
		body   string
	}{http.StatusForbidden, `{"error":{"code":"Authorization_RequestDenied"}}`}
	mu.Unlock()
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed on non-ErrorAccessDenied 403, got %v", err)
	}

	// 503 on canary 1 + 200 breach on canary 2 -> fatal ErrCanaryFailed must take precedence over transient!
	mu.Lock()
	responses["canary1@example.com"] = struct {
		status int
		body   string
	}{http.StatusServiceUnavailable, `{"error":{"code":"ErrorServerBusy"}}`}
	responses["canary2@example.com"] = struct {
		status int
		body   string
	}{http.StatusOK, `{"value":[]}`}
	mu.Unlock()
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed to beat ErrCanaryTransient when canary2 returns 200, got %v", err)
	}

	// 503 + 403 ErrorAccessDenied -> ErrCanaryTransient.
	mu.Lock()
	responses["canary2@example.com"] = struct {
		status int
		body   string
	}{http.StatusForbidden, `{"error":{"code":"ErrorAccessDenied"}}`}
	mu.Unlock()
	if err := c.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); !errors.Is(err, ErrCanaryTransient) {
		t.Fatalf("expected ErrCanaryTransient on 503+403, got %v", err)
	}
}

func TestRetryAfter429And5xxAndConcurrencySemaphores(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	var attempts atomic.Int32
	var sleepsMu sync.Mutex
	var recordedSleeps []time.Duration

	var activeGlobal atomic.Int32
	var maxGlobal atomic.Int32
	var mbMu sync.Mutex
	activePerMB := map[string]int{}
	maxPerMB := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1.0/users/retry-user/checkMemberGroups" {
			n := attempts.Add(1)
			switch n {
			case 1:
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":"ApplicationThrottled"}}`))
				return
			case 2:
				w.Header().Set("Retry-After", fixedNow.Add(4*time.Second).UTC().Format(http.TimeFormat))
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":"ApplicationThrottled"}}`))
				return
			case 3, 4, 5:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"UnknownError"}}`))
				return
			default:
				var body struct {
					GroupIDs []string `json:"groupIds"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if len(body.GroupIDs) != 1 || body.GroupIDs[0] != "grp-1" {
					t.Errorf("POST body lost across retries: %+v", body)
				}
				_, _ = w.Write([]byte(`{"value":["grp-1"]}`))
				return
			}
		}

		if strings.HasPrefix(r.URL.Path, "/v1.0/users/exhaust-user") {
			attempts.Add(1)
			w.Header().Set("request-id", "req-503")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"ServiceUnavailable"}}`))
			return
		}

		// Semaphore concurrency probe endpoint.
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1.0/users/"), "/")
		mb := parts[0]

		g := activeGlobal.Add(1)
		for {
			cur := maxGlobal.Load()
			if g <= cur || maxGlobal.CompareAndSwap(cur, g) {
				break
			}
		}
		mbMu.Lock()
		activePerMB[mb]++
		if activePerMB[mb] > maxPerMB[mb] {
			maxPerMB[mb] = activePerMB[mb]
		}
		mbMu.Unlock()

		time.Sleep(12 * time.Millisecond)

		mbMu.Lock()
		activePerMB[mb]--
		mbMu.Unlock()
		activeGlobal.Add(-1)

		_, _ = fmt.Fprintf(w, `{"id":%q,"userPrincipalName":%q,"accountEnabled":true}`, mb, mb+"@example.com")
	}))
	defer srv.Close()

	c := newTestClient(t, srv, func(cfg *ClientConfig) {
		cfg.Now = func() time.Time { return fixedNow }
		cfg.BaseRetryDelay = 10 * time.Millisecond
		cfg.MaxRetryDelay = 10 * time.Second
		cfg.Sleep = func(_ context.Context, d time.Duration) error {
			sleepsMu.Lock()
			recordedSleeps = append(recordedSleeps, d)
			sleepsMu.Unlock()
			return nil
		}
	})

	// 5 failures (429 seconds, 429 HTTP-date, 3x 503) followed by 6th attempt success.
	ok, err := c.CheckGroupMember(context.Background(), "retry-user", "grp-1")
	if err != nil || !ok {
		t.Fatalf("expected 6th attempt to succeed, got ok=%v err=%v", ok, err)
	}
	if attempts.Load() != 6 {
		t.Fatalf("expected 6 total attempts, got %d", attempts.Load())
	}
	sleepsMu.Lock()
	if len(recordedSleeps) != 5 || recordedSleeps[0] < 3*time.Second || recordedSleeps[1] < 4*time.Second {
		t.Fatalf("expected Retry-After seconds (>=3s) and HTTP-date (>=4s) honored, got %v", recordedSleeps)
	}
	sleepsMu.Unlock()

	// Exhausting all 6 attempts returns *GraphError.
	attempts.Store(0)
	_, err = c.ResolveUser(context.Background(), "exhaust-user")
	var ge *GraphError
	if !errors.As(err, &ge) || ge.Status != http.StatusServiceUnavailable || ge.RequestID != "req-503" {
		t.Fatalf("expected 503 GraphError after 6 attempts, got %v", err)
	}
	if attempts.Load() != DefaultMaxAttempts {
		t.Fatalf("expected %d attempts on exhaustion, got %d", DefaultMaxAttempts, attempts.Load())
	}

	// Concurrency test: 30 goroutines across 5 mailboxes -> global <= 8 and per-mailbox <= 2.
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		mb := fmt.Sprintf("mb-%d", i%5)
		wg.Add(1)
		go func(mailbox string) {
			defer wg.Done()
			if _, err := c.ResolveUser(context.Background(), mailbox); err != nil {
				t.Errorf("concurrent ResolveUser(%s): %v", mailbox, err)
			}
		}(mb)
	}
	wg.Wait()

	if gotGlobal := maxGlobal.Load(); gotGlobal > DefaultGlobalConcurrency {
		t.Fatalf("global semaphore exceeded %d: got %d", DefaultGlobalConcurrency, gotGlobal)
	}
	mbMu.Lock()
	for mb, peak := range maxPerMB {
		if peak > DefaultPerMailboxConcurrency {
			t.Fatalf("per-mailbox semaphore for %s exceeded %d: got %d", mb, DefaultPerMailboxConcurrency, peak)
		}
	}
	mbMu.Unlock()
}

func TestCanaryTopCodeAndOpaqueTokenRejection(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		// Top-level code is BadRequest while innerError.code is ErrorAccessDenied:
		// TopCode must stay BadRequest and RBACCanaryCheck must fail closed.
		_, _ = w.Write([]byte(`{"error":{"code":"BadRequest","innerError":{"code":"ErrorAccessDenied"}}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	if err := c.RBACCanaryCheck(context.Background(), []string{"c1@example.com", "c2@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed when top-level code is BadRequest, got %v", err)
	}

	// Non-JWT / unparseable tokens must never silently bypass VerifyNoEntraMailRoles.
	for _, badTok := range []string{"opaque-not-a-jwt", "hdr.not_base64!@#$.sig"} {
		badClient := newTestClient(t, srv, func(cfg *ClientConfig) {
			cfg.TokenSource = TokenFunc(func(context.Context) (string, error) { return badTok, nil })
		})
		if err := badClient.RBACCanaryCheck(context.Background(), []string{"c1@example.com", "c2@example.com"}); !errors.Is(err, ErrCanaryFailed) {
			t.Fatalf("expected ErrCanaryFailed for unparseable token %q, got %v", badTok, err)
		}
	}
}

func TestMoveMessageNoAmbiguousRetry(t *testing.T) {
	t.Parallel()

	t.Run("committed move before connection drop returns ErrAmbiguousOutcome without retry", func(t *testing.T) {
		var moveHits atomic.Int32
		var committed atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			moveHits.Add(1)
			committed.Store(true) // move happened server-side before socket dropped
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		_, err := c.MoveMessage(context.Background(), "u1", "msg-1", "archive")
		if !errors.Is(err, ErrAmbiguousOutcome) {
			t.Fatalf("expected ErrAmbiguousOutcome, got %v", err)
		}
		if !committed.Load() {
			t.Fatal("expected server move to have committed")
		}
		if moveHits.Load() != 1 {
			t.Fatalf("expected exactly 1 HTTP attempt on ambiguous drop, got %d", moveHits.Load())
		}
	})

	t.Run("503 on move returns ErrAmbiguousOutcome without retry", func(t *testing.T) {
		var moveHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			moveHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorServerBusy"}}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		_, err := c.MoveMessage(context.Background(), "u1", "msg-1", "archive")
		if !errors.Is(err, ErrAmbiguousOutcome) {
			t.Fatalf("expected ErrAmbiguousOutcome on 503, got %v", err)
		}
		if moveHits.Load() != 1 {
			t.Fatalf("expected 1 attempt on 503 move, got %d", moveHits.Load())
		}
	})

	t.Run("429 before execution retries and succeeds", func(t *testing.T) {
		var moveHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if moveHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":"ApplicationThrottled"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"moved-after-429"}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		moved, err := c.MoveMessage(context.Background(), "u1", "msg-1", "archive")
		if err != nil || moved.ID != "moved-after-429" {
			t.Fatalf("expected 429 retry to succeed, got moved=%+v err=%v", moved, err)
		}
		if moveHits.Load() != 2 {
			t.Fatalf("expected 2 attempts for 429 recovery, got %d", moveHits.Load())
		}
	})
}

func TestCreateFolderValidatesFullPathBeforeGraphCalls(t *testing.T) {
	t.Parallel()

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)

	tooDeep := make([]string, ir.MaxFolderDepth+1)
	for i := range tooDeep {
		tooDeep[i] = "sub"
	}
	for _, invalid := range []string{
		strings.Join(tooDeep, "/"),
		"Receipts/../Secret",
		"Receipts//Sub",
		"",
	} {
		if _, err := c.CreateFolder(context.Background(), "u1", invalid); err == nil {
			t.Fatalf("expected CreateFolder(%q) to fail validation", invalid)
		}
	}
	if httpHits.Load() != 0 {
		t.Fatalf("expected 0 Graph HTTP calls on invalid folder path, got %d", httpHits.Load())
	}
}

func TestListGALUsersAndGroupsPagination(t *testing.T) {
	t.Parallel()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1.0/users" && r.URL.Query().Get("page") == "":
			if sel := r.URL.Query().Get("$select"); !strings.Contains(sel, "jobTitle") || !strings.Contains(sel, "country") {
				t.Fatalf("expected jobTitle and country in $select, got %q", sel)
			}
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"u1","displayName":"Maya","mail":"Maya@example.com","department":"Software Engineering","jobTitle":"Eng","country":"United States"}],"@odata.nextLink":%q}`, srvURL+"/v1.0/users?page=2")
		case r.URL.Path == "/v1.0/users" && r.URL.Query().Get("page") == "2":
			_, _ = w.Write([]byte(`{"value":[{"id":"u2","displayName":"Jordan","userPrincipalName":"jvance@example.com","department":"Leadership","jobTitle":"CEO","country":"Israel"}]}`))
		case r.URL.Path == "/v1.0/groups":
			_, _ = w.Write([]byte(`{"value":[{"id":"grp-1","displayName":"Software Team","mail":"sw@example.com"}]}`))
		case r.URL.Path == "/v1.0/groups/grp-1/members" && r.URL.Query().Get("page") == "":
			_, _ = fmt.Fprintf(w, `{"value":[{"mail":"Maya@example.com"}],"@odata.nextLink":%q}`, srvURL+"/v1.0/groups/grp-1/members?page=2")
		case r.URL.Path == "/v1.0/groups/grp-1/members" && r.URL.Query().Get("page") == "2":
			_, _ = w.Write([]byte(`{"value":[{"userPrincipalName":"liam@example.com"},{"mail":"maya@example.com"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := newTestClient(t, srv, nil)
	users, err := c.ListGALUsers(context.Background())
	if err != nil {
		t.Fatalf("ListGALUsers: %v", err)
	}
	if len(users) != 2 || users[0].Email != "maya@example.com" || users[0].JobTitle != "Eng" || users[0].Country != "United States" || users[1].Email != "jvance@example.com" || users[1].Country != "Israel" {
		t.Fatalf("unexpected GAL users: %+v", users)
	}

	groups, members, err := c.ListGALGroupsWithMembers(context.Background())
	if err != nil {
		t.Fatalf("ListGALGroupsWithMembers: %v", err)
	}
	if len(groups) != 1 || len(members["grp-1"]) != 2 {
		t.Fatalf("unexpected GAL groups/members: groups=%+v members=%+v", groups, members)
	}
}

func TestDeltaSelectFingerprintUnchanged(t *testing.T) {
	t.Parallel()

	const wantFields = "id,parentFolderId,internetMessageId,conversationId,subject,from,sender,toRecipients,ccRecipients,receivedDateTime,isRead,isDraft,hasAttachments,flag,categories,bodyPreview,internetMessageHeaders"
	const wantFingerprint = "928b88fb6f3e6eef"

	if DeltaSelectFields != wantFields {
		t.Fatalf("DeltaSelectFields changed (causes delta resync storm):\n got: %q\nwant: %q", DeltaSelectFields, wantFields)
	}
	if strings.Contains(strings.ToLower(DeltaSelectFields), "weblink") {
		t.Fatalf("DeltaSelectFields must not include webLink: %q", DeltaSelectFields)
	}
	if got := DeltaSelectFingerprint(); got != wantFingerprint {
		t.Fatalf("DeltaSelectFingerprint() = %q, want %q", got, wantFingerprint)
	}
}

func TestMoveMessageParsesIDAndWebLink(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Prefer") != ImmutableIDPreferHeader {
			t.Errorf("missing Prefer header: got %q", r.Header.Get("Prefer"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1.0/users/u1/messages/m-with-link/move":
			_, _ = w.Write([]byte(`{"id":" moved-1 ","webLink":" https://outlook.office.com/mail/id/moved-1 "}`))
		case "/v1.0/users/u1/messages/m-no-link/move":
			_, _ = w.Write([]byte(`{"id":"moved-2"}`))
		case "/v1.0/users/u1/messages/m-no-id/move":
			_, _ = w.Write([]byte(`{"id":"   ","webLink":"https://outlook.office.com/mail/id/x"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	ctx := context.Background()

	t.Run("parses_and_trims_id_and_web_link", func(t *testing.T) {
		res, err := c.MoveMessage(ctx, "u1", "m-with-link", "fld-dest")
		if err != nil {
			t.Fatalf("MoveMessage: %v", err)
		}
		want := MoveResult{ID: "moved-1", WebLink: "https://outlook.office.com/mail/id/moved-1"}
		if res != want {
			t.Fatalf("MoveMessage = %+v, want %+v", res, want)
		}
	})

	t.Run("allows_empty_web_link", func(t *testing.T) {
		res, err := c.MoveMessage(ctx, "u1", "m-no-link", "fld-dest")
		if err != nil {
			t.Fatalf("MoveMessage: %v", err)
		}
		want := MoveResult{ID: "moved-2", WebLink: ""}
		if res != want {
			t.Fatalf("MoveMessage = %+v, want %+v", res, want)
		}
	})

	t.Run("errors_when_id_missing", func(t *testing.T) {
		if _, err := c.MoveMessage(ctx, "u1", "m-no-id", "fld-dest"); err == nil {
			t.Fatal("expected error when MoveMessage response has empty id")
		}
	})
}

func TestGetWebLink(t *testing.T) {
	t.Parallel()

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.Header.Get("Prefer") != ImmutableIDPreferHeader {
			t.Errorf("expected Prefer=%q, got %q", ImmutableIDPreferHeader, r.Header.Get("Prefer"))
		}
		if gotSelect := r.URL.Query().Get("$select"); gotSelect != "id,webLink" {
			t.Errorf("expected $select=id,webLink, got %q (raw=%q)", gotSelect, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1.0/users/u1/messages/m-ok":
			_, _ = w.Write([]byte(`{"id":"m-ok","webLink":"  https://outlook.office.com/mail/id/m-ok  "}`))
		case "/v1.0/users/u1/messages/m-empty":
			_, _ = w.Write([]byte(`{"id":"m-empty"}`))
		case "/v1.0/users/u1/messages/m-missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorItemNotFound","message":"Not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	ctx := context.Background()

	t.Run("fetches_and_trims_web_link", func(t *testing.T) {
		got, err := c.GetWebLink(ctx, "u1", "m-ok")
		if err != nil {
			t.Fatalf("GetWebLink: %v", err)
		}
		if want := "https://outlook.office.com/mail/id/m-ok"; got != want {
			t.Fatalf("GetWebLink = %q, want %q", got, want)
		}
	})

	t.Run("allows_empty_web_link", func(t *testing.T) {
		got, err := c.GetWebLink(ctx, "u1", "m-empty")
		if err != nil {
			t.Fatalf("GetWebLink empty: %v", err)
		}
		if got != "" {
			t.Fatalf("GetWebLink = %q, want empty", got)
		}
	})

	t.Run("not_found_returns_graph_not_found", func(t *testing.T) {
		_, err := c.GetWebLink(ctx, "u1", "m-missing")
		if !IsNotFound(err) {
			t.Fatalf("expected IsNotFound(err)=true, got %v", err)
		}
	})

	t.Run("rejects_invalid_identifiers_without_http", func(t *testing.T) {
		before := httpHits.Load()
		if _, err := c.GetWebLink(ctx, "", "m-ok"); err == nil {
			t.Fatal("expected error for empty mailboxID")
		}
		if _, err := c.GetWebLink(ctx, "u1", ""); err == nil {
			t.Fatal("expected error for empty messageID")
		}
		if _, err := c.GetWebLink(ctx, "u1/evil", "m-ok"); err == nil {
			t.Fatal("expected error for path-traversal mailboxID")
		}
		if httpHits.Load() != before {
			t.Fatalf("expected 0 HTTP calls for invalid identifiers, got %d", httpHits.Load()-before)
		}
	})
}

func TestCanaryClassifiesMalformedTokenAndMalformedHTTP200AsFatal(t *testing.T) {
	t.Parallel()

	t.Run("malformed_token_error_from_source_is_fatal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected HTTP call %s %s when token verification failed", r.Method, r.URL.Path)
		}))
		defer srv.Close()

		c := newTestClient(t, srv, func(cfg *ClientConfig) {
			cfg.TokenSource = TokenFunc(func(context.Context) (string, error) {
				// Simulates CertAuthenticator.Token returning VerifyNoEntraMailRoles failure.
				return "", VerifyNoEntraMailRoles("not-a-jwt")
			})
		})
		err := c.RBACCanaryCheck(context.Background(), []string{"c1@example.com", "c2@example.com"})
		if !errors.Is(err, ErrCanaryFailed) {
			t.Fatalf("expected ErrCanaryFailed for malformed token error, got %v", err)
		}
		if errors.Is(err, ErrCanaryTransient) {
			t.Fatalf("malformed token error must not collapse to ErrCanaryTransient: %v", err)
		}
	})

	malformed200Bodies := []struct {
		name string
		body string
	}{
		{name: "invalid_json", body: `{{{not-json`},
		{name: "wrong_json_shape", body: `{"value":"not-an-array"}`},
		{name: "html_body", body: `<html><body>200 OK</body></html>`},
		{name: "empty_body", body: ``},
	}

	for _, tc := range malformed200Bodies {
		t.Run("http_200_"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "c1@example.com") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"ErrorAccessDenied"}}`))
			}))
			defer srv.Close()

			c := newTestClient(t, srv, nil)
			err := c.RBACCanaryCheck(context.Background(), []string{"c1@example.com", "c2@example.com"})
			if !errors.Is(err, ErrCanaryFailed) {
				t.Fatalf("expected ErrCanaryFailed for malformed HTTP 200 (%s), got %v", tc.name, err)
			}
			if errors.Is(err, ErrCanaryTransient) {
				t.Fatalf("malformed HTTP 200 (%s) must not collapse to ErrCanaryTransient: %v", tc.name, err)
			}
		})
	}
}

func TestMoveMessagePreservesAmbiguousOutcomeOnPostDispatchContextCancel(t *testing.T) {
	t.Parallel()

	t.Run("cancel_in_flight_after_dispatch", func(t *testing.T) {
		dispatched := make(chan struct{})
		releaseSrv := make(chan struct{})
		var hits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			close(dispatched)
			select {
			case <-releaseSrv:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(releaseSrv)
			srv.Close()
		}()

		c := newTestClient(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-dispatched
			cancel()
		}()

		_, err := c.MoveMessage(ctx, "u1", "msg-1", "fld-dest")
		if !errors.Is(err, ErrAmbiguousOutcome) {
			t.Fatalf("expected ErrAmbiguousOutcome on post-dispatch cancel, got %v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled preserved alongside ErrAmbiguousOutcome, got %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected exactly 1 move attempt (no retry), got %d", hits.Load())
		}
	})

	t.Run("cancel_before_dispatch_does_not_mark_ambiguous", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := c.MoveMessage(ctx, "u1", "msg-1", "fld-dest")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if errors.Is(err, ErrAmbiguousOutcome) {
			t.Fatalf("pre-dispatch cancel must not return ErrAmbiguousOutcome: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP hits on pre-canceled ctx, got %d", hits.Load())
		}
	})
}

func TestRetryAfterHonoredUpToCeilingAndGuardedAgainstOverflow(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			// Exceeds MaxRetryDelay (5s) but is below DefaultMaxRetryAfter (5m): must honor >=45s.
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"ApplicationThrottled"}}`))
		case 2:
			// Huge integer that would overflow time.Duration if multiplied naively: must clamp to DefaultMaxRetryAfter.
			w.Header().Set("Retry-After", "10000000000")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"ApplicationThrottled"}}`))
		case 3:
			// No Retry-After: exponential backoff remains capped at MaxRetryDelay (5s).
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"ServiceUnavailable"}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"u1","userPrincipalName":"u1@example.com","accountEnabled":true}`))
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, func(cfg *ClientConfig) {
		cfg.Now = func() time.Time { return fixedNow }
		cfg.BaseRetryDelay = 100 * time.Millisecond
		cfg.MaxRetryDelay = 5 * time.Second
		cfg.Sleep = func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}
	})

	if _, err := c.ResolveUser(context.Background(), "u1"); err != nil {
		t.Fatalf("ResolveUser: %v", err)
	}
	if len(sleeps) != 3 {
		t.Fatalf("expected 3 retry sleeps, got %v", sleeps)
	}
	if sleeps[0] < 45*time.Second || sleeps[0] > 46*time.Second {
		t.Fatalf("expected Retry-After=45 honored without truncating to MaxRetryDelay(5s), got %v", sleeps[0])
	}
	if sleeps[1] != DefaultMaxRetryAfter {
		t.Fatalf("expected overflowing Retry-After clamped to DefaultMaxRetryAfter (%v), got %v", DefaultMaxRetryAfter, sleeps[1])
	}
	if sleeps[2] <= 0 || sleeps[2] > 5*time.Second {
		t.Fatalf("expected plain 503 backoff bounded by MaxRetryDelay(5s), got %v", sleeps[2])
	}
}

func TestFoldersFailClosedOnDeletedItemsAndInboxLookupErrors(t *testing.T) {
	t.Parallel()

	t.Run("deleted_items_404_blocks_localized_trash_destination", func(t *testing.T) {
		var postCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/deleteditems":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"ErrorItemNotFound"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders":
				_, _ = w.Write([]byte(`{"value":[{"id":"fld-trash-de","displayName":"Gelöschte Elemente","parentFolderId":"root"}]}`))
			case r.Method == http.MethodPost:
				postCalls.Add(1)
				_, _ = w.Write([]byte(`{"id":"fld-bad","displayName":"Sub"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		if _, err := c.WalkFolders(context.Background(), "u1"); err == nil {
			t.Fatal("expected WalkFolders to fail closed when deleteditems lookup returns 404")
		}
		if _, err := c.CreateFolder(context.Background(), "u1", "Gelöschte Elemente/Sub"); err == nil {
			t.Fatal("expected CreateFolder to fail closed when deleteditems lookup returns 404")
		}
		if postCalls.Load() != 0 {
			t.Fatalf("expected 0 folder POST calls when deleteditems lookup fails, got %d", postCalls.Load())
		}
	})

	t.Run("inbox_lookup_error_never_creates_ordinary_inbox_folder", func(t *testing.T) {
		var postCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/deleteditems":
				_, _ = w.Write([]byte(`{"id":"fld-del","displayName":"Gelöschte Elemente","parentFolderId":"root"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders":
				// Localized Inbox displayName ("Posteingang") does not match "Inbox" by displayName.
				_, _ = w.Write([]byte(`{"value":[{"id":"fld-posteingang","displayName":"Posteingang","parentFolderId":"root"}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1.0/users/u1/mailFolders/inbox":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"ErrorInternalServerError"}}`))
			case r.Method == http.MethodPost:
				postCalls.Add(1)
				_, _ = w.Write([]byte(`{"id":"fld-fake-inbox","displayName":"Inbox"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv, func(cfg *ClientConfig) {
			cfg.MaxAttempts = 1
		})
		if _, err := c.CreateFolder(context.Background(), "u1", "Inbox/Projects"); err == nil {
			t.Fatal("expected CreateFolder(Inbox/Projects) to fail when well-known Inbox lookup errors")
		}
		if postCalls.Load() != 0 {
			t.Fatalf("expected 0 POST /mailFolders calls when Inbox lookup fails, got %d", postCalls.Load())
		}
	})
}

func TestListGALGroupsPaginationLimitAndPerGroupSkip(t *testing.T) {
	t.Parallel()

	t.Run("pagination_limit_returns_explicit_error", func(t *testing.T) {
		var srvURL string
		var pages atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			n := pages.Add(1)
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"grp-%d","displayName":"Group %d"}],"@odata.nextLink":%q}`, n, n, fmt.Sprintf("%s/v1.0/groups?page=%d", srvURL, n+1))
		}))
		defer srv.Close()
		srvURL = srv.URL

		c := newTestClient(t, srv, nil)
		groups, members, err := c.ListGALGroupsWithMembers(context.Background())
		if err == nil {
			t.Fatalf("expected pagination limit error, got %d groups and %d member maps", len(groups), len(members))
		}
		if !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("unexpected error: %v", err)
		}
		if pages.Load() != maxPaginationPages {
			t.Fatalf("expected %d pages fetched before error, got %d", maxPaginationPages, pages.Load())
		}
	})

	t.Run("skips_individual_failing_group_instead_of_aborting_gal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1.0/groups":
				_, _ = w.Write([]byte(`{"value":[
					{"id":"grp-bad","displayName":"Broken Group","mail":"broken@example.com"},
					{"id":"grp-good","displayName":"Good Group","mail":"good@example.com"}
				]}`))
			case "/v1.0/groups/grp-bad/members":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"Authorization_RequestDenied"}}`))
			case "/v1.0/groups/grp-good/members":
				_, _ = w.Write([]byte(`{"value":[{"mail":"alice@example.com"},{"userPrincipalName":"bob@example.com"}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv, func(cfg *ClientConfig) {
			cfg.MaxAttempts = 1
		})
		groups, members, err := c.ListGALGroupsWithMembers(context.Background())
		if err != nil {
			t.Fatalf("ListGALGroupsWithMembers: %v", err)
		}
		if len(groups) != 1 || groups[0].ID != "grp-good" {
			t.Fatalf("expected only grp-good returned after skipping grp-bad, got %+v", groups)
		}
		if got := members["grp-good"]; len(got) != 2 || got[0] != "alice@example.com" || got[1] != "bob@example.com" {
			t.Fatalf("unexpected grp-good members: %+v", got)
		}
		if _, exists := members["grp-bad"]; exists {
			t.Fatalf("expected failing group omitted from members map, got %+v", members)
		}
	})
}

func TestExtractPlainTextFromHTMLUnclosedHead(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		html string
		want string
	}{
		{
			name: "unclosed_head_before_body",
			html: `<html><head><title>Hidden</title><style>.x{color:red}</style><body><p>Visible invoice</p></body></html>`,
			want: "Visible invoice",
		},
		{
			name: "unclosed_head_without_body_tag",
			html: `<html><head><style>.x{}</style><p>Direct paragraph</p></html>`,
			want: "Direct paragraph",
		},
		{
			name: "unclosed_head_followed_by_bare_text",
			html: `<html><head><meta charset="utf-8">Bare text content</html>`,
			want: "Bare text content",
		},
		{
			name: "duplicate_unclosed_head_with_script",
			html: `<html><head><head><script>alert(1)</script><div>After nested head</div></html>`,
			want: "After nested head",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractPlainTextFromHTML(strings.NewReader(tc.html), MaxBodyRunes)
			if got != tc.want {
				t.Fatalf("ExtractPlainTextFromHTML(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestCertAuthenticatorRemembersWorkingFallbackCert(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curCert, curKey := generateTestCertPEM(t, "cur-retired", fixedNow.Add(-24*time.Hour), fixedNow.Add(30*24*time.Hour))
	nextCert, nextKey := generateTestCertPEM(t, "next-active", fixedNow.Add(-1*time.Hour), fixedNow.Add(180*24*time.Hour))

	var mu sync.Mutex
	var firstX5T string
	var seenAssertions []string
	var stsURL string

	sts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v2.0/.well-known/openid-configuration") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 stsURL + "/00000000-0000-0000-0000-000000000001/v2.0",
				"token_endpoint":         stsURL + "/00000000-0000-0000-0000-000000000001/oauth2/v2.0/token",
				"authorization_endpoint": stsURL + "/00000000-0000-0000-0000-000000000001/oauth2/v2.0/authorize",
			})
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		assertion := r.Form.Get("client_assertion")
		parts := strings.Split(assertion, ".")
		var hdr struct {
			X5T     string `json:"x5t"`
			X5TS256 string `json:"x5t#S256"`
			Kid     string `json:"kid"`
		}
		if len(parts) >= 2 {
			if raw, err := base64.RawURLEncoding.DecodeString(parts[0]); err == nil {
				_ = json.Unmarshal(raw, &hdr)
			}
		}
		certKey := hdr.X5T + "|" + hdr.X5TS256 + "|" + hdr.Kid
		if certKey == "||" {
			certKey = parts[0]
		}

		mu.Lock()
		if firstX5T == "" {
			firstX5T = certKey
		}
		isRetiredCurrent := certKey == firstX5T
		seenAssertions = append(seenAssertions, certKey)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if isRetiredCurrent {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"AADSTS700027: current cert retired"}`))
			return
		}
		tok := makeUnsignedTestJWT(t, map[string]any{"roles": []string{"User.Read.All"}})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token_type":   "Bearer",
			"expires_in":   1, // short expiry so MSAL re-acquires on subsequent Token call
			"access_token": tok,
		})
	}))
	defer sts.Close()
	stsURL = sts.URL

	auth, err := NewCertAuthenticator(CertAuthConfig{
		AuthorityURL:             sts.URL + "/00000000-0000-0000-0000-000000000001",
		ClientID:                 "00000000-0000-0000-0000-000000000002",
		CurrentCertPEM:           curCert,
		CurrentKeyPEM:            curKey,
		NextCertPEM:              nextCert,
		NextKeyPEM:               nextKey,
		HTTPClient:               sts.Client(),
		DisableInstanceDiscovery: true,
		Now:                      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewCertAuthenticator: %v", err)
	}

	// First call tries current (rejected) then falls back to next (accepted).
	if _, err := auth.Token(context.Background()); err != nil {
		t.Fatalf("first Token() with fallback failed: %v", err)
	}

	// Candidate order must now prefer next over current.
	slots := auth.candidateSlots(fixedNow)
	if len(slots) != 2 || slots[0].name != "next" || slots[1].name != "current" {
		t.Fatalf("expected candidateSlots to prefer next after fallback, got %+v", slots)
	}

	// Verify second Token() call hits next directly without retrying retired current.
	mu.Lock()
	callsAfterFirst := len(seenAssertions)
	retiredX5T := firstX5T
	mu.Unlock()
	if callsAfterFirst != 2 {
		t.Fatalf("expected 2 STS calls on initial fallback (current fail + next ok), got %d", callsAfterFirst)
	}

	if _, err := auth.Token(context.Background()); err != nil {
		t.Fatalf("second Token() failed: %v", err)
	}
	mu.Lock()
	extraAssertions := append([]string(nil), seenAssertions[callsAfterFirst:]...)
	mu.Unlock()
	for _, x5t := range extraAssertions {
		if x5t == retiredX5T {
			t.Fatalf("subsequent Token() retried retired current cert instead of preferring next")
		}
	}
}

func TestDeltaInboxPreferMaxPageSizeAndResumableNextLinkChunks(t *testing.T) {
	t.Parallel()

	const totalPages = 125 // > 2 * deltaPageChunkLimit (50): spans 3 chunks (50, 50, 25).
	wantPrefer := ImmutableIDPreferHeader + ", " + DeltaMaxPageSizePreferHeader

	var srvURL string
	var totalReqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalReqs.Add(1)
		if got := r.Header.Get("Prefer"); got != wantPrefer {
			t.Errorf("request %s Prefer = %q, want %q", r.URL.String(), got, wantPrefer)
		}
		pageNum := 1
		if p := r.URL.Query().Get("page"); p != "" {
			if _, err := fmt.Sscanf(p, "%d", &pageNum); err != nil {
				t.Errorf("bad page param %q: %v", p, err)
			}
		} else if gotSel := r.URL.Query().Get("$select"); gotSel != DeltaSelectFields {
			t.Errorf("initial delta request $select = %q, want %q", gotSel, DeltaSelectFields)
		}

		w.Header().Set("Content-Type", "application/json")
		if pageNum < totalPages {
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"msg-%d","@odata.etag":"W/\"etag-%d\"","subject":"Page %d"}],"@odata.nextLink":%q}`,
				pageNum, pageNum, pageNum, fmt.Sprintf("%s/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=%d", srvURL, pageNum+1))
			return
		}
		_, _ = fmt.Fprintf(w, `{"value":[{"id":"msg-%d","@odata.etag":"W/\"etag-%d\"","subject":"Page %d"}],"@odata.deltaLink":%q}`,
			pageNum, pageNum, pageNum, srvURL+"/v1.0/users/u1/mailFolders/Inbox/messages/delta?$deltatoken=final")
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := newTestClient(t, srv, nil)
	ctx := context.Background()

	// Chunk 1: pages 1..50 -> NextLink points to page 51, DeltaLink empty, err nil.
	res1, err := c.DeltaInbox(ctx, "u1", "")
	if err != nil {
		t.Fatalf("chunk 1 DeltaInbox: %v", err)
	}
	if len(res1.Messages) != deltaPageChunkLimit {
		t.Fatalf("chunk 1 got %d messages, want %d", len(res1.Messages), deltaPageChunkLimit)
	}
	if res1.DeltaLink != "" {
		t.Fatalf("chunk 1 expected empty DeltaLink, got %q", res1.DeltaLink)
	}
	wantNext1 := srvURL + "/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=51"
	if res1.NextLink != wantNext1 {
		t.Fatalf("chunk 1 NextLink = %q, want %q", res1.NextLink, wantNext1)
	}
	if res1.Messages[0].ETag != `W/"etag-1"` {
		t.Fatalf("expected @odata.etag parsed on MessageSummary, got %q", res1.Messages[0].ETag)
	}

	// Chunk 2: pages 51..100 -> NextLink points to page 101, DeltaLink empty, err nil.
	res2, err := c.DeltaInbox(ctx, "u1", res1.NextLink)
	if err != nil {
		t.Fatalf("chunk 2 DeltaInbox: %v", err)
	}
	if len(res2.Messages) != deltaPageChunkLimit {
		t.Fatalf("chunk 2 got %d messages, want %d", len(res2.Messages), deltaPageChunkLimit)
	}
	if res2.DeltaLink != "" {
		t.Fatalf("chunk 2 expected empty DeltaLink, got %q", res2.DeltaLink)
	}
	wantNext2 := srvURL + "/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=101"
	if res2.NextLink != wantNext2 {
		t.Fatalf("chunk 2 NextLink = %q, want %q", res2.NextLink, wantNext2)
	}

	// Chunk 3: pages 101..125 -> NextLink empty, DeltaLink populated, err nil.
	res3, err := c.DeltaInbox(ctx, "u1", res2.NextLink)
	if err != nil {
		t.Fatalf("chunk 3 DeltaInbox: %v", err)
	}
	if len(res3.Messages) != totalPages-2*deltaPageChunkLimit {
		t.Fatalf("chunk 3 got %d messages, want %d", len(res3.Messages), totalPages-2*deltaPageChunkLimit)
	}
	if res3.NextLink != "" {
		t.Fatalf("chunk 3 expected empty NextLink, got %q", res3.NextLink)
	}
	if !strings.Contains(res3.DeltaLink, "$deltatoken=final") {
		t.Fatalf("chunk 3 DeltaLink = %q, want final token", res3.DeltaLink)
	}
	if got := int(totalReqs.Load()); got != totalPages {
		t.Fatalf("total delta GET requests = %d, want %d", got, totalPages)
	}

	// Chunk boundary must still validate @odata.nextLink against SSRF before returning it.
	t.Run("rejects_untrusted_nextLink_at_chunk_boundary", func(t *testing.T) {
		var boundaryURL string
		boundarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pageNum := 1
			if p := r.URL.Query().Get("page"); p != "" {
				_, _ = fmt.Sscanf(p, "%d", &pageNum)
			}
			w.Header().Set("Content-Type", "application/json")
			next := fmt.Sprintf("%s/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=%d", boundaryURL, pageNum+1)
			if pageNum == deltaPageChunkLimit {
				next = "https://evil.example.com/v1.0/steal-token"
			}
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"b-%d"}],"@odata.nextLink":%q}`, pageNum, next)
		}))
		defer boundarySrv.Close()
		boundaryURL = boundarySrv.URL

		bc := newTestClient(t, boundarySrv, nil)
		if _, err := bc.DeltaInbox(ctx, "u1", ""); !errors.Is(err, ErrUntrustedGraphURL) {
			t.Fatalf("expected ErrUntrustedGraphURL at chunk boundary, got %v", err)
		}
	})
}

func TestPatchMessageCategoryIfMatchAnd412Retry(t *testing.T) {
	t.Parallel()

	t.Run("sends_if_match_and_retries_412_preserving_concurrent_categories", func(t *testing.T) {
		var mu sync.Mutex
		version := 1
		liveCats := []string{"Existing"}
		liveETag := `W/"etag-v1"`
		var seenIfMatch []string
		var finalCats []string
		var getCount, patchCount int

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch r.Method {
			case http.MethodGet:
				getCount++
				_ = json.NewEncoder(w).Encode(map[string]any{
					"@odata.etag": liveETag,
					"id":          "m1",
					"categories":  liveCats,
				})
			case http.MethodPatch:
				patchCount++
				gotMatch := r.Header.Get("If-Match")
				seenIfMatch = append(seenIfMatch, gotMatch)

				// Simulate two concurrent external category updates before our first two PATCHes land.
				if version <= 2 {
					version++
					liveCats = append(liveCats, fmt.Sprintf("Concurrent-%d", version-1))
					liveETag = fmt.Sprintf(`W/"etag-v%d"`, version)
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`{"error":{"code":"ErrorIrresolvableConflict","message":"ETag mismatch"}}`))
					return
				}
				if gotMatch != liveETag {
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`{"error":{"code":"ErrorIrresolvableConflict"}}`))
					return
				}
				var body patchMessageWirePayload
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode patch body: %v", err)
				}
				if body.Categories != nil {
					finalCats = append([]string(nil), (*body.Categories)...)
				}
				_, _ = w.Write([]byte(`{"id":"m1"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		err := c.PatchMessage(context.Background(), "u1", "m1", MessagePatch{
			AddCategories: []string{"Triage:Processed", "Invoices"},
		})
		if err != nil {
			t.Fatalf("PatchMessage with 412 retries: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if getCount != 3 || patchCount != 3 {
			t.Fatalf("expected 3 GETs and 3 PATCHes across 2 conflicts, got gets=%d patches=%d", getCount, patchCount)
		}
		wantMatches := []string{`W/"etag-v1"`, `W/"etag-v2"`, `W/"etag-v3"`}
		if strings.Join(seenIfMatch, "|") != strings.Join(wantMatches, "|") {
			t.Fatalf("If-Match headers = %v, want %v", seenIfMatch, wantMatches)
		}
		wantCats := "Existing,Concurrent-1,Concurrent-2,Triage:Processed,Invoices"
		if strings.Join(finalCats, ",") != wantCats {
			t.Fatalf("final merged categories = %q, want %q", strings.Join(finalCats, ","), wantCats)
		}
	})

	t.Run("recovers_when_caller_supplied_etag_is_stale", func(t *testing.T) {
		var getCount, patchCount atomic.Int32
		var finalCats []string
		var mu sync.Mutex

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				getCount.Add(1)
				_, _ = w.Write([]byte(`{"@odata.etag":"W/\"fresh\"","id":"m1","categories":["Orig","AddedByUser"]}`))
			case http.MethodPatch:
				n := patchCount.Add(1)
				if n == 1 {
					if r.Header.Get("If-Match") != `W/"stale"` {
						t.Errorf("first PATCH If-Match = %q, want stale", r.Header.Get("If-Match"))
					}
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`{"error":{"code":"ErrorIrresolvableConflict"}}`))
					return
				}
				if r.Header.Get("If-Match") != `W/"fresh"` {
					t.Errorf("retry PATCH If-Match = %q, want fresh", r.Header.Get("If-Match"))
				}
				var body patchMessageWirePayload
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				if body.Categories != nil {
					finalCats = append([]string(nil), (*body.Categories)...)
				}
				mu.Unlock()
				_, _ = w.Write([]byte(`{"id":"m1"}`))
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		err := c.PatchMessage(context.Background(), "u1", "m1", MessagePatch{
			ExistingCategories: []string{"Orig"},
			AddCategories:      []string{"Triage:Processed"},
			ETag:               `W/"stale"`,
		})
		if err != nil {
			t.Fatalf("PatchMessage stale caller etag recovery: %v", err)
		}
		if getCount.Load() != 1 || patchCount.Load() != 2 {
			t.Fatalf("expected 1 GET (only on retry) and 2 PATCHes, got gets=%d patches=%d", getCount.Load(), patchCount.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(finalCats, ","); got != "Orig,AddedByUser,Triage:Processed" {
			t.Fatalf("final categories = %q, want Orig,AddedByUser,Triage:Processed", got)
		}
	})

	t.Run("stops_after_bounded_412_retries_and_does_not_retry_404", func(t *testing.T) {
		var patch412Count, patch404Count atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"@odata.etag":"W/\"v1\"","id":"m","categories":["A"]}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/m-412") {
				patch412Count.Add(1)
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`{"error":{"code":"ErrorIrresolvableConflict"}}`))
				return
			}
			patch404Count.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorItemNotFound"}}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		err := c.PatchMessage(context.Background(), "u1", "m-412", MessagePatch{AddCategories: []string{"B"}})
		var ge *GraphError
		if !errors.As(err, &ge) || ge.Status != http.StatusPreconditionFailed {
			t.Fatalf("expected 412 GraphError after exhausting retries, got %v", err)
		}
		wantAttempts := int32(1 + maxCategoryPatchRetries)
		if got := patch412Count.Load(); got != wantAttempts {
			t.Fatalf("expected %d bounded PATCH attempts on persistent 412, got %d", wantAttempts, got)
		}

		err = c.PatchMessage(context.Background(), "u1", "m-404", MessagePatch{AddCategories: []string{"B"}})
		if !IsNotFound(err) {
			t.Fatalf("expected IsNotFound on 404, got %v", err)
		}
		if got := patch404Count.Load(); got != 1 {
			t.Fatalf("expected 1 PATCH attempt on non-412 404, got %d", got)
		}
	})
}

func TestCertAuthenticatorValidityGapDetection(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	newAuth := func(t *testing.T, curNB, curNA time.Time, hasNext bool, nxtNB, nxtNA time.Time) *CertAuthenticator {
		t.Helper()
		curCert, curKey := generateTestCertPEM(t, "cur", curNB, curNA)
		cfg := CertAuthConfig{
			TenantID:                 "00000000-0000-0000-0000-000000000001",
			ClientID:                 "00000000-0000-0000-0000-000000000002",
			CurrentCertPEM:           curCert,
			CurrentKeyPEM:            curKey,
			DisableInstanceDiscovery: true,
			Now:                      func() time.Time { return fixedNow },
		}
		if hasNext {
			nxtCert, nxtKey := generateTestCertPEM(t, "next", nxtNB, nxtNA)
			cfg.NextCertPEM = nxtCert
			cfg.NextKeyPEM = nxtKey
		}
		auth, err := NewCertAuthenticator(cfg)
		if err != nil {
			t.Fatalf("NewCertAuthenticator: %v", err)
		}
		return auth
	}

	t.Run("flags_validity_gap_even_when_current_has_over_60_days_left", func(t *testing.T) {
		// Current valid until +90d; Next starts at +100d -> 10-day validity gap!
		auth := newAuth(t,
			fixedNow.Add(-24*time.Hour), fixedNow.Add(90*24*time.Hour+time.Hour),
			true,
			fixedNow.Add(100*24*time.Hour+time.Hour), fixedNow.Add(365*24*time.Hour+time.Hour),
		)
		gap, hasGap := auth.CertValidityGap()
		if !hasGap || gap != 10*24*time.Hour {
			t.Fatalf("CertValidityGap() = (%v, %v), want (10d, true)", gap, hasGap)
		}
		days, lvl := auth.CertExpiryAlert()
		if days != 90 {
			t.Fatalf("expected coverage horizon capped at current.NotAfter (90d), got %d", days)
		}
		if lvl != CertAlertGap {
			t.Fatalf("expected CertAlertGap instead of seamless CertAlertNone, got %s", lvl)
		}
	})

	t.Run("does_not_mask_expiring_current_when_next_has_gap", func(t *testing.T) {
		// Current expires in 5d; Next starts in 10d -> must NOT extend horizon to 180d.
		auth := newAuth(t,
			fixedNow.Add(-24*time.Hour), fixedNow.Add(5*24*time.Hour+time.Hour),
			true,
			fixedNow.Add(10*24*time.Hour+time.Hour), fixedNow.Add(180*24*time.Hour+time.Hour),
		)
		if gap, hasGap := auth.CertValidityGap(); !hasGap || gap != 5*24*time.Hour {
			t.Fatalf("CertValidityGap() = (%v, %v), want (5d, true)", gap, hasGap)
		}
		days, lvl := auth.CertExpiryAlert()
		if days != 5 || lvl != CertAlert7Days {
			t.Fatalf("expected (5, CertAlert7Days) with gap, got (%d, %s)", days, lvl)
		}
	})

	t.Run("reports_expired_when_now_is_inside_validity_gap", func(t *testing.T) {
		auth := newAuth(t,
			fixedNow.Add(-30*24*time.Hour), fixedNow.Add(-24*time.Hour),
			true,
			fixedNow.Add(2*24*time.Hour), fixedNow.Add(180*24*time.Hour),
		)
		days, lvl := auth.CertExpiryAlert()
		if days >= 0 || lvl != CertAlertExpired {
			t.Fatalf("expected negative days and CertAlertExpired inside gap, got (%d, %s)", days, lvl)
		}
	})

	t.Run("contiguous_boundary_without_gap_extends_horizon_seamlessly", func(t *testing.T) {
		boundary := fixedNow.Add(30*24*time.Hour + time.Hour)
		auth := newAuth(t,
			fixedNow.Add(-24*time.Hour), boundary,
			true,
			boundary, fixedNow.Add(180*24*time.Hour+time.Hour),
		)
		if gap, hasGap := auth.CertValidityGap(); hasGap || gap != 0 {
			t.Fatalf("expected no gap on contiguous boundary, got (%v, %v)", gap, hasGap)
		}
		days, lvl := auth.CertExpiryAlert()
		if days != 180 || lvl != CertAlertNone {
			t.Fatalf("expected seamless (180, CertAlertNone), got (%d, %s)", days, lvl)
		}
	})

	t.Run("not_yet_valid_cert_reports_expired_instead_of_positive_horizon", func(t *testing.T) {
		auth := newAuth(t,
			fixedNow.Add(5*24*time.Hour), fixedNow.Add(90*24*time.Hour),
			false,
			time.Time{}, time.Time{},
		)
		days, lvl := auth.CertExpiryAlert()
		if days >= 0 || lvl != CertAlertExpired {
			t.Fatalf("expected negative days and CertAlertExpired when cert is not yet valid, got (%d, %s)", days, lvl)
		}
	})
}

func TestGetMessageBodyFullAndAboveMaxBodyRunes(t *testing.T) {
	t.Parallel()

	// 11,000 multi-byte runes (> 10,000 and >> MaxBodyRunes=4000).
	longChunk := strings.Repeat("אb", 5500)
	longHTML := "<p>Header paragraph</p><p>" + longChunk + "</p>"
	longText := "Reply from <alice@example.com>\n\n" + longChunk

	var observedSelects []string
	var mu sync.Mutex
	var httpHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		if r.Header.Get("Prefer") != ImmutableIDPreferHeader {
			t.Errorf("GetMessageBody missing Prefer=%q, got %q", ImmutableIDPreferHeader, r.Header.Get("Prefer"))
		}
		mu.Lock()
		observedSelects = append(observedSelects, r.URL.Query().Get("$select"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1.0/users/u1/messages/msg-html-long":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-html-long",
				"body": map[string]string{
					"contentType": "html",
					"content":     longHTML,
				},
			})
		case "/v1.0/users/u1/messages/msg-text-long":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-text-long",
				"body": map[string]string{
					"contentType": "text",
					"content":     longText,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var mc MailClient = newTestClient(t, srv, nil)
	ctx := context.Background()

	gotHTML, err := mc.GetMessageBody(ctx, "u1", "msg-html-long", 10000, false)
	if err != nil {
		t.Fatalf("GetMessageBody(html, 10000, false): %v", err)
	}
	if !utf8.ValidString(gotHTML) {
		t.Fatal("GetMessageBody returned invalid UTF-8")
	}
	if rc := utf8.RuneCountInString(gotHTML); rc != 10000 {
		t.Fatalf("GetMessageBody(html, 10000, false) rune count = %d, want 10000 (must not truncate at MaxBodyRunes=%d)", rc, MaxBodyRunes)
	}
	if !strings.HasPrefix(gotHTML, "Header paragraph\n\nאb") {
		t.Fatalf("unexpected prefix: %q", gotHTML[:min(len(gotHTML), 60)])
	}

	gotText, err := mc.GetMessageBody(ctx, "u1", "msg-text-long", 10000, false)
	if err != nil {
		t.Fatalf("GetMessageBody(text, 10000, false): %v", err)
	}
	if rc := utf8.RuneCountInString(gotText); rc != 10000 {
		t.Fatalf("GetMessageBody(text, 10000, false) rune count = %d, want 10000", rc)
	}
	if !strings.Contains(gotText, "<alice@example.com>") {
		t.Fatalf("plain-text mode stripped email brackets: %q", gotText[:min(len(gotText), 60)])
	}

	// GetBodyPlainText remains capped at MaxBodyRunes (4000) on the exact same long message.
	gotCapped, err := mc.GetBodyPlainText(ctx, "u1", "msg-html-long")
	if err != nil {
		t.Fatalf("GetBodyPlainText: %v", err)
	}
	if rc := utf8.RuneCountInString(gotCapped); rc != MaxBodyRunes {
		t.Fatalf("GetBodyPlainText rune count = %d, want %d", rc, MaxBodyRunes)
	}

	mu.Lock()
	for _, sel := range observedSelects {
		if sel != "id,body" {
			t.Errorf("observed $select = %q, want id,body", sel)
		}
	}
	mu.Unlock()

	if fp := DeltaSelectFingerprint(); fp != "928b88fb6f3e6eef" {
		t.Fatalf("DeltaSelectFingerprint() = %q, want 928b88fb6f3e6eef", fp)
	}

	// Invalid identifiers must be rejected before issuing HTTP calls.
	before := httpHits.Load()
	if _, err := mc.GetMessageBody(ctx, "", "msg-html-long", 1000, false); err == nil {
		t.Fatal("expected error for empty mailboxID")
	}
	if _, err := mc.GetMessageBody(ctx, "u1", "", 1000, false); err == nil {
		t.Fatal("expected error for empty messageID")
	}
	if _, err := mc.GetMessageBody(ctx, "u1/evil", "msg-html-long", 1000, false); err == nil {
		t.Fatal("expected error for path-traversal mailboxID")
	}
	if httpHits.Load() != before {
		t.Fatalf("expected 0 HTTP hits for invalid identifiers, got %d", httpHits.Load()-before)
	}
}

func TestGetMessageBodyUniqueOnlyAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("unique_only_uses_separate_uniqueBody_select_without_body", func(t *testing.T) {
		var selects []string
		var mu sync.Mutex
		longReply := strings.Repeat("R", 6000)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Prefer") != ImmutableIDPreferHeader {
				t.Errorf("missing Prefer=%q, got %q", ImmutableIDPreferHeader, r.Header.Get("Prefer"))
			}
			sel := r.URL.Query().Get("$select")
			mu.Lock()
			selects = append(selects, sel)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-uniq",
				"uniqueBody": map[string]string{
					"contentType": "html",
					"content":     "<p>Latest reply</p><p>" + longReply + "</p>",
				},
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		got, err := c.GetMessageBody(context.Background(), "u1", "msg-uniq", 5500, true)
		if err != nil {
			t.Fatalf("GetMessageBody(uniqueOnly=true): %v", err)
		}
		if rc := utf8.RuneCountInString(got); rc != 5500 {
			t.Fatalf("rune count = %d, want 5500", rc)
		}
		if !strings.HasPrefix(got, "Latest reply\n\nRRR") {
			t.Fatalf("unexpected prefix: %q", got[:min(len(got), 40)])
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(selects, []string{"id,uniqueBody"}) {
			t.Fatalf("uniqueOnly=true requests $select = %v, want [id,uniqueBody] (must not combine body or issue fallback)", selects)
		}
	})

	emptyUniqueCases := []struct {
		name        string
		contentType string
		content     string
	}{
		{"empty_string", "html", ""},
		{"whitespace_text", "text", "   \r\n\t  "},
		{"empty_html_blocks", "html", "<html><body><p>   </p><div>\t\n</div></body></html>"},
	}

	for _, tc := range emptyUniqueCases {
		t.Run("fallback_to_body_when_uniqueBody_"+tc.name, func(t *testing.T) {
			var selects []string
			var mu sync.Mutex

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Prefer") != ImmutableIDPreferHeader {
					t.Errorf("missing Prefer=%q, got %q", ImmutableIDPreferHeader, r.Header.Get("Prefer"))
				}
				sel := r.URL.Query().Get("$select")
				mu.Lock()
				selects = append(selects, sel)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch sel {
				case "id,uniqueBody":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": "msg-fb",
						"uniqueBody": map[string]string{
							"contentType": tc.contentType,
							"content":     tc.content,
						},
					})
				case "id,body":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": "msg-fb",
						"body": map[string]string{
							"contentType": "html",
							"content":     "<p>Fallback body content</p><p>Second paragraph</p>",
						},
					})
				default:
					t.Errorf("unexpected $select=%q", sel)
					http.Error(w, "bad select", http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			c := newTestClient(t, srv, nil)
			got, err := c.GetMessageBody(context.Background(), "u1", "msg-fb", 8000, true)
			if err != nil {
				t.Fatalf("GetMessageBody fallback(%s): %v", tc.name, err)
			}
			if got != "Fallback body content\n\nSecond paragraph" {
				t.Fatalf("fallback body = %q, want %q", got, "Fallback body content\n\nSecond paragraph")
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(selects, []string{"id,uniqueBody", "id,body"}) {
				t.Fatalf("requests $select = %v, want [id,uniqueBody id,body]", selects)
			}
		})
	}
}

func TestGetMessageBodyTruncationSalvageForBodyAndUniqueBody(t *testing.T) {
	t.Parallel()

	// Exceeds MaxRawBodyBytes (2 MiB) so io.LimitReader cuts JSON mid-string.
	hugePadding := strings.Repeat("<span>A</span>", 200_000) // ~2.8 MiB

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("$select") {
		case "id,body":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-huge",
				"body": map[string]string{
					"contentType": "html",
					"content":     "<p>BodyStart</p><p>" + hugePadding + "</p>",
				},
			})
		case "id,uniqueBody":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg-huge",
				"uniqueBody": map[string]string{
					"contentType": "html",
					"content":     "<p>UniqueStart</p><p>" + hugePadding + "</p>",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, nil)
	ctx := context.Background()

	gotBody, err := c.GetMessageBody(ctx, "u1", "msg-huge", 6000, false)
	if err != nil {
		t.Fatalf("GetMessageBody(uniqueOnly=false, >2MiB): %v", err)
	}
	if !strings.HasPrefix(gotBody, "BodyStart\n\nAAA") || utf8.RuneCountInString(gotBody) != 6000 {
		t.Fatalf("truncated body salvage: runes=%d prefix=%q", utf8.RuneCountInString(gotBody), gotBody[:min(len(gotBody), 40)])
	}

	gotUnique, err := c.GetMessageBody(ctx, "u1", "msg-huge", 6000, true)
	if err != nil {
		t.Fatalf("GetMessageBody(uniqueOnly=true, >2MiB): %v", err)
	}
	if !strings.HasPrefix(gotUnique, "UniqueStart\n\nAAA") || utf8.RuneCountInString(gotUnique) != 6000 {
		t.Fatalf("truncated uniqueBody salvage: runes=%d prefix=%q", utf8.RuneCountInString(gotUnique), gotUnique[:min(len(gotUnique), 40)])
	}
}

func TestExtractPlainTextPreserveParagraphsAndLinks(t *testing.T) {
	t.Parallel()

	t.Run("emits_double_newline_between_block_elements", func(t *testing.T) {
		input := `<html><head><title>Hidden</title><style>.x{display:none}</style><script>evil()</script></head>
			<body>
				<p>First paragraph</p>
				<p>Second paragraph</p>
				<div>Third block</div>
				<blockquote>Quoted note</blockquote>
			</body></html>`
		got := ExtractPlainTextPreserveParagraphs(strings.NewReader(input), 1000)
		want := "First paragraph\n\nSecond paragraph\n\nThird block\n\nQuoted note"
		if got != want {
			t.Fatalf("ExtractPlainTextPreserveParagraphs =\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("retains_https_href_and_strips_unsafe_schemes", func(t *testing.T) {
		input := `<p>See <a href="https://example.com/doc?id=42">click</a> for details.</p>
			<p>Ignore <a href="javascript:alert(1)">jslink</a> and <a href="data:text/html,<b>bad</b>">datalink</a>.</p>`
		got := ExtractPlainTextPreserveParagraphs(strings.NewReader(input), 1000)
		if !strings.Contains(got, "https://example.com/doc?id=42") {
			t.Fatalf("expected https href preserved in output, got %q", got)
		}
		if !strings.Contains(got, "click") {
			t.Fatalf("expected anchor text preserved, got %q", got)
		}
		for _, forbidden := range []string{"javascript:", "alert(1)", "data:text/html", "<b>bad</b>"} {
			if strings.Contains(strings.ToLower(got), strings.ToLower(forbidden)) {
				t.Fatalf("unsafe href token %q leaked into output: %q", forbidden, got)
			}
		}
	})

	t.Run("collapses_source_crlf_wraps_in_p_while_preserving_pre_br_and_paragraphs", func(t *testing.T) {
		cases := []struct {
			name  string
			input string
			want  string
		}{
			{
				name:  "crlf_wrap_in_p_collapses_to_space",
				input: "<p>line one\r\nline two</p>",
				want:  "line one line two",
			},
			{
				name:  "pre_preserves_line_breaks",
				input: "<pre>a\nb</pre>",
				want:  "a\nb",
			},
			{
				name:  "br_preserves_line_breaks",
				input: "<p>first<br>second</p>",
				want:  "first\nsecond",
			},
			{
				name:  "paragraphs_preserve_double_newline",
				input: "<p>first</p><p>second</p>",
				want:  "first\n\nsecond",
			},
			{
				name:  "combined_wrap_br_paragraphs_and_pre",
				input: "<p>line one\r\nline two<br>after br</p><p>second para</p><pre>a\nb</pre>",
				want:  "line one line two\nafter br\n\nsecond para\n\na\nb",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := ExtractPlainTextPreserveParagraphs(strings.NewReader(tc.input), 1000)
				if got != tc.want {
					t.Fatalf("ExtractPlainTextPreserveParagraphs(%q) =\n%q\nwant:\n%q", tc.input, got, tc.want)
				}
			})
		}
	})

	t.Run("rejects_userinfo_https_href_and_avoids_double_unescaping_amp", func(t *testing.T) {
		userinfoHTML := `<p>Sign in <a href="https://okta.nucleix.com@attacker.example/login">here</a>.</p>`
		gotUserinfo := ExtractPlainTextPreserveParagraphs(strings.NewReader(userinfoHTML), 1000)
		if !strings.Contains(gotUserinfo, "here") {
			t.Fatalf("expected anchor text preserved, got %q", gotUserinfo)
		}
		if strings.Contains(gotUserinfo, "attacker.example") || strings.Contains(gotUserinfo, "okta.nucleix.com@") {
			t.Fatalf("userinfo HTTPS href must not be retained in output: %q", gotUserinfo)
		}

		entityHTML := `<p>Valid <a href="https://example.com/?a=1&amp;b=2">one</a>, literal <a href="https://example.com/?a=1&amp;amp;b=2">two</a>, copy <a href="https://example.com/?a=1&amp;copy=2">three</a>.</p>`
		gotEntity := ExtractPlainTextPreserveParagraphs(strings.NewReader(entityHTML), 1000)
		if !strings.Contains(gotEntity, "https://example.com/?a=1&b=2") {
			t.Fatalf("valid single-escaped &amp; query href missing from output: %q", gotEntity)
		}
		if !strings.Contains(gotEntity, "https://example.com/?a=1&amp;b=2") {
			t.Fatalf("href with literal &amp;amp; was double-unescaped: %q", gotEntity)
		}
		if !strings.Contains(gotEntity, "https://example.com/?a=1&copy=2") {
			t.Fatalf("href with &amp;copy=2 was double-unescaped: %q", gotEntity)
		}
	})

	t.Run("respects_maxRunes_and_utf8_boundaries", func(t *testing.T) {
		if got := ExtractPlainTextPreserveParagraphs(strings.NewReader("<p>Hello</p>"), 0); got != "" {
			t.Fatalf("maxRunes=0 got %q, want empty", got)
		}
		input := "<p>" + strings.Repeat("שלום🚀", 30) + "</p>"
		got := ExtractPlainTextPreserveParagraphs(strings.NewReader(input), 25)
		if !utf8.ValidString(got) {
			t.Fatal("output contains invalid UTF-8")
		}
		if rc := utf8.RuneCountInString(got); rc > 25 || rc == 0 {
			t.Fatalf("rune count = %d, want in (0, 25]", rc)
		}
	})
}

func TestReplyTargetIDs(t *testing.T) {
	t.Parallel()

	t.Run("returns_empty_when_absent", func(t *testing.T) {
		msg := MessageSummary{
			InternetMessageHeaders: []InternetMessageHeader{
				{Name: "Message-ID", Value: "<self@example.com>"},
				{Name: "Subject", Value: "Hello"},
			},
		}
		if got := ReplyTargetIDs(msg); len(got) != 0 {
			t.Fatalf("ReplyTargetIDs(absent) = %v, want empty", got)
		}
	})

	t.Run("parses_single_in_reply_to_case_insensitively", func(t *testing.T) {
		msg := MessageSummary{
			InternetMessageHeaders: []InternetMessageHeader{
				{Name: "in-reply-to", Value: "  <parent-1@example.com>  "},
			},
		}
		want := []string{"<parent-1@example.com>"}
		if got := ReplyTargetIDs(msg); !slices.Equal(got, want) {
			t.Fatalf("ReplyTargetIDs = %v, want %v", got, want)
		}
	})

	t.Run("parses_folded_references_in_order_and_deduplicates", func(t *testing.T) {
		msg := MessageSummary{
			InternetMessageHeaders: []InternetMessageHeader{
				{Name: "References", Value: "<root@example.com>\r\n\t<mid@example.com> <root@example.com> <leaf@example.com>"},
			},
		}
		want := []string{"<root@example.com>", "<mid@example.com>", "<leaf@example.com>"}
		if got := ReplyTargetIDs(msg); !slices.Equal(got, want) {
			t.Fatalf("ReplyTargetIDs = %v, want %v", got, want)
		}
	})

	t.Run("combines_in_reply_to_and_references_deduplicated_ignoring_malformed", func(t *testing.T) {
		msg := MessageSummary{
			InternetMessageHeaders: []InternetMessageHeader{
				{Name: "In-Reply-To", Value: "noise <a@example.com> <unclosed"},
				{Name: "References", Value: "<a@example.com> garbage <b@example.com> <c@example.com>"},
			},
		}
		want := []string{"<a@example.com>", "<b@example.com>", "<c@example.com>"}
		if got := ReplyTargetIDs(msg); !slices.Equal(got, want) {
			t.Fatalf("ReplyTargetIDs = %v, want %v", got, want)
		}
	})

	t.Run("caps_at_64_ids_and_skips_over_512_byte_ids", func(t *testing.T) {
		var many []string
		for i := 0; i < 80; i++ {
			many = append(many, fmt.Sprintf("<id-%02d@example.com>", i))
		}
		msgCap := MessageSummary{
			InternetMessageHeaders: []InternetMessageHeader{
				{Name: "References", Value: strings.Join(many, " ")},
			},
		}
		gotCap := ReplyTargetIDs(msgCap)
		if len(gotCap) != 64 {
			t.Fatalf("len(ReplyTargetIDs(80 ids)) = %d, want 64", len(gotCap))
		}
		if gotCap[0] != "<id-00@example.com>" || gotCap[63] != "<id-63@example.com>" {
			t.Fatalf("ReplyTargetIDs cap endpoints = (%q, %q), want (<id-00@example.com>, <id-63@example.com>)", gotCap[0], gotCap[63])
		}

		oversized := "<" + strings.Repeat("a", 505) + "@example.com>" // > 512 bytes
		msgLong := MessageSummary{
			InternetMessageHeaders: []InternetMessageHeader{
				{Name: "References", Value: "<before@example.com> " + oversized + " <after@example.com>"},
			},
		}
		wantLong := []string{"<before@example.com>", "<after@example.com>"}
		if gotLong := ReplyTargetIDs(msgLong); !slices.Equal(gotLong, wantLong) {
			t.Fatalf("ReplyTargetIDs(with >512-byte ID) = %v, want %v", gotLong, wantLong)
		}
	})
}

func TestIsAtlassianNotificationMessageIDPatterns(t *testing.T) {
	t.Parallel()

	positiveCases := []struct {
		name string
		msg  MessageSummary
	}{
		{
			name: "internet_message_id_atlassian_jira_custom_from",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "helpdesk@custom-corp.com"}},
				InternetMessageID: "<JIRA.12345.1700000000000.1.1700000000001@Atlassian.JIRA>",
			},
		},
		{
			name: "internet_message_id_atlassian_jira_lowercase",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "support@custom-corp.com"}},
				InternetMessageID: "<jira.99@atlassian.jira>",
			},
		},
		{
			name: "internet_message_id_subdomain_atlassian_net",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "tickets@custom-corp.com"}},
				InternetMessageID: "<notif-42@acme.atlassian.net>",
			},
		},
		{
			name: "internet_message_id_nested_subdomain_atlassian_net_upper",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "tickets@custom-corp.com"}},
				InternetMessageID: "<notif-43@MAIL.ACME.ATLASSIAN.NET>",
			},
		},
		{
			name: "internet_message_id_subdomain_atlassian_com",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "tickets@custom-corp.com"}},
				InternetMessageID: "<notif-44@mailer.atlassian.com>",
			},
		},
		{
			name: "message_id_header_atlassian_jira",
			msg: MessageSummary{
				From: &Recipient{EmailAddress: EmailAddress{Address: "tickets@custom-corp.com"}},
				InternetMessageHeaders: []InternetMessageHeader{
					{Name: "Message-ID", Value: "<JIRA.555@Atlassian.JIRA>"},
				},
			},
		},
		{
			name: "message_id_header_lowercase_atlassian_net",
			msg: MessageSummary{
				From: &Recipient{EmailAddress: EmailAddress{Address: "tickets@custom-corp.com"}},
				InternetMessageHeaders: []InternetMessageHeader{
					{Name: "message-id", Value: "<abc@company.atlassian.net>"},
				},
			},
		},
	}

	for _, tc := range positiveCases {
		t.Run("match_"+tc.name, func(t *testing.T) {
			reason, ok := IsAtlassianNotification(tc.msg)
			if !ok || reason != "atlassian-message-id" {
				t.Fatalf("IsAtlassianNotification(%s) = (%q, %v), want (%q, true)", tc.name, reason, ok, "atlassian-message-id")
			}
		})
	}

	negativeCases := []struct {
		name string
		msg  MessageSummary
	}{
		{
			name: "lookalike_evil_atlassian_net",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "user@example.com"}},
				InternetMessageID: "<abc@evil-atlassian.net>",
			},
		},
		{
			name: "lookalike_atlassian_net_suffix_spoof",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "user@example.com"}},
				InternetMessageID: "<abc@atlassian.net.evil.com>",
			},
		},
		{
			name: "lookalike_fake_atlassian_com",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "user@example.com"}},
				InternetMessageID: "<abc@fake-atlassian.com>",
			},
		},
		{
			name: "lookalike_not_atlassian_jira",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "user@example.com"}},
				InternetMessageID: "<abc@notAtlassian.JIRA>",
			},
		},
		{
			name: "normal_mail",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "alice@example.com"}},
				InternetMessageID: "<msg-123@mail.gmail.com>",
				Subject:           "Lunch?",
			},
		},
		{
			name: "normal_mail_with_mailchute_ref_in_body_preview",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "alice@example.com"}},
				InternetMessageID: "<msg-456@example.com>",
				Subject:           "Re: VPN issue",
				BodyPreview:       "Thanks for looking into this! mailchute-ref:del_0123456789abcdef0123456789abcdef",
			},
		},
		{
			name: "normal_user_reply_with_atlassian_id_only_in_in_reply_to_and_references",
			msg: MessageSummary{
				From:              &Recipient{EmailAddress: EmailAddress{Address: "alice@example.com"}},
				InternetMessageID: "<user-reply-789@example.com>",
				Subject:           "Re: [ITHELP-42] VPN issue",
				InternetMessageHeaders: []InternetMessageHeader{
					{Name: "In-Reply-To", Value: "<JIRA.123@Atlassian.JIRA>"},
					{Name: "References", Value: "<JIRA.123@Atlassian.JIRA> <orig@example.com>"},
				},
			},
		},
	}

	for _, tc := range negativeCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			reason, ok := IsAtlassianNotification(tc.msg)
			if ok || reason != "" {
				t.Fatalf("IsAtlassianNotification(%s) = (%q, %v), want (\"\", false)", tc.name, reason, ok)
			}
		})
	}
}
