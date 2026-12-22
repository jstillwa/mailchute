// Package coach provides the "Make this better" Jev prompt coach and
// synthetic path-coverage test deck generator backed by an OpenAI-compatible
// LLM gateway (e.g. Bifrost, OpenAI, LiteLLM), or an offline deterministic
// coach in devmode builds.
package coach

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	DefaultHTTPTimeout    = 30 * time.Second
	DefaultCoachModel     = "anthropic/claude-sonnet-5-5"
	chatCompletionsSuffix = "/v1/chat/completions"

	MaxResponseBytes      = 1 << 20 // 1 MiB
	MaxErrorBodyBytes     = 64 << 10
	MaxSampleEmails       = 12
	MaxSampleIDRunes      = 64
	MaxSampleNameRunes    = 120
	MaxSampleEmailRunes   = 254
	MaxSampleSubjectRunes = 200
	MaxSampleBodyRunes    = 2000
	MaxSamplePathRunes    = 200
	MaxSampleBinRunes     = 255
	MaxNotesCount         = 16
	MaxNoteRunes          = 500
)

var (
	ErrCoachBusy       = errors.New("coach: request already in flight for user")
	ErrUntrustedURL    = errors.New("coach: untrusted endpoint URL")
	ErrRedirectRefused = errors.New("coach: unexpected HTTP redirect refused")
	ErrAuth            = errors.New("coach: authentication failed")
	ErrRateLimited     = errors.New("coach: rate limited")
	ErrTransient       = errors.New("coach: transient upstream failure")
	ErrBadProposal     = errors.New("coach: invalid coach response")
	ErrNotDecider      = errors.New("coach: target node is not a decider")
	ErrNodeNotFound    = errors.New("coach: node not found in workflow")
	ErrInvalidWorkflow = errors.New("coach: invalid workflow")
	ErrPromptTooLarge  = errors.New("coach: assistant prompt exceeds size limit")
)

// Coach improves decider node definitions and synthesizes safe test emails
// from Draft IR topology without accessing real mailbox messages.
type Coach interface {
	ImproveNode(ctx context.Context, userID string, wf *ir.Workflow, nodeID ir.NodeID) (Proposal, error)
	GenerateSampleDeck(ctx context.Context, userID string, wf *ir.Workflow) ([]SampleEmail, error)
	BuildRuleTurn(ctx context.Context, userID string, req AssistantRequest) (*AssistantResponse, error)
}

// Proposal is the Before/After diff returned by ImproveNode.
type Proposal struct {
	Before *ir.Node `json:"before"`
	After  *ir.Node `json:"after"`
	Notes  []string `json:"notes"`
}

// SampleEmail is one synthetic test email generated for a Draft IR tree.
type SampleEmail struct {
	ID          string `json:"id"`
	FromName    string `json:"from_name"`
	FromEmail   string `json:"from_email"`
	Subject     string `json:"subject"`
	Body        string `json:"body"`
	PathLabel   string `json:"path_label"`
	ExpectedBin string `json:"expected_bin"`
}

// BifrostConfig configures the OpenAI-compatible LLM gateway (e.g. Bifrost, OpenAI, LiteLLM) coach client.
type BifrostConfig struct {
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
	Timeout    time.Duration
}

// Bifrost implements Coach against an OpenAI-compatible LLM gateway's /v1/chat/completions API.
type Bifrost struct {
	endpointURL string
	apiKey      string
	model       string
	httpClient  *http.Client
	flight      userFlight
}

var _ Coach = (*Bifrost)(nil)

// NewBifrostFromConfig constructs a Bifrost coach from validated service config.
func NewBifrostFromConfig(cfg *config.Config) (*Bifrost, error) {
	if cfg == nil {
		return nil, errors.New("coach: config is required")
	}
	baseURL := ""
	if cfg.BifrostBaseURL != nil {
		baseURL = cfg.BifrostBaseURL.String()
	}
	return NewBifrost(BifrostConfig{
		BaseURL: baseURL,
		APIKey:  cfg.BifrostAPIKey.Reveal(),
		Model:   cfg.CoachModel,
	})
}

// NewBifrost constructs a Bifrost coach client with HTTPS validation, redirect
// refusal, bounded reads, and per-user single-flight concurrency control.
func NewBifrost(cfg BifrostConfig) (*Bifrost, error) {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return nil, fmt.Errorf("%w: BIFROST_API_KEY is required", ErrAuth)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultCoachModel
	}

	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	u, err := validateEndpointURL(base)
	if err != nil {
		return nil, err
	}
	target := strings.TrimRight(u.String(), "/")
	cleanPath := strings.TrimRight(u.Path, "/")
	switch {
	case strings.HasSuffix(cleanPath, chatCompletionsSuffix):
	case strings.HasSuffix(cleanPath, "/v1"):
		target += "/chat/completions"
	default:
		target += chatCompletionsSuffix
	}
	finalURL, err := validateEndpointURL(target)
	if err != nil {
		return nil, err
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}

	var hc http.Client
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	} else {
		hc = http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				ForceAttemptHTTP2:   true,
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			},
		}
	}
	if hc.Timeout <= 0 {
		hc.Timeout = timeout
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Bifrost{
		endpointURL: finalURL.String(),
		apiKey:      key,
		model:       model,
		httpClient:  &hc,
		flight:      newUserFlight(),
	}, nil
}

