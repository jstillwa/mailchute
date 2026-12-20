package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	jiraMetadataPageSize = 50
	jiraMetadataMaxPages = 4
	jsmMaxFieldsBytes    = 4096
	jsmMaxFieldEntries   = 8
	jsmMaxTextFieldRunes = 255
)

var (
	// ErrAuthFailed reports an HTTP 401 authentication failure from Jira or JSM.
	ErrAuthFailed = errors.New("integration: authentication failed")
	// ErrJSMScopeOrPermission reports an HTTP 403 scope or permission failure from Jira or JSM.
	ErrJSMScopeOrPermission = errors.New("integration: insufficient scope or permission")
	// ErrUpstreamUnavailable reports a transient upstream failure, rate limit, or malformed response from Jira or JSM.
	ErrUpstreamUnavailable = errors.New("integration: upstream service unavailable")
)

var (
	jsmScopedBaseRe = regexp.MustCompile(`^https://api\.atlassian\.com/ex/jira/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}/rest/servicedeskapi$`)
	jiraNumericIDRe = regexp.MustCompile(`^[0-9]{1,18}$`)
	jsmFieldIDRe    = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_:-]{0,63}$`)
	jsmJSONNumberRe = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)
)

// JSMFieldKind identifies a supported Tier-1 JSM request field type.
type JSMFieldKind string

const (
	JSMFieldOption    JSMFieldKind = "option"
	JSMFieldTextField JSMFieldKind = "textfield"
	JSMFieldTextArea  JSMFieldKind = "textarea"
	JSMFieldDate      JSMFieldKind = "date"
	JSMFieldNumber    JSMFieldKind = "number"
	JSMFieldArrayID   JSMFieldKind = "array_id"
)

// JiraSpace describes a Jira project visible to the connection credentials.
type JiraSpace struct {
	Key            string `json:"key"`
	Name           string `json:"name"`
	ProjectTypeKey string `json:"project_type_key"`
	IsJSM          bool   `json:"is_jsm"`
	ServiceDeskID  string `json:"service_desk_id,omitempty"`
}

// JiraSpacesResult holds discovered Jira spaces and discovery status flags.
type JiraSpacesResult struct {
	Spaces         []JiraSpace `json:"spaces"`
	Truncated      bool        `json:"truncated"`
	JSMScopeDenied bool        `json:"jsm_scope_denied"`
}

// JiraIssueType describes a creatable non-subtask Jira issue type.
type JiraIssueType struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// JiraCreateFieldCheck summarizes label support and unsupported required fields for an issue type.
type JiraCreateFieldCheck struct {
	SupportsLabels            bool     `json:"supports_labels"`
	UnsupportedRequiredFields []string `json:"unsupported_required_fields,omitempty"`
}

// JSMRequestType describes a JSM service desk request type.
type JSMRequestType struct {
	ID            string `json:"id"`
	ServiceDeskID string `json:"service_desk_id"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
}

// JSMValidValue represents an allowed option value for a JSM field.
type JSMValidValue struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// JSMRequiredField describes a required visible non-standard field on a JSM request type.
type JSMRequiredField struct {
	FieldID       string          `json:"field_id"`
	Name          string          `json:"name"`
	Kind          JSMFieldKind    `json:"kind,omitempty"`
	ValidValues   []JSMValidValue `json:"valid_values,omitempty"`
	DefaultValues []string        `json:"default_values,omitempty"`
	Unsupported   bool            `json:"unsupported"`
}

// JSMRequestTypeFields summarizes visible standard fields and required custom fields for a JSM request type.
type JSMRequestTypeFields struct {
	HasSummary     bool               `json:"has_summary"`
	HasDescription bool               `json:"has_description"`
	RequiredFields []JSMRequiredField `json:"required_fields,omitempty"`
}

// JSMFieldEntry stores one validated Tier-1 JSM field value or template.
type JSMFieldEntry struct {
	ID     string   `json:"id"`
	Kind   string   `json:"kind"`
	Value  string   `json:"value,omitempty"`
	Values []string `json:"values,omitempty"`
}

// JSMFieldPayload stores omitted standard fields and validated Tier-1 custom field entries.
type JSMFieldPayload struct {
	Omit   []string        `json:"omit,omitempty"`
	Fields []JSMFieldEntry `json:"fields,omitempty"`
}

