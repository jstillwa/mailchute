package integration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	webhookAuthHMAC      = "hmac"
	webhookAuthBearer    = "bearer"
	webhookKeyBytes      = 32
	webhookSecretPfx     = "whsec_"
	webhookMaxPayloadCap = 64 << 10
)

type webhookConfig struct {
	Origin   string `json:"origin"`
	AuthMode string `json:"auth_mode"`
}

type webhookSecrets struct {
	URL         string `json:"url"`
	HMACKey     string `json:"hmac_key,omitempty"`
	BearerToken string `json:"bearer_token,omitempty"`
}

type webhookProvider struct {
	allowedHosts []string
}

// NewWebhookProvider returns a Provider for outbound HTTPS webhooks restricted to allowedHosts.
func NewWebhookProvider(allowedHosts []string) Provider {
	hosts := make([]string, 0, len(allowedHosts))
	for _, h := range allowedHosts {
		trimmed := strings.ToLower(strings.TrimSpace(h))
		if trimmed == "" {
			continue
		}
		if trimmed == "*" {
			hosts = append(hosts, "*")
			continue
		}
		if strings.HasPrefix(trimmed, "*.") {
			suffix := strings.TrimRight(strings.TrimPrefix(trimmed, "*."), ".")
			if suffix == "" || strings.Contains(suffix, "*") || strings.Contains(suffix, "..") {
				continue
			}
			hosts = append(hosts, "*."+suffix)
			continue
		}
		if strings.Contains(trimmed, "*") {
			continue
		}
		if n := normalizeHost(trimmed); n != "" {
			hosts = append(hosts, n)
		}
	}
	return &webhookProvider{allowedHosts: hosts}
}

func (p *webhookProvider) ID() string          { return "webhook" }
func (p *webhookProvider) DisplayName() string { return "Webhook" }

func (p *webhookProvider) hostAllowed(host string) bool {
	h := normalizeHost(host)
	for _, pattern := range p.allowedHosts {
		if pattern == "*" {
			return true
		}
		if strings.HasPrefix(pattern, "*.") {
			suffix := pattern[1:]
			if len(h) > len(suffix) && strings.HasSuffix(h, suffix) {
				return true
			}
			continue
		}
		if h == pattern {
			return true
		}
	}
	return false
}

func parseWebhookURL(raw string) (*url.URL, error) {
	u, _, err := parseSafeHTTPSURL(raw)
	if err != nil {
		return nil, ErrInvalidConfig
	}
	return u, nil
}

