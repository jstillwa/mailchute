package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// ---------------------------------------------------- conversation routes

// ConversationRoute records where a tracked conversation was placed.
type ConversationRoute struct {
	ConversationID    string
	WorkflowVersionID int64
	OriginNodeID      string
	DestinationFolder string
	UpdatedAt         time.Time
}

// SaveConversationRoute upserts a route. The composite foreign key rejects a
// version that belongs to another user.
func (r *UserRepo) SaveConversationRoute(ctx context.Context, cr ConversationRoute) error {
	if err := r.check(); err != nil {
		return err
	}
	_, err := r.d.exec(ctx, `INSERT INTO conversation_routes (user_id, conversation_id, workflow_version_id, origin_node_id, destination_folder, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, conversation_id) DO UPDATE SET workflow_version_id = excluded.workflow_version_id,
			origin_node_id = excluded.origin_node_id, destination_folder = excluded.destination_folder, updated_at = excluded.updated_at`,
		r.userID, cr.ConversationID, cr.WorkflowVersionID, cr.OriginNodeID, cr.DestinationFolder, r.d.now().UnixMilli())
	return wrap("save conversation route", err)
}

// ConversationRoute loads a route, or ErrNotFound.
func (r *UserRepo) ConversationRoute(ctx context.Context, conversationID string) (ConversationRoute, error) {
	if err := r.check(); err != nil {
		return ConversationRoute{}, err
	}
	var cr ConversationRoute
	var updated sql.NullInt64
	err := r.d.sql.QueryRowContext(ctx, `SELECT conversation_id, workflow_version_id, origin_node_id, destination_folder, updated_at
		FROM conversation_routes WHERE user_id = ? AND conversation_id = ?`, r.userID, conversationID).
		Scan(&cr.ConversationID, &cr.WorkflowVersionID, &cr.OriginNodeID, &cr.DestinationFolder, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationRoute{}, ErrNotFound
	}
	if err != nil {
		return ConversationRoute{}, fmt.Errorf("db: conversation route: %w", err)
	}
	cr.UpdatedAt = fromMillis(updated)
	return cr, nil
}

// DeleteConversationRoute forgets a conversation.
func (r *UserRepo) DeleteConversationRoute(ctx context.Context, conversationID string) error {
	if err := r.check(); err != nil {
		return err
	}
	_, err := r.d.exec(ctx, `DELETE FROM conversation_routes WHERE user_id = ? AND conversation_id = ?`, r.userID, conversationID)
	return wrap("delete conversation route", err)
}

// ----------------------------------------------------- execution intents

// IntentStatus is the execution_intents state machine:
// planned → moving → patching → done, or outcome_unknown.
type IntentStatus string

// Intent states.
const (
	IntentPlanned        IntentStatus = "planned"
	IntentMoving         IntentStatus = "moving"
	IntentPatching       IntentStatus = "patching"
	IntentDone           IntentStatus = "done"
	IntentOutcomeUnknown IntentStatus = "outcome_unknown"
)

// Intent is the durable record written before any Graph mutation.
type Intent struct {
	ImmutableMsgID     string
	WorkflowVersionID  int64
	InternetMessageID  string
	ReceivedAt         time.Time
	PlannedEffectsJSON []byte
	AppliedEffectsJSON []byte
	PreActionJSON      []byte
	Status             IntentStatus
	UpdatedAt          time.Time
}

const intentColumns = `immutable_msg_id, workflow_version_id, internet_message_id, received_at,
	planned_effects_json, applied_effects_json, pre_action_json, status, updated_at`

func scanIntent(row interface{ Scan(...any) error }) (Intent, error) {
	var in Intent
	var received, updated sql.NullInt64
	var planned, applied, pre string
	err := row.Scan(&in.ImmutableMsgID, &in.WorkflowVersionID, &in.InternetMessageID, &received, &planned, &applied, &pre, &in.Status, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Intent{}, ErrNotFound
	}
	if err != nil {
		return Intent{}, fmt.Errorf("db: scan intent: %w", err)
	}
	in.ReceivedAt, in.UpdatedAt = fromMillis(received), fromMillis(updated)
	in.PlannedEffectsJSON, in.AppliedEffectsJSON, in.PreActionJSON = []byte(planned), []byte(applied), []byte(pre)
	return in, nil
}

