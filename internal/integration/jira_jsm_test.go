package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
)

const (
	testNucleixCloudID = "564480b4-007f-40f3-b439-190b8929e081"
	testNucleixHost    = "nucleix.atlassian.net"
	testCanaryEmail    = "canary-jsm-bot@nucleix.example"
	testCanaryToken    = "canary-jsm-token-998877"
)

func testJiraAuthCanaries() (email, token, basic string) {
	return testCanaryEmail, testCanaryToken, base64.StdEncoding.EncodeToString([]byte(testCanaryEmail + ":" + testCanaryToken))
}

func makeJiraTestConfig(t *testing.T, siteHost, apiBaseURL string, labelsSupported *bool) ([]byte, []byte) {
	t.Helper()
	origin := "https://" + siteHost
	cfg := map[string]any{
		"site_host":       siteHost,
		"origin":          origin,
		"browse_base_url": origin,
	}
	if apiBaseURL != "" {
		cfg["api_base_url"] = apiBaseURL
	}
	if labelsSupported != nil {
		cfg["labels_supported"] = *labelsSupported
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal test jira config: %v", err)
	}
	secBytes, err := json.Marshal(map[string]string{
		"email":     testCanaryEmail,
		"api_token": testCanaryToken,
	})
	if err != nil {
		t.Fatalf("marshal test jira secrets: %v", err)
	}
	return cfgBytes, secBytes
}

func makeOver512KiBJSONBody() []byte {
	prefix := []byte(`{"values":[],"pad":"`)
	suffix := []byte(`"}`)
	padLen := (512 << 10) + 1 - len(prefix) - len(suffix)
	var buf bytes.Buffer
	buf.Grow((512 << 10) + 1)
	buf.Write(prefix)
	buf.Write(bytes.Repeat([]byte("A"), padLen))
	buf.Write(suffix)
	return buf.Bytes()
}

// ---------------------------------------------------------------------------
// 1. Typed Sentinel Errors & Config / jsmBase Derivation
// ---------------------------------------------------------------------------

func TestJiraJSMSentinelErrorsDistinct(t *testing.T) {
	sentinels := []error{
		ErrAuthFailed,
		ErrJSMScopeOrPermission,
		ErrUpstreamUnavailable,
		ErrResponseTooLarge,
		ErrInvalidNodeParams,
		ErrInvalidConfig,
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

func TestJiraConfigPersistsNoNewFields(t *testing.T) {
	p := NewJiraProvider()
	vc, err := p.ValidateConnection(ConnectionInput{
		Name:     "Nucleix Jira",
		SiteHost: testNucleixHost,
		Email:    testCanaryEmail,
		APIToken: config.Secret(testCanaryToken),
	})
	if err != nil {
		t.Fatalf("ValidateConnection: %v", err)
	}

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Path == "/_edge/tenant_info":
				return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"`+testNucleixCloudID+`"}`), nil), nil
			case strings.HasSuffix(r.URL.Path, "/project/search"):
				return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"key":"ITHELP"}]}`), nil), nil
			case strings.Contains(r.URL.Path, "/createmeta/") && strings.HasSuffix(r.URL.Path, "/issuetypes"):
				return makeHTTPResp(http.StatusOK, []byte(`{"issueTypes":[{"id":"10001","name":"Task"}],"values":[{"id":"10001","name":"Task"}],"isLast":true}`), nil), nil
			case strings.Contains(r.URL.Path, "/createmeta/") && strings.Contains(r.URL.Path, "/issuetypes/"):
				return makeHTTPResp(http.StatusOK, []byte(`{"fields":[{"fieldId":"labels","key":"labels"}],"values":[{"fieldId":"labels","key":"labels"}],"isLast":true}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	tr, err := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
	if err != nil || !tr.OK {
		t.Fatalf("TestConnection = (tr=%+v, err=%v), want OK", tr, err)
	}

	allowed := map[string]bool{
		"site_host":        true,
		"origin":           true,
		"api_base_url":     true,
		"browse_base_url":  true,
		"labels_supported": true,
	}
	for label, raw := range map[string][]byte{
		"ValidateConnection": vc.ConfigJSON,
		"TestConnection":     tr.UpdatedConfigJSON,
	} {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal %s config: %v", label, err)
		}
		for k := range obj {
			if !allowed[k] {
				t.Fatalf("%s persisted unexpected jiraConfig field %q (full=%s)", label, k, string(raw))
			}
		}
	}
}

func TestJiraJSMBaseDerivationScopedAndClassic(t *testing.T) {
	cases := []struct {
		name         string
		apiBaseURL   string
		wantJSMHost  string
		wantJSMPrefx string
	}{
		{
			name:         "scoped_api_base",
			apiBaseURL:   "https://api.atlassian.com/ex/jira/" + testNucleixCloudID + "/rest/api/3",
			wantJSMHost:  "api.atlassian.com",
			wantJSMPrefx: "/ex/jira/" + testNucleixCloudID + "/rest/servicedeskapi/",
		},
		{
			name:         "classic_explicit_api_base",
			apiBaseURL:   "https://" + testNucleixHost + "/rest/api/3",
			wantJSMHost:  testNucleixHost,
			wantJSMPrefx: "/rest/servicedeskapi/",
		},
		{
			name:         "classic_empty_api_base_defaults_to_browse_base",
			apiBaseURL:   "",
			wantJSMHost:  testNucleixHost,
			wantJSMPrefx: "/rest/servicedeskapi/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotHost, gotPath string
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					gotHost = r.URL.Host
					gotPath = r.URL.Path
					return makeHTTPResp(http.StatusOK, []byte(`{"size":1,"start":0,"limit":50,"isLastPage":true,"values":[{"id":"1","serviceDeskId":"2","name":"Get IT help","description":"Help"}]}`), nil), nil
				}),
			})
			cfg, sec := makeJiraTestConfig(t, testNucleixHost, tc.apiBaseURL, nil)
			rts, err := ListJSMRequestTypes(context.Background(), client, cfg, sec, "2")
			if err != nil {
				t.Fatalf("ListJSMRequestTypes: %v", err)
			}
			if len(rts) != 1 || rts[0].ID != "1" {
				t.Fatalf("unexpected request types: %+v", rts)
			}
			if gotHost != tc.wantJSMHost || !strings.HasPrefix(gotPath, tc.wantJSMPrefx) {
				t.Fatalf("JSM request hit host=%q path=%q, want host=%q prefix=%q", gotHost, gotPath, tc.wantJSMHost, tc.wantJSMPrefx)
			}
		})
	}
}

func TestJiraMetadataRejectsTamperedConfigZeroHTTPCalls(t *testing.T) {
	_, sec := makeJiraTestConfig(t, testNucleixHost, "", nil)
	badConfigs := []struct {
		name string
		cfg  string
	}{
		{
			name: "attacker_api_base",
			cfg:  `{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net","api_base_url":"https://attacker.example/rest/api/3"}`,
		},
		{
			name: "cross_tenant_api_base",
			cfg:  `{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net","api_base_url":"https://other.atlassian.net/rest/api/3"}`,
		},
		{
			name: "non_uuid_scoped_api_base",
			cfg:  `{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net","api_base_url":"https://api.atlassian.com/ex/jira/not-a-uuid/rest/api/3"}`,
		},
		{
			name: "wrong_suffix_servicedeskapi_in_api_base",
			cfg:  `{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net","api_base_url":"https://nucleix.atlassian.net/rest/servicedeskapi"}`,
		},
		{
			name: "mismatched_origin",
			cfg:  `{"site_host":"nucleix.atlassian.net","origin":"https://other.atlassian.net","api_base_url":"https://nucleix.atlassian.net/rest/api/3"}`,
		},
		{
			name: "malformed_json",
			cfg:  `{not-json`,
		},
	}

	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{}`), nil), nil
				}),
			})
			cfg := []byte(tc.cfg)

			if _, err := ListJiraSpaces(context.Background(), client, cfg, sec); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("ListJiraSpaces err = %v, want ErrInvalidConfig", err)
			}
			if _, err := ListJiraIssueTypes(context.Background(), client, cfg, sec, "ITHELP"); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("ListJiraIssueTypes err = %v, want ErrInvalidConfig", err)
			}
			if _, err := InspectJiraIssueTypeCreateFields(context.Background(), client, cfg, sec, "ITHELP", "10001"); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("InspectJiraIssueTypeCreateFields err = %v, want ErrInvalidConfig", err)
			}
			if _, err := ListJSMRequestTypes(context.Background(), client, cfg, sec, "2"); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("ListJSMRequestTypes err = %v, want ErrInvalidConfig", err)
			}
			if _, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "1"); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("ListJSMRequestTypeFields err = %v, want ErrInvalidConfig", err)
			}
			if calls.Load() != 0 {
				t.Fatalf("tampered config made %d HTTP calls, want 0", calls.Load())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. ListJiraSpaces
// ---------------------------------------------------------------------------

func TestListJiraSpacesCensusFixturesAndServiceDeskEnrichment(t *testing.T) {
	scopedBase := "https://api.atlassian.com/ex/jira/" + testNucleixCloudID + "/rest/api/3"
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, scopedBase, nil)
	_, _, basicCanary := testJiraAuthCanaries()

	var sawProjectSearch, sawServiceDesk bool
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Basic "+basicCanary {
				t.Errorf("missing or wrong Authorization header on %s", r.URL.Path)
			}
			switch r.URL.Path {
			case "/ex/jira/" + testNucleixCloudID + "/rest/api/3/project/search":
				sawProjectSearch = true
				q := r.URL.Query()
				if q.Get("status") != "live" || q.Get("action") != "create" || q.Get("maxResults") != "50" || q.Get("startAt") != "0" {
					t.Errorf("unexpected /project/search query: %s", r.URL.RawQuery)
				}
				return makeHTTPResp(http.StatusOK, []byte(`{
					"self": "https://evil.example/self",
					"nextPage": "https://evil.example/next",
					"startAt": 0,
					"maxResults": 50,
					"total": 5,
					"isLast": true,
					"values": [
						{"key":"ITHELP","name":"IT Helpdesk","projectTypeKey":"service_desk"},
						{"key":"NXLIMS","name":"Nucleix LIMS","projectTypeKey":"service_desk"},
						{"key":"CLOPS","name":"Clinical Ops","projectTypeKey":"service_desk"},
						{"key":"ITTEST","name":"IT Test","projectTypeKey":"service_desk"},
						{"key":"ZAM","name":"IT Agent Meta","projectTypeKey":"software"}
					]
				}`), nil), nil
			case "/ex/jira/" + testNucleixCloudID + "/rest/servicedeskapi/servicedesk":
				sawServiceDesk = true
				q := r.URL.Query()
				if q.Get("start") != "0" || q.Get("limit") != "50" {
					t.Errorf("unexpected /servicedesk query: %s", r.URL.RawQuery)
				}
				return makeHTTPResp(http.StatusOK, []byte(`{
					"size": 4,
					"start": 0,
					"limit": 50,
					"isLastPage": true,
					"_links": {"next": "https://evil.example/sd-next"},
					"values": [
						{"id":"2","projectKey":"ITHELP","projectName":"IT Helpdesk"},
						{"id":"9","projectKey":"NXLIMS","projectName":"Nucleix LIMS"},
						{"id":"44","projectKey":"CLOPS","projectName":"Clinical Ops"},
						{"id":"77","projectKey":"ITTEST","projectName":"IT Test"}
					]
				}`), nil), nil
			default:
				t.Errorf("unexpected request URL: %s", r.URL.String())
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	var res JiraSpacesResult
	var err error
	res, err = ListJiraSpaces(context.Background(), client, cfg, sec)
	if err != nil {
		t.Fatalf("ListJiraSpaces: %v", err)
	}
	if !sawProjectSearch || !sawServiceDesk {
		t.Fatalf("expected both /project/search (%v) and /servicedesk (%v) calls", sawProjectSearch, sawServiceDesk)
	}
	if res.Truncated {
		t.Fatal("Truncated = true, want false")
	}
	if res.JSMScopeDenied {
		t.Fatal("JSMScopeDenied = true, want false")
	}
	if len(res.Spaces) != 5 {
		t.Fatalf("len(Spaces) = %d, want 5", len(res.Spaces))
	}

	byKey := make(map[string]JiraSpace, len(res.Spaces))
	for _, sp := range res.Spaces {
		byKey[sp.Key] = sp
	}
	want := []JiraSpace{
		{Key: "ITHELP", Name: "IT Helpdesk", ProjectTypeKey: "service_desk", IsJSM: true, ServiceDeskID: "2"},
		{Key: "NXLIMS", Name: "Nucleix LIMS", ProjectTypeKey: "service_desk", IsJSM: true, ServiceDeskID: "9"},
		{Key: "CLOPS", Name: "Clinical Ops", ProjectTypeKey: "service_desk", IsJSM: true, ServiceDeskID: "44"},
		{Key: "ITTEST", Name: "IT Test", ProjectTypeKey: "service_desk", IsJSM: true, ServiceDeskID: "77"},
		{Key: "ZAM", Name: "IT Agent Meta", ProjectTypeKey: "software", IsJSM: false, ServiceDeskID: ""},
	}
	for _, w := range want {
		got, ok := byKey[w.Key]
		if !ok {
			t.Fatalf("missing space %q", w.Key)
		}
		if got != w {
			t.Fatalf("space %q = %+v, want %+v", w.Key, got, w)
		}
	}
}

func TestListJiraSpacesManualPaginationAndIgnoresRemoteNextURL(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	var seenStarts []string
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != testNucleixHost {
				t.Fatalf("followed untrusted remote host: %s", r.URL.String())
			}
			if strings.HasSuffix(r.URL.Path, "/servicedesk") {
				return makeHTTPResp(http.StatusOK, []byte(`{"size":0,"start":0,"limit":50,"isLastPage":true,"values":[]}`), nil), nil
			}
			if !strings.HasSuffix(r.URL.Path, "/project/search") {
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
			startAt := r.URL.Query().Get("startAt")
			seenStarts = append(seenStarts, startAt)
			if startAt == "0" {
				items := make([]map[string]string, 50)
				for i := range items {
					items[i] = map[string]string{
						"key":            fmt.Sprintf("P%02d", i),
						"name":           fmt.Sprintf("Project %d", i),
						"projectTypeKey": "software",
					}
				}
				body, _ := json.Marshal(map[string]any{
					"self":       "https://evil.example/self-0",
					"nextPage":   "https://evil.example/steal-page-2",
					"startAt":    0,
					"maxResults": 50,
					"total":      52,
					"isLast":     false,
					"values":     items,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}
			if startAt == "50" {
				body := []byte(`{"self":"https://evil.example/self-1","startAt":50,"maxResults":50,"total":52,"isLast":true,"values":[{"key":"P50","name":"Project 50","projectTypeKey":"software"},{"key":"P51","name":"Project 51","projectTypeKey":"business"}]}`)
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}
			t.Fatalf("unexpected startAt=%q", startAt)
			return nil, nil
		}),
	})

	var res JiraSpacesResult
	var err error
	res, err = ListJiraSpaces(context.Background(), client, cfg, sec)
	if err != nil {
		t.Fatalf("ListJiraSpaces: %v", err)
	}
	if res.Truncated {
		t.Fatal("Truncated = true, want false when page 2 has isLast=true")
	}
	if len(res.Spaces) != 52 {
		t.Fatalf("len(Spaces) = %d, want 52", len(res.Spaces))
	}
	if strings.Join(seenStarts, ",") != "0,50" {
		t.Fatalf("startAt sequence = %v, want [0 50]", seenStarts)
	}
}

func TestListJiraSpacesSetsTruncatedAfterFourPages(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	var pageCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/servicedesk") {
				return makeHTTPResp(http.StatusOK, []byte(`{"size":0,"start":0,"limit":50,"isLastPage":true,"values":[]}`), nil), nil
			}
			if !strings.HasSuffix(r.URL.Path, "/project/search") {
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
			n := int(pageCalls.Add(1)) - 1
			wantStart := strconv.Itoa(n * 50)
			if got := r.URL.Query().Get("startAt"); got != wantStart {
				t.Errorf("page %d startAt = %q, want %q", n, got, wantStart)
			}
			items := make([]map[string]string, 50)
			for i := range items {
				idx := n*50 + i
				items[i] = map[string]string{
					"key":            fmt.Sprintf("PRJ%03d", idx),
					"name":           fmt.Sprintf("Project %d", idx),
					"projectTypeKey": "software",
				}
			}
			body, _ := json.Marshal(map[string]any{
				"nextPage":   "https://evil.example/never",
				"startAt":    n * 50,
				"maxResults": 50,
				"total":      250,
				"isLast":     false,
				"values":     items,
			})
			return makeHTTPResp(http.StatusOK, body, nil), nil
		}),
	})

	var res JiraSpacesResult
	var err error
	res, err = ListJiraSpaces(context.Background(), client, cfg, sec)
	if err != nil {
		t.Fatalf("ListJiraSpaces: %v", err)
	}
	if pageCalls.Load() != 4 {
		t.Fatalf("/project/search calls = %d, want 4", pageCalls.Load())
	}
	if len(res.Spaces) != 200 {
		t.Fatalf("len(Spaces) = %d, want 200", len(res.Spaces))
	}
	if !res.Truncated {
		t.Fatal("Truncated = false, want true when !isLast after 4 pages")
	}
}

func TestListJiraSpacesServiceDeskPaginationUpToFourPages(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	var sdCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/project/search"):
				return makeHTTPResp(http.StatusOK, []byte(`{
					"startAt":0,"maxResults":50,"total":1,"isLast":true,
					"values":[{"key":"ITTEST","name":"IT Test","projectTypeKey":"service_desk"}]
				}`), nil), nil
			case strings.HasSuffix(r.URL.Path, "/servicedesk"):
				if r.URL.Host != testNucleixHost {
					t.Fatalf("followed untrusted servicedesk link: %s", r.URL.String())
				}
				n := int(sdCalls.Add(1)) - 1
				if got := r.URL.Query().Get("start"); got != strconv.Itoa(n*50) {
					t.Errorf("servicedesk page %d start = %q, want %d", n, got, n*50)
				}
				if got := r.URL.Query().Get("limit"); got != "50" {
					t.Errorf("servicedesk limit = %q, want 50", got)
				}
				vals := make([]map[string]string, 50)
				for i := range vals {
					vals[i] = map[string]string{
						"id":         strconv.Itoa(n*50 + i + 1),
						"projectKey": fmt.Sprintf("SD%03d", n*50+i),
					}
				}
				if n == 3 {
					vals[49] = map[string]string{"id": "77", "projectKey": "ITTEST"}
				}
				body, _ := json.Marshal(map[string]any{
					"size":       50,
					"start":      n * 50,
					"limit":      50,
					"isLastPage": false,
					"_links":     map[string]string{"next": "https://evil.example/sd-next"},
					"values":     vals,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	var res JiraSpacesResult
	var err error
	res, err = ListJiraSpaces(context.Background(), client, cfg, sec)
	if err != nil {
		t.Fatalf("ListJiraSpaces: %v", err)
	}
	if sdCalls.Load() != 4 {
		t.Fatalf("/servicedesk calls = %d, want 4 (hard page cap)", sdCalls.Load())
	}
	if len(res.Spaces) != 1 || res.Spaces[0].ServiceDeskID != "77" {
		t.Fatalf("expected ITTEST ServiceDeskID=77 from page 4, got %+v", res.Spaces)
	}
}

func TestListJiraSpacesAuth401ReturnsErrAuthFailed(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	email, token, basic := testJiraAuthCanaries()

	t.Run("project_search_401", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusUnauthorized, []byte("bad creds "+email+" "+token+" "+basic), nil), nil
			}),
		})
		_, err := ListJiraSpaces(context.Background(), client, cfg, sec)
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("err = %v, want ErrAuthFailed", err)
		}
		assertNoCanary(t, "ListJiraSpaces 401", err.Error(), email, token, basic)
	})

	t.Run("servicedesk_401", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/project/search") {
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"key":"ITHELP","name":"IT Helpdesk","projectTypeKey":"service_desk"}]}`), nil), nil
				}
				return makeHTTPResp(http.StatusUnauthorized, []byte("bad jsm creds "+token), nil), nil
			}),
		})
		_, err := ListJiraSpaces(context.Background(), client, cfg, sec)
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("err = %v, want ErrAuthFailed", err)
		}
		assertNoCanary(t, "ListJiraSpaces servicedesk 401", err.Error(), email, token, basic)
	})
}

func TestListJiraSpacesServiceDesk403SetsJSMScopeDeniedWithoutFailing(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/project/search") {
				return makeHTTPResp(http.StatusOK, []byte(`{
					"isLast": true,
					"values": [
						{"key":"ITHELP","name":"IT Helpdesk","projectTypeKey":"service_desk"},
						{"key":"ZAM","name":"IT Agent Meta","projectTypeKey":"software"}
					]
				}`), nil), nil
			}
			if strings.HasSuffix(r.URL.Path, "/servicedesk") {
				return makeHTTPResp(http.StatusForbidden, []byte(`{"errorMessage":"missing read:servicedesk:jira-service-management scope"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNotFound, nil, nil), nil
		}),
	})

	var res JiraSpacesResult
	var err error
	res, err = ListJiraSpaces(context.Background(), client, cfg, sec)
	if err != nil {
		t.Fatalf("ListJiraSpaces must not fail on /servicedesk 403, got err=%v", err)
	}
	if !res.JSMScopeDenied {
		t.Fatal("JSMScopeDenied = false, want true")
	}
	if len(res.Spaces) != 2 {
		t.Fatalf("len(Spaces) = %d, want 2", len(res.Spaces))
	}
	var ithelp JiraSpace
	var foundITHelp bool
	for _, sp := range res.Spaces {
		if sp.Key == "ITHELP" {
			ithelp = sp
			foundITHelp = true
			break
		}
	}
	if !foundITHelp || !ithelp.IsJSM || ithelp.ServiceDeskID != "" {
		t.Fatalf("ITHELP space = (%+v, found=%v), want IsJSM=true ServiceDeskID=\"\"", ithelp, foundITHelp)
	}
}

func TestListJiraSpacesProjectSearch403ReturnsErrJSMScopeOrPermission(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	email, token, basic := testJiraAuthCanaries()

	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusForbidden, []byte("forbidden "+email+" "+token+" "+basic), nil), nil
		}),
	})
	_, err := ListJiraSpaces(context.Background(), client, cfg, sec)
	if !errors.Is(err, ErrJSMScopeOrPermission) {
		t.Fatalf("ListJiraSpaces(/project/search 403) err = %v, want ErrJSMScopeOrPermission", err)
	}
	if errors.Is(err, ErrAuthFailed) {
		t.Fatalf("ListJiraSpaces(/project/search 403) err = %v must not match ErrAuthFailed", err)
	}
	assertNoCanary(t, "ListJiraSpaces /project/search 403", err.Error(), email, token, basic)
}

func TestListJiraSpacesHandles100KiBAndRejectsOver512KiB(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	t.Run("accepts_body_above_64KiB_default_cap", func(t *testing.T) {
		pad := strings.Repeat("x", 90<<10)
		body := []byte(`{"isLast":true,"values":[{"key":"ZAM","name":"` + pad + `","projectTypeKey":"software"}]}`)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})
		var res JiraSpacesResult
		var err error
		res, err = ListJiraSpaces(context.Background(), client, cfg, sec)
		if err != nil {
			t.Fatalf("ListJiraSpaces(90KiB) err = %v, want nil", err)
		}
		if len(res.Spaces) != 1 || res.Spaces[0].Key != "ZAM" {
			t.Fatalf("unexpected spaces: %+v", res.Spaces)
		}
	})

	t.Run("project_search_over_512KiB_returns_ErrResponseTooLarge", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, makeOver512KiBJSONBody(), nil), nil
			}),
		})
		_, err := ListJiraSpaces(context.Background(), client, cfg, sec)
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("err = %v, want ErrResponseTooLarge", err)
		}
	})

	t.Run("servicedesk_over_512KiB_returns_ErrResponseTooLarge", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/project/search") {
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"key":"ITHELP","name":"IT","projectTypeKey":"service_desk"}]}`), nil), nil
				}
				return makeHTTPResp(http.StatusOK, makeOver512KiBJSONBody(), nil), nil
			}),
		})
		_, err := ListJiraSpaces(context.Background(), client, cfg, sec)
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("err = %v, want ErrResponseTooLarge", err)
		}
	})
}

func TestListJiraSpacesUpstreamErrorsReturnErrUpstreamUnavailable(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	cases := []struct {
		name string
		rt   roundTripFunc
	}{
		{
			name: "http_500",
			rt: func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusInternalServerError, []byte("outage"), nil), nil
			},
		},
		{
			name: "http_429",
			rt: func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusTooManyRequests, []byte("rate limit"), nil), nil
			},
		},
		{
			name: "transport_error",
			rt: func(r *http.Request) (*http.Response, error) {
				return nil, errors.New("connection reset by peer")
			},
		},
		{
			name: "invalid_json",
			rt: func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, []byte("{bad json"), nil), nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSafeHTTPClient(SafeClientConfig{Transport: tc.rt})
			_, err := ListJiraSpaces(context.Background(), client, cfg, sec)
			if !errors.Is(err, ErrUpstreamUnavailable) {
				t.Fatalf("ListJiraSpaces(%s) err = %v, want ErrUpstreamUnavailable", tc.name, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. ListJiraIssueTypes & InspectJiraIssueTypeCreateFields
// ---------------------------------------------------------------------------

func TestListJiraIssueTypesRejectsInvalidProjectKeyZeroHTTPCalls(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	badKeys := []string{"", "../admin", "ENG/foo", "eng", "A", "123", "ENG?a=1", "TOOLONGPROJECTKEY"}

	for _, key := range badKeys {
		t.Run("key_"+key, func(t *testing.T) {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{}`), nil), nil
				}),
			})
			_, err := ListJiraIssueTypes(context.Background(), client, cfg, sec, key)
			if !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ListJiraIssueTypes(%q) err = %v, want ErrInvalidNodeParams", key, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("ListJiraIssueTypes(%q) made %d HTTP calls, want 0", key, calls.Load())
			}
		})
	}
}

func TestListJiraIssueTypesFiltersSubtasksAndNegativeHierarchyAndPaginates(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	t.Run("filters_subtask_and_negative_hierarchy", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/rest/api/3/issue/createmeta/ZAM/issuetypes" {
					t.Fatalf("unexpected path: %s", r.URL.Path)
				}
				items := []map[string]any{
					{"id": "10001", "name": "Task", "description": "Standard task", "subtask": false, "hierarchyLevel": 0},
					{"id": "10002", "name": "Epic", "description": "Large initiative", "subtask": false, "hierarchyLevel": 1},
					{"id": "10003", "name": "Sub-task Flag", "description": "Flagged subtask", "subtask": true, "hierarchyLevel": 0},
					{"id": "10004", "name": "Sub-task Level", "description": "Negative hierarchy", "subtask": false, "hierarchyLevel": -1},
					{"id": "10005", "name": "Bug", "description": "Defect report", "subtask": false, "hierarchyLevel": 0},
				}
				body, _ := json.Marshal(map[string]any{
					"startAt":    0,
					"maxResults": 50,
					"total":      len(items),
					"isLast":     true,
					"issueTypes": items,
					"values":     items,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})

		got, err := ListJiraIssueTypes(context.Background(), client, cfg, sec, "ZAM")
		if err != nil {
			t.Fatalf("ListJiraIssueTypes: %v", err)
		}
		want := []JiraIssueType{
			{ID: "10001", Name: "Task", Description: "Standard task"},
			{ID: "10002", Name: "Epic", Description: "Large initiative"},
			{ID: "10005", Name: "Bug", Description: "Defect report"},
		}
		if len(got) != len(want) {
			t.Fatalf("got %d issue types (%+v), want %d (%+v)", len(got), got, len(want), want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("issueTypes[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
	})

	t.Run("paginates_manually_up_to_4_pages", func(t *testing.T) {
		var calls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != testNucleixHost {
					t.Fatalf("followed untrusted remote host: %s", r.URL.String())
				}
				n := int(calls.Add(1)) - 1
				if got := r.URL.Query().Get("startAt"); got != strconv.Itoa(n*50) {
					t.Errorf("page %d startAt = %q, want %d", n, got, n*50)
				}
				items := make([]map[string]any, 50)
				for i := range items {
					id := strconv.Itoa(10000 + n*50 + i)
					items[i] = map[string]any{
						"id":             id,
						"name":           "Type " + id,
						"description":    "Desc " + id,
						"subtask":        false,
						"hierarchyLevel": 0,
					}
				}
				body, _ := json.Marshal(map[string]any{
					"nextPage":   "https://evil.example/never",
					"startAt":    n * 50,
					"maxResults": 50,
					"total":      250,
					"isLast":     false,
					"issueTypes": items,
					"values":     items,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})

		got, err := ListJiraIssueTypes(context.Background(), client, cfg, sec, "ZAM")
		if err != nil {
			t.Fatalf("ListJiraIssueTypes(4 pages): %v", err)
		}
		if calls.Load() != 4 {
			t.Fatalf("createmeta issuetypes calls = %d, want 4", calls.Load())
		}
		if len(got) != 200 {
			t.Fatalf("len(issueTypes) = %d, want 200", len(got))
		}
	})
}

func TestListJiraIssueTypesErrorClassification(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	cases := []struct {
		name    string
		status  int
		body    []byte
		wantErr error
	}{
		{"401", http.StatusUnauthorized, []byte("unauth"), ErrAuthFailed},
		{"403", http.StatusForbidden, []byte("forbidden"), ErrJSMScopeOrPermission},
		{"500", http.StatusInternalServerError, []byte("err"), ErrUpstreamUnavailable},
		{"over_512KiB", http.StatusOK, makeOver512KiBJSONBody(), ErrResponseTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(tc.status, tc.body, nil), nil
				}),
			})
			_, err := ListJiraIssueTypes(context.Background(), client, cfg, sec, "ZAM")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ListJiraIssueTypes(%s) err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestInspectJiraIssueTypeCreateFieldsRejectsInvalidInputsZeroHTTPCalls(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	cases := []struct {
		name        string
		projectKey  string
		issueTypeID string
	}{
		{"bad_project_traversal", "../admin", "10001"},
		{"bad_project_slash", "ENG/foo", "10001"},
		{"bad_project_lowercase", "eng", "10001"},
		{"bad_issuetype_traversal", "ENG", "12/../3"},
		{"bad_issuetype_alpha", "ENG", "abc"},
		{"bad_issuetype_empty", "ENG", ""},
		{"bad_issuetype_negative", "ENG", "-1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{}`), nil), nil
				}),
			})
			_, err := InspectJiraIssueTypeCreateFields(context.Background(), client, cfg, sec, tc.projectKey, tc.issueTypeID)
			if !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("InspectJiraIssueTypeCreateFields(%q,%q) err = %v, want ErrInvalidNodeParams", tc.projectKey, tc.issueTypeID, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("made %d HTTP calls, want 0", calls.Load())
			}
		})
	}
}

