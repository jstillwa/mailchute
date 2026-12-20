package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	jiraSiteSuffix     = ".atlassian.net"
	jiraMaxSummaryRune = 255
	jiraMaxPayloadSize = 28 << 10
	jiraMaxIssueType   = 64
	jiraProbeTimeout   = 3 * time.Second
)

var (
	jiraLabelRe      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	jiraProjectKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,9}$`)
	jiraIssueKeyRe   = regexp.MustCompile(`^[A-Z][A-Z0-9_]+-[0-9]+$`)
	jiraUUIDRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	jiraScopedBaseRe = regexp.MustCompile(`^https://api\.atlassian\.com/ex/jira/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}/rest/api/3$`)
)

type jiraConfig struct {
	SiteHost        string `json:"site_host"`
	Origin          string `json:"origin"`
	APIBaseURL      string `json:"api_base_url,omitempty"`
	BrowseBaseURL   string `json:"browse_base_url,omitempty"`
	LabelsSupported *bool  `json:"labels_supported,omitempty"`
}

type jiraSecrets struct {
	Email    string `json:"email"`
	APIToken string `json:"api_token"`
}

type jiraProvider struct{}

// NewJiraProvider returns a Provider for Jira Cloud (scoped and classic REST v3 APIs).
func NewJiraProvider() Provider {
	return &jiraProvider{}
}

func (p *jiraProvider) ID() string                     { return "jira" }
func (p *jiraProvider) DisplayName() string            { return "Jira Cloud" }
func (p *jiraProvider) MinRetryBackoff() time.Duration { return jiraMinRetryBackoff }

func validateJiraAPIBaseURL(apiBase, browseBase string) error {
	if apiBase == browseBase+"/rest/api/3" || jiraScopedBaseRe.MatchString(apiBase) {
		return nil
	}
	return ErrInvalidConfig
}

func normalizeJiraSiteHost(raw string) (string, error) {
	h := normalizeHost(raw)
	if h == "" || strings.Contains(h, ":") || strings.Contains(h, "/") || strings.Contains(h, "@") {
		return "", ErrInvalidConfig
	}
	if !strings.HasSuffix(h, jiraSiteSuffix) {
		return "", ErrInvalidConfig
	}
	label := strings.TrimSuffix(h, jiraSiteSuffix)
	if !jiraLabelRe.MatchString(label) {
		return "", ErrInvalidConfig
	}
	return h, nil
}

func validateJiraEmail(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, ":") || strings.ContainsAny(s, " \t\r\n") {
		return "", ErrInvalidConfig
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s || !strings.Contains(s, "@") {
		return "", ErrInvalidConfig
	}
	return s, nil
}

func (p *jiraProvider) ValidateConnection(in ConnectionInput) (ValidatedConnection, error) {
	if err := validateConnectionName(in.Name); err != nil {
		return ValidatedConnection{}, err
	}
	var prevCfg jiraConfig
	var prevSec jiraSecrets
	isUpdate := len(in.ExistingConfigJSON) > 0 || len(in.ExistingSecretsJSON) > 0
	if isUpdate {
		if len(in.ExistingConfigJSON) > 0 {
			if err := json.Unmarshal(in.ExistingConfigJSON, &prevCfg); err != nil {
				return ValidatedConnection{}, ErrInvalidConfig
			}
		}
		if len(in.ExistingSecretsJSON) > 0 {
			if err := json.Unmarshal(in.ExistingSecretsJSON, &prevSec); err != nil {
				return ValidatedConnection{}, ErrInvalidConfig
			}
		}
	}

	rawHost := in.SiteHost
	if strings.TrimSpace(rawHost) == "" && isUpdate {
		rawHost = prevCfg.SiteHost
	}
	siteHost, err := normalizeJiraSiteHost(rawHost)
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}

	rawEmail := in.Email
	if strings.TrimSpace(rawEmail) == "" && isUpdate {
		rawEmail = prevSec.Email
	}
	email, err := validateJiraEmail(rawEmail)
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}

	hostChanged := isUpdate && siteHost != prevCfg.SiteHost
	rawToken := strings.TrimSpace(in.APIToken.Reveal())
	tokenChanged := isUpdate && rawToken != "" && rawToken != prevSec.APIToken
	token := rawToken
	if hostChanged {
		if token == "" {
			return ValidatedConnection{}, ErrFreshCredentialRequired
		}
	} else if token == "" {
		if isUpdate && prevSec.APIToken != "" {
			token = prevSec.APIToken
		} else {
			return ValidatedConnection{}, ErrInvalidConfig
		}
	}

	origin := "https://" + siteHost
	cfg := jiraConfig{
		SiteHost:      siteHost,
		Origin:        origin,
		BrowseBaseURL: origin,
	}
	if !hostChanged && prevCfg.APIBaseURL != "" && validateJiraAPIBaseURL(prevCfg.APIBaseURL, origin) == nil {
		cfg.APIBaseURL = prevCfg.APIBaseURL
		if !tokenChanged {
			cfg.LabelsSupported = prevCfg.LabelsSupported
		}
	}

	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	secBytes, err := json.Marshal(jiraSecrets{Email: email, APIToken: token})
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	return ValidatedConnection{
		Origin:      origin,
		ConfigJSON:  cfgBytes,
		SecretsJSON: secBytes,
	}, nil
}

