package mailrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/ir"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func newCaptureLogger() (*slog.Logger, *syncLogBuffer) {
	buf := &syncLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, buf
}

func parseJSONLogRecords(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not valid JSON (%v): %q", err, line)
		}
		records = append(records, rec)
	}
	return records
}

func findLoopGuardSkipRecords(records []map[string]any) []map[string]any {
	var out []map[string]any
	for _, rec := range records {
		_, hasUser := rec["user_id"]
		_, hasMsg := rec["msg_id"]
		_, hasNode := rec["node_id"]
		_, hasConn := rec["connection_id"]
		_, hasReason := rec["reason"]
		if hasUser && hasMsg && hasNode && hasConn && hasReason {
			out = append(out, rec)
		}
	}
	return out
}

func jiraConnInput(name string) db.CreateConnectionInput {
	return db.CreateConnectionInput{
		Provider:          "jira",
		Name:              name,
		ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
		SecretsCiphertext: []byte("enc-jira"),
	}
}

func slackConnInput(name string) db.CreateConnectionInput {
	return db.CreateConnectionInput{
		Provider:          "slack",
		Name:              name,
		ConfigJSON:        []byte(`{"origin":"https://hooks.slack.com"}`),
		SecretsCiphertext: []byte("enc-slack"),
	}
}

func teamsConnInput(name string) db.CreateConnectionInput {
	return db.CreateConnectionInput{
		Provider:          "teams",
		Name:              name,
		ConfigJSON:        []byte(`{"origin":"https://org.environment.api.powerplatform.com"}`),
		SecretsCiphertext: []byte("enc-teams"),
	}
}

func webhookConnInput(name string) db.CreateConnectionInput {
	return db.CreateConnectionInput{
		Provider:          "webhook",
		Name:              name,
		ConfigJSON:        []byte(`{"origin":"https://hooks.example.com","auth_mode":"hmac"}`),
		SecretsCiphertext: []byte("enc-webhook"),
	}
}

func recipient(addr string) *graph.Recipient {
	return &graph.Recipient{EmailAddress: graph.EmailAddress{Address: addr}}
}

func newLoopGuardMsg(id string, from, sender *graph.Recipient, headers ...graph.InternetMessageHeader) graph.MessageSummary {
	return graph.MessageSummary{
		ID:                     id,
		ParentFolderID:         "fld-inbox",
		InternetMessageID:      "<" + id + "@example.com>",
		ConversationID:         "conv-" + id,
		Subject:                "Subject " + id,
		From:                   from,
		Sender:                 sender,
		BodyPreview:            "Preview " + id,
		ReceivedDateTime:       time.Now().UTC().Add(time.Minute),
		InternetMessageHeaders: headers,
	}
}

func singleIntegrationWorkflow(connID string, nodeID ir.NodeID, params map[string]string, includeBody bool) *ir.Workflow {
	return &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "n_and",
		Nodes: map[ir.NodeID]*ir.Node{
			"n_and": {
				ID: "n_and", Type: ir.TypeAnd, Title: "Keep and integrate",
				And: &ir.And{Branches: []ir.AndBranch{
					{ID: "b_keep", Label: "Keep", NextID: "n_keep"},
					{ID: "b_int", Label: "Integrate", NextID: nodeID},
				}},
			},
			"n_keep": {
				ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
				Action: &ir.Action{Placement: ir.PlacementKeepInbox},
			},
			nodeID: {
				ID: nodeID, Type: ir.TypeIntegration, Title: "Jira Node",
				Integration: &ir.Integration{
					ConnectionID:    connID,
					TitleTemplate:   "{{subject}}",
					MessageTemplate: "From {{from}}",
					IncludeBody:     includeBody,
					Params:          params,
				},
			},
		},
	}
}

func TestDeltaSelectFingerprintPinnedForLoopGuard(t *testing.T) {
	t.Parallel()

	const wantFingerprint = "928b88fb6f3e6eef"
	if got := graph.DeltaSelectFingerprint(); got != wantFingerprint {
		t.Fatalf("graph.DeltaSelectFingerprint() = %q, want %q", got, wantFingerprint)
	}
}

func TestIsAtlassianNotificationMatchesXJiraFingerprintHeader(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		msg  graph.MessageSummary
	}{
		{
			name: "canonical_header_non_atlassian_sender",
			msg: graph.MessageSummary{
				From: recipient("alerts@vendor.example"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "X-JIRA-FingerPrint", Value: "a1b2c3d4e5"},
				},
			},
		},
		{
			name: "lowercase_header_nil_from_and_sender",
			msg: graph.MessageSummary{
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "x-jira-fingerprint", Value: "fp-lowercase"},
				},
			},
		},
		{
			name: "mixed_case_header_padded_value",
			msg: graph.MessageSummary{
				From: recipient("noreply@custom-helpdesk.example"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "X-Jira-Fingerprint", Value: "  fp-padded-123  "},
				},
			},
		},
		{
			name: "blank_first_header_non_empty_second",
			msg: graph.MessageSummary{
				From: recipient("noreply@custom.example"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "X-JIRA-FingerPrint", Value: "   "},
					{Name: "x-jira-fingerprint", Value: "valid-fp"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := graph.IsAtlassianNotification(tc.msg)
			if !ok {
				t.Fatalf("IsAtlassianNotification() = (%q, false), want (non-empty, true)", reason)
			}
			if strings.TrimSpace(reason) == "" {
				t.Fatalf("IsAtlassianNotification() returned empty reason with ok=true")
			}
		})
	}
}

func TestIsAtlassianNotificationMatchesAutoSubmittedFromAtlassianDomain(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		msg  graph.MessageSummary
	}{
		{
			name: "auto_generated_subdomain",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_replied_mail_subdomain",
			msg: graph.MessageSummary{
				From: recipient("no-reply@mail.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-replied"},
				},
			},
		},
		{
			name: "uppercase_value_and_exact_root_domain",
			msg: graph.MessageSummary{
				From: recipient("JIRA@ATLASSIAN.NET"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "auto-submitted", Value: "AUTO-GENERATED"},
				},
			},
		},
		{
			name: "padded_value_nested_subdomain",
			msg: graph.MessageSummary{
				From: recipient("bot@us.mail.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "  auto-generated  "},
				},
			},
		},
		{
			name: "rfc3834_parameterized_value",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated; owner=jira"},
				},
			},
		},
		{
			name: "multiple_auto_submitted_headers_one_non_no",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "no"},
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := graph.IsAtlassianNotification(tc.msg)
			if !ok {
				t.Fatalf("IsAtlassianNotification() = (%q, false), want (non-empty, true)", reason)
			}
			if strings.TrimSpace(reason) == "" {
				t.Fatalf("IsAtlassianNotification() returned empty reason with ok=true")
			}
		})
	}
}

func TestIsAtlassianNotificationMatchesAutoSubmittedSenderAtlassianDomain(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		msg  graph.MessageSummary
	}{
		{
			name: "external_from_with_atlassian_subdomain_sender",
			msg: graph.MessageSummary{
				From:   recipient("helpdesk@custom-company.example"),
				Sender: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "nil_from_with_atlassian_root_domain_sender",
			msg: graph.MessageSummary{
				Sender: recipient("notifications@atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-replied"},
				},
			},
		},
		{
			name: "external_from_with_uppercase_atlassian_sender",
			msg: graph.MessageSummary{
				From:   recipient("user@vendor.example"),
				Sender: recipient("NO-REPLY@MAIL.ATLASSIAN.NET"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "auto-submitted", Value: "AUTO-GENERATED"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := graph.IsAtlassianNotification(tc.msg)
			if !ok {
				t.Fatalf("IsAtlassianNotification() = (%q, false), want (non-empty, true)", reason)
			}
			if strings.TrimSpace(reason) == "" {
				t.Fatalf("IsAtlassianNotification() returned empty reason with ok=true")
			}
		})
	}
}

