package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeHTTPResp(status int, body []byte, hdr http.Header) *http.Response {
	if hdr == nil {
		hdr = make(http.Header)
	}
	return &http.Response{
		StatusCode: status,
		Header:     hdr,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestSafeClientSentinelsDistinct(t *testing.T) {
	sentinels := []error{
		ErrURLNotAllowed,
		ErrBlockedAddress,
		ErrRedirectRefused,
		ErrTimeout,
		ErrTransport,
	}
	for i, s := range sentinels {
		if s == nil {
			t.Fatalf("sentinel[%d] is nil", i)
		}
		for j := i + 1; j < len(sentinels); j++ {
			if errors.Is(s, sentinels[j]) {
				t.Fatalf("sentinels %d (%v) and %d (%v) collide", i, s, j, sentinels[j])
			}
		}
	}
}

func TestSafeHTTPClientValidateURL(t *testing.T) {
	c := NewSafeHTTPClient(SafeClientConfig{
		BlockedHosts: []string{
			"mailchute.example.com",
			"mailchute-hooks.example.com.",
			"LLM.Example.COM",
			"idp.example.com",
		},
	})

	allowed := []string{
		"https://hooks.example.com/notify",
		"https://hooks.example.com:443/notify?k=v",
		"https://API.Slack.COM/triggers/T1/B1/S1",
		"https://prod-01.westus.environment.api.powerplatform.com/triggers/manual/paths/invoke?api-version=1&sig=abc",
		"https://acme.atlassian.net/rest/api/3/issue",
	}
	for _, raw := range allowed {
		t.Run("allow_"+raw, func(t *testing.T) {
			u, err := c.ValidateURL(raw)
			if err != nil {
				t.Fatalf("ValidateURL(%q) error = %v, want nil", raw, err)
			}
			if u == nil || u.Scheme != "https" {
				t.Fatalf("ValidateURL(%q) returned invalid url %+v", raw, u)
			}
		})
	}

	const canary = "CANARY_URL_SECRET_777"
	rejected := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"relative", "/api/" + canary},
		{"http_scheme", "http://hooks.example.com/" + canary},
		{"ftp_scheme", "ftp://hooks.example.com/" + canary},
		{"javascript_scheme", "javascript:alert('" + canary + "')"},
		{"port_8443", "https://hooks.example.com:8443/" + canary},
		{"port_80", "https://hooks.example.com:80/" + canary},
		{"port_444", "https://hooks.example.com:444/" + canary},
		{"raw_ipv4_public", "https://93.184.216.34/" + canary},
		{"raw_ipv4_loopback", "https://127.0.0.1/" + canary},
		{"raw_ipv4_imds", "https://169.254.169.254/latest/" + canary},
		{"raw_ipv6_public", "https://[2606:2800:220:1:248:1893:25c8:1946]/" + canary},
		{"raw_ipv6_loopback", "https://[::1]/" + canary},
		{"raw_ipv6_mapped", "https://[::ffff:127.0.0.1]/" + canary},
		{"userinfo_user_pass", "https://user:" + canary + "@hooks.example.com/"},
		{"userinfo_user_only", "https://" + canary + "@hooks.example.com/"},
		{"fragment", "https://hooks.example.com/path#" + canary},
		{"empty_host", "https:///" + canary},
		{"empty_host_with_port", "https://:443/" + canary},
		{"blocked_base_url", "https://mailchute.example.com/" + canary},
		{"blocked_base_url_uppercase", "https://MAILCHUTE.EXAMPLE.COM/" + canary},
		{"blocked_base_url_trailing_dot", "https://mailchute.example.com./" + canary},
		{"blocked_base_url_explicit_443", "https://mailchute.example.com:443/" + canary},
		{"blocked_hooks_url", "https://mailchute-hooks.example.com/" + canary},
		{"blocked_bifrost_url", "https://llm.example.com/v1/" + canary},
		{"blocked_okta_issuer", "https://idp.example.com/oauth2/default?s=" + canary},
	}
	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			u, err := c.ValidateURL(tc.raw)
			if !errors.Is(err, ErrURLNotAllowed) {
				t.Fatalf("ValidateURL(%s) err = %v, want ErrURLNotAllowed", tc.name, err)
			}
			if u != nil {
				t.Fatalf("ValidateURL(%s) returned non-nil url %v", tc.name, u)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("ValidateURL(%s) error leaked canary: %v", tc.name, err)
			}
		})
	}
}

