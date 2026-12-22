package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// -------------------------------------------------------------- folders

// Folder is a cached mail folder.
type Folder struct {
	Path                string
	FolderID            string
	ParentID            string
	IsUnderDeletedItems bool
	ItemCount           int64
	UpdatedAt           time.Time
}

// ReplaceFolderCache swaps the user's folder cache in one transaction.
func (r *UserRepo) ReplaceFolderCache(ctx context.Context, folders []Folder) error {
	if err := r.check(); err != nil {
		return err
	}
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM folder_cache WHERE user_id = ?`, r.userID); err != nil {
			return err
		}
		now := r.d.now().UnixMilli()
		for _, f := range folders {
			if _, err := tx.ExecContext(ctx, `INSERT INTO folder_cache (user_id, path, folder_id, parent_id, is_under_deleted_items, item_count, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, r.userID, f.Path, f.FolderID, f.ParentID, boolInt(f.IsUnderDeletedItems), f.ItemCount, now); err != nil {
				return err
			}
		}
		return nil
	})
	return wrap("replace folder cache", err)
}

// FolderCache returns the cached folders ordered by path.
func (r *UserRepo) FolderCache(ctx context.Context) ([]Folder, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	rows, err := r.d.sql.QueryContext(ctx, `SELECT path, folder_id, parent_id, is_under_deleted_items, item_count, updated_at
		FROM folder_cache WHERE user_id = ? ORDER BY path`, r.userID)
	if err != nil {
		return nil, fmt.Errorf("db: folder cache: %w", err)
	}
	defer rows.Close()
	var out []Folder
	for rows.Next() {
		var f Folder
		var updated sql.NullInt64
		if err := rows.Scan(&f.Path, &f.FolderID, &f.ParentID, &f.IsUnderDeletedItems, &f.ItemCount, &updated); err != nil {
			return nil, fmt.Errorf("db: folder cache: %w", err)
		}
		f.UpdatedAt = fromMillis(updated)
		out = append(out, f)
	}
	return out, rows.Err()
}

// FolderDelta is a stored Graph delta cursor.
type FolderDelta struct {
	FolderID          string
	DeltaLink         string
	SelectFingerprint string
	UpdatedAt         time.Time
}

// FolderDelta loads a delta cursor, or ErrNotFound.
func (r *UserRepo) FolderDelta(ctx context.Context, folderID string) (FolderDelta, error) {
	if err := r.check(); err != nil {
		return FolderDelta{}, err
	}
	var fd FolderDelta
	var updated sql.NullInt64
	err := r.d.sql.QueryRowContext(ctx, `SELECT folder_id, delta_link, select_fingerprint, updated_at FROM folder_deltas
		WHERE user_id = ? AND folder_id = ?`, r.userID, folderID).Scan(&fd.FolderID, &fd.DeltaLink, &fd.SelectFingerprint, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return FolderDelta{}, ErrNotFound
	}
	if err != nil {
		return FolderDelta{}, fmt.Errorf("db: folder delta: %w", err)
	}
	fd.UpdatedAt = fromMillis(updated)
	return fd, nil
}

// SaveFolderDelta upserts a delta cursor.
func (r *UserRepo) SaveFolderDelta(ctx context.Context, fd FolderDelta) error {
	if err := r.check(); err != nil {
		return err
	}
	_, err := r.d.exec(ctx, `INSERT INTO folder_deltas (user_id, folder_id, delta_link, select_fingerprint, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (user_id, folder_id) DO UPDATE SET delta_link = excluded.delta_link,
			select_fingerprint = excluded.select_fingerprint, updated_at = excluded.updated_at`,
		r.userID, fd.FolderID, fd.DeltaLink, fd.SelectFingerprint, r.d.now().UnixMilli())
	return wrap("save folder delta", err)
}

// DeleteFolderDelta drops a cursor (410 resync).
func (r *UserRepo) DeleteFolderDelta(ctx context.Context, folderID string) error {
	if err := r.check(); err != nil {
		return err
	}
	_, err := r.d.exec(ctx, `DELETE FROM folder_deltas WHERE user_id = ? AND folder_id = ?`, r.userID, folderID)
	return wrap("delete folder delta", err)
}

// -------------------------------------------------------- subscriptions

// Subscription is a Graph change-notification subscription. ClientStateHash
// is a hash of the clientState secret, never the secret itself.
type Subscription struct {
	ID              string
	UserID          string
	FolderID        string
	ClientStateHash []byte
	ExpiresAt       time.Time
	Status          string
	UpdatedAt       time.Time
}

