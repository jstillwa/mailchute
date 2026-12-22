package web

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	jiraMetaCacheTTL            = 60 * time.Second
	jiraMetaCacheMaxEntries     = 512
	jiraMetaCacheMaxBytes       = 4 << 20
	jiraMetaCacheMaxUserEntries = 64
	jiraMetaCacheMaxUserBytes   = 512 << 10
	jiraMetaMaxUserInFlight     = 4
	jiraMetaRequestTimeout      = 4 * time.Second
	jiraPickerRateLimitMax      = 30
	jiraPickerRateLimitWindow   = time.Minute
	jiraMaxRequestTypeNameRunes = 128
	jiraJSMScopeNoticeText      = "Access to Jira Service Management was denied (HTTP 403). Add classic scopes read:servicedesk-request and write:servicedesk-request to your Atlassian API token."
	jiraCoreScopeNoticeText     = "Access to Jira was denied (HTTP 403). Your Atlassian API token may be missing Jira project permission or the read:jira-work scope."
	jiraRateLimitNoticeText     = "Too many Jira metadata requests. Please wait a moment and try again."
)

var (
	jiraNodeIDPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	jiraJSMFieldIDPattern  = regexp.MustCompile(`^[a-zA-Z0-9_:-]{1,64}$`)
	errJiraMetaRateLimited = errors.New("web: jira metadata concurrency limit exceeded")
)

type jiraMetaCacheKey struct {
	userID             string
	connID             string
	connUpdatedAtMilli int64
	configSecretsHash  [32]byte
	resource           string
	resourceID         string
}

type jiraMetaCacheEntry struct {
	val       any
	sizeBytes int
	expiresAt time.Time
	seq       uint64
}

type jiraMetaFlight struct {
	done      chan struct{}
	val       any
	err       error
	skipStore bool
}

type jiraSpaceLookupResult struct {
	space integration.JiraSpace
	found bool
}

type jiraMetaCache struct {
	now          func() time.Time
	mu           sync.Mutex
	entries      map[jiraMetaCacheKey]jiraMetaCacheEntry
	flights      map[jiraMetaCacheKey]*jiraMetaFlight
	userEntries  map[string]int
	userBytes    map[string]int
	userInFlight map[string]int
	totalBytes   int
	seq          uint64
}

func newJiraMetaCache(now func() time.Time) *jiraMetaCache {
	if now == nil {
		now = time.Now
	}
	return &jiraMetaCache{
		now:          now,
		entries:      make(map[jiraMetaCacheKey]jiraMetaCacheEntry),
		flights:      make(map[jiraMetaCacheKey]*jiraMetaFlight),
		userEntries:  make(map[string]int),
		userBytes:    make(map[string]int),
		userInFlight: make(map[string]int),
	}
}

func (c *jiraMetaCache) deleteEntryLocked(k jiraMetaCacheKey) {
	e, ok := c.entries[k]
	if !ok {
		return
	}
	delete(c.entries, k)
	c.totalBytes -= e.sizeBytes
	c.userEntries[k.userID]--
	if c.userEntries[k.userID] <= 0 {
		delete(c.userEntries, k.userID)
	}
	c.userBytes[k.userID] -= e.sizeBytes
	if c.userBytes[k.userID] <= 0 {
		delete(c.userBytes, k.userID)
	}
}

func (c *jiraMetaCache) evictConnection(userID, connID string) {
	if c == nil || userID == "" || connID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.userID == userID && k.connID == connID {
			c.deleteEntryLocked(k)
		}
	}
	for k, fl := range c.flights {
		if k.userID == userID && k.connID == connID {
			fl.skipStore = true
			delete(c.flights, k)
		}
	}
}

func (c *jiraMetaCache) evictUser(userID string) {
	if c == nil || userID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.userID == userID {
			c.deleteEntryLocked(k)
		}
	}
	for k, fl := range c.flights {
		if k.userID == userID {
			fl.skipStore = true
			delete(c.flights, k)
		}
	}
}

func (c *jiraMetaCache) evictAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		c.deleteEntryLocked(k)
	}
	for k, fl := range c.flights {
		fl.skipStore = true
		delete(c.flights, k)
	}
}