// validateEndpointURL requires HTTPS for non-loopback hosts, allowing HTTP only
// for loopback test servers. It rejects userinfo, queries, fragments, and
// traversal/ambiguous paths.
func validateEndpointURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty URL", ErrUntrustedURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, fmt.Errorf("%w: must be an absolute URL", ErrUntrustedURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w: URL must not carry userinfo, query, or fragment", ErrUntrustedURL)
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme == "https":
	case scheme == "http" && isLoopbackHost(u.Hostname()):
	default:
		return nil, fmt.Errorf("%w: scheme %q requires https", ErrUntrustedURL, sanitizeIdentifier(scheme))
	}
	if strings.Contains(u.Path, "..") || strings.Contains(u.Path, `\`) || strings.HasPrefix(u.Path, "//") {
		return nil, fmt.Errorf("%w: invalid path", ErrUntrustedURL)
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type userFlight struct {
	mu       sync.Mutex
	inFlight map[string]bool
}

func newUserFlight() userFlight {
	return userFlight{inFlight: make(map[string]bool)}
}

func (f *userFlight) acquire(userID string) (func(), error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, errors.New("coach: userID is required")
	}
	f.mu.Lock()
	if f.inFlight[uid] {
		f.mu.Unlock()
		return nil, ErrCoachBusy
	}
	f.inFlight[uid] = true
	f.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			delete(f.inFlight, uid)
			f.mu.Unlock()
		})
	}, nil
}

const improveSystemPrompt = `You are a configuration coach for TypeSafe Jev / Gemini Decisions email classification steps.
You receive ONLY a single decider node's JSON configuration (never real emails).
Apply Jev/Decisions best practices:
- Choice mode: sharpen mutually-exclusive neighbor boundaries, give concrete descriptions, add a realistic example per bucket (top accuracy lever), and add explicit not_here contrasts naming what belongs in sibling buckets. Preserve id, type, mode, caution, bucket count, bucket ids, bucket names, bucket next_ids, and other_next_id exactly.
- Yes/No mode: write a literal, direct Yes/No question without double negatives; write concrete, non-overlapping yes_criteria and no_criteria. Preserve id, type, mode, threshold, yes_next_id, and no_next_id exactly — do NOT change threshold.
- Scale mode: write a clear question and concrete, ordered, non-overlapping level descriptions keeping the exact same number of levels as the input node. Preserve id, type, mode, split_at, high_label, low_label, high_next_id, and low_next_id exactly — do NOT change split_at or the scale level count.
Respond with STRICT JSON ONLY matching:
{"improved_node": <decider node JSON object>, "notes": ["short plain-English change note", ...]}
Do not change node id, type, mode, threshold, split_at, scale level count, bucket count, or lane wiring. Do not add unknown fields.`

const sampleDeckSystemPrompt = `You generate synthetic test emails to validate an email sorting decision tree.
You receive ONLY the Draft workflow IR topology JSON (never real user emails).
Generate 1 to 2 realistic synthetic emails per reachable leaf/outcome path, capped at 12 emails total.
When a path takes the Yes branch of a "from" or "domain" rule, reuse the exact sender address or domain from that rule so the Yes branch matches; for all other senders, use completely fictional sender names and fictional .example domains, with realistic business/personal scenarios that exercise each branch cleanly.
Respond with STRICT JSON ONLY matching:
{"emails": [{"id": "sample_1", "from_name": "...", "from_email": "...", "subject": "...", "body": "...", "path_label": "...", "expected_bin": "..."}]}
Do not add unknown fields.`

type chatCompletionRequest struct {
	Model          string        `json:"model"`
	Messages       []chatMessage `json:"messages"`
	Temperature    float64       `json:"temperature"`
	MaxTokens      int           `json:"max_tokens,omitempty"`
	ResponseFormat *respFormat   `json:"response_format,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type respFormat struct {
	Type string `json:"type"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type improveResponseWire struct {
	ImprovedNode json.RawMessage `json:"improved_node"`
	Notes        []string        `json:"notes"`
}

type sampleDeckResponseWire struct {
	Emails []SampleEmail `json:"emails"`
}

// ImproveNode proposes Jev/Decisions best-practice wording improvements for a
// single decider node, sending only that node's JSON and validating the
// resulting tree with ir.Validate before returning.
func (b *Bifrost) ImproveNode(ctx context.Context, userID string, wf *ir.Workflow, nodeID ir.NodeID) (Proposal, error) {
	if err := ctx.Err(); err != nil {
		return Proposal{}, err
	}
	release, err := b.flight.acquire(userID)
	if err != nil {
		return Proposal{}, err
	}
	defer release()

	origNode, err := validateImproveTarget(wf, nodeID)
	if err != nil {
		return Proposal{}, err
	}

	// Send ONLY the single decider node JSON (never real emails or other nodes).
	nodeBytes, err := json.Marshal(origNode)
	if err != nil {
		return Proposal{}, fmt.Errorf("coach: marshal node: %w", err)
	}

	content, err := b.callChatCompletions(ctx, improveSystemPrompt, string(nodeBytes))
	if err != nil {
		return Proposal{}, err
	}

	var wire improveResponseWire
	if err := decodeStrictJSON([]byte(content), &wire); err != nil {
		return Proposal{}, fmt.Errorf("%w: %v", ErrBadProposal, err)
	}
	trimmedNode := bytes.TrimSpace(wire.ImprovedNode)
	if len(trimmedNode) == 0 || bytes.Equal(trimmedNode, []byte("null")) {
		return Proposal{}, fmt.Errorf("%w: missing improved_node", ErrBadProposal)
	}

	var improved ir.Node
	if err := json.Unmarshal(trimmedNode, &improved); err != nil {
		return Proposal{}, fmt.Errorf("%w: invalid improved_node: %v", ErrBadProposal, err)
	}

	return buildAndValidateProposal(wf, origNode, &improved, wire.Notes)
}

// GenerateSampleDeck generates 1-2 synthetic SampleEmails per reachable leaf of
// wf (capped at 12 emails total) by sending only the Draft IR topology. It
// evaluates generated samples against wf's reachable outcomes (using engine.Trace
// for deterministic rules and branch alignment for deciders) and retries once
// with missing-branch feedback when any reachable outcome is uncovered.
func (b *Bifrost) GenerateSampleDeck(ctx context.Context, userID string, wf *ir.Workflow) ([]SampleEmail, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := b.flight.acquire(userID)
	if err != nil {
		return nil, err
	}
	defer release()

	if wf == nil {
		return nil, ErrInvalidWorkflow
	}
	scrubbed := scrubWorkflowForCoach(wf)
	irBytes, err := ir.Marshal(scrubbed)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWorkflow, err)
	}
	if len(irBytes) > ir.MaxBytes {
		return nil, ir.ErrTooLarge
	}

	content, err := b.callChatCompletions(ctx, sampleDeckSystemPrompt, string(irBytes))
	if err != nil {
		return nil, err
	}

	deck, err := decodeSampleDeck(content)
	if err != nil {
		return nil, err
	}

	outcomes := reachableSampleOutcomes(scrubbed)
	if len(outcomes) == 0 {
		return deck, nil
	}

	covered1, missing1 := evaluateSampleDeckCoverage(ctx, scrubbed, outcomes, deck)
	if len(missing1) == 0 {
		return deck, nil
	}

	feedback := formatMissingOutcomesFeedback(missing1, len(outcomes))
	retryContent, retryErr := b.callChatCompletionsMessages(ctx, []chatMessage{
		{Role: "system", Content: sampleDeckSystemPrompt},
		{Role: "user", Content: string(irBytes)},
		{Role: "assistant", Content: content},
		{Role: "user", Content: feedback},
	}, 0)
	if retryErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return deck, nil
	}
	retryDeck, parseErr := decodeSampleDeck(retryContent)
	if parseErr != nil {
		return deck, nil
	}

	covered2, _ := evaluateSampleDeckCoverage(ctx, scrubbed, outcomes, retryDeck)
	merged := mergeSampleDecks(ctx, scrubbed, outcomes, deck, retryDeck)
	coveredMerged, _ := evaluateSampleDeckCoverage(ctx, scrubbed, outcomes, merged)

	bestDeck := deck
	bestCount := len(covered1)
	if len(coveredMerged) > bestCount {
		bestDeck = merged
		bestCount = len(coveredMerged)
	}
	if len(covered2) >= bestCount {
		bestDeck = retryDeck
	}
	return bestDeck, nil
}

func decodeSampleDeck(content string) ([]SampleEmail, error) {
	var wire sampleDeckResponseWire
	if err := decodeStrictJSON([]byte(content), &wire); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadProposal, err)
	}
	if len(wire.Emails) == 0 {
		return nil, fmt.Errorf("%w: empty sample deck", ErrBadProposal)
	}
	return sanitizeSampleDeck(wire.Emails), nil
}

func (b *Bifrost) callChatCompletions(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	return b.callChatCompletionsWithMaxTokens(ctx, systemPrompt, userPrompt, 0)
}

func (b *Bifrost) callChatCompletionsWithMaxTokens(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	return b.callChatCompletionsMessages(ctx, []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userPrompt},
	}, maxTokens)
}

func (b *Bifrost) callChatCompletionsMessages(ctx context.Context, messages []chatMessage, maxTokens int) (string, error) {
	payload, err := json.Marshal(chatCompletionRequest{
		Model:          b.model,
		Messages:       messages,
		Temperature:    0.2,
		MaxTokens:      maxTokens,
		ResponseFormat: &respFormat{Type: "json_object"},
	})
	if err != nil {
		return "", fmt.Errorf("coach: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpointURL, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("coach: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+b.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		// Never return *url.Error directly so URLs/headers stay scrubbed.
		return "", fmt.Errorf("%w: bifrost transport failure", ErrTransient)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		drainBody(resp.Body)
		return "", fmt.Errorf("%w: status=%d", ErrRedirectRefused, resp.StatusCode)
	}

	if resp.StatusCode >= 400 {
		drainBody(resp.Body)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return "", fmt.Errorf("%w: status=%d", ErrAuth, resp.StatusCode)
		case resp.StatusCode == http.StatusTooManyRequests:
			return "", fmt.Errorf("%w: status=%d", ErrRateLimited, resp.StatusCode)
		case resp.StatusCode >= 500:
			return "", fmt.Errorf("%w: status=%d", ErrTransient, resp.StatusCode)
		default:
			return "", fmt.Errorf("%w: status=%d", ErrBadProposal, resp.StatusCode)
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("%w: read response failed", ErrTransient)
	}
	if int64(len(body)) > MaxResponseBytes {
		return "", fmt.Errorf("%w: response exceeded %d-byte limit", ErrTransient, MaxResponseBytes)
	}

	var comp chatCompletionResponse
	if err := json.Unmarshal(body, &comp); err != nil {
		return "", fmt.Errorf("%w: invalid completion envelope", ErrBadProposal)
	}
	if len(comp.Choices) == 0 || strings.TrimSpace(comp.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("%w: empty completion content", ErrBadProposal)
	}
	return comp.Choices[0].Message.Content, nil
}

func scrubWorkflowForCoach(wf *ir.Workflow) *ir.Workflow {
	if wf == nil {
		return nil
	}
	cp := wf.Clone()
	for _, n := range cp.Nodes {
		if n == nil || n.Type != ir.TypeIntegration || n.Integration == nil {
			continue
		}
		n.Integration.ConnectionID = ""
		n.Integration.TitleTemplate = ""
		n.Integration.MessageTemplate = ""
		n.Integration.IncludeBody = false
		n.Integration.Params = nil
	}
	return cp
}

func validateImproveTarget(wf *ir.Workflow, nodeID ir.NodeID) (*ir.Node, error) {
	if wf == nil {
		return nil, ErrInvalidWorkflow
	}
	if nodeID == "" {
		return nil, ErrNodeNotFound
	}
	node := wf.Nodes[nodeID]
	if node == nil {
		return nil, fmt.Errorf("%w: %q", ErrNodeNotFound, nodeID)
	}
	if node.Type != ir.TypeDecider || node.Decider == nil {
		return nil, fmt.Errorf("%w: node %q has type %q", ErrNotDecider, nodeID, node.Type)
	}
	return node, nil
}

func buildAndValidateProposal(wf *ir.Workflow, orig, improved *ir.Node, rawNotes []string) (Proposal, error) {
	if improved == nil {
		return Proposal{}, fmt.Errorf("%w: nil improved_node", ErrBadProposal)
	}
	if improved.Type != ir.TypeDecider || improved.Decider == nil {
		return Proposal{}, fmt.Errorf("%w: node type changed from %q to %q", ErrBadProposal, ir.TypeDecider, improved.Type)
	}
	if improved.ID != orig.ID {
		return Proposal{}, fmt.Errorf("%w: node id changed from %q to %q", ErrBadProposal, orig.ID, improved.ID)
	}
	if improved.Decider.Mode != orig.Decider.Mode {
		return Proposal{}, fmt.Errorf("%w: decider mode changed from %q to %q", ErrBadProposal, orig.Decider.Mode, improved.Decider.Mode)
	}

	// Copy ONLY allowed wording fields onto a clone of orig so branch pointers
	// (*_next_id, bucket.next_id), caution, thresholds, and structural IDs are
	// strictly preserved and can never be rewired by coach output.
	merged := orig.Clone()
	switch orig.Decider.Mode {
	case ir.ModeChoice:
		if len(improved.Decider.Buckets) != len(orig.Decider.Buckets) {
			return Proposal{}, fmt.Errorf("%w: bucket count changed from %d to %d", ErrBadProposal, len(orig.Decider.Buckets), len(improved.Decider.Buckets))
		}
		impByID := make(map[string]ir.Bucket, len(improved.Decider.Buckets))
		for _, b := range improved.Decider.Buckets {
			impByID[b.ID] = b
		}
		for i := range merged.Decider.Buckets {
			origB := &merged.Decider.Buckets[i]
			impB, ok := impByID[origB.ID]
			if !ok {
				return Proposal{}, fmt.Errorf("%w: missing bucket %q in coach output", ErrBadProposal, origB.ID)
			}
			origB.Description = impB.Description
			origB.Example = impB.Example
			origB.NotHere = impB.NotHere
		}
	case ir.ModeYesNo:
		merged.Decider.Question = improved.Decider.Question
		merged.Decider.YesCriteria = improved.Decider.YesCriteria
		merged.Decider.NoCriteria = improved.Decider.NoCriteria
	case ir.ModeScale:
		merged.Decider.Question = improved.Decider.Question
		if len(improved.Decider.Levels) == len(orig.Decider.Levels) {
			merged.Decider.Levels = append([]string(nil), improved.Decider.Levels...)
		} else if len(improved.Decider.Levels) != 0 {
			return Proposal{}, fmt.Errorf("%w: scale level count changed from %d to %d", ErrBadProposal, len(orig.Decider.Levels), len(improved.Decider.Levels))
		}
	}

	candidate := wf.Clone()
	candidate.Nodes[orig.ID] = merged.Clone()
	if err := ir.Validate(candidate); err != nil {
		return Proposal{}, fmt.Errorf("%w: %v", ErrBadProposal, err)
	}

	return Proposal{
		Before: orig.Clone(),
		After:  merged,
		Notes:  sanitizeNotes(rawNotes),
	}, nil
}

func sanitizeNotes(in []string) []string {
	out := make([]string, 0, min(len(in), MaxNotesCount))
	for _, n := range in {
		clean := sanitizeSingleLine(n, MaxNoteRunes)
		if clean == "" {
			continue
		}
		out = append(out, clean)
		if len(out) >= MaxNotesCount {
			break
		}
	}
	return out
}

func sanitizeSampleDeck(in []SampleEmail) []SampleEmail {
	limit := min(len(in), MaxSampleEmails)
	out := make([]SampleEmail, 0, limit)
	for i := 0; i < limit; i++ {
		e := in[i]
		id := sanitizeIdentifier(e.ID)
		if id == "" {
			id = fmt.Sprintf("sample_%d", i+1)
		}
		id = truncateRunes(id, MaxSampleIDRunes)

		fromEmail := sanitizeSingleLine(e.FromEmail, MaxSampleEmailRunes)
		if fromEmail == "" {
			fromEmail = "sender@example.com"
		}
		fromName := sanitizeSingleLine(e.FromName, MaxSampleNameRunes)
		if fromName == "" {
			fromName = "Sample Sender"
		}
		subject := sanitizeSingleLine(e.Subject, MaxSampleSubjectRunes)
		if subject == "" {
			subject = "Sample message"
		}
		body := sanitizeMultiLine(e.Body, MaxSampleBodyRunes)
		pathLabel := sanitizeSingleLine(e.PathLabel, MaxSamplePathRunes)
		expectedBin := sanitizeSingleLine(e.ExpectedBin, MaxSampleBinRunes)
		if expectedBin == "" {
			expectedBin = ir.BinInbox
		}

		out = append(out, SampleEmail{
			ID:          id,
			FromName:    fromName,
			FromEmail:   fromEmail,
			Subject:     subject,
			Body:        body,
			PathLabel:   pathLabel,
			ExpectedBin: expectedBin,
		})
	}
	return out
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after JSON object")
	}
	return nil
}

func drainBody(r io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, MaxErrorBodyBytes))
}

func sanitizeSingleLine(s string, maxRunes int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) {
			if r == '\n' || r == '\r' || r == '\t' {
				b.WriteRune(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	return truncateRunes(strings.TrimSpace(b.String()), maxRunes)
}

func sanitizeMultiLine(s string, maxRunes int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return truncateRunes(strings.TrimSpace(b.String()), maxRunes)
}

func sanitizeIdentifier(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == ':' {
			b.WriteRune(r)
			if b.Len() >= 96 {
				break
			}
		}
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

type sampleOutcomeEdge struct {
	nodeID      ir.NodeID
	nodeTitle   string
	nodeType    ir.NodeType
	ruleField   ir.RuleField
	ruleValue   string
	branchID    string
	branchLabel string
}

type sampleOutcome struct {
	key         string
	edges       []sampleOutcomeEdge
	leafNodeID  ir.NodeID
	expectedBin string
	pathLabel   string
}

func reachableSampleOutcomes(wf *ir.Workflow) []sampleOutcome {
	if wf == nil || wf.RootID == "" || wf.Nodes[wf.RootID] == nil {
		return nil
	}

	var out []sampleOutcome
	var addOutcome func(edges []sampleOutcomeEdge, leafNodeID ir.NodeID, leafTitle, bin string)
	addOutcome = func(edges []sampleOutcomeEdge, leafNodeID ir.NodeID, leafTitle, bin string) {
		if len(out) >= MaxSampleEmails {
			return
		}
		if bin == "" {
			bin = ir.BinInbox
		}
		cp := make([]sampleOutcomeEdge, len(edges))
		copy(cp, edges)
		var keyParts []string
		var labelParts []string
		for _, e := range cp {
			if e.nodeType == ir.TypeRule || e.nodeType == ir.TypeDecider {
				keyParts = append(keyParts, fmt.Sprintf("%s:%s", e.nodeID, e.branchID))
			}
			part := strings.TrimSpace(e.nodeTitle)
			if e.branchLabel != "" {
				if part != "" {
					part += ": " + e.branchLabel
				} else {
					part = e.branchLabel
				}
			}
			if part != "" {
				labelParts = append(labelParts, part)
			}
		}
		if leafTitle != "" {
			labelParts = append(labelParts, leafTitle)
		} else {
			labelParts = append(labelParts, "Open lane ("+bin+")")
		}
		key := strings.Join(keyParts, ">") + "|" + string(leafNodeID)
		out = append(out, sampleOutcome{
			key:         key,
			edges:       cp,
			leafNodeID:  leafNodeID,
			expectedBin: bin,
			pathLabel:   strings.Join(labelParts, " -> "),
		})
	}

	var subtreeHasBranching func(id ir.NodeID, seen map[ir.NodeID]bool) bool
	subtreeHasBranching = func(id ir.NodeID, seen map[ir.NodeID]bool) bool {
		if id == "" || seen[id] {
			return false
		}
		n := wf.Nodes[id]
		if n == nil {
			return false
		}
		if n.Type == ir.TypeRule || n.Type == ir.TypeDecider {
			return true
		}
		seen[id] = true
		defer delete(seen, id)
		for _, br := range n.Branches() {
			if subtreeHasBranching(br.Next, seen) {
				return true
			}
		}
		return false
	}

	var linearSubtreeBin func(id ir.NodeID, seen map[ir.NodeID]bool) string
	linearSubtreeBin = func(id ir.NodeID, seen map[ir.NodeID]bool) string {
		if id == "" || seen[id] {
			return ""
		}
		n := wf.Nodes[id]
		if n == nil {
			return ""
		}
		seen[id] = true
		defer delete(seen, id)
		bin := ""
		if n.Type == ir.TypeAction && n.Action != nil {
			if b := n.Action.Bin(); b != "" {
				bin = b
			}
		}
		for _, br := range n.Branches() {
			if sub := linearSubtreeBin(br.Next, seen); sub != "" {
				bin = sub
			}
		}
		return bin
	}

	var dfs func(nodeID ir.NodeID, acc []sampleOutcomeEdge, visited map[ir.NodeID]bool, depth int)
	dfs = func(nodeID ir.NodeID, acc []sampleOutcomeEdge, visited map[ir.NodeID]bool, depth int) {
		if len(out) >= MaxSampleEmails || depth > ir.MaxDepth+2 {
			return
		}
		if nodeID == "" || wf.Nodes[nodeID] == nil {
			if len(acc) > 0 {
				addOutcome(acc, "", "", ir.BinInbox)
			}
			return
		}
		if visited[nodeID] {
			return
		}
		node := wf.Nodes[nodeID]
		if node.Type == ir.TypeAnd && node.And != nil {
			hasBranch := false
			for _, br := range node.And.Branches {
				if subtreeHasBranching(br.NextID, make(map[ir.NodeID]bool)) {
					hasBranch = true
					break
				}
			}
			if !hasBranch {
				bin := linearSubtreeBin(node.ID, make(map[ir.NodeID]bool))
				addOutcome(acc, node.ID, node.Title, bin)
				return
			}
		}
		branches := node.Branches()
		if len(branches) == 0 {
			bin := ir.BinInbox
			if node.Type == ir.TypeAction && node.Action != nil && node.Action.Bin() != "" {
				bin = node.Action.Bin()
			}
			addOutcome(acc, node.ID, node.Title, bin)
			return
		}
		visited[nodeID] = true
		for _, br := range branches {
			if len(out) >= MaxSampleEmails {
				break
			}
			edge := sampleOutcomeEdge{
				nodeID:      node.ID,
				nodeTitle:   node.Title,
				nodeType:    node.Type,
				branchID:    br.ID,
				branchLabel: br.Label,
			}
			if node.Type == ir.TypeRule && node.Rule != nil {
				edge.ruleField = node.Rule.Field
				edge.ruleValue = node.Rule.Value
			}
			nextAcc := append(append([]sampleOutcomeEdge(nil), acc...), edge)
			dfs(br.Next, nextAcc, visited, depth+1)
		}
		delete(visited, nodeID)
	}

	dfs(wf.RootID, nil, make(map[ir.NodeID]bool), 0)
	return out
}

func evaluateSampleDeckCoverage(ctx context.Context, wf *ir.Workflow, outcomes []sampleOutcome, deck []SampleEmail) (map[string]bool, []sampleOutcome) {
	covered := make(map[string]bool, len(outcomes))
	if len(outcomes) == 0 || len(deck) == 0 {
		return covered, append([]sampleOutcome(nil), outcomes...)
	}
	now := time.Now().UTC()
	for _, sample := range deck {
		res, err := traceSampleAgainstWorkflow(ctx, wf, outcomes, sample, now)
		if err != nil {
			continue
		}
		for _, o := range outcomes {
			if !covered[o.key] && traceMatchesOutcome(res, o) {
				covered[o.key] = true
			}
		}
	}
	var missing []sampleOutcome
	for _, o := range outcomes {
		if !covered[o.key] {
			missing = append(missing, o)
		}
	}
	return covered, missing
}

func traceSampleAgainstWorkflow(ctx context.Context, wf *ir.Workflow, outcomes []sampleOutcome, sample SampleEmail, now time.Time) (engine.Result, error) {
	lowerText := strings.ToLower(sample.PathLabel + " " + sample.Subject + " " + sample.Body)
	em := engine.Email{
		FromAddress:    sample.FromEmail,
		FromName:       sample.FromName,
		Subject:        sample.Subject,
		Body:           sample.Body,
		HasAttachments: strings.Contains(lowerText, "attach") || strings.Contains(lowerText, ".pdf"),
		ReceivedAt:     now,
	}

	// Support external-metadata rules (from_group, known_thread) when a sample
	// explicitly targets a Yes outcome for that rule, while keeping all
	// content/sender rules strictly evaluated by engine.Trace.
	var deps engine.Deps
	deps.Now = now
	deps.GALMemberLookup = func(_ context.Context, ref, _ string) (bool, error) {
		return sampleTargetsRuleYes(outcomes, ir.FieldFromGroup, ref, sample), nil
	}
	if sampleTargetsRuleYes(outcomes, ir.FieldKnownThread, "", sample) {
		em.ConversationID = "synthetic-thread-" + sample.ID
		deps.KnownThread = func(_ context.Context, _ string) (engine.ThreadRoute, bool, error) {
			return engine.ThreadRoute{DestinationFolder: sample.ExpectedBin}, true, nil
		}
	}
	deps.Decide = func(_ context.Context, node *ir.Node, _ engine.Email) (engine.DeciderAnswer, error) {
		return selectSyntheticDeciderAnswer(node, outcomes, sample), nil
	}
	return engine.Trace(ctx, wf, em, deps)
}

func sampleTargetsRuleYes(outcomes []sampleOutcome, field ir.RuleField, value string, sample SampleEmail) bool {
	labelLower := strings.ToLower(sample.PathLabel)
	for _, o := range outcomes {
		if !strings.EqualFold(o.expectedBin, sample.ExpectedBin) {
			continue
		}
		for _, e := range o.edges {
			if e.nodeType != ir.TypeRule || e.ruleField != field || e.branchID != ir.BranchYes {
				continue
			}
			if value != "" && !strings.EqualFold(e.ruleValue, value) {
				continue
			}
			if strings.Contains(labelLower, "yes") || strings.Contains(labelLower, strings.ToLower(e.nodeTitle)) {
				return true
			}
		}
	}
	return false
}

func selectSyntheticDeciderAnswer(node *ir.Node, outcomes []sampleOutcome, sample SampleEmail) engine.DeciderAnswer {
	branches := node.Branches()
	if len(branches) == 0 || node.Decider == nil {
		return engine.DeciderAnswer{}
	}
	pathSegs := splitPathSegments(sample.PathLabel)
	contentLower := strings.ToLower(sample.Subject + " " + sample.Body)

	// Count how many branches of this decider can lead to sample.ExpectedBin so
	// unambiguous bin matches receive a higher score.
	binBranchCount := 0
	branchHasBin := make(map[string]bool, len(branches))
	for _, br := range branches {
		for _, o := range outcomes {
			if outcomeHasEdge(o, node.ID, br.ID) && strings.EqualFold(o.expectedBin, sample.ExpectedBin) {
				branchHasBin[br.ID] = true
				binBranchCount++
				break
			}
		}
	}

	bestIdx := 0
	bestScore := -1
	for i, br := range branches {
		score := 0
		if branchHasBin[br.ID] {
			score += 100
			if binBranchCount == 1 {
				score += 30
			}
		}
		brLabelLower := strings.ToLower(strings.TrimSpace(br.Label))
		brIDLower := strings.ToLower(strings.TrimSpace(br.ID))
		for _, seg := range pathSegs {
			if seg == "" {
				continue
			}
			if brLabelLower != "" && seg == brLabelLower {
				score += 60
				break
			}
			if brIDLower != "" && seg == brIDLower {
				score += 50
				break
			}
			if brLabelLower != "" && (strings.Contains(seg, brLabelLower) || (len(seg) >= 4 && strings.Contains(brLabelLower, seg))) {
				score += 30
				break
			}
		}
		switch node.Decider.Mode {
		case ir.ModeChoice:
			for _, b := range node.Decider.Buckets {
				if b.ID == br.ID {
					if nm := strings.ToLower(strings.TrimSpace(b.Name)); len(nm) >= 3 && strings.Contains(contentLower, nm) {
						score += 10
					}
					break
				}
			}
		case ir.ModeScale:
			if br.ID == ir.BranchHigh && (strings.Contains(contentLower, "urgent") || strings.Contains(contentLower, "outage") || strings.Contains(contentLower, "today") || strings.Contains(contentLower, "immediate")) {
				score += 10
			}
			if br.ID == ir.BranchLow && (strings.Contains(contentLower, "routine") || strings.Contains(contentLower, "fyi") || strings.Contains(contentLower, "digest") || strings.Contains(contentLower, "weekly")) {
				score += 10
			}
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}

	chosen := branches[bestIdx]
	switch node.Decider.Mode {
	case ir.ModeChoice:
		return engine.DeciderAnswer{BucketID: chosen.ID, Confidence: 0.99}
	case ir.ModeYesNo:
		if chosen.ID == ir.BranchYes {
			return engine.DeciderAnswer{Probability: 0.99}
		}
		return engine.DeciderAnswer{Probability: 0.01}
	case ir.ModeScale:
		if chosen.ID == ir.BranchHigh {
			return engine.DeciderAnswer{Rating: len(node.Decider.Levels)}
		}
		return engine.DeciderAnswer{Rating: 1}
	default:
		return engine.DeciderAnswer{}
	}
}

func outcomeHasEdge(o sampleOutcome, nodeID ir.NodeID, branchID string) bool {
	for _, e := range o.edges {
		if e.nodeID == nodeID && e.branchID == branchID {
			return true
		}
	}
	return false
}

func splitPathSegments(label string) []string {
	normalized := strings.NewReplacer("→", "|", "->", "|", ">", "|", "/", "|", ":", "|").Replace(strings.ToLower(label))
	raw := strings.Split(normalized, "|")
	out := make([]string, 0, len(raw))
	for _, part := range raw {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func traceMatchesOutcome(res engine.Result, o sampleOutcome) bool {
	stepBranches := make(map[ir.NodeID]string, len(res.Steps))
	visitedNodes := make(map[ir.NodeID]bool, len(res.Steps))
	for _, st := range res.Steps {
		visitedNodes[st.NodeID] = true
		if st.NodeType == ir.TypeRule || st.NodeType == ir.TypeDecider {
			stepBranches[st.NodeID] = st.BranchID
		}
	}
	for _, e := range o.edges {
		if e.nodeType != ir.TypeRule && e.nodeType != ir.TypeDecider {
			continue
		}
		if stepBranches[e.nodeID] != e.branchID {
			return false
		}
	}
	if o.leafNodeID != "" && !visitedNodes[o.leafNodeID] {
		return false
	}
	return true
}

func formatMissingOutcomesFeedback(missing []sampleOutcome, total int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Your previous sample deck missed %d of %d reachable workflow outcomes:\n", len(missing), total)
	for _, o := range missing {
		var constraints []string
		for _, e := range o.edges {
			if e.nodeType != ir.TypeRule {
				continue
			}
			val := strings.TrimSpace(e.ruleValue)
			if e.branchID == ir.BranchYes {
				if val != "" {
					constraints = append(constraints, fmt.Sprintf("%s matches %q", e.ruleField, val))
				} else {
					constraints = append(constraints, fmt.Sprintf("%s is true", e.ruleField))
				}
			} else if val != "" {
				constraints = append(constraints, fmt.Sprintf("%s does NOT match %q", e.ruleField, val))
			}
		}
		if len(constraints) > 0 {
			fmt.Fprintf(&b, "- Path: %q (expected_bin: %q; requires: %s)\n", o.pathLabel, o.expectedBin, strings.Join(constraints, "; "))
		} else {
			fmt.Fprintf(&b, "- Path: %q (expected_bin: %q)\n", o.pathLabel, o.expectedBin)
		}
	}
	fmt.Fprintf(&b, "Return a complete STRICT JSON deck {\"emails\": [...]} (max %d emails total) covering all reachable outcomes, including every missing path listed above.", MaxSampleEmails)
	return b.String()
}

func mergeSampleDecks(ctx context.Context, wf *ir.Workflow, outcomes []sampleOutcome, base, extra []SampleEmail) []SampleEmail {
	now := time.Now().UTC()
	out := make([]SampleEmail, 0, MaxSampleEmails)
	usedIDs := make(map[string]bool, MaxSampleEmails)
	covered := make(map[string]bool, len(outcomes))

	appendSample := func(s SampleEmail) {
		if len(out) >= MaxSampleEmails {
			return
		}
		if usedIDs[s.ID] {
			for n := len(out) + 1; ; n++ {
				cand := fmt.Sprintf("sample_%d", n)
				if !usedIDs[cand] {
					s.ID = cand
					break
				}
			}
		}
		usedIDs[s.ID] = true
		out = append(out, s)
	}

	addUncovered := func(list []SampleEmail) []SampleEmail {
		var leftovers []SampleEmail
		for _, s := range list {
			res, err := traceSampleAgainstWorkflow(ctx, wf, outcomes, s, now)
			addsCoverage := false
			if err == nil {
				for _, o := range outcomes {
					if !covered[o.key] && traceMatchesOutcome(res, o) {
						covered[o.key] = true
						addsCoverage = true
					}
				}
			}
			if addsCoverage {
				appendSample(s)
			} else {
				leftovers = append(leftovers, s)
			}
		}
		return leftovers
	}

	extraLeft := addUncovered(extra)
	baseLeft := addUncovered(base)
	for _, s := range append(extraLeft, baseLeft...) {
		if len(out) >= MaxSampleEmails {
			break
		}
		appendSample(s)
	}
	return out
}
