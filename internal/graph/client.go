package graph

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultGraphBaseURL          = "https://graph.microsoft.com"
	ImmutableIDPreferHeader      = `IdType="ImmutableId"`
	DeltaMaxPageSizePreferHeader = "odata.maxpagesize=200"
	DefaultGlobalConcurrency     = 8
	DefaultPerMailboxConcurrency = 2
	DefaultMaxAttempts           = 6
	DefaultHTTPTimeout           = 30 * time.Second
	DefaultBaseRetryDelay        = 500 * time.Millisecond
	DefaultMaxRetryDelay         = 30 * time.Second
	DefaultMaxRetryAfter         = 5 * time.Minute

	maxMetadataResponseBytes = 8 << 20
	maxErrorBodyBytes        = 64 << 10
	maxPaginationPages       = 200
	deltaPageChunkLimit      = 50
)

var (
	ErrResyncRequired          = errors.New("graph: delta resync required")
	ErrCanaryFailed            = errors.New("graph: RBAC canary check failed")
	ErrCanaryTransient         = errors.New("graph: RBAC canary check transient failure")
	ErrUntrustedGraphURL       = errors.New("graph: untrusted Graph URL")
	ErrUnexpectedRedirect      = errors.New("graph: unexpected HTTP redirect refused")
	ErrDeletedItemsDestination = errors.New("graph: destination folder is under Deleted Items")
	ErrAmbiguousOutcome        = errors.New("graph: ambiguous outcome on non-idempotent request")
	ErrTransientTransport      = errors.New("graph: transient transport failure")
)

type MailClient interface {
	ResolveUser(ctx context.Context, userIDOrUPN string) (UserProfile, error)
	CheckGroupMember(ctx context.Context, userOID, groupID string) (bool, error)
	WalkFolders(ctx context.Context, mailboxID string) ([]Folder, error)
	CreateFolder(ctx context.Context, mailboxID, folderPath string) (Folder, error)
	DeltaInbox(ctx context.Context, mailboxID, deltaLink string) (DeltaResult, error)
	GetMessage(ctx context.Context, mailboxID, messageID string) (MessageSummary, error)
	GetBodyPlainText(ctx context.Context, mailboxID, messageID string) (string, error)
	GetMessageBody(ctx context.Context, mailboxID, messageID string, maxRunes int, uniqueOnly bool) (string, error)
	GetWebLink(ctx context.Context, mailboxID, messageID string) (string, error)
	FindByInternetMessageID(ctx context.Context, mailboxID, internetMessageID string) ([]MessageSummary, error)
	MoveMessage(ctx context.Context, mailboxID, messageID, destinationFolderID string) (MoveResult, error)
	PatchMessage(ctx context.Context, mailboxID, messageID string, patch MessagePatch) error
	CreateSubscription(ctx context.Context, req CreateSubscriptionRequest) (Subscription, error)
	RenewSubscription(ctx context.Context, subscriptionID string, expiresAt time.Time) (Subscription, error)
	DeleteSubscription(ctx context.Context, subscriptionID string) error
	ListSubscriptions(ctx context.Context) ([]Subscription, error)
	RBACCanaryCheck(ctx context.Context, canaryUPNs []string) error
	ListGALUsers(ctx context.Context) ([]GALDirectoryUser, error)
	ListGALGroupsWithMembers(ctx context.Context) ([]GALDirectoryGroup, map[string][]string, error)
}

// GALDirectoryUser is one enabled directory account returned for the GAL cache.
type GALDirectoryUser struct {
	ID          string
	DisplayName string
	Email       string
	Department  string
	JobTitle    string
	Country     string
}

// GALDirectoryGroup is one mail- or security-enabled directory group.
type GALDirectoryGroup struct {
	ID          string
	DisplayName string
	Mail        string
}

type UserProfile struct {
	ID                    string `json:"id"`
	UserPrincipalName     string `json:"userPrincipalName"`
	Mail                  string `json:"mail"`
	DisplayName           string `json:"displayName"`
	OnPremisesImmutableID string `json:"onPremisesImmutableId"`
	AccountEnabled        bool   `json:"accountEnabled"`
}

