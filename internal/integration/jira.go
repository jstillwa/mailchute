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
	"mime/multipart"
	"net/http"
	"net/mail"
	"net/textproto"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/db"
)

const (
	jiraSiteSuffix                  = ".atlassian.net"
	jiraMaxSummaryRune              = 255
	jiraMaxPayloadSize              = 28 << 10
	jiraMaxOverflowBodyBytes        = 256 << 10
	jiraMaxADFParagraphs            = 650
	jiraMaxIssueType                = 64
	jiraMaxParamRune                = 256
	jiraMaxReqTypeName              = 128
	jiraProbeTimeout                = 3 * time.Second
	jiraPUTTimeout                  = 3 * time.Second
	jiraPreCheckTimeout             = 4 * time.Second
	jiraCommentDedupTimeout         = 5 * time.Second
	jiraCommentDedupJSMTotalTimeout = 12 * time.Second
	jiraCommentPostTimeout          = 10 * time.Second
	jiraCommentDedupJSMMaxPages     = 10
	jiraCommentDedupJSMPageLimit    = 50
	jiraPUTCapTTL                   = 10 * time.Minute
	jiraPUTCapMaxCap                = 256
	jiraLabelsCapTTL                = 10 * time.Minute
	jiraLabelsCapMaxCap             = 256

	jiraCommentProvenance       = "Automated email reply imported by Mailchute — not authored by the Jira account."
	jiraDescTruncationFooter    = "\n\n--- Email body truncated to fit Jira payload limit; full text attached when permitted. ---"
	jiraFieldTruncationFooter   = "\n\n--- Field truncated to fit Jira payload limit. ---"
	jiraCommentTruncationFooter = "\n\n--- Email reply truncated to fit Jira comment limit. ---"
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
			case "thread_comments":
				if v != "" && v != "1" {
					return ErrInvalidNodeParams
				}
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
		case "thread_comments":
			if v != "" && v != "1" {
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

func jiraDeliveryToken(deliveryID, immutableMsgID, nodeID string) string {
	sum := sha256.Sum256([]byte(deliveryID + "\x00" + immutableMsgID + "\x00" + nodeID))
	return hex.EncodeToString(sum[:12])
}

func jiraDedupLabel(deliveryID, immutableMsgID, nodeID string) string {
	return "mc-dedup-" + jiraDeliveryToken(deliveryID, immutableMsgID, nodeID)
}

func jiraCommentRef(deliveryID, immutableMsgID, nodeID string) string {
	return "mailchute-ref:" + jiraDeliveryToken(deliveryID, immutableMsgID, nodeID)
}

var jiraSingleLineReplacer = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")

func sanitizeJiraHeaderValue(s string) string {
	return strings.TrimSpace(sanitizeText(jiraSingleLineReplacer.Replace(s)))
}

func formatJiraEmailFrom(em EmailContext) string {
	from := sanitizeJiraHeaderValue(em.From)
	name := sanitizeJiraHeaderValue(em.FromName)
	if name != "" && from != "" && !strings.EqualFold(name, from) {
		return name + " <" + from + ">"
	}
	if from != "" {
		return from
	}
	return name
}

// BuildJiraDescription expands a Jira or JSM issue description from em and node.
// When email bodies are permitted and available and node.MessageTemplate is empty
// or the default "{{body_preview}}", it builds a structured header followed by the
// full plain-text body.
func BuildJiraDescription(em EmailContext, node NodeConfig) string {
	effective := em
	effective.IncludeBody = em.IncludeBody && node.IncludeBody
	if !effective.IncludeBody {
		effective.Body = ""
		effective.UniqueBody = ""
	}
	tmpl := strings.TrimSpace(node.MessageTemplate)
	if effective.IncludeBody && (tmpl == "" || tmpl == "{{body_preview}}") {
		body := sanitizeText(effective.Body)
		if body != "" {
			var header []string
			if from := formatJiraEmailFrom(effective); from != "" {
				header = append(header, "From: "+from)
			}
			if !effective.ReceivedAt.IsZero() {
				header = append(header, "Date: "+effective.ReceivedAt.UTC().Format(time.RFC3339))
			}
			if IsAllowedOWALink(effective.WebLink) {
				header = append(header, "Link: "+effective.WebLink)
			}
			if len(header) > 0 {
				return strings.Join(header, "\n") + "\n\n" + body
			}
			return body
		}
	}
	return ExpandTemplate(orDefault(node.MessageTemplate, "{{body_preview}}"), effective)
}

func isJiraWikiBreakoutByte(ch byte) bool {
	switch ch {
	case '{', '}', '[', ']', '!', '|', '\\':
		return true
	default:
		return false
	}
}

// EscapeJiraWikiMarkup neutralizes Jira wiki-markup injection in untrusted text
// in a single pass while preserving ordinary Windows file paths verbatim.
func EscapeJiraWikiMarkup(s string) string {
	clean := sanitizeText(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s))
	if clean == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(clean) + len(clean)/8)
	atLineStart := true
	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		if ch == '\n' {
			b.WriteByte('\n')
			atLineStart = true
			continue
		}
		if atLineStart {
			if ch == ' ' || ch == '\t' {
				b.WriteByte(ch)
				continue
			}
			if ch == 'h' && i+2 < len(clean) && clean[i+1] >= '1' && clean[i+1] <= '6' && clean[i+2] == '.' &&
				(i+3 == len(clean) || clean[i+3] == ' ' || clean[i+3] == '\t') {
				b.WriteByte('h')
				b.WriteByte(clean[i+1])
				b.WriteString(`\.`)
				i += 2
				atLineStart = false
				continue
			}
			if ch == 'b' && i+2 < len(clean) && clean[i+1] == 'q' && clean[i+2] == '.' &&
				(i+3 == len(clean) || clean[i+3] == ' ' || clean[i+3] == '\t') {
				b.WriteString(`bq\.`)
				i += 2
				atLineStart = false
				continue
			}
			if ch == '-' && i+3 < len(clean) && clean[i+1] == '-' && clean[i+2] == '-' && clean[i+3] == '-' {
				b.WriteString(`\-`)
				atLineStart = false
				continue
			}
			if ch == '*' || ch == '#' || ch == '-' {
				j := i
				for j < len(clean) && (clean[j] == '*' || clean[j] == '#' || clean[j] == '-') {
					j++
				}
				if j < len(clean) && (clean[j] == ' ' || clean[j] == '\t') {
					b.WriteByte('\\')
					b.WriteByte(ch)
					atLineStart = false
					continue
				}
			}
			atLineStart = false
		}
		switch ch {
		case '{', '}', '[', ']', '!', '|':
			b.WriteByte('\\')
			b.WriteByte(ch)
		case '\\':
			b.WriteByte('\\')
			if i+1 == len(clean) || clean[i+1] == '\n' || isJiraWikiBreakoutByte(clean[i+1]) {
				b.WriteByte(' ')
			}
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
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
	rawSummary := jiraSingleLineReplacer.Replace(
		ExpandTemplate(orDefault(payload.Node.TitleTemplate, "{{subject}}"), em),
	)
	summary = truncateRunes(strings.TrimSpace(rawSummary), jiraMaxSummaryRune)
	if summary == "" {
		summary = "Email notification"
	}
	descText = BuildJiraDescription(em, payload.Node)
	return summary, descText
}

func jiraOverflowBodyBytes(body string) []byte {
	clean := sanitizeText(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(body))
	if strings.TrimSpace(clean) == "" {
		return nil
	}
	return []byte(truncateUTF8Bytes(clean, jiraMaxOverflowBodyBytes))
}

func jiraThreadLinkUpsert(
	payload DeliveryPayload,
	em EmailContext,
	resolved jiraResolvedConfig,
	projectKey, issueKey string,
	isJSM bool,
) *db.IntegrationThreadLinkUpsert {
	if payload.Node.Params["thread_comments"] != "1" || em.ConversationID == "" {
		return nil
	}
	return &db.IntegrationThreadLinkUpsert{
		ConversationID: em.ConversationID,
		ProjectKey:     projectKey,
		OriginNodeID:   payload.Node.NodeID,
		Origin:         resolved.browseBase,
		IssueKey:       issueKey,
		IsJSM:          isJSM,
		InternetMsgID:  em.InternetMessageID,
	}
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
	_, hasRT := payload.Node.Params["request_type_id"]

	deleteStaleLink := false
	if payload.Node.Params["thread_comments"] == "1" && payload.ThreadLink != nil {
		if payload.ThreadLink.Origin != resolved.browseBase {
			deleteStaleLink = true
		} else {
			return p.deliverJiraComment(ctx, client, resolved, projectKey, hasRT, em, payload, attempt)
		}
	}

	dedupLabel := jiraDedupLabel(em.DeliveryID, em.ImmutableMsgID, payload.Node.NodeID)

	if hasRT {
		return p.deliverJSM(ctx, client, resolved, projectKey, dedupLabel, em, payload, attempt, deleteStaleLink)
	}

	issueType := payload.Node.Params["issue_type"]
	attachOverflowEligible := payload.AllowBody && payload.Node.IncludeBody && strings.TrimSpace(em.Body) != ""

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
			res := DeliverResult{
				ExternalURL:      resolved.browseBase + "/browse/" + existingKey,
				DeliveryKind:     "create",
				TargetIssueKey:   existingKey,
				ThreadLinkUpsert: jiraThreadLinkUpsert(payload, em, resolved, projectKey, existingKey, false),
				DeleteStaleLink:  deleteStaleLink,
				ConnErrorClass:   ConnErrNone,
			}
			if attachOverflowEligible {
				summary, descText := expandJiraSummaryAndDesc(payload, em)
				if _, descTruncated, bErr := buildJiraIssuePayload(projectKey, issueType, summary, descText, dedupLabel, true); bErr == nil && descTruncated {
					res.OverflowBody = jiraOverflowBodyBytes(em.Body)
					res.OverflowIsJSM = false
				}
			}
			return res, nil
		}
	}

	summary, descText := expandJiraSummaryAndDesc(payload, em)
	includeLabels := p.resolveSupportsLabels(ctx, client, resolved, projectKey, issueType)

	rawBody, descTruncated, err := buildJiraIssuePayload(projectKey, issueType, summary, descText, dedupLabel, includeLabels)
	if err != nil {
		msg := "jira request payload exceeded maximum size"
		return DeliverResult{Permanent: true, ConnErrorClass: ConnErrNone, ScrubbedError: msg}, errors.New(msg)
	}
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
	res := DeliverResult{
		ExternalURL:      resolved.browseBase + "/browse/" + issueKey,
		DeliveryKind:     "create",
		TargetIssueKey:   issueKey,
		ThreadLinkUpsert: jiraThreadLinkUpsert(payload, em, resolved, projectKey, issueKey, false),
		DeleteStaleLink:  deleteStaleLink,
		ConnErrorClass:   ConnErrNone,
	}
	if descTruncated && attachOverflowEligible {
		res.OverflowBody = jiraOverflowBodyBytes(em.Body)
	}
	return res, nil
}

