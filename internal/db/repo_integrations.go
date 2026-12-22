package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Integration limits and retention.
const (
	MaxActiveConnectionsPerUser = 25
	MaxPendingDeliveriesPerUser = 200
	DeliveryPayloadTTL          = 24 * time.Hour

	maxInFlightPerConnection = 1
	maxInFlightPerUser       = 2
	jiraRecoveryDelay        = 30 * time.Second
	maxReplyTargetIDBytes    = 512
	maxReplyTargetIDs        = 64
)

// ConnectionStatus is the integration_connections lifecycle state.
type ConnectionStatus string

const (
	ConnActive  ConnectionStatus = "active"
	ConnPaused  ConnectionStatus = "paused"
	ConnDeleted ConnectionStatus = "deleted"
)

// DeliveryStatus is the integration_deliveries outbox state.
type DeliveryStatus string

const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliverySending   DeliveryStatus = "sending"
	DeliveryDelivered DeliveryStatus = "delivered"
	DeliveryFailed    DeliveryStatus = "failed"
)

// IntegrationConnection is one user-owned integration connection row.
type IntegrationConnection struct {
	ID                string
	UserID            string
	Provider          string
	Name              string
	ConfigJSON        []byte
	SecretsCiphertext []byte
	Status            ConnectionStatus
	ConsecutiveErrors int
	LastError         string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// CreateConnectionInput describes a new integration connection.
type CreateConnectionInput struct {
	ID                string
	Provider          string
	Name              string
	ConfigJSON        []byte
	SecretsCiphertext []byte
}

// UpdateConnectionInput updates an existing non-deleted connection.
// An empty SecretsCiphertext leaves the stored ciphertext unchanged.
type UpdateConnectionInput struct {
	Name              string
	ConfigJSON        []byte
	SecretsCiphertext []byte
	ClearErrors       bool
}

// IntegrationDelivery is one durable integration outbox row.
type IntegrationDelivery struct {
	ID                string
	UserID            string
	DecisionID        int64
	ImmutableMsgID    string
	WorkflowVersionID int64
	NodeID            string
	ConnectionID      string
	ConversationID    string
	DeliveryKind      string
	TargetIssueKey    string
	PayloadCiphertext []byte
	Status            DeliveryStatus
	Attempts          int
	NextAttemptAt     time.Time
	EverClaimed       bool
	LastError         string
	ExternalURL       string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// NewIntegrationDelivery describes an outbox row queued with a completed intent.
type NewIntegrationDelivery struct {
	ID                string
	NodeID            string
	ConnectionID      string
	ConversationID    string
	PayloadCiphertext []byte
}

// IntegrationThreadLink binds an email conversation to a Jira/JSM issue created
// by a specific workflow node and connection.
type IntegrationThreadLink struct {
	UserID            string
	ConversationID    string
	ConnectionID      string
	ProjectKey        string
	OriginNodeID      string
	Origin            string
	IssueKey          string
	IsJSM             bool
	RootInternetMsgID string
	LastInternetMsgID string
	UpdatedAt         time.Time
}

// IntegrationThreadLinkUpsert describes a thread link to record atomically when
// a Jira/JSM delivery completes.
type IntegrationThreadLinkUpsert struct {
	ConversationID string
	ConnectionID   string
	ProjectKey     string
	OriginNodeID   string
	Origin         string
	IssueKey       string
	IsJSM          bool
	InternetMsgID  string
}

// ClaimedDelivery pairs a claimed outbox row with its active connection.
type ClaimedDelivery struct {
	Delivery   IntegrationDelivery
	Connection IntegrationConnection
}

const connectionColumns = `id, user_id, provider, name, config_json, secrets_ciphertext, status,
	consecutive_errors, last_error, created_at, updated_at`

const deliveryColumns = `id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id,
	connection_id, conversation_id, delivery_kind, target_issue_key, payload_ciphertext, status, attempts,
	next_attempt_at, ever_claimed, last_error, external_url, created_at, updated_at`

// NewPrefixedID generates a 128-bit random identifier formatted as <prefix>_<32 lowercase hex>.
func NewPrefixedID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("db: generate %s id: %w", prefix, err)
	}
	return prefix + "_" + hex.EncodeToString(b[:]), nil
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

func scanConnection(row interface{ Scan(...any) error }) (IntegrationConnection, error) {
	var c IntegrationConnection
	var cfg, status string
	var secrets []byte
	var created, updated sql.NullInt64
	err := row.Scan(&c.ID, &c.UserID, &c.Provider, &c.Name, &cfg, &secrets, &status,
		&c.ConsecutiveErrors, &c.LastError, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return IntegrationConnection{}, ErrNotFound
	}
	if err != nil {
		return IntegrationConnection{}, fmt.Errorf("db: scan connection: %w", err)
	}
	c.ConfigJSON = []byte(cfg)
	c.SecretsCiphertext = nonNilBytes(secrets)
	c.Status = ConnectionStatus(status)
	c.CreatedAt = fromMillis(created)
	c.UpdatedAt = fromMillis(updated)
	return c, nil
}

func scanDelivery(row interface{ Scan(...any) error }) (IntegrationDelivery, error) {
	var dl IntegrationDelivery
	var payload []byte
	var status string
	var nextAttempt, created, updated sql.NullInt64
	err := row.Scan(&dl.ID, &dl.UserID, &dl.DecisionID, &dl.ImmutableMsgID, &dl.WorkflowVersionID, &dl.NodeID,
		&dl.ConnectionID, &dl.ConversationID, &dl.DeliveryKind, &dl.TargetIssueKey, &payload, &status,
		&dl.Attempts, &nextAttempt, &dl.EverClaimed, &dl.LastError, &dl.ExternalURL,
		&created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return IntegrationDelivery{}, ErrNotFound
	}
	if err != nil {
		return IntegrationDelivery{}, fmt.Errorf("db: scan delivery: %w", err)
	}
	dl.PayloadCiphertext = nonNilBytes(payload)
	dl.Status = DeliveryStatus(status)
	dl.NextAttemptAt = fromMillis(nextAttempt)
	dl.CreatedAt = fromMillis(created)
	dl.UpdatedAt = fromMillis(updated)
	return dl, nil
}

// CreateConnection creates a new active connection for the user, enforcing MaxActiveConnectionsPerUser.
func (r *UserRepo) CreateConnection(ctx context.Context, in CreateConnectionInput) (IntegrationConnection, error) {
	if err := r.check(); err != nil {
		return IntegrationConnection{}, err
	}
	id := in.ID
	if id == "" {
		var err error
		id, err = NewPrefixedID("conn")
		if err != nil {
			return IntegrationConnection{}, err
		}
	}
	var out IntegrationConnection
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var activeCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_connections WHERE user_id = ? AND status != 'deleted'`,
			r.userID).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount >= MaxActiveConnectionsPerUser {
			return ErrTooManyConnections
		}
		now := r.d.now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `INSERT INTO integration_connections
			(id, user_id, provider, name, config_json, secrets_ciphertext, status, consecutive_errors, last_error, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 'active', 0, '', ?, ?)`,
			id, r.userID, in.Provider, in.Name, jsonOr(in.ConfigJSON, "{}"), nonNilBytes(in.SecretsCiphertext), now, now); err != nil {
			return err
		}
		var err error
		out, err = scanConnection(tx.QueryRowContext(ctx, `SELECT `+connectionColumns+` FROM integration_connections WHERE id = ? AND user_id = ?`,
			id, r.userID))
		return err
	})
	if err != nil {
		return IntegrationConnection{}, wrap("create connection", err)
	}
	return out, nil
}

// ListConnections returns all non-deleted connections owned by the user.
func (r *UserRepo) ListConnections(ctx context.Context) ([]IntegrationConnection, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	rows, err := r.d.sql.QueryContext(ctx, `SELECT `+connectionColumns+` FROM integration_connections
		WHERE user_id = ? AND status != 'deleted' ORDER BY created_at, id`, r.userID)
	if err != nil {
		return nil, fmt.Errorf("db: list connections: %w", err)
	}
	defer rows.Close()
	var out []IntegrationConnection
	for rows.Next() {
		c, err := scanConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListConnectionsByIDs returns owned connections matching ids, including soft-deleted rows.
func (r *UserRepo) ListConnectionsByIDs(ctx context.Context, ids []string) ([]IntegrationConnection, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []IntegrationConnection{}, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, r.userID)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := `SELECT ` + connectionColumns + ` FROM integration_connections
		WHERE user_id = ? AND id IN (` + strings.Join(placeholders, ",") + `) ORDER BY id`
	rows, err := r.d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list connections by ids: %w", err)
	}
	defer rows.Close()
	var out []IntegrationConnection
	for rows.Next() {
		c, err := scanConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetConnection loads one connection owned by the user, including soft-deleted rows.
func (r *UserRepo) GetConnection(ctx context.Context, id string) (IntegrationConnection, error) {
	if err := r.check(); err != nil {
		return IntegrationConnection{}, err
	}
	return scanConnection(r.d.sql.QueryRowContext(ctx, `SELECT `+connectionColumns+` FROM integration_connections
		WHERE id = ? AND user_id = ?`, id, r.userID))
}

// UpdateConnection updates name, config, and optionally secrets and error state on a non-deleted connection.
// Changing json_extract(config_json, '$.origin') purges thread links for that connection in the same transaction.
func (r *UserRepo) UpdateConnection(ctx context.Context, id string, in UpdateConnectionInput) (IntegrationConnection, error) {
	if err := r.check(); err != nil {
		return IntegrationConnection{}, err
	}
	var out IntegrationConnection
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var oldOrigin sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT json_extract(config_json, '$.origin')
			FROM integration_connections
			WHERE id = ? AND user_id = ? AND status != 'deleted'`, id, r.userID).Scan(&oldOrigin)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		now := r.d.now().UnixMilli()
		set := []string{"name = ?", "config_json = ?", "updated_at = ?"}
		args := []any{in.Name, jsonOr(in.ConfigJSON, "{}"), now}
		if len(in.SecretsCiphertext) > 0 {
			set = append(set, "secrets_ciphertext = ?")
			args = append(args, in.SecretsCiphertext)
		}
		if in.ClearErrors {
			set = append(set, "consecutive_errors = 0", "last_error = ''")
		}
		args = append(args, id, r.userID)
		var newOrigin sql.NullString
		err = tx.QueryRowContext(ctx, `UPDATE integration_connections SET `+strings.Join(set, ", ")+`
			WHERE id = ? AND user_id = ? AND status != 'deleted'
			RETURNING json_extract(config_json, '$.origin')`, args...).Scan(&newOrigin)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if oldOrigin != newOrigin {
			if _, err := tx.ExecContext(ctx, `DELETE FROM integration_thread_links
				WHERE user_id = ? AND connection_id = ?`, r.userID, id); err != nil {
				return err
			}
		}
		out, err = scanConnection(tx.QueryRowContext(ctx, `SELECT `+connectionColumns+` FROM integration_connections
			WHERE id = ? AND user_id = ?`, id, r.userID))
		return err
	})
	if err != nil {
		return IntegrationConnection{}, wrap("update connection", err)
	}
	return out, nil
}

