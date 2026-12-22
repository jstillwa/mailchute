package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// --------------------------------------------------------------- drafts

// Draft is the user's working copy of the workflow.
type Draft struct {
	Revision           int64
	IRJSON             []byte
	DeckJSON           []byte
	PendingCoachJSON   []byte
	AssistantStateJSON []byte
	UpdatedAt          time.Time
}

// DraftHistoryEntry is one undo snapshot.
type DraftHistoryEntry struct {
	ID        int64
	Revision  int64
	IRJSON    []byte
	Summary   string
	CreatedAt time.Time
}

// Draft loads the draft, or ErrNotFound before the first save.
func (r *UserRepo) Draft(ctx context.Context) (Draft, error) {
	if err := r.check(); err != nil {
		return Draft{}, err
	}
	return scanDraft(r.d.sql.QueryRowContext(ctx, `SELECT draft_revision, ir_json, deck_json, pending_coach_json, assistant_state_json, updated_at
		FROM workflow_drafts WHERE user_id = ?`, r.userID))
}

func scanDraft(row interface{ Scan(...any) error }) (Draft, error) {
	var dr Draft
	var ir string
	var deck, coach, assistant sql.NullString
	var updated sql.NullInt64
	err := row.Scan(&dr.Revision, &ir, &deck, &coach, &assistant, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Draft{}, ErrNotFound
	}
	if err != nil {
		return Draft{}, fmt.Errorf("db: load draft: %w", err)
	}
	dr.IRJSON = []byte(ir)
	if deck.Valid {
		dr.DeckJSON = []byte(deck.String)
	}
	if coach.Valid {
		dr.PendingCoachJSON = []byte(coach.String)
	}
	if assistant.Valid && assistant.String != "" {
		dr.AssistantStateJSON = []byte(assistant.String)
	}
	dr.UpdatedAt = fromMillis(updated)
	return dr, nil
}

// SaveDraft replaces the draft IR if the stored revision still equals
// expectedRevision (0 before the first save), pushes the replaced IR onto
// the 20-step undo history, and returns the new revision. A stale revision
// returns ErrRevisionConflict (HTTP 409).
func (r *UserRepo) SaveDraft(ctx context.Context, expectedRevision int64, irJSON []byte, summary string) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	var newRev int64
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		now := r.d.now().UnixMilli()
		var curRev int64
		var curIR string
		err := tx.QueryRowContext(ctx, `SELECT draft_revision, ir_json FROM workflow_drafts WHERE user_id = ?`, r.userID).Scan(&curRev, &curIR)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if expectedRevision != 0 {
				return ErrRevisionConflict
			}
			newRev = 1
			_, err = tx.ExecContext(ctx, `INSERT INTO workflow_drafts (user_id, draft_revision, ir_json, updated_at) VALUES (?, 1, ?, ?)`,
				r.userID, string(irJSON), now)
			return err
		case err != nil:
			return err
		case curRev != expectedRevision:
			return ErrRevisionConflict
		}
		if err := pushHistory(ctx, tx, r.userID, curRev, curIR, summary, now); err != nil {
			return err
		}
		newRev = curRev + 1
		_, err = tx.ExecContext(ctx, `UPDATE workflow_drafts SET draft_revision = ?, ir_json = ?, updated_at = ? WHERE user_id = ? AND draft_revision = ?`,
			newRev, string(irJSON), now, r.userID, curRev)
		return err
	})
	if err != nil {
		return 0, wrap("save draft", err)
	}
	return newRev, nil
}

func pushHistory(ctx context.Context, tx *sql.Tx, userID string, rev int64, ir, summary string, now int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO draft_history (user_id, draft_revision, ir_json, summary, created_at) VALUES (?, ?, ?, ?, ?)`,
		userID, rev, ir, summary, now); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM draft_history WHERE user_id = ? AND id NOT IN (
		SELECT id FROM draft_history WHERE user_id = ? ORDER BY id DESC LIMIT ?)`, userID, userID, draftHistoryLimit)
	return err
}

