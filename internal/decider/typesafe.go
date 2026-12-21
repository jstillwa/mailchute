package decider

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	DefaultTypeSafeBaseURL = "https://api.typesafe.ai"
	typeSafeSystemOnePath  = "/v1/systemone"
	DefaultTypeSafeModel   = "jev-latest"
	TypeSafeProviderName   = "typesafe_jev"
)

// TypeSafeConfig configures the TypeSafe Jev (SystemOne) HTTP adapter.
type TypeSafeConfig struct {
	APIKey         string
	BaseURL        string // optional override (e.g. SystemOne-compatible endpoint)
	Model          string
	HTTPClient     *http.Client
	MaxAttempts    int
	BaseRetryDelay time.Duration
	MaxRetryDelay  time.Duration
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error
	OnModelDrift   func(oldModel, newModel string)
}

// TypeSafeClient implements Decider against TypeSafe's /v1/systemone API.
type TypeSafeClient struct {
	apiKey       string
	model        string
	transport    *safeTransport
	onModelDrift func(oldModel, newModel string)

	mu        sync.Mutex
	lastModel string
}

var _ Decider = (*TypeSafeClient)(nil)

// NewTypeSafeClient constructs a TypeSafe Jev decider adapter.
func NewTypeSafeClient(cfg TypeSafeConfig) (*TypeSafeClient, error) {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return nil, fmt.Errorf("%w: TYPESAFE_API_KEY is required", ErrAuth)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultTypeSafeModel
	}
	tr, err := newSafeTransport(cfg.BaseURL, DefaultTypeSafeBaseURL, typeSafeSystemOnePath, httpClientOptions{
		HTTPClient:     cfg.HTTPClient,
		MaxAttempts:    cfg.MaxAttempts,
		BaseRetryDelay: cfg.BaseRetryDelay,
		MaxRetryDelay:  cfg.MaxRetryDelay,
		Now:            cfg.Now,
		Sleep:          cfg.Sleep,
	})
	if err != nil {
		return nil, err
	}

	return &TypeSafeClient{
		apiKey:       key,
		model:        model,
		transport:    tr,
		onModelDrift: cfg.OnModelDrift,
		lastModel:    model,
	}, nil
}

type jevQuestionWire struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria"`
}

type jevRequestWire struct {
	Model     string                     `json:"model"`
	State     EmailState                 `json:"state"`
	Questions map[string]jevQuestionWire `json:"questions"`
}

type jevResponseWire struct {
	Model   string                     `json:"model"`
	Answers map[string]json.RawMessage `json:"answers"`
	Usage   struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// Decide evaluates req via TypeSafe Jev /v1/systemone.
func (c *TypeSafeClient) Decide(ctx context.Context, req Request) (Response, error) {
	if err := ValidateQuestion(req.Question); err != nil {
		return Response{}, err
	}

	qw, err := buildJevQuestion(req.Question)
	if err != nil {
		return Response{}, err
	}

	payload, err := json.Marshal(jevRequestWire{
		Model: c.model,
		State: req.Email,
		Questions: map[string]jevQuestionWire{
			req.Question.Key: qw,
		},
	})
	if err != nil {
		return Response{}, fmt.Errorf("%w: marshal request", ErrBadRequest)
	}

	rawResp, err := c.transport.postJSON(
		ctx,
		TypeSafeProviderName,
		payload,
		func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+c.apiKey)
		},
		classifyTypeSafeError,
	)
	if err != nil {
		return Response{}, err
	}

	var wire jevResponseWire
	if err := json.Unmarshal(rawResp.Body, &wire); err != nil {
		return Response{}, fmt.Errorf("%w: invalid JSON response from typesafe_jev", ErrTransient)
	}

	actualModel := strings.TrimSpace(wire.Model)
	if actualModel == "" {
		actualModel = c.model
	} else {
		c.checkModelDrift(actualModel)
	}

	rawAns, ok := wire.Answers[req.Question.Key]
	if !ok || isEmptyOrNullJSON(rawAns) {
		return Response{}, fmt.Errorf("%w: typesafe_jev response missing answer", ErrTransient)
	}

	out, err := parseJevAnswer(req.Question, rawAns)
	if err != nil {
		return Response{}, err
	}
	out.Provider = TypeSafeProviderName
	out.Model = actualModel
	out.InputTokens = wire.Usage.InputTokens
	out.OutputTokens = wire.Usage.OutputTokens

	return ValidateResponse(req.Question, out)
}