func TestIsAtlassianNotificationRejectsNormalAndNonMatchingEmails(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		msg  graph.MessageSummary
	}{
		{
			name: "normal_external_sender_no_headers",
			msg: graph.MessageSummary{
				From: recipient("alice@example.com"),
			},
		},
		{
			name: "normal_internal_sender_no_headers",
			msg: graph.MessageSummary{
				From: recipient("bob@nucleix.com"),
			},
		},
		{
			name: "empty_message_summary",
			msg:  graph.MessageSummary{},
		},
		{
			name: "atlassian_sender_auto_submitted_no_lowercase",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "no"},
				},
			},
		},
		{
			name: "atlassian_sender_auto_submitted_padded_uppercase_no",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: " NO "},
				},
			},
		},
		{
			name: "atlassian_sender_auto_submitted_whitespace_only",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "   \t "},
				},
			},
		},
		{
			name: "atlassian_sender_manual_email_without_headers",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
			},
		},
		{
			name: "auto_generated_from_github",
			msg: graph.MessageSummary{
				From: recipient("noreply@github.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_from_lookalike_hyphen_domain",
			msg: graph.MessageSummary{
				From: recipient("jira@evil-atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_from_lookalike_concat_domain",
			msg: graph.MessageSummary{
				From: recipient("jira@notatlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_from_leading_dot_domain",
			msg: graph.MessageSummary{
				From: recipient("jira@.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_from_double_leading_dot_domain",
			msg: graph.MessageSummary{
				From: recipient("jira@..atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_from_domain_prefix_spoof",
			msg: graph.MessageSummary{
				From: recipient("jira@atlassian.net.evil.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_from_local_part_spoof",
			msg: graph.MessageSummary{
				From: recipient("atlassian.net@evil.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_from_and_sender_both_lookalike",
			msg: graph.MessageSummary{
				From:   recipient("jira@evil-atlassian.net"),
				Sender: recipient("jira@fakeatlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "auto_generated_malformed_address_without_at",
			msg: graph.MessageSummary{
				From: recipient("atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "empty_x_jira_fingerprint_header",
			msg: graph.MessageSummary{
				From: recipient("alerts@vendor.example"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "X-JIRA-FingerPrint", Value: ""},
				},
			},
		},
		{
			name: "whitespace_only_x_jira_fingerprint_on_atlassian_sender",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "X-JIRA-FingerPrint", Value: "  \t  "},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := graph.IsAtlassianNotification(tc.msg)
			if ok || reason != "" {
				t.Fatalf("IsAtlassianNotification() = (%q, %v), want (\"\", false)", reason, ok)
			}
		})
	}
}

func TestLoopGuardSkipsStandardJiraOnAtlassianNotification(t *testing.T) {
	t.Parallel()

	triggers := []struct {
		name    string
		from    *graph.Recipient
		sender  *graph.Recipient
		headers []graph.InternetMessageHeader
	}{
		{
			name:    "x_jira_fingerprint_non_atlassian_sender",
			from:    recipient("custom-jira@company.example"),
			headers: []graph.InternetMessageHeader{{Name: "x-jira-fingerprint", Value: "fp-98765"}},
		},
		{
			name:    "auto_submitted_from_atlassian",
			from:    recipient("jira@nucleix.atlassian.net"),
			headers: []graph.InternetMessageHeader{{Name: "Auto-Submitted", Value: "auto-generated"}},
		},
		{
			name:    "auto_submitted_sender_atlassian_external_from",
			from:    recipient("support@vendor.example"),
			sender:  recipient("jira@nucleix.atlassian.net"),
			headers: []graph.InternetMessageHeader{{Name: "Auto-Submitted", Value: "auto-generated"}},
		},
	}

	for _, tc := range triggers {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := openTestDB(t)
			ks := newTestKeystore(t)
			ctx := context.Background()

			user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
				jiraConnInput("Jira Cloud"),
			}, func(connIDs []string) *ir.Workflow {
				return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
					"project_key": "OPS",
					"issue_type":  "Task",
				}, false)
			})

			fg := newFakeGraph()
			var enqueued atomic.Int32
			exec, err := NewExecutor(ExecutorConfig{
				DB:                   d,
				Graph:                fg,
				Keystore:             ks,
				OnDeliveriesEnqueued: func() { enqueued.Add(1) },
			})
			if err != nil {
				t.Fatal(err)
			}

			msg := newLoopGuardMsg("msg-jira-"+tc.name, tc.from, tc.sender, tc.headers...)
			fg.messages[msg.ID] = msg

			if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("ProcessMessage: %v", err)
			}

			if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
				t.Fatalf("expected 0 Jira deliveries enqueued, got %d (%+v)", len(dels), dels)
			}
			if enqueued.Load() != 0 {
				t.Fatalf("expected OnDeliveriesEnqueued not fired when Jira skipped, got %d", enqueued.Load())
			}
			if got := exec.JiraLoopGuardSkipped(); got != 1 {
				t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
			}
			if !hasCategory(fg.messages[msg.ID].Categories, ProcessedCategory) {
				t.Fatalf("expected message stamped with %s even when Jira is skipped", ProcessedCategory)
			}
		})
	}
}

func TestLoopGuardSkipsJSMIntegrationOnAtlassianNotification(t *testing.T) {
	t.Parallel()

	triggers := []struct {
		name    string
		from    *graph.Recipient
		sender  *graph.Recipient
		headers []graph.InternetMessageHeader
	}{
		{
			name:    "x_jira_fingerprint",
			from:    recipient("alerts@external.example"),
			headers: []graph.InternetMessageHeader{{Name: "X-JIRA-FingerPrint", Value: "jsm-fp-1"}},
		},
		{
			name:    "auto_submitted_from_atlassian",
			from:    recipient("jira@nucleix.atlassian.net"),
			headers: []graph.InternetMessageHeader{{Name: "Auto-Submitted", Value: "auto-generated"}},
		},
		{
			name:    "auto_submitted_sender_atlassian_external_from",
			from:    recipient("portal@custom.example"),
			sender:  recipient("no-reply@mail.atlassian.net"),
			headers: []graph.InternetMessageHeader{{Name: "Auto-Submitted", Value: "auto-generated"}},
		},
	}

	for _, tc := range triggers {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := openTestDB(t)
			ks := newTestKeystore(t)
			ctx := context.Background()

			user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
				jiraConnInput("JSM Cloud"),
			}, func(connIDs []string) *ir.Workflow {
				return singleIntegrationWorkflow(connIDs[0], "n_jsm", map[string]string{
					"project_key":     "ITHELP",
					"service_desk_id": "1",
					"request_type_id": "42",
				}, false)
			})

			fg := newFakeGraph()
			exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
			if err != nil {
				t.Fatal(err)
			}

			msg := newLoopGuardMsg("msg-jsm-"+tc.name, tc.from, tc.sender, tc.headers...)
			fg.messages[msg.ID] = msg

			if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("ProcessMessage: %v", err)
			}

			if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
				t.Fatalf("expected 0 JSM deliveries enqueued, got %d", len(dels))
			}
			if got := exec.JiraLoopGuardSkipped(); got != 1 {
				t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
			}
		})
	}
}