// IsValidJiraProjectKey reports whether key matches the Jira project key pattern.
func IsValidJiraProjectKey(key string) bool {
	return jiraProjectKeyRe.MatchString(key)
}

// IsValidJiraNumericID reports whether id matches a bounded numeric Jira or JSM identifier.
func IsValidJiraNumericID(id string) bool {
	return jiraNumericIDRe.MatchString(id)
}

func deriveJSMBaseURL(apiBase, browseBase string) (string, error) {
	if apiBase == "" {
		apiBase = browseBase + "/rest/api/3"
	}
	if err := validateJiraAPIBaseURL(apiBase, browseBase); err != nil {
		return "", ErrInvalidConfig
	}
	if !strings.HasSuffix(apiBase, "/rest/api/3") {
		return "", ErrInvalidConfig
	}
	jsmBase := strings.TrimSuffix(apiBase, "/rest/api/3") + "/rest/servicedeskapi"
	if jsmBase == browseBase+"/rest/servicedeskapi" || jsmScopedBaseRe.MatchString(jsmBase) {
		return jsmBase, nil
	}
	return "", ErrInvalidConfig
}

func fetchJiraMetadataStatus(ctx context.Context, client *SafeHTTPClient, rawURL, auth string) (int, []byte, error) {
	if client == nil {
		return 0, nil, ErrUpstreamUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, ErrInvalidConfig
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	resp, err := client.DoWithMaxBody(req, maxAllowedResponseBodyBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return 0, nil, ErrResponseTooLarge
		}
		if errors.Is(err, ErrTimeout) {
			return 0, nil, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, ErrTimeout)
		}
		return 0, nil, ErrUpstreamUnavailable
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		return resp.StatusCode, resp.Body, nil
	case resp.StatusCode == http.StatusNotFound:
		return resp.StatusCode, nil, nil
	case resp.StatusCode == http.StatusUnauthorized:
		return resp.StatusCode, nil, ErrAuthFailed
	case resp.StatusCode == http.StatusForbidden:
		return resp.StatusCode, nil, ErrJSMScopeOrPermission
	default:
		return resp.StatusCode, nil, ErrUpstreamUnavailable
	}
}

func fetchJiraMetadataJSON(ctx context.Context, client *SafeHTTPClient, rawURL, auth string) ([]byte, error) {
	status, body, err := fetchJiraMetadataStatus(ctx, client, rawURL, auth)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, ErrUpstreamUnavailable
	}
	return body, nil
}

func hasMoreJiraPages(isLast *bool, total *int, startAt, count int) bool {
	if isLast != nil && *isLast {
		return false
	}
	if count == 0 {
		return false
	}
	if total != nil && startAt+count >= *total {
		return false
	}
	if isLast == nil && count < jiraMetadataPageSize {
		return false
	}
	return true
}

