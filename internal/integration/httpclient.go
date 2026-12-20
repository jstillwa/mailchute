package integration

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	defaultHTTPTimeout                = 12 * time.Second
	defaultDialTimeout                = 5 * time.Second
	defaultTLSTimeout                 = 5 * time.Second
	defaultHeaderTimeout              = 8 * time.Second
	defaultMaxHeaderBytes             = 16 << 10
	defaultMaxBodyBytes               = 64 << 10
	maxAllowedResponseBodyBytes int64 = 512 << 10
)

var (
	// ErrURLNotAllowed reports a URL rejected by scheme, port, host, or literal-IP rules.
	ErrURLNotAllowed = errors.New("integration: url not allowed")
	// ErrBlockedAddress reports a resolved dial target blocked by SSRF policy.
	ErrBlockedAddress = errors.New("integration: destination address blocked")
	// ErrRedirectRefused reports a 3xx redirect response that was not followed.
	ErrRedirectRefused = errors.New("integration: redirect refused")
	// ErrTimeout reports a request or read timeout.
	ErrTimeout = errors.New("integration: request timed out")
	// ErrTransport reports a scrubbed network or TLS transport error.
	ErrTransport = errors.New("integration: transport error")
	// ErrResponseTooLarge reports a response body that exceeds the maximum allowed size.
	ErrResponseTooLarge = errors.New("integration: response exceeded maximum size")
)

var reservedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// SafeClientConfig configures SafeHTTPClient.
type SafeClientConfig struct {
	BlockedHosts []string
	BlockedCIDRs []netip.Prefix
	Timeout      time.Duration
	MaxBodyBytes int64
	Transport    http.RoundTripper
}

// HTTPResponse is a capped HTTP response returned by SafeHTTPClient.Do and DoWithMaxBody.
type HTTPResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	Truncated  bool
}

// SafeHTTPClient performs outbound HTTPS requests with SSRF, redirect, size, and error-scrubbing enforcement.
type SafeHTTPClient struct {
	blockedHosts map[string]struct{}
	blockedCIDRs []netip.Prefix
	maxBody      int64
	client       *http.Client
}

// NewSafeHTTPClient constructs a SafeHTTPClient with hardened transport defaults.
func NewSafeHTTPClient(cfg SafeClientConfig) *SafeHTTPClient {
	blockedHosts := make(map[string]struct{}, len(cfg.BlockedHosts))
	for _, h := range cfg.BlockedHosts {
		trimmed := strings.TrimSpace(h)
		if hostOnly, _, err := net.SplitHostPort(trimmed); err == nil {
			trimmed = hostOnly
		}
		if n := normalizeHost(trimmed); n != "" {
			blockedHosts[n] = struct{}{}
		}
	}
	cidrs := make([]netip.Prefix, len(cfg.BlockedCIDRs))
	copy(cidrs, cfg.BlockedCIDRs)

	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBodyBytes
	}
	if maxBody > maxAllowedResponseBodyBytes {
		maxBody = maxAllowedResponseBodyBytes
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}

	sc := &SafeHTTPClient{
		blockedHosts: blockedHosts,
		blockedCIDRs: cidrs,
		maxBody:      maxBody,
	}

	rt := cfg.Transport
	if rt == nil {
		dialer := &net.Dialer{
			Timeout:   defaultDialTimeout,
			KeepAlive: 0,
			ControlContext: func(_ context.Context, network, address string, _ syscall.RawConn) error {
				return sc.ValidateAddress(network, address)
			},
		}
		rt = &http.Transport{
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			TLSHandshakeTimeout:    defaultTLSTimeout,
			ResponseHeaderTimeout:  defaultHeaderTimeout,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: defaultMaxHeaderBytes,
		}
	}

	sc.client = &http.Client{
		Transport: rt,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return sc
}

func parseSafeHTTPSURL(raw string) (*url.URL, string, error) {
	if raw == "" {
		return nil, "", ErrURLNotAllowed
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return nil, "", ErrURLNotAllowed
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, "", ErrURLNotAllowed
	}
	host := normalizeHost(u.Hostname())
	if host == "" || strings.Contains(host, "..") {
		return nil, "", ErrURLNotAllowed
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, "", ErrURLNotAllowed
	}
	return u, host, nil
}