func TestSafeHTTPClientValidateAddress(t *testing.T) {
	c := NewSafeHTTPClient(SafeClientConfig{
		BlockedCIDRs: []netip.Prefix{
			netip.MustParsePrefix("65.21.225.205/32"),
			netip.MustParsePrefix("2001:4860:4860::/48"),
		},
	})

	allowed := []struct {
		name    string
		network string
		addr    string
	}{
		{"public_ipv4", "tcp4", "93.184.216.34:443"},
		{"public_ipv4_neighbor_of_blocked", "tcp4", "65.21.225.206:443"},
		{"public_ipv6", "tcp6", "[2606:2800:220:1:248:1893:25c8:1946]:443"},
	}
	for _, tc := range allowed {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			if err := c.ValidateAddress(tc.network, tc.addr); err != nil {
				t.Fatalf("ValidateAddress(%q, %q) = %v, want nil", tc.network, tc.addr, err)
			}
		})
	}

	blocked := []struct {
		name    string
		network string
		addr    string
	}{
		// Non-tcp4/tcp6 networks.
		{"net_udp", "udp", "93.184.216.34:443"},
		{"net_udp4", "udp4", "93.184.216.34:443"},
		{"net_tcp_generic", "tcp", "93.184.216.34:443"},
		{"net_unix", "unix", "/var/run/docker.sock"},

		// Non-443 ports.
		{"port_80", "tcp4", "93.184.216.34:80"},
		{"port_8443", "tcp4", "93.184.216.34:8443"},
		{"port_0", "tcp4", "93.184.216.34:0"},
		{"ipv6_port_8443", "tcp6", "[2606:2800:220:1:248:1893:25c8:1946]:8443"},

		// Malformed or hostname instead of IP.
		{"malformed", "tcp4", "93.184.216.34"},
		{"hostname_not_ip", "tcp4", "example.com:443"},

		// Zoned IPv6.
		{"zoned_link_local", "tcp6", "[fe80::1%eth0]:443"},
		{"zoned_global", "tcp6", "[2606:2800:220:1::1%eth0]:443"},

		// IPv4-mapped IPv6 addresses (both private and public) are rejected.
		{"mapped_public_v4", "tcp6", "[::ffff:93.184.216.34]:443"},
		{"mapped_public_v4_hex", "tcp6", "[::ffff:5db8:d822]:443"},
		{"mapped_loopback", "tcp6", "[::ffff:127.0.0.1]:443"},
		{"mapped_rfc1918_10", "tcp6", "[::ffff:10.0.0.1]:443"},
		{"mapped_rfc1918_172", "tcp6", "[::ffff:172.16.0.1]:443"},
		{"mapped_rfc1918_192", "tcp6", "[::ffff:192.168.1.1]:443"},
		{"mapped_imds", "tcp6", "[::ffff:169.254.169.254]:443"},
		{"mapped_cgnat", "tcp6", "[::ffff:100.64.0.1]:443"},
		{"mapped_custom_blocked_cidr", "tcp6", "[::ffff:65.21.225.205]:443"},
		{"ipv4_translated_public", "tcp6", "[::ffff:0:93.184.216.34]:443"},

		// Loopback.
		{"loopback_v4", "tcp4", "127.0.0.1:443"},
		{"loopback_v4_high", "tcp4", "127.255.255.254:443"},
		{"loopback_v6", "tcp6", "[::1]:443"},

		// RFC1918 private.
		{"rfc1918_10", "tcp4", "10.0.0.1:443"},
		{"rfc1918_172", "tcp4", "172.16.0.1:443"},
		{"rfc1918_172_end", "tcp4", "172.31.255.254:443"},
		{"rfc1918_192", "tcp4", "192.168.1.1:443"},

		// Link-local / IMDS.
		{"imds", "tcp4", "169.254.169.254:443"},
		{"link_local_v4", "tcp4", "169.254.0.1:443"},
		{"link_local_v6", "tcp6", "[fe80::1]:443"},

		// CGNAT / NetBird.
		{"cgnat_start", "tcp4", "100.64.0.1:443"},
		{"cgnat_netbird", "tcp4", "100.100.100.100:443"},
		{"cgnat_end", "tcp4", "100.127.255.254:443"},

		// Unspecified.
		{"unspecified_v4", "tcp4", "0.0.0.0:443"},
		{"unspecified_v6", "tcp6", "[::]:443"},

		// Multicast.
		{"multicast_v4", "tcp4", "224.0.0.1:443"},
		{"multicast_v6", "tcp6", "[ff02::1]:443"},

		// RFC 6890 / 8190 reserved.
		{"rfc6890_this_net", "tcp4", "0.0.0.1:443"},
		{"rfc6890_ietf_protocol", "tcp4", "192.0.0.1:443"},
		{"rfc6890_test_net_1", "tcp4", "192.0.2.1:443"},
		{"rfc6890_6to4_relay", "tcp4", "192.88.99.1:443"},
		{"rfc6890_benchmark", "tcp4", "198.18.0.1:443"},
		{"rfc6890_test_net_2", "tcp4", "198.51.100.1:443"},
		{"rfc6890_test_net_3", "tcp4", "203.0.113.1:443"},
		{"rfc6890_reserved_240", "tcp4", "240.0.0.1:443"},
		{"rfc6890_broadcast", "tcp4", "255.255.255.255:443"},

		// IPv6 ULA, NAT64, Discard, Teredo, BMWG, ORCHID, Docs, 6to4.
		{"ipv6_ula_fc00", "tcp6", "[fc00::1]:443"},
		{"ipv6_ula_fd12", "tcp6", "[fd12::1]:443"},
		{"ipv6_nat64_well_known", "tcp6", "[64:ff9b::1]:443"},
		{"ipv6_nat64_local", "tcp6", "[64:ff9b:1::1]:443"},
		{"ipv6_discard", "tcp6", "[100::1]:443"},
		{"ipv6_teredo", "tcp6", "[2001::1]:443"},
		{"ipv6_bmwg", "tcp6", "[2001:2::1]:443"},
		{"ipv6_orchid", "tcp6", "[2001:10::1]:443"},
		{"ipv6_orchidv2", "tcp6", "[2001:20::1]:443"},
		{"ipv6_docs", "tcp6", "[2001:db8::1]:443"},
		{"ipv6_6to4", "tcp6", "[2002:0a00:0001::1]:443"},

		// Custom BlockedCIDRs.
		{"custom_v4", "tcp4", "65.21.225.205:443"},
		{"custom_v6", "tcp6", "[2001:4860:4860::8888]:443"},
	}
	for _, tc := range blocked {
		t.Run("block_"+tc.name, func(t *testing.T) {
			err := c.ValidateAddress(tc.network, tc.addr)
			if !errors.Is(err, ErrBlockedAddress) {
				t.Fatalf("ValidateAddress(%q, %q) = %v, want ErrBlockedAddress", tc.network, tc.addr, err)
			}
		})
	}
}

