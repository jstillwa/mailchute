package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Invariant: a write waits for the writes queued before it, never for writes
// that arrive later. SQLite's own busy handler sleeps between polls, so a
// caller that writes in a loop can lock every other writer out until
// SQLITE_BUSY.
func TestWritersAreNotStarvedByABusyWriter(t *testing.T) {
	const (
		holdLock = 5 * time.Millisecond
		maxWait  = time.Second
	)
	noop := `UPDATE users SET updated_at = updated_at WHERE id = ''`
	for _, write := range []struct {
		name string
		run  func(context.Context, *DB) error
	}{
		{"transaction", func(ctx context.Context, d *DB) error {
			return d.withTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, noop)
				return err
			})
		}},
		{"single statement", func(ctx context.Context, d *DB) error {
			_, err := d.exec(ctx, noop)
			return err
		}},
		{"statement with RETURNING", func(ctx context.Context, d *DB) error {
			var id string
			err := d.execReturning(ctx, &id, noop+` RETURNING id`)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}},
	} {
		t.Run(write.name, func(t *testing.T) {
			d, err := Open(context.Background(), filepath.Join(t.TempDir(), "fair.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			ctx, cancel := context.WithCancel(context.Background())
			looping, stopped := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stopped)
				for i := 0; ctx.Err() == nil; i++ {
					_ = d.withTx(ctx, func(*sql.Tx) error {
						time.Sleep(holdLock)
						return nil
					})
					if i == 0 {
						close(looping)
					}
				}
			}()
			defer func() { cancel(); <-stopped }()
			<-looping
			for i := range 5 {
				start := time.Now()
				if err := write.run(context.Background(), d); err != nil {
					t.Fatalf("write %d failed after %s: %v", i, time.Since(start), err)
				}
				if took := time.Since(start); took > maxWait {
					t.Fatalf("write %d waited %s behind a busy writer, want under %s", i, took, maxWait)
				}
			}
		})
	}
}

func TestQueuedWriteStopsWaitingWhenItsContextEnds(t *testing.T) {
	d, err := Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	release, err := d.acquireWriter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := d.exec(ctx, `DELETE FROM users WHERE id = ''`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued write error = %v, want context.DeadlineExceeded", err)
	}
	release()
	if _, err := d.exec(context.Background(), `DELETE FROM users WHERE id = ''`); err != nil {
		t.Fatalf("write after release: %v", err)
	}
	if age := d.oldestWriteAge(); age != 0 {
		t.Fatalf("stall watchdog still tracks a finished write: %s", age)
	}
}

// Every write must go through the queue, so only db.go may touch the pool's
// write entry points.
func TestRepositoriesWriteOnlyThroughTheQueue(t *testing.T) {
	bypass := regexp.MustCompile("\\.sql\\.(Exec|Begin|Conn)|\\.sql\\.Query\\w*\\(ctx, `\\s*(INSERT|UPDATE|DELETE|REPLACE)")
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if name == "db.go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if hit := bypass.Find(src); hit != nil {
			t.Errorf("%s writes outside the queue: %q", name, hit)
		}
	}
}