func (p *jiraProvider) ValidateNodeParams(params map[string]string) error {
	projectKey := strings.TrimSpace(params["project_key"])
	issueType := strings.TrimSpace(params["issue_type"])
	if !jiraProjectKeyRe.MatchString(projectKey) {
		return ErrInvalidNodeParams
	}
	if issueType == "" || len([]rune(issueType)) > jiraMaxIssueType {
		return ErrInvalidNodeParams
	}
	for _, r := range issueType {
		if r < 0x20 || r == 0x7f {
			return ErrInvalidNodeParams
		}
	}
	return nil
}

func jiraBasicAuth(sec jiraSecrets) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(sec.Email+":"+sec.APIToken))
}

func (p *jiraProvider) TestConnection(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte) (TestResult, error) {
	if client == nil {
		return TestResult{}, ErrTransport
	}
	var cfg jiraConfig
	var sec jiraSecrets
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	siteHost, err := normalizeJiraSiteHost(cfg.SiteHost)
	if err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	auth := jiraBasicAuth(sec)
	browseBase := "https://" + siteHost
	if cfg.Origin != browseBase {
		return TestResult{}, ErrInvalidConfig
	}

	// Fetch tenant_info and only accept a strict UUID cloudId.
	var cloudID string
	tctx, tcancel := context.WithTimeout(ctx, jiraProbeTimeout)
	tenantReq, err := http.NewRequestWithContext(tctx, http.MethodGet, browseBase+"/_edge/tenant_info", nil)
	if err == nil {
		tenantReq.Header.Set("Accept", "application/json")
		if resp, derr := client.Do(tenantReq); derr == nil && !resp.Truncated && resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			var ti struct {
				CloudID string `json:"cloudId"`
			}
			if json.Unmarshal(resp.Body, &ti) == nil && jiraUUIDRe.MatchString(strings.TrimSpace(ti.CloudID)) {
				cloudID = strings.TrimSpace(ti.CloudID)
			}
		}
	}
	tcancel()

	var apiBase string
	var probeBody []byte
	var lastStatus int
	if cloudID != "" {
		candidate := "https://api.atlassian.com/ex/jira/" + cloudID + "/rest/api/3"
		sctx, scancel := context.WithTimeout(ctx, jiraProbeTimeout)
		req, err := http.NewRequestWithContext(sctx, http.MethodGet, candidate+"/project/search?maxResults=1", nil)
		if err == nil {
			req.Header.Set("Authorization", auth)
			req.Header.Set("Accept", "application/json")
			if resp, derr := client.Do(req); derr == nil {
				lastStatus = resp.StatusCode
				if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
					apiBase = candidate
					probeBody = resp.Body
				}
			}
		}
		scancel()
	}

	if apiBase == "" {
		candidate := browseBase + "/rest/api/3"
		cctx, ccancel := context.WithTimeout(ctx, jiraProbeTimeout)
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, candidate+"/project/search?maxResults=1", nil)
		if err != nil {
			ccancel()
			return TestResult{}, ErrInvalidConfig
		}
		req.Header.Set("Authorization", auth)
		req.Header.Set("Accept", "application/json")
		resp, derr := client.Do(req)
		ccancel()
		if derr != nil {
			return TestResult{OK: false, Message: "jira test failed: " + derr.Error()}, derr
		}
		lastStatus = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			apiBase = candidate
			probeBody = resp.Body
		}
	}

	if apiBase == "" {
		res, cerr := classifyHTTPStatus(lastStatus, nil, "jira")
		return TestResult{OK: false, Message: res.ScrubbedError}, cerr
	}

	cfg.SiteHost = siteHost
	cfg.Origin = browseBase
	cfg.BrowseBaseURL = browseBase
	cfg.APIBaseURL = apiBase
	cfg.LabelsSupported = nil
	if len(probeBody) > 0 {
		var ps struct {
			Values []struct {
				Key string `json:"key"`
			} `json:"values"`
		}
		if json.Unmarshal(probeBody, &ps) == nil && len(ps.Values) > 0 {
			if pk := strings.TrimSpace(ps.Values[0].Key); pk != "" {
				lctx, lcancel := context.WithTimeout(ctx, jiraProbeTimeout)
				supported := p.supportsLabels(lctx, client, apiBase, auth, pk, "")
				lcancel()
				cfg.LabelsSupported = &supported
			}
		}
	}
	updated, err := json.Marshal(cfg)
	if err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	return TestResult{
		OK:                true,
		Message:           "jira reachable",
		UpdatedConfigJSON: updated,
	}, nil
}