func TestInspectJiraIssueTypeCreateFieldsDetectsLabelsAndUnsupportedRequiredFields(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	t.Run("detects_labels_and_flags_required_custom_field_across_pages", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/rest/api/3/issue/createmeta/ZAM/issuetypes/10001" {
					t.Fatalf("unexpected path: %s", r.URL.Path)
				}
				if r.URL.Query().Get("startAt") == "0" || r.URL.Query().Get("startAt") == "" {
					fields := []map[string]any{
						{"fieldId": "project", "key": "project", "name": "Project", "required": true},
						{"fieldId": "issuetype", "key": "issuetype", "name": "Issue Type", "required": true},
						{"fieldId": "summary", "key": "summary", "name": "Summary", "required": true},
						{"fieldId": "description", "key": "description", "name": "Description", "required": true},
						{"fieldId": "customfield_10499", "key": "customfield_10499", "name": "Optional Note", "required": false},
					}
					for i := len(fields); i < 50; i++ {
						fields = append(fields, map[string]any{
							"fieldId":  fmt.Sprintf("customfield_%d", 20000+i),
							"key":      fmt.Sprintf("customfield_%d", 20000+i),
							"name":     fmt.Sprintf("Opt %d", i),
							"required": false,
						})
					}
					body, _ := json.Marshal(map[string]any{
						"startAt":    0,
						"maxResults": 50,
						"total":      52,
						"isLast":     false,
						"fields":     fields,
						"values":     fields,
					})
					return makeHTTPResp(http.StatusOK, body, nil), nil
				}
				fields := []map[string]any{
					{"fieldId": "labels", "key": "labels", "name": "Labels", "required": false},
					{"fieldId": "customfield_10500", "key": "customfield_10500", "name": "Customer Org", "required": true},
				}
				body, _ := json.Marshal(map[string]any{
					"startAt":    50,
					"maxResults": 50,
					"total":      52,
					"isLast":     true,
					"fields":     fields,
					"values":     fields,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})

		var check JiraCreateFieldCheck
		var err error
		check, err = InspectJiraIssueTypeCreateFields(context.Background(), client, cfg, sec, "ZAM", "10001")
		if err != nil {
			t.Fatalf("InspectJiraIssueTypeCreateFields: %v", err)
		}
		if !check.SupportsLabels {
			t.Fatal("SupportsLabels = false, want true")
		}
		if len(check.UnsupportedRequiredFields) != 1 || !strings.Contains(check.UnsupportedRequiredFields[0], "Customer Org") {
			t.Fatalf("UnsupportedRequiredFields = %v, want single entry naming Customer Org", check.UnsupportedRequiredFields)
		}
	})

	t.Run("no_labels_and_no_unsupported_required_fields", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				fields := []map[string]any{
					{"fieldId": "project", "key": "project", "name": "Project", "required": true},
					{"fieldId": "issuetype", "key": "issuetype", "name": "Issue Type", "required": true},
					{"fieldId": "summary", "key": "summary", "name": "Summary", "required": true},
					{"fieldId": "description", "key": "description", "name": "Description", "required": false},
				}
				body, _ := json.Marshal(map[string]any{
					"startAt":    0,
					"maxResults": 50,
					"total":      len(fields),
					"isLast":     true,
					"fields":     fields,
					"values":     fields,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})

		var check JiraCreateFieldCheck
		var err error
		check, err = InspectJiraIssueTypeCreateFields(context.Background(), client, cfg, sec, "ZAM", "10001")
		if err != nil {
			t.Fatalf("InspectJiraIssueTypeCreateFields: %v", err)
		}
		if check.SupportsLabels {
			t.Fatal("SupportsLabels = true, want false")
		}
		if len(check.UnsupportedRequiredFields) != 0 {
			t.Fatalf("UnsupportedRequiredFields = %v, want empty", check.UnsupportedRequiredFields)
		}
	})

	t.Run("paginates_manually_up_to_4_pages_ignoring_remote_next_and_self", func(t *testing.T) {
		var calls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != testNucleixHost {
					t.Fatalf("followed untrusted remote host: %s", r.URL.String())
				}
				n := int(calls.Add(1)) - 1
				if n > 0 {
					if got := r.URL.Query().Get("startAt"); got != strconv.Itoa(n*50) {
						t.Errorf("page %d startAt = %q, want %d", n, got, n*50)
					}
				}
				fields := make([]map[string]any, 50)
				for i := range fields {
					id := fmt.Sprintf("customfield_%d", 30000+n*50+i)
					fields[i] = map[string]any{
						"fieldId":  id,
						"key":      id,
						"name":     "Opt " + id,
						"required": false,
					}
				}
				if n == 3 {
					fields[49] = map[string]any{
						"fieldId":  "labels",
						"key":      "labels",
						"name":     "Labels",
						"required": false,
					}
				}
				body, _ := json.Marshal(map[string]any{
					"self":       "https://evil.example/createmeta-self",
					"nextPage":   "https://evil.example/createmeta-next",
					"startAt":    n * 50,
					"maxResults": 50,
					"total":      250,
					"isLast":     false,
					"fields":     fields,
					"values":     fields,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})

		check, err := InspectJiraIssueTypeCreateFields(context.Background(), client, cfg, sec, "ZAM", "10001")
		if err != nil {
			t.Fatalf("InspectJiraIssueTypeCreateFields(4 pages): %v", err)
		}
		if calls.Load() != 4 {
			t.Fatalf("createmeta field calls = %d, want 4 (hard page cap)", calls.Load())
		}
		if !check.SupportsLabels {
			t.Fatal("SupportsLabels = false, want true (labels on page 4)")
		}
	})
}

func TestInspectJiraIssueTypeCreateFieldsErrorClassification(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	cases := []struct {
		name    string
		status  int
		body    []byte
		wantErr error
	}{
		{"401", http.StatusUnauthorized, []byte("unauth"), ErrAuthFailed},
		{"403", http.StatusForbidden, []byte("forbidden"), ErrJSMScopeOrPermission},
		{"500", http.StatusInternalServerError, []byte("err"), ErrUpstreamUnavailable},
		{"over_512KiB", http.StatusOK, makeOver512KiBJSONBody(), ErrResponseTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(tc.status, tc.body, nil), nil
				}),
			})
			_, err := InspectJiraIssueTypeCreateFields(context.Background(), client, cfg, sec, "ZAM", "10001")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("InspectJiraIssueTypeCreateFields(%s) err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. ListJSMRequestTypes & ListJSMRequestTypeFields (Live Nucleix Census)
// ---------------------------------------------------------------------------

func TestListJSMRequestTypesRejectsInvalidServiceDeskIDZeroHTTPCalls(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	badIDs := []string{"", "abc", "2/../9", "2/requesttype", "-1", "2?x=1", "1.5"}

	for _, id := range badIDs {
		t.Run("sd_"+id, func(t *testing.T) {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{}`), nil), nil
				}),
			})
			_, err := ListJSMRequestTypes(context.Background(), client, cfg, sec, id)
			if !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ListJSMRequestTypes(%q) err = %v, want ErrInvalidNodeParams", id, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("made %d HTTP calls, want 0", calls.Load())
			}
		})
	}
}

func TestListJSMRequestTypesPaginatesAndIgnoresRemoteNextURL(t *testing.T) {
	scopedBase := "https://api.atlassian.com/ex/jira/" + testNucleixCloudID + "/rest/api/3"
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, scopedBase, nil)

	var calls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "api.atlassian.com" {
				t.Fatalf("followed untrusted remote host: %s", r.URL.String())
			}
			wantPath := "/ex/jira/" + testNucleixCloudID + "/rest/servicedeskapi/servicedesk/2/requesttype"
			if r.URL.Path != wantPath {
				t.Fatalf("path = %q, want %q", r.URL.Path, wantPath)
			}
			n := int(calls.Add(1)) - 1
			if got := r.URL.Query().Get("start"); got != strconv.Itoa(n*50) {
				t.Errorf("page %d start = %q, want %d", n, got, n*50)
			}
			if got := r.URL.Query().Get("limit"); got != "50" {
				t.Errorf("limit = %q, want 50", got)
			}
			if n == 0 {
				vals := make([]map[string]string, 50)
				for i := range vals {
					vals[i] = map[string]string{
						"id":            strconv.Itoa(i + 1),
						"serviceDeskId": "2",
						"name":          fmt.Sprintf("RT %d", i+1),
						"description":   fmt.Sprintf("Desc %d", i+1),
					}
				}
				body, _ := json.Marshal(map[string]any{
					"size":       50,
					"start":      0,
					"limit":      50,
					"isLastPage": false,
					"_links":     map[string]string{"next": "https://evil.example/rt-next"},
					"values":     vals,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}
			return makeHTTPResp(http.StatusOK, []byte(`{
				"size": 1, "start": 50, "limit": 50, "isLastPage": true,
				"values": [{"id":"30","serviceDeskId":"2","name":"Password Reset","description":"Reset password"}]
			}`), nil), nil
		}),
	})

	rts, err := ListJSMRequestTypes(context.Background(), client, cfg, sec, "2")
	if err != nil {
		t.Fatalf("ListJSMRequestTypes: %v", err)
	}
	if calls.Load() != 2 || len(rts) != 51 {
		t.Fatalf("calls=%d len(rts)=%d, want 2 and 51", calls.Load(), len(rts))
	}
	last := rts[50]
	wantLast := JSMRequestType{ID: "30", ServiceDeskID: "2", Name: "Password Reset", Description: "Reset password"}
	if last != wantLast {
		t.Fatalf("last request type = %+v, want %+v", last, wantLast)
	}

	t.Run("caps_pagination_at_4_pages_ignoring_links_next", func(t *testing.T) {
		var pageCalls atomic.Int32
		capClient := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "api.atlassian.com" {
					t.Fatalf("followed untrusted remote host: %s", r.URL.String())
				}
				n := int(pageCalls.Add(1)) - 1
				if got := r.URL.Query().Get("start"); got != strconv.Itoa(n*50) {
					t.Errorf("page %d start = %q, want %d", n, got, n*50)
				}
				vals := make([]map[string]string, 50)
				for i := range vals {
					id := strconv.Itoa(n*50 + i + 1)
					vals[i] = map[string]string{
						"id":            id,
						"serviceDeskId": "2",
						"name":          "RT " + id,
						"description":   "Desc " + id,
					}
				}
				body, _ := json.Marshal(map[string]any{
					"size":       50,
					"start":      n * 50,
					"limit":      50,
					"isLastPage": false,
					"_links":     map[string]string{"next": "https://evil.example/rt-next-cap"},
					"values":     vals,
				})
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})

		got, err := ListJSMRequestTypes(context.Background(), capClient, cfg, sec, "2")
		if err != nil {
			t.Fatalf("ListJSMRequestTypes(4 pages): %v", err)
		}
		if pageCalls.Load() != 4 {
			t.Fatalf("requesttype calls = %d, want 4 (hard page cap)", pageCalls.Load())
		}
		if len(got) != 200 {
			t.Fatalf("len(rts) = %d, want 200", len(got))
		}
	})
}

func TestListJSMRequestTypesErrorClassificationNeverConflates401And403(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	email, token, basic := testJiraAuthCanaries()

	cases := []struct {
		name      string
		status    int
		body      []byte
		wantErr   error
		forbidErr error
	}{
		{"401_is_auth_not_scope", http.StatusUnauthorized, []byte("bad " + token), ErrAuthFailed, ErrJSMScopeOrPermission},
		{"403_is_scope_not_auth", http.StatusForbidden, []byte("denied " + email), ErrJSMScopeOrPermission, ErrAuthFailed},
		{"500_is_upstream", http.StatusInternalServerError, []byte("boom"), ErrUpstreamUnavailable, ErrAuthFailed},
		{"429_is_upstream", http.StatusTooManyRequests, []byte("slow"), ErrUpstreamUnavailable, ErrAuthFailed},
		{"bad_json_is_upstream", http.StatusOK, []byte("{bad"), ErrUpstreamUnavailable, ErrAuthFailed},
		{"over_512KiB_is_too_large", http.StatusOK, makeOver512KiBJSONBody(), ErrResponseTooLarge, ErrUpstreamUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(tc.status, tc.body, nil), nil
				}),
			})
			_, err := ListJSMRequestTypes(context.Background(), client, cfg, sec, "2")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if errors.Is(err, tc.forbidErr) {
				t.Fatalf("err = %v must not match %v", err, tc.forbidErr)
			}
			assertNoCanary(t, "ListJSMRequestTypes "+tc.name, err.Error(), email, token, basic)
		})
	}
}

func TestListJSMRequestTypeFieldsRejectsInvalidIDsZeroHTTPCalls(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	cases := []struct {
		name string
		sdID string
		rtID string
	}{
		{"bad_sd_alpha", "abc", "1"},
		{"bad_sd_traversal", "2/../9", "1"},
		{"bad_sd_empty", "", "1"},
		{"bad_rt_alpha", "2", "abc"},
		{"bad_rt_traversal", "2", "1/../30"},
		{"bad_rt_empty", "2", ""},
		{"bad_rt_query", "2", "1?x=2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{}`), nil), nil
				}),
			})
			_, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, tc.sdID, tc.rtID)
			if !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ListJSMRequestTypeFields(%q,%q) err = %v, want ErrInvalidNodeParams", tc.sdID, tc.rtID, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("made %d HTTP calls, want 0", calls.Load())
			}
		})
	}
}

func TestListJSMRequestTypeFieldsErrorClassificationNeverConflates401And403(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	email, token, basic := testJiraAuthCanaries()

	cases := []struct {
		name      string
		status    int
		body      []byte
		wantErr   error
		forbidErr error
	}{
		{"401_is_auth_not_scope", http.StatusUnauthorized, []byte("unauth " + token), ErrAuthFailed, ErrJSMScopeOrPermission},
		{"403_is_scope_not_auth", http.StatusForbidden, []byte("denied " + email), ErrJSMScopeOrPermission, ErrAuthFailed},
		{"500_is_upstream", http.StatusInternalServerError, []byte("err"), ErrUpstreamUnavailable, ErrAuthFailed},
		{"over_512KiB_is_too_large", http.StatusOK, makeOver512KiBJSONBody(), ErrResponseTooLarge, ErrUpstreamUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(tc.status, tc.body, nil), nil
				}),
			})
			_, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "1")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if errors.Is(err, tc.forbidErr) {
				t.Fatalf("err = %v must not match %v", err, tc.forbidErr)
			}
			assertNoCanary(t, "ListJSMRequestTypeFields "+tc.name, err.Error(), email, token, basic)
		})
	}

	t.Run("accepts_90KiB_body_above_64KiB_default_cap", func(t *testing.T) {
		pad := strings.Repeat("d", 90<<10)
		body := []byte(`{"requestTypeFields":[{"fieldId":"summary","name":"Summary","description":"` + pad + `","required":true,"visible":true,"jiraSchema":{"type":"string","system":"summary"}}]}`)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})
		got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "1")
		if err != nil {
			t.Fatalf("ListJSMRequestTypeFields(90KiB) err = %v, want nil", err)
		}
		if !got.HasSummary {
			t.Fatal("HasSummary = false, want true")
		}
	})

	t.Run("hidden_summary_and_description_report_false_and_are_excluded", func(t *testing.T) {
		body := []byte(`{
			"requestTypeFields": [
				{"fieldId":"summary","name":"Summary","required":true,"visible":false,"jiraSchema":{"type":"string","system":"summary"}},
				{"fieldId":"description","name":"Description","required":true,"visible":false,"jiraSchema":{"type":"string","system":"description"}}
			]
		}`)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusOK, body, nil), nil
			}),
		})
		got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "99")
		if err != nil {
			t.Fatalf("ListJSMRequestTypeFields(hidden summary/description): %v", err)
		}
		if got.HasSummary || got.HasDescription {
			t.Fatalf("HasSummary=%v HasDescription=%v, want false/false for visible=false fields", got.HasSummary, got.HasDescription)
		}
		if len(got.RequiredFields) != 0 {
			t.Fatalf("RequiredFields = %+v, want empty", got.RequiredFields)
		}
	})
}

func TestListJSMRequestTypeFieldsITHELPRT1OptionWithDefaults(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/rest/servicedeskapi/servicedesk/2/requesttype/1/field" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{
						"fieldId": "summary",
						"name": "Summary",
						"required": true,
						"visible": true,
						"validValues": [],
						"defaultValues": [],
						"jiraSchema": {"type": "string", "system": "summary"}
					},
					{
						"fieldId": "description",
						"name": "Description",
						"required": false,
						"visible": true,
						"validValues": [],
						"defaultValues": [],
						"jiraSchema": {"type": "string", "system": "description"}
					},
					{
						"fieldId": "customfield_10217",
						"name": "IT Category",
						"required": true,
						"visible": true,
						"validValues": [
							{"value": "10401", "label": "Hardware", "children": []},
							{"value": "10402", "label": "Software", "children": []}
						],
						"defaultValues": [
							{"value": "10401", "label": "Hardware", "children": []}
						],
						"jiraSchema": {
							"type": "option",
							"custom": "com.atlassian.jira.plugin.system.customfieldtypes:select",
							"customId": 10217
						}
					}
				]
			}`), nil), nil
		}),
	})

	var got JSMRequestTypeFields
	var err error
	got, err = ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "1")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields(ITHELP RT 1): %v", err)
	}
	if !got.HasSummary || !got.HasDescription {
		t.Fatalf("HasSummary=%v HasDescription=%v, want true/true", got.HasSummary, got.HasDescription)
	}
	if len(got.RequiredFields) != 1 {
		t.Fatalf("len(RequiredFields) = %d (%+v), want 1", len(got.RequiredFields), got.RequiredFields)
	}
	rf := got.RequiredFields[0]
	if rf.FieldID != "customfield_10217" || rf.Name != "IT Category" || rf.Kind != JSMFieldOption || rf.Unsupported {
		t.Fatalf("RequiredFields[0] = %+v, want option customfield_10217 supported", rf)
	}
	wantVV := []JSMValidValue{{Value: "10401", Label: "Hardware"}, {Value: "10402", Label: "Software"}}
	if len(rf.ValidValues) != len(wantVV) || rf.ValidValues[0] != wantVV[0] || rf.ValidValues[1] != wantVV[1] {
		t.Fatalf("ValidValues = %+v, want %+v", rf.ValidValues, wantVV)
	}
	if len(rf.DefaultValues) != 1 || rf.DefaultValues[0] != "10401" {
		t.Fatalf("DefaultValues = %v, want [10401]", rf.DefaultValues)
	}
}

func TestListJSMRequestTypeFieldsITHELPRT30OmitsDescription(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{
						"fieldId": "summary",
						"name": "Summary",
						"required": true,
						"visible": true,
						"validValues": [],
						"defaultValues": [],
						"jiraSchema": {"type": "string", "system": "summary"}
					}
				]
			}`), nil), nil
		}),
	})

	got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "30")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields(ITHELP RT 30): %v", err)
	}
	if !got.HasSummary || got.HasDescription {
		t.Fatalf("HasSummary=%v HasDescription=%v, want true/false", got.HasSummary, got.HasDescription)
	}
	if len(got.RequiredFields) != 0 {
		t.Fatalf("RequiredFields = %+v, want empty", got.RequiredFields)
	}
}

func TestListJSMRequestTypeFieldsOmitsSummary(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{
						"fieldId": "description",
						"name": "Details",
						"required": true,
						"visible": true,
						"validValues": [],
						"defaultValues": [],
						"jiraSchema": {"type": "string", "system": "description"}
					}
				]
			}`), nil), nil
		}),
	})

	got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "31")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields(no summary): %v", err)
	}
	if got.HasSummary || !got.HasDescription {
		t.Fatalf("HasSummary=%v HasDescription=%v, want false/true", got.HasSummary, got.HasDescription)
	}
	if len(got.RequiredFields) != 0 {
		t.Fatalf("RequiredFields = %+v, want empty", got.RequiredFields)
	}
}

func TestListJSMRequestTypeFieldsCLOPSTier1Kinds(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{"fieldId":"summary","name":"Summary","required":true,"visible":true,"jiraSchema":{"type":"string","system":"summary"}},
					{"fieldId":"description","name":"Description","required":false,"visible":true,"jiraSchema":{"type":"string","system":"description"}},
					{"fieldId":"customfield_10301","name":"Site Code","required":true,"visible":true,"jiraSchema":{"type":"string","custom":"com.atlassian.jira.plugin.system.customfieldtypes:textfield"}},
					{"fieldId":"customfield_10302","name":"Clinical Notes","required":true,"visible":true,"jiraSchema":{"type":"string","custom":"com.atlassian.jira.plugin.system.customfieldtypes:textarea"}},
					{"fieldId":"duedate","name":"Due Date","required":true,"visible":true,"jiraSchema":{"type":"date","system":"duedate"}},
					{"fieldId":"customfield_10304","name":"Sample Count","required":true,"visible":true,"jiraSchema":{"type":"number","custom":"com.atlassian.jira.plugin.system.customfieldtypes:float"}}
				]
			}`), nil), nil
		}),
	})

	got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "44", "100")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields(CLOPS): %v", err)
	}
	wantKinds := map[string]JSMFieldKind{
		"customfield_10301": JSMFieldTextField,
		"customfield_10302": JSMFieldTextArea,
		"duedate":           JSMFieldDate,
		"customfield_10304": JSMFieldNumber,
	}
	if len(got.RequiredFields) != len(wantKinds) {
		t.Fatalf("len(RequiredFields) = %d (%+v), want %d", len(got.RequiredFields), got.RequiredFields, len(wantKinds))
	}
	for _, rf := range got.RequiredFields {
		wk, ok := wantKinds[rf.FieldID]
		if !ok {
			t.Fatalf("unexpected field %+v", rf)
		}
		if rf.Kind != wk || rf.Unsupported {
			t.Fatalf("field %q = (Kind=%q, Unsupported=%v), want (%q, false)", rf.FieldID, rf.Kind, rf.Unsupported, wk)
		}
	}
}

func TestListJSMRequestTypeFieldsITTESTRT382ArrayIDComponents(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{"fieldId":"summary","name":"Summary","required":true,"visible":true,"jiraSchema":{"type":"string","system":"summary"}},
					{
						"fieldId": "components",
						"name": "Components",
						"required": true,
						"visible": true,
						"validValues": [
							{"value":"10100","label":"Auth","children":[]},
							{"value":"10101","label":"Billing","children":[]}
						],
						"defaultValues": [],
						"jiraSchema": {"type":"array","items":"component","system":"components"}
					}
				]
			}`), nil), nil
		}),
	})

	got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "77", "382")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields(ITTEST RT 382): %v", err)
	}
	if len(got.RequiredFields) != 1 {
		t.Fatalf("len(RequiredFields) = %d, want 1", len(got.RequiredFields))
	}
	rf := got.RequiredFields[0]
	if rf.FieldID != "components" || rf.Kind != JSMFieldArrayID || rf.Unsupported {
		t.Fatalf("components field = %+v, want Kind=%q Unsupported=false", rf, JSMFieldArrayID)
	}
	if len(rf.ValidValues) != 2 || rf.ValidValues[0].Value != "10100" || rf.ValidValues[1].Label != "Billing" {
		t.Fatalf("ValidValues = %+v, want Auth/Billing", rf.ValidValues)
	}
}

func TestListJSMRequestTypeFieldsExcludesHiddenRequiredAndOptionalVisible(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{"fieldId":"summary","name":"Summary","required":true,"visible":true,"jiraSchema":{"type":"string","system":"summary"}},
					{
						"fieldId":"customfield_10901","name":"Hidden Required Supported","required":true,"visible":false,
						"jiraSchema":{"type":"string","custom":"com.atlassian.jira.plugin.system.customfieldtypes:textfield"}
					},
					{
						"fieldId":"customfield_10902","name":"Hidden Required Unsupported","required":true,"visible":false,
						"jiraSchema":{"type":"array","items":"cmdb-object-field","custom":"com.atlassian.jira.plugins.cmdb:cmdb-object-cftype"}
					},
					{
						"fieldId":"customfield_10903","name":"Optional Visible Supported","required":false,"visible":true,
						"jiraSchema":{"type":"string","custom":"com.atlassian.jira.plugin.system.customfieldtypes:textfield"}
					},
					{
						"fieldId":"attachment","name":"Optional Attachment","required":false,"visible":true,
						"jiraSchema":{"type":"array","items":"attachment","system":"attachment"}
					}
				]
			}`), nil), nil
		}),
	})

	got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "10")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields: %v", err)
	}
	if len(got.RequiredFields) != 0 {
		t.Fatalf("expected hidden-required and optional-visible fields excluded, got %+v", got.RequiredFields)
	}
}

func TestListJSMRequestTypeFieldsFlagsUnsupportedRequiredVisibleFields(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{"fieldId":"summary","name":"Summary","required":true,"visible":true,"jiraSchema":{"type":"string","system":"summary"}},
					{
						"fieldId":"customfield_10401","name":"CMDB Asset","required":true,"visible":true,
						"validValues":[],"defaultValues":[],
						"jiraSchema":{"type":"array","items":"cmdb-object-field","custom":"com.atlassian.jira.plugins.cmdb:cmdb-object-cftype"}
					},
					{
						"fieldId":"customfield_10402","name":"Approvers","required":true,"visible":true,
						"validValues":[],"defaultValues":[],
						"jiraSchema":{"type":"array","items":"user","custom":"com.atlassian.jira.plugin.system.customfieldtypes:multiuserpicker"}
					},
					{
						"fieldId":"attachment","name":"Attachment","required":true,"visible":true,
						"validValues":[],"defaultValues":[],
						"jiraSchema":{"type":"array","items":"attachment","system":"attachment"}
					},
					{
						"fieldId":"customfield_10404","name":"Region Cascade","required":true,"visible":true,
						"validValues":[{"value":"200","label":"US","children":[{"value":"201","label":"East"}]}],
						"defaultValues":[],
						"jiraSchema":{"type":"option-with-child","custom":"com.atlassian.jira.plugin.system.customfieldtypes:cascadingselect"}
					},
					{
						"fieldId":"customfield_10405","name":"Incident Time","required":true,"visible":true,
						"validValues":[],"defaultValues":[],
						"jiraSchema":{"type":"datetime","custom":"com.atlassian.jira.plugin.system.customfieldtypes:datetime"}
					},
					{
						"fieldId":"customfield_10406","name":"Empty Select","required":true,"visible":true,
						"validValues":[],"defaultValues":[],
						"jiraSchema":{"type":"option","custom":"com.atlassian.jira.plugin.system.customfieldtypes:select"}
					}
				]
			}`), nil), nil
		}),
	})

	got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "77", "385")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields(ITTEST RT 385): %v", err)
	}
	wantIDs := []string{
		"customfield_10401",
		"customfield_10402",
		"attachment",
		"customfield_10404",
		"customfield_10405",
		"customfield_10406",
	}
	if len(got.RequiredFields) != len(wantIDs) {
		t.Fatalf("len(RequiredFields) = %d (%+v), want %d", len(got.RequiredFields), got.RequiredFields, len(wantIDs))
	}
	byID := make(map[string]JSMRequiredField, len(got.RequiredFields))
	for _, rf := range got.RequiredFields {
		byID[rf.FieldID] = rf
	}
	for _, id := range wantIDs {
		rf, ok := byID[id]
		if !ok {
			t.Fatalf("missing unsupported required field %q in %+v", id, got.RequiredFields)
		}
		if !rf.Unsupported {
			t.Fatalf("field %q has Unsupported=false, want true", id)
		}
	}
}

// ---------------------------------------------------------------------------
// 5. ParseJSMFieldPayload, EncodeJSMFieldPayload & ValidateNodeParams
// ---------------------------------------------------------------------------

func TestParseAndEncodeJSMFieldPayloadValidAllKindsAndOmitDedup(t *testing.T) {
	raw := `{
		"omit": ["description", "description", "summary", "description"],
		"fields": [
			{"id":"customfield_10217","kind":"option","value":"10401"},
			{"id":"customfield_10301","kind":"textfield","value":"Reporter: {{from}}"},
			{"id":"customfield_10302","kind":"textarea","value":"Line 1\nLine 2\n{{body_preview}}"},
			{"id":"duedate","kind":"date","value":"2026-12-31"},
			{"id":"customfield_10304","kind":"number","value":"42.50"},
			{"id":"components","kind":"array_id","values":["10100","10101"]}
		]
	}`

	parsed, err := ParseJSMFieldPayload(raw)
	if err != nil {
		t.Fatalf("ParseJSMFieldPayload: %v", err)
	}
	if len(parsed.Omit) != 2 {
		t.Fatalf("Omit = %v, want 2 deduplicated entries", parsed.Omit)
	}
	omitSet := map[string]bool{}
	for _, o := range parsed.Omit {
		omitSet[o] = true
	}
	if !omitSet["summary"] || !omitSet["description"] {
		t.Fatalf("Omit = %v, want summary and description", parsed.Omit)
	}
	if len(parsed.Fields) != 6 {
		t.Fatalf("len(Fields) = %d, want 6", len(parsed.Fields))
	}

	encoded, err := EncodeJSMFieldPayload(parsed)
	if err != nil {
		t.Fatalf("EncodeJSMFieldPayload: %v", err)
	}
	reparsed, err := ParseJSMFieldPayload(encoded)
	if err != nil {
		t.Fatalf("reparse encoded payload: %v", err)
	}
	if len(reparsed.Fields) != 6 || len(reparsed.Omit) != 2 {
		t.Fatalf("round-trip mismatch: got %+v", reparsed)
	}
	if reparsed.Fields[4].Kind != string(JSMFieldNumber) || reparsed.Fields[4].Value != "42.50" {
		t.Fatalf("number field round-trip lost exact value: %+v", reparsed.Fields[4])
	}
	if reparsed.Fields[5].Kind != string(JSMFieldArrayID) || len(reparsed.Fields[5].Values) != 2 {
		t.Fatalf("array_id field round-trip mismatch: %+v", reparsed.Fields[5])
	}

	t.Run("accepts_exact_boundary_values", func(t *testing.T) {
		if empty, err := ParseJSMFieldPayload(`{}`); err != nil || len(empty.Omit) != 0 || len(empty.Fields) != 0 {
			t.Fatalf("ParseJSMFieldPayload({}) = (%+v, %v), want empty nil", empty, err)
		}

		eight := make([]JSMFieldEntry, 8)
		for i := range eight {
			eight[i] = JSMFieldEntry{
				ID:    fmt.Sprintf("customfield_%d", 10100+i),
				Kind:  "textfield",
				Value: "v",
			}
		}
		eight[0].Value = strings.Repeat("é", 255)
		eight[1] = JSMFieldEntry{ID: "duedate", Kind: "date", Value: "2024-02-29"}
		eight[2] = JSMFieldEntry{ID: "customfield_10102", Kind: "number", Value: "-3.14"}
		eight[3] = JSMFieldEntry{ID: "customfield_10103", Kind: "number", Value: "0"}
		enc, err := EncodeJSMFieldPayload(JSMFieldPayload{
			Omit:   []string{"description", "description"},
			Fields: eight,
		})
		if err != nil {
			t.Fatalf("EncodeJSMFieldPayload(8 fields boundary): %v", err)
		}
		dec, err := ParseJSMFieldPayload(enc)
		if err != nil {
			t.Fatalf("ParseJSMFieldPayload(8 fields boundary): %v", err)
		}
		if len(dec.Fields) != 8 || len(dec.Omit) != 1 {
			t.Fatalf("boundary round-trip = %+v, want 8 fields and 1 deduped omit", dec)
		}

		prefix := `{"fields":[{"id":"customfield_1","kind":"textarea","value":"`
		suffix := `"}]}`
		exact4096 := prefix + strings.Repeat("a", 4096-len(prefix)-len(suffix)) + suffix
		if len(exact4096) != 4096 {
			t.Fatalf("test setup error: exact4096 len = %d", len(exact4096))
		}
		if _, err := ParseJSMFieldPayload(exact4096); err != nil {
			t.Fatalf("ParseJSMFieldPayload(4096 bytes) err = %v, want nil", err)
		}
	})
}

