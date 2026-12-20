package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countingReadCloser struct {
	remaining int64
	bytesRead int64
	closed    bool
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > c.remaining {
		n = c.remaining
	}
	for i := range n {
		p[i] = 'X'
	}
	c.remaining -= n
	c.bytesRead += n
	return int(n), nil
}

func (c *countingReadCloser) Close() error {
	c.closed = true
	return nil
}

type errReadCloser struct {
	err    error
	closed bool
}

func (e *errReadCloser) Read(_ []byte) (int, error) {
	return 0, e.err
}

func (e *errReadCloser) Close() error {
	e.closed = true
	return nil
}

func TestErrResponseTooLargeSentinelDistinct(t *testing.T) {
	if ErrResponseTooLarge == nil {
		t.Fatal("ErrResponseTooLarge is nil")
	}
	others := []error{
		ErrURLNotAllowed,
		ErrBlockedAddress,
		ErrRedirectRefused,
		ErrTimeout,
		ErrTransport,
	}
	for _, other := range others {
		if errors.Is(ErrResponseTooLarge, other) || errors.Is(other, ErrResponseTooLarge) {
			t.Fatalf("ErrResponseTooLarge collides with %v", other)
		}
	}
}

func TestSafeHTTPClientDoWithMaxBodyAllowsBodyWithinAndAtLimit(t *testing.T) {
	cases := []struct {
		name     string
		maxBytes int64
		bodyLen  int
	}{
		{"empty_body", 1024, 0},
		{"below_limit", 1024, 512},
		{"exact_128KiB", 128 << 10, 128 << 10},
		{"exact_512KiB", 512 << 10, 512 << 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("A"), tc.bodyLen)
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hdr := make(http.Header)
					hdr.Set("Content-Type", "application/json")
					return makeHTTPResp(http.StatusOK, payload, hdr), nil
				}),
			})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acme.atlassian.net/rest/api/3/issue/createmeta", nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := client.DoWithMaxBody(req, tc.maxBytes)
			if err != nil {
				t.Fatalf("DoWithMaxBody(max=%d, len=%d) error = %v, want nil", tc.maxBytes, tc.bodyLen, err)
			}
			if resp == nil {
				t.Fatal("DoWithMaxBody returned nil response")
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("StatusCode = %d, want 200", resp.StatusCode)
			}
			if resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", resp.Header.Get("Content-Type"))
			}
			if resp.Truncated {
				t.Fatal("Truncated = true, want false")
			}
			if !bytes.Equal(resp.Body, payload) {
				t.Fatalf("len(Body) = %d, want exact %d-byte payload", len(resp.Body), len(payload))
			}
		})
	}
}

func TestSafeHTTPClientDoWithMaxBodyOverridesSmallerClientDefault(t *testing.T) {
	const limit = 128 << 10
	payload := bytes.Repeat([]byte("B"), limit)
	client := NewSafeHTTPClient(SafeClientConfig{
		MaxBodyBytes: 64,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, payload, nil), nil
		}),
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acme.atlassian.net/rest/api/3/fields", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.DoWithMaxBody(req, limit)
	if err != nil {
		t.Fatalf("DoWithMaxBody error = %v, want nil", err)
	}
	if resp.Truncated || !bytes.Equal(resp.Body, payload) {
		t.Fatalf("len=%d truncated=%v, want full %d-byte body without truncation", len(resp.Body), resp.Truncated, limit)
	}
}

func TestSafeHTTPClientDoWithMaxBodyRejectsBodyExceedingLimit(t *testing.T) {
	const urlCanary = "CANARY_MAXBODY_SECRET_999"
	cases := []struct {
		name     string
		maxBytes int64
		bodyLen  int
		status   int
	}{
		{"1025_bytes_over_1024", 1024, 1025, http.StatusOK},
		{"128KiB_plus_1", 128 << 10, (128 << 10) + 1, http.StatusOK},
		{"512KiB_plus_1", 512 << 10, (512 << 10) + 1, http.StatusOK},
		{"non_2xx_over_limit", 1024, 1025, http.StatusInternalServerError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("X"), tc.bodyLen)
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(tc.status, payload, nil), nil
				}),
			})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				"https://acme.atlassian.net/rest/api/3/meta?token="+urlCanary, nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := client.DoWithMaxBody(req, tc.maxBytes)
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("DoWithMaxBody(max=%d, len=%d) err = %v, want ErrResponseTooLarge", tc.maxBytes, tc.bodyLen, err)
			}
			if resp != nil {
				t.Fatalf("DoWithMaxBody(max=%d, len=%d) returned non-nil resp (len=%d, truncated=%v), want nil",
					tc.maxBytes, tc.bodyLen, len(resp.Body), resp.Truncated)
			}
			for _, leak := range []string{urlCanary, "acme.atlassian.net"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("ErrResponseTooLarge leaked %q: %v", leak, err)
				}
			}
		})
	}
}

