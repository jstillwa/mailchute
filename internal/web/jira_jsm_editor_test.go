package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
	"golang.org/x/net/html"
)

const testAtlassianCloudID = "564480b4-007f-40f3-b439-190b8929e081"

var (
	reProjectByKey           = regexp.MustCompile(`/rest/api/3/project/([^/]+)$`)
	reServiceDeskByIDOrKey   = regexp.MustCompile(`/rest/servicedeskapi/servicedesk/([^/]+)$`)
	reCreatemetaIssueTypes   = regexp.MustCompile(`/rest/api/3/issue/createmeta/([^/]+)/issuetypes$`)
	reCreatemetaCreateFields = regexp.MustCompile(`/rest/api/3/issue/createmeta/([^/]+)/issuetypes/([^/]+)$`)
	reJSMRequestTypes        = regexp.MustCompile(`/rest/servicedeskapi/servicedesk/([^/]+)/requesttype$`)
	reJSMRequestTypeFields   = regexp.MustCompile(`/rest/servicedeskapi/servicedesk/([^/]+)/requesttype/([^/]+)/field$`)
)

type mockAtlassianSpace struct {
	Key            string
	Name           string
	ProjectTypeKey string
	ServiceDeskID  string
}

type mockAtlassianServer struct {
	mu sync.Mutex

	projectSearchStatus     int
	serviceDeskStatus       int
	requestTypeStatus       int
	upstreamErr             error
	truncateSpaces          bool
	spaces                  []mockAtlassianSpace
	lookupSpaces            map[string]mockAtlassianSpace
	hostSpaces              map[string][]mockAtlassianSpace
	extraIssueTypes         map[string][]map[string]any
	hostIssueTypes          map[string]map[string][]map[string]any
	customRequestTypes      map[string][]map[string]string
	customRequestTypeFields map[string]string
	recordedDeadlines       []time.Time
	recordedPaths           []string

	projectSearchCalls     atomic.Int32
	projectLookupCalls     atomic.Int32
	serviceDeskCalls       atomic.Int32
	serviceDeskLookupCalls atomic.Int32
	issueTypesCalls        atomic.Int32
	createFieldsCalls      atomic.Int32
	requestTypesCalls      atomic.Int32
	requestTypeFieldsCalls atomic.Int32
	missingDeadline        atomic.Int32

	projectSearchStarted chan struct{}
	projectSearchRelease chan struct{}
	projectSearchOnce    sync.Once
}

func newMockAtlassianServer() *mockAtlassianServer {
	return &mockAtlassianServer{
		spaces: []mockAtlassianSpace{
			{Key: "ITHELP", Name: "IT Helpdesk", ProjectTypeKey: "service_desk", ServiceDeskID: "2"},
			{Key: "ITTEST", Name: "IT Test Desk", ProjectTypeKey: "service_desk", ServiceDeskID: "77"},
			{Key: "CLOPS", Name: "Clinical Ops", ProjectTypeKey: "service_desk", ServiceDeskID: "44"},
			{Key: "ZAM", Name: "IT Agent Meta", ProjectTypeKey: "software"},
			{Key: "ALT", Name: "Alt Engineering", ProjectTypeKey: "software"},
		},
		lookupSpaces:            make(map[string]mockAtlassianSpace),
		hostSpaces:              make(map[string][]mockAtlassianSpace),
		extraIssueTypes:         make(map[string][]map[string]any),
		hostIssueTypes:          make(map[string]map[string][]map[string]any),
		customRequestTypes:      make(map[string][]map[string]string),
		customRequestTypeFields: make(map[string]string),
	}
}

func (m *mockAtlassianServer) totalMetadataCalls() int32 {
	return m.projectSearchCalls.Load() +
		m.projectLookupCalls.Load() +
		m.serviceDeskCalls.Load() +
		m.serviceDeskLookupCalls.Load() +
		m.issueTypesCalls.Load() +
		m.createFieldsCalls.Load() +
		m.requestTypesCalls.Load() +
		m.requestTypeFieldsCalls.Load()
}

func (m *mockAtlassianServer) resetCounts() {
	m.projectSearchCalls.Store(0)
	m.projectLookupCalls.Store(0)
	m.serviceDeskCalls.Store(0)
	m.serviceDeskLookupCalls.Store(0)
	m.issueTypesCalls.Store(0)
	m.createFieldsCalls.Store(0)
	m.requestTypesCalls.Store(0)
	m.requestTypeFieldsCalls.Store(0)
}

func (m *mockAtlassianServer) resetPaths() {
	m.mu.Lock()
	m.recordedPaths = nil
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setLookupSpace(sp mockAtlassianSpace) {
	m.mu.Lock()
	m.lookupSpaces[sp.Key] = sp
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setProjectSearchStatus(code int) {
	m.mu.Lock()
	m.projectSearchStatus = code
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setServiceDeskStatus(code int) {
	m.mu.Lock()
	m.serviceDeskStatus = code
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setRequestTypeStatus(code int) {
	m.mu.Lock()
	m.requestTypeStatus = code
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setSpaces(spaces []mockAtlassianSpace) {
	m.mu.Lock()
	m.spaces = append([]mockAtlassianSpace(nil), spaces...)
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setHostSpaces(host string, spaces []mockAtlassianSpace) {
	m.mu.Lock()
	m.hostSpaces[strings.ToLower(host)] = append([]mockAtlassianSpace(nil), spaces...)
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setHostIssueTypes(host, projectKey string, items []map[string]any) {
	m.mu.Lock()
	h := strings.ToLower(host)
	if m.hostIssueTypes[h] == nil {
		m.hostIssueTypes[h] = make(map[string][]map[string]any)
	}
	m.hostIssueTypes[h][projectKey] = items
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setUpstreamErr(err error) {
	m.mu.Lock()
	m.upstreamErr = err
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setCustomRequestTypes(serviceDeskID string, vals []map[string]string) {
	m.mu.Lock()
	m.customRequestTypes[serviceDeskID] = vals
	m.mu.Unlock()
}

func (m *mockAtlassianServer) setCustomRequestTypeFields(serviceDeskID, requestTypeID, rawJSON string) {
	m.mu.Lock()
	m.customRequestTypeFields[serviceDeskID+":"+requestTypeID] = rawJSON
	m.mu.Unlock()
}

func (m *mockAtlassianServer) deadlines() []time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]time.Time(nil), m.recordedDeadlines...)
}

func (m *mockAtlassianServer) paths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.recordedPaths...)
}

func (m *mockAtlassianServer) recordHop(req *http.Request) error {
	dl, ok := req.Context().Deadline()
	m.mu.Lock()
	m.recordedPaths = append(m.recordedPaths, req.URL.Path)
	if ok {
		m.recordedDeadlines = append(m.recordedDeadlines, dl)
	} else {
		m.missingDeadline.Add(1)
	}
	err := m.upstreamErr
	m.mu.Unlock()
	return err
}

func (m *mockAtlassianServer) transport() *stubIntegrationTransport {
	rt := &stubIntegrationTransport{}
	rt.setHandler(m.handle)
	return rt
}

func (m *mockAtlassianServer) handle(req *http.Request) (*http.Response, error) {
	path := req.URL.Path

	if path == "/_edge/tenant_info" {
		return jsonHTTPResponse(http.StatusOK, `{"cloudId":"`+testAtlassianCloudID+`"}`), nil
	}

	if strings.HasSuffix(path, "/rest/api/3/project/search") {
		return m.handleProjectSearch(req)
	}

	if matches := reProjectByKey.FindStringSubmatch(path); len(matches) == 2 {
		return m.handleProjectLookup(req, matches[1])
	}

	if strings.HasSuffix(path, "/rest/servicedeskapi/servicedesk") {
		return m.handleServiceDesks(req)
	}

	if matches := reCreatemetaCreateFields.FindStringSubmatch(path); len(matches) == 3 {
		return m.handleCreateFields(req, matches[1], matches[2])
	}

	if matches := reCreatemetaIssueTypes.FindStringSubmatch(path); len(matches) == 2 {
		return m.handleIssueTypes(req, matches[1])
	}

	if matches := reJSMRequestTypeFields.FindStringSubmatch(path); len(matches) == 3 {
		return m.handleRequestTypeFields(req, matches[1], matches[2])
	}

	if matches := reJSMRequestTypes.FindStringSubmatch(path); len(matches) == 2 {
		return m.handleRequestTypes(req, matches[1])
	}

	if matches := reServiceDeskByIDOrKey.FindStringSubmatch(path); len(matches) == 2 {
		return m.handleServiceDeskLookup(req, matches[1])
	}

	if err := m.recordHop(req); err != nil {
		return nil, err
	}
	return defaultStubIntegrationResponse(req), nil
}

func (m *mockAtlassianServer) handleProjectSearch(req *http.Request) (*http.Response, error) {
	// TestConnection probes maxResults=1 without action=create.
	if req.URL.Query().Get("maxResults") == "1" && req.URL.Query().Get("action") == "" {
		return jsonHTTPResponse(http.StatusOK, `{"isLast":true,"total":1,"values":[{"key":"ZAM","name":"IT Agent Meta","projectTypeKey":"software"}]}`), nil
	}

	m.projectSearchCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	host := strings.ToLower(req.URL.Hostname())
	m.mu.Lock()
	started := m.projectSearchStarted
	release := m.projectSearchRelease
	status := m.projectSearchStatus
	truncate := m.truncateSpaces
	spaces := m.spaces
	if hs, ok := m.hostSpaces[host]; ok {
		spaces = hs
	}
	spaces = append([]mockAtlassianSpace(nil), spaces...)
	m.mu.Unlock()

	if started != nil && release != nil {
		m.projectSearchOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-req.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}

	if status != 0 {
		return jsonHTTPResponse(status, fmt.Sprintf(`{"message":"upstream status %d"}`, status)), nil
	}

	startAt, _ := strconv.Atoi(req.URL.Query().Get("startAt"))
	maxResults, _ := strconv.Atoi(req.URL.Query().Get("maxResults"))
	if maxResults <= 0 {
		maxResults = 50
	}

	if truncate {
		vals := make([]map[string]string, maxResults)
		for i := range vals {
			idx := startAt + i + 1
			if idx == 1 {
				vals[i] = map[string]string{"key": "ITHELP", "name": "IT Helpdesk", "projectTypeKey": "service_desk"}
				continue
			}
			vals[i] = map[string]string{
				"key":            fmt.Sprintf("PROJ%03d", idx),
				"name":           fmt.Sprintf("Project %03d", idx),
				"projectTypeKey": "software",
			}
		}
		b, _ := json.Marshal(map[string]any{
			"startAt":    startAt,
			"maxResults": maxResults,
			"total":      250,
			"isLast":     false,
			"values":     vals,
		})
		return jsonHTTPResponse(http.StatusOK, string(b)), nil
	}

	if startAt >= len(spaces) {
		return jsonHTTPResponse(http.StatusOK, `{"isLast":true,"total":0,"values":[]}`), nil
	}
	end := startAt + maxResults
	if end > len(spaces) {
		end = len(spaces)
	}
	vals := make([]map[string]string, 0, end-startAt)
	for _, sp := range spaces[startAt:end] {
		vals = append(vals, map[string]string{
			"key":            sp.Key,
			"name":           sp.Name,
			"projectTypeKey": sp.ProjectTypeKey,
		})
	}
	b, _ := json.Marshal(map[string]any{
		"startAt":    startAt,
		"maxResults": maxResults,
		"total":      len(spaces),
		"isLast":     end >= len(spaces),
		"values":     vals,
	})
	return jsonHTTPResponse(http.StatusOK, string(b)), nil
}

func (m *mockAtlassianServer) handleServiceDesks(req *http.Request) (*http.Response, error) {
	m.serviceDeskCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	host := strings.ToLower(req.URL.Hostname())
	m.mu.Lock()
	status := m.serviceDeskStatus
	spaces := m.spaces
	if hs, ok := m.hostSpaces[host]; ok {
		spaces = hs
	}
	spaces = append([]mockAtlassianSpace(nil), spaces...)
	m.mu.Unlock()

	if status != 0 {
		return jsonHTTPResponse(status, fmt.Sprintf(`{"message":"servicedesk status %d"}`, status)), nil
	}

	var vals []map[string]string
	for _, sp := range spaces {
		if sp.ServiceDeskID != "" {
			vals = append(vals, map[string]string{
				"id":         sp.ServiceDeskID,
				"projectKey": sp.Key,
			})
		}
	}
	b, _ := json.Marshal(map[string]any{
		"size":       len(vals),
		"start":      0,
		"limit":      50,
		"isLastPage": true,
		"values":     vals,
	})
	return jsonHTTPResponse(http.StatusOK, string(b)), nil
}

func (m *mockAtlassianServer) handleProjectLookup(req *http.Request, projectKey string) (*http.Response, error) {
	m.projectLookupCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	host := strings.ToLower(req.URL.Hostname())
	m.mu.Lock()
	status := m.projectSearchStatus
	spaces := m.spaces
	if hs, ok := m.hostSpaces[host]; ok {
		spaces = hs
	}
	spaces = append([]mockAtlassianSpace(nil), spaces...)
	lookup, hasLookup := m.lookupSpaces[projectKey]
	m.mu.Unlock()

	if status != 0 {
		return jsonHTTPResponse(status, fmt.Sprintf(`{"message":"upstream status %d"}`, status)), nil
	}

	if !hasLookup {
		for _, sp := range spaces {
			if sp.Key == projectKey {
				lookup = sp
				hasLookup = true
				break
			}
		}
	}
	if !hasLookup {
		return jsonHTTPResponse(http.StatusNotFound, `{"errorMessages":["No project could be found"]}`), nil
	}
	b, _ := json.Marshal(map[string]string{
		"key":            lookup.Key,
		"name":           lookup.Name,
		"projectTypeKey": lookup.ProjectTypeKey,
	})
	return jsonHTTPResponse(http.StatusOK, string(b)), nil
}

func (m *mockAtlassianServer) handleServiceDeskLookup(req *http.Request, idOrKey string) (*http.Response, error) {
	m.serviceDeskLookupCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	host := strings.ToLower(req.URL.Hostname())
	m.mu.Lock()
	status := m.serviceDeskStatus
	spaces := m.spaces
	if hs, ok := m.hostSpaces[host]; ok {
		spaces = hs
	}
	spaces = append([]mockAtlassianSpace(nil), spaces...)
	var lookupSpaces []mockAtlassianSpace
	for _, sp := range m.lookupSpaces {
		lookupSpaces = append(lookupSpaces, sp)
	}
	m.mu.Unlock()

	if status != 0 {
		return jsonHTTPResponse(status, fmt.Sprintf(`{"message":"servicedesk status %d"}`, status)), nil
	}

	all := append(spaces, lookupSpaces...)
	for _, sp := range all {
		if sp.ServiceDeskID != "" && (sp.Key == idOrKey || sp.ServiceDeskID == idOrKey) {
			b, _ := json.Marshal(map[string]string{
				"id":          sp.ServiceDeskID,
				"projectKey":  sp.Key,
				"projectName": sp.Name,
			})
			return jsonHTTPResponse(http.StatusOK, string(b)), nil
		}
	}
	return jsonHTTPResponse(http.StatusNotFound, `{"errorMessage":"Service desk not found"}`), nil
}

func (m *mockAtlassianServer) handleIssueTypes(req *http.Request, projectKey string) (*http.Response, error) {
	m.issueTypesCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	host := strings.ToLower(req.URL.Hostname())
	m.mu.Lock()
	var custom []map[string]any
	var hasCustom bool
	if byProj, ok := m.hostIssueTypes[host]; ok {
		custom, hasCustom = byProj[projectKey]
	}
	if !hasCustom {
		custom, hasCustom = m.extraIssueTypes[projectKey]
	}
	m.mu.Unlock()

	var items []map[string]any
	switch {
	case hasCustom:
		items = custom
	case projectKey == "ZAM":
		items = []map[string]any{
			{"id": "10001", "name": "Task", "description": "Standard task", "subtask": false, "hierarchyLevel": 0},
			{"id": "10005", "name": "Bug", "description": "Defect report", "subtask": false, "hierarchyLevel": 0},
			{"id": "10009", "name": "Sub-task", "description": "Child task", "subtask": true, "hierarchyLevel": -1},
			{"id": "10010", "name": "Restricted Story", "description": "Requires Customer Org", "subtask": false, "hierarchyLevel": 0},
		}
	case projectKey == "ALT":
		items = []map[string]any{
			{"id": "10201", "name": "Story", "description": "User story", "subtask": false, "hierarchyLevel": 0},
			{"id": "10202", "name": "Epic", "description": "Large epic", "subtask": false, "hierarchyLevel": 1},
		}
	case projectKey == "ITHELP":
		items = []map[string]any{
			{"id": "10101", "name": "Task", "description": "IT Task", "subtask": false, "hierarchyLevel": 0},
			{"id": "10102", "name": "Incident", "description": "IT Incident", "subtask": false, "hierarchyLevel": 0},
			{"id": "10103", "name": "Sub-task", "description": "Child task", "subtask": true, "hierarchyLevel": -1},
		}
	default:
		items = []map[string]any{
			{"id": "10901", "name": "Task", "description": "Default task", "subtask": false, "hierarchyLevel": 0},
		}
	}

	b, _ := json.Marshal(map[string]any{
		"startAt":    0,
		"maxResults": 50,
		"total":      len(items),
		"isLast":     true,
		"values":     items,
		"issueTypes": items,
	})
	return jsonHTTPResponse(http.StatusOK, string(b)), nil
}

func (m *mockAtlassianServer) handleCreateFields(req *http.Request, projectKey, issueTypeID string) (*http.Response, error) {
	m.createFieldsCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	fields := []map[string]any{
		{"fieldId": "project", "key": "project", "name": "Project", "required": true},
		{"fieldId": "issuetype", "key": "issuetype", "name": "Issue Type", "required": true},
		{"fieldId": "summary", "key": "summary", "name": "Summary", "required": true},
		{"fieldId": "description", "key": "description", "name": "Description", "required": false},
		{"fieldId": "labels", "key": "labels", "name": "Labels", "required": false},
	}
	if projectKey == "ZAM" && issueTypeID == "10010" {
		fields = append(fields, map[string]any{
			"fieldId":  "customfield_10500",
			"key":      "customfield_10500",
			"name":     "Customer Org",
			"required": true,
		})
	}

	b, _ := json.Marshal(map[string]any{
		"startAt":    0,
		"maxResults": 50,
		"total":      len(fields),
		"isLast":     true,
		"values":     fields,
		"fields":     fields,
	})
	return jsonHTTPResponse(http.StatusOK, string(b)), nil
}

func (m *mockAtlassianServer) handleRequestTypes(req *http.Request, serviceDeskID string) (*http.Response, error) {
	m.requestTypesCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	m.mu.Lock()
	status := m.requestTypeStatus
	customVals, hasCustom := m.customRequestTypes[serviceDeskID]
	m.mu.Unlock()
	if status != 0 {
		return jsonHTTPResponse(status, fmt.Sprintf(`{"message":"requesttype status %d"}`, status)), nil
	}

	var vals []map[string]string
	if hasCustom {
		vals = customVals
	} else {
		switch serviceDeskID {
		case "2":
			vals = []map[string]string{
				{"id": "1", "serviceDeskId": "2", "name": "Get IT help", "description": "General IT assistance"},
				{"id": "30", "serviceDeskId": "2", "name": "Password Reset", "description": "Reset account password"},
			}
		case "77":
			vals = []map[string]string{
				{"id": "382", "serviceDeskId": "77", "name": "Component Request", "description": "Select affected components"},
				{"id": "385", "serviceDeskId": "77", "name": "Asset Access Request", "description": "Requires CMDB asset"},
			}
		case "44":
			vals = []map[string]string{
				{"id": "100", "serviceDeskId": "44", "name": "Sample Intake", "description": "Clinical sample intake"},
			}
		case "205":
			vals = []map[string]string{
				{"id": "2051", "serviceDeskId": "205", "name": "Desk 205 Access", "description": "Truncated desk request"},
			}
		}
	}

	b, _ := json.Marshal(map[string]any{
		"size":       len(vals),
		"start":      0,
		"limit":      50,
		"isLastPage": true,
		"values":     vals,
	})
	return jsonHTTPResponse(http.StatusOK, string(b)), nil
}

func (m *mockAtlassianServer) handleRequestTypeFields(req *http.Request, serviceDeskID, requestTypeID string) (*http.Response, error) {
	m.requestTypeFieldsCalls.Add(1)
	if err := m.recordHop(req); err != nil {
		return nil, err
	}

	m.mu.Lock()
	customBody, hasCustom := m.customRequestTypeFields[serviceDeskID+":"+requestTypeID]
	m.mu.Unlock()
	if hasCustom {
		return jsonHTTPResponse(http.StatusOK, customBody), nil
	}

	switch serviceDeskID + ":" + requestTypeID {
	case "2:1":
		return jsonHTTPResponse(http.StatusOK, `{
			"requestTypeFields": [
				{"fieldId":"summary","name":"Summary","required":true,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"summary"}},
				{"fieldId":"description","name":"Description","required":false,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"description"}},
				{
					"fieldId": "customfield_10217",
					"name": "IT Category",
					"required": true,
					"visible": true,
					"validValues": [
						{"value": "10185", "label": "Hardware", "children": []},
						{"value": "10186", "label": "Software", "children": []}
					],
					"defaultValues": [
						{"value": "10185", "label": "Hardware", "children": []}
					],
					"jiraSchema": {"type": "option", "custom": "com.atlassian.jira.plugin.system.customfieldtypes:select", "customId": 10217}
				}
			]
		}`), nil
	case "2:30":
		return jsonHTTPResponse(http.StatusOK, `{
			"requestTypeFields": [
				{"fieldId":"summary","name":"Summary","required":true,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"summary"}}
			]
		}`), nil
	case "77:382":
		return jsonHTTPResponse(http.StatusOK, `{
			"requestTypeFields": [
				{"fieldId":"summary","name":"Summary","required":true,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"summary"}},
				{"fieldId":"description","name":"Description","required":false,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"description"}},
				{
					"fieldId": "components",
					"name": "Components",
					"required": true,
					"visible": true,
					"validValues": [
						{"value": "10100", "label": "Auth", "children": []},
						{"value": "10101", "label": "Billing", "children": []}
					],
					"defaultValues": [],
					"jiraSchema": {"type": "array", "items": "component", "system": "components"}
				}
			]
		}`), nil
	case "77:385":
		return jsonHTTPResponse(http.StatusOK, `{
			"requestTypeFields": [
				{"fieldId":"summary","name":"Summary","required":true,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"summary"}},
				{
					"fieldId": "customfield_10401",
					"name": "CMDB Asset",
					"required": true,
					"visible": true,
					"validValues": [],
					"defaultValues": [],
					"jiraSchema": {"type": "array", "items": "cmdb-object-field", "custom": "com.atlassian.jira.plugins.cmdb:cmdb-object-cftype"}
				},
				{
					"fieldId": "customfield_10402",
					"name": "Approvers",
					"required": true,
					"visible": true,
					"validValues": [],
					"defaultValues": [],
					"jiraSchema": {"type": "array", "items": "user", "custom": "com.atlassian.jira.plugin.system.customfieldtypes:multiuserpicker"}
				}
			]
		}`), nil
	case "44:100":
		return jsonHTTPResponse(http.StatusOK, `{
			"requestTypeFields": [
				{"fieldId":"summary","name":"Summary","required":true,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"summary"}},
				{"fieldId":"description","name":"Description","required":false,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"description"}},
				{"fieldId":"customfield_10301","name":"Site Code","required":true,"visible":true,"jiraSchema":{"type":"string","custom":"com.atlassian.jira.plugin.system.customfieldtypes:textfield"}},
				{"fieldId":"customfield_10302","name":"Clinical Notes","required":true,"visible":true,"jiraSchema":{"type":"string","custom":"com.atlassian.jira.plugin.system.customfieldtypes:textarea"}},
				{"fieldId":"duedate","name":"Due Date","required":true,"visible":true,"jiraSchema":{"type":"date","system":"duedate"}},
				{"fieldId":"customfield_10304","name":"Sample Count","required":true,"visible":true,"jiraSchema":{"type":"number","custom":"com.atlassian.jira.plugin.system.customfieldtypes:float"}}
			]
		}`), nil
	case "205:2051":
		return jsonHTTPResponse(http.StatusOK, `{
			"requestTypeFields": [
				{"fieldId":"summary","name":"Summary","required":true,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"summary"}},
				{"fieldId":"description","name":"Description","required":false,"visible":true,"validValues":[],"defaultValues":[],"jiraSchema":{"type":"string","system":"description"}}
			]
		}`), nil
	default:
		return jsonHTTPResponse(http.StatusNotFound, `{"errorMessage":"request type not found"}`), nil
	}
}

func doHooksHostRequest(srv *Server, method, path string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Host = "mailchute-hooks.example.com"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func seedJiraConnection(
	t *testing.T,
	database *db.DB,
	ks *integration.Keystore,
	reg *integration.Registry,
	userID, name, siteHost string,
) db.IntegrationConnection {
	t.Helper()
	return seedConnectionDirect(t, database, ks, reg, userID, "jira", name, integration.ConnectionInput{
		SiteHost: siteHost,
		Email:    "bot@" + siteHost,
		APIToken: config.Secret("TOKEN_" + name),
	})
}

func seedIntegrationDraft(
	t *testing.T,
	database *db.DB,
	userID string,
	nodeID ir.NodeID,
	connID string,
	params map[string]string,
) int64 {
	t.Helper()
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Notify & File",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Create ticket", NextID: nodeID},
					{ID: "b2", Label: "File mail", NextID: "n_act"},
				}},
			},
			nodeID: {
				ID:    nodeID,
				Type:  ir.TypeIntegration,
				Title: "Create Jira ticket",
				Integration: &ir.Integration{
					ConnectionID:    connID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					Params:          params,
				},
			},
			"n_act": {
				ID:     "n_act",
				Type:   ir.TypeAction,
				Title:  "Keep in Inbox",
				Action: &ir.Action{Placement: ir.PlacementKeepInbox},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatalf("marshal integration draft: %v", err)
	}
	rev, err := database.ForUser(userID).SaveDraft(context.Background(), 0, rawIR, "seed integration draft")
	if err != nil {
		t.Fatalf("save integration draft: %v", err)
	}
	return rev
}

func elementByID(root *html.Node, wantID string) *html.Node {
	var found *html.Node
	walkHTML(root, func(n *html.Node) {
		if found != nil || n.Type != html.ElementNode {
			return
		}
		if id, ok := htmlAttr(n, "id"); ok && id == wantID {
			found = n
		}
	})
	return found
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	walkHTML(n, func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
	})
	return strings.Join(strings.Fields(b.String()), " ")
}

func findControlsByName(root *html.Node, name string) []*html.Node {
	var out []*html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if n.Data != "input" && n.Data != "select" && n.Data != "textarea" && n.Data != "button" {
			return
		}
		if got, ok := htmlAttr(n, "name"); ok && got == name {
			out = append(out, n)
		}
	})
	return out
}

type parsedSelectOption struct {
	Value    string
	Label    string
	Selected bool
}

func parseSelectOptions(sel *html.Node) []parsedSelectOption {
	var opts []parsedSelectOption
	walkHTML(sel, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "option" {
			v, _ := htmlAttr(n, "value")
			_, selected := htmlAttr(n, "selected")
			opts = append(opts, parsedSelectOption{
				Value:    v,
				Label:    nodeText(n),
				Selected: selected,
			})
		}
	})
	return opts
}

func hasHiddenToken(root *html.Node, inputName, want string) bool {
	for _, n := range findControlsByName(root, inputName) {
		if n.Data != "input" {
			continue
		}
		typ, _ := htmlAttr(n, "type")
		if !strings.EqualFold(typ, "hidden") {
			continue
		}
		val, _ := htmlAttr(n, "value")
		for _, part := range strings.FieldsFunc(val, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n'
		}) {
			if part == want {
				return true
			}
		}
	}
	return false
}

func nodeRawText(n *html.Node) string {
	var b strings.Builder
	walkHTML(n, func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
	})
	return b.String()
}

func nonOptionText(root *html.Node) string {
	var b strings.Builder
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n == nil {
			return
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "select", "option", "optgroup", "datalist":
				return
			}
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return strings.Join(strings.Fields(b.String()), " ")
}

func assertHasErrorNotice(t *testing.T, container *html.Node, label string) {
	t.Helper()
	var noticeTexts []string
	walkHTML(container, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		role, _ := htmlAttr(n, "role")
		cls, _ := htmlAttr(n, "class")
		lowCls := strings.ToLower(cls)
		isNoticeEl := strings.EqualFold(role, "alert") ||
			strings.EqualFold(role, "status") ||
			strings.Contains(lowCls, "error") ||
			strings.Contains(lowCls, "warn") ||
			strings.Contains(lowCls, "alert") ||
			strings.Contains(lowCls, "notice") ||
			strings.Contains(lowCls, "banner")
		if isNoticeEl {
			if txt := strings.TrimSpace(nonOptionText(n)); txt != "" {
				noticeTexts = append(noticeTexts, txt)
			}
		}
	})
	if len(noticeTexts) == 0 {
		t.Fatalf("%s: expected explicit error/status notice element inside container, got non-option text %q", label, nonOptionText(container))
	}
	joined := strings.ToLower(strings.Join(noticeTexts, " "))
	for _, kw := range []string{
		"could not", "unable", "unavailable", "failed", "error", "try again",
		"timed out", "timeout", "temporar", "limit", "rate", "too many",
		"not found", "deleted", "denied", "scope", "permission", "cannot",
	} {
		if strings.Contains(joined, kw) {
			return
		}
	}
	t.Fatalf("%s: notice element text %q does not indicate an error or unavailable state", label, strings.Join(noticeTexts, " | "))
}