func jsonOr(b []byte, def string) string {
	if len(b) == 0 {
		return def
	}
	return string(b)
}

// CreateIntent records a planned execution. It is idempotent on
// (user_id, immutable_msg_id, workflow_version_id): created is false when
// the intent already exists, and the existing row is left unchanged.
func (r *UserRepo) CreateIntent(ctx context.Context, in Intent) (created bool, err error) {
	if err := r.check(); err != nil {
		return false, err
	}
	status := in.Status
	if status == "" {
		status = IntentPlanned
	}
	res, err := r.d.exec(ctx, `INSERT INTO execution_intents (user_id, immutable_msg_id, workflow_version_id, internet_message_id,
		received_at, planned_effects_json, applied_effects_json, pre_action_json, status, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, immutable_msg_id, workflow_version_id) DO NOTHING`,
		r.userID, in.ImmutableMsgID, in.WorkflowVersionID, in.InternetMessageID, millis(in.ReceivedAt),
		jsonOr(in.PlannedEffectsJSON, "{}"), jsonOr(in.AppliedEffectsJSON, "{}"), jsonOr(in.PreActionJSON, "{}"),
		string(status), r.d.now().UnixMilli())
	if err != nil {
		return false, fmt.Errorf("db: create intent: %w", err)
	}
	n, err := rowsAffected(res)
	return n == 1, err
}

var allowedIntentTransitions = map[IntentStatus]map[IntentStatus]bool{
	IntentPlanned: {
		IntentMoving:         true,
		IntentPatching:       true,
		IntentDone:           true,
		IntentOutcomeUnknown: true,
	},
	IntentMoving: {
		IntentPatching:       true,
		IntentDone:           true,
		IntentOutcomeUnknown: true,
	},
	IntentPatching: {
		IntentDone:           true,
		IntentOutcomeUnknown: true,
	},
}

// UpdateIntent advances an intent's status and applied effects, enforcing
// legal state transitions (done and outcome_unknown are terminal).
func (r *UserRepo) UpdateIntent(ctx context.Context, immutableMsgID string, workflowVersionID int64, status IntentStatus, appliedEffectsJSON []byte) error {
	if err := r.check(); err != nil {
		return err
	}
	switch status {
	case IntentPlanned, IntentMoving, IntentPatching, IntentDone, IntentOutcomeUnknown:
	default:
		return fmt.Errorf("%w: unknown status %q", ErrInvalidTransition, status)
	}
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var cur string
		err := tx.QueryRowContext(ctx, `SELECT status FROM execution_intents
			WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ?`,
			r.userID, immutableMsgID, workflowVersionID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		curStatus := IntentStatus(cur)
		if !allowedIntentTransitions[curStatus][status] {
			return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, curStatus, status)
		}
		var res sql.Result
		if status == IntentOutcomeUnknown {
			res, err = tx.ExecContext(ctx, `UPDATE execution_intents SET status = ?, applied_effects_json = ?, planned_effects_json = '{}', updated_at = ?
				WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ? AND status = ?`,
				string(status), jsonOr(appliedEffectsJSON, "{}"), r.d.now().UnixMilli(), r.userID, immutableMsgID, workflowVersionID, cur)
		} else {
			res, err = tx.ExecContext(ctx, `UPDATE execution_intents SET status = ?, applied_effects_json = ?, updated_at = ?
				WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ? AND status = ?`,
				string(status), jsonOr(appliedEffectsJSON, "{}"), r.d.now().UnixMilli(), r.userID, immutableMsgID, workflowVersionID, cur)
		}
		if err != nil {
			return err
		}
		return requireRow(res)
	})
	return wrap("update intent", err)
}

