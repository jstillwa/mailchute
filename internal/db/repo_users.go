package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Retention and housekeeping limits.
const (
	DefaultRetentionDays = 14
	draftHistoryLimit    = 20
	sessionTouchInterval = 5 * time.Minute
	retention            = DefaultRetentionDays * 24 * time.Hour
	pruneChunkSize       = 500
	maxLastErrorRunes    = 1000
	defaultDecisionLimit = 100
	maxDecisionLimit     = 1000
)

// ---------------------------------------------------------------- users

// User is a users row.
type User struct {
	ID             string
	OktaIssuer     string
	OktaSub        string
	ADImmutableID  string
	EntraOID       string
	Email          string
	DisplayName    string
	IsAdmin        bool
	InRBACGroup    bool
	SortingEnabled bool
	DryRunOnly     bool
	EnabledAt      time.Time
	TutorialSeenAt string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// NewUser is the identity bound at first login. New users start in shadow
// mode (dry_run_only) with sorting off.
type NewUser struct {
	OktaIssuer    string
	OktaSub       string
	ADImmutableID string
	EntraOID      string
	Email         string
	DisplayName   string
	IsAdmin       bool
	InRBACGroup   bool
}

// ErrADImmutableIDConflict reports an attempt to overwrite an already-bound
// real AD immutable ID or bind an ID already owned by another user.
var ErrADImmutableIDConflict = errors.New("db: AD immutable id conflict")

// unboundADImmutablePrefix marks cloud-only users that do not yet have an
// on-premises AD immutable ID while satisfying the UNIQUE NOT NULL column.
const unboundADImmutablePrefix = "cloud:"

const userColumns = `id, okta_issuer, okta_sub, ad_immutable_id, COALESCE(entra_oid, ''), email, display_name,
	is_admin, in_rbac_group, sorting_enabled, dry_run_only, enabled_at, tutorial_seen_at, created_at, updated_at`

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User
	var enabled, created, updated sql.NullInt64
	err := row.Scan(&u.ID, &u.OktaIssuer, &u.OktaSub, &u.ADImmutableID, &u.EntraOID, &u.Email, &u.DisplayName,
		&u.IsAdmin, &u.InRBACGroup, &u.SortingEnabled, &u.DryRunOnly, &enabled, &u.TutorialSeenAt, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("db: scan user: %w", err)
	}
	if strings.HasPrefix(u.ADImmutableID, unboundADImmutablePrefix) {
		u.ADImmutableID = ""
	}
	u.EnabledAt, u.CreatedAt, u.UpdatedAt = fromMillis(enabled), fromMillis(created), fromMillis(updated)
	return u, nil
}

// CreateUser inserts a user with a random ID. Cloud-only users may omit
// ADImmutableID as long as EntraOID is provided; the DB stores an internal
// unique sentinel and returns ADImmutableID as "" until BindADImmutableID binds
// a real on-premises immutable ID.
func (d *DB) CreateUser(ctx context.Context, nu NewUser) (User, error) {
	nu.OktaIssuer = strings.TrimSpace(nu.OktaIssuer)
	nu.OktaSub = strings.TrimSpace(nu.OktaSub)
	nu.ADImmutableID = strings.TrimSpace(nu.ADImmutableID)
	nu.EntraOID = strings.TrimSpace(nu.EntraOID)
	if nu.OktaIssuer == "" || nu.OktaSub == "" {
		return User{}, errors.New("db: okta issuer and okta sub are required")
	}
	if strings.HasPrefix(nu.ADImmutableID, unboundADImmutablePrefix) {
		return User{}, errors.New("db: reserved AD immutable id prefix")
	}
	if nu.ADImmutableID == "" && nu.EntraOID == "" {
		return User{}, errors.New("db: AD immutable id or Entra oid is required")
	}
	storedAD := nu.ADImmutableID
	if storedAD == "" {
		storedAD = unboundADImmutablePrefix + nu.EntraOID
	}
	id := rand.Text()
	now := d.now().UnixMilli()
	_, err := d.exec(ctx, `INSERT INTO users (id, okta_issuer, okta_sub, ad_immutable_id, entra_oid, email, display_name,
		is_admin, in_rbac_group, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, nu.OktaIssuer, nu.OktaSub, storedAD, nullString(nu.EntraOID), nu.Email, nu.DisplayName,
		boolInt(nu.IsAdmin), boolInt(nu.InRBACGroup), now, now)
	if err != nil {
		return User{}, fmt.Errorf("db: create user: %w", err)
	}
	return d.UserByID(ctx, id)
}

// UserByID loads one user.
func (d *DB) UserByID(ctx context.Context, id string) (User, error) {
	return scanUser(d.sql.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

// UserByOkta loads the user bound to an Okta (issuer, sub) pair.
func (d *DB) UserByOkta(ctx context.Context, issuer, sub string) (User, error) {
	return scanUser(d.sql.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE okta_issuer = ? AND okta_sub = ?`, issuer, sub))
}