func TestLoopGuardLogsStructuredEventWithoutSubjectOrBodyLeak(t *testing.T) {
	t.Parallel()

	const (
		canarySubject = "CANARY_LOOP_GUARD_SUBJECT_SECRET_7741"
		canaryPreview = "CANARY_LOOP_GUARD_PREVIEW_SECRET_7742"
		canaryBody    = "CANARY_LOOP_GUARD_BODY_SECRET_7743"
	)

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		jiraConnInput("Jira Cloud"),
	}, func(connIDs []string) *ir.Workflow {
		return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
			"project_key": "OPS",
			"issue_type":  "Task",
		}, true)
	})

	fg := newFakeGraph()
	logger, logBuf := newCaptureLogger()
	exec, err := NewExecutor(ExecutorConfig{
		DB:         d,
		Graph:      fg,
		Keystore:   ks,
		AllowsBody: func(string) bool { return true },
		Logger:     logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := newLoopGuardMsg(
		"msg-jira-log-1",
		recipient("jira@nucleix.atlassian.net"),
		nil,
		graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
	)
	msg.Subject = canarySubject
	msg.BodyPreview = canaryPreview
	fg.messages[msg.ID] = msg
	fg.bodies[msg.ID] = canaryBody

	wantReason, ok := graph.IsAtlassianNotification(msg)
	if !ok || strings.TrimSpace(wantReason) == "" {
		t.Fatalf("precondition failed: IsAtlassianNotification returned (%q, %v)", wantReason, ok)
	}

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	if got := exec.JiraLoopGuardSkipped(); got != 1 {
		t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
	}
	if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
		t.Fatalf("expected 0 deliveries enqueued, got %d", len(dels))
	}
	if len(fg.bodyCalls) != 0 {
		t.Fatalf("expected 0 GetBodyPlainText calls when all integrations are skipped, got %v", fg.bodyCalls)
	}
	if len(fg.webLinkCalls) != 0 {
		t.Fatalf("expected 0 GetWebLink calls when all integrations are skipped, got %v", fg.webLinkCalls)
	}

	rawLogs := logBuf.String()
	for _, canary := range []string{canarySubject, canaryPreview, canaryBody} {
		if strings.Contains(rawLogs, canary) {
			t.Fatalf("structured log output leaked canary %q:\n%s", canary, rawLogs)
		}
	}

	records := parseJSONLogRecords(t, rawLogs)
	skips := findLoopGuardSkipRecords(records)
	if len(skips) != 1 {
		t.Fatalf("expected 1 loop-guard skip log record with user_id/msg_id/node_id/connection_id/reason, got %d:\n%s", len(skips), rawLogs)
	}
	rec := skips[0]
	if got, _ := rec["user_id"].(string); got != user.ID {
		t.Fatalf("log user_id = %q, want %q", got, user.ID)
	}
	if got, _ := rec["msg_id"].(string); got != msg.ID {
		t.Fatalf("log msg_id = %q, want %q", got, msg.ID)
	}
	if got, _ := rec["node_id"].(string); got != "n_jira" {
		t.Fatalf("log node_id = %q, want %q", got, "n_jira")
	}
	if got, _ := rec["connection_id"].(string); got != conns[0].ID {
		t.Fatalf("log connection_id = %q, want %q", got, conns[0].ID)
	}
	if got, _ := rec["reason"].(string); got != wantReason {
		t.Fatalf("log reason = %q, want %q", got, wantReason)
	}
}

func TestLoopGuardCounterIncrementsPerSkippedJiraAndJSMNode(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		jiraConnInput("Jira Core"),
		jiraConnInput("JSM Desk"),
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Keep + Jira + JSM",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b_keep", Label: "Keep", NextID: "n_keep"},
						{ID: "b_jira", Label: "Jira", NextID: "n_jira"},
						{ID: "b_jsm", Label: "JSM", NextID: "n_jsm"},
					}},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Create Issue",
					Integration: &ir.Integration{
						ConnectionID: connIDs[0],
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
					},
				},
				"n_jsm": {
					ID: "n_jsm", Type: ir.TypeIntegration, Title: "Create JSM Request",
					Integration: &ir.Integration{
						ConnectionID: connIDs[1],
						Params:       map[string]string{"project_key": "ITHELP", "service_desk_id": "1", "request_type_id": "42"},
					},
				},
			},
		}
	})

	fg := newFakeGraph()
	logger, logBuf := newCaptureLogger()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}

	msg := newLoopGuardMsg(
		"msg-two-jira-nodes",
		recipient("jira@nucleix.atlassian.net"),
		nil,
		graph.InternetMessageHeader{Name: "X-JIRA-FingerPrint", Value: "multi-fp-1"},
	)
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
		t.Fatalf("expected 0 deliveries when both Jira and JSM nodes are skipped, got %d", len(dels))
	}
	if got := exec.JiraLoopGuardSkipped(); got != 2 {
		t.Fatalf("JiraLoopGuardSkipped() = %d, want 2 (1 per skipped Jira/JSM node)", got)
	}

	skips := findLoopGuardSkipRecords(parseJSONLogRecords(t, logBuf.String()))
	if len(skips) != 2 {
		t.Fatalf("expected 2 skip log records, got %d:\n%s", len(skips), logBuf.String())
	}
	seenNodes := make(map[string]string, 2)
	for _, rec := range skips {
		nodeID, _ := rec["node_id"].(string)
		connID, _ := rec["connection_id"].(string)
		seenNodes[nodeID] = connID
	}
	if seenNodes["n_jira"] != conns[0].ID || seenNodes["n_jsm"] != conns[1].ID {
		t.Fatalf("unexpected skipped node/connection pairs: %+v (want n_jira=%s n_jsm=%s)", seenNodes, conns[0].ID, conns[1].ID)
	}
}