func splitHTMXInclude(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func isAllowedThreadCommentsIncludeSelector(sel, nodeID string) bool {
	if sel == "#jira-tc-"+nodeID {
		return true
	}
	if strings.HasPrefix(sel, "#jira-tc") && strings.HasSuffix(sel, "-"+nodeID) {
		return true
	}
	low := strings.ToLower(sel)
	if strings.Contains(low, "param_thread_comments") &&
		!strings.Contains(low, "csrf_token") &&
		!strings.Contains(low, "closest form") {
		return true
	}
	return false
}

func assertJiraPickerHTMXAttrs(t *testing.T, ctrl *html.Node, nodeID, label string) {
	t.Helper()
	hxGet, ok := htmlAttr(ctrl, "hx-get")
	if !ok || !strings.HasPrefix(hxGet, "/integrations/jira-editor") {
		t.Fatalf("%s hx-get = %q, want prefix /integrations/jira-editor", label, hxGet)
	}
	if got, _ := htmlAttr(ctrl, "hx-target"); got != "#jira-editor-"+nodeID {
		t.Fatalf("%s hx-target = %q, want %q", label, got, "#jira-editor-"+nodeID)
	}
	if got, _ := htmlAttr(ctrl, "hx-swap"); got != "outerHTML" {
		t.Fatalf("%s hx-swap = %q, want %q", label, got, "outerHTML")
	}
	gotInclude, _ := htmlAttr(ctrl, "hx-include")
	lowInclude := strings.ToLower(gotInclude)
	if strings.Contains(lowInclude, "closest form") || strings.Contains(lowInclude, "csrf_token") {
		t.Fatalf("%s hx-include = %q must be scoped and exclude csrf_token (never closest form)", label, gotInclude)
	}
	name, _ := htmlAttr(ctrl, "name")
	if name == "connection_id" {
		if gotInclude != "this" {
			t.Fatalf("%s hx-include = %q, want %q", label, gotInclude, "this")
		}
	} else {
		var required []string
		switch name {
		case "param_project_key":
			required = []string{"#conn-" + nodeID, "#pk-" + nodeID, "#jira-tc-" + nodeID}
		case "param_request_type_id":
			required = []string{"#conn-" + nodeID, "#pk-" + nodeID, "#sd-" + nodeID, "#rt-" + nodeID, "#pm-" + nodeID, "#jira-tc-" + nodeID}
		case "param_issue_type":
			required = []string{"#conn-" + nodeID, "#pk-" + nodeID, "#it-" + nodeID, "#pm-" + nodeID, "#jira-tc-" + nodeID}
		default:
			t.Fatalf("%s unexpected picker control name %q", label, name)
		}
		gotParts := splitHTMXInclude(gotInclude)
		gotSet := make(map[string]bool, len(gotParts))
		reqSet := make(map[string]bool, len(required))
		for _, r := range required {
			reqSet[r] = true
		}
		for _, p := range gotParts {
			gotSet[p] = true
			if !reqSet[p] && !isAllowedThreadCommentsIncludeSelector(p, nodeID) {
				t.Fatalf("%s hx-include = %q contains unexpected selector %q", label, gotInclude, p)
			}
		}
		for _, r := range required {
			if !gotSet[r] {
				t.Fatalf("%s hx-include = %q missing required selector %q", label, gotInclude, r)
			}
		}
	}
	if got, _ := htmlAttr(ctrl, "hx-sync"); got != "closest form:replace" {
		t.Fatalf("%s hx-sync = %q, want %q", label, got, "closest form:replace")
	}
}

func hasControlWithValue(root *html.Node, name, want string) bool {
	for _, n := range findControlsByName(root, name) {
		switch n.Data {
		case "input":
			if v, ok := htmlAttr(n, "value"); ok && v == want {
				return true
			}
		case "textarea":
			raw := nodeRawText(n)
			if raw == want || strings.TrimSpace(raw) == want || nodeText(n) == want {
				return true
			}
		case "select":
			for _, opt := range parseSelectOptions(n) {
				if opt.Selected && opt.Value == want {
					return true
				}
			}
		}
	}
	return false
}

func findCardSummaryText(t *testing.T, rawHTML, nodeID string) string {
	t.Helper()
	doc := parseHTMLDoc(t, rawHTML)
	card := elementByID(doc, "node-"+nodeID)
	if card == nil {
		t.Fatalf("missing card element #node-%s", nodeID)
	}
	var summary string
	walkHTML(card, func(n *html.Node) {
		if summary != "" || n.Type != html.ElementNode || n.Data != "p" {
			return
		}
		if hasHTMLClass(n, "peg-summary") {
			summary = nodeText(n)
		}
	})
	return summary
}

func assertTargetFittingFragment(t *testing.T, rec *httptest.ResponseRecorder, nodeID string) *html.Node {
	t.Helper()
	assertBoardCacheAndVaryHeaders(t, rec)
	ct := strings.ToLower(rec.Header().Get("Content-Type"))
	if !strings.Contains(ct, "text/html") {
		t.Fatalf("expected Content-Type text/html, got %q (body=%.200q)", rec.Header().Get("Content-Type"), rec.Body.String())
	}
	raw := rec.Body.String()
	if hasHTMLDoctype(raw) {
		t.Fatalf("expected HTML fragment without <!doctype html>, got %.200q", raw)
	}
	doc := parseHTMLDoc(t, raw)
	container := elementByID(doc, "jira-editor-"+nodeID)
	if container == nil {
		t.Fatalf("expected target-fitting container #jira-editor-%s, got %.300q", nodeID, raw)
	}
	return container
}

func assertSwitchToJSMLink(t *testing.T, root *html.Node, nodeID string) {
	t.Helper()
	var link *html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if n.Data == "button" {
			label := strings.ToLower(nodeText(n))
			name, _ := htmlAttr(n, "name")
			val, _ := htmlAttr(n, "value")
			if strings.Contains(label, "switch to jsm") || (name == "param_mode" && val == "jsm") {
				t.Fatalf("Switch to JSM Request Type must render as <a>, not <button> (text=%q)", nodeText(n))
			}
			return
		}
		if n.Data == "a" && strings.Contains(strings.ToLower(nodeText(n)), "switch to jsm") {
			link = n
		}
	})
	if link == nil {
		t.Fatalf("expected <a ...>Switch to JSM Request Type</a> inside container")
	}
	href, ok := htmlAttr(link, "href")
	if !ok || href == "" {
		t.Fatalf("Switch to JSM link missing href attribute")
	}
	u, err := url.Parse(href)
	if err != nil {
		t.Fatalf("Switch to JSM link invalid href %q: %v", href, err)
	}
	q := u.Query()
	if u.Path != "/" || q.Get("edit") != nodeID || q.Get("jira_refresh") != "1" || q.Get("param_mode") != "jsm" {
		t.Fatalf("Switch to JSM link href = %q, want /?edit=%s&jira_refresh=1...&param_mode=jsm", href, nodeID)
	}
	if q.Get("csrf_token") != "" {
		t.Fatalf("Switch to JSM link href must not contain csrf_token: %q", href)
	}

	hxGet, ok := htmlAttr(link, "hx-get")
	if !ok {
		t.Fatalf("Switch to JSM link missing hx-get attribute")
	}
	hxURL, err := url.Parse(hxGet)
	if err != nil || hxURL.Path != "/integrations/jira-editor" || hxURL.Query().Get("node_id") != nodeID || hxURL.Query().Get("param_mode") != "jsm" {
		t.Fatalf("Switch to JSM link hx-get = %q, want /integrations/jira-editor?node_id=%s&param_mode=jsm", hxGet, nodeID)
	}
	if got, _ := htmlAttr(link, "hx-target"); got != "#jira-editor-"+nodeID {
		t.Fatalf("Switch to JSM link hx-target = %q, want %q", got, "#jira-editor-"+nodeID)
	}
	if got, _ := htmlAttr(link, "hx-swap"); got != "outerHTML" {
		t.Fatalf("Switch to JSM link hx-swap = %q, want %q", got, "outerHTML")
	}
	if got, _ := htmlAttr(link, "hx-sync"); got != "closest form:replace" {
		t.Fatalf("Switch to JSM link hx-sync = %q, want %q", got, "closest form:replace")
	}
	hxInc, ok := htmlAttr(link, "hx-include")
	if !ok || strings.TrimSpace(hxInc) == "" {
		t.Fatalf("Switch to JSM link missing scoped hx-include")
	}
	lowInc := strings.ToLower(hxInc)
	if strings.Contains(lowInc, "closest form") || strings.Contains(lowInc, "csrf_token") {
		t.Fatalf("Switch to JSM link hx-include = %q must be scoped and exclude csrf_token", hxInc)
	}
	required := []string{"#conn-" + nodeID, "#pk-" + nodeID, "#jira-tc-" + nodeID}
	gotParts := splitHTMXInclude(hxInc)
	gotSet := make(map[string]bool, len(gotParts))
	reqSet := make(map[string]bool, len(required))
	for _, r := range required {
		reqSet[r] = true
	}
	for _, p := range gotParts {
		gotSet[p] = true
		if !reqSet[p] && !isAllowedThreadCommentsIncludeSelector(p, nodeID) {
			t.Fatalf("Switch to JSM link hx-include = %q contains unexpected selector %q", hxInc, p)
		}
	}
	for _, r := range required {
		if !gotSet[r] {
			t.Fatalf("Switch to JSM link hx-include = %q missing required selector %q", hxInc, r)
		}
	}
	assertHTMXIncludeCoversPresentMarker(t, root, link, nodeID, "Switch to JSM link")
}

// -----------------------------------------------------------------------------
// 1. Route security, auth & split-ingress (INV-1, INV-6)
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_HooksHostReturns404WhileUIHostServesEditor(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)

	uiRec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if uiRec.Code != http.StatusOK {
		t.Fatalf("UI host GET %s status = %d, want 200 (body=%.200q)", path, uiRec.Code, uiRec.Body.String())
	}

	hooksRec := doHooksHostRequest(srv, http.MethodGet, path, cookie, map[string]string{"HX-Request": "true"})
	if hooksRec.Code != http.StatusNotFound {
		t.Fatalf("hooksHost GET %s status = %d, want 404", path, hooksRec.Code)
	}
}

func TestJiraJSMEditor_UnauthenticatedPlainGetRedirects303ToLogin(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, _, _, _, _, _, _ := newTestServerWithIntegration(t, false, false, mock.transport())

	rec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1", nil, "", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated plain GET status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want %q", cc, "private, no-store")
	}
}

func TestJiraJSMEditor_UnauthenticatedHTMXGetReturns204HXRedirect(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, _, _, _, _, _, _ := newTestServerWithIntegration(t, false, false, mock.transport())

	rec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1", nil, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("unauthenticated HTMX GET status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("HX-Redirect"); got != "/login" {
		t.Fatalf("HX-Redirect = %q, want /login", got)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 response body must be empty, got %q", rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want %q", cc, "private, no-store")
	}
}

func TestJiraJSMEditor_CrossUserConnectionReturns404FragmentZeroLeakage(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.setSpaces([]mockAtlassianSpace{
		{Key: "SECDESK", Name: "Alpha Secret Desk", ProjectTypeKey: "service_desk", ServiceDeskID: "2"},
		{Key: "SECJIRA", Name: "Beta Secret Jira", ProjectTypeKey: "software"},
	})
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	userA, _, _ := seedNamedUser(t, database, sessions, "jira-iso-a", false)
	_, cookieB, _ := seedNamedUser(t, database, sessions, "jira-iso-b", false)
	connA := seedJiraConnection(t, database, ks, reg, userA.ID, "UserA Secret Jira", "usera-secret.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(connA.ID)
	rec := doUIRequest(srv, http.MethodGet, path, cookieB, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user GET status = %d, want 404", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")
	assertHasErrorNotice(t, container, "cross-user 404 fragment")

	raw := rec.Body.String()
	for _, secret := range []string{"UserA Secret Jira", "usera-secret.atlassian.net", "SECDESK", "SECJIRA", "Alpha Secret Desk", "Beta Secret Jira"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("cross-user response leaked %q", secret)
		}
	}
	for _, forbidden := range []string{"param_project_key", "param_issue_type", "param_request_type_id"} {
		if len(findControlsByName(container, forbidden)) > 0 {
			t.Fatalf("cross-user 404 fragment must not render %q", forbidden)
		}
	}
	if calls := mock.totalMetadataCalls(); calls != 0 {
		t.Fatalf("cross-user request made %d upstream calls, want 0", calls)
	}
}

func TestJiraJSMEditor_NonJiraAndEmptyConnectionHidesAllJiraInputs(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Alerts Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/SECRET1"),
	})
	teamsConn := seedConnectionDirect(t, database, ks, reg, user.ID, "teams", "Alerts Teams", integration.ConnectionInput{
		URL: config.Secret("https://default.environment.api.powerplatform.com/workflows/1/triggers/manual/paths/invoke?sig=abc"),
	})
	webhookConn := seedConnectionDirect(t, database, ks, reg, user.ID, "webhook", "Ops Webhook", integration.ConnectionInput{
		URL:      config.Secret("https://hooks.example.com/in/123"),
		AuthMode: "hmac",
	})

	cases := []struct {
		name   string
		connID string
	}{
		{"empty_connection_id", ""},
		{"slack", slackConn.ID},
		{"teams", teamsConn.ID},
		{"webhook", webhookConn.ID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(tc.connID)
			rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200 (body=%.200q)", tc.name, rec.Code, rec.Body.String())
			}
			container := assertTargetFittingFragment(t, rec, "n1")
			for _, forbidden := range []string{"param_project_key", "param_issue_type", "param_request_type_id", "param_service_desk_id"} {
				if ctrls := findControlsByName(container, forbidden); len(ctrls) > 0 {
					t.Fatalf("%s rendered forbidden Jira input %q", tc.name, forbidden)
				}
			}
			walkHTML(container, func(n *html.Node) {
				if n.Type == html.ElementNode && (n.Data == "input" || n.Data == "select" || n.Data == "textarea") {
					if name, ok := htmlAttr(n, "name"); ok && strings.HasPrefix(name, "jsm_field_val_") {
						t.Fatalf("%s rendered forbidden JSM field input %q", tc.name, name)
					}
				}
			})
		})
	}
	if calls := mock.totalMetadataCalls(); calls != 0 {
		t.Fatalf("non-Jira/empty requests made %d upstream calls, want 0", calls)
	}
}

func TestJiraJSMEditor_ResponseSetsPrivateNoStoreAndHTMXVaryHeaders(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	assertBoardCacheAndVaryHeaders(t, rec)
}

func TestJiraJSMEditor_MalformedQueryParamsSafeFragmentZeroInvalidUpstreamCalls(t *testing.T) {
	t.Run("malformed_project_key", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=" + url.QueryEscape("../evil")
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("malformed param_project_key status = %d, want 200/400/422", rec.Code)
		}
		_ = assertTargetFittingFragment(t, rec, "n1")
		if mock.issueTypesCalls.Load() != 0 || mock.requestTypesCalls.Load() != 0 || mock.requestTypeFieldsCalls.Load() != 0 {
			t.Fatalf("malformed project_key must make 0 dependent upstream calls (issueTypes=%d reqTypes=%d fields=%d)",
				mock.issueTypesCalls.Load(), mock.requestTypesCalls.Load(), mock.requestTypeFieldsCalls.Load())
		}
		for _, p := range mock.paths() {
			if strings.Contains(p, "evil") || strings.Contains(p, "..") {
				t.Fatalf("malformed project_key leaked into upstream path %q", p)
			}
		}
	})

	t.Run("malformed_request_type_id", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=" + url.QueryEscape("../1")
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("malformed param_request_type_id status = %d, want 200/400/422", rec.Code)
		}
		_ = assertTargetFittingFragment(t, rec, "n1")
		if mock.requestTypeFieldsCalls.Load() != 0 {
			t.Fatalf("malformed request_type_id must make 0 /requesttype/*/field calls, got %d", mock.requestTypeFieldsCalls.Load())
		}
		for _, p := range mock.paths() {
			if strings.Contains(p, "..") {
				t.Fatalf("malformed request_type_id leaked into upstream path %q", p)
			}
		}
	})
}

// -----------------------------------------------------------------------------
// 2. Space detection, dropdowns, Tier-1 dynamic fields & truncation (INV-3, INV-6)
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_ListsSpacesDistinguishingJSMFromJira(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")
	sels := findControlsByName(container, "param_project_key")
	if len(sels) == 0 || sels[0].Data != "select" {
		t.Fatalf("expected <select name=\"param_project_key\">, got %d controls", len(sels))
	}

	byVal := make(map[string]parsedSelectOption)
	for _, opt := range parseSelectOptions(sels[0]) {
		byVal[opt.Value] = opt
	}
	for _, key := range []string{"ITHELP", "ITTEST"} {
		opt, ok := byVal[key]
		if !ok {
			t.Fatalf("missing JSM space option %q in %+v", key, byVal)
		}
		if !strings.Contains(opt.Label, "(JSM)") {
			t.Fatalf("space %q option label = %q, want to distinguish (JSM)", key, opt.Label)
		}
	}
	zamOpt, ok := byVal["ZAM"]
	if !ok {
		t.Fatalf("missing Jira space option ZAM in %+v", byVal)
	}
	if !strings.Contains(zamOpt.Label, "(Jira)") {
		t.Fatalf("space ZAM option label = %q, want to distinguish (Jira)", zamOpt.Label)
	}
}

func TestJiraJSMEditor_TruncatedSpacesRendersNoticeAndManualFallbackInput(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.truncateSpaces = true
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")
	// Exclude <select>/<option>/<datalist> so option labels like "Project 200" cannot satisfy the truncation check.
	txt := strings.ToLower(nonOptionText(container))
	hasTruncNotice := strings.Contains(txt, "truncat") ||
		strings.Contains(txt, "first 200") ||
		strings.Contains(txt, "capped") ||
		strings.Contains(txt, "not all") ||
		strings.Contains(txt, "incomplete") ||
		strings.Contains(txt, "more space")
	if !hasTruncNotice {
		t.Fatalf("expected explicit truncated-list notice outside <select>/<option>, got non-option text: %q", nonOptionText(container))
	}

	foundManualInput := false
	for _, ctrl := range findControlsByName(container, "param_project_key") {
		if ctrl.Data != "input" {
			continue
		}
		typ, _ := htmlAttr(ctrl, "type")
		if typ == "" || strings.EqualFold(typ, "text") {
			foundManualInput = true
			break
		}
	}
	if !foundManualInput {
		t.Fatalf("truncated spaces must render a manual text <input name=\"param_project_key\"> fallback, got %.400q", rec.Body.String())
	}
}

func TestJiraJSMEditor_StandardJiraSpaceRendersNonSubtaskIssueTypesOnly(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) + "&param_project_key=ZAM"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")

	if len(findControlsByName(container, "param_request_type_id")) != 0 {
		t.Fatalf("standard Jira space ZAM must NEVER render param_request_type_id")
	}
	sels := findControlsByName(container, "param_issue_type")
	if len(sels) != 1 || sels[0].Data != "select" {
		t.Fatalf("expected <select name=\"param_issue_type\"> for ZAM, got %d controls", len(sels))
	}
	optVals := make(map[string]bool)
	for _, opt := range parseSelectOptions(sels[0]) {
		optVals[opt.Value] = true
		if strings.EqualFold(opt.Value, "Sub-task") || strings.EqualFold(opt.Label, "Sub-task") {
			t.Fatalf("subtask issue type must be excluded from param_issue_type options")
		}
	}
	for _, want := range []string{"Task", "Bug"} {
		if !optVals[want] {
			t.Fatalf("missing creatable issue type %q in %v", want, optVals)
		}
	}
}

func TestJiraJSMEditor_JSMSpaceRendersRequestTypesOnly(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) + "&param_project_key=ITHELP"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")

	if len(findControlsByName(container, "param_issue_type")) != 0 {
		t.Fatalf("JSM space ITHELP must NEVER render param_issue_type")
	}
	sels := findControlsByName(container, "param_request_type_id")
	if len(sels) != 1 || sels[0].Data != "select" {
		t.Fatalf("expected <select name=\"param_request_type_id\"> for ITHELP, got %d controls", len(sels))
	}
	byVal := make(map[string]string)
	for _, opt := range parseSelectOptions(sels[0]) {
		byVal[opt.Value] = opt.Label
	}
	if !strings.Contains(byVal["1"], "Get IT help") || !strings.Contains(byVal["30"], "Password Reset") {
		t.Fatalf("unexpected ITHELP request type options: %+v", byVal)
	}
}

func TestJiraJSMEditor_JSMOptionFieldRendersRequiredSelectWithDefaultSelected(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")

	ctrls := findControlsByName(container, "jsm_field_val_customfield_10217")
	if len(ctrls) != 1 || ctrls[0].Data != "select" {
		t.Fatalf("expected <select name=\"jsm_field_val_customfield_10217\">, got %d controls", len(ctrls))
	}
	if _, reqAttr := htmlAttr(ctrls[0], "required"); !reqAttr {
		t.Fatalf("expected required attribute on jsm_field_val_customfield_10217 select")
	}

	opts := parseSelectOptions(ctrls[0])
	var saw10185, saw10186, defaultSelected bool
	for _, opt := range opts {
		switch opt.Value {
		case "10185":
			saw10185 = strings.Contains(opt.Label, "Hardware")
			defaultSelected = opt.Selected
		case "10186":
			saw10186 = strings.Contains(opt.Label, "Software")
		}
	}
	if !saw10185 || !saw10186 {
		t.Fatalf("expected validValues 10185/Hardware and 10186/Software, got %+v", opts)
	}
	if !defaultSelected {
		t.Fatalf("expected defaultValues[0] (10185) to have selected attribute, got %+v", opts)
	}
}

func TestJiraJSMEditor_JSMArrayIDFieldRendersCheckboxesAndRenderedFieldIDs(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITTEST&param_service_desk_id=77&param_request_type_id=382"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")

	ctrls := findControlsByName(container, "jsm_field_val_components")
	gotVals := make(map[string]bool)
	for _, c := range ctrls {
		typ, _ := htmlAttr(c, "type")
		val, _ := htmlAttr(c, "value")
		if c.Data == "input" && strings.EqualFold(typ, "checkbox") {
			gotVals[val] = true
		}
	}
	if !gotVals["10100"] || !gotVals["10101"] {
		t.Fatalf("expected checkbox inputs for components values 10100 and 10101, got %v", gotVals)
	}
	if !hasHiddenToken(container, "jsm_rendered_field_ids", "components") {
		t.Fatalf("expected hidden input jsm_rendered_field_ids containing \"components\"")
	}
}

func TestJiraJSMEditor_JSMTier1ScalarFieldsRenderTypedRequiredInputs(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=CLOPS&param_service_desk_id=44&param_request_type_id=100"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")

	// textfield -> <input type="text" maxlength="255" required>
	tf := findControlsByName(container, "jsm_field_val_customfield_10301")
	if len(tf) != 1 || tf[0].Data != "input" {
		t.Fatalf("expected text input for customfield_10301, got %d controls", len(tf))
	}
	if typ, _ := htmlAttr(tf[0], "type"); !strings.EqualFold(typ, "text") {
		t.Fatalf("customfield_10301 type = %q, want text", typ)
	}
	if ml, _ := htmlAttr(tf[0], "maxlength"); ml != "255" {
		t.Fatalf("customfield_10301 maxlength = %q, want 255", ml)
	}
	if _, ok := htmlAttr(tf[0], "required"); !ok {
		t.Fatalf("customfield_10301 missing required attribute")
	}

	// textarea -> <textarea required>
	ta := findControlsByName(container, "jsm_field_val_customfield_10302")
	if len(ta) != 1 || ta[0].Data != "textarea" {
		t.Fatalf("expected textarea for customfield_10302, got %d controls", len(ta))
	}
	if _, ok := htmlAttr(ta[0], "required"); !ok {
		t.Fatalf("customfield_10302 textarea missing required attribute")
	}

	// date -> <input type="date" required>
	dt := findControlsByName(container, "jsm_field_val_duedate")
	if len(dt) != 1 || dt[0].Data != "input" {
		t.Fatalf("expected date input for duedate, got %d controls", len(dt))
	}
	if typ, _ := htmlAttr(dt[0], "type"); !strings.EqualFold(typ, "date") {
		t.Fatalf("duedate type = %q, want date", typ)
	}
	if _, ok := htmlAttr(dt[0], "required"); !ok {
		t.Fatalf("duedate missing required attribute")
	}

	// number -> <input type="number" step="any" required>
	num := findControlsByName(container, "jsm_field_val_customfield_10304")
	if len(num) != 1 || num[0].Data != "input" {
		t.Fatalf("expected number input for customfield_10304, got %d controls", len(num))
	}
	if typ, _ := htmlAttr(num[0], "type"); !strings.EqualFold(typ, "number") {
		t.Fatalf("customfield_10304 type = %q, want number", typ)
	}
	if step, _ := htmlAttr(num[0], "step"); step != "any" {
		t.Fatalf("customfield_10304 step = %q, want any", step)
	}
	if _, ok := htmlAttr(num[0], "required"); !ok {
		t.Fatalf("customfield_10304 missing required attribute")
	}
}

func TestJiraJSMEditor_JSMOmittedDescriptionEmitsHiddenOmitFields(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=30"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")

	if !hasHiddenToken(container, "jsm_omit_fields", "description") {
		t.Fatalf("expected hidden jsm_omit_fields containing \"description\", got %.300q", rec.Body.String())
	}
	if hasHiddenToken(container, "jsm_omit_fields", "summary") {
		t.Fatalf("jsm_omit_fields must not include visible summary field")
	}
}

func TestJiraJSMEditor_JSMUnsupportedRequiredFieldRendersBlockingNoticeAndFlag(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITTEST&param_service_desk_id=77&param_request_type_id=385"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n1")

	txt := nodeText(container)
	if !strings.Contains(txt, "CMDB Asset") || !strings.Contains(txt, "Approvers") {
		t.Fatalf("blocking notice must name unsupported required fields (CMDB Asset, Approvers), got %q", txt)
	}
	if !hasHiddenToken(container, "jsm_has_unsupported_required", "1") {
		t.Fatalf("expected hidden input jsm_has_unsupported_required=\"1\"")
	}
}

func TestJiraJSMEditor_ServiceDesk403RendersScopeNoticePreservingInputs(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.setServiceDeskStatus(http.StatusForbidden)
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ITHELP",
		"issue_type":  "Task",
	})

	path := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITHELP&param_issue_type=Task"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET on /servicedesk 403 status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n_int")
	txt := nodeText(container)
	if !strings.Contains(txt, "read:servicedesk-request") || !strings.Contains(txt, "write:servicedesk-request") {
		t.Fatalf("403 notice must mention read:servicedesk-request and write:servicedesk-request, got %q", txt)
	}
	if !hasControlWithValue(container, "param_project_key", "ITHELP") {
		t.Fatalf("403 fragment must preserve saved param_project_key=ITHELP")
	}
	if !hasControlWithValue(container, "param_issue_type", "Task") {
		t.Fatalf("403 fragment must preserve saved param_issue_type=Task")
	}
}

func TestJiraJSMEditor_RequestType403RendersScopeNoticePreservingInputs(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.setRequestTypeStatus(http.StatusForbidden)
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key":       "ITHELP",
		"service_desk_id":   "2",
		"request_type_id":   "1",
		"request_type_name": "Get IT help",
	})

	path := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK && rec.Code != http.StatusBadGateway && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET on /requesttype 403 status = %d, want 200/502/503", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n_int")
	txt := nodeText(container)
	if !strings.Contains(txt, "read:servicedesk-request") || !strings.Contains(txt, "write:servicedesk-request") {
		t.Fatalf("403 notice must mention read:servicedesk-request and write:servicedesk-request, got %q", txt)
	}
	if !hasControlWithValue(container, "param_project_key", "ITHELP") {
		t.Fatalf("403 fragment must preserve saved param_project_key=ITHELP")
	}
	if !hasControlWithValue(container, "param_request_type_id", "1") {
		t.Fatalf("403 fragment must preserve saved param_request_type_id=1")
	}
}

func TestJiraJSMEditor_Upstream500RendersHTMLNoticePreservingInputs(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.setProjectSearchStatus(http.StatusInternalServerError)
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Bug",
	})

	path := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ZAM&param_issue_type=Bug"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK && rec.Code != http.StatusBadGateway && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET on upstream 500 status = %d, want 200/502/503", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n_int")
	assertHasErrorNotice(t, container, "upstream 500 fragment")
	if !hasControlWithValue(container, "param_project_key", "ZAM") {
		t.Fatalf("upstream 500 fragment must preserve saved param_project_key=ZAM")
	}
	if !hasControlWithValue(container, "param_issue_type", "Bug") {
		t.Fatalf("upstream 500 fragment must preserve saved param_issue_type=Bug")
	}
}

func TestJiraJSMEditor_Aggregate4sDeadlineSharedAcrossMetadataHops(t *testing.T) {
	t.Run("shared_non_expanding_4s_deadline", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		before := time.Now()
		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", rec.Code)
		}

		if got := mock.missingDeadline.Load(); got != 0 {
			t.Fatalf("%d upstream metadata requests had no context deadline; want 0", got)
		}
		dls := mock.deadlines()
		if len(dls) < 4 {
			t.Fatalf("recorded %d hop deadlines, want >= 4 (/project/search, /servicedesk, /requesttype, /field)", len(dls))
		}
		const maxAllowedBudget = 4*time.Second + 250*time.Millisecond
		for i, dl := range dls {
			if !dl.After(before) {
				t.Fatalf("hop %d deadline %v is not after request start %v", i, dl, before)
			}
			if rem := dl.Sub(before); rem > maxAllowedBudget {
				t.Fatalf("hop %d deadline budget = %v, want <= 4s", i, rem)
			}
			if i > 0 && dl.After(dls[0].Add(50*time.Millisecond)) {
				t.Fatalf("hop %d deadline %v expanded past first hop deadline %v (must share aggregate 4s budget)", i, dl, dls[0])
			}
		}
	})

	t.Run("simulated_deadline_exceeded_renders_fragment_and_never_caches", func(t *testing.T) {
		mock := newMockAtlassianServer()
		mock.setUpstreamErr(context.DeadlineExceeded)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key": "ZAM",
			"issue_type":  "Task",
		})

		path := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_issue_type=Task"
		first := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if first.Code != http.StatusOK && first.Code != http.StatusGatewayTimeout && first.Code != http.StatusBadGateway && first.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET on DeadlineExceeded status = %d, want 200/502/503/504", first.Code)
		}
		container := assertTargetFittingFragment(t, first, "n_int")
		assertHasErrorNotice(t, container, "deadline exceeded fragment")
		if !hasControlWithValue(container, "param_project_key", "ZAM") {
			t.Fatalf("timeout fragment must preserve saved param_project_key=ZAM")
		}
		if !hasControlWithValue(container, "param_issue_type", "Task") {
			t.Fatalf("timeout fragment must preserve saved param_issue_type=Task")
		}

		// Timeout errors must not be cached.
		mock.setUpstreamErr(nil)
		second := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if second.Code != http.StatusOK {
			t.Fatalf("post-timeout recovery GET status = %d, want 200", second.Code)
		}
		recovered := assertTargetFittingFragment(t, second, "n_int")
		sels := findControlsByName(recovered, "param_project_key")
		if len(sels) == 0 || sels[0].Data != "select" {
			t.Fatalf("expected live space dropdown after timeout recovery")
		}
		if got := mock.projectSearchCalls.Load(); got != 2 {
			t.Fatalf("/project/search calls = %d, want 2 (timeout must not be cached)", got)
		}
	})
}

func TestJiraJSMEditor_PickerRateLimitReturns429HTMLFragmentPerUser(t *testing.T) {
	mock := newMockAtlassianServer()
	// Provide 100 distinct spaces so even a cache-miss-only limiter trips.
	spaces := make([]mockAtlassianSpace, 100)
	for i := range spaces {
		spaces[i] = mockAtlassianSpace{
			Key:            fmt.Sprintf("P%03d", i+1),
			Name:           fmt.Sprintf("Space %03d", i+1),
			ProjectTypeKey: "software",
		}
	}
	mock.setSpaces(spaces)

	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	userA, cookieA, _ := seedNamedUser(t, database, sessions, "picker-rl-a", false)
	userB, cookieB, _ := seedNamedUser(t, database, sessions, "picker-rl-b", false)
	connA := seedJiraConnection(t, database, ks, reg, userA.ID, "Jira A", "jira-a.atlassian.net")
	connB := seedJiraConnection(t, database, ks, reg, userB.ID, "Jira B", "jira-b.atlassian.net")

	var limitedRec *httptest.ResponseRecorder
	sawOK := false
	for i := 1; i <= 120; i++ {
		pk := fmt.Sprintf("P%03d", ((i-1)%100)+1)
		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(connA.ID) + "&param_project_key=" + pk
		rec := doUIRequest(srv, http.MethodGet, path, cookieA, "", map[string]string{"HX-Request": "true"})
		if rec.Code == http.StatusOK {
			sawOK = true
			continue
		}
		if rec.Code == http.StatusTooManyRequests {
			limitedRec = rec
			break
		}
		t.Fatalf("request %d returned unexpected status %d (body=%.200q)", i, rec.Code, rec.Body.String())
	}
	if !sawOK {
		t.Fatalf("expected at least one 200 OK before hitting rate limit")
	}
	if limitedRec == nil {
		t.Fatalf("exceeding per-user picker rate limit did not return HTTP 429 within 120 requests")
	}

	container := assertTargetFittingFragment(t, limitedRec, "n1")
	assertHasErrorNotice(t, container, "429 rate-limit fragment")

	pathB := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(connB.ID) + "&param_project_key=P001"
	recB := doUIRequest(srv, http.MethodGet, pathB, cookieB, "", map[string]string{"HX-Request": "true"})
	if recB.Code != http.StatusOK {
		t.Fatalf("User B must not be rate-limited by User A's burst: got %d", recB.Code)
	}
}