type CreateSubscriptionRequest struct {
	Resource                 string    `json:"resource"`
	ChangeType               string    `json:"changeType"`
	NotificationURL          string    `json:"notificationUrl"`
	LifecycleNotificationURL string    `json:"lifecycleNotificationUrl,omitempty"`
	ExpirationDateTime       time.Time `json:"expirationDateTime"`
	ClientState              string    `json:"-"`
}

type Subscription struct {
	ID                       string    `json:"id"`
	Resource                 string    `json:"resource"`
	ChangeType               string    `json:"changeType"`
	NotificationURL          string    `json:"notificationUrl"`
	LifecycleNotificationURL string    `json:"lifecycleNotificationUrl,omitempty"`
	ExpirationDateTime       time.Time `json:"expirationDateTime"`
	ApplicationID            string    `json:"applicationId,omitempty"`
	CreatorID                string    `json:"creatorId,omitempty"`
}

// GraphError records scrubbed metadata for a failed Microsoft Graph call without
// retaining OData error messages, query strings, headers, or mailbox content.
type GraphError struct {
	Method    string
	Path      string
	Status    int
	TopCode   string
	Code      string
	RequestID string
}

func (e *GraphError) Error() string {
	if e == nil {
		return "<nil>"
	}
	code := e.Code
	if code == "" {
		code = "unknown"
	}
	if e.RequestID != "" {
		return fmt.Sprintf("graph: %s %s status=%d code=%s request_id=%s", e.Method, e.Path, e.Status, code, e.RequestID)
	}
	return fmt.Sprintf("graph: %s %s status=%d code=%s", e.Method, e.Path, e.Status, code)
}

func (e *GraphError) IsNotFound() bool {
	if e == nil || e.IsStaleDestination() {
		return false
	}
	return e.Status == http.StatusNotFound ||
		strings.EqualFold(e.Code, "ErrorItemNotFound") ||
		strings.EqualFold(e.Code, "ResourceNotFound") ||
		strings.EqualFold(e.Code, "Request_ResourceNotFound")
}

func (e *GraphError) IsNeedsResync() bool {
	if e == nil {
		return false
	}
	if e.Status == http.StatusGone {
		return true
	}
	return isSyncStateErrorCode(e.Code)
}

func (e *GraphError) IsAccessDenied() bool {
	if e == nil {
		return false
	}
	return e.Status == http.StatusForbidden ||
		strings.EqualFold(e.Code, "ErrorAccessDenied") ||
		strings.EqualFold(e.Code, "Authorization_RequestDenied")
}

func (e *GraphError) IsStaleDestination() bool {
	if e == nil {
		return false
	}
	if strings.EqualFold(e.Code, "ErrorFolderNotFound") ||
		strings.EqualFold(e.Code, "ErrorSyncFolderNotFound") ||
		strings.EqualFold(e.Code, "ErrorDestinationFolderNotFound") {
		return true
	}
	if strings.HasSuffix(e.Path, "/move") &&
		(strings.EqualFold(e.Code, "ErrorInvalidIdMalformed") || strings.EqualFold(e.Code, "ErrorInvalidId")) {
		return true
	}
	return false
}

func IsNotFound(err error) bool {
	var ge *GraphError
	return errors.As(err, &ge) && ge.IsNotFound()
}

func IsNeedsResync(err error) bool {
	if errors.Is(err, ErrResyncRequired) {
		return true
	}
	var ge *GraphError
	return errors.As(err, &ge) && ge.IsNeedsResync()
}

func IsAccessDenied(err error) bool {
	var ge *GraphError
	return errors.As(err, &ge) && ge.IsAccessDenied()
}

func IsStaleDestination(err error) bool {
	var ge *GraphError
	return errors.As(err, &ge) && ge.IsStaleDestination()
}

func isSyncStateErrorCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "syncstatenotfound", "syncstateinvalid", "resyncrequired", "errorsyncstatenotfound":
		return true
	default:
		return false
	}
}

