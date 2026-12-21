package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	jiraSiteSuffix       = ".atlassian.net"
	jiraMaxSummaryRune   = 255
	jiraMaxPayloadSize   = 28 << 10
	jiraMaxADFParagraphs = 650
	jiraMaxIssueType     = 64
	jiraMaxParamRune     = 256
	jiraMaxReqTypeName   = 128
	jiraProbeTimeout     = 3 * time.Second
	jiraPUTTimeout       = 3 * time.Second
	jiraPUTCapTTL        = 10 * time.Minute
	jiraPUTCapMaxCap     = 256
	jiraLabelsCapTTL     = 10 * time.Minute
	jiraLabelsCapMaxCap  = 256
)

var (
	jiraLabelRe         = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	jiraProjectKeyRe    = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,9}$`)
	jiraIssueKeyRe      = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,31}-[0-9]{1,18}$`)
	jiraCustomFieldIDRe = regexp.MustCompile(`^customfield_[0-9]{1,18}$`)
	jiraUUIDRe          = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	jiraScopedBaseRe    = regexp.MustCompile(`^https://api\.atlassian\.com/ex/jira/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}/rest/api/3$`)

	jsmStandardFieldAllowlist = map[string]bool{
		"summary":             true,
		"description":         true,
		"duedate":             true,
		"components":          true,
		"versions":            true,
		"fixVersions":         true,
		"priority":            true,
		"environment":         true,
		"labels":              true,
		"assignee":            true,
		"reporter":            true,
		"attachment":          true,
		"requestParticipants": true,
		"serviceDeskId":       true,
		"requestTypeId":       true,
	}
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

type jiraLabelsCapEntry struct {
	supported bool
	expiresAt time.Time
}

type jiraProvider struct {
	logger              *slog.Logger
	putCapMu            sync.Mutex
	putCapCache         map[string]time.Time
	labelsCapMu         sync.Mutex
	labelsCapCache      map[string]jiraLabelsCapEntry
	jsmDedupPutFailures atomic.Int64
}

// NewJiraProvider returns a Provider for Jira Cloud (scoped and classic REST v3 APIs).
func NewJiraProvider() Provider {
	return NewJiraProviderWithLogger(nil)
}

// NewJiraProviderWithLogger returns a Jira Cloud Provider that emits operational
// warnings through logger (defaulting to slog.Default() when logger is nil).
func NewJiraProviderWithLogger(logger *slog.Logger) Provider {
	return &jiraProvider{logger: logger}
}

func (p *jiraProvider) log(ctx context.Context) *slog.Logger {
	if p != nil && p.logger != nil {
		return p.logger
	}
	if l := providerLoggerFromContext(ctx); l != nil {
		return l
	}
	return slog.Default()
}

func (p *jiraProvider) ID() string                     { return "jira" }
func (p *jiraProvider) DisplayName() string            { return "Jira Cloud" }
func (p *jiraProvider) MinRetryBackoff() time.Duration { return jiraMinRetryBackoff }

// JSMDedupPutFailures returns the cumulative count of failed best-effort JSM dedup-label PUT calls.
func (p *jiraProvider) JSMDedupPutFailures() int64 {
	return p.jsmDedupPutFailures.Load()
}

type jiraResolvedConfig struct {
	cfg        jiraConfig
	sec        jiraSecrets
	browseBase string
	jiraBase   string
	jsmBase    string
	auth       string
}