// -----------------------------------------------------------------------------
// 3. Cache isolation, single-flight & generation invalidation (INV-1)
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_CacheServesRepeatedRequestsWithSingleUpstreamFetch(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1"

	for i := 1; i <= 3; i++ {
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("attempt %d status = %d, want 200", i, rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n1")
		if len(findControlsByName(container, "jsm_field_val_customfield_10217")) != 1 {
			t.Fatalf("attempt %d missing cached field jsm_field_val_customfield_10217", i)
		}
	}

	if got := mock.projectSearchCalls.Load(); got != 1 {
		t.Fatalf("/project/search calls = %d, want 1", got)
	}
	if got := mock.serviceDeskCalls.Load(); got != 1 {
		t.Fatalf("/servicedesk calls = %d, want 1", got)
	}
	if got := mock.requestTypesCalls.Load(); got != 1 {
		t.Fatalf("/requesttype calls = %d, want 1", got)
	}
	if got := mock.requestTypeFieldsCalls.Load(); got != 1 {
		t.Fatalf("/requesttype/field calls = %d, want 1", got)
	}
}

func TestJiraJSMEditor_CacheDoesNotCollideAcrossProjectsOrRequestTypes(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	// Different standard Jira projects on the same connection.
	zamRec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(conn.ID)+"&param_project_key=ZAM", cookie, "", map[string]string{"HX-Request": "true"})
	if zamRec.Code != http.StatusOK {
		t.Fatalf("ZAM GET status = %d, want 200", zamRec.Code)
	}
	altRec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(conn.ID)+"&param_project_key=ALT", cookie, "", map[string]string{"HX-Request": "true"})
	if altRec.Code != http.StatusOK {
		t.Fatalf("ALT GET status = %d, want 200", altRec.Code)
	}
	altContainer := assertTargetFittingFragment(t, altRec, "n1")
	altSels := findControlsByName(altContainer, "param_issue_type")
	if len(altSels) != 1 {
		t.Fatalf("expected param_issue_type select for ALT")
	}
	altOpts := make(map[string]bool)
	for _, opt := range parseSelectOptions(altSels[0]) {
		altOpts[opt.Value] = true
	}
	if !altOpts["Story"] || altOpts["Bug"] {
		t.Fatalf("ALT issue types collided with ZAM cache: got %v, want Story without Bug", altOpts)
	}

	// Different JSM request types on the same connection & space.
	rt1Rec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(conn.ID)+"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1", cookie, "", map[string]string{"HX-Request": "true"})
	if rt1Rec.Code != http.StatusOK {
		t.Fatalf("RT 1 GET status = %d, want 200", rt1Rec.Code)
	}
	rt30Rec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(conn.ID)+"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=30", cookie, "", map[string]string{"HX-Request": "true"})
	if rt30Rec.Code != http.StatusOK {
		t.Fatalf("RT 30 GET status = %d, want 200", rt30Rec.Code)
	}
	rt30Container := assertTargetFittingFragment(t, rt30Rec, "n1")
	if len(findControlsByName(rt30Container, "jsm_field_val_customfield_10217")) != 0 {
		t.Fatalf("RT 30 collided with RT 1 cache and rendered customfield_10217")
	}
	if !hasHiddenToken(rt30Container, "jsm_omit_fields", "description") {
		t.Fatalf("RT 30 missing jsm_omit_fields=description after RT 1 fetch")
	}
}

func TestJiraJSMEditor_CacheExpiresAfter60SecondTTL(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	srv.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)

	first := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if first.Code != http.StatusOK {
		t.Fatalf("t=0 GET status = %d, want 200", first.Code)
	}
	if got := mock.projectSearchCalls.Load(); got != 1 {
		t.Fatalf("t=0 /project/search calls = %d, want 1", got)
	}

	mock.setSpaces([]mockAtlassianSpace{
		{Key: "AFTERTTL", Name: "Post TTL Space", ProjectTypeKey: "software"},
	})

	// +59s must still serve cached spaces without hitting upstream.
	advance(59 * time.Second)
	at59 := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if at59.Code != http.StatusOK {
		t.Fatalf("t=+59s GET status = %d, want 200", at59.Code)
	}
	if got := mock.projectSearchCalls.Load(); got != 1 {
		t.Fatalf("t=+59s /project/search calls = %d, want 1 (still within 60s TTL)", got)
	}
	if strings.Contains(at59.Body.String(), "AFTERTTL") {
		t.Fatalf("t=+59s served fresh upstream space before 60s TTL expiry")
	}

	// +61s must expire the cache entry and fetch fresh metadata.
	advance(2 * time.Second)
	at61 := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if at61.Code != http.StatusOK {
		t.Fatalf("t=+61s GET status = %d, want 200", at61.Code)
	}
	if got := mock.projectSearchCalls.Load(); got != 2 {
		t.Fatalf("t=+61s /project/search calls = %d, want 2 (60s TTL expired)", got)
	}
	if !strings.Contains(at61.Body.String(), "AFTERTTL") {
		t.Fatalf("t=+61s did not render refreshed space AFTERTTL after TTL expiry")
	}
}

func TestJiraJSMEditor_CacheIsolatesTwoJiraConnectionsForSameUser(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.setHostSpaces("site-one.atlassian.net", []mockAtlassianSpace{
		{Key: "SHARED", Name: "Site One Shared", ProjectTypeKey: "software"},
		{Key: "ONLYONE", Name: "Only One", ProjectTypeKey: "software"},
	})
	mock.setHostSpaces("site-two.atlassian.net", []mockAtlassianSpace{
		{Key: "SHARED", Name: "Site Two Shared", ProjectTypeKey: "software"},
		{Key: "ONLYTWO", Name: "Only Two", ProjectTypeKey: "software"},
	})
	mock.setHostIssueTypes("site-one.atlassian.net", "SHARED", []map[string]any{
		{"id": "11001", "name": "OneTask", "subtask": false, "hierarchyLevel": 0},
	})
	mock.setHostIssueTypes("site-two.atlassian.net", "SHARED", []map[string]any{
		{"id": "22001", "name": "TwoBug", "subtask": false, "hierarchyLevel": 0},
	})

	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn1 := seedJiraConnection(t, database, ks, reg, user.ID, "Site One Jira", "site-one.atlassian.net")
	conn2 := seedJiraConnection(t, database, ks, reg, user.ID, "Site Two Jira", "site-two.atlassian.net")

	rec1 := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(conn1.ID)+"&param_project_key=SHARED", cookie, "", map[string]string{"HX-Request": "true"})
	if rec1.Code != http.StatusOK {
		t.Fatalf("conn1 GET status = %d, want 200", rec1.Code)
	}
	body1 := rec1.Body.String()
	if !strings.Contains(body1, "ONLYONE") || !strings.Contains(body1, "OneTask") {
		t.Fatalf("conn1 missing its spaces/issue types: %.300q", body1)
	}
	if strings.Contains(body1, "ONLYTWO") || strings.Contains(body1, "TwoBug") {
		t.Fatalf("conn1 leaked conn2 metadata")
	}

	rec2 := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(conn2.ID)+"&param_project_key=SHARED", cookie, "", map[string]string{"HX-Request": "true"})
	if rec2.Code != http.StatusOK {
		t.Fatalf("conn2 GET status = %d, want 200", rec2.Code)
	}
	body2 := rec2.Body.String()
	if !strings.Contains(body2, "ONLYTWO") || !strings.Contains(body2, "TwoBug") {
		t.Fatalf("conn2 collided with conn1 cache on same user & project_key: %.300q", body2)
	}
	if strings.Contains(body2, "ONLYONE") || strings.Contains(body2, "OneTask") {
		t.Fatalf("conn2 leaked conn1 cached metadata")
	}
}

func TestJiraJSMEditor_CacheNeverCachesUpstream500Or401Errors(t *testing.T) {
	for _, errStatus := range []int{http.StatusInternalServerError, http.StatusUnauthorized} {
		t.Run(fmt.Sprintf("status_%d", errStatus), func(t *testing.T) {
			mock := newMockAtlassianServer()
			mock.setProjectSearchStatus(errStatus)
			srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
			user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
			conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

			path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)

			first := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
			_ = assertTargetFittingFragment(t, first, "n1")

			mock.setProjectSearchStatus(0)
			second := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
			if second.Code != http.StatusOK {
				t.Fatalf("post-recovery GET status = %d, want 200", second.Code)
			}
			container := assertTargetFittingFragment(t, second, "n1")
			sels := findControlsByName(container, "param_project_key")
			if len(sels) == 0 || sels[0].Data != "select" {
				t.Fatalf("expected live space dropdown after upstream recovered from %d", errStatus)
			}
			if got := mock.projectSearchCalls.Load(); got != 2 {
				t.Fatalf("/project/search calls = %d, want 2 (error must not be cached)", got)
			}
		})
	}
}

func TestJiraJSMEditor_CacheInvalidatedOnConnectionUpdateAndDelete(t *testing.T) {
	t.Run("http_connection_update_invalidates_cache", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)
		first := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if first.Code != http.StatusOK {
			t.Fatalf("initial GET status = %d, want 200", first.Code)
		}
		if mock.projectSearchCalls.Load() != 1 {
			t.Fatalf("initial /project/search calls = %d, want 1", mock.projectSearchCalls.Load())
		}

		// Ensure UnixMilli updated_at strictly advances on fast CPUs.
		time.Sleep(5 * time.Millisecond)
		mock.setSpaces([]mockAtlassianSpace{
			{Key: "OPSNEW", Name: "New Ops Desk", ProjectTypeKey: "software"},
		})

		updRec := doUIFormPost(srv, "/integrations/"+conn.ID+"/update", cookie, csrfTok, url.Values{
			"provider":  {"jira"},
			"name":      {"Nucleix Jira Updated"},
			"site_host": {"nucleix.atlassian.net"},
			"api_token": {"ROTATED_TOKEN_123"},
		}, false)
		if updRec.Code != http.StatusSeeOther && updRec.Code != http.StatusOK {
			t.Fatalf("POST /integrations/%s/update status = %d, want 303/200", conn.ID, updRec.Code)
		}

		after := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if after.Code != http.StatusOK {
			t.Fatalf("post-update GET status = %d, want 200", after.Code)
		}
		if !strings.Contains(after.Body.String(), "OPSNEW") {
			t.Fatalf("expected fresh space OPSNEW after connection update, got %.300q", after.Body.String())
		}
		if mock.projectSearchCalls.Load() < 2 {
			t.Fatalf("expected fresh upstream /project/search call after connection update, got %d", mock.projectSearchCalls.Load())
		}
	})

	t.Run("advancing_updated_at_bypasses_old_cache_generation", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)
		first := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if first.Code != http.StatusOK {
			t.Fatalf("initial GET status = %d, want 200", first.Code)
		}

		time.Sleep(5 * time.Millisecond)
		mock.setSpaces([]mockAtlassianSpace{
			{Key: "OPSDB", Name: "DB Refreshed Space", ProjectTypeKey: "software"},
		})
		updated, err := database.ForUser(user.ID).UpdateConnection(context.Background(), conn.ID, db.UpdateConnectionInput{
			Name:       "Nucleix Jira Touched",
			ConfigJSON: conn.ConfigJSON,
		})
		if err != nil {
			t.Fatalf("UpdateConnection: %v", err)
		}
		if updated.UpdatedAt.UnixMilli() <= conn.UpdatedAt.UnixMilli() {
			t.Fatalf("UpdatedAt millisecond timestamp did not advance: before=%d after=%d",
				conn.UpdatedAt.UnixMilli(), updated.UpdatedAt.UnixMilli())
		}

		after := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if after.Code != http.StatusOK {
			t.Fatalf("post-UpdatedAt GET status = %d, want 200", after.Code)
		}
		if !strings.Contains(after.Body.String(), "OPSDB") {
			t.Fatalf("expected fresh space OPSDB after advancing UpdatedAt, got %.300q", after.Body.String())
		}
	})

	t.Run("deleting_connection_invalidates_cached_metadata", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)
		first := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if first.Code != http.StatusOK {
			t.Fatalf("initial GET status = %d, want 200", first.Code)
		}

		delRec := doUIFormPost(srv, "/integrations/"+conn.ID+"/delete", cookie, csrfTok, nil, false)
		if delRec.Code != http.StatusSeeOther && delRec.Code != http.StatusOK {
			t.Fatalf("delete connection status = %d, want 303/200", delRec.Code)
		}

		after := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if after.Code != http.StatusNotFound {
			t.Fatalf("GET after delete status = %d, want 404", after.Code)
		}
		_ = assertTargetFittingFragment(t, after, "n1")
		if strings.Contains(after.Body.String(), "ITHELP") {
			t.Fatalf("deleted connection leaked cached space ITHELP")
		}
	})
}

func TestJiraJSMEditor_SingleFlightCoalescesConcurrentInFlightRequests(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.projectSearchStarted = make(chan struct{})
	mock.projectSearchRelease = make(chan struct{})

	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	const n = 5
	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID)
	results := make([]*httptest.ResponseRecorder, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		idx := i
		go func() {
			defer wg.Done()
			results[idx] = doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		}()
	}

	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()

	select {
	case <-mock.projectSearchStarted:
		time.Sleep(50 * time.Millisecond)
		close(mock.projectSearchRelease)
		<-allDone
	case <-allDone:
		close(mock.projectSearchRelease)
		t.Fatalf("concurrent requests finished without hitting upstream /project/search (status[0]=%d)", results[0].Code)
	case <-time.After(2 * time.Second):
		close(mock.projectSearchRelease)
		<-allDone
		t.Fatalf("timed out waiting for first upstream /project/search call")
	}

	for i, rec := range results {
		if rec.Code != http.StatusOK {
			t.Fatalf("concurrent caller %d status = %d, want 200 (body=%.200q)", i, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "ITHELP") || !strings.Contains(rec.Body.String(), "ZAM") {
			t.Fatalf("concurrent caller %d missing expected spaces", i)
		}
	}
	if got := mock.projectSearchCalls.Load(); got != 1 {
		t.Fatalf("upstream /project/search calls for %d concurrent requests = %d, want 1 (single-flight)", n, got)
	}
}

// -----------------------------------------------------------------------------
// 4. No-JS Progressive Enhancement (jira_refresh=1, INV-6)
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_BoardIntegrationEditorRendersNoJSRefreshButton(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{"project_key": "ZAM", "issue_type": "Task"})

	rec := doUIRequest(srv, http.MethodGet, "/?edit=n_int", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=n_int status = %d, want 200", rec.Code)
	}
	doc := parseHTMLDoc(t, rec.Body.String())
	card := elementByID(doc, "node-n_int")
	if card == nil {
		t.Fatalf("missing #node-n_int on board page")
	}

	var editorForm *html.Node
	walkHTML(card, func(n *html.Node) {
		if editorForm != nil || n.Type != html.ElementNode || n.Data != "form" {
			return
		}
		if action, ok := htmlAttr(n, "action"); ok && action == "/draft/nodes/n_int" {
			editorForm = n
		}
	})
	if editorForm == nil {
		t.Fatalf("missing integration editor <form action=\"/draft/nodes/n_int\"> inside #node-n_int")
	}

	var submitButtons []*html.Node
	walkHTML(editorForm, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "button" {
			return
		}
		typ, _ := htmlAttr(n, "type")
		if typ == "" || strings.EqualFold(typ, "submit") {
			submitButtons = append(submitButtons, n)
		}
	})
	if len(submitButtons) < 2 {
		t.Fatalf("expected at least 2 submit buttons (Save integration + Load Jira options) in integration form, got %d", len(submitButtons))
	}

	firstSubmit := submitButtons[0]
	if typ, _ := htmlAttr(firstSubmit, "type"); !strings.EqualFold(typ, "submit") {
		t.Fatalf("first submit button type = %q, want submit", typ)
	}
	if !strings.Contains(strings.ToLower(nodeText(firstSubmit)), "save integration") {
		t.Fatalf("first <button type=\"submit\"> in DOM order = %q, want Save integration (Enter-to-save)", nodeText(firstSubmit))
	}
	if name, _ := htmlAttr(firstSubmit, "name"); name == "jira_refresh" {
		t.Fatalf("first submit button in DOM order must be Save integration, not jira_refresh")
	}

	refreshBtns := findControlsByName(editorForm, "jira_refresh")
	if len(refreshBtns) != 1 || refreshBtns[0].Data != "button" {
		t.Fatalf("expected single <button name=\"jira_refresh\"> inside integration form, got %d", len(refreshBtns))
	}
	refreshBtn := refreshBtns[0]
	if typ, _ := htmlAttr(refreshBtn, "type"); !strings.EqualFold(typ, "submit") {
		t.Fatalf("jira_refresh button type = %q, want submit", typ)
	}
	if val, _ := htmlAttr(refreshBtn, "value"); val != "1" {
		t.Fatalf("jira_refresh button value = %q, want 1", val)
	}
	if _, hasFNV := htmlAttr(refreshBtn, "formnovalidate"); !hasFNV {
		t.Fatalf("jira_refresh button must set formnovalidate so incomplete required fields do not block option loading")
	}
	if fm, hasFM := htmlAttr(refreshBtn, "formmethod"); hasFM && !strings.EqualFold(fm, "post") {
		t.Fatalf("jira_refresh button formmethod = %q, must not use GET (would leak csrf_token into URL)", fm)
	}
	if fa, hasFA := htmlAttr(refreshBtn, "formaction"); hasFA && strings.HasPrefix(fa, "/?") {
		t.Fatalf("jira_refresh button formaction = %q, must submit via POST /draft/nodes/n_int rather than GET query", fa)
	}

	postRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":        {strconv.FormatInt(rev, 10)},
		"jira_refresh":          {"1"},
		"title":                 {"Unsaved Helpdesk Title"},
		"connection_id":         {conn.ID},
		"title_template":        {"Unsaved: {{subject}}"},
		"message_template":      {"Unsaved body: {{body_preview}}"},
		"param_project_key":     {"ITHELP"},
		"param_request_type_id": {"1"},
	}, false)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST /draft/nodes/n_int with jira_refresh=1 status = %d, want 200 (body=%.300q)", postRec.Code, postRec.Body.String())
	}
	raw := postRec.Body.String()
	assertFullBoardPage(t, raw)

	postCard := elementByID(parseHTMLDoc(t, raw), "node-n_int")
	if postCard == nil {
		t.Fatalf("missing #node-n_int in POST jira_refresh=1 response")
	}
	if !hasControlWithValue(postCard, "title", "Unsaved Helpdesk Title") {
		t.Fatalf("POST jira_refresh=1 must preserve unsaved title")
	}
	if !hasControlWithValue(postCard, "title_template", "Unsaved: {{subject}}") {
		t.Fatalf("POST jira_refresh=1 must preserve unsaved title_template")
	}
	if !hasControlWithValue(postCard, "message_template", "Unsaved body: {{body_preview}}") {
		t.Fatalf("POST jira_refresh=1 must preserve unsaved message_template")
	}
	if !hasControlWithValue(postCard, "param_project_key", "ITHELP") {
		t.Fatalf("POST jira_refresh=1 must load ITHELP as selected param_project_key")
	}
	if !hasControlWithValue(postCard, "param_request_type_id", "1") {
		t.Fatalf("POST jira_refresh=1 must load Request Type 1 as selected param_request_type_id")
	}
	cf := findControlsByName(postCard, "jsm_field_val_customfield_10217")
	if len(cf) != 1 || cf[0].Data != "select" {
		t.Fatalf("POST jira_refresh=1 must load ITHELP RT 1 field jsm_field_val_customfield_10217, got %d controls", len(cf))
	}

	drAfter, err := database.ForUser(user.ID).Draft(context.Background())
	if err != nil {
		t.Fatalf("load draft after jira_refresh POST: %v", err)
	}
	if drAfter.Revision != rev {
		t.Fatalf("POST jira_refresh=1 must not save draft: revision = %d, want %d", drAfter.Revision, rev)
	}
	wfAfter, err := ir.Parse(drAfter.IRJSON)
	if err != nil {
		t.Fatalf("parse draft after jira_refresh POST: %v", err)
	}
	gotNode := wfAfter.Nodes["n_int"]
	if gotNode.Title != "Create Jira ticket" ||
		gotNode.Integration.TitleTemplate != "{{subject}}" ||
		gotNode.Integration.MessageTemplate != "{{body_preview}}" ||
		gotNode.Integration.Params["project_key"] != "ZAM" ||
		gotNode.Integration.Params["issue_type"] != "Task" {
		t.Fatalf("POST jira_refresh=1 mutated persisted draft node: %+v / %+v", gotNode.Title, gotNode.Integration)
	}
}

func TestJiraJSMEditor_BoardAndFragmentSelectsWireHTMXPickerAttributes(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{"project_key": "ZAM", "issue_type": "Task"})

	boardRec := doUIRequest(srv, http.MethodGet, "/?edit=n_int", cookie, "", nil)
	if boardRec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=n_int status = %d, want 200", boardRec.Code)
	}
	card := elementByID(parseHTMLDoc(t, boardRec.Body.String()), "node-n_int")
	if card == nil {
		t.Fatalf("missing #node-n_int on board")
	}
	if elementByID(card, "jira-editor-n_int") == nil {
		t.Fatalf("expected #jira-editor-n_int container inside open integration editor")
	}
	connSels := findControlsByName(card, "connection_id")
	if len(connSels) != 1 || connSels[0].Data != "select" {
		t.Fatalf("expected <select name=\"connection_id\"> inside #node-n_int")
	}
	assertJiraPickerHTMXAttrs(t, connSels[0], "n_int", "connection_id select")

	// JSM fragment: Space and Request Type selects wire HTMX picker attributes.
	jsmRec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n_int&connection_id="+url.QueryEscape(conn.ID)+"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1", cookie, "", map[string]string{"HX-Request": "true"})
	if jsmRec.Code != http.StatusOK {
		t.Fatalf("JSM fragment GET status = %d, want 200", jsmRec.Code)
	}
	jsmContainer := assertTargetFittingFragment(t, jsmRec, "n_int")
	spaceSels := findControlsByName(jsmContainer, "param_project_key")
	if len(spaceSels) != 1 || spaceSels[0].Data != "select" {
		t.Fatalf("expected <select name=\"param_project_key\"> in JSM fragment")
	}
	assertJiraPickerHTMXAttrs(t, spaceSels[0], "n_int", "JSM param_project_key select")
	rtSels := findControlsByName(jsmContainer, "param_request_type_id")
	if len(rtSels) != 1 || rtSels[0].Data != "select" {
		t.Fatalf("expected <select name=\"param_request_type_id\"> in JSM fragment")
	}
	assertJiraPickerHTMXAttrs(t, rtSels[0], "n_int", "param_request_type_id select")

	// Standard Jira fragment: Space and Issue Type selects wire HTMX picker attributes.
	jiraRec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n_int&connection_id="+url.QueryEscape(conn.ID)+"&param_project_key=ZAM", cookie, "", map[string]string{"HX-Request": "true"})
	if jiraRec.Code != http.StatusOK {
		t.Fatalf("Jira fragment GET status = %d, want 200", jiraRec.Code)
	}
	jiraContainer := assertTargetFittingFragment(t, jiraRec, "n_int")
	itSels := findControlsByName(jiraContainer, "param_issue_type")
	if len(itSels) != 1 || itSels[0].Data != "select" {
		t.Fatalf("expected <select name=\"param_issue_type\"> in Jira fragment")
	}
	assertJiraPickerHTMXAttrs(t, itSels[0], "n_int", "param_issue_type select")
}

func TestJiraJSMEditor_BoardInitialEditForNonJiraNodeHidesAllJiraInputs(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Alerts Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/BOARDHIDE"),
	})
	seedIntegrationDraft(t, database, user.ID, "n_int", slackConn.ID, nil)

	rec := doUIRequest(srv, http.MethodGet, "/?edit=n_int", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?edit=n_int status = %d, want 200", rec.Code)
	}
	card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_int")
	if card == nil {
		t.Fatalf("missing #node-n_int on board")
	}
	if elementByID(card, "jira-editor-n_int") == nil {
		t.Fatalf("expected empty #jira-editor-n_int container for Slack node on initial board render")
	}
	for _, forbidden := range []string{"param_project_key", "param_issue_type", "param_request_type_id", "param_service_desk_id"} {
		if len(findControlsByName(card, forbidden)) > 0 {
			t.Fatalf("Slack integration editor must not render Jira input %q on initial GET /?edit=n_int", forbidden)
		}
	}
	if calls := mock.totalMetadataCalls(); calls != 0 {
		t.Fatalf("non-Jira board edit made %d upstream Jira calls, want 0", calls)
	}
}

func TestJiraJSMEditor_NoJSRefreshQueryLoadsSelectedSpaceRequestTypeAndFields(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{"project_key": "ZAM", "issue_type": "Task"})

	path := "/?edit=n_int&jira_refresh=1&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITHELP&param_request_type_id=1"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-JS refresh GET status = %d, want 200", rec.Code)
	}
	raw := rec.Body.String()
	assertFullBoardPage(t, raw)

	doc := parseHTMLDoc(t, raw)
	card := elementByID(doc, "node-n_int")
	if card == nil {
		t.Fatalf("missing #node-n_int in full page response")
	}
	if !hasControlWithValue(card, "param_project_key", "ITHELP") {
		t.Fatalf("expected ITHELP selected in param_project_key")
	}
	if !hasControlWithValue(card, "param_request_type_id", "1") {
		t.Fatalf("expected Request Type 1 selected in param_request_type_id")
	}
	cf := findControlsByName(card, "jsm_field_val_customfield_10217")
	if len(cf) != 1 || cf[0].Data != "select" {
		t.Fatalf("expected <select name=\"jsm_field_val_customfield_10217\"> in no-JS refreshed page, got %d controls", len(cf))
	}
}

// -----------------------------------------------------------------------------
// 5. Legacy v1.1.0/v1.1.1 Jira node preservation & explicit switch (INV-2)
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_LegacyJiraNodeOnServiceDeskPreservesJiraIssueMode(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
		"project_key": "ITHELP",
		"issue_type":  "Task",
	})

	t.Run("board_edit_view", func(t *testing.T) {
		rec := doUIRequest(srv, http.MethodGet, "/?edit=n_legacy", cookie, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /?edit=n_legacy status = %d, want 200", rec.Code)
		}
		card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_legacy")
		if card == nil {
			t.Fatalf("missing #node-n_legacy")
		}
		if len(findControlsByName(card, "param_request_type_id")) != 0 {
			t.Fatalf("legacy Jira node on ITHELP must NOT switch to Request Type automatically")
		}
		sels := findControlsByName(card, "param_issue_type")
		if len(sels) != 1 || sels[0].Data != "select" {
			t.Fatalf("legacy Jira node on ITHELP must render <select name=\"param_issue_type\">")
		}
		if !hasControlWithValue(card, "param_issue_type", "Task") {
			t.Fatalf("legacy Jira node must preserve selected issue_type=Task")
		}
		assertSwitchToJSMLink(t, card, "n_legacy")
	})

	t.Run("htmx_editor_endpoint", func(t *testing.T) {
		path := "/integrations/jira-editor?node_id=n_legacy&connection_id=" + url.QueryEscape(conn.ID) + "&param_project_key=ITHELP"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n_legacy")
		if len(findControlsByName(container, "param_request_type_id")) != 0 {
			t.Fatalf("legacy Jira node HTMX refresh must stay in Jira Issue mode without param_mode=jsm")
		}
		sels := findControlsByName(container, "param_issue_type")
		if len(sels) != 1 || sels[0].Data != "select" || !hasControlWithValue(container, "param_issue_type", "Task") {
			t.Fatalf("legacy Jira node HTMX refresh must render <select name=\"param_issue_type\"> with Task selected")
		}
		assertSwitchToJSMLink(t, container, "n_legacy")
	})
}