type ClientConfig struct {
	TokenSource           TokenSource
	BaseURL               string
	AllowInsecureHTTP     bool
	HTTPClient            *http.Client
	GlobalConcurrency     int
	PerMailboxConcurrency int
	MaxAttempts           int
	BaseRetryDelay        time.Duration
	MaxRetryDelay         time.Duration
	Now                   func() time.Time
	Sleep                 func(ctx context.Context, d time.Duration) error
}

type mailboxGate struct {
	sem  chan struct{}
	refs int
}

type Client struct {
	tokens          TokenSource
	baseURL         string
	allowedScheme   string
	allowedHostname string
	allowedPort     string
	httpClient      *http.Client

	globalSem       chan struct{}
	perMailboxLimit int
	semMu           sync.Mutex
	mailboxGates    map[string]*mailboxGate

	maxAttempts    int
	baseRetryDelay time.Duration
	maxRetryDelay  time.Duration
	now            func() time.Time
	sleep          func(ctx context.Context, d time.Duration) error
}

var _ MailClient = (*Client)(nil)

func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.TokenSource == nil {
		return nil, errors.New("graph: TokenSource is required")
	}

	rawBase := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if rawBase == "" {
		rawBase = DefaultGraphBaseURL
	}
	parsedBase, err := url.Parse(rawBase)
	if err != nil {
		return nil, fmt.Errorf("graph: invalid BaseURL: %w", err)
	}
	scheme := strings.ToLower(parsedBase.Scheme)
	if scheme != "https" && !(scheme == "http" && cfg.AllowInsecureHTTP) {
		return nil, fmt.Errorf("%w: BaseURL must use https", ErrUntrustedGraphURL)
	}
	if parsedBase.Hostname() == "" || parsedBase.User != nil || parsedBase.RawQuery != "" || parsedBase.Fragment != "" {
		return nil, fmt.Errorf("%w: BaseURL must be a bare origin without userinfo, query, or fragment", ErrUntrustedGraphURL)
	}

	globalLimit := cfg.GlobalConcurrency
	if globalLimit <= 0 {
		globalLimit = DefaultGlobalConcurrency
	}
	perMailboxLimit := cfg.PerMailboxConcurrency
	if perMailboxLimit <= 0 {
		perMailboxLimit = DefaultPerMailboxConcurrency
	}
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	baseDelay := cfg.BaseRetryDelay
	if baseDelay <= 0 {
		baseDelay = DefaultBaseRetryDelay
	}
	maxDelay := cfg.MaxRetryDelay
	if maxDelay <= 0 {
		maxDelay = DefaultMaxRetryDelay
	}
	if maxDelay < baseDelay {
		maxDelay = baseDelay
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}

	var hc http.Client
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	} else {
		hc = http.Client{
			Timeout: DefaultHTTPTimeout,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				ForceAttemptHTTP2:   true,
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			},
		}
	}
	if hc.Timeout <= 0 {
		hc.Timeout = DefaultHTTPTimeout
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Client{
		tokens:          cfg.TokenSource,
		baseURL:         rawBase,
		allowedScheme:   scheme,
		allowedHostname: strings.ToLower(parsedBase.Hostname()),
		allowedPort:     effectivePort(parsedBase),
		httpClient:      &hc,
		globalSem:       make(chan struct{}, globalLimit),
		perMailboxLimit: perMailboxLimit,
		mailboxGates:    make(map[string]*mailboxGate),
		maxAttempts:     maxAttempts,
		baseRetryDelay:  baseDelay,
		maxRetryDelay:   maxDelay,
		now:             nowFn,
		sleep:           sleepFn,
	}, nil
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func (c *Client) endpointURL(pathAndQuery string) string {
	if strings.HasPrefix(pathAndQuery, "/") {
		return c.baseURL + pathAndQuery
	}
	return c.baseURL + "/" + pathAndQuery
}

func (c *Client) validateGraphURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty URL", ErrUntrustedGraphURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL syntax", ErrUntrustedGraphURL)
	}
	if strings.ToLower(u.Scheme) != c.allowedScheme {
		return nil, fmt.Errorf("%w: scheme %q is not allowed", ErrUntrustedGraphURL, sanitizeIdentifier(u.Scheme))
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: URL userinfo is not allowed", ErrUntrustedGraphURL)
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("%w: URL fragment is not allowed", ErrUntrustedGraphURL)
	}
	if !strings.EqualFold(u.Hostname(), c.allowedHostname) || effectivePort(u) != c.allowedPort {
		return nil, fmt.Errorf("%w: host %q is not allowed", ErrUntrustedGraphURL, sanitizeIdentifier(u.Host))
	}
	if u.Path == "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, `\`) {
		return nil, fmt.Errorf("%w: invalid URL path", ErrUntrustedGraphURL)
	}
	return u, nil
}