// UndoDraft restores the newest history snapshot (consuming it) if the
// draft is still at expectedRevision. ErrNotFound means nothing to undo.
func (r *UserRepo) UndoDraft(ctx context.Context, expectedRevision int64) (Draft, error) {
	if err := r.check(); err != nil {
		return Draft{}, err
	}
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var curRev int64
		err := tx.QueryRowContext(ctx, `SELECT draft_revision FROM workflow_drafts WHERE user_id = ?`, r.userID).Scan(&curRev)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if curRev != expectedRevision {
			return ErrRevisionConflict
		}
		var histID int64
		var ir string
		err = tx.QueryRowContext(ctx, `SELECT id, ir_json FROM draft_history WHERE user_id = ? ORDER BY id DESC LIMIT 1`, r.userID).Scan(&histID, &ir)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM draft_history WHERE id = ? AND user_id = ?`, histID, r.userID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE workflow_drafts SET draft_revision = draft_revision + 1, ir_json = ?, updated_at = ? WHERE user_id = ?`,
			ir, r.d.now().UnixMilli(), r.userID)
		return err
	})
	if err != nil {
		return Draft{}, wrap("undo draft", err)
	}
	return r.Draft(ctx)
}

// DraftHistory lists undo snapshots, newest first.
func (r *UserRepo) DraftHistory(ctx context.Context) ([]DraftHistoryEntry, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	rows, err := r.d.sql.QueryContext(ctx, `SELECT id, draft_revision, ir_json, summary, created_at FROM draft_history
		WHERE user_id = ? ORDER BY id DESC`, r.userID)
	if err != nil {
		return nil, fmt.Errorf("db: draft history: %w", err)
	}
	defer rows.Close()
	var out []DraftHistoryEntry
	for rows.Next() {
		var e DraftHistoryEntry
		var ir string
		var created sql.NullInt64
		if err := rows.Scan(&e.ID, &e.Revision, &ir, &e.Summary, &created); err != nil {
			return nil, fmt.Errorf("db: draft history: %w", err)
		}
		e.IRJSON, e.CreatedAt = []byte(ir), fromMillis(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// SetDraftDeck stores the synthetic test deck beside the draft without
// bumping the revision.
func (r *UserRepo) SetDraftDeck(ctx context.Context, deckJSON []byte) error {
	return r.setDraftAux(ctx, `UPDATE workflow_drafts SET deck_json = ? WHERE user_id = ?`, deckJSON)
}

// SetPendingCoach stores the server-held coach proposal awaiting apply.
func (r *UserRepo) SetPendingCoach(ctx context.Context, proposalJSON []byte) error {
	return r.setDraftAux(ctx, `UPDATE workflow_drafts SET pending_coach_json = ? WHERE user_id = ?`, proposalJSON)
}

// ApplyCoachProposal atomically verifies that the draft is still at
// expectedRevision AND that pending_coach_json matches expectedPendingJSON,
// then saves irJSON, pushes draft history, bumps draft_revision, and clears
// pending_coach_json in a single transaction.
func (r *UserRepo) ApplyCoachProposal(ctx context.Context, expectedRevision int64, expectedPendingJSON, irJSON []byte, summary string) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	if len(expectedPendingJSON) == 0 {
		return 0, ErrStaleProposal
	}
	var newRev int64
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		now := r.d.now().UnixMilli()
		var curRev int64
		var curIR string
		var curPending string
		err := tx.QueryRowContext(ctx, `SELECT draft_revision, ir_json, COALESCE(pending_coach_json, '') FROM workflow_drafts WHERE user_id = ?`, r.userID).
			Scan(&curRev, &curIR, &curPending)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if curRev != expectedRevision {
			return ErrRevisionConflict
		}
		if curPending != string(expectedPendingJSON) {
			return ErrStaleProposal
		}
		if err := pushHistory(ctx, tx, r.userID, curRev, curIR, summary, now); err != nil {
			return err
		}
		newRev = curRev + 1
		res, err := tx.ExecContext(ctx, `UPDATE workflow_drafts SET draft_revision = ?, ir_json = ?, pending_coach_json = NULL, updated_at = ? WHERE user_id = ? AND draft_revision = ?`,
			newRev, string(irJSON), now, r.userID, curRev)
		if err != nil {
			return err
		}
		return requireRow(res)
	})
	if err != nil {
		return 0, wrap("apply coach proposal", err)
	}
	return newRev, nil
}