func (c *jiraMetaCache) getOrLoad(
	ctx context.Context,
	key jiraMetaCacheKey,
	load func(context.Context) (any, error),
) (any, error) {
	now := c.now()

	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		if now.Before(e.expiresAt) {
			val := e.val
			c.mu.Unlock()
			return val, nil
		}
		c.deleteEntryLocked(key)
	}
	if fl, ok := c.flights[key]; ok {
		c.mu.Unlock()
		select {
		case <-fl.done:
			return fl.val, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if c.userInFlight[key.userID] >= jiraMetaMaxUserInFlight {
		c.mu.Unlock()
		return nil, errJiraMetaRateLimited
	}
	c.userInFlight[key.userID]++
	fl := &jiraMetaFlight{done: make(chan struct{})}
	c.flights[key] = fl
	c.mu.Unlock()

	// Give each cache-key flight its own fresh 4s timeout decoupled from caller cancellation;
	// every caller (including the initiator) bounds its own wait under ctx's deadline.
	flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jiraMetaRequestTimeout)

	go func() {
		var (
			val       any
			err       error
			completed bool
		)
		defer cancel()
		defer func() {
			if !completed {
				_ = recover()
				val = nil
				err = errors.New("web: jira metadata load panicked")
			}
			c.mu.Lock()
			c.userInFlight[key.userID]--
			if c.userInFlight[key.userID] <= 0 {
				delete(c.userInFlight, key.userID)
			}
			fl.val = val
			fl.err = err
			if c.flights[key] == fl {
				delete(c.flights, key)
			}
			if completed && err == nil && !fl.skipStore && isCacheableJiraMeta(val) {
				c.storeLocked(key, val, c.now())
			}
			close(fl.done)
			c.mu.Unlock()
		}()
		val, err = load(flightCtx)
		completed = true
	}()

	select {
	case <-fl.done:
		return fl.val, fl.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func isCacheableJiraMeta(val any) bool {
	if sr, ok := val.(integration.JiraSpacesResult); ok && sr.JSMScopeDenied {
		return false
	}
	if lr, ok := val.(jiraSpaceLookupResult); ok && lr.found && lr.space.IsJSM && lr.space.ServiceDeskID == "" {
		return false
	}
	return true
}

func (c *jiraMetaCache) evictOldestLocked(userID string) bool {
	var (
		oldestKey jiraMetaCacheKey
		oldestSeq uint64
		found     bool
	)
	for k, e := range c.entries {
		if userID != "" && k.userID != userID {
			continue
		}
		if !found || e.seq < oldestSeq {
			oldestKey = k
			oldestSeq = e.seq
			found = true
		}
	}
	if !found {
		return false
	}
	c.deleteEntryLocked(oldestKey)
	return true
}

func (c *jiraMetaCache) storeLocked(key jiraMetaCacheKey, val any, now time.Time) {
	size := estimateJiraMetaBytes(val)
	if size > jiraMetaCacheMaxUserBytes || size > jiraMetaCacheMaxBytes {
		return
	}
	c.deleteEntryLocked(key)
	for k, e := range c.entries {
		if !now.Before(e.expiresAt) {
			c.deleteEntryLocked(k)
		}
	}
	for c.userEntries[key.userID] >= jiraMetaCacheMaxUserEntries || c.userBytes[key.userID]+size > jiraMetaCacheMaxUserBytes {
		if !c.evictOldestLocked(key.userID) {
			break
		}
	}
	for len(c.entries) >= jiraMetaCacheMaxEntries || c.totalBytes+size > jiraMetaCacheMaxBytes {
		if !c.evictOldestLocked("") {
			break
		}
	}
	c.seq++
	c.entries[key] = jiraMetaCacheEntry{
		val:       val,
		sizeBytes: size,
		expiresAt: now.Add(jiraMetaCacheTTL),
		seq:       c.seq,
	}
	c.totalBytes += size
	c.userEntries[key.userID]++
	c.userBytes[key.userID] += size
}

func estimateJiraMetaBytes(v any) int {
	size := 64
	switch x := v.(type) {
	case integration.JiraSpacesResult:
		for _, sp := range x.Spaces {
			size += 64 + len(sp.Key) + len(sp.Name) + len(sp.ProjectTypeKey) + len(sp.ServiceDeskID)
		}
	case jiraSpaceLookupResult:
		size += 64 + len(x.space.Key) + len(x.space.Name) + len(x.space.ProjectTypeKey) + len(x.space.ServiceDeskID)
	case []integration.JiraIssueType:
		for _, it := range x {
			size += 48 + len(it.ID) + len(it.Name) + len(it.Description)
		}
	case integration.JiraCreateFieldCheck:
		for _, name := range x.UnsupportedRequiredFields {
			size += 16 + len(name)
		}
	case []integration.JSMRequestType:
		for _, rt := range x {
			size += 48 + len(rt.ID) + len(rt.ServiceDeskID) + len(rt.Name) + len(rt.Description)
		}
	case integration.JSMRequestTypeFields:
		for _, rf := range x.RequiredFields {
			size += 64 + len(rf.FieldID) + len(rf.Name) + len(rf.Kind)
			for _, vv := range rf.ValidValues {
				size += 24 + len(vv.Value) + len(vv.Label)
			}
			for _, dv := range rf.DefaultValues {
				size += 16 + len(dv)
			}
		}
	default:
		size = 256
	}
	return size
}

func jiraMetaKey(userID string, conn db.IntegrationConnection, resource, resourceID string) jiraMetaCacheKey {
	h := sha256.New()
	h.Write(conn.ConfigJSON)
	h.Write([]byte{0})
	h.Write(conn.SecretsCiphertext)
	h.Write([]byte{0})
	h.Write([]byte(conn.Status))
	var sum [32]byte
	h.Sum(sum[:0])
	return jiraMetaCacheKey{
		userID:             userID,
		connID:             conn.ID,
		connUpdatedAtMilli: conn.UpdatedAt.UnixMilli(),
		configSecretsHash:  sum,
		resource:           resource,
		resourceID:         resourceID,
	}
}

func (c *jiraMetaCache) getSpaces(
	ctx context.Context,
	client *integration.SafeHTTPClient,
	userID string,
	conn db.IntegrationConnection,
	cfgJSON, secretsJSON []byte,
) (integration.JiraSpacesResult, error) {
	key := jiraMetaKey(userID, conn, "spaces", "")
	val, err := c.getOrLoad(ctx, key, func(lctx context.Context) (any, error) {
		return integration.ListJiraSpaces(lctx, client, cfgJSON, secretsJSON)
	})
	if err != nil {
		return integration.JiraSpacesResult{}, err
	}
	return val.(integration.JiraSpacesResult), nil
}

func (c *jiraMetaCache) getLookupJiraSpace(
	ctx context.Context,
	client *integration.SafeHTTPClient,
	userID string,
	conn db.IntegrationConnection,
	cfgJSON, secretsJSON []byte,
	projectKey string,
) (integration.JiraSpace, bool, error) {
	key := jiraMetaKey(userID, conn, "space_lookup", projectKey)
	val, err := c.getOrLoad(ctx, key, func(lctx context.Context) (any, error) {
		sp, found, lErr := integration.LookupJiraSpace(lctx, client, cfgJSON, secretsJSON, projectKey)
		if lErr != nil {
			return nil, lErr
		}
		return jiraSpaceLookupResult{space: sp, found: found}, nil
	})
	if err != nil {
		return integration.JiraSpace{}, false, err
	}
	res := val.(jiraSpaceLookupResult)
	return res.space, res.found, nil
}

func (c *jiraMetaCache) getLookupJSMServiceDesk(
	ctx context.Context,
	client *integration.SafeHTTPClient,
	userID string,
	conn db.IntegrationConnection,
	cfgJSON, secretsJSON []byte,
	serviceDeskID string,
) (integration.JiraSpace, bool, error) {
	key := jiraMetaKey(userID, conn, "sd_lookup", serviceDeskID)
	val, err := c.getOrLoad(ctx, key, func(lctx context.Context) (any, error) {
		sp, found, lErr := integration.LookupJSMServiceDesk(lctx, client, cfgJSON, secretsJSON, serviceDeskID)
		if lErr != nil {
			return nil, lErr
		}
		return jiraSpaceLookupResult{space: sp, found: found}, nil
	})
	if err != nil {
		return integration.JiraSpace{}, false, err
	}
	res := val.(jiraSpaceLookupResult)
	return res.space, res.found, nil
}

func (c *jiraMetaCache) getIssueTypes(
	ctx context.Context,
	client *integration.SafeHTTPClient,
	userID string,
	conn db.IntegrationConnection,
	cfgJSON, secretsJSON []byte,
	projectKey string,
) ([]integration.JiraIssueType, error) {
	key := jiraMetaKey(userID, conn, "issue_types", projectKey)
	val, err := c.getOrLoad(ctx, key, func(lctx context.Context) (any, error) {
		return integration.ListJiraIssueTypes(lctx, client, cfgJSON, secretsJSON, projectKey)
	})
	if err != nil {
		return nil, err
	}
	return val.([]integration.JiraIssueType), nil
}

func (c *jiraMetaCache) getCreateFields(
	ctx context.Context,
	client *integration.SafeHTTPClient,
	userID string,
	conn db.IntegrationConnection,
	cfgJSON, secretsJSON []byte,
	projectKey, issueTypeID string,
) (integration.JiraCreateFieldCheck, error) {
	key := jiraMetaKey(userID, conn, "create_fields", projectKey+":"+issueTypeID)
	val, err := c.getOrLoad(ctx, key, func(lctx context.Context) (any, error) {
		return integration.InspectJiraIssueTypeCreateFields(lctx, client, cfgJSON, secretsJSON, projectKey, issueTypeID)
	})
	if err != nil {
		return integration.JiraCreateFieldCheck{}, err
	}
	return val.(integration.JiraCreateFieldCheck), nil
}

func (c *jiraMetaCache) getJSMRequestTypes(
	ctx context.Context,
	client *integration.SafeHTTPClient,
	userID string,
	conn db.IntegrationConnection,
	cfgJSON, secretsJSON []byte,
	serviceDeskID string,
) ([]integration.JSMRequestType, error) {
	key := jiraMetaKey(userID, conn, "jsm_request_types", serviceDeskID)
	val, err := c.getOrLoad(ctx, key, func(lctx context.Context) (any, error) {
		return integration.ListJSMRequestTypes(lctx, client, cfgJSON, secretsJSON, serviceDeskID)
	})
	if err != nil {
		return nil, err
	}
	return val.([]integration.JSMRequestType), nil
}

func (c *jiraMetaCache) getJSMRequestTypeFields(
	ctx context.Context,
	client *integration.SafeHTTPClient,
	userID string,
	conn db.IntegrationConnection,
	cfgJSON, secretsJSON []byte,
	serviceDeskID, requestTypeID string,
) (integration.JSMRequestTypeFields, error) {
	key := jiraMetaKey(userID, conn, "jsm_request_type_fields", serviceDeskID+":"+requestTypeID)
	val, err := c.getOrLoad(ctx, key, func(lctx context.Context) (any, error) {
		return integration.ListJSMRequestTypeFields(lctx, client, cfgJSON, secretsJSON, serviceDeskID, requestTypeID)
	})
	if err != nil {
		return integration.JSMRequestTypeFields{}, err
	}
	return val.(integration.JSMRequestTypeFields), nil
}

type jiraSpaceOptionVM struct {
	Key      string
	Label    string
	Selected bool
}

type jiraIssueTypeOptionVM struct {
	Name     string
	Selected bool
}

type jsmRequestTypeOptionVM struct {
	ID       string
	Name     string
	Selected bool
}

type jsmValidValueOptionVM struct {
	Value    string
	Label    string
	Selected bool
}

type jsmFieldVM struct {
	FieldID  string
	Name     string
	Kind     string
	Value    string
	Options  []jsmValidValueOptionVM
	HasError bool
}

type jsmPreservedFieldVM struct {
	FieldID string
	Value   string
}

type jiraEditorVM struct {
	NodeID                 string
	Active                 bool
	PreserveSubmitted      bool
	ShowRetry              bool
	ConnectionID           string
	EffectiveMode          string
	ShowSwitchToJSM        bool
	Spaces                 []jiraSpaceOptionVM
	SpacesLoaded           bool
	SpacesTruncated        bool
	ProjectKey             string
	ProjectKeyError        bool
	ProjectKeyErrID        string
	ServiceDeskID          string
	IssueType              string
	IssueTypeError         bool
	IssueTypeErrID         string
	IssueTypes             []jiraIssueTypeOptionVM
	IssueTypesLoaded       bool
	RequestTypeID          string
	RequestTypeError       bool
	RequestTypeErrID       string
	RequestTypes           []jsmRequestTypeOptionVM
	RequestTypesLoaded     bool
	JSMFields              []jsmFieldVM
	PreservedFieldValues   []jsmPreservedFieldVM
	RenderedFieldIDsCSV    string
	OmitFieldsCSV          string
	HasUnsupportedRequired bool
	UnsupportedFieldNames  []string
	ScopeNotice            string
	ErrorNotice            string
	MalformedNotice        string
	FieldError             string
	ThreadComments         bool
	ThreadCommentsPresent  bool
	ThreadCommentsDisabled bool
}

type jiraEditorInput struct {
	NodeID                string
	Conn                  db.IntegrationConnection
	UserID                string
	SavedParams           map[string]string
	UseOverrides          bool
	PreserveUnknownRT     bool
	ParamMode             string
	ProjectKey            string
	ServiceDeskID         string
	IssueType             string
	RequestTypeID         string
	FieldValues           map[string][]string
	SubmittedRenderedIDs  map[string]bool
	FieldError            string
	InvalidFields         map[string]bool
	ThreadComments        bool
	ThreadCommentsPresent bool
}

func (s *Server) decryptConnectionSecrets(userID string, conn db.IntegrationConnection) ([]byte, error) {
	if s.keystore == nil {
		return nil, errors.New("web: keystore is unavailable")
	}
	origin, _, _ := parseConnectionDisplayHints(conn.ConfigJSON)
	return s.keystore.Decrypt(conn.SecretsCiphertext, integration.ConnAAD(userID, conn.ID, conn.Provider, origin))
}

func parseDraftIntegrationNode(rawIR []byte, nodeID string) (*ir.Integration, error) {
	wf, err := ir.Parse(rawIR)
	if err != nil {
		return nil, err
	}
	n := wf.Nodes[ir.NodeID(nodeID)]
	if n == nil || n.Type != ir.TypeIntegration || n.Integration == nil {
		return nil, nil
	}
	return n.Integration, nil
}

func parseThreadCommentsFlag(vals url.Values) (enabled, present bool) {
	present = strings.TrimSpace(vals.Get("param_thread_comments_present")) == "1"
	enabled = strings.TrimSpace(vals.Get("param_thread_comments")) == "1"
	return enabled, present
}

func resolveThreadComments(enabled, present bool, saved map[string]string) bool {
	if present {
		return enabled
	}
	if enabled {
		return true
	}
	return saved != nil && saved["thread_comments"] == "1"
}

func tokenSet(tokens []string) map[string]bool {
	if len(tokens) == 0 {
		return nil
	}
	out := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		out[t] = true
	}
	return out
}

func cleanJiraNodeID(raw string) string {
	s := strings.TrimSpace(raw)
	if jiraNodeIDPattern.MatchString(s) {
		return s
	}
	return "editor"
}

func splitCSVTokens(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func sanitizeRequestTypeName(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	s := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(s) > jiraMaxRequestTypeNameRunes {
		runes := []rune(s)
		s = strings.TrimSpace(string(runes[:jiraMaxRequestTypeNameRunes]))
	}
	return s
}

type jiraEditorFormState struct {
	paramMode             string
	projectKey            string
	serviceDeskID         string
	issueType             string
	requestTypeID         string
	unsupportedRequired   bool
	renderedIDs           []string
	fieldValues           map[string][]string
	threadComments        bool
	threadCommentsPresent bool
	loadedConnID          string
	switchedConn          bool
}

func parseJiraEditorForm(vals url.Values, connID string) jiraEditorFormState {
	loadedConnID := strings.TrimSpace(vals.Get("jira_loaded_connection_id"))
	if loadedConnID != "" && loadedConnID != connID {
		return jiraEditorFormState{
			loadedConnID: loadedConnID,
			switchedConn: true,
		}
	}
	tcEnabled, tcPresent := parseThreadCommentsFlag(vals)
	return jiraEditorFormState{
		paramMode:             strings.ToLower(strings.TrimSpace(vals.Get("param_mode"))),
		projectKey:            strings.TrimSpace(vals.Get("param_project_key")),
		serviceDeskID:         strings.TrimSpace(vals.Get("param_service_desk_id")),
		issueType:             strings.TrimSpace(vals.Get("param_issue_type")),
		requestTypeID:         strings.TrimSpace(vals.Get("param_request_type_id")),
		unsupportedRequired:   vals.Get("jsm_has_unsupported_required") == "1",
		renderedIDs:           splitCSVTokens(vals.Get("jsm_rendered_field_ids")),
		fieldValues:           extractJSMFieldFormValues(vals),
		threadComments:        tcEnabled,
		threadCommentsPresent: tcPresent,
		loadedConnID:          loadedConnID,
	}
}

func (f jiraEditorFormState) editorInput(
	nodeID string,
	conn db.IntegrationConnection,
	userID string,
	savedParams map[string]string,
	fieldError string,
) jiraEditorInput {
	return jiraEditorInput{
		NodeID:                nodeID,
		Conn:                  conn,
		UserID:                userID,
		SavedParams:           savedParams,
		UseOverrides:          true,
		ParamMode:             f.paramMode,
		ProjectKey:            f.projectKey,
		ServiceDeskID:         f.serviceDeskID,
		IssueType:             f.issueType,
		RequestTypeID:         f.requestTypeID,
		FieldValues:           f.fieldValues,
		SubmittedRenderedIDs:  tokenSet(f.renderedIDs),
		FieldError:            fieldError,
		ThreadComments:        f.threadComments,
		ThreadCommentsPresent: f.threadCommentsPresent,
	}
}

func (f jiraEditorFormState) preserveVM(nodeID, connID, errMsg string, threadCommentsDisabled bool) *jiraEditorVM {
	mode := f.paramMode
	if mode != "jira" && mode != "jsm" {
		mode = ""
	}
	return &jiraEditorVM{
		NodeID:                 nodeID,
		PreserveSubmitted:      true,
		ShowRetry:              true,
		ConnectionID:           connID,
		EffectiveMode:          mode,
		ProjectKey:             f.projectKey,
		ServiceDeskID:          f.serviceDeskID,
		IssueType:              f.issueType,
		RequestTypeID:          f.requestTypeID,
		RenderedFieldIDsCSV:    strings.Join(f.renderedIDs, ","),
		HasUnsupportedRequired: f.unsupportedRequired,
		PreservedFieldValues:   flattenSubmittedFieldValues(f.fieldValues),
		ErrorNotice:            errMsg,
		ThreadComments:         f.threadComments,
		ThreadCommentsPresent:  f.threadCommentsPresent,
		ThreadCommentsDisabled: threadCommentsDisabled,
	}
}

func extractJSMFieldFormValues(vals url.Values) map[string][]string {
	const prefix = "jsm_field_val_"
	var keys []string
	for k := range vals {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		fid := strings.TrimPrefix(k, prefix)
		if !jiraJSMFieldIDPattern.MatchString(fid) {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	out := make(map[string][]string, len(keys))
	for _, k := range keys {
		fid := strings.TrimPrefix(k, prefix)
		vs := vals[k]
		copied := make([]string, len(vs))
		copy(copied, vs)
		out[fid] = copied
	}
	return out
}

func flattenSubmittedFieldValues(fieldVals map[string][]string) []jsmPreservedFieldVM {
	if len(fieldVals) == 0 {
		return nil
	}
	keys := make([]string, 0, len(fieldVals))
	for fid := range fieldVals {
		keys = append(keys, fid)
	}
	sort.Strings(keys)
	var out []jsmPreservedFieldVM
	for _, fid := range keys {
		for _, v := range fieldVals[fid] {
			out = append(out, jsmPreservedFieldVM{FieldID: fid, Value: v})
		}
	}
	return out
}

func decodeSavedJSMFieldValues(saved map[string]string) map[string][]string {
	raw := strings.TrimSpace(saved["jsm_fields"])
	if raw == "" {
		return nil
	}
	payload, err := integration.ParseJSMFieldPayload(raw)
	if err != nil {
		return nil
	}
	if len(payload.Fields) == 0 {
		return nil
	}
	out := make(map[string][]string, len(payload.Fields))
	for _, f := range payload.Fields {
		if f.Kind == string(integration.JSMFieldArrayID) {
			out[f.ID] = append([]string(nil), f.Values...)
		} else {
			out[f.ID] = []string{f.Value}
		}
	}
	return out
}

func applyInvalidFields(vm *jiraEditorVM, invalid map[string]bool) {
	if vm == nil || len(invalid) == 0 {
		return
	}
	if invalid["project_key"] {
		vm.ProjectKeyError = true
	}
	if invalid["request_type_id"] {
		vm.RequestTypeError = true
	}
	if invalid["issue_type"] {
		vm.IssueTypeError = true
	}
}

func populateJiraErrIDs(vm *jiraEditorVM) {
	if vm == nil {
		return
	}
	vm.ProjectKeyErrID = ""
	vm.RequestTypeErrID = ""
	vm.IssueTypeErrID = ""
	if vm.ProjectKeyError {
		switch {
		case vm.FieldError != "":
			vm.ProjectKeyErrID = "err-params-" + vm.NodeID
		case vm.MalformedNotice != "":
			vm.ProjectKeyErrID = "err-malformed-" + vm.NodeID
		}
	}
	if vm.RequestTypeError {
		switch {
		case vm.FieldError != "":
			vm.RequestTypeErrID = "err-params-" + vm.NodeID
		case vm.HasUnsupportedRequired && len(vm.UnsupportedFieldNames) > 0:
			vm.RequestTypeErrID = "err-unsupported-" + vm.NodeID
		case vm.MalformedNotice != "":
			vm.RequestTypeErrID = "err-malformed-" + vm.NodeID
		}
	}
	if vm.IssueTypeError {
		switch {
		case vm.FieldError != "":
			vm.IssueTypeErrID = "err-params-" + vm.NodeID
		case vm.HasUnsupportedRequired && len(vm.UnsupportedFieldNames) > 0:
			vm.IssueTypeErrID = "err-unsupported-" + vm.NodeID
		case vm.MalformedNotice != "":
			vm.IssueTypeErrID = "err-malformed-" + vm.NodeID
		}
	}
}

func jiraScopeNotice(isJSM bool) string {
	if isJSM {
		return jiraJSMScopeNoticeText
	}
	return jiraCoreScopeNoticeText
}

func isTransientUpstreamErr(err error) bool {
	return errors.Is(err, integration.ErrUpstreamUnavailable) ||
		errors.Is(err, integration.ErrTimeout) ||
		errors.Is(err, context.DeadlineExceeded)
}

func shouldSkipUpstreamReload(err error) bool {
	if err == nil {
		return false
	}
	return isTransientUpstreamErr(err) ||
		errors.Is(err, errJiraMetaRateLimited) ||
		errors.Is(err, integration.ErrAuthFailed) ||
		errors.Is(err, integration.ErrJSMScopeOrPermission) ||
		errors.Is(err, integration.ErrResponseTooLarge)
}

func jiraMetaErrorNotice(err error, isJSM bool) string {
	switch {
	case errors.Is(err, errJiraMetaRateLimited):
		return jiraRateLimitNoticeText
	case errors.Is(err, integration.ErrAuthFailed):
		return "Could not load Jira metadata — authentication failed. Check your Atlassian API token and try again."
	case errors.Is(err, integration.ErrJSMScopeOrPermission):
		return jiraScopeNotice(isJSM)
	case errors.Is(err, integration.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return "Could not load Jira metadata — request timed out. Please try again."
	case errors.Is(err, integration.ErrResponseTooLarge):
		return "Could not load Jira metadata — response was too large. Please try again."
	default:
		return "Could not load Jira metadata — service is temporarily unavailable. Please try again."
	}
}

func applyJiraMetaErr(vm *jiraEditorVM, err error, isJSM bool, fieldVals map[string][]string) {
	if errors.Is(err, integration.ErrJSMScopeOrPermission) {
		vm.ScopeNotice = jiraScopeNotice(isJSM)
		return
	}
	if vm.ErrorNotice == "" {
		vm.ErrorNotice = jiraMetaErrorNotice(err, isJSM)
	}
	if isTransientUpstreamErr(err) || errors.Is(err, errJiraMetaRateLimited) {
		vm.ShowRetry = true
		if len(vm.JSMFields) == 0 {
			vm.PreservedFieldValues = flattenSubmittedFieldValues(fieldVals)
		}
	}
}

func (s *Server) allowJiraPickerRequest(userID string) bool {
	now := s.now()
	cutoff := now.Add(-jiraPickerRateLimitWindow)

	s.jiraPickerMu.Lock()
	defer s.jiraPickerMu.Unlock()

	pruneRateHitsLocked(s.jiraPickerHits, cutoff)

	if len(s.jiraPickerHits[userID]) >= jiraPickerRateLimitMax {
		return false
	}
	s.jiraPickerHits[userID] = append(s.jiraPickerHits[userID], now)
	return true
}

func (s *Server) loadJiraEditorVM(ctx context.Context, in jiraEditorInput) *jiraEditorVM {
	nodeID := cleanJiraNodeID(in.NodeID)
	paramMode := strings.ToLower(strings.TrimSpace(in.ParamMode))
	if paramMode != "jira" && paramMode != "jsm" {
		paramMode = ""
	}

	projectKey := strings.TrimSpace(in.ProjectKey)
	serviceDeskID := strings.TrimSpace(in.ServiceDeskID)
	issueType := strings.TrimSpace(in.IssueType)
	requestTypeID := strings.TrimSpace(in.RequestTypeID)
	saved := in.SavedParams

	if !in.UseOverrides && saved != nil {
		if projectKey == "" {
			projectKey = strings.TrimSpace(saved["project_key"])
		}
		if serviceDeskID == "" {
			serviceDeskID = strings.TrimSpace(saved["service_desk_id"])
		}
		if issueType == "" {
			issueType = strings.TrimSpace(saved["issue_type"])
		}
		if requestTypeID == "" {
			requestTypeID = strings.TrimSpace(saved["request_type_id"])
		}
	}

	isLegacySaved := saved != nil &&
		strings.TrimSpace(saved["issue_type"]) != "" &&
		strings.TrimSpace(saved["request_type_id"]) == ""

	// Keep the saved legacy issue_type on HTMX refresh when the caller only passed project_key.
	if in.UseOverrides && paramMode == "" && requestTypeID == "" && issueType == "" &&
		isLegacySaved && projectKey != "" && projectKey == strings.TrimSpace(saved["project_key"]) {
		issueType = strings.TrimSpace(saved["issue_type"])
	}

	threadComments := resolveThreadComments(in.ThreadComments, in.ThreadCommentsPresent, saved)

	vm := &jiraEditorVM{
		NodeID:                 nodeID,
		Active:                 true,
		ConnectionID:           in.Conn.ID,
		ProjectKey:             projectKey,
		ServiceDeskID:          serviceDeskID,
		IssueType:              issueType,
		RequestTypeID:          requestTypeID,
		FieldError:             in.FieldError,
		EffectiveMode:          "jira",
		ThreadComments:         threadComments,
		ThreadCommentsDisabled: s.disableThreadComments,
	}
	defer populateJiraErrIDs(vm)
	applyInvalidFields(vm, in.InvalidFields)
	if paramMode == "jsm" || requestTypeID != "" {
		vm.EffectiveMode = "jsm"
	}

	// Validate user-supplied identifiers before issuing dependent upstream hops.
	var malformedParts []string
	validProjectKey := projectKey != "" && integration.IsValidJiraProjectKey(projectKey)
	if projectKey != "" && !validProjectKey {
		malformedParts = append(malformedParts, "Invalid Jira project key format.")
		vm.ProjectKeyError = true
	}
	querySDMalformed := serviceDeskID != "" && !integration.IsValidJiraNumericID(serviceDeskID)
	if querySDMalformed {
		malformedParts = append(malformedParts, "Invalid service desk ID format.")
	}
	validRequestTypeID := requestTypeID != "" && integration.IsValidJiraNumericID(requestTypeID)
	if requestTypeID != "" && !validRequestTypeID {
		malformedParts = append(malformedParts, "Invalid request type ID format.")
		vm.RequestTypeError = true
	}
	if len(malformedParts) > 0 {
		vm.MalformedNotice = strings.Join(malformedParts, " ")
	}

	if s.keystore == nil || s.integrationClient == nil {
		if vm.ErrorNotice == "" {
			vm.ErrorNotice = "Could not load Jira metadata — service is temporarily unavailable. Please try again."
		}
		vm.ShowRetry = true
		vm.PreservedFieldValues = flattenSubmittedFieldValues(in.FieldValues)
		return vm
	}

	secrets, decErr := s.decryptConnectionSecrets(in.UserID, in.Conn)
	if decErr != nil {
		if vm.ErrorNotice == "" {
			vm.ErrorNotice = "Could not read Jira connection credentials."
		}
		return vm
	}

	metaCtx, cancel := context.WithTimeout(ctx, jiraMetaRequestTimeout)
	defer cancel()

	spacesRes, spacesErr := s.jiraMetaCache.getSpaces(metaCtx, s.integrationClient, in.UserID, in.Conn, in.Conn.ConfigJSON, secrets)
	if spacesErr != nil {
		applyJiraMetaErr(vm, spacesErr, false, in.FieldValues)
		return vm
	}

	if spacesRes.JSMScopeDenied {
		vm.ScopeNotice = jiraJSMScopeNoticeText
	}
	vm.SpacesTruncated = spacesRes.Truncated

	var selectedSpace *integration.JiraSpace
	if len(spacesRes.Spaces) > 0 {
		vm.SpacesLoaded = true
		vm.Spaces = make([]jiraSpaceOptionVM, 0, len(spacesRes.Spaces)+1)
		matched := false
		for i := range spacesRes.Spaces {
			sp := spacesRes.Spaces[i]
			sel := sp.Key == projectKey
			if sel {
				matched = true
				spCopy := sp
				selectedSpace = &spCopy
			}
			vm.Spaces = append(vm.Spaces, jiraSpaceOptionVM{
				Key:      sp.Key,
				Label:    formatJiraSpaceLabel(sp),
				Selected: sel,
			})
		}
		if projectKey != "" && !matched && !vm.SpacesTruncated {
			vm.Spaces = append(vm.Spaces, jiraSpaceOptionVM{
				Key:      projectKey,
				Label:    projectKey,
				Selected: true,
			})
		}
	}

	// On truncated tenants (>200 spaces), resolve the chosen space directly so JSM desks past #200 work.
	if selectedSpace == nil && spacesRes.Truncated && validProjectKey {
		sp, found, lErr := s.jiraMetaCache.getLookupJiraSpace(metaCtx, s.integrationClient, in.UserID, in.Conn, in.Conn.ConfigJSON, secrets, projectKey)
		if lErr != nil {
			applyJiraMetaErr(vm, lErr, false, in.FieldValues)
			return vm
		}
		if found {
			spCopy := sp
			selectedSpace = &spCopy
			if vm.SpacesLoaded {
				vm.Spaces = append(vm.Spaces, jiraSpaceOptionVM{
					Key:      sp.Key,
					Label:    formatJiraSpaceLabel(sp),
					Selected: true,
				})
			}
		}
	}

	// Determine effective mode using legacy preservation and live space type.
	switch {
	case selectedSpace != nil && !selectedSpace.IsJSM:
		vm.EffectiveMode = "jira"
		vm.RequestTypeID = ""
		vm.ServiceDeskID = ""
	case paramMode == "jsm":
		vm.EffectiveMode = "jsm"
	case paramMode == "jira" && (selectedSpace == nil || !selectedSpace.IsJSM || (isLegacySaved && projectKey == strings.TrimSpace(saved["project_key"]))):
		vm.EffectiveMode = "jira"
		if selectedSpace != nil && selectedSpace.IsJSM {
			vm.ShowSwitchToJSM = true
		}
	case requestTypeID != "":
		vm.EffectiveMode = "jsm"
	case selectedSpace != nil && selectedSpace.IsJSM:
		if isLegacySaved && projectKey == strings.TrimSpace(saved["project_key"]) {
			vm.EffectiveMode = "jira"
			vm.ShowSwitchToJSM = true
		} else {
			vm.EffectiveMode = "jsm"
		}
	default:
		vm.EffectiveMode = "jira"
	}

	if !validProjectKey {
		return vm
	}

	if selectedSpace == nil {
		if !spacesRes.Truncated && len(spacesRes.Spaces) > 0 {
			vm.ProjectKeyError = true
			if vm.MalformedNotice == "" {
				vm.MalformedNotice = "Selected Jira space was not found."
			}
		}
		return vm
	}

	if vm.EffectiveMode == "jira" {
		issueTypes, itErr := s.jiraMetaCache.getIssueTypes(metaCtx, s.integrationClient, in.UserID, in.Conn, in.Conn.ConfigJSON, secrets, projectKey)
		if itErr != nil {
			applyJiraMetaErr(vm, itErr, false, in.FieldValues)
			return vm
		}
		if len(issueTypes) > 0 {
			vm.IssueTypesLoaded = true
			vm.IssueTypes = make([]jiraIssueTypeOptionVM, 0, len(issueTypes)+1)
			var matchedIT *integration.JiraIssueType
			for i := range issueTypes {
				it := issueTypes[i]
				sel := strings.EqualFold(it.Name, issueType)
				if sel && matchedIT == nil {
					itCopy := it
					matchedIT = &itCopy
				}
				vm.IssueTypes = append(vm.IssueTypes, jiraIssueTypeOptionVM{
					Name:     it.Name,
					Selected: sel,
				})
			}
			if issueType != "" && matchedIT == nil {
				vm.IssueTypes = append(vm.IssueTypes, jiraIssueTypeOptionVM{
					Name:     issueType,
					Selected: true,
				})
			}
			if matchedIT != nil && integration.IsValidJiraNumericID(matchedIT.ID) {
				check, cfErr := s.jiraMetaCache.getCreateFields(metaCtx, s.integrationClient, in.UserID, in.Conn, in.Conn.ConfigJSON, secrets, projectKey, matchedIT.ID)
				if cfErr == nil && len(check.UnsupportedRequiredFields) > 0 {
					vm.HasUnsupportedRequired = true
					vm.UnsupportedFieldNames = append([]string(nil), check.UnsupportedRequiredFields...)
					vm.IssueTypeError = true
				}
			}
		}
		return vm
	}

	// JSM mode: require an authoritative service desk ID from the resolved JSM space.
	if querySDMalformed || !selectedSpace.IsJSM || selectedSpace.ServiceDeskID == "" {
		vm.ServiceDeskID = ""
		return vm
	}
	if serviceDeskID != "" && serviceDeskID != selectedSpace.ServiceDeskID {
		requestTypeID = ""
		validRequestTypeID = false
	}
	serviceDeskID = selectedSpace.ServiceDeskID
	if !integration.IsValidJiraNumericID(serviceDeskID) {
		vm.ServiceDeskID = ""
		return vm
	}
	vm.ServiceDeskID = serviceDeskID

	reqTypes, rtErr := s.jiraMetaCache.getJSMRequestTypes(metaCtx, s.integrationClient, in.UserID, in.Conn, in.Conn.ConfigJSON, secrets, serviceDeskID)
	if rtErr != nil {
		applyJiraMetaErr(vm, rtErr, true, in.FieldValues)
		return vm
	}

	vm.RequestTypesLoaded = true
	var matchedRT *integration.JSMRequestType
	vm.RequestTypes = make([]jsmRequestTypeOptionVM, 0, len(reqTypes)+1)
	for i := range reqTypes {
		rt := reqTypes[i]
		sel := validRequestTypeID && rt.ID == requestTypeID
		if sel {
			rtCopy := rt
			matchedRT = &rtCopy
		}
		vm.RequestTypes = append(vm.RequestTypes, jsmRequestTypeOptionVM{
			ID:       rt.ID,
			Name:     rt.Name,
			Selected: sel,
		})
	}
	if validRequestTypeID && matchedRT == nil {
		if in.PreserveUnknownRT {
			vm.RequestTypes = append(vm.RequestTypes, jsmRequestTypeOptionVM{
				ID:       requestTypeID,
				Name:     requestTypeID,
				Selected: true,
			})
		} else {
			requestTypeID = ""
			validRequestTypeID = false
		}
	}
	vm.RequestTypeID = requestTypeID

	if !validRequestTypeID || matchedRT == nil {
		return vm
	}

	rtFields, rfErr := s.jiraMetaCache.getJSMRequestTypeFields(metaCtx, s.integrationClient, in.UserID, in.Conn, in.Conn.ConfigJSON, secrets, serviceDeskID, requestTypeID)
	if rfErr != nil {
		applyJiraMetaErr(vm, rfErr, true, in.FieldValues)
		return vm
	}

	var omit []string
	if !rtFields.HasSummary {
		omit = append(omit, "summary")
	}
	if !rtFields.HasDescription {
		omit = append(omit, "description")
	}
	vm.OmitFieldsCSV = strings.Join(omit, ",")

	savedFieldVals := map[string][]string(nil)
	if saved != nil && strings.TrimSpace(saved["project_key"]) == projectKey && strings.TrimSpace(saved["request_type_id"]) == requestTypeID {
		savedFieldVals = decodeSavedJSMFieldValues(saved)
	}

	var renderedIDs []string
	for _, rf := range rtFields.RequiredFields {
		label := strings.TrimSpace(rf.Name)
		if label == "" {
			label = rf.FieldID
		}
		if rf.Unsupported {
			vm.HasUnsupportedRequired = true
			vm.UnsupportedFieldNames = append(vm.UnsupportedFieldNames, label)
			vm.RequestTypeError = true
			continue
		}

		var chosen []string
		if vals, ok := in.FieldValues[rf.FieldID]; ok {
			chosen = vals
		} else if in.SubmittedRenderedIDs[rf.FieldID] {
			chosen = nil
		} else if vals, ok := savedFieldVals[rf.FieldID]; ok {
			chosen = vals
		} else if len(rf.DefaultValues) > 0 {
			chosen = rf.DefaultValues
		}

		chosenSet := make(map[string]bool, len(chosen))
		for _, v := range chosen {
			chosenSet[v] = true
		}

		fvm := jsmFieldVM{
			FieldID:  rf.FieldID,
			Name:     label,
			Kind:     string(rf.Kind),
			HasError: in.InvalidFields[rf.FieldID],
		}
		switch rf.Kind {
		case integration.JSMFieldOption, integration.JSMFieldArrayID:
			for _, vv := range rf.ValidValues {
				fvm.Options = append(fvm.Options, jsmValidValueOptionVM{
					Value:    vv.Value,
					Label:    vv.Label,
					Selected: chosenSet[vv.Value],
				})
			}
		case integration.JSMFieldTextField, integration.JSMFieldTextArea, integration.JSMFieldDate, integration.JSMFieldNumber:
			if len(chosen) > 0 {
				fvm.Value = chosen[0]
			}
		}
		renderedIDs = append(renderedIDs, rf.FieldID)
		vm.JSMFields = append(vm.JSMFields, fvm)
	}
	vm.RenderedFieldIDsCSV = strings.Join(renderedIDs, ",")
	return vm
}

func formatJiraSpaceLabel(sp integration.JiraSpace) string {
	kindTag := " (Jira)"
	if sp.IsJSM {
		kindTag = " (JSM)"
	}
	if sp.Name != "" {
		return sp.Key + " — " + sp.Name + kindTag
	}
	return sp.Key + kindTag
}

func (s *Server) renderJiraEditorFragment(w http.ResponseWriter, status int, vm *jiraEditorVM, bodyOpt *integrationBodyOptVM) {
	w.Header().Set("Cache-Control", "private, no-store")
	s.templates.renderBlock(w, status, "board.html", "jira_editor_response", jiraEditorResponseVM{
		JiraEditor: vm,
		BodyOpt:    bodyOpt,
	})
}

func (s *Server) handleJiraEditorFragment(w http.ResponseWriter, r *http.Request, user db.User, _ db.Session) {
	q := r.URL.Query()
	nodeID := cleanJiraNodeID(q.Get("node_id"))
	connID := strings.TrimSpace(q.Get("connection_id"))
	isSubPickerRefresh := q.Has("param_project_key") ||
		q.Has("param_issue_type") ||
		q.Has("param_request_type_id") ||
		q.Has("param_mode") ||
		q.Has("param_service_desk_id") ||
		q.Has("param_thread_comments_present")

	if connID == "" {
		s.renderJiraEditorFragment(
			w,
			http.StatusOK,
			&jiraEditorVM{NodeID: nodeID},
			&integrationBodyOptVM{NodeID: nodeID, AllowBody: false, IncludeBody: false, OOB: true},
		)
		return
	}

	repo := s.db.ForUser(user.ID)
	conn, err := repo.GetConnection(r.Context(), connID)
	if err != nil || conn.Status == db.ConnDeleted {
		s.renderJiraEditorFragment(
			w,
			http.StatusNotFound,
			&jiraEditorVM{
				NodeID:      nodeID,
				ErrorNotice: "Selected connection was not found or has been deleted.",
			},
			&integrationBodyOptVM{NodeID: nodeID, AllowBody: false, IncludeBody: false, OOB: true},
		)
		return
	}

	var savedNode *ir.Integration
	if dr, dErr := repo.Draft(r.Context()); dErr == nil {
		if parsed, pErr := parseDraftIntegrationNode(dr.IRJSON, nodeID); pErr == nil {
			savedNode = parsed
		}
	}

	allowBody := s.allowsBody(conn.Provider)
	includeBody := false
	if allowBody {
		switch {
		case savedNode != nil && savedNode.ConnectionID == conn.ID:
			includeBody = savedNode.IncludeBody
		default:
			prevAllowsBody := false
			if savedNode != nil && savedNode.ConnectionID != "" {
				if prevConn, pErr := repo.GetConnection(r.Context(), savedNode.ConnectionID); pErr == nil && prevConn.Status != db.ConnDeleted {
					prevAllowsBody = s.allowsBody(prevConn.Provider)
				}
			}
			if prevAllowsBody {
				includeBody = savedNode.IncludeBody
			} else if conn.Provider == "jira" {
				includeBody = true
			}
		}
	}

	form := parseJiraEditorForm(q, conn.ID)
	var bodyOpt *integrationBodyOptVM
	if conn.Provider != "jira" || !isSubPickerRefresh || form.switchedConn {
		bodyOpt = &integrationBodyOptVM{
			NodeID:      nodeID,
			AllowBody:   allowBody,
			IncludeBody: includeBody,
			OOB:         true,
		}
	}

	if conn.Provider != "jira" {
		s.renderJiraEditorFragment(w, http.StatusOK, &jiraEditorVM{NodeID: nodeID}, bodyOpt)
		return
	}

	if !s.allowJiraPickerRequest(user.ID) {
		s.renderJiraEditorFragment(
			w,
			http.StatusTooManyRequests,
			form.preserveVM(nodeID, conn.ID, jiraRateLimitNoticeText, s.disableThreadComments),
			bodyOpt,
		)
		return
	}

	var savedParams map[string]string
	if savedNode != nil && savedNode.ConnectionID == conn.ID {
		savedParams = savedNode.Params
	}

	vm := s.loadJiraEditorVM(r.Context(), form.editorInput(nodeID, conn, user.ID, savedParams, ""))
	s.renderJiraEditorFragment(w, http.StatusOK, vm, bodyOpt)
}