// SetConnectionStatus toggles a non-deleted connection between active and paused.
func (r *UserRepo) SetConnectionStatus(ctx context.Context, id string, status ConnectionStatus, resetErrors bool) error {
	if err := r.check(); err != nil {
		return err
	}
	if status != ConnActive && status != ConnPaused {
		return fmt.Errorf("db: invalid connection status %q", status)
	}
	now := r.d.now().UnixMilli()
	var (
		res sql.Result
		err error
	)
	if resetErrors {
		res, err = r.d.exec(ctx, `UPDATE integration_connections
			SET status = ?, consecutive_errors = 0, last_error = '', updated_at = ?
			WHERE id = ? AND user_id = ? AND status != 'deleted'`,
			string(status), now, id, r.userID)
	} else {
		res, err = r.d.exec(ctx, `UPDATE integration_connections
			SET status = ?, updated_at = ?
			WHERE id = ? AND user_id = ? AND status != 'deleted'`,
			string(status), now, id, r.userID)
	}
	if err != nil {
		return fmt.Errorf("db: set connection status: %w", err)
	}
	return requireRow(res)
}

// UpdateConnectionConfigIfUnchanged updates config_json and updated_at only if
// the connection is still non-deleted and its updated_at equals expectedUpdatedAt.
func (r *UserRepo) UpdateConnectionConfigIfUnchanged(ctx context.Context, connID string, expectedUpdatedAt time.Time, configJSON []byte) (bool, error) {
	if err := r.check(); err != nil {
		return false, err
	}
	res, err := r.d.exec(ctx, `UPDATE integration_connections
		SET config_json = ?, updated_at = ?
		WHERE user_id = ? AND id = ? AND status != 'deleted' AND updated_at = ?`,
		jsonOr(configJSON, "{}"), r.d.now().UnixMilli(), r.userID, connID, expectedUpdatedAt.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("db: update connection config: %w", err)
	}
	n, err := rowsAffected(res)
	return n == 1, err
}