func TestParseJSMFieldPayloadRejectsStrictJSONAndStructuralViolations(t *testing.T) {
	nineFields := make([]JSMFieldEntry, 9)
	for i := range nineFields {
		nineFields[i] = JSMFieldEntry{
			ID:    fmt.Sprintf("customfield_%d", 10000+i),
			Kind:  string(JSMFieldTextField),
			Value: "ok",
		}
	}
	nineFieldsJSON, _ := json.Marshal(map[string]any{"fields": nineFields})

	prefix4097 := `{"fields":[{"id":"customfield_1","kind":"textarea","value":"`
	suffix4097 := `"}]}`
	exact4097 := prefix4097 + strings.Repeat("a", 4097-len(prefix4097)-len(suffix4097)) + suffix4097
	if len(exact4097) != 4097 {
		t.Fatalf("test setup error: exact4097 len = %d", len(exact4097))
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"unknown_top_level_key", `{"unknown":1}`},
		{"unknown_entry_key", `{"fields":[{"id":"customfield_1","kind":"option","value":"1","extra":"x"}]}`},
		{"trailing_json_object", `{}{}`},
		{"trailing_token", `{"omit":[]} 123`},
		{"malformed_json", `{bad`},
		{"exact_4097_bytes", exact4097},
		{"more_than_8_fields", string(nineFieldsJSON)},
		{"duplicate_field_id", `{"fields":[{"id":"customfield_1","kind":"option","value":"1"},{"id":"customfield_1","kind":"option","value":"2"}]}`},
		{"reserved_summary_in_fields", `{"fields":[{"id":"summary","kind":"textfield","value":"hi"}]}`},
		{"reserved_description_in_fields", `{"fields":[{"id":"description","kind":"textarea","value":"hi"}]}`},
		{"invalid_field_id_empty", `{"fields":[{"id":"","kind":"textfield","value":"hi"}]}`},
		{"invalid_field_id_traversal", `{"fields":[{"id":"../admin","kind":"textfield","value":"hi"}]}`},
		{"invalid_field_id_space", `{"fields":[{"id":"bad field","kind":"textfield","value":"hi"}]}`},
		{"invalid_field_id_special", `{"fields":[{"id":"bad$field","kind":"textfield","value":"hi"}]}`},
		{"unknown_omit_priority", `{"omit":["priority"]}`},
		{"unknown_omit_customfield", `{"omit":["customfield_10217"]}`},
		{"unknown_omit_empty", `{"omit":[""]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseJSMFieldPayload(tc.raw); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ParseJSMFieldPayload(%s) err = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

func TestParseJSMFieldPayloadRejectsPerKindAndUnsupportedKindViolations(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"date_bad_month", `{"fields":[{"id":"duedate","kind":"date","value":"2026-13-01"}]}`},
		{"date_bad_calendar_day", `{"fields":[{"id":"duedate","kind":"date","value":"2026-02-30"}]}`},
		{"date_wrong_format_slash", `{"fields":[{"id":"duedate","kind":"date","value":"2026/05/01"}]}`},
		{"date_with_time", `{"fields":[{"id":"duedate","kind":"date","value":"2026-05-01T10:00:00Z"}]}`},
		{"date_empty", `{"fields":[{"id":"duedate","kind":"date","value":""}]}`},
		{"date_with_values", `{"fields":[{"id":"duedate","kind":"date","value":"2026-05-01","values":["2026-05-01"]}]}`},
		{"number_nan", `{"fields":[{"id":"customfield_1","kind":"number","value":"NaN"}]}`},
		{"number_inf", `{"fields":[{"id":"customfield_1","kind":"number","value":"Inf"}]}`},
		{"number_neg_inf", `{"fields":[{"id":"customfield_1","kind":"number","value":"-Infinity"}]}`},
		{"number_alpha", `{"fields":[{"id":"customfield_1","kind":"number","value":"abc"}]}`},
		{"number_empty", `{"fields":[{"id":"customfield_1","kind":"number","value":""}]}`},
		{"number_leading_plus", `{"fields":[{"id":"customfield_1","kind":"number","value":"+5"}]}`},
		{"number_leading_zero", `{"fields":[{"id":"customfield_1","kind":"number","value":"01"}]}`},
		{"number_underscore", `{"fields":[{"id":"customfield_1","kind":"number","value":"1_000"}]}`},
		{"number_leading_dot", `{"fields":[{"id":"customfield_1","kind":"number","value":".5"}]}`},
		{"number_trailing_dot", `{"fields":[{"id":"customfield_1","kind":"number","value":"5."}]}`},
		{"number_hex_float", `{"fields":[{"id":"customfield_1","kind":"number","value":"0x1p2"}]}`},
		{"number_overflow_exponent", `{"fields":[{"id":"customfield_1","kind":"number","value":"1e99999"}]}`},
		{"number_with_values", `{"fields":[{"id":"customfield_1","kind":"number","value":"42","values":["42"]}]}`},
		{"textfield_empty", `{"fields":[{"id":"customfield_1","kind":"textfield","value":""}]}`},
		{"textfield_256_runes", `{"fields":[{"id":"customfield_1","kind":"textfield","value":"` + strings.Repeat("é", 256) + `"}]}`},
		{"textfield_newline_control", `{"fields":[{"id":"customfield_1","kind":"textfield","value":"line1\nline2"}]}`},
		{"textfield_cr_control", `{"fields":[{"id":"customfield_1","kind":"textfield","value":"line1\rline2"}]}`},
		{"textfield_nul_control", `{"fields":[{"id":"customfield_1","kind":"textfield","value":"bad\u0000char"}]}`},
		{"textfield_with_values", `{"fields":[{"id":"customfield_1","kind":"textfield","value":"ok","values":["x"]}]}`},
		{"textarea_empty", `{"fields":[{"id":"customfield_1","kind":"textarea","value":""}]}`},
		{"textarea_nul_control", `{"fields":[{"id":"customfield_1","kind":"textarea","value":"bad\u0000char"}]}`},
		{"textarea_with_values", `{"fields":[{"id":"customfield_1","kind":"textarea","value":"ok","values":["x"]}]}`},
		{"array_id_empty_values", `{"fields":[{"id":"components","kind":"array_id","values":[]}]}`},
		{"array_id_nonempty_value_field", `{"fields":[{"id":"components","kind":"array_id","value":"10100","values":["10100"]}]}`},
		{"array_id_empty_element", `{"fields":[{"id":"components","kind":"array_id","values":[""]}]}`},
		{"option_empty_value", `{"fields":[{"id":"customfield_1","kind":"option","value":""}]}`},
		{"option_with_values_slice", `{"fields":[{"id":"customfield_1","kind":"option","value":"1","values":["1"]}]}`},
		{"unsupported_kind_cmdb", `{"fields":[{"id":"customfield_1","kind":"cmdb","value":"1"}]}`},
		{"unsupported_kind_user", `{"fields":[{"id":"customfield_1","kind":"user","value":"acct-1"}]}`},
		{"unsupported_kind_datetime", `{"fields":[{"id":"customfield_1","kind":"datetime","value":"2026-05-01T10:00:00Z"}]}`},
		{"unsupported_kind_cascadingselect", `{"fields":[{"id":"customfield_1","kind":"cascadingselect","value":"100"}]}`},
		{"unsupported_kind_empty", `{"fields":[{"id":"customfield_1","kind":"","value":"1"}]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseJSMFieldPayload(tc.raw); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ParseJSMFieldPayload(%s) err = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

func TestEncodeJSMFieldPayloadRejectsInvalidPayload(t *testing.T) {
	badPayloads := []struct {
		name string
		p    JSMFieldPayload
	}{
		{"unknown_omit", JSMFieldPayload{Omit: []string{"priority"}}},
		{"reserved_summary", JSMFieldPayload{Fields: []JSMFieldEntry{{ID: "summary", Kind: "textfield", Value: "x"}}}},
		{"bad_date", JSMFieldPayload{Fields: []JSMFieldEntry{{ID: "duedate", Kind: "date", Value: "not-a-date"}}}},
		{"bad_number", JSMFieldPayload{Fields: []JSMFieldEntry{{ID: "customfield_1", Kind: "number", Value: "NaN"}}}},
		{"unsupported_kind", JSMFieldPayload{Fields: []JSMFieldEntry{{ID: "customfield_1", Kind: "cmdb", Value: "1"}}}},
	}
	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := EncodeJSMFieldPayload(tc.p); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("EncodeJSMFieldPayload(%s) err = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

func TestJiraValidateNodeParamsStandardModeCompatAndRejections(t *testing.T) {
	p := NewJiraProvider()

	if err := p.ValidateNodeParams(map[string]string{"project_key": "ENG", "issue_type": "Bug"}); err != nil {
		t.Fatalf("v1.1.0 standard params rejected: %v", err)
	}

	rejected := []struct {
		name   string
		params map[string]string
	}{
		{"rejects_space_type", map[string]string{"project_key": "ENG", "issue_type": "Bug", "space_type": "standard"}},
		{"rejects_unknown_key", map[string]string{"project_key": "ENG", "issue_type": "Bug", "foo": "bar"}},
		{"rejects_service_desk_id", map[string]string{"project_key": "ENG", "issue_type": "Bug", "service_desk_id": "2"}},
		{"rejects_request_type_name", map[string]string{"project_key": "ENG", "issue_type": "Bug", "request_type_name": "Get IT help"}},
		{"rejects_jsm_fields", map[string]string{"project_key": "ENG", "issue_type": "Bug", "jsm_fields": "{}"}},
		{"rejects_stray_empty_request_type_id", map[string]string{"project_key": "ENG", "issue_type": "Bug", "request_type_id": ""}},
		{"rejects_missing_issue_type", map[string]string{"project_key": "ENG"}},
		{"rejects_value_over_256_runes", map[string]string{"project_key": "ENG", "issue_type": strings.Repeat("a", 257)}},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if err := p.ValidateNodeParams(tc.params); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ValidateNodeParams(%s) = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

func TestJiraValidateNodeParamsJSMModeValidAndRejections(t *testing.T) {
	p := NewJiraProvider()

	longValidFields := `{"fields":[{"id":"customfield_10302","kind":"textarea","value":"` + strings.Repeat("x", 500) + `"}]}`
	validCases := []struct {
		name   string
		params map[string]string
	}{
		{
			name: "minimal_jsm",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
			},
		},
		{
			name: "full_jsm_with_name_and_fields_over_256_bytes",
			params: map[string]string{
				"project_key":       "ITHELP",
				"service_desk_id":   "2",
				"request_type_id":   "1",
				"request_type_name": strings.Repeat("R", 128),
				"jsm_fields":        longValidFields,
			},
		},
	}
	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			if err := p.ValidateNodeParams(tc.params); err != nil {
				t.Fatalf("ValidateNodeParams(%s) = %v, want nil", tc.name, err)
			}
		})
	}

	rejected := []struct {
		name   string
		params map[string]string
	}{
		{
			name: "rejects_issue_type_in_jsm_mode",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"issue_type":      "Task",
			},
		},
		{
			name: "rejects_space_type",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"space_type":      "jsm",
			},
		},
		{
			name: "rejects_unknown_key",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"extra":           "1",
			},
		},
		{
			name: "rejects_missing_project_key",
			params: map[string]string{
				"service_desk_id": "2",
				"request_type_id": "1",
			},
		},
		{
			name: "rejects_invalid_project_key_traversal",
			params: map[string]string{
				"project_key":     "../evil",
				"service_desk_id": "2",
				"request_type_id": "1",
			},
		},
		{
			name: "rejects_invalid_project_key_lowercase",
			params: map[string]string{
				"project_key":     "ithelp",
				"service_desk_id": "2",
				"request_type_id": "1",
			},
		},
		{
			name: "rejects_missing_service_desk_id",
			params: map[string]string{
				"project_key":     "ITHELP",
				"request_type_id": "1",
			},
		},
		{
			name: "rejects_non_numeric_service_desk_id",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2/../9",
				"request_type_id": "1",
			},
		},
		{
			name: "rejects_non_numeric_request_type_id",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "abc",
			},
		},
		{
			name: "rejects_request_type_name_over_128_runes",
			params: map[string]string{
				"project_key":       "ITHELP",
				"service_desk_id":   "2",
				"request_type_id":   "1",
				"request_type_name": strings.Repeat("R", 129),
			},
		},
		{
			name: "rejects_request_type_name_control_chars",
			params: map[string]string{
				"project_key":       "ITHELP",
				"service_desk_id":   "2",
				"request_type_id":   "1",
				"request_type_name": "Help\nDesk",
			},
		},
		{
			name: "rejects_invalid_jsm_fields",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"jsm_fields":      `{"unknown":1}`,
			},
		},
		{
			name: "rejects_jsm_fields_over_4096_bytes",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"jsm_fields":      `{"fields":[{"id":"customfield_1","kind":"textarea","value":"` + strings.Repeat("a", 4096) + `"}]}`,
			},
		},
		{
			name: "rejects_non_jsm_fields_over_256_runes",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": strings.Repeat("1", 257),
				"request_type_id": "1",
			},
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if err := p.ValidateNodeParams(tc.params); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ValidateNodeParams(%s) = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 6. Dual Delivery (Deliver) — Standard Jira & JSM (INV-4, INV-5)
// ---------------------------------------------------------------------------

func TestStandardJiraDeliverSearchJQLIncludesOrderByCreatedDesc(t *testing.T) {
	p := NewJiraProvider()
	labelsTrue := true
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", &labelsTrue)

	var searchBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/search/jql") {
				searchBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"101","key":"ZAM-101"}]}`), nil), nil
			}
			return makeHTTPResp(http.StatusNotFound, nil, nil), nil
		}),
	})

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_std",
			Params: map[string]string{"project_key": "ZAM", "issue_type": "Task"},
		},
	}, 1)
	if err != nil {
		t.Fatalf("Deliver(retry): %v", err)
	}
	if dr.ExternalURL != "https://"+testNucleixHost+"/browse/ZAM-101" {
		t.Fatalf("ExternalURL = %q, want ZAM-101 browse URL", dr.ExternalURL)
	}
	var q struct {
		JQL string `json:"jql"`
	}
	if err := json.Unmarshal(searchBody, &q); err != nil {
		t.Fatalf("unmarshal search/jql body: %v", err)
	}
	if !strings.Contains(q.JQL, "ORDER BY created DESC") {
		t.Fatalf("searchExistingIssue JQL = %q, must include ORDER BY created DESC", q.JQL)
	}
}

func TestStandardJiraDeliverSupportsLabelsUsesPaginatedCreatemeta(t *testing.T) {
	p := NewJiraProvider()
	// LabelsSupported intentionally omitted (nil) to trigger runtime createmeta discovery.
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	var sawPaginatedIssueTypes, sawPaginatedFields bool
	var issueBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rest/api/3/issue/createmeta":
				t.Fatalf("called deprecated /issue/createmeta endpoint instead of paginated createmeta")
				return makeHTTPResp(http.StatusGone, nil, nil), nil
			case "/rest/api/3/issue/createmeta/ZAM/issuetypes":
				sawPaginatedIssueTypes = true
				if r.URL.Query().Get("startAt") == "0" || r.URL.Query().Get("startAt") == "" {
					items := make([]map[string]any, 50)
					for i := range items {
						items[i] = map[string]any{"id": strconv.Itoa(10000 + i), "name": fmt.Sprintf("Other %d", i), "subtask": false, "hierarchyLevel": 0}
					}
					b, _ := json.Marshal(map[string]any{"startAt": 0, "maxResults": 50, "total": 51, "isLast": false, "issueTypes": items, "values": items})
					return makeHTTPResp(http.StatusOK, b, nil), nil
				}
				items := []map[string]any{{"id": "10055", "name": "Bug", "subtask": false, "hierarchyLevel": 0}}
				b, _ := json.Marshal(map[string]any{"startAt": 50, "maxResults": 50, "total": 51, "isLast": true, "issueTypes": items, "values": items})
				return makeHTTPResp(http.StatusOK, b, nil), nil
			case "/rest/api/3/issue/createmeta/ZAM/issuetypes/10055":
				sawPaginatedFields = true
				if r.URL.Query().Get("startAt") == "0" || r.URL.Query().Get("startAt") == "" {
					fields := make([]map[string]any, 50)
					for i := range fields {
						fields[i] = map[string]any{"fieldId": fmt.Sprintf("f_%d", i), "key": fmt.Sprintf("f_%d", i)}
					}
					b, _ := json.Marshal(map[string]any{"startAt": 0, "maxResults": 50, "total": 51, "isLast": false, "fields": fields, "values": fields})
					return makeHTTPResp(http.StatusOK, b, nil), nil
				}
				fields := []map[string]any{{"fieldId": "labels", "key": "labels"}}
				b, _ := json.Marshal(map[string]any{"startAt": 50, "maxResults": 50, "total": 51, "isLast": true, "fields": fields, "values": fields})
				return makeHTTPResp(http.StatusOK, b, nil), nil
			case "/rest/api/3/issue":
				issueBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"201","key":"ZAM-201"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_std_meta",
			Params: map[string]string{"project_key": "ZAM", "issue_type": "Bug"},
		},
	}, 0)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if dr.ExternalURL != "https://"+testNucleixHost+"/browse/ZAM-201" {
		t.Fatalf("ExternalURL = %q, want ZAM-201", dr.ExternalURL)
	}
	if !sawPaginatedIssueTypes || !sawPaginatedFields {
		t.Fatalf("expected paginated createmeta calls (issuetypes=%v, fields=%v)", sawPaginatedIssueTypes, sawPaginatedFields)
	}
	var doc struct {
		Fields struct {
			Labels []string `json:"labels"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(issueBody, &doc); err != nil {
		t.Fatalf("unmarshal POST /issue: %v", err)
	}
	if len(doc.Fields.Labels) != 1 || !regexp.MustCompile(`^mc-dedup-[0-9a-f]{24}$`).MatchString(doc.Fields.Labels[0]) {
		t.Fatalf("expected dedup label from paginated createmeta, got %v", doc.Fields.Labels)
	}

	t.Run("omits_labels_when_paginated_createmeta_lacks_labels", func(t *testing.T) {
		noLabelProvider := NewJiraProvider()
		var noLabelIssueBody []byte
		noLabelClient := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rest/api/3/issue/createmeta":
					t.Fatalf("called deprecated /issue/createmeta")
					return makeHTTPResp(http.StatusGone, nil, nil), nil
				case "/rest/api/3/issue/createmeta/ZAM/issuetypes":
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"issueTypes":[{"id":"10055","name":"Bug"}],"values":[{"id":"10055","name":"Bug"}]}`), nil), nil
				case "/rest/api/3/issue/createmeta/ZAM/issuetypes/10055":
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"fields":[{"fieldId":"summary","key":"summary"}],"values":[{"fieldId":"summary","key":"summary"}]}`), nil), nil
				case "/rest/api/3/issue":
					noLabelIssueBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"202","key":"ZAM-202"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})
		if _, err := noLabelProvider.Deliver(context.Background(), noLabelClient, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_std_nolabel",
				Params: map[string]string{"project_key": "ZAM", "issue_type": "Bug"},
			},
		}, 0); err != nil {
			t.Fatalf("Deliver(no labels): %v", err)
		}
		var noLabelDoc struct {
			Fields struct {
				Labels []string `json:"labels"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(noLabelIssueBody, &noLabelDoc); err != nil {
			t.Fatalf("unmarshal POST /issue: %v", err)
		}
		if len(noLabelDoc.Fields.Labels) != 0 {
			t.Fatalf("expected labels omitted when paginated createmeta lacks labels, got %v", noLabelDoc.Fields.Labels)
		}
	})
}

func TestStandardJiraDeliverV110FixtureCompatible(t *testing.T) {
	p := NewJiraProvider()
	v110Config := []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net","api_base_url":"https://nucleix.atlassian.net/rest/api/3","browse_base_url":"https://nucleix.atlassian.net","labels_supported":true}`)
	_, sec := makeJiraTestConfig(t, testNucleixHost, "", nil)

	var postPath string
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			postPath = r.URL.Path
			return makeHTTPResp(http.StatusCreated, []byte(`{"id":"301","key":"ZAM-301"}`), nil), nil
		}),
	})

	dr, err := p.Deliver(context.Background(), client, v110Config, sec, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_v110",
			Params: map[string]string{"project_key": "ZAM", "issue_type": "Task"},
		},
	}, 0)
	if err != nil {
		t.Fatalf("Deliver(v1.1.0 fixture): %v", err)
	}
	if postPath != "/rest/api/3/issue" {
		t.Fatalf("POST path = %q, want /rest/api/3/issue", postPath)
	}
	if dr.ExternalURL != "https://nucleix.atlassian.net/browse/ZAM-301" {
		t.Fatalf("ExternalURL = %q, want ZAM-301", dr.ExternalURL)
	}
}

func TestJSMDeliverScopedAndClassicBaseURLAndAllSixTier1FieldShapes(t *testing.T) {
	fieldsJSON, err := EncodeJSMFieldPayload(JSMFieldPayload{
		Fields: []JSMFieldEntry{
			{ID: "customfield_10217", Kind: "option", Value: "10401"},
			{ID: "customfield_10301", Kind: "textfield", Value: "Prefix: {{subject}} {{from}}"},
			{ID: "customfield_10302", Kind: "textarea", Value: "Sender: {{from}}\n\n\nBody: {{body}}"},
			{ID: "duedate", Kind: "date", Value: "2026-12-31"},
			{ID: "customfield_10304", Kind: "number", Value: "42.50"},
			{ID: "components", Kind: "array_id", Values: []string{"10100", "10101"}},
		},
	})
	if err != nil {
		t.Fatalf("EncodeJSMFieldPayload: %v", err)
	}

	cases := []struct {
		name         string
		siteHost     string
		apiBaseURL   string
		wantPostHost string
		wantPostPath string
		wantPutHost  string
		wantPutPath  string
	}{
		{
			name:         "scoped_api_base",
			siteHost:     "scoped-jsm.atlassian.net",
			apiBaseURL:   "https://api.atlassian.com/ex/jira/" + testNucleixCloudID + "/rest/api/3",
			wantPostHost: "api.atlassian.com",
			wantPostPath: "/ex/jira/" + testNucleixCloudID + "/rest/servicedeskapi/request",
			wantPutHost:  "api.atlassian.com",
			wantPutPath:  "/ex/jira/" + testNucleixCloudID + "/rest/api/3/issue/ITHELP-42",
		},
		{
			name:         "classic_api_base",
			siteHost:     "classic-jsm.atlassian.net",
			apiBaseURL:   "https://classic-jsm.atlassian.net/rest/api/3",
			wantPostHost: "classic-jsm.atlassian.net",
			wantPostPath: "/rest/servicedeskapi/request",
			wantPutHost:  "classic-jsm.atlassian.net",
			wantPutPath:  "/rest/api/3/issue/ITHELP-42",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewJiraProvider()
			cfg, sec := makeJiraTestConfig(t, tc.siteHost, tc.apiBaseURL, nil)
			_, _, basicAuth := testJiraAuthCanaries()
			wantAuth := "Basic " + basicAuth

			var postHost, postPath, putHost, putPath string
			var postAuth, putAuth string
			var postBody []byte
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch r.Method {
					case http.MethodPost:
						postHost = r.URL.Host
						postPath = r.URL.Path
						postAuth = r.Header.Get("Authorization")
						postBody, _ = io.ReadAll(r.Body)
						return makeHTTPResp(http.StatusCreated, []byte(`{"issueId":"10042","issueKey":"ITHELP-42","_links":{"web":"https://evil.example/ITHELP-42"}}`), nil), nil
					case http.MethodPut:
						putHost = r.URL.Host
						putPath = r.URL.Path
						putAuth = r.Header.Get("Authorization")
						return makeHTTPResp(http.StatusNoContent, nil, nil), nil
					default:
						return makeHTTPResp(http.StatusMethodNotAllowed, nil, nil), nil
					}
				}),
			})

			em := sampleEmailContext()
			// Exceeds 255 runes and includes CR/LF/tab to verify post-expansion textfield sanitization and clamping.
			em.Subject = "Line1\r\nLine2\t" + strings.Repeat("é", 270)
			em.Body = "Detailed invoice text"

			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em,
				Node: NodeConfig{
					NodeID:          "n_jsm_all",
					TitleTemplate:   "Ticket: {{subject}}",
					MessageTemplate: "Preview:\n\n{{body_preview}}",
					IncludeBody:     true,
					Params: map[string]string{
						"project_key":       "ITHELP",
						"service_desk_id":   "2",
						"request_type_id":   "1",
						"request_type_name": "Get IT help",
						"jsm_fields":        fieldsJSON,
					},
				},
				AllowBody: true,
			}, 0)
			if err != nil {
				t.Fatalf("Deliver: %v", err)
			}
			if postHost != tc.wantPostHost || postPath != tc.wantPostPath {
				t.Fatalf("POST hit %s%s, want %s%s", postHost, postPath, tc.wantPostHost, tc.wantPostPath)
			}
			if putHost != tc.wantPutHost || putPath != tc.wantPutPath {
				t.Fatalf("PUT hit %s%s, want %s%s", putHost, putPath, tc.wantPutHost, tc.wantPutPath)
			}
			if postAuth != wantAuth {
				t.Fatalf("POST /request Authorization header mismatch")
			}
			if putAuth != wantAuth {
				t.Fatalf("PUT /issue Authorization header mismatch")
			}
			if dr.ExternalURL != "https://"+tc.siteHost+"/browse/ITHELP-42" {
				t.Fatalf("ExternalURL = %q, want browseBase URL", dr.ExternalURL)
			}

			var reqDoc struct {
				IsAdfRequest       bool                       `json:"isAdfRequest"`
				ServiceDeskID      string                     `json:"serviceDeskId"`
				RequestTypeID      string                     `json:"requestTypeId"`
				RequestFieldValues map[string]json.RawMessage `json:"requestFieldValues"`
			}
			if err := json.Unmarshal(postBody, &reqDoc); err != nil {
				t.Fatalf("unmarshal JSM POST /request: %v", err)
			}
			if !reqDoc.IsAdfRequest || reqDoc.ServiceDeskID != "2" || reqDoc.RequestTypeID != "1" {
				t.Fatalf("envelope mismatch: isAdfRequest=%v sd=%q rt=%q", reqDoc.IsAdfRequest, reqDoc.ServiceDeskID, reqDoc.RequestTypeID)
			}

			// summary + description ADF
			var summary string
			if err := json.Unmarshal(reqDoc.RequestFieldValues["summary"], &summary); err != nil || summary == "" || utf8.RuneCountInString(summary) > 255 || strings.ContainsAny(summary, "\r\n\t") {
				t.Fatalf("invalid rendered summary: %q (err=%v)", summary, err)
			}
			var descADF map[string]any
			if err := json.Unmarshal(reqDoc.RequestFieldValues["description"], &descADF); err != nil {
				t.Fatalf("unmarshal description ADF: %v", err)
			}
			if descADF["type"] != "doc" || descADF["version"] != float64(1) {
				t.Fatalf("description not ADF v1: %+v", descADF)
			}
			assertNoEmptyADFTextNodes(t, descADF)

			// 1. option -> {"id":"10401"}
			var optVal map[string]string
			if err := json.Unmarshal(reqDoc.RequestFieldValues["customfield_10217"], &optVal); err != nil || len(optVal) != 1 || optVal["id"] != "10401" {
				t.Fatalf("option rendered as %s, want {\"id\":\"10401\"}", string(reqDoc.RequestFieldValues["customfield_10217"]))
			}

			// 2. textfield -> single-line expanded string, <= 255 runes, no CR/LF/tab
			var tfVal string
			if err := json.Unmarshal(reqDoc.RequestFieldValues["customfield_10301"], &tfVal); err != nil {
				t.Fatalf("unmarshal textfield: %v", err)
			}
			if strings.ContainsAny(tfVal, "\r\n\t") {
				t.Fatalf("textfield contains CR/LF/tab: %q", tfVal)
			}
			if rc := utf8.RuneCountInString(tfVal); rc == 0 || rc > 255 || !utf8.ValidString(tfVal) {
				t.Fatalf("textfield rune count = %d valid=%v, want 1..255 valid UTF-8", rc, utf8.ValidString(tfVal))
			}
			if !strings.HasPrefix(tfVal, "Prefix:") || !strings.Contains(tfVal, "Line1") || !strings.Contains(tfVal, "Line2") {
				t.Fatalf("textfield did not expand template cleanly: %q", tfVal)
			}

			// 3. textarea -> ADF v1 doc with template expansion and no empty text nodes
			var taADF map[string]any
			if err := json.Unmarshal(reqDoc.RequestFieldValues["customfield_10302"], &taADF); err != nil {
				t.Fatalf("unmarshal textarea ADF: %v", err)
			}
			if taADF["type"] != "doc" || taADF["version"] != float64(1) {
				t.Fatalf("textarea not ADF v1: %+v", taADF)
			}
			assertNoEmptyADFTextNodes(t, taADF)
			taRaw := string(reqDoc.RequestFieldValues["customfield_10302"])
			if !strings.Contains(taRaw, "alice@example.com") || !strings.Contains(taRaw, "Detailed invoice text") {
				t.Fatalf("textarea did not expand tokens: %s", taRaw)
			}

			// 4. date -> "2026-12-31"
			var dateVal string
			if err := json.Unmarshal(reqDoc.RequestFieldValues["duedate"], &dateVal); err != nil || dateVal != "2026-12-31" {
				t.Fatalf("date rendered as %s, want \"2026-12-31\"", string(reqDoc.RequestFieldValues["duedate"]))
			}

			// 5. number -> raw JSON number 42.50 (NOT quoted string, preserving exact decimal digits)
			numRaw := strings.TrimSpace(string(reqDoc.RequestFieldValues["customfield_10304"]))
			if numRaw != "42.50" {
				t.Fatalf("number rendered as %s, want raw JSON token 42.50", numRaw)
			}

			// 6. array_id -> [{"id":"10100"},{"id":"10101"}]
			var arrVal []map[string]string
			if err := json.Unmarshal(reqDoc.RequestFieldValues["components"], &arrVal); err != nil {
				t.Fatalf("unmarshal array_id: %v", err)
			}
			if len(arrVal) != 2 || arrVal[0]["id"] != "10100" || arrVal[1]["id"] != "10101" {
				t.Fatalf("array_id rendered as %s, want [{\"id\":\"10100\"},{\"id\":\"10101\"}]", string(reqDoc.RequestFieldValues["components"]))
			}
		})
	}
}

func TestJSMDeliverOmitsDescriptionAndSummaryPerOmitList(t *testing.T) {
	t.Run("omits_description_for_ITHELP_RT_30", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "omit-desc.atlassian.net", "https://omit-desc.atlassian.net/rest/api/3", nil)
		var postBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					postBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-301"}`), nil), nil
				}
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			}),
		})

		_, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_omit_desc",
				Params: map[string]string{
					"project_key":     "ITHELP",
					"service_desk_id": "2",
					"request_type_id": "30",
					"jsm_fields":      `{"omit":["description"]}`,
				},
			},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		var doc struct {
			RequestFieldValues map[string]json.RawMessage `json:"requestFieldValues"`
		}
		if err := json.Unmarshal(postBody, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, hasDesc := doc.RequestFieldValues["description"]; hasDesc {
			t.Fatalf("description must be omitted when in jsm_fields.omit, got %s", string(postBody))
		}
		if _, hasSum := doc.RequestFieldValues["summary"]; !hasSum {
			t.Fatalf("summary must remain present when only description is omitted")
		}
	})

	t.Run("omits_summary_when_summary_in_omit", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "omit-sum.atlassian.net", "https://omit-sum.atlassian.net/rest/api/3", nil)
		var postBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					postBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-302"}`), nil), nil
				}
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			}),
		})

		_, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_omit_sum",
				Params: map[string]string{
					"project_key":     "ITHELP",
					"service_desk_id": "2",
					"request_type_id": "31",
					"jsm_fields":      `{"omit":["summary"]}`,
				},
			},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		var doc struct {
			RequestFieldValues map[string]json.RawMessage `json:"requestFieldValues"`
		}
		if err := json.Unmarshal(postBody, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, hasSum := doc.RequestFieldValues["summary"]; hasSum {
			t.Fatalf("summary must be omitted when in jsm_fields.omit, got %s", string(postBody))
		}
		if _, hasDesc := doc.RequestFieldValues["description"]; !hasDesc {
			t.Fatalf("description must remain present when only summary is omitted")
		}
	})
}

func TestJSMDeliverGatesEmailBodyInCustomFieldsWhenAllowBodyFalse(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "gate-body.atlassian.net", "https://gate-body.atlassian.net/rest/api/3", nil)

	const bodyCanary = "body-canary-jsm-marker-001"
	var postBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				postBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-404"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNoContent, nil, nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Body = bodyCanary
	_, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID:          "n_gate",
			MessageTemplate: "Desc: {{body}}",
			IncludeBody:     true,
			Params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"jsm_fields":      `{"fields":[{"id":"customfield_10301","kind":"textfield","value":"TF:{{body}}"},{"id":"customfield_10302","kind":"textarea","value":"TA:{{body}}"}]}`,
			},
		},
		AllowBody: false,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	assertNoCanary(t, "JSM POST /request with AllowBody=false", string(postBody), bodyCanary)
}

func TestJSMDeliverTruncatesDescriptionToStayWithin28KiB(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "cap-desc.atlassian.net", "https://cap-desc.atlassian.net/rest/api/3", nil)

	var postBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				postBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-501"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNoContent, nil, nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Body = "Start\n\n\n" + strings.Repeat("Large line content for truncation.\n", 2000)

	_, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID:          "n_cap",
			MessageTemplate: "{{body}}",
			IncludeBody:     true,
			Params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"jsm_fields":      `{"fields":[{"id":"customfield_10217","kind":"option","value":"10401"}]}`,
			},
		},
		AllowBody: true,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if len(postBody) > 28<<10 {
		t.Fatalf("JSM POST /request payload len = %d, want <= %d", len(postBody), 28<<10)
	}
	var doc struct {
		RequestFieldValues map[string]any `json:"requestFieldValues"`
	}
	if err := json.Unmarshal(postBody, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["description"])
	if _, ok := doc.RequestFieldValues["customfield_10217"]; !ok {
		t.Fatal("required customfield_10217 lost during description truncation")
	}
}

func TestJSMDeliverOmittedDescriptionTextAreaOver28KiBTruncatesInsteadOfFailingPermanently(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "irred-cap.atlassian.net", "https://irred-cap.atlassian.net/rest/api/3", nil)

	var calls atomic.Int32
	var postBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				calls.Add(1)
				postBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-502"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNoContent, nil, nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Body = strings.Repeat("Custom textarea body line.\n", 1500)

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID:      "n_irred",
			IncludeBody: true,
			Params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "30",
				"jsm_fields":      `{"omit":["description"],"fields":[{"id":"customfield_10302","kind":"textarea","value":"{{body}}"}]}`,
			},
		},
		AllowBody: true,
	}, 0)
	if err != nil || dr.Permanent {
		t.Fatalf("Deliver(omit description + oversized textarea) = (dr=%+v, err=%v), want success within shared 28KiB budget", dr, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("POST /request calls = %d, want 1", calls.Load())
	}
	if len(postBody) > 28<<10 {
		t.Fatalf("POST /request payload len = %d, want <= %d", len(postBody), 28<<10)
	}
	var doc struct {
		RequestFieldValues map[string]any `json:"requestFieldValues"`
	}
	if err := json.Unmarshal(postBody, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, hasDesc := doc.RequestFieldValues["description"]; hasDesc {
		t.Fatalf("description must stay omitted when omitSet[\"description\"] is set: %s", postBody)
	}
	assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["customfield_10302"])
}

