package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	slackHost           = "hooks.slack.com"
	slackOrigin         = "https://hooks.slack.com"
	slackMaxPayloadSize = 64 << 10
)

var slackTriggerPathRe = regexp.MustCompile(`^/triggers/[A-Za-z0-9]+/[A-Za-z0-9]+/[A-Za-z0-9]+$`)

type slackConfig struct {
	Origin string `json:"origin"`
}

type slackSecrets struct {
	URL string `json:"url"`
}

type slackProvider struct{}

// NewSlackProvider returns a Provider for Slack Workflow Builder trigger webhooks.
func NewSlackProvider() Provider {
	return &slackProvider{}
}

func (p *slackProvider) ID() string          { return "slack" }
func (p *slackProvider) DisplayName() string { return "Slack" }

func parseSlackTriggerURL(raw string) (*url.URL, error) {
	u, host, err := parseSafeHTTPSURL(raw)
	if err != nil || u.RawQuery != "" || host != slackHost {
		return nil, ErrInvalidConfig
	}
	if !slackTriggerPathRe.MatchString(u.Path) {
		return nil, ErrInvalidConfig
	}
	return u, nil
}

func (p *slackProvider) ValidateConnection(in ConnectionInput) (ValidatedConnection, error) {
	if err := validateConnectionName(in.Name); err != nil {
		return ValidatedConnection{}, err
	}
	rawURL := strings.TrimSpace(in.URL.Reveal())
	if rawURL == "" && len(in.ExistingSecretsJSON) > 0 {
		var prev slackSecrets
		if err := json.Unmarshal(in.ExistingSecretsJSON, &prev); err != nil {
			return ValidatedConnection{}, ErrInvalidConfig
		}
		rawURL = prev.URL
	}
	if _, err := parseSlackTriggerURL(rawURL); err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	cfgBytes, err := json.Marshal(slackConfig{Origin: slackOrigin})
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	secBytes, err := json.Marshal(slackSecrets{URL: rawURL})
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	return ValidatedConnection{
		Origin:      slackOrigin,
		ConfigJSON:  cfgBytes,
		SecretsJSON: secBytes,
	}, nil
}

func (p *slackProvider) ValidateNodeParams(params map[string]string) error {
	if len(params) > 0 {
		return fmt.Errorf("%w: slack nodes do not accept parameters", ErrInvalidNodeParams)
	}
	return nil
}

func (p *slackProvider) TestConnection(ctx context.Context, client *SafeHTTPClient, _, secretsJSON []byte) (TestResult, error) {
	if client == nil {
		return TestResult{}, ErrTransport
	}
	var sec slackSecrets
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	if _, err := parseSlackTriggerURL(sec.URL); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	body, _ := json.Marshal(map[string]string{"subject": "MailChute connection test"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sec.URL, bytes.NewReader(body))
	if err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return TestResult{OK: false, Message: "slack test failed: " + err.Error()}, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		if !slackResponseOK(resp) {
			return TestResult{OK: false, Message: "slack returned ok=false"}, errors.New("slack returned ok=false")
		}
		return TestResult{OK: true, Message: "slack trigger reachable"}, nil
	}
	res, cerr := classifyHTTPStatus(resp.StatusCode, resp.Header, "slack")
	return TestResult{OK: false, Message: res.ScrubbedError}, cerr
}

func (p *slackProvider) Deliver(ctx context.Context, client *SafeHTTPClient, _, secretsJSON []byte, payload DeliveryPayload, _ int) (DeliverResult, error) {
	if client == nil {
		return DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: ErrTransport.Error()}, ErrTransport
	}
	var sec slackSecrets
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	if _, err := parseSlackTriggerURL(sec.URL); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}

	em := effectiveEmailContext(payload)
	tmpl := payload.Node.MessageTemplate
	if tmpl == "" {
		tmpl = "{{subject}}"
	}
	message := ExpandTemplate(tmpl, em)
	receivedAt := ""
	if !em.ReceivedAt.IsZero() {
		receivedAt = em.ReceivedAt.UTC().Format(time.RFC3339)
	}
	webLink := ""
	if IsAllowedOWALink(em.WebLink) {
		webLink = em.WebLink
	}

	rawFields := map[string]string{
		"from":         sanitizeText(em.From),
		"from_name":    sanitizeText(em.FromName),
		"subject":      sanitizeText(em.Subject),
		"body_preview": sanitizeText(em.BodyPreview),
		"folder":       sanitizeText(em.Folder),
		"matched_path": sanitizeText(em.MatchedPath),
		"web_link":     webLink,
		"received_at":  receivedAt,
		"message":      message,
	}
	if em.IncludeBody {
		rawFields["body"] = sanitizeText(em.Body)
	}

	rawBody := marshalSlackCapped(rawFields, slackMaxPayloadSize)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sec.URL, bytes.NewReader(rawBody))
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return scrubTransportResult(err, "slack")
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		if !slackResponseOK(resp) {
			msg := "slack returned ok=false"
			return DeliverResult{
				Permanent:      true,
				ConnErrorClass: ConnErrNone,
				ScrubbedError:  msg,
			}, errors.New(msg)
		}
		return DeliverResult{ConnErrorClass: ConnErrNone}, nil
	}
	return classifyHTTPStatus(resp.StatusCode, resp.Header, "slack")
}

func escapeSlackMrkdwn(s string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
	).Replace(s)
}

func marshalSlackCapped(raw map[string]string, maxBytes int) []byte {
	encode := func(m map[string]string) []byte {
		flat := make(map[string]string, len(m))
		for k, v := range m {
			if k == "web_link" {
				flat[k] = v
			} else {
				flat[k] = escapeSlackMrkdwn(v)
			}
		}
		b, _ := json.Marshal(flat)
		return b
	}

	b := encode(raw)
	if len(b) <= maxBytes {
		return b
	}
	for _, field := range []string{"body", "message", "body_preview", "subject", "matched_path", "folder", "from_name", "from"} {
		v, ok := raw[field]
		if !ok || v == "" {
			continue
		}
		lo, hi := 0, len(v)
		best := ""
		fits := false
		for lo <= hi {
			mid := (lo + hi) / 2
			raw[field] = truncateUTF8Bytes(v, mid)
			cand := encode(raw)
			if len(cand) <= maxBytes {
				best = raw[field]
				fits = true
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		raw[field] = best
		b = encode(raw)
		if fits && len(b) <= maxBytes {
			return b
		}
	}
	return b
}

func slackResponseOK(resp *HTTPResponse) bool {
	if resp == nil || resp.Truncated || len(bytes.TrimSpace(resp.Body)) == 0 {
		return false
	}
	var res struct {
		OK *bool `json:"ok"`
	}
	if err := json.Unmarshal(resp.Body, &res); err != nil || res.OK == nil {
		return false
	}
	return *res.OK
}