// ListUsers returns every user, for RBAC group re-sync and admin views.
func (d *DB) ListUsers(ctx context.Context) ([]User, error) {
	return d.queryUsers(ctx, `SELECT `+userColumns+` FROM users ORDER BY created_at, id`)
}

// ListSortingUsers returns users the runner should sweep: sorting enabled
// and still in the Exchange RBAC group.
func (d *DB) ListSortingUsers(ctx context.Context) ([]User, error) {
	return d.queryUsers(ctx, `SELECT `+userColumns+` FROM users WHERE sorting_enabled = 1 AND in_rbac_group = 1 ORDER BY id`)
}

func (d *DB) queryUsers(ctx context.Context, query string, args ...any) ([]User, error) {
	rows, err := d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UserRepo is a handle whose every query is scoped to one user ID. It is the
// only way to read or write user-owned rows.
type UserRepo struct {
	d      *DB
	userID string
}

// ForUser returns the scoped handle. The user ID must come from the
// authenticated session or a DB row, never from a request parameter.
func (d *DB) ForUser(userID string) *UserRepo {
	return &UserRepo{d: d, userID: userID}
}

// UserID returns the scope.
func (r *UserRepo) UserID() string { return r.userID }

func (r *UserRepo) check() error {
	if r.userID == "" {
		return ErrEmptyUserID
	}
	return nil
}

// User loads the scoped user.
func (r *UserRepo) User(ctx context.Context) (User, error) {
	if err := r.check(); err != nil {
		return User{}, err
	}
	return r.d.UserByID(ctx, r.userID)
}

// updateUser runs UPDATE users SET <set>; set is always a literal from the
// methods below, and every value is a bound parameter.
func (r *UserRepo) updateUser(ctx context.Context, set string, args ...any) error {
	if err := r.check(); err != nil {
		return err
	}
	args = append(args, r.d.now().UnixMilli(), r.userID)
	res, err := r.d.exec(ctx, `UPDATE users SET `+set+`, updated_at = ? WHERE id = ?`, args...)
	if err != nil {
		return fmt.Errorf("db: update user: %w", err)
	}
	return requireRow(res)
}

// SetSortingEnabled turns live sorting on or off. Enabling stamps
// enabled_at, the freshness cutoff for which mail the runner may touch.
func (r *UserRepo) SetSortingEnabled(ctx context.Context, enabled bool) error {
	if enabled {
		return r.updateUser(ctx, `sorting_enabled = 1, enabled_at = ?`, r.d.now().UnixMilli())
	}
	return r.updateUser(ctx, `sorting_enabled = 0`)
}

// SetDryRunOnly toggles shadow mode. Leaving shadow mode (1 -> 0) advances
// enabled_at atomically so pre-existing mail is not replayed live.
func (r *UserRepo) SetDryRunOnly(ctx context.Context, dryRun bool) error {
	if !dryRun {
		return r.updateUser(ctx, `dry_run_only = 0, enabled_at = CASE WHEN dry_run_only = 1 THEN ? ELSE enabled_at END`, r.d.now().UnixMilli())
	}
	return r.updateUser(ctx, `dry_run_only = 1`)
}

// SetInRBACGroup records the latest group check. Losing membership also
// turns sorting off.
func (r *UserRepo) SetInRBACGroup(ctx context.Context, in bool) error {
	if in {
		return r.updateUser(ctx, `in_rbac_group = 1`)
	}
	return r.updateUser(ctx, `in_rbac_group = 0, sorting_enabled = 0`)
}

// SetIsAdmin updates the user's admin role from verified OIDC group claims.
func (r *UserRepo) SetIsAdmin(ctx context.Context, isAdmin bool) error {
	return r.updateUser(ctx, `is_admin = ?`, boolInt(isAdmin))
}

// SetDisplayName updates the user's display name.
func (r *UserRepo) SetDisplayName(ctx context.Context, displayName string) error {
	return r.updateUser(ctx, `display_name = ?`, displayName)
}

// BindADImmutableID performs a one-time binding of an on-premises AD immutable
// ID onto a cloud-only user (or a row whose ad_immutable_id still holds its
// entra_oid fallback). Re-binding to the same value is idempotent; attempting
// to change an already-bound value or claim another user's value returns
// ErrADImmutableIDConflict.
func (r *UserRepo) BindADImmutableID(ctx context.Context, adImmutableID string) error {
	if err := r.check(); err != nil {
		return err
	}
	adImmutableID = strings.TrimSpace(adImmutableID)
	if adImmutableID == "" || strings.HasPrefix(adImmutableID, unboundADImmutablePrefix) {
		return errors.New("db: valid AD immutable id is required")
	}
	res, err := r.d.exec(ctx, `UPDATE users
		SET ad_immutable_id = ?, updated_at = ?
		WHERE id = ?
		  AND (ad_immutable_id = ''
		       OR ad_immutable_id GLOB 'cloud:*'
		       OR (entra_oid IS NOT NULL AND ad_immutable_id = entra_oid)
		       OR ad_immutable_id = ?)`,
		adImmutableID, r.d.now().UnixMilli(), r.userID, adImmutableID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return fmt.Errorf("%w: %v", ErrADImmutableIDConflict, err)
		}
		return fmt.Errorf("db: bind AD immutable id: %w", err)
	}
	n, err := rowsAffected(res)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if _, err := r.d.UserByID(ctx, r.userID); err != nil {
		return err
	}
	return ErrADImmutableIDConflict
}