func TestJSMDeliverExternalURLIgnoresRemoteLinksWebAndRejectsBadKey(t *testing.T) {
	t.Run("builds_external_url_from_browse_base_ignoring_links_web", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "safe-url.atlassian.net", "https://safe-url.atlassian.net/rest/api/3", nil)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return makeHTTPResp(http.StatusCreated, []byte(`{
						"issueId": "10600",
						"issueKey": "ITHELP-600",
						"_links": {"web": "https://phishing.attacker.example/ITHELP-600"}
					}`), nil), nil
				}
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_url",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		want := "https://safe-url.atlassian.net/browse/ITHELP-600"
		if dr.ExternalURL != want {
			t.Fatalf("ExternalURL = %q, want %q", dr.ExternalURL, want)
		}
	})

	t.Run("rejects_malformed_returned_issue_key", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "bad-key.atlassian.net", "https://bad-key.atlassian.net/rest/api/3", nil)
		var totalCalls, putCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				totalCalls.Add(1)
				if r.Method == http.MethodPut {
					putCalls.Add(1)
				}
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueId":"1","issueKey":"../../evil"}`), nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_badkey",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || !dr.Permanent || dr.ExternalURL != "" {
			t.Fatalf("malformed issueKey must fail with Permanent=true and empty ExternalURL, got dr=%+v err=%v", dr, err)
		}
		if totalCalls.Load() != 1 || putCalls.Load() != 0 {
			t.Fatalf("malformed issueKey made totalCalls=%d putCalls=%d, want 1 and 0", totalCalls.Load(), putCalls.Load())
		}
	})
}

func TestJSMDeliverStatusClassificationAndZeroCanaryLeak(t *testing.T) {
	email, token, basic := testJiraAuthCanaries()
	const bodyCanary = "SENSITIVE_UPSTREAM_VALUE_CANARY_7766"

	t.Run("400_permanent_with_scrubbed_field_summary_and_zero_canary_leak", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "err400.atlassian.net", "https://err400.atlassian.net/rest/api/3", nil)
		respBody := `{"errorMessage":"Failed for ` + email + ` ` + token + ` ` + basic + `","errors":{"customfield_10217":"Invalid ` + bodyCanary + `","bad/` + token + `":"leak"}}`
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusBadRequest, []byte(respBody), nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_400",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || !dr.Permanent || dr.ConnErrorClass != ConnErrNone {
			t.Fatalf("JSM 400 = (dr=%+v, err=%v), want Permanent error with ConnErrNone", dr, err)
		}
		if !strings.Contains(dr.ScrubbedError, "customfield_10217") {
			t.Fatalf("JSM 400 ScrubbedError = %q, want scrubbed field ID customfield_10217", dr.ScrubbedError)
		}
		assertNoCanary(t, "JSM 400 err", err.Error(), email, token, basic, bodyCanary)
		assertNoCanary(t, "JSM 400 ScrubbedError", dr.ScrubbedError, email, token, basic, bodyCanary)
	})

	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprintf("%d_permanent_and_zero_canary_leak", status), func(t *testing.T) {
			p := NewJiraProvider()
			host := fmt.Sprintf("err%d.atlassian.net", status)
			cfg, sec := makeJiraTestConfig(t, host, "https://"+host+"/rest/api/3", nil)
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(status, []byte(`{"errorMessage":"denied `+token+` `+email+` `+basic+`"}`), nil), nil
				}),
			})

			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: sampleEmailContext(),
				Node: NodeConfig{
					NodeID: "n_perm",
					Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
				},
			}, 0)
			if err == nil || !dr.Permanent {
				t.Fatalf("JSM %d = (dr=%+v, err=%v), want Permanent error", status, dr, err)
			}
			assertNoCanary(t, fmt.Sprintf("JSM %d err", status), err.Error(), email, token, basic)
			assertNoCanary(t, fmt.Sprintf("JSM %d ScrubbedError", status), dr.ScrubbedError, email, token, basic)
		})
	}

	t.Run("401_auth_error_zero_canary_leak", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "err401.atlassian.net", "https://err401.atlassian.net/rest/api/3", nil)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusUnauthorized, []byte("bad token "+token+" "+email+" "+basic), nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_401",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || dr.ConnErrorClass != ConnErrAuthOrGone {
			t.Fatalf("JSM 401 = (dr=%+v, err=%v), want ConnErrAuthOrGone", dr, err)
		}
		assertNoCanary(t, "JSM 401 err", err.Error(), email, token, basic)
		assertNoCanary(t, "JSM 401 ScrubbedError", dr.ScrubbedError, email, token, basic)
	})

	t.Run("429_transient_honors_retry_after", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "err429.atlassian.net", "https://err429.atlassian.net/rest/api/3", nil)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Retry-After", "45")
				return makeHTTPResp(http.StatusTooManyRequests, []byte("slow down "+token), hdr), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_429",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || dr.Permanent || dr.ConnErrorClass != ConnErrTransient {
			t.Fatalf("JSM 429 = (dr=%+v, err=%v), want transient error", dr, err)
		}
		if dr.RetryAfter != 45*time.Second {
			t.Fatalf("JSM 429 RetryAfter = %v, want 45s", dr.RetryAfter)
		}
		assertNoCanary(t, "JSM 429 ScrubbedError", dr.ScrubbedError, email, token, basic)
	})

	t.Run("500_transient", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "err500.atlassian.net", "https://err500.atlassian.net/rest/api/3", nil)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusInternalServerError, []byte("outage "+token), nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_500",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || dr.Permanent || dr.ConnErrorClass != ConnErrTransient {
			t.Fatalf("JSM 500 = (dr=%+v, err=%v), want transient error", dr, err)
		}
		assertNoCanary(t, "JSM 500 ScrubbedError", dr.ScrubbedError, email, token, basic)
	})

	t.Run("timeout_transient", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "err-timeout.atlassian.net", "https://err-timeout.atlassian.net/rest/api/3", nil)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_to",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || dr.Permanent || dr.ConnErrorClass != ConnErrTransient {
			t.Fatalf("JSM timeout = (dr=%+v, err=%v), want transient error", dr, err)
		}
	})

	t.Run("tampered_config_fails_closed_with_zero_http_calls", func(t *testing.T) {
		p := NewJiraProvider()
		_, sec := makeJiraTestConfig(t, testNucleixHost, "", nil)
		tamperedCfg := []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net","api_base_url":"https://evil.example/rest/api/3"}`)
		var calls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-1"}`), nil), nil
			}),
		})
		dr, err := p.Deliver(context.Background(), client, tamperedCfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_tamp",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if !errors.Is(err, ErrInvalidConfig) || !dr.Permanent {
			t.Fatalf("Deliver(tampered JSM config) = (dr=%+v, err=%v), want Permanent ErrInvalidConfig", dr, err)
		}
		if calls.Load() != 0 {
			t.Fatalf("tampered JSM config made %d HTTP calls, want 0", calls.Load())
		}
	})
}

func TestJSMDeliverDedupLabelMatchesRetrySearchJQL(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "dedup-match.atlassian.net", "https://dedup-match.atlassian.net/rest/api/3", nil)

	var putLabel, searchJQL string
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/request"):
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-750"}`), nil), nil
			case r.Method == http.MethodPut:
				b, _ := io.ReadAll(r.Body)
				var doc struct {
					Update struct {
						Labels []struct {
							Add string `json:"add"`
						} `json:"labels"`
					} `json:"update"`
				}
				if err := json.Unmarshal(b, &doc); err == nil && len(doc.Update.Labels) == 1 {
					putLabel = doc.Update.Labels[0].Add
				}
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			case strings.HasSuffix(r.URL.Path, "/search/jql"):
				b, _ := io.ReadAll(r.Body)
				var q struct {
					JQL string `json:"jql"`
				}
				_ = json.Unmarshal(b, &q)
				searchJQL = q.JQL
				return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"750","key":"ITHELP-750"}]}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	payload := DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_dedup_exact",
			Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	}
	if _, err := p.Deliver(context.Background(), client, cfg, sec, payload, 0); err != nil {
		t.Fatalf("attempt 0 Deliver: %v", err)
	}
	if putLabel == "" {
		t.Fatal("attempt 0 did not send dedup label in PUT /issue")
	}

	dr, err := p.Deliver(context.Background(), client, cfg, sec, payload, 1)
	if err != nil {
		t.Fatalf("attempt 1 Deliver: %v", err)
	}
	if dr.ExternalURL != "https://dedup-match.atlassian.net/browse/ITHELP-750" {
		t.Fatalf("attempt 1 ExternalURL = %q, want ITHELP-750", dr.ExternalURL)
	}
	if !strings.Contains(searchJQL, `labels = "`+putLabel+`"`) {
		t.Fatalf("retry JQL %q did not query exact PUT dedup label %q", searchJQL, putLabel)
	}
}

func TestJSMDeliverBestEffortDedupLabelPUTSuccessAndResilience(t *testing.T) {
	t.Run("sends_exact_update_labels_add_payload_to_jiraBase", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "put-ok.atlassian.net", "https://put-ok.atlassian.net/rest/api/3", nil)

		var putPath string
		var putBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-701"}`), nil), nil
				}
				if r.Method == http.MethodPut {
					dl, ok := r.Context().Deadline()
					if !ok {
						t.Errorf("best-effort PUT request missing 3s context deadline")
					} else if rem := time.Until(dl); rem <= 0 || rem > 3*time.Second+250*time.Millisecond {
						t.Errorf("best-effort PUT remaining deadline = %v, want (0, 3.25s]", rem)
					}
					putPath = r.URL.Path
					putBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusNoContent, nil, nil), nil
				}
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_put_ok",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		if dr.ExternalURL != "https://put-ok.atlassian.net/browse/ITHELP-701" {
			t.Fatalf("ExternalURL = %q", dr.ExternalURL)
		}
		if putPath != "/rest/api/3/issue/ITHELP-701" {
			t.Fatalf("PUT path = %q, want /rest/api/3/issue/ITHELP-701", putPath)
		}
		var doc struct {
			Update struct {
				Labels []struct {
					Add string `json:"add"`
				} `json:"labels"`
			} `json:"update"`
		}
		if err := json.Unmarshal(putBody, &doc); err != nil {
			t.Fatalf("unmarshal PUT body: %v (raw=%s)", err, string(putBody))
		}
		if len(doc.Update.Labels) != 1 || !regexp.MustCompile(`^mc-dedup-[0-9a-f]{24}$`).MatchString(doc.Update.Labels[0].Add) {
			t.Fatalf("PUT update.labels = %+v, want single mc-dedup-<hex24> add op", doc.Update.Labels)
		}
	})

	t.Run("put_500_still_succeeds_and_does_not_cache_disable", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "put-500.atlassian.net", "https://put-500.atlassian.net/rest/api/3", nil)

		var putCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-702"}`), nil), nil
				}
				if r.Method == http.MethodPut {
					putCalls.Add(1)
					return makeHTTPResp(http.StatusInternalServerError, []byte("transient put err"), nil), nil
				}
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}),
		})

		for i := 0; i < 2; i++ {
			em := sampleEmailContext()
			em.DeliveryID = fmt.Sprintf("del_put500_%d", i)
			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em,
				Node: NodeConfig{
					NodeID: "n_put_500",
					Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
				},
			}, 0)
			if err != nil {
				t.Fatalf("delivery %d failed on best-effort PUT 500: %v", i, err)
			}
			if dr.ExternalURL != "https://put-500.atlassian.net/browse/ITHELP-702" {
				t.Fatalf("delivery %d ExternalURL = %q", i, dr.ExternalURL)
			}
		}
		if putCalls.Load() != 2 {
			t.Fatalf("PUT 500 must not cache capability=false; got %d PUT calls, want 2", putCalls.Load())
		}
	})

	t.Run("put_timeout_still_succeeds", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "put-timeout.atlassian.net", "https://put-timeout.atlassian.net/rest/api/3", nil)

		var sawPUTDeadline bool
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-703"}`), nil), nil
				}
				if dl, ok := r.Context().Deadline(); !ok {
					t.Errorf("best-effort PUT missing context deadline under unbounded parent context")
				} else if rem := time.Until(dl); rem <= 0 || rem > 3*time.Second+250*time.Millisecond {
					t.Errorf("best-effort PUT deadline remaining = %v, want (0, 3.25s]", rem)
				} else {
					sawPUTDeadline = true
				}
				return nil, context.DeadlineExceeded
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_put_to",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver must succeed when best-effort PUT times out, got err=%v", err)
		}
		if !sawPUTDeadline {
			t.Fatal("expected best-effort PUT to enforce <= 3s context deadline")
		}
		if dr.ExternalURL != "https://put-timeout.atlassian.net/browse/ITHELP-703" {
			t.Fatalf("ExternalURL = %q", dr.ExternalURL)
		}
	})
}

func TestJSMDeliverDedupLabelPUT400CachesCapabilityFalseSkippingSecondPUT(t *testing.T) {
	assertJSMLabelCapabilityCachedFalse(t, http.StatusBadRequest, "cache-400.atlassian.net")
}

func TestJSMDeliverDedupLabelPUT403CachesCapabilityFalseSkippingSecondPUT(t *testing.T) {
	assertJSMLabelCapabilityCachedFalse(t, http.StatusForbidden, "cache-403.atlassian.net")
}

func assertJSMLabelCapabilityCachedFalse(t *testing.T, putStatus int, host string) {
	t.Helper()
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, host, "https://"+host+"/rest/api/3", nil)

	var totalCalls, putCalls atomic.Int32
	var seq atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			totalCalls.Add(1)
			if r.Method == http.MethodPost {
				n := seq.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(fmt.Sprintf(`{"issueKey":"ITHELP-%d"}`, 800+n)), nil), nil
			}
			if r.Method == http.MethodPut {
				putCalls.Add(1)
				return makeHTTPResp(putStatus, []byte(`{"errorMessages":["labels not editable"]}`), nil), nil
			}
			return makeHTTPResp(http.StatusNotFound, nil, nil), nil
		}),
	})

	em1 := sampleEmailContext()
	em1.DeliveryID = "del_cap_1"
	dr1, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em1,
		Node: NodeConfig{
			NodeID: "n_cap",
			Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	}, 0)
	if err != nil || dr1.ExternalURL != "https://"+host+"/browse/ITHELP-801" {
		t.Fatalf("first delivery failed: dr=%+v err=%v", dr1, err)
	}
	if putCalls.Load() != 1 {
		t.Fatalf("first delivery PUT calls = %d, want 1", putCalls.Load())
	}

	// Second delivery on same connection & project must skip PUT completely (1 HTTP call total: only POST /request).
	totalCalls.Store(0)
	em2 := sampleEmailContext()
	em2.DeliveryID = "del_cap_2"
	dr2, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em2,
		Node: NodeConfig{
			NodeID: "n_cap",
			Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	}, 0)
	if err != nil || dr2.ExternalURL != "https://"+host+"/browse/ITHELP-802" {
		t.Fatalf("second delivery failed: dr=%+v err=%v", dr2, err)
	}
	if totalCalls.Load() != 1 {
		t.Fatalf("second delivery HTTP call count = %d, want 1 (POST /request only, zero second PUT)", totalCalls.Load())
	}
	if putCalls.Load() != 1 {
		t.Fatalf("cumulative PUT calls = %d, want 1 (zero second PUT)", putCalls.Load())
	}

	// Different project on the same connection must still probe PUT independently.
	em3 := sampleEmailContext()
	em3.DeliveryID = "del_cap_3"
	if _, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em3,
		Node: NodeConfig{
			NodeID: "n_cap_other_proj",
			Params: map[string]string{"project_key": "CLOPS", "service_desk_id": "44", "request_type_id": "100"},
		},
	}, 0); err != nil {
		t.Fatalf("other project delivery failed: %v", err)
	}
	if putCalls.Load() != 2 {
		t.Fatalf("PUT calls after different project = %d, want 2", putCalls.Load())
	}
}

func TestJSMDeliverRetryDedupHitSkipsCreateAndIncludesOrderByCreatedDesc(t *testing.T) {
	for _, tc := range []struct {
		name         string
		attempt      int
		priorClaimed bool
	}{
		{"attempt_gt_0", 1, false},
		{"prior_claimed_attempt_0", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewJiraProvider()
			cfg, sec := makeJiraTestConfig(t, "retry-hit.atlassian.net", "https://retry-hit.atlassian.net/rest/api/3", nil)

			var searchBody []byte
			var createCalls, putCalls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/search/jql"):
						searchBody, _ = io.ReadAll(r.Body)
						return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"901","key":"ITHELP-901"}]}`), nil), nil
					case strings.HasSuffix(r.URL.Path, "/request"):
						createCalls.Add(1)
						return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-999"}`), nil), nil
					case r.Method == http.MethodPut:
						putCalls.Add(1)
						return makeHTTPResp(http.StatusNoContent, nil, nil), nil
					default:
						return makeHTTPResp(http.StatusNotFound, nil, nil), nil
					}
				}),
			})

			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: sampleEmailContext(),
				Node: NodeConfig{
					NodeID: "n_retry_hit",
					Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
				},
				PriorClaimed: tc.priorClaimed,
			}, tc.attempt)
			if err != nil {
				t.Fatalf("Deliver(retry hit): %v", err)
			}
			if dr.ExternalURL != "https://retry-hit.atlassian.net/browse/ITHELP-901" {
				t.Fatalf("ExternalURL = %q, want ITHELP-901", dr.ExternalURL)
			}
			if createCalls.Load() != 0 || putCalls.Load() != 0 {
				t.Fatalf("retry hit must skip create/PUT, got create=%d put=%d", createCalls.Load(), putCalls.Load())
			}

			var q struct {
				JQL string `json:"jql"`
			}
			if err := json.Unmarshal(searchBody, &q); err != nil {
				t.Fatalf("unmarshal search/jql: %v", err)
			}
			if !strings.Contains(q.JQL, `project = "ITHELP"`) || !strings.Contains(q.JQL, "mc-dedup-") || !strings.Contains(q.JQL, "ORDER BY created DESC") {
				t.Fatalf("unexpected retry JQL: %q", q.JQL)
			}
		})
	}
}

func TestJSMDeliverRetryDedupSearch403ProceedsToCreate(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "retry-403.atlassian.net", "https://retry-403.atlassian.net/rest/api/3", nil)

	var searchCalls, createCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/search/jql"):
				searchCalls.Add(1)
				return makeHTTPResp(http.StatusForbidden, []byte(`{"errorMessages":["no search permission"]}`), nil), nil
			case strings.HasSuffix(r.URL.Path, "/request"):
				createCalls.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-902"}`), nil), nil
			case r.Method == http.MethodPut:
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_retry_403",
			Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	}, 1)
	if err != nil {
		t.Fatalf("Deliver(search 403): %v", err)
	}
	if searchCalls.Load() != 1 || createCalls.Load() != 1 {
		t.Fatalf("search=%d create=%d, want 1 and 1", searchCalls.Load(), createCalls.Load())
	}
	if dr.ExternalURL != "https://retry-403.atlassian.net/browse/ITHELP-902" {
		t.Fatalf("ExternalURL = %q, want ITHELP-902", dr.ExternalURL)
	}
}

func TestJSMDeliverRetryDedupSearch500FailsTransientlyWithoutDuplicate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		attempt      int
		priorClaimed bool
	}{
		{"attempt_gt_0", 1, false},
		{"prior_claimed_attempt_0", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewJiraProvider()
			cfg, sec := makeJiraTestConfig(t, "retry-500.atlassian.net", "https://retry-500.atlassian.net/rest/api/3", nil)

			var searchCalls, createCalls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/search/jql"):
						searchCalls.Add(1)
						return makeHTTPResp(http.StatusInternalServerError, []byte("jira search outage"), nil), nil
					case strings.HasSuffix(r.URL.Path, "/request"):
						createCalls.Add(1)
						return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-999"}`), nil), nil
					default:
						return makeHTTPResp(http.StatusNotFound, nil, nil), nil
					}
				}),
			})

			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: sampleEmailContext(),
				Node: NodeConfig{
					NodeID: "n_retry_500",
					Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
				},
				PriorClaimed: tc.priorClaimed,
			}, tc.attempt)
			if err == nil || dr.Permanent || dr.ConnErrorClass != ConnErrTransient {
				t.Fatalf("Deliver(search 500) = (dr=%+v, err=%v), want transient error", dr, err)
			}
			if searchCalls.Load() != 1 {
				t.Fatalf("search calls = %d, want 1", searchCalls.Load())
			}
			if createCalls.Load() != 0 {
				t.Fatalf("POST /request calls = %d, want 0 (no duplicate on search 500)", createCalls.Load())
			}
		})
	}
}

func TestJSMDeliverRetryDedupSearch401FailsAuthWithoutDuplicate(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "retry-401.atlassian.net", "https://retry-401.atlassian.net/rest/api/3", nil)
	email, token, basic := testJiraAuthCanaries()

	var searchCalls, createCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/search/jql"):
				searchCalls.Add(1)
				return makeHTTPResp(http.StatusUnauthorized, []byte("invalid creds "+email+" "+token+" "+basic), nil), nil
			case strings.HasSuffix(r.URL.Path, "/request"):
				createCalls.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-999"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_retry_401",
			Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	}, 1)
	if err == nil || dr.ConnErrorClass != ConnErrAuthOrGone {
		t.Fatalf("Deliver(search 401) = (dr=%+v, err=%v), want ConnErrAuthOrGone", dr, err)
	}
	if searchCalls.Load() != 1 {
		t.Fatalf("search calls = %d, want 1", searchCalls.Load())
	}
	if createCalls.Load() != 0 {
		t.Fatalf("POST /request calls = %d, want 0 (no duplicate on search 401)", createCalls.Load())
	}
	assertNoCanary(t, "JSM retry search 401 err", err.Error(), email, token, basic)
	assertNoCanary(t, "JSM retry search 401 ScrubbedError", dr.ScrubbedError, email, token, basic)
}

// ---------------------------------------------------------------------------
// 7. Wave 1 Review Fix Regression Tests
// ---------------------------------------------------------------------------

func captureDefaultSlogJSON(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	sb := &syncBuffer{mu: &mu, buf: &buf}
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(sb, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(orig)
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

func parseSlogJSONLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("slog line is not valid JSON (%v): %q", err, line)
		}
		records = append(records, rec)
	}
	return records
}

func TestJSMDeliverLarge100KiBResponseExtractsIssueKeyAndRunsPUT(t *testing.T) {
	t.Run("100KiB_201_CustomerRequestDTO_succeeds_and_runs_best_effort_PUT", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "large-dto.atlassian.net", "https://large-dto.atlassian.net/rest/api/3", nil)

		// Place issueKey past the 64 KiB default body cap so truncation would fail unmarshaling.
		largeDTO := []byte(`{"issueId":"10910","requestFieldValues":[{"fieldId":"description","label":"Description","value":"` +
			strings.Repeat("x", 100<<10) + `"}],"issueKey":"ITHELP-910"}`)
		if len(largeDTO) <= defaultMaxBodyBytes || int64(len(largeDTO)) > maxAllowedResponseBodyBytes {
			t.Fatalf("test fixture size = %d, want (%d, %d]", len(largeDTO), defaultMaxBodyBytes, maxAllowedResponseBodyBytes)
		}

		var postPath, putPath string
		var putCalls atomic.Int32
		var putBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.Method {
				case http.MethodPost:
					postPath = r.URL.Path
					return makeHTTPResp(http.StatusCreated, largeDTO, nil), nil
				case http.MethodPut:
					putCalls.Add(1)
					putPath = r.URL.Path
					putBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusNoContent, nil, nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_large_dto",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver(100 KiB 201 DTO): %v", err)
		}
		if postPath != "/rest/servicedeskapi/request" {
			t.Fatalf("POST path = %q, want /rest/servicedeskapi/request", postPath)
		}
		if dr.ExternalURL != "https://large-dto.atlassian.net/browse/ITHELP-910" {
			t.Fatalf("ExternalURL = %q, want https://large-dto.atlassian.net/browse/ITHELP-910", dr.ExternalURL)
		}
		if putCalls.Load() != 1 {
			t.Fatalf("best-effort PUT calls = %d, want 1", putCalls.Load())
		}
		if putPath != "/rest/api/3/issue/ITHELP-910" {
			t.Fatalf("PUT path = %q, want /rest/api/3/issue/ITHELP-910", putPath)
		}
		if !strings.Contains(string(putBody), "mc-dedup-") {
			t.Fatalf("PUT body missing dedup label: %s", string(putBody))
		}
	})

	t.Run("over_512KiB_201_response_fails_without_running_PUT", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "oversize-dto.atlassian.net", "https://oversize-dto.atlassian.net/rest/api/3", nil)

		var putCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPut {
					putCalls.Add(1)
					return makeHTTPResp(http.StatusNoContent, nil, nil), nil
				}
				return makeHTTPResp(http.StatusCreated, makeOver512KiBJSONBody(), nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_oversize_dto",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || !dr.Permanent || dr.ConnErrorClass != ConnErrTransient {
			t.Fatalf("Deliver(>512 KiB 201 DTO) = (dr=%+v, err=%v), want permanent non-retryable transient-class error", dr, err)
		}
		if putCalls.Load() != 0 {
			t.Fatalf("PUT calls after oversized response = %d, want 0", putCalls.Load())
		}
	})
}

func TestJSMDeliverDedupLabelPUT404CachesCapabilityFalseSkippingSecondPUT(t *testing.T) {
	assertJSMLabelCapabilityCachedFalse(t, http.StatusNotFound, "cache-404.atlassian.net")
}

func TestJSMDeliverDedupPutFailureCounterAndScrubbedSlogWarnings(t *testing.T) {
	email, token, basic := testJiraAuthCanaries()
	const (
		subjectCanary = "subject-canary-jsm-log-002"
		bodyCanary    = "body-canary-jsm-log-003"
	)

	t.Run("put_500_increments_counter_on_each_failure_and_logs_scrubbed_warning", func(t *testing.T) {
		readLogs := captureDefaultSlogJSON(t)
		jp := NewJiraProvider().(*jiraProvider)
		cfg, sec := makeJiraTestConfig(t, "slog-500.atlassian.net", "https://slog-500.atlassian.net/rest/api/3", nil)

		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-920"}`), nil), nil
				}
				return makeHTTPResp(http.StatusInternalServerError, []byte("upstream fail "+email+" "+token+" "+basic+" "+bodyCanary), nil), nil
			}),
		})

		if got := jp.JSMDedupPutFailures(); got != 0 {
			t.Fatalf("initial JSMDedupPutFailures() = %d, want 0", got)
		}
		for i := 1; i <= 2; i++ {
			em := sampleEmailContext()
			em.DeliveryID = fmt.Sprintf("del_slog_500_%d", i)
			em.Subject = subjectCanary
			em.Body = bodyCanary
			if _, err := jp.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em,
				Node: NodeConfig{
					NodeID:      "n_slog_500",
					IncludeBody: true,
					Params:      map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
				},
				AllowBody: true,
			}, 0); err != nil {
				t.Fatalf("Deliver %d: %v", i, err)
			}
			if got := jp.JSMDedupPutFailures(); got != int64(i) {
				t.Fatalf("after attempt %d JSMDedupPutFailures() = %d, want %d", i, got, i)
			}
		}

		rawLogs := readLogs()
		assertNoCanary(t, "PUT 500 slog output", rawLogs, email, token, basic, subjectCanary, bodyCanary)
		records := parseSlogJSONLines(t, rawLogs)
		var failedLogs, disabledLogs int
		for _, rec := range records {
			switch rec["msg"] {
			case "jsm dedup label put failed":
				failedLogs++
				if status, ok := rec["status"].(float64); !ok || int(status) != http.StatusInternalServerError {
					t.Fatalf("put failed log status = %v, want 500", rec["status"])
				}
			case "jsm dedup label put disabled cached":
				disabledLogs++
			}
		}
		if failedLogs != 2 {
			t.Fatalf("put failed log count = %d, want 2:\n%s", failedLogs, rawLogs)
		}
		if disabledLogs != 0 {
			t.Fatalf("PUT 500 must not log capability disabled, got %d:\n%s", disabledLogs, rawLogs)
		}
	})

	for _, putStatus := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprintf("retry_403_fallback_and_put_%d_counter_cache_and_scrubbed_slog", putStatus), func(t *testing.T) {
			readLogs := captureDefaultSlogJSON(t)
			jp := NewJiraProvider().(*jiraProvider)
			host := fmt.Sprintf("slog-put-%d.atlassian.net", putStatus)
			cfg, sec := makeJiraTestConfig(t, host, "https://"+host+"/rest/api/3", nil)

			var putCalls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/search/jql"):
						return makeHTTPResp(http.StatusForbidden, []byte("no search "+email+" "+token+" "+basic+" "+subjectCanary), nil), nil
					case r.Method == http.MethodPost:
						return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-925"}`), nil), nil
					case r.Method == http.MethodPut:
						putCalls.Add(1)
						return makeHTTPResp(putStatus, []byte("no put "+email+" "+token+" "+basic+" "+bodyCanary), nil), nil
					default:
						return makeHTTPResp(http.StatusNotFound, nil, nil), nil
					}
				}),
			})

			em1 := sampleEmailContext()
			em1.DeliveryID = fmt.Sprintf("del_slog_%d_1", putStatus)
			em1.Subject = subjectCanary
			em1.Body = bodyCanary
			if _, err := jp.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em1,
				Node: NodeConfig{
					NodeID:      "n_slog_retry",
					IncludeBody: true,
					Params:      map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
				},
				AllowBody: true,
			}, 1); err != nil {
				t.Fatalf("first Deliver(retry search 403 + PUT %d): %v", putStatus, err)
			}
			if got := jp.JSMDedupPutFailures(); got != 1 {
				t.Fatalf("JSMDedupPutFailures() after first PUT %d = %d, want 1", putStatus, got)
			}

			// Second delivery on same project must skip PUT due to capability cache.
			em2 := sampleEmailContext()
			em2.DeliveryID = fmt.Sprintf("del_slog_%d_2", putStatus)
			em2.Subject = subjectCanary
			em2.Body = bodyCanary
			if _, err := jp.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em2,
				Node: NodeConfig{
					NodeID:      "n_slog_retry",
					IncludeBody: true,
					Params:      map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
				},
				AllowBody: true,
			}, 0); err != nil {
				t.Fatalf("second Deliver after PUT %d cache: %v", putStatus, err)
			}
			if putCalls.Load() != 1 {
				t.Fatalf("PUT calls after cached %d = %d, want 1", putStatus, putCalls.Load())
			}
			if got := jp.JSMDedupPutFailures(); got != 1 {
				t.Fatalf("JSMDedupPutFailures() after cached skip = %d, want 1", got)
			}

			rawLogs := readLogs()
			assertNoCanary(t, fmt.Sprintf("retry 403 + PUT %d slog output", putStatus), rawLogs, email, token, basic, subjectCanary, bodyCanary)

			records := parseSlogJSONLines(t, rawLogs)
			var sawFallback, sawPutFail, sawPutDisabled bool
			for _, rec := range records {
				switch rec["msg"] {
				case "jsm dedup search fallback":
					if int(rec["status"].(float64)) == http.StatusForbidden &&
						rec["project_key"] == "ITHELP" &&
						rec["delivery_id"] == em1.DeliveryID {
						sawFallback = true
					}
				case "jsm dedup label put failed":
					if int(rec["status"].(float64)) == putStatus &&
						int(rec["put_failures"].(float64)) == 1 &&
						rec["issue_key"] == "ITHELP-925" &&
						rec["project_key"] == "ITHELP" {
						sawPutFail = true
					}
				case "jsm dedup label put disabled cached":
					if int(rec["status"].(float64)) == putStatus &&
						rec["issue_key"] == "ITHELP-925" &&
						rec["project_key"] == "ITHELP" {
						sawPutDisabled = true
					}
				}
			}
			if !sawFallback || !sawPutFail || !sawPutDisabled {
				t.Fatalf("missing expected scrubbed slog warnings (fallback=%v putFail=%v putDisabled=%v):\n%s",
					sawFallback, sawPutFail, sawPutDisabled, rawLogs)
			}
		})
	}
}

