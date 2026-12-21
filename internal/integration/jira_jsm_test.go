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

func TestJSMDeliverIrreduciblePayloadOver28KiBFailsPermanentlyZeroHTTPCalls(t *testing.T) {
	p := NewJiraProvider()
	cfg, sec := makeJiraTestConfig(t, "irred-cap.atlassian.net", "https://irred-cap.atlassian.net/rest/api/3", nil)

	var calls atomic.Int32
	client := NewSafeHTTPClient(SafeClientConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-502"}`), nil), nil
		}),
	})

	em := sampleEmailContext()
	em.Body = strings.Repeat("Irreducible custom textarea line.\n", 1500)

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
	if err == nil || !dr.Permanent {
		t.Fatalf("Deliver(irreducible >28KiB) = (dr=%+v, err=%v), want Permanent error", dr, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("irreducible oversized JSM payload made %d HTTP calls, want 0", calls.Load())
	}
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

func TestJSMDeliverTextAreaRepeatedBodyTemplateFastFailsOver28KiBZeroHTTPCalls(t *testing.T) {
	for _, tc := range []struct {
		name      string
		jsmFields string
	}{
		{
			name:      "with_description_present",
			jsmFields: `{"fields":[{"id":"customfield_10302","kind":"textarea","value":"` + strings.Repeat("{{body}}", 8) + `"}]}`,
		},
		{
			name:      "with_description_omitted",
			jsmFields: `{"omit":["description"],"fields":[{"id":"customfield_10302","kind":"textarea","value":"` + strings.Repeat("{{body}}", 8) + `"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewJiraProvider()
			cfg, sec := makeJiraTestConfig(t, "fastfail-ta.atlassian.net", "https://fastfail-ta.atlassian.net/rest/api/3", nil)

			var calls atomic.Int32
			client := NewSafeHTTPClient(SafeClientConfig{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return makeHTTPResp(http.StatusCreated, []byte(`{"issueKey":"ITHELP-940"}`), nil), nil
				}),
			})

			em := sampleEmailContext()
			em.Body = strings.Repeat("B", 4000)

			dr, err := p.Deliver(context.Background(), client, cfg, sec, DeliveryPayload{
				Email: em,
				Node: NodeConfig{
					NodeID:          "n_ta_fastfail",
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
			if err == nil || !dr.Permanent || dr.ConnErrorClass != ConnErrNone {
				t.Fatalf("Deliver(repeated {{body}} textarea >28KiB) = (dr=%+v, err=%v), want Permanent ConnErrNone", dr, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("oversized textarea template expansion made %d HTTP calls, want 0", calls.Load())
			}
		})
	}
}

func TestBuildADFDocNormalizesBareCarriageReturns(t *testing.T) {
	doc := buildADFDoc("Line 1\rLine 2\r\nLine 3\r\rLine 4")
	wantLines := []string{"Line 1", "Line 2", "Line 3", "Line 4"}
	if len(doc.Content) != len(wantLines) {
		t.Fatalf("buildADFDoc paragraph count = %d (%+v), want %d", len(doc.Content), doc.Content, len(wantLines))
	}
	for i, want := range wantLines {
		if len(doc.Content[i].Content) != 1 {
			t.Fatalf("paragraph[%d] text nodes = %d, want 1", i, len(doc.Content[i].Content))
		}
		got := doc.Content[i].Content[0].Text
		if got != want {
			t.Fatalf("paragraph[%d].Text = %q, want %q", i, got, want)
		}
		if strings.ContainsRune(got, '\r') {
			t.Fatalf("paragraph[%d].Text retained bare CR: %q", i, got)
		}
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