// ListJiraSpaces lists live creatable Jira projects and enriches service desk spaces with IDs.
func ListJiraSpaces(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte) (JiraSpacesResult, error) {
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return JiraSpacesResult{}, err
	}

	var res JiraSpacesResult
	var hasJSM bool
	hasMore := false
	startAt := 0
	for page := 0; page < jiraMetadataMaxPages; page++ {
		u := resolved.jiraBase + "/project/search?status=live&action=create&maxResults=" +
			strconv.Itoa(jiraMetadataPageSize) + "&startAt=" + strconv.Itoa(startAt)
		body, ferr := fetchJiraMetadataJSON(ctx, client, u, resolved.auth)
		if ferr != nil {
			return JiraSpacesResult{}, ferr
		}
		var doc struct {
			IsLast *bool `json:"isLast"`
			Total  *int  `json:"total"`
			Values []struct {
				Key            string `json:"key"`
				Name           string `json:"name"`
				ProjectTypeKey string `json:"projectTypeKey"`
			} `json:"values"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return JiraSpacesResult{}, ErrUpstreamUnavailable
		}
		for _, v := range doc.Values {
			isJSM := v.ProjectTypeKey == "service_desk"
			if isJSM {
				hasJSM = true
			}
			res.Spaces = append(res.Spaces, JiraSpace{
				Key:            strings.TrimSpace(v.Key),
				Name:           v.Name,
				ProjectTypeKey: v.ProjectTypeKey,
				IsJSM:          isJSM,
			})
		}
		hasMore = hasMoreJiraPages(doc.IsLast, doc.Total, startAt, len(doc.Values))
		if !hasMore {
			break
		}
		startAt += len(doc.Values)
	}
	res.Truncated = hasMore

	if !hasJSM {
		return res, nil
	}

	sdByKey := make(map[string]string)
	start := 0
	for page := 0; page < jiraMetadataMaxPages; page++ {
		u := resolved.jsmBase + "/servicedesk?start=" + strconv.Itoa(start) + "&limit=" + strconv.Itoa(jiraMetadataPageSize)
		body, ferr := fetchJiraMetadataJSON(ctx, client, u, resolved.auth)
		if ferr != nil {
			if errors.Is(ferr, ErrJSMScopeOrPermission) {
				res.JSMScopeDenied = true
				return res, nil
			}
			return JiraSpacesResult{}, ferr
		}
		var doc struct {
			IsLastPage *bool `json:"isLastPage"`
			Values     []struct {
				ID         string `json:"id"`
				ProjectKey string `json:"projectKey"`
			} `json:"values"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return JiraSpacesResult{}, ErrUpstreamUnavailable
		}
		for _, v := range doc.Values {
			pk := strings.TrimSpace(v.ProjectKey)
			id := strings.TrimSpace(v.ID)
			if pk != "" && jiraNumericIDRe.MatchString(id) {
				sdByKey[pk] = id
			}
		}
		if !hasMoreJiraPages(doc.IsLastPage, nil, start, len(doc.Values)) {
			break
		}
		start += len(doc.Values)
	}

	for i := range res.Spaces {
		if res.Spaces[i].IsJSM {
			res.Spaces[i].ServiceDeskID = sdByKey[res.Spaces[i].Key]
		}
	}
	return res, nil
}

// LookupJiraSpace fetches a single Jira project by key and enriches service desk ID when applicable.
func LookupJiraSpace(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, projectKey string) (JiraSpace, bool, error) {
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return JiraSpace{}, false, err
	}
	if !jiraProjectKeyRe.MatchString(projectKey) {
		return JiraSpace{}, false, ErrInvalidNodeParams
	}
	escapedKey := url.PathEscape(projectKey)
	status, body, err := fetchJiraMetadataStatus(ctx, client, resolved.jiraBase+"/project/"+escapedKey, resolved.auth)
	if err != nil {
		return JiraSpace{}, false, err
	}
	if status == http.StatusNotFound {
		return JiraSpace{}, false, nil
	}
	var doc struct {
		Key            string `json:"key"`
		Name           string `json:"name"`
		ProjectTypeKey string `json:"projectTypeKey"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return JiraSpace{}, false, ErrUpstreamUnavailable
	}
	key := strings.TrimSpace(doc.Key)
	if key == "" {
		return JiraSpace{}, false, ErrUpstreamUnavailable
	}
	isJSM := doc.ProjectTypeKey == "service_desk"
	space := JiraSpace{
		Key:            key,
		Name:           doc.Name,
		ProjectTypeKey: doc.ProjectTypeKey,
		IsJSM:          isJSM,
	}
	if !isJSM {
		return space, true, nil
	}
	sdStatus, sdBody, sdErr := fetchJiraMetadataStatus(ctx, client, resolved.jsmBase+"/servicedesk/"+escapedKey, resolved.auth)
	if sdErr != nil {
		if errors.Is(sdErr, ErrJSMScopeOrPermission) {
			return space, true, nil
		}
		return JiraSpace{}, false, sdErr
	}
	if sdStatus == http.StatusNotFound {
		return space, true, nil
	}
	var sdDoc struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(sdBody, &sdDoc); err != nil {
		return JiraSpace{}, false, ErrUpstreamUnavailable
	}
	if id := strings.TrimSpace(sdDoc.ID); jiraNumericIDRe.MatchString(id) {
		space.ServiceDeskID = id
	}
	return space, true, nil
}

// LookupJSMServiceDesk fetches a single JSM service desk by numeric serviceDeskID.
func LookupJSMServiceDesk(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, serviceDeskID string) (JiraSpace, bool, error) {
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return JiraSpace{}, false, err
	}
	if !jiraNumericIDRe.MatchString(serviceDeskID) {
		return JiraSpace{}, false, ErrInvalidNodeParams
	}
	status, body, err := fetchJiraMetadataStatus(ctx, client, resolved.jsmBase+"/servicedesk/"+url.PathEscape(serviceDeskID), resolved.auth)
	if err != nil {
		return JiraSpace{}, false, err
	}
	if status == http.StatusNotFound {
		return JiraSpace{}, false, nil
	}
	var doc struct {
		ID          string `json:"id"`
		ProjectKey  string `json:"projectKey"`
		ProjectName string `json:"projectName"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return JiraSpace{}, false, ErrUpstreamUnavailable
	}
	id := strings.TrimSpace(doc.ID)
	pk := strings.TrimSpace(doc.ProjectKey)
	if pk == "" || !jiraNumericIDRe.MatchString(id) {
		return JiraSpace{}, false, ErrUpstreamUnavailable
	}
	return JiraSpace{
		Key:            pk,
		Name:           doc.ProjectName,
		ProjectTypeKey: "service_desk",
		IsJSM:          true,
		ServiceDeskID:  id,
	}, true, nil
}