// UpdateIntentPlannedEffects updates planned_effects_json on an open planned or
// moving intent (for example, persisting a refreshed destination folder ID
// before retrying a Graph move).
func (r *UserRepo) UpdateIntentPlannedEffects(ctx context.Context, immutableMsgID string, workflowVersionID int64, plannedEffectsJSON []byte) error {
	if err := r.check(); err != nil {
		return err
	}
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var cur string
		err := tx.QueryRowContext(ctx, `SELECT status FROM execution_intents
			WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ?`,
			r.userID, immutableMsgID, workflowVersionID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		curStatus := IntentStatus(cur)
		if curStatus != IntentPlanned && curStatus != IntentMoving {
			return fmt.Errorf("%w: cannot update planned effects in status %s", ErrInvalidTransition, curStatus)
		}
		res, err := tx.ExecContext(ctx, `UPDATE execution_intents SET planned_effects_json = ?, updated_at = ?
			WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ? AND status = ?`,
			jsonOr(plannedEffectsJSON, "{}"), r.d.now().UnixMilli(), r.userID, immutableMsgID, workflowVersionID, cur)
		if err != nil {
			return err
		}
		return requireRow(res)
	})
	return wrap("update intent planned effects", err)
}

// CompleteIntentInput carries the atomic writes performed when a live
// execution intent finishes.
type CompleteIntentInput struct {
	ImmutableMsgID     string
	WorkflowVersionID  int64
	AppliedEffectsJSON []byte
	Decision           Decision
	Route              *ConversationRoute
	ClearFailureScope  string
	Deliveries         []NewIntegrationDelivery
}