func jiraDedupLabel(deliveryID, immutableMsgID, nodeID string) string {
	sum := sha256.Sum256([]byte(deliveryID + "\x00" + immutableMsgID + "\x00" + nodeID))
	return "mc-dedup-" + hex.EncodeToString(sum[:12])
}

func (p *jiraProvider) supportsLabels(ctx context.Context, client *SafeHTTPClient, apiBase, auth, projectKey, issueType string) bool {
	q := url.Values{}
	q.Set("projectKeys", projectKey)
	if issueType != "" {
		q.Set("issuetypeNames", issueType)
	}
	q.Set("expand", "projects.issuetypes.fields")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/issue/createmeta?"+q.Encode(), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil || resp.Truncated || resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false
	}
	var doc struct {
		Projects []struct {
			Key        string `json:"key"`
			IssueTypes []struct {
				Name   string                     `json:"name"`
				Fields map[string]json.RawMessage `json:"fields"`
			} `json:"issuetypes"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(resp.Body, &doc); err != nil {
		return false
	}
	for _, proj := range doc.Projects {
		if proj.Key != projectKey {
			continue
		}
		for _, it := range proj.IssueTypes {
			if issueType != "" && it.Name != issueType {
				continue
			}
			if _, ok := it.Fields["labels"]; ok {
				return true
			}
		}
	}
	return false
}

func (p *jiraProvider) searchExistingIssue(ctx context.Context, client *SafeHTTPClient, apiBase, auth, projectKey, label string) (string, bool, error) {
	jql := `project = "` + projectKey + `" AND labels = "` + label + `"`
	body, err := json.Marshal(map[string]any{
		"jql":    jql,
		"fields": []string{"id", "key"},
	})
	if err != nil {
		return "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/search/jql", bytes.NewReader(body))
	if err != nil {
		return "", false, ErrInvalidConfig
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", false, &httpStatusError{status: resp.StatusCode, hdr: resp.Header}
	}
	if resp.Truncated {
		return "", false, errors.New("jira search response truncated")
	}
	var out struct {
		Issues []struct {
			Key string `json:"key"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return "", false, errors.New("jira search returned invalid response")
	}
	if len(out.Issues) == 0 {
		return "", false, nil
	}
	key := strings.TrimSpace(out.Issues[0].Key)
	if !jiraIssueKeyRe.MatchString(key) {
		return "", false, errors.New("jira search returned invalid issue key")
	}
	return key, true, nil
}

type httpStatusError struct {
	status int
	hdr    http.Header
}

func (e *httpStatusError) Error() string { return "http status error" }