func TestLoopGuardAndBranchIsolationKeepsMoveAndNonJiraWhileSkippingJiraAndJSM(t *testing.T) {
	t.Parallel()

	t.Run("move_slack_teams_skips_jira_on_auto_submitted", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			slackConnInput("Ops Slack"),
			teamsConnInput("Ops Teams"),
			jiraConnInput("Ops Jira"),
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + Slack + Teams + Jira",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b_move", Label: "Move", NextID: "n_move"},
							{ID: "b_slack", Label: "Slack", NextID: "n_slack"},
							{ID: "b_teams", Label: "Teams", NextID: "n_teams"},
							{ID: "b_jira", Label: "Jira", NextID: "n_jira"},
						}},
					},
					"n_move": {
						ID: "n_move", Type: ir.TypeAction, Title: "Move to Receipts",
						Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"},
					},
					"n_slack": {
						ID: "n_slack", Type: ir.TypeIntegration, Title: "Notify Slack",
						Integration: &ir.Integration{
							ConnectionID:    connIDs[0],
							MessageTemplate: "Slack: {{subject}}",
						},
					},
					"n_teams": {
						ID: "n_teams", Type: ir.TypeIntegration, Title: "Notify Teams",
						Integration: &ir.Integration{
							ConnectionID:    connIDs[1],
							MessageTemplate: "Teams: {{subject}}",
						},
					},
					"n_jira": {
						ID: "n_jira", Type: ir.TypeIntegration, Title: "Create Jira",
						Integration: &ir.Integration{
							ConnectionID: connIDs[2],
							Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
						},
					},
				},
			}
		})

		fg := newFakeGraph()
		var enqueued atomic.Int32
		exec, err := NewExecutor(ExecutorConfig{
			DB:                   d,
			Graph:                fg,
			Keystore:             ks,
			OnDeliveriesEnqueued: func() { enqueued.Add(1) },
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := newLoopGuardMsg(
			"msg-and-move-slack-teams-jira",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
		)
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}

		if len(fg.moveCalls) != 1 || fg.moveCalls[0].DestID != "fld-receipts" {
			t.Fatalf("expected folder move to fld-receipts, got %+v", fg.moveCalls)
		}
		if fg.messages[msg.ID].ParentFolderID != "fld-receipts" {
			t.Fatalf("message ParentFolderID = %q, want %q", fg.messages[msg.ID].ParentFolderID, "fld-receipts")
		}
		if !hasCategory(fg.messages[msg.ID].Categories, ProcessedCategory) {
			t.Fatalf("expected %s category stamped", ProcessedCategory)
		}

		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 2 {
			t.Fatalf("expected 2 deliveries (Slack + Teams only), got %d (%+v)", len(dels), dels)
		}
		byNode := make(map[string]db.IntegrationDelivery, 2)
		for _, dl := range dels {
			byNode[dl.NodeID] = dl
		}
		if byNode["n_slack"].ConnectionID != conns[0].ID || byNode["n_slack"].Status != db.DeliveryPending {
			t.Fatalf("expected pending Slack delivery for n_slack/%s, got %+v", conns[0].ID, byNode["n_slack"])
		}
		if byNode["n_teams"].ConnectionID != conns[1].ID || byNode["n_teams"].Status != db.DeliveryPending {
			t.Fatalf("expected pending Teams delivery for n_teams/%s, got %+v", conns[1].ID, byNode["n_teams"])
		}
		if enqueued.Load() != 1 {
			t.Fatalf("expected OnDeliveriesEnqueued fired once, got %d", enqueued.Load())
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}
	})

	t.Run("move_webhook_skips_jsm_on_x_jira_fingerprint", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			webhookConnInput("Ops Webhook"),
			jiraConnInput("Ops JSM"),
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + Webhook + JSM",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b_move", Label: "Move", NextID: "n_move"},
							{ID: "b_webhook", Label: "Webhook", NextID: "n_webhook"},
							{ID: "b_jsm", Label: "JSM", NextID: "n_jsm"},
						}},
					},
					"n_move": {
						ID: "n_move", Type: ir.TypeAction, Title: "Move to Receipts",
						Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"},
					},
					"n_webhook": {
						ID: "n_webhook", Type: ir.TypeIntegration, Title: "Notify Webhook",
						Integration: &ir.Integration{
							ConnectionID:    connIDs[0],
							MessageTemplate: "Webhook: {{subject}}",
						},
					},
					"n_jsm": {
						ID: "n_jsm", Type: ir.TypeIntegration, Title: "Create JSM Request",
						Integration: &ir.Integration{
							ConnectionID: connIDs[1],
							Params:       map[string]string{"project_key": "ITHELP", "service_desk_id": "1", "request_type_id": "42"},
						},
					},
				},
			}
		})

		fg := newFakeGraph()
		var enqueued atomic.Int32
		exec, err := NewExecutor(ExecutorConfig{
			DB:                   d,
			Graph:                fg,
			Keystore:             ks,
			OnDeliveriesEnqueued: func() { enqueued.Add(1) },
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := newLoopGuardMsg(
			"msg-and-move-webhook-jsm",
			recipient("alerts@vendor.example"),
			nil,
			graph.InternetMessageHeader{Name: "X-JIRA-FingerPrint", Value: "branch-fp-1"},
		)
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}

		if len(fg.moveCalls) != 1 || fg.moveCalls[0].DestID != "fld-receipts" {
			t.Fatalf("expected folder move to fld-receipts, got %+v", fg.moveCalls)
		}
		if fg.messages[msg.ID].ParentFolderID != "fld-receipts" {
			t.Fatalf("message ParentFolderID = %q, want %q", fg.messages[msg.ID].ParentFolderID, "fld-receipts")
		}
		if !hasCategory(fg.messages[msg.ID].Categories, ProcessedCategory) {
			t.Fatalf("expected %s category stamped", ProcessedCategory)
		}

		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 {
			t.Fatalf("expected 1 delivery (Webhook only), got %d (%+v)", len(dels), dels)
		}
		if dels[0].NodeID != "n_webhook" || dels[0].ConnectionID != conns[0].ID || dels[0].Status != db.DeliveryPending {
			t.Fatalf("expected pending Webhook delivery for n_webhook/%s, got %+v", conns[0].ID, dels[0])
		}
		if enqueued.Load() != 1 {
			t.Fatalf("expected OnDeliveriesEnqueued fired once, got %d", enqueued.Load())
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}
	})
}

func TestLoopGuardAllowsNormalEmailToEnqueueStandardJiraAndJSM(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		jiraConnInput("Jira Core"),
		jiraConnInput("JSM Desk"),
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Keep + Jira + JSM",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b_keep", Label: "Keep", NextID: "n_keep"},
						{ID: "b_jira", Label: "Jira", NextID: "n_jira"},
						{ID: "b_jsm", Label: "JSM", NextID: "n_jsm"},
					}},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Create Issue",
					Integration: &ir.Integration{
						ConnectionID: connIDs[0],
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
					},
				},
				"n_jsm": {
					ID: "n_jsm", Type: ir.TypeIntegration, Title: "Create JSM Request",
					Integration: &ir.Integration{
						ConnectionID: connIDs[1],
						Params:       map[string]string{"project_key": "ITHELP", "service_desk_id": "1", "request_type_id": "42"},
					},
				},
			},
		}
	})

	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
	if err != nil {
		t.Fatal(err)
	}

	msg := newLoopGuardMsg("msg-normal-1", recipient("customer@example.com"), nil)
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	if got := exec.JiraLoopGuardSkipped(); got != 0 {
		t.Fatalf("JiraLoopGuardSkipped() = %d, want 0 for normal email", got)
	}
	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 2 {
		t.Fatalf("expected 2 deliveries (Jira + JSM), got %d", len(dels))
	}
	byNode := make(map[string]db.IntegrationDelivery, 2)
	for _, dl := range dels {
		byNode[dl.NodeID] = dl
	}
	if byNode["n_jira"].ConnectionID != conns[0].ID || byNode["n_jira"].Status != db.DeliveryPending {
		t.Fatalf("unexpected n_jira delivery: %+v", byNode["n_jira"])
	}
	if byNode["n_jsm"].ConnectionID != conns[1].ID || byNode["n_jsm"].Status != db.DeliveryPending {
		t.Fatalf("unexpected n_jsm delivery: %+v", byNode["n_jsm"])
	}
}