// ValidateURL parses raw and enforces HTTPS port 443, non-literal hostname, no userinfo/fragment, and BlockedHosts.
func (c *SafeHTTPClient) ValidateURL(raw string) (*url.URL, error) {
	u, host, err := parseSafeHTTPSURL(raw)
	if err != nil {
		return nil, ErrURLNotAllowed
	}
	if _, blocked := c.blockedHosts[host]; blocked {
		return nil, ErrURLNotAllowed
	}
	return u, nil
}

// ValidateAddress enforces tcp4/tcp6 port 443 and rejects non-global, reserved, mapped, zoned, or blocked IPs.
func (c *SafeHTTPClient) ValidateAddress(network, address string) error {
	if network != "tcp4" && network != "tcp6" {
		return ErrBlockedAddress
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" {
		return ErrBlockedAddress
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" || addr.Is4In6() {
		return ErrBlockedAddress
	}
	if !addr.IsGlobalUnicast() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return ErrBlockedAddress
	}
	for _, p := range reservedPrefixes {
		if p.Contains(addr) {
			return ErrBlockedAddress
		}
	}
	for _, p := range c.blockedCIDRs {
		if p.Contains(addr) {
			return ErrBlockedAddress
		}
	}
	return nil
}

// Do validates the request URL, refuses redirects, caps the response body, and scrubs errors.
func (c *SafeHTTPClient) Do(req *http.Request) (*HTTPResponse, error) {
	return c.doRequest(req, c.maxBody, false)
}

// DoWithMaxBody sends req with a response body limit clamped to [1, 512 KiB] and returns ErrResponseTooLarge on overflow.
func (c *SafeHTTPClient) DoWithMaxBody(req *http.Request, maxBytes int64) (*HTTPResponse, error) {
	limit := maxBytes
	if limit < 1 {
		limit = 1
	}
	if limit > maxAllowedResponseBodyBytes {
		limit = maxAllowedResponseBodyBytes
	}
	return c.doRequest(req, limit, true)
}

func (c *SafeHTTPClient) doRequest(req *http.Request, limit int64, failOnOverflow bool) (*HTTPResponse, error) {
	if req == nil || req.URL == nil {
		return nil, ErrURLNotAllowed
	}
	if _, err := c.ValidateURL(req.URL.String()); err != nil {
		return nil, err
	}
	if req.Body == nil {
		req.Body = http.NoBody
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, scrubHTTPError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		return nil, ErrRedirectRefused
	}
	limited := io.LimitReader(resp.Body, limit+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, &responseBodyError{status: resp.StatusCode, err: scrubHTTPError(err)}
	}
	truncated := false
	if int64(len(body)) > limit {
		if failOnOverflow {
			return nil, &responseBodyError{status: resp.StatusCode, err: ErrResponseTooLarge}
		}
		body = body[:limit]
		truncated = true
	}
	var hdr http.Header
	if resp.Header != nil {
		hdr = resp.Header.Clone()
	}
	return &HTTPResponse{
		StatusCode: resp.StatusCode,
		Header:     hdr,
		Body:       body,
		Truncated:  truncated,
	}, nil
}

type responseBodyError struct {
	status int
	err    error
}

func (e *responseBodyError) Error() string { return e.err.Error() }
func (e *responseBodyError) Unwrap() error { return e.err }

func normalizeHost(h string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(h)), ".")
}

func scrubHTTPError(err error) error {
	switch {
	case errors.Is(err, ErrBlockedAddress):
		return ErrBlockedAddress
	case errors.Is(err, ErrRedirectRefused):
		return ErrRedirectRefused
	case errors.Is(err, ErrURLNotAllowed):
		return ErrURLNotAllowed
	case errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout
	case errors.Is(err, context.Canceled):
		return ErrTransport
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ErrTimeout
	}
	return ErrTransport
}