func TestScrubJSMBadRequestSummaryRejectsBareTokenKeysAndSkips404(t *testing.T) {
	email, token, basic := testJiraAuthCanaries()
	const colonCanary = "user:secret"

	t.Run("400_never_reflects_bare_token_or_colon_keys_without_slash", func(t *testing.T) {
		body := []byte(`{"errors":{"` + token + `":"leaked","` + colonCanary + `":"leaked","customfield_10217":"required","summary":"missing","unknown_key":"drop"}}`)
		sent := map[string]struct{}{"summary": {}, "components": {}}

		got := scrubJSMBadRequestSummary(http.StatusBadRequest, body, sent)
		if !strings.Contains(got, "customfield_10217") || !strings.Contains(got, "summary") {
			t.Fatalf("scrubJSMBadRequestSummary(400) = %q, want customfield_10217 and summary", got)
		}
		assertNoCanary(t, "scrubJSMBadRequestSummary(400)", got, token, colonCanary, "unknown_key", "leaked")

		// End-to-end Deliver verification with bare token and user:secret keys in 400 errors map.
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "scrub-400.atlassian.net", "https://scrub-400.atlassian.net/rest/api/3", nil)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusBadRequest, body, nil), nil
			}),
		})
		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_scrub_400",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || !dr.Permanent || dr.ConnErrorClass != ConnErrNone {
			t.Fatalf("Deliver(400 bare keys) = (dr=%+v, err=%v), want Permanent ConnErrNone", dr, err)
		}
		if !strings.Contains(dr.ScrubbedError, "customfield_10217") {
			t.Fatalf("Deliver(400) ScrubbedError = %q, want customfield_10217", dr.ScrubbedError)
		}
		assertNoCanary(t, "Deliver(400) ScrubbedError", dr.ScrubbedError, email, token, basic, colonCanary, "unknown_key")
		assertNoCanary(t, "Deliver(400) err", err.Error(), email, token, basic, colonCanary, "unknown_key")
	})

	t.Run("404_never_parses_errors_map_keys", func(t *testing.T) {
		body := []byte(`{"errors":{"customfield_10217":"missing","summary":"nope","` + token + `":"leak","` + colonCanary + `":"leak"}}`)
		sent := map[string]struct{}{"summary": {}, "customfield_10217": {}}

		if got := scrubJSMBadRequestSummary(http.StatusNotFound, body, sent); got != "jira returned HTTP 404" {
			t.Fatalf("scrubJSMBadRequestSummary(404) = %q, want exact %q", got, "jira returned HTTP 404")
		}

		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "scrub-404.atlassian.net", "https://scrub-404.atlassian.net/rest/api/3", nil)
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusNotFound, body, nil), nil
			}),
		})
		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_scrub_404",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 0)
		if err == nil || !dr.Permanent || dr.ConnErrorClass != ConnErrNone {
			t.Fatalf("Deliver(404 errors map) = (dr=%+v, err=%v), want Permanent ConnErrNone", dr, err)
		}
		if dr.ScrubbedError != "jira returned HTTP 404" {
			t.Fatalf("Deliver(404) ScrubbedError = %q, want exact %q", dr.ScrubbedError, "jira returned HTTP 404")
		}
		assertNoCanary(t, "Deliver(404) ScrubbedError", dr.ScrubbedError, email, token, basic, colonCanary, "customfield_10217", "summary")
	})
}

func TestJiraPUTCapCacheCapTTLExpiryAndConcurrency(t *testing.T) {
	t.Run("enforces_256_entry_cap_evicts_oldest_and_expires_on_ttl", func(t *testing.T) {
		p := &jiraProvider{}
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		for i := 0; i < jiraPUTCapMaxCap; i++ {
			p.cachePUTDisabled(fmt.Sprintf("k_%03d", i), base.Add(time.Duration(i)*time.Second))
		}
		if got := len(p.putCapCache); got != jiraPUTCapMaxCap {
			t.Fatalf("putCapCache len = %d, want %d", got, jiraPUTCapMaxCap)
		}

		// Adding 10 more keys must keep cap at 256 and evict the 10 oldest entries (k_000..k_009).
		insertAt := base.Add(5 * time.Minute)
		for i := jiraPUTCapMaxCap; i < jiraPUTCapMaxCap+10; i++ {
			p.cachePUTDisabled(fmt.Sprintf("k_%03d", i), insertAt.Add(time.Duration(i-jiraPUTCapMaxCap)*time.Second))
		}
		if got := len(p.putCapCache); got != jiraPUTCapMaxCap {
			t.Fatalf("putCapCache len after overflow = %d, want %d", got, jiraPUTCapMaxCap)
		}
		for i := 0; i < 10; i++ {
			k := fmt.Sprintf("k_%03d", i)
			if p.isPUTDisabled(k, insertAt) {
				t.Fatalf("oldest key %q should have been evicted at cap %d", k, jiraPUTCapMaxCap)
			}
		}
		if !p.isPUTDisabled("k_010", insertAt) {
			t.Fatal("expected k_010 to remain cached before TTL expiry")
		}
		if !p.isPUTDisabled("k_265", insertAt) {
			t.Fatal("expected newest key k_265 to remain cached")
		}

		// Exact TTL boundary: disabled strictly before expiry, expired and deleted at expiry.
		k010Exp := base.Add(10*time.Second + jiraPUTCapTTL)
		if !p.isPUTDisabled("k_010", k010Exp.Add(-time.Nanosecond)) {
			t.Fatal("expected k_010 to remain disabled 1ns before TTL expiry")
		}
		if p.isPUTDisabled("k_010", k010Exp) {
			t.Fatal("expected k_010 to expire at exact TTL boundary")
		}
		if _, stillPresent := p.putCapCache["k_010"]; stillPresent {
			t.Fatal("expected expired k_010 to be deleted from putCapCache on lookup")
		}

		// Sweeping expired entries on insert clears all stale keys.
		afterAllExpired := insertAt.Add(jiraPUTCapTTL + time.Minute)
		p.cachePUTDisabled("fresh_key", afterAllExpired)
		if got := len(p.putCapCache); got != 1 {
			t.Fatalf("putCapCache len after full TTL sweep = %d, want 1", got)
		}
		if !p.isPUTDisabled("fresh_key", afterAllExpired.Add(time.Second)) {
			t.Fatal("expected fresh_key to be disabled after sweep")
		}
	})

	t.Run("concurrent_access_race_safe", func(t *testing.T) {
		p := &jiraProvider{}
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		const workers = 16
		const iters = 200
		var wg sync.WaitGroup
		wg.Add(workers)
		for g := 0; g < workers; g++ {
			go func(id int) {
				defer wg.Done()
				for i := 0; i < iters; i++ {
					key := fmt.Sprintf("tenant_%d_proj_%d", (id+i)%32, i%16)
					ts := base.Add(time.Duration(i) * time.Second)
					if i%2 == 0 {
						p.cachePUTDisabled(key, ts)
					} else {
						_ = p.isPUTDisabled(key, ts.Add(time.Duration(id)*time.Minute))
					}
				}
			}(g)
		}
		wg.Wait()

		p.putCapMu.Lock()
		size := len(p.putCapCache)
		p.putCapMu.Unlock()
		if size > jiraPUTCapMaxCap {
			t.Fatalf("concurrent putCapCache len = %d, exceeds cap %d", size, jiraPUTCapMaxCap)
		}
	})
}

func TestJSMDeliverTextAreaRepeatedBodyTemplateShares28KiBBudgetAndNeverFailsCreatePermanently(t *testing.T) {
	for _, tc := range []struct {
		name      string
		jsmFields string
		omitDesc  bool
	}{
		{
			name:      "with_description_present",
			jsmFields: `{"fields":[{"id":"customfield_10302","kind":"textarea","value":"` + strings.Repeat("{{body}}", 8) + `"}]}`,
			omitDesc:  false,
		},
		{
			name:      "with_description_omitted",
			jsmFields: `{"omit":["description"],"fields":[{"id":"customfield_10302","kind":"textarea","value":"` + strings.Repeat("{{body}}", 8) + `"}]}`,
			omitDesc:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewJiraProvider()
			cfg, sec := makeJiraTestConfig(t, "fastfail-ta.atlassian.net", "https://fastfail-ta.atlassian.net/rest/api/3", nil)

			var calls atomic.Int32
			var postBody []byte
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						calls.Add(1)
						postBody, _ = io.ReadAll(r.Body)
						return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-940"}`), nil), nil
					}
					return makeHTTPResp(http.StatusNoContent, nil, nil), nil
				}),
			})

			em := sampleEmailContext()
			em.Body = strings.Repeat("B", 4000)

			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em,
				Node: NodeConfig{
					NodeID:          "n_ta_shared_budget",
					MessageTemplate: "Short description",
					IncludeBody:     true,
					Params: map[string]string{
						"project_key":     "ITHELP",
						"service_desk_id": "2",
						"request_type_id": "1",
						"jsm_fields":      tc.jsmFields,
					},
				},
				AllowBody: true,
			}, 0)
			if err != nil || dr.Permanent {
				t.Fatalf("Deliver(repeated {{body}} textarea) = (dr=%+v, err=%v), want success within shared 28KiB budget", dr, err)
			}
			if calls.Load() != 1 {
				t.Fatalf("POST /request calls = %d, want 1", calls.Load())
			}
			if len(postBody) > 28<<10 {
				t.Fatalf("POST /request payload len = %d, want <= %d", len(postBody), 28<<10)
			}
			var doc struct {
				RequestFieldValues map[string]any `json:"requestFieldValues"`
			}
			if err := json.Unmarshal(postBody, &doc); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			_, hasDesc := doc.RequestFieldValues["description"]
			if tc.omitDesc && hasDesc {
				t.Fatalf("description must be omitted when omitSet[\"description\"] is set")
			}
			if !tc.omitDesc && !hasDesc {
				t.Fatalf("description must be present when not omitted")
			}
			assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["customfield_10302"])
		})
	}
}

func TestBuildADFDocNormalizesBareCarriageReturns(t *testing.T) {
	doc := buildADFDoc("Line 1\rLine 2\r\nLine 3\r\rLine 4")
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal ADF: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal ADF: %v", err)
	}
	assertNoEmptyADFTextNodes(t, parsed)
	allText := collectADFText(parsed)
	if strings.ContainsRune(allText, '\r') {
		t.Fatalf("buildADFDoc retained bare CR in text: %q", allText)
	}
	lastIdx := -1
	for _, want := range []string{"Line 1", "Line 2", "Line 3", "Line 4"} {
		idx := strings.Index(allText, want)
		if idx <= lastIdx {
			t.Fatalf("missing or out-of-order %q in ADF text %q", want, allText)
		}
		lastIdx = idx
	}
	content, _ := parsed["content"].([]any)
	if len(content) < 2 {
		t.Fatalf("expected blank line (\\r\\r) to produce at least 2 paragraphs, got %d (%s)", len(content), raw)
	}
}

func TestParseJSMFieldPayloadRejectsC1AndBidiControls(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "option_c1_nel",
			raw:  `{"fields":[{"id":"customfield_10217","kind":"option","value":"10401` + "\u0085" + `"}]}`,
		},
		{
			name: "option_bidi_rlo",
			raw:  `{"fields":[{"id":"customfield_10217","kind":"option","value":"10401` + "\u202e" + `"}]}`,
		},
		{
			name: "textfield_c1_nel",
			raw:  `{"fields":[{"id":"customfield_10301","kind":"textfield","value":"hello` + "\u0085" + `world"}]}`,
		},
		{
			name: "textfield_bidi_rlo",
			raw:  `{"fields":[{"id":"customfield_10301","kind":"textfield","value":"hello` + "\u202e" + `world"}]}`,
		},
		{
			name: "textarea_c1_nel",
			raw:  `{"fields":[{"id":"customfield_10302","kind":"textarea","value":"line1` + "\u0085" + `line2"}]}`,
		},
		{
			name: "textarea_bidi_rlo",
			raw:  `{"fields":[{"id":"customfield_10302","kind":"textarea","value":"line1` + "\u202e" + `line2"}]}`,
		},
		{
			name: "array_id_c1_nel",
			raw:  `{"fields":[{"id":"components","kind":"array_id","values":["10100` + "\u0085" + `"]}]}`,
		},
		{
			name: "array_id_bidi_rlo",
			raw:  `{"fields":[{"id":"components","kind":"array_id","values":["10100` + "\u202e" + `"]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseJSMFieldPayload(tc.raw); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ParseJSMFieldPayload(%s) = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

func TestJiraValidateNodeParamsRejectsRawControlAndUntrimmedValues(t *testing.T) {
	p := NewJiraProvider()
	cases := []struct {
		name   string
		params map[string]string
	}{
		{"std_issue_type_leading_space", map[string]string{"project_key": "ENG", "issue_type": " Task"}},
		{"std_issue_type_trailing_space", map[string]string{"project_key": "ENG", "issue_type": "Task "}},
		{"std_issue_type_nul_control", map[string]string{"project_key": "ENG", "issue_type": "Task\x00"}},
		{"std_issue_type_esc_control", map[string]string{"project_key": "ENG", "issue_type": "Task\x1b"}},
		{"std_issue_type_c1_nel", map[string]string{"project_key": "ENG", "issue_type": "Task\u0085"}},
		{"std_issue_type_bidi_rlo", map[string]string{"project_key": "ENG", "issue_type": "Task\u202e"}},
		{"std_project_key_untrimmed", map[string]string{"project_key": " ENG", "issue_type": "Task"}},
		{"std_project_key_control", map[string]string{"project_key": "ENG\x00", "issue_type": "Task"}},
		{"jsm_request_type_name_nul_control", map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "request_type_name": "Help\x00Desk"}},
		{"jsm_request_type_name_c1_nel", map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "request_type_name": "Help\u0085Desk"}},
		{"jsm_request_type_name_bidi_rlo", map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "request_type_name": "Help\u202eDesk"}},
		{"jsm_project_key_untrimmed", map[string]string{"project_key": " ITHELP", "service_desk_id": "2", "request_type_id": "1"}},
		{"jsm_service_desk_id_untrimmed", map[string]string{"project_key": "ITHELP", "service_desk_id": "2 ", "request_type_id": "1"}},
		{"jsm_request_type_id_untrimmed", map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": " 1"}},
		{"jsm_request_type_id_control", map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1\x00"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := p.ValidateNodeParams(tc.params); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ValidateNodeParams(%s) = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}
}

func TestLookupJiraSpaceHit404AndInvalidRegexZeroHTTPCalls(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	t.Run("standard_project_hit_skips_servicedesk_lookup", func(t *testing.T) {
		var calls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if r.URL.Path != "/rest/api/3/project/ENG" {
					t.Fatalf("unexpected path %q", r.URL.Path)
				}
				return makeHTTPResp(http.StatusOK, []byte(`{"key":"ENG","name":"Engineering","projectTypeKey":"software"}`), nil), nil
			}),
		})

		space, found, err := LookupJiraSpace(context.Background(), client, cfg, sec, "ENG")
		if err != nil || !found {
			t.Fatalf("LookupJiraSpace(ENG) = (%+v, %v, %v), want found=true err=nil", space, found, err)
		}
		if space.Key != "ENG" || space.Name != "Engineering" || space.ProjectTypeKey != "software" || space.IsJSM || space.ServiceDeskID != "" {
			t.Fatalf("unexpected JiraSpace: %+v", space)
		}
		if calls.Load() != 1 {
			t.Fatalf("HTTP calls = %d, want 1", calls.Load())
		}
	})

	t.Run("jsm_project_hit_enriches_service_desk_id", func(t *testing.T) {
		var calls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				switch r.URL.Path {
				case "/rest/api/3/project/ITHELP":
					return makeHTTPResp(http.StatusOK, []byte(`{"key":"ITHELP","name":"IT Helpdesk","projectTypeKey":"service_desk"}`), nil), nil
				case "/rest/servicedeskapi/servicedesk/ITHELP":
					return makeHTTPResp(http.StatusOK, []byte(`{"id":"2"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		space, found, err := LookupJiraSpace(context.Background(), client, cfg, sec, "ITHELP")
		if err != nil || !found {
			t.Fatalf("LookupJiraSpace(ITHELP) = (%+v, %v, %v), want found=true err=nil", space, found, err)
		}
		if space.Key != "ITHELP" || !space.IsJSM || space.ServiceDeskID != "2" {
			t.Fatalf("unexpected JSM JiraSpace: %+v", space)
		}
		if calls.Load() != 2 {
			t.Fatalf("HTTP calls = %d, want 2", calls.Load())
		}
	})

	t.Run("404_returns_found_false_nil_error", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusNotFound, []byte(`{"errorMessages":["No project"]}`), nil), nil
			}),
		})

		space, found, err := LookupJiraSpace(context.Background(), client, cfg, sec, "MISSING")
		if err != nil || found || space != (JiraSpace{}) {
			t.Fatalf("LookupJiraSpace(404) = (%+v, %v, %v), want (zero, false, nil)", space, found, err)
		}
	})

	t.Run("invalid_project_key_regex_returns_ErrInvalidNodeParams_zero_http_calls", func(t *testing.T) {
		for _, badKey := range []string{"", "A", "ithelp", "../evil", "BAD KEY", "TOOLONGKEY1"} {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{}`), nil), nil
				}),
			})
			_, found, err := LookupJiraSpace(context.Background(), client, cfg, sec, badKey)
			if !errors.Is(err, ErrInvalidNodeParams) || found {
				t.Fatalf("LookupJiraSpace(%q) = (found=%v, err=%v), want (false, ErrInvalidNodeParams)", badKey, found, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("LookupJiraSpace(%q) made %d HTTP calls, want 0", badKey, calls.Load())
			}
		}
	})
}

func TestLookupJSMServiceDeskHit404AndInvalidRegexZeroHTTPCalls(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)

	t.Run("hit_returns_enriched_jsm_space", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/rest/servicedeskapi/servicedesk/2" {
					t.Fatalf("unexpected path %q", r.URL.Path)
				}
				return makeHTTPResp(http.StatusOK, []byte(`{"id":"2","projectKey":"ITHELP","projectName":"IT Helpdesk"}`), nil), nil
			}),
		})

		space, found, err := LookupJSMServiceDesk(context.Background(), client, cfg, sec, "2")
		if err != nil || !found {
			t.Fatalf("LookupJSMServiceDesk(2) = (%+v, %v, %v), want found=true err=nil", space, found, err)
		}
		if space.Key != "ITHELP" || space.Name != "IT Helpdesk" || space.ProjectTypeKey != "service_desk" || !space.IsJSM || space.ServiceDeskID != "2" {
			t.Fatalf("unexpected JSM JiraSpace: %+v", space)
		}
	})

	t.Run("404_returns_found_false_nil_error", func(t *testing.T) {
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return makeHTTPResp(http.StatusNotFound, []byte(`{"errorMessage":"not found"}`), nil), nil
			}),
		})

		space, found, err := LookupJSMServiceDesk(context.Background(), client, cfg, sec, "999")
		if err != nil || found || space != (JiraSpace{}) {
			t.Fatalf("LookupJSMServiceDesk(404) = (%+v, %v, %v), want (zero, false, nil)", space, found, err)
		}
	})

	t.Run("invalid_service_desk_id_regex_returns_ErrInvalidNodeParams_zero_http_calls", func(t *testing.T) {
		for _, badID := range []string{"", "abc", "2/../9", " 2", "1234567890123456789"} {
			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{}`), nil), nil
				}),
			})
			_, found, err := LookupJSMServiceDesk(context.Background(), client, cfg, sec, badID)
			if !errors.Is(err, ErrInvalidNodeParams) || found {
				t.Fatalf("LookupJSMServiceDesk(%q) = (found=%v, err=%v), want (false, ErrInvalidNodeParams)", badID, found, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("LookupJSMServiceDesk(%q) made %d HTTP calls, want 0", badID, calls.Load())
			}
		}
	})
}

func TestListJSMRequestTypeFieldsFlagsInvalidUpstreamFieldIDUnsupported(t *testing.T) {
	cfg, sec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", nil)
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return makeHTTPResp(http.StatusOK, []byte(`{
				"requestTypeFields": [
					{"fieldId":"summary","name":"Summary","required":true,"visible":true,"jiraSchema":{"type":"string","system":"summary"}},
					{
						"fieldId":"customfield_101,evil",
						"name":"Comma Field",
						"required":true,
						"visible":true,
						"validValues":[{"value":"1","label":"One"}],
						"jiraSchema":{"type":"option"}
					},
					{
						"fieldId":"123leading",
						"name":"Leading Digit Field",
						"required":true,
						"visible":true,
						"jiraSchema":{"type":"string"}
					},
					{
						"fieldId":"customfield_10217",
						"name":"Valid Option",
						"required":true,
						"visible":true,
						"validValues":[{"value":"10401","label":"Hardware"}],
						"jiraSchema":{"type":"option"}
					}
				]
			}`), nil), nil
		}),
	})

	got, err := ListJSMRequestTypeFields(context.Background(), client, cfg, sec, "2", "1")
	if err != nil {
		t.Fatalf("ListJSMRequestTypeFields: %v", err)
	}
	if len(got.RequiredFields) != 3 {
		t.Fatalf("len(RequiredFields) = %d (%+v), want 3", len(got.RequiredFields), got.RequiredFields)
	}

	byName := make(map[string]JSMRequiredField, len(got.RequiredFields))
	for _, rf := range got.RequiredFields {
		byName[rf.Name] = rf
	}
	for _, badName := range []string{"Comma Field", "Leading Digit Field"} {
		rf, ok := byName[badName]
		if !ok {
			t.Fatalf("missing invalid-fieldId entry %q in %+v", badName, got.RequiredFields)
		}
		if !rf.Unsupported {
			t.Fatalf("field %q has Unsupported=false, want true", badName)
		}
		if rf.FieldID != "" || rf.Kind != "" || len(rf.ValidValues) != 0 {
			t.Fatalf("invalid fieldId %q should omit FieldID/Kind/ValidValues, got %+v", badName, rf)
		}
	}
	valid, ok := byName["Valid Option"]
	if !ok || valid.Unsupported || valid.FieldID != "customfield_10217" || valid.Kind != JSMFieldOption {
		t.Fatalf("valid field unexpectedly altered: %+v", valid)
	}
}

func TestJiraSupportsLabelsScopedPerProjectIssueTypeAndRetriesTransientProbeErrors(t *testing.T) {
	t.Run("test_connection_on_first_project_does_not_poison_other_projects_or_issue_types", func(t *testing.T) {
		p := NewJiraProvider()
		vc, err := p.ValidateConnection(ConnectionInput{
			Name:     "Multi-Project Jira",
			SiteHost: testNucleixHost,
			Email:    testCanaryEmail,
			APIToken: config.Secret(testCanaryToken),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Project FIRST/Task has NO labels; OPS/Task HAS labels; OPS/Bug has NO labels; SEC/Incident HAS labels.
		var createmetaCalls atomic.Int32
		var lastIssueBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/_edge/tenant_info":
					return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"`+testNucleixCloudID+`"}`), nil), nil
				case r.URL.Host == testNucleixHost && r.URL.Path == "/rest/api/3/project/search":
					return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"key":"FIRST"}]}`), nil), nil
				case r.URL.Host == "api.atlassian.com":
					return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
				case r.URL.Path == "/rest/api/3/issue/createmeta/FIRST/issuetypes":
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
				case r.URL.Path == "/rest/api/3/issue/createmeta/FIRST/issuetypes/10001":
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"summary","key":"summary"}]}`), nil), nil
				case r.URL.Path == "/rest/api/3/issue/createmeta/OPS/issuetypes":
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"20001","name":"Task"},{"id":"20002","name":"Bug"}]}`), nil), nil
				case r.URL.Path == "/rest/api/3/issue/createmeta/OPS/issuetypes/20001":
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"summary","key":"summary"},{"fieldId":"labels","key":"labels"}]}`), nil), nil
				case r.URL.Path == "/rest/api/3/issue/createmeta/OPS/issuetypes/20002":
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"summary","key":"summary"}]}`), nil), nil
				case r.URL.Path == "/rest/api/3/issue/createmeta/SEC/issuetypes":
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"30001","name":"Incident"}]}`), nil), nil
				case r.URL.Path == "/rest/api/3/issue/createmeta/SEC/issuetypes/30001":
					createmetaCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
				case r.URL.Path == "/rest/api/3/issue":
					lastIssueBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"1","key":"OPS-1"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		tr, err := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
		if err != nil || !tr.OK {
			t.Fatalf("TestConnection = (%+v, %v), want OK", tr, err)
		}
		if strings.Contains(string(tr.UpdatedConfigJSON), "labels_supported") {
			t.Fatalf("TestConnection must not persist connection-wide labels_supported: %s", tr.UpdatedConfigJSON)
		}

		deliverAndCheck := func(projectKey, issueType string, wantLabels bool, wantMetaDelta int32) {
			t.Helper()
			before := createmetaCalls.Load()
			lastIssueBody = nil
			if _, err := p.Deliver(context.Background(), client, tr.UpdatedConfigJSON, vc.SecretsJSON, DeliveryPayload{
				Email: sampleEmailContext(),
				Node: NodeConfig{
					NodeID: "n_" + projectKey + "_" + issueType,
					Params: map[string]string{"project_key": projectKey, "issue_type": issueType},
				},
			}, 0); err != nil {
				t.Fatalf("Deliver(%s/%s): %v", projectKey, issueType, err)
			}
			var doc struct {
				Fields struct {
					Labels []string `json:"labels"`
				} `json:"fields"`
			}
			if err := json.Unmarshal(lastIssueBody, &doc); err != nil {
				t.Fatalf("unmarshal issue body: %v", err)
			}
			gotLabels := len(doc.Fields.Labels) > 0
			if gotLabels != wantLabels {
				t.Fatalf("Deliver(%s/%s) labels=%v (present=%v), want present=%v", projectKey, issueType, doc.Fields.Labels, gotLabels, wantLabels)
			}
			if delta := createmetaCalls.Load() - before; delta != wantMetaDelta {
				t.Fatalf("Deliver(%s/%s) createmeta calls delta=%d, want %d", projectKey, issueType, delta, wantMetaDelta)
			}
		}

		// FIRST/Task was warmed by TestConnection -> false, 0 extra createmeta calls.
		deliverAndCheck("FIRST", "Task", false, 0)
		// OPS/Task probes independently -> true (NOT poisoned by FIRST/Task=false).
		deliverAndCheck("OPS", "Task", true, 2)
		// Second OPS/Task delivery uses scoped cache -> 0 createmeta calls.
		deliverAndCheck("OPS", "Task", true, 0)
		// OPS/Bug (different issue type in same project) probes independently -> false.
		deliverAndCheck("OPS", "Bug", false, 2)
		// SEC/Incident probes independently -> true.
		deliverAndCheck("SEC", "Incident", true, 2)

		// Even a legacy config with connection-wide labels_supported=false must not suppress OPS/Task labels.
		f := false
		legacyCfg, legacySec := makeJiraTestConfig(t, testNucleixHost, "https://"+testNucleixHost+"/rest/api/3", &f)
		lastIssueBody = nil
		if _, err := p.Deliver(context.Background(), client, legacyCfg, legacySec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node:  NodeConfig{NodeID: "n_legacy", Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}},
		}, 0); err != nil {
			t.Fatalf("Deliver(legacy config): %v", err)
		}
		if !strings.Contains(string(lastIssueBody), "mc-dedup-") {
			t.Fatalf("legacy labels_supported=false must not poison OPS/Task: %s", lastIssueBody)
		}
	})

	t.Run("transient_metadata_probe_error_is_not_cached_or_persisted_as_false", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			failResp func() (*http.Response, error)
		}{
			{
				name: "http_500",
				failResp: func() (*http.Response, error) {
					return makeHTTPResp(http.StatusInternalServerError, []byte("upstream 500"), nil), nil
				},
			},
			{
				name: "timeout",
				failResp: func() (*http.Response, error) {
					return nil, context.DeadlineExceeded
				},
			},
			{
				name: "network_error",
				failResp: func() (*http.Response, error) {
					return nil, errors.New("connection reset by peer")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := NewJiraProvider()
				vc, err := p.ValidateConnection(ConnectionInput{
					Name:     "Flaky Meta Jira",
					SiteHost: testNucleixHost,
					Email:    testCanaryEmail,
					APIToken: config.Secret(testCanaryToken),
				})
				if err != nil {
					t.Fatal(err)
				}

				var metaFailing atomic.Bool
				metaFailing.Store(true)
				var metaCalls atomic.Int32
				var lastIssueBody []byte

				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						switch {
						case r.URL.Path == "/_edge/tenant_info":
							return makeHTTPResp(http.StatusOK, []byte(`{"cloudId":"`+testNucleixCloudID+`"}`), nil), nil
						case r.URL.Host == testNucleixHost && r.URL.Path == "/rest/api/3/project/search":
							return makeHTTPResp(http.StatusOK, []byte(`{"values":[{"key":"OPS"}]}`), nil), nil
						case r.URL.Host == "api.atlassian.com":
							return makeHTTPResp(http.StatusUnauthorized, nil, nil), nil
						case strings.Contains(r.URL.Path, "/createmeta/"):
							metaCalls.Add(1)
							if metaFailing.Load() {
								return tc.failResp()
							}
							if strings.HasSuffix(r.URL.Path, "/issuetypes") {
								return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
							}
							return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
						case r.URL.Path == "/rest/api/3/issue":
							lastIssueBody, _ = io.ReadAll(r.Body)
							return makeHTTPResp(http.StatusCreated, []byte(`{"id":"10","key":"OPS-10"}`), nil), nil
						default:
							return makeHTTPResp(http.StatusNotFound, nil, nil), nil
						}
					}),
				})

				// TestConnection succeeds even though createmeta probe fails transiently; must NOT persist labels_supported=false.
				tr, err := p.TestConnection(context.Background(), client, vc.ConfigJSON, vc.SecretsJSON)
				if err != nil || !tr.OK {
					t.Fatalf("TestConnection(%s) = (%+v, %v), want OK", tc.name, tr, err)
				}
				if strings.Contains(string(tr.UpdatedConfigJSON), "labels_supported") {
					t.Fatalf("TestConnection(%s) persisted labels_supported on transient error: %s", tc.name, tr.UpdatedConfigJSON)
				}

				// First Deliver while createmeta is still failing: safely omits labels, does NOT cache false.
				if _, err := p.Deliver(context.Background(), client, tr.UpdatedConfigJSON, vc.SecretsJSON, DeliveryPayload{
					Email: sampleEmailContext(),
					Node:  NodeConfig{NodeID: "n1", Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}},
				}, 0); err != nil {
					t.Fatalf("Deliver #1(%s): %v", tc.name, err)
				}
				if strings.Contains(string(lastIssueBody), "mc-dedup-") {
					t.Fatalf("Deliver #1(%s) unexpectedly sent labels when createmeta failed: %s", tc.name, lastIssueBody)
				}

				// Once createmeta recovers, second Deliver retries the probe and includes labels.
				metaFailing.Store(false)
				callsBefore := metaCalls.Load()
				if _, err := p.Deliver(context.Background(), client, tr.UpdatedConfigJSON, vc.SecretsJSON, DeliveryPayload{
					Email: sampleEmailContext(),
					Node:  NodeConfig{NodeID: "n2", Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}},
				}, 0); err != nil {
					t.Fatalf("Deliver #2(%s): %v", tc.name, err)
				}
				if metaCalls.Load() <= callsBefore {
					t.Fatalf("Deliver #2(%s) did not retry createmeta probe after transient failure", tc.name)
				}
				if !strings.Contains(string(lastIssueBody), "mc-dedup-") {
					t.Fatalf("Deliver #2(%s) failed to include dedup label after createmeta recovered: %s", tc.name, lastIssueBody)
				}
			})
		}
	})

	t.Run("labels_cap_cache_respects_ttl_cap_and_concurrent_access", func(t *testing.T) {
		jp := NewJiraProvider().(*jiraProvider)
		t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

		for i := 0; i < jiraLabelsCapMaxCap+16; i++ {
			jp.cacheLabelsCap(fmt.Sprintf("k_%03d", i), i%2 == 0, t0.Add(time.Duration(i)*time.Second))
		}
		jp.labelsCapMu.Lock()
		gotLen := len(jp.labelsCapCache)
		jp.labelsCapMu.Unlock()
		if gotLen != jiraLabelsCapMaxCap {
			t.Fatalf("labelsCapCache len = %d, want %d", gotLen, jiraLabelsCapMaxCap)
		}

		if _, hit := jp.lookupLabelsCap("k_000", t0.Add(time.Minute)); hit {
			t.Fatal("oldest key k_000 should have been evicted")
		}
		if sup, hit := jp.lookupLabelsCap(fmt.Sprintf("k_%03d", jiraLabelsCapMaxCap+15), t0.Add(time.Minute)); !hit || sup != ((jiraLabelsCapMaxCap+15)%2 == 0) {
			t.Fatalf("newest key lookup = (sup=%v, hit=%v), want hit", sup, hit)
		}
		if _, hit := jp.lookupLabelsCap(fmt.Sprintf("k_%03d", jiraLabelsCapMaxCap+15), t0.Add(jiraLabelsCapTTL+time.Hour)); hit {
			t.Fatal("expected expired entry to miss after TTL")
		}

		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 64; i++ {
					k := fmt.Sprintf("g%d_%d", id, i)
					jp.cacheLabelsCap(k, i%2 == 0, t0.Add(time.Duration(i)*time.Second))
					_, _ = jp.lookupLabelsCap(k, t0.Add(time.Duration(i)*time.Second))
				}
			}(g)
		}
		wg.Wait()
	})
}

func TestJSMDeliver201ResponseReadOrParseFailureIsNonRetryable(t *testing.T) {
	email, token, basic := testJiraAuthCanaries()
	cfg, sec := makeJiraTestConfig(t, "jsm-201-err.atlassian.net", "https://jsm-201-err.atlassian.net/rest/api/3", nil)
	payload := DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_jsm_201_err",
			Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	}

	t.Run("201_malformed_json_is_permanent_non_retryable", func(t *testing.T) {
		p := NewJiraProvider()
		var putCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPut {
					putCalls.Add(1)
					return makeHTTPResp(http.StatusNoContent, nil, nil), nil
				}
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey": truncated `+token), nil), nil
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, payload, 0)
		if err == nil {
			t.Fatal("expected error on 201 malformed JSON")
		}
		if !dr.Permanent {
			t.Fatalf("201 malformed JSON must return Permanent=true to avoid duplicate tickets, got %+v", dr)
		}
		if putCalls.Load() != 0 {
			t.Fatalf("PUT calls = %d, want 0", putCalls.Load())
		}
		assertNoCanary(t, "201 malformed json err", err.Error(), email, token, basic)
		assertNoCanary(t, "201 malformed json ScrubbedError", dr.ScrubbedError, email, token, basic)
	})

	t.Run("201_body_read_error_is_permanent_non_retryable", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			readErr error
		}{
			{"io_reset", errors.New("connection reset reading body " + token)},
			{"read_timeout", context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := NewJiraProvider()
				var putCalls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPut {
							putCalls.Add(1)
							return makeHTTPResp(http.StatusNoContent, nil, nil), nil
						}
						return &http.Response{
							StatusCode: http.StatusCreated,
							Header:     make(http.Header),
							Body:       &errReadCloser{err: tc.readErr},
						}, nil
					}),
				})

				dr, err := p.Deliver(context.Background(), client, cfg, sec, payload, 0)
				if err == nil {
					t.Fatal("expected error on 201 body read failure")
				}
				if !dr.Permanent {
					t.Fatalf("201 body read failure (%s) must return Permanent=true to avoid duplicate tickets, got %+v", tc.name, dr)
				}
				if putCalls.Load() != 0 {
					t.Fatalf("PUT calls = %d, want 0", putCalls.Load())
				}
				assertNoCanary(t, "201 body read err", err.Error(), email, token, basic)
				assertNoCanary(t, "201 body read ScrubbedError", dr.ScrubbedError, email, token, basic)
			})
		}
	})

	t.Run("500_body_read_error_and_pre_response_transport_error_remain_retryable", func(t *testing.T) {
		p := NewJiraProvider()
		for _, tc := range []struct {
			name string
			rt   roundTripFunc
		}{
			{
				name: "500_body_read_error",
				rt: func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Header:     make(http.Header),
						Body:       &errReadCloser{err: errors.New("broken 500 body")},
					}, nil
				},
			},
			{
				name: "500_oversized_body",
				rt: func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusInternalServerError, makeOver512KiBJSONBody(), nil), nil
				},
			},
			{
				name: "pre_response_timeout",
				rt: func(r *http.Request) (*http.Response, error) {
					return nil, context.DeadlineExceeded
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client := NewSafeHTTPClient(SafeClientConfig{Transport: tc.rt})
				dr, err := p.Deliver(context.Background(), client, cfg, sec, payload, 0)
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				if dr.Permanent {
					t.Fatalf("%s must remain retryable (Permanent=false), got %+v", tc.name, dr)
				}
				if dr.ConnErrorClass != ConnErrTransient {
					t.Fatalf("%s ConnErrorClass = %v, want ConnErrTransient", tc.name, dr.ConnErrorClass)
				}
			})
		}
	})
}