func TestLoopGuardAllowsManualAtlassianAndLookalikeAutoSubmittedEmails(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		from    *graph.Recipient
		headers []graph.InternetMessageHeader
	}{
		{
			name:    "atlassian_auto_submitted_no",
			from:    recipient("jira@nucleix.atlassian.net"),
			headers: []graph.InternetMessageHeader{{Name: "Auto-Submitted", Value: "no"}},
		},
		{
			name: "atlassian_manual_no_headers",
			from: recipient("human@nucleix.atlassian.net"),
		},
		{
			name:    "lookalike_domain_auto_submitted",
			from:    recipient("jira@evil-atlassian.net"),
			headers: []graph.InternetMessageHeader{{Name: "Auto-Submitted", Value: "auto-generated"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := openTestDB(t)
			ks := newTestKeystore(t)
			ctx := context.Background()

			user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
				jiraConnInput("Jira Cloud"),
			}, func(connIDs []string) *ir.Workflow {
				return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
					"project_key": "OPS",
					"issue_type":  "Task",
				}, false)
			})

			fg := newFakeGraph()
			exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
			if err != nil {
				t.Fatal(err)
			}

			msg := newLoopGuardMsg("msg-allow-"+tc.name, tc.from, nil, tc.headers...)
			fg.messages[msg.ID] = msg

			if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("ProcessMessage: %v", err)
			}

			if got := exec.JiraLoopGuardSkipped(); got != 0 {
				t.Fatalf("JiraLoopGuardSkipped() = %d, want 0", got)
			}
			dels := listAllUserDeliveries(t, d, user.ID)
			if len(dels) != 1 || dels[0].ConnectionID != conns[0].ID || dels[0].Status != db.DeliveryPending {
				t.Fatalf("expected 1 pending Jira delivery, got %+v", dels)
			}
		})
	}
}

func TestLoopGuardSkippedJiraDoesNotConsumeIntegrationRateLimit(t *testing.T) {
	t.Parallel()

	t.Run("jira_only_notifications_never_trip_or_consume_rate_limit", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, false)
		})

		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{
			DB:                    d,
			Graph:                 fg,
			Keystore:              ks,
			IntegrationRateLimit:  2,
			IntegrationRateWindow: 10 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Exceeding the rate limit with Atlassian notifications must neither trip the breaker nor consume slots.
		for i := 0; i < 5; i++ {
			msg := newLoopGuardMsg(
				fmt.Sprintf("msg-rate-notif-%d", i),
				recipient("jira@nucleix.atlassian.net"),
				nil,
				graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
			)
			fg.messages[msg.ID] = msg
			if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("notification %d failed unexpectedly: %v", i, err)
			}
		}

		if got := exec.JiraLoopGuardSkipped(); got != 5 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 5", got)
		}
		reloaded, err := d.UserByID(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reloaded.SortingEnabled {
			t.Fatal("SortingEnabled became false after skipped Atlassian notifications")
		}

		// Full rate-limit budget (2) must remain available for normal messages.
		for i := 0; i < 2; i++ {
			msg := newLoopGuardMsg(fmt.Sprintf("msg-rate-normal-%d", i), recipient("customer@example.com"), nil)
			fg.messages[msg.ID] = msg
			if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("normal message %d failed unexpectedly: %v", i, err)
			}
		}
		if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 2 {
			t.Fatalf("expected 2 deliveries for normal messages, got %d", len(dels))
		}

		// A third normal message confirms the rate limit of 2 is actively enforced.
		over := newLoopGuardMsg("msg-rate-normal-over", recipient("customer@example.com"), nil)
		fg.messages[over.ID] = over
		if err := exec.ProcessMessage(ctx, user, ver, over, ProcessOptions{Source: "delta"}); !errors.Is(err, ErrIntegrationRateExceeded) {
			t.Fatalf("expected ErrIntegrationRateExceeded on 3rd normal message, got %v", err)
		}
	})

	t.Run("mixed_slack_and_jira_counts_only_non_skipped_slack_against_rate_limit", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			slackConnInput("Ops Slack"),
			jiraConnInput("Ops Jira"),
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Keep + Slack + Jira",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b_keep", Label: "Keep", NextID: "n_keep"},
							{ID: "b_slack", Label: "Slack", NextID: "n_slack"},
							{ID: "b_jira", Label: "Jira", NextID: "n_jira"},
						}},
					},
					"n_keep":  {ID: "n_keep", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
					"n_slack": {ID: "n_slack", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
					"n_jira":  {ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira", Integration: &ir.Integration{ConnectionID: connIDs[1], Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}}},
				},
			}
		})

		fg := newFakeGraph()
		// Limit of 1 allows the Slack delivery while skipping Jira; counting Jira pre-filter would trip ErrIntegrationRateExceeded.
		exec, err := NewExecutor(ExecutorConfig{
			DB:                    d,
			Graph:                 fg,
			Keystore:              ks,
			IntegrationRateLimit:  1,
			IntegrationRateWindow: 10 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := newLoopGuardMsg(
			"msg-mixed-rate-1",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
		)
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage failed when skipped Jira should not count against rate limit: %v", err)
		}
		if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 1 || dels[0].NodeID != "n_slack" {
			t.Fatalf("expected only Slack delivery enqueued, got %+v", dels)
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}
	})
}

func TestLoopGuardSkippedJiraDoesNotTripPendingDeliveryCap(t *testing.T) {
	t.Parallel()

	t.Run("jira_only_notification_succeeds_when_pending_cap_is_full", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, false)
		})

		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{
			DB:                   d,
			Graph:                fg,
			Keystore:             ks,
			IntegrationRateLimit: 100,
			MaxPendingDeliveries: 2,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Fill the pending delivery cap with 2 normal messages.
		for i := 0; i < 2; i++ {
			msg := newLoopGuardMsg(fmt.Sprintf("msg-cap-fill-%d", i), recipient("customer@example.com"), nil)
			fg.messages[msg.ID] = msg
			if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("fill message %d failed: %v", i, err)
			}
		}

		// Atlassian notification targeting only Jira must succeed even at full pending cap.
		notif := newLoopGuardMsg(
			"msg-cap-notif",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "X-JIRA-FingerPrint", Value: "cap-fp-1"},
		)
		fg.messages[notif.ID] = notif
		if err := exec.ProcessMessage(ctx, user, ver, notif, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("Atlassian notification should not trip pending delivery cap, got: %v", err)
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}

		pending, err := d.ForUser(user.ID).CountPendingDeliveries(ctx)
		if err != nil || pending != 2 {
			t.Fatalf("CountPendingDeliveries() = %d (err=%v), want 2", pending, err)
		}

		// Another normal message confirms the pending cap is actively enforced.
		excess := newLoopGuardMsg("msg-cap-excess", recipient("customer@example.com"), nil)
		fg.messages[excess.ID] = excess
		if err := exec.ProcessMessage(ctx, user, ver, excess, ProcessOptions{Source: "delta"}); !errors.Is(err, db.ErrPendingDeliveriesLimit) {
			t.Fatalf("expected db.ErrPendingDeliveriesLimit on excess normal message, got %v", err)
		}
	})

	t.Run("mixed_slack_and_jira_counts_only_non_skipped_slack_against_pending_cap", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			slackConnInput("Ops Slack"),
			jiraConnInput("Ops Jira"),
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Keep + Slack + Jira",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b_keep", Label: "Keep", NextID: "n_keep"},
							{ID: "b_slack", Label: "Slack", NextID: "n_slack"},
							{ID: "b_jira", Label: "Jira", NextID: "n_jira"},
						}},
					},
					"n_keep":  {ID: "n_keep", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
					"n_slack": {ID: "n_slack", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
					"n_jira":  {ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira", Integration: &ir.Integration{ConnectionID: connIDs[1], Params: map[string]string{"project_key": "OPS", "issue_type": "Task"}}},
				},
			}
		})

		fg := newFakeGraph()
		// Pending cap of 1 allows Slack when Jira is filtered out before the cap check.
		exec, err := NewExecutor(ExecutorConfig{
			DB:                   d,
			Graph:                fg,
			Keystore:             ks,
			IntegrationRateLimit: 100,
			MaxPendingDeliveries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}

		notif := newLoopGuardMsg(
			"msg-mixed-cap-1",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
		)
		fg.messages[notif.ID] = notif

		if err := exec.ProcessMessage(ctx, user, ver, notif, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage failed when skipped Jira should not count against pending cap: %v", err)
		}
		if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 1 || dels[0].NodeID != "n_slack" {
			t.Fatalf("expected only Slack delivery enqueued, got %+v", dels)
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}
	})
}