func TestSafeHTTPClientDoWithMaxBodyBoundsReadAndClosesBodyOnOversizedResponse(t *testing.T) {
	cases := []struct {
		name         string
		requestedMax int64
		clampedLimit int64
	}{
		{"small_limit_1024", 1024, 1024},
		{"clamped_ceiling_1MiB", 1 << 20, 512 << 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := &countingReadCloser{remaining: 4 << 20}
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       rc,
					}, nil
				}),
			})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acme.atlassian.net/stream", nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := client.DoWithMaxBody(req, tc.requestedMax)
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("DoWithMaxBody(max=%d) err = %v, want ErrResponseTooLarge", tc.requestedMax, err)
			}
			if resp != nil {
				t.Fatalf("DoWithMaxBody(max=%d) returned non-nil resp", tc.requestedMax)
			}
			if rc.bytesRead > tc.clampedLimit+1 {
				t.Fatalf("read %d bytes from response body, want at most %d", rc.bytesRead, tc.clampedLimit+1)
			}
			if !rc.closed {
				t.Fatal("response body was not closed on ErrResponseTooLarge")
			}
		})
	}
}

func TestSafeHTTPClientDoWithMaxBodyClampsUpperBoundTo512KiB(t *testing.T) {
	const ceiling = 512 << 10

	for _, reqCase := range []struct {
		name         string
		requestedMax int64
	}{
		{"1MiB", 1 << 20},
		{"MaxInt64", math.MaxInt64},
	} {
		t.Run(reqCase.name+"/512KiB_succeeds", func(t *testing.T) {
			payload := bytes.Repeat([]byte("C"), ceiling)
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusOK, payload, nil), nil
				}),
			})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acme.atlassian.net/ok", nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := client.DoWithMaxBody(req, reqCase.requestedMax)
			if err != nil {
				t.Fatalf("DoWithMaxBody(%s) on 512KiB body error = %v, want nil", reqCase.name, err)
			}
			if resp == nil || resp.Truncated || !bytes.Equal(resp.Body, payload) {
				t.Fatalf("unexpected response: resp=%v", resp)
			}
		})

		t.Run(reqCase.name+"/512KiB_plus_1_rejected", func(t *testing.T) {
			payload := bytes.Repeat([]byte("D"), ceiling+1)
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusOK, payload, nil), nil
				}),
			})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acme.atlassian.net/too-big", nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := client.DoWithMaxBody(req, reqCase.requestedMax)
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("DoWithMaxBody(%s) on 512KiB+1 body err = %v, want ErrResponseTooLarge", reqCase.name, err)
			}
			if resp != nil {
				t.Fatalf("DoWithMaxBody(%s) on 512KiB+1 returned non-nil resp", reqCase.name)
			}
		})
	}
}

func TestSafeHTTPClientDoWithMaxBodyClampsLowerBoundTo1Byte(t *testing.T) {
	for _, requestedMax := range []int64{1, 0, -1, -10} {
		for _, tc := range []struct {
			name    string
			body    []byte
			wantErr error
		}{
			{"empty_body_allowed", nil, nil},
			{"1_byte_allowed", []byte("Z"), nil},
			{"2_bytes_rejected", []byte("ZZ"), ErrResponseTooLarge},
		} {
			t.Run(fmt.Sprintf("max_%d/%s", requestedMax, tc.name), func(t *testing.T) {
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						return makeHTTPResp(http.StatusOK, tc.body, nil), nil
					}),
				})
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acme.atlassian.net/small", nil)
				if err != nil {
					t.Fatal(err)
				}

				resp, err := client.DoWithMaxBody(req, requestedMax)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("DoWithMaxBody(max=%d, len=%d) err = %v, want %v", requestedMax, len(tc.body), err, tc.wantErr)
					}
					if resp != nil {
						t.Fatalf("DoWithMaxBody(max=%d, len=%d) returned non-nil resp", requestedMax, len(tc.body))
					}
					return
				}
				if err != nil {
					t.Fatalf("DoWithMaxBody(max=%d, len=%d) err = %v, want nil", requestedMax, len(tc.body), err)
				}
				if resp == nil || resp.Truncated || !bytes.Equal(resp.Body, tc.body) {
					t.Fatalf("DoWithMaxBody(max=%d, len=%d) unexpected resp: %+v", requestedMax, len(tc.body), resp)
				}
			})
		}
	}
}