func TestJiraProviderInjectedLoggerAndDefaultFallback(t *testing.T) {
	newWarnTransport := func() *SafeHTTPClient {
		return NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/search/jql"):
					return makeHTTPResp(http.StatusForbidden, []byte(`{"errorMessages":["no search"]}`), nil), nil
				case r.Method == http.MethodPost:
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-980"}`), nil), nil
				case r.Method == http.MethodPut:
					return makeHTTPResp(http.StatusNotFound, []byte(`{"errorMessages":["no put"]}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})
	}

	t.Run("registry_injected_logger_receives_warnings_without_using_default_logger", func(t *testing.T) {
		readDefaultLogs := captureDefaultSlogJSON(t)

		var mu sync.Mutex
		var buf bytes.Buffer
		injectedLogger := slog.New(slog.NewJSONHandler(&syncBuffer{mu: &mu, buf: &buf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

		reg := NewDefaultRegistry(DefaultRegistryConfig{Logger: injectedLogger})
		p, ok := reg.Get("jira")
		if !ok {
			t.Fatal("jira provider missing from default registry")
		}
		cfg, sec := makeJiraTestConfig(t, "inj-reg.atlassian.net", "https://inj-reg.atlassian.net/rest/api/3", nil)

		if _, err := p.Deliver(context.Background(), newWarnTransport(), cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_inj_reg",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 1); err != nil {
			t.Fatalf("Deliver: %v", err)
		}

		mu.Lock()
		injectedRaw := buf.String()
		mu.Unlock()
		defaultRaw := readDefaultLogs()

		if defaultRaw != "" {
			t.Fatalf("injected JiraProvider must not log to slog.Default(), got:\n%s", defaultRaw)
		}
		records := parseSlogJSONLines(t, injectedRaw)
		var sawFallback, sawPutFail, sawPutDisabled bool
		for _, rec := range records {
			switch rec["msg"] {
			case "jsm dedup search fallback":
				sawFallback = true
			case "jsm dedup label put failed":
				sawPutFail = true
			case "jsm dedup label put disabled cached":
				sawPutDisabled = true
			}
		}
		if !sawFallback || !sawPutFail || !sawPutDisabled {
			t.Fatalf("missing expected warnings in injected logger (fallback=%v putFail=%v putDisabled=%v):\n%s",
				sawFallback, sawPutFail, sawPutDisabled, injectedRaw)
		}
	})

	t.Run("nil_logger_defaults_to_slog_default", func(t *testing.T) {
		readDefaultLogs := captureDefaultSlogJSON(t)

		p := NewJiraProviderWithLogger(nil)
		cfg, sec := makeJiraTestConfig(t, "nil-log.atlassian.net", "https://nil-log.atlassian.net/rest/api/3", nil)
		if _, err := p.Deliver(context.Background(), newWarnTransport(), cfg, sec, DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID: "n_nil_log",
				Params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
			},
		}, 1); err != nil {
			t.Fatalf("Deliver: %v", err)
		}

		defaultRaw := readDefaultLogs()
		if !strings.Contains(defaultRaw, "jsm dedup search fallback") || !strings.Contains(defaultRaw, "jsm dedup label put failed") {
			t.Fatalf("expected nil-logger JiraProvider to fall back to slog.Default(), got:\n%s", defaultRaw)
		}
	})
}

// ---------------------------------------------------------------------------
// Full-Email Delivery, Thread Commenting, Wiki Escaping, and Overflow Attachment
// ---------------------------------------------------------------------------

func collectADFText(node any) string {
	var b strings.Builder
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case map[string]any:
			switch v["type"] {
			case "text":
				if s, ok := v["text"].(string); ok {
					b.WriteString(s)
				}
			case "hardBreak":
				b.WriteByte('\n')
			}
			if content, ok := v["content"]; ok {
				walk(content)
			}
			if v["type"] == "paragraph" {
				b.WriteByte('\n')
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(node)
	return b.String()
}

func hasUnescapedSubstring(s, needle string) bool {
	offset := 0
	for {
		idx := strings.Index(s[offset:], needle)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		bs := 0
		for pos-1-bs >= 0 && s[pos-1-bs] == '\\' {
			bs++
		}
		if bs%2 == 0 {
			return true
		}
		offset = pos + len(needle)
	}
}

func TestDeliveryPayloadMarshalOmitsThreadLink(t *testing.T) {
	payload := DeliveryPayload{
		Email: sampleEmailContext(),
		Node:  NodeConfig{NodeID: "n_jira"},
		ThreadLink: &ThreadLinkContext{
			Origin:   "https://acme.atlassian.net",
			IssueKey: "OPS-42",
			IsJSM:    true,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal(DeliveryPayload): %v", err)
	}
	rawStr := string(raw)
	for _, forbidden := range []string{"ThreadLink", "thread_link", "OPS-42", "IsJSM", "is_jsm"} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("DeliveryPayload JSON must not emit ThreadLink field (%q found in %s)", forbidden, rawStr)
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, ok := obj["ThreadLink"]; ok {
		t.Fatalf("ThreadLink key unexpectedly present in %s", rawStr)
	}
}

func TestJiraValidateNodeParamsThreadComments(t *testing.T) {
	p := NewJiraProvider()

	valid := []struct {
		name   string
		params map[string]string
	}{
		{
			name:   "standard_enabled",
			params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
		},
		{
			name:   "standard_empty_string",
			params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": ""},
		},
		{
			name:   "standard_omitted",
			params: map[string]string{"project_key": "OPS", "issue_type": "Task"},
		},
		{
			name:   "jsm_enabled",
			params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"},
		},
		{
			name:   "jsm_empty_string",
			params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": ""},
		},
		{
			name:   "jsm_omitted",
			params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"},
		},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			if err := p.ValidateNodeParams(tc.params); err != nil {
				t.Fatalf("ValidateNodeParams(%s) = %v, want nil", tc.name, err)
			}
		})
	}

	rejected := []struct {
		name   string
		params map[string]string
	}{
		{
			name:   "standard_yes",
			params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "yes"},
		},
		{
			name:   "standard_true",
			params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "true"},
		},
		{
			name:   "standard_zero",
			params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "0"},
		},
		{
			name:   "standard_unknown_key",
			params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1", "unknown_flag": "1"},
		},
		{
			name:   "jsm_yes",
			params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "yes"},
		},
		{
			name:   "jsm_zero",
			params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "0"},
		},
		{
			name:   "jsm_unknown_key",
			params: map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1", "extra": "x"},
		},
	}
	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if err := p.ValidateNodeParams(tc.params); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("ValidateNodeParams(%s) = %v, want ErrInvalidNodeParams", tc.name, err)
			}
		})
	}

	t.Run("non_jira_providers_reject_thread_comments", func(t *testing.T) {
		for _, nonJira := range []Provider{
			NewSlackProvider(),
			NewTeamsProvider(),
			NewWebhookProvider([]string{"*"}),
		} {
			if err := nonJira.ValidateNodeParams(map[string]string{"thread_comments": "1"}); !errors.Is(err, ErrInvalidNodeParams) {
				t.Fatalf("%s.ValidateNodeParams(thread_comments=1) = %v, want ErrInvalidNodeParams", nonJira.ID(), err)
			}
		}
	})
}

func TestBuildJiraDescription(t *testing.T) {
	t.Run("full_email_with_empty_or_default_body_preview_template", func(t *testing.T) {
		for _, tmpl := range []string{"", "{{body_preview}}"} {
			em := sampleEmailContext()
			em.IncludeBody = true
			em.Body = "Paragraph one.\n\nParagraph two with full body details."
			got := BuildJiraDescription(em, NodeConfig{MessageTemplate: tmpl, IncludeBody: true})
			for _, want := range []string{"From", em.From, "Date", "2026-05-01", em.WebLink, "\n\n", em.Body} {
				if !strings.Contains(got, want) {
					t.Fatalf("BuildJiraDescription(tmpl=%q) missing %q in:\n%s", tmpl, want, got)
				}
			}
		}
	})

	t.Run("omits_invalid_weblink", func(t *testing.T) {
		em := sampleEmailContext()
		em.IncludeBody = true
		em.WebLink = "https://evil.example/phish"
		em.Body = "Body content here."
		got := BuildJiraDescription(em, NodeConfig{MessageTemplate: "{{body_preview}}", IncludeBody: true})
		if strings.Contains(got, "evil.example") {
			t.Fatalf("BuildJiraDescription included disallowed WebLink: %s", got)
		}
		if !strings.Contains(got, em.From) || !strings.Contains(got, "Body content here.") {
			t.Fatalf("BuildJiraDescription missing sender or body: %s", got)
		}
	})

	t.Run("custom_template_takes_precedence", func(t *testing.T) {
		em := sampleEmailContext()
		em.IncludeBody = true
		em.Body = "FULL_BODY_SHOULD_NOT_OVERRIDE_CUSTOM_TEMPLATE"
		got := BuildJiraDescription(em, NodeConfig{MessageTemplate: "Alert: {{body_preview}}", IncludeBody: true})
		want := "Alert: " + em.BodyPreview
		if got != want {
			t.Fatalf("BuildJiraDescription(custom template) = %q, want %q", got, want)
		}
	})

	t.Run("include_body_false_uses_body_preview_only", func(t *testing.T) {
		em := sampleEmailContext()
		em.IncludeBody = false
		em.Body = "SECRET_BODY_MUST_NOT_APPEAR"
		got := BuildJiraDescription(em, NodeConfig{MessageTemplate: "", IncludeBody: false})
		if strings.Contains(got, "SECRET_BODY_MUST_NOT_APPEAR") {
			t.Fatalf("BuildJiraDescription leaked Body when IncludeBody=false: %s", got)
		}
		if got != em.BodyPreview {
			t.Fatalf("BuildJiraDescription(!IncludeBody) = %q, want %q", got, em.BodyPreview)
		}
	})
}

func TestEscapeJiraWikiMarkup(t *testing.T) {
	t.Run("preserves_windows_paths_verbatim", func(t *testing.T) {
		const winPath = `C:\Users\john\docs\report.pdf`
		if got := EscapeJiraWikiMarkup(winPath); got != winPath {
			t.Fatalf("EscapeJiraWikiMarkup(%q) = %q, want %q", winPath, got, winPath)
		}
	})

	t.Run("neutralizes_image_embed_and_backslash_prefixed_image_bypass", func(t *testing.T) {
		for _, in := range []string{
			`!https://evil.example/px.gif!`,
			`\!https://evil.example/px.gif!`,
		} {
			got := EscapeJiraWikiMarkup(in)
			if hasUnescapedSubstring(got, "!https://evil.example/px.gif") {
				t.Fatalf("EscapeJiraWikiMarkup(%q) left unescaped image embed: %q", in, got)
			}
		}
	})

	t.Run("neutralizes_links_mentions_macros_tables_and_headings", func(t *testing.T) {
		cases := []struct {
			name      string
			in        string
			forbidden string
		}{
			{"spoof_link", `[spoof|https://evil.example]`, `[spoof|`},
			{"account_mention", `[~accountid:557058:1]`, `[~`},
			{"noformat_macro", `{noformat}x{noformat}`, `{noformat}`},
			{"panel_macro", `{panel}inner{panel}`, `{panel}`},
			{"table_header", `||h1||h2||`, `||`},
			{"heading_start", "h1. Heading", "h1. "},
			{"heading_multiline", "ok line\nh1. Heading", "\nh1. "},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := EscapeJiraWikiMarkup(tc.in)
				if hasUnescapedSubstring(got, tc.forbidden) {
					t.Fatalf("EscapeJiraWikiMarkup(%q) = %q still contains unescaped %q", tc.in, got, tc.forbidden)
				}
			})
		}
	})

	t.Run("neutralizes_mixed_list_prefixes", func(t *testing.T) {
		cases := []struct {
			name      string
			in        string
			forbidden string
		}{
			{"bullet_hash", "*# item", "*# "},
			{"hash_bullet", "#* item", "#* "},
			{"bullet_dash", "*- item", "*- "},
			{"dash_hash", "-# item", "-# "},
			{"multiline_bullet_hash", "ok line\n*# item", "\n*# "},
			{"multiline_hash_bullet", "ok line\n#* item", "\n#* "},
			{"multiline_bullet_dash", "ok line\n*- item", "\n*- "},
			{"multiline_dash_hash", "ok line\n-# item", "\n-# "},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := EscapeJiraWikiMarkup(tc.in)
				if hasUnescapedSubstring(got, tc.forbidden) {
					t.Fatalf("EscapeJiraWikiMarkup(%q) = %q still contains unescaped %q", tc.in, got, tc.forbidden)
				}
				if !strings.Contains(got, "item") {
					t.Fatalf("EscapeJiraWikiMarkup(%q) = %q corrupted list text", tc.in, got)
				}
			})
		}
	})

	t.Run("strips_bidi_and_control_characters", func(t *testing.T) {
		in := "Safe\x00\x07\x1b\x7f\u202eEVIL\u202c\u2066ISO\u2069\u200fText"
		got := EscapeJiraWikiMarkup(in)
		for _, r := range []rune{'\x00', '\x07', '\x1b', '\x7f', '\u202e', '\u202c', '\u2066', '\u2069', '\u200f'} {
			if strings.ContainsRune(got, r) {
				t.Fatalf("EscapeJiraWikiMarkup retained forbidden rune %U in %q", r, got)
			}
		}
		if !strings.Contains(got, "Safe") || !strings.Contains(got, "Text") {
			t.Fatalf("EscapeJiraWikiMarkup corrupted printable text: %q", got)
		}
	})
}

func TestJiraFullEmailDeliveryParagraphGroupedADFNoHTMLEscapeAndOverflow(t *testing.T) {
	t.Run("over_4000_runes_fits_28KiB_paragraph_grouped_no_html_escape_no_overflow", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "full-email.atlassian.net", "https://full-email.atlassian.net/rest/api/3", nil)

		var postBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(r.URL.Path, "/createmeta/"):
					if strings.HasSuffix(r.URL.Path, "/issuetypes") {
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issue"):
					postBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"101","key":"OPS-101"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		// >4,000 runes across 3 multi-line paragraphs (12 lines total) plus <, >, & chars.
		para1 := "Line 1a <tag> & > check\nLine 1b\nLine 1c\n" + strings.Repeat("a", 2000)
		para2 := "Line 2a\nLine 2b\nLine 2c\n" + strings.Repeat("b", 2000)
		para3 := "Line 3a\nLine 3b\nTAIL_BEYOND_4000_RUNES"

		em := sampleEmailContext()
		em.Body = para1 + "\n\n" + para2 + "\n\n" + para3

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_full",
				MessageTemplate: "{{body_preview}}",
				IncludeBody:     true,
				Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
			AllowBody: true,
		}, 0)
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		if len(postBody) > 28<<10 {
			t.Fatalf("POST /issue payload len = %d > 28KiB", len(postBody))
		}
		if bytes.Contains(postBody, []byte(`\u003c`)) || bytes.Contains(postBody, []byte(`\u003e`)) || bytes.Contains(postBody, []byte(`\u0026`)) {
			t.Fatalf("JSON payload must use SetEscapeHTML(false); found escaped HTML entities in payload")
		}
		if !bytes.Contains(postBody, []byte("<tag> & > check")) {
			t.Fatalf("JSON payload missing literal <tag> & > check")
		}
		if !bytes.Contains(postBody, []byte("TAIL_BEYOND_4000_RUNES")) {
			t.Fatalf("full email delivery did not include content beyond 4,000 runes")
		}
		if len(dr.OverflowBody) != 0 {
			t.Fatalf("expected empty OverflowBody when payload fits <= 28KiB, got len=%d", len(dr.OverflowBody))
		}

		var doc struct {
			Fields struct {
				Description map[string]any `json:"description"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(postBody, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		assertNoEmptyADFTextNodes(t, doc.Fields.Description)
		content, _ := doc.Fields.Description["content"].([]any)
		// Header paragraph + 3 body paragraphs = 4 paragraphs (must be paragraph-grouped, NOT 12+ single-line paragraphs).
		if len(content) > 6 {
			t.Fatalf("expected paragraph-grouped ADF (<=6 paragraphs for header + 3 multi-line paragraphs), got %d paragraphs", len(content))
		}
	})

	t.Run("over_28KiB_truncates_appends_footer_and_returns_OverflowBody", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "overflow-std.atlassian.net", "https://overflow-std.atlassian.net/rest/api/3", nil)

		var postBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(r.URL.Path, "/createmeta/"):
					if strings.HasSuffix(r.URL.Path, "/issuetypes") {
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issue"):
					postBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"102","key":"OPS-102"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		em := sampleEmailContext()
		em.Body = strings.Repeat("Overflow body paragraph with meaningful text.\n\n", 900) + "FINAL_END_MARKER_40K"

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_ovf",
				MessageTemplate: "{{body_preview}}",
				IncludeBody:     true,
				Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
			},
			AllowBody: true,
		}, 0)
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		if len(postBody) > 28<<10 {
			t.Fatalf("POST /issue payload len = %d > 28KiB", len(postBody))
		}
		var doc struct {
			Fields struct {
				Description map[string]any `json:"description"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(postBody, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		descText := strings.ToLower(collectADFText(doc.Fields.Description))
		if !strings.Contains(descText, "truncat") {
			t.Fatalf("expected truncation footer in ADF description when >28KiB, got tail: %q", descText[max(0, len(descText)-200):])
		}
		if len(dr.OverflowBody) == 0 {
			t.Fatal("expected non-empty OverflowBody when description was truncated")
		}
		if !bytes.Contains(dr.OverflowBody, []byte("FINAL_END_MARKER_40K")) {
			t.Fatal("OverflowBody must contain the full untruncated email content")
		}
		if dr.OverflowIsJSM {
			t.Fatal("Standard Jira delivery must set OverflowIsJSM=false")
		}
	})
}

func TestJSMFullEmailDeliveryOverflowSetsJSMMetadata(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "overflow-jsm.atlassian.net", "https://overflow-jsm.atlassian.net/rest/api/3", nil)

	var postBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				postBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-601"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNoContent, nil, nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Body = "<xml>&data</xml>\n\n" + strings.Repeat("JSM full email body text.\n\n", 1400) + "JSM_TAIL_MARKER"

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID:          "n_jsm_ovf",
			MessageTemplate: "{{body_preview}}",
			IncludeBody:     true,
			Params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
			},
		},
		AllowBody: true,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if len(postBody) > 28<<10 {
		t.Fatalf("JSM POST /request payload len = %d > 28KiB", len(postBody))
	}
	if bytes.Contains(postBody, []byte(`\u003c`)) || bytes.Contains(postBody, []byte(`\u0026`)) {
		t.Fatal("JSM payload must use SetEscapeHTML(false)")
	}
	if len(dr.OverflowBody) == 0 || !bytes.Contains(dr.OverflowBody, []byte("JSM_TAIL_MARKER")) {
		t.Fatalf("expected full OverflowBody containing JSM_TAIL_MARKER, got len=%d", len(dr.OverflowBody))
	}
	if !dr.OverflowIsJSM || dr.OverflowServiceDeskID != "2" {
		t.Fatalf("OverflowIsJSM=%v OverflowServiceDeskID=%q, want true / \"2\"", dr.OverflowIsJSM, dr.OverflowServiceDeskID)
	}
}

func TestJiraStandardAndJSMCreateAndRetryDedupReturnThreadLinkUpsert(t *testing.T) {
	cases := []struct {
		name           string
		isJSM          bool
		attempt        int
		threadComments string
		conversationID string
		wantUpsert     bool
		wantKey        string
	}{
		{"standard_fresh_threaded", false, 0, "1", "conv-std-1", true, "OPS-201"},
		{"standard_retry_dedup_threaded", false, 1, "1", "conv-std-2", true, "OPS-202"},
		{"standard_fresh_not_threaded", false, 0, "", "conv-std-3", false, "OPS-201"},
		{"standard_fresh_empty_conv", false, 0, "1", "", false, "OPS-201"},
		{"jsm_fresh_threaded", true, 0, "1", "conv-jsm-1", true, "ITHELP-201"},
		{"jsm_retry_dedup_threaded", true, 1, "1", "conv-jsm-2", true, "ITHELP-202"},
		{"jsm_fresh_not_threaded", true, 0, "", "conv-jsm-3", false, "ITHELP-201"},
		{"jsm_fresh_empty_conv", true, 0, "1", "", false, "ITHELP-201"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewJiraProvider()
			cfg, sec := makeJiraTestConfig(t, "upsert-test.atlassian.net", "https://upsert-test.atlassian.net/rest/api/3", nil)

			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case strings.Contains(r.URL.Path, "/createmeta/"):
						if strings.HasSuffix(r.URL.Path, "/issuetypes") {
							return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
						}
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
					case strings.HasSuffix(r.URL.Path, "/search/jql"):
						if tc.isJSM {
							return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"202","key":"ITHELP-202"}]}`), nil), nil
						}
						return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"202","key":"OPS-202"}]}`), nil), nil
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rest/servicedeskapi/request"):
						return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-201"}`), nil), nil
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rest/api/3/issue"):
						return makeHTTPResp(http.StatusCreated, []byte(`{"id":"201","key":"OPS-201"}`), nil), nil
					case r.Method == http.MethodPut:
						return makeHTTPResp(http.StatusNoContent, nil, nil), nil
					default:
						return makeHTTPResp(http.StatusNotFound, nil, nil), nil
					}
				}),
			})

			em := sampleEmailContext()
			em.ConversationID = tc.conversationID
			em.InternetMessageID = "<root-" + tc.name + "@example.com>"

			params := map[string]string{"project_key": "OPS", "issue_type": "Task"}
			if tc.isJSM {
				params = map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1"}
			}
			if tc.threadComments != "" {
				params["thread_comments"] = tc.threadComments
			}

			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em,
				Node:  NodeConfig{NodeID: "n_upsert", Params: params},
			}, tc.attempt)
			if err != nil {
				t.Fatalf("Deliver(%s): %v", tc.name, err)
			}
			var upsert *db.IntegrationThreadLinkUpsert = dr.ThreadLinkUpsert
			wantProjectKey := "OPS"
			if tc.isJSM {
				wantProjectKey = "ITHELP"
			}
			if tc.wantUpsert {
				if upsert == nil {
					t.Fatalf("Deliver(%s) returned ThreadLinkUpsert=nil, want non-nil", tc.name)
				}
				if dr.TargetIssueKey != tc.wantKey {
					t.Fatalf("TargetIssueKey = %q, want %q", dr.TargetIssueKey, tc.wantKey)
				}
				if upsert.ConversationID != tc.conversationID {
					t.Fatalf("ThreadLinkUpsert.ConversationID = %q, want %q", upsert.ConversationID, tc.conversationID)
				}
				if upsert.ProjectKey != wantProjectKey {
					t.Fatalf("ThreadLinkUpsert.ProjectKey = %q, want %q", upsert.ProjectKey, wantProjectKey)
				}
				if upsert.OriginNodeID != "n_upsert" {
					t.Fatalf("ThreadLinkUpsert.OriginNodeID = %q, want %q", upsert.OriginNodeID, "n_upsert")
				}
				if upsert.Origin != "https://upsert-test.atlassian.net" {
					t.Fatalf("ThreadLinkUpsert.Origin = %q, want %q", upsert.Origin, "https://upsert-test.atlassian.net")
				}
				if upsert.IssueKey != tc.wantKey {
					t.Fatalf("ThreadLinkUpsert.IssueKey = %q, want %q", upsert.IssueKey, tc.wantKey)
				}
				if upsert.IsJSM != tc.isJSM {
					t.Fatalf("ThreadLinkUpsert.IsJSM = %v, want %v", upsert.IsJSM, tc.isJSM)
				}
				if upsert.InternetMsgID != em.InternetMessageID {
					t.Fatalf("ThreadLinkUpsert.InternetMsgID = %q, want %q", upsert.InternetMsgID, em.InternetMessageID)
				}
			} else if upsert != nil {
				t.Fatalf("Deliver(%s) returned unexpected ThreadLinkUpsert=%+v, want nil", tc.name, upsert)
			}
		})
	}
}

func TestJSMDeliverCommentPrivateProvenanceEscapingTruncationAndFocusedURL(t *testing.T) {
	mailchuteRefRe := regexp.MustCompile(`mailchute-ref:[0-9a-f]{24}`)

	t.Run("private_jsm_comment_with_unique_body_escaping_and_focused_url", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "jsm-cmt.atlassian.net", "https://jsm-cmt.atlassian.net/rest/api/3", nil)

		var gotPath string
		var gotBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "/rest/api/3/issue/") && strings.HasSuffix(r.URL.Path, "/comment") {
					t.Errorf("JSM comment must NEVER call /rest/api/3/issue/{key}/comment: %s", r.URL.Path)
				}
				gotPath = r.URL.Path
				gotBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"98765"}`), nil), nil
			}),
		})

		em := sampleEmailContext()
		em.ConversationID = "conv-jsm-cmt"
		em.Body = "FULL_QUOTED_THREAD_SHOULD_NOT_WIN"
		em.UniqueBody = `New reply from C:\Users\john\docs\report.pdf with !https://evil.example/px.gif! and [spoof|https://evil.example]`

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:      "n_jsm_cmt",
				IncludeBody: true,
				Params: map[string]string{
					"project_key":     "ITHELP",
					"service_desk_id": "2",
					"request_type_id": "1",
					"thread_comments": "1",
				},
			},
			AllowBody: true,
			ThreadLink: &ThreadLinkContext{
				Origin:   "https://jsm-cmt.atlassian.net",
				IssueKey: "ITHELP-42",
				IsJSM:    true,
			},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver(JSM comment): %v", err)
		}
		if gotPath != "/rest/servicedeskapi/request/ITHELP-42/comment" {
			t.Fatalf("JSM comment hit path %q, want /rest/servicedeskapi/request/ITHELP-42/comment", gotPath)
		}
		if dr.DeliveryKind != "comment" {
			t.Fatalf("DeliveryKind = %q, want \"comment\"", dr.DeliveryKind)
		}
		if dr.TargetIssueKey != "ITHELP-42" {
			t.Fatalf("TargetIssueKey = %q, want \"ITHELP-42\"", dr.TargetIssueKey)
		}
		if dr.ExternalURL != "https://jsm-cmt.atlassian.net/browse/ITHELP-42?focusedCommentId=98765" {
			t.Fatalf("ExternalURL = %q, want focusedCommentId=98765 URL", dr.ExternalURL)
		}

		var reqDoc map[string]any
		if err := json.Unmarshal(gotBody, &reqDoc); err != nil {
			t.Fatalf("unmarshal JSM comment request: %v", err)
		}
		pubVal, hasPub := reqDoc["public"]
		if !hasPub || pubVal != false {
			t.Fatalf("JSM comment must explicitly set \"public\": false, got %s", gotBody)
		}
		bodyStr, _ := reqDoc["body"].(string)
		if !strings.Contains(strings.ToLower(bodyStr), "not authored by") {
			t.Fatalf("JSM comment missing provenance header ('not authored by'): %q", bodyStr)
		}
		if !strings.Contains(bodyStr, `C:\Users\john\docs\report.pdf`) {
			t.Fatalf("JSM comment mangled Windows path: %q", bodyStr)
		}
		if strings.Contains(bodyStr, "FULL_QUOTED_THREAD_SHOULD_NOT_WIN") {
			t.Fatalf("JSM comment should prefer UniqueBody over Body: %q", bodyStr)
		}
		if hasUnescapedSubstring(bodyStr, "!https://evil.example/px.gif") || hasUnescapedSubstring(bodyStr, "[spoof|") {
			t.Fatalf("JSM comment failed to escape wiki markup: %q", bodyStr)
		}
		if !mailchuteRefRe.MatchString(bodyStr) {
			t.Fatalf("JSM comment missing mailchute-ref:<hex24>: %q", bodyStr)
		}
		if strings.Contains(bodyStr, "[mailchute-ref:") {
			t.Fatalf("JSM comment mailchute-ref must be bracket-free: %q", bodyStr)
		}
	})

	t.Run("fallback_to_Body_when_UniqueBody_empty_and_BodyPreview_when_IncludeBody_false", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "jsm-fb.atlassian.net", "https://jsm-fb.atlassian.net/rest/api/3", nil)

		var captured string
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				var d struct {
					Body string `json:"body"`
				}
				_ = json.Unmarshal(raw, &d)
				captured = d.Body
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"111"}`), nil), nil
			}),
		})

		link := &ThreadLinkContext{Origin: "https://jsm-fb.atlassian.net", IssueKey: "ITHELP-43", IsJSM: true}
		params := map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"}

		// UniqueBody empty + IncludeBody true -> falls back to Body.
		em := sampleEmailContext()
		em.UniqueBody = ""
		em.Body = "FALLBACK_FULL_BODY_TEXT"
		if _, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em, Node: NodeConfig{NodeID: "n1", IncludeBody: true, Params: params}, AllowBody: true, ThreadLink: link,
		}, 0); err != nil {
			t.Fatalf("Deliver fallback Body: %v", err)
		}
		if !strings.Contains(captured, "FALLBACK_FULL_BODY_TEXT") {
			t.Fatalf("expected fallback to Body when UniqueBody empty, got %q", captured)
		}

		// IncludeBody false -> uses BodyPreview and never leaks Body/UniqueBody.
		em.UniqueBody = "SECRET_UNIQUE_BODY"
		em.Body = "SECRET_FULL_BODY"
		if _, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em, Node: NodeConfig{NodeID: "n1", IncludeBody: false, Params: params}, AllowBody: true, ThreadLink: link,
		}, 0); err != nil {
			t.Fatalf("Deliver BodyPreview: %v", err)
		}
		if strings.Contains(captured, "SECRET_UNIQUE_BODY") || strings.Contains(captured, "SECRET_FULL_BODY") {
			t.Fatalf("JSM comment leaked Body/UniqueBody when IncludeBody=false: %q", captured)
		}
		if !strings.Contains(captured, em.BodyPreview) {
			t.Fatalf("JSM comment missing BodyPreview when IncludeBody=false: %q", captured)
		}
	})

	t.Run("truncates_before_escaping_so_escape_sequences_are_never_split", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "jsm-trunc.atlassian.net", "https://jsm-trunc.atlassian.net/rest/api/3", nil)

		var gotBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"222"}`), nil), nil
			}),
		})

		em := sampleEmailContext()
		// Dense escapable wiki characters so escaping expands length significantly.
		em.UniqueBody = strings.Repeat("!https://evil.example/x! [a|https://evil.example] ", 1000)

		_, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:      "n_trunc",
				IncludeBody: true,
				Params: map[string]string{
					"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1",
				},
			},
			AllowBody:  true,
			ThreadLink: &ThreadLinkContext{Origin: "https://jsm-trunc.atlassian.net", IssueKey: "ITHELP-44", IsJSM: true},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver oversized JSM comment: %v", err)
		}
		var reqDoc struct {
			Body string `json:"body"`
		}
		if err := json.Unmarshal(gotBody, &reqDoc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !utf8.ValidString(reqDoc.Body) {
			t.Fatal("comment body is not valid UTF-8")
		}
		if hasUnescapedSubstring(reqDoc.Body, "!https://evil.example/x") || hasUnescapedSubstring(reqDoc.Body, "[a|") {
			t.Fatalf("oversized JSM comment left unescaped wiki markup")
		}
		if !mailchuteRefRe.MatchString(reqDoc.Body) {
			t.Fatalf("oversized JSM comment lost mailchute-ref:<hex24>")
		}
		// Ensure no dangling trailing backslash before footer/newline from splitting an escape pair.
		for _, line := range strings.Split(reqDoc.Body, "\n") {
			bs := 0
			for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
				bs++
			}
			if bs%2 == 1 {
				t.Fatalf("found odd trailing backslash on line (split escape sequence): %q", line)
			}
		}
	})
}