func TestIsAtlassianNotificationAtlassianComReturnPathFQDNDotAndRFC3834No(t *testing.T) {
	t.Parallel()

	matches := []struct {
		name string
		msg  graph.MessageSummary
	}{
		{
			name: "from_root_atlassian_com",
			msg: graph.MessageSummary{
				From: recipient("noreply@atlassian.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "from_am_atlassian_com",
			msg: graph.MessageSummary{
				From: recipient("notifications@am.atlassian.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "sender_atlassian_com_with_custom_from",
			msg: graph.MessageSummary{
				From:   recipient("helpdesk@custom-company.example"),
				Sender: recipient("noreply@atlassian.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-replied"},
				},
			},
		},
		{
			name: "sender_am_atlassian_com_with_custom_from",
			msg: graph.MessageSummary{
				From:   recipient("support@custom-company.example"),
				Sender: recipient("notifications@am.atlassian.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "return_path_am_atlassian_com_with_custom_from",
			msg: graph.MessageSummary{
				From: recipient("support@custom-company.example"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
					{Name: "Return-Path", Value: "<bounces@am.atlassian.com>"},
				},
			},
		},
		{
			name: "trailing_fqdn_dot_atlassian_net_from",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net."),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "trailing_fqdn_dot_return_path_am_atlassian_com",
			msg: graph.MessageSummary{
				From: recipient("support@custom-company.example"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
					{Name: "Return-Path", Value: "<bounces@am.atlassian.com.>"},
				},
			},
		},
	}

	for _, tc := range matches {
		t.Run("match_"+tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := graph.IsAtlassianNotification(tc.msg)
			if !ok || reason != "auto-submitted-atlassian" {
				t.Fatalf("IsAtlassianNotification() = (%q, %v), want (%q, true)", reason, ok, "auto-submitted-atlassian")
			}
		})
	}

	nonMatches := []struct {
		name string
		msg  graph.MessageSummary
	}{
		{
			name: "rfc3834_auto_submitted_no_with_parameter_atlassian_net",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "no; foo=bar"},
				},
			},
		},
		{
			name: "rfc3834_auto_submitted_uppercase_no_with_parameter_am_atlassian_com",
			msg: graph.MessageSummary{
				From: recipient("notifications@am.atlassian.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: " NO ; reason=human"},
				},
			},
		},
		{
			name: "double_trailing_dot_rejected",
			msg: graph.MessageSummary{
				From: recipient("jira@nucleix.atlassian.net.."),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
				},
			},
		},
		{
			name: "lookalike_atlassian_com_domains_rejected",
			msg: graph.MessageSummary{
				From:   recipient("jira@evil-atlassian.com"),
				Sender: recipient("jira@notatlassian.com"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Auto-Submitted", Value: "auto-generated"},
					{Name: "Return-Path", Value: "<bounces@atlassian.com.evil.example>"},
				},
			},
		},
		{
			name: "return_path_am_atlassian_com_without_auto_submitted",
			msg: graph.MessageSummary{
				From: recipient("support@custom-company.example"),
				InternetMessageHeaders: []graph.InternetMessageHeader{
					{Name: "Return-Path", Value: "<bounces@am.atlassian.com>"},
				},
			},
		},
	}

	for _, tc := range nonMatches {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := graph.IsAtlassianNotification(tc.msg)
			if ok || reason != "" {
				t.Fatalf("IsAtlassianNotification() = (%q, %v), want (\"\", false)", reason, ok)
			}
		})
	}
}

func TestLoopGuardProcessMessageReturnPathSkipsJiraAndAutoSubmittedNoParamAllowsJira(t *testing.T) {
	t.Parallel()

	t.Run("return_path_am_atlassian_com_with_custom_from_skips_jira", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, false)
		})

		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}

		msg := newLoopGuardMsg(
			"msg-return-path-skip",
			recipient("support@custom-company.example"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
			graph.InternetMessageHeader{Name: "Return-Path", Value: "<bounces@am.atlassian.com>"},
		)
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
			t.Fatalf("expected 0 Jira deliveries, got %d", len(dels))
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}
	})

	t.Run("rfc3834_auto_submitted_no_with_parameter_allows_jira", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, false)
		})

		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}

		msg := newLoopGuardMsg(
			"msg-auto-submitted-no-param",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "no; foo=bar"},
		)
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if got := exec.JiraLoopGuardSkipped(); got != 0 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 0", got)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 || dels[0].ConnectionID != conns[0].ID || dels[0].Status != db.DeliveryPending {
			t.Fatalf("expected 1 pending Jira delivery, got %+v", dels)
		}
	})
}