type adfInline struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type adfParagraph struct {
	Type    string      `json:"type"`
	Content []adfInline `json:"content"`
}

type adfDoc struct {
	Type    string         `json:"type"`
	Version int            `json:"version"`
	Content []adfParagraph `json:"content"`
}

func marshalJSONNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func buildADFDoc(text string) adfDoc {
	normalized := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	content := make([]adfParagraph, 0)
	var cur []adfInline
	flush := func() {
		if len(cur) == 0 || len(content) >= jiraMaxADFParagraphs {
			cur = nil
			return
		}
		content = append(content, adfParagraph{
			Type:    "paragraph",
			Content: cur,
		})
		cur = nil
	}
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			if len(content) >= jiraMaxADFParagraphs {
				break
			}
			continue
		}
		if len(cur) > 0 {
			cur = append(cur, adfInline{Type: "hardBreak"})
		}
		cur = append(cur, adfInline{Type: "text", Text: trimmed})
	}
	flush()
	if len(content) == 0 {
		content = []adfParagraph{{Type: "paragraph", Content: []adfInline{}}}
	}
	return adfDoc{
		Type:    "doc",
		Version: 1,
		Content: content,
	}
}

var errJiraPayloadTooLarge = errors.New("jira request payload exceeded maximum size")

func fitBoundedJiraPayload(text string, encode func(prefix string, truncated bool) ([]byte, error)) ([]byte, bool, error) {
	if len(text) <= jiraMaxPayloadSize {
		full, err := encode(text, false)
		if err != nil {
			return nil, false, err
		}
		if len(full) <= jiraMaxPayloadSize {
			return full, false, nil
		}
	}

	best, err := encode("", true)
	if err != nil {
		return nil, false, err
	}
	if len(best) > jiraMaxPayloadSize {
		return nil, false, errJiraPayloadTooLarge
	}

	maxLen := len(text)
	if maxLen > jiraMaxPayloadSize {
		maxLen = jiraMaxPayloadSize
	}
	lo, hi := 1, maxLen
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := truncateUTF8Bytes(text, mid)
		cb, cerr := encode(cand, true)
		if cerr == nil && len(cb) <= jiraMaxPayloadSize {
			best = cb
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, true, nil
}

func buildJiraIssuePayload(projectKey, issueType, summary, descText, dedupLabel string, includeLabels bool) ([]byte, bool, error) {
	return fitBoundedJiraPayload(descText, func(prefix string, truncated bool) ([]byte, error) {
		desc := prefix
		if truncated {
			desc += jiraDescTruncationFooter
		}
		fields := map[string]any{
			"project":     map[string]string{"key": projectKey},
			"issuetype":   map[string]string{"name": issueType},
			"summary":     summary,
			"description": buildADFDoc(desc),
		}
		if includeLabels {
			fields["labels"] = []string{dedupLabel}
		}
		return marshalJSONNoEscapeHTML(map[string]any{"fields": fields})
	})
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

type jsmADFSlot struct {
	fieldID       string
	raw           string
	isDescription bool
}

func buildJSMRequestPayload(serviceDeskID, requestTypeID, summary, descText string, omitSet map[string]bool, entries []JSMFieldEntry, em EmailContext, attachOverflowEligible bool) ([]byte, bool, bool) {
	fields := make(map[string]any, len(entries)+2)
	if !omitSet["summary"] {
		fields["summary"] = summary
	}
	slots := make([]jsmADFSlot, 0, len(entries)+1)
	if !omitSet["description"] {
		slots = append(slots, jsmADFSlot{
			fieldID:       "description",
			raw:           descText,
			isDescription: true,
		})
	}
	for _, entry := range entries {
		switch JSMFieldKind(entry.Kind) {
		case JSMFieldOption:
			fields[entry.ID] = map[string]string{"id": entry.Value}
		case JSMFieldTextField:
			tf := jiraSingleLineReplacer.Replace(ExpandTemplate(entry.Value, em))
			fields[entry.ID] = truncateRunes(strings.TrimSpace(tf), jsmMaxTextFieldRunes)
		case JSMFieldTextArea:
			slots = append(slots, jsmADFSlot{
				fieldID: entry.ID,
				raw:     ExpandTemplate(entry.Value, em),
			})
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

	encodeMap := func() ([]byte, error) {
		return marshalJSONNoEscapeHTML(map[string]any{
			"isAdfRequest":       true,
			"serviceDeskId":      serviceDeskID,
			"requestTypeId":      requestTypeID,
			"requestFieldValues": fields,
		})
	}

	if len(slots) == 0 {
		b, err := encodeMap()
		if err != nil || len(b) > jiraMaxPayloadSize {
			return nil, false, false
		}
		return b, false, true
	}

	totalRaw := 0
	for _, sl := range slots {
		totalRaw += len(sl.raw)
	}
	if totalRaw <= jiraMaxPayloadSize {
		for _, sl := range slots {
			fields[sl.fieldID] = buildADFDoc(sl.raw)
		}
		b, err := encodeMap()
		if err == nil && len(b) <= jiraMaxPayloadSize {
			return b, false, true
		}
	}

	encodeWithCap := func(capBytes int) ([]byte, bool, error) {
		overflowTrunc := false
		for _, sl := range slots {
			text := sl.raw
			if len(text) > capBytes {
				footer := jiraFieldTruncationFooter
				if sl.isDescription || attachOverflowEligible {
					footer = jiraDescTruncationFooter
					overflowTrunc = true
				}
				if capBytes > len(footer) {
					text = truncateUTF8Bytes(sl.raw, capBytes-len(footer)) + footer
				} else {
					text = truncateUTF8Bytes(sl.raw, capBytes)
				}
			}
			fields[sl.fieldID] = buildADFDoc(text)
		}
		b, err := encodeMap()
		return b, overflowTrunc, err
	}

	base, baseOverflowTrunc, err := encodeWithCap(0)
	if err != nil || len(base) > jiraMaxPayloadSize {
		return nil, false, false
	}

	lo, hi := 0, jiraMaxPayloadSize
	best := base
	bestOverflowTrunc := baseOverflowTrunc
	for lo <= hi {
		mid := (lo + hi) / 2
		cb, overflowTrunc, cerr := encodeWithCap(mid)
		if cerr == nil && len(cb) <= jiraMaxPayloadSize {
			best = cb
			bestOverflowTrunc = overflowTrunc
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, bestOverflowTrunc, true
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
	deleteStaleLink bool,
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

	attachOverflowEligible := payload.AllowBody && payload.Node.IncludeBody && strings.TrimSpace(em.Body) != ""
	omitSet := make(map[string]bool, len(fieldPayload.Omit))
	for _, o := range fieldPayload.Omit {
		omitSet[o] = true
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
			res := DeliverResult{
				ExternalURL:      resolved.browseBase + "/browse/" + existingKey,
				DeliveryKind:     "create",
				TargetIssueKey:   existingKey,
				ThreadLinkUpsert: jiraThreadLinkUpsert(payload, em, resolved, projectKey, existingKey, true),
				DeleteStaleLink:  deleteStaleLink,
				ConnErrorClass:   ConnErrNone,
			}
			if attachOverflowEligible {
				summary, descText := expandJiraSummaryAndDesc(payload, em)
				if _, overflowTrunc, ok := buildJSMRequestPayload(serviceDeskID, requestTypeID, summary, descText, omitSet, fieldPayload.Fields, em, attachOverflowEligible); ok && overflowTrunc {
					res.OverflowBody = jiraOverflowBodyBytes(em.Body)
					res.OverflowIsJSM = true
					res.OverflowServiceDeskID = serviceDeskID
				}
			}
			return res, nil
		}
	}

	summary, descText := expandJiraSummaryAndDesc(payload, em)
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

	rawBody, overflowTrunc, ok := buildJSMRequestPayload(serviceDeskID, requestTypeID, summary, descText, omitSet, fieldPayload.Fields, em, attachOverflowEligible)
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

	res := DeliverResult{
		ExternalURL:      resolved.browseBase + "/browse/" + issueKey,
		DeliveryKind:     "create",
		TargetIssueKey:   issueKey,
		ThreadLinkUpsert: jiraThreadLinkUpsert(payload, em, resolved, projectKey, issueKey, true),
		DeleteStaleLink:  deleteStaleLink,
		ConnErrorClass:   ConnErrNone,
	}
	if overflowTrunc && attachOverflowEligible {
		res.OverflowBody = jiraOverflowBodyBytes(em.Body)
		res.OverflowIsJSM = true
		res.OverflowServiceDeskID = serviceDeskID
	}
	return res, nil
}

func jiraCommentURL(browseBase, issueKey, commentID string) string {
	base := browseBase + "/browse/" + issueKey
	trimmed := strings.TrimSpace(commentID)
	if jiraNumericIDRe.MatchString(trimmed) {
		return base + "?focusedCommentId=" + trimmed
	}
	return base
}

func parseCommentID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
		return strings.TrimSpace(n.String())
	}
	return ""
}

func extractADFOrPlainText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b strings.Builder
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case string:
			b.WriteString(n)
		case map[string]any:
			switch n["type"] {
			case "text":
				if t, ok := n["text"].(string); ok {
					b.WriteString(t)
				}
			case "hardBreak":
				b.WriteByte('\n')
			}
			if c, ok := n["content"]; ok {
				walk(c)
			}
		case []any:
			for _, item := range n {
				walk(item)
			}
		}
	}
	walk(v)
	return b.String()
}