func (c *Client) acquireSemaphores(ctx context.Context, mailboxID string) (func(), error) {
	key := strings.ToLower(strings.TrimSpace(mailboxID))

	var gate *mailboxGate
	if key != "" {
		c.semMu.Lock()
		gate = c.mailboxGates[key]
		if gate == nil {
			gate = &mailboxGate{sem: make(chan struct{}, c.perMailboxLimit)}
			c.mailboxGates[key] = gate
		}
		gate.refs++
		c.semMu.Unlock()

		select {
		case gate.sem <- struct{}{}:
		case <-ctx.Done():
			c.releaseMailboxRef(key, gate)
			return nil, ctx.Err()
		}
	}

	select {
	case c.globalSem <- struct{}{}:
	case <-ctx.Done():
		if gate != nil {
			<-gate.sem
			c.releaseMailboxRef(key, gate)
		}
		return nil, ctx.Err()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			<-c.globalSem
			if gate != nil {
				<-gate.sem
				c.releaseMailboxRef(key, gate)
			}
		})
	}, nil
}

func (c *Client) releaseMailboxRef(key string, gate *mailboxGate) {
	c.semMu.Lock()
	gate.refs--
	if gate.refs <= 0 {
		delete(c.mailboxGates, key)
	}
	c.semMu.Unlock()
}

func (c *Client) doJSON(ctx context.Context, mailboxID, method, rawURL string, reqBody any, respDest any) error {
	return c.doJSONWithPolicy(ctx, mailboxID, method, rawURL, nil, reqBody, respDest, true)
}

func (c *Client) doJSONWithHeaders(ctx context.Context, mailboxID, method, rawURL string, extraHeaders http.Header, reqBody any, respDest any) error {
	return c.doJSONWithPolicy(ctx, mailboxID, method, rawURL, extraHeaders, reqBody, respDest, true)
}

func (c *Client) doJSONNoAmbiguousRetry(ctx context.Context, mailboxID, method, rawURL string, reqBody any, respDest any) error {
	return c.doJSONWithPolicy(ctx, mailboxID, method, rawURL, nil, reqBody, respDest, false)
}

func (c *Client) doJSONWithPolicy(ctx context.Context, mailboxID, method, rawURL string, extraHeaders http.Header, reqBody any, respDest any, retryAmbiguous bool) error {
	data, _, err := c.doRawWithPolicy(ctx, mailboxID, method, rawURL, extraHeaders, reqBody, maxMetadataResponseBytes, false, retryAmbiguous)
	if err != nil {
		return err
	}
	if respDest == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, respDest); err != nil {
		u, _ := url.Parse(rawURL)
		path := ""
		if u != nil {
			path = u.Path
		}
		if !retryAmbiguous {
			return fmt.Errorf("%w: decode %s %s response JSON: %w", ErrAmbiguousOutcome, method, path, err)
		}
		return fmt.Errorf("graph: decode %s %s response JSON: %w", method, path, err)
	}
	return nil
}

func (c *Client) doRaw(
	ctx context.Context,
	mailboxID string,
	method string,
	rawURL string,
	reqBody any,
	maxBytes int64,
	truncateAtLimit bool,
) ([]byte, int, error) {
	return c.doRawWithPolicy(ctx, mailboxID, method, rawURL, nil, reqBody, maxBytes, truncateAtLimit, true)
}