func TestJiraJSMEditor_LegacyJiraNodeSavePreservesExactV1ParamsByteForByte(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
		"project_key": "ITHELP",
		"issue_type":  "Task",
	})

	saveRec := doUIFormPost(srv, "/draft/nodes/n_legacy", cookie, csrfTok, url.Values{
		"draft_revision":    {strconv.FormatInt(rev, 10)},
		"title":             {"Legacy ITHELP Task"},
		"connection_id":     {conn.ID},
		"title_template":    {"{{subject}}"},
		"message_template":  {"{{body_preview}}"},
		"param_project_key": {"ITHELP"},
		"param_issue_type":  {"Task"},
	}, true)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("saving legacy Jira node status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
	}

	dr, err := database.ForUser(user.ID).Draft(context.Background())
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse draft IR: %v", err)
	}
	gotParams := wf.Nodes["n_legacy"].Integration.Params
	if len(gotParams) != 2 || gotParams["project_key"] != "ITHELP" || gotParams["issue_type"] != "Task" {
		t.Fatalf("persisted legacy params = %+v, want strictly {project_key:ITHELP, issue_type:Task}", gotParams)
	}
	if _, has := gotParams["space_type"]; has {
		t.Fatalf("legacy Jira node must not persist space_type key")
	}
	if _, has := gotParams["jsm_fields"]; has {
		t.Fatalf("legacy Jira node must not persist jsm_fields key")
	}

	var rawDoc struct {
		Nodes map[string]struct {
			Params json.RawMessage `json:"params"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(dr.IRJSON, &rawDoc); err != nil {
		t.Fatalf("unmarshal raw draft IR: %v", err)
	}
	const wantRawParams = `{"issue_type":"Task","project_key":"ITHELP"}`
	if string(rawDoc.Nodes["n_legacy"].Params) != wantRawParams {
		t.Fatalf("raw params JSON = %s, want byte-for-byte v1.1.0 shape %s", string(rawDoc.Nodes["n_legacy"].Params), wantRawParams)
	}

	summary := findCardSummaryText(t, saveRec.Body.String(), "n_legacy")
	if summary != "Jira · ITHELP · Task" && !strings.HasPrefix(summary, "Jira · ITHELP · Task · ") {
		t.Fatalf("legacy Jira card summary = %q, want %q", summary, "Jira · ITHELP · Task")
	}
}

func TestJiraJSMEditor_LegacyJiraNodeExplicitSwitchToJSMRendersRequestTypes(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
		"project_key": "ITHELP",
		"issue_type":  "Task",
	})

	path := "/integrations/jira-editor?node_id=n_legacy&connection_id=" + url.QueryEscape(conn.ID) +
		"&param_project_key=ITHELP&param_mode=jsm"
	rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("switch to JSM GET status = %d, want 200", rec.Code)
	}
	container := assertTargetFittingFragment(t, rec, "n_legacy")
	if len(findControlsByName(container, "param_issue_type")) != 0 {
		t.Fatalf("param_mode=jsm must hide param_issue_type")
	}
	sels := findControlsByName(container, "param_request_type_id")
	if len(sels) != 1 || sels[0].Data != "select" {
		t.Fatalf("param_mode=jsm must render <select name=\"param_request_type_id\">")
	}
}

// -----------------------------------------------------------------------------
// 6. Server-Side Save & Publish Verification (INV-2, INV-3)
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_SaveAndPublishValidJSM_ITHELPRT1(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

	saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":                  {strconv.FormatInt(rev, 10)},
		"title":                           {"IT Helpdesk Ticket"},
		"connection_id":                   {conn.ID},
		"title_template":                  {"{{subject}}"},
		"message_template":                {"{{body_preview}}"},
		"param_project_key":               {"ITHELP"},
		"param_service_desk_id":           {"2"},
		"param_request_type_id":           {"1"},
		"jsm_rendered_field_ids":          {"customfield_10217"},
		"jsm_field_val_customfield_10217": {"10185"},
	}, true)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("valid JSM RT 1 save status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
	}

	repo := database.ForUser(user.ID)
	dr, err := repo.Draft(context.Background())
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse draft IR: %v", err)
	}
	params := wf.Nodes["n_int"].Integration.Params
	if params["project_key"] != "ITHELP" ||
		params["service_desk_id"] != "2" ||
		params["request_type_id"] != "1" ||
		params["request_type_name"] != "Get IT help" {
		t.Fatalf("persisted JSM RT 1 params = %+v", params)
	}
	if _, has := params["space_type"]; has {
		t.Fatalf("JSM save must NOT persist space_type key")
	}
	if _, has := params["issue_type"]; has {
		t.Fatalf("JSM save must NOT persist issue_type key")
	}

	payload, err := integration.ParseJSMFieldPayload(params["jsm_fields"])
	if err != nil {
		t.Fatalf("ParseJSMFieldPayload(%q): %v", params["jsm_fields"], err)
	}
	if len(payload.Omit) != 0 || len(payload.Fields) != 1 ||
		payload.Fields[0].ID != "customfield_10217" ||
		payload.Fields[0].Kind != string(integration.JSMFieldOption) ||
		payload.Fields[0].Value != "10185" {
		t.Fatalf("unexpected jsm_fields payload: %+v", payload)
	}

	summary := findCardSummaryText(t, saveRec.Body.String(), "n_int")
	if summary != "JSM · ITHELP · Get IT help" && !strings.HasPrefix(summary, "JSM · ITHELP · Get IT help · ") {
		t.Fatalf("card summary = %q, want %q", summary, "JSM · ITHELP · Get IT help")
	}

	pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, true)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("POST /workflow/publish status = %d, want 200 (body=%.300q)", pubRec.Code, pubRec.Body.String())
	}
	if _, err := repo.ActiveVersion(context.Background()); err != nil {
		t.Fatalf("expected active published workflow version, got err=%v", err)
	}
}

func TestJiraJSMEditor_SaveAndPublishValidJSM_ITHELPRT30OmitsDescription(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

	saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":        {strconv.FormatInt(rev, 10)},
		"title":                 {"Password Reset Ticket"},
		"connection_id":         {conn.ID},
		"title_template":        {"{{subject}}"},
		"message_template":      {"{{body_preview}}"},
		"param_project_key":     {"ITHELP"},
		"param_service_desk_id": {"2"},
		"param_request_type_id": {"30"},
		"jsm_omit_fields":       {"description"},
	}, true)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("valid JSM RT 30 save status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
	}

	repo := database.ForUser(user.ID)
	dr, err := repo.Draft(context.Background())
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse draft IR: %v", err)
	}
	params := wf.Nodes["n_int"].Integration.Params
	if params["project_key"] != "ITHELP" ||
		params["service_desk_id"] != "2" ||
		params["request_type_id"] != "30" ||
		params["request_type_name"] != "Password Reset" {
		t.Fatalf("persisted JSM RT 30 params = %+v", params)
	}
	if _, has := params["space_type"]; has {
		t.Fatalf("JSM save must NOT persist space_type key")
	}
	if _, has := params["issue_type"]; has {
		t.Fatalf("JSM save must NOT persist issue_type key")
	}

	payload, err := integration.ParseJSMFieldPayload(params["jsm_fields"])
	if err != nil {
		t.Fatalf("ParseJSMFieldPayload(%q): %v", params["jsm_fields"], err)
	}
	if len(payload.Omit) != 1 || payload.Omit[0] != "description" || len(payload.Fields) != 0 {
		t.Fatalf("expected jsm_fields omit=[description] fields=[], got %+v", payload)
	}

	summary := findCardSummaryText(t, saveRec.Body.String(), "n_int")
	if summary != "JSM · ITHELP · Password Reset" && !strings.HasPrefix(summary, "JSM · ITHELP · Password Reset · ") {
		t.Fatalf("card summary = %q, want %q", summary, "JSM · ITHELP · Password Reset")
	}

	pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, true)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("POST /workflow/publish status = %d, want 200 (body=%.300q)", pubRec.Code, pubRec.Body.String())
	}
}

func TestJiraJSMEditor_SaveValidJSM_ITTESTRT382CheckedComponents(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

	saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":           {strconv.FormatInt(rev, 10)},
		"title":                    {"Component Request"},
		"connection_id":            {conn.ID},
		"title_template":           {"{{subject}}"},
		"message_template":         {"{{body_preview}}"},
		"param_project_key":        {"ITTEST"},
		"param_service_desk_id":    {"77"},
		"param_request_type_id":    {"382"},
		"jsm_rendered_field_ids":   {"components"},
		"jsm_field_val_components": {"10100", "10101"},
	}, true)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("valid JSM RT 382 save status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
	}

	dr, _ := database.ForUser(user.ID).Draft(context.Background())
	wf, _ := ir.Parse(dr.IRJSON)
	payload, err := integration.ParseJSMFieldPayload(wf.Nodes["n_int"].Integration.Params["jsm_fields"])
	if err != nil {
		t.Fatalf("ParseJSMFieldPayload: %v", err)
	}
	if len(payload.Fields) != 1 || payload.Fields[0].ID != "components" ||
		payload.Fields[0].Kind != string(integration.JSMFieldArrayID) ||
		len(payload.Fields[0].Values) != 2 || payload.Fields[0].Values[0] != "10100" || payload.Fields[0].Values[1] != "10101" {
		t.Fatalf("unexpected array_id jsm_fields payload: %+v", payload)
	}
}

func TestJiraJSMEditor_SaveAndPublishValidJSM_CLOPSTier1ScalarFields(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

	saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":                  {strconv.FormatInt(rev, 10)},
		"title":                           {"CLOPS Sample Intake"},
		"connection_id":                   {conn.ID},
		"title_template":                  {"{{subject}}"},
		"message_template":                {"{{body_preview}}"},
		"param_project_key":               {"CLOPS"},
		"param_service_desk_id":           {"44"},
		"param_request_type_id":           {"100"},
		"jsm_rendered_field_ids":          {"customfield_10301,customfield_10302,duedate,customfield_10304"},
		"jsm_field_val_customfield_10301": {"SITE-042"},
		"jsm_field_val_customfield_10302": {"Line one\nLine two"},
		"jsm_field_val_duedate":           {"2026-12-31"},
		"jsm_field_val_customfield_10304": {"12.5"},
	}, true)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("valid CLOPS Tier-1 scalar save status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
	}

	repo := database.ForUser(user.ID)
	dr, err := repo.Draft(context.Background())
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse draft IR: %v", err)
	}
	params := wf.Nodes["n_int"].Integration.Params
	if params["project_key"] != "CLOPS" || params["service_desk_id"] != "44" ||
		params["request_type_id"] != "100" || params["request_type_name"] != "Sample Intake" {
		t.Fatalf("persisted CLOPS params = %+v", params)
	}
	if _, has := params["space_type"]; has {
		t.Fatalf("CLOPS JSM save must not persist space_type")
	}
	if _, has := params["issue_type"]; has {
		t.Fatalf("CLOPS JSM save must not persist issue_type")
	}

	payload, err := integration.ParseJSMFieldPayload(params["jsm_fields"])
	if err != nil {
		t.Fatalf("ParseJSMFieldPayload: %v", err)
	}
	byID := make(map[string]integration.JSMFieldEntry, len(payload.Fields))
	for _, f := range payload.Fields {
		byID[f.ID] = f
	}
	wantEntries := []integration.JSMFieldEntry{
		{ID: "customfield_10301", Kind: string(integration.JSMFieldTextField), Value: "SITE-042"},
		{ID: "customfield_10302", Kind: string(integration.JSMFieldTextArea), Value: "Line one\nLine two"},
		{ID: "duedate", Kind: string(integration.JSMFieldDate), Value: "2026-12-31"},
		{ID: "customfield_10304", Kind: string(integration.JSMFieldNumber), Value: "12.5"},
	}
	if len(byID) != len(wantEntries) {
		t.Fatalf("jsm_fields entries = %+v, want %d entries", payload.Fields, len(wantEntries))
	}
	for _, want := range wantEntries {
		got, ok := byID[want.ID]
		if !ok || got.Kind != want.Kind || got.Value != want.Value {
			t.Fatalf("jsm_fields[%s] = %+v, want %+v", want.ID, got, want)
		}
	}

	summary := findCardSummaryText(t, saveRec.Body.String(), "n_int")
	if summary != "JSM · CLOPS · Sample Intake" && !strings.HasPrefix(summary, "JSM · CLOPS · Sample Intake · ") {
		t.Fatalf("card summary = %q, want %q", summary, "JSM · CLOPS · Sample Intake")
	}

	pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, true)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("POST /workflow/publish status = %d, want 200", pubRec.Code)
	}
}

func TestJiraJSMEditor_SaveRejectsInvalidTier1ScalarsAndInvalidOptionID(t *testing.T) {
	cases := []struct {
		name          string
		vals          url.Values
		retainName    string
		retainValue   string
		retainProject string
		retainRT      string
	}{
		{
			name: "missing_required_textfield",
			vals: url.Values{
				"param_project_key":               {"CLOPS"},
				"param_service_desk_id":           {"44"},
				"param_request_type_id":           {"100"},
				"jsm_rendered_field_ids":          {"customfield_10301,customfield_10302,duedate,customfield_10304"},
				"jsm_field_val_customfield_10301": {""},
				"jsm_field_val_customfield_10302": {"Notes retained"},
				"jsm_field_val_duedate":           {"2026-12-31"},
				"jsm_field_val_customfield_10304": {"4"},
			},
			retainName:    "jsm_field_val_duedate",
			retainValue:   "2026-12-31",
			retainProject: "CLOPS",
			retainRT:      "100",
		},
		{
			name: "invalid_date_format",
			vals: url.Values{
				"param_project_key":               {"CLOPS"},
				"param_service_desk_id":           {"44"},
				"param_request_type_id":           {"100"},
				"jsm_rendered_field_ids":          {"customfield_10301,customfield_10302,duedate,customfield_10304"},
				"jsm_field_val_customfield_10301": {"SITE-042"},
				"jsm_field_val_customfield_10302": {"Notes"},
				"jsm_field_val_duedate":           {"12/31/2026"},
				"jsm_field_val_customfield_10304": {"4"},
			},
			retainName:    "jsm_field_val_customfield_10301",
			retainValue:   "SITE-042",
			retainProject: "CLOPS",
			retainRT:      "100",
		},
		{
			name: "invalid_number_format",
			vals: url.Values{
				"param_project_key":               {"CLOPS"},
				"param_service_desk_id":           {"44"},
				"param_request_type_id":           {"100"},
				"jsm_rendered_field_ids":          {"customfield_10301,customfield_10302,duedate,customfield_10304"},
				"jsm_field_val_customfield_10301": {"SITE-042"},
				"jsm_field_val_customfield_10302": {"Notes"},
				"jsm_field_val_duedate":           {"2026-12-31"},
				"jsm_field_val_customfield_10304": {"not-a-number"},
			},
			retainName:    "jsm_field_val_customfield_10301",
			retainValue:   "SITE-042",
			retainProject: "CLOPS",
			retainRT:      "100",
		},
		{
			name: "invalid_option_id",
			vals: url.Values{
				"param_project_key":               {"ITHELP"},
				"param_service_desk_id":           {"2"},
				"param_request_type_id":           {"1"},
				"jsm_rendered_field_ids":          {"customfield_10217"},
				"jsm_field_val_customfield_10217": {"99999"},
			},
			retainName:    "param_request_type_id",
			retainValue:   "1",
			retainProject: "ITHELP",
			retainRT:      "1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockAtlassianServer()
			srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
			user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
			conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
			rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
				"project_key": "ZAM",
				"issue_type":  "Task",
			})

			vals := url.Values{
				"draft_revision":   {strconv.FormatInt(rev, 10)},
				"title":            {"Retained Invalid Scalar"},
				"connection_id":    {conn.ID},
				"title_template":   {"{{subject}}"},
				"message_template": {"{{body_preview}}"},
			}
			for k, vs := range tc.vals {
				vals[k] = append([]string(nil), vs...)
			}

			rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, vals, true)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s save status = %d, want 422", tc.name, rec.Code)
			}
			if mock.totalMetadataCalls() == 0 {
				t.Fatalf("%s rejection must verify against Atlassian metadata", tc.name)
			}
			drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
			if drAfter.Revision != rev {
				t.Fatalf("%s rejected save must not bump draft revision: got %d, want %d", tc.name, drAfter.Revision, rev)
			}
			card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_int")
			if card == nil {
				t.Fatalf("%s missing #node-n_int in 422 response", tc.name)
			}
			if !hasControlWithValue(card, "param_project_key", tc.retainProject) ||
				!hasControlWithValue(card, "param_request_type_id", tc.retainRT) ||
				!hasControlWithValue(card, tc.retainName, tc.retainValue) {
				t.Fatalf("%s 422 response must retain entered form values (%s=%q)", tc.name, tc.retainName, tc.retainValue)
			}
		})
	}
}

func TestJiraJSMEditor_SaveAndPublishStandardJiraNodePersistsStrictV1Params(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

	saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":    {strconv.FormatInt(rev, 10)},
		"title":             {"ZAM Bug Ticket"},
		"connection_id":     {conn.ID},
		"title_template":    {"{{subject}}"},
		"message_template":  {"{{body_preview}}"},
		"param_project_key": {"ZAM"},
		"param_issue_type":  {"Bug"},
	}, true)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("valid Jira ZAM/Bug save status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
	}

	summary := findCardSummaryText(t, saveRec.Body.String(), "n_int")
	if summary != "Jira · ZAM · Bug" && !strings.HasPrefix(summary, "Jira · ZAM · Bug · ") {
		t.Fatalf("card summary = %q, want %q", summary, "Jira · ZAM · Bug")
	}

	repo := database.ForUser(user.ID)
	dr, err := repo.Draft(context.Background())
	if err != nil {
		t.Fatalf("load draft: %v", err)
	}
	wf, err := ir.Parse(dr.IRJSON)
	if err != nil {
		t.Fatalf("parse draft IR: %v", err)
	}
	params := wf.Nodes["n_int"].Integration.Params
	if len(params) != 2 || params["project_key"] != "ZAM" || params["issue_type"] != "Bug" {
		t.Fatalf("persisted Jira params = %+v, want strictly {project_key:ZAM, issue_type:Bug}", params)
	}
	for k, v := range params {
		if utf8.RuneCountInString(v) > 256 {
			t.Fatalf("strict v1.1.0 check: param %q exceeds 256 runes (%d)", k, utf8.RuneCountInString(v))
		}
	}

	pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
	}, true)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("POST /workflow/publish status = %d, want 200 (body=%.300q)", pubRec.Code, pubRec.Body.String())
	}
}

func TestJiraJSMEditor_SaveRejectsUncheckedRequiredArrayIDCheckboxGroup(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Task",
	})

	rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":         {strconv.FormatInt(rev, 10)},
		"title":                  {"Retained Component Title"},
		"connection_id":          {conn.ID},
		"title_template":         {"Retained: {{subject}}"},
		"message_template":       {"{{body_preview}}"},
		"param_project_key":      {"ITTEST"},
		"param_service_desk_id":  {"77"},
		"param_request_type_id":  {"382"},
		"jsm_rendered_field_ids": {"components"},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unchecked required array_id save status = %d, want 422 (body=%.300q)", rec.Code, rec.Body.String())
	}

	drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
	if drAfter.Revision != rev {
		t.Fatalf("rejected save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
	}

	card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_int")
	if card == nil {
		t.Fatalf("expected #node-n_int in 422 response")
	}
	if !hasControlWithValue(card, "title", "Retained Component Title") {
		t.Fatalf("422 response must retain entered title")
	}
	if !hasControlWithValue(card, "title_template", "Retained: {{subject}}") {
		t.Fatalf("422 response must retain entered title_template")
	}
	if !hasControlWithValue(card, "param_project_key", "ITTEST") {
		t.Fatalf("422 response must retain selected param_project_key=ITTEST")
	}
	if !hasControlWithValue(card, "param_request_type_id", "382") {
		t.Fatalf("422 response must retain selected param_request_type_id=382")
	}
}

func TestJiraJSMEditor_SaveRejectsUnsupportedRequiredJSMField(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Task",
	})

	// Omit hidden jsm_has_unsupported_required to prove server-side verification rejects tampered submissions.
	rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":        {strconv.FormatInt(rev, 10)},
		"title":                 {"Unsupported Asset Ticket"},
		"connection_id":         {conn.ID},
		"title_template":        {"{{subject}}"},
		"message_template":      {"{{body_preview}}"},
		"param_project_key":     {"ITTEST"},
		"param_service_desk_id": {"77"},
		"param_request_type_id": {"385"},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported required JSM field save status = %d, want 422", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "CMDB Asset") {
		t.Fatalf("422 response must name unsupported field \"CMDB Asset\", got %.400q", rec.Body.String())
	}

	drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
	if drAfter.Revision != rev {
		t.Fatalf("rejected save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
	}
}

func TestJiraJSMEditor_SaveFailClosesWhenUnsupportedRequiredFlagSetAndUpstreamFails(t *testing.T) {
	cases := []struct {
		name      string
		setupMock func(*mockAtlassianServer)
	}{
		{
			name: "upstream_timeout",
			setupMock: func(m *mockAtlassianServer) {
				m.setUpstreamErr(context.DeadlineExceeded)
			},
		},
		{
			name: "upstream_500",
			setupMock: func(m *mockAtlassianServer) {
				m.setProjectSearchStatus(http.StatusInternalServerError)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockAtlassianServer()
			tc.setupMock(mock)
			srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
			user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
			conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
			rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
				"project_key": "ZAM",
				"issue_type":  "Task",
			})

			rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
				"draft_revision":               {strconv.FormatInt(rev, 10)},
				"title":                        {"Fail Closed Asset Ticket"},
				"connection_id":                {conn.ID},
				"title_template":               {"Retained: {{subject}}"},
				"message_template":             {"{{body_preview}}"},
				"param_project_key":            {"ITTEST"},
				"param_service_desk_id":        {"77"},
				"param_request_type_id":        {"385"},
				"jsm_has_unsupported_required": {"1"},
			}, true)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s fail-closed save status = %d, want 422", tc.name, rec.Code)
			}

			drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
			if drAfter.Revision != rev {
				t.Fatalf("%s fail-closed save must not bump draft revision: got %d, want %d", tc.name, drAfter.Revision, rev)
			}

			card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_int")
			if card == nil {
				t.Fatalf("%s missing #node-n_int in 422 response", tc.name)
			}
			if !hasControlWithValue(card, "title", "Fail Closed Asset Ticket") ||
				!hasControlWithValue(card, "title_template", "Retained: {{subject}}") ||
				!hasControlWithValue(card, "param_project_key", "ITTEST") ||
				!hasControlWithValue(card, "param_request_type_id", "385") {
				t.Fatalf("%s 422 response must retain entered form inputs", tc.name)
			}
		})
	}
}

func TestJiraJSMEditor_SaveRejectsStaleRequestTypeFields(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Task",
	})

	// Submit RT 1's customfield_10217 alongside RT 30.
	rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":                  {strconv.FormatInt(rev, 10)},
		"title":                           {"Stale Field Save"},
		"connection_id":                   {conn.ID},
		"title_template":                  {"{{subject}}"},
		"message_template":                {"{{body_preview}}"},
		"param_project_key":               {"ITHELP"},
		"param_service_desk_id":           {"2"},
		"param_request_type_id":           {"30"},
		"jsm_rendered_field_ids":          {"customfield_10217"},
		"jsm_field_val_customfield_10217": {"10185"},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("stale Request Type fields save status = %d, want 422", rec.Code)
	}
	if mock.totalMetadataCalls() == 0 {
		t.Fatalf("stale Request Type rejection must perform server-side Atlassian metadata verification, got 0 upstream calls")
	}

	drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
	if drAfter.Revision != rev {
		t.Fatalf("rejected stale-fields save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
	}
}

func TestJiraJSMEditor_SaveRejectsMismatchedServiceDeskID(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Task",
	})

	rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":        {strconv.FormatInt(rev, 10)},
		"title":                 {"Mismatched SD"},
		"connection_id":         {conn.ID},
		"title_template":        {"{{subject}}"},
		"message_template":      {"{{body_preview}}"},
		"param_project_key":     {"ITHELP"},
		"param_service_desk_id": {"999"},
		"param_request_type_id": {"30"},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("mismatched service_desk_id=999 for ITHELP status = %d, want 422", rec.Code)
	}
	if mock.totalMetadataCalls() == 0 {
		t.Fatalf("mismatched service_desk_id rejection must perform server-side Atlassian metadata verification, got 0 upstream calls")
	}

	drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
	if drAfter.Revision != rev {
		t.Fatalf("rejected mismatched service_desk_id save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
	}
}

func TestJiraJSMEditor_SaveRejectsJiraIssueTypeWithUnsupportedRequiredCreateField(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Task",
	})

	rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":    {strconv.FormatInt(rev, 10)},
		"title":             {"Restricted Story Ticket"},
		"connection_id":     {conn.ID},
		"title_template":    {"{{subject}}"},
		"message_template":  {"{{body_preview}}"},
		"param_project_key": {"ZAM"},
		"param_issue_type":  {"Restricted Story"},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("Jira issue type with unsupported required create field status = %d, want 422", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Customer Org") {
		t.Fatalf("422 response must name unsupported create-screen field \"Customer Org\", got %.400q", rec.Body.String())
	}

	drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
	if drAfter.Revision != rev {
		t.Fatalf("rejected save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
	}
}

func TestJiraJSMEditor_NonJiraSaveIgnoresJiraParamsAndPublishRejectsTamperedSlackParams(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	repo := database.ForUser(user.ID)

	slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Alerts Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/SLACK999"),
	})
	teamsConn := seedConnectionDirect(t, database, ks, reg, user.ID, "teams", "Alerts Teams", integration.ConnectionInput{
		URL: config.Secret("https://default.environment.api.powerplatform.com/workflows/2/triggers/manual/paths/invoke?sig=xyz"),
	})
	webhookConn := seedConnectionDirect(t, database, ks, reg, user.ID, "webhook", "Ops Webhook", integration.ConnectionInput{
		URL:      config.Secret("https://hooks.example.com/in/456"),
		AuthMode: "hmac",
	})
	seedIntegrationDraft(t, database, user.ID, "n_int", slackConn.ID, nil)

	for _, tc := range []struct {
		name   string
		connID string
	}{
		{"slack", slackConn.ID},
		{"teams", teamsConn.ID},
		{"webhook", webhookConn.ID},
	} {
		dr, _ := repo.Draft(context.Background())
		saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":                  {strconv.FormatInt(dr.Revision, 10)},
			"title":                           {"Notify " + tc.name},
			"connection_id":                   {tc.connID},
			"title_template":                  {"{{subject}}"},
			"message_template":                {"{{body_preview}}"},
			"param_project_key":               {"ITHELP"},
			"param_service_desk_id":           {"2"},
			"param_request_type_id":           {"1"},
			"param_issue_type":                {"Bug"},
			"jsm_field_val_customfield_10217": {"10185"},
		}, true)
		if saveRec.Code != http.StatusOK {
			t.Fatalf("saving %s node with stray Jira inputs status = %d, want 200", tc.name, saveRec.Code)
		}
		drAfter, _ := repo.Draft(context.Background())
		wf, _ := ir.Parse(drAfter.IRJSON)
		if len(wf.Nodes["n_int"].Integration.Params) != 0 {
			t.Fatalf("%s node must ignore Jira inputs and persist empty params, got %+v", tc.name, wf.Nodes["n_int"].Integration.Params)
		}
	}

	// Tamper stored draft directly with non-empty Slack params and confirm publish rejects it.
	dr, _ := repo.Draft(context.Background())
	tamperedWF, _ := ir.Parse(dr.IRJSON)
	tamperedWF.Nodes["n_int"].Integration.ConnectionID = slackConn.ID
	tamperedWF.Nodes["n_int"].Integration.Params = map[string]string{"project_key": "ITHELP"}
	tamperedBytes, err := ir.Marshal(tamperedWF)
	if err != nil {
		t.Fatalf("marshal tampered IR: %v", err)
	}
	tamperedRev, err := repo.SaveDraft(context.Background(), dr.Revision, tamperedBytes, "tamper slack params")
	if err != nil {
		t.Fatalf("save tampered draft: %v", err)
	}

	pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(tamperedRev, 10)},
	}, true)
	if pubRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /workflow/publish on tampered Slack params status = %d, want 422", pubRec.Code)
	}
	if _, err := repo.ActiveVersion(context.Background()); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("tampered Slack draft must not publish an active version, got err=%v", err)
	}
}

func TestJiraJSMEditor_PublishRejectsTamperedJiraAndJSMDraftParams(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]string
	}{
		{
			name: "mixed_issue_type_and_request_type_id",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"issue_type":      "Task",
			},
		},
		{
			name: "forbidden_space_type_key",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"space_type":      "service_desk",
			},
		},
		{
			name: "malformed_jsm_fields_json",
			params: map[string]string{
				"project_key":     "ITHELP",
				"service_desk_id": "2",
				"request_type_id": "1",
				"jsm_fields":      "{not-valid-json",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockAtlassianServer()
			srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
			user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
			conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
			rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, tc.params)

			pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(rev, 10)},
			}, true)
			if pubRec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("POST /workflow/publish on %s status = %d, want 422", tc.name, pubRec.Code)
			}
			if _, err := database.ForUser(user.ID).ActiveVersion(context.Background()); !errors.Is(err, db.ErrNotFound) {
				t.Fatalf("%s must not publish an active workflow version, got err=%v", tc.name, err)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// 7. Integrations Setup Hint (web/templates/integrations.html)
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_IntegrationsPageShowsClassicJSMScopeGuidance(t *testing.T) {
	srv, database, sessions, _ := newTestServer(t, false)
	_, cookie, _ := seedLoggedInUser(t, database, sessions, false)

	rec := doUIRequest(srv, http.MethodGet, "/integrations", cookie, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /integrations status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, scope := range []string{
		"read:jira-work",
		"write:jira-work",
		"read:servicedesk-request",
		"write:servicedesk-request",
	} {
		if !strings.Contains(body, scope) {
			t.Fatalf("GET /integrations must include classic scope guidance mentioning %q", scope)
		}
	}
}

// -----------------------------------------------------------------------------
// 8. Security & Adversary Regression Tests
// -----------------------------------------------------------------------------

func TestJiraJSMEditor_SwitchingJiraConnectionClearsStaleSpaceAndRequestTypeParams(t *testing.T) {
	setup := func(t *testing.T) (*mockAtlassianServer, *Server, *db.DB, db.User, *http.Cookie, string, db.IntegrationConnection, db.IntegrationConnection, int64) {
		t.Helper()
		mock := newMockAtlassianServer()
		mock.setHostSpaces("site-a.atlassian.net", []mockAtlassianSpace{
			{Key: "ITHELP", Name: "Site A Helpdesk", ProjectTypeKey: "service_desk", ServiceDeskID: "2"},
			{Key: "ZAM", Name: "Site A Jira", ProjectTypeKey: "software"},
		})
		mock.setHostSpaces("site-b.atlassian.net", []mockAtlassianSpace{
			{Key: "BETADESK", Name: "Site B Service Desk", ProjectTypeKey: "service_desk", ServiceDeskID: "55"},
			{Key: "BETAENG", Name: "Site B Engineering", ProjectTypeKey: "software"},
		})
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
		connA := seedJiraConnection(t, database, ks, reg, user.ID, "Site A Jira", "site-a.atlassian.net")
		connB := seedJiraConnection(t, database, ks, reg, user.ID, "Site B Jira", "site-b.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_int", connA.ID, map[string]string{
			"project_key":       "ITHELP",
			"service_desk_id":   "2",
			"request_type_id":   "1",
			"request_type_name": "Get IT help",
		})
		return mock, srv, database, user, cookie, csrfTok, connA, connB, rev
	}

	assertCleanConnBSwitch := func(t *testing.T, mock *mockAtlassianServer, container *html.Node) {
		t.Helper()
		sels := findControlsByName(container, "param_project_key")
		if len(sels) != 1 || sels[0].Data != "select" {
			t.Fatalf("expected <select name=\"param_project_key\"> with Connection B spaces, got %d controls", len(sels))
		}
		optVals := make(map[string]parsedSelectOption)
		for _, opt := range parseSelectOptions(sels[0]) {
			optVals[opt.Value] = opt
		}
		if _, ok := optVals["BETADESK"]; !ok {
			t.Fatalf("missing Connection B space BETADESK in %+v", optVals)
		}
		if _, ok := optVals["BETAENG"]; !ok {
			t.Fatalf("missing Connection B space BETAENG in %+v", optVals)
		}
		if _, stale := optVals["ITHELP"]; stale {
			t.Fatalf("stale Connection A space ITHELP must not appear after switching to Connection B: %+v", optVals)
		}
		if hasControlWithValue(container, "param_project_key", "ITHELP") ||
			hasControlWithValue(container, "param_service_desk_id", "2") ||
			hasControlWithValue(container, "param_request_type_id", "1") {
			t.Fatalf("stale Connection A space/SD/RT params must be cleared when switching to Connection B")
		}
		if len(findControlsByName(container, "jsm_field_val_customfield_10217")) != 0 {
			t.Fatalf("stale Connection A RT 1 field must not render after switching to Connection B")
		}
		if mock.issueTypesCalls.Load() != 0 || mock.requestTypesCalls.Load() != 0 || mock.requestTypeFieldsCalls.Load() != 0 ||
			mock.projectLookupCalls.Load() != 0 || mock.serviceDeskLookupCalls.Load() != 0 {
			t.Fatalf("connection switch queried Connection B with Connection A IDs (issueTypes=%d reqTypes=%d fields=%d projLookup=%d sdLookup=%d)",
				mock.issueTypesCalls.Load(), mock.requestTypesCalls.Load(), mock.requestTypeFieldsCalls.Load(),
				mock.projectLookupCalls.Load(), mock.serviceDeskLookupCalls.Load())
		}
		for _, p := range mock.paths() {
			if strings.Contains(p, "ITHELP") || strings.Contains(p, "/servicedesk/2") || strings.Contains(p, "/requesttype/1") {
				t.Fatalf("connection switch sent Connection A identifier to Connection B via path %q", p)
			}
		}
	}

	t.Run("htmx_editor_fragment", func(t *testing.T) {
		mock, srv, _, _, cookie, _, connA, connB, _ := setup(t)
		path := "/integrations/jira-editor?node_id=n_int" +
			"&jira_loaded_connection_id=" + url.QueryEscape(connA.ID) +
			"&connection_id=" + url.QueryEscape(connB.ID) +
			"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("connection switch GET status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}
		container := assertTargetFittingFragment(t, rec, "n_int")
		assertCleanConnBSwitch(t, mock, container)
	})

	t.Run("nojs_post_refresh", func(t *testing.T) {
		mock, srv, database, user, cookie, csrfTok, connA, connB, rev := setup(t)
		rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":            {strconv.FormatInt(rev, 10)},
			"jira_refresh":              {"1"},
			"title":                     {"Switched Connection"},
			"jira_loaded_connection_id": {connA.ID},
			"connection_id":             {connB.ID},
			"title_template":            {"{{subject}}"},
			"message_template":          {"{{body_preview}}"},
			"param_project_key":         {"ITHELP"},
			"param_service_desk_id":     {"2"},
			"param_request_type_id":     {"1"},
		}, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("no-JS connection switch POST status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}
		card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_int")
		if card == nil {
			t.Fatalf("missing #node-n_int after no-JS connection switch")
		}
		assertCleanConnBSwitch(t, mock, card)
		drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
		if drAfter.Revision != rev {
			t.Fatalf("no-JS connection switch must not save draft: got rev %d, want %d", drAfter.Revision, rev)
		}
	})
}

func TestJiraJSMEditor_SaveFailClosesWhenUnsupportedFlagSetWithEmptyRequestTypeAndMode(t *testing.T) {
	cases := []struct {
		name      string
		setupMock func(*mockAtlassianServer)
	}{
		{
			name:      "healthy_upstream",
			setupMock: func(*mockAtlassianServer) {},
		},
		{
			name: "upstream_500",
			setupMock: func(m *mockAtlassianServer) {
				m.setProjectSearchStatus(http.StatusInternalServerError)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockAtlassianServer()
			tc.setupMock(mock)
			srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
			user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
			conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
			rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
				"project_key": "ZAM",
				"issue_type":  "Task",
			})

			rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
				"draft_revision":               {strconv.FormatInt(rev, 10)},
				"title":                        {"Bypass Attempt"},
				"connection_id":                {conn.ID},
				"title_template":               {"{{subject}}"},
				"message_template":             {"{{body_preview}}"},
				"param_project_key":            {"ZAM"},
				"param_issue_type":             {"Task"},
				"param_request_type_id":        {""},
				"param_mode":                   {""},
				"jsm_has_unsupported_required": {"1"},
			}, true)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s save with jsm_has_unsupported_required=1 and empty RT/mode status = %d, want 422", tc.name, rec.Code)
			}
			drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
			if drAfter.Revision != rev {
				t.Fatalf("%s rejected save must not bump draft revision: got %d, want %d", tc.name, drAfter.Revision, rev)
			}
		})
	}
}

func TestJiraJSMEditor_SaveMatchesJiraIssueTypeCaseInsensitively(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Task",
	})

	rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
		"draft_revision":    {strconv.FormatInt(rev, 10)},
		"title":             {"Lowercase Restricted Story"},
		"connection_id":     {conn.ID},
		"title_template":    {"{{subject}}"},
		"message_template":  {"{{body_preview}}"},
		"param_project_key": {"ZAM"},
		"param_issue_type":  {"restricted story"},
	}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("lowercase issue_type \"restricted story\" status = %d, want 422", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Customer Org") {
		t.Fatalf("422 response must name unsupported create field \"Customer Org\", got %.400q", rec.Body.String())
	}
	if mock.createFieldsCalls.Load() == 0 {
		t.Fatalf("case-insensitive issue_type matching must inspect create fields for matched issue type ID")
	}
	drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
	if drAfter.Revision != rev {
		t.Fatalf("rejected save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
	}
}

func TestJiraJSMEditor_TruncatedTenantResolvesSpaceAndRejectsMismatchedServiceDesk(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.truncateSpaces = true
	mock.setLookupSpace(mockAtlassianSpace{
		Key:            "JSM205",
		Name:           "JSM Desk 205",
		ProjectTypeKey: "service_desk",
		ServiceDeskID:  "205",
	})
	mock.setLookupSpace(mockAtlassianSpace{
		Key:            "JSM206",
		Name:           "JSM Desk 206",
		ProjectTypeKey: "service_desk",
		ServiceDeskID:  "206",
	})

	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Large Tenant Jira", "large-tenant.atlassian.net")
	rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
		"project_key": "ITHELP",
		"issue_type":  "Task",
	})

	t.Run("editor_resolves_truncated_jsm_space_via_lookup", func(t *testing.T) {
		path := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) + "&param_project_key=JSM205"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("truncated space lookup GET status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}
		container := assertTargetFittingFragment(t, rec, "n_int")
		if len(findControlsByName(container, "param_issue_type")) != 0 {
			t.Fatalf("truncated JSM space JSM205 must render JSM Request Type mode, not Jira issue_type")
		}
		if !hasControlWithValue(container, "param_project_key", "JSM205") {
			t.Fatalf("expected param_project_key=JSM205 in truncated editor fragment")
		}
		if !hasControlWithValue(container, "param_service_desk_id", "205") {
			t.Fatalf("expected resolved param_service_desk_id=205 for truncated space JSM205")
		}
		rtSels := findControlsByName(container, "param_request_type_id")
		if len(rtSels) != 1 || rtSels[0].Data != "select" {
			t.Fatalf("expected <select name=\"param_request_type_id\"> for resolved truncated space JSM205")
		}
		foundRT := false
		for _, opt := range parseSelectOptions(rtSels[0]) {
			if opt.Value == "2051" && strings.Contains(opt.Label, "Desk 205 Access") {
				foundRT = true
				break
			}
		}
		if !foundRT {
			t.Fatalf("expected Request Type 2051 (Desk 205 Access) for JSM205, got %+v", parseSelectOptions(rtSels[0]))
		}

		var sawProjLookup, sawSDLookup bool
		for _, p := range mock.paths() {
			if strings.HasSuffix(p, "/rest/api/3/project/JSM205") {
				sawProjLookup = true
			}
			if strings.HasSuffix(p, "/rest/servicedeskapi/servicedesk/JSM205") {
				sawSDLookup = true
			}
		}
		if !sawProjLookup || !sawSDLookup {
			t.Fatalf("expected LookupJiraSpace calls (/project/JSM205=%v, /servicedesk/JSM205=%v), recorded paths=%v",
				sawProjLookup, sawSDLookup, mock.paths())
		}
	})

	t.Run("save_rejects_mismatched_service_desk_id_via_lookup", func(t *testing.T) {
		mock.resetPaths()
		rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":        {strconv.FormatInt(rev, 10)},
			"title":                 {"Mismatched Truncated SD"},
			"connection_id":         {conn.ID},
			"title_template":        {"{{subject}}"},
			"message_template":      {"{{body_preview}}"},
			"param_project_key":     {"JSM205"},
			"param_service_desk_id": {"206"},
			"param_request_type_id": {"2051"},
		}, true)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("mismatched service_desk_id=206 for truncated space JSM205 status = %d, want 422", rec.Code)
		}
		drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
		if drAfter.Revision != rev {
			t.Fatalf("rejected save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
		}
		sawSD206Lookup := false
		for _, p := range mock.paths() {
			if strings.HasSuffix(p, "/rest/servicedeskapi/servicedesk/206") {
				sawSD206Lookup = true
				break
			}
		}
		if !sawSD206Lookup {
			t.Fatalf("expected LookupJSMServiceDesk call to /rest/servicedeskapi/servicedesk/206, recorded paths=%v", mock.paths())
		}

		// Also reject a service_desk_id belonging to an earlier (non-truncated) space.
		recEarly := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":        {strconv.FormatInt(rev, 10)},
			"title":                 {"Mismatched First-200 SD"},
			"connection_id":         {conn.ID},
			"title_template":        {"{{subject}}"},
			"message_template":      {"{{body_preview}}"},
			"param_project_key":     {"JSM205"},
			"param_service_desk_id": {"2"},
			"param_request_type_id": {"30"},
		}, true)
		if recEarly.Code != http.StatusUnprocessableEntity {
			t.Fatalf("mismatched service_desk_id=2 for truncated space JSM205 status = %d, want 422", recEarly.Code)
		}
		drAfterEarly, _ := database.ForUser(user.ID).Draft(context.Background())
		if drAfterEarly.Revision != rev {
			t.Fatalf("rejected save must not bump draft revision: got %d, want %d", drAfterEarly.Revision, rev)
		}
	})

	t.Run("save_accepts_matching_truncated_service_desk_id", func(t *testing.T) {
		rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":        {strconv.FormatInt(rev, 10)},
			"title":                 {"Valid Truncated JSM205"},
			"connection_id":         {conn.ID},
			"title_template":        {"{{subject}}"},
			"message_template":      {"{{body_preview}}"},
			"param_project_key":     {"JSM205"},
			"param_service_desk_id": {"205"},
			"param_request_type_id": {"2051"},
		}, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("valid truncated JSM205 save status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}
		drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
		wf, _ := ir.Parse(drAfter.IRJSON)
		params := wf.Nodes["n_int"].Integration.Params
		if params["project_key"] != "JSM205" || params["service_desk_id"] != "205" ||
			params["request_type_id"] != "2051" || params["request_type_name"] != "Desk 205 Access" {
			t.Fatalf("persisted truncated JSM205 params = %+v", params)
		}
	})
}

func TestJiraJSMEditor_BoardNoJSRefreshEnforcesPickerRateLimit(t *testing.T) {
	mock := newMockAtlassianServer()
	spaces := make([]mockAtlassianSpace, 100)
	for i := range spaces {
		spaces[i] = mockAtlassianSpace{
			Key:            fmt.Sprintf("P%03d", i+1),
			Name:           fmt.Sprintf("Space %03d", i+1),
			ProjectTypeKey: "software",
		}
	}
	mock.setSpaces(spaces)

	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	userA, cookieA, _ := seedNamedUser(t, database, sessions, "board-rl-a", false)
	userB, cookieB, _ := seedNamedUser(t, database, sessions, "board-rl-b", false)
	connA := seedJiraConnection(t, database, ks, reg, userA.ID, "Jira A", "jira-a.atlassian.net")
	connB := seedJiraConnection(t, database, ks, reg, userB.ID, "Jira B", "jira-b.atlassian.net")
	seedIntegrationDraft(t, database, userA.ID, "n_int", connA.ID, map[string]string{"project_key": "P001", "issue_type": "Task"})
	seedIntegrationDraft(t, database, userB.ID, "n_int", connB.ID, map[string]string{"project_key": "P001", "issue_type": "Task"})

	hasRateLimitNotice := func(container *html.Node) bool {
		if container == nil {
			return false
		}
		found := false
		walkHTML(container, func(n *html.Node) {
			if found || n.Type != html.ElementNode {
				return
			}
			role, _ := htmlAttr(n, "role")
			cls, _ := htmlAttr(n, "class")
			lowCls := strings.ToLower(cls)
			if strings.EqualFold(role, "alert") || strings.Contains(lowCls, "error") || strings.Contains(lowCls, "notice") {
				txt := strings.ToLower(nonOptionText(n))
				if strings.Contains(txt, "too many") || strings.Contains(txt, "rate limit") || strings.Contains(txt, "rate-limit") {
					found = true
				}
			}
		})
		return found
	}

	var limitedRec *httptest.ResponseRecorder
	sawOK := false
	for i := 1; i <= 60; i++ {
		pk := fmt.Sprintf("P%03d", i)
		path := "/?edit=n_int&jira_refresh=1&connection_id=" + url.QueryEscape(connA.ID) + "&param_project_key=" + pk
		rec := doUIRequest(srv, http.MethodGet, path, cookieA, "", nil)
		if rec.Code == http.StatusTooManyRequests {
			limitedRec = rec
			break
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d returned unexpected status %d (body=%.200q)", i, rec.Code, rec.Body.String())
		}
		doc := parseHTMLDoc(t, rec.Body.String())
		slot := elementByID(doc, "jira-editor-n_int")
		if slot == nil {
			slot = elementByID(doc, "node-n_int")
		}
		if hasRateLimitNotice(slot) {
			limitedRec = rec
			break
		}
		sawOK = true
	}
	if !sawOK {
		t.Fatalf("expected at least one successful GET /?edit=n_int&jira_refresh=1 before rate limit")
	}
	if limitedRec == nil {
		t.Fatalf("GET /?edit=n_int&jira_refresh=1 burst did not enforce picker rate limit (429 or rate-limit notice) within 60 requests")
	}
	limitedDoc := parseHTMLDoc(t, limitedRec.Body.String())
	noticeRoot := elementByID(limitedDoc, "jira-editor-n_int")
	if noticeRoot == nil {
		noticeRoot = elementByID(limitedDoc, "node-n_int")
	}
	if noticeRoot == nil {
		noticeRoot = limitedDoc
	}
	assertHasErrorNotice(t, noticeRoot, "board jira_refresh rate-limit response")

	// Subsequent burst request for an uncached space must not hit upstream.
	mock.resetCounts()
	blockedPath := "/?edit=n_int&jira_refresh=1&connection_id=" + url.QueryEscape(connA.ID) + "&param_project_key=P099"
	_ = doUIRequest(srv, http.MethodGet, blockedPath, cookieA, "", nil)
	if calls := mock.totalMetadataCalls(); calls != 0 {
		t.Fatalf("rate-limited GET /?edit=n_int&jira_refresh=1 still made %d upstream calls, want 0", calls)
	}

	// User B remains unaffected by User A's burst.
	pathB := "/?edit=n_int&jira_refresh=1&connection_id=" + url.QueryEscape(connB.ID) + "&param_project_key=P001"
	recB := doUIRequest(srv, http.MethodGet, pathB, cookieB, "", nil)
	if recB.Code != http.StatusOK {
		t.Fatalf("User B must not be rate-limited by User A's board refresh burst: got %d", recB.Code)
	}
	cardB := elementByID(parseHTMLDoc(t, recB.Body.String()), "node-n_int")
	if cardB == nil || hasRateLimitNotice(cardB) {
		t.Fatalf("User B received unexpected rate-limit notice after User A's burst")
	}
}

func TestJiraJSMEditor_CacheBypassesStaleEntryOnSameMillisecondConfigOrSecretUpdate(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.setHostSpaces("site-a.atlassian.net", []mockAtlassianSpace{
		{Key: "SITEA", Name: "Site A Space", ProjectTypeKey: "software"},
	})
	mock.setHostSpaces("api.atlassian.com", []mockAtlassianSpace{
		{Key: "SCOPEDNEW", Name: "Scoped Endpoint Space", ProjectTypeKey: "software"},
	})

	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn1 := seedJiraConnection(t, database, ks, reg, user.ID, "Site A Jira", "site-a.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn1.ID)
	first := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "SITEA") {
		t.Fatalf("initial GET status=%d body=%.200q, want 200 with SITEA", first.Code, first.Body.String())
	}
	if got := mock.projectSearchCalls.Load(); got != 1 {
		t.Fatalf("initial /project/search calls = %d, want 1", got)
	}

	// Confirm unmodified conn1 hits the cache before mutating ConfigJSON/SecretsCiphertext at the same UpdatedAt millisecond.
	warmVM := srv.loadJiraEditorVM(context.Background(), jiraEditorInput{
		NodeID: "n1",
		Conn:   conn1,
		UserID: user.ID,
	})
	if warmVM.ErrorNotice != "" || mock.projectSearchCalls.Load() != 1 {
		t.Fatalf("expected cache hit for unchanged conn1: err=%q calls=%d", warmVM.ErrorNotice, mock.projectSearchCalls.Load())
	}

	hasSpace := func(spaces []jiraSpaceOptionVM, key string) bool {
		for _, sp := range spaces {
			if sp.Key == key {
				return true
			}
		}
		return false
	}

	t.Run("config_json_change_same_millisecond", func(t *testing.T) {
		var cfgMap map[string]any
		if err := json.Unmarshal(conn1.ConfigJSON, &cfgMap); err != nil {
			t.Fatalf("unmarshal conn1 ConfigJSON: %v", err)
		}
		cfgMap["api_base_url"] = "https://api.atlassian.com/ex/jira/" + testAtlassianCloudID + "/rest/api/3"
		updatedCfg, err := json.Marshal(cfgMap)
		if err != nil {
			t.Fatalf("marshal updated ConfigJSON: %v", err)
		}

		conn2 := conn1
		conn2.ConfigJSON = updatedCfg
		if conn2.UpdatedAt.UnixMilli() != conn1.UpdatedAt.UnixMilli() {
			t.Fatalf("test setup invariant broken: UpdatedAt millisecond differed")
		}

		vm := srv.loadJiraEditorVM(context.Background(), jiraEditorInput{
			NodeID: "n1",
			Conn:   conn2,
			UserID: user.ID,
		})
		if vm.ErrorNotice != "" || !vm.SpacesLoaded {
			t.Fatalf("same-ms ConfigJSON load failed: err=%q loaded=%v", vm.ErrorNotice, vm.SpacesLoaded)
		}
		if !hasSpace(vm.Spaces, "SCOPEDNEW") || hasSpace(vm.Spaces, "SITEA") {
			t.Fatalf("same-ms ConfigJSON update served stale cached spaces: %+v", vm.Spaces)
		}
		if got := mock.projectSearchCalls.Load(); got != 2 {
			t.Fatalf("/project/search calls after same-ms ConfigJSON update = %d, want 2", got)
		}
	})

	t.Run("secrets_ciphertext_change_same_millisecond", func(t *testing.T) {
		mock.setHostSpaces("site-a.atlassian.net", []mockAtlassianSpace{
			{Key: "ROTATEDTOK", Name: "Rotated Token Space", ProjectTypeKey: "software"},
		})
		newSec, err := json.Marshal(map[string]string{
			"email":     "bot@site-a.atlassian.net",
			"api_token": "ROTATED_SAME_MS_TOKEN",
		})
		if err != nil {
			t.Fatalf("marshal rotated secrets: %v", err)
		}
		rotatedCT, err := ks.Encrypt(newSec, integration.ConnAAD(user.ID, conn1.ID, "jira", "https://site-a.atlassian.net"))
		if err != nil {
			t.Fatalf("encrypt rotated secrets: %v", err)
		}

		conn3 := conn1
		conn3.SecretsCiphertext = rotatedCT
		if conn3.UpdatedAt.UnixMilli() != conn1.UpdatedAt.UnixMilli() {
			t.Fatalf("test setup invariant broken: UpdatedAt millisecond differed")
		}

		vm := srv.loadJiraEditorVM(context.Background(), jiraEditorInput{
			NodeID: "n1",
			Conn:   conn3,
			UserID: user.ID,
		})
		if vm.ErrorNotice != "" || !vm.SpacesLoaded {
			t.Fatalf("same-ms SecretsCiphertext load failed: err=%q loaded=%v", vm.ErrorNotice, vm.SpacesLoaded)
		}
		if !hasSpace(vm.Spaces, "ROTATEDTOK") || hasSpace(vm.Spaces, "SITEA") {
			t.Fatalf("same-ms SecretsCiphertext update served stale cached spaces: %+v", vm.Spaces)
		}
		if got := mock.projectSearchCalls.Load(); got != 3 {
			t.Fatalf("/project/search calls after same-ms SecretsCiphertext update = %d, want 3", got)
		}
	})
}

func TestJiraJSMEditor_AdminKillSwitchEvictsJiraMetaCache(t *testing.T) {
	inspectCache := func(c *jiraMetaCache, userID string) (totalEntries, userEntries, totalBytes, summedBytes int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		totalEntries = len(c.entries)
		totalBytes = c.totalBytes
		for k, e := range c.entries {
			summedBytes += e.sizeBytes
			if k.userID == userID {
				userEntries++
			}
		}
		return totalEntries, userEntries, totalBytes, summedBytes
	}

	t.Run("per_user_kill_switch_evicts_target_user_entries", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		_, adminCookie, adminCSRF := seedNamedUser(t, database, sessions, "ks-admin-u", true)
		userA, cookieA, _ := seedNamedUser(t, database, sessions, "ks-user-a", false)
		userB, cookieB, _ := seedNamedUser(t, database, sessions, "ks-user-b", false)
		connA := seedJiraConnection(t, database, ks, reg, userA.ID, "UserA Jira", "usera.atlassian.net")
		connB := seedJiraConnection(t, database, ks, reg, userB.ID, "UserB Jira", "userb.atlassian.net")

		recA := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(connA.ID), cookieA, "", map[string]string{"HX-Request": "true"})
		recB := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(connB.ID), cookieB, "", map[string]string{"HX-Request": "true"})
		if recA.Code != http.StatusOK || recB.Code != http.StatusOK {
			t.Fatalf("warm-up GET statuses = (%d, %d), want (200, 200)", recA.Code, recB.Code)
		}
		if _, aCount, _, _ := inspectCache(srv.jiraMetaCache, userA.ID); aCount == 0 {
			t.Fatalf("expected cached entries for userA before kill switch")
		}

		ksRec := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, url.Values{
			"user_id": {userA.ID},
		}, false)
		if ksRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /admin/kill-switch (user) status = %d, want 303", ksRec.Code)
		}

		_, aAfter, totBytes, sumBytes := inspectCache(srv.jiraMetaCache, userA.ID)
		if aAfter != 0 {
			t.Fatalf("per-user kill switch left %d cached jiraMetaCache entries for target user, want 0", aAfter)
		}
		if totBytes != sumBytes || totBytes < 0 {
			t.Fatalf("jiraMetaCache totalBytes accounting mismatch after eviction: totalBytes=%d summedBytes=%d", totBytes, sumBytes)
		}

		// Re-loading with the pre-kill connA snapshot must miss cache and re-query upstream.
		callsBefore := mock.projectSearchCalls.Load()
		_ = srv.loadJiraEditorVM(context.Background(), jiraEditorInput{
			NodeID: "n1",
			Conn:   connA,
			UserID: userA.ID,
		})
		if got := mock.projectSearchCalls.Load(); got != callsBefore+1 {
			t.Fatalf("expected cache miss after per-user kill switch eviction: calls=%d, want %d", got, callsBefore+1)
		}
	})

	t.Run("global_kill_switch_evicts_all_entries", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		_, adminCookie, adminCSRF := seedNamedUser(t, database, sessions, "ks-admin-g", true)
		userA, cookieA, _ := seedNamedUser(t, database, sessions, "ks-global-a", false)
		userB, cookieB, _ := seedNamedUser(t, database, sessions, "ks-global-b", false)
		connA := seedJiraConnection(t, database, ks, reg, userA.ID, "UserA Jira", "globala.atlassian.net")
		connB := seedJiraConnection(t, database, ks, reg, userB.ID, "UserB Jira", "globalb.atlassian.net")

		recA := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(connA.ID), cookieA, "", map[string]string{"HX-Request": "true"})
		recB := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n1&connection_id="+url.QueryEscape(connB.ID), cookieB, "", map[string]string{"HX-Request": "true"})
		if recA.Code != http.StatusOK || recB.Code != http.StatusOK {
			t.Fatalf("warm-up GET statuses = (%d, %d), want (200, 200)", recA.Code, recB.Code)
		}
		if totBefore, _, _, _ := inspectCache(srv.jiraMetaCache, userA.ID); totBefore < 2 {
			t.Fatalf("expected >= 2 cached entries before global kill switch, got %d", totBefore)
		}

		ksRec := doUIFormPost(srv, "/admin/kill-switch", adminCookie, adminCSRF, url.Values{
			"confirm_kill": {"1"},
		}, false)
		if ksRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /admin/kill-switch (global) status = %d, want 303", ksRec.Code)
		}

		totAfter, _, totBytes, sumBytes := inspectCache(srv.jiraMetaCache, userA.ID)
		if totAfter != 0 || totBytes != 0 || sumBytes != 0 {
			t.Fatalf("global kill switch must evict all jiraMetaCache entries cleanly: entries=%d totalBytes=%d summedBytes=%d",
				totAfter, totBytes, sumBytes)
		}

		callsBefore := mock.projectSearchCalls.Load()
		_ = srv.loadJiraEditorVM(context.Background(), jiraEditorInput{NodeID: "n1", Conn: connA, UserID: userA.ID})
		_ = srv.loadJiraEditorVM(context.Background(), jiraEditorInput{NodeID: "n1", Conn: connB, UserID: userB.ID})
		if got := mock.projectSearchCalls.Load(); got != callsBefore+2 {
			t.Fatalf("expected cache misses for both users after global kill switch: calls=%d, want %d", got, callsBefore+2)
		}
	})
}

func assertNoLegacyJiraModeNotice(t *testing.T, root *html.Node, label string) {
	t.Helper()
	if strings.Contains(strings.ToLower(nonOptionText(root)), "legacy jira issue mode") {
		t.Fatalf("%s: unexpected legacy Jira mode notice in %q", label, nonOptionText(root))
	}
	walkHTML(root, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" && strings.Contains(strings.ToLower(nodeText(n)), "switch to jsm") {
			t.Fatalf("%s: unexpected Switch to JSM link %q", label, nodeText(n))
		}
	})
}

func assertNoDanglingAriaErrorMessage(t *testing.T, root *html.Node, label string) int {
	t.Helper()
	ids := make(map[string]*html.Node)
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if id, ok := htmlAttr(n, "id"); ok && strings.TrimSpace(id) != "" {
			ids[strings.TrimSpace(id)] = n
		}
	})
	resolved := 0
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		raw, ok := htmlAttr(n, "aria-errormessage")
		if !ok {
			return
		}
		refs := strings.Fields(raw)
		if len(refs) == 0 {
			t.Fatalf("%s: <%s> has empty aria-errormessage attribute", label, n.Data)
		}
		for _, ref := range refs {
			target, exists := ids[ref]
			if !exists {
				name, _ := htmlAttr(n, "name")
				t.Fatalf("%s: <%s name=%q> has dangling aria-errormessage=%q with no matching id=%q in fragment", label, n.Data, name, raw, ref)
			}
			if strings.TrimSpace(nodeText(target)) == "" {
				t.Fatalf("%s: aria-errormessage=%q points to empty element #%s", label, raw, ref)
			}
			resolved++
		}
	})
	return resolved
}

func assertRetryButtonHTMXInclude(t *testing.T, root *html.Node, nodeID, label string) {
	t.Helper()
	var retryBtns []*html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "button" &&
			strings.Contains(strings.ToLower(nodeText(n)), "retry loading jira options") {
			retryBtns = append(retryBtns, n)
		}
	})
	if len(retryBtns) == 0 {
		t.Fatalf("%s: expected Retry loading Jira options button in fragment", label)
	}
	wantIssueSel := "#it-" + nodeID
	wantThreadSel := "#jira-tc-" + nodeID
	for _, btn := range retryBtns {
		hxGet, ok := htmlAttr(btn, "hx-get")
		if !ok || !strings.HasPrefix(hxGet, "/integrations/jira-editor") {
			t.Fatalf("%s: retry button hx-get = %q, want prefix /integrations/jira-editor", label, hxGet)
		}
		if got, _ := htmlAttr(btn, "hx-target"); got != "#jira-editor-"+nodeID {
			t.Fatalf("%s: retry button hx-target = %q, want %q", label, got, "#jira-editor-"+nodeID)
		}
		if got, _ := htmlAttr(btn, "hx-swap"); got != "outerHTML" {
			t.Fatalf("%s: retry button hx-swap = %q, want outerHTML", label, got)
		}
		hxInclude, ok := htmlAttr(btn, "hx-include")
		if !ok || strings.TrimSpace(hxInclude) == "" {
			t.Fatalf("%s: retry button missing hx-include attribute", label)
		}
		lowInclude := strings.ToLower(hxInclude)
		if strings.Contains(lowInclude, "csrf_token") || strings.Contains(lowInclude, "closest form") {
			t.Fatalf("%s: retry button hx-include = %q must never include csrf_token or closest form", label, hxInclude)
		}
		if !strings.Contains(hxInclude, wantIssueSel) {
			t.Fatalf("%s: retry button hx-include = %q must include %q", label, hxInclude, wantIssueSel)
		}
		if !strings.Contains(hxInclude, wantThreadSel) {
			t.Fatalf("%s: retry button hx-include = %q must include %q", label, hxInclude, wantThreadSel)
		}
		if !strings.Contains(hxInclude, "jsm_field_val_") {
			t.Fatalf("%s: retry button hx-include = %q must include jsm_field_val_ inputs", label, hxInclude)
		}
	}
}

func TestJiraJSMEditor_LegacyJSMNodeSwitchToAnotherJSMSpaceNeverSticksJiraMode(t *testing.T) {
	t.Run("board_edit_omits_hidden_param_mode_jira", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
			"project_key": "ITHELP",
			"issue_type":  "Task",
		})

		rec := doUIRequest(srv, http.MethodGet, "/?edit=n_legacy", cookie, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /?edit=n_legacy status = %d, want 200", rec.Code)
		}
		card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_legacy")
		if card == nil {
			t.Fatalf("missing #node-n_legacy")
		}
		for _, ctrl := range findControlsByName(card, "param_mode") {
			if val, _ := htmlAttr(ctrl, "value"); strings.EqualFold(val, "jira") {
				t.Fatalf("GET /?edit=n_legacy must not emit hidden param_mode=jira control")
			}
		}
		if !hasControlWithValue(card, "param_issue_type", "Task") {
			t.Fatalf("legacy Jira node on ITHELP must still render issue_type=Task")
		}
	})

	t.Run("nojs_post_refresh_to_clops_renders_jsm_even_with_tampered_param_mode_jira", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
			"project_key": "ITHELP",
			"issue_type":  "Task",
		})

		rec := doUIFormPost(srv, "/draft/nodes/n_legacy", cookie, csrfTok, url.Values{
			"draft_revision":    {strconv.FormatInt(rev, 10)},
			"jira_refresh":      {"1"},
			"title":             {"Legacy Switched To CLOPS"},
			"connection_id":     {conn.ID},
			"title_template":    {"{{subject}}"},
			"message_template":  {"{{body_preview}}"},
			"param_project_key": {"CLOPS"},
			"param_issue_type":  {"Task"},
			"param_mode":        {"jira"},
		}, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /draft/nodes/n_legacy jira_refresh status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}
		card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_legacy")
		if card == nil {
			t.Fatalf("missing #node-n_legacy after switching to CLOPS")
		}
		if len(findControlsByName(card, "param_issue_type")) != 0 {
			t.Fatalf("switching legacy node to CLOPS must not render param_issue_type")
		}
		rtSels := findControlsByName(card, "param_request_type_id")
		if len(rtSels) != 1 || rtSels[0].Data != "select" {
			t.Fatalf("switching legacy node to CLOPS must render <select name=\"param_request_type_id\">, got %d controls", len(rtSels))
		}
		if !hasControlWithValue(card, "param_service_desk_id", "44") {
			t.Fatalf("expected resolved param_service_desk_id=44 for CLOPS")
		}
		foundSampleIntake := false
		for _, opt := range parseSelectOptions(rtSels[0]) {
			if opt.Value == "100" && strings.Contains(opt.Label, "Sample Intake") {
				foundSampleIntake = true
				break
			}
		}
		if !foundSampleIntake {
			t.Fatalf("expected CLOPS Request Type 100 (Sample Intake), got %+v", parseSelectOptions(rtSels[0]))
		}
		assertNoLegacyJiraModeNotice(t, card, "POST /draft/nodes/n_legacy switch to CLOPS")

		drAfter, _ := database.ForUser(user.ID).Draft(context.Background())
		if drAfter.Revision != rev {
			t.Fatalf("jira_refresh must not save draft: got rev %d, want %d", drAfter.Revision, rev)
		}
	})

	t.Run("htmx_non_legacy_node_ignores_tampered_param_mode_jira_on_jsm_space", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
			"project_key": "ITHELP",
			"issue_type":  "Task",
		})

		path := "/integrations/jira-editor?node_id=n_new&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_mode=jira"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n_new")
		if len(findControlsByName(container, "param_issue_type")) != 0 {
			t.Fatalf("non-legacy node with tampered param_mode=jira on ITHELP must not render param_issue_type")
		}
		rtSels := findControlsByName(container, "param_request_type_id")
		if len(rtSels) != 1 || rtSels[0].Data != "select" {
			t.Fatalf("non-legacy node on ITHELP must render <select name=\"param_request_type_id\">, got %d controls", len(rtSels))
		}
		if !hasControlWithValue(container, "param_service_desk_id", "2") {
			t.Fatalf("expected resolved param_service_desk_id=2 for ITHELP")
		}
		assertNoLegacyJiraModeNotice(t, container, "non-legacy node GET with param_mode=jira")
	})
}

func TestJiraJSMEditor_PublishBlocksMissingOrStaleJSMFieldsAndUnsupportedJiraCreateFields(t *testing.T) {
	staleRT30Fields, err := integration.EncodeJSMFieldPayload(integration.JSMFieldPayload{
		Omit: []string{"description"},
		Fields: []integration.JSMFieldEntry{
			{ID: "customfield_10217", Kind: string(integration.JSMFieldOption), Value: "10185"},
		},
	})
	if err != nil {
		t.Fatalf("EncodeJSMFieldPayload: %v", err)
	}

	cases := []struct {
		name         string
		params       map[string]string
		wantBodyText string
	}{
		{
			name: "jsm_missing_required_customfield_10217",
			params: map[string]string{
				"project_key":       "ITHELP",
				"service_desk_id":   "2",
				"request_type_id":   "1",
				"request_type_name": "Get IT help",
			},
		},
		{
			name: "jsm_stale_customfield_10217_on_rt30",
			params: map[string]string{
				"project_key":       "ITHELP",
				"service_desk_id":   "2",
				"request_type_id":   "30",
				"request_type_name": "Password Reset",
				"jsm_fields":        staleRT30Fields,
			},
		},
		{
			name: "standard_jira_unsupported_create_field_customer_org",
			params: map[string]string{
				"project_key": "ZAM",
				"issue_type":  "Restricted Story",
			},
			wantBodyText: "Customer Org",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockAtlassianServer()
			srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
			user, cookie, csrfTok := seedLoggedInUser(t, database, sessions, false)
			conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
			rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, tc.params)

			pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
				"draft_revision": {strconv.FormatInt(rev, 10)},
			}, true)
			if pubRec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("POST /workflow/publish (%s) status = %d, want 422 (body=%.300q)", tc.name, pubRec.Code, pubRec.Body.String())
			}
			if tc.wantBodyText != "" && !strings.Contains(pubRec.Body.String(), tc.wantBodyText) {
				t.Fatalf("POST /workflow/publish (%s) body must mention %q, got %.400q", tc.name, tc.wantBodyText, pubRec.Body.String())
			}
			if _, err := database.ForUser(user.ID).ActiveVersion(context.Background()); !errors.Is(err, db.ErrNotFound) {
				t.Fatalf("%s must not publish an active version, got err=%v", tc.name, err)
			}
		})
	}
}

func TestJiraJSMEditor_CacheNeverCachesJSMScopeDenied403(t *testing.T) {
	mock := newMockAtlassianServer()
	mock.setServiceDeskStatus(http.StatusForbidden)
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) + "&param_project_key=ITHELP"

	rec1 := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec1.Code != http.StatusOK {
		t.Fatalf("call 1 status = %d, want 200", rec1.Code)
	}
	c1 := assertTargetFittingFragment(t, rec1, "n1")
	if got := mock.serviceDeskCalls.Load(); got != 1 {
		t.Fatalf("call 1 /servicedesk calls = %d, want 1", got)
	}
	txt1 := nodeText(c1)
	if !strings.Contains(txt1, "read:servicedesk-request") || !strings.Contains(txt1, "write:servicedesk-request") {
		t.Fatalf("call 1 must render JSM scope notice, got %q", txt1)
	}
	if hasControlWithValue(c1, "param_service_desk_id", "2") {
		t.Fatalf("call 1 with 403 /servicedesk must not resolve service_desk_id=2")
	}
	for _, ctrl := range findControlsByName(c1, "param_request_type_id") {
		if ctrl.Data == "select" {
			t.Fatalf("call 1 with 403 /servicedesk must not render loaded <select name=\"param_request_type_id\">")
		}
	}

	// Restore /servicedesk to 200 immediately without advancing the cache clock.
	mock.setServiceDeskStatus(0)

	rec2 := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec2.Code != http.StatusOK {
		t.Fatalf("call 2 status = %d, want 200", rec2.Code)
	}
	c2 := assertTargetFittingFragment(t, rec2, "n1")
	if got := mock.serviceDeskCalls.Load(); got != 2 {
		t.Fatalf("call 2 /servicedesk calls = %d, want 2 (403 JSMScopeDenied must never be cached)", got)
	}
	if strings.Contains(nodeText(c2), "read:servicedesk-request") {
		t.Fatalf("call 2 must clear JSM scope notice after /servicedesk returns 200, got %q", nodeText(c2))
	}
	if !hasControlWithValue(c2, "param_service_desk_id", "2") {
		t.Fatalf("call 2 must resolve ITHELP service_desk_id=2")
	}
	rtSels := findControlsByName(c2, "param_request_type_id")
	if len(rtSels) != 1 || rtSels[0].Data != "select" {
		t.Fatalf("call 2 must render <select name=\"param_request_type_id\"> for ITHELP, got %d controls", len(rtSels))
	}
	foundRT1 := false
	for _, opt := range parseSelectOptions(rtSels[0]) {
		if opt.Value == "1" && strings.Contains(opt.Label, "Get IT help") {
			foundRT1 = true
			break
		}
	}
	if !foundRT1 {
		t.Fatalf("call 2 missing ITHELP RT 1 (Get IT help), got %+v", parseSelectOptions(rtSels[0]))
	}

	// A third immediate call reuses the now-healthy cached spaces result.
	rec3 := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
	if rec3.Code != http.StatusOK {
		t.Fatalf("call 3 status = %d, want 200", rec3.Code)
	}
	if got := mock.serviceDeskCalls.Load(); got != 2 {
		t.Fatalf("call 3 /servicedesk calls = %d, want 2 (healthy 200 result should be cached)", got)
	}
}

func TestJiraJSMEditor_AriaErrorMessageIDRefsResolveAndRetryIncludesIssueTypeAndJSMFields(t *testing.T) {
	t.Run("unsupported_jsm_request_type_ittest_rt385", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITTEST&param_service_desk_id=77&param_request_type_id=385"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n1")
		if !strings.Contains(nodeText(container), "CMDB Asset") {
			t.Fatalf("expected unsupported required field notice naming CMDB Asset, got %q", nodeText(container))
		}
		if got := assertNoDanglingAriaErrorMessage(t, container, "unsupported JSM Request Type ITTEST RT 385"); got == 0 {
			t.Fatalf("expected at least one resolved aria-errormessage on unsupported JSM Request Type")
		}
	})

	t.Run("unsupported_jira_issue_type_zam_restricted_story", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_issue_type=" + url.QueryEscape("Restricted Story")
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n1")
		if !strings.Contains(nodeText(container), "Customer Org") {
			t.Fatalf("expected unsupported create field notice naming Customer Org, got %q", nodeText(container))
		}
		if got := assertNoDanglingAriaErrorMessage(t, container, "unsupported Jira Issue Type ZAM Restricted Story"); got == 0 {
			t.Fatalf("expected at least one resolved aria-errormessage on unsupported Jira Issue Type")
		}
	})

	t.Run("malformed_project_key_dotdot_evil", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=" + url.QueryEscape("../evil")
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("malformed param_project_key status = %d, want 200/400/422", rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n1")
		if got := assertNoDanglingAriaErrorMessage(t, container, "malformed param_project_key=../evil"); got == 0 {
			t.Fatalf("expected at least one resolved aria-errormessage on malformed param_project_key")
		}
	})

	t.Run("rate_limited_429_fragment_and_retry_button", func(t *testing.T) {
		mock := newMockAtlassianServer()
		spaces := make([]mockAtlassianSpace, 60)
		for i := range spaces {
			spaces[i] = mockAtlassianSpace{
				Key:            fmt.Sprintf("P%03d", i+1),
				Name:           fmt.Sprintf("Space %03d", i+1),
				ProjectTypeKey: "software",
			}
		}
		mock.setSpaces(spaces)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		var limitedRec *httptest.ResponseRecorder
		for i := 1; i <= 60; i++ {
			path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
				fmt.Sprintf("&param_project_key=P%03d&param_issue_type=Task&jsm_field_val_customfield_10217=10185", i)
			rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
			if rec.Code == http.StatusTooManyRequests {
				limitedRec = rec
				break
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("request %d unexpected status %d (body=%.200q)", i, rec.Code, rec.Body.String())
			}
		}
		if limitedRec == nil {
			t.Fatalf("expected HTTP 429 within 60 requests")
		}
		container := assertTargetFittingFragment(t, limitedRec, "n1")
		assertHasErrorNotice(t, container, "429 rate-limit fragment")
		assertNoDanglingAriaErrorMessage(t, container, "429 rate-limit fragment")
		assertRetryButtonHTMXInclude(t, container, "n1", "429 rate-limit fragment")
	})

	t.Run("upstream_500_fragment_and_retry_button", func(t *testing.T) {
		mock := newMockAtlassianServer()
		mock.setProjectSearchStatus(http.StatusInternalServerError)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedLoggedInUser(t, database, sessions, false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_issue_type=Task&jsm_field_val_customfield_10217=10185"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK && rec.Code != http.StatusBadGateway && rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("upstream 500 status = %d, want 200/502/503", rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n1")
		assertHasErrorNotice(t, container, "upstream 500 fragment")
		assertNoDanglingAriaErrorMessage(t, container, "upstream 500 fragment")
		assertRetryButtonHTMXInclude(t, container, "n1", "upstream 500 fragment")
	})
}

// -----------------------------------------------------------------------------
// 9. Thread Comments Checkbox, Outage Clear & Legacy Service Desk Guard (INV-3, OPUS-11, OPUS-16)
// -----------------------------------------------------------------------------

func isCheckboxChecked(root *html.Node, name string) (found bool, checked bool) {
	for _, n := range findControlsByName(root, name) {
		if n.Data != "input" {
			continue
		}
		typ, _ := htmlAttr(n, "type")
		if strings.EqualFold(typ, "checkbox") {
			_, isChecked := htmlAttr(n, "checked")
			return true, isChecked
		}
	}
	return false, false
}

func isThreadCommentsEnabledInDOM(root *html.Node) bool {
	if found, checked := isCheckboxChecked(root, "param_thread_comments"); found {
		return checked
	}
	return hasHiddenToken(root, "param_thread_comments", "1")
}

func assertHTMXIncludeCoversPresentMarker(t *testing.T, container, ctrl *html.Node, nodeID, label string) {
	t.Helper()
	hxInclude, _ := htmlAttr(ctrl, "hx-include")
	tcEl := elementByID(container, "jira-tc-"+nodeID)
	if tcEl != nil && hasHiddenToken(tcEl, "param_thread_comments_present", "1") && strings.Contains(hxInclude, "#jira-tc-"+nodeID) {
		return
	}
	for _, hidden := range findControlsByName(container, "param_thread_comments_present") {
		if hiddenID, ok := htmlAttr(hidden, "id"); ok && hiddenID != "" && strings.Contains(hxInclude, "#"+hiddenID) {
			return
		}
	}
	if strings.Contains(hxInclude, "param_thread_comments_present") || strings.Contains(hxInclude, "param_thread_comments") {
		return
	}
	t.Fatalf("%s hx-include=%q does not cover hidden param_thread_comments_present input", label, hxInclude)
}

func assertThreadCommentsControlAndCopy(t *testing.T, container *html.Node, nodeID, mode string) {
	t.Helper()
	tcEl := elementByID(container, "jira-tc-"+nodeID)
	if tcEl == nil {
		t.Fatalf("%s mode: missing #jira-tc-%s element inside #jira-editor-%s", mode, nodeID, nodeID)
	}
	foundCB, _ := isCheckboxChecked(container, "param_thread_comments")
	if !foundCB {
		t.Fatalf("%s mode: missing <input type=\"checkbox\" name=\"param_thread_comments\"> inside #jira-editor-%s", mode, nodeID)
	}
	var hasVal1 bool
	for _, c := range findControlsByName(container, "param_thread_comments") {
		if typ, _ := htmlAttr(c, "type"); strings.EqualFold(typ, "checkbox") {
			if val, _ := htmlAttr(c, "value"); val == "1" {
				hasVal1 = true
			}
		}
	}
	if !hasVal1 {
		t.Fatalf("%s mode: param_thread_comments checkbox must have value=\"1\"", mode)
	}
	if !hasHiddenToken(container, "param_thread_comments_present", "1") {
		t.Fatalf("%s mode: missing hidden input param_thread_comments_present=\"1\" inside #jira-editor-%s", mode, nodeID)
	}

	copyText := strings.ToLower(nonOptionText(container))
	if strings.Contains(copyText, "private") {
		t.Fatalf("%s mode: thread_comments copy must not falsely claim comments are private; got %q", mode, nonOptionText(container))
	}
	switch mode {
	case "jsm":
		if !strings.Contains(copyText, "internal") || (!strings.Contains(copyText, "note") && !strings.Contains(copyText, "comment")) {
			t.Fatalf("jsm mode: thread_comments copy must mention internal notes on JSM; got %q", nonOptionText(container))
		}
	case "jira":
		if !strings.Contains(copyText, "comment") || (!strings.Contains(copyText, "standard") && !strings.Contains(copyText, "jira")) {
			t.Fatalf("jira mode: thread_comments copy must mention standard comments on Jira projects; got %q", nonOptionText(container))
		}
		if strings.Contains(copyText, "internal") && !strings.Contains(copyText, "jsm") && !strings.Contains(copyText, "service desk") {
			t.Fatalf("jira mode: copy mentions \"internal\" without scoping it to JSM/service desk; got %q", nonOptionText(container))
		}
	}
}

func TestJiraJSMEditor_ThreadCommentsCheckboxRenderedInBothModesWithHonestCopy(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	user, cookie, _ := seedNamedUser(t, database, sessions, "tc-render", false)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	t.Run("jsm_mode", func(t *testing.T) {
		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET JSM editor status = %d, want 200", rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n1")
		assertThreadCommentsControlAndCopy(t, container, "n1", "jsm")

		if pk := findControlsByName(container, "param_project_key"); len(pk) == 1 {
			assertJiraPickerHTMXAttrs(t, pk[0], "n1", "JSM param_project_key")
			assertHTMXIncludeCoversPresentMarker(t, container, pk[0], "n1", "JSM param_project_key")
		}
		if rt := findControlsByName(container, "param_request_type_id"); len(rt) == 1 {
			assertJiraPickerHTMXAttrs(t, rt[0], "n1", "JSM param_request_type_id")
			assertHTMXIncludeCoversPresentMarker(t, container, rt[0], "n1", "JSM param_request_type_id")
		}
	})

	t.Run("standard_jira_mode", func(t *testing.T) {
		path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_issue_type=Task"
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET Jira editor status = %d, want 200", rec.Code)
		}
		container := assertTargetFittingFragment(t, rec, "n1")
		assertThreadCommentsControlAndCopy(t, container, "n1", "jira")

		if pk := findControlsByName(container, "param_project_key"); len(pk) == 1 {
			assertJiraPickerHTMXAttrs(t, pk[0], "n1", "Jira param_project_key")
			assertHTMXIncludeCoversPresentMarker(t, container, pk[0], "n1", "Jira param_project_key")
		}
		if it := findControlsByName(container, "param_issue_type"); len(it) == 1 {
			assertJiraPickerHTMXAttrs(t, it[0], "n1", "Jira param_issue_type")
			assertHTMXIncludeCoversPresentMarker(t, container, it[0], "n1", "Jira param_issue_type")
		}
	})
}

func TestJiraJSMEditor_ThreadCommentsStatePreservedAcrossHTMXChangesAndRetry(t *testing.T) {
	t.Run("changing_space_preserves_checked_and_unchecked_state", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "tc-htmx-space", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key":     "ITHELP",
			"service_desk_id": "2",
			"request_type_id": "1",
			"thread_comments": "1",
		})

		// Keep checked while switching Space ITHELP -> ZAM.
		onPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_thread_comments_present=1&param_thread_comments=1"
		onRec := doUIRequest(srv, http.MethodGet, onPath, cookie, "", map[string]string{"HX-Request": "true"})
		if onRec.Code != http.StatusOK {
			t.Fatalf("GET space switch (checked) status = %d, want 200", onRec.Code)
		}
		onContainer := assertTargetFittingFragment(t, onRec, "n_int")
		if found, checked := isCheckboxChecked(onContainer, "param_thread_comments"); !found || !checked {
			t.Fatalf("space switch with param_thread_comments=1 must keep checkbox checked (found=%v checked=%v)", found, checked)
		}

		// Explicitly uncheck (present=1 without param_thread_comments) while switching Space -> must NOT revert to saved "1".
		offPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_thread_comments_present=1"
		offRec := doUIRequest(srv, http.MethodGet, offPath, cookie, "", map[string]string{"HX-Request": "true"})
		if offRec.Code != http.StatusOK {
			t.Fatalf("GET space switch (unchecked) status = %d, want 200", offRec.Code)
		}
		offContainer := assertTargetFittingFragment(t, offRec, "n_int")
		if found, checked := isCheckboxChecked(offContainer, "param_thread_comments"); !found || checked {
			t.Fatalf("space switch with param_thread_comments_present=1 and unchecked must stay unchecked (found=%v checked=%v)", found, checked)
		}
	})

	t.Run("changing_request_type_preserves_checked_and_unchecked_state", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "tc-htmx-rt", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key":     "ITHELP",
			"service_desk_id": "2",
			"request_type_id": "1",
			"thread_comments": "1",
		})

		rtOffPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=30&param_mode=jsm&param_thread_comments_present=1"
		rtOffRec := doUIRequest(srv, http.MethodGet, rtOffPath, cookie, "", map[string]string{"HX-Request": "true"})
		if rtOffRec.Code != http.StatusOK {
			t.Fatalf("GET RT switch (unchecked) status = %d, want 200", rtOffRec.Code)
		}
		if found, checked := isCheckboxChecked(assertTargetFittingFragment(t, rtOffRec, "n_int"), "param_thread_comments"); !found || checked {
			t.Fatalf("RT switch with unchecked box must stay unchecked (found=%v checked=%v)", found, checked)
		}

		rtOnPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=30&param_mode=jsm&param_thread_comments_present=1&param_thread_comments=1"
		rtOnRec := doUIRequest(srv, http.MethodGet, rtOnPath, cookie, "", map[string]string{"HX-Request": "true"})
		if rtOnRec.Code != http.StatusOK {
			t.Fatalf("GET RT switch (checked) status = %d, want 200", rtOnRec.Code)
		}
		if found, checked := isCheckboxChecked(assertTargetFittingFragment(t, rtOnRec, "n_int"), "param_thread_comments"); !found || !checked {
			t.Fatalf("RT switch with checked box must stay checked (found=%v checked=%v)", found, checked)
		}
	})

	t.Run("changing_issue_type_preserves_checked_and_unchecked_state", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "tc-htmx-it", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key": "ZAM",
			"issue_type":  "Task",
		})

		itOnPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_issue_type=Bug&param_thread_comments_present=1&param_thread_comments=1"
		itOnRec := doUIRequest(srv, http.MethodGet, itOnPath, cookie, "", map[string]string{"HX-Request": "true"})
		if itOnRec.Code != http.StatusOK {
			t.Fatalf("GET IssueType switch (checked) status = %d, want 200", itOnRec.Code)
		}
		if found, checked := isCheckboxChecked(assertTargetFittingFragment(t, itOnRec, "n_int"), "param_thread_comments"); !found || !checked {
			t.Fatalf("IssueType switch with checked box must keep checkbox checked (found=%v checked=%v)", found, checked)
		}

		itOffPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ZAM&param_issue_type=Bug&param_thread_comments_present=1"
		itOffRec := doUIRequest(srv, http.MethodGet, itOffPath, cookie, "", map[string]string{"HX-Request": "true"})
		if itOffRec.Code != http.StatusOK {
			t.Fatalf("GET IssueType switch (unchecked) status = %d, want 200", itOffRec.Code)
		}
		if found, checked := isCheckboxChecked(assertTargetFittingFragment(t, itOffRec, "n_int"), "param_thread_comments"); !found || checked {
			t.Fatalf("IssueType switch with unchecked box must stay unchecked (found=%v checked=%v)", found, checked)
		}
	})

	t.Run("preserve_submitted_on_429_rate_limit_preserves_checked_and_unchecked", func(t *testing.T) {
		mock := newMockAtlassianServer()
		spaces := make([]mockAtlassianSpace, 60)
		for i := range spaces {
			spaces[i] = mockAtlassianSpace{
				Key:            fmt.Sprintf("P%03d", i+1),
				Name:           fmt.Sprintf("Space %03d", i+1),
				ProjectTypeKey: "software",
			}
		}
		mock.setSpaces(spaces)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "tc-429-preserve", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		var checked429 *httptest.ResponseRecorder
		for i := 1; i <= 60; i++ {
			path := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
				fmt.Sprintf("&param_project_key=P%03d&param_issue_type=Task&param_thread_comments_present=1&param_thread_comments=1", i)
			rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
			if rec.Code == http.StatusTooManyRequests {
				checked429 = rec
				break
			}
		}
		if checked429 == nil {
			t.Fatal("expected HTTP 429 within 60 requests")
		}
		cOn := assertTargetFittingFragment(t, checked429, "n1")
		if !isThreadCommentsEnabledInDOM(cOn) {
			t.Fatalf("429 PreserveSubmitted must preserve param_thread_comments=1; got %.400q", checked429.Body.String())
		}
		if !hasHiddenToken(cOn, "param_thread_comments_present", "1") {
			t.Fatalf("429 PreserveSubmitted must preserve hidden param_thread_comments_present=1")
		}
		assertRetryButtonHTMXInclude(t, cOn, "n1", "429 PreserveSubmitted checked")

		// Next immediate request hits 429 with unchecked checkbox -> must NOT preserve param_thread_comments=1.
		uncheckedPath := "/integrations/jira-editor?node_id=n1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=P001&param_issue_type=Task&param_thread_comments_present=1"
		unchecked429 := doUIRequest(srv, http.MethodGet, uncheckedPath, cookie, "", map[string]string{"HX-Request": "true"})
		if unchecked429.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 on unchecked burst request, got %d", unchecked429.Code)
		}
		cOff := assertTargetFittingFragment(t, unchecked429, "n1")
		if isThreadCommentsEnabledInDOM(cOff) {
			t.Fatalf("429 PreserveSubmitted with unchecked box must NOT emit param_thread_comments=1")
		}
		if !hasHiddenToken(cOff, "param_thread_comments_present", "1") {
			t.Fatalf("429 PreserveSubmitted with unchecked box must preserve hidden param_thread_comments_present=1")
		}
	})

	t.Run("upstream_500_retry_preserves_checked_and_unchecked", func(t *testing.T) {
		mock := newMockAtlassianServer()
		mock.setProjectSearchStatus(http.StatusInternalServerError)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "tc-500-retry", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key":     "ZAM",
			"issue_type":      "Task",
			"thread_comments": "1",
		})

		offRec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n_int&connection_id="+url.QueryEscape(conn.ID)+
			"&param_project_key=ZAM&param_issue_type=Task&param_thread_comments_present=1", cookie, "", map[string]string{"HX-Request": "true"})
		cOff := assertTargetFittingFragment(t, offRec, "n_int")
		if isThreadCommentsEnabledInDOM(cOff) {
			t.Fatal("upstream 500 with unchecked checkbox must preserve unchecked state rather than reverting to saved thread_comments=1")
		}
		assertRetryButtonHTMXInclude(t, cOff, "n_int", "upstream 500 unchecked")

		onRec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?node_id=n_int&connection_id="+url.QueryEscape(conn.ID)+
			"&param_project_key=ZAM&param_issue_type=Task&param_thread_comments_present=1&param_thread_comments=1", cookie, "", map[string]string{"HX-Request": "true"})
		cOn := assertTargetFittingFragment(t, onRec, "n_int")
		if !isThreadCommentsEnabledInDOM(cOn) {
			t.Fatal("upstream 500 with checked checkbox must preserve checked state")
		}
		assertRetryButtonHTMXInclude(t, cOn, "n_int", "upstream 500 checked")
	})
}

func TestJiraJSMEditor_NoJSRefreshPostAndGetPreserveThreadCommentsState(t *testing.T) {
	t.Run("nojs_post_jira_refresh_preserves_checked", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-nojs-post-on", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key": "ZAM",
			"issue_type":  "Task",
		})
		recOn := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":                {strconv.FormatInt(rev, 10)},
			"jira_refresh":                  {"1"},
			"title":                         {"Create Jira ticket"},
			"connection_id":                 {conn.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"ITHELP"},
			"param_request_type_id":         {"1"},
			"param_thread_comments_present": {"1"},
			"param_thread_comments":         {"1"},
		}, false)
		if recOn.Code != http.StatusOK {
			t.Fatalf("POST jira_refresh=1 (checked) status = %d, want 200", recOn.Code)
		}
		assertFullBoardPage(t, recOn.Body.String())
		cardOn := elementByID(parseHTMLDoc(t, recOn.Body.String()), "node-n_int")
		if cardOn == nil {
			t.Fatal("missing #node-n_int")
		}
		if found, checked := isCheckboxChecked(cardOn, "param_thread_comments"); !found || !checked {
			t.Fatalf("POST jira_refresh=1 must preserve checked param_thread_comments (found=%v checked=%v)", found, checked)
		}
		drAfterOn, _ := database.ForUser(user.ID).Draft(context.Background())
		if drAfterOn.Revision != rev {
			t.Fatalf("POST jira_refresh=1 must not save draft: got rev %d, want %d", drAfterOn.Revision, rev)
		}
	})

	t.Run("nojs_post_jira_refresh_preserves_unchecked", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-nojs-post-off", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key":     "ITHELP",
			"service_desk_id": "2",
			"request_type_id": "1",
			"thread_comments": "1",
		})
		recOff := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":                {strconv.FormatInt(rev, 10)},
			"jira_refresh":                  {"1"},
			"title":                         {"Create Jira ticket"},
			"connection_id":                 {conn.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"ITHELP"},
			"param_request_type_id":         {"30"},
			"param_thread_comments_present": {"1"},
		}, false)
		if recOff.Code != http.StatusOK {
			t.Fatalf("POST jira_refresh=1 (unchecked) status = %d, want 200", recOff.Code)
		}
		cardOff := elementByID(parseHTMLDoc(t, recOff.Body.String()), "node-n_int")
		if cardOff == nil {
			t.Fatal("missing #node-n_int")
		}
		if found, checked := isCheckboxChecked(cardOff, "param_thread_comments"); !found || checked {
			t.Fatalf("POST jira_refresh=1 must preserve unchecked param_thread_comments (found=%v checked=%v)", found, checked)
		}
		drAfterOff, _ := database.ForUser(user.ID).Draft(context.Background())
		if drAfterOff.Revision != rev {
			t.Fatalf("POST jira_refresh=1 must not save draft: got rev %d, want %d", drAfterOff.Revision, rev)
		}
	})

	t.Run("nojs_get_jira_refresh_preserves_checked", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "tc-nojs-get-on", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key": "ZAM",
			"issue_type":  "Task",
		})
		pathOn := "/?edit=n_int&jira_refresh=1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_request_type_id=1&param_thread_comments_present=1&param_thread_comments=1"
		recOn := doUIRequest(srv, http.MethodGet, pathOn, cookie, "", nil)
		if recOn.Code != http.StatusOK {
			t.Fatalf("GET jira_refresh=1 (checked) status = %d, want 200", recOn.Code)
		}
		assertFullBoardPage(t, recOn.Body.String())
		cardOn := elementByID(parseHTMLDoc(t, recOn.Body.String()), "node-n_int")
		if found, checked := isCheckboxChecked(cardOn, "param_thread_comments"); !found || !checked {
			t.Fatalf("GET jira_refresh=1 must preserve checked param_thread_comments (found=%v checked=%v)", found, checked)
		}
	})

	t.Run("nojs_get_jira_refresh_preserves_unchecked", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "tc-nojs-get-off", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key":     "ITHELP",
			"service_desk_id": "2",
			"request_type_id": "1",
			"thread_comments": "1",
		})
		pathOff := "/?edit=n_int&jira_refresh=1&connection_id=" + url.QueryEscape(conn.ID) +
			"&param_project_key=ITHELP&param_request_type_id=30&param_thread_comments_present=1"
		recOff := doUIRequest(srv, http.MethodGet, pathOff, cookie, "", nil)
		if recOff.Code != http.StatusOK {
			t.Fatalf("GET jira_refresh=1 (unchecked) status = %d, want 200", recOff.Code)
		}
		cardOff := elementByID(parseHTMLDoc(t, recOff.Body.String()), "node-n_int")
		if found, checked := isCheckboxChecked(cardOff, "param_thread_comments"); !found || checked {
			t.Fatalf("GET jira_refresh=1 must preserve unchecked param_thread_comments (found=%v checked=%v)", found, checked)
		}
	})
}

func TestJiraJSMEditor_SaveThreadCommentsOnJSMFitsMaxParamsAndPersists(t *testing.T) {
	t.Run("jsm_all_5_keys_plus_thread_comments_fits_max_params_6_and_publishes", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		ctx := context.Background()
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-save-jsm", false)
		repo := database.ForUser(user.ID)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

		saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":                  {strconv.FormatInt(rev, 10)},
			"title":                           {"IT Helpdesk Threaded"},
			"connection_id":                   {conn.ID},
			"title_template":                  {"{{subject}}"},
			"message_template":                {"{{body_preview}}"},
			"param_project_key":               {"ITHELP"},
			"param_service_desk_id":           {"2"},
			"param_request_type_id":           {"1"},
			"jsm_rendered_field_ids":          {"customfield_10217"},
			"jsm_field_val_customfield_10217": {"10185"},
			"param_thread_comments_present":   {"1"},
			"param_thread_comments":           {"1"},
		}, true)
		if saveRec.Code != http.StatusOK {
			t.Fatalf("save JSM with thread_comments=1 status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
		}

		dr, err := repo.Draft(ctx)
		if err != nil {
			t.Fatal(err)
		}
		wf, err := ir.Parse(dr.IRJSON)
		if err != nil {
			t.Fatal(err)
		}
		params := wf.Nodes["n_int"].Integration.Params
		if len(params) != 6 || len(params) > ir.MaxIntegrationParams {
			t.Fatalf("expected 6 JSM params fitting within MaxIntegrationParams=%d, got len=%d params=%+v", ir.MaxIntegrationParams, len(params), params)
		}
		if params["project_key"] != "ITHELP" ||
			params["service_desk_id"] != "2" ||
			params["request_type_id"] != "1" ||
			params["request_type_name"] != "Get IT help" ||
			params["jsm_fields"] == "" ||
			params["thread_comments"] != "1" {
			t.Fatalf("unexpected persisted JSM+thread_comments params: %+v", params)
		}

		pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		}, true)
		if pubRec.Code != http.StatusOK {
			t.Fatalf("POST /workflow/publish on JSM+thread_comments status = %d, want 200 (body=%.300q)", pubRec.Code, pubRec.Body.String())
		}
		if _, err := repo.ActiveVersion(ctx); err != nil {
			t.Fatalf("expected active published version, got err=%v", err)
		}

		// Turning thread_comments OFF clears key from Params cleanly.
		offRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":                  {strconv.FormatInt(dr.Revision, 10)},
			"title":                           {"IT Helpdesk Unthreaded"},
			"connection_id":                   {conn.ID},
			"title_template":                  {"{{subject}}"},
			"message_template":                {"{{body_preview}}"},
			"param_project_key":               {"ITHELP"},
			"param_service_desk_id":           {"2"},
			"param_request_type_id":           {"1"},
			"jsm_rendered_field_ids":          {"customfield_10217"},
			"jsm_field_val_customfield_10217": {"10185"},
			"param_thread_comments_present":   {"1"},
		}, true)
		if offRec.Code != http.StatusOK {
			t.Fatalf("turning thread_comments OFF status = %d, want 200", offRec.Code)
		}
		drOff, _ := repo.Draft(ctx)
		wfOff, _ := ir.Parse(drOff.IRJSON)
		if val, exists := wfOff.Nodes["n_int"].Integration.Params["thread_comments"]; exists || val != "" {
			t.Fatalf("turning thread_comments OFF must remove key from Params, got exists=%v val=%q", exists, val)
		}
	})

	t.Run("standard_jira_software_project_persists_thread_comments_and_publishes", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		ctx := context.Background()
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-save-jira", false)
		repo := database.ForUser(user.ID)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

		saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
			"draft_revision":                {strconv.FormatInt(rev, 10)},
			"title":                         {"ZAM Threaded"},
			"connection_id":                 {conn.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"ZAM"},
			"param_issue_type":              {"Task"},
			"param_thread_comments_present": {"1"},
			"param_thread_comments":         {"1"},
		}, true)
		if saveRec.Code != http.StatusOK {
			t.Fatalf("save Standard Jira software project with thread_comments=1 status = %d, want 200 (body=%.300q)", saveRec.Code, saveRec.Body.String())
		}
		dr, _ := repo.Draft(ctx)
		wf, _ := ir.Parse(dr.IRJSON)
		params := wf.Nodes["n_int"].Integration.Params
		if params["project_key"] != "ZAM" || params["issue_type"] != "Task" || params["thread_comments"] != "1" {
			t.Fatalf("unexpected persisted ZAM params: %+v", params)
		}
		pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(dr.Revision, 10)},
		}, true)
		if pubRec.Code != http.StatusOK {
			t.Fatalf("POST /workflow/publish on ZAM+thread_comments status = %d, want 200", pubRec.Code)
		}
	})
}

func TestJiraJSMEditor_TurningOffThreadCommentsDuringOutageClearsParam(t *testing.T) {
	encodedFields, err := integration.EncodeJSMFieldPayload(integration.JSMFieldPayload{
		Fields: []integration.JSMFieldEntry{
			{ID: "customfield_10217", Kind: string(integration.JSMFieldOption), Value: "10185"},
		},
	})
	if err != nil {
		t.Fatalf("EncodeJSMFieldPayload: %v", err)
	}

	cases := []struct {
		name      string
		setupMock func(*mockAtlassianServer)
	}{
		{
			name: "upstream_timeout",
			setupMock: func(m *mockAtlassianServer) {
				m.setUpstreamErr(context.DeadlineExceeded)
			},
		},
		{
			name: "upstream_503",
			setupMock: func(m *mockAtlassianServer) {
				m.setProjectSearchStatus(http.StatusServiceUnavailable)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockAtlassianServer()
			tc.setupMock(mock)
			srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
			ctx := context.Background()
			user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-outage-"+tc.name, false)
			repo := database.ForUser(user.ID)
			conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
			rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
				"project_key":       "ITHELP",
				"service_desk_id":   "2",
				"request_type_id":   "1",
				"request_type_name": "Get IT help",
				"jsm_fields":        encodedFields,
				"thread_comments":   "1",
			})

			rec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, url.Values{
				"draft_revision":                  {strconv.FormatInt(rev, 10)},
				"title":                           {"IT Helpdesk Outage Clear"},
				"connection_id":                   {conn.ID},
				"title_template":                  {"{{subject}}"},
				"message_template":                {"{{body_preview}}"},
				"param_project_key":               {"ITHELP"},
				"param_service_desk_id":           {"2"},
				"param_request_type_id":           {"1"},
				"jsm_rendered_field_ids":          {"customfield_10217"},
				"jsm_field_val_customfield_10217": {"10185"},
				"param_thread_comments_present":   {"1"},
			}, true)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s transient fallback save status = %d, want 200 (body=%.300q)", tc.name, rec.Code, rec.Body.String())
			}

			dr, err := repo.Draft(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wf, err := ir.Parse(dr.IRJSON)
			if err != nil {
				t.Fatal(err)
			}
			params := wf.Nodes["n_int"].Integration.Params
			if val, exists := params["thread_comments"]; exists || val != "" {
				t.Fatalf("%s OPUS-16: turning thread_comments OFF during transient outage must clear thread_comments from Params, got exists=%v val=%q", tc.name, exists, val)
			}
			if params["project_key"] != "ITHELP" || params["service_desk_id"] != "2" ||
				params["request_type_id"] != "1" || params["request_type_name"] != "Get IT help" ||
				params["jsm_fields"] != encodedFields {
				t.Fatalf("%s transient fallback lost existing JSM params: %+v", tc.name, params)
			}
		})
	}
}

func TestJiraJSMEditor_LegacyJiraModeOnServiceDeskRejectsThreadCommentsOnSave(t *testing.T) {
	t.Run("service_desk_project_ITTEST_returns_422_with_inline_error", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		ctx := context.Background()
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-legacy-sd-save", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
			"project_key": "ITTEST",
			"issue_type":  "Task",
		})

		rec := doUIFormPost(srv, "/draft/nodes/n_legacy", cookie, csrfTok, url.Values{
			"draft_revision":                {strconv.FormatInt(rev, 10)},
			"title":                         {"Legacy ITTEST Threaded"},
			"connection_id":                 {conn.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"ITTEST"},
			"param_issue_type":              {"Task"},
			"param_thread_comments_present": {"1"},
			"param_thread_comments":         {"1"},
		}, true)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("saving param_thread_comments=1 on legacy Jira-mode service_desk ITTEST status = %d, want 422 (body=%.300q)", rec.Code, rec.Body.String())
		}

		drAfter, _ := database.ForUser(user.ID).Draft(ctx)
		if drAfter.Revision != rev {
			t.Fatalf("rejected legacy service_desk save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
		}

		card := elementByID(parseHTMLDoc(t, rec.Body.String()), "node-n_legacy")
		if card == nil {
			t.Fatal("missing #node-n_legacy in 422 response")
		}
		errEl := elementByID(card, "err-params-n_legacy")
		if errEl == nil {
			t.Fatalf("expected inline error #err-params-n_legacy on 422 response, got %.400q", rec.Body.String())
		}
		errText := strings.ToLower(nodeText(errEl))
		if !strings.Contains(errText, "jsm") && !strings.Contains(errText, "service desk") && !strings.Contains(errText, "request type") {
			t.Fatalf("inline error #err-params-n_legacy must guide user toward JSM Request Type / service desk mode, got %q", nodeText(errEl))
		}
	})

	t.Run("upstream_500_fails_closed_for_thread_comments_in_jira_mode", func(t *testing.T) {
		mock := newMockAtlassianServer()
		mock.setProjectSearchStatus(http.StatusInternalServerError)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		ctx := context.Background()
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-legacy-500-save", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
			"project_key": "ITTEST",
			"issue_type":  "Task",
		})

		rec := doUIFormPost(srv, "/draft/nodes/n_legacy", cookie, csrfTok, url.Values{
			"draft_revision":                {strconv.FormatInt(rev, 10)},
			"title":                         {"Legacy ITTEST Outage"},
			"connection_id":                 {conn.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"ITTEST"},
			"param_issue_type":              {"Task"},
			"param_thread_comments_present": {"1"},
			"param_thread_comments":         {"1"},
		}, true)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("fail-closed save of param_thread_comments=1 during Jira metadata 500 status = %d, want 422", rec.Code)
		}
		drAfter, _ := database.ForUser(user.ID).Draft(ctx)
		if drAfter.Revision != rev {
			t.Fatalf("fail-closed 422 save must not bump draft revision: got %d, want %d", drAfter.Revision, rev)
		}
	})
}

func TestJiraJSMEditor_PublishRejectsLegacyJiraModeOnServiceDeskWithThreadComments(t *testing.T) {
	t.Run("service_desk_project_ITTEST_returns_422", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		ctx := context.Background()
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-legacy-sd-pub", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
			"project_key":     "ITTEST",
			"issue_type":      "Task",
			"thread_comments": "1",
		})

		pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(rev, 10)},
		}, true)
		if pubRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /workflow/publish on legacy Jira-mode service_desk ITTEST with thread_comments=1 status = %d, want 422 (body=%.300q)", pubRec.Code, pubRec.Body.String())
		}
		if _, err := database.ForUser(user.ID).ActiveVersion(ctx); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("rejected publish must not create an active workflow version, got err=%v", err)
		}
	})
}

func TestJiraJSMEditor_RevertRejectsLegacyJiraModeOnServiceDeskWithThreadComments(t *testing.T) {
	mock := newMockAtlassianServer()
	srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "tc-legacy-sd-revert", false)
	repo := database.ForUser(user.ID)
	conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

	// Seed and publish older version v1 containing legacy Jira-mode on service_desk ITTEST with thread_comments="1".
	rev1 := seedIntegrationDraft(t, database, user.ID, "n_legacy", conn.ID, map[string]string{
		"project_key":     "ITTEST",
		"issue_type":      "Task",
		"thread_comments": "1",
	})
	ver1, err := repo.PublishDraft(ctx, rev1)
	if err != nil {
		t.Fatalf("seed PublishDraft v1: %v", err)
	}

	// Publish clean v2 targeting Standard Jira software project ZAM.
	wf2 := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_clean",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_clean": {
				ID:    "n_clean",
				Type:  ir.TypeIntegration,
				Title: "Clean ZAM Ticket",
				Integration: &ir.Integration{
					ConnectionID:    conn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					Params: map[string]string{
						"project_key": "ZAM",
						"issue_type":  "Task",
					},
				},
			},
		},
	}
	raw2, err := ir.Marshal(wf2)
	if err != nil {
		t.Fatal(err)
	}
	rev2, err := repo.SaveDraft(ctx, rev1, raw2, "clean v2")
	if err != nil {
		t.Fatal(err)
	}
	ver2, err := repo.PublishDraft(ctx, rev2)
	if err != nil {
		t.Fatalf("seed PublishDraft v2: %v", err)
	}

	activeBefore, err := repo.ActiveVersion(ctx)
	if err != nil || activeBefore.ID != ver2.ID {
		t.Fatalf("expected active version v2 (%d), got %+v err=%v", ver2.ID, activeBefore, err)
	}

	revRec := doUIFormPost(srv, "/workflow/revert", cookie, csrfTok, url.Values{
		"version_id": {strconv.FormatInt(ver1.ID, 10)},
	}, true)
	if revRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /workflow/revert to legacy Jira-mode service_desk ITTEST with thread_comments=1 status = %d, want 422 (body=%.300q)", revRec.Code, revRec.Body.String())
	}

	activeAfter, err := repo.ActiveVersion(ctx)
	if err != nil {
		t.Fatalf("load active version after rejected revert: %v", err)
	}
	if activeAfter.ID != ver2.ID {
		t.Fatalf("rejected revert must preserve active version v2 (%d), got %d", ver2.ID, activeAfter.ID)
	}
}

func TestJiraJSMEditor_PublishRejectsSlackIncludeBodyUnderJiraOnlyPolicy(t *testing.T) {
	mock := newMockAtlassianServer()
	jiraOnly := func(providerID string) bool { return providerID == "jira" }
	srv, database, sessions, _, ks, reg, _ := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
	ctx := context.Background()
	user, cookie, csrfTok := seedNamedUser(t, database, sessions, "pub-slack-body-deny", false)
	repo := database.ForUser(user.ID)

	slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Alerts Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/PUBDENY1"),
	})

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID:    "n_and",
				Type:  ir.TypeAnd,
				Title: "Notify & File",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b1", Label: "Notify Slack", NextID: "n_slack"},
					{ID: "b2", Label: "File mail", NextID: "n_act"},
				}},
			},
			"n_slack": {
				ID:    "n_slack",
				Type:  ir.TypeIntegration,
				Title: "Post Slack with disallowed body",
				Integration: &ir.Integration{
					ConnectionID:    slackConn.ID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "{{body_preview}}",
					IncludeBody:     true,
				},
			},
			"n_act": {
				ID:     "n_act",
				Type:   ir.TypeAction,
				Title:  "Keep in Inbox",
				Action: &ir.Action{Placement: ir.PlacementKeepInbox},
			},
		},
	}
	rawIR, err := ir.Marshal(wf)
	if err != nil {
		t.Fatalf("marshal draft: %v", err)
	}
	rev, err := repo.SaveDraft(ctx, 0, rawIR, "seed slack include_body draft")
	if err != nil {
		t.Fatalf("save draft: %v", err)
	}

	pubRec := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
		"draft_revision": {strconv.FormatInt(rev, 10)},
	}, true)
	if pubRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /workflow/publish on Slack node with IncludeBody=true under jira-only AllowsBody status = %d, want 422 (body=%.300q)", pubRec.Code, pubRec.Body.String())
	}
	if _, err := repo.ActiveVersion(ctx); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("rejected publish must not create an active workflow version, got err=%v", err)
	}
}

func TestJiraJSMEditor_SwitchFromJiraToSlackSucceedsWithOOBBodyOptRemovalWhenRateLimited(t *testing.T) {
	mock := newMockAtlassianServer()
	jiraOnly := func(providerID string) bool { return providerID == "jira" }
	srv, database, sessions, _, ks, reg, _ := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
	user, cookie, _ := seedNamedUser(t, database, sessions, "rl-switch-slack", false)

	jiraConn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
	slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Alerts Slack", integration.ConnectionInput{
		URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/RLSLACK1"),
	})
	seedIntegrationDraft(t, database, user.ID, "n_int", jiraConn.ID, map[string]string{
		"project_key": "ZAM",
		"issue_type":  "Task",
	})

	// Exhaust the user's Jira picker rate limit.
	rateLimited := false
	jiraPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(jiraConn.ID) + "&param_project_key=ZAM"
	for i := 0; i < 60; i++ {
		rec := doUIRequest(srv, http.MethodGet, jiraPath, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code == http.StatusTooManyRequests {
			rateLimited = true
			break
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("burst request %d returned unexpected status %d (body=%.200q)", i, rec.Code, rec.Body.String())
		}
	}
	if !rateLimited {
		t.Fatal("failed to exhaust Jira picker rate limit within 60 requests")
	}

	mock.resetCounts()

	// Switching from Jira to Slack while Jira picker rate limit is exhausted must still succeed
	// with 200 and emit the OOB #body-opt-n_int swap removing the include_body checkbox.
	switchPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(slackConn.ID) +
		"&jira_loaded_connection_id=" + url.QueryEscape(jiraConn.ID) +
		"&param_project_key=ZAM&param_issue_type=Task"
	rec := doUIRequest(srv, http.MethodGet, switchPath, cookie, "", map[string]string{"HX-Request": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("switching from Jira to Slack while rate-limited status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
	}
	if calls := mock.totalMetadataCalls(); calls != 0 {
		t.Fatalf("switching to Slack made %d upstream Jira calls, want 0", calls)
	}

	container := assertTargetFittingFragment(t, rec, "n_int")
	for _, forbidden := range []string{"param_project_key", "param_issue_type", "param_request_type_id", "param_service_desk_id"} {
		if ctrls := findControlsByName(container, forbidden); len(ctrls) > 0 {
			t.Fatalf("switching to Slack rendered leftover Jira control %q", forbidden)
		}
	}

	doc := parseHTMLDoc(t, rec.Body.String())
	bodyOpt := elementByID(doc, "body-opt-n_int")
	if bodyOpt == nil {
		t.Fatalf("expected OOB #body-opt-n_int element when switching from Jira to Slack, got %.400q", rec.Body.String())
	}
	if oob, ok := htmlAttr(bodyOpt, "hx-swap-oob"); !ok || oob != "outerHTML" {
		t.Fatalf("#body-opt-n_int hx-swap-oob = (%q, %v), want (\"outerHTML\", true)", oob, ok)
	}
	if ctrls := findControlsByName(bodyOpt, "include_body"); len(ctrls) != 0 {
		t.Fatalf("OOB #body-opt-n_int for Slack must remove include_body checkbox, found %d controls", len(ctrls))
	}
}

type parsedTraceStep struct {
	NodeID      string
	BranchLabel string
	SureWord    string
	Reason      string
}

func extractTraceSteps(t *testing.T, rawHTML string) []parsedTraceStep {
	t.Helper()
	doc := parseHTMLDoc(t, rawHTML)
	var steps []parsedTraceStep
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "li" || !hasHTMLClass(n, "trace-step") {
			return
		}
		nodeID, _ := htmlAttr(n, "data-step-node")
		step := parsedTraceStep{NodeID: nodeID}
		walkHTML(n, func(cur *html.Node) {
			if cur.Type != html.ElementNode {
				return
			}
			switch {
			case hasHTMLClass(cur, "trace-branch"):
				step.BranchLabel = nodeText(cur)
			case hasHTMLClass(cur, "trace-kind"):
				step.SureWord = nodeText(cur)
			case hasHTMLClass(cur, "trace-reason"):
				step.Reason = nodeText(cur)
			}
		})
		steps = append(steps, step)
	})
	return steps
}

type parsedIntegrationPreview struct {
	FullText string
	Title    string
	Message  string
}

func extractParsedIntegrationPreviews(t *testing.T, rawHTML string) []parsedIntegrationPreview {
	t.Helper()
	doc := parseHTMLDoc(t, rawHTML)
	var out []parsedIntegrationPreview
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "section" || !hasHTMLClass(n, "trace-integrations") {
			return
		}
		walkHTML(n, func(li *html.Node) {
			if li.Type != html.ElementNode || li.Data != "li" {
				return
			}
			item := parsedIntegrationPreview{FullText: nodeText(li)}
			for child := li.FirstChild; child != nil; child = child.NextSibling {
				if child.Type != html.ElementNode || child.Data != "div" {
					continue
				}
				var kind string
				walkHTML(child, func(span *html.Node) {
					if kind == "" && span.Type == html.ElementNode && span.Data == "span" && hasHTMLClass(span, "trace-kind") {
						kind = nodeText(span)
					}
				})
				val := strings.TrimSpace(strings.TrimPrefix(nodeText(child), kind))
				switch kind {
				case "Title":
					item.Title = val
				case "Message":
					item.Message = val
				}
			}
			out = append(out, item)
		})
	})
	return out
}

func TestTestbenchCustomDropSimulateLinkedJiraThreadReply(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }

	seedKnownThreadJiraDraft := func(t *testing.T, repo *db.UserRepo, connID string, nodeID ir.NodeID, nodeTitle string, params map[string]string) {
		t.Helper()
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_known",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_known": {
					ID:    "r_known",
					Type:  ir.TypeRule,
					Title: "Known Jira thread",
					Rule: &ir.Rule{
						Field:     ir.FieldKnownThread,
						YesNextID: "",
						NoNextID:  "r_subject",
					},
				},
				"r_subject": {
					ID:    "r_subject",
					Type:  ir.TypeRule,
					Title: "Matches support subject",
					Rule: &ir.Rule{
						Field:     ir.FieldSubjectContains,
						Value:     "VPN",
						YesNextID: "n_and",
						NoNextID:  "n_unthreaded",
					},
				},
				"n_and": {
					ID:    "n_and",
					Type:  ir.TypeAnd,
					Title: "Create Ticket & File",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Create Jira ticket", NextID: nodeID},
						{ID: "b2", Label: "Keep in Inbox", NextID: "n_act"},
					}},
				},
				nodeID: {
					ID:    nodeID,
					Type:  ir.TypeIntegration,
					Title: nodeTitle,
					Integration: &ir.Integration{
						ConnectionID:    connID,
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params:          params,
					},
				},
				"n_act": {
					ID:     "n_act",
					Type:   ir.TypeAction,
					Title:  "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
				"n_unthreaded": {
					ID:    "n_unthreaded",
					Type:  ir.TypeIntegration,
					Title: "Unthreaded Jira Ticket",
					Integration: &ir.Integration{
						ConnectionID:    connID,
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params: map[string]string{
							"project_key": "ALT",
							"issue_type":  "Story",
						},
					},
				},
			},
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatalf("seedKnownThreadJiraDraft workflow invalid: %v", err)
		}
		rawIR, err := ir.Marshal(wf)
		if err != nil {
			t.Fatalf("marshal known_thread jira draft: %v", err)
		}
		if _, err := repo.SaveDraft(context.Background(), 0, rawIR, "seed known_thread jira draft"); err != nil {
			t.Fatalf("save known_thread jira draft: %v", err)
		}
	}

	t.Run("board_custom_form_includes_simulate_thread_reply_checkbox", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, _, _, _ := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
		_, cookie, _ := seedNamedUser(t, database, sessions, "chute-sim-form", false)

		rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}

		doc := parseHTMLDoc(t, rec.Body.String())
		form := elementByID(doc, "custom-form")
		if form == nil {
			t.Fatal("GET / missing #custom-form")
		}
		if !hasHiddenToken(form, "mode", "custom") {
			t.Fatal("#custom-form missing hidden input mode=custom")
		}
		found, checked := isCheckboxChecked(form, "simulate_thread_reply")
		if !found {
			t.Fatalf("#custom-form missing checkbox input name=\"simulate_thread_reply\"")
		}
		if checked {
			t.Fatal("#custom-form checkbox simulate_thread_reply must be unchecked by default")
		}
		var hasValueOne bool
		for _, ctrl := range findControlsByName(form, "simulate_thread_reply") {
			typ, _ := htmlAttr(ctrl, "type")
			val, _ := htmlAttr(ctrl, "value")
			if ctrl.Data == "input" && strings.EqualFold(typ, "checkbox") && val == "1" {
				hasValueOne = true
			}
		}
		if !hasValueOne {
			t.Fatal("#custom-form checkbox simulate_thread_reply must have value=\"1\"")
		}
	})

	t.Run("jsm_threaded_node_simulate_thread_reply", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, rt := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-sim-jsm", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedKnownThreadJiraDraft(t, database.ForUser(user.ID), conn.ID, "n_jsm", "Create JSM Helpdesk Ticket", map[string]string{
			"project_key":       "ITHELP",
			"service_desk_id":   "2",
			"request_type_id":   "1",
			"request_type_name": "Get IT help",
			"thread_comments":   "1",
		})

		const customBody = "Follow-up from customer: VPN gateway is still timing out on port 443."
		rt.reset()

		dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
			"mode":                  {"custom"},
			"from_name":             {"Alice Customer"},
			"from_email":            {"alice@example.com"},
			"subject":               {"Re: VPN gateway outage"},
			"body":                  {customBody},
			"simulate_thread_reply": {"1"},
		}, true)
		if dropRec.Code != http.StatusOK {
			t.Fatalf("POST /test/drop (JSM simulate_thread_reply=1) status = %d, want 200 (body=%.300q)", dropRec.Code, dropRec.Body.String())
		}
		if rt.callCount() != 0 {
			t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
		}

		bodyHTML := dropRec.Body.String()
		steps := extractTraceSteps(t, bodyHTML)
		var sawKnownThreadYes, sawFollowThreadJSM, sawUnthreaded bool
		for _, st := range steps {
			if st.NodeID == "r_known" && st.BranchLabel == "Yes" {
				sawKnownThreadYes = true
			}
			if st.NodeID == "n_jsm" && st.BranchLabel == "Follow thread" {
				sawFollowThreadJSM = true
			}
			if st.NodeID == "n_unthreaded" {
				sawUnthreaded = true
			}
		}
		if !sawKnownThreadYes {
			t.Errorf("expected known_thread rule r_known to match (BranchLabel=\"Yes\") when simulate_thread_reply=1; got steps=%+v", steps)
		}
		if !sawFollowThreadJSM {
			t.Errorf("expected followThread step for threaded JSM node n_jsm (BranchLabel=\"Follow thread\"); got steps=%+v", steps)
		}
		if sawUnthreaded {
			t.Errorf("simulate_thread_reply=1 must not replay non-threaded Jira node n_unthreaded; got steps=%+v", steps)
		}

		previews := extractParsedIntegrationPreviews(t, bodyHTML)
		if len(previews) != 1 {
			t.Fatalf("expected 1 integration preview for threaded JSM node, got %d: %+v", len(previews), previews)
		}
		p := previews[0]
		if !strings.Contains(p.Title, "Internal note on existing Jira issue") {
			t.Errorf("JSM linked-thread reply preview Title must contain %q; got Title=%q (full=%q)", "Internal note on existing Jira issue", p.Title, p.FullText)
		}
		if !strings.Contains(p.Message, "Automated email reply imported by Mailchute") {
			t.Errorf("JSM linked-thread reply preview Message must contain provenance %q; got Message=%q", "Automated email reply imported by Mailchute", p.Message)
		}
		if !strings.Contains(p.Message, customBody) {
			t.Errorf("JSM linked-thread reply preview Message must contain custom email body %q; got Message=%q", customBody, p.Message)
		}
	})

	t.Run("standard_jira_threaded_node_simulate_thread_reply", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, rt := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-sim-jira", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedKnownThreadJiraDraft(t, database.ForUser(user.ID), conn.ID, "n_jira", "Create Standard Jira Task", map[string]string{
			"project_key":     "ZAM",
			"issue_type":      "Task",
			"thread_comments": "1",
		})

		const customBody = "Update from engineering: retry fixed VPN staging deploy 42."
		rt.reset()

		dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
			"mode":                  {"custom"},
			"from_name":             {"Bob Engineer"},
			"from_email":            {"bob@example.com"},
			"subject":               {"Re: VPN build pipeline failure"},
			"body":                  {customBody},
			"simulate_thread_reply": {"1"},
		}, true)
		if dropRec.Code != http.StatusOK {
			t.Fatalf("POST /test/drop (Standard Jira simulate_thread_reply=1) status = %d, want 200 (body=%.300q)", dropRec.Code, dropRec.Body.String())
		}
		if rt.callCount() != 0 {
			t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
		}

		bodyHTML := dropRec.Body.String()
		steps := extractTraceSteps(t, bodyHTML)
		var sawKnownThreadYes, sawFollowThreadJira, sawUnthreaded bool
		for _, st := range steps {
			if st.NodeID == "r_known" && st.BranchLabel == "Yes" {
				sawKnownThreadYes = true
			}
			if st.NodeID == "n_jira" && st.BranchLabel == "Follow thread" {
				sawFollowThreadJira = true
			}
			if st.NodeID == "n_unthreaded" {
				sawUnthreaded = true
			}
		}
		if !sawKnownThreadYes {
			t.Errorf("expected known_thread rule r_known to match (BranchLabel=\"Yes\") when simulate_thread_reply=1; got steps=%+v", steps)
		}
		if !sawFollowThreadJira {
			t.Errorf("expected followThread step for threaded Standard Jira node n_jira (BranchLabel=\"Follow thread\"); got steps=%+v", steps)
		}
		if sawUnthreaded {
			t.Errorf("simulate_thread_reply=1 must not replay non-threaded Jira node n_unthreaded; got steps=%+v", steps)
		}

		previews := extractParsedIntegrationPreviews(t, bodyHTML)
		if len(previews) != 1 {
			t.Fatalf("expected 1 integration preview for threaded Standard Jira node, got %d: %+v", len(previews), previews)
		}
		p := previews[0]
		if !strings.Contains(p.Title, "Comment on existing Jira issue") {
			t.Errorf("Standard Jira linked-thread reply preview Title must contain %q; got Title=%q (full=%q)", "Comment on existing Jira issue", p.Title, p.FullText)
		}
		if strings.Contains(p.Title, "Internal note") {
			t.Errorf("Standard Jira linked-thread reply preview Title must not mention Internal note; got Title=%q", p.Title)
		}
		if !strings.Contains(p.Message, "Automated email reply imported by Mailchute") {
			t.Errorf("Standard Jira linked-thread reply preview Message must contain provenance %q; got Message=%q", "Automated email reply imported by Mailchute", p.Message)
		}
		if !strings.Contains(p.Message, customBody) {
			t.Errorf("Standard Jira linked-thread reply preview Message must contain custom email body %q; got Message=%q", customBody, p.Message)
		}
	})

	t.Run("without_simulate_thread_reply_preserves_normal_issue_create_preview", func(t *testing.T) {
		cases := []struct {
			name      string
			nodeID    ir.NodeID
			nodeTitle string
			params    map[string]string
		}{
			{
				name:      "jsm",
				nodeID:    "n_jsm",
				nodeTitle: "Create JSM Helpdesk Ticket",
				params: map[string]string{
					"project_key":       "ITHELP",
					"service_desk_id":   "2",
					"request_type_id":   "1",
					"request_type_name": "Get IT help",
					"thread_comments":   "1",
				},
			},
			{
				name:      "standard_jira",
				nodeID:    "n_jira",
				nodeTitle: "Create Standard Jira Task",
				params: map[string]string{
					"project_key":     "ZAM",
					"issue_type":      "Task",
					"thread_comments": "1",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mock := newMockAtlassianServer()
				srv, database, sessions, _, ks, reg, rt := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
				user, cookie, csrfTok := seedNamedUser(t, database, sessions, "chute-nosim-"+tc.name, false)
				conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
				seedKnownThreadJiraDraft(t, database.ForUser(user.ID), conn.ID, tc.nodeID, tc.nodeTitle, tc.params)

				const customSubject = "Re: VPN gateway outage"
				const customBody = "Initial report: VPN gateway is timing out on port 443."
				rt.reset()

				dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
					"mode":       {"custom"},
					"from_name":  {"Alice Customer"},
					"from_email": {"alice@example.com"},
					"subject":    {customSubject},
					"body":       {customBody},
				}, true)
				if dropRec.Code != http.StatusOK {
					t.Fatalf("POST /test/drop without simulate_thread_reply status = %d, want 200 (body=%.300q)", dropRec.Code, dropRec.Body.String())
				}
				if rt.callCount() != 0 {
					t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
				}

				bodyHTML := dropRec.Body.String()
				steps := extractTraceSteps(t, bodyHTML)
				var sawKnownThreadNo, sawFollowThread bool
				for _, st := range steps {
					if st.NodeID == "r_known" && st.BranchLabel == "No" {
						sawKnownThreadNo = true
					}
					if st.BranchLabel == "Follow thread" {
						sawFollowThread = true
					}
				}
				if !sawKnownThreadNo {
					t.Fatalf("without simulate_thread_reply, known_thread rule r_known must NOT match (want BranchLabel=\"No\"); got steps=%+v", steps)
				}
				if sawFollowThread {
					t.Fatalf("without simulate_thread_reply, trace must not contain Follow thread step; got steps=%+v", steps)
				}

				previews := extractParsedIntegrationPreviews(t, bodyHTML)
				if len(previews) != 1 {
					t.Fatalf("expected 1 normal issue-create integration preview, got %d: %+v", len(previews), previews)
				}
				p := previews[0]
				if !strings.Contains(p.Title, customSubject) {
					t.Fatalf("normal issue-create preview Title must expand subject %q; got Title=%q", customSubject, p.Title)
				}
				if strings.Contains(p.Title, "Internal note on existing Jira issue") || strings.Contains(p.Title, "Comment on existing Jira issue") {
					t.Fatalf("without simulate_thread_reply, preview Title must not render reply title; got Title=%q", p.Title)
				}
				if strings.Contains(p.Message, "Automated email reply imported by Mailchute") {
					t.Fatalf("without simulate_thread_reply, preview Message must not render reply provenance; got Message=%q", p.Message)
				}
				if !strings.Contains(p.Message, customBody) {
					t.Fatalf("normal issue-create preview Message must include email body %q; got Message=%q", customBody, p.Message)
				}
			})
		}
	})
}

func TestJiraJSMEditor_SavePreservesMoreThan32JSMCheckboxValuesAndSubsequentFields(t *testing.T) {
	buildBigJSMMock := func(t *testing.T) (*mockAtlassianServer, []string) {
		t.Helper()
		mock := newMockAtlassianServer()
		mock.setSpaces([]mockAtlassianSpace{
			{Key: "BIGJSM", Name: "Big Component Desk", ProjectTypeKey: "service_desk", ServiceDeskID: "88"},
		})
		mock.setCustomRequestTypes("88", []map[string]string{
			{"id": "880", "serviceDeskId": "88", "name": "Bulk Component Request", "description": "Select many components"},
		})

		validComponents := make([]map[string]any, 40)
		for i := 0; i < 40; i++ {
			id := fmt.Sprintf("c%d", i+1)
			validComponents[i] = map[string]any{
				"value":    id,
				"label":    fmt.Sprintf("Component %d", i+1),
				"children": []any{},
			}
		}
		fieldsBody, err := json.Marshal(map[string]any{
			"requestTypeFields": []map[string]any{
				{
					"fieldId":       "summary",
					"name":          "Summary",
					"required":      true,
					"visible":       true,
					"validValues":   []any{},
					"defaultValues": []any{},
					"jiraSchema":    map[string]any{"type": "string", "system": "summary"},
				},
				{
					"fieldId":       "description",
					"name":          "Description",
					"required":      false,
					"visible":       true,
					"validValues":   []any{},
					"defaultValues": []any{},
					"jiraSchema":    map[string]any{"type": "string", "system": "description"},
				},
				{
					"fieldId":       "components",
					"name":          "Components",
					"required":      true,
					"visible":       true,
					"validValues":   validComponents,
					"defaultValues": []any{},
					"jiraSchema":    map[string]any{"type": "array", "items": "component", "system": "components"},
				},
				{
					"fieldId":  "customfield_10999",
					"name":     "Priority Tier",
					"required": true,
					"visible":  true,
					"validValues": []map[string]any{
						{"value": "opt1", "label": "Tier One", "children": []any{}},
						{"value": "opt2", "label": "Tier Two", "children": []any{}},
					},
					"defaultValues": []any{},
					"jiraSchema": map[string]any{
						"type":     "option",
						"custom":   "com.atlassian.jira.plugin.system.customfieldtypes:select",
						"customId": 10999,
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("marshal big JSM request type fields: %v", err)
		}
		mock.setCustomRequestTypeFields("88", "880", string(fieldsBody))

		checked35 := make([]string, 35)
		for i := 0; i < 35; i++ {
			checked35[i] = fmt.Sprintf("c%d", i+1)
		}
		return mock, checked35
	}

	t.Run("save_preserves_35_checkbox_values_and_subsequent_required_option", func(t *testing.T) {
		mock, checked35 := buildBigJSMMock(t)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "sr01-save-35", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev := seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

		vals := url.Values{
			"draft_revision":                  {strconv.FormatInt(rev, 10)},
			"title":                           {"Bulk Component Request"},
			"connection_id":                   {conn.ID},
			"title_template":                  {"{{subject}}"},
			"message_template":                {"{{body_preview}}"},
			"param_project_key":               {"BIGJSM"},
			"param_service_desk_id":           {"88"},
			"param_request_type_id":           {"880"},
			"param_mode":                      {"jsm"},
			"jsm_rendered_field_ids":          {"components,customfield_10999"},
			"jsm_field_val_components":        checked35,
			"jsm_field_val_customfield_10999": {"opt1"},
		}
		saveRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie, csrfTok, vals, true)
		if saveRec.Code != http.StatusOK && saveRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /draft/nodes/n_int with 35 components + customfield_10999 status = %d, want 200/303 (body=%.400q)", saveRec.Code, saveRec.Body.String())
		}

		dr, err := database.ForUser(user.ID).Draft(context.Background())
		if err != nil {
			t.Fatalf("load draft after save: %v", err)
		}
		wf, err := ir.Parse(dr.IRJSON)
		if err != nil {
			t.Fatalf("parse draft IR: %v", err)
		}
		payload, err := integration.ParseJSMFieldPayload(wf.Nodes["n_int"].Integration.Params["jsm_fields"])
		if err != nil {
			t.Fatalf("ParseJSMFieldPayload: %v (raw=%q)", err, wf.Nodes["n_int"].Integration.Params["jsm_fields"])
		}
		byID := make(map[string]integration.JSMFieldEntry, len(payload.Fields))
		for _, f := range payload.Fields {
			byID[f.ID] = f
		}
		compEntry, ok := byID["components"]
		if !ok {
			t.Fatalf("persisted jsm_fields missing components entry: %+v", payload.Fields)
		}
		if compEntry.Kind != string(integration.JSMFieldArrayID) {
			t.Fatalf("components Kind = %q, want %q", compEntry.Kind, integration.JSMFieldArrayID)
		}
		if len(compEntry.Values) != 35 {
			t.Fatalf("persisted components values len = %d, want 35 (values=%v)", len(compEntry.Values), compEntry.Values)
		}
		for i, want := range checked35 {
			if compEntry.Values[i] != want {
				t.Fatalf("persisted components[%d] = %q, want %q", i, compEntry.Values[i], want)
			}
		}
		optEntry, ok := byID["customfield_10999"]
		if !ok {
			t.Fatalf("persisted jsm_fields missing subsequent field customfield_10999: %+v", payload.Fields)
		}
		if optEntry.Kind != string(integration.JSMFieldOption) || optEntry.Value != "opt1" {
			t.Fatalf("persisted customfield_10999 = %+v, want Kind=%q Value=%q", optEntry, integration.JSMFieldOption, "opt1")
		}
	})

	t.Run("get_jira_editor_refresh_preserves_35_checkbox_values_and_subsequent_option", func(t *testing.T) {
		mock, checked35 := buildBigJSMMock(t)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "sr01-get-35", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, nil)

		q := url.Values{
			"node_id":                         {"n_int"},
			"connection_id":                   {conn.ID},
			"param_project_key":               {"BIGJSM"},
			"param_service_desk_id":           {"88"},
			"param_request_type_id":           {"880"},
			"param_mode":                      {"jsm"},
			"jsm_field_val_components":        checked35,
			"jsm_field_val_customfield_10999": {"opt1"},
		}
		rec := doUIRequest(srv, http.MethodGet, "/integrations/jira-editor?"+q.Encode(), cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /integrations/jira-editor with 35 components + customfield_10999 status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}

		container := assertTargetFittingFragment(t, rec, "n_int")
		compCtrls := findControlsByName(container, "jsm_field_val_components")
		if len(compCtrls) != 40 {
			t.Fatalf("expected 40 components checkboxes, got %d", len(compCtrls))
		}
		wantChecked := make(map[string]bool, len(checked35))
		for _, v := range checked35 {
			wantChecked[v] = true
		}
		checkedCount := 0
		for _, c := range compCtrls {
			val, _ := htmlAttr(c, "value")
			_, isChecked := htmlAttr(c, "checked")
			if wantChecked[val] && !isChecked {
				t.Errorf("GET /integrations/jira-editor dropped checked state for component %q", val)
			}
			if !wantChecked[val] && isChecked {
				t.Errorf("GET /integrations/jira-editor unexpectedly checked component %q", val)
			}
			if isChecked {
				checkedCount++
			}
		}
		if checkedCount != 35 {
			t.Fatalf("GET /integrations/jira-editor preserved %d checked components, want 35", checkedCount)
		}

		optCtrls := findControlsByName(container, "jsm_field_val_customfield_10999")
		if len(optCtrls) != 1 || optCtrls[0].Data != "select" {
			t.Fatalf("expected <select name=\"jsm_field_val_customfield_10999\">, got %d controls", len(optCtrls))
		}
		var opt1Selected, opt2Selected bool
		for _, opt := range parseSelectOptions(optCtrls[0]) {
			if opt.Value == "opt1" {
				opt1Selected = opt.Selected
			}
			if opt.Value == "opt2" {
				opt2Selected = opt.Selected
			}
		}
		if !opt1Selected || opt2Selected {
			t.Fatalf("GET /integrations/jira-editor customfield_10999 selection = (opt1=%v, opt2=%v), want (true, false)", opt1Selected, opt2Selected)
		}
	})
}

func TestJiraJSMEditor_PublishAndRevertOutageAndRollbackSafety(t *testing.T) {
	t.Run("publish_allows_standard_jira_thread_comments_when_jira_metadata_unavailable", func(t *testing.T) {
		ctx := context.Background()

		// Outage (HTTP 503): publishing a standard Jira node with thread_comments=1 must succeed.
		mockOutage := newMockAtlassianServer()
		mockOutage.setProjectSearchStatus(http.StatusServiceUnavailable)
		mockOutage.setServiceDeskStatus(http.StatusServiceUnavailable)
		srvOutage, dbOutage, sessOutage, _, ksOutage, regOutage, _ := newTestServerWithIntegration(t, false, false, mockOutage.transport())
		userOutage, cookieOutage, csrfOutage := seedNamedUser(t, dbOutage, sessOutage, "sr05-pub-503", false)
		connOutage := seedJiraConnection(t, dbOutage, ksOutage, regOutage, userOutage.ID, "Nucleix Jira", "nucleix.atlassian.net")
		revOutage := seedIntegrationDraft(t, dbOutage, userOutage.ID, "n_ops", connOutage.ID, map[string]string{
			"project_key":     "OPS",
			"issue_type":      "Task",
			"thread_comments": "1",
		})

		pubRec := doUIFormPost(srvOutage, "/workflow/publish", cookieOutage, csrfOutage, url.Values{
			"draft_revision": {strconv.FormatInt(revOutage, 10)},
		}, true)
		if pubRec.Code != http.StatusOK && pubRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /workflow/publish during Jira metadata 503 status = %d, want 200/303 (body=%.400q)", pubRec.Code, pubRec.Body.String())
		}
		ver, err := dbOutage.ForUser(userOutage.ID).ActiveVersion(ctx)
		if err != nil {
			t.Fatalf("expected active workflow version after publish during 503 outage, got err=%v", err)
		}
		if ver.VersionNum != 1 {
			t.Fatalf("active version num = %d, want 1", ver.VersionNum)
		}

		// Confirmed service_desk (HTTP 200): legacy Jira mode with thread_comments=1 must still return 422.
		mockSD := newMockAtlassianServer()
		srvSD, dbSD, sessSD, _, ksSD, regSD, _ := newTestServerWithIntegration(t, false, false, mockSD.transport())
		userSD, cookieSD, csrfSD := seedNamedUser(t, dbSD, sessSD, "sr05-pub-sd", false)
		connSD := seedJiraConnection(t, dbSD, ksSD, regSD, userSD.ID, "Nucleix Jira", "nucleix.atlassian.net")
		revSD := seedIntegrationDraft(t, dbSD, userSD.ID, "n_sd", connSD.ID, map[string]string{
			"project_key":     "ITTEST",
			"issue_type":      "Task",
			"thread_comments": "1",
		})

		pubRecSD := doUIFormPost(srvSD, "/workflow/publish", cookieSD, csrfSD, url.Values{
			"draft_revision": {strconv.FormatInt(revSD, 10)},
		}, true)
		if pubRecSD.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /workflow/publish on confirmed service_desk ITTEST with thread_comments=1 status = %d, want 422 (body=%.300q)", pubRecSD.Code, pubRecSD.Body.String())
		}
		if _, err := dbSD.ForUser(userSD.ID).ActiveVersion(ctx); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("rejected service_desk publish must not activate a version, got err=%v", err)
		}
	})

	t.Run("revert_allows_previous_version_despite_disallowed_include_body_or_jira_outage", func(t *testing.T) {
		ctx := context.Background()
		mock := newMockAtlassianServer()
		mock.setSpaces([]mockAtlassianSpace{
			{Key: "OPS", Name: "Operations", ProjectTypeKey: "software"},
			{Key: "ITTEST", Name: "IT Test Desk", ProjectTypeKey: "service_desk", ServiceDeskID: "77"},
		})

		var allowJiraBody atomic.Bool
		allowJiraBody.Store(true)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithBodyPolicy(
			t,
			false,
			func(providerID string) bool { return providerID == "jira" && allowJiraBody.Load() },
			mock.transport(),
		)

		var clockMu sync.Mutex
		now := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)
		srv.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		user, cookie, csrfTok := seedNamedUser(t, database, sessions, "sr05-revert-rollback", false)
		repo := database.ForUser(user.ID)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

		// Save and publish v1 with IncludeBody=true and thread_comments=1 while AllowsBody("jira")==true.
		wf1 := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID:    "n_and",
					Type:  ir.TypeAnd,
					Title: "Notify & File",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Create Jira ticket", NextID: "n_ops"},
						{ID: "b2", Label: "File mail", NextID: "n_act"},
					}},
				},
				"n_ops": {
					ID:    "n_ops",
					Type:  ir.TypeIntegration,
					Title: "OPS Ticket v1",
					Integration: &ir.Integration{
						ConnectionID:    conn.ID,
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body}}",
						IncludeBody:     true,
						Params: map[string]string{
							"project_key":     "OPS",
							"issue_type":      "Task",
							"thread_comments": "1",
						},
					},
				},
				"n_act": {
					ID:     "n_act",
					Type:   ir.TypeAction,
					Title:  "Keep in Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
		raw1, err := ir.Marshal(wf1)
		if err != nil {
			t.Fatal(err)
		}
		rev1, err := repo.SaveDraft(ctx, 0, raw1, "seed v1")
		if err != nil {
			t.Fatal(err)
		}
		pub1 := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(rev1, 10)},
		}, true)
		if pub1.Code != http.StatusOK && pub1.Code != http.StatusSeeOther {
			t.Fatalf("publish v1 status = %d, want 200/303 (body=%.300q)", pub1.Code, pub1.Body.String())
		}
		ver1, err := repo.ActiveVersion(ctx)
		if err != nil {
			t.Fatalf("load active v1: %v", err)
		}

		// Save and publish v2 without IncludeBody or thread_comments.
		wf2 := wf1.Clone()
		wf2.Nodes["n_ops"].Title = "OPS Ticket v2"
		wf2.Nodes["n_ops"].Integration.IncludeBody = false
		wf2.Nodes["n_ops"].Integration.MessageTemplate = "{{body_preview}}"
		wf2.Nodes["n_ops"].Integration.Params = map[string]string{
			"project_key": "OPS",
			"issue_type":  "Task",
		}
		raw2, err := ir.Marshal(wf2)
		if err != nil {
			t.Fatal(err)
		}
		rev2, err := repo.SaveDraft(ctx, rev1, raw2, "seed v2")
		if err != nil {
			t.Fatal(err)
		}
		pub2 := doUIFormPost(srv, "/workflow/publish", cookie, csrfTok, url.Values{
			"draft_revision": {strconv.FormatInt(rev2, 10)},
		}, true)
		if pub2.Code != http.StatusOK && pub2.Code != http.StatusSeeOther {
			t.Fatalf("publish v2 status = %d, want 200/303 (body=%.300q)", pub2.Code, pub2.Body.String())
		}
		ver2, err := repo.ActiveVersion(ctx)
		if err != nil || ver2.ID == ver1.ID {
			t.Fatalf("expected active v2 != v1 (%d), got %+v err=%v", ver1.ID, ver2, err)
		}

		// Flip AllowsBody("jira") to false, expire Jira metadata cache, and simulate Jira 503 outage.
		allowJiraBody.Store(false)
		advance(2 * time.Minute)
		mock.setProjectSearchStatus(http.StatusServiceUnavailable)
		mock.setServiceDeskStatus(http.StatusServiceUnavailable)

		revRec := doUIFormPost(srv, "/workflow/revert", cookie, csrfTok, url.Values{
			"version_id": {strconv.FormatInt(ver1.ID, 10)},
		}, true)
		if revRec.Code != http.StatusOK && revRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /workflow/revert to v1 under disallowed IncludeBody + Jira 503 status = %d, want 200/303 (body=%.400q)", revRec.Code, revRec.Body.String())
		}
		activeAfter, err := repo.ActiveVersion(ctx)
		if err != nil {
			t.Fatalf("load active version after revert: %v", err)
		}
		if activeAfter.ID != ver1.ID {
			t.Fatalf("revert active version ID = %d, want v1 (%d)", activeAfter.ID, ver1.ID)
		}
	})

	t.Run("save_allows_unchanged_standard_jira_thread_comments_during_outage_but_blocks_new_enable", func(t *testing.T) {
		ctx := context.Background()
		mock := newMockAtlassianServer()
		mock.setProjectSearchStatus(http.StatusServiceUnavailable)
		mock.setServiceDeskStatus(http.StatusServiceUnavailable)
		srv, database, sessions, _, ks, reg, _ := newTestServerWithIntegration(t, false, false, mock.transport())

		// 1. Existing draft with project_key=OPS, thread_comments=1: unrelated title edit during 503 outage succeeds.
		user1, cookie1, csrf1 := seedNamedUser(t, database, sessions, "sr05-save-unchanged", false)
		conn1 := seedJiraConnection(t, database, ks, reg, user1.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev1 := seedIntegrationDraft(t, database, user1.ID, "n_int", conn1.ID, map[string]string{
			"project_key":     "OPS",
			"issue_type":      "Task",
			"thread_comments": "1",
		})

		editRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie1, csrf1, url.Values{
			"draft_revision":                {strconv.FormatInt(rev1, 10)},
			"title":                         {"Renamed OPS Ticket"},
			"connection_id":                 {conn1.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"OPS"},
			"param_issue_type":              {"Task"},
			"param_thread_comments_present": {"1"},
			"param_thread_comments":         {"1"},
		}, true)
		if editRec.Code != http.StatusOK && editRec.Code != http.StatusSeeOther {
			t.Fatalf("editing unrelated title on unchanged OPS+thread_comments=1 during 503 outage status = %d, want 200/303 (body=%.400q)", editRec.Code, editRec.Body.String())
		}
		dr1, err := database.ForUser(user1.ID).Draft(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if dr1.Revision != rev1+1 {
			t.Fatalf("draft revision after unchanged save = %d, want %d", dr1.Revision, rev1+1)
		}
		wf1, err := ir.Parse(dr1.IRJSON)
		if err != nil {
			t.Fatal(err)
		}
		if wf1.Nodes["n_int"].Title != "Renamed OPS Ticket" ||
			wf1.Nodes["n_int"].Integration.Params["project_key"] != "OPS" ||
			wf1.Nodes["n_int"].Integration.Params["thread_comments"] != "1" {
			t.Fatalf("unexpected persisted node after unchanged title edit: title=%q params=%+v", wf1.Nodes["n_int"].Title, wf1.Nodes["n_int"].Integration.Params)
		}

		// 2. Changing project_key from OPS to NEW with thread_comments=1 during 503 outage must return 422.
		chgRec := doUIFormPost(srv, "/draft/nodes/n_int", cookie1, csrf1, url.Values{
			"draft_revision":                {strconv.FormatInt(dr1.Revision, 10)},
			"title":                         {"Moved to NEW Project"},
			"connection_id":                 {conn1.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"NEW"},
			"param_issue_type":              {"Task"},
			"param_thread_comments_present": {"1"},
			"param_thread_comments":         {"1"},
		}, true)
		if chgRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("changing project_key OPS->NEW with thread_comments=1 during 503 outage status = %d, want 422 (body=%.300q)", chgRec.Code, chgRec.Body.String())
		}
		dr1After, _ := database.ForUser(user1.ID).Draft(ctx)
		if dr1After.Revision != dr1.Revision {
			t.Fatalf("rejected project_key change during 503 must not bump revision: got %d, want %d", dr1After.Revision, dr1.Revision)
		}

		// 3. Enabling thread_comments=1 for the first time on OPS during 503 outage must return 422.
		user2, cookie2, csrf2 := seedNamedUser(t, database, sessions, "sr05-save-new-enable", false)
		conn2 := seedJiraConnection(t, database, ks, reg, user2.ID, "Nucleix Jira", "nucleix.atlassian.net")
		rev2 := seedIntegrationDraft(t, database, user2.ID, "n_first", conn2.ID, map[string]string{
			"project_key": "OPS",
			"issue_type":  "Task",
		})

		enRec := doUIFormPost(srv, "/draft/nodes/n_first", cookie2, csrf2, url.Values{
			"draft_revision":                {strconv.FormatInt(rev2, 10)},
			"title":                         {"First Enable OPS Threaded"},
			"connection_id":                 {conn2.ID},
			"title_template":                {"{{subject}}"},
			"message_template":              {"{{body_preview}}"},
			"param_project_key":             {"OPS"},
			"param_issue_type":              {"Task"},
			"param_thread_comments_present": {"1"},
			"param_thread_comments":         {"1"},
		}, true)
		if enRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("enabling thread_comments=1 for first time during 503 outage status = %d, want 422 (body=%.300q)", enRec.Code, enRec.Body.String())
		}
		dr2After, _ := database.ForUser(user2.ID).Draft(ctx)
		if dr2After.Revision != rev2 {
			t.Fatalf("rejected first-time thread_comments enable during 503 must not bump revision: got %d, want %d", dr2After.Revision, rev2)
		}
	})
}

func TestJiraJSMEditor_SwitchBetweenTwoJiraConnectionsPreservesUncheckedIncludeBody(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }

	t.Run("jira_to_jira_preserves_unchecked_include_body", func(t *testing.T) {
		mock := newMockAtlassianServer()
		mock.setHostSpaces("site-a.atlassian.net", []mockAtlassianSpace{
			{Key: "ZAM", Name: "Site A Jira", ProjectTypeKey: "software"},
		})
		mock.setHostSpaces("site-b.atlassian.net", []mockAtlassianSpace{
			{Key: "BETAENG", Name: "Site B Jira", ProjectTypeKey: "software"},
		})
		srv, database, sessions, _, ks, reg, _ := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "f5-jira-to-jira", false)
		connA := seedJiraConnection(t, database, ks, reg, user.ID, "Site A Jira", "site-a.atlassian.net")
		connB := seedJiraConnection(t, database, ks, reg, user.ID, "Site B Jira", "site-b.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", connA.ID, map[string]string{
			"project_key": "ZAM",
			"issue_type":  "Task",
		})

		// Sanity-check the seeded draft explicitly has IncludeBody=false on Jira connection A.
		dr, err := database.ForUser(user.ID).Draft(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wf, err := ir.Parse(dr.IRJSON)
		if err != nil {
			t.Fatal(err)
		}
		if wf.Nodes["n_int"].Integration.IncludeBody {
			t.Fatal("test setup precondition failed: expected saved node on connA to have IncludeBody=false")
		}

		path := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(connB.ID)
		rec := doUIRequest(srv, http.MethodGet, path, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%.300q)", path, rec.Code, rec.Body.String())
		}

		doc := parseHTMLDoc(t, rec.Body.String())
		bodyOpt := elementByID(doc, "body-opt-n_int")
		if bodyOpt == nil {
			t.Fatalf("expected OOB #body-opt-n_int element when switching Jira A -> Jira B, got %.400q", rec.Body.String())
		}
		if oob, ok := htmlAttr(bodyOpt, "hx-swap-oob"); !ok || oob != "outerHTML" {
			t.Fatalf("#body-opt-n_int hx-swap-oob = (%q, %v), want (\"outerHTML\", true)", oob, ok)
		}
		found, checked := isCheckboxChecked(bodyOpt, "include_body")
		if !found {
			t.Fatalf("OOB #body-opt-n_int must include checkbox name=\"include_body\", got %.400q", rec.Body.String())
		}
		if checked {
			t.Fatalf("switching Jira A (IncludeBody=false) -> Jira B must preserve unchecked include_body checkbox, got checked")
		}
	})

	t.Run("slack_to_jira_when_rate_limited_still_emits_oob_body_opt", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithBodyPolicy(t, false, jiraOnly, mock.transport())
		user, cookie, _ := seedNamedUser(t, database, sessions, "f5-rl-slack-to-jira", false)
		slackConn := seedConnectionDirect(t, database, ks, reg, user.ID, "slack", "Alerts Slack", integration.ConnectionInput{
			URL: config.Secret("https://hooks.slack.com/triggers/T1/B1/RL2JIRA1"),
		})
		jiraConn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", slackConn.ID, nil)

		// Exhaust the user's Jira picker rate limit.
		rateLimited := false
		burstPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(jiraConn.ID) + "&param_project_key=ZAM"
		for i := 0; i < 60; i++ {
			rec := doUIRequest(srv, http.MethodGet, burstPath, cookie, "", map[string]string{"HX-Request": "true"})
			if rec.Code == http.StatusTooManyRequests {
				rateLimited = true
				break
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("burst request %d returned unexpected status %d (body=%.200q)", i, rec.Code, rec.Body.String())
			}
		}
		if !rateLimited {
			t.Fatal("failed to exhaust Jira picker rate limit within 60 requests")
		}

		// Switching Slack -> Jira while rate-limited returns 429 AND still emits OOB #body-opt-n_int.
		switchPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(jiraConn.ID)
		rec := doUIRequest(srv, http.MethodGet, switchPath, cookie, "", map[string]string{"HX-Request": "true"})
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("switching Slack -> Jira while rate-limited status = %d, want 429 (body=%.300q)", rec.Code, rec.Body.String())
		}
		container := assertTargetFittingFragment(t, rec, "n_int")
		assertHasErrorNotice(t, container, "rate-limited Slack -> Jira switch")

		doc := parseHTMLDoc(t, rec.Body.String())
		bodyOpt := elementByID(doc, "body-opt-n_int")
		if bodyOpt == nil {
			t.Fatalf("rate-limited 429 Slack -> Jira switch must still emit OOB #body-opt-n_int, got %.400q", rec.Body.String())
		}
		if oob, ok := htmlAttr(bodyOpt, "hx-swap-oob"); !ok || oob != "outerHTML" {
			t.Fatalf("#body-opt-n_int hx-swap-oob = (%q, %v), want (\"outerHTML\", true)", oob, ok)
		}
		found, checked := isCheckboxChecked(bodyOpt, "include_body")
		if !found || !checked {
			t.Fatalf("rate-limited 429 Slack -> Jira OOB #body-opt-n_int include_body = (found=%v, checked=%v), want (true, true)", found, checked)
		}
	})
}

func newTestServerWithDisableThreadComments(
	t *testing.T,
	allowsBody func(providerID string) bool,
	rt *stubIntegrationTransport,
	disableThreadComments bool,
) (*Server, *db.DB, *auth.SessionManager, *stubGraph, *integration.Keystore, *integration.Registry, *stubIntegrationTransport) {
	t.Helper()
	baseSrv, database, sessions, sg, ks, reg, rt := newTestServerWithBodyPolicy(t, false, allowsBody, rt)
	srv, err := NewServer(Config{
		DB:                    database,
		Sessions:              sessions,
		Coach:                 baseSrv.coach,
		Decider:               baseSrv.decider,
		StormLimiter:          baseSrv.stormLimiter,
		Executor:              baseSrv.executor,
		WebhookHandler:        baseSrv.webhooks,
		Keystore:              ks,
		IntegrationClient:     baseSrv.integrationClient,
		IntegrationRegistry:   reg,
		AllowsBody:            allowsBody,
		DisableThreadComments: disableThreadComments,
		OktaOrigin:            "https://idp.example.com",
		HooksHost:             "mailchute-hooks.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, database, sessions, sg, ks, reg, rt
}

func TestJiraJSMEditor_DisableThreadCommentsSurfacedInEditorAndTestChute(t *testing.T) {
	jiraOnly := func(providerID string) bool { return providerID == "jira" }

	assertThreadCommentsDisabledInEditor := func(t *testing.T, container *html.Node, nodeID, label string) {
		t.Helper()
		tcEl := elementByID(container, "jira-tc-"+nodeID)
		if tcEl == nil {
			t.Fatalf("%s: missing #jira-tc-%s checkbox inside #jira-editor-%s", label, nodeID, nodeID)
		}
		if tcEl.Data != "input" {
			t.Fatalf("%s: #jira-tc-%s tag = <%s>, want <input>", label, nodeID, tcEl.Data)
		}
		if typ, _ := htmlAttr(tcEl, "type"); !strings.EqualFold(typ, "checkbox") {
			t.Fatalf("%s: #jira-tc-%s type = %q, want checkbox", label, nodeID, typ)
		}
		if _, disabled := htmlAttr(tcEl, "disabled"); !disabled {
			t.Fatalf("%s: #jira-tc-%s checkbox must have disabled attribute when DisableThreadComments=true", label, nodeID)
		}
		txt := nonOptionText(container)
		low := strings.ToLower(txt)
		if !strings.Contains(low, "disabled") || (!strings.Contains(low, "integration_thread_comments") && !strings.Contains(low, "globally")) {
			t.Fatalf("%s: expected global disabled notice (INTEGRATION_THREAD_COMMENTS=false / disabled globally) inside #jira-editor-%s, got %q", label, nodeID, txt)
		}
	}

	t.Run("jira_editor_and_board_edit_surface_disabled_notice_and_disable_checkbox", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, ks, reg, _ := newTestServerWithDisableThreadComments(t, jiraOnly, mock.transport(), true)
		user, cookie, _ := seedNamedUser(t, database, sessions, "sr06-editor-disabled", false)
		conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")
		seedIntegrationDraft(t, database, user.ID, "n_int", conn.ID, map[string]string{
			"project_key":     "ZAM",
			"issue_type":      "Task",
			"thread_comments": "1",
		})

		// Initial board edit GET /?edit=n_int
		boardRec := doUIRequest(srv, http.MethodGet, "/?edit=n_int", cookie, "", nil)
		if boardRec.Code != http.StatusOK {
			t.Fatalf("GET /?edit=n_int status = %d, want 200 (body=%.300q)", boardRec.Code, boardRec.Body.String())
		}
		boardDoc := parseHTMLDoc(t, boardRec.Body.String())
		card := elementByID(boardDoc, "node-n_int")
		if card == nil {
			t.Fatal("GET /?edit=n_int missing #node-n_int")
		}
		boardSlot := elementByID(card, "jira-editor-n_int")
		if boardSlot == nil {
			t.Fatal("GET /?edit=n_int missing #jira-editor-n_int")
		}
		assertThreadCommentsDisabledInEditor(t, boardSlot, "n_int", "GET /?edit=n_int")

		// HTMX fragment GET /integrations/jira-editor (standard Jira mode)
		jiraFragPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) + "&param_project_key=ZAM&param_issue_type=Task"
		jiraRec := doUIRequest(srv, http.MethodGet, jiraFragPath, cookie, "", map[string]string{"HX-Request": "true"})
		if jiraRec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%.300q)", jiraFragPath, jiraRec.Code, jiraRec.Body.String())
		}
		jiraSlot := assertTargetFittingFragment(t, jiraRec, "n_int")
		assertThreadCommentsDisabledInEditor(t, jiraSlot, "n_int", "GET /integrations/jira-editor (standard Jira)")

		// HTMX fragment GET /integrations/jira-editor (JSM mode)
		jsmFragPath := "/integrations/jira-editor?node_id=n_int&connection_id=" + url.QueryEscape(conn.ID) + "&param_project_key=ITHELP&param_service_desk_id=2&param_request_type_id=1&param_mode=jsm"
		jsmRec := doUIRequest(srv, http.MethodGet, jsmFragPath, cookie, "", map[string]string{"HX-Request": "true"})
		if jsmRec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%.300q)", jsmFragPath, jsmRec.Code, jsmRec.Body.String())
		}
		jsmSlot := assertTargetFittingFragment(t, jsmRec, "n_int")
		assertThreadCommentsDisabledInEditor(t, jsmSlot, "n_int", "GET /integrations/jira-editor (JSM)")
	})

	t.Run("board_custom_form_disables_or_hides_simulate_thread_reply_with_note", func(t *testing.T) {
		mock := newMockAtlassianServer()
		srv, database, sessions, _, _, _, _ := newTestServerWithDisableThreadComments(t, jiraOnly, mock.transport(), true)
		_, cookie, _ := seedNamedUser(t, database, sessions, "sr06-chute-form", false)

		rec := doUIRequest(srv, http.MethodGet, "/", cookie, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200 (body=%.300q)", rec.Code, rec.Body.String())
		}
		doc := parseHTMLDoc(t, rec.Body.String())
		form := elementByID(doc, "custom-form")
		if form == nil {
			t.Fatal("GET / missing #custom-form")
		}
		for _, ctrl := range findControlsByName(form, "simulate_thread_reply") {
			if _, disabled := htmlAttr(ctrl, "disabled"); !disabled {
				t.Fatalf("#custom-form simulate_thread_reply control must be disabled or hidden when DisableThreadComments=true")
			}
		}
		formText := nonOptionText(form)
		low := strings.ToLower(formText)
		if !strings.Contains(low, "disabled") || (!strings.Contains(low, "thread") && !strings.Contains(low, "integration_thread_comments") && !strings.Contains(low, "globally")) {
			t.Fatalf("#custom-form must explain that thread comments / reply simulation are disabled when DisableThreadComments=true, got %q", formText)
		}
	})

	t.Run("test_drop_ignores_simulate_thread_reply_when_disabled", func(t *testing.T) {
		cases := []struct {
			name      string
			nodeID    ir.NodeID
			nodeTitle string
			params    map[string]string
		}{
			{
				name:      "jsm",
				nodeID:    "n_jsm",
				nodeTitle: "Create JSM Helpdesk Ticket",
				params: map[string]string{
					"project_key":       "ITHELP",
					"service_desk_id":   "2",
					"request_type_id":   "1",
					"request_type_name": "Get IT help",
					"thread_comments":   "1",
				},
			},
			{
				name:      "standard_jira",
				nodeID:    "n_jira",
				nodeTitle: "Create Standard Jira Task",
				params: map[string]string{
					"project_key":     "ZAM",
					"issue_type":      "Task",
					"thread_comments": "1",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mock := newMockAtlassianServer()
				srv, database, sessions, _, ks, reg, rt := newTestServerWithDisableThreadComments(t, jiraOnly, mock.transport(), true)
				user, cookie, csrfTok := seedNamedUser(t, database, sessions, "sr06-drop-"+tc.name, false)
				conn := seedJiraConnection(t, database, ks, reg, user.ID, "Nucleix Jira", "nucleix.atlassian.net")

				wf := &ir.Workflow{
					IRVersion: ir.Version,
					RootID:    "r_known",
					Nodes: map[ir.NodeID]*ir.Node{
						"r_known": {
							ID:    "r_known",
							Type:  ir.TypeRule,
							Title: "Known Jira thread",
							Rule: &ir.Rule{
								Field:     ir.FieldKnownThread,
								YesNextID: "",
								NoNextID:  "r_subject",
							},
						},
						"r_subject": {
							ID:    "r_subject",
							Type:  ir.TypeRule,
							Title: "Matches support subject",
							Rule: &ir.Rule{
								Field:     ir.FieldSubjectContains,
								Value:     "VPN",
								YesNextID: "n_and",
								NoNextID:  "",
							},
						},
						"n_and": {
							ID:    "n_and",
							Type:  ir.TypeAnd,
							Title: "Create Ticket & File",
							And: &ir.And{Branches: []ir.AndBranch{
								{ID: "b1", Label: "Create Jira ticket", NextID: tc.nodeID},
								{ID: "b2", Label: "Keep in Inbox", NextID: "n_act"},
							}},
						},
						tc.nodeID: {
							ID:    tc.nodeID,
							Type:  ir.TypeIntegration,
							Title: tc.nodeTitle,
							Integration: &ir.Integration{
								ConnectionID:    conn.ID,
								TitleTemplate:   "{{subject}}",
								MessageTemplate: "{{body_preview}}",
								IncludeBody:     true,
								Params:          tc.params,
							},
						},
						"n_act": {
							ID:     "n_act",
							Type:   ir.TypeAction,
							Title:  "Keep in Inbox",
							Action: &ir.Action{Placement: ir.PlacementKeepInbox},
						},
					},
				}
				if err := ir.Validate(wf); err != nil {
					t.Fatalf("workflow invalid: %v", err)
				}
				rawIR, err := ir.Marshal(wf)
				if err != nil {
					t.Fatalf("marshal draft: %v", err)
				}
				if _, err := database.ForUser(user.ID).SaveDraft(context.Background(), 0, rawIR, "seed sr06 draft"); err != nil {
					t.Fatalf("save draft: %v", err)
				}

				const customSubject = "Re: VPN gateway outage"
				const customBody = "Follow-up from customer while thread comments are globally disabled."
				rt.reset()

				dropRec := doUIFormPost(srv, "/test/drop", cookie, csrfTok, url.Values{
					"mode":                  {"custom"},
					"from_name":             {"Alice Customer"},
					"from_email":            {"alice@example.com"},
					"subject":               {customSubject},
					"body":                  {customBody},
					"simulate_thread_reply": {"1"},
				}, true)
				if dropRec.Code != http.StatusOK {
					t.Fatalf("POST /test/drop status = %d, want 200 (body=%.300q)", dropRec.Code, dropRec.Body.String())
				}
				if rt.callCount() != 0 {
					t.Fatalf("test drop must make 0 outbound HTTP calls, got %d", rt.callCount())
				}

				bodyHTML := dropRec.Body.String()
				steps := extractTraceSteps(t, bodyHTML)
				var sawKnownThreadYes, sawKnownThreadNo, sawFollowThread bool
				for _, st := range steps {
					if st.NodeID == "r_known" && st.BranchLabel == "Yes" {
						sawKnownThreadYes = true
					}
					if st.NodeID == "r_known" && st.BranchLabel == "No" {
						sawKnownThreadNo = true
					}
					if st.BranchLabel == "Follow thread" {
						sawFollowThread = true
					}
				}
				if sawKnownThreadYes || !sawKnownThreadNo {
					t.Fatalf("DisableThreadComments=true must NOT trigger known_thread on simulate_thread_reply=1; got steps=%+v", steps)
				}
				if sawFollowThread {
					t.Fatalf("DisableThreadComments=true must NOT emit Follow thread step; got steps=%+v", steps)
				}

				previews := extractParsedIntegrationPreviews(t, bodyHTML)
				if len(previews) != 1 {
					t.Fatalf("expected 1 normal issue-create integration preview, got %d: %+v", len(previews), previews)
				}
				p := previews[0]
				if strings.Contains(p.Title, "Internal note on existing Jira issue") || strings.Contains(p.Title, "Comment on existing Jira issue") {
					t.Fatalf("DisableThreadComments=true must NOT render comment preview Title; got Title=%q", p.Title)
				}
				if !strings.Contains(p.Title, customSubject) {
					t.Fatalf("expected normal issue-create preview Title containing %q; got Title=%q", customSubject, p.Title)
				}
				if strings.Contains(p.Message, "Automated email reply imported by Mailchute") {
					t.Fatalf("DisableThreadComments=true must NOT render comment reply provenance; got Message=%q", p.Message)
				}
			})
		}
	})
}