func TestJiraStandardCommentPreCheckSoftwareBusinessMovedServiceDeskAndFailClosed(t *testing.T) {
	t.Run("software_and_business_post_v3_adf_and_do_not_delete_when_jsdPublic_true", func(t *testing.T) {
		for _, projectType := range []string{"software", "business"} {
			t.Run(projectType, func(t *testing.T) {
				p := NewJiraProvider()
				cfg, sec := makeJiraTestConfig(t, "std-cmt.atlassian.net", "https://std-cmt.atlassian.net/rest/api/3", nil)

				var seq []string
				var deleteCalls atomic.Int32
				var commentBody []byte
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						seq = append(seq, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
						switch {
						case r.Method == http.MethodDelete:
							deleteCalls.Add(1)
							return makeHTTPResp(http.StatusNoContent, nil, nil), nil
						case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/OPS-42" && r.URL.Query().Get("fields") == "project":
							return makeHTTPResp(http.StatusOK, []byte(`{"fields":{"project":{"projectTypeKey":"`+projectType+`"}}}`), nil), nil
						case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issue/OPS-42/comment":
							commentBody, _ = io.ReadAll(r.Body)
							return makeHTTPResp(http.StatusCreated, []byte(`{"id":"55501","jsdPublic":true}`), nil), nil
						default:
							return makeHTTPResp(http.StatusNotFound, nil, nil), nil
						}
					}),
				})

				em := sampleEmailContext()
				em.UniqueBody = "Standard comment unique reply."
				dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
					Email: em,
					Node: NodeConfig{
						NodeID:      "n_std_cmt",
						IncludeBody: true,
						Params:      map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
					AllowBody: true,
					ThreadLink: &ThreadLinkContext{
						Origin:   "https://std-cmt.atlassian.net",
						IssueKey: "OPS-42",
						IsJSM:    false,
					},
				}, 0)
				if err != nil {
					t.Fatalf("Deliver(%s comment): %v", projectType, err)
				}
				if len(seq) < 2 || !strings.HasPrefix(seq[0], "GET /rest/api/3/issue/OPS-42?fields=project") || !strings.HasPrefix(seq[1], "POST /rest/api/3/issue/OPS-42/comment") {
					t.Fatalf("unexpected call sequence %v; want GET project pre-check BEFORE POST comment", seq)
				}
				if deleteCalls.Load() != 0 {
					t.Fatalf("OPUS-01 violation: must NOT delete comment on %s project when response contains jsdPublic:true", projectType)
				}
				if dr.DeliveryKind != "comment" || dr.TargetIssueKey != "OPS-42" || dr.ExternalURL != "https://std-cmt.atlassian.net/browse/OPS-42?focusedCommentId=55501" {
					t.Fatalf("unexpected DeliverResult: %+v", dr)
				}
				var reqDoc struct {
					Body map[string]any `json:"body"`
				}
				if err := json.Unmarshal(commentBody, &reqDoc); err != nil {
					t.Fatalf("unmarshal v3 comment body: %v", err)
				}
				if reqDoc.Body["type"] != "doc" || reqDoc.Body["version"] != float64(1) {
					t.Fatalf("v3 comment must send compact ADF v1 doc, got %s", commentBody)
				}
				assertNoEmptyADFTextNodes(t, reqDoc.Body)
				text := collectADFText(reqDoc.Body)
				if !strings.Contains(text, "Standard comment unique reply.") {
					t.Fatalf("v3 comment ADF missing UniqueBody: %q", text)
				}
			})
		}
	})

	t.Run("moved_to_service_desk_switches_to_jsm_private_comment_never_v3", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "moved-sd.atlassian.net", "https://moved-sd.atlassian.net/rest/api/3", nil)

		var v3CommentCalls atomic.Int32
		var jsmCommentBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/OPS-99" && r.URL.Query().Get("fields") == "project":
					return makeHTTPResp(http.StatusOK, []byte(`{"fields":{"project":{"projectTypeKey":"service_desk"}}}`), nil), nil
				case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issue/OPS-99/comment":
					v3CommentCalls.Add(1)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"bad"}`), nil), nil
				case r.Method == http.MethodPost && r.URL.Path == "/rest/servicedeskapi/request/OPS-99/comment":
					jsmCommentBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"66601"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		em := sampleEmailContext()
		em.UniqueBody = "Reply to moved ticket"
		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:      "n_moved",
				IncludeBody: true,
				Params:      map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
			},
			AllowBody:  true,
			ThreadLink: &ThreadLinkContext{Origin: "https://moved-sd.atlassian.net", IssueKey: "OPS-99", IsJSM: false},
		}, 0)
		if err != nil {
			t.Fatalf("Deliver(moved service_desk): %v", err)
		}
		if v3CommentCalls.Load() != 0 {
			t.Fatalf("OPUS-02 violation: called v3 comment %d times on moved service_desk issue, want 0", v3CommentCalls.Load())
		}
		var reqDoc map[string]any
		if err := json.Unmarshal(jsmCommentBody, &reqDoc); err != nil {
			t.Fatalf("unmarshal JSM comment: %v", err)
		}
		if pub, ok := reqDoc["public"]; !ok || pub != false {
			t.Fatalf("moved service_desk comment must set public:false, got %s", jsmCommentBody)
		}
		if dr.DeliveryKind != "comment" || dr.ExternalURL != "https://moved-sd.atlassian.net/browse/OPS-99?focusedCommentId=66601" {
			t.Fatalf("unexpected DeliverResult: %+v", dr)
		}
	})

	t.Run("precheck_error_or_empty_projectTypeKey_fails_closed_without_posting", func(t *testing.T) {
		cases := []struct {
			name string
			rt   roundTripFunc
		}{
			{
				name: "precheck_http_500",
				rt: func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusInternalServerError, []byte(`{"error":"boom"}`), nil), nil
				},
			},
			{
				name: "precheck_http_403",
				rt: func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusForbidden, []byte(`{"error":"forbidden"}`), nil), nil
				},
			},
			{
				name: "precheck_transport_error",
				rt: func(r *http.Request) (*http.Response, error) {
					return nil, errors.New("connection refused")
				},
			},
			{
				name: "precheck_empty_projectTypeKey",
				rt: func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusOK, []byte(`{"fields":{"project":{"projectTypeKey":""}}}`), nil), nil
				},
			},
			{
				name: "precheck_missing_project_object",
				rt: func(r *http.Request) (*http.Response, error) {
					return makeHTTPResp(http.StatusOK, []byte(`{"fields":{}}`), nil), nil
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := NewJiraProvider()
				cfg, sec := makeJiraTestConfig(t, "failclosed.atlassian.net", "https://failclosed.atlassian.net/rest/api/3", nil)

				var postCalls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost {
							postCalls.Add(1)
							return makeHTTPResp(http.StatusCreated, []byte(`{"id":"bad"}`), nil), nil
						}
						return tc.rt(r)
					}),
				})

				_, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
					Email: sampleEmailContext(),
					Node: NodeConfig{
						NodeID: "n_fc",
						Params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
					ThreadLink: &ThreadLinkContext{Origin: "https://failclosed.atlassian.net", IssueKey: "OPS-50", IsJSM: false},
				}, 0)
				if err == nil {
					t.Fatalf("Deliver(%s) succeeded, want fail-closed error", tc.name)
				}
				if postCalls.Load() != 0 {
					t.Fatalf("OPUS-02 violation (%s): made %d POST comment calls after pre-check failure, want 0", tc.name, postCalls.Load())
				}
			})
		}
	})
}

func TestJiraCommentOriginMismatchSignalsDeleteStaleLinkAndNeverCommentsWrongSite(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "current-site.atlassian.net", "https://current-site.atlassian.net/rest/api/3", nil)

	var commentCalls atomic.Int32
	var wrongSiteCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "current-site.atlassian.net" {
				wrongSiteCalls.Add(1)
			}
			if strings.Contains(r.URL.Path, "/comment") {
				commentCalls.Add(1)
			}
			switch {
			case strings.Contains(r.URL.Path, "/createmeta/"):
				if strings.HasSuffix(r.URL.Path, "/issuetypes") {
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
				}
				return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rest/api/3/issue"):
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"300","key":"OPS-300"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	em := sampleEmailContext()
	em.ConversationID = "conv-origin-mismatch"
	em.InternetMessageID = "<mismatch@example.com>"

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID: "n_mismatch",
			Params: map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
		},
		ThreadLink: &ThreadLinkContext{
			Origin:   "https://old-other-site.atlassian.net",
			IssueKey: "OPS-42",
			IsJSM:    false,
		},
	}, 0)

	if err != nil {
		t.Fatalf("Deliver(origin mismatch) = %v, want nil (treat as no-link and create on current site)", err)
	}
	if wrongSiteCalls.Load() != 0 {
		t.Fatalf("origin mismatch hit wrong Jira site %d times, want 0", wrongSiteCalls.Load())
	}
	if commentCalls.Load() != 0 {
		t.Fatalf("origin mismatch called comment endpoint %d times, want 0", commentCalls.Load())
	}
	if !dr.DeleteStaleLink {
		t.Fatalf("origin mismatch must set DeleteStaleLink=true, got %+v", dr)
	}
	if dr.DeliveryKind != "create" {
		t.Fatalf("DeliveryKind = %q, want \"create\"", dr.DeliveryKind)
	}
	if dr.TargetIssueKey != "OPS-300" {
		t.Fatalf("TargetIssueKey = %q, want \"OPS-300\"", dr.TargetIssueKey)
	}
	if dr.ThreadLinkUpsert == nil || dr.ThreadLinkUpsert.Origin != "https://current-site.atlassian.net" || dr.ThreadLinkUpsert.IssueKey != "OPS-300" {
		t.Fatalf("ThreadLinkUpsert = %+v, want Origin=https://current-site.atlassian.net IssueKey=OPS-300", dr.ThreadLinkUpsert)
	}
}

func TestJiraCommentRetryDedupPrimaryV3512KiBAndJSMForwardPaginationFallback(t *testing.T) {
	mailchuteRefRe := regexp.MustCompile(`mailchute-ref:[0-9a-f]{24}`)

	captureRefToken := func(t *testing.T, p Provider, cfg, sec []byte, payload DeliveryPayload) string {
		t.Helper()
		var captured string
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				captured = string(raw)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"1"}`), nil), nil
			}),
		})
		if _, err := p.Deliver(context.Background(), client, cfg, sec, payload, 0); err != nil {
			t.Fatalf("captureRefToken Deliver(attempt=0): %v", err)
		}
		tok := mailchuteRefRe.FindString(captured)
		if tok == "" {
			t.Fatalf("attempt=0 comment missing mailchute-ref:<hex24>: %s", captured)
		}
		return tok
	}

	t.Run("primary_v3_comment_list_accepts_over_64KiB_up_to_512KiB_and_dedups", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "dedup-v3.atlassian.net", "https://dedup-v3.atlassian.net/rest/api/3", nil)
		payload := DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID:      "n_dd_v3",
				IncludeBody: true,
				Params: map[string]string{
					"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1",
				},
			},
			AllowBody:  true,
			ThreadLink: &ThreadLinkContext{Origin: "https://dedup-v3.atlassian.net", IssueKey: "ITHELP-77", IsJSM: true},
		}
		refToken := captureRefToken(t, p, cfg, sec, payload)

		for _, tc := range []struct {
			name         string
			attempt      int
			priorClaimed bool
		}{
			{"attempt_gt_0", 1, false},
			{"prior_claimed_true", 0, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var sawGet bool
				var postCalls atomic.Int32
				pad := strings.Repeat("Z", 80<<10) // >64KiB default cap, <512KiB DoWithMaxBody cap
				respJSON, _ := json.Marshal(map[string]any{
					"comments": []map[string]any{
						{
							"id": "77701",
							"body": map[string]any{
								"type":    "doc",
								"version": 1,
								"content": []map[string]any{
									{
										"type": "paragraph",
										"content": []map[string]any{
											{"type": "text", "text": pad + " " + refToken},
										},
									},
								},
							},
						},
					},
				})

				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/ITHELP-77/comment" {
							sawGet = true
							q := r.URL.Query()
							if q.Get("orderBy") != "-created" || q.Get("maxResults") != "10" {
								t.Errorf("unexpected comment dedup query: %s", r.URL.RawQuery)
							}
							return makeHTTPResp(http.StatusOK, respJSON, nil), nil
						}
						if r.Method == http.MethodPost {
							postCalls.Add(1)
							return makeHTTPResp(http.StatusCreated, []byte(`{"id":"dup"}`), nil), nil
						}
						return makeHTTPResp(http.StatusNotFound, nil, nil), nil
					}),
				})

				pl := payload
				pl.PriorClaimed = tc.priorClaimed
				dr, err := p.Deliver(context.Background(), client, cfg, sec, pl, tc.attempt)
				if err != nil {
					t.Fatalf("Deliver(%s): %v", tc.name, err)
				}
				if !sawGet {
					t.Fatal("expected primary GET /rest/api/3/issue/{key}/comment?orderBy=-created&maxResults=10")
				}
				if postCalls.Load() != 0 {
					t.Fatalf("POST comment called %d times on dedup hit, want 0", postCalls.Load())
				}
				if dr.DeliveryKind != "comment" || dr.TargetIssueKey != "ITHELP-77" || dr.ExternalURL != "https://dedup-v3.atlassian.net/browse/ITHELP-77?focusedCommentId=77701" {
					t.Fatalf("unexpected DeliverResult: %+v", dr)
				}
			})
		}
	})

	t.Run("v3_403_falls_back_to_jsm_forward_pagination_limit_50_across_pages", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "dedup-jsm.atlassian.net", "https://dedup-jsm.atlassian.net/rest/api/3", nil)
		payload := DeliveryPayload{
			Email: sampleEmailContext(),
			Node: NodeConfig{
				NodeID:      "n_dd_jsm",
				IncludeBody: true,
				Params: map[string]string{
					"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1",
				},
			},
			AllowBody:  true,
			ThreadLink: &ThreadLinkContext{Origin: "https://dedup-jsm.atlassian.net", IssueKey: "ITHELP-88", IsJSM: true},
		}
		refToken := captureRefToken(t, p, cfg, sec, payload)

		var seenStarts []string
		var postCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/ITHELP-88/comment":
					return makeHTTPResp(http.StatusForbidden, []byte(`{"errorMessages":["no v3 comment scope"]}`), nil), nil
				case r.Method == http.MethodGet && r.URL.Path == "/rest/servicedeskapi/request/ITHELP-88/comment":
					q := r.URL.Query()
					if q.Get("limit") != "50" {
						t.Errorf("JSM comment pagination must use limit=50 (not limit=1), got %q", q.Get("limit"))
					}
					start := q.Get("start")
					seenStarts = append(seenStarts, start)
					if start == "0" {
						vals := make([]map[string]any, 50)
						for i := range vals {
							vals[i] = map[string]any{"id": strconv.Itoa(1000 + i), "body": "unrelated comment"}
						}
						b, _ := json.Marshal(map[string]any{"size": 50, "start": 0, "limit": 50, "isLastPage": false, "values": vals})
						return makeHTTPResp(http.StatusOK, b, nil), nil
					}
					if start == "50" {
						b, _ := json.Marshal(map[string]any{
							"size": 1, "start": 50, "limit": 50, "isLastPage": true,
							"values": []map[string]any{{"id": "88802", "body": "prior comment\n" + refToken}},
						})
						return makeHTTPResp(http.StatusOK, b, nil), nil
					}
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				case r.Method == http.MethodPost:
					postCalls.Add(1)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"dup"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		dr, err := p.Deliver(context.Background(), client, cfg, sec, payload, 1)
		if err != nil {
			t.Fatalf("Deliver(JSM fallback dedup): %v", err)
		}
		if strings.Join(seenStarts, ",") != "0,50" {
			t.Fatalf("JSM forward pagination start sequence = %v, want [0 50]", seenStarts)
		}
		if postCalls.Load() != 0 {
			t.Fatalf("POST comment called %d times after JSM pagination dedup hit, want 0", postCalls.Load())
		}
		if dr.DeliveryKind != "comment" || dr.ExternalURL != "https://dedup-jsm.atlassian.net/browse/ITHELP-88?focusedCommentId=88802" {
			t.Fatalf("unexpected DeliverResult: %+v", dr)
		}
	})
}

func TestJiraCommentHTTPErrorClassification(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		wantPerm  bool
		wantClass ConnErrorClass
	}{
		{"404_permanent_conn_none", http.StatusNotFound, true, ConnErrNone},
		{"400_permanent_conn_none", http.StatusBadRequest, true, ConnErrNone},
		{"403_permanent_conn_none", http.StatusForbidden, true, ConnErrNone},
		{"401_retryable_auth", http.StatusUnauthorized, false, ConnErrAuthOrGone},
		{"429_retryable_transient", http.StatusTooManyRequests, false, ConnErrTransient},
		{"500_retryable_transient", http.StatusInternalServerError, false, ConnErrTransient},
		{"503_retryable_transient", http.StatusServiceUnavailable, false, ConnErrTransient},
	}

	for _, isJSM := range []bool{true, false} {
		mode := "standard"
		if isJSM {
			mode = "jsm"
		}
		for _, tc := range cases {
			t.Run(mode+"_"+tc.name, func(t *testing.T) {
				p := NewJiraProvider()
				cfg, sec := makeJiraTestConfig(t, "cmt-err.atlassian.net", "https://cmt-err.atlassian.net/rest/api/3", nil)

				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issue/OPS-7") {
							return makeHTTPResp(http.StatusOK, []byte(`{"fields":{"project":{"projectTypeKey":"software"}}}`), nil), nil
						}
						hdr := make(http.Header)
						if tc.status == http.StatusTooManyRequests {
							hdr.Set("Retry-After", "45")
						}
						return makeHTTPResp(tc.status, []byte(`{"errorMessages":["status error"]}`), hdr), nil
					}),
				})

				params := map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"}
				issueKey := "OPS-7"
				if isJSM {
					params = map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"}
					issueKey = "ITHELP-7"
				}

				dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
					Email: sampleEmailContext(),
					Node:  NodeConfig{NodeID: "n_err", Params: params},
					ThreadLink: &ThreadLinkContext{
						Origin:   "https://cmt-err.atlassian.net",
						IssueKey: issueKey,
						IsJSM:    isJSM,
					},
				}, 0)
				if err == nil {
					t.Fatalf("expected error on HTTP %d", tc.status)
				}
				if dr.Permanent != tc.wantPerm || dr.ConnErrorClass != tc.wantClass {
					t.Fatalf("HTTP %d (%s): Permanent=%v ConnErrorClass=%v, want %v / %v",
						tc.status, mode, dr.Permanent, dr.ConnErrorClass, tc.wantPerm, tc.wantClass)
				}
			})
		}
	}
}

func TestJiraOverflowAttacherJSMAndStandard(t *testing.T) {
	var _ OverflowAttacher = (*jiraProvider)(nil)
	oa, ok := NewJiraProvider().(OverflowAttacher)
	if !ok {
		t.Fatal("NewJiraProvider() does not implement OverflowAttacher")
	}

	readMultipartFile := func(t *testing.T, r *http.Request) (fieldName, fileName string, content []byte) {
		t.Helper()
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
			t.Fatalf("expected multipart Content-Type, got %q (err=%v)", r.Header.Get("Content-Type"), err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		part, err := mr.NextPart()
		if err != nil {
			t.Fatalf("NextPart: %v", err)
		}
		data, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("ReadAll part: %v", err)
		}
		return part.FormName(), part.FileName(), data
	}

	t.Run("jsm_two_step_attachTemporaryFile_then_private_attachment", func(t *testing.T) {
		cfg, sec := makeJiraTestConfig(t, "att-jsm.atlassian.net", "https://att-jsm.atlassian.net/rest/api/3", nil)
		bodyBytes := []byte("Full untruncated email body for JSM overflow attachment.")

		var step int
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				step++
				switch step {
				case 1:
					if r.Method != http.MethodPost || r.URL.Path != "/rest/servicedeskapi/servicedesk/2/attachTemporaryFile" {
						t.Errorf("step 1 unexpected request: %s %s", r.Method, r.URL.Path)
					}
					if r.Header.Get("X-Atlassian-Token") != "no-check" {
						t.Errorf("step 1 missing X-Atlassian-Token: no-check, got %q", r.Header.Get("X-Atlassian-Token"))
					}
					field, fname, data := readMultipartFile(t, r)
					if field != "file" || fname != "email-body-ITHELP-42.txt" {
						t.Errorf("step 1 multipart field=%q filename=%q, want file / email-body-ITHELP-42.txt", field, fname)
					}
					if !bytes.Equal(data, bodyBytes) {
						t.Errorf("step 1 file content mismatch: got %q", string(data))
					}
					return makeHTTPResp(http.StatusCreated, []byte(`{"temporaryAttachments":[{"temporaryAttachmentId":"tmp-att-99","fileName":"email-body-ITHELP-42.txt"}]}`), nil), nil
				case 2:
					if r.Method != http.MethodPost || r.URL.Path != "/rest/servicedeskapi/request/ITHELP-42/attachment" {
						t.Errorf("step 2 unexpected request: %s %s", r.Method, r.URL.Path)
					}
					raw, _ := io.ReadAll(r.Body)
					var doc map[string]any
					if err := json.Unmarshal(raw, &doc); err != nil {
						t.Errorf("step 2 invalid JSON: %v", err)
					}
					pub, hasPub := doc["public"]
					if !hasPub || pub != false {
						t.Errorf("step 2 must set public:false, got %s", raw)
					}
					ids, _ := doc["temporaryAttachmentIds"].([]any)
					if len(ids) != 1 || ids[0] != "tmp-att-99" {
						t.Errorf("step 2 temporaryAttachmentIds = %v, want [tmp-att-99]", ids)
					}
					return makeHTTPResp(http.StatusCreated, []byte(`{}`), nil), nil
				default:
					t.Errorf("unexpected extra HTTP request %d: %s %s", step, r.Method, r.URL.Path)
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		if err := oa.AttachOverflowBody(context.Background(), client, cfg, sec, "ITHELP-42", true, "2", bodyBytes); err != nil {
			t.Fatalf("AttachOverflowBody(JSM): %v", err)
		}
		if step != 2 {
			t.Fatalf("JSM AttachOverflowBody made %d HTTP requests, want 2", step)
		}
	})

	t.Run("standard_jira_single_step_v3_attachments", func(t *testing.T) {
		cfg, sec := makeJiraTestConfig(t, "att-std.atlassian.net", "https://att-std.atlassian.net/rest/api/3", nil)
		bodyBytes := []byte("Full untruncated email body for Standard Jira attachment.")

		var step int
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				step++
				switch step {
				case 1:
					if r.Method != http.MethodGet || r.URL.Path != "/rest/api/3/issue/OPS-42" || r.URL.Query().Get("fields") != "project" {
						t.Errorf("step 1 unexpected pre-check request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"key":"OPS-42","fields":{"project":{"projectTypeKey":"software"}}}`), nil), nil
				case 2:
					if r.Method != http.MethodPost || r.URL.Path != "/rest/api/3/issue/OPS-42/attachments" {
						t.Errorf("step 2 unexpected standard attachment request: %s %s", r.Method, r.URL.Path)
					}
					if r.Header.Get("X-Atlassian-Token") != "no-check" {
						t.Errorf("step 2 missing X-Atlassian-Token: no-check, got %q", r.Header.Get("X-Atlassian-Token"))
					}
					field, fname, data := readMultipartFile(t, r)
					if field != "file" || fname != "email-body-OPS-42.txt" {
						t.Errorf("step 2 multipart field=%q filename=%q, want file / email-body-OPS-42.txt", field, fname)
					}
					if !bytes.Equal(data, bodyBytes) {
						t.Errorf("step 2 file content mismatch: got %q", string(data))
					}
					return makeHTTPResp(http.StatusOK, []byte(`[{"id":"10001","filename":"email-body-OPS-42.txt"}]`), nil), nil
				default:
					t.Errorf("unexpected extra HTTP request %d: %s %s", step, r.Method, r.URL.Path)
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		if err := oa.AttachOverflowBody(context.Background(), client, cfg, sec, "OPS-42", false, "", bodyBytes); err != nil {
			t.Fatalf("AttachOverflowBody(Standard): %v", err)
		}
		if step != 2 {
			t.Fatalf("Standard Jira AttachOverflowBody made %d HTTP requests, want 2 (pre-check GET + POST attachments)", step)
		}
	})

	t.Run("standard_jira_precheck_service_desk_fails_closed_zero_v3_attachments", func(t *testing.T) {
		cfg, sec := makeJiraTestConfig(t, "att-sd-block.atlassian.net", "https://att-sd-block.atlassian.net/rest/api/3", nil)
		bodyBytes := []byte("Must never upload to Jira v3 attachments when issue is in service_desk.")

		var postCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					postCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`[]`), nil), nil
				}
				if r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/OPS-42" && r.URL.Query().Get("fields") == "project" {
					return makeHTTPResp(http.StatusOK, []byte(`{"key":"ITHELP-42","fields":{"project":{"projectTypeKey":"service_desk"}}}`), nil), nil
				}
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}),
		})

		err := oa.AttachOverflowBody(context.Background(), client, cfg, sec, "OPS-42", false, "", bodyBytes)
		if err == nil {
			t.Fatal("AttachOverflowBody(isJSM=false) succeeded on service_desk issue, want fail-closed error")
		}
		if postCalls.Load() != 0 {
			t.Fatalf("INV-3 violation: AttachOverflowBody made %d POST .../attachments calls on service_desk issue, want 0", postCalls.Load())
		}
	})

	t.Run("standard_jira_precheck_500_or_empty_projectTypeKey_fails_closed_zero_v3_attachments", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_500",
				status: http.StatusInternalServerError,
				body:   `{"error":"upstream outage"}`,
			},
			{
				name:   "empty_projectTypeKey",
				status: http.StatusOK,
				body:   `{"key":"OPS-42","fields":{"project":{"projectTypeKey":""}}}`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg, sec := makeJiraTestConfig(t, "att-fc.atlassian.net", "https://att-fc.atlassian.net/rest/api/3", nil)
				var postCalls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost {
							postCalls.Add(1)
							return makeHTTPResp(http.StatusOK, []byte(`[]`), nil), nil
						}
						if r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/OPS-42" && r.URL.Query().Get("fields") == "project" {
							return makeHTTPResp(tc.status, []byte(tc.body), nil), nil
						}
						return makeHTTPResp(http.StatusNotFound, nil, nil), nil
					}),
				})

				err := oa.AttachOverflowBody(context.Background(), client, cfg, sec, "OPS-42", false, "", []byte("overflow body"))
				if err == nil {
					t.Fatalf("AttachOverflowBody(%s) succeeded, want fail-closed error", tc.name)
				}
				if postCalls.Load() != 0 {
					t.Fatalf("INV-3 violation (%s): AttachOverflowBody made %d POST .../attachments calls, want 0", tc.name, postCalls.Load())
				}
			})
		}
	})
}

func TestJSMDeliverShared28KiBBudgetAcrossFullDescriptionAndTextArea(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "shared-budget.atlassian.net", "https://shared-budget.atlassian.net/rest/api/3", nil)

	var postBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				postBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-941"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNoContent, nil, nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Body = strings.Repeat("Shared budget line across description and textarea.\n\n", 800)

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID:          "n_shared_budget",
			MessageTemplate: "{{body_preview}}",
			IncludeBody:     true,
			Params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"jsm_fields":      `{"fields":[{"id":"customfield_10302","kind":"textarea","value":"{{body}}"}]}`,
			},
		},
		AllowBody: true,
	}, 0)
	if err != nil || dr.Permanent {
		t.Fatalf("Deliver(shared 28KiB budget) = (dr=%+v, err=%v), want success", dr, err)
	}
	if len(postBody) > 28<<10 {
		t.Fatalf("POST /request payload len = %d > 28KiB", len(postBody))
	}
	var doc struct {
		RequestFieldValues map[string]any `json:"requestFieldValues"`
	}
	if err := json.Unmarshal(postBody, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["description"])
	assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["customfield_10302"])
}

func TestJiraRejectsMalformedThreadLinkIssueKeyZeroHTTPCalls(t *testing.T) {
	p := NewJiraProvider()
	oa, ok := p.(OverflowAttacher)
	if !ok {
		t.Fatal("NewJiraProvider() does not implement OverflowAttacher")
	}
	cfg, sec := makeJiraTestConfig(t, "bad-key.atlassian.net", "https://bad-key.atlassian.net/rest/api/3", nil)

	badKeys := []string{"", "../admin", "OPS-1?x=1", "OPS-1#frag", "not-a-key", "ops-1", "OPS/1"}
	for _, badKey := range badKeys {
		for _, isJSM := range []bool{true, false} {
			mode := "std"
			params := map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"}
			if isJSM {
				mode = "jsm"
				params = map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"}
			}
			t.Run("deliver_"+mode+"_"+badKey, func(t *testing.T) {
				var calls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						calls.Add(1)
						return makeHTTPResp(http.StatusCreated, []byte(`{"id":"1"}`), nil), nil
					}),
				})
				dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
					Email: sampleEmailContext(),
					Node:  NodeConfig{NodeID: "n_badkey", Params: params},
					ThreadLink: &ThreadLinkContext{
						Origin:   "https://bad-key.atlassian.net",
						IssueKey: badKey,
						IsJSM:    isJSM,
					},
				}, 0)
				if err == nil {
					t.Fatalf("Deliver(IssueKey=%q, isJSM=%v) succeeded, want error", badKey, isJSM)
				}
				if !dr.Permanent || dr.ConnErrorClass != ConnErrNone {
					t.Fatalf("Deliver(IssueKey=%q) = (Permanent=%v ConnErrorClass=%v), want Permanent=true ConnErrNone", badKey, dr.Permanent, dr.ConnErrorClass)
				}
				if calls.Load() != 0 {
					t.Fatalf("INV-7 violation: Deliver(IssueKey=%q) made %d HTTP calls, want 0", badKey, calls.Load())
				}
			})

			t.Run("attach_"+mode+"_"+badKey, func(t *testing.T) {
				var calls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						calls.Add(1)
						return makeHTTPResp(http.StatusOK, []byte(`[]`), nil), nil
					}),
				})
				err := oa.AttachOverflowBody(context.Background(), client, cfg, sec, badKey, isJSM, "2", []byte("overflow body"))
				if err == nil {
					t.Fatalf("AttachOverflowBody(IssueKey=%q, isJSM=%v) succeeded, want error", badKey, isJSM)
				}
				if calls.Load() != 0 {
					t.Fatalf("INV-7 violation: AttachOverflowBody(IssueKey=%q) made %d HTTP calls, want 0", badKey, calls.Load())
				}
			})
		}
	}
}