func (c *Client) doRawWithPolicy(
	ctx context.Context,
	mailboxID string,
	method string,
	rawURL string,
	extraHeaders http.Header,
	reqBody any,
	maxBytes int64,
	truncateAtLimit bool,
	retryAmbiguous bool,
) ([]byte, int, error) {
	validatedURL, err := c.validateGraphURL(rawURL)
	if err != nil {
		return nil, 0, err
	}
	targetURL := validatedURL.String()
	scrubbedPath := validatedURL.Path

	var bodyBytes []byte
	if reqBody != nil {
		bodyBytes, err = json.Marshal(reqBody)
		if err != nil {
			return nil, 0, fmt.Errorf("graph: marshal %s %s request JSON: %w", method, scrubbedPath, err)
		}
	}

	for attempt := 1; attempt <= c.maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}

		token, err := c.tokens.Token(ctx)
		if err != nil {
			return nil, 0, err
		}

		data, status, retryDelay, shouldRetry, callErr := c.doSingleAttempt(
			ctx,
			mailboxID,
			method,
			targetURL,
			scrubbedPath,
			token,
			extraHeaders,
			bodyBytes,
			maxBytes,
			truncateAtLimit,
			retryAmbiguous,
			attempt,
		)
		if callErr == nil {
			return data, status, nil
		}
		if !shouldRetry || attempt == c.maxAttempts || ctx.Err() != nil {
			return nil, status, callErr
		}
		if sleepErr := c.sleep(ctx, retryDelay); sleepErr != nil {
			return nil, status, sleepErr
		}
	}

	return nil, 0, fmt.Errorf("graph: %s %s exhausted %d attempts", method, scrubbedPath, c.maxAttempts)
}