// MarkTutorialSeen records when the user dismissed the first-load welcome tour.
func (r *UserRepo) MarkTutorialSeen(ctx context.Context) error {
	return r.updateUser(ctx, `tutorial_seen_at = ?`, r.d.now().UTC().Format(time.RFC3339))
}

// PauseUserAndConnections atomically disables sorting for the user and pauses
// all of their active connections.
func (r *UserRepo) PauseUserAndConnections(ctx context.Context) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	var connsPaused int64
	err := r.d.withTx(ctx, func(tx *sql.Tx) error {
		now := r.d.now().UnixMilli()
		res, err := tx.ExecContext(ctx, `UPDATE users SET sorting_enabled = 0, updated_at = ? WHERE id = ?`, now, r.userID)
		if err != nil {
			return err
		}
		if err := requireRow(res); err != nil {
			return err
		}
		cres, err := tx.ExecContext(ctx, `UPDATE integration_connections
			SET status = 'paused', updated_at = ?
			WHERE user_id = ? AND status = 'active'`, now, r.userID)
		if err != nil {
			return err
		}
		connsPaused, err = rowsAffected(cres)
		return err
	})
	if err != nil {
		return 0, wrap("pause user and connections", err)
	}
	return connsPaused, nil
}

// ExecuteGlobalKillSwitch atomically disables sorting for all enabled users
// and pauses all active integration connections.
func (d *DB) ExecuteGlobalKillSwitch(ctx context.Context) (usersPaused int64, connsPaused int64, err error) {
	err = d.withTx(ctx, func(tx *sql.Tx) error {
		now := d.now().UnixMilli()
		ures, err := tx.ExecContext(ctx, `UPDATE users SET sorting_enabled = 0, updated_at = ? WHERE sorting_enabled = 1`, now)
		if err != nil {
			return err
		}
		usersPaused, err = rowsAffected(ures)
		if err != nil {
			return err
		}
		cres, err := tx.ExecContext(ctx, `UPDATE integration_connections SET status = 'paused', updated_at = ? WHERE status = 'active'`, now)
		if err != nil {
			return err
		}
		connsPaused, err = rowsAffected(cres)
		return err
	})
	if err != nil {
		return 0, 0, wrap("execute global kill switch", err)
	}
	return usersPaused, connsPaused, nil
}

// ResetTutorial clears tutorial_seen_at so the welcome tour opens on next board load.
func (r *UserRepo) ResetTutorial(ctx context.Context) error {
	return r.updateUser(ctx, `tutorial_seen_at = ''`)
}

// ------------------------------------------------------------- sessions