type jiraIssueTypeRaw struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Subtask        bool   `json:"subtask"`
	HierarchyLevel int    `json:"hierarchyLevel"`
}

func listJiraIssueTypesRaw(ctx context.Context, client *SafeHTTPClient, jiraBase, auth, projectKey string) ([]jiraIssueTypeRaw, error) {
	if !jiraProjectKeyRe.MatchString(projectKey) {
		return nil, ErrInvalidNodeParams
	}
	var out []jiraIssueTypeRaw
	escapedProject := url.PathEscape(projectKey)
	startAt := 0
	for page := 0; page < jiraMetadataMaxPages; page++ {
		u := jiraBase + "/issue/createmeta/" + escapedProject + "/issuetypes?maxResults=" +
			strconv.Itoa(jiraMetadataPageSize) + "&startAt=" + strconv.Itoa(startAt)
		body, err := fetchJiraMetadataJSON(ctx, client, u, auth)
		if err != nil {
			return nil, err
		}
		var doc struct {
			IsLast     *bool              `json:"isLast"`
			Total      *int               `json:"total"`
			Values     []jiraIssueTypeRaw `json:"values"`
			IssueTypes []jiraIssueTypeRaw `json:"issueTypes"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, ErrUpstreamUnavailable
		}
		items := doc.Values
		if len(items) == 0 {
			items = doc.IssueTypes
		}
		out = append(out, items...)
		if !hasMoreJiraPages(doc.IsLast, doc.Total, startAt, len(items)) {
			break
		}
		startAt += len(items)
	}
	return out, nil
}

// ListJiraIssueTypes lists non-subtask creatable issue types for projectKey via paginated createmeta.
func ListJiraIssueTypes(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, projectKey string) ([]JiraIssueType, error) {
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return nil, err
	}
	raw, err := listJiraIssueTypesRaw(ctx, client, resolved.jiraBase, resolved.auth, projectKey)
	if err != nil {
		return nil, err
	}
	out := make([]JiraIssueType, 0, len(raw))
	for _, it := range raw {
		if it.Subtask || it.HierarchyLevel < 0 {
			continue
		}
		out = append(out, JiraIssueType{
			ID:          it.ID,
			Name:        it.Name,
			Description: it.Description,
		})
	}
	return out, nil
}

func hasNonEmptyJSONValue(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	switch trimmed {
	case "", "null", `""`, "[]", "{}":
		return false
	default:
		return true
	}
}

func inspectJiraIssueTypeCreateFieldsWithAuth(ctx context.Context, client *SafeHTTPClient, jiraBase, auth, projectKey, issueTypeID string) (JiraCreateFieldCheck, error) {
	if !jiraProjectKeyRe.MatchString(projectKey) || !jiraNumericIDRe.MatchString(issueTypeID) {
		return JiraCreateFieldCheck{}, ErrInvalidNodeParams
	}
	var check JiraCreateFieldCheck
	seenUnsupported := make(map[string]struct{})
	escapedProject := url.PathEscape(projectKey)
	escapedTypeID := url.PathEscape(issueTypeID)
	standardFields := map[string]bool{
		"project":     true,
		"issuetype":   true,
		"summary":     true,
		"description": true,
	}

	startAt := 0
	for page := 0; page < jiraMetadataMaxPages; page++ {
		u := jiraBase + "/issue/createmeta/" + escapedProject + "/issuetypes/" + escapedTypeID +
			"?maxResults=" + strconv.Itoa(jiraMetadataPageSize) + "&startAt=" + strconv.Itoa(startAt)
		body, err := fetchJiraMetadataJSON(ctx, client, u, auth)
		if err != nil {
			return JiraCreateFieldCheck{}, err
		}
		type fieldRaw struct {
			FieldID         string          `json:"fieldId"`
			Key             string          `json:"key"`
			Name            string          `json:"name"`
			Required        bool            `json:"required"`
			HasDefaultValue bool            `json:"hasDefaultValue"`
			DefaultValue    json.RawMessage `json:"defaultValue"`
		}
		var doc struct {
			IsLast *bool      `json:"isLast"`
			Total  *int       `json:"total"`
			Values []fieldRaw `json:"values"`
			Fields []fieldRaw `json:"fields"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return JiraCreateFieldCheck{}, ErrUpstreamUnavailable
		}
		items := doc.Values
		if len(items) == 0 {
			items = doc.Fields
		}
		for _, f := range items {
			fieldID := strings.TrimSpace(f.FieldID)
			key := strings.TrimSpace(f.Key)
			if fieldID == "labels" || key == "labels" {
				check.SupportsLabels = true
			}
			if !f.Required || f.HasDefaultValue || hasNonEmptyJSONValue(f.DefaultValue) {
				continue
			}
			if standardFields[fieldID] || standardFields[key] {
				continue
			}
			name := strings.TrimSpace(f.Name)
			if name == "" {
				name = fieldID
				if name == "" {
					name = key
				}
			}
			if name == "" {
				continue
			}
			if _, exists := seenUnsupported[name]; !exists {
				seenUnsupported[name] = struct{}{}
				check.UnsupportedRequiredFields = append(check.UnsupportedRequiredFields, name)
			}
		}
		if !hasMoreJiraPages(doc.IsLast, doc.Total, startAt, len(items)) {
			break
		}
		startAt += len(items)
	}
	return check, nil
}