func (c *TypeSafeClient) checkModelDrift(actualModel string) {
	if c.onModelDrift == nil {
		return
	}
	c.mu.Lock()
	prev := c.lastModel
	changed := prev != "" && actualModel != prev
	if changed {
		c.lastModel = actualModel
	}
	c.mu.Unlock()

	if changed {
		c.onModelDrift(prev, actualModel)
	}
}

func buildJevQuestion(q Question) (jevQuestionWire, error) {
	switch q.Mode {
	case ir.ModeChoice:
		instructions := strings.TrimSpace(q.Question)
		if instructions == "" {
			instructions = strings.TrimSpace(q.Title)
		}
		if instructions == "" {
			instructions = "Which folder should this email be filed in?"
		}
		criteria := make(map[string]string, len(q.Buckets)+1)
		for _, b := range q.Buckets {
			criteria[b.ID] = formatBucketCriteria(b)
		}
		criteria[ir.BranchOther] = "None of the listed options clearly fits"
		return jevQuestionWire{
			Type:         "choice",
			Instructions: instructions,
			Criteria:     criteria,
		}, nil

	case ir.ModeYesNo:
		instructions := strings.TrimSpace(q.Question)
		if instructions == "" {
			instructions = strings.TrimSpace(q.Title)
		}
		return jevQuestionWire{
			Type:         "noul",
			Instructions: instructions,
			Criteria: map[string]string{
				"true":  q.YesCriteria,
				"false": q.NoCriteria,
			},
		}, nil

	case ir.ModeScale:
		instructions := strings.TrimSpace(q.Question)
		if instructions == "" {
			instructions = strings.TrimSpace(q.Title)
		}
		return jevQuestionWire{
			Type:         "score",
			Instructions: instructions,
			Criteria:     append([]string(nil), q.Levels...),
		}, nil

	default:
		return jevQuestionWire{}, fmt.Errorf("%w: unsupported decider mode %q", ErrBadRequest, q.Mode)
	}
}

func parseJevAnswer(q Question, raw json.RawMessage) (Response, error) {
	switch q.Mode {
	case ir.ModeChoice:
		var ans struct {
			Type          string             `json:"type"`
			Choice        string             `json:"choice"`
			Confidence    float64            `json:"confidence"`
			Probabilities map[string]float64 `json:"probabilities"`
		}
		if err := json.Unmarshal(raw, &ans); err != nil {
			return Response{}, fmt.Errorf("%w: decode choice answer", ErrTransient)
		}
		return Response{
			BucketID:      ans.Choice,
			Confidence:    ans.Confidence,
			Probabilities: ans.Probabilities,
		}, nil

	case ir.ModeYesNo:
		var ans struct {
			Type string   `json:"type"`
			Noul *float64 `json:"noul"`
		}
		if err := json.Unmarshal(raw, &ans); err != nil {
			return Response{}, fmt.Errorf("%w: decode noul answer", ErrBadRequest)
		}
		if ans.Type != "" && ans.Type != "noul" {
			return Response{}, fmt.Errorf("%w: unexpected noul answer type %q", ErrBadRequest, sanitizeIdentifier(ans.Type))
		}
		if ans.Noul == nil {
			return Response{}, fmt.Errorf("%w: missing or null noul value", ErrBadRequest)
		}
		val := *ans.Noul
		if !isUnitFloat(val) {
			return Response{}, fmt.Errorf("%w: noul value out of range", ErrBadRequest)
		}
		// Jev noul returns probability only (no confidence field); derive uniform confidence.
		return Response{
			Probability: val,
			Confidence:  math.Max(val, 1-val),
		}, nil

	case ir.ModeScale:
		var ans struct {
			Type          string             `json:"type"`
			Score         *float64           `json:"score"`
			Confidence    float64            `json:"confidence"`
			Probabilities map[string]float64 `json:"probabilities"`
		}
		if err := json.Unmarshal(raw, &ans); err != nil {
			return Response{}, fmt.Errorf("%w: decode score answer", ErrTransient)
		}
		if ans.Type != "" && ans.Type != "score" {
			return Response{}, fmt.Errorf("%w: unexpected score answer type %q", ErrBadRequest, sanitizeIdentifier(ans.Type))
		}
		rating, err := scoreToOneBasedRating(ans.Score, ans.Probabilities, len(q.Levels))
		if err != nil {
			return Response{}, err
		}
		return Response{
			Rating:     rating,
			Confidence: ans.Confidence,
		}, nil

	default:
		return Response{}, fmt.Errorf("%w: unsupported decider mode", ErrBadRequest)
	}
}