func TestSafeHTTPClientDoWithMaxBodyValidatesURLBeforeTransport(t *testing.T) {
	const canary = "CANARY_DISALLOWED_URL_555"
	var called atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		BlockedHosts: []string{"internal.example.com"},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			called.Add(1)
			return makeHTTPResp(http.StatusOK, []byte("ok"), nil), nil
		}),
	})

	if resp, err := client.DoWithMaxBody(nil, 1024); !errors.Is(err, ErrURLNotAllowed) || resp != nil {
		t.Fatalf("DoWithMaxBody(nil) = (%v, %v), want (nil, ErrURLNotAllowed)", resp, err)
	}
	if resp, err := client.DoWithMaxBody(&http.Request{}, 1024); !errors.Is(err, ErrURLNotAllowed) || resp != nil {
		t.Fatalf("DoWithMaxBody(nil URL) = (%v, %v), want (nil, ErrURLNotAllowed)", resp, err)
	}

	for _, badURL := range []string{
		"http://hooks.example.com/" + canary,
		"https://internal.example.com/" + canary,
		"https://169.254.169.254/latest/" + canary,
		"https://[::1]/" + canary,
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, badURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.DoWithMaxBody(req, 128<<10)
		if !errors.Is(err, ErrURLNotAllowed) {
			t.Fatalf("DoWithMaxBody(%q) err = %v, want ErrURLNotAllowed", badURL, err)
		}
		if resp != nil {
			t.Fatalf("DoWithMaxBody(%q) returned non-nil resp", badURL)
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("DoWithMaxBody(%q) leaked canary: %v", badURL, err)
		}
	}
	if got := called.Load(); got != 0 {
		t.Fatalf("transport called %d times for disallowed URLs, want 0", got)
	}
}

func TestSafeHTTPClientDoWithMaxBodyRefusesRedirectsWithoutLeaking(t *testing.T) {
	const (
		reqCanary = "CANARY_MAXBODY_REQ_111"
		locCanary = "CANARY_MAXBODY_LOC_222"
	)
	for _, code := range []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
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
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				"https://acme.atlassian.net/rest/api/3/meta?sig="+reqCanary, nil)
			if err != nil {
				t.Fatal(err)
			}

			// Limit is smaller than the redirect body so 3xx refusal must happen before body reading.
			resp, err := client.DoWithMaxBody(req, 4)
			if !errors.Is(err, ErrRedirectRefused) {
				t.Fatalf("status %d: err = %v, want ErrRedirectRefused", code, err)
			}
			if resp != nil {
				t.Fatalf("status %d: expected nil response", code)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("status %d: transport called %d times, want 1", code, got)
			}
			var ue *url.Error
			if errors.As(err, &ue) {
				t.Fatalf("status %d: error must not wrap *url.Error: %v", code, err)
			}
			for _, leak := range []string{reqCanary, locCanary, "acme.atlassian.net", "evil.example.com"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("status %d: error leaked %q: %v", code, leak, err)
				}
			}
		})
	}
}