// InspectJiraIssueTypeCreateFields inspects createmeta fields for labels support and unsupported required fields.
func InspectJiraIssueTypeCreateFields(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, projectKey, issueTypeID string) (JiraCreateFieldCheck, error) {
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return JiraCreateFieldCheck{}, err
	}
	return inspectJiraIssueTypeCreateFieldsWithAuth(ctx, client, resolved.jiraBase, resolved.auth, projectKey, issueTypeID)
}

// ListJSMRequestTypes lists request types for a JSM service desk with manual bounded pagination.
func ListJSMRequestTypes(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, serviceDeskID string) ([]JSMRequestType, error) {
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return nil, err
	}
	if !jiraNumericIDRe.MatchString(serviceDeskID) {
		return nil, ErrInvalidNodeParams
	}
	escapedSD := url.PathEscape(serviceDeskID)
	var out []JSMRequestType
	start := 0
	for page := 0; page < jiraMetadataMaxPages; page++ {
		u := resolved.jsmBase + "/servicedesk/" + escapedSD + "/requesttype?start=" +
			strconv.Itoa(start) + "&limit=" + strconv.Itoa(jiraMetadataPageSize)
		body, err := fetchJiraMetadataJSON(ctx, client, u, resolved.auth)
		if err != nil {
			return nil, err
		}
		var doc struct {
			IsLastPage *bool `json:"isLastPage"`
			Values     []struct {
				ID            string `json:"id"`
				ServiceDeskID string `json:"serviceDeskId"`
				Name          string `json:"name"`
				Description   string `json:"description"`
			} `json:"values"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, ErrUpstreamUnavailable
		}
		for _, v := range doc.Values {
			out = append(out, JSMRequestType{
				ID:            v.ID,
				ServiceDeskID: v.ServiceDeskID,
				Name:          v.Name,
				Description:   v.Description,
			})
		}
		if !hasMoreJiraPages(doc.IsLastPage, nil, start, len(doc.Values)) {
			break
		}
		start += len(doc.Values)
	}
	return out, nil
}

type jiraSchemaRaw struct {
	Type   string `json:"type"`
	Items  string `json:"items"`
	Custom string `json:"custom"`
	System string `json:"system"`
}

func classifyJSMFieldSchema(s jiraSchemaRaw, validValuesLen int) (JSMFieldKind, bool) {
	switch s.Type {
	case "option":
		if validValuesLen > 0 {
			return JSMFieldOption, true
		}
		return "", false
	case "string":
		if strings.HasSuffix(s.Custom, ":textarea") {
			return JSMFieldTextArea, true
		}
		return JSMFieldTextField, true
	case "date":
		return JSMFieldDate, true
	case "number":
		return JSMFieldNumber, true
	case "array":
		switch s.Items {
		case "option", "component", "version":
			if validValuesLen > 0 {
				return JSMFieldArrayID, true
			}
		}
		return "", false
	default:
		return "", false
	}
}

// ListJSMRequestTypeFields fetches visible standard field presence and classifies required Tier-1 fields.
func ListJSMRequestTypeFields(ctx context.Context, client *SafeHTTPClient, configJSON, secretsJSON []byte, serviceDeskID, requestTypeID string) (JSMRequestTypeFields, error) {
	resolved, err := parseJiraResolvedConfig(configJSON, secretsJSON)
	if err != nil {
		return JSMRequestTypeFields{}, err
	}
	if !jiraNumericIDRe.MatchString(serviceDeskID) || !jiraNumericIDRe.MatchString(requestTypeID) {
		return JSMRequestTypeFields{}, ErrInvalidNodeParams
	}
	u := resolved.jsmBase + "/servicedesk/" + url.PathEscape(serviceDeskID) +
		"/requesttype/" + url.PathEscape(requestTypeID) + "/field"
	body, err := fetchJiraMetadataJSON(ctx, client, u, resolved.auth)
	if err != nil {
		return JSMRequestTypeFields{}, err
	}
	var doc struct {
		RequestTypeFields []struct {
			FieldID     string `json:"fieldId"`
			Name        string `json:"name"`
			Required    bool   `json:"required"`
			Visible     bool   `json:"visible"`
			ValidValues []struct {
				Value string `json:"value"`
				Label string `json:"label"`
			} `json:"validValues"`
			DefaultValues []struct {
				Value string `json:"value"`
			} `json:"defaultValues"`
			JiraSchema jiraSchemaRaw `json:"jiraSchema"`
		} `json:"requestTypeFields"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return JSMRequestTypeFields{}, ErrUpstreamUnavailable
	}

	var out JSMRequestTypeFields
	for _, f := range doc.RequestTypeFields {
		switch f.FieldID {
		case "summary":
			if f.Visible {
				out.HasSummary = true
			}
			continue
		case "description":
			if f.Visible {
				out.HasDescription = true
			}
			continue
		}
		if !f.Required || !f.Visible {
			continue
		}
		if !jsmFieldIDRe.MatchString(f.FieldID) {
			out.RequiredFields = append(out.RequiredFields, JSMRequiredField{
				Name:        f.Name,
				Unsupported: true,
			})
			continue
		}
		kind, supported := classifyJSMFieldSchema(f.JiraSchema, len(f.ValidValues))
		rf := JSMRequiredField{
			FieldID:     f.FieldID,
			Name:        f.Name,
			Kind:        kind,
			Unsupported: !supported,
		}
		if supported {
			if len(f.ValidValues) > 0 {
				rf.ValidValues = make([]JSMValidValue, len(f.ValidValues))
				for i, vv := range f.ValidValues {
					rf.ValidValues[i] = JSMValidValue{Value: vv.Value, Label: vv.Label}
				}
			}
			for _, dv := range f.DefaultValues {
				if dv.Value != "" {
					rf.DefaultValues = append(rf.DefaultValues, dv.Value)
				}
			}
		}
		out.RequiredFields = append(out.RequiredFields, rf)
	}
	return out, nil
}

