package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var teamsDNSLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

const (
	teamsMaxURLLen      = 2048
	teamsMaxPayloadSize = 24 << 10
	teamsTriggerSuffix  = "/triggers/manual/paths/invoke"
)

var teamsAllowedHostSuffixes = []string{
	".environment.api.powerplatform.com",
	".environment.api.gov.powerplatform.microsoft.us",
	".environment.api.appsplatform.us",
}

type teamsConfig struct {
	Origin string `json:"origin"`
}

type teamsSecrets struct {
	URL string `json:"url"`
}

type teamsProvider struct{}

// NewTeamsProvider returns a Provider for Microsoft Teams Power Automate workflow triggers.
func NewTeamsProvider() Provider {
	return &teamsProvider{}
}

func (p *teamsProvider) ID() string          { return "teams" }
func (p *teamsProvider) DisplayName() string { return "Microsoft Teams" }

func parseTeamsURL(raw string) (*url.URL, error) {
	if len(raw) > teamsMaxURLLen {
		return nil, ErrInvalidConfig
	}
	u, host, err := parseSafeHTTPSURL(raw)
	if err != nil {
		return nil, ErrInvalidConfig
	}
	var matchedSuffix string
	for _, suffix := range teamsAllowedHostSuffixes {
		if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
			matchedSuffix = suffix
			break
		}
	}
	if matchedSuffix == "" {
		return nil, ErrInvalidConfig
	}
	prefix := strings.TrimSuffix(host, matchedSuffix)
	if prefix == "" || strings.HasPrefix(prefix, ".") || strings.HasSuffix(prefix, ".") {
		return nil, ErrInvalidConfig
	}
	for _, label := range strings.Split(prefix, ".") {
		if !teamsDNSLabelRe.MatchString(label) {
			return nil, ErrInvalidConfig
		}
	}
	if !strings.HasSuffix(u.Path, teamsTriggerSuffix) || !strings.HasSuffix(u.EscapedPath(), teamsTriggerSuffix) {
		return nil, ErrInvalidConfig
	}
	for _, p := range []string{u.Path, u.EscapedPath(), u.RawPath} {
		if p == "" {
			continue
		}
		if !strings.HasSuffix(p, teamsTriggerSuffix) {
			return nil, ErrInvalidConfig
		}
		lower := strings.ToLower(p)
		if strings.Contains(lower, "//") || strings.Contains(lower, `\`) ||
			strings.Contains(lower, "%2f") || strings.Contains(lower, "%3f") || strings.Contains(lower, "%23") {
			return nil, ErrInvalidConfig
		}
		prefix := strings.TrimSuffix(lower, teamsTriggerSuffix)
		for _, seg := range strings.Split(prefix, "/") {
			if seg == ".." || seg == "%2e%2e" || seg == ".%2e" || seg == "%2e." {
				return nil, ErrInvalidConfig
			}
		}
	}
	return u, nil
}

func (p *teamsProvider) ValidateConnection(in ConnectionInput) (ValidatedConnection, error) {
	if err := validateConnectionName(in.Name); err != nil {
		return ValidatedConnection{}, err
	}
	rawURL := strings.TrimSpace(in.URL.Reveal())
	if rawURL == "" && len(in.ExistingSecretsJSON) > 0 {
		var prev teamsSecrets
		if err := json.Unmarshal(in.ExistingSecretsJSON, &prev); err != nil {
			return ValidatedConnection{}, ErrInvalidConfig
		}
		rawURL = prev.URL
	}
	u, err := parseTeamsURL(rawURL)
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	origin := urlOrigin(u)
	cfgBytes, err := json.Marshal(teamsConfig{Origin: origin})
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	secBytes, err := json.Marshal(teamsSecrets{URL: rawURL})
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	return ValidatedConnection{
		Origin:      origin,
		ConfigJSON:  cfgBytes,
		SecretsJSON: secBytes,
	}, nil
}

func (p *teamsProvider) ValidateNodeParams(params map[string]string) error {
	if len(params) > 0 {
		return fmt.Errorf("%w: teams nodes do not accept parameters", ErrInvalidNodeParams)
	}
	return nil
}

func (p *teamsProvider) TestConnection(ctx context.Context, client *SafeHTTPClient, _, secretsJSON []byte) (TestResult, error) {
	if client == nil {
		return TestResult{}, ErrTransport
	}
	var sec teamsSecrets
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	if _, err := parseTeamsURL(sec.URL); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	body := buildTeamsCard("MailChute Test", "Connection test from MailChute.", "")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sec.URL, bytes.NewReader(body))
	if err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return TestResult{OK: false, Message: "teams test failed: " + err.Error()}, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return TestResult{OK: true, Message: "teams workflow reachable"}, nil
	}
	res, cerr := classifyHTTPStatus(resp.StatusCode, resp.Header, "teams")
	return TestResult{OK: false, Message: res.ScrubbedError}, cerr
}

func (p *teamsProvider) Deliver(ctx context.Context, client *SafeHTTPClient, _, secretsJSON []byte, payload DeliveryPayload, _ int) (DeliverResult, error) {
	if client == nil {
		return DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: ErrTransport.Error()}, ErrTransport
	}
	var sec teamsSecrets
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	u, err := parseTeamsURL(sec.URL)
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}

	em := effectiveEmailContext(payload)
	title := ExpandTemplate(orDefault(payload.Node.TitleTemplate, "{{subject}}"), em)
	message := ExpandTemplate(orDefault(payload.Node.MessageTemplate, "{{body_preview}}"), em)
	openURL := ""
	if IsAllowedOWALink(em.WebLink) {
		openURL = em.WebLink
	}
	body := buildTeamsCard(title, message, openURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return scrubTransportResult(err, "teams")
	}
	return classifyHTTPStatus(resp.StatusCode, resp.Header, "teams")
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func escapeTeamsMarkdown(s string) string {
	return strings.NewReplacer(
		`\`, `\\`,
		`[`, `\[`,
		`]`, `\]`,
		`(`, `\(`,
		`)`, `\)`,
		`<`, `＜`,
		`>`, `＞`,
		`*`, `\*`,
		`_`, `\_`,
		"`", "\\`",
	).Replace(s)
}

func buildTeamsCard(rawTitle, rawMessage, openURL string) []byte {
	encode := func(t, m string) []byte {
		body := []map[string]any{
			{
				"type":   "TextBlock",
				"text":   escapeTeamsMarkdown(t),
				"weight": "Bolder",
				"size":   "Medium",
				"wrap":   true,
			},
			{
				"type": "TextBlock",
				"text": escapeTeamsMarkdown(m),
				"wrap": true,
			},
		}
		content := map[string]any{
			"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
			"type":    "AdaptiveCard",
			"version": "1.4",
			"body":    body,
		}
		if openURL != "" {
			content["actions"] = []map[string]any{
				{
					"type":  "Action.OpenUrl",
					"title": "Open in Outlook",
					"url":   openURL,
				},
			}
		}
		envelope := map[string]any{
			"type": "message",
			"attachments": []map[string]any{
				{
					"contentType": "application/vnd.microsoft.card.adaptive",
					"content":     content,
				},
			},
		}
		b, _ := json.Marshal(envelope)
		return b
	}

	b := encode(rawTitle, rawMessage)
	if len(b) <= teamsMaxPayloadSize {
		return b
	}
	shrink := func(fixed, target string) (string, []byte, bool) {
		lo, hi := 0, len(target)
		best := ""
		fits := false
		for lo <= hi {
			mid := (lo + hi) / 2
			cand := truncateUTF8Bytes(target, mid)
			cb := encode(fixed, cand)
			if len(cb) <= teamsMaxPayloadSize {
				best = cand
				fits = true
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		return best, encode(fixed, best), fits
	}
	msg, out, fits := shrink(rawTitle, rawMessage)
	if fits {
		return out
	}
	lo, hi := 0, len(rawTitle)
	bestTitle := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := truncateUTF8Bytes(rawTitle, mid)
		if len(encode(cand, msg)) <= teamsMaxPayloadSize {
			bestTitle = cand
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return encode(bestTitle, msg)
}