// CompleteIntentWithDecision atomically transitions an open intent to
// IntentDone (scrubbing planned_effects_json), inserts its live Decision
// idempotently for (user_id, immutable_msg_id, workflow_version_id), queues
// integration outbox deliveries for that decision, optionally upserts the
// ConversationRoute, and optionally clears the failure record.
// If any write fails, the entire transaction rolls back so the intent stays open.
func (r *UserRepo) CompleteIntentWithDecision(ctx context.Context, in CompleteIntentInput) error {
	if err := r.check(); err != nil {
		return err
	}
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var cur string
		err := tx.QueryRowContext(ctx, `SELECT status FROM execution_intents
			WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ?`,
			r.userID, in.ImmutableMsgID, in.WorkflowVersionID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		curStatus := IntentStatus(cur)
		if !allowedIntentTransitions[curStatus][IntentDone] {
			return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, curStatus, IntentDone)
		}
		nowMs := r.d.now().UnixMilli()
		res, err := tx.ExecContext(ctx, `UPDATE execution_intents SET status = ?, applied_effects_json = ?, planned_effects_json = '{}', updated_at = ?
			WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ? AND status = ?`,
			string(IntentDone), jsonOr(in.AppliedEffectsJSON, "{}"), nowMs,
			r.userID, in.ImmutableMsgID, in.WorkflowVersionID, cur)
		if err != nil {
			return err
		}
		if err := requireRow(res); err != nil {
			return err
		}

		// Exact idempotent lookup inside the IMMEDIATE write transaction.
		var decisionID int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM decisions
			WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ? AND dry_run = 0
			ORDER BY id LIMIT 1`,
			r.userID, in.ImmutableMsgID, in.WorkflowVersionID).Scan(&decisionID)
		if errors.Is(err, sql.ErrNoRows) {
			dc := in.Decision
			decided := dc.DecidedAt
			if decided.IsZero() {
				decided = r.d.now()
			}
			wfVerID := dc.WorkflowVersionID
			if wfVerID == 0 {
				wfVerID = in.WorkflowVersionID
			}
			if err := tx.QueryRowContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, final_immutable_msg_id, internet_message_id,
				conversation_id, workflow_version_id, sender, subject, received_at, trace_json, destination_folder, pre_action_json,
				decider_provider, decider_model, input_tokens, output_tokens, dry_run, source, decided_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
				r.userID, in.ImmutableMsgID, dc.FinalImmutableMsgID, dc.InternetMessageID, dc.ConversationID,
				nullInt(wfVerID), dc.Sender, dc.Subject, millis(dc.ReceivedAt), jsonOr(dc.TraceJSON, "{}"),
				dc.DestinationFolder, jsonOr(dc.PreActionJSON, "{}"), dc.DeciderProvider, dc.DeciderModel,
				dc.InputTokens, dc.OutputTokens, 0, dc.Source, decided.UnixMilli()).Scan(&decisionID); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		for _, dl := range in.Deliveries {
			var connStatus string
			err := tx.QueryRowContext(ctx, `SELECT status FROM integration_connections WHERE user_id = ? AND id = ?`,
				r.userID, dl.ConnectionID).Scan(&connStatus)
			if errors.Is(err, sql.ErrNoRows) {
				slog.Default().Error("db: skip integration delivery for missing connection",
					"user_id", r.userID, "connection_id", dl.ConnectionID, "node_id", dl.NodeID)
				continue
			}
			if err != nil {
				return err
			}
			delID := dl.ID
			if delID == "" {
				delID, err = NewPrefixedID("del")
				if err != nil {
					return err
				}
			}
			status := DeliveryPending
			payload := nonNilBytes(dl.PayloadCiphertext)
			lastErr := ""
			if connStatus == string(ConnDeleted) {
				status = DeliveryFailed
				payload = []byte{}
				lastErr = "connection deleted"
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO integration_deliveries
				(id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id,
				conversation_id, payload_ciphertext, status, attempts, next_attempt_at, last_error, external_url, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, '', ?, ?)
				ON CONFLICT (user_id, immutable_msg_id, workflow_version_id, node_id) DO NOTHING`,
				delID, r.userID, decisionID, in.ImmutableMsgID, in.WorkflowVersionID, dl.NodeID, dl.ConnectionID,
				dl.ConversationID, payload, string(status), nowMs, lastErr, nowMs, nowMs); err != nil {
				return err
			}
		}

		if in.Route != nil {
			cr := in.Route
			if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_routes (user_id, conversation_id, workflow_version_id, origin_node_id, destination_folder, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (user_id, conversation_id) DO UPDATE SET workflow_version_id = excluded.workflow_version_id,
					origin_node_id = excluded.origin_node_id, destination_folder = excluded.destination_folder, updated_at = excluded.updated_at`,
				r.userID, cr.ConversationID, cr.WorkflowVersionID, cr.OriginNodeID, cr.DestinationFolder, nowMs); err != nil {
				return err
			}
		}

		if in.ClearFailureScope != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM failures WHERE user_id = ? AND scope = ? AND immutable_msg_id = ?`,
				r.userID, in.ClearFailureScope, in.ImmutableMsgID); err != nil {
				return err
			}
		}
		return nil
	})
	return wrap("complete intent with decision", err)
}

// Intent loads one intent.
func (r *UserRepo) Intent(ctx context.Context, immutableMsgID string, workflowVersionID int64) (Intent, error) {
	if err := r.check(); err != nil {
		return Intent{}, err
	}
	return scanIntent(r.d.sql.QueryRowContext(ctx, `SELECT `+intentColumns+` FROM execution_intents
		WHERE user_id = ? AND immutable_msg_id = ? AND workflow_version_id = ?`, r.userID, immutableMsgID, workflowVersionID))
}