// Session is a sessions row. TokenHash is the SHA-256 of the cookie token;
// the raw token is never stored.
type Session struct {
	TokenHash     []byte
	UserID        string
	LastTouchedAt time.Time
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// CreateSession stores a new session for the scoped user.
func (r *UserRepo) CreateSession(ctx context.Context, tokenHash []byte, expiresAt time.Time) error {
	if err := r.check(); err != nil {
		return err
	}
	now := r.d.now().UnixMilli()
	_, err := r.d.exec(ctx, `INSERT INTO sessions (token_hash, user_id, last_touched_at, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		tokenHash, r.userID, now, expiresAt.UnixMilli(), now)
	if err != nil {
		return fmt.Errorf("db: create session: %w", err)
	}
	return nil
}

// DeleteSessions signs the scoped user out everywhere.
func (r *UserRepo) DeleteSessions(ctx context.Context) error {
	if err := r.check(); err != nil {
		return err
	}
	if _, err := r.d.exec(ctx, `DELETE FROM sessions WHERE user_id = ?`, r.userID); err != nil {
		return fmt.Errorf("db: delete sessions: %w", err)
	}
	return nil
}

// SessionByTokenHash resolves a cookie to its unexpired session. It only
// reads.
func (d *DB) SessionByTokenHash(ctx context.Context, tokenHash []byte) (Session, error) {
	var s Session
	var touched, expires, created sql.NullInt64
	err := d.sql.QueryRowContext(ctx, `SELECT token_hash, user_id, last_touched_at, expires_at, created_at
		FROM sessions WHERE token_hash = ? AND expires_at > ?`, tokenHash, d.now().UnixMilli()).
		Scan(&s.TokenHash, &s.UserID, &touched, &expires, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("db: load session: %w", err)
	}
	s.LastTouchedAt, s.ExpiresAt, s.CreatedAt = fromMillis(touched), fromMillis(expires), fromMillis(created)
	return s, nil
}

// TouchSession records activity at most once per 5 minutes and extends the
// expiry to newExpiresAt. It returns false without writing when the session
// was touched recently or has already expired.
func (d *DB) TouchSession(ctx context.Context, s Session, newExpiresAt time.Time) (bool, error) {
	now := d.now()
	if now.Sub(s.LastTouchedAt) < sessionTouchInterval {
		return false, nil
	}
	nowMs := now.UnixMilli()
	cutoffMs := now.Add(-sessionTouchInterval).UnixMilli()
	res, err := d.exec(ctx, `UPDATE sessions SET last_touched_at = ?, expires_at = ?
		WHERE token_hash = ? AND expires_at > ? AND last_touched_at <= ?`,
		nowMs, newExpiresAt.UnixMilli(), s.TokenHash, nowMs, cutoffMs)
	if err != nil {
		return false, fmt.Errorf("db: touch session: %w", err)
	}
	n, err := rowsAffected(res)
	return n > 0, err
}

// DeleteSession signs one session out.
func (d *DB) DeleteSession(ctx context.Context, tokenHash []byte) error {
	if _, err := d.exec(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("db: delete session: %w", err)
	}
	return nil
}

// ---------------------------------------------------------- runner leases

// AcquireLease takes leaseKey for ownerID for ttl if it is free, expired, or
// already ours. It is a single atomic upsert, safe across containers.
func (d *DB) AcquireLease(ctx context.Context, leaseKey, ownerID string, ttl time.Duration) (bool, error) {
	now := d.now()
	res, err := d.exec(ctx, `INSERT INTO runner_leases (lease_key, owner_id, expires_at) VALUES (?, ?, ?)
		ON CONFLICT (lease_key) DO UPDATE SET owner_id = excluded.owner_id, expires_at = excluded.expires_at
		WHERE runner_leases.owner_id = excluded.owner_id OR runner_leases.expires_at <= ?`,
		leaseKey, ownerID, now.Add(ttl).UnixMilli(), now.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("db: acquire lease: %w", err)
	}
	n, err := rowsAffected(res)
	return n == 1, err
}

// RenewLease extends an unexpired lease ownerID still holds. False means
// the lease expired or was lost and the runner must stop work.
func (d *DB) RenewLease(ctx context.Context, leaseKey, ownerID string, ttl time.Duration) (bool, error) {
	now := d.now()
	res, err := d.exec(ctx, `UPDATE runner_leases SET expires_at = ? WHERE lease_key = ? AND owner_id = ? AND expires_at > ?`,
		now.Add(ttl).UnixMilli(), leaseKey, ownerID, now.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("db: renew lease: %w", err)
	}
	n, err := rowsAffected(res)
	return n == 1, err
}

// ReleaseLease gives up a lease on SIGTERM drain so the next container can
// take it immediately.
func (d *DB) ReleaseLease(ctx context.Context, leaseKey, ownerID string) error {
	_, err := d.exec(ctx, `DELETE FROM runner_leases WHERE lease_key = ? AND owner_id = ?`, leaseKey, ownerID)
	return wrap("release lease", err)
}

// ---------------------------------------------------------- admin metrics

// UserMetrics is one row of the /admin health view. It contains no message
// subjects, bodies, or folder names.
type UserMetrics struct {
	UserID           string
	Email            string
	DisplayName      string
	SortingEnabled   bool
	DryRunOnly       bool
	InRBACGroup      bool
	Decisions        int64
	DryRunDecisions  int64
	DeciderDecisions int64
	InputTokens      int64
	OutputTokens     int64
	LastDecidedAt    time.Time
	PoisonFailures   int64
	DeferredFailures int64
	OpenIntents      int64
	DeliveriesSent   int64
	DeliveriesFailed int64
}

// AdminMetrics aggregates per-user activity since the given time with
// GROUP BY queries over decisions, failures, intents, and integration deliveries.
func (d *DB) AdminMetrics(ctx context.Context, since time.Time) ([]UserMetrics, error) {
	sinceMs := since.UnixMilli()
	rows, err := d.sql.QueryContext(ctx, `SELECT u.id, u.email, u.display_name, u.sorting_enabled, u.dry_run_only, u.in_rbac_group,
		COALESCE(dc.total, 0), COALESCE(dc.dry, 0), COALESCE(dc.ai, 0), COALESCE(dc.input_tokens, 0), COALESCE(dc.output_tokens, 0), dc.last_at,
		COALESCE(f.poison, 0), COALESCE(f.deferred, 0), COALESCE(i.open, 0),
		COALESCE(dl.sent, 0), COALESCE(dl.failed, 0)
	FROM users u
	LEFT JOIN (
		SELECT user_id, COUNT(*) AS total, SUM(dry_run) AS dry, SUM(decider_provider <> '') AS ai,
			SUM(input_tokens) AS input_tokens, SUM(output_tokens) AS output_tokens, MAX(decided_at) AS last_at
		FROM decisions WHERE decided_at >= ? GROUP BY user_id
	) dc ON dc.user_id = u.id
	LEFT JOIN (
		SELECT user_id, SUM(kind = 'poison') AS poison, SUM(kind = 'deferred') AS deferred
		FROM failures GROUP BY user_id
	) f ON f.user_id = u.id
	LEFT JOIN (
		SELECT user_id, COUNT(*) AS open FROM execution_intents
		WHERE status IN ('planned', 'moving', 'patching') GROUP BY user_id
	) i ON i.user_id = u.id
	LEFT JOIN (
		SELECT user_id, SUM(status = 'delivered') AS sent, SUM(status = 'failed') AS failed
		FROM integration_deliveries WHERE updated_at >= ? GROUP BY user_id
	) dl ON dl.user_id = u.id
	ORDER BY u.email, u.id`, sinceMs, sinceMs)
	if err != nil {
		return nil, fmt.Errorf("db: admin metrics: %w", err)
	}
	defer rows.Close()
	var out []UserMetrics
	for rows.Next() {
		var m UserMetrics
		var last sql.NullInt64
		if err := rows.Scan(&m.UserID, &m.Email, &m.DisplayName, &m.SortingEnabled, &m.DryRunOnly, &m.InRBACGroup,
			&m.Decisions, &m.DryRunDecisions, &m.DeciderDecisions, &m.InputTokens, &m.OutputTokens, &last,
			&m.PoisonFailures, &m.DeferredFailures, &m.OpenIntents,
			&m.DeliveriesSent, &m.DeliveriesFailed); err != nil {
			return nil, fmt.Errorf("db: admin metrics: %w", err)
		}
		m.LastDecidedAt = fromMillis(last)
		out = append(out, m)
	}
	return out, rows.Err()
}

// --------------------------------------------------------- shared helpers

// escapeLike makes s a literal for LIKE ... ESCAPE '\'.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func truncateRunes(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// wrap adds context to unexpected errors while keeping sentinel errors
// matchable with errors.Is.
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("db: %s: %w", op, err)
}