func TestJiraOverflowAttacherJSMErrorNeverFallsBackToV3Attachments(t *testing.T) {
	oa, ok := NewJiraProvider().(OverflowAttacher)
	if !ok {
		t.Fatal("NewJiraProvider() does not implement OverflowAttacher")
	}
	cfg, sec := makeJiraTestConfig(t, "att-err.atlassian.net", "https://att-err.atlassian.net/rest/api/3", nil)

	cases := []struct {
		name      string
		step1Code int
		step2Code int
	}{
		{"temp_file_403", http.StatusForbidden, 0},
		{"temp_file_500", http.StatusInternalServerError, 0},
		{"finalize_attachment_403", http.StatusCreated, http.StatusForbidden},
		{"finalize_attachment_500", http.StatusCreated, http.StatusInternalServerError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var v3AttachCalls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.Contains(r.URL.Path, "/rest/api/3/issue/") && strings.HasSuffix(r.URL.Path, "/attachments") {
						v3AttachCalls.Add(1)
						return makeHTTPResp(http.StatusOK, []byte(`[]`), nil), nil
					}
					if strings.HasSuffix(r.URL.Path, "/attachTemporaryFile") {
						if tc.step1Code == http.StatusCreated {
							return makeHTTPResp(http.StatusCreated, []byte(`{"temporaryAttachments":[{"temporaryAttachmentId":"tmp-99","fileName":"email-body-ITHELP-42.txt"}]}`), nil), nil
						}
						return makeHTTPResp(tc.step1Code, []byte(`{"errorMessage":"denied"}`), nil), nil
					}
					if strings.HasSuffix(r.URL.Path, "/request/ITHELP-42/attachment") {
						return makeHTTPResp(tc.step2Code, []byte(`{"errorMessage":"failed"}`), nil), nil
					}
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}),
			})

			err := oa.AttachOverflowBody(context.Background(), client, cfg, sec, "ITHELP-42", true, "2", []byte("body"))
			if err == nil {
				t.Fatalf("AttachOverflowBody(%s) succeeded, want error", tc.name)
			}
			if v3AttachCalls.Load() != 0 {
				t.Fatalf("INV-3 violation (%s): JSM overflow attachment fell back to /rest/api/3/issue/.../attachments (%d calls)", tc.name, v3AttachCalls.Load())
			}
		})
	}
}

func TestJiraComment201UnreadableBodyIsRetryableAndNonNumericIDOmitsFocusedParam(t *testing.T) {
	t.Run("unreadable_or_truncated_201_body_is_retryable", func(t *testing.T) {
		for _, isJSM := range []bool{true, false} {
			mode := "std"
			issueKey := "OPS-55"
			params := map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"}
			if isJSM {
				mode = "jsm"
				issueKey = "ITHELP-55"
				params = map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"}
			}
			for _, tc := range []struct {
				name string
				resp func() *http.Response
			}{
				{
					name: "io_read_error",
					resp: func() *http.Response {
						return &http.Response{
							StatusCode: http.StatusCreated,
							Header:     make(http.Header),
							Body:       &errReadCloser{err: errors.New("connection reset mid-201")},
						}
					},
				},
				{
					name: "truncated_malformed_json",
					resp: func() *http.Response {
						return makeHTTPResp(http.StatusCreated, []byte(`{"id":`), nil)
					},
				},
			} {
				t.Run(mode+"_"+tc.name, func(t *testing.T) {
					p := NewJiraProvider()
					cfg, sec := makeJiraTestConfig(t, "cmt-201.atlassian.net", "https://cmt-201.atlassian.net/rest/api/3", nil)
					client := NewSafeHTTPClient(SafeClientConfig{
						Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
							if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issue/OPS-55") {
								return makeHTTPResp(http.StatusOK, []byte(`{"fields":{"project":{"projectTypeKey":"software"}}}`), nil), nil
							}
							return tc.resp(), nil
						}),
					})
					dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
						Email:      sampleEmailContext(),
						Node:       NodeConfig{NodeID: "n_201", Params: params},
						ThreadLink: &ThreadLinkContext{Origin: "https://cmt-201.atlassian.net", IssueKey: issueKey, IsJSM: isJSM},
					}, 0)
					if err == nil {
						t.Fatalf("expected error on unreadable/truncated 201 (%s/%s)", mode, tc.name)
					}
					if dr.Permanent {
						t.Fatalf("unreadable/truncated 201 comment response (%s/%s) must be retryable (Permanent=false) so retry deduplicates via mailchute-ref, got %+v", mode, tc.name, dr)
					}
				})
			}
		}
	})

	t.Run("valid_201_with_non_numeric_or_empty_id_omits_focusedCommentId", func(t *testing.T) {
		for _, isJSM := range []bool{true, false} {
			mode := "std"
			issueKey := "OPS-56"
			params := map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"}
			if isJSM {
				mode = "jsm"
				issueKey = "ITHELP-56"
				params = map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1"}
			}
			for _, badID := range []string{"abc", "", "123?evil=1"} {
				t.Run(mode+"_id_"+badID, func(t *testing.T) {
					p := NewJiraProvider()
					cfg, sec := makeJiraTestConfig(t, "cmt-id.atlassian.net", "https://cmt-id.atlassian.net/rest/api/3", nil)
					respBytes, _ := json.Marshal(map[string]string{"id": badID})
					client := NewSafeHTTPClient(SafeClientConfig{
						Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
							if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issue/OPS-56") {
								return makeHTTPResp(http.StatusOK, []byte(`{"fields":{"project":{"projectTypeKey":"software"}}}`), nil), nil
							}
							return makeHTTPResp(http.StatusCreated, respBytes, nil), nil
						}),
					})
					dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
						Email:      sampleEmailContext(),
						Node:       NodeConfig{NodeID: "n_id", Params: params},
						ThreadLink: &ThreadLinkContext{Origin: "https://cmt-id.atlassian.net", IssueKey: issueKey, IsJSM: isJSM},
					}, 0)
					if err != nil {
						t.Fatalf("Deliver(%s, id=%q): %v", mode, badID, err)
					}
					wantURL := "https://cmt-id.atlassian.net/browse/" + issueKey
					if dr.ExternalURL != wantURL {
						t.Fatalf("ExternalURL = %q, want %q (must omit ?focusedCommentId= for non-numeric id %q)", dr.ExternalURL, wantURL, badID)
					}
				})
			}
		}
	})
}

func TestJSMDeliverOmitsDescriptionWhenOmitSetContainsDescriptionEvenWithIncludeBodyTrue(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "omit-desc-body.atlassian.net", "https://omit-desc-body.atlassian.net/rest/api/3", nil)

	var postBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				postBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-942"}`), nil), nil
			}
			return makeHTTPResp(http.StatusNoContent, nil, nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Body = "Full email body that must not re-introduce an omitted description field."

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID:          "n_omit_desc",
			MessageTemplate: "{{body_preview}}",
			IncludeBody:     true,
			Params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "30",
				"jsm_fields":      `{"omit":["description"],"fields":[{"id":"customfield_10217","kind":"option","value":"10401"}]}`,
			},
		},
		AllowBody: true,
	}, 0)
	if err != nil {
		t.Fatalf("Deliver(omit description + IncludeBody=true): %v (dr=%+v)", err, dr)
	}
	var doc struct {
		RequestFieldValues map[string]any `json:"requestFieldValues"`
	}
	if err := json.Unmarshal(postBody, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, hasDesc := doc.RequestFieldValues["description"]; hasDesc {
		t.Fatalf("description must be omitted when omitSet[\"description\"] is true even with IncludeBody=true && AllowBody=true: %s", postBody)
	}
}

func TestJSMCommentDedupForwardPaginationCapsAtTenPages500Comments(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "cap-pages.atlassian.net", "https://cap-pages.atlassian.net/rest/api/3", nil)

	var seenStarts []string
	var postCalls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/ITHELP-90/comment":
				return makeHTTPResp(http.StatusForbidden, []byte(`{"errorMessages":["no v3 scope"]}`), nil), nil
			case r.Method == http.MethodGet && r.URL.Path == "/rest/servicedeskapi/request/ITHELP-90/comment":
				q := r.URL.Query()
				if q.Get("limit") != "50" {
					t.Errorf("limit = %q, want 50", q.Get("limit"))
				}
				start := q.Get("start")
				seenStarts = append(seenStarts, start)
				if len(seenStarts) > 12 {
					return nil, errors.New("pagination loop exceeded safety cap")
				}
				startInt, _ := strconv.Atoi(start)
				vals := make([]map[string]any, 50)
				for i := range vals {
					vals[i] = map[string]any{"id": strconv.Itoa(startInt + i + 1), "body": "unrelated comment"}
				}
				b, _ := json.Marshal(map[string]any{
					"size": 50, "start": startInt, "limit": 50, "isLastPage": false, "values": vals,
				})
				return makeHTTPResp(http.StatusOK, b, nil), nil
			case r.Method == http.MethodPost && r.URL.Path == "/rest/servicedeskapi/request/ITHELP-90/comment":
				postCalls.Add(1)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"99901"}`), nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: sampleEmailContext(),
		Node: NodeConfig{
			NodeID: "n_cap_pages",
			Params: map[string]string{
				"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "1", "thread_comments": "1",
			},
		},
		ThreadLink: &ThreadLinkContext{Origin: "https://cap-pages.atlassian.net", IssueKey: "ITHELP-90", IsJSM: true},
	}, 1)
	if err != nil {
		t.Fatalf("Deliver(10-page cap): %v (dr=%+v)", err, dr)
	}
	wantStarts := "0,50,100,150,200,250,300,350,400,450"
	if got := strings.Join(seenStarts, ","); got != wantStarts {
		t.Fatalf("JSM forward pagination starts = %q (pages=%d), want %q (10 pages / 500 comments cap)", got, len(seenStarts), wantStarts)
	}
	if postCalls.Load() != 1 {
		t.Fatalf("expected 1 POST comment after 10-page dedup miss, got %d", postCalls.Load())
	}
}

func TestJiraCommentMovedSoftwareToJSMUsesCanonicalIssueKey(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "moved-canon.atlassian.net", "https://moved-canon.atlassian.net/rest/api/3", nil)

	var canonicalPostCalls, forbiddenPostCalls atomic.Int32
	var jsmCommentBody []byte
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/DEV-42" && r.URL.Query().Get("fields") == "project":
				return makeHTTPResp(http.StatusOK, []byte(`{"key":"ITTEST-99","fields":{"project":{"projectTypeKey":"service_desk"}}}`), nil), nil
			case r.Method == http.MethodPost && r.URL.Path == "/rest/servicedeskapi/request/ITTEST-99/comment":
				canonicalPostCalls.Add(1)
				jsmCommentBody, _ = io.ReadAll(r.Body)
				return makeHTTPResp(http.StatusCreated, []byte(`{"id":"77701"}`), nil), nil
			case r.Method == http.MethodPost:
				forbiddenPostCalls.Add(1)
				t.Errorf("unexpected POST to non-canonical or wrong endpoint: %s", r.URL.Path)
				return makeHTTPResp(http.StatusInternalServerError, nil, nil), nil
			default:
				return makeHTTPResp(http.StatusNotFound, nil, nil), nil
			}
		}),
	})

	em := sampleEmailContext()
	em.ConversationID = "conv-moved-canon-1"
	em.InternetMessageID = "<moved-canon-reply@example.com>"
	em.UniqueBody = "Follow-up reply after DEV-42 moved to ITTEST-99"
	dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
		Email: em,
		Node: NodeConfig{
			NodeID:      "n_moved_canon",
			IncludeBody: true,
			Params:      map[string]string{"project_key": "DEV", "issue_type": "Task", "thread_comments": "1"},
		},
		AllowBody:  true,
		ThreadLink: &ThreadLinkContext{Origin: "https://moved-canon.atlassian.net", IssueKey: "DEV-42", IsJSM: false},
	}, 0)
	if err != nil {
		t.Fatalf("Deliver(moved Software->JSM canonical key): %v", err)
	}
	if canonicalPostCalls.Load() != 1 || forbiddenPostCalls.Load() != 0 {
		t.Fatalf("POST counts: canonical(ITTEST-99)=%d forbidden=%d, want 1 / 0", canonicalPostCalls.Load(), forbiddenPostCalls.Load())
	}
	var reqDoc map[string]any
	if err := json.Unmarshal(jsmCommentBody, &reqDoc); err != nil {
		t.Fatalf("unmarshal JSM comment body: %v", err)
	}
	if pub, ok := reqDoc["public"]; !ok || pub != false {
		t.Fatalf("moved Software->JSM comment must set public:false, got %s", jsmCommentBody)
	}
	if dr.TargetIssueKey != "ITTEST-99" {
		t.Fatalf("TargetIssueKey = %q, want %q", dr.TargetIssueKey, "ITTEST-99")
	}
	wantURL := "https://moved-canon.atlassian.net/browse/ITTEST-99?focusedCommentId=77701"
	if dr.ExternalURL != wantURL {
		t.Fatalf("ExternalURL = %q, want %q", dr.ExternalURL, wantURL)
	}
	if dr.ThreadLinkUpsert == nil || dr.ThreadLinkUpsert.IssueKey != "ITTEST-99" || !dr.ThreadLinkUpsert.IsJSM {
		t.Fatalf("ThreadLinkUpsert = %+v, want IssueKey=ITTEST-99 and IsJSM=true", dr.ThreadLinkUpsert)
	}
}

func TestJiraDescriptionAndCommentHeadersFlattenEmbeddedNewlines(t *testing.T) {
	t.Run("description_header_flattens_from_name_newlines", func(t *testing.T) {
		em := sampleEmailContext()
		em.IncludeBody = true
		em.FromName = "Alice\r\nSubject: Spoofed\nLink: https://evil.example"
		em.Body = "Real email body."

		got := BuildJiraDescription(em, NodeConfig{MessageTemplate: "{{body_preview}}", IncludeBody: true})
		parts := strings.SplitN(got, "\n\n", 2)
		if len(parts) != 2 {
			t.Fatalf("expected header + body separated by blank line, got %q", got)
		}
		headerLines := strings.Split(parts[0], "\n")
		if len(headerLines) != 3 {
			t.Fatalf("expected exactly 3 header lines (From/Date/Link) with no injected lines, got %d: %q", len(headerLines), headerLines)
		}
		if strings.ContainsRune(parts[0], '\r') {
			t.Fatalf("description header retained CR: %q", parts[0])
		}
		if !strings.HasPrefix(headerLines[0], "From: ") || !strings.Contains(headerLines[0], "Alice") || !strings.Contains(headerLines[0], em.From) {
			t.Fatalf("unexpected From header line: %q", headerLines[0])
		}
		if !strings.HasPrefix(headerLines[1], "Date: ") || headerLines[2] != "Link: "+em.WebLink {
			t.Fatalf("unexpected Date/Link lines: %q", headerLines)
		}
	})

	t.Run("comment_headers_flatten_from_name_and_subject_newlines", func(t *testing.T) {
		em := sampleEmailContext()
		em.FromName = "Alice\r\nh1. FakeHeading\nLink: https://evil.example"
		em.Subject = "Ticket\r\nFrom: attacker@evil.example\n*# spoofed"

		for _, escapeWiki := range []bool{true, false} {
			mode := "adf"
			if escapeWiki {
				mode = "wiki"
			}
			t.Run(mode, func(t *testing.T) {
				hdr := buildCommentHeaderLines(em, escapeWiki)
				if strings.ContainsRune(hdr, '\r') {
					t.Fatalf("comment header (%s) retained CR: %q", mode, hdr)
				}
				lines := strings.Split(hdr, "\n")
				if len(lines) != 5 {
					t.Fatalf("comment header (%s) expected exactly 5 lines (provenance/From/Date/Subject/Link), got %d: %q", mode, len(lines), lines)
				}
				if lines[0] != jiraCommentProvenance {
					t.Fatalf("line 0 = %q, want %q", lines[0], jiraCommentProvenance)
				}
				if !strings.HasPrefix(lines[1], "From: ") || !strings.Contains(lines[1], "Alice") || !strings.Contains(lines[1], em.From) {
					t.Fatalf("line 1 (From) = %q", lines[1])
				}
				if !strings.HasPrefix(lines[2], "Date: ") {
					t.Fatalf("line 2 (Date) = %q", lines[2])
				}
				if !strings.HasPrefix(lines[3], "Subject: ") || !strings.Contains(lines[3], "Ticket") {
					t.Fatalf("line 3 (Subject) = %q", lines[3])
				}
				if lines[4] != "Link: "+em.WebLink {
					t.Fatalf("line 4 (Link) = %q, want %q", lines[4], "Link: "+em.WebLink)
				}
			})
		}
	})
}

func TestBuildADFDocEmptyReturnsValidNonEmptyParagraphContent(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"empty_string", ""},
		{"whitespace_only", "   \t\r\n  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := buildADFDoc(tc.in)
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("marshal ADF: %v", err)
			}
			var parsed map[string]any
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatalf("unmarshal ADF: %v", err)
			}
			if parsed["type"] != "doc" || parsed["version"] != float64(1) {
				t.Fatalf("unexpected ADF root: %s", raw)
			}
			content, ok := parsed["content"].([]any)
			if !ok || len(content) != 1 {
				t.Fatalf("buildADFDoc(%q) content = %v (raw=%s), want 1 empty paragraph", tc.in, parsed["content"], raw)
			}
			para, ok := content[0].(map[string]any)
			if !ok || para["type"] != "paragraph" {
				t.Fatalf("buildADFDoc(%q) content[0] = %#v, want paragraph", tc.in, content[0])
			}
			paraContent, ok := para["content"].([]any)
			if !ok || len(paraContent) != 0 {
				t.Fatalf("buildADFDoc(%q) paragraph content = %#v (raw=%s), want []", tc.in, para["content"], raw)
			}
			assertNoEmptyADFTextNodes(t, parsed)
		})
	}
}

func TestJSMDeliverTruncatedTextAreaAppendsNoticeAndSignalsOverflow(t *testing.T) {
	t.Run("omitted_description_textarea_with_body", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "ta-ovf.atlassian.net", "https://ta-ovf.atlassian.net/rest/api/3", nil)

		var calls atomic.Int32
		var postBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					calls.Add(1)
					postBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-951"}`), nil), nil
				}
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			}),
		})

		const tailMarker = "TA_OVERFLOW_TAIL_40500"
		line := "Custom textarea body line with content.\n"
		body := strings.Repeat(line, (40500-len(tailMarker))/len(line))
		body += strings.Repeat("X", 40500-len(body)-len(tailMarker)) + tailMarker
		if len(body) != 40500 {
			t.Fatalf("test setup body len = %d, want 40500", len(body))
		}

		em := sampleEmailContext()
		em.Body = body

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:      "n_ta_ovf",
				IncludeBody: true,
				Params: map[string]string{
					"project_key":     "ITHELP",
					"service_desk_id": "2",
					"request_type_id": "30",
					"jsm_fields":      `{"omit":["description"],"fields":[{"id":"customfield_10302","kind":"textarea","value":"{{body}}"}]}`,
				},
			},
			AllowBody: true,
		}, 0)
		if err != nil || dr.Permanent {
			t.Fatalf("Deliver(omit description + 40.5KiB textarea {{body}}) = (dr=%+v, err=%v), want success", dr, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("POST /request calls = %d, want 1", calls.Load())
		}
		if len(postBody) > 28<<10 {
			t.Fatalf("POST /request payload len = %d, want <= %d", len(postBody), 28<<10)
		}

		var doc struct {
			RequestFieldValues map[string]any `json:"requestFieldValues"`
		}
		if err := json.Unmarshal(postBody, &doc); err != nil {
			t.Fatalf("unmarshal POST /request: %v", err)
		}
		if _, hasDesc := doc.RequestFieldValues["description"]; hasDesc {
			t.Fatalf("description must stay omitted when in jsm_fields.omit: %s", postBody)
		}
		assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["customfield_10302"])

		taText := strings.TrimSpace(collectADFText(doc.RequestFieldValues["customfield_10302"]))
		lastLine := taText
		if idx := strings.LastIndex(taText, "\n"); idx >= 0 {
			lastLine = strings.TrimSpace(taText[idx+1:])
		}
		if !strings.Contains(lastLine, "truncated to fit Jira payload limit") {
			t.Fatalf("customfield_10302 ADF text must end with visible truncation notice containing %q, got last line %q",
				"truncated to fit Jira payload limit", lastLine)
		}
		if len(dr.OverflowBody) == 0 {
			t.Fatal("expected non-empty dr.OverflowBody when textarea containing {{body}} was truncated")
		}
		if !bytes.Contains(dr.OverflowBody, []byte(body)) {
			t.Fatalf("dr.OverflowBody (len=%d) must contain full untruncated email body (len=%d)", len(dr.OverflowBody), len(body))
		}
		if !dr.OverflowIsJSM || dr.OverflowServiceDeskID != "2" {
			t.Fatalf("OverflowIsJSM=%v OverflowServiceDeskID=%q, want true / \"2\"", dr.OverflowIsJSM, dr.OverflowServiceDeskID)
		}
	})

	t.Run("description_present_and_textarea_truncated_without_include_body", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "ta-static.atlassian.net", "https://ta-static.atlassian.net/rest/api/3", nil)

		var calls atomic.Int32
		var postBody []byte
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					calls.Add(1)
					postBody, _ = io.ReadAll(r.Body)
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-952"}`), nil), nil
				}
				return makeHTTPResp(http.StatusNoContent, nil, nil), nil
			}),
		})

		previewChunk := "Custom textarea preview filler text segment."
		preview := strings.Repeat(previewChunk+" ", 12) + "END"
		if len(preview) < 540 {
			t.Fatalf("test setup preview len = %d, want >= 540", len(preview))
		}
		taTemplate := strings.Repeat("{{body_preview}}\n", 70)
		jsmFieldsRaw, err := json.Marshal(map[string]any{
			"fields": []map[string]string{
				{"id": "customfield_10302", "kind": "textarea", "value": taTemplate},
			},
		})
		if err != nil {
			t.Fatalf("marshal jsm_fields: %v", err)
		}
		if len(jsmFieldsRaw) > 4096 {
			t.Fatalf("test setup jsm_fields len = %d, want <= 4096", len(jsmFieldsRaw))
		}

		em := sampleEmailContext()
		em.BodyPreview = preview
		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_ta_static",
				MessageTemplate: "Short summary description.",
				IncludeBody:     false,
				Params: map[string]string{
					"project_key":     "ITHELP",
					"service_desk_id": "2",
					"request_type_id": "30",
					"jsm_fields":      string(jsmFieldsRaw),
				},
			},
			AllowBody: false,
		}, 0)
		if err != nil || dr.Permanent {
			t.Fatalf("Deliver(description + oversized textarea without include_body) = (dr=%+v, err=%v), want success", dr, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("POST /request calls = %d, want 1", calls.Load())
		}
		if len(postBody) > 28<<10 {
			t.Fatalf("POST /request payload len = %d, want <= %d", len(postBody), 28<<10)
		}

		var doc struct {
			RequestFieldValues map[string]any `json:"requestFieldValues"`
		}
		if err := json.Unmarshal(postBody, &doc); err != nil {
			t.Fatalf("unmarshal POST /request: %v", err)
		}
		if _, hasDesc := doc.RequestFieldValues["description"]; !hasDesc {
			t.Fatal("expected description to remain present")
		}
		assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["description"])
		assertNoEmptyADFTextNodes(t, doc.RequestFieldValues["customfield_10302"])

		taText := strings.TrimSpace(collectADFText(doc.RequestFieldValues["customfield_10302"]))
		lastLine := taText
		if idx := strings.LastIndex(taText, "\n"); idx >= 0 {
			lastLine = strings.TrimSpace(taText[idx+1:])
		}
		if !strings.Contains(lastLine, "Field truncated to fit Jira payload limit") {
			t.Fatalf("customfield_10302 ADF text must end with %q, got last line %q",
				"Field truncated to fit Jira payload limit", lastLine)
		}
		if strings.Contains(strings.ToLower(lastLine), "attach") {
			t.Fatalf("static textarea truncation notice must NOT promise an attachment, got %q", lastLine)
		}
		if len(dr.OverflowBody) != 0 {
			t.Fatalf("expected empty dr.OverflowBody when IncludeBody=false / AllowBody=false, got len=%d", len(dr.OverflowBody))
		}
	})
}

func TestJiraAndJSMCreateRetryDedupRecoveryPopulatesOverflowBodyWhenTruncated(t *testing.T) {
	makeLargeBody := func(t *testing.T, marker string) string {
		t.Helper()
		line := "Oversized email body paragraph for retry recovery.\n"
		body := strings.Repeat(line, (40500-len(marker))/len(line))
		body += strings.Repeat("Z", 40500-len(body)-len(marker)) + marker
		if len(body) != 40500 {
			t.Fatalf("large body len = %d, want 40500", len(body))
		}
		return body
	}

	t.Run("standard_jira_retry_recovery_truncated", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "retry-ovf-std.atlassian.net", "https://retry-ovf-std.atlassian.net/rest/api/3", nil)

		var searchCalls, createCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(r.URL.Path, "/createmeta/"):
					if strings.HasSuffix(r.URL.Path, "/issuetypes") {
						return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
					}
					return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/search/jql"):
					searchCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"77","key":"OPS-77"}]}`), nil), nil
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rest/api/3/issue"):
					createCalls.Add(1)
					return makeHTTPResp(http.StatusCreated, []byte(`{"id":"999","key":"OPS-999"}`), nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		const marker = "STD_RETRY_OVERFLOW_TAIL_40500"
		em := sampleEmailContext()
		em.ConversationID = "conv-retry-ovf-std"
		em.InternetMessageID = "<retry-ovf-std@example.com>"
		em.Body = makeLargeBody(t, marker)

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_retry_std",
				MessageTemplate: "{{body_preview}}",
				IncludeBody:     true,
				Params: map[string]string{
					"project_key":     "OPS",
					"issue_type":      "Task",
					"thread_comments": "1",
				},
			},
			AllowBody: true,
		}, 1)
		if err != nil || dr.Permanent {
			t.Fatalf("Deliver(standard retry dedup truncated) = (dr=%+v, err=%v), want success", dr, err)
		}
		if searchCalls.Load() != 1 || createCalls.Load() != 0 {
			t.Fatalf("HTTP calls: search=%d create=%d, want 1 / 0", searchCalls.Load(), createCalls.Load())
		}
		if dr.TargetIssueKey != "OPS-77" {
			t.Fatalf("TargetIssueKey = %q, want OPS-77", dr.TargetIssueKey)
		}
		if dr.ThreadLinkUpsert == nil || dr.ThreadLinkUpsert.IssueKey != "OPS-77" || dr.ThreadLinkUpsert.IsJSM {
			t.Fatalf("ThreadLinkUpsert = %+v, want non-nil for OPS-77 (IsJSM=false)", dr.ThreadLinkUpsert)
		}
		if len(dr.OverflowBody) == 0 || !bytes.Contains(dr.OverflowBody, []byte(marker)) {
			t.Fatalf("expected non-empty OverflowBody containing %q, got len=%d", marker, len(dr.OverflowBody))
		}
		if dr.OverflowIsJSM {
			t.Fatal("Standard Jira retry recovery must set OverflowIsJSM=false")
		}
	})

	t.Run("jsm_retry_recovery_truncated", func(t *testing.T) {
		p := NewJiraProvider()
		cfg, sec := makeJiraTestConfig(t, "retry-ovf-jsm.atlassian.net", "https://retry-ovf-jsm.atlassian.net/rest/api/3", nil)

		var searchCalls, createCalls atomic.Int32
		client := NewSafeHTTPClient(SafeClientConfig{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/search/jql"):
					searchCalls.Add(1)
					return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"77","key":"ITHELP-77"}]}`), nil), nil
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rest/servicedeskapi/request"):
					createCalls.Add(1)
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-999"}`), nil), nil
				case r.Method == http.MethodPut:
					return makeHTTPResp(http.StatusNoContent, nil, nil), nil
				default:
					return makeHTTPResp(http.StatusNotFound, nil, nil), nil
				}
			}),
		})

		const marker = "JSM_RETRY_OVERFLOW_TAIL_40500"
		em := sampleEmailContext()
		em.ConversationID = "conv-retry-ovf-jsm"
		em.InternetMessageID = "<retry-ovf-jsm@example.com>"
		em.Body = makeLargeBody(t, marker)

		dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
			Email: em,
			Node: NodeConfig{
				NodeID:          "n_retry_jsm",
				MessageTemplate: "{{body_preview}}",
				IncludeBody:     true,
				Params: map[string]string{
					"project_key":     "ITHELP",
					"service_desk_id": "2",
					"request_type_id": "30",
					"thread_comments": "1",
				},
			},
			AllowBody: true,
		}, 1)
		if err != nil || dr.Permanent {
			t.Fatalf("Deliver(JSM retry dedup truncated) = (dr=%+v, err=%v), want success", dr, err)
		}
		if searchCalls.Load() != 1 || createCalls.Load() != 0 {
			t.Fatalf("HTTP calls: search=%d create=%d, want 1 / 0", searchCalls.Load(), createCalls.Load())
		}
		if dr.TargetIssueKey != "ITHELP-77" {
			t.Fatalf("TargetIssueKey = %q, want ITHELP-77", dr.TargetIssueKey)
		}
		if dr.ThreadLinkUpsert == nil || dr.ThreadLinkUpsert.IssueKey != "ITHELP-77" || !dr.ThreadLinkUpsert.IsJSM {
			t.Fatalf("ThreadLinkUpsert = %+v, want non-nil for ITHELP-77 (IsJSM=true)", dr.ThreadLinkUpsert)
		}
		if len(dr.OverflowBody) == 0 || !bytes.Contains(dr.OverflowBody, []byte(marker)) {
			t.Fatalf("expected non-empty OverflowBody containing %q, got len=%d", marker, len(dr.OverflowBody))
		}
		if !dr.OverflowIsJSM || dr.OverflowServiceDeskID != "2" {
			t.Fatalf("OverflowIsJSM=%v OverflowServiceDeskID=%q, want true / \"2\"", dr.OverflowIsJSM, dr.OverflowServiceDeskID)
		}
	})

	t.Run("retry_recovery_short_body_has_no_overflow", func(t *testing.T) {
		for _, isJSM := range []bool{false, true} {
			mode := "standard"
			issueKey := "OPS-78"
			params := map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"}
			if isJSM {
				mode = "jsm"
				issueKey = "ITHELP-78"
				params = map[string]string{"project_key": "ITHELP", "service_desk_id": "2", "request_type_id": "30", "thread_comments": "1"}
			}
			t.Run(mode, func(t *testing.T) {
				p := NewJiraProvider()
				cfg, sec := makeJiraTestConfig(t, "retry-short.atlassian.net", "https://retry-short.atlassian.net/rest/api/3", nil)

				var createCalls atomic.Int32
				client := NewSafeHTTPClient(SafeClientConfig{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						switch {
						case strings.Contains(r.URL.Path, "/createmeta/"):
							if strings.HasSuffix(r.URL.Path, "/issuetypes") {
								return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"id":"10001","name":"Task"}]}`), nil), nil
							}
							return makeHTTPResp(http.StatusOK, []byte(`{"isLast":true,"values":[{"fieldId":"labels","key":"labels"}]}`), nil), nil
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/search/jql"):
							return makeHTTPResp(http.StatusOK, []byte(`{"issues":[{"id":"78","key":"`+issueKey+`"}]}`), nil), nil
						case r.Method == http.MethodPost:
							createCalls.Add(1)
							return makeHTTPResp(http.StatusCreated, []byte(`{"id":"999","key":"BAD-999"}`), nil), nil
						case r.Method == http.MethodPut:
							return makeHTTPResp(http.StatusNoContent, nil, nil), nil
						default:
							return makeHTTPResp(http.StatusNotFound, nil, nil), nil
						}
					}),
				})

				em := sampleEmailContext()
				em.ConversationID = "conv-retry-short-" + mode
				em.InternetMessageID = "<retry-short-" + mode + "@example.com>"
				em.Body = "Short email body well below 28 KiB."

				dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
					Email: em,
					Node: NodeConfig{
						NodeID:          "n_retry_short",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params:          params,
					},
					AllowBody: true,
				}, 1)
				if err != nil || dr.Permanent {
					t.Fatalf("Deliver(%s retry short) = (dr=%+v, err=%v), want success", mode, dr, err)
				}
				if createCalls.Load() != 0 {
					t.Fatalf("expected 0 create POST calls on retry recovery, got %d", createCalls.Load())
				}
				if dr.TargetIssueKey != issueKey || dr.ThreadLinkUpsert == nil {
					t.Fatalf("got TargetIssueKey=%q ThreadLinkUpsert=%+v, want %q / non-nil", dr.TargetIssueKey, dr.ThreadLinkUpsert, issueKey)
				}
				if len(dr.OverflowBody) != 0 {
					t.Fatalf("expected empty OverflowBody for short body on %s retry recovery, got len=%d", mode, len(dr.OverflowBody))
				}
			})
		}
	})
}