func TestLoopGuardFailsClosedOnDBOrContextErrorDuringLookup(t *testing.T) {
	t.Parallel()

	t.Run("process_message_canceled_ctx_before_loop_guard_lookup_fails_closed", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Archive + Jira",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b_arch", Label: "Archive", NextID: "n_arch"},
							{ID: "b_jira", Label: "Jira", NextID: "n_jira"},
						}},
					},
					"n_arch": {
						ID: "n_arch", Type: ir.TypeAction, Title: "Archive",
						Action: &ir.Action{Placement: ir.PlacementArchive},
					},
					"n_jira": {
						ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira",
						Integration: &ir.Integration{
							ConnectionID: connIDs[0],
							Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
						},
					},
				},
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var nowCalls atomic.Int32
		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{
			DB:       d,
			Graph:    fg,
			Keystore: ks,
			Now: func() time.Time {
				// Call 1 is engine.Trace; call 2 is moveRates.wouldExceed immediately before filterJiraLoopIntegrations.
				if nowCalls.Add(1) == 2 {
					cancel()
				}
				return time.Now().UTC()
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := newLoopGuardMsg(
			"msg-cancel-loop-lookup",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
		)
		fg.messages[msg.ID] = msg

		err = exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ProcessMessage(canceled before loop-guard lookup) = %v, want context.Canceled", err)
		}
		if nowCalls.Load() != 2 {
			t.Fatalf("Now() call count = %d, want 2 (confirming cancellation occurred right before loop-guard lookup)", nowCalls.Load())
		}
		if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
			t.Fatalf("expected 0 deliveries enqueued on fail-closed lookup error, got %d", len(dels))
		}
		if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 {
			t.Fatalf("expected 0 Graph mutations on fail-closed error, got moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
		}
		if got := exec.JiraLoopGuardSkipped(); got != 0 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 0 when lookup errors before provider check", got)
		}
	})

	t.Run("filter_jira_loop_integrations_fails_closed_on_canceled_ctx_and_db_error", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		user, _, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, false)
		})

		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}

		msg := newLoopGuardMsg(
			"msg-direct-fail-closed",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "X-JIRA-FingerPrint", Value: "fp-fail-closed"},
		)
		planned := []engine.PlannedIntegration{
			{NodeID: "n_jira", ConnectionID: conns[0].ID, Title: "Create Jira"},
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		kept, err := exec.filterJiraLoopIntegrations(canceledCtx, d.ForUser(user.ID), user.ID, msg, planned)
		if !errors.Is(err, context.Canceled) || kept != nil {
			t.Fatalf("filterJiraLoopIntegrations(canceled ctx) = (%+v, %v), want (nil, context.Canceled)", kept, err)
		}

		// Missing connection (db.ErrNotFound) remains non-fatal and passes through.
		missing := []engine.PlannedIntegration{
			{NodeID: "n_missing", ConnectionID: "conn_does_not_exist", Title: "Missing"},
		}
		keptMissing, err := exec.filterJiraLoopIntegrations(context.Background(), d.ForUser(user.ID), user.ID, msg, missing)
		if err != nil || len(keptMissing) != 1 {
			t.Fatalf("filterJiraLoopIntegrations(missing conn) = (%+v, %v), want 1 kept, nil err", keptMissing, err)
		}

		// Closed DB simulates an underlying SQLite failure: must fail closed with error.
		if err := d.Close(); err != nil {
			t.Fatalf("close test DB: %v", err)
		}
		keptDBErr, err := exec.filterJiraLoopIntegrations(context.Background(), d.ForUser(user.ID), user.ID, msg, planned)
		if err == nil || keptDBErr != nil {
			t.Fatalf("filterJiraLoopIntegrations(closed DB) = (%+v, %v), want (nil, non-nil error)", keptDBErr, err)
		}
	})
}

func TestLoopGuardReconciledIntentDefenseInDepthSkipsJiraInFinalizeIntentAndDecision(t *testing.T) {
	t.Parallel()

	t.Run("reconcile_open_intent_patching_skips_jira_keeps_slack", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
			slackConnInput("Ops Slack"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, false)
		})

		msg := newLoopGuardMsg(
			"msg-reconcile-patching-1",
			recipient("notifications@am.atlassian.com"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
		)
		fg := newFakeGraph()
		fg.messages[msg.ID] = msg

		planned := PlannedEffects{
			Placement: ir.PlacementKeepInbox,
			Folder:    ir.BinInbox,
			Sender:    msg.FromAddress(),
			Subject:   msg.Subject,
			Source:    "delta",
			Integrations: []engine.PlannedIntegration{
				{
					NodeID:       "n_jira",
					ConnectionID: conns[0].ID,
					Title:        "Create Jira",
					Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
				},
				{
					NodeID:          "n_slack",
					ConnectionID:    conns[1].ID,
					Title:           "Notify Slack",
					MessageTemplate: "Slack: {{subject}}",
				},
			},
		}
		plannedJSON, err := json.Marshal(planned)
		if err != nil {
			t.Fatal(err)
		}
		preJSON, err := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})
		if err != nil {
			t.Fatal(err)
		}
		appliedJSON, err := json.Marshal(AppliedEffects{FinalImmutableID: msg.ID})
		if err != nil {
			t.Fatal(err)
		}

		repo := d.ForUser(user.ID)
		if _, err := repo.CreateIntent(ctx, db.Intent{
			ImmutableMsgID:     msg.ID,
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  msg.InternetMessageID,
			ReceivedAt:         msg.ReceivedDateTime,
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: appliedJSON,
			PreActionJSON:      preJSON,
			Status:             db.IntentPatching,
		}); err != nil {
			t.Fatalf("CreateIntent: %v", err)
		}

		logger, logBuf := newCaptureLogger()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks, Logger: logger})
		if err != nil {
			t.Fatal(err)
		}

		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents: %v", err)
		}

		intent, err := repo.Intent(ctx, msg.ID, ver.ID)
		if err != nil || intent.Status != db.IntentDone {
			t.Fatalf("reconciled intent = (%+v, err=%v), want IntentDone", intent, err)
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 || dels[0].NodeID != "n_slack" || dels[0].ConnectionID != conns[1].ID {
			t.Fatalf("expected only Slack delivery after reconciled intent, got %+v", dels)
		}

		skips := findLoopGuardSkipRecords(parseJSONLogRecords(t, logBuf.String()))
		if len(skips) != 1 || skips[0]["node_id"] != "n_jira" || skips[0]["connection_id"] != conns[0].ID {
			t.Fatalf("unexpected skip log records during reconciliation: %+v", skips)
		}
	})

	t.Run("finalize_intent_and_decision_skips_jira_only_without_body_or_weblink_fetch", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, true)
		})

		msg := newLoopGuardMsg(
			"msg-finalize-direct-1",
			recipient("support@custom-company.example"),
			nil,
			graph.InternetMessageHeader{Name: "Auto-Submitted", Value: "auto-generated"},
			graph.InternetMessageHeader{Name: "Return-Path", Value: "<bounces@am.atlassian.com>"},
		)
		fg := newFakeGraph()
		fg.messages[msg.ID] = msg
		fg.bodies[msg.ID] = "should not be fetched"

		planned := PlannedEffects{
			Placement: ir.PlacementKeepInbox,
			Folder:    ir.BinInbox,
			Sender:    msg.FromAddress(),
			Subject:   msg.Subject,
			Source:    "delta",
			Integrations: []engine.PlannedIntegration{
				{
					NodeID:       "n_jira",
					ConnectionID: conns[0].ID,
					Title:        "Create Jira",
					IncludeBody:  true,
					Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
				},
			},
		}
		plannedJSON, _ := json.Marshal(planned)
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})
		applied := AppliedEffects{FinalImmutableID: msg.ID, Patched: true}
		appliedJSON, _ := json.Marshal(applied)

		intent := db.Intent{
			ImmutableMsgID:     msg.ID,
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  msg.InternetMessageID,
			ReceivedAt:         msg.ReceivedDateTime,
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: appliedJSON,
			PreActionJSON:      preJSON,
			Status:             db.IntentPatching,
		}
		repo := d.ForUser(user.ID)
		if _, err := repo.CreateIntent(ctx, intent); err != nil {
			t.Fatalf("CreateIntent: %v", err)
		}

		exec, err := NewExecutor(ExecutorConfig{
			DB:         d,
			Graph:      fg,
			Keystore:   ks,
			AllowsBody: func(string) bool { return true },
		})
		if err != nil {
			t.Fatal(err)
		}
		mailboxID, err := mailboxForUser(user)
		if err != nil {
			t.Fatal(err)
		}

		if err := exec.finalizeIntentAndDecision(ctx, repo, mailboxID, intent, planned, applied, msg, false, ""); err != nil {
			t.Fatalf("finalizeIntentAndDecision: %v", err)
		}
		if got := exec.JiraLoopGuardSkipped(); got != 1 {
			t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
		}
		if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
			t.Fatalf("expected 0 deliveries enqueued, got %d", len(dels))
		}
		if len(fg.webLinkCalls) != 0 || len(fg.bodyCalls) != 0 {
			t.Fatalf("expected 0 lazy Graph fetches when Jira skipped, got webLink=%d body=%d", len(fg.webLinkCalls), len(fg.bodyCalls))
		}
		done, err := repo.Intent(ctx, msg.ID, ver.ID)
		if err != nil || done.Status != db.IntentDone {
			t.Fatalf("intent after finalize = (%+v, err=%v), want IntentDone", done, err)
		}
	})

	t.Run("finalize_intent_and_decision_fails_closed_on_canceled_ctx", func(t *testing.T) {
		t.Parallel()

		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			jiraConnInput("Jira Cloud"),
		}, func(connIDs []string) *ir.Workflow {
			return singleIntegrationWorkflow(connIDs[0], "n_jira", map[string]string{
				"project_key": "OPS",
				"issue_type":  "Task",
			}, false)
		})

		msg := newLoopGuardMsg(
			"msg-finalize-cancel-1",
			recipient("jira@nucleix.atlassian.net"),
			nil,
			graph.InternetMessageHeader{Name: "X-JIRA-FingerPrint", Value: "fp-finalize-cancel"},
		)
		fg := newFakeGraph()
		fg.messages[msg.ID] = msg

		planned := PlannedEffects{
			Placement: ir.PlacementKeepInbox,
			Folder:    ir.BinInbox,
			Sender:    msg.FromAddress(),
			Subject:   msg.Subject,
			Source:    "delta",
			Integrations: []engine.PlannedIntegration{
				{NodeID: "n_jira", ConnectionID: conns[0].ID, Title: "Create Jira"},
			},
		}
		plannedJSON, _ := json.Marshal(planned)
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})
		applied := AppliedEffects{FinalImmutableID: msg.ID, Patched: true}
		appliedJSON, _ := json.Marshal(applied)

		intent := db.Intent{
			ImmutableMsgID:     msg.ID,
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  msg.InternetMessageID,
			ReceivedAt:         msg.ReceivedDateTime,
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: appliedJSON,
			PreActionJSON:      preJSON,
			Status:             db.IntentPatching,
		}
		repo := d.ForUser(user.ID)
		if _, err := repo.CreateIntent(ctx, intent); err != nil {
			t.Fatalf("CreateIntent: %v", err)
		}

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}
		mailboxID, err := mailboxForUser(user)
		if err != nil {
			t.Fatal(err)
		}

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		err = exec.finalizeIntentAndDecision(canceledCtx, repo, mailboxID, intent, planned, applied, msg, false, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("finalizeIntentAndDecision(canceled ctx) = %v, want context.Canceled", err)
		}
		if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
			t.Fatalf("expected 0 deliveries enqueued on canceled ctx, got %d", len(dels))
		}
		stillOpen, err := repo.Intent(ctx, msg.ID, ver.ID)
		if err != nil || stillOpen.Status != db.IntentPatching {
			t.Fatalf("expected intent to remain IntentPatching on fail-closed error, got (%+v, err=%v)", stillOpen, err)
		}
	})
}