func scoreToOneBasedRating(score *float64, probs map[string]float64, numLevels int) (int, error) {
	if score != nil && !math.IsNaN(*score) && !math.IsInf(*score, 0) {
		if *score < -0.5 || *score > float64(numLevels-1)+0.5 {
			return 0, fmt.Errorf("%w: score %v out of range", ErrTransient, *score)
		}
		idx := int(math.Round(*score))
		if idx < 0 {
			idx = 0
		}
		if idx >= numLevels {
			idx = numLevels - 1
		}
		return idx + 1, nil
	}

	bestIdx := -1
	bestProb := 0.0
	for i := 0; i < numLevels; i++ {
		if p, ok := probs[fmt.Sprintf("%d", i)]; ok && isUnitFloat(p) && p > bestProb {
			bestProb = p
			bestIdx = i
		}
	}
	if bestIdx >= 0 && bestProb > 0 {
		return bestIdx + 1, nil
	}
	return 0, fmt.Errorf("%w: missing or zero score probabilities", ErrTransient)
}

type jevDetailItem struct {
	Type string `json:"type"`
	Loc  []any  `json:"loc"`
	// Intentionally omit "input" and raw "msg" — Jev 422 echoes request state in "input".
}

type jevDetailObject struct {
	ErrorType string `json:"error_type"`
}

// classifyTypeSafeError extracts ONLY safe metadata (status, request_id,
// error_type, 422 detail[].type + detail[].loc). It never retains or echoes
// detail[].input or raw error bodies, because Jev 422 can echo the entire
// request state.
func classifyTypeSafeError(status int, hdr http.Header, body []byte) (bool, error) {
	reqID := sanitizeIdentifier(hdr.Get("x-typesafe-request-id"))

	var envelope struct {
		Detail json.RawMessage `json:"detail"`
	}
	detailSummary := ""
	if len(body) > 0 && json.Unmarshal(body, &envelope) == nil && len(envelope.Detail) > 0 {
		var items []jevDetailItem
		if json.Unmarshal(envelope.Detail, &items) == nil && len(items) > 0 {
			first := items[0]
			var locParts []string
			for _, seg := range first.Loc {
				if s, ok := seg.(string); ok {
					if clean := sanitizeIdentifier(s); clean != "" {
						locParts = append(locParts, clean)
					}
				}
			}
			typ := sanitizeIdentifier(first.Type)
			if typ != "" || len(locParts) > 0 {
				detailSummary = fmt.Sprintf("type=%s loc=%s", typ, strings.Join(locParts, "."))
			}
		} else {
			var obj jevDetailObject
			if json.Unmarshal(envelope.Detail, &obj) == nil {
				if et := sanitizeIdentifier(obj.ErrorType); et != "" {
					detailSummary = "error_type=" + et
				}
			}
		}
	}

	var baseErr error
	retry := false
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		baseErr = ErrAuth
	case status == statusTooManyRequests || status == statusSiteOverloaded:
		baseErr = ErrRateLimited
		retry = true
	case status >= 500 && status <= 599:
		baseErr = ErrTransient
		retry = true
	case status >= 400 && status <= 499:
		baseErr = ErrBadRequest
	default:
		baseErr = ErrTransient
	}

	parts := []string{fmt.Sprintf("typesafe_jev status=%d", status)}
	if detailSummary != "" {
		parts = append(parts, detailSummary)
	}
	if reqID != "" {
		parts = append(parts, "request_id="+reqID)
	}
	return retry, fmt.Errorf("%w: %s", baseErr, strings.Join(parts, " "))
}