func TestSafeHTTPClientDoRefusesRedirectsWithoutLeaking(t *testing.T) {
	const (
		reqCanary = "CANARY_REQ_TOKEN_111"
		locCanary = "CANARY_LOC_TOKEN_222"
	)
	for _, code := range []int{
		http.StatusMovedPermanently,  // 301
		http.StatusFound,             // 302
		http.StatusSeeOther,          // 303
		http.StatusTemporaryRedirect, // 307
		http.StatusPermanentRedirect, // 308
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					hdr := make(http.Header)
					hdr.Set("Location", "https://evil.example.com/steal?secret="+locCanary)
					return makeHTTPResp(code, []byte("redirecting"), hdr), nil
				}),
			})

			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
				"https://hooks.example.com/notify?sig="+reqCanary, strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if !errors.Is(err, ErrRedirectRefused) {
				t.Fatalf("status %d: err = %v, want ErrRedirectRefused", code, err)
			}
			if resp != nil {
				t.Fatalf("status %d: expected nil response on redirect error", code)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("status %d: transport called %d times, want 1 (must never follow redirect)", code, got)
			}
			var ue *url.Error
			if errors.As(err, &ue) {
				t.Fatalf("status %d: error must never wrap *url.Error: %v", code, err)
			}
			for _, leak := range []string{reqCanary, locCanary, "hooks.example.com", "evil.example.com"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("status %d: error leaked %q: %v", code, leak, err)
				}
			}
		})
	}
}