func isBidiControl(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069)
}

func hasControlChar(s string, allowWhitespace bool) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if allowWhitespace && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) || isBidiControl(r) {
			return true
		}
	}
	return false
}

func normalizeAndValidateJSMFieldPayload(p JSMFieldPayload) (JSMFieldPayload, error) {
	var omit []string
	seenOmit := make(map[string]struct{}, 2)
	for _, o := range p.Omit {
		if o != "summary" && o != "description" {
			return JSMFieldPayload{}, ErrInvalidNodeParams
		}
		if _, dup := seenOmit[o]; !dup {
			seenOmit[o] = struct{}{}
			omit = append(omit, o)
		}
	}
	if len(p.Fields) > jsmMaxFieldEntries {
		return JSMFieldPayload{}, ErrInvalidNodeParams
	}

	seenIDs := make(map[string]struct{}, len(p.Fields))
	var fields []JSMFieldEntry
	if len(p.Fields) > 0 {
		fields = make([]JSMFieldEntry, 0, len(p.Fields))
	}
	for _, f := range p.Fields {
		if !jsmFieldIDRe.MatchString(f.ID) || f.ID == "summary" || f.ID == "description" {
			return JSMFieldPayload{}, ErrInvalidNodeParams
		}
		if _, dup := seenIDs[f.ID]; dup {
			return JSMFieldPayload{}, ErrInvalidNodeParams
		}
		seenIDs[f.ID] = struct{}{}

		switch JSMFieldKind(f.Kind) {
		case JSMFieldOption:
			if strings.TrimSpace(f.Value) == "" || hasControlChar(f.Value, false) || len(f.Values) != 0 {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
		case JSMFieldTextField:
			if strings.TrimSpace(f.Value) == "" || len(f.Values) != 0 || utf8.RuneCountInString(f.Value) > jsmMaxTextFieldRunes || hasControlChar(f.Value, false) {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
		case JSMFieldTextArea:
			if strings.TrimSpace(f.Value) == "" || len(f.Values) != 0 || hasControlChar(f.Value, true) {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
		case JSMFieldDate:
			if len(f.Value) != 10 || len(f.Values) != 0 {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
			t, err := time.Parse("2006-01-02", f.Value)
			if err != nil || t.Format("2006-01-02") != f.Value {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
		case JSMFieldNumber:
			if f.Value == "" || len(f.Values) != 0 || !jsmJSONNumberRe.MatchString(f.Value) {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
			n, err := strconv.ParseFloat(f.Value, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
		case JSMFieldArrayID:
			if f.Value != "" || len(f.Values) == 0 {
				return JSMFieldPayload{}, ErrInvalidNodeParams
			}
			seenVals := make(map[string]struct{}, len(f.Values))
			for _, v := range f.Values {
				if strings.TrimSpace(v) == "" || hasControlChar(v, false) {
					return JSMFieldPayload{}, ErrInvalidNodeParams
				}
				if _, dup := seenVals[v]; dup {
					return JSMFieldPayload{}, ErrInvalidNodeParams
				}
				seenVals[v] = struct{}{}
			}
		default:
			return JSMFieldPayload{}, ErrInvalidNodeParams
		}
		entry := JSMFieldEntry{
			ID:    f.ID,
			Kind:  f.Kind,
			Value: f.Value,
		}
		if len(f.Values) > 0 {
			entry.Values = append([]string(nil), f.Values...)
		}
		fields = append(fields, entry)
	}
	return JSMFieldPayload{Omit: omit, Fields: fields}, nil
}

// ParseJSMFieldPayload strictly decodes and validates a serialized JSMFieldPayload JSON object.
func ParseJSMFieldPayload(raw string) (JSMFieldPayload, error) {
	if len(raw) > jsmMaxFieldsBytes {
		return JSMFieldPayload{}, ErrInvalidNodeParams
	}
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return JSMFieldPayload{}, ErrInvalidNodeParams
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var p JSMFieldPayload
	if err := dec.Decode(&p); err != nil {
		return JSMFieldPayload{}, ErrInvalidNodeParams
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return JSMFieldPayload{}, ErrInvalidNodeParams
	}
	return normalizeAndValidateJSMFieldPayload(p)
}

// EncodeJSMFieldPayload validates, deduplicates omit entries, and encodes p within the 4096-byte limit.
func EncodeJSMFieldPayload(p JSMFieldPayload) (string, error) {
	norm, err := normalizeAndValidateJSMFieldPayload(p)
	if err != nil {
		return "", ErrInvalidNodeParams
	}
	b, err := json.Marshal(norm)
	if err != nil || len(b) > jsmMaxFieldsBytes {
		return "", ErrInvalidNodeParams
	}
	return string(b), nil
}