func (p *webhookProvider) ValidateConnection(in ConnectionInput) (ValidatedConnection, error) {
	if len(p.allowedHosts) == 0 {
		return ValidatedConnection{}, ErrProviderDisabled
	}
	if err := validateConnectionName(in.Name); err != nil {
		return ValidatedConnection{}, err
	}

	var prevCfg webhookConfig
	var prevSec webhookSecrets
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

	rawURL := strings.TrimSpace(in.URL.Reveal())
	if rawURL == "" && isUpdate {
		rawURL = prevSec.URL
	}
	u, err := parseWebhookURL(rawURL)
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	if !p.hostAllowed(u.Hostname()) {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	origin := urlOrigin(u)

	mode := strings.ToLower(strings.TrimSpace(in.AuthMode))
	if mode == "" {
		if isUpdate && prevCfg.AuthMode != "" {
			mode = prevCfg.AuthMode
		} else {
			mode = webhookAuthHMAC
		}
	}
	if mode != webhookAuthHMAC && mode != webhookAuthBearer {
		return ValidatedConnection{}, ErrInvalidConfig
	}

	urlChanged := isUpdate && (prevSec.URL == "" || rawURL != prevSec.URL)
	originChanged := isUpdate && (prevCfg.Origin == "" || origin != prevCfg.Origin)
	modeChanged := isUpdate && (prevCfg.AuthMode == "" || mode != prevCfg.AuthMode)
	needFresh := urlChanged || originChanged || modeChanged

	sec := webhookSecrets{URL: rawURL}
	var oneTime string

	switch mode {
	case webhookAuthHMAC:
		if needFresh && !in.RotateSecret {
			return ValidatedConnection{}, ErrFreshCredentialRequired
		}
		if !isUpdate || in.RotateSecret || prevSec.HMACKey == "" {
			var rawKey [webhookKeyBytes]byte
			if _, err := io.ReadFull(rand.Reader, rawKey[:]); err != nil {
				return ValidatedConnection{}, errors.New("integration: failed to generate webhook secret")
			}
			b64 := base64.StdEncoding.EncodeToString(rawKey[:])
			sec.HMACKey = b64
			oneTime = webhookSecretPfx + b64
		} else {
			sec.HMACKey = prevSec.HMACKey
		}
	case webhookAuthBearer:
		freshTok := strings.TrimSpace(in.BearerToken.Reveal())
		for _, r := range freshTok {
			if r < 0x20 || r == 0x7f {
				return ValidatedConnection{}, ErrInvalidConfig
			}
		}
		if needFresh {
			if freshTok == "" {
				return ValidatedConnection{}, ErrFreshCredentialRequired
			}
			sec.BearerToken = freshTok
		} else if freshTok != "" {
			sec.BearerToken = freshTok
		} else if isUpdate && prevSec.BearerToken != "" {
			sec.BearerToken = prevSec.BearerToken
		} else {
			return ValidatedConnection{}, ErrInvalidConfig
		}
	}

	cfgBytes, err := json.Marshal(webhookConfig{Origin: origin, AuthMode: mode})
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	secBytes, err := json.Marshal(sec)
	if err != nil {
		return ValidatedConnection{}, ErrInvalidConfig
	}
	return ValidatedConnection{
		Origin:        origin,
		ConfigJSON:    cfgBytes,
		SecretsJSON:   secBytes,
		OneTimeSecret: oneTime,
	}, nil
}

func (p *webhookProvider) ValidateNodeParams(params map[string]string) error {
	if len(params) > 0 {
		return fmt.Errorf("%w: webhook nodes do not accept parameters", ErrInvalidNodeParams)
	}
	return nil
}

func (p *webhookProvider) TestConnection(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte) (TestResult, error) {
	if client == nil {
		return TestResult{}, ErrTransport
	}
	var cfg webhookConfig
	var sec webhookSecrets
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return TestResult{}, ErrInvalidConfig
	}
	body := []byte(`{"event":"mailchute.test","occurred_at":"` + time.Now().UTC().Format(time.RFC3339) + `"}`)
	req, err := p.buildRequest(ctx, cfg, sec, "test", body)
	if err != nil {
		return TestResult{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return TestResult{OK: false, Message: "webhook test failed: " + err.Error()}, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return TestResult{OK: true, Message: "webhook reachable"}, nil
	}
	res, cerr := classifyHTTPStatus(resp.StatusCode, resp.Header, "webhook")
	return TestResult{OK: false, Message: res.ScrubbedError}, cerr
}

func (p *webhookProvider) Deliver(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, payload DeliveryPayload, _ int) (DeliverResult, error) {
	if client == nil {
		return DeliverResult{ConnErrorClass: ConnErrTransient, ScrubbedError: ErrTransport.Error()}, ErrTransport
	}
	var cfg webhookConfig
	var sec webhookSecrets
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}
	if err := json.Unmarshal(secretsJSON, &sec); err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: ErrInvalidConfig.Error()}, ErrInvalidConfig
	}

	em := effectiveEmailContext(payload)
	type emailBlock struct {
		From           string `json:"from"`
		FromName       string `json:"from_name"`
		Subject        string `json:"subject"`
		BodyPreview    string `json:"body_preview"`
		Body           string `json:"body,omitempty"`
		Folder         string `json:"folder"`
		MatchedPath    string `json:"matched_path"`
		WebLink        string `json:"web_link,omitempty"`
		ReceivedAt     string `json:"received_at,omitempty"`
		ImmutableMsgID string `json:"immutable_msg_id"`
	}
	type workflowBlock struct {
		Name      string `json:"name"`
		NodeID    string `json:"node_id"`
		NodeTitle string `json:"node_title"`
	}
	type eventDoc struct {
		Event      string        `json:"event"`
		DeliveryID string        `json:"delivery_id"`
		OccurredAt string        `json:"occurred_at"`
		Email      emailBlock    `json:"email"`
		Workflow   workflowBlock `json:"workflow"`
	}

	receivedAt := ""
	if !em.ReceivedAt.IsZero() {
		receivedAt = em.ReceivedAt.UTC().Format(time.RFC3339)
	}
	webLink := ""
	if IsAllowedOWALink(em.WebLink) {
		webLink = em.WebLink
	}
	doc := eventDoc{
		Event:      "email.routed",
		DeliveryID: sanitizeText(em.DeliveryID),
		OccurredAt: time.Now().UTC().Format(time.RFC3339),
		Email: emailBlock{
			From:           sanitizeText(em.From),
			FromName:       sanitizeText(em.FromName),
			Subject:        sanitizeText(em.Subject),
			BodyPreview:    sanitizeText(em.BodyPreview),
			Body:           sanitizeText(em.Body),
			Folder:         sanitizeText(em.Folder),
			MatchedPath:    sanitizeText(em.MatchedPath),
			WebLink:        webLink,
			ReceivedAt:     receivedAt,
			ImmutableMsgID: sanitizeText(em.ImmutableMsgID),
		},
		Workflow: workflowBlock{
			Name:      sanitizeText(em.WorkflowName),
			NodeID:    sanitizeText(payload.Node.NodeID),
			NodeTitle: sanitizeText(em.NodeTitle),
		},
	}

	rawBody, err := json.Marshal(doc)
	if err != nil {
		return DeliverResult{Permanent: true, ScrubbedError: "webhook payload marshal failed"}, errors.New("webhook payload marshal failed")
	}
	if len(rawBody) > webhookMaxPayloadCap {
		for _, shrink := range []func(int){
			func(n int) { doc.Email.Body = truncateUTF8Bytes(doc.Email.Body, n) },
			func(n int) { doc.Email.BodyPreview = truncateUTF8Bytes(doc.Email.BodyPreview, n) },
			func(n int) { doc.Email.Subject = truncateUTF8Bytes(doc.Email.Subject, n) },
		} {
			if len(rawBody) <= webhookMaxPayloadCap {
				break
			}
			shrink(0)
			rawBody, _ = json.Marshal(doc)
		}
	}

	whID := em.DeliveryID
	if whID == "" {
		whID = "wh_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	req, err := p.buildRequest(ctx, cfg, sec, whID, rawBody)
	if err != nil {
		return DeliverResult{Permanent: true, ConnErrorClass: ConnErrNone, ScrubbedError: err.Error()}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return scrubTransportResult(err, "webhook")
	}
	return classifyHTTPStatus(resp.StatusCode, resp.Header, "webhook")
}