func TestLoopGuardBlocksAtlassianMessageIDWithCustomFromDomainForJiraAllowsSlackAndMove(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name              string
		internetMessageID string
		headers           []graph.InternetMessageHeader
	}{
		{
			name:              "internet_message_id_only",
			internetMessageID: "<JIRA.123@Atlassian.JIRA>",
		},
		{
			name:              "message_id_header_and_internet_message_id",
			internetMessageID: "<JIRA.123@Atlassian.JIRA>",
			headers: []graph.InternetMessageHeader{
				{Name: "Message-ID", Value: "<JIRA.123@Atlassian.JIRA>"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := openTestDB(t)
			ks := newTestKeystore(t)
			ctx := context.Background()

			user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
				slackConnInput("Ops Slack"),
				jiraConnInput("Ops Jira"),
			}, func(connIDs []string) *ir.Workflow {
				return &ir.Workflow{
					IRVersion: ir.Version,
					RootID:    "n_and",
					Nodes: map[ir.NodeID]*ir.Node{
						"n_and": {
							ID: "n_and", Type: ir.TypeAnd, Title: "Move + Slack + Jira",
							And: &ir.And{Branches: []ir.AndBranch{
								{ID: "b_move", Label: "Move", NextID: "n_move"},
								{ID: "b_slack", Label: "Slack", NextID: "n_slack"},
								{ID: "b_jira", Label: "Jira", NextID: "n_jira"},
							}},
						},
						"n_move": {
							ID: "n_move", Type: ir.TypeAction, Title: "Move to Receipts",
							Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"},
						},
						"n_slack": {
							ID: "n_slack", Type: ir.TypeIntegration, Title: "Notify Slack",
							Integration: &ir.Integration{
								ConnectionID:    connIDs[0],
								MessageTemplate: "Slack: {{subject}}",
							},
						},
						"n_jira": {
							ID: "n_jira", Type: ir.TypeIntegration, Title: "Create Jira",
							Integration: &ir.Integration{
								ConnectionID: connIDs[1],
								Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
							},
						},
					},
				}
			})

			msg := graph.MessageSummary{
				ID:                     "msg-atlassian-msgid-" + tc.name,
				ParentFolderID:         "fld-inbox",
				InternetMessageID:      tc.internetMessageID,
				ConversationID:         "conv-atlassian-msgid-" + tc.name,
				Subject:                "[ITHELP-42] Issue updated",
				From:                   recipient("ithelp@nucleix.com"),
				BodyPreview:            "Ticket updated by custom-domain Atlassian notification.",
				ReceivedDateTime:       time.Now().UTC().Add(time.Minute),
				InternetMessageHeaders: tc.headers,
			}

			reason, ok := graph.IsAtlassianNotification(msg)
			if !ok || strings.TrimSpace(reason) == "" {
				t.Fatalf("IsAtlassianNotification(custom From + <JIRA.123@Atlassian.JIRA>) = (%q, %v), want (non-empty, true)", reason, ok)
			}

			fg := newFakeGraph()
			fg.messages[msg.ID] = msg
			exec, err := NewExecutor(ExecutorConfig{
				DB:       d,
				Graph:    fg,
				Keystore: ks,
			})
			if err != nil {
				t.Fatal(err)
			}

			if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("ProcessMessage: %v", err)
			}

			if len(fg.moveCalls) != 1 || fg.moveCalls[0].DestID != "fld-receipts" {
				t.Fatalf("expected move to fld-receipts allowed, got %+v", fg.moveCalls)
			}
			if got := exec.JiraLoopGuardSkipped(); got != 1 {
				t.Fatalf("JiraLoopGuardSkipped() = %d, want 1", got)
			}
			dels := listAllUserDeliveries(t, d, user.ID)
			if len(dels) != 1 {
				t.Fatalf("expected 1 delivery (Slack only, Jira blocked), got %d (%+v)", len(dels), dels)
			}
			if dels[0].NodeID != "n_slack" || dels[0].ConnectionID != conns[0].ID || dels[0].Status != db.DeliveryPending {
				t.Fatalf("expected pending Slack delivery for n_slack/%s, got %+v", conns[0].ID, dels[0])
			}
		})
	}
}