func parseJiraResolvedConfig(configJSON, secretsJSON []byte) (jiraResolvedConfig, error) {
	var cfg jiraConfig
	var sec jiraSecrets
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return jiraResolvedConfig{}, ErrInvalidConfig
	}
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return jiraResolvedConfig{}, ErrInvalidConfig
	}
	siteHost, err := normalizeJiraSiteHost(cfg.SiteHost)
	if err != nil {
		return jiraResolvedConfig{}, ErrInvalidConfig
	}
	browseBase := "https://" + siteHost
	if cfg.Origin != browseBase {
		return jiraResolvedConfig{}, ErrInvalidConfig
	}
	jiraBase := cfg.APIBaseURL
	if jiraBase == "" {
		jiraBase = browseBase + "/rest/api/3"
	}
	jsmBase, err := deriveJSMBaseURL(jiraBase, browseBase)
	if err != nil {
		return jiraResolvedConfig{}, ErrInvalidConfig
	}
	return jiraResolvedConfig{
		cfg:        cfg,
		sec:        sec,
		browseBase: browseBase,
		jiraBase:   jiraBase,
		jsmBase:    jsmBase,
		auth:       jiraBasicAuth(sec),
	}, nil
}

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
	if len(params) == 0 {
		return ErrInvalidNodeParams
	}
	if _, hasRT := params["request_type_id"]; hasRT {
		for k, v := range params {
			switch k {
			case "project_key", "service_desk_id", "request_type_id", "request_type_name":
				if utf8.RuneCountInString(v) > jiraMaxParamRune || hasControlChar(v, false) {
					return ErrInvalidNodeParams
				}
			case "jsm_fields":
			default:
				return ErrInvalidNodeParams
			}
		}
		if !jiraProjectKeyRe.MatchString(params["project_key"]) {
			return ErrInvalidNodeParams
		}
		if !jiraNumericIDRe.MatchString(params["service_desk_id"]) {
			return ErrInvalidNodeParams
		}
		if !jiraNumericIDRe.MatchString(params["request_type_id"]) {
			return ErrInvalidNodeParams
		}
		if rtName, ok := params["request_type_name"]; ok {
			if utf8.RuneCountInString(rtName) > jiraMaxReqTypeName {
				return ErrInvalidNodeParams
			}
		}
		if rawFields, ok := params["jsm_fields"]; ok && rawFields != "" {
			if _, err := ParseJSMFieldPayload(rawFields); err != nil {
				return ErrInvalidNodeParams
			}
		}
		return nil
	}

	for k, v := range params {
		switch k {
		case "project_key", "issue_type":
			if utf8.RuneCountInString(v) > jiraMaxParamRune || hasControlChar(v, false) {
				return ErrInvalidNodeParams
			}
		default:
			return ErrInvalidNodeParams
		}
	}
	if !jiraProjectKeyRe.MatchString(params["project_key"]) {
		return ErrInvalidNodeParams
	}
	rawIssueType := params["issue_type"]
	if rawIssueType == "" || rawIssueType != strings.TrimSpace(rawIssueType) || utf8.RuneCountInString(rawIssueType) > jiraMaxIssueType {
		return ErrInvalidNodeParams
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
	p.invalidateLabelsCapForCreds(apiBase, sec)
	if len(probeBody) > 0 {
		var ps struct {
			Values []struct {
				Key string `json:"key"`
			} `json:"values"`
		}
		if json.Unmarshal(probeBody, &ps) == nil && len(ps.Values) > 0 {
			if pk := strings.TrimSpace(ps.Values[0].Key); pk != "" {
				lctx, lcancel := context.WithTimeout(ctx, jiraProbeTimeout)
				resolvedType, supported, known := p.probeSupportsLabels(lctx, client, apiBase, auth, pk, "")
				lcancel()
				if known {
					p.cacheLabelsCap(p.labelsCapKey(apiBase, sec, pk, resolvedType), supported, time.Now())
				}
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

func (p *jiraProvider) labelsCapKey(apiBase string, sec jiraSecrets, projectKey, issueType string) string {
	return credFingerprint(apiBase, sec.Email, sec.APIToken) + "|" + projectKey + "|" + issueType
}

func (p *jiraProvider) lookupLabelsCap(key string, now time.Time) (bool, bool) {
	p.labelsCapMu.Lock()
	defer p.labelsCapMu.Unlock()
	if p.labelsCapCache == nil {
		return false, false
	}
	entry, ok := p.labelsCapCache[key]
	if !ok {
		return false, false
	}
	if !now.Before(entry.expiresAt) {
		delete(p.labelsCapCache, key)
		return false, false
	}
	return entry.supported, true
}

func (p *jiraProvider) cacheLabelsCap(key string, supported bool, now time.Time) {
	p.labelsCapMu.Lock()
	defer p.labelsCapMu.Unlock()
	if p.labelsCapCache == nil {
		p.labelsCapCache = make(map[string]jiraLabelsCapEntry)
	}
	for k, entry := range p.labelsCapCache {
		if !now.Before(entry.expiresAt) {
			delete(p.labelsCapCache, k)
		}
	}
	if _, exists := p.labelsCapCache[key]; !exists && len(p.labelsCapCache) >= jiraLabelsCapMaxCap {
		var oldestKey string
		var oldestExp time.Time
		for k, entry := range p.labelsCapCache {
			if oldestKey == "" || entry.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = entry.expiresAt
			}
		}
		if oldestKey != "" {
			delete(p.labelsCapCache, oldestKey)
		}
	}
	p.labelsCapCache[key] = jiraLabelsCapEntry{
		supported: supported,
		expiresAt: now.Add(jiraLabelsCapTTL),
	}
}

func (p *jiraProvider) invalidateLabelsCapKey(key string) {
	p.labelsCapMu.Lock()
	defer p.labelsCapMu.Unlock()
	delete(p.labelsCapCache, key)
}

func (p *jiraProvider) invalidateLabelsCapForCreds(apiBase string, sec jiraSecrets) {
	prefix := credFingerprint(apiBase, sec.Email, sec.APIToken) + "|"
	p.labelsCapMu.Lock()
	defer p.labelsCapMu.Unlock()
	for k := range p.labelsCapCache {
		if strings.HasPrefix(k, prefix) {
			delete(p.labelsCapCache, k)
		}
	}
}

func (p *jiraProvider) probeSupportsLabels(ctx context.Context, client *SafeHTTPClient, apiBase, auth, projectKey, issueType string) (resolvedType string, supported bool, known bool) {
	types, err := listJiraIssueTypesRaw(ctx, client, apiBase, auth, projectKey)
	if err != nil || len(types) == 0 {
		return "", false, false
	}
	var targetID string
	if issueType != "" {
		for _, it := range types {
			if it.Name == issueType {
				targetID = strings.TrimSpace(it.ID)
				resolvedType = it.Name
				break
			}
		}
	} else {
		for _, it := range types {
			if !it.Subtask && it.HierarchyLevel >= 0 {
				targetID = strings.TrimSpace(it.ID)
				resolvedType = it.Name
				break
			}
		}
		if targetID == "" {
			targetID = strings.TrimSpace(types[0].ID)
			resolvedType = types[0].Name
		}
	}
	if !jiraNumericIDRe.MatchString(targetID) || resolvedType == "" {
		return "", false, false
	}
	check, err := inspectJiraIssueTypeCreateFieldsWithAuth(ctx, client, apiBase, auth, projectKey, targetID)
	if err != nil {
		return "", false, false
	}
	return resolvedType, check.SupportsLabels, true
}

func (p *jiraProvider) resolveSupportsLabels(ctx context.Context, client *SafeHTTPClient, resolved jiraResolvedConfig, projectKey, issueType string) bool {
	now := time.Now()
	key := p.labelsCapKey(resolved.jiraBase, resolved.sec, projectKey, issueType)
	if supported, hit := p.lookupLabelsCap(key, now); hit {
		return supported
	}
	_, supported, known := p.probeSupportsLabels(ctx, client, resolved.jiraBase, resolved.auth, projectKey, issueType)
	if known {
		p.cacheLabelsCap(key, supported, now)
		return supported
	}
	return false
}

func (p *jiraProvider) searchExistingIssue(ctx context.Context, client *SafeHTTPClient, apiBase, auth, projectKey, label string) (string, bool, error) {
	jql := `project = "` + projectKey + `" AND labels = "` + label + `" ORDER BY created DESC`
	body, err := json.Marshal(map[string]any{
		"jql":        jql,
		"maxResults": 1,
		"fields":     []string{"id", "key"},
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

func expandJiraSummaryAndDesc(payload DeliveryPayload, em EmailContext) (summary, descText string) {
	rawSummary := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(
		ExpandTemplate(orDefault(payload.Node.TitleTemplate, "{{subject}}"), em),
	)
	summary = truncateRunes(strings.TrimSpace(rawSummary), jiraMaxSummaryRune)
	if summary == "" {
		summary = "Email notification"
	}
	descText = ExpandTemplate(orDefault(payload.Node.MessageTemplate, "{{body_preview}}"), em)
	return summary, descText
}

func (p *jiraProvider) Deliver(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, payload DeliveryPayload, attempt int) (DeliverResult, error) {
	if client == nil {
		return DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: ErrTransport.Error()}, ErrTransport
	}
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	if err := p.ValidateNodeParams(payload.Node.Params); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidNodeParams.Error()}, ErrInvalidNodeParams
	}

	projectKey := payload.Node.Params["project_key"]
	em := effectiveEmailContext(payload)
	dedupLabel := jiraDedupLabel(em.DeliveryID, em.ImmutableMsgID, payload.Node.NodeID)

	if _, hasRT := payload.Node.Params["request_type_id"]; hasRT {
		return p.deliverJSM(ctx, client, resolved, projectKey, dedupLabel, em, payload, attempt)
	}

	issueType := payload.Node.Params["issue_type"]

	if attempt > 0 || payload.PriorClaimed {
		existingKey, found, serr := p.searchExistingIssue(ctx, client, resolved.jiraBase, resolved.auth, projectKey, dedupLabel)
		if serr != nil {
			var hse *httpStatusError
			if errors.As(serr, &hse) {
				return classifyHTTPStatus(hse.status, hse.hdr, "jira")
			}
			return scrubTransportResult(serr, "jira")
		}
		if found {
			return DeliverResult{
				ExternalURL:    resolved.browseBase + "/browse/" + existingKey,
				ConnErrorClass: ConnErrNone,
			}, nil
		}
	}

	summary, descText := expandJiraSummaryAndDesc(payload, em)
	includeLabels := p.resolveSupportsLabels(ctx, client, resolved, projectKey, issueType)

	rawBody := buildJiraIssuePayload(projectKey, issueType, summary, descText, dedupLabel, includeLabels)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resolved.jiraBase+"/issue", bytes.NewReader(rawBody))
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	req.Header.Set("Authorization", resolved.auth)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return scrubTransportResult(err, "jira")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if resp.StatusCode == http.StatusBadRequest && includeLabels {
			p.invalidateLabelsCapKey(p.labelsCapKey(resolved.jiraBase, resolved.sec, projectKey, issueType))
		}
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
		ExternalURL:    resolved.browseBase + "/browse/" + issueKey,
		ConnErrorClass: ConnErrNone,
	}, nil
}

type adfText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type adfParagraph struct {
	Type    string    `json:"type"`
	Content []adfText `json:"content"`
}

type adfDoc struct {
	Type    string         `json:"type"`
	Version int            `json:"version"`
	Content []adfParagraph `json:"content"`
}

func buildADFDoc(text string) adfDoc {
	normalized := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	content := make([]adfParagraph, 0)
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		content = append(content, adfParagraph{
			Type: "paragraph",
			Content: []adfText{
				{Type: "text", Text: trimmed},
			},
		})
		if len(content) >= jiraMaxADFParagraphs {
			break
		}
	}
	return adfDoc{
		Type:    "doc",
		Version: 1,
		Content: content,
	}
}