func TestSafeHTTPClientDoResponseBodyCap64KiB(t *testing.T) {
	const defaultCap = 64 << 10

	t.Run("truncates_above_64KiB", func(t *testing.T) {
		payload := bytes.Repeat([]byte("X"), defaultCap+4096)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, payload, nil), nil
			}),
		})
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://hooks.example.com/ok", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("StatusCode = %d, want 200", resp.StatusCode)
		}
		if len(resp.Body) != defaultCap {
			t.Fatalf("len(Body) = %d, want %d", len(resp.Body), defaultCap)
		}
		if !resp.Truncated {
			t.Fatal("Truncated = false, want true")
		}
		if !bytes.Equal(resp.Body, payload[:defaultCap]) {
			t.Fatal("Body prefix mismatch")
		}
	})

	t.Run("exact_64KiB_not_truncated", func(t *testing.T) {
		payload := bytes.Repeat([]byte("Y"), defaultCap)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, payload, nil), nil
			}),
		})
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://hooks.example.com/exact", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if len(resp.Body) != defaultCap || resp.Truncated {
			t.Fatalf("len=%d truncated=%v, want len=%d truncated=false", len(resp.Body), resp.Truncated, defaultCap)
		}
	})

	t.Run("custom_max_body_bytes", func(t *testing.T) {
		payload := bytes.Repeat([]byte("Z"), 512)
		client := NewSafeHTTPClient(SafeClientConfig{
			MaxBodyBytes: 128,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, payload, nil), nil
			}),
		})
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://hooks.example.com/custom", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if len(resp.Body) != 128 || !resp.Truncated {
			t.Fatalf("len=%d truncated=%v, want len=128 truncated=true", len(resp.Body), resp.Truncated)
		}
	})
}

func TestSafeHTTPClientDoValidatesURLBeforeTransport(t *testing.T) {
	var called atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		BlockedHosts: []string{"internal.example.com"},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			called.Add(1)
			return makeHTTPResp(http.StatusOK, nil, nil), nil
		}),
	})

	for _, badURL := range []string{
		"http://hooks.example.com/plain",
		"https://internal.example.com/admin",
		"https://169.254.169.254/latest/meta-data/",
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, badURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(req); !errors.Is(err, ErrURLNotAllowed) {
			t.Fatalf("Do(%q) err = %v, want ErrURLNotAllowed", badURL, err)
		}
	}
	if called.Load() != 0 {
		t.Fatalf("transport was called %d times for disallowed URLs, want 0", called.Load())
	}
}

func TestSafeHTTPClientDoCanarySecretScrubbing(t *testing.T) {
	const (
		pathCanary  = "CANARY_PATH_SECRET_AAA"
		queryCanary = "CANARY_QUERY_SECRET_BBB"
		authCanary  = "CANARY_AUTH_SECRET_CCC"
	)
	targetURL := "https://hooks.example.com/triggers/" + pathCanary + "?sig=" + queryCanary
	canaries := []string{pathCanary, queryCanary, authCanary, "hooks.example.com"}

	cases := []struct {
		name    string
		rtErr   func(*http.Request) error
		wantErr error
		timeout time.Duration
	}{
		{
			name: "deadline_exceeded",
			rtErr: func(r *http.Request) error {
				return &url.Error{
					Op:  "Post",
					URL: r.URL.String(),
					Err: context.DeadlineExceeded,
				}
			},
			wantErr: ErrTimeout,
			timeout: 50 * time.Millisecond,
		},
		{
			name: "transport_error_with_leaked_secrets",
			rtErr: func(r *http.Request) error {
				return &url.Error{
					Op:  "Post",
					URL: r.URL.String(),
					Err: errors.New("tls handshake failed auth=" + r.Header.Get("Authorization")),
				}
			},
			wantErr: ErrTransport,
		},
		{
			name: "blocked_address_wrapped_in_url_error",
			rtErr: func(r *http.Request) error {
				return &url.Error{
					Op:  "Post",
					URL: r.URL.String(),
					Err: ErrBlockedAddress,
				}
			},
			wantErr: ErrBlockedAddress,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSafeHTTPClient(SafeClientConfig{
				Timeout: tc.timeout,
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return nil, tc.rtErr(r)
				}),
			})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, targetURL, strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+authCanary)

			resp, err := client.Do(req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Do(%s) err = %v, want %v", tc.name, err, tc.wantErr)
			}
			if resp != nil {
				t.Fatalf("Do(%s) expected nil response", tc.name)
			}
			var ue *url.Error
			if errors.As(err, &ue) {
				t.Fatalf("Do(%s) error must NEVER wrap *url.Error: %v", tc.name, err)
			}
			msg := err.Error()
			for _, leak := range canaries {
				if strings.Contains(msg, leak) {
					t.Fatalf("Do(%s) error leaked %q: %q", tc.name, leak, msg)
				}
			}
		})
	}
}