// SaveAssistantState stores the user's Rule Assistant conversation state on
// their draft row, strictly scoped to userID.
func (r *UserRepo) SaveAssistantState(ctx context.Context, rawJSON string) error {
	if err := r.check(); err != nil {
		return err
	}
	res, err := r.d.exec(ctx, `UPDATE workflow_drafts SET assistant_state_json = ? WHERE user_id = ?`, rawJSON, r.userID)
	if err != nil {
		return fmt.Errorf("db: save assistant state: %w", err)
	}
	return requireRow(res)
}

// ClearAssistantState clears the user's Rule Assistant conversation state.
func (r *UserRepo) ClearAssistantState(ctx context.Context) error {
	return r.SaveAssistantState(ctx, "")
}

func (r *UserRepo) setDraftAux(ctx context.Context, query string, value []byte) error {
	if err := r.check(); err != nil {
		return err
	}
	var arg any
	if value != nil {
		arg = string(value)
	}
	res, err := r.d.exec(ctx, query, arg, r.userID)
	if err != nil {
		return fmt.Errorf("db: update draft: %w", err)
	}
	return requireRow(res)
}

// ------------------------------------------------------------- versions

// WorkflowVersion is one published, immutable workflow.
type WorkflowVersion struct {
	ID          int64
	VersionNum  int64
	IRVersion   int
	IRJSON      []byte
	IsActive    bool
	PublishedAt time.Time
}

const versionColumns = `id, version_num, ir_version, ir_json, is_active, published_at`

func scanVersion(row interface{ Scan(...any) error }) (WorkflowVersion, error) {
	var v WorkflowVersion
	var ir string
	var published sql.NullInt64
	err := row.Scan(&v.ID, &v.VersionNum, &v.IRVersion, &ir, &v.IsActive, &published)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowVersion{}, ErrNotFound
	}
	if err != nil {
		return WorkflowVersion{}, fmt.Errorf("db: scan version: %w", err)
	}
	v.IRJSON, v.PublishedAt = []byte(ir), fromMillis(published)
	return v, nil
}

// clearOrphanRoutes deletes the user's conversation routes whose origin
// node is absent from the given version's IR, so replies never follow a
// route the active tree no longer contains.
const clearOrphanRoutes = `DELETE FROM conversation_routes WHERE user_id = ? AND origin_node_id NOT IN (
	SELECT key FROM json_each((SELECT ir_json FROM workflow_versions WHERE id = ? AND user_id = ?), '$.nodes'))`

// clearOrphanThreadLinks deletes the user's integration thread links whose
// (origin_node_id, connection_id, project_key) no longer matches an
// integration node with thread commenting enabled in the given version's IR.
const clearOrphanThreadLinks = `DELETE FROM integration_thread_links
WHERE user_id = ? AND NOT EXISTS (
	SELECT 1 FROM json_each((SELECT ir_json FROM workflow_versions WHERE id = ? AND user_id = ?), '$.nodes') j
	WHERE j.key = integration_thread_links.origin_node_id
		AND json_extract(j.value, '$.type') = 'integration'
		AND json_extract(j.value, '$.connection_id') = integration_thread_links.connection_id
		AND json_extract(j.value, '$.params.project_key') = integration_thread_links.project_key
		AND json_extract(j.value, '$.params.thread_comments') = '1'
)`