// ListOpenIntents returns intents still planned, moving, or patching, oldest
// first, for startup and pre-delta reconciliation.
func (r *UserRepo) ListOpenIntents(ctx context.Context) ([]Intent, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	rows, err := r.d.sql.QueryContext(ctx, `SELECT `+intentColumns+` FROM execution_intents
		WHERE user_id = ? AND status IN ('planned', 'moving', 'patching') ORDER BY updated_at, immutable_msg_id`, r.userID)
	if err != nil {
		return nil, fmt.Errorf("db: list open intents: %w", err)
	}
	defer rows.Close()
	var out []Intent
	for rows.Next() {
		in, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// UserIDsWithOpenIntents lists users needing reconciliation, including users
// who have since turned sorting off.
func (d *DB) UserIDsWithOpenIntents(ctx context.Context) ([]string, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT DISTINCT user_id FROM execution_intents
		WHERE status IN ('planned', 'moving', 'patching') ORDER BY user_id`)
	if err != nil {
		return nil, fmt.Errorf("db: users with open intents: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("db: users with open intents: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------- decisions

// Decision is one Activity Log row.
type Decision struct {
	ID                  int64
	ImmutableMsgID      string
	FinalImmutableMsgID string
	InternetMessageID   string
	ConversationID      string
	WorkflowVersionID   int64 // 0 = none
	Sender              string
	Subject             string
	ReceivedAt          time.Time
	TraceJSON           []byte
	DestinationFolder   string
	PreActionJSON       []byte
	DeciderProvider     string
	DeciderModel        string
	InputTokens         int64
	OutputTokens        int64
	DryRun              bool
	Source              string
	RestoredAt          time.Time
	DecidedAt           time.Time
}

const decisionColumns = `id, immutable_msg_id, final_immutable_msg_id, internet_message_id, conversation_id,
	COALESCE(workflow_version_id, 0), sender, subject, received_at, trace_json, destination_folder, pre_action_json,
	decider_provider, decider_model, input_tokens, output_tokens, dry_run, source, restored_at, decided_at`

func scanDecision(row interface{ Scan(...any) error }) (Decision, error) {
	var dc Decision
	var received, restored, decided sql.NullInt64
	var trace, pre string
	err := row.Scan(&dc.ID, &dc.ImmutableMsgID, &dc.FinalImmutableMsgID, &dc.InternetMessageID, &dc.ConversationID,
		&dc.WorkflowVersionID, &dc.Sender, &dc.Subject, &received, &trace, &dc.DestinationFolder, &pre,
		&dc.DeciderProvider, &dc.DeciderModel, &dc.InputTokens, &dc.OutputTokens, &dc.DryRun, &dc.Source, &restored, &decided)
	if errors.Is(err, sql.ErrNoRows) {
		return Decision{}, ErrNotFound
	}
	if err != nil {
		return Decision{}, fmt.Errorf("db: scan decision: %w", err)
	}
	dc.ReceivedAt, dc.RestoredAt, dc.DecidedAt = fromMillis(received), fromMillis(restored), fromMillis(decided)
	dc.TraceJSON, dc.PreActionJSON = []byte(trace), []byte(pre)
	return dc, nil
}

// InsertDecision appends an Activity Log row and returns its ID. DecidedAt
// defaults to now.
func (r *UserRepo) InsertDecision(ctx context.Context, dc Decision) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	decided := dc.DecidedAt
	if decided.IsZero() {
		decided = r.d.now()
	}
	var id int64
	done := r.d.beginWrite()
	defer done()
	err := r.d.sql.QueryRowContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, final_immutable_msg_id, internet_message_id,
		conversation_id, workflow_version_id, sender, subject, received_at, trace_json, destination_folder, pre_action_json,
		decider_provider, decider_model, input_tokens, output_tokens, dry_run, source, decided_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		r.userID, dc.ImmutableMsgID, dc.FinalImmutableMsgID, dc.InternetMessageID, dc.ConversationID,
		nullInt(dc.WorkflowVersionID), dc.Sender, dc.Subject, millis(dc.ReceivedAt), jsonOr(dc.TraceJSON, "{}"),
		dc.DestinationFolder, jsonOr(dc.PreActionJSON, "{}"), dc.DeciderProvider, dc.DeciderModel,
		dc.InputTokens, dc.OutputTokens, boolInt(dc.DryRun), dc.Source, decided.UnixMilli()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("db: insert decision: %w", err)
	}
	return id, nil
}

// Decision loads one of the user's decisions.
func (r *UserRepo) Decision(ctx context.Context, id int64) (Decision, error) {
	if err := r.check(); err != nil {
		return Decision{}, err
	}
	return scanDecision(r.d.sql.QueryRowContext(ctx, `SELECT `+decisionColumns+` FROM decisions WHERE id = ? AND user_id = ?`, id, r.userID))
}

// MarkDecisionRestored stamps restored_at after Bulk Undo. It only changes
// a row that is not yet restored.
func (r *UserRepo) MarkDecisionRestored(ctx context.Context, id int64) error {
	if err := r.check(); err != nil {
		return err
	}
	res, err := r.d.exec(ctx, `UPDATE decisions SET restored_at = ? WHERE id = ? AND user_id = ? AND restored_at IS NULL`,
		r.d.now().UnixMilli(), id, r.userID)
	if err != nil {
		return fmt.Errorf("db: mark restored: %w", err)
	}
	return requireRow(res)
}

// DecisionSort names a sortable Activity Log column.
type DecisionSort string

// Sortable columns.
const (
	SortDecidedAt   DecisionSort = "decided_at"
	SortReceivedAt  DecisionSort = "received_at"
	SortSender      DecisionSort = "sender"
	SortSubject     DecisionSort = "subject"
	SortDestination DecisionSort = "destination_folder"
)

// decisionSortColumns is the ORDER BY allowlist; user input never reaches SQL
// except through this map.
var decisionSortColumns = map[DecisionSort]string{
	SortDecidedAt:   "decided_at",
	SortReceivedAt:  "received_at",
	SortSender:      "sender",
	SortSubject:     "subject",
	SortDestination: "destination_folder",
}

// DecisionQuery filters the Activity Log.
type DecisionQuery struct {
	Sort           DecisionSort // unknown or empty sorts by decided_at
	Ascending      bool         // default newest/largest first
	Search         string       // literal substring of sender, subject, or destination
	Since          time.Time
	UnrestoredOnly bool
	LiveOnly       bool // exclude dry-run rows
	Limit          int  // default 100, max 1000
	Offset         int
}

func buildDecisionWhere(userID string, q DecisionQuery) (string, []any) {
	where := []string{"user_id = ?"}
	args := []any{userID}
	if q.Search != "" {
		pattern := "%" + escapeLike(q.Search) + "%"
		where = append(where, `(sender LIKE ? ESCAPE '\' OR subject LIKE ? ESCAPE '\' OR destination_folder LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern, pattern)
	}
	if !q.Since.IsZero() {
		where = append(where, "decided_at >= ?")
		args = append(args, q.Since.UnixMilli())
	}
	if q.UnrestoredOnly {
		where = append(where, "restored_at IS NULL")
	}
	if q.LiveOnly {
		where = append(where, "dry_run = 0")
	}
	return strings.Join(where, " AND "), args
}

// CountDecisions returns the total count of Activity Log rows matching q.
func (r *UserRepo) CountDecisions(ctx context.Context, q DecisionQuery) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	whereSQL, args := buildDecisionWhere(r.userID, q)
	var total int64
	if err := r.d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE `+whereSQL, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("db: count decisions: %w", err)
	}
	return total, nil
}

// ListDecisions queries the user's Activity Log.
func (r *UserRepo) ListDecisions(ctx context.Context, q DecisionQuery) ([]Decision, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	column, ok := decisionSortColumns[q.Sort]
	if !ok {
		column = decisionSortColumns[SortDecidedAt]
	}
	dir := "DESC"
	if q.Ascending {
		dir = "ASC"
	}
	whereSQL, args := buildDecisionWhere(r.userID, q)
	limit := q.Limit
	if limit <= 0 {
		limit = defaultDecisionLimit
	}
	limit = min(limit, maxDecisionLimit)
	args = append(args, limit, max(q.Offset, 0))

	query := `SELECT ` + decisionColumns + ` FROM decisions WHERE ` + whereSQL +
		` ORDER BY ` + column + ` ` + dir + `, id ` + dir + ` LIMIT ? OFFSET ?`
	rows, err := r.d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list decisions: %w", err)
	}
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		dc, err := scanDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, dc)
	}
	return out, rows.Err()
}

// -------------------------------------------------------------- failures

// FailureKind separates poison messages from outage deferrals.
type FailureKind string

// Failure kinds.
const (
	FailurePoison   FailureKind = "poison"
	FailureDeferred FailureKind = "deferred"
)

// Failure is a per-message retry record.
type Failure struct {
	Scope          string
	ImmutableMsgID string
	Kind           FailureKind
	Attempts       int
	LastError      string
	NextRetryAt    time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// RecordFailure upserts a failure, incrementing attempts, and returns the
// new attempt count. LastError is truncated; callers must not pass message
// bodies, subjects, or tokens in it.
func (r *UserRepo) RecordFailure(ctx context.Context, f Failure) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	if f.Kind != FailurePoison && f.Kind != FailureDeferred {
		return 0, fmt.Errorf("db: unknown failure kind %q", f.Kind)
	}
	now := r.d.now().UnixMilli()
	var attempts int
	done := r.d.beginWrite()
	defer done()
	err := r.d.sql.QueryRowContext(ctx, `INSERT INTO failures (user_id, scope, immutable_msg_id, kind, attempts, last_error, next_retry_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?)
		ON CONFLICT (user_id, scope, immutable_msg_id) DO UPDATE SET kind = excluded.kind, attempts = failures.attempts + 1,
			last_error = excluded.last_error, next_retry_at = excluded.next_retry_at, updated_at = excluded.updated_at
		RETURNING attempts`,
		r.userID, f.Scope, f.ImmutableMsgID, string(f.Kind), truncateRunes(f.LastError, maxLastErrorRunes), millis(f.NextRetryAt), now, now).Scan(&attempts)
	if err != nil {
		return 0, fmt.Errorf("db: record failure: %w", err)
	}
	return attempts, nil
}

// Failure loads one failure record.
func (r *UserRepo) Failure(ctx context.Context, scope, immutableMsgID string) (Failure, error) {
	if err := r.check(); err != nil {
		return Failure{}, err
	}
	rows, err := r.queryFailures(ctx, `AND scope = ? AND immutable_msg_id = ?`, scope, immutableMsgID)
	if err != nil {
		return Failure{}, err
	}
	if len(rows) == 0 {
		return Failure{}, ErrNotFound
	}
	return rows[0], nil
}

// ClearFailure deletes a failure record after success or abandonment.
func (r *UserRepo) ClearFailure(ctx context.Context, scope, immutableMsgID string) error {
	if err := r.check(); err != nil {
		return err
	}
	_, err := r.d.exec(ctx, `DELETE FROM failures WHERE user_id = ? AND scope = ? AND immutable_msg_id = ?`, r.userID, scope, immutableMsgID)
	return wrap("clear failure", err)
}

// ListDueDeferred returns deferred messages whose retry time has come.
func (r *UserRepo) ListDueDeferred(ctx context.Context) ([]Failure, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	return r.queryFailures(ctx, `AND kind = 'deferred' AND (next_retry_at IS NULL OR next_retry_at <= ?)`, r.d.now().UnixMilli())
}

func (r *UserRepo) queryFailures(ctx context.Context, where string, args ...any) ([]Failure, error) {
	rows, err := r.d.sql.QueryContext(ctx, `SELECT scope, immutable_msg_id, kind, attempts, last_error, next_retry_at, created_at, updated_at
		FROM failures WHERE user_id = ? `+where+` ORDER BY updated_at, immutable_msg_id`, append([]any{r.userID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("db: list failures: %w", err)
	}
	defer rows.Close()
	var out []Failure
	for rows.Next() {
		var f Failure
		var next, created, updated sql.NullInt64
		if err := rows.Scan(&f.Scope, &f.ImmutableMsgID, &f.Kind, &f.Attempts, &f.LastError, &next, &created, &updated); err != nil {
			return nil, fmt.Errorf("db: list failures: %w", err)
		}
		f.NextRetryAt, f.CreatedAt, f.UpdatedAt = fromMillis(next), fromMillis(created), fromMillis(updated)
		out = append(out, f)
	}
	return out, rows.Err()
}