func (c *Client) doSingleAttempt(
	ctx context.Context,
	mailboxID string,
	method string,
	targetURL string,
	scrubbedPath string,
	token string,
	extraHeaders http.Header,
	bodyBytes []byte,
	maxBytes int64,
	truncateAtLimit bool,
	retryAmbiguous bool,
	attempt int,
) ([]byte, int, time.Duration, bool, error) {
	release, err := c.acquireSemaphores(ctx, mailboxID)
	if err != nil {
		return nil, 0, 0, false, err
	}
	defer release()

	var bodyReader io.Reader
	if bodyBytes != nil {
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, 0, 0, false, fmt.Errorf("graph: build %s %s request: %w", method, scrubbedPath, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Prefer", ImmutableIDPreferHeader)
	req.Header.Set("Accept", "application/json")
	if bodyBytes != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vals := range extraHeaders {
		if strings.EqualFold(k, "Authorization") {
			continue
		}
		if strings.EqualFold(k, "Prefer") {
			preferParts := []string{ImmutableIDPreferHeader}
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					preferParts = append(preferParts, trimmed)
				}
			}
			req.Header.Set("Prefer", strings.Join(preferParts, ", "))
			continue
		}
		first := true
		for _, v := range vals {
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				continue
			}
			if first {
				req.Header.Set(k, trimmed)
				first = false
			} else {
				req.Header.Add(k, trimmed)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, 0, 0, false, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if !retryAmbiguous {
				return nil, 0, 0, false, fmt.Errorf("%w: %s %s canceled after dispatch: %w", ErrAmbiguousOutcome, method, scrubbedPath, ctxErr)
			}
			return nil, 0, 0, false, ctxErr
		}
		// Never return *url.Error directly because url.Error.URL contains raw query parameters.
		if !retryAmbiguous {
			return nil, 0, 0, false, fmt.Errorf("%w: %s %s transport failure", ErrAmbiguousOutcome, method, scrubbedPath)
		}
		return nil, 0, c.retryDelay(attempt, ""), true, fmt.Errorf("%w: %s %s transport failure", ErrTransientTransport, method, scrubbedPath)
	}
	defer resp.Body.Close()

	status := resp.StatusCode

	if status >= 300 && status < 400 {
		drainResponseBody(resp.Body)
		return nil, status, 0, false, fmt.Errorf("%w: %s %s status=%d", ErrUnexpectedRedirect, method, scrubbedPath, status)
	}

	if status == http.StatusTooManyRequests {
		gErr := parseScrubbedGraphError(method, scrubbedPath, resp)
		delay := c.retryDelay(attempt, resp.Header.Get("Retry-After"))
		return nil, status, delay, true, gErr
	}

	if status >= 500 && status <= 599 {
		gErr := parseScrubbedGraphError(method, scrubbedPath, resp)
		if !retryAmbiguous {
			return nil, status, 0, false, fmt.Errorf("%w: %w", ErrAmbiguousOutcome, gErr)
		}
		delay := c.retryDelay(attempt, resp.Header.Get("Retry-After"))
		return nil, status, delay, true, gErr
	}

	if status >= 400 {
		gErr := parseScrubbedGraphError(method, scrubbedPath, resp)
		return nil, status, 0, false, gErr
	}

	if truncateAtLimit {
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				if !retryAmbiguous {
					return nil, status, 0, false, fmt.Errorf("%w: %s %s read canceled: %w", ErrAmbiguousOutcome, method, scrubbedPath, ctxErr)
				}
				return nil, status, 0, false, ctxErr
			}
			if !retryAmbiguous {
				return nil, status, 0, false, fmt.Errorf("%w: %s %s read response failed", ErrAmbiguousOutcome, method, scrubbedPath)
			}
			return nil, status, c.retryDelay(attempt, ""), true, fmt.Errorf("%w: %s %s read response failed", ErrTransientTransport, method, scrubbedPath)
		}
		return data, status, 0, false, nil
	}

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if !retryAmbiguous {
				return nil, status, 0, false, fmt.Errorf("%w: %s %s read canceled: %w", ErrAmbiguousOutcome, method, scrubbedPath, ctxErr)
			}
			return nil, status, 0, false, ctxErr
		}
		if !retryAmbiguous {
			return nil, status, 0, false, fmt.Errorf("%w: %s %s read response failed", ErrAmbiguousOutcome, method, scrubbedPath)
		}
		return nil, status, c.retryDelay(attempt, ""), true, fmt.Errorf("%w: %s %s read response failed", ErrTransientTransport, method, scrubbedPath)
	}
	if int64(len(data)) > maxBytes {
		return nil, status, 0, false, fmt.Errorf("graph: %s %s response exceeded %d-byte limit", method, scrubbedPath, maxBytes)
	}
	return data, status, 0, false, nil
}

type graphErrorEnvelope struct {
	Error struct {
		Code       string `json:"code"`
		InnerError *struct {
			Code      string `json:"code"`
			RequestID string `json:"request-id"`
		} `json:"innerError"`
	} `json:"error"`
}

func parseScrubbedGraphError(method, scrubbedPath string, resp *http.Response) *GraphError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	drainResponseBody(resp.Body)

	reqID := sanitizeIdentifier(resp.Header.Get("request-id"))
	if reqID == "" {
		reqID = sanitizeIdentifier(resp.Header.Get("client-request-id"))
	}

	var env graphErrorEnvelope
	topCode := ""
	code := ""
	if len(body) > 0 && json.Unmarshal(body, &env) == nil {
		topCode = sanitizeIdentifier(env.Error.Code)
		code = topCode
		if env.Error.InnerError != nil {
			innerCode := sanitizeIdentifier(env.Error.InnerError.Code)
			if isSyncStateErrorCode(innerCode) || (code == "" || strings.EqualFold(code, "BadRequest") || strings.EqualFold(code, "UnknownError")) && innerCode != "" {
				code = innerCode
			}
			if reqID == "" {
				reqID = sanitizeIdentifier(env.Error.InnerError.RequestID)
			}
		}
	}

	return &GraphError{
		Method:    method,
		Path:      scrubbedPath,
		Status:    resp.StatusCode,
		TopCode:   topCode,
		Code:      code,
		RequestID: reqID,
	}
}

func drainResponseBody(r io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, maxErrorBodyBytes))
}

