package decider

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	DefaultGoogleBaseURL = "https://generativelanguage.googleapis.com"
	googleDecisionsPath  = "/v1beta/decisions"
	DefaultGoogleModel   = "gemini-decision-2"
	GoogleProviderName   = "google_decisions"
)

// GoogleConfig configures the Google Gemini Decisions HTTP adapter.
type GoogleConfig struct {
	APIKey         string
	BaseURL        string // optional override for tests/proxying
	Model          string
	HTTPClient     *http.Client
	MaxAttempts    int
	BaseRetryDelay time.Duration
	MaxRetryDelay  time.Duration
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error
}

// GoogleClient implements Decider against Gemini Decisions (/v1beta/decisions).
type GoogleClient struct {
	apiKey    string
	model     string
	transport *safeTransport
}

var _ Decider = (*GoogleClient)(nil)

// NewGoogleClient constructs a Google Gemini Decisions adapter.
func NewGoogleClient(cfg GoogleConfig) (*GoogleClient, error) {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return nil, fmt.Errorf("%w: GOOGLE_DECISIONS_API_KEY is required", ErrAuth)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultGoogleModel
	}
	tr, err := newSafeTransport(cfg.BaseURL, DefaultGoogleBaseURL, googleDecisionsPath, httpClientOptions{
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
	return &GoogleClient{
		apiKey:    key,
		model:     model,
		transport: tr,
	}, nil
}

type geminiRequestWire struct {
	Model     string                     `json:"model"`
	Input     string                     `json:"input"`
	Questions map[string]jevQuestionWire `json:"questions"`
}

type geminiResponseWire struct {
	Answers        map[string]json.RawMessage `json:"answers"`
	PromptFeedback *struct {
		BlockReason string `json:"block_reason"`
	} `json:"prompt_feedback"`
	Usage *struct {
		TotalInputTokens  int `json:"total_input_tokens"`
		TotalOutputTokens int `json:"total_output_tokens"`
		TotalTokens       int `json:"total_tokens"`
	} `json:"usage"`
}

// Decide evaluates req via Gemini Decisions /v1beta/decisions.
func (c *GoogleClient) Decide(ctx context.Context, req Request) (Response, error) {
	if err := ValidateQuestion(req.Question); err != nil {
		return Response{}, err
	}

	inputBytes, err := json.Marshal(req.Email)
	if err != nil {
		return Response{}, fmt.Errorf("%w: marshal email input", ErrBadRequest)
	}
	qw, err := buildGeminiQuestion(req.Question)
	if err != nil {
		return Response{}, err
	}

	payload, err := json.Marshal(geminiRequestWire{
		Model: c.model,
		Input: string(inputBytes),
		Questions: map[string]jevQuestionWire{
			req.Question.Key: qw,
		},
	})
	if err != nil {
		return Response{}, fmt.Errorf("%w: marshal request", ErrBadRequest)
	}

	rawResp, err := c.transport.postJSON(
		ctx,
		GoogleProviderName,
		payload,
		func(r *http.Request) {
			r.Header.Set("x-goog-api-key", c.apiKey)
		},
		classifyGoogleError,
	)
	if err != nil {
		return Response{}, err
	}

	var wire geminiResponseWire
	if err := json.Unmarshal(rawResp.Body, &wire); err != nil {
		return Response{}, fmt.Errorf("%w: invalid JSON response from google_decisions", ErrTransient)
	}

	if wire.PromptFeedback != nil && strings.TrimSpace(wire.PromptFeedback.BlockReason) != "" {
		if len(wire.Answers) == 0 || isEmptyOrNullJSON(wire.Answers[req.Question.Key]) {
			return Response{}, fmt.Errorf(
				"%w: google_decisions block_reason=%s",
				ErrSafetyBlocked,
				sanitizeIdentifier(wire.PromptFeedback.BlockReason),
			)
		}
	}

	rawAns, ok := wire.Answers[req.Question.Key]
	if !ok || isEmptyOrNullJSON(rawAns) {
		return Response{}, fmt.Errorf("%w: google_decisions response missing answer", ErrTransient)
	}

	out, err := parseGeminiAnswer(req.Question, rawAns)
	if err != nil {
		return Response{}, err
	}
	out.Provider = GoogleProviderName
	// Gemini Decisions omits model in responses; synthesize from the configured model.
	out.Model = c.model
	if wire.Usage != nil {
		out.InputTokens = wire.Usage.TotalInputTokens
		out.OutputTokens = wire.Usage.TotalOutputTokens
	}

	return ValidateResponse(req.Question, out)
}

func buildGeminiQuestion(q Question) (jevQuestionWire, error) {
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
				"true_description":  q.YesCriteria,
				"false_description": q.NoCriteria,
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

func parseGeminiAnswer(q Question, raw json.RawMessage) (Response, error) {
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
			Type       string   `json:"type"`
			Noul       *float64 `json:"noul"`
			Confidence float64  `json:"confidence"`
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
		conf := ans.Confidence
		if !isUnitFloat(conf) || conf == 0 {
			conf = math.Max(val, 1-val)
		}
		return Response{
			Probability: val,
			Confidence:  conf,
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

type geminiErrorEnvelope struct {
	Error struct {
		Code    json.RawMessage `json:"code"` // string (invalid_request) or int (400)
		Message string          `json:"message"`
		Status  string          `json:"status"`
		Details []struct {
			Reason string `json:"reason"`
		} `json:"details"`
	} `json:"error"`
}

func classifyGoogleError(status int, _ http.Header, body []byte) (bool, error) {
	var env geminiErrorEnvelope
	codeStr := ""
	errStatus := ""
	reason := ""
	msgLower := ""

	if len(body) > 0 && json.Unmarshal(body, &env) == nil {
		if len(env.Error.Code) > 0 {
			var s string
			if json.Unmarshal(env.Error.Code, &s) == nil {
				codeStr = sanitizeIdentifier(s)
			} else {
				var n int
				if json.Unmarshal(env.Error.Code, &n) == nil {
					codeStr = fmt.Sprintf("%d", n)
				}
			}
		}
		errStatus = sanitizeIdentifier(env.Error.Status)
		for _, d := range env.Error.Details {
			if r := sanitizeIdentifier(d.Reason); r != "" {
				reason = r
				break
			}
		}
		msgLower = strings.ToLower(env.Error.Message)
	}

	isSafety := containsSafetySignal(codeStr) ||
		containsSafetySignal(errStatus) ||
		containsSafetySignal(reason) ||
		containsSafetySignal(msgLower)

	isAuth := status == http.StatusUnauthorized || status == http.StatusForbidden ||
		strings.EqualFold(errStatus, "PERMISSION_DENIED") ||
		strings.EqualFold(errStatus, "UNAUTHENTICATED") ||
		strings.EqualFold(reason, "API_KEY_INVALID") ||
		strings.Contains(msgLower, "api key not valid")

	var baseErr error
	retry := false
	switch {
	case isAuth:
		baseErr = ErrAuth
	case status == statusTooManyRequests || status == statusSiteOverloaded:
		baseErr = ErrRateLimited
		retry = true
	case status >= 500 && status <= 599:
		baseErr = ErrTransient
		retry = true
	case isSafety:
		baseErr = ErrSafetyBlocked
	case status >= 400 && status <= 499:
		baseErr = ErrBadRequest
	default:
		baseErr = ErrTransient
	}

	parts := []string{fmt.Sprintf("google_decisions status=%d", status)}
	if codeStr != "" {
		parts = append(parts, "code="+codeStr)
	}
	if errStatus != "" {
		parts = append(parts, "rpc_status="+errStatus)
	}
	if reason != "" {
		parts = append(parts, "reason="+reason)
	}
	return retry, fmt.Errorf("%w: %s", baseErr, strings.Join(parts, " "))
}

func containsSafetySignal(s string) bool {
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	return strings.Contains(low, "safety") ||
		strings.Contains(low, "block") ||
		strings.Contains(low, "prohibited") ||
		strings.Contains(low, "recitation") ||
		strings.Contains(low, "harm_category") ||
		strings.Contains(low, "content_filter")
}
