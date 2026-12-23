// Package db owns the single SQLite handle: symlink-safe open, per-connection
// PRAGMAs, expand-only migrations, a read-only readiness probe with a
// writer-stall watchdog, and structurally user-scoped repositories.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
)

// DSN PRAGMAs, applied by the driver to every pooled connection.
var connPragmas = []string{
	"busy_timeout(5000)",
	"foreign_keys(ON)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"temp_store(MEMORY)",
}

const (
	maxOpenConns = 8
	// writerStallThreshold is how long one write may stay in flight before
	// ReadyCheck reports the writer as stalled.
	writerStallThreshold = 30 * time.Second
	// writerQueueTimeout bounds the wait for earlier writes in this process.
	writerQueueTimeout = 5 * time.Second
)

// Errors.
var (
	ErrNotFound               = errors.New("db: not found")
	ErrRevisionConflict       = errors.New("db: draft revision conflict")
	ErrStaleProposal          = errors.New("db: stale coach proposal")
	ErrInvalidTransition      = errors.New("db: invalid intent state transition")
	ErrSchemaTooNew           = errors.New("db: database schema is newer than this binary")
	ErrWriterStalled          = errors.New("db: writer stalled")
	ErrWriterBusy             = errors.New("db: writer busy")
	ErrEmptyUserID            = errors.New("db: empty user id")
	ErrUnsafePath             = errors.New("db: unsafe database path")
	ErrTooManyConnections     = errors.New("db: too many integration connections")
	ErrInvalidConnectionRef   = errors.New("db: invalid integration connection reference")
	ErrPendingDeliveriesLimit = errors.New("db: pending integration deliveries limit reached")
)

func init() {
	// The DSN is built here, but the path comes from the environment;
	// refuse any _pragma value that smuggles a second statement.
	sqlite.StrictPragmas(true)
}

// DB is the process-wide SQLite handle.
type DB struct {
	sql  *sql.DB
	path string

	now            func() time.Time
	stallThreshold time.Duration

	// writer admits one write at a time. Go serves blocked channel senders in
	// arrival order, while SQLite's busy handler lets a frequent writer lock
	// the others out.
	writer chan struct{}

	mu        sync.Mutex
	nextWrite uint64
	inFlight  map[uint64]time.Time
}

// Open prepares path (creating it 0600 if missing, refusing symlinks and
// non-regular files), opens the pool, and applies pending migrations.
func Open(ctx context.Context, path string) (*DB, error) {
	if err := prepareFile(path); err != nil {
		return nil, err
	}
	pool, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("db: open: %w", err)
	}
	pool.SetMaxOpenConns(maxOpenConns)
	pool.SetMaxIdleConns(maxOpenConns)
	d := &DB{
		sql:            pool,
		path:           path,
		now:            time.Now,
		stallThreshold: writerStallThreshold,
		writer:         make(chan struct{}, 1),
		inFlight:       map[uint64]time.Time{},
	}
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: ping: %w", err)
	}
	if err := d.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return d, nil
}

// Close closes the pool.
func (d *DB) Close() error { return d.sql.Close() }

// dsn uses the plain-filename form (no "file:" URI), so SQLite URI
// parameters cannot be injected through the path; prepareFile already
// rejected '?' in it. _txlock=immediate makes every write transaction take
// the write lock up front, so busy_timeout applies instead of a deferred
// read-to-write upgrade failing with SQLITE_BUSY.
func dsn(path string) string {
	q := url.Values{}
	for _, p := range connPragmas {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	return path + "?" + q.Encode()
}

// prepareFile makes sure path is a regular, non-symlinked file with mode
// 0600 before SQLite opens it, and that no -wal/-shm/-journal sidecar is a
// symlink. The Lstat → open → Fstat → Lstat sequence detects a symlink or
// file swap between the checks.
func prepareFile(path string) error {
	if path == "" || strings.ContainsAny(path, "?#\x00") || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return fmt.Errorf("%w: must be a plain file path", ErrUnsafePath)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("db: create directory: %w", err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("db: stat %s: %w", filepath.Base(p), err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s is not a regular file", ErrUnsafePath, filepath.Base(p))
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("db: open file: %w", err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return fmt.Errorf("db: stat file: %w", err)
	}
	now, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("db: stat file: %w", err)
	}
	if !now.Mode().IsRegular() || !os.SameFile(opened, now) {
		return fmt.Errorf("%w: file changed while opening", ErrUnsafePath)
	}
	if opened.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			return fmt.Errorf("db: chmod: %w", err)
		}
	}
	return nil
}

// ReadyCheck is the /readyz probe. It only reads (one SELECT against the
// migrated schema) and reports ErrWriterStalled when any write has been in
// flight longer than the stall threshold.
func (d *DB) ReadyCheck(ctx context.Context) error {
	var one int
	if err := d.sql.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations LIMIT 1`).Scan(&one); err != nil {
		return fmt.Errorf("db: ready check: %w", err)
	}
	if age := d.oldestWriteAge(); age > d.stallThreshold {
		return fmt.Errorf("%w: a write has been running for %s", ErrWriterStalled, age.Truncate(time.Second))
	}
	return nil
}

// acquireWriter waits for this write's turn and tracks it for the stall
// watchdog. Every write must hold the writer; release it with the returned func.
func (d *DB) acquireWriter(ctx context.Context) (func(), error) {
	done := d.beginWrite()
	timeout := time.NewTimer(writerQueueTimeout)
	defer timeout.Stop()
	select {
	case d.writer <- struct{}{}:
		return func() {
			<-d.writer
			done()
		}, nil
	case <-ctx.Done():
		done()
		return nil, ctx.Err()
	case <-timeout.C:
		done()
		return nil, ErrWriterBusy
	}
}

func (d *DB) beginWrite() func() {
	d.mu.Lock()
	d.nextWrite++
	id := d.nextWrite
	d.inFlight[id] = d.now()
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		delete(d.inFlight, id)
		d.mu.Unlock()
	}
}

func (d *DB) oldestWriteAge() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	var oldest time.Duration
	now := d.now()
	for _, started := range d.inFlight {
		if age := now.Sub(started); age > oldest {
			oldest = age
		}
	}
	return oldest
}

// withTx runs fn in one IMMEDIATE transaction, tracked by the stall watchdog.
func (d *DB) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	release, err := d.acquireWriter(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit: %w", err)
	}
	return nil
}

// exec runs one write statement, tracked by the stall watchdog.
func (d *DB) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	release, err := d.acquireWriter(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return d.sql.ExecContext(ctx, query, args...)
}

// execReturning runs one write statement and scans its single RETURNING row into dest.
func (d *DB) execReturning(ctx context.Context, dest any, query string, args ...any) error {
	release, err := d.acquireWriter(ctx)
	if err != nil {
		return err
	}
	defer release()
	return d.sql.QueryRowContext(ctx, query, args...).Scan(dest)
}

// Times are stored as INTEGER Unix milliseconds; NULL is the zero time.

func millis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func fromMillis(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64).UTC()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func rowsAffected(res sql.Result) (int64, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("db: rows affected: %w", err)
	}
	return n, nil
}

func requireRow(res sql.Result) error {
	n, err := rowsAffected(res)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