func (c *Client) retryDelay(attempt int, retryAfterHeader string) time.Duration {
	if attempt < 1 {
		attempt = 1
	}

	retryAfterCap := max(c.maxRetryDelay, DefaultMaxRetryAfter)
	if parsed, ok := parseRetryAfter(retryAfterHeader, c.now()); ok {
		if parsed >= retryAfterCap {
			return retryAfterCap
		}
		jitter := randomDuration(min(c.baseRetryDelay, 250*time.Millisecond))
		if retryAfterCap-parsed <= jitter {
			return retryAfterCap
		}
		return parsed + jitter
	}

	shift := min(attempt-1, 6)
	exp := c.baseRetryDelay * time.Duration(1<<shift)
	if exp > c.maxRetryDelay {
		exp = c.maxRetryDelay
	}
	half := exp / 2
	delay := half + randomDuration(exp-half+1)
	if delay > c.maxRetryDelay {
		return c.maxRetryDelay
	}
	return delay
}

func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	val := strings.TrimSpace(raw)
	if val == "" {
		return 0, false
	}

	const maxRetryAfterSeconds = int64(math.MaxInt64 / int64(time.Second))
	if secs, err := strconv.ParseInt(val, 10, 64); err == nil {
		if secs <= 0 {
			return 0, true
		}
		if secs > maxRetryAfterSeconds {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	} else if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(val, "-") {
			return 0, true
		}
		return time.Duration(math.MaxInt64), true
	}

	if t, err := http.ParseTime(val); err == nil {
		diff := t.Sub(now)
		if diff <= 0 {
			return 0, true
		}
		return diff, true
	}

	return 0, false
}

func randomDuration(maxExclusive time.Duration) time.Duration {
	if maxExclusive <= 1 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return maxExclusive / 2
	}
	n := binary.LittleEndian.Uint64(buf[:])
	return time.Duration(n % uint64(maxExclusive))
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func requirePathSegment(name, val string) (string, error) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", fmt.Errorf("graph: %s is required", name)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return "", fmt.Errorf("graph: %s contains disallowed character", name)
		}
	}
	return url.PathEscape(trimmed), nil
}

func (c *Client) ResolveUser(ctx context.Context, userIDOrUPN string) (UserProfile, error) {
	escapedUser, err := requirePathSegment("userIDOrUPN", userIDOrUPN)
	if err != nil {
		return UserProfile{}, err
	}
	const selectFields = "id,userPrincipalName,mail,displayName,onPremisesImmutableId,accountEnabled"
	reqURL := c.endpointURL("/v1.0/users/" + escapedUser + "?$select=" + selectFields)

	var profile UserProfile
	if err := c.doJSON(ctx, userIDOrUPN, http.MethodGet, reqURL, nil, &profile); err != nil {
		return UserProfile{}, err
	}
	if strings.TrimSpace(profile.ID) == "" {
		return UserProfile{}, errors.New("graph: ResolveUser response missing user id")
	}
	return profile, nil
}

func (c *Client) CheckGroupMember(ctx context.Context, userOID, groupID string) (bool, error) {
	escapedUser, err := requirePathSegment("userOID", userOID)
	if err != nil {
		return false, err
	}
	trimmedGroup := strings.TrimSpace(groupID)
	if trimmedGroup == "" {
		return false, errors.New("graph: groupID is required")
	}

	reqURL := c.endpointURL("/v1.0/users/" + escapedUser + "/checkMemberGroups")
	payload := struct {
		GroupIDs []string `json:"groupIds"`
	}{
		GroupIDs: []string{trimmedGroup},
	}
	var resp struct {
		Value []string `json:"value"`
	}
	if err := c.doJSON(ctx, userOID, http.MethodPost, reqURL, payload, &resp); err != nil {
		return false, err
	}
	for _, matched := range resp.Value {
		if strings.EqualFold(strings.TrimSpace(matched), trimmedGroup) {
			return true, nil
		}
	}
	return false, nil
}