func classifyJiraCommentStatus(code int, hdr http.Header) (DeliverResult, error) {
	switch code {
	case http.StatusNotFound, http.StatusBadRequest, http.StatusForbidden:
		msg := "issue unavailable, closed, or account cannot add internal notes"
		return DeliverResult{
			Permanent:      true,
			ConnErrorClass: ConnErrNone,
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

func classifyJiraPreCheckError(err error) (DeliverResult, error) {
	if errors.Is(err, ErrInvalidConfig) {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	var hse *httpStatusError
	if errors.As(err, &hse) {
		return classifyJiraCommentStatus(hse.status, hse.hdr)
	}
	if errors.Is(err, ErrBlockedAddress) || errors.Is(err, ErrRedirectRefused) ||
		errors.Is(err, ErrURLNotAllowed) || errors.Is(err, ErrTimeout) ||
		errors.Is(err, ErrTransport) || errors.Is(err, ErrResponseTooLarge) {
		return scrubTransportResult(err, "jira")
	}
	return DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: err.Error()}, err
}

func (p *jiraProvider) lookupIssueProjectType(ctx context.Context, client *SafeHTTPClient, resolved jiraResolvedConfig, issueKey string) (string, string, error) {
	preCtx, cancel := context.WithTimeout(ctx, jiraPreCheckTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(preCtx, http.MethodGet, resolved.jiraBase+"/issue/"+url.PathEscape(issueKey)+"?fields=project", nil)
	if err != nil {
		return "", "", ErrInvalidConfig
	}
	req.Header.Set("Authorization", resolved.auth)
	req.Header.Set("Accept", "application/json")

	resp, err := client.DoWithMaxBody(req, defaultMaxBodyBytes)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", "", &httpStatusError{status: resp.StatusCode, hdr: resp.Header}
	}
	var doc struct {
		Key    string `json:"key"`
		Fields struct {
			Project struct {
				ProjectTypeKey string `json:"projectTypeKey"`
			} `json:"project"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(resp.Body, &doc); err != nil {
		return "", "", errors.New("jira issue project type lookup returned invalid response")
	}
	canonicalKey := issueKey
	if k := strings.TrimSpace(doc.Key); k != "" {
		if !jiraIssueKeyRe.MatchString(k) {
			return "", "", errors.New("jira issue project type lookup returned invalid issue key")
		}
		canonicalKey = k
	}
	projectType := strings.TrimSpace(doc.Fields.Project.ProjectTypeKey)
	if projectType == "" {
		return "", "", errors.New("jira issue project type unavailable")
	}
	return canonicalKey, projectType, nil
}

func (p *jiraProvider) findExistingComment(ctx context.Context, client *SafeHTTPClient, resolved jiraResolvedConfig, issueKey, refToken string, allowJSMFallback bool) (string, bool, DeliverResult, error) {
	v3Ctx, v3Cancel := context.WithTimeout(ctx, jiraCommentDedupTimeout)
	v3URL := resolved.jiraBase + "/issue/" + url.PathEscape(issueKey) + "/comment?orderBy=-created&maxResults=10"
	req, err := http.NewRequestWithContext(v3Ctx, http.MethodGet, v3URL, nil)
	if err != nil {
		v3Cancel()
		return "", false, DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	req.Header.Set("Authorization", resolved.auth)
	req.Header.Set("Accept", "application/json")

	resp, err := client.DoWithMaxBody(req, maxAllowedResponseBodyBytes)
	v3Cancel()
	if err != nil {
		dr, serr := scrubTransportResult(err, "jira")
		return "", false, dr, serr
	}

	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		var out struct {
			Comments []struct {
				ID   json.RawMessage `json:"id"`
				Body any             `json:"body"`
			} `json:"comments"`
		}
		if err := json.Unmarshal(resp.Body, &out); err != nil {
			msg := "jira comment list returned invalid response"
			return "", false, DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: msg}, errors.New(msg)
		}
		for _, c := range out.Comments {
			if strings.Contains(extractADFOrPlainText(c.Body), refToken) {
				return parseCommentID(c.ID), true, DeliverResult{}, nil
			}
		}
		return "", false, DeliverResult{}, nil
	}

	if resp.StatusCode != http.StatusForbidden || !allowJSMFallback {
		dr, cerr := classifyJiraCommentStatus(resp.StatusCode, resp.Header)
		return "", false, dr, cerr
	}

	jsmCtx, jsmCancel := context.WithTimeout(ctx, jiraCommentDedupJSMTotalTimeout)
	defer jsmCancel()

	start := 0
	for page := 0; page < jiraCommentDedupJSMMaxPages; page++ {
		pageCtx, pageCancel := context.WithTimeout(jsmCtx, jiraCommentDedupTimeout)
		jsmURL := resolved.jsmBase + "/request/" + url.PathEscape(issueKey) +
			"/comment?internal=true&public=false&start=" + strconv.Itoa(start) +
			"&limit=" + strconv.Itoa(jiraCommentDedupJSMPageLimit)
		jreq, jerr := http.NewRequestWithContext(pageCtx, http.MethodGet, jsmURL, nil)
		if jerr != nil {
			pageCancel()
			return "", false, DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
		}
		jreq.Header.Set("Authorization", resolved.auth)
		jreq.Header.Set("Accept", "application/json")
		jresp, jerr := client.DoWithMaxBody(jreq, maxAllowedResponseBodyBytes)
		pageCancel()
		if jerr != nil {
			dr, serr := scrubTransportResult(jerr, "jira")
			return "", false, dr, serr
		}
		if jresp.StatusCode < 200 || jresp.StatusCode > 299 {
			dr, cerr := classifyJiraCommentStatus(jresp.StatusCode, jresp.Header)
			return "", false, dr, cerr
		}
		var pageDoc struct {
			IsLastPage bool `json:"isLastPage"`
			Values     []struct {
				ID   json.RawMessage `json:"id"`
				Body any             `json:"body"`
			} `json:"values"`
		}
		if err := json.Unmarshal(jresp.Body, &pageDoc); err != nil {
			msg := "jsm comment list returned invalid response"
			return "", false, DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: msg}, errors.New(msg)
		}
		for _, v := range pageDoc.Values {
			if strings.Contains(extractADFOrPlainText(v.Body), refToken) {
				return parseCommentID(v.ID), true, DeliverResult{}, nil
			}
		}
		if pageDoc.IsLastPage || len(pageDoc.Values) == 0 {
			break
		}
		start += len(pageDoc.Values)
	}
	return "", false, DeliverResult{}, nil
}

func selectCommentReplyBody(em EmailContext) string {
	if em.IncludeBody {
		if u := strings.TrimSpace(sanitizeText(em.UniqueBody)); u != "" {
			return u
		}
		if b := strings.TrimSpace(sanitizeText(em.Body)); b != "" {
			return b
		}
	}
	return strings.TrimSpace(sanitizeText(em.BodyPreview))
}

func buildCommentHeaderLines(em EmailContext, escapeWiki bool) string {
	lines := []string{jiraCommentProvenance}
	if from := truncateRunes(formatJiraEmailFrom(em), jiraMaxSummaryRune); from != "" {
		if escapeWiki {
			from = EscapeJiraWikiMarkup(from)
		}
		lines = append(lines, "From: "+from)
	}
	if !em.ReceivedAt.IsZero() {
		lines = append(lines, "Date: "+em.ReceivedAt.UTC().Format(time.RFC3339))
	}
	if subj := truncateRunes(sanitizeJiraHeaderValue(em.Subject), jiraMaxSummaryRune); subj != "" {
		if escapeWiki {
			subj = EscapeJiraWikiMarkup(subj)
		}
		lines = append(lines, "Subject: "+subj)
	}
	if IsAllowedOWALink(em.WebLink) {
		lines = append(lines, "Link: "+em.WebLink)
	}
	return strings.Join(lines, "\n")
}

func formatCommentBody(header, body, truncNotice, footer string) string {
	if body != "" {
		return header + "\n\n" + body + truncNotice + footer
	}
	return header + truncNotice + footer
}

// BuildJiraCommentPreview renders the plain-text preview of a Jira or JSM
// thread-linked reply comment using the same provenance and header format
// as live comment delivery.
func BuildJiraCommentPreview(em EmailContext) string {
	header := buildCommentHeaderLines(em, false)
	body := selectCommentReplyBody(em)
	return formatCommentBody(header, body, "", "")
}

func buildJSMCommentPayload(em EmailContext, refToken string) ([]byte, error) {
	header := buildCommentHeaderLines(em, true)
	footer := "\n\n" + refToken
	rawReply := selectCommentReplyBody(em)

	// Truncation occurs before EscapeJiraWikiMarkup so escape pairs are never split.
	out, _, err := fitBoundedJiraPayload(rawReply, func(prefix string, truncated bool) ([]byte, error) {
		truncNotice := ""
		if truncated {
			truncNotice = jiraCommentTruncationFooter
		}
		body := formatCommentBody(header, EscapeJiraWikiMarkup(prefix), truncNotice, footer)
		return marshalJSONNoEscapeHTML(map[string]any{
			"body":   body,
			"public": false,
		})
	})
	return out, err
}

func buildStandardJiraCommentPayload(em EmailContext, refToken string) ([]byte, error) {
	header := buildCommentHeaderLines(em, false)
	footer := "\n\n" + refToken
	rawReply := selectCommentReplyBody(em)

	out, _, err := fitBoundedJiraPayload(rawReply, func(prefix string, truncated bool) ([]byte, error) {
		truncNotice := ""
		if truncated {
			truncNotice = jiraCommentTruncationFooter
		}
		text := formatCommentBody(header, prefix, truncNotice, footer)
		return marshalJSONNoEscapeHTML(map[string]any{
			"body": buildADFDoc(text),
		})
	})
	return out, err
}

func (p *jiraProvider) deliverJiraComment(
	ctx context.Context,
	client *SafeHTTPClient,
	resolved jiraResolvedConfig,
	projectKey string,
	hasRT bool,
	em EmailContext,
	payload DeliveryPayload,
	attempt int,
) (DeliverResult, error) {
	issueKey := strings.TrimSpace(payload.ThreadLink.IssueKey)
	if !jiraIssueKeyRe.MatchString(issueKey) {
		msg := "invalid linked jira issue key"
		return DeliverResult{Permanent: true, ConnErrorClass: ConnErrNone, ScrubbedError: msg}, errors.New(msg)
	}

	useJSM := payload.ThreadLink.IsJSM || hasRT
	if !useJSM {
		canonicalKey, projectType, err := p.lookupIssueProjectType(ctx, client, resolved, issueKey)
		if err != nil {
			return classifyJiraPreCheckError(err)
		}
		issueKey = canonicalKey
		if strings.EqualFold(projectType, "service_desk") {
			useJSM = true
		}
	}

	refToken := jiraCommentRef(em.DeliveryID, em.ImmutableMsgID, payload.Node.NodeID)

	if attempt > 0 || payload.PriorClaimed {
		foundID, found, dr, err := p.findExistingComment(ctx, client, resolved, issueKey, refToken, useJSM)
		if err != nil {
			return dr, err
		}
		if found {
			return DeliverResult{
				ExternalURL:      jiraCommentURL(resolved.browseBase, issueKey, foundID),
				DeliveryKind:     "comment",
				TargetIssueKey:   issueKey,
				ThreadLinkUpsert: jiraThreadLinkUpsert(payload, em, resolved, projectKey, issueKey, useJSM),
				ConnErrorClass:   ConnErrNone,
			}, nil
		}
	}

	var rawBody []byte
	var postURL string
	var berr error
	if useJSM {
		rawBody, berr = buildJSMCommentPayload(em, refToken)
		postURL = resolved.jsmBase + "/request/" + url.PathEscape(issueKey) + "/comment"
	} else {
		rawBody, berr = buildStandardJiraCommentPayload(em, refToken)
		postURL = resolved.jiraBase + "/issue/" + url.PathEscape(issueKey) + "/comment"
	}
	if berr != nil {
		msg := "failed to build jira comment payload"
		return DeliverResult{Permanent: true, ConnErrorClass: ConnErrNone, ScrubbedError: msg}, errors.New(msg)
	}

	postCtx, cancel := context.WithTimeout(ctx, jiraCommentPostTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, postURL, bytes.NewReader(rawBody))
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
			msg := "jira comment response unreadable: " + rbe.err.Error()
			return DeliverResult{
				Permanent:      false,
				ConnErrorClass: ConnErrTransient,
				ScrubbedError:  msg,
			}, errors.New(msg)
		}
		return scrubTransportResult(err, "jira")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return classifyJiraCommentStatus(resp.StatusCode, resp.Header)
	}

	var created struct {
		ID        json.RawMessage `json:"id"`
		JSDPublic *bool           `json:"jsdPublic"`
	}
	if err := json.Unmarshal(resp.Body, &created); err != nil {
		msg := "jira comment returned invalid response"
		return DeliverResult{
			Permanent:      false,
			ConnErrorClass: ConnErrTransient,
			ScrubbedError:  msg,
		}, errors.New(msg)
	}
	if !useJSM && created.JSDPublic != nil && *created.JSDPublic {
		p.log(ctx).Info("jira v3 comment returned jsdPublic on non-service-desk project",
			"project_key", projectKey,
			"issue_key", issueKey,
			"delivery_id", em.DeliveryID,
		)
	}

	commentID := parseCommentID(created.ID)
	return DeliverResult{
		ExternalURL:      jiraCommentURL(resolved.browseBase, issueKey, commentID),
		DeliveryKind:     "comment",
		TargetIssueKey:   issueKey,
		ThreadLinkUpsert: jiraThreadLinkUpsert(payload, em, resolved, projectKey, issueKey, useJSM),
		ConnErrorClass:   ConnErrNone,
	}, nil
}

func buildOverflowMultipart(filename string, body []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	hdr.Set("Content-Type", "text/plain; charset=utf-8")
	part, err := mw.CreatePart(hdr)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(body); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// AttachOverflowBody uploads a best-effort plain-text overflow email body attachment
// after issue creation commits. JSM issues use JSM's private 2-step temporary attachment
// API exclusively and never fall back to Jira v3 attachments.
func (p *jiraProvider) AttachOverflowBody(
	ctx context.Context,
	client *SafeHTTPClient,
	configJSON, secretsJSON []byte,
	issueKey string,
	isJSM bool,
	serviceDeskID string,
	body []byte,
) error {
	if client == nil {
		return ErrTransport
	}
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return err
	}
	if !jiraIssueKeyRe.MatchString(issueKey) {
		return errors.New("jira: invalid issue key")
	}
	if len(body) == 0 {
		return nil
	}
	if isJSM && !jiraNumericIDRe.MatchString(serviceDeskID) {
		return ErrInvalidNodeParams
	}

	if !isJSM {
		_, projectType, err := p.lookupIssueProjectType(ctx, client, resolved, issueKey)
		if err != nil {
			var hse *httpStatusError
			if errors.As(err, &hse) {
				return fmt.Errorf("jira issue project type lookup returned HTTP %d", hse.status)
			}
			return err
		}
		if projectType == "" || strings.EqualFold(projectType, "service_desk") {
			return errors.New("jira overflow attachment refused for service desk project")
		}
	}

	filename := "email-body-" + issueKey + ".txt"
	mpBody, contentType, err := buildOverflowMultipart(filename, body)
	if err != nil {
		return err
	}

	if isJSM {
		step1URL := resolved.jsmBase + "/servicedesk/" + url.PathEscape(serviceDeskID) + "/attachTemporaryFile"
		req1, err := http.NewRequestWithContext(ctx, http.MethodPost, step1URL, bytes.NewReader(mpBody))
		if err != nil {
			return ErrInvalidConfig
		}
		req1.Header.Set("Authorization", resolved.auth)
		req1.Header.Set("Content-Type", contentType)
		req1.Header.Set("Accept", "application/json")
		req1.Header.Set("X-Atlassian-Token", "no-check")

		resp1, err := client.DoWithMaxBody(req1, defaultMaxBodyBytes)
		if err != nil {
			return err
		}
		if resp1.StatusCode < 200 || resp1.StatusCode > 299 {
			return fmt.Errorf("jira temporary attachment returned HTTP %d", resp1.StatusCode)
		}
		var tempDoc struct {
			TemporaryAttachments []struct {
				TemporaryAttachmentID string `json:"temporaryAttachmentId"`
			} `json:"temporaryAttachments"`
		}
		if err := json.Unmarshal(resp1.Body, &tempDoc); err != nil || len(tempDoc.TemporaryAttachments) == 0 {
			return errors.New("jira temporary attachment returned invalid response")
		}
		tempID := strings.TrimSpace(tempDoc.TemporaryAttachments[0].TemporaryAttachmentID)
		if tempID == "" {
			return errors.New("jira temporary attachment missing id")
		}

		finBody, err := marshalJSONNoEscapeHTML(map[string]any{
			"temporaryAttachmentIds": []string{tempID},
			"public":                 false,
		})
		if err != nil {
			return err
		}
		step2URL := resolved.jsmBase + "/request/" + url.PathEscape(issueKey) + "/attachment"
		req2, err := http.NewRequestWithContext(ctx, http.MethodPost, step2URL, bytes.NewReader(finBody))
		if err != nil {
			return ErrInvalidConfig
		}
		req2.Header.Set("Authorization", resolved.auth)
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Accept", "application/json")

		resp2, err := client.DoWithMaxBody(req2, defaultMaxBodyBytes)
		if err != nil {
			return err
		}
		if resp2.StatusCode < 200 || resp2.StatusCode > 299 {
			return fmt.Errorf("jira finalize attachment returned HTTP %d", resp2.StatusCode)
		}
		return nil
	}

	attURL := resolved.jiraBase + "/issue/" + url.PathEscape(issueKey) + "/attachments"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, attURL, bytes.NewReader(mpBody))
	if err != nil {
		return ErrInvalidConfig
	}
	req.Header.Set("Authorization", resolved.auth)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Atlassian-Token", "no-check")

	resp, err := client.DoWithMaxBody(req, defaultMaxBodyBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("jira attachment returned HTTP %d", resp.StatusCode)
	}
	return nil
}