// SoftDeleteConnection wipes secrets and config, marks the connection deleted,
// fails any still-pending deliveries, and purges thread links for that connection in one transaction.
func (r *UserRepo) SoftDeleteConnection(ctx context.Context, id string) error {
	if err := r.check(); err != nil {
		return err
	}
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		now := r.d.now().UnixMilli()
		res, err := tx.ExecContext(ctx, `UPDATE integration_connections
			SET status = 'deleted', secrets_ciphertext = x'', config_json = '{}', updated_at = ?
			WHERE id = ? AND user_id = ? AND status != 'deleted'`,
			now, id, r.userID)
		if err != nil {
			return err
		}
		if err := requireRow(res); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE integration_deliveries
			SET status = 'failed', payload_ciphertext = x'', last_error = 'connection deleted', updated_at = ?
			WHERE user_id = ? AND connection_id = ? AND status = 'pending'`,
			now, r.userID, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM integration_thread_links
			WHERE user_id = ? AND connection_id = ?`,
			r.userID, id)
		return err
	})
	return wrap("soft delete connection", err)
}

// PauseAllForUser pauses all active connections owned by the user.
func (r *UserRepo) PauseAllForUser(ctx context.Context) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	res, err := r.d.exec(ctx, `UPDATE integration_connections
		SET status = 'paused', updated_at = ?
		WHERE user_id = ? AND status = 'active'`,
		r.d.now().UnixMilli(), r.userID)
	if err != nil {
		return 0, fmt.Errorf("db: pause all connections for user: %w", err)
	}
	return rowsAffected(res)
}