func fitJiraPayload(descText string, encode func(string) ([]byte, error)) ([]byte, bool) {
	descText = truncateUTF8Bytes(descText, jiraMaxPayloadSize)
	b, err := encode(descText)
	if err != nil {
		return nil, false
	}
	if len(b) <= jiraMaxPayloadSize {
		return b, true
	}
	base, err := encode("")
	if err != nil || len(base) > jiraMaxPayloadSize {
		return nil, false
	}
	lo, hi := 0, len(descText)
	best := base
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := truncateUTF8Bytes(descText, mid)
		cb, err := encode(cand)
		if err != nil {
			hi = mid - 1
			continue
		}
		if len(cb) <= jiraMaxPayloadSize {
			best = cb
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, true
}

func buildJiraIssuePayload(projectKey, issueType, summary, descText, dedupLabel string, includeLabels bool) []byte {
	encode := func(desc string) ([]byte, error) {
		fields := map[string]any{
			"project":     map[string]string{"key": projectKey},
			"issuetype":   map[string]string{"name": issueType},
			"summary":     summary,
			"description": buildADFDoc(desc),
		}
		if includeLabels {
			fields["labels"] = []string{dedupLabel}
		}
		return json.Marshal(map[string]any{"fields": fields})
	}

	out, _ := fitJiraPayload(descText, encode)
	return out
}

func credFingerprint(apiBase, email, apiToken string) string {
	sum := sha256.Sum256([]byte(apiBase + "\x00" + email + "\x00" + apiToken))
	return hex.EncodeToString(sum[:])
}

func (p *jiraProvider) putCapKey(apiBase string, sec jiraSecrets, projectKey string) string {
	return credFingerprint(apiBase, sec.Email, sec.APIToken) + "|" + projectKey
}

func (p *jiraProvider) isPUTDisabled(key string, now time.Time) bool {
	p.putCapMu.Lock()
	defer p.putCapMu.Unlock()
	if p.putCapCache == nil {
		return false
	}
	exp, ok := p.putCapCache[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(p.putCapCache, key)
		return false
	}
	return true
}

func (p *jiraProvider) cachePUTDisabled(key string, now time.Time) {
	p.putCapMu.Lock()
	defer p.putCapMu.Unlock()
	if p.putCapCache == nil {
		p.putCapCache = make(map[string]time.Time)
	}
	for k, exp := range p.putCapCache {
		if !now.Before(exp) {
			delete(p.putCapCache, k)
		}
	}
	if _, exists := p.putCapCache[key]; !exists && len(p.putCapCache) >= jiraPUTCapMaxCap {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range p.putCapCache {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey != "" {
			delete(p.putCapCache, oldestKey)
		}
	}
	p.putCapCache[key] = now.Add(jiraPUTCapTTL)
}

func buildJSMRequestPayload(serviceDeskID, requestTypeID, summary, descText string, omitSet map[string]bool, entries []JSMFieldEntry, em EmailContext) ([]byte, bool) {
	fields := make(map[string]any, len(entries)+2)
	if !omitSet["summary"] {
		fields["summary"] = summary
	}
	for _, entry := range entries {
		switch JSMFieldKind(entry.Kind) {
		case JSMFieldOption:
			fields[entry.ID] = map[string]string{"id": entry.Value}
		case JSMFieldTextField:
			tf := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(ExpandTemplate(entry.Value, em))
			fields[entry.ID] = truncateRunes(strings.TrimSpace(tf), jsmMaxTextFieldRunes)
		case JSMFieldTextArea:
			expanded := ExpandTemplate(entry.Value, em)
			if len(expanded) > jiraMaxPayloadSize {
				return nil, false
			}
			fields[entry.ID] = buildADFDoc(expanded)
		case JSMFieldDate:
			fields[entry.ID] = entry.Value
		case JSMFieldNumber:
			fields[entry.ID] = json.Number(entry.Value)
		case JSMFieldArrayID:
			arr := make([]map[string]string, len(entry.Values))
			for i, v := range entry.Values {
				arr[i] = map[string]string{"id": v}
			}
			fields[entry.ID] = arr
		}
	}

	encode := func(desc string) ([]byte, error) {
		if !omitSet["description"] {
			fields["description"] = buildADFDoc(desc)
		}
		return json.Marshal(map[string]any{
			"isAdfRequest":       true,
			"serviceDeskId":      serviceDeskID,
			"requestTypeId":      requestTypeID,
			"requestFieldValues": fields,
		})
	}

	if omitSet["description"] {
		b, err := encode("")
		if err != nil || len(b) > jiraMaxPayloadSize {
			return nil, false
		}
		return b, true
	}
	return fitJiraPayload(descText, encode)
}

func scrubJSMBadRequestSummary(status int, body []byte, sentFieldIDs map[string]struct{}) string {
	base := fmt.Sprintf("jira returned HTTP %d", status)
	if status != http.StatusBadRequest {
		return base
	}
	var doc struct {
		Errors map[string]json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Errors) == 0 {
		return base
	}
	keys := make([]string, 0, len(doc.Errors))
	for k := range doc.Errors {
		_, sent := sentFieldIDs[k]
		if sent || jiraCustomFieldIDRe.MatchString(k) || jsmStandardFieldAllowlist[k] {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return base
	}
	sort.Strings(keys)
	if len(keys) > jsmMaxFieldEntries {
		keys = keys[:jsmMaxFieldEntries]
	}
	return base + ": invalid fields: " + strings.Join(keys, ", ")
}

func classifyJSMCreateStatus(code int, hdr http.Header, body []byte, sentFieldIDs map[string]struct{}) (DeliverResult, error) {
	switch code {
	case http.StatusBadRequest, http.StatusNotFound:
		msg := scrubJSMBadRequestSummary(code, body, sentFieldIDs)
		return DeliverResult{
			Permanent:      true,
			ConnErrorClass: ConnErrNone,
			ScrubbedError:  msg,
		}, errors.New(msg)
	case http.StatusForbidden:
		msg := "jira returned HTTP 403"
		return DeliverResult{
			Permanent:      true,
			ConnErrorClass: ConnErrAuthOrGone,
			ScrubbedError:  msg,
		}, errors.New(msg)
	case http.StatusUnauthorized:
		msg := "jira returned HTTP 401"
		return DeliverResult{
			Permanent:      false,
			ConnErrorClass: ConnErrAuthOrGone,
			ScrubbedError:  msg,
		}, errors.New(msg)
	case http.StatusTooManyRequests:
		msg := "jira returned HTTP 429"
		return DeliverResult{
			Permanent:      false,
			ConnErrorClass: ConnErrTransient,
			RetryAfter:     parseRetryAfter(hdr),
			ScrubbedError:  msg,
		}, errors.New(msg)
	default:
		return classifyHTTPStatus(code, hdr, "jira")
	}
}

func (p *jiraProvider) deliverJSM(
	ctx context.Context,
	client *SafeHTTPClient,
	resolved jiraResolvedConfig,
	projectKey, dedupLabel string,
	em EmailContext,
	payload DeliveryPayload,
	attempt int,
) (DeliverResult, error) {
	serviceDeskID := payload.Node.Params["service_desk_id"]
	requestTypeID := payload.Node.Params["request_type_id"]
	var fieldPayload JSMFieldPayload
	var err error
	if rawFields := payload.Node.Params["jsm_fields"]; rawFields != "" {
		fieldPayload, err = ParseJSMFieldPayload(rawFields)
		if err != nil {
			return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidNodeParams.Error()}, ErrInvalidNodeParams
		}
	}

	if attempt > 0 || payload.PriorClaimed {
		existingKey, found, serr := p.searchExistingIssue(ctx, client, resolved.jiraBase, resolved.auth, projectKey, dedupLabel)
		if serr != nil {
			var hse *httpStatusError
			if errors.As(serr, &hse) {
				if hse.status != http.StatusBadRequest && hse.status != http.StatusForbidden && hse.status != http.StatusNotFound {
					return classifyHTTPStatus(hse.status, hse.hdr, "jira")
				}
				p.log(ctx).Warn("jsm dedup search fallback",
					"project_key", projectKey,
					"delivery_id", em.DeliveryID,
					"status", hse.status,
				)
			} else {
				return scrubTransportResult(serr, "jira")
			}
		} else if found {
			return DeliverResult{
				ExternalURL:    resolved.browseBase + "/browse/" + existingKey,
				ConnErrorClass: ConnErrNone,
			}, nil
		}
	}

	summary, descText := expandJiraSummaryAndDesc(payload, em)
	omitSet := make(map[string]bool, len(fieldPayload.Omit))
	for _, o := range fieldPayload.Omit {
		omitSet[o] = true
	}
	sentFieldIDs := make(map[string]struct{}, len(fieldPayload.Fields)+2)
	if !omitSet["summary"] {
		sentFieldIDs["summary"] = struct{}{}
	}
	if !omitSet["description"] {
		sentFieldIDs["description"] = struct{}{}
	}
	for _, entry := range fieldPayload.Fields {
		sentFieldIDs[entry.ID] = struct{}{}
	}

	rawBody, ok := buildJSMRequestPayload(serviceDeskID, requestTypeID, summary, descText, omitSet, fieldPayload.Fields, em)
	if !ok {
		msg := "jira request payload exceeded maximum size"
		return DeliverResult{Permanent: true, ConnErrorClass: ConnErrNone, ScrubbedError: msg}, errors.New(msg)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resolved.jsmBase+"/request", bytes.NewReader(rawBody))
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	req.Header.Set("Authorization", resolved.auth)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.DoWithMaxBody(req, maxAllowedResponseBodyBytes)
	if err != nil {
		var rbe *responseBodyError
		if errors.As(err, &rbe) && rbe.status >= 200 && rbe.status <= 299 {
			msg := "jira created request but reading response failed: " + rbe.err.Error()
			return DeliverResult{
				Permanent:      true,
				ConnErrorClass: ConnErrTransient,
				ScrubbedError:  msg,
			}, errors.New(msg)
		}
		return scrubTransportResult(err, "jira")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return classifyJSMCreateStatus(resp.StatusCode, resp.Header, resp.Body, sentFieldIDs)
	}
	var created struct {
		IssueKey string `json:"issueKey"`
	}
	if err := json.Unmarshal(resp.Body, &created); err != nil {
		msg := "jira created request but returned invalid response"
		return DeliverResult{
			Permanent:      true,
			ConnErrorClass: ConnErrTransient,
			ScrubbedError:  msg,
		}, errors.New(msg)
	}
	issueKey := strings.TrimSpace(created.IssueKey)
	if !jiraIssueKeyRe.MatchString(issueKey) {
		msg := "jira returned invalid issue key"
		return DeliverResult{Permanent: true, ConnErrorClass: ConnErrNone, ScrubbedError: msg}, errors.New(msg)
	}

	capKey := p.putCapKey(resolved.jiraBase, resolved.sec, projectKey)
	if !p.isPUTDisabled(capKey, time.Now()) {
		putBody, merr := json.Marshal(map[string]any{
			"update": map[string]any{
				"labels": []map[string]string{{"add": dedupLabel}},
			},
		})
		if merr == nil {
			putCtx, cancel := context.WithTimeout(ctx, jiraPUTTimeout)
			putReq, perr := http.NewRequestWithContext(putCtx, http.MethodPut, resolved.jiraBase+"/issue/"+url.PathEscape(issueKey), bytes.NewReader(putBody))
			if perr != nil {
				cancel()
				failures := p.jsmDedupPutFailures.Add(1)
				p.log(ctx).Warn("jsm dedup label put failed",
					"project_key", projectKey,
					"issue_key", issueKey,
					"delivery_id", em.DeliveryID,
					"put_failures", failures,
				)
			} else {
				putReq.Header.Set("Authorization", resolved.auth)
				putReq.Header.Set("Content-Type", "application/json")
				putReq.Header.Set("Accept", "application/json")
				putResp, derr := client.Do(putReq)
				cancel()
				if derr != nil || putResp.StatusCode < 200 || putResp.StatusCode > 299 {
					failures := p.jsmDedupPutFailures.Add(1)
					if derr == nil {
						p.log(ctx).Warn("jsm dedup label put failed",
							"project_key", projectKey,
							"issue_key", issueKey,
							"delivery_id", em.DeliveryID,
							"status", putResp.StatusCode,
							"put_failures", failures,
						)
						if putResp.StatusCode == http.StatusBadRequest || putResp.StatusCode == http.StatusForbidden || putResp.StatusCode == http.StatusNotFound {
							p.cachePUTDisabled(capKey, time.Now())
							p.log(ctx).Warn("jsm dedup label put disabled cached",
								"project_key", projectKey,
								"issue_key", issueKey,
								"delivery_id", em.DeliveryID,
								"status", putResp.StatusCode,
							)
						}
					} else {
						p.log(ctx).Warn("jsm dedup label put failed",
							"project_key", projectKey,
							"issue_key", issueKey,
							"delivery_id", em.DeliveryID,
							"put_failures", failures,
						)
					}
				}
			}
		}
	}

	return DeliverResult{
		ExternalURL:    resolved.browseBase + "/browse/" + issueKey,
		ConnErrorClass: ConnErrNone,
	}, nil
}