func (p *webhookProvider) buildRequest(ctx context.Context, cfg webhookConfig, sec webhookSecrets, whID string, body []byte) (*http.Request, error) {
	if len(p.allowedHosts) == 0 {
		return nil, ErrProviderDisabled
	}
	u, err := parseWebhookURL(sec.URL)
	if err != nil {
		return nil, ErrInvalidConfig
	}
	if !p.hostAllowed(u.Hostname()) {
		return nil, ErrURLNotAllowed
	}
	if cfg.Origin != "" && urlOrigin(u) != cfg.Origin {
		return nil, ErrInvalidConfig
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sec.URL, bytes.NewReader(body))
	if err != nil {
		return nil, ErrInvalidConfig
	}
	req.Header.Set("Content-Type", "application/json")
	switch cfg.AuthMode {
	case webhookAuthHMAC:
		key, err := base64.StdEncoding.DecodeString(sec.HMACKey)
		if err != nil || len(key) == 0 {
			return nil, ErrInvalidConfig
		}
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(whID + "." + ts + "."))
		mac.Write(body)
		req.Header.Set("webhook-id", whID)
		req.Header.Set("webhook-timestamp", ts)
		req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	case webhookAuthBearer:
		if sec.BearerToken == "" {
			return nil, ErrInvalidConfig
		}
		req.Header.Set("Authorization", "Bearer "+sec.BearerToken)
	default:
		return nil, ErrInvalidConfig
	}
	return req, nil
}