// ListDeliveriesForDecisions loads deliveries for the given decision IDs owned by the user.
func (r *UserRepo) ListDeliveriesForDecisions(ctx context.Context, decisionIDs []int64) (map[int64][]IntegrationDelivery, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	out := map[int64][]IntegrationDelivery{}
	if len(decisionIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(decisionIDs))
	args := make([]any, 0, len(decisionIDs)+1)
	args = append(args, r.userID)
	for i, id := range decisionIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := `SELECT ` + deliveryColumns + ` FROM integration_deliveries
		WHERE user_id = ? AND decision_id IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY decision_id, created_at, id`
	rows, err := r.d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list deliveries for decisions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		dl, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out[dl.DecisionID] = append(out[dl.DecisionID], dl)
	}
	return out, rows.Err()
}

// CountUserDeliveriesSince counts deliveries attempted at or after since for the user.
func (r *UserRepo) CountUserDeliveriesSince(ctx context.Context, since time.Time) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	var count int64
	if err := r.d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries
		WHERE user_id = ? AND attempts > 0 AND last_attempted_at >= ?`, r.userID, since.UnixMilli()).Scan(&count); err != nil {
		return 0, fmt.Errorf("db: count user deliveries since: %w", err)
	}
	return count, nil
}

// CountPendingDeliveries counts pending and sending deliveries for the user.
func (r *UserRepo) CountPendingDeliveries(ctx context.Context) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	var count int64
	if err := r.d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries
		WHERE user_id = ? AND status IN ('pending', 'sending')`, r.userID).Scan(&count); err != nil {
		return 0, fmt.Errorf("db: count pending deliveries: %w", err)
	}
	return count, nil
}

// GetThreadLink loads the thread link for (user, conversation, connection, project, originNode), or ErrNotFound.
func (r *UserRepo) GetThreadLink(ctx context.Context, connID, projectKey, originNodeID, conversationID string) (IntegrationThreadLink, error) {
	if err := r.check(); err != nil {
		return IntegrationThreadLink{}, err
	}
	var link IntegrationThreadLink
	var updated sql.NullInt64
	err := r.d.sql.QueryRowContext(ctx, `SELECT user_id, conversation_id, connection_id, project_key, origin_node_id,
		origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at
		FROM integration_thread_links
		WHERE user_id = ? AND conversation_id = ? AND connection_id = ? AND project_key = ? AND origin_node_id = ?`,
		r.userID, conversationID, connID, projectKey, originNodeID).Scan(
		&link.UserID, &link.ConversationID, &link.ConnectionID, &link.ProjectKey, &link.OriginNodeID,
		&link.Origin, &link.IssueKey, &link.IsJSM, &link.RootInternetMsgID, &link.LastInternetMsgID, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IntegrationThreadLink{}, ErrNotFound
	}
	if err != nil {
		return IntegrationThreadLink{}, fmt.Errorf("db: get thread link: %w", err)
	}
	link.UpdatedAt = fromMillis(updated)
	return link, nil
}

const listThreadFollowUpNodesSQL = `WITH targets(mid) AS (SELECT value FROM json_each(?))
	SELECT l.origin_node_id AS node_id
	FROM integration_thread_links l
	JOIN integration_connections c ON c.user_id = l.user_id AND c.id = l.connection_id
	WHERE l.user_id = ? AND l.conversation_id = ? AND c.status = 'active'
		AND (
			LOWER(TRIM(l.root_internet_msg_id)) IN (SELECT mid FROM targets)
			OR LOWER(TRIM(l.last_internet_msg_id)) IN (SELECT mid FROM targets)
		)
	UNION
	SELECT d.node_id AS node_id
	FROM integration_deliveries d
	JOIN integration_connections c ON c.user_id = d.user_id AND c.id = d.connection_id
	JOIN decisions dec ON dec.user_id = d.user_id AND dec.id = d.decision_id
	WHERE d.user_id = ? AND d.conversation_id = ? AND d.conversation_id != ''
		AND c.status = 'active'
		AND LOWER(TRIM(dec.internet_message_id)) IN (SELECT mid FROM targets)
		AND (
			d.status IN ('pending', 'sending')
			OR (
				d.status = 'delivered'
				AND EXISTS (
					SELECT 1 FROM integration_thread_links l2
					WHERE l2.user_id = d.user_id
						AND l2.conversation_id = d.conversation_id
						AND l2.connection_id = d.connection_id
						AND l2.origin_node_id = d.node_id
				)
			)
		)
	ORDER BY node_id`