// extractIntegrationConnIDs collects unique connection IDs referenced by
// integration nodes in irJSON.
func extractIntegrationConnIDs(irJSON []byte) ([]string, error) {
	var doc struct {
		Nodes map[string]struct {
			Type         string `json:"type"`
			ConnectionID string `json:"connection_id"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(irJSON, &doc); err != nil {
		return nil, fmt.Errorf("decode workflow ir: %w", err)
	}
	seen := map[string]struct{}{}
	var out []string
	for _, n := range doc.Nodes {
		if n.Type != "integration" {
			continue
		}
		if n.ConnectionID == "" {
			return nil, ErrInvalidConnectionRef
		}
		if _, ok := seen[n.ConnectionID]; !ok {
			seen[n.ConnectionID] = struct{}{}
			out = append(out, n.ConnectionID)
		}
	}
	return out, nil
}

// verifyWorkflowConnections ensures every integration node in irJSON references
// a non-deleted connection owned by userID.
func verifyWorkflowConnections(ctx context.Context, tx *sql.Tx, userID string, irJSON []byte) error {
	connIDs, err := extractIntegrationConnIDs(irJSON)
	if err != nil {
		return err
	}
	for _, connID := range connIDs {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM integration_connections WHERE user_id = ? AND id = ?`,
			userID, connID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && status == string(ConnDeleted)) {
			return ErrInvalidConnectionRef
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// PublishDraft snapshots the draft at expectedRevision as the next active
// version and clears conversation routes whose origin node it dropped. The
// caller must have run ir.Validate on exactly this revision's IR.
func (r *UserRepo) PublishDraft(ctx context.Context, expectedRevision int64) (WorkflowVersion, error) {
	if err := r.check(); err != nil {
		return WorkflowVersion{}, err
	}
	var id int64
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var curRev int64
		var ir string
		err := tx.QueryRowContext(ctx, `SELECT draft_revision, ir_json FROM workflow_drafts WHERE user_id = ?`, r.userID).Scan(&curRev, &ir)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if curRev != expectedRevision {
			return ErrRevisionConflict
		}
		if err := verifyWorkflowConnections(ctx, tx, r.userID, []byte(ir)); err != nil {
			return err
		}
		var irVersion int
		if err := tx.QueryRowContext(ctx, `SELECT json_extract(?, '$.ir_version')`, ir).Scan(&irVersion); err != nil {
			return fmt.Errorf("read ir_version: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_versions SET is_active = 0 WHERE user_id = ? AND is_active = 1`, r.userID); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO workflow_versions (user_id, version_num, ir_version, ir_json, is_active, published_at)
			VALUES (?, (SELECT COALESCE(MAX(version_num), 0) + 1 FROM workflow_versions WHERE user_id = ?), ?, ?, 1, ?) RETURNING id`,
			r.userID, r.userID, irVersion, ir, r.d.now().UnixMilli()).Scan(&id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, clearOrphanRoutes, r.userID, id, r.userID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, clearOrphanThreadLinks, r.userID, id, r.userID)
		return err
	})
	if err != nil {
		return WorkflowVersion{}, wrap("publish draft", err)
	}
	return r.Version(ctx, id)
}

// ActivateVersion makes an earlier version active again (revert) and clears
// routes whose origin node that version lacks.
func (r *UserRepo) ActivateVersion(ctx context.Context, versionID int64) error {
	if err := r.check(); err != nil {
		return err
	}
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		var irJSON string
		err := tx.QueryRowContext(ctx, `SELECT ir_json FROM workflow_versions WHERE id = ? AND user_id = ?`, versionID, r.userID).Scan(&irJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := verifyWorkflowConnections(ctx, tx, r.userID, []byte(irJSON)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_versions SET is_active = 0 WHERE user_id = ? AND is_active = 1`, r.userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_versions SET is_active = 1 WHERE id = ? AND user_id = ?`, versionID, r.userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, clearOrphanRoutes, r.userID, versionID, r.userID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, clearOrphanThreadLinks, r.userID, versionID, r.userID)
		return err
	})
	return wrap("activate version", err)
}

// ActiveVersion returns the active version, or ErrNotFound.
func (r *UserRepo) ActiveVersion(ctx context.Context) (WorkflowVersion, error) {
	if err := r.check(); err != nil {
		return WorkflowVersion{}, err
	}
	return scanVersion(r.d.sql.QueryRowContext(ctx, `SELECT `+versionColumns+` FROM workflow_versions WHERE user_id = ? AND is_active = 1`, r.userID))
}

// Version loads one of the user's versions.
func (r *UserRepo) Version(ctx context.Context, id int64) (WorkflowVersion, error) {
	if err := r.check(); err != nil {
		return WorkflowVersion{}, err
	}
	return scanVersion(r.d.sql.QueryRowContext(ctx, `SELECT `+versionColumns+` FROM workflow_versions WHERE id = ? AND user_id = ?`, id, r.userID))
}

// ListVersions lists the user's versions, newest first.
func (r *UserRepo) ListVersions(ctx context.Context) ([]WorkflowVersion, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	rows, err := r.d.sql.QueryContext(ctx, `SELECT `+versionColumns+` FROM workflow_versions WHERE user_id = ? ORDER BY version_num DESC`, r.userID)
	if err != nil {
		return nil, fmt.Errorf("db: list versions: %w", err)
	}
	defer rows.Close()
	var out []WorkflowVersion
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