func TestSafeHTTPClientDoWithMaxBodyScrubsTransportErrors(t *testing.T) {
	const (
		pathCanary  = "CANARY_MAXBODY_PATH_AAA"
		queryCanary = "CANARY_MAXBODY_QUERY_BBB"
		authCanary  = "CANARY_MAXBODY_AUTH_CCC"
	)
	targetURL := "https://acme.atlassian.net/rest/" + pathCanary + "?sig=" + queryCanary
	canaries := []string{pathCanary, queryCanary, authCanary, "acme.atlassian.net"}

	cases := []struct {
		name      string
		roundTrip func(*http.Request) (*http.Response, error, *errReadCloser)
		wantErr   error
		timeout   time.Duration
	}{
		{
			name: "deadline_exceeded",
			roundTrip: func(r *http.Request) (*http.Response, error, *errReadCloser) {
				return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: context.DeadlineExceeded}, nil
			},
			wantErr: ErrTimeout,
			timeout: 50 * time.Millisecond,
		},
		{
			name: "transport_error_with_leaked_secrets",
			roundTrip: func(r *http.Request) (*http.Response, error, *errReadCloser) {
				return nil, &url.Error{
					Op:  "Get",
					URL: r.URL.String(),
					Err: errors.New("tls handshake failed auth=" + r.Header.Get("Authorization")),
				}, nil
			},
			wantErr: ErrTransport,
		},
		{
			name: "blocked_address_wrapped_in_url_error",
			roundTrip: func(r *http.Request) (*http.Response, error, *errReadCloser) {
				return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: ErrBlockedAddress}, nil
			},
			wantErr: ErrBlockedAddress,
		},
		{
			name: "body_read_deadline_exceeded_with_leaked_secrets",
			roundTrip: func(r *http.Request) (*http.Response, error, *errReadCloser) {
				rc := &errReadCloser{
					err: &url.Error{
						Op:  "Read",
						URL: r.URL.String(),
						Err: fmt.Errorf("body timeout auth=%s: %w", r.Header.Get("Authorization"), context.DeadlineExceeded),
					},
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       rc,
				}, nil, rc
			},
			wantErr: ErrTimeout,
		},
		{
			name: "body_read_error_with_leaked_secrets",
			roundTrip: func(r *http.Request) (*http.Response, error, *errReadCloser) {
				rc := &errReadCloser{
					err: &url.Error{
						Op:  "Read",
						URL: r.URL.String(),
						Err: errors.New("unexpected EOF auth=" + r.Header.Get("Authorization")),
					},
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       rc,
				}, nil, rc
			},
			wantErr: ErrTransport,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var bodyRC *errReadCloser
			client := NewSafeHTTPClient(SafeClientConfig{
				Timeout: tc.timeout,
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp, err, rc := tc.roundTrip(r)
					bodyRC = rc
					return resp, err
				}),
			})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+authCanary)

			resp, err := client.DoWithMaxBody(req, 128<<10)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("DoWithMaxBody(%s) err = %v, want %v", tc.name, err, tc.wantErr)
			}
			if resp != nil {
				t.Fatalf("DoWithMaxBody(%s) expected nil resp", tc.name)
			}
			if bodyRC != nil && !bodyRC.closed {
				t.Fatalf("DoWithMaxBody(%s) did not close response body on read error", tc.name)
			}
			var ue *url.Error
			if errors.As(err, &ue) {
				t.Fatalf("DoWithMaxBody(%s) error must not wrap *url.Error: %v", tc.name, err)
			}
			for _, leak := range canaries {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("DoWithMaxBody(%s) leaked %q: %q", tc.name, leak, err.Error())
				}
			}
		})
	}
}

func TestSafeHTTPClientDoPreserves64KiBTruncationAfterDoWithMaxBody(t *testing.T) {
	const defaultCap = 64 << 10
	bigBody := bytes.Repeat([]byte("M"), 128<<10)
	overDefault := bytes.Repeat([]byte("T"), defaultCap+1)

	var callCount atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if callCount.Add(1) == 1 {
				return makeHTTPResp(http.StatusOK, bigBody, nil), nil
			}
			return makeHTTPResp(http.StatusOK, overDefault, nil), nil
		}),
	})

	req1, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acme.atlassian.net/meta", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp1, err := client.DoWithMaxBody(req1, 128<<10)
	if err != nil {
		t.Fatalf("DoWithMaxBody: %v", err)
	}
	if len(resp1.Body) != len(bigBody) || resp1.Truncated {
		t.Fatalf("DoWithMaxBody len=%d truncated=%v, want %d false", len(resp1.Body), resp1.Truncated, len(bigBody))
	}

	req2, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://hooks.example.com/notify", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("Do after DoWithMaxBody returned error = %v, want truncated response with nil err", err)
	}
	if len(resp2.Body) != defaultCap || !resp2.Truncated {
		t.Fatalf("Do len=%d truncated=%v, want len=%d truncated=true", len(resp2.Body), resp2.Truncated, defaultCap)
	}
	if !bytes.Equal(resp2.Body, overDefault[:defaultCap]) {
		t.Fatal("Do body prefix mismatch")
	}
}