type createSubscriptionWireRequest struct {
	Resource                 string `json:"resource"`
	ChangeType               string `json:"changeType"`
	NotificationURL          string `json:"notificationUrl"`
	LifecycleNotificationURL string `json:"lifecycleNotificationUrl,omitempty"`
	ExpirationDateTime       string `json:"expirationDateTime"`
	ClientState              string `json:"clientState"`
	IncludeResourceData      bool   `json:"includeResourceData"`
}

func (c *Client) CreateSubscription(ctx context.Context, req CreateSubscriptionRequest) (Subscription, error) {
	resource := strings.TrimSpace(req.Resource)
	changeType := strings.TrimSpace(req.ChangeType)
	notifURL := strings.TrimSpace(req.NotificationURL)
	if resource == "" || changeType == "" || notifURL == "" || req.ClientState == "" || req.ExpirationDateTime.IsZero() {
		return Subscription{}, errors.New("graph: CreateSubscription requires resource, changeType, notificationUrl, clientState, and expirationDateTime")
	}

	wire := createSubscriptionWireRequest{
		Resource:                 resource,
		ChangeType:               changeType,
		NotificationURL:          notifURL,
		LifecycleNotificationURL: strings.TrimSpace(req.LifecycleNotificationURL),
		ExpirationDateTime:       req.ExpirationDateTime.UTC().Format(time.RFC3339),
		ClientState:              req.ClientState,
		IncludeResourceData:      false,
	}

	mailboxID := mailboxIDFromResource(resource)
	var sub Subscription
	if err := c.doJSON(ctx, mailboxID, http.MethodPost, c.endpointURL("/v1.0/subscriptions"), wire, &sub); err != nil {
		return Subscription{}, err
	}
	if strings.TrimSpace(sub.ID) == "" {
		return Subscription{}, errors.New("graph: CreateSubscription response missing subscription id")
	}
	return sub, nil
}

func (c *Client) RenewSubscription(ctx context.Context, subscriptionID string, expiresAt time.Time) (Subscription, error) {
	escapedID, err := requirePathSegment("subscriptionID", subscriptionID)
	if err != nil {
		return Subscription{}, err
	}
	if expiresAt.IsZero() {
		return Subscription{}, errors.New("graph: expiresAt is required")
	}

	payload := struct {
		ExpirationDateTime string `json:"expirationDateTime"`
	}{
		ExpirationDateTime: expiresAt.UTC().Format(time.RFC3339),
	}

	var sub Subscription
	if err := c.doJSON(ctx, "", http.MethodPatch, c.endpointURL("/v1.0/subscriptions/"+escapedID), payload, &sub); err != nil {
		return Subscription{}, err
	}
	return sub, nil
}

func (c *Client) DeleteSubscription(ctx context.Context, subscriptionID string) error {
	escapedID, err := requirePathSegment("subscriptionID", subscriptionID)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, "", http.MethodDelete, c.endpointURL("/v1.0/subscriptions/"+escapedID), nil, nil)
}

func (c *Client) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	nextURL := c.endpointURL("/v1.0/subscriptions")
	var all []Subscription

	for page := 0; page < maxPaginationPages; page++ {
		var resp struct {
			Value    []Subscription `json:"value"`
			NextLink string         `json:"@odata.nextLink"`
		}
		if err := c.doJSON(ctx, "", http.MethodGet, nextURL, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Value...)
		if strings.TrimSpace(resp.NextLink) == "" {
			return all, nil
		}
		if _, err := c.validateGraphURL(resp.NextLink); err != nil {
			return nil, err
		}
		nextURL = resp.NextLink
	}

	return nil, fmt.Errorf("graph: ListSubscriptions exceeded %d pagination pages", maxPaginationPages)
}

func mailboxIDFromResource(resource string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(resource), "/")
	trimmed = strings.TrimPrefix(trimmed, "v1.0/")
	if !strings.HasPrefix(strings.ToLower(trimmed), "users/") {
		return ""
	}
	rest := trimmed[len("users/"):]
	idx := strings.IndexAny(rest, "/(")
	if idx <= 0 {
		return rest
	}
	return rest[:idx]
}