// ListThreadFollowUpNodes returns deduplicated integration node IDs on active connections
// for conversationID whose tracked thread link or eligible delivery matches at least one
// normalized Internet Message-ID in replyTargetIDs.
func (r *UserRepo) ListThreadFollowUpNodes(ctx context.Context, conversationID string, replyTargetIDs []string) ([]string, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	if conversationID == "" || len(replyTargetIDs) == 0 {
		return nil, nil
	}
	capHint := min(len(replyTargetIDs), maxReplyTargetIDs)
	seen := make(map[string]struct{}, capHint)
	targets := make([]string, 0, capHint)
	for _, id := range replyTargetIDs {
		norm := strings.TrimSpace(id)
		if norm == "" || len(norm) > maxReplyTargetIDBytes {
			continue
		}
		norm = strings.ToLower(norm)
		if len(norm) > maxReplyTargetIDBytes {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		targets = append(targets, norm)
		if len(targets) >= maxReplyTargetIDs {
			break
		}
	}
	if len(targets) == 0 {
		return nil, nil
	}
	targetsJSON, err := json.Marshal(targets)
	if err != nil {
		return nil, fmt.Errorf("db: marshal reply targets: %w", err)
	}

	rows, err := r.d.sql.QueryContext(ctx, listThreadFollowUpNodesSQL,
		string(targetsJSON), r.userID, conversationID, r.userID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("db: list thread follow-up nodes: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			return nil, fmt.Errorf("db: list thread follow-up nodes: %w", err)
		}
		out = append(out, nodeID)
	}
	return out, rows.Err()
}

// DeleteThreadLink removes a single thread link owned by the user.
func (r *UserRepo) DeleteThreadLink(ctx context.Context, connID, projectKey, originNodeID, conversationID string) error {
	if err := r.check(); err != nil {
		return err
	}
	_, err := r.d.exec(ctx, `DELETE FROM integration_thread_links
		WHERE user_id = ? AND conversation_id = ? AND connection_id = ? AND project_key = ? AND origin_node_id = ?`,
		r.userID, conversationID, connID, projectKey, originNodeID)
	return wrap("delete thread link", err)
}

// CountDeliveredIssueCommentsSince counts delivered comment deliveries for the user,
// connection, and issue key updated at or after since.
func (r *UserRepo) CountDeliveredIssueCommentsSince(ctx context.Context, connID, issueKey string, since time.Time) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	var count int
	if err := r.d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries
		WHERE user_id = ? AND connection_id = ? AND target_issue_key = ?
			AND delivery_kind = 'comment' AND status = 'delivered' AND updated_at >= ?`,
		r.userID, connID, issueKey, since.UnixMilli()).Scan(&count); err != nil {
		return 0, fmt.Errorf("db: count delivered issue comments since: %w", err)
	}
	return count, nil
}

// PauseAllConnections pauses every active connection across all users.
func (d *DB) PauseAllConnections(ctx context.Context) (int64, error) {
	res, err := d.exec(ctx, `UPDATE integration_connections
		SET status = 'paused', updated_at = ?
		WHERE status = 'active'`, d.now().UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("db: pause all connections: %w", err)
	}
	return rowsAffected(res)
}

// ResetOrphanedSendingDeliveries returns interrupted sending deliveries to pending.
// Jira deliveries wait jiraRecoveryDelay so JQL indexing catches up before replay.
func (d *DB) ResetOrphanedSendingDeliveries(ctx context.Context) (int64, error) {
	now := d.now()
	nowMs := now.UnixMilli()
	jiraMs := now.Add(jiraRecoveryDelay).UnixMilli()
	res, err := d.exec(ctx, `UPDATE integration_deliveries
		SET status = 'pending',
			next_attempt_at = CASE WHEN EXISTS (
				SELECT 1 FROM integration_connections c
				WHERE c.user_id = integration_deliveries.user_id
					AND c.id = integration_deliveries.connection_id
					AND c.provider = 'jira'
			) THEN ? ELSE ? END,
			updated_at = ?
		WHERE status = 'sending'`, jiraMs, nowMs, nowMs)
	if err != nil {
		return 0, fmt.Errorf("db: reset orphaned sending deliveries: %w", err)
	}
	return rowsAffected(res)
}

// ReclaimStaleSendingDeliveries resets deliveries stuck in sending for at least
// olderThan back to pending, delaying Jira deliveries by jiraRecoveryDelay.
func (d *DB) ReclaimStaleSendingDeliveries(ctx context.Context, olderThan time.Duration) (int64, error) {
	now := d.now()
	nowMs := now.UnixMilli()
	cutoffMs := now.Add(-olderThan).UnixMilli()
	jiraMs := now.Add(jiraRecoveryDelay).UnixMilli()
	res, err := d.exec(ctx, `UPDATE integration_deliveries
		SET status = 'pending',
			next_attempt_at = CASE WHEN EXISTS (
				SELECT 1 FROM integration_connections c
				WHERE c.user_id = integration_deliveries.user_id
					AND c.id = integration_deliveries.connection_id
					AND c.provider = 'jira'
			) THEN ? ELSE ? END,
			updated_at = ?
		WHERE status = 'sending' AND updated_at <= ?`, jiraMs, nowMs, nowMs, cutoffMs)
	if err != nil {
		return 0, fmt.Errorf("db: reclaim stale sending deliveries: %w", err)
	}
	return rowsAffected(res)
}

// ClaimDueDeliveries atomically claims up to limit due deliveries for eligible
// live users and active connections, enforcing strict per-conversation FIFO
// ordering when conversation_id is non-empty and capping in-flight deliveries
// at 1 per connection and 2 per user.
func (d *DB) ClaimDueDeliveries(ctx context.Context, limit int) ([]ClaimedDelivery, error) {
	if limit <= 0 {
		return nil, nil
	}
	var out []ClaimedDelivery
	err := d.withTx(ctx, func(tx *sql.Tx) error {
		connInFlight := map[string]int{}
		userInFlight := map[string]int{}
		inFlightRows, err := tx.QueryContext(ctx, `SELECT user_id, connection_id FROM integration_deliveries WHERE status = 'sending'`)
		if err != nil {
			return err
		}
		for inFlightRows.Next() {
			var uid, cid string
			if err := inFlightRows.Scan(&uid, &cid); err != nil {
				inFlightRows.Close()
				return err
			}
			userInFlight[uid]++
			connInFlight[cid]++
		}
		if err := inFlightRows.Err(); err != nil {
			inFlightRows.Close()
			return err
		}
		inFlightRows.Close()

		nowTime := d.now()
		nowMs := nowTime.UnixMilli()
		metaRows, err := tx.QueryContext(ctx, `SELECT d.id, d.user_id, d.connection_id
		FROM integration_deliveries d
		JOIN users u ON u.id = d.user_id
		JOIN integration_connections c ON c.user_id = d.user_id AND c.id = d.connection_id
		WHERE d.status = 'pending' AND d.next_attempt_at <= ?
			AND u.in_rbac_group = 1 AND u.sorting_enabled = 1 AND u.dry_run_only = 0 AND c.status = 'active'
			AND (d.conversation_id = '' OR NOT EXISTS (
				SELECT 1 FROM integration_deliveries prev
				WHERE prev.user_id = d.user_id
					AND prev.connection_id = d.connection_id
					AND prev.conversation_id = d.conversation_id
					AND prev.conversation_id != ''
					AND prev.status IN ('pending', 'sending')
					AND (
						prev.created_at < d.created_at
						OR (prev.created_at = d.created_at AND prev.decision_id < d.decision_id)
						OR (prev.created_at = d.created_at AND prev.decision_id = d.decision_id AND prev.id < d.id)
					)
			))
		ORDER BY d.next_attempt_at, d.created_at, d.decision_id, d.id`, nowMs)
		if err != nil {
			return err
		}

		var selectedIDs []string
		for metaRows.Next() {
			var id, uid, cid string
			if err := metaRows.Scan(&id, &uid, &cid); err != nil {
				metaRows.Close()
				return err
			}
			if connInFlight[cid] >= maxInFlightPerConnection {
				continue
			}
			if userInFlight[uid] >= maxInFlightPerUser {
				continue
			}
			connInFlight[cid]++
			userInFlight[uid]++
			selectedIDs = append(selectedIDs, id)
			if len(selectedIDs) >= limit {
				break
			}
		}
		if err := metaRows.Err(); err != nil {
			metaRows.Close()
			return err
		}
		metaRows.Close()

		if len(selectedIDs) == 0 {
			return nil
		}

		placeholders := make([]string, len(selectedIDs))
		args := make([]any, len(selectedIDs))
		for i, id := range selectedIDs {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := tx.QueryContext(ctx, `SELECT
			d.id, d.user_id, d.decision_id, d.immutable_msg_id, d.workflow_version_id, d.node_id,
			d.connection_id, d.conversation_id, d.delivery_kind, d.target_issue_key, d.payload_ciphertext,
			d.status, d.attempts, d.next_attempt_at, d.ever_claimed,
			d.last_error, d.external_url, d.created_at, d.updated_at,
			c.id, c.user_id, c.provider, c.name, c.config_json, c.secrets_ciphertext, c.status,
			c.consecutive_errors, c.last_error, c.created_at, c.updated_at
		FROM integration_deliveries d
		JOIN integration_connections c ON c.user_id = d.user_id AND c.id = d.connection_id
		WHERE d.id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY d.next_attempt_at, d.created_at, d.decision_id, d.id`, args...)
		if err != nil {
			return err
		}

		var candidates []ClaimedDelivery
		for rows.Next() {
			var cd ClaimedDelivery
			var dlPayload, cSecrets []byte
			var dlStatus, cCfg, cStatus string
			var dlNext, dlCreated, dlUpdated, cCreated, cUpdated sql.NullInt64
			if err := rows.Scan(
				&cd.Delivery.ID, &cd.Delivery.UserID, &cd.Delivery.DecisionID, &cd.Delivery.ImmutableMsgID,
				&cd.Delivery.WorkflowVersionID, &cd.Delivery.NodeID, &cd.Delivery.ConnectionID,
				&cd.Delivery.ConversationID, &cd.Delivery.DeliveryKind, &cd.Delivery.TargetIssueKey, &dlPayload,
				&dlStatus, &cd.Delivery.Attempts, &dlNext, &cd.Delivery.EverClaimed, &cd.Delivery.LastError,
				&cd.Delivery.ExternalURL, &dlCreated, &dlUpdated,
				&cd.Connection.ID, &cd.Connection.UserID, &cd.Connection.Provider, &cd.Connection.Name,
				&cCfg, &cSecrets, &cStatus, &cd.Connection.ConsecutiveErrors, &cd.Connection.LastError,
				&cCreated, &cUpdated,
			); err != nil {
				rows.Close()
				return err
			}
			cd.Delivery.PayloadCiphertext = nonNilBytes(dlPayload)
			cd.Delivery.Status = DeliveryStatus(dlStatus)
			cd.Delivery.NextAttemptAt = fromMillis(dlNext)
			cd.Delivery.CreatedAt = fromMillis(dlCreated)
			cd.Delivery.UpdatedAt = fromMillis(dlUpdated)
			cd.Connection.ConfigJSON = []byte(cCfg)
			cd.Connection.SecretsCiphertext = nonNilBytes(cSecrets)
			cd.Connection.Status = ConnectionStatus(cStatus)
			cd.Connection.CreatedAt = fromMillis(cCreated)
			cd.Connection.UpdatedAt = fromMillis(cUpdated)
			candidates = append(candidates, cd)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for i := range candidates {
			res, err := tx.ExecContext(ctx, `UPDATE integration_deliveries
				SET status = 'sending', ever_claimed = 1, updated_at = ?
				WHERE id = ? AND status = 'pending'`, nowMs, candidates[i].Delivery.ID)
			if err != nil {
				return err
			}
			if err := requireRow(res); err != nil {
				return err
			}
			candidates[i].Delivery.Status = DeliverySending
			candidates[i].Delivery.UpdatedAt = time.UnixMilli(nowMs).UTC()
		}
		out = candidates
		return nil
	})
	if err != nil {
		return nil, wrap("claim due deliveries", err)
	}
	return out, nil
}

// MarkDeliveryDelivered marks a delivery delivered, wipes its payload, and resets connection error state.
func (d *DB) MarkDeliveryDelivered(ctx context.Context, id, externalURL string) error {
	return d.MarkDeliveryDeliveredWithLink(ctx, id, externalURL, "", "", nil)
}

// MarkDeliveryDeliveredWithLink marks a delivery delivered, wipes its payload, resets connection
// error state, and optionally upserts an integration_thread_links row in the same transaction when
// the connection is still non-deleted and its current $.origin matches link.Origin.
func (d *DB) MarkDeliveryDeliveredWithLink(ctx context.Context, id, externalURL, deliveryKind, targetIssueKey string, link *IntegrationThreadLinkUpsert) error {
	err := d.withTx(ctx, func(tx *sql.Tx) error {
		now := d.now().UnixMilli()
		var userID, connID string
		err := tx.QueryRowContext(ctx, `UPDATE integration_deliveries
			SET status = 'delivered', attempts = attempts + 1, payload_ciphertext = x'',
				external_url = ?, delivery_kind = ?, target_issue_key = ?,
				last_error = '', last_attempted_at = ?, updated_at = ?
			WHERE id = ? AND status IN ('pending', 'sending')
			RETURNING user_id, connection_id`,
			externalURL, deliveryKind, targetIssueKey, now, now, id).Scan(&userID, &connID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE integration_connections
			SET consecutive_errors = 0, last_error = '', updated_at = ?
			WHERE user_id = ? AND id = ? AND status != 'deleted' AND (consecutive_errors > 0 OR last_error != '')`,
			now, userID, connID); err != nil {
			return err
		}
		if link != nil && (link.ConnectionID == "" || link.ConnectionID == connID) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO integration_thread_links (
				user_id, conversation_id, connection_id, project_key, origin_node_id,
				origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at
			)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
			WHERE EXISTS (
				SELECT 1 FROM integration_connections
				WHERE user_id = ? AND id = ? AND status != 'deleted'
					AND json_extract(config_json, '$.origin') = ?
			)
			ON CONFLICT (user_id, conversation_id, connection_id, project_key, origin_node_id) DO UPDATE SET
				origin = excluded.origin,
				issue_key = excluded.issue_key,
				is_jsm = excluded.is_jsm,
				root_internet_msg_id = CASE
					WHEN integration_thread_links.origin != excluded.origin
						OR integration_thread_links.root_internet_msg_id = '' THEN excluded.root_internet_msg_id
					ELSE integration_thread_links.root_internet_msg_id
				END,
				last_internet_msg_id = CASE
					WHEN integration_thread_links.origin != excluded.origin
						OR excluded.last_internet_msg_id != '' THEN excluded.last_internet_msg_id
					ELSE integration_thread_links.last_internet_msg_id
				END,
				updated_at = excluded.updated_at`,
				userID, link.ConversationID, connID, link.ProjectKey, link.OriginNodeID,
				link.Origin, link.IssueKey, boolInt(link.IsJSM), link.InternetMsgID, link.InternetMsgID, now,
				userID, connID, link.Origin); err != nil {
				return err
			}
		}
		return nil
	})
	return wrap("mark delivery delivered", err)
}

// MarkDeliveryDeferred returns a delivery to pending without incrementing attempts or last_attempted_at.
func (d *DB) MarkDeliveryDeferred(ctx context.Context, id string, nextAttemptAt time.Time) error {
	res, err := d.exec(ctx, `UPDATE integration_deliveries
		SET status = 'pending', next_attempt_at = ?, updated_at = ?
		WHERE id = ? AND status IN ('pending', 'sending')`, nextAttemptAt.UnixMilli(), d.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("db: mark delivery deferred: %w", err)
	}
	return requireRow(res)
}

// MarkDeliveryRetry returns a delivery to pending for retry and increments attempts.
func (d *DB) MarkDeliveryRetry(ctx context.Context, id string, nextAttemptAt time.Time, lastError string) error {
	now := d.now().UnixMilli()
	res, err := d.exec(ctx, `UPDATE integration_deliveries
		SET status = 'pending', attempts = attempts + 1, next_attempt_at = ?, last_error = ?,
			last_attempted_at = ?, updated_at = ?
		WHERE id = ? AND status IN ('pending', 'sending')`,
		nextAttemptAt.UnixMilli(), truncateRunes(lastError, maxLastErrorRunes), now, now, id)
	if err != nil {
		return fmt.Errorf("db: mark delivery retry: %w", err)
	}
	return requireRow(res)
}

// MarkDeliveryFailed marks a delivery failed, increments attempts, and wipes its payload.
func (d *DB) MarkDeliveryFailed(ctx context.Context, id, lastError string) error {
	now := d.now().UnixMilli()
	res, err := d.exec(ctx, `UPDATE integration_deliveries
		SET status = 'failed', attempts = attempts + 1, payload_ciphertext = x'', last_error = ?,
			last_attempted_at = ?, updated_at = ?
		WHERE id = ? AND status IN ('pending', 'sending')`,
		truncateRunes(lastError, maxLastErrorRunes), now, now, id)
	if err != nil {
		return fmt.Errorf("db: mark delivery failed: %w", err)
	}
	return requireRow(res)
}

// RecordConnectionError increments a connection's consecutive error counter and
// pauses it when an active connection reaches pauseThreshold (> 0). It returns
// true only when the call transitioned the connection from active to paused.
func (d *DB) RecordConnectionError(ctx context.Context, id, lastError string, pauseThreshold int) (bool, error) {
	var paused bool
	err := d.withTx(ctx, func(tx *sql.Tx) error {
		var status string
		var curErrors int
		err := tx.QueryRowContext(ctx, `SELECT status, consecutive_errors FROM integration_connections WHERE id = ?`, id).
			Scan(&status, &curErrors)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if ConnectionStatus(status) == ConnDeleted {
			return nil
		}
		newErrors := curErrors + 1
		newStatus := ConnectionStatus(status)
		if newStatus == ConnActive && pauseThreshold > 0 && newErrors >= pauseThreshold {
			newStatus = ConnPaused
			paused = true
		}
		_, err = tx.ExecContext(ctx, `UPDATE integration_connections
			SET status = ?, consecutive_errors = ?, last_error = ?, updated_at = ?
			WHERE id = ? AND status != 'deleted'`, string(newStatus), newErrors, truncateRunes(lastError, maxLastErrorRunes), d.now().UnixMilli(), id)
		return err
	})
	if err != nil {
		return false, wrap("record connection error", err)
	}
	return paused, nil
}

// ScrubExpiredDeliveryPayloads wipes payload_ciphertext for non-sending
// deliveries older than olderThan and fails expired pending rows.
func (d *DB) ScrubExpiredDeliveryPayloads(ctx context.Context, olderThan time.Duration) (int64, error) {
	now := d.now()
	cutoff := now.Add(-olderThan).UnixMilli()
	res, err := d.exec(ctx, `UPDATE integration_deliveries
		SET payload_ciphertext = x'',
			status = CASE WHEN status = 'pending' THEN 'failed' ELSE status END,
			last_error = CASE WHEN status = 'pending' THEN 'delivery payload expired' ELSE last_error END,
			updated_at = ?
		WHERE length(payload_ciphertext) > 0 AND created_at <= ? AND status != 'sending'`,
		now.UnixMilli(), cutoff)
	if err != nil {
		return 0, fmt.Errorf("db: scrub expired delivery payloads: %w", err)
	}
	return rowsAffected(res)
}