func (p *jiraProvider) Deliver(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, payload DeliveryPayload, attempt int) (DeliverResult, error) {
	if client == nil {
		return DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: ErrTransport.Error()}, ErrTransport
	}
	var cfg jiraConfig
	var sec jiraSecrets
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	if err := p.ValidateNodeParams(payload.Node.Params); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidNodeParams.Error()}, ErrInvalidNodeParams
	}

	siteHost, err := normalizeJiraSiteHost(cfg.SiteHost)
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	browseBase := "https://" + siteHost
	if cfg.Origin != browseBase {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	apiBase := cfg.APIBaseURL
	if apiBase == "" {
		apiBase = browseBase + "/rest/api/3"
	} else if err := validateJiraAPIBaseURL(apiBase, browseBase); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	projectKey := strings.TrimSpace(payload.Node.Params["project_key"])
	issueType := strings.TrimSpace(payload.Node.Params["issue_type"])
	auth := jiraBasicAuth(sec)
	em := effectiveEmailContext(payload)
	dedupLabel := jiraDedupLabel(em.DeliveryID, em.ImmutableMsgID, payload.Node.NodeID)

	if attempt > 0 || payload.PriorClaimed {
		existingKey, found, serr := p.searchExistingIssue(ctx, client, apiBase, auth, projectKey, dedupLabel)
		if serr != nil {
			var hse *httpStatusError
			if errors.As(serr, &hse) {
				return classifyHTTPStatus(hse.status, hse.hdr, "jira")
			}
			return scrubTransportResult(serr, "jira")
		}
		if found {
			return DeliverResult{
				ExternalURL:    browseBase + "/browse/" + existingKey,
				ConnErrorClass: ConnErrNone,
			}, nil
		}
	}

	rawSummary := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(
		ExpandTemplate(orDefault(payload.Node.TitleTemplate, "{{subject}}"), em),
	)
	summary := truncateRunes(strings.TrimSpace(rawSummary), jiraMaxSummaryRune)
	if summary == "" {
		summary = "Email notification"
	}
	descText := ExpandTemplate(orDefault(payload.Node.MessageTemplate, "{{body_preview}}"), em)
	var includeLabels bool
	if cfg.LabelsSupported != nil {
		includeLabels = *cfg.LabelsSupported
	} else {
		includeLabels = p.supportsLabels(ctx, client, apiBase, auth, projectKey, issueType)
	}

	rawBody := buildJiraIssuePayload(projectKey, issueType, summary, descText, dedupLabel, includeLabels)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/issue", bytes.NewReader(rawBody))
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return scrubTransportResult(err, "jira")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return classifyHTTPStatus(resp.StatusCode, resp.Header, "jira")
	}
	var created struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(resp.Body, &created); err != nil {
		msg := "jira returned invalid response"
		return DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: msg}, errors.New(msg)
	}
	issueKey := strings.TrimSpace(created.Key)
	if !jiraIssueKeyRe.MatchString(issueKey) {
		msg := "jira returned invalid issue key"
		return DeliverResult{Permanent: true, ConnErrorClass: ConnErrNone, ScrubbedError: msg}, errors.New(msg)
	}
	return DeliverResult{
		ExternalURL:    browseBase + "/browse/" + issueKey,
		ConnErrorClass: ConnErrNone,
	}, nil
}

func buildADFDoc(text string) map[string]any {
	content := make([]map[string]any, 0)
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		content = append(content, map[string]any{
			"type": "paragraph",
			"content": []map[string]any{
				{
					"type": "text",
					"text": trimmed,
				},
			},
		})
	}
	return map[string]any{
		"type":    "doc",
		"version": 1,
		"content": content,
	}
}

func buildJiraIssuePayload(projectKey, issueType, summary, descText, dedupLabel string, includeLabels bool) []byte {
	encode := func(desc string) []byte {
		fields := map[string]any{
			"project":     map[string]string{"key": projectKey},
			"issuetype":   map[string]string{"name": issueType},
			"summary":     summary,
			"description": buildADFDoc(desc),
		}
		if includeLabels {
			fields["labels"] = []string{dedupLabel}
		}
		b, _ := json.Marshal(map[string]any{"fields": fields})
		return b
	}

	b := encode(descText)
	if len(b) <= jiraMaxPayloadSize {
		return b
	}
	lo, hi := 0, len(descText)
	best := encode("")
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := truncateUTF8Bytes(descText, mid)
		cb := encode(cand)
		if len(cb) <= jiraMaxPayloadSize {
			best = cb
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best
}