// SaveSubscription upserts by Graph subscription ID. An ID already owned by
// another user is left untouched and reported as ErrNotFound.
func (r *UserRepo) SaveSubscription(ctx context.Context, s Subscription) error {
	if err := r.check(); err != nil {
		return err
	}
	res, err := r.d.exec(ctx, `INSERT INTO graph_subscriptions (id, user_id, folder_id, client_state_hash, expires_at, status, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET folder_id = excluded.folder_id, client_state_hash = excluded.client_state_hash,
			expires_at = excluded.expires_at, status = excluded.status, updated_at = excluded.updated_at
		WHERE graph_subscriptions.user_id = excluded.user_id`,
		s.ID, r.userID, s.FolderID, s.ClientStateHash, s.ExpiresAt.UnixMilli(), s.Status, r.d.now().UnixMilli())
	if err != nil {
		return fmt.Errorf("db: save subscription: %w", err)
	}
	return requireRow(res)
}

// Subscriptions lists the user's subscriptions.
func (r *UserRepo) Subscriptions(ctx context.Context) ([]Subscription, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	return r.d.querySubscriptions(ctx, `WHERE user_id = ?`, r.userID)
}

// DeleteSubscription removes one of the user's subscriptions.
func (r *UserRepo) DeleteSubscription(ctx context.Context, id string) error {
	if err := r.check(); err != nil {
		return err
	}
	_, err := r.d.exec(ctx, `DELETE FROM graph_subscriptions WHERE id = ? AND user_id = ?`, id, r.userID)
	return wrap("delete subscription", err)
}

// AllSubscriptions lists every subscription, for the in-memory clientState
// map on the webhook host and the renewer.
func (d *DB) AllSubscriptions(ctx context.Context) ([]Subscription, error) {
	return d.querySubscriptions(ctx, ``)
}

func (d *DB) querySubscriptions(ctx context.Context, where string, args ...any) ([]Subscription, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT id, user_id, folder_id, client_state_hash, expires_at, status, updated_at
		FROM graph_subscriptions `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list subscriptions: %w", err)
	}
	defer rows.Close()
	var out []Subscription
	for rows.Next() {
		var s Subscription
		var expires, updated sql.NullInt64
		if err := rows.Scan(&s.ID, &s.UserID, &s.FolderID, &s.ClientStateHash, &expires, &s.Status, &updated); err != nil {
			return nil, fmt.Errorf("db: list subscriptions: %w", err)
		}
		s.ExpiresAt, s.UpdatedAt = fromMillis(expires), fromMillis(updated)
		out = append(out, s)
	}
	return out, rows.Err()
}

// --------------------------------------------------------------- pruning

const threadLinkRetention = 180 * 24 * time.Hour

// PruneResult counts rows removed by Prune.
type PruneResult struct {
	Deliveries  int64
	ThreadLinks int64
	Decisions   int64
	Intents     int64
	Failures    int64
	Sessions    int64
	Chunks      int
}

// pruneTargets lists each table's chunked delete. integration_deliveries runs
// before decisions so old deliveries are counted explicitly rather than
// cascade-deleted under decisions.
var pruneTargets = []struct {
	name string
	sql  string
}{
	{"integration_deliveries", `DELETE FROM integration_deliveries WHERE id IN (SELECT id FROM integration_deliveries WHERE created_at < ? LIMIT ?)`},
	{"integration_thread_links", `DELETE FROM integration_thread_links WHERE rowid IN (SELECT rowid FROM integration_thread_links WHERE updated_at < ? LIMIT ?)`},
	{"decisions", `DELETE FROM decisions WHERE id IN (SELECT id FROM decisions WHERE decided_at < ? LIMIT ?)`},
	{"execution_intents", `DELETE FROM execution_intents WHERE rowid IN (SELECT rowid FROM execution_intents
		WHERE status IN ('done', 'outcome_unknown') AND updated_at < ? LIMIT ?)`},
	{"failures", `DELETE FROM failures WHERE rowid IN (SELECT rowid FROM failures WHERE updated_at < ? LIMIT ?)`},
	{"sessions", `DELETE FROM sessions WHERE token_hash IN (SELECT token_hash FROM sessions WHERE expires_at < ? LIMIT ?)`},
}

// Prune deletes integration deliveries, decisions, finished intents, and
// failures older than 14 days, integration thread links older than 180 days,
// plus expired sessions, in chunks of 500. It stops early if ctx is cancelled
// between chunks.
func (d *DB) Prune(ctx context.Context) (PruneResult, error) {
	var res PruneResult
	now := d.now()
	cutoff := now.Add(-retention).UnixMilli()
	threadLinkCutoff := now.Add(-threadLinkRetention).UnixMilli()
	counts := []*int64{&res.Deliveries, &res.ThreadLinks, &res.Decisions, &res.Intents, &res.Failures, &res.Sessions}
	for i, target := range pruneTargets {
		limit := cutoff
		switch target.name {
		case "sessions":
			limit = now.UnixMilli()
		case "integration_thread_links":
			limit = threadLinkCutoff
		}
		for {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			r, err := d.exec(ctx, target.sql, limit, pruneChunkSize)
			if err != nil {
				return res, fmt.Errorf("db: prune %s: %w", target.name, err)
			}
			n, err := rowsAffected(r)
			if err != nil {
				return res, err
			}
			res.Chunks++
			*counts[i] += n
			if n < pruneChunkSize {
				break
			}
		}
	}
	return res, nil
}
