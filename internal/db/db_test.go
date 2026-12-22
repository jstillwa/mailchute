package db

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var ctx = context.Background()

func openAt(t *testing.T, path string) *DB {
	t.Helper()
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func openTest(t *testing.T) (*DB, *fakeClock) {
	t.Helper()
	d := openAt(t, filepath.Join(t.TempDir(), "mailchute.db"))
	clk := &fakeClock{t: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)}
	d.now = clk.Now
	return d, clk
}

var userSeq int

func newUser(t *testing.T, d *DB) User {
	t.Helper()
	userSeq++
	u, err := d.CreateUser(ctx, NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       fmt.Sprintf("sub-%d", userSeq),
		ADImmutableID: fmt.Sprintf("anchor-%d", userSeq),
		EntraOID:      fmt.Sprintf("oid-%d", userSeq),
		Email:         fmt.Sprintf("user%d@example.com", userSeq),
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func irWithNodes(ids ...string) []byte {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf(`%q:{"id":%q}`, id, id)
	}
	return []byte(`{"ir_version":1,"root_id":"` + ids[0] + `","nodes":{` + strings.Join(parts, ",") + `}}`)
}

// publish saves irJSON over the current draft and publishes it.
func publish(t *testing.T, r *UserRepo, irJSON []byte) WorkflowVersion {
	t.Helper()
	var rev int64
	if dr, err := r.Draft(ctx); err == nil {
		rev = dr.Revision
	}
	rev, err := r.SaveDraft(ctx, rev, irJSON, "edit")
	if err != nil {
		t.Fatal(err)
	}
	v, err := r.PublishDraft(ctx, rev)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDSNCarriesEveryPragma(t *testing.T) {
	got := dsn("/data/mailchute.db")
	for _, want := range []string{"journal_mode%28WAL%29", "busy_timeout%285000%29", "foreign_keys%28ON%29",
		"synchronous%28NORMAL%29", "temp_store%28MEMORY%29", "_txlock=immediate"} {
		if !strings.Contains(got, want) {
			t.Errorf("dsn %q missing %s", got, want)
		}
	}
	if strings.HasPrefix(got, "file:") {
		t.Error("dsn must use the plain-filename form")
	}
}

func TestPragmasOnEveryPooledConnection(t *testing.T) {
	d, _ := openTest(t)
	var held []func() error
	for i := 0; i < maxOpenConns; i++ {
		c, err := d.sql.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c.Close)
		checks := map[string]string{
			"journal_mode": "wal", "busy_timeout": "5000", "foreign_keys": "1", "synchronous": "1", "temp_store": "2",
		}
		for pragma, want := range checks {
			var got string
			if err := c.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("conn %d: PRAGMA %s = %s, want %s", i, pragma, got, want)
			}
		}
	}
	for _, closeFn := range held {
		closeFn()
	}
}

func TestOpenCreatesFile0600AndTightensExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "new.db")
	openAt(t, path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("new db perm = %o", perm)
	}
	loose := filepath.Join(dir, "loose.db")
	if err := os.WriteFile(loose, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	openAt(t, loose)
	info, _ = os.Stat(loose)
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("existing db perm = %o", perm)
	}
}

func TestOpenRefusesUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.db")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := Open(ctx, link); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlinked db err = %v", err)
	}
	sidecar := filepath.Join(dir, "side.db")
	if err := os.Symlink(target, sidecar+"-wal"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, sidecar); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlinked -wal err = %v", err)
	}
	for _, p := range []string{"", ":memory:", "file:x.db", filepath.Join(dir, "x.db?mode=ro"), filepath.Join(dir, "x.db#f")} {
		if _, err := Open(ctx, p); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("Open(%q) err = %v", p, err)
		}
	}
	if _, err := Open(ctx, dir); err == nil {
		t.Error("opening a directory must fail")
	}
}

func TestMigrationsCreateAllTables(t *testing.T) {
	d, _ := openTest(t)
	rows, err := d.sql.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		got = append(got, n)
	}
	want := []string{"conversation_routes", "decisions", "draft_history", "execution_intents", "failures", "folder_cache",
		"folder_deltas", "gal_group_members", "gal_groups", "gal_users", "graph_subscriptions", "integration_connections",
		"integration_deliveries", "integration_thread_links", "runner_leases", "schema_migrations", "sessions", "users",
		"workflow_drafts", "workflow_versions"}
	if !slices.Equal(got, want) {
		t.Fatalf("tables = %v\nwant     %v", got, want)
	}
	if v, _ := d.SchemaVersion(ctx); v != 6 || v != latestVersion() {
		t.Fatalf("schema version = %d, latest = %d, want 6", v, latestVersion())
	}
}

func TestMigrationsAreExpandOnly(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)\b(DROP|RENAME|DELETE\s+FROM|UPDATE\s+\w+\s+SET)\b`)
	for _, m := range migrations {
		if loc := forbidden.FindStringIndex(m.sql); loc != nil {
			t.Errorf("migration %d %s is not expand-only: %q", m.version, m.name, m.sql[loc[0]:loc[1]])
		}
	}
	for i, m := range migrations {
		if m.version != i+1 {
			t.Errorf("migration versions must be contiguous from 1: index %d has %d", i, m.version)
		}
	}
}

func TestReopenIsIdempotentAndSchemaTooNewRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err = Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := d.exec(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, 'from_the_future', 0)`, latestVersion()+1); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(ctx, path); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("err = %v, want ErrSchemaTooNew", err)
	}
}

func TestReadyCheckIsReadOnly(t *testing.T) {
	d, _ := openTest(t)
	if err := d.ReadyCheck(ctx); err != nil {
		t.Fatal(err)
	}
	// Hold the write lock from another connection: a probe that wrote would
	// block for busy_timeout; a read-only probe returns at once under WAL.
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO runner_leases (lease_key, owner_id, expires_at) VALUES ('held', 'x', 0)`); err != nil {
		t.Fatal(err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := d.ReadyCheck(probeCtx); err != nil {
		t.Fatalf("ReadyCheck blocked behind a writer: %v", err)
	}
}

func TestReadyCheckWriterStallWatchdog(t *testing.T) {
	d, clk := openTest(t)
	done := d.beginWrite()
	clk.Advance(29 * time.Second)
	if err := d.ReadyCheck(ctx); err != nil {
		t.Fatalf("29s write should be ready: %v", err)
	}
	clk.Advance(2 * time.Second)
	if err := d.ReadyCheck(ctx); !errors.Is(err, ErrWriterStalled) {
		t.Fatalf("31s write err = %v", err)
	}
	done()
	if err := d.ReadyCheck(ctx); err != nil {
		t.Fatalf("after write finished: %v", err)
	}
}

func TestUsers(t *testing.T) {
	d, clk := openTest(t)
	u := newUser(t, d)
	if !u.DryRunOnly || u.SortingEnabled || !u.InRBACGroup {
		t.Fatalf("new user defaults = %+v", u)
	}
	if _, err := d.CreateUser(ctx, NewUser{OktaIssuer: u.OktaIssuer, OktaSub: u.OktaSub, ADImmutableID: "other"}); err == nil {
		t.Fatal("duplicate okta binding accepted")
	}
	if _, err := d.CreateUser(ctx, NewUser{OktaIssuer: "i", OktaSub: "s2", ADImmutableID: u.ADImmutableID}); err == nil {
		t.Fatal("duplicate AD anchor accepted")
	}
	got, err := d.UserByOkta(ctx, u.OktaIssuer, u.OktaSub)
	if err != nil || got.ID != u.ID {
		t.Fatalf("UserByOkta = %+v, %v", got, err)
	}
	r := d.ForUser(u.ID)
	clk.Advance(time.Hour)
	if err := r.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	got, _ = r.User(ctx)
	if !got.SortingEnabled || !got.EnabledAt.Equal(clk.Now()) {
		t.Fatalf("enabled = %+v", got)
	}
	if list, _ := d.ListSortingUsers(ctx); len(list) != 1 {
		t.Fatalf("sorting users = %d", len(list))
	}
	if err := r.SetInRBACGroup(ctx, false); err != nil {
		t.Fatal(err)
	}
	got, _ = r.User(ctx)
	if got.InRBACGroup || got.SortingEnabled {
		t.Fatalf("losing the RBAC group must stop sorting: %+v", got)
	}
	if list, _ := d.ListSortingUsers(ctx); len(list) != 0 {
		t.Fatalf("sorting users = %d", len(list))
	}
	if err := d.ForUser("missing").SetDryRunOnly(ctx, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user err = %v", err)
	}
	if _, err := d.UserByID(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user err = %v", err)
	}
}

func TestCloudOnlyUserAndBindADImmutableID(t *testing.T) {
	d, _ := openTest(t)

	// Missing both ADImmutableID and EntraOID is rejected.
	if _, err := d.CreateUser(ctx, NewUser{OktaIssuer: "https://idp", OktaSub: "no-anchor"}); err == nil {
		t.Fatal("expected error when both ADImmutableID and EntraOID are empty")
	}
	// Reserved internal sentinel prefix is rejected from callers.
	if _, err := d.CreateUser(ctx, NewUser{OktaIssuer: "https://idp", OktaSub: "bad-prefix", ADImmutableID: "cloud:fake", EntraOID: "oid-bad"}); err == nil {
		t.Fatal("expected error for reserved cloud: ADImmutableID prefix")
	}

	// Multiple cloud-only users coexist cleanly with empty ADImmutableID.
	c1, err := d.CreateUser(ctx, NewUser{
		OktaIssuer:  "https://idp",
		OktaSub:     "cloud-1",
		EntraOID:    "oid-cloud-1",
		Email:       "c1@example.com",
		InRBACGroup: true,
	})
	if err != nil {
		t.Fatalf("CreateUser(cloud-1): %v", err)
	}
	if c1.ADImmutableID != "" || c1.EntraOID != "oid-cloud-1" {
		t.Fatalf("cloud-1 = %+v, want empty ADImmutableID", c1)
	}
	c2, err := d.CreateUser(ctx, NewUser{
		OktaIssuer:  "https://idp",
		OktaSub:     "cloud-2",
		EntraOID:    "oid-cloud-2",
		Email:       "c2@example.com",
		InRBACGroup: true,
	})
	if err != nil {
		t.Fatalf("CreateUser(cloud-2): %v", err)
	}
	if c2.ADImmutableID != "" || c2.EntraOID != "oid-cloud-2" {
		t.Fatalf("cloud-2 = %+v, want empty ADImmutableID", c2)
	}

	// One-time binding succeeds and is idempotent for the same value.
	r1 := d.ForUser(c1.ID)
	if err := r1.BindADImmutableID(ctx, "ad-real-1"); err != nil {
		t.Fatalf("BindADImmutableID(first): %v", err)
	}
	got1, err := r1.User(ctx)
	if err != nil || got1.ADImmutableID != "ad-real-1" {
		t.Fatalf("after bind: user=%+v err=%v", got1, err)
	}
	if err := r1.BindADImmutableID(ctx, "ad-real-1"); err != nil {
		t.Fatalf("BindADImmutableID(idempotent): %v", err)
	}

	// Attempting to overwrite with a different value fails with ErrADImmutableIDConflict.
	if err := r1.BindADImmutableID(ctx, "ad-other"); !errors.Is(err, ErrADImmutableIDConflict) {
		t.Fatalf("BindADImmutableID(mismatch) err = %v, want ErrADImmutableIDConflict", err)
	}
	// Attempting to bind an ID already owned by c1 onto c2 fails with ErrADImmutableIDConflict.
	if err := d.ForUser(c2.ID).BindADImmutableID(ctx, "ad-real-1"); !errors.Is(err, ErrADImmutableIDConflict) {
		t.Fatalf("BindADImmutableID(collision) err = %v, want ErrADImmutableIDConflict", err)
	}
	// Missing user returns ErrNotFound.
	if err := d.ForUser("missing-user").BindADImmutableID(ctx, "ad-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("BindADImmutableID(missing) err = %v, want ErrNotFound", err)
	}

	// Legacy row where ad_immutable_id == entra_oid upgrades cleanly once, then rejects changes.
	leg, err := d.CreateUser(ctx, NewUser{
		OktaIssuer:    "https://idp",
		OktaSub:       "legacy-cloud",
		ADImmutableID: "oid-legacy",
		EntraOID:      "oid-legacy",
		Email:         "leg@example.com",
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatalf("CreateUser(legacy): %v", err)
	}
	rLeg := d.ForUser(leg.ID)
	if err := rLeg.BindADImmutableID(ctx, "ad-legacy-real"); err != nil {
		t.Fatalf("BindADImmutableID(legacy upgrade): %v", err)
	}
	if err := rLeg.BindADImmutableID(ctx, "ad-legacy-other"); !errors.Is(err, ErrADImmutableIDConflict) {
		t.Fatalf("BindADImmutableID(post-upgrade mismatch) err = %v, want ErrADImmutableIDConflict", err)
	}
}

func TestSessions(t *testing.T) {
	d, clk := openTest(t)
	u := newUser(t, d)
	hash := []byte("0123456789abcdef0123456789abcdef")
	if err := d.ForUser(u.ID).CreateSession(ctx, hash, clk.Now().Add(12*time.Hour)); err != nil {
		t.Fatal(err)
	}
	s, err := d.SessionByTokenHash(ctx, hash)
	if err != nil || s.UserID != u.ID {
		t.Fatalf("session = %+v, %v", s, err)
	}
	clk.Advance(4 * time.Minute)
	if touched, err := d.TouchSession(ctx, s, clk.Now().Add(12*time.Hour)); err != nil || touched {
		t.Fatalf("touch within 5m: %v %v", touched, err)
	}
	clk.Advance(2 * time.Minute)
	if touched, err := d.TouchSession(ctx, s, clk.Now().Add(12*time.Hour)); err != nil || !touched {
		t.Fatalf("touch after 5m: %v %v", touched, err)
	}
	// Concurrent request carrying the same stale snapshot within 5m must not double-write.
	if touched, err := d.TouchSession(ctx, s, clk.Now().Add(12*time.Hour)); err != nil || touched {
		t.Fatalf("concurrent duplicate touch inside 5m must return false: %v %v", touched, err)
	}
	clk.Advance(13 * time.Hour)
	// Delayed request after session expiry must not resurrect an expired session.
	if touched, err := d.TouchSession(ctx, s, clk.Now().Add(12*time.Hour)); err != nil || touched {
		t.Fatalf("touch on expired session must return false: %v %v", touched, err)
	}
	if _, err := d.SessionByTokenHash(ctx, hash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session err = %v", err)
	}
	if err := d.DeleteSession(ctx, hash); err != nil {
		t.Fatal(err)
	}
}

func TestDraftRevisionConflict(t *testing.T) {
	d, _ := openTest(t)
	r := d.ForUser(newUser(t, d).ID)
	if _, err := r.Draft(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no draft err = %v", err)
	}
	if _, err := r.SaveDraft(ctx, 3, irWithNodes("a"), "x"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("first save with nonzero revision err = %v", err)
	}
	rev1, err := r.SaveDraft(ctx, 0, irWithNodes("a"), "load template")
	if err != nil || rev1 != 1 {
		t.Fatalf("first save = %d, %v", rev1, err)
	}
	// Two tabs both loaded revision 1.
	rev2, err := r.SaveDraft(ctx, rev1, irWithNodes("a", "b"), "tab A adds b")
	if err != nil || rev2 != 2 {
		t.Fatalf("tab A = %d, %v", rev2, err)
	}
	if _, err := r.SaveDraft(ctx, rev1, irWithNodes("a", "c"), "tab B adds c"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale tab err = %v", err)
	}
	dr, _ := r.Draft(ctx)
	if dr.Revision != 2 || !strings.Contains(string(dr.IRJSON), `"b"`) {
		t.Fatalf("stale write clobbered draft: %+v", dr)
	}
	if _, err := r.UndoDraft(ctx, rev1); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale undo err = %v", err)
	}
	if _, err := r.PublishDraft(ctx, rev1); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale publish err = %v", err)
	}
	undone, err := r.UndoDraft(ctx, rev2)
	if err != nil || undone.Revision != 3 || strings.Contains(string(undone.IRJSON), `"b"`) {
		t.Fatalf("undo = %+v, %v", undone, err)
	}
	if _, err := r.UndoDraft(ctx, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty history err = %v", err)
	}

	if err := r.SetDraftDeck(ctx, []byte(`[{"id":"s1"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := r.SetPendingCoach(ctx, []byte(`{"after":{}}`)); err != nil {
		t.Fatal(err)
	}
	dr, _ = r.Draft(ctx)
	if dr.Revision != 3 || string(dr.DeckJSON) != `[{"id":"s1"}]` || string(dr.PendingCoachJSON) != `{"after":{}}` {
		t.Fatalf("aux fields = %+v", dr)
	}
	if err := r.SetPendingCoach(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if dr, _ = r.Draft(ctx); dr.PendingCoachJSON != nil {
		t.Fatal("nil must clear pending coach proposal")
	}
}

func TestDraftHistoryCappedAt20(t *testing.T) {
	d, _ := openTest(t)
	r := d.ForUser(newUser(t, d).ID)
	var rev int64
	for i := 0; i < 26; i++ {
		var err error
		rev, err = r.SaveDraft(ctx, rev, irWithNodes(fmt.Sprintf("n%d", i)), fmt.Sprintf("step %d", i))
		if err != nil {
			t.Fatal(err)
		}
	}
	hist, err := r.DraftHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != draftHistoryLimit {
		t.Fatalf("history = %d entries", len(hist))
	}
	if hist[0].Summary != "step 25" || hist[0].Revision != 25 || hist[19].Summary != "step 6" {
		t.Fatalf("history order: first=%q rev=%d last=%q", hist[0].Summary, hist[0].Revision, hist[19].Summary)
	}
}

func TestPublishDraftClearsOrphanedRoutes(t *testing.T) {
	d, _ := openTest(t)
	r := d.ForUser(newUser(t, d).ID)
	v1 := publish(t, r, irWithNodes("root", "keep", "drop"))
	if v1.VersionNum != 1 || !v1.IsActive || v1.IRVersion != 1 {
		t.Fatalf("v1 = %+v", v1)
	}
	for conv, node := range map[string]string{"c-keep": "keep", "c-drop": "drop"} {
		if err := r.SaveConversationRoute(ctx, ConversationRoute{ConversationID: conv, WorkflowVersionID: v1.ID, OriginNodeID: node, DestinationFolder: "F"}); err != nil {
			t.Fatal(err)
		}
	}
	v2 := publish(t, r, irWithNodes("root", "keep"))
	if v2.VersionNum != 2 || !v2.IsActive {
		t.Fatalf("v2 = %+v", v2)
	}
	if _, err := r.ConversationRoute(ctx, "c-drop"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned route survived publish: %v", err)
	}
	if cr, err := r.ConversationRoute(ctx, "c-keep"); err != nil || cr.OriginNodeID != "keep" {
		t.Fatalf("live route = %+v, %v", cr, err)
	}
	if old, _ := r.Version(ctx, v1.ID); old.IsActive {
		t.Fatal("v1 still active")
	}
	if err := r.ActivateVersion(ctx, v1.ID); err != nil {
		t.Fatal(err)
	}
	if act, _ := r.ActiveVersion(ctx); act.ID != v1.ID {
		t.Fatalf("active = %d", act.ID)
	}
	if err := r.SaveConversationRoute(ctx, ConversationRoute{ConversationID: "c-new", WorkflowVersionID: v1.ID, OriginNodeID: "drop", DestinationFolder: "F"}); err != nil {
		t.Fatal(err)
	}
	if err := r.ActivateVersion(ctx, v2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ConversationRoute(ctx, "c-new"); !errors.Is(err, ErrNotFound) {
		t.Fatal("revert must clear routes the activated version lacks")
	}
	if list, _ := r.ListVersions(ctx); len(list) != 2 || list[0].VersionNum != 2 {
		t.Fatalf("versions = %+v", list)
	}
}

func TestExecutionIntents(t *testing.T) {
	d, _ := openTest(t)
	u := newUser(t, d)
	r := d.ForUser(u.ID)
	v := publish(t, r, irWithNodes("a"))
	in := Intent{ImmutableMsgID: "msg-1", WorkflowVersionID: v.ID, InternetMessageID: "<abc@x>", ReceivedAt: time.UnixMilli(1_700_000_000_000).UTC(),
		PlannedEffectsJSON: []byte(`{"placement":"archive"}`), PreActionJSON: []byte(`{"prior_folder_id":"inbox"}`)}
	created, err := r.CreateIntent(ctx, in)
	if err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	in.PlannedEffectsJSON = []byte(`{"placement":"delete"}`)
	created, err = r.CreateIntent(ctx, in)
	if err != nil || created {
		t.Fatalf("duplicate create = %v, %v", created, err)
	}
	got, err := r.Intent(ctx, "msg-1", v.ID)
	if err != nil || string(got.PlannedEffectsJSON) != `{"placement":"archive"}` || got.Status != IntentPlanned ||
		got.InternetMessageID != "<abc@x>" || !got.ReceivedAt.Equal(in.ReceivedAt) {
		t.Fatalf("intent = %+v, %v", got, err)
	}
	if err := r.UpdateIntent(ctx, "msg-1", v.ID, IntentMoving, []byte(`{"moved":false}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateIntent(ctx, Intent{ImmutableMsgID: "msg-2", WorkflowVersionID: v.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateIntent(ctx, Intent{ImmutableMsgID: "msg-3", WorkflowVersionID: v.ID, Status: IntentDone}); err != nil {
		t.Fatal(err)
	}
	open, err := r.ListOpenIntents(ctx)
	if err != nil || len(open) != 2 {
		t.Fatalf("open = %d, %v", len(open), err)
	}
	if ids, _ := d.UserIDsWithOpenIntents(ctx); !slices.Equal(ids, []string{u.ID}) {
		t.Fatalf("users with open intents = %v", ids)
	}
	if err := r.UpdateIntent(ctx, "msg-1", v.ID, IntentOutcomeUnknown, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.UpdateIntent(ctx, "msg-2", v.ID, IntentDone, nil); err != nil {
		t.Fatal(err)
	}
	if open, _ := r.ListOpenIntents(ctx); len(open) != 0 {
		t.Fatalf("open after done = %d", len(open))
	}
	// Terminal states (done, outcome_unknown) and invalid/backward transitions must fail with ErrInvalidTransition.
	for _, badTarget := range []IntentStatus{IntentPlanned, IntentMoving, IntentPatching, IntentOutcomeUnknown} {
		if err := r.UpdateIntent(ctx, "msg-2", v.ID, badTarget, nil); !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("done -> %s: got %v, want ErrInvalidTransition", badTarget, err)
		}
	}
	if err := r.UpdateIntent(ctx, "msg-1", v.ID, IntentDone, nil); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("outcome_unknown -> done: got %v, want ErrInvalidTransition", err)
	}
	if err := r.UpdateIntent(ctx, "msg-1", v.ID, "exploded", nil); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("unknown status: got %v, want ErrInvalidTransition", err)
	}
	// Backward transition moving -> planned must also fail.
	if _, err := r.CreateIntent(ctx, Intent{ImmutableMsgID: "msg-back", WorkflowVersionID: v.ID}); err != nil {
		t.Fatal(err)
	}
	if err := r.UpdateIntent(ctx, "msg-back", v.ID, IntentMoving, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.UpdateIntent(ctx, "msg-back", v.ID, IntentPlanned, nil); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("moving -> planned: got %v, want ErrInvalidTransition", err)
	}
	if err := r.UpdateIntent(ctx, "nope", v.ID, IntentDone, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing intent err = %v", err)
	}
	// Same message under a new workflow version is a new intent.
	v2 := publish(t, r, irWithNodes("a"))
	if created, _ := r.CreateIntent(ctx, Intent{ImmutableMsgID: "msg-1", WorkflowVersionID: v2.ID}); !created {
		t.Fatal("new version must allow a new intent")
	}
}

func TestDecisionsSortSearchAndEscaping(t *testing.T) {
	d, clk := openTest(t)
	r := d.ForUser(newUser(t, d).ID)
	v := publish(t, r, irWithNodes("a"))
	rows := []Decision{
		{ImmutableMsgID: "m1", Sender: "zed@x.y", Subject: "100% off today", DestinationFolder: "Promos"},
		{ImmutableMsgID: "m2", Sender: "amy@x.y", Subject: "file_name report", DestinationFolder: "Reports"},
		{ImmutableMsgID: "m3", Sender: "bob@x.y", Subject: `path C:\temp`, DestinationFolder: "Inbox", DryRun: true},
		{ImmutableMsgID: "m4", Sender: "cat@x.y", Subject: "1000 offers", DestinationFolder: "Promos"},
	}
	for i, dc := range rows {
		clk.Advance(time.Minute)
		dc.WorkflowVersionID = v.ID
		if i == 0 {
			dc.FinalImmutableMsgID, dc.InternetMessageID = "m1-archived", "<m1@x>"
			dc.InputTokens, dc.OutputTokens = 120, 3
			dc.DeciderProvider, dc.DeciderModel = "typesafe_jev", "jev-1.14.0"
		}
		if _, err := r.InsertDecision(ctx, dc); err != nil {
			t.Fatal(err)
		}
	}
	search := func(q DecisionQuery) []string {
		t.Helper()
		got, err := r.ListDecisions(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, dc := range got {
			ids = append(ids, dc.ImmutableMsgID)
		}
		return ids
	}
	if got := search(DecisionQuery{Search: "%"}); !slices.Equal(got, []string{"m1"}) {
		t.Fatalf("literal %% search = %v", got)
	}
	if got := search(DecisionQuery{Search: "_"}); !slices.Equal(got, []string{"m2"}) {
		t.Fatalf("literal _ search = %v", got)
	}
	if got := search(DecisionQuery{Search: `C:\t`}); !slices.Equal(got, []string{"m3"}) {
		t.Fatalf("literal backslash search = %v", got)
	}
	if got := search(DecisionQuery{Search: "' OR '1'='1"}); len(got) != 0 {
		t.Fatalf("injection search = %v", got)
	}
	if got := search(DecisionQuery{Search: "promos"}); len(got) != 2 {
		t.Fatalf("destination search = %v", got)
	}
	if got := search(DecisionQuery{Sort: SortSender, Ascending: true}); !slices.Equal(got, []string{"m2", "m3", "m4", "m1"}) {
		t.Fatalf("sender sort = %v", got)
	}
	if got := search(DecisionQuery{}); !slices.Equal(got, []string{"m4", "m3", "m2", "m1"}) {
		t.Fatalf("default sort = %v", got)
	}
	if got := search(DecisionQuery{Sort: "subject; DROP TABLE users; --"}); len(got) != 4 {
		t.Fatalf("unknown sort must fall back: %v", got)
	}
	if _, err := d.ListUsers(ctx); err != nil {
		t.Fatalf("users table damaged: %v", err)
	}
	if got := search(DecisionQuery{LiveOnly: true, Limit: 2, Offset: 1}); !slices.Equal(got, []string{"m2", "m1"}) {
		t.Fatalf("live paging = %v", got)
	}
	if got := search(DecisionQuery{Since: clk.Now().Add(-90 * time.Second)}); !slices.Equal(got, []string{"m4", "m3"}) {
		t.Fatalf("since = %v", got)
	}
	if cnt, err := r.CountDecisions(ctx, DecisionQuery{LiveOnly: true}); err != nil || cnt != 3 {
		t.Fatalf("CountDecisions(LiveOnly) = %d, err=%v", cnt, err)
	}
	if cnt, err := r.CountDecisions(ctx, DecisionQuery{Search: "promos"}); err != nil || cnt != 2 {
		t.Fatalf("CountDecisions(promos) = %d, err=%v", cnt, err)
	}

	all, _ := r.ListDecisions(ctx, DecisionQuery{Sort: SortReceivedAt, Ascending: true})
	var first Decision
	for _, dc := range all {
		if dc.ImmutableMsgID == "m1" {
			first = dc
		}
	}
	if first.FinalImmutableMsgID != "m1-archived" || first.InternetMessageID != "<m1@x>" || first.InputTokens != 120 ||
		first.OutputTokens != 3 || first.WorkflowVersionID != v.ID || first.DeciderModel != "jev-1.14.0" {
		t.Fatalf("decision round trip = %+v", first)
	}
	if err := r.MarkDecisionRestored(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkDecisionRestored(ctx, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double restore err = %v", err)
	}
	if got := search(DecisionQuery{UnrestoredOnly: true}); slices.Contains(got, "m1") {
		t.Fatalf("restored row listed: %v", got)
	}
	m3, _ := r.Decision(ctx, all[2].ID)
	if !m3.DryRun {
		t.Fatalf("dry_run lost: %+v", m3)
	}
}

func TestFailures(t *testing.T) {
	d, clk := openTest(t)
	r := d.ForUser(newUser(t, d).ID)
	for want := 1; want <= 3; want++ {
		n, err := r.RecordFailure(ctx, Failure{Scope: "inbox", ImmutableMsgID: "m1", Kind: FailurePoison, LastError: "graph 500"})
		if err != nil || n != want {
			t.Fatalf("attempt %d = %d, %v", want, n, err)
		}
	}
	if _, err := r.RecordFailure(ctx, Failure{Scope: "inbox", ImmutableMsgID: "m2", Kind: "broken"}); err == nil {
		t.Fatal("unknown kind accepted")
	}
	if _, err := d.exec(ctx, `INSERT INTO failures (user_id, scope, immutable_msg_id, kind, created_at, updated_at) VALUES (?, 'inbox', 'raw', 'oops', 0, 0)`, r.userID); err == nil {
		t.Fatal("CHECK(kind IN ('poison','deferred')) not enforced")
	}
	long := strings.Repeat("é", 5000)
	if _, err := r.RecordFailure(ctx, Failure{Scope: "inbox", ImmutableMsgID: "m3", Kind: FailureDeferred, LastError: long, NextRetryAt: clk.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f, err := r.Failure(ctx, "inbox", "m3")
	if err != nil || len([]rune(f.LastError)) != maxLastErrorRunes {
		t.Fatalf("truncation: %d runes, %v", len([]rune(f.LastError)), err)
	}
	if due, _ := r.ListDueDeferred(ctx); len(due) != 0 {
		t.Fatalf("not yet due = %d", len(due))
	}
	clk.Advance(2 * time.Hour)
	if due, _ := r.ListDueDeferred(ctx); len(due) != 1 || due[0].ImmutableMsgID != "m3" {
		t.Fatalf("due = %+v", due)
	}
	if err := r.ClearFailure(ctx, "inbox", "m3"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Failure(ctx, "inbox", "m3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cleared failure err = %v", err)
	}
}

func TestFoldersDeltasSubscriptions(t *testing.T) {
	d, _ := openTest(t)
	r := d.ForUser(newUser(t, d).ID)
	folders := []Folder{{Path: "Bills", FolderID: "f1"}, {Path: "Deleted Items/Old", FolderID: "f2", IsUnderDeletedItems: true}}
	if err := r.ReplaceFolderCache(ctx, folders); err != nil {
		t.Fatal(err)
	}
	if err := r.ReplaceFolderCache(ctx, folders[:1]); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.FolderCache(ctx); len(got) != 1 || got[0].FolderID != "f1" {
		t.Fatalf("folder cache = %+v", got)
	}
	if err := r.SaveFolderDelta(ctx, FolderDelta{FolderID: "inbox", DeltaLink: "https://graph/delta?1", SelectFingerprint: "fp"}); err != nil {
		t.Fatal(err)
	}
	if err := r.SaveFolderDelta(ctx, FolderDelta{FolderID: "inbox", DeltaLink: "https://graph/delta?2", SelectFingerprint: "fp"}); err != nil {
		t.Fatal(err)
	}
	if fd, err := r.FolderDelta(ctx, "inbox"); err != nil || fd.DeltaLink != "https://graph/delta?2" {
		t.Fatalf("delta = %+v, %v", fd, err)
	}
	if err := r.DeleteFolderDelta(ctx, "inbox"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FolderDelta(ctx, "inbox"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted delta err = %v", err)
	}
	sub := Subscription{ID: "sub-1", FolderID: "inbox", ClientStateHash: []byte("hash"), ExpiresAt: time.Now().Add(time.Hour), Status: "active"}
	if err := r.SaveSubscription(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if all, _ := d.AllSubscriptions(ctx); len(all) != 1 || all[0].UserID != r.userID {
		t.Fatalf("all subscriptions = %+v", all)
	}
	if err := r.DeleteSubscription(ctx, "sub-1"); err != nil {
		t.Fatal(err)
	}
	if subs, _ := r.Subscriptions(ctx); len(subs) != 0 {
		t.Fatalf("subscriptions = %+v", subs)
	}
}

func TestForUserCrossUserIsolation(t *testing.T) {
	d, _ := openTest(t)
	alice := d.ForUser(newUser(t, d).ID)
	bob := d.ForUser(newUser(t, d).ID)

	av := publish(t, alice, irWithNodes("a", "b"))
	decID, err := alice.InsertDecision(ctx, Decision{ImmutableMsgID: "m", Subject: "alice secret", WorkflowVersionID: av.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alice.CreateIntent(ctx, Intent{ImmutableMsgID: "m", WorkflowVersionID: av.ID}); err != nil {
		t.Fatal(err)
	}
	if err := alice.SaveConversationRoute(ctx, ConversationRoute{ConversationID: "c", WorkflowVersionID: av.ID, OriginNodeID: "b", DestinationFolder: "F"}); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.RecordFailure(ctx, Failure{Scope: "inbox", ImmutableMsgID: "m", Kind: FailurePoison}); err != nil {
		t.Fatal(err)
	}
	if err := alice.ReplaceFolderCache(ctx, []Folder{{Path: "A", FolderID: "fa"}}); err != nil {
		t.Fatal(err)
	}
	if err := alice.SaveFolderDelta(ctx, FolderDelta{FolderID: "inbox", DeltaLink: "l", SelectFingerprint: "f"}); err != nil {
		t.Fatal(err)
	}
	if err := alice.SaveSubscription(ctx, Subscription{ID: "sub-a", FolderID: "inbox", ClientStateHash: []byte("alice"), ExpiresAt: time.Now(), Status: "active"}); err != nil {
		t.Fatal(err)
	}

	// Bob sees nothing of Alice's.
	if _, err := bob.Draft(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob draft err = %v", err)
	}
	if _, err := bob.ActiveVersion(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob active version err = %v", err)
	}
	if _, err := bob.Version(ctx, av.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob read alice version err = %v", err)
	}
	if list, _ := bob.ListDecisions(ctx, DecisionQuery{Search: "alice"}); len(list) != 0 {
		t.Errorf("bob sees alice decisions: %+v", list)
	}
	if _, err := bob.Decision(ctx, decID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob read alice decision err = %v", err)
	}
	if open, _ := bob.ListOpenIntents(ctx); len(open) != 0 {
		t.Errorf("bob sees alice intents")
	}
	if _, err := bob.ConversationRoute(ctx, "c"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob read alice route err = %v", err)
	}
	if _, err := bob.Failure(ctx, "inbox", "m"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob read alice failure err = %v", err)
	}
	if fc, _ := bob.FolderCache(ctx); len(fc) != 0 {
		t.Errorf("bob sees alice folders")
	}
	if _, err := bob.FolderDelta(ctx, "inbox"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob read alice delta err = %v", err)
	}
	if subs, _ := bob.Subscriptions(ctx); len(subs) != 0 {
		t.Errorf("bob sees alice subscriptions")
	}

	// Bob cannot change Alice's rows.
	if err := bob.MarkDecisionRestored(ctx, decID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob restore alice decision err = %v", err)
	}
	if err := bob.UpdateIntent(ctx, "m", av.ID, IntentDone, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob update alice intent err = %v", err)
	}
	if err := bob.ActivateVersion(ctx, av.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob activate alice version err = %v", err)
	}
	if err := bob.SaveConversationRoute(ctx, ConversationRoute{ConversationID: "c2", WorkflowVersionID: av.ID, OriginNodeID: "a", DestinationFolder: "F"}); err == nil {
		t.Error("composite FK must reject a route on another user's version")
	}
	if _, err := bob.CreateIntent(ctx, Intent{ImmutableMsgID: "m", WorkflowVersionID: av.ID}); err == nil {
		t.Error("composite FK must reject an intent on another user's version")
	}
	if _, err := bob.InsertDecision(ctx, Decision{ImmutableMsgID: "m", WorkflowVersionID: av.ID}); err == nil {
		t.Error("composite FK must reject a decision on another user's version")
	}
	if err := bob.SaveSubscription(ctx, Subscription{ID: "sub-a", FolderID: "x", ClientStateHash: []byte("bob"), ExpiresAt: time.Now(), Status: "active"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob hijack subscription err = %v", err)
	}
	if subs, _ := alice.Subscriptions(ctx); len(subs) != 1 || string(subs[0].ClientStateHash) != "alice" {
		t.Errorf("alice subscription changed: %+v", subs)
	}
	_ = bob.DeleteConversationRoute(ctx, "c")
	_ = bob.ClearFailure(ctx, "inbox", "m")
	_ = bob.DeleteFolderDelta(ctx, "inbox")
	_ = bob.DeleteSubscription(ctx, "sub-a")
	_ = bob.DeleteSessions(ctx)
	if _, err := alice.ConversationRoute(ctx, "c"); err != nil {
		t.Errorf("bob deleted alice route: %v", err)
	}
	if _, err := alice.Failure(ctx, "inbox", "m"); err != nil {
		t.Errorf("bob cleared alice failure: %v", err)
	}
	if _, err := alice.FolderDelta(ctx, "inbox"); err != nil {
		t.Errorf("bob deleted alice delta: %v", err)
	}
	if subs, _ := alice.Subscriptions(ctx); len(subs) != 1 {
		t.Errorf("bob deleted alice subscription")
	}

	empty := d.ForUser("")
	if _, err := empty.Draft(ctx); !errors.Is(err, ErrEmptyUserID) {
		t.Errorf("empty scope err = %v", err)
	}
	if _, err := empty.ListDecisions(ctx, DecisionQuery{}); !errors.Is(err, ErrEmptyUserID) {
		t.Errorf("empty scope err = %v", err)
	}
}

func TestRunnerLeasesTwoOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lease.db")
	clk := &fakeClock{t: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)}
	oldC, newC := openAt(t, path), openAt(t, path) // two containers during a rolling deploy
	oldC.now, newC.now = clk.Now, clk.Now
	const key, ttl = "runner", 30 * time.Second

	mustLease := func(ok bool, err error, want bool, what string) {
		t.Helper()
		if err != nil || ok != want {
			t.Fatalf("%s = %v, %v (want %v)", what, ok, err, want)
		}
	}
	ok, err := oldC.AcquireLease(ctx, key, "old", ttl)
	mustLease(ok, err, true, "old acquire")
	ok, err = newC.AcquireLease(ctx, key, "new", ttl)
	mustLease(ok, err, false, "new acquire while held")
	ok, err = oldC.AcquireLease(ctx, key, "old", ttl)
	mustLease(ok, err, true, "old re-acquire own lease")
	clk.Advance(20 * time.Second)
	ok, err = oldC.RenewLease(ctx, key, "old", ttl)
	mustLease(ok, err, true, "old renew")
	clk.Advance(29 * time.Second)
	ok, err = newC.AcquireLease(ctx, key, "new", ttl)
	mustLease(ok, err, false, "new acquire before expiry")
	clk.Advance(2 * time.Second)
	// Expired owner cannot renew even BEFORE new owner takes over.
	ok, err = oldC.RenewLease(ctx, key, "old", ttl)
	mustLease(ok, err, false, "old renew after expiry before takeover")
	ok, err = newC.AcquireLease(ctx, key, "new", ttl)
	mustLease(ok, err, true, "new acquire after expiry")
	ok, err = oldC.RenewLease(ctx, key, "old", ttl)
	mustLease(ok, err, false, "old renew after takeover")
	ok, err = oldC.AcquireLease(ctx, key, "old", ttl)
	mustLease(ok, err, false, "old acquire after takeover")
	if err := oldC.ReleaseLease(ctx, key, "old"); err != nil {
		t.Fatal(err)
	}
	ok, err = newC.RenewLease(ctx, key, "new", ttl)
	mustLease(ok, err, true, "old release must not drop new's lease")
	if err := newC.ReleaseLease(ctx, key, "new"); err != nil {
		t.Fatal(err)
	}
	ok, err = oldC.AcquireLease(ctx, key, "old", ttl)
	mustLease(ok, err, true, "acquire after SIGTERM release")
}

func TestRunnerLeaseContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.db")
	a, b := openAt(t, path), openAt(t, path)
	for round := 0; round < 20; round++ {
		key := fmt.Sprintf("lease-%d", round)
		var wg sync.WaitGroup
		wins := make([]bool, 2)
		errs := make([]error, 2)
		for i, h := range []*DB{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				wins[i], errs[i] = h.AcquireLease(ctx, key, fmt.Sprintf("owner-%d", i), time.Minute)
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d errors: %v %v", round, errs[0], errs[1])
		}
		if wins[0] == wins[1] {
			t.Fatalf("round %d: exactly one owner must win, got %v", round, wins)
		}
	}
}

func TestPruneChunked(t *testing.T) {
	d, clk := openTest(t)
	u := newUser(t, d)
	r := d.ForUser(u.ID)
	v := publish(t, r, irWithNodes("a"))
	conn, err := r.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "slack",
		Name:              "Ops",
		ConfigJSON:        []byte(`{"channel":"#ops"}`),
		SecretsCiphertext: []byte("enc-secret"),
	})
	if err != nil {
		t.Fatal(err)
	}
	old := clk.Now().Add(-15 * 24 * time.Hour).UnixMilli()
	fresh := clk.Now().Add(-13 * 24 * time.Hour).UnixMilli()
	const oldDecisions = 2*pruneChunkSize + 205
	tx, _ := d.sql.BeginTx(ctx, nil)
	var oldDecID, freshDecID int64
	for i := 0; i < oldDecisions; i++ {
		var id int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, workflow_version_id, decided_at) VALUES (?, ?, ?, ?) RETURNING id`,
			u.ID, fmt.Sprintf("old-%d", i), v.ID, old).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			oldDecID = id
		}
	}
	for i := 0; i < 3; i++ {
		var id int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, workflow_version_id, decided_at) VALUES (?, ?, ?, ?) RETURNING id`,
			u.ID, fmt.Sprintf("new-%d", i), v.ID, fresh).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			freshDecID = id
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, attempts, next_attempt_at, created_at, updated_at)
		VALUES ('del_old', ?, ?, 'old-0', ?, 'n1', ?, x'', 'delivered', 1, ?, ?, ?)`,
		u.ID, oldDecID, v.ID, conn.ID, old, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, attempts, next_attempt_at, created_at, updated_at)
		VALUES ('del_fresh', ?, ?, 'new-0', ?, 'n1', ?, x'', 'delivered', 1, ?, ?, ?)`,
		u.ID, freshDecID, v.ID, conn.ID, fresh, fresh, fresh); err != nil {
		t.Fatal(err)
	}
	oldLink := clk.Now().Add(-181 * 24 * time.Hour).UnixMilli()
	freshLink := clk.Now().Add(-30 * 24 * time.Hour).UnixMilli()
	if _, err := tx.ExecContext(ctx, `INSERT INTO integration_thread_links (user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'conv-old', ?, 'ITHELP', 'n1', 'https://acme.atlassian.net', 'ITHELP-1', 0, '<r1@ex>', '<r1@ex>', ?)`,
		u.ID, conn.ID, oldLink); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO integration_thread_links (user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'conv-fresh', ?, 'ITHELP', 'n1', 'https://acme.atlassian.net', 'ITHELP-2', 0, '<r2@ex>', '<r2@ex>', ?)`,
		u.ID, conn.ID, freshLink); err != nil {
		t.Fatal(err)
	}
	tx.ExecContext(ctx, `INSERT INTO execution_intents (user_id, immutable_msg_id, workflow_version_id, planned_effects_json, status, updated_at) VALUES (?, 'done-old', ?, '{}', 'done', ?)`, u.ID, v.ID, old)
	tx.ExecContext(ctx, `INSERT INTO execution_intents (user_id, immutable_msg_id, workflow_version_id, planned_effects_json, status, updated_at) VALUES (?, 'open-old', ?, '{}', 'moving', ?)`, u.ID, v.ID, old)
	tx.ExecContext(ctx, `INSERT INTO failures (user_id, scope, immutable_msg_id, kind, created_at, updated_at) VALUES (?, 'inbox', 'f-old', 'poison', ?, ?)`, u.ID, old, old)
	tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, last_touched_at, expires_at, created_at) VALUES (x'01', ?, 0, ?, 0)`, u.ID, clk.Now().Add(-time.Minute).UnixMilli())
	tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, last_touched_at, expires_at, created_at) VALUES (x'02', ?, 0, ?, 0)`, u.ID, clk.Now().Add(time.Hour).UnixMilli())
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	res, err := d.Prune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := PruneResult{Decisions: oldDecisions, Intents: 1, Failures: 1, Sessions: 1, Deliveries: 1, ThreadLinks: 1, Chunks: 3 + 1 + 1 + 1 + 1 + 1}
	if res != want {
		t.Fatalf("prune = %+v, want %+v", res, want)
	}
	var linksLeft int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_thread_links`).Scan(&linksLeft)
	if linksLeft != 1 {
		t.Fatalf("integration_thread_links left = %d, want 1", linksLeft)
	}
	var left int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions`).Scan(&left)
	if left != 3 {
		t.Fatalf("decisions left = %d", left)
	}
	var delLeft int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries`).Scan(&delLeft)
	if delLeft != 1 {
		t.Fatalf("integration_deliveries left = %d, want 1", delLeft)
	}
	if open, _ := r.ListOpenIntents(ctx); len(open) != 1 {
		t.Fatal("open intents must never be pruned")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.Prune(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled prune err = %v", err)
	}
}

func TestAdminMetricsAggregatesWithoutMailContent(t *testing.T) {
	d, clk := openTest(t)
	a, b := newUser(t, d), newUser(t, d)
	ra, rb := d.ForUser(a.ID), d.ForUser(b.ID)
	va := publish(t, ra, irWithNodes("a"))
	for i := 0; i < 3; i++ {
		ra.InsertDecision(ctx, Decision{ImmutableMsgID: fmt.Sprintf("a%d", i), Subject: "TOP SECRET", Sender: "spy@x", WorkflowVersionID: va.ID,
			DeciderProvider: map[bool]string{true: "typesafe_jev"}[i > 0], InputTokens: 10, OutputTokens: 1, DryRun: i == 2})
	}
	ra.InsertDecision(ctx, Decision{ImmutableMsgID: "ancient", DecidedAt: clk.Now().Add(-48 * time.Hour)})
	ra.RecordFailure(ctx, Failure{Scope: "inbox", ImmutableMsgID: "p", Kind: FailurePoison})
	ra.RecordFailure(ctx, Failure{Scope: "inbox", ImmutableMsgID: "q", Kind: FailureDeferred})
	ra.CreateIntent(ctx, Intent{ImmutableMsgID: "open", WorkflowVersionID: va.ID})

	metrics, err := d.AdminMetrics(ctx, clk.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]UserMetrics{}
	for _, m := range metrics {
		byID[m.UserID] = m
	}
	ma := byID[a.ID]
	if ma.Decisions != 3 || ma.DryRunDecisions != 1 || ma.DeciderDecisions != 2 || ma.InputTokens != 30 || ma.OutputTokens != 3 ||
		ma.PoisonFailures != 1 || ma.DeferredFailures != 1 || ma.OpenIntents != 1 || ma.LastDecidedAt.IsZero() {
		t.Fatalf("alice metrics = %+v", ma)
	}
	if mb := byID[b.ID]; mb.Decisions != 0 || mb.UserID != rb.userID || !mb.LastDecidedAt.IsZero() {
		t.Fatalf("bob metrics = %+v", mb)
	}
	typ := reflect.TypeOf(UserMetrics{})
	for i := 0; i < typ.NumField(); i++ {
		name := strings.ToLower(typ.Field(i).Name)
		for _, banned := range []string{"subject", "sender", "folder", "body", "trace"} {
			if strings.Contains(name, banned) {
				t.Errorf("UserMetrics.%s exposes mail content", typ.Field(i).Name)
			}
		}
	}
	if s := fmt.Sprintf("%+v", metrics); strings.Contains(s, "TOP SECRET") || strings.Contains(s, "spy@x") {
		t.Fatal("admin metrics leak mail content")
	}
}

func TestConcurrentWritersNeverBusy(t *testing.T) {
	d, _ := openTest(t)
	var repos []*UserRepo
	for i := 0; i < 4; i++ {
		repos = append(repos, d.ForUser(newUser(t, d).ID))
	}
	var wg sync.WaitGroup
	errs := make(chan error, 1000)
	for _, r := range repos {
		wg.Add(2)
		go func() {
			defer wg.Done()
			var rev int64
			for i := 0; i < 40; i++ {
				next, err := r.SaveDraft(ctx, rev, irWithNodes(fmt.Sprintf("n%d", i)), "edit")
				if err != nil {
					errs <- err
					return
				}
				rev = next
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if _, err := r.InsertDecision(ctx, Decision{ImmutableMsgID: fmt.Sprintf("m%d", i)}); err != nil {
					errs <- err
					return
				}
				if err := d.ReadyCheck(ctx); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}
}

func TestGALCacheSearchMembershipAndAssistantState(t *testing.T) {
	d, _ := openTest(t)
	if v, err := d.SchemaVersion(ctx); err != nil || v < 4 {
		t.Fatalf("schema version = %d, err=%v", v, err)
	}

	var users []GALUser
	for i := 0; i < 30; i++ {
		dept := "Software Engineering"
		country := "United States"
		if i%3 == 0 {
			dept = "Clinical Ops"
			country = "Israel"
		}
		users = append(users, GALUser{
			EntraOID:    fmt.Sprintf("oid-%02d", i),
			Email:       fmt.Sprintf("User_%02d@example.com", i),
			DisplayName: fmt.Sprintf("100%% Engineer %02d", i),
			Department:  dept,
			JobTitle:    "Staff",
			Country:     country,
		})
	}
	groups := []GALGroup{
		{EntraID: "grp-sw", DisplayName: "Software Team", Mail: "sw@example.com"},
		{EntraID: "grp-lead", DisplayName: "Leadership", Mail: "lead@example.com"},
	}
	members := map[string][]string{
		"grp-sw":   {"user_01@example.com", "USER_01@example.com", "user_02@example.com"},
		"grp-lead": {"user_00@example.com"},
	}
	if err := d.ReplaceGALSnapshot(ctx, users, groups, members); err != nil {
		t.Fatalf("ReplaceGALSnapshot: %v", err)
	}

	// SearchGAL escapes LIKE metacharacters (% and _) and caps limit <= 25.
	resPct, err := d.SearchGAL(ctx, "100%", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(resPct.Users) != 25 {
		t.Fatalf("expected limit capped at 25, got %d", len(resPct.Users))
	}
	resUnder, err := d.SearchGAL(ctx, "user_01", 10)
	if err != nil || len(resUnder.Users) != 1 || resUnder.Users[0].Email != "user_01@example.com" || resUnder.Users[0].Country != "United States" {
		t.Fatalf("literal underscore search failed: %+v err=%v", resUnder.Users, err)
	}
	resIsrael, err := d.SearchGAL(ctx, "Israel", 20)
	if err != nil || len(resIsrael.Users) != 10 {
		t.Fatalf("SearchGAL(Israel) failed: got %d users err=%v", len(resIsrael.Users), err)
	}
	resSw, err := d.SearchGAL(ctx, "Software", 10)
	if err != nil || len(resSw.Departments) != 1 || resSw.Departments[0].MemberCount != 20 || len(resSw.Groups) != 1 || resSw.Groups[0].MemberCount != 2 {
		t.Fatalf("department/group counts wrong: %+v err=%v", resSw, err)
	}

	// IsGALMember checks dept: and group: case-insensitively and fails closed on unknown/empty.
	if ok, err := d.IsGALMember(ctx, "dept:software engineering", "USER_01@EXAMPLE.COM"); err != nil || !ok {
		t.Fatalf("dept match failed: ok=%v err=%v", ok, err)
	}
	if ok, err := d.IsGALMember(ctx, "dept:Software Engineering", "user_00@example.com"); err != nil || ok {
		t.Fatalf("unexpected dept match for Clinical Ops user: ok=%v err=%v", ok, err)
	}
	if ok, err := d.IsGALMember(ctx, "group:grp-sw", "USER_02@example.com"); err != nil || !ok {
		t.Fatalf("group match failed: ok=%v err=%v", ok, err)
	}
	for _, badRef := range []string{"", "dept:", "group:", "unknown:grp-sw", "group:missing"} {
		if ok, err := d.IsGALMember(ctx, badRef, "user_01@example.com"); err != nil || ok {
			t.Fatalf("expected false for %q, got ok=%v err=%v", badRef, ok, err)
		}
	}

	summary, err := d.ListGALSummary(ctx)
	if err != nil || len(summary.Users) != 30 || len(summary.Departments) != 2 || len(summary.Groups) != 2 {
		t.Fatalf("ListGALSummary = %+v, err=%v", summary, err)
	}
	if summary.Users[0].Country == "" {
		t.Fatalf("expected Country populated in ListGALSummary, got %+v", summary.Users[0])
	}

	// User-scoped AssistantState isolation.
	ua, ub := newUser(t, d), newUser(t, d)
	ra, rb := d.ForUser(ua.ID), d.ForUser(ub.ID)
	if _, err := ra.SaveDraft(ctx, 0, irWithNodes("a"), "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := rb.SaveDraft(ctx, 0, irWithNodes("b"), "init"); err != nil {
		t.Fatal(err)
	}
	if err := ra.SaveAssistantState(ctx, `{"turns":[{"role":"user","content":"alice"}]}`); err != nil {
		t.Fatal(err)
	}
	da, _ := ra.Draft(ctx)
	dbDraft, _ := rb.Draft(ctx)
	if !strings.Contains(string(da.AssistantStateJSON), "alice") {
		t.Fatalf("expected alice assistant state, got %q", string(da.AssistantStateJSON))
	}
	if len(dbDraft.AssistantStateJSON) != 0 {
		t.Fatalf("bob assistant state leaked: %q", string(dbDraft.AssistantStateJSON))
	}
	if err := ra.ClearAssistantState(ctx); err != nil {
		t.Fatal(err)
	}
	da2, _ := ra.Draft(ctx)
	if len(da2.AssistantStateJSON) != 0 {
		t.Fatalf("expected cleared assistant state, got %q", string(da2.AssistantStateJSON))
	}

	// Tutorial seen/reset lifecycle (migration 003).
	if ua.TutorialSeenAt != "" {
		t.Fatalf("expected empty TutorialSeenAt initially, got %q", ua.TutorialSeenAt)
	}
	if err := ra.MarkTutorialSeen(ctx); err != nil {
		t.Fatal(err)
	}
	uaSeen, _ := ra.User(ctx)
	if uaSeen.TutorialSeenAt == "" {
		t.Fatal("expected TutorialSeenAt populated after MarkTutorialSeen")
	}
	if err := ra.ResetTutorial(ctx); err != nil {
		t.Fatal(err)
	}
	uaReset, _ := ra.User(ctx)
	if uaReset.TutorialSeenAt != "" {
		t.Fatalf("expected empty TutorialSeenAt after ResetTutorial, got %q", uaReset.TutorialSeenAt)
	}
}

func TestCompleteIntentWithDecisionAtomicAndIdempotent(t *testing.T) {
	d, clk := openTest(t)
	u := newUser(t, d)
	r := d.ForUser(u.ID)
	v := publish(t, r, irWithNodes("a"))

	// Seed 105 unrelated live decisions so any 100-row scan would miss older rows.
	for i := 0; i < 105; i++ {
		clk.Advance(time.Second)
		if _, err := r.InsertDecision(ctx, Decision{
			ImmutableMsgID:    fmt.Sprintf("other-%03d", i),
			WorkflowVersionID: v.ID,
			Sender:            "other@example.com",
			Subject:           "Other",
			DestinationFolder: "Archive",
			DryRun:            false,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Create open intent in IntentPatching + failure row.
	if _, err := r.CreateIntent(ctx, Intent{
		ImmutableMsgID:     "target-msg",
		WorkflowVersionID:  v.ID,
		InternetMessageID:  "<target@ex>",
		PlannedEffectsJSON: []byte(`{"placement":"archive"}`),
		Status:             IntentPatching,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RecordFailure(ctx, Failure{Scope: "inbox", ImmutableMsgID: "target-msg", Kind: FailureDeferred, LastError: "temp"}); err != nil {
		t.Fatal(err)
	}

	// 1. Failure during route write (invalid FK workflow_version_id=999999) rolls back ENTIRE tx:
	// intent must stay IntentPatching, decision must not be inserted, failure must remain.
	err := r.CompleteIntentWithDecision(ctx, CompleteIntentInput{
		ImmutableMsgID:     "target-msg",
		WorkflowVersionID:  v.ID,
		AppliedEffectsJSON: []byte(`{"moved":true,"patched":true}`),
		Decision: Decision{
			ImmutableMsgID:      "target-msg",
			FinalImmutableMsgID: "target-msg-arch",
			WorkflowVersionID:   v.ID,
			Sender:              "vip@example.com",
			Subject:             "Important",
			DestinationFolder:   "Archive",
		},
		Route: &ConversationRoute{
			ConversationID:    "conv-1",
			WorkflowVersionID: 999999, // FK violation triggers rollback
			OriginNodeID:      "a",
			DestinationFolder: "Archive",
		},
		ClearFailureScope: "inbox",
	})
	if err == nil {
		t.Fatal("expected CompleteIntentWithDecision to fail on invalid route FK")
	}
	intentAfterFail, err := r.Intent(ctx, "target-msg", v.ID)
	if err != nil || intentAfterFail.Status != IntentPatching {
		t.Fatalf("expected intent rolled back to IntentPatching, got %+v err=%v", intentAfterFail, err)
	}
	if _, fErr := r.Failure(ctx, "inbox", "target-msg"); fErr != nil {
		t.Fatalf("expected failure preserved on rollback, got %v", fErr)
	}
	if cnt, _ := r.CountDecisions(ctx, DecisionQuery{Search: "Important"}); cnt != 0 {
		t.Fatalf("expected 0 decisions inserted on rollback, got %d", cnt)
	}

	// 2. Retry with valid route commits atomically.
	if err := r.CompleteIntentWithDecision(ctx, CompleteIntentInput{
		ImmutableMsgID:     "target-msg",
		WorkflowVersionID:  v.ID,
		AppliedEffectsJSON: []byte(`{"moved":true,"patched":true}`),
		Decision: Decision{
			ImmutableMsgID:      "target-msg",
			FinalImmutableMsgID: "target-msg-arch",
			WorkflowVersionID:   v.ID,
			Sender:              "vip@example.com",
			Subject:             "Important",
			DestinationFolder:   "Archive",
		},
		Route: &ConversationRoute{
			ConversationID:    "conv-1",
			WorkflowVersionID: v.ID,
			OriginNodeID:      "a",
			DestinationFolder: "Archive",
		},
		ClearFailureScope: "inbox",
	}); err != nil {
		t.Fatalf("retry CompleteIntentWithDecision: %v", err)
	}
	intentDone, _ := r.Intent(ctx, "target-msg", v.ID)
	if intentDone.Status != IntentDone {
		t.Fatalf("expected IntentDone, got %s", intentDone.Status)
	}
	if cnt, _ := r.CountDecisions(ctx, DecisionQuery{Search: "Important"}); cnt != 1 {
		t.Fatalf("expected 1 decision after retry, got %d", cnt)
	}
	if _, fErr := r.Failure(ctx, "inbox", "target-msg"); !errors.Is(fErr, ErrNotFound) {
		t.Fatalf("expected failure cleared, got %v", fErr)
	}

	// 3. Idempotent decision check when a matching decision already exists beyond top 100 rows.
	if _, err := r.CreateIntent(ctx, Intent{
		ImmutableMsgID:     "other-000",
		WorkflowVersionID:  v.ID,
		PlannedEffectsJSON: []byte(`{}`),
		Status:             IntentPatching,
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.CompleteIntentWithDecision(ctx, CompleteIntentInput{
		ImmutableMsgID:    "other-000",
		WorkflowVersionID: v.ID,
		Decision: Decision{
			ImmutableMsgID:    "other-000",
			WorkflowVersionID: v.ID,
			Sender:            "other@example.com",
			Subject:           "Other",
			DestinationFolder: "Archive",
		},
	}); err != nil {
		t.Fatalf("CompleteIntentWithDecision with >100 prior decisions: %v", err)
	}
	var dupCount int
	if err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE user_id = ? AND immutable_msg_id = 'other-000' AND workflow_version_id = ?`, u.ID, v.ID).Scan(&dupCount); err != nil {
		t.Fatal(err)
	}
	if dupCount != 1 {
		t.Fatalf("expected exact idempotency (1 decision for other-000), got %d", dupCount)
	}
}

func TestApplyCoachProposalAtomicAndStalePreservation(t *testing.T) {
	d, _ := openTest(t)
	u := newUser(t, d)
	r := d.ForUser(u.ID)

	if _, err := r.SaveDraft(ctx, 0, irWithNodes("a"), "init"); err != nil {
		t.Fatal(err)
	}
	propA := []byte(`{"node_id":"a","source_revision":1,"tag":"A"}`)
	if err := r.SetPendingCoach(ctx, propA); err != nil {
		t.Fatal(err)
	}

	// 1. Revision conflict preserves pending_coach_json and draft.
	if _, err := r.ApplyCoachProposal(ctx, 99, propA, irWithNodes("b"), "stale rev"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}
	dr, _ := r.Draft(ctx)
	if dr.Revision != 1 || string(dr.PendingCoachJSON) != string(propA) {
		t.Fatalf("conflict mutated draft or wiped proposal: rev=%d pending=%q", dr.Revision, string(dr.PendingCoachJSON))
	}

	// 2. Concurrent newer proposal replaces propA; stale apply with propA fails and preserves propB.
	propB := []byte(`{"node_id":"a","source_revision":1,"tag":"B"}`)
	if err := r.SetPendingCoach(ctx, propB); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ApplyCoachProposal(ctx, 1, propA, irWithNodes("b"), "stale proposal"); !errors.Is(err, ErrStaleProposal) {
		t.Fatalf("expected ErrStaleProposal, got %v", err)
	}
	dr2, _ := r.Draft(ctx)
	if dr2.Revision != 1 || string(dr2.PendingCoachJSON) != string(propB) {
		t.Fatalf("stale apply mutated draft or wiped newer proposal B: rev=%d pending=%q", dr2.Revision, string(dr2.PendingCoachJSON))
	}

	// 3. Matching revision and proposal atomically updates draft and clears pending_coach_json.
	newRev, err := r.ApplyCoachProposal(ctx, 1, propB, irWithNodes("b"), "apply B")
	if err != nil || newRev != 2 {
		t.Fatalf("ApplyCoachProposal = rev %d, err=%v", newRev, err)
	}
	dr3, _ := r.Draft(ctx)
	if dr3.Revision != 2 || len(dr3.PendingCoachJSON) != 0 {
		t.Fatalf("expected rev=2 and cleared pending_coach_json, got rev=%d pending=%q", dr3.Revision, string(dr3.PendingCoachJSON))
	}
}

func irWithIntegration(connIDs ...string) []byte {
	if len(connIDs) == 1 {
		return []byte(fmt.Sprintf(
			`{"ir_version":1,"root_id":"n_int","nodes":{"n_int":{"id":"n_int","type":"integration","title":"Notify","connection_id":%q}}}`,
			connIDs[0],
		))
	}
	var branches []string
	var nodes []string
	for i, cid := range connIDs {
		nid := fmt.Sprintf("n_int_%d", i+1)
		branches = append(branches, fmt.Sprintf(`{"id":"b%d","label":"Branch %d","next_id":%q}`, i+1, i+1, nid))
		nodes = append(nodes, fmt.Sprintf(`%q:{"id":%q,"type":"integration","title":"Notify %d","connection_id":%q}`, nid, nid, i+1, cid))
	}
	andNode := fmt.Sprintf(`"n_and":{"id":"n_and","type":"and","title":"Fan out","branches":[%s]}`, strings.Join(branches, ","))
	allNodes := append([]string{andNode}, nodes...)
	return []byte(fmt.Sprintf(`{"ir_version":1,"root_id":"n_and","nodes":{%s}}`, strings.Join(allNodes, ",")))
}

func seedDeliveryViaComplete(t *testing.T, r *UserRepo, wfVerID int64, msgID string, dels []NewIntegrationDelivery) Decision {
	t.Helper()
	if _, err := r.CreateIntent(ctx, Intent{
		ImmutableMsgID:     msgID,
		WorkflowVersionID:  wfVerID,
		PlannedEffectsJSON: []byte(`{"placement":"archive","integration_rendered":"sensitive body"}`),
		Status:             IntentPatching,
	}); err != nil {
		t.Fatalf("CreateIntent(%s): %v", msgID, err)
	}
	if err := r.CompleteIntentWithDecision(ctx, CompleteIntentInput{
		ImmutableMsgID:     msgID,
		WorkflowVersionID:  wfVerID,
		AppliedEffectsJSON: []byte(`{"moved":true}`),
		Decision: Decision{
			ImmutableMsgID:    msgID,
			WorkflowVersionID: wfVerID,
			Sender:            "sender@example.com",
			Subject:           "Subject " + msgID,
			DestinationFolder: "Archive",
		},
		Deliveries: dels,
	}); err != nil {
		t.Fatalf("CompleteIntentWithDecision(%s): %v", msgID, err)
	}
	decs, err := r.ListDecisions(ctx, DecisionQuery{Limit: 1000})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	for _, dc := range decs {
		if dc.ImmutableMsgID == msgID && dc.WorkflowVersionID == wfVerID {
			return dc
		}
	}
	t.Fatalf("decision not found for msg=%s wfVer=%d", msgID, wfVerID)
	return Decision{}
}

func tableIndexColumns(t *testing.T, d *DB, table string) map[string][]string {
	t.Helper()
	rows, err := d.sql.QueryContext(ctx, fmt.Sprintf(`PRAGMA index_list(%q)`, table))
	if err != nil {
		t.Fatalf("PRAGMA index_list(%s): %v", table, err)
	}
	var names []string
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()

	out := make(map[string][]string, len(names))
	for _, name := range names {
		irows, err := d.sql.QueryContext(ctx, fmt.Sprintf(`PRAGMA index_info(%q)`, name))
		if err != nil {
			t.Fatalf("PRAGMA index_info(%s): %v", name, err)
		}
		var cols []string
		for irows.Next() {
			var seqno, cid int
			var col string
			if err := irows.Scan(&seqno, &cid, &col); err != nil {
				irows.Close()
				t.Fatal(err)
			}
			cols = append(cols, col)
		}
		irows.Close()
		out[name] = cols
	}
	return out
}

func TestIntegrationConstantsAndSentinels(t *testing.T) {
	if MaxActiveConnectionsPerUser != 25 {
		t.Errorf("MaxActiveConnectionsPerUser = %d, want 25", MaxActiveConnectionsPerUser)
	}
	if MaxPendingDeliveriesPerUser != 200 {
		t.Errorf("MaxPendingDeliveriesPerUser = %d, want 200", MaxPendingDeliveriesPerUser)
	}
	if DeliveryPayloadTTL != 24*time.Hour {
		t.Errorf("DeliveryPayloadTTL = %v, want 24h", DeliveryPayloadTTL)
	}
	if ConnActive != "active" || ConnPaused != "paused" || ConnDeleted != "deleted" {
		t.Errorf("connection status constants = (%q, %q, %q)", ConnActive, ConnPaused, ConnDeleted)
	}
	if DeliveryPending != "pending" || DeliverySending != "sending" || DeliveryDelivered != "delivered" || DeliveryFailed != "failed" {
		t.Errorf("delivery status constants = (%q, %q, %q, %q)", DeliveryPending, DeliverySending, DeliveryDelivered, DeliveryFailed)
	}
	sentinels := []error{ErrTooManyConnections, ErrInvalidConnectionRef, ErrPendingDeliveriesLimit, ErrNotFound, ErrEmptyUserID}
	for i, a := range sentinels {
		if a == nil {
			t.Fatalf("sentinel %d is nil", i)
		}
		for j := i + 1; j < len(sentinels); j++ {
			if errors.Is(a, sentinels[j]) {
				t.Errorf("sentinels %v and %v must be distinct", a, sentinels[j])
			}
		}
	}
}

func TestMigrationV5SchemaConstraintsAndIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v5.db")
	d := openAt(t, path)
	if v, err := d.SchemaVersion(ctx); err != nil || v < 5 {
		t.Fatalf("SchemaVersion = %d, err=%v, want >= 5", v, err)
	}

	// decisions_user_id unique index on decisions(user_id, id).
	decIdx := tableIndexColumns(t, d, "decisions")
	if cols, ok := decIdx["decisions_user_id"]; !ok || !slices.Equal(cols, []string{"user_id", "id"}) {
		t.Fatalf("decisions_user_id index columns = %v (present=%v), want [user_id id]", cols, ok)
	}
	var decIdxUnique int
	if err := d.sql.QueryRowContext(ctx, `SELECT "unique" FROM pragma_index_list('decisions') WHERE name = 'decisions_user_id'`).Scan(&decIdxUnique); err != nil || decIdxUnique != 1 {
		t.Fatalf("decisions_user_id unique = %d, err=%v, want 1", decIdxUnique, err)
	}

	// Required indexes on integration_deliveries by column tuple.
	delIdx := tableIndexColumns(t, d, "integration_deliveries")
	wantTuples := [][]string{
		{"status", "next_attempt_at"},
		{"user_id", "decision_id"},
		{"user_id", "created_at"},
	}
	for _, wantCols := range wantTuples {
		found := false
		for _, gotCols := range delIdx {
			if slices.Equal(gotCols, wantCols) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("integration_deliveries missing index on %v; found indexes = %v", wantCols, delIdx)
		}
	}

	// STRICT + CHECK constraints on integration_connections and integration_deliveries.
	alice := newUser(t, d)
	bob := newUser(t, d)
	ra, rb := d.ForUser(alice.ID), d.ForUser(bob.ID)
	va := publish(t, ra, irWithNodes("a"))
	vb := publish(t, rb, irWithNodes("b"))
	ca, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "slack",
		Name:              "Alice Slack",
		SecretsCiphertext: []byte("ct"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cb, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "slack",
		Name:              "Bob Slack",
		SecretsCiphertext: []byte("ct"),
	})
	if err != nil {
		t.Fatal(err)
	}
	decA, err := ra.InsertDecision(ctx, Decision{ImmutableMsgID: "m1", WorkflowVersionID: va.ID})
	if err != nil {
		t.Fatal(err)
	}
	decB, err := rb.InsertDecision(ctx, Decision{ImmutableMsgID: "m1", WorkflowVersionID: vb.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Invalid status CHECK on integration_connections.
	if _, err := d.exec(ctx, `INSERT INTO integration_connections (id, user_id, provider, name, secrets_ciphertext, status, created_at, updated_at)
		VALUES ('conn_bad_status', ?, 'slack', 'bad', x'01', 'exploded', 1, 1)`, alice.ID); err == nil {
		t.Error("integration_connections CHECK(status) must reject invalid status")
	}
	// STRICT type enforcement on integration_connections (TEXT into INTEGER consecutive_errors).
	if _, err := d.exec(ctx, `INSERT INTO integration_connections (id, user_id, provider, name, secrets_ciphertext, consecutive_errors, created_at, updated_at)
		VALUES ('conn_bad_type', ?, 'slack', 'bad', x'01', 'not-an-int', 1, 1)`, alice.ID); err == nil {
		t.Error("integration_connections STRICT must reject TEXT in INTEGER column")
	}
	// STRICT type enforcement on integration_connections (TEXT into BLOB secrets_ciphertext).
	if _, err := d.exec(ctx, `INSERT INTO integration_connections (id, user_id, provider, name, secrets_ciphertext, created_at, updated_at)
		VALUES ('conn_bad_blob', ?, 'slack', 'bad', 'plain-text-not-blob', 1, 1)`, alice.ID); err == nil {
		t.Error("integration_connections STRICT must reject TEXT in BLOB column")
	}

	// Invalid status CHECK on integration_deliveries.
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_bad_status', ?, ?, 'm1', ?, 'n1', ?, x'01', 'bogus', 1, 1, 1)`, alice.ID, decA, va.ID, ca.ID); err == nil {
		t.Error("integration_deliveries CHECK(status) must reject invalid status")
	}
	// STRICT type enforcement on integration_deliveries (TEXT into BLOB payload_ciphertext).
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_bad_blob', ?, ?, 'm1', ?, 'n1', ?, 'not-a-blob', 'pending', 1, 1, 1)`, alice.ID, decA, va.ID, ca.ID); err == nil {
		t.Error("integration_deliveries STRICT must reject TEXT in BLOB column")
	}

	// Composite FKs on integration_deliveries reject cross-user references.
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_x_dec', ?, ?, 'm1', ?, 'n1', ?, x'01', 'pending', 1, 1, 1)`, bob.ID, decA, vb.ID, cb.ID); err == nil {
		t.Error("composite FK decisions(user_id, id) must reject cross-user decision_id")
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_x_conn', ?, ?, 'm1', ?, 'n1', ?, x'01', 'pending', 1, 1, 1)`, bob.ID, decB, vb.ID, ca.ID); err == nil {
		t.Error("composite FK integration_connections(user_id, id) must reject cross-user connection_id")
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_x_ver', ?, ?, 'm1', ?, 'n1', ?, x'01', 'pending', 1, 1, 1)`, bob.ID, decB, va.ID, cb.ID); err == nil {
		t.Error("composite FK workflow_versions(user_id, id) must reject cross-user workflow_version_id")
	}

	// UNIQUE (user_id, immutable_msg_id, workflow_version_id, node_id).
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_ok_1', ?, ?, 'm1', ?, 'n1', ?, x'01', 'pending', 1, 1, 1)`, alice.ID, decA, va.ID, ca.ID); err != nil {
		t.Fatalf("valid delivery insert failed: %v", err)
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_dup', ?, ?, 'm1', ?, 'n1', ?, x'01', 'pending', 1, 1, 1)`, alice.ID, decA, va.ID, ca.ID); err == nil {
		t.Error("UNIQUE(user_id, immutable_msg_id, workflow_version_id, node_id) must reject duplicate")
	}
	// Different node_id on same decision/version succeeds.
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_ok_n2', ?, ?, 'm1', ?, 'n2', ?, x'01', 'pending', 1, 1, 1)`, alice.ID, decA, va.ID, ca.ID); err != nil {
		t.Fatalf("different node_id must succeed: %v", err)
	}
	// Different user with same msg/node succeeds.
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_ok_bob', ?, ?, 'm1', ?, 'n1', ?, x'01', 'pending', 1, 1, 1)`, bob.ID, decB, vb.ID, cb.ID); err != nil {
		t.Fatalf("different user with same msg/node must succeed: %v", err)
	}

	// ON DELETE CASCADE from decisions removes dependent deliveries.
	if _, err := d.exec(ctx, `DELETE FROM decisions WHERE id = ?`, decA); err != nil {
		t.Fatal(err)
	}
	var aliceDels int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries WHERE user_id = ?`, alice.ID).Scan(&aliceDels)
	if aliceDels != 0 {
		t.Fatalf("expected decision delete to cascade deliveries, got %d left", aliceDels)
	}

	// ON DELETE CASCADE from users removes integration_connections and deliveries.
	if _, err := d.exec(ctx, `DELETE FROM users WHERE id = ?`, bob.ID); err != nil {
		t.Fatal(err)
	}
	var bobConns, bobDels int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_connections WHERE user_id = ?`, bob.ID).Scan(&bobConns)
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries WHERE user_id = ?`, bob.ID).Scan(&bobDels)
	if bobConns != 0 || bobDels != 0 {
		t.Fatalf("expected user delete cascade, got conns=%d dels=%d", bobConns, bobDels)
	}

	// ErrSchemaTooNew rejects schema newer than latestVersion().
	if _, err := d.exec(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, 'future_next', 0)`, latestVersion()+1); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(ctx, path); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("future schema version Open err = %v, want ErrSchemaTooNew", err)
	}
}

func TestIntegrationConnectionsCRUDAndLimits(t *testing.T) {
	d, clk := openTest(t)
	alice := newUser(t, d)
	bob := newUser(t, d)
	ra, rb := d.ForUser(alice.ID), d.ForUser(bob.ID)

	connIDRe := regexp.MustCompile(`^conn_[0-9a-f]{32}$`)

	// Create with empty ID auto-generates conn_<32 hex> and defaults ConfigJSON to {}.
	c1, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "slack",
		Name:              "Alerts",
		SecretsCiphertext: []byte("secret-v1"),
	})
	if err != nil {
		t.Fatalf("CreateConnection c1: %v", err)
	}
	if !connIDRe.MatchString(c1.ID) {
		t.Fatalf("auto-generated connection ID %q does not match ^conn_[0-9a-f]{32}$", c1.ID)
	}
	if c1.UserID != alice.ID || c1.Provider != "slack" || c1.Name != "Alerts" ||
		string(c1.ConfigJSON) != "{}" || !bytes.Equal(c1.SecretsCiphertext, []byte("secret-v1")) ||
		c1.Status != ConnActive || c1.ConsecutiveErrors != 0 || c1.LastError != "" ||
		!c1.CreatedAt.Equal(clk.Now()) || !c1.UpdatedAt.Equal(clk.Now()) {
		t.Fatalf("c1 = %+v", c1)
	}

	// Create with explicit ID and ConfigJSON.
	c2, err := ra.CreateConnection(ctx, CreateConnectionInput{
		ID:                "conn_custom_jira",
		Provider:          "jira",
		Name:              "IT Helpdesk",
		ConfigJSON:        []byte(`{"project":"ITHELP"}`),
		SecretsCiphertext: []byte("jira-secret"),
	})
	if err != nil || c2.ID != "conn_custom_jira" || string(c2.ConfigJSON) != `{"project":"ITHELP"}` {
		t.Fatalf("CreateConnection c2 = %+v, err=%v", c2, err)
	}

	// Bob creates a connection so we verify isolation on ListConnections / ListConnectionsByIDs.
	cb, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "webhook",
		Name:              "Bob Hook",
		SecretsCiphertext: []byte("bob-secret"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// GetConnection happy path and ErrNotFound.
	gotC1, err := ra.GetConnection(ctx, c1.ID)
	if err != nil || gotC1.ID != c1.ID || !bytes.Equal(gotC1.SecretsCiphertext, []byte("secret-v1")) {
		t.Fatalf("GetConnection c1 = %+v, err=%v", gotC1, err)
	}
	if _, err := ra.GetConnection(ctx, "conn_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetConnection missing err = %v, want ErrNotFound", err)
	}
	if _, err := ra.GetConnection(ctx, cb.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetConnection other user err = %v, want ErrNotFound", err)
	}

	// Record an error so we can test ClearErrors=false vs true and SetConnectionStatus resetErrors.
	if _, err := d.RecordConnectionError(ctx, c1.ID, "http 503", 5); err != nil {
		t.Fatal(err)
	}

	// UpdateConnection with nil SecretsCiphertext preserves ciphertext and errors when ClearErrors=false.
	clk.Advance(time.Minute)
	u1, err := ra.UpdateConnection(ctx, c1.ID, UpdateConnectionInput{
		Name:              "Alerts Renamed",
		ConfigJSON:        []byte(`{"channel":"#alerts"}`),
		SecretsCiphertext: nil,
		ClearErrors:       false,
	})
	if err != nil {
		t.Fatalf("UpdateConnection nil secrets: %v", err)
	}
	if u1.Name != "Alerts Renamed" || string(u1.ConfigJSON) != `{"channel":"#alerts"}` ||
		!bytes.Equal(u1.SecretsCiphertext, []byte("secret-v1")) ||
		u1.ConsecutiveErrors != 1 || u1.LastError != "http 503" || !u1.UpdatedAt.Equal(clk.Now()) {
		t.Fatalf("UpdateConnection nil secrets result = %+v", u1)
	}

	// UpdateConnection with empty slice []byte{} also preserves ciphertext.
	clk.Advance(time.Minute)
	u2, err := ra.UpdateConnection(ctx, c1.ID, UpdateConnectionInput{
		Name:              "Alerts v2",
		ConfigJSON:        []byte(`{"channel":"#alerts-2"}`),
		SecretsCiphertext: []byte{},
		ClearErrors:       false,
	})
	if err != nil || !bytes.Equal(u2.SecretsCiphertext, []byte("secret-v1")) {
		t.Fatalf("UpdateConnection empty secrets = %+v, err=%v", u2, err)
	}

	// UpdateConnection with non-empty SecretsCiphertext replaces ciphertext and clears errors when ClearErrors=true.
	clk.Advance(time.Minute)
	u3, err := ra.UpdateConnection(ctx, c1.ID, UpdateConnectionInput{
		Name:              "Alerts v3",
		ConfigJSON:        []byte(`{"channel":"#alerts-3"}`),
		SecretsCiphertext: []byte("secret-v2"),
		ClearErrors:       true,
	})
	if err != nil {
		t.Fatalf("UpdateConnection replace secrets: %v", err)
	}
	if !bytes.Equal(u3.SecretsCiphertext, []byte("secret-v2")) || u3.ConsecutiveErrors != 0 || u3.LastError != "" {
		t.Fatalf("UpdateConnection replace secrets result = %+v", u3)
	}
	if _, err := ra.UpdateConnection(ctx, cb.ID, UpdateConnectionInput{Name: "hijack"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateConnection other user err = %v, want ErrNotFound", err)
	}
	if _, err := ra.UpdateConnection(ctx, "conn_missing", UpdateConnectionInput{Name: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateConnection missing err = %v, want ErrNotFound", err)
	}

	// SetConnectionStatus: active <-> paused, resetErrors false vs true, rejects deleted & unknown.
	if _, err := d.RecordConnectionError(ctx, c1.ID, "timeout", 5); err != nil {
		t.Fatal(err)
	}
	if err := ra.SetConnectionStatus(ctx, c1.ID, ConnPaused, false); err != nil {
		t.Fatalf("SetConnectionStatus paused: %v", err)
	}
	gotC1, _ = ra.GetConnection(ctx, c1.ID)
	if gotC1.Status != ConnPaused || gotC1.ConsecutiveErrors != 1 || gotC1.LastError != "timeout" {
		t.Fatalf("after pause resetErrors=false: %+v", gotC1)
	}
	if err := ra.SetConnectionStatus(ctx, c1.ID, ConnActive, true); err != nil {
		t.Fatalf("SetConnectionStatus active resetErrors=true: %v", err)
	}
	gotC1, _ = ra.GetConnection(ctx, c1.ID)
	if gotC1.Status != ConnActive || gotC1.ConsecutiveErrors != 0 || gotC1.LastError != "" {
		t.Fatalf("after active resetErrors=true: %+v", gotC1)
	}
	for _, bad := range []ConnectionStatus{ConnDeleted, "", "bogus"} {
		if err := ra.SetConnectionStatus(ctx, c1.ID, bad, false); err == nil {
			t.Errorf("SetConnectionStatus(%q) must fail", bad)
		}
	}
	if err := ra.SetConnectionStatus(ctx, cb.ID, ConnPaused, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetConnectionStatus other user err = %v, want ErrNotFound", err)
	}
	if err := ra.SetConnectionStatus(ctx, "conn_missing", ConnPaused, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetConnectionStatus missing err = %v, want ErrNotFound", err)
	}

	// SoftDeleteConnection wipes secrets_ciphertext and config_json, returns ErrNotFound on repeat/missing/other.
	clk.Advance(time.Minute)
	if err := ra.SoftDeleteConnection(ctx, c2.ID); err != nil {
		t.Fatalf("SoftDeleteConnection c2: %v", err)
	}
	delC2, err := ra.GetConnection(ctx, c2.ID)
	if err != nil {
		t.Fatalf("GetConnection after soft delete: %v", err)
	}
	if delC2.Status != ConnDeleted || len(delC2.SecretsCiphertext) != 0 || string(delC2.ConfigJSON) != "{}" || !delC2.UpdatedAt.Equal(clk.Now()) {
		t.Fatalf("soft-deleted connection = %+v", delC2)
	}
	// Confirm raw SQL blob length is 0 (not merely hidden on scan).
	var rawLen int
	var rawCfg, rawStatus string
	if err := d.sql.QueryRowContext(ctx, `SELECT length(secrets_ciphertext), config_json, status FROM integration_connections WHERE id = ?`, c2.ID).
		Scan(&rawLen, &rawCfg, &rawStatus); err != nil || rawLen != 0 || rawCfg != "{}" || rawStatus != "deleted" {
		t.Fatalf("raw soft-delete row = len=%d cfg=%q status=%q err=%v", rawLen, rawCfg, rawStatus, err)
	}
	if err := ra.SoftDeleteConnection(ctx, c2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double SoftDeleteConnection err = %v, want ErrNotFound", err)
	}
	if err := ra.SoftDeleteConnection(ctx, cb.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other-user SoftDeleteConnection err = %v, want ErrNotFound", err)
	}
	if _, err := ra.UpdateConnection(ctx, c2.ID, UpdateConnectionInput{Name: "revive"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateConnection on deleted err = %v, want ErrNotFound", err)
	}
	if err := ra.SetConnectionStatus(ctx, c2.ID, ConnActive, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetConnectionStatus on deleted err = %v, want ErrNotFound", err)
	}

	// ListConnections returns only non-deleted owned rows (active + paused).
	c3, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "webhook", Name: "Paused Hook", SecretsCiphertext: []byte("s3")})
	if err != nil {
		t.Fatal(err)
	}
	if err := ra.SetConnectionStatus(ctx, c3.ID, ConnPaused, false); err != nil {
		t.Fatal(err)
	}
	listed, err := ra.ListConnections(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListConnections = %d rows (%+v), err=%v, want 2 (active + paused, excluding deleted and Bob)", len(listed), listed, err)
	}
	listedIDs := []string{listed[0].ID, listed[1].ID}
	if !slices.Contains(listedIDs, c1.ID) || !slices.Contains(listedIDs, c3.ID) {
		t.Fatalf("ListConnections IDs = %v, want %s and %s", listedIDs, c1.ID, c3.ID)
	}

	// ListConnectionsByIDs includes deleted, excludes other users, handles empty slice.
	emptyByIDs, err := ra.ListConnectionsByIDs(ctx, nil)
	if err != nil || len(emptyByIDs) != 0 {
		t.Fatalf("ListConnectionsByIDs(nil) = %+v, err=%v", emptyByIDs, err)
	}
	byIDs, err := ra.ListConnectionsByIDs(ctx, []string{c1.ID, c2.ID, cb.ID, "conn_missing"})
	if err != nil || len(byIDs) != 2 {
		t.Fatalf("ListConnectionsByIDs = %d rows (%+v), err=%v, want 2 (c1 + deleted c2)", len(byIDs), byIDs, err)
	}
	byIDMap := map[string]IntegrationConnection{}
	for _, c := range byIDs {
		byIDMap[c.ID] = c
	}
	if byIDMap[c1.ID].Status != ConnActive || byIDMap[c2.ID].Status != ConnDeleted || len(byIDMap[c2.ID].SecretsCiphertext) != 0 {
		t.Fatalf("ListConnectionsByIDs contents = %+v", byIDMap)
	}

	// Enforce MaxActiveConnectionsPerUser (25 non-deleted connections; Alice currently has 2 non-deleted: c1 active + c3 paused).
	for i := 2; i < MaxActiveConnectionsPerUser; i++ {
		if _, err := ra.CreateConnection(ctx, CreateConnectionInput{
			Provider:          "webhook",
			Name:              fmt.Sprintf("Conn %d", i),
			SecretsCiphertext: []byte("s"),
		}); err != nil {
			t.Fatalf("CreateConnection #%d failed: %v", i+1, err)
		}
	}
	if _, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "webhook",
		Name:              "26th",
		SecretsCiphertext: []byte("s"),
	}); !errors.Is(err, ErrTooManyConnections) {
		t.Fatalf("26th CreateConnection err = %v, want ErrTooManyConnections", err)
	}
	// Limit is per-user: Bob can still create connections.
	if _, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "webhook",
		Name:              "Bob 2nd",
		SecretsCiphertext: []byte("s"),
	}); err != nil {
		t.Fatalf("Bob CreateConnection while Alice at limit: %v", err)
	}
	// Soft-deleting one of Alice's connections frees a slot.
	if err := ra.SoftDeleteConnection(ctx, c3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "webhook",
		Name:              "Replacement",
		SecretsCiphertext: []byte("s"),
	}); err != nil {
		t.Fatalf("CreateConnection after soft-delete failed: %v", err)
	}
}

func TestPauseAllConnectionsAndPauseAllForUser(t *testing.T) {
	d, _ := openTest(t)
	ra := d.ForUser(newUser(t, d).ID)
	rb := d.ForUser(newUser(t, d).ID)

	mk := func(r *UserRepo, name string) IntegrationConnection {
		t.Helper()
		c, err := r.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: name, SecretsCiphertext: []byte("s")})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a1, a2, a3, a4 := mk(ra, "a1"), mk(ra, "a2"), mk(ra, "a3"), mk(ra, "a4")
	if err := ra.SetConnectionStatus(ctx, a3.ID, ConnPaused, false); err != nil {
		t.Fatal(err)
	}
	if err := ra.SoftDeleteConnection(ctx, a4.ID); err != nil {
		t.Fatal(err)
	}
	b1, b2, b3 := mk(rb, "b1"), mk(rb, "b2"), mk(rb, "b3")
	if err := rb.SoftDeleteConnection(ctx, b3.ID); err != nil {
		t.Fatal(err)
	}

	// PauseAllForUser pauses only Alice's 2 active connections.
	n, err := ra.PauseAllForUser(ctx)
	if err != nil || n != 2 {
		t.Fatalf("alice PauseAllForUser = %d, err=%v, want 2", n, err)
	}
	for _, id := range []string{a1.ID, a2.ID, a3.ID} {
		if c, _ := ra.GetConnection(ctx, id); c.Status != ConnPaused {
			t.Fatalf("alice conn %s status = %s, want paused", id, c.Status)
		}
	}
	if c, _ := ra.GetConnection(ctx, a4.ID); c.Status != ConnDeleted {
		t.Fatalf("alice deleted conn mutated to %s", c.Status)
	}
	if c, _ := rb.GetConnection(ctx, b1.ID); c.Status != ConnActive {
		t.Fatalf("bob conn b1 affected by alice PauseAllForUser: %s", c.Status)
	}

	// Re-activate one of Alice's connections, then global kill switch pauses across all users.
	if err := ra.SetConnectionStatus(ctx, a1.ID, ConnActive, false); err != nil {
		t.Fatal(err)
	}
	total, err := d.PauseAllConnections(ctx)
	if err != nil || total != 3 {
		t.Fatalf("PauseAllConnections = %d, err=%v, want 3 (a1 + b1 + b2)", total, err)
	}
	for _, check := range []struct {
		r    *UserRepo
		id   string
		want ConnectionStatus
	}{
		{ra, a1.ID, ConnPaused},
		{ra, a4.ID, ConnDeleted},
		{rb, b1.ID, ConnPaused},
		{rb, b2.ID, ConnPaused},
		{rb, b3.ID, ConnDeleted},
	} {
		if c, _ := check.r.GetConnection(ctx, check.id); c.Status != check.want {
			t.Fatalf("conn %s status = %s, want %s", check.id, c.Status, check.want)
		}
	}
	if second, err := d.PauseAllConnections(ctx); err != nil || second != 0 {
		t.Fatalf("second PauseAllConnections = %d, err=%v, want 0", second, err)
	}
}

func TestCompleteIntentWithDecisionOutboxAndIntentScrubbing(t *testing.T) {
	d, clk := openTest(t)
	alice := newUser(t, d)
	bob := newUser(t, d)
	ra, rb := d.ForUser(alice.ID), d.ForUser(bob.ID)
	va := publish(t, ra, irWithNodes("a"))

	activeConn, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "Active", SecretsCiphertext: []byte("s1")})
	if err != nil {
		t.Fatal(err)
	}
	deletedConn, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "jira", Name: "Deleted", SecretsCiphertext: []byte("s2")})
	if err != nil {
		t.Fatal(err)
	}
	if err := ra.SoftDeleteConnection(ctx, deletedConn.ID); err != nil {
		t.Fatal(err)
	}
	bobConn, err := rb.CreateConnection(ctx, CreateConnectionInput{Provider: "webhook", Name: "Bob", SecretsCiphertext: []byte("sb")})
	if err != nil {
		t.Fatal(err)
	}

	delIDRe := regexp.MustCompile(`^del_[0-9a-f]{32}$`)

	// 1. Atomic rollback: invalid Route FK rolls back intent, decision, and deliveries together.
	if _, err := ra.CreateIntent(ctx, Intent{
		ImmutableMsgID:     "msg-rollback",
		WorkflowVersionID:  va.ID,
		PlannedEffectsJSON: []byte(`{"secret":"keep-until-done"}`),
		Status:             IntentPatching,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ra.CompleteIntentWithDecision(ctx, CompleteIntentInput{
		ImmutableMsgID:    "msg-rollback",
		WorkflowVersionID: va.ID,
		Decision:          Decision{ImmutableMsgID: "msg-rollback", WorkflowVersionID: va.ID},
		Route: &ConversationRoute{
			ConversationID:    "c-bad",
			WorkflowVersionID: 999999,
			OriginNodeID:      "a",
			DestinationFolder: "Archive",
		},
		Deliveries: []NewIntegrationDelivery{
			{NodeID: "n1", ConnectionID: activeConn.ID, PayloadCiphertext: []byte("payload")},
		},
	}); err == nil {
		t.Fatal("expected rollback on invalid Route FK")
	}
	if in, _ := ra.Intent(ctx, "msg-rollback", va.ID); in.Status != IntentPatching || string(in.PlannedEffectsJSON) != `{"secret":"keep-until-done"}` {
		t.Fatalf("rollback corrupted intent: %+v", in)
	}
	var delCount int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries WHERE immutable_msg_id = 'msg-rollback'`).Scan(&delCount)
	if delCount != 0 {
		t.Fatalf("rollback leaked %d integration_deliveries", delCount)
	}

	// 2. Happy path + mixed INV-5 cases (active, soft-deleted, absent, other-user) + INV-2 intent scrubbing.
	dec := seedDeliveryViaComplete(t, ra, va.ID, "msg-mixed", []NewIntegrationDelivery{
		{NodeID: "n_active_auto", ConnectionID: activeConn.ID, PayloadCiphertext: []byte("ct-auto")},
		{ID: "del_explicit_1", NodeID: "n_active_explicit", ConnectionID: activeConn.ID, PayloadCiphertext: []byte("ct-exp")},
		{NodeID: "n_deleted", ConnectionID: deletedConn.ID, PayloadCiphertext: []byte("must-be-wiped")},
		{NodeID: "n_absent", ConnectionID: "conn_does_not_exist", PayloadCiphertext: []byte("skip-me")},
		{NodeID: "n_other_user", ConnectionID: bobConn.ID, PayloadCiphertext: []byte("skip-cross-user")},
	})

	// IntentDone scrubs planned_effects_json to '{}'.
	doneIn, err := ra.Intent(ctx, "msg-mixed", va.ID)
	if err != nil || doneIn.Status != IntentDone || string(doneIn.PlannedEffectsJSON) != "{}" {
		t.Fatalf("completed intent must scrub planned_effects_json to '{}', got %+v err=%v", doneIn, err)
	}

	delMap, err := ra.ListDeliveriesForDecisions(ctx, []int64{dec.ID})
	if err != nil {
		t.Fatalf("ListDeliveriesForDecisions: %v", err)
	}
	gotDels := delMap[dec.ID]
	if len(gotDels) != 3 {
		t.Fatalf("expected 3 deliveries (2 active + 1 soft-deleted; absent and other-user skipped), got %d: %+v", len(gotDels), gotDels)
	}
	byNode := map[string]IntegrationDelivery{}
	for _, dl := range gotDels {
		byNode[dl.NodeID] = dl
	}
	dAuto := byNode["n_active_auto"]
	if !delIDRe.MatchString(dAuto.ID) || dAuto.Status != DeliveryPending || dAuto.Attempts != 0 ||
		!bytes.Equal(dAuto.PayloadCiphertext, []byte("ct-auto")) || dAuto.DecisionID != dec.ID ||
		dAuto.ConnectionID != activeConn.ID || !dAuto.NextAttemptAt.Equal(clk.Now()) {
		t.Fatalf("dAuto = %+v", dAuto)
	}
	dExp := byNode["n_active_explicit"]
	if dExp.ID != "del_explicit_1" || dExp.Status != DeliveryPending || !bytes.Equal(dExp.PayloadCiphertext, []byte("ct-exp")) {
		t.Fatalf("dExp = %+v", dExp)
	}
	dDel := byNode["n_deleted"]
	if !delIDRe.MatchString(dDel.ID) || dDel.Status != DeliveryFailed || len(dDel.PayloadCiphertext) != 0 || dDel.LastError != "connection deleted" {
		t.Fatalf("soft-deleted connection delivery = %+v, want failed with empty payload and last_error='connection deleted'", dDel)
	}

	// 3. Idempotent retry: existing live Decision + existing delivery for node_dup, completing open intent with [node_dup, node_new].
	existingDecID, err := ra.InsertDecision(ctx, Decision{
		ImmutableMsgID:    "msg-idem",
		WorkflowVersionID: va.ID,
		Subject:           "Idempotent",
		DryRun:            false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, next_attempt_at, created_at, updated_at)
		VALUES ('del_orig_idem', ?, ?, 'msg-idem', ?, 'node_dup', ?, ?, 'pending', ?, ?, ?)`,
		alice.ID, existingDecID, va.ID, activeConn.ID, []byte("orig-ct"), clk.Now().UnixMilli(), clk.Now().UnixMilli(), clk.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := ra.CreateIntent(ctx, Intent{
		ImmutableMsgID:     "msg-idem",
		WorkflowVersionID:  va.ID,
		PlannedEffectsJSON: []byte(`{"sensitive":"scrub-on-done"}`),
		Status:             IntentPatching,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ra.CompleteIntentWithDecision(ctx, CompleteIntentInput{
		ImmutableMsgID:    "msg-idem",
		WorkflowVersionID: va.ID,
		Decision:          Decision{ImmutableMsgID: "msg-idem", WorkflowVersionID: va.ID, Subject: "Duplicate"},
		Deliveries: []NewIntegrationDelivery{
			{ID: "del_dup_ignored", NodeID: "node_dup", ConnectionID: activeConn.ID, PayloadCiphertext: []byte("new-ct")},
			{NodeID: "node_new", ConnectionID: activeConn.ID, PayloadCiphertext: []byte("fresh-ct")},
			{NodeID: "node_new", ConnectionID: activeConn.ID, PayloadCiphertext: []byte("fresh-ct-dup")},
		},
	}); err != nil {
		t.Fatalf("idempotent CompleteIntentWithDecision: %v", err)
	}
	var idemDecCount int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE user_id = ? AND immutable_msg_id = 'msg-idem' AND workflow_version_id = ?`, alice.ID, va.ID).Scan(&idemDecCount)
	if idemDecCount != 1 {
		t.Fatalf("expected 1 idempotent decision, got %d", idemDecCount)
	}
	idemMap, err := ra.ListDeliveriesForDecisions(ctx, []int64{existingDecID})
	if err != nil {
		t.Fatal(err)
	}
	if len(idemMap[existingDecID]) != 2 {
		t.Fatalf("expected 2 deliveries on resolved decision %d, got %d: %+v", existingDecID, len(idemMap[existingDecID]), idemMap[existingDecID])
	}
	idemByNode := map[string]IntegrationDelivery{}
	for _, dl := range idemMap[existingDecID] {
		idemByNode[dl.NodeID] = dl
	}
	if idemByNode["node_dup"].ID != "del_orig_idem" || !bytes.Equal(idemByNode["node_dup"].PayloadCiphertext, []byte("orig-ct")) {
		t.Fatalf("existing delivery overwritten on idempotent retry: %+v", idemByNode["node_dup"])
	}
	if idemByNode["node_new"].DecisionID != existingDecID || !bytes.Equal(idemByNode["node_new"].PayloadCiphertext, []byte("fresh-ct")) {
		t.Fatalf("new delivery on resolved decision = %+v", idemByNode["node_new"])
	}

	// 4. IntentOutcomeUnknown scrubs planned_effects_json while open transitions preserve it (INV-2).
	if _, err := ra.CreateIntent(ctx, Intent{
		ImmutableMsgID:     "msg-unknown",
		WorkflowVersionID:  va.ID,
		PlannedEffectsJSON: []byte(`{"body":"must-be-scrubbed"}`),
		Status:             IntentPlanned,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ra.UpdateIntent(ctx, "msg-unknown", va.ID, IntentMoving, []byte(`{"moved":false}`)); err != nil {
		t.Fatal(err)
	}
	movingIn, _ := ra.Intent(ctx, "msg-unknown", va.ID)
	if string(movingIn.PlannedEffectsJSON) != `{"body":"must-be-scrubbed"}` {
		t.Fatalf("open moving intent must keep planned_effects_json, got %q", string(movingIn.PlannedEffectsJSON))
	}
	if err := ra.UpdateIntent(ctx, "msg-unknown", va.ID, IntentOutcomeUnknown, nil); err != nil {
		t.Fatal(err)
	}
	unkIn, _ := ra.Intent(ctx, "msg-unknown", va.ID)
	if unkIn.Status != IntentOutcomeUnknown || string(unkIn.PlannedEffectsJSON) != "{}" {
		t.Fatalf("IntentOutcomeUnknown must scrub planned_effects_json to '{}', got %+v", unkIn)
	}
}

func TestDeliveryQueryMethods(t *testing.T) {
	d, clk := openTest(t)
	alice := newUser(t, d)
	bob := newUser(t, d)
	ra, rb := d.ForUser(alice.ID), d.ForUser(bob.ID)
	if err := ra.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := ra.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := rb.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := rb.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	va := publish(t, ra, irWithNodes("a"))
	vb := publish(t, rb, irWithNodes("b"))

	ca1, _ := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "A1", SecretsCiphertext: []byte("s")})
	ca2, _ := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "jira", Name: "A2", SecretsCiphertext: []byte("s")})
	cb1, _ := rb.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "B1", SecretsCiphertext: []byte("s")})

	// Empty decisionIDs returns empty map without error.
	emptyMap, err := ra.ListDeliveriesForDecisions(ctx, nil)
	if err != nil || len(emptyMap) != 0 {
		t.Fatalf("ListDeliveriesForDecisions(nil) = %+v, err=%v", emptyMap, err)
	}

	// T0: seed an old attempted delivery (delivered) for Alice.
	decOld := seedDeliveryViaComplete(t, ra, va.ID, "m-old", []NewIntegrationDelivery{
		{ID: "del_old_att", NodeID: "n1", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryDelivered(ctx, "del_old_att", "https://example.test/1"); err != nil {
		t.Fatal(err)
	}

	// Advance 2 hours -> T1 = since cutoff.
	clk.Advance(2 * time.Hour)
	since := clk.Now()

	// Seed boundary delivery updated at exact `since` (must count) + retry delivery + failed + deferred (attempts==0) + pending + sending.
	decBoundary := seedDeliveryViaComplete(t, ra, va.ID, "m-boundary", []NewIntegrationDelivery{
		{ID: "del_at_since", NodeID: "n1", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_retry", NodeID: "n2", ConnectionID: ca2.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryDelivered(ctx, "del_at_since", "https://example.test/2"); err != nil {
		t.Fatal(err)
	}

	clk.Advance(5 * time.Minute)
	if err := d.MarkDeliveryRetry(ctx, "del_retry", clk.Now().Add(time.Hour), "rate limited"); err != nil {
		t.Fatal(err)
	}

	decMix := seedDeliveryViaComplete(t, ra, va.ID, "m-mix", []NewIntegrationDelivery{
		{ID: "del_failed", NodeID: "n1", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_deferred", NodeID: "n2", ConnectionID: ca2.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryFailed(ctx, "del_failed", "400 bad request"); err != nil {
		t.Fatal(err)
	}
	// Deferred delivery has updated_at >= since, but attempts == 0 so it MUST NOT count in CountUserDeliveriesSince.
	if err := d.MarkDeliveryDeferred(ctx, "del_deferred", clk.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// One fresh pending delivery that we claim so it becomes `sending`.
	seedDeliveryViaComplete(t, ra, va.ID, "m-sending", []NewIntegrationDelivery{
		{ID: "del_sending", NodeID: "n1", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p")},
	})
	claimed, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(claimed) != 1 || claimed[0].Delivery.ID != "del_sending" {
		t.Fatalf("ClaimDueDeliveries = %+v, err=%v", claimed, err)
	}

	// Bob also has an attempted + pending delivery (must never leak into Alice's queries).
	decBob := seedDeliveryViaComplete(t, rb, vb.ID, "m-bob", []NewIntegrationDelivery{
		{ID: "del_bob_1", NodeID: "n1", ConnectionID: cb1.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_bob_2", NodeID: "n2", ConnectionID: cb1.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryDelivered(ctx, "del_bob_1", "https://bob.test/1"); err != nil {
		t.Fatal(err)
	}

	// ListDeliveriesForDecisions: batch loads Alice's decisions and ignores Bob's decision ID.
	decNoDel, err := ra.InsertDecision(ctx, Decision{ImmutableMsgID: "m-none", WorkflowVersionID: va.ID})
	if err != nil {
		t.Fatal(err)
	}
	gotMap, err := ra.ListDeliveriesForDecisions(ctx, []int64{decOld.ID, decBoundary.ID, decMix.ID, decNoDel, decBob.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotMap[decOld.ID]) != 1 || len(gotMap[decBoundary.ID]) != 2 || len(gotMap[decMix.ID]) != 2 ||
		len(gotMap[decNoDel]) != 0 || len(gotMap[decBob.ID]) != 0 {
		t.Fatalf("ListDeliveriesForDecisions counts = old:%d boundary:%d mix:%d none:%d bob:%d",
			len(gotMap[decOld.ID]), len(gotMap[decBoundary.ID]), len(gotMap[decMix.ID]), len(gotMap[decNoDel]), len(gotMap[decBob.ID]))
	}

	// CountPendingDeliveries: del_retry (pending), del_deferred (pending), del_sending (sending) => 3 for Alice, 1 for Bob.
	if pendA, err := ra.CountPendingDeliveries(ctx); err != nil || pendA != 3 {
		t.Fatalf("alice CountPendingDeliveries = %d, err=%v, want 3", pendA, err)
	}
	if pendB, err := rb.CountPendingDeliveries(ctx); err != nil || pendB != 1 {
		t.Fatalf("bob CountPendingDeliveries = %d, err=%v, want 1", pendB, err)
	}

	// CountUserDeliveriesSince(since): del_at_since (attempts=1), del_retry (attempts=1), del_failed (attempts=1) => 3 for Alice, 1 for Bob.
	// Excludes del_old_att (updated_at < since), del_deferred (attempts=0), del_sending (attempts=0).
	if cntA, err := ra.CountUserDeliveriesSince(ctx, since); err != nil || cntA != 3 {
		t.Fatalf("alice CountUserDeliveriesSince = %d, err=%v, want 3", cntA, err)
	}
	if cntB, err := rb.CountUserDeliveriesSince(ctx, since); err != nil || cntB != 1 {
		t.Fatalf("bob CountUserDeliveriesSince = %d, err=%v, want 1", cntB, err)
	}
	// Just 1ms after `since` excludes `del_at_since`.
	if cntAfter, err := ra.CountUserDeliveriesSince(ctx, since.Add(time.Millisecond)); err != nil || cntAfter != 2 {
		t.Fatalf("alice CountUserDeliveriesSince(since+1ms) = %d, err=%v, want 2", cntAfter, err)
	}
}

func TestClaimDueDeliveriesEligibilityAndConcurrencyCaps(t *testing.T) {
	d, clk := openTest(t)

	setupUser := func(sorting bool) (User, *UserRepo, WorkflowVersion) {
		t.Helper()
		u := newUser(t, d)
		r := d.ForUser(u.ID)
		if sorting {
			if err := r.SetSortingEnabled(ctx, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.SetDryRunOnly(ctx, false); err != nil {
			t.Fatal(err)
		}
		v := publish(t, r, irWithNodes("a"))
		return u, r, v
	}

	alice, ra, va := setupUser(true)
	_, rb, vb := setupUser(true)
	_, rNoSort, vNoSort := setupUser(false)
	uNoRBAC, rNoRBAC, vNoRBAC := setupUser(true)
	// Force in_rbac_group=0 while keeping sorting_enabled=1 to test in_rbac_group gate independently.
	if _, err := d.exec(ctx, `UPDATE users SET in_rbac_group = 0 WHERE id = ?`, uNoRBAC.ID); err != nil {
		t.Fatal(err)
	}

	mkConn := func(r *UserRepo, name string) IntegrationConnection {
		t.Helper()
		c, err := r.CreateConnection(ctx, CreateConnectionInput{
			Provider:          "slack",
			Name:              name,
			ConfigJSON:        []byte(`{"ch":"#` + name + `"}`),
			SecretsCiphertext: []byte("sec-" + name),
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Ineligible users and connections.
	cNoSort := mkConn(rNoSort, "nosort")
	seedDeliveryViaComplete(t, rNoSort, vNoSort.ID, "m-nosort", []NewIntegrationDelivery{
		{ID: "del_nosort", NodeID: "n1", ConnectionID: cNoSort.ID, PayloadCiphertext: []byte("p")},
	})
	cNoRBAC := mkConn(rNoRBAC, "norbac")
	seedDeliveryViaComplete(t, rNoRBAC, vNoRBAC.ID, "m-norbac", []NewIntegrationDelivery{
		{ID: "del_norbac", NodeID: "n1", ConnectionID: cNoRBAC.ID, PayloadCiphertext: []byte("p")},
	})

	// Alice has 3 active connections + 1 paused + 1 deleted.
	ca1, ca2, ca3 := mkConn(ra, "a1"), mkConn(ra, "a2"), mkConn(ra, "a3")
	caPaused := mkConn(ra, "apaused")
	if err := ra.SetConnectionStatus(ctx, caPaused.ID, ConnPaused, false); err != nil {
		t.Fatal(err)
	}
	caDeleted := mkConn(ra, "adeleted")
	seedDeliveryViaComplete(t, ra, va.ID, "m-paused", []NewIntegrationDelivery{
		{ID: "del_paused_conn", NodeID: "n1", ConnectionID: caPaused.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_future", NodeID: "n2", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryDeferred(ctx, "del_future", clk.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Seed a pending delivery on caDeleted BEFORE soft-deleting caDeleted so we verify ClaimDueDeliveries skips deleted connections.
	seedDeliveryViaComplete(t, ra, va.ID, "m-delconn", []NewIntegrationDelivery{
		{ID: "del_deleted_conn", NodeID: "n1", ConnectionID: caDeleted.ID, PayloadCiphertext: []byte("p")},
	})
	if err := ra.SoftDeleteConnection(ctx, caDeleted.ID); err != nil {
		t.Fatal(err)
	}

	// Currently nothing is eligible -> ClaimDueDeliveries returns 0.
	if none, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(none) != 0 {
		t.Fatalf("expected 0 eligible deliveries, got %+v err=%v", none, err)
	}
	// limit <= 0 returns empty without error.
	if zero, err := d.ClaimDueDeliveries(ctx, 0); err != nil || len(zero) != 0 {
		t.Fatalf("ClaimDueDeliveries(0) = %+v, err=%v", zero, err)
	}

	// Per-connection cap (<= 1 in-flight per connection_id): 3 due deliveries on ca1 -> claims only 1.
	seedDeliveryViaComplete(t, ra, va.ID, "m-ca1-1", []NewIntegrationDelivery{{ID: "del_ca1_1", NodeID: "n1", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p1")}})
	seedDeliveryViaComplete(t, ra, va.ID, "m-ca1-2", []NewIntegrationDelivery{{ID: "del_ca1_2", NodeID: "n1", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p2")}})
	seedDeliveryViaComplete(t, ra, va.ID, "m-ca1-3", []NewIntegrationDelivery{{ID: "del_ca1_3", NodeID: "n1", ConnectionID: ca1.ID, PayloadCiphertext: []byte("p3")}})

	batch1, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(batch1) != 1 {
		t.Fatalf("same-connection batch1 = %d (%+v), err=%v, want 1", len(batch1), batch1, err)
	}
	got := batch1[0]
	if got.Delivery.ConnectionID != ca1.ID || got.Delivery.Status != DeliverySending || len(got.Delivery.PayloadCiphertext) == 0 ||
		got.Connection.ID != ca1.ID || got.Connection.UserID != alice.ID || got.Connection.Provider != "slack" ||
		!bytes.Equal(got.Connection.SecretsCiphertext, []byte("sec-a1")) || got.Connection.Status != ConnActive {
		t.Fatalf("ClaimedDelivery fields incomplete: %+v", got)
	}
	// Calling again while that 1 is still sending claims 0 for ca1.
	if again, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(again) != 0 {
		t.Fatalf("second claim while ca1 in-flight = %+v, err=%v, want 0", again, err)
	}

	// Per-user cap (<= 2 in-flight per user_id): ca1 already has 1 sending; add due deliveries on ca2 and ca3.
	// ClaimDueDeliveries must count the already-sending row and claim only 1 more for Alice (bringing Alice to 2).
	seedDeliveryViaComplete(t, ra, va.ID, "m-ca2-1", []NewIntegrationDelivery{{ID: "del_ca2_1", NodeID: "n1", ConnectionID: ca2.ID, PayloadCiphertext: []byte("p")}})
	seedDeliveryViaComplete(t, ra, va.ID, "m-ca3-1", []NewIntegrationDelivery{{ID: "del_ca3_1", NodeID: "n1", ConnectionID: ca3.ID, PayloadCiphertext: []byte("p")}})

	batch2, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(batch2) != 1 {
		t.Fatalf("with 1 already sending for alice, batch2 = %d (%+v), err=%v, want 1", len(batch2), batch2, err)
	}
	if batch2[0].Delivery.ConnectionID == ca1.ID {
		t.Fatalf("batch2 must not claim a second delivery on ca1: %+v", batch2[0])
	}
	// Alice is now at 2 in-flight -> claiming again returns 0 for Alice even though ca3 (or ca2) has a due delivery.
	if atCap, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(atCap) != 0 {
		t.Fatalf("alice at cap 2 claimed %+v, err=%v, want 0", atCap, err)
	}

	// Meanwhile Bob has 3 active connections with due deliveries -> Bob gets 2 (within a single batch) despite Alice being at cap!
	cb1, cb2, cb3 := mkConn(rb, "b1"), mkConn(rb, "b2"), mkConn(rb, "b3")
	seedDeliveryViaComplete(t, rb, vb.ID, "m-cb1", []NewIntegrationDelivery{{ID: "del_cb1", NodeID: "n1", ConnectionID: cb1.ID, PayloadCiphertext: []byte("p")}})
	seedDeliveryViaComplete(t, rb, vb.ID, "m-cb2", []NewIntegrationDelivery{{ID: "del_cb2", NodeID: "n1", ConnectionID: cb2.ID, PayloadCiphertext: []byte("p")}})
	seedDeliveryViaComplete(t, rb, vb.ID, "m-cb3", []NewIntegrationDelivery{{ID: "del_cb3", NodeID: "n1", ConnectionID: cb3.ID, PayloadCiphertext: []byte("p")}})

	batchBob, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(batchBob) != 2 {
		t.Fatalf("bob single-batch cap = %d (%+v), err=%v, want 2", len(batchBob), batchBob, err)
	}
	if batchBob[0].Delivery.ConnectionID == batchBob[1].Delivery.ConnectionID {
		t.Fatalf("bob claimed 2 deliveries on same connection: %+v", batchBob)
	}

	// Complete Alice's 2 in-flight deliveries and Bob's 2 in-flight deliveries, then test `limit`.
	if err := d.MarkDeliveryDelivered(ctx, batch1[0].Delivery.ID, "https://ok/1"); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDelivered(ctx, batch2[0].Delivery.ID, "https://ok/2"); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDelivered(ctx, batchBob[0].Delivery.ID, "https://ok/3"); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDelivered(ctx, batchBob[1].Delivery.ID, "https://ok/4"); err != nil {
		t.Fatal(err)
	}
	// Now Alice has due deliveries on ca1 and one of ca2/ca3 (>=2), Bob has 1 remaining -> limit=2 returns exactly 2.
	limited, err := d.ClaimDueDeliveries(ctx, 2)
	if err != nil || len(limited) != 2 {
		t.Fatalf("ClaimDueDeliveries(limit=2) = %d, err=%v, want 2", len(limited), err)
	}

	// Advancing clock to exact future next_attempt_at makes del_future claimable once ca1 slot opens.
	for _, cl := range limited {
		if err := d.MarkDeliveryDelivered(ctx, cl.Delivery.ID, "https://ok/x"); err != nil {
			t.Fatal(err)
		}
	}
	// Drain remaining due deliveries before advancing clock.
	for {
		rem, err := d.ClaimDueDeliveries(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rem) == 0 {
			break
		}
		for _, cl := range rem {
			if err := d.MarkDeliveryDelivered(ctx, cl.Delivery.ID, "https://ok/drain"); err != nil {
				t.Fatal(err)
			}
		}
	}
	clk.Advance(time.Minute)
	futureBatch, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(futureBatch) != 1 || futureBatch[0].Delivery.ID != "del_future" {
		t.Fatalf("expected del_future claimed at exact next_attempt_at, got %+v err=%v", futureBatch, err)
	}
}

func TestDeliveryLifecycleAndConnectionErrors(t *testing.T) {
	d, clk := openTest(t)
	alice := newUser(t, d)
	ra := d.ForUser(alice.ID)
	if err := ra.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := ra.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	va := publish(t, ra, irWithNodes("a"))
	conn, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "Ops", SecretsCiphertext: []byte("sec")})
	if err != nil {
		t.Fatal(err)
	}

	// 1. MarkDeliveryDeferred: resets to pending + next_attempt_at without incrementing attempts or touching connection errors.
	dec1 := seedDeliveryViaComplete(t, ra, va.ID, "m-1", []NewIntegrationDelivery{
		{ID: "del_1", NodeID: "n1", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct-1")},
	})
	if _, err := d.RecordConnectionError(ctx, conn.ID, "prior err", 5); err != nil {
		t.Fatal(err)
	}
	claimed, err := d.ClaimDueDeliveries(ctx, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim del_1: %+v, %v", claimed, err)
	}
	deferUntil := clk.Now().Add(10 * time.Minute)
	if err := d.MarkDeliveryDeferred(ctx, "del_1", deferUntil); err != nil {
		t.Fatalf("MarkDeliveryDeferred: %v", err)
	}
	dels, _ := ra.ListDeliveriesForDecisions(ctx, []int64{dec1.ID})
	if len(dels[dec1.ID]) != 1 || dels[dec1.ID][0].Status != DeliveryPending || dels[dec1.ID][0].Attempts != 0 ||
		!dels[dec1.ID][0].NextAttemptAt.Equal(deferUntil) || !bytes.Equal(dels[dec1.ID][0].PayloadCiphertext, []byte("ct-1")) {
		t.Fatalf("after MarkDeliveryDeferred: %+v", dels[dec1.ID])
	}
	if c, _ := ra.GetConnection(ctx, conn.ID); c.ConsecutiveErrors != 1 || c.LastError != "prior err" {
		t.Fatalf("MarkDeliveryDeferred must not modify connection errors: %+v", c)
	}

	// 2. MarkDeliveryRetry: pending, attempts+1, retains payload_ciphertext, stores last_error.
	clk.Advance(10 * time.Minute)
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_1" {
		t.Fatalf("ClaimDueDeliveries(del_1 retry) = %+v, err=%v", cl, err)
	}
	retryAt := clk.Now().Add(5 * time.Minute)
	if err := d.MarkDeliveryRetry(ctx, "del_1", retryAt, "502 bad gateway"); err != nil {
		t.Fatalf("MarkDeliveryRetry: %v", err)
	}
	dels, _ = ra.ListDeliveriesForDecisions(ctx, []int64{dec1.ID})
	if dels[dec1.ID][0].Status != DeliveryPending || dels[dec1.ID][0].Attempts != 1 ||
		dels[dec1.ID][0].LastError != "502 bad gateway" || !dels[dec1.ID][0].NextAttemptAt.Equal(retryAt) ||
		!bytes.Equal(dels[dec1.ID][0].PayloadCiphertext, []byte("ct-1")) {
		t.Fatalf("after MarkDeliveryRetry: %+v", dels[dec1.ID][0])
	}

	// 3. MarkDeliveryDelivered: delivered, attempts+1, wipes payload_ciphertext (INV-2), stores external_url, clears last_error & connection errors.
	clk.Advance(5 * time.Minute)
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_1" {
		t.Fatalf("ClaimDueDeliveries(del_1 deliver) = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_1", "https://slack.example/archives/C1/p123"); err != nil {
		t.Fatalf("MarkDeliveryDelivered: %v", err)
	}
	dels, _ = ra.ListDeliveriesForDecisions(ctx, []int64{dec1.ID})
	dl1 := dels[dec1.ID][0]
	if dl1.Status != DeliveryDelivered || dl1.Attempts != 2 || len(dl1.PayloadCiphertext) != 0 ||
		dl1.ExternalURL != "https://slack.example/archives/C1/p123" || dl1.LastError != "" {
		t.Fatalf("after MarkDeliveryDelivered: %+v", dl1)
	}
	var rawPayloadLen int
	d.sql.QueryRowContext(ctx, `SELECT length(payload_ciphertext) FROM integration_deliveries WHERE id = 'del_1'`).Scan(&rawPayloadLen)
	if rawPayloadLen != 0 {
		t.Fatalf("MarkDeliveryDelivered must wipe payload_ciphertext in DB, got len=%d", rawPayloadLen)
	}
	if c, _ := ra.GetConnection(ctx, conn.ID); c.ConsecutiveErrors != 0 || c.LastError != "" {
		t.Fatalf("MarkDeliveryDelivered must reset connection errors, got %+v", c)
	}

	// 4. MarkDeliveryFailed: failed, attempts+1, wipes payload_ciphertext (INV-2), sets last_error.
	dec2 := seedDeliveryViaComplete(t, ra, va.ID, "m-2", []NewIntegrationDelivery{
		{ID: "del_2", NodeID: "n1", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct-2")},
	})
	if err := d.MarkDeliveryFailed(ctx, "del_2", "401 unauthorized"); err != nil {
		t.Fatalf("MarkDeliveryFailed: %v", err)
	}
	dels2, _ := ra.ListDeliveriesForDecisions(ctx, []int64{dec2.ID})
	dl2 := dels2[dec2.ID][0]
	if dl2.Status != DeliveryFailed || dl2.Attempts != 1 || len(dl2.PayloadCiphertext) != 0 || dl2.LastError != "401 unauthorized" {
		t.Fatalf("after MarkDeliveryFailed: %+v", dl2)
	}
	d.sql.QueryRowContext(ctx, `SELECT length(payload_ciphertext) FROM integration_deliveries WHERE id = 'del_2'`).Scan(&rawPayloadLen)
	if rawPayloadLen != 0 {
		t.Fatalf("MarkDeliveryFailed must wipe payload_ciphertext in DB, got len=%d", rawPayloadLen)
	}

	// Missing delivery ID returns ErrNotFound for all transition methods.
	if err := d.MarkDeliveryDelivered(ctx, "del_missing", "https://x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkDeliveryDelivered missing = %v, want ErrNotFound", err)
	}
	if err := d.MarkDeliveryDeferred(ctx, "del_missing", clk.Now()); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkDeliveryDeferred missing = %v, want ErrNotFound", err)
	}
	if err := d.MarkDeliveryRetry(ctx, "del_missing", clk.Now(), "err"); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkDeliveryRetry missing = %v, want ErrNotFound", err)
	}
	if err := d.MarkDeliveryFailed(ctx, "del_missing", "err"); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkDeliveryFailed missing = %v, want ErrNotFound", err)
	}

	// 5. RecordConnectionError auto-pause threshold, already-paused, deleted, threshold<=0, missing.
	paused, err := d.RecordConnectionError(ctx, conn.ID, "err1", 3)
	if err != nil || paused {
		t.Fatalf("err1: paused=%v err=%v", paused, err)
	}
	paused, err = d.RecordConnectionError(ctx, conn.ID, "err2", 3)
	if err != nil || paused {
		t.Fatalf("err2: paused=%v err=%v", paused, err)
	}
	paused, err = d.RecordConnectionError(ctx, conn.ID, "err3", 3)
	if err != nil || !paused {
		t.Fatalf("err3 at threshold: paused=%v err=%v, want true", paused, err)
	}
	if c, _ := ra.GetConnection(ctx, conn.ID); c.Status != ConnPaused || c.ConsecutiveErrors != 3 || c.LastError != "err3" {
		t.Fatalf("after auto-pause: %+v", c)
	}
	// Already paused: does not report newly paused.
	paused, err = d.RecordConnectionError(ctx, conn.ID, "err4", 3)
	if err != nil || paused {
		t.Fatalf("err4 while already paused: paused=%v err=%v, want false", paused, err)
	}
	if c, _ := ra.GetConnection(ctx, conn.ID); c.Status != ConnPaused || c.ConsecutiveErrors != 4 {
		t.Fatalf("after err4: %+v", c)
	}
	// Threshold <= 0 never auto-pauses.
	cNoPause, _ := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "webhook", Name: "NoPause", SecretsCiphertext: []byte("s")})
	if paused, err := d.RecordConnectionError(ctx, cNoPause.ID, "e1", 0); err != nil || paused {
		t.Fatalf("threshold 0: paused=%v err=%v", paused, err)
	}
	if c, _ := ra.GetConnection(ctx, cNoPause.ID); c.Status != ConnActive || c.ConsecutiveErrors != 1 {
		t.Fatalf("threshold 0 mutated status: %+v", c)
	}
	// Deleted connection stays deleted.
	if err := ra.SoftDeleteConnection(ctx, cNoPause.ID); err != nil {
		t.Fatal(err)
	}
	if paused, err := d.RecordConnectionError(ctx, cNoPause.ID, "e2", 1); err != nil || paused {
		t.Fatalf("deleted conn RecordConnectionError: paused=%v err=%v", paused, err)
	}
	if c, _ := ra.GetConnection(ctx, cNoPause.ID); c.Status != ConnDeleted {
		t.Fatalf("deleted conn status changed to %s", c.Status)
	}
	if _, err := d.RecordConnectionError(ctx, "conn_missing", "e", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RecordConnectionError missing = %v, want ErrNotFound", err)
	}

	// 6. ResetOrphanedSendingDeliveries resets sending rows without disturbing future pending or terminal rows.
	if err := ra.SetConnectionStatus(ctx, conn.ID, ConnActive, true); err != nil {
		t.Fatal(err)
	}
	dec3 := seedDeliveryViaComplete(t, ra, va.ID, "m-orphan", []NewIntegrationDelivery{
		{ID: "del_orphan", NodeID: "n1", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct-orphan")},
		{ID: "del_future_keep", NodeID: "n2", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct-future")},
	})
	futureAt := clk.Now().Add(3 * time.Hour)
	if err := d.MarkDeliveryDeferred(ctx, "del_future_keep", futureAt); err != nil {
		t.Fatal(err)
	}
	if cl, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_orphan" {
		t.Fatalf("claim orphan = %+v, err=%v", cl, err)
	}
	clk.Advance(2 * time.Minute)
	resetCount, err := d.ResetOrphanedSendingDeliveries(ctx)
	if err != nil || resetCount != 1 {
		t.Fatalf("ResetOrphanedSendingDeliveries = %d, err=%v, want 1", resetCount, err)
	}
	dels3, _ := ra.ListDeliveriesForDecisions(ctx, []int64{dec3.ID})
	byID3 := map[string]IntegrationDelivery{}
	for _, dl := range dels3[dec3.ID] {
		byID3[dl.ID] = dl
	}
	if byID3["del_orphan"].Status != DeliveryPending || !byID3["del_orphan"].NextAttemptAt.Equal(clk.Now()) ||
		byID3["del_orphan"].Attempts != 0 || !bytes.Equal(byID3["del_orphan"].PayloadCiphertext, []byte("ct-orphan")) {
		t.Fatalf("reset orphan = %+v", byID3["del_orphan"])
	}
	if byID3["del_future_keep"].Status != DeliveryPending || !byID3["del_future_keep"].NextAttemptAt.Equal(futureAt) {
		t.Fatalf("future pending row disturbed by reset: %+v", byID3["del_future_keep"])
	}
	// Reset orphan is immediately claimable again.
	if cl, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_orphan" {
		t.Fatalf("reclaim after reset = %+v, err=%v", cl, err)
	}

	// 7. ScrubExpiredDeliveryPayloads skips status='sending' rows, wipes expired pending payloads
	// and transitions them to failed with last_error='delivery payload expired', keeps fresh rows,
	// and ignores already-empty rows (INV-2).
	clk.Advance(23 * time.Hour)
	decFresh := seedDeliveryViaComplete(t, ra, va.ID, "m-fresh-ttl", []NewIntegrationDelivery{
		{ID: "del_fresh_ttl", NodeID: "n1", ConnectionID: conn.ID, PayloadCiphertext: []byte("ct-fresh")},
	})
	clk.Advance(2 * time.Hour) // del_orphan (sending) & del_future_keep (pending) are 25h old; del_fresh_ttl is 2h old.
	scrubbed, err := d.ScrubExpiredDeliveryPayloads(ctx, DeliveryPayloadTTL)
	if err != nil || scrubbed != 1 {
		t.Fatalf("ScrubExpiredDeliveryPayloads = %d, err=%v, want 1 (only pending del_future_keep)", scrubbed, err)
	}
	// Second immediate run returns 0 because empty/sending rows are skipped.
	if scrubbed2, err := d.ScrubExpiredDeliveryPayloads(ctx, DeliveryPayloadTTL); err != nil || scrubbed2 != 0 {
		t.Fatalf("second ScrubExpiredDeliveryPayloads = %d, err=%v, want 0", scrubbed2, err)
	}
	dels3After, _ := ra.ListDeliveriesForDecisions(ctx, []int64{dec3.ID, decFresh.ID})
	byID3After := map[string]IntegrationDelivery{}
	for _, dl := range dels3After[dec3.ID] {
		byID3After[dl.ID] = dl
	}
	if dl := byID3After["del_orphan"]; dl.Status != DeliverySending || !bytes.Equal(dl.PayloadCiphertext, []byte("ct-orphan")) {
		t.Fatalf("sending row must be excluded from payload scrub: %+v", dl)
	}
	if dl := byID3After["del_future_keep"]; dl.Status != DeliveryFailed || len(dl.PayloadCiphertext) != 0 || dl.LastError != "delivery payload expired" {
		t.Fatalf("expired pending row must fail with wiped payload and expired error: %+v", dl)
	}
	if len(dels3After[decFresh.ID]) != 1 || dels3After[decFresh.ID][0].Status != DeliveryPending || !bytes.Equal(dels3After[decFresh.ID][0].PayloadCiphertext, []byte("ct-fresh")) {
		t.Fatalf("fresh delivery payload must remain pending and intact: %+v", dels3After[decFresh.ID])
	}

	// 8. SoftDeleteConnection atomically wipes connection secrets/config and fails+wipes pending deliveries without disturbing delivered ones.
	cSoftDel, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "webhook", Name: "ToDelete", ConfigJSON: []byte(`{"origin":"https://hooks.example.com"}`), SecretsCiphertext: []byte("top-secret")})
	if err != nil {
		t.Fatal(err)
	}
	decSoftDel := seedDeliveryViaComplete(t, ra, va.ID, "m-softdel", []NewIntegrationDelivery{
		{ID: "del_softdel_pend", NodeID: "n1", ConnectionID: cSoftDel.ID, PayloadCiphertext: []byte("ct-pend")},
		{ID: "del_softdel_done", NodeID: "n2", ConnectionID: cSoftDel.ID, PayloadCiphertext: []byte("ct-done")},
	})
	if err := d.MarkDeliveryDelivered(ctx, "del_softdel_done", "https://hooks.example.com/ok"); err != nil {
		t.Fatal(err)
	}
	if err := ra.SoftDeleteConnection(ctx, cSoftDel.ID); err != nil {
		t.Fatalf("SoftDeleteConnection: %v", err)
	}
	deletedConn, err := ra.GetConnection(ctx, cSoftDel.ID)
	if err != nil || deletedConn.Status != ConnDeleted || len(deletedConn.SecretsCiphertext) != 0 || string(deletedConn.ConfigJSON) != "{}" {
		t.Fatalf("soft-deleted connection = %+v, err=%v", deletedConn, err)
	}
	delsSoft, _ := ra.ListDeliveriesForDecisions(ctx, []int64{decSoftDel.ID})
	byIDSoft := map[string]IntegrationDelivery{}
	for _, dl := range delsSoft[decSoftDel.ID] {
		byIDSoft[dl.ID] = dl
	}
	if dl := byIDSoft["del_softdel_pend"]; dl.Status != DeliveryFailed || len(dl.PayloadCiphertext) != 0 || dl.LastError != "connection deleted" {
		t.Fatalf("pending delivery after SoftDeleteConnection = %+v, want failed/empty/'connection deleted'", dl)
	}
	if dl := byIDSoft["del_softdel_done"]; dl.Status != DeliveryDelivered || dl.ExternalURL != "https://hooks.example.com/ok" {
		t.Fatalf("delivered row disturbed by SoftDeleteConnection: %+v", dl)
	}
}

func TestPublishAndActivateConnectionOwnershipGate(t *testing.T) {
	d, _ := openTest(t)
	alice := newUser(t, d)
	bob := newUser(t, d)
	ra, rb := d.ForUser(alice.ID), d.ForUser(bob.ID)

	cActive, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "Active", SecretsCiphertext: []byte("s1")})
	if err != nil {
		t.Fatal(err)
	}
	cPaused, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "jira", Name: "Paused", SecretsCiphertext: []byte("s2")})
	if err != nil {
		t.Fatal(err)
	}
	if err := ra.SetConnectionStatus(ctx, cPaused.ID, ConnPaused, false); err != nil {
		t.Fatal(err)
	}
	cDeleted, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "webhook", Name: "Deleted", SecretsCiphertext: []byte("s3")})
	if err != nil {
		t.Fatal(err)
	}
	if err := ra.SoftDeleteConnection(ctx, cDeleted.ID); err != nil {
		t.Fatal(err)
	}
	cBob, err := rb.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "Bob", SecretsCiphertext: []byte("sb")})
	if err != nil {
		t.Fatal(err)
	}

	// PublishDraft succeeds with own active connection.
	v1 := publish(t, ra, irWithIntegration(cActive.ID))
	// PublishDraft succeeds with own paused connection (non-deleted).
	v2 := publish(t, ra, irWithIntegration(cPaused.ID))
	if act, err := ra.ActiveVersion(ctx); err != nil || act.ID != v2.ID {
		t.Fatalf("active version = %+v, err=%v, want v2=%d", act, err, v2.ID)
	}

	// PublishDraft rejects missing, other-user, soft-deleted, and mixed invalid connection refs while keeping v2 active.
	for name, irBytes := range map[string][]byte{
		"missing":       irWithIntegration("conn_missing"),
		"other_user":    irWithIntegration(cBob.ID),
		"soft_deleted":  irWithIntegration(cDeleted.ID),
		"mixed_invalid": irWithIntegration(cActive.ID, cBob.ID),
	} {
		t.Run("publish_"+name, func(t *testing.T) {
			dr, err := ra.Draft(ctx)
			if err != nil {
				t.Fatal(err)
			}
			rev, err := ra.SaveDraft(ctx, dr.Revision, irBytes, "bad ref "+name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ra.PublishDraft(ctx, rev); !errors.Is(err, ErrInvalidConnectionRef) {
				t.Fatalf("PublishDraft(%s) err = %v, want ErrInvalidConnectionRef", name, err)
			}
			if act, err := ra.ActiveVersion(ctx); err != nil || act.ID != v2.ID {
				t.Fatalf("active version changed after failed publish(%s): got %+v, want %d", name, act, v2.ID)
			}
		})
	}

	// ActivateVersion succeeds while v1's connection is still non-deleted.
	if err := ra.ActivateVersion(ctx, v1.ID); err != nil {
		t.Fatalf("ActivateVersion(v1) while active: %v", err)
	}
	if err := ra.ActivateVersion(ctx, v2.ID); err != nil {
		t.Fatalf("ActivateVersion(v2) while paused: %v", err)
	}

	// Soft-deleting cActive makes activating v1 fail with ErrInvalidConnectionRef, leaving v2 active.
	if err := ra.SoftDeleteConnection(ctx, cActive.ID); err != nil {
		t.Fatal(err)
	}
	if err := ra.ActivateVersion(ctx, v1.ID); !errors.Is(err, ErrInvalidConnectionRef) {
		t.Fatalf("ActivateVersion(v1) after soft-delete err = %v, want ErrInvalidConnectionRef", err)
	}
	if act, err := ra.ActiveVersion(ctx); err != nil || act.ID != v2.ID {
		t.Fatalf("active version changed after failed ActivateVersion: got %+v, want %d", act, v2.ID)
	}
}

func TestSetDryRunOnlyAdvancesEnabledAt(t *testing.T) {
	d, clk := openTest(t)

	// Case 1: user enables sorting in shadow mode at T1, then leaves shadow mode at T2.
	u1 := newUser(t, d)
	r1 := d.ForUser(u1.ID)
	t1 := clk.Now()
	if err := r1.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	got, _ := r1.User(ctx)
	if !got.DryRunOnly || !got.EnabledAt.Equal(t1) {
		t.Fatalf("at T1: %+v", got)
	}

	clk.Advance(2 * time.Hour)
	t2 := clk.Now()
	if err := r1.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	got, _ = r1.User(ctx)
	if got.DryRunOnly || !got.EnabledAt.Equal(t2) {
		t.Fatalf("1->0 must advance enabled_at to T2 (%v), got %+v", t2, got)
	}

	// Calling SetDryRunOnly(false) when already 0 MUST NOT change enabled_at.
	clk.Advance(3 * time.Hour)
	if err := r1.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	got, _ = r1.User(ctx)
	if got.DryRunOnly || !got.EnabledAt.Equal(t2) {
		t.Fatalf("0->0 must keep enabled_at at T2 (%v), got %+v", t2, got)
	}

	// Returning to shadow mode (0->1) preserves enabled_at; leaving again (1->0) advances enabled_at.
	if err := r1.SetDryRunOnly(ctx, true); err != nil {
		t.Fatal(err)
	}
	got, _ = r1.User(ctx)
	if !got.DryRunOnly || !got.EnabledAt.Equal(t2) {
		t.Fatalf("0->1 must preserve enabled_at T2 (%v), got %+v", t2, got)
	}
	clk.Advance(time.Hour)
	t4 := clk.Now()
	if err := r1.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	got, _ = r1.User(ctx)
	if got.DryRunOnly || !got.EnabledAt.Equal(t4) {
		t.Fatalf("second 1->0 must advance enabled_at to T4 (%v), got %+v", t4, got)
	}

	// Case 2: user with NULL enabled_at leaving shadow mode sets enabled_at to now.
	u2 := newUser(t, d)
	r2 := d.ForUser(u2.ID)
	if err := r2.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	got2, _ := r2.User(ctx)
	if got2.DryRunOnly || !got2.EnabledAt.Equal(t4) {
		t.Fatalf("NULL enabled_at 1->0 must set enabled_at to %v, got %+v", t4, got2)
	}
}

func TestPruneIntegrationDeliveries(t *testing.T) {
	d, clk := openTest(t)
	u := newUser(t, d)
	r := d.ForUser(u.ID)
	v := publish(t, r, irWithNodes("a"))
	conn, err := r.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "Ops", SecretsCiphertext: []byte("s")})
	if err != nil {
		t.Fatal(err)
	}

	oldMs := clk.Now().Add(-15 * 24 * time.Hour).UnixMilli()
	freshMs := clk.Now().Add(-13 * 24 * time.Hour).UnixMilli()

	// Seed 1 old decision + 1 fresh decision, plus > pruneChunkSize old deliveries across both
	// (including old deliveries attached to the old decision so cascade ordering is tested)
	// and 2 fresh deliveries that must survive.
	var oldDecID, freshDecID int64
	if err := d.sql.QueryRowContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, workflow_version_id, decided_at) VALUES (?, 'd-old', ?, ?) RETURNING id`,
		u.ID, v.ID, oldMs).Scan(&oldDecID); err != nil {
		t.Fatal(err)
	}
	if err := d.sql.QueryRowContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, workflow_version_id, decided_at) VALUES (?, 'd-fresh', ?, ?) RETURNING id`,
		u.ID, v.ID, freshMs).Scan(&freshDecID); err != nil {
		t.Fatal(err)
	}

	const oldDelCount = pruneChunkSize + 15
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < oldDelCount; i++ {
		decID := oldDecID
		if i%2 == 1 {
			decID = freshDecID
		}
		status := "delivered"
		if i%3 == 0 {
			status = "failed"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, attempts, next_attempt_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, 'n1', ?, x'', ?, 1, ?, ?, ?)`,
			fmt.Sprintf("del_old_%04d", i), u.ID, decID, fmt.Sprintf("msg-old-%04d", i), v.ID, conn.ID, status, oldMs, oldMs, oldMs); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, attempts, next_attempt_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, 'n1', ?, x'01', 'pending', 0, ?, ?, ?)`,
			fmt.Sprintf("del_fresh_%d", i), u.ID, freshDecID, fmt.Sprintf("msg-fresh-%d", i), v.ID, conn.ID, freshMs, freshMs, freshMs); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	res, err := d.Prune(ctx)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Deliveries != oldDelCount {
		t.Fatalf("PruneResult.Deliveries = %d, want %d (full res=%+v)", res.Deliveries, oldDelCount, res)
	}
	if res.Decisions != 1 {
		t.Fatalf("PruneResult.Decisions = %d, want 1", res.Decisions)
	}
	var left int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_deliveries`).Scan(&left)
	if left != 2 {
		t.Fatalf("expected 2 fresh deliveries preserved, got %d", left)
	}
}

func TestAdminMetricsIntegrationDeliveries(t *testing.T) {
	d, clk := openTest(t)
	alice := newUser(t, d)
	bob := newUser(t, d)
	carol := newUser(t, d)
	ra, rb := d.ForUser(alice.ID), d.ForUser(bob.ID)
	if err := ra.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := ra.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	va := publish(t, ra, irWithNodes("a"))
	vb := publish(t, rb, irWithNodes("b"))
	ca, _ := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "A", SecretsCiphertext: []byte("TOP-SECRET-TOKEN")})
	cb, _ := rb.CreateConnection(ctx, CreateConnectionInput{Provider: "jira", Name: "B", SecretsCiphertext: []byte("BOB-SECRET")})

	// Ancient deliveries before `since` window (must be excluded).
	seedDeliveryViaComplete(t, ra, va.ID, "m-ancient", []NewIntegrationDelivery{
		{ID: "del_anc_sent", NodeID: "n1", ConnectionID: ca.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_anc_fail", NodeID: "n2", ConnectionID: ca.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryDelivered(ctx, "del_anc_sent", "https://secret.example/old"); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryFailed(ctx, "del_anc_fail", "old err"); err != nil {
		t.Fatal(err)
	}

	clk.Advance(48 * time.Hour)
	since := clk.Now().Add(-24 * time.Hour)

	// Recent deliveries for Alice: 2 delivered, 1 failed, 1 pending, 1 sending.
	seedDeliveryViaComplete(t, ra, va.ID, "m-rec-1", []NewIntegrationDelivery{
		{ID: "del_a_sent1", NodeID: "n1", ConnectionID: ca.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_a_sent2", NodeID: "n2", ConnectionID: ca.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_a_fail1", NodeID: "n3", ConnectionID: ca.ID, PayloadCiphertext: []byte("p")},
		{ID: "del_a_pend", NodeID: "n4", ConnectionID: ca.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryDelivered(ctx, "del_a_sent1", "https://secret.example/1"); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_a_sent2", "https://secret.example/2"); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryFailed(ctx, "del_a_fail1", "boom"); err != nil {
		t.Fatal(err)
	}
	// Put del_a_pend into future and claim a separate sending row.
	if err := d.MarkDeliveryDeferred(ctx, "del_a_pend", clk.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	seedDeliveryViaComplete(t, ra, va.ID, "m-rec-send", []NewIntegrationDelivery{
		{ID: "del_a_sending", NodeID: "n1", ConnectionID: ca.ID, PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_a_sending" {
		t.Fatalf("ClaimDueDeliveries(sending) = %+v, err=%v", cl, err)
	}

	// Recent deliveries for Bob: 0 delivered, 1 failed.
	seedDeliveryViaComplete(t, rb, vb.ID, "m-bob-fail", []NewIntegrationDelivery{
		{ID: "del_b_fail1", NodeID: "n1", ConnectionID: cb.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryFailed(ctx, "del_b_fail1", "500"); err != nil {
		t.Fatal(err)
	}

	metrics, err := d.AdminMetrics(ctx, since)
	if err != nil {
		t.Fatalf("AdminMetrics: %v", err)
	}
	byID := map[string]UserMetrics{}
	for _, m := range metrics {
		byID[m.UserID] = m
	}
	if ma := byID[alice.ID]; ma.DeliveriesSent != 2 || ma.DeliveriesFailed != 1 {
		t.Fatalf("alice delivery metrics = sent:%d failed:%d, want sent:2 failed:1 (full=%+v)", ma.DeliveriesSent, ma.DeliveriesFailed, ma)
	}
	if mb := byID[bob.ID]; mb.DeliveriesSent != 0 || mb.DeliveriesFailed != 1 {
		t.Fatalf("bob delivery metrics = sent:%d failed:%d, want sent:0 failed:1 (full=%+v)", mb.DeliveriesSent, mb.DeliveriesFailed, mb)
	}
	if mc := byID[carol.ID]; mc.DeliveriesSent != 0 || mc.DeliveriesFailed != 0 {
		t.Fatalf("carol delivery metrics = sent:%d failed:%d, want 0/0", mc.DeliveriesSent, mc.DeliveriesFailed)
	}
	if dump := fmt.Sprintf("%+v", metrics); strings.Contains(dump, "TOP-SECRET-TOKEN") || strings.Contains(dump, "secret.example") {
		t.Fatal("AdminMetrics leaked connection secret or external URL")
	}
}

func TestCountUserDeliveriesSinceQuotaLivelockAndDryRunClaimSkip(t *testing.T) {
	d, clk := openTest(t)

	// 1. INV-3: ClaimDueDeliveries must skip dry_run_only = 1 users until they switch to live mode.
	shadowUser := newUser(t, d)
	rs := d.ForUser(shadowUser.ID)
	if err := rs.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	vs := publish(t, rs, irWithNodes("s"))
	cShadow, err := rs.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "Shadow", SecretsCiphertext: []byte("sec")})
	if err != nil {
		t.Fatal(err)
	}
	seedDeliveryViaComplete(t, rs, vs.ID, "m-shadow-skip", []NewIntegrationDelivery{
		{ID: "del_shadow_skip", NodeID: "n1", ConnectionID: cShadow.ID, PayloadCiphertext: []byte("ct-shadow")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(cl) != 0 {
		t.Fatalf("ClaimDueDeliveries must skip dry_run_only=1 users, got %+v err=%v", cl, err)
	}
	if err := rs.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	if cl, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_shadow_skip" {
		t.Fatalf("ClaimDueDeliveries after SetDryRunOnly(false) = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_shadow_skip", "https://hooks.slack.com/ok"); err != nil {
		t.Fatal(err)
	}

	// 2. CountUserDeliveriesSince tracks last_attempted_at (not updated_at), so claiming and
	// deferring a retrying row (attempts >= 1) after its quota window expires must not livelock.
	alice := newUser(t, d)
	ra := d.ForUser(alice.ID)
	if err := ra.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := ra.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	va := publish(t, ra, irWithNodes("a"))
	cJira, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "jira", Name: "Jira", SecretsCiphertext: []byte("sec")})
	if err != nil {
		t.Fatal(err)
	}
	dec := seedDeliveryViaComplete(t, ra, va.ID, "m-quota-retry", []NewIntegrationDelivery{
		{ID: "del_quota_retry", NodeID: "n1", ConnectionID: cJira.ID, PayloadCiphertext: []byte("ct-q")},
	})

	// Unattempted pending row is not counted.
	if n, err := ra.CountUserDeliveriesSince(ctx, clk.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("CountUserDeliveriesSince before attempt = %d, err=%v, want 0", n, err)
	}

	// First attempt fails transiently -> attempts=1, last_attempted_at=T0.
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_quota_retry" {
		t.Fatalf("first claim = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryRetry(ctx, "del_quota_retry", clk.Now().Add(time.Minute), "503 unavailable"); err != nil {
		t.Fatal(err)
	}
	if n, err := ra.CountUserDeliveriesSince(ctx, clk.Now().Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("CountUserDeliveriesSince right after retry = %d, err=%v, want 1", n, err)
	}

	// Advance past the 1-hour window; count drops to 0.
	clk.Advance(2 * time.Hour)
	if n, err := ra.CountUserDeliveriesSince(ctx, clk.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("CountUserDeliveriesSince after 2h = %d, err=%v, want 0", n, err)
	}

	// ClaimDueDeliveries + MarkDeliveryDeferred touches updated_at=now but MUST NOT refresh last_attempted_at.
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_quota_retry" {
		t.Fatalf("second claim = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryDeferred(ctx, "del_quota_retry", clk.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, err := ra.CountUserDeliveriesSince(ctx, clk.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("ClaimDueDeliveries + MarkDeliveryDeferred refreshed last_attempted_at (quota livelock): count=%d err=%v, want 0", n, err)
	}

	// 3. ResetOrphanedSendingDeliveries delays Jira recoveries by 30s so JQL indexing catches up.
	clk.Advance(time.Minute)
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || !cl[0].Delivery.EverClaimed {
		t.Fatalf("third claim (ever_claimed must be true) = %+v, err=%v", cl, err)
	}
	resetAt := clk.Now()
	if n, err := d.ResetOrphanedSendingDeliveries(ctx); err != nil || n != 1 {
		t.Fatalf("ResetOrphanedSendingDeliveries(jira) = %d, err=%v, want 1", n, err)
	}
	dels, err := ra.ListDeliveriesForDecisions(ctx, []int64{dec.ID})
	if err != nil || len(dels[dec.ID]) != 1 {
		t.Fatalf("ListDeliveriesForDecisions: %+v, err=%v", dels, err)
	}
	wantNext := resetAt.Add(30 * time.Second)
	if got := dels[dec.ID][0]; got.Status != DeliveryPending || !got.NextAttemptAt.Equal(wantNext) {
		t.Fatalf("Jira orphan reset = status:%s next_attempt_at:%v, want pending / %v", got.Status, got.NextAttemptAt, wantNext)
	}
}

func TestSetDisplayName(t *testing.T) {
	ctx := context.Background()
	d, clk := openTest(t)

	u1 := newUser(t, d)
	u2 := newUser(t, d)

	clk.Advance(time.Minute)
	if err := d.ForUser(u1.ID).SetDisplayName(ctx, "Updated Alice"); err != nil {
		t.Fatalf("SetDisplayName: %v", err)
	}

	got1, err := d.UserByID(ctx, u1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got1.DisplayName != "Updated Alice" {
		t.Fatalf("u1.DisplayName = %q, want %q", got1.DisplayName, "Updated Alice")
	}
	if !got1.UpdatedAt.After(u1.UpdatedAt) {
		t.Fatalf("u1.UpdatedAt = %v, want after %v", got1.UpdatedAt, u1.UpdatedAt)
	}

	got2, err := d.UserByID(ctx, u2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.DisplayName != u2.DisplayName {
		t.Fatalf("u2.DisplayName mutated to %q, want %q", got2.DisplayName, u2.DisplayName)
	}

	if err := d.ForUser("").SetDisplayName(ctx, "x"); !errors.Is(err, ErrEmptyUserID) {
		t.Fatalf("empty userID err = %v, want ErrEmptyUserID", err)
	}
	if err := d.ForUser("nonexistent").SetDisplayName(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nonexistent userID err = %v, want ErrNotFound", err)
	}
}

func setupLiveUser(t *testing.T, d *DB) (User, *UserRepo, WorkflowVersion) {
	t.Helper()
	u := newUser(t, d)
	r := d.ForUser(u.ID)
	if err := r.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := r.SetDryRunOnly(ctx, false); err != nil {
		t.Fatal(err)
	}
	v := publish(t, r, irWithNodes("a"))
	return u, r, v
}

func TestMigrationV6SchemaConstraintsAndDeliveryColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6.db")
	d := openAt(t, path)
	if v, err := d.SchemaVersion(ctx); err != nil || v != 6 {
		t.Fatalf("SchemaVersion = %d, err=%v, want 6", v, err)
	}

	alice, ra, va := setupLiveUser(t, d)
	bob, rb, _ := setupLiveUser(t, d)

	ca, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Alice Jira",
		ConfigJSON:        []byte(`{"origin":"https://alice.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-a"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cb, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Bob Jira",
		ConfigJSON:        []byte(`{"origin":"https://bob.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-b"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// NewIntegrationDelivery.ConversationID persists and round-trips via ListDeliveriesForDecisions and ClaimDueDeliveries.
	dec := seedDeliveryViaComplete(t, ra, va.ID, "msg-v6-conv", []NewIntegrationDelivery{
		{
			ID:                "del_v6_conv",
			NodeID:            "n_jira",
			ConnectionID:      ca.ID,
			ConversationID:    "conv-v6-1",
			PayloadCiphertext: []byte("ct-v6"),
		},
		{
			ID:                "del_v6_empty_conv",
			NodeID:            "n_jira_2",
			ConnectionID:      ca.ID,
			PayloadCiphertext: []byte("ct-v6-empty"),
		},
	})
	delMap, err := ra.ListDeliveriesForDecisions(ctx, []int64{dec.ID})
	if err != nil {
		t.Fatalf("ListDeliveriesForDecisions: %v", err)
	}
	byID := map[string]IntegrationDelivery{}
	for _, dl := range delMap[dec.ID] {
		byID[dl.ID] = dl
	}
	if dl := byID["del_v6_conv"]; dl.ConversationID != "conv-v6-1" || dl.DeliveryKind != "" || dl.TargetIssueKey != "" {
		t.Fatalf("del_v6_conv = %+v, want conversation_id='conv-v6-1' and empty delivery_kind/target_issue_key", dl)
	}
	if dl := byID["del_v6_empty_conv"]; dl.ConversationID != "" || dl.DeliveryKind != "" || dl.TargetIssueKey != "" {
		t.Fatalf("del_v6_empty_conv = %+v, want empty defaults", dl)
	}

	// ClaimDueDeliveries preserves ConversationID on claimed delivery.
	claimed, err := d.ClaimDueDeliveries(ctx, 1)
	if err != nil || len(claimed) != 1 || claimed[0].Delivery.ConversationID != "conv-v6-1" {
		t.Fatalf("ClaimDueDeliveries = %+v, err=%v, want ConversationID='conv-v6-1'", claimed, err)
	}

	// integration_thread_links STRICT enforcement: TEXT into INTEGER columns fails.
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c1', ?, 'ITHELP', 'n1', 'https://alice.atlassian.net', 'ITHELP-1', 'yes', '<r@ex>', '<r@ex>', 100)`,
		alice.ID, ca.ID); err == nil {
		t.Error("integration_thread_links STRICT must reject TEXT in INTEGER is_jsm column")
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c1', ?, 'ITHELP', 'n1', 'https://alice.atlassian.net', 'ITHELP-1', 0, '<r@ex>', '<r@ex>', 'not-an-int')`,
		alice.ID, ca.ID); err == nil {
		t.Error("integration_thread_links STRICT must reject TEXT in INTEGER updated_at column")
	}

	// Composite FK (user_id, connection_id) rejects cross-user connection reference.
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c1', ?, 'ITHELP', 'n1', 'https://alice.atlassian.net', 'ITHELP-1', 0, '<r@ex>', '<r@ex>', 100)`,
		bob.ID, ca.ID); err == nil {
		t.Error("integration_thread_links composite FK must reject Bob user_id + Alice connection_id")
	}

	// Composite PK (user_id, conversation_id, connection_id, project_key, origin_node_id) rejects exact duplicate,
	// allows distinct project_key and origin_node_id.
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c1', ?, 'ITHELP', 'n1', 'https://alice.atlassian.net', 'ITHELP-1', 1, '<r@ex>', '<r@ex>', 100)`,
		alice.ID, ca.ID); err != nil {
		t.Fatalf("valid thread link insert failed: %v", err)
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c1', ?, 'ITHELP', 'n1', 'https://alice.atlassian.net', 'ITHELP-2', 1, '<r2@ex>', '<r2@ex>', 200)`,
		alice.ID, ca.ID); err == nil {
		t.Error("integration_thread_links PK must reject duplicate (user_id, conversation_id, connection_id, project_key, origin_node_id)")
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c1', ?, 'OPS', 'n1', 'https://alice.atlassian.net', 'OPS-1', 0, '<r@ex>', '<r@ex>', 100)`,
		alice.ID, ca.ID); err != nil {
		t.Fatalf("distinct project_key in PK must succeed: %v", err)
	}
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c1', ?, 'ITHELP', 'n2', 'https://alice.atlassian.net', 'ITHELP-9', 0, '<r@ex>', '<r@ex>', 100)`,
		alice.ID, ca.ID); err != nil {
		t.Fatalf("distinct origin_node_id in PK must succeed: %v", err)
	}

	// ON DELETE CASCADE from users removes integration_thread_links.
	if _, err := d.exec(ctx, `INSERT INTO integration_thread_links
		(user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'c-bob', ?, 'ITHELP', 'n1', 'https://bob.atlassian.net', 'ITHELP-7', 0, '<b@ex>', '<b@ex>', 100)`,
		bob.ID, cb.ID); err != nil {
		t.Fatalf("bob thread link insert failed: %v", err)
	}
	if _, err := d.exec(ctx, `DELETE FROM users WHERE id = ?`, bob.ID); err != nil {
		t.Fatal(err)
	}
	var bobLinks int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_thread_links WHERE user_id = ?`, bob.ID).Scan(&bobLinks)
	if bobLinks != 0 {
		t.Fatalf("expected user delete cascade to remove bob thread links, got %d left", bobLinks)
	}

	// ErrSchemaTooNew rejects schema version 7 (> 6).
	if _, err := d.exec(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (7, 'future_v7', 0)`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(ctx, path); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("version 7 Open err = %v, want ErrSchemaTooNew", err)
	}
}

func TestMarkDeliveryDeliveredWithLinkAndThreadLinkCRUD(t *testing.T) {
	d, clk := openTest(t)
	alice, ra, va := setupLiveUser(t, d)
	_, rb, _ := setupLiveUser(t, d)

	conn, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Jira Cloud",
		ConfigJSON:        []byte(`{"origin":"https://acme.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-jira"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.RecordConnectionError(ctx, conn.ID, "transient 503", 5); err != nil {
		t.Fatal(err)
	}

	// 1. Initial "create" delivery atomically marks delivered, wipes payload, resets conn errors, and inserts thread link.
	dec1 := seedDeliveryViaComplete(t, ra, va.ID, "msg-root", []NewIntegrationDelivery{
		{
			ID:                "del_root",
			NodeID:            "n_jira",
			ConnectionID:      conn.ID,
			ConversationID:    "conv-thread-1",
			PayloadCiphertext: []byte("secret-payload-1"),
		},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_root" {
		t.Fatalf("claim del_root = %+v, err=%v", cl, err)
	}
	t1 := clk.Now()
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_root", "https://acme.atlassian.net/browse/ITHELP-101", "create", "ITHELP-101", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-thread-1",
		ConnectionID:   conn.ID,
		ProjectKey:     "ITHELP",
		OriginNodeID:   "n_jira",
		Origin:         "https://acme.atlassian.net",
		IssueKey:       "ITHELP-101",
		IsJSM:          true,
		InternetMsgID:  "<root@example.com>",
	}); err != nil {
		t.Fatalf("MarkDeliveryDeliveredWithLink(create): %v", err)
	}

	dels1, err := ra.ListDeliveriesForDecisions(ctx, []int64{dec1.ID})
	if err != nil || len(dels1[dec1.ID]) != 1 {
		t.Fatalf("ListDeliveriesForDecisions(dec1) = %+v, err=%v", dels1, err)
	}
	dl1 := dels1[dec1.ID][0]
	if dl1.Status != DeliveryDelivered || dl1.Attempts != 1 || len(dl1.PayloadCiphertext) != 0 ||
		dl1.ExternalURL != "https://acme.atlassian.net/browse/ITHELP-101" ||
		dl1.DeliveryKind != "create" || dl1.TargetIssueKey != "ITHELP-101" || dl1.LastError != "" {
		t.Fatalf("delivered root row = %+v", dl1)
	}
	var rawPayloadLen int
	d.sql.QueryRowContext(ctx, `SELECT length(payload_ciphertext) FROM integration_deliveries WHERE id = 'del_root'`).Scan(&rawPayloadLen)
	if rawPayloadLen != 0 {
		t.Fatalf("payload_ciphertext not wiped in DB: len=%d", rawPayloadLen)
	}
	if c, _ := ra.GetConnection(ctx, conn.ID); c.ConsecutiveErrors != 0 || c.LastError != "" {
		t.Fatalf("connection errors not reset: %+v", c)
	}

	link1, err := ra.GetThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-thread-1")
	if err != nil {
		t.Fatalf("GetThreadLink(initial): %v", err)
	}
	wantLink1 := IntegrationThreadLink{
		UserID:            alice.ID,
		ConversationID:    "conv-thread-1",
		ConnectionID:      conn.ID,
		ProjectKey:        "ITHELP",
		OriginNodeID:      "n_jira",
		Origin:            "https://acme.atlassian.net",
		IssueKey:          "ITHELP-101",
		IsJSM:             true,
		RootInternetMsgID: "<root@example.com>",
		LastInternetMsgID: "<root@example.com>",
		UpdatedAt:         t1,
	}
	if link1 != wantLink1 {
		t.Fatalf("GetThreadLink(initial) = %+v\nwant                     %+v", link1, wantLink1)
	}

	// 2. Follow-up "comment" delivery updates last_internet_msg_id and updated_at while PRESERVING root_internet_msg_id.
	clk.Advance(10 * time.Minute)
	t2 := clk.Now()
	dec2 := seedDeliveryViaComplete(t, ra, va.ID, "msg-reply-1", []NewIntegrationDelivery{
		{
			ID:                "del_reply_1",
			NodeID:            "n_jira",
			ConnectionID:      conn.ID,
			ConversationID:    "conv-thread-1",
			PayloadCiphertext: []byte("secret-payload-2"),
		},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_reply_1" {
		t.Fatalf("claim del_reply_1 = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_reply_1", "https://acme.atlassian.net/browse/ITHELP-101?focusedCommentId=55", "comment", "ITHELP-101", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-thread-1",
		ConnectionID:   conn.ID,
		ProjectKey:     "ITHELP",
		OriginNodeID:   "n_jira",
		Origin:         "https://acme.atlassian.net",
		IssueKey:       "ITHELP-101",
		IsJSM:          true,
		InternetMsgID:  "<reply1@example.com>",
	}); err != nil {
		t.Fatalf("MarkDeliveryDeliveredWithLink(comment): %v", err)
	}
	dels2, _ := ra.ListDeliveriesForDecisions(ctx, []int64{dec2.ID})
	if dl2 := dels2[dec2.ID][0]; dl2.DeliveryKind != "comment" || dl2.TargetIssueKey != "ITHELP-101" {
		t.Fatalf("delivered comment row = %+v", dl2)
	}
	link2, err := ra.GetThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-thread-1")
	if err != nil {
		t.Fatalf("GetThreadLink(after comment): %v", err)
	}
	if link2.RootInternetMsgID != "<root@example.com>" || link2.LastInternetMsgID != "<reply1@example.com>" || !link2.UpdatedAt.Equal(t2) {
		t.Fatalf("on-conflict upsert must preserve root and update last/updated_at: got %+v", link2)
	}

	// 3. Nil link marks delivered without inserting a thread link.
	seedDeliveryViaComplete(t, ra, va.ID, "msg-nil-link", []NewIntegrationDelivery{
		{
			ID:                "del_nil_link",
			NodeID:            "n_jira",
			ConnectionID:      conn.ID,
			ConversationID:    "conv-no-link",
			PayloadCiphertext: []byte("ct-nil"),
		},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_nil_link" {
		t.Fatalf("claim del_nil_link = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_nil_link", "https://acme.atlassian.net/browse/ITHELP-102", "create", "ITHELP-102", nil); err != nil {
		t.Fatalf("MarkDeliveryDeliveredWithLink(nil link): %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-no-link"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for nil-link delivery, got %v", err)
	}

	// 4. Origin mismatch guard: delivery still completes, but thread link is NOT upserted when $.origin differs.
	decMismatch := seedDeliveryViaComplete(t, ra, va.ID, "msg-origin-mismatch", []NewIntegrationDelivery{
		{
			ID:                "del_origin_mismatch",
			NodeID:            "n_jira",
			ConnectionID:      conn.ID,
			ConversationID:    "conv-origin-mismatch",
			PayloadCiphertext: []byte("ct-mm"),
		},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_origin_mismatch" {
		t.Fatalf("claim del_origin_mismatch = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_origin_mismatch", "https://old.atlassian.net/browse/ITHELP-103", "create", "ITHELP-103", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-origin-mismatch",
		ConnectionID:   conn.ID,
		ProjectKey:     "ITHELP",
		OriginNodeID:   "n_jira",
		Origin:         "https://different-site.atlassian.net",
		IssueKey:       "ITHELP-103",
		IsJSM:          false,
		InternetMsgID:  "<mm@example.com>",
	}); err != nil {
		t.Fatalf("MarkDeliveryDeliveredWithLink(origin mismatch): %v", err)
	}
	delsMM, _ := ra.ListDeliveriesForDecisions(ctx, []int64{decMismatch.ID})
	if dlMM := delsMM[decMismatch.ID][0]; dlMM.Status != DeliveryDelivered || len(dlMM.PayloadCiphertext) != 0 || dlMM.TargetIssueKey != "ITHELP-103" {
		t.Fatalf("origin mismatch delivery must still mark delivered and wipe payload: %+v", dlMM)
	}
	if _, err := ra.GetThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-origin-mismatch"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("origin mismatch must NOT upsert thread link, got %v", err)
	}

	// 5. Soft-deleted connection in flight: delivery still completes, but thread link is NOT upserted.
	connDel, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Deleted In Flight",
		ConfigJSON:        []byte(`{"origin":"https://inflight.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-del"),
	})
	if err != nil {
		t.Fatal(err)
	}
	decInFlight := seedDeliveryViaComplete(t, ra, va.ID, "msg-del-inflight", []NewIntegrationDelivery{
		{
			ID:                "del_inflight",
			NodeID:            "n_jira",
			ConnectionID:      connDel.ID,
			ConversationID:    "conv-deleted-conn",
			PayloadCiphertext: []byte("ct-del"),
		},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_inflight" {
		t.Fatalf("claim del_inflight = %+v, err=%v", cl, err)
	}
	if err := ra.SoftDeleteConnection(ctx, connDel.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_inflight", "https://inflight.atlassian.net/browse/ITHELP-104", "create", "ITHELP-104", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-deleted-conn",
		ConnectionID:   connDel.ID,
		ProjectKey:     "ITHELP",
		OriginNodeID:   "n_jira",
		Origin:         "https://inflight.atlassian.net",
		IssueKey:       "ITHELP-104",
		IsJSM:          false,
		InternetMsgID:  "<del@example.com>",
	}); err != nil {
		t.Fatalf("MarkDeliveryDeliveredWithLink(deleted conn in flight): %v", err)
	}
	delsIF, _ := ra.ListDeliveriesForDecisions(ctx, []int64{decInFlight.ID})
	if dlIF := delsIF[decInFlight.ID][0]; dlIF.Status != DeliveryDelivered || len(dlIF.PayloadCiphertext) != 0 {
		t.Fatalf("deleted-conn in-flight delivery must still mark delivered and wipe payload: %+v", dlIF)
	}
	if _, err := ra.GetThreadLink(ctx, connDel.ID, "ITHELP", "n_jira", "conv-deleted-conn"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("soft-deleted connection must NOT upsert thread link, got %v", err)
	}

	// 6. Missing delivery returns ErrNotFound.
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_missing", "https://x", "create", "ITHELP-1", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing delivery err = %v, want ErrNotFound", err)
	}

	// 7. DeleteThreadLink is user-scoped and removes owned link.
	if err := rb.DeleteThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-thread-1"); err != nil {
		t.Fatalf("bob DeleteThreadLink: %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-thread-1"); err != nil {
		t.Fatalf("bob DeleteThreadLink deleted alice's thread link: %v", err)
	}
	if err := ra.DeleteThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-thread-1"); err != nil {
		t.Fatalf("alice DeleteThreadLink: %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, conn.ID, "ITHELP", "n_jira", "conv-thread-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted thread link still present: %v", err)
	}
}

func seedDeliveryWithInternetMsgID(t *testing.T, r *UserRepo, wfVerID int64, msgID, internetMsgID string, dels []NewIntegrationDelivery) Decision {
	t.Helper()
	if _, err := r.CreateIntent(ctx, Intent{
		ImmutableMsgID:     msgID,
		WorkflowVersionID:  wfVerID,
		InternetMessageID:  internetMsgID,
		PlannedEffectsJSON: []byte(`{"placement":"archive","integration_rendered":"sensitive body"}`),
		Status:             IntentPatching,
	}); err != nil {
		t.Fatalf("CreateIntent(%s): %v", msgID, err)
	}
	if err := r.CompleteIntentWithDecision(ctx, CompleteIntentInput{
		ImmutableMsgID:     msgID,
		WorkflowVersionID:  wfVerID,
		AppliedEffectsJSON: []byte(`{"moved":true}`),
		Decision: Decision{
			ImmutableMsgID:    msgID,
			InternetMessageID: internetMsgID,
			WorkflowVersionID: wfVerID,
			Sender:            "sender@example.com",
			Subject:           "Subject " + msgID,
			DestinationFolder: "Archive",
		},
		Deliveries: dels,
	}); err != nil {
		t.Fatalf("CompleteIntentWithDecision(%s): %v", msgID, err)
	}
	decs, err := r.ListDecisions(ctx, DecisionQuery{Limit: 1000})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	for _, dc := range decs {
		if dc.ImmutableMsgID == msgID && dc.WorkflowVersionID == wfVerID {
			return dc
		}
	}
	t.Fatalf("decision not found for msg=%s wfVer=%d", msgID, wfVerID)
	return Decision{}
}

func TestListThreadFollowUpNodes(t *testing.T) {
	d, clk := openTest(t)
	_, ra, va := setupLiveUser(t, d)
	_, rb, vb := setupLiveUser(t, d)

	cActive, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Active Jira",
		ConfigJSON:        []byte(`{"origin":"https://acme.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cActive2, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Active Jira 2",
		ConfigJSON:        []byte(`{"origin":"https://acme.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cPaused, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Paused Jira",
		ConfigJSON:        []byte(`{"origin":"https://acme.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-3"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cToDelete, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Deleted Jira",
		ConfigJSON:        []byte(`{"origin":"https://acme.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-4"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cBob, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider:          "jira",
		Name:              "Bob Jira",
		ConfigJSON:        []byte(`{"origin":"https://bob.atlassian.net"}`),
		SecretsCiphertext: []byte("sec-b"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed thread link on cActive for node n_link_active (root=<root@ex>, last=<last@ex>).
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-la-1", "<root@ex>", []NewIntegrationDelivery{
		{ID: "del_la_1", NodeID: "n_link_active", ConnectionID: cActive.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 {
		t.Fatalf("claim del_la_1: %+v, %v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_la_1", "https://acme.atlassian.net/browse/IT-1", "create", "IT-1", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-fu", ConnectionID: cActive.ID, ProjectKey: "IT", OriginNodeID: "n_link_active",
		Origin: "https://acme.atlassian.net", IssueKey: "IT-1", InternetMsgID: "<root@ex>",
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-la-mid", "<mid-branch@ex>", []NewIntegrationDelivery{
		{ID: "del_la_mid", NodeID: "n_link_active", ConnectionID: cActive.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 {
		t.Fatalf("claim del_la_mid: %+v, %v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_la_mid", "https://acme.atlassian.net/browse/IT-1", "comment", "IT-1", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-fu", ConnectionID: cActive.ID, ProjectKey: "IT", OriginNodeID: "n_link_active",
		Origin: "https://acme.atlassian.net", IssueKey: "IT-1", InternetMsgID: "<mid-branch@ex>",
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-la-2", "<last@ex>", []NewIntegrationDelivery{
		{ID: "del_la_2", NodeID: "n_link_active", ConnectionID: cActive.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 {
		t.Fatalf("claim del_la_2: %+v, %v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_la_2", "https://acme.atlassian.net/browse/IT-1", "comment", "IT-1", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-fu", ConnectionID: cActive.ID, ProjectKey: "IT", OriginNodeID: "n_link_active",
		Origin: "https://acme.atlassian.net", IssueKey: "IT-1", InternetMsgID: "<last@ex>",
	}); err != nil {
		t.Fatal(err)
	}

	// Seed thread link on cPaused for node n_link_paused (plus an intermediate delivered message).
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-lp", "<root@ex>", []NewIntegrationDelivery{
		{ID: "del_lp", NodeID: "n_link_paused", ConnectionID: cPaused.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 {
		t.Fatalf("claim del_lp: %+v, %v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_lp", "https://acme.atlassian.net/browse/IT-2", "create", "IT-2", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-fu", ConnectionID: cPaused.ID, ProjectKey: "IT", OriginNodeID: "n_link_paused",
		Origin: "https://acme.atlassian.net", IssueKey: "IT-2", InternetMsgID: "<root@ex>",
	}); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-lp-mid", "<paused-mid@ex>", []NewIntegrationDelivery{
		{ID: "del_lp_mid", NodeID: "n_link_paused", ConnectionID: cPaused.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 {
		t.Fatalf("claim del_lp_mid: %+v, %v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_lp_mid", "https://acme.atlassian.net/browse/IT-2", "comment", "IT-2", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-fu", ConnectionID: cPaused.ID, ProjectKey: "IT", OriginNodeID: "n_link_paused",
		Origin: "https://acme.atlassian.net", IssueKey: "IT-2", InternetMsgID: "<paused-mid@ex>",
	}); err != nil {
		t.Fatal(err)
	}

	// Seed thread link on cActive for a DIFFERENT conversation (must not match conv-fu).
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-other-conv", "<root@ex>", []NewIntegrationDelivery{
		{ID: "del_other_conv", NodeID: "n_other_conv", ConnectionID: cActive.ID, ConversationID: "conv-different", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 {
		t.Fatalf("claim del_other_conv: %+v, %v", cl, err)
	}
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_other_conv", "https://acme.atlassian.net/browse/IT-3", "create", "IT-3", &IntegrationThreadLinkUpsert{
		ConversationID: "conv-different", ConnectionID: cActive.ID, ProjectKey: "IT", OriginNodeID: "n_other_conv",
		Origin: "https://acme.atlassian.net", IssueKey: "IT-3", InternetMsgID: "<root@ex>",
	}); err != nil {
		t.Fatal(err)
	}

	// Seed sending delivery on active connection (n_sending, decision internet_message_id=<sending-root@ex>).
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-fu-sending", "<sending-root@ex>", []NewIntegrationDelivery{
		{ID: "del_fu_sending", NodeID: "n_sending", ConnectionID: cActive.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_fu_sending" {
		t.Fatalf("claim del_fu_sending = %+v, err=%v", cl, err)
	}

	// Seed sending delivery on a connection that is then soft-deleted (must be excluded).
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-fu-del-sending", "<deleted-send@ex>", []NewIntegrationDelivery{
		{ID: "del_fu_del_sending", NodeID: "n_deleted_sending", ConnectionID: cToDelete.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 1); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_fu_del_sending" {
		t.Fatalf("claim del_fu_del_sending = %+v, err=%v", cl, err)
	}
	if err := ra.SoftDeleteConnection(ctx, cToDelete.ID); err != nil {
		t.Fatal(err)
	}

	// Pause cPaused, then seed a pending delivery on cPaused (must be excluded).
	if err := ra.SetConnectionStatus(ctx, cPaused.ID, ConnPaused, false); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-fu-paused-pend", "<paused-pend@ex>", []NewIntegrationDelivery{
		{ID: "del_fu_paused_pend", NodeID: "n_paused_pending", ConnectionID: cPaused.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})

	// Mark one delivery failed on conv-fu and one delivered without a link (neither may appear).
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-fu-failed", "<failed-root@ex>", []NewIntegrationDelivery{
		{ID: "del_fu_failed", NodeID: "n_failed_only", ConnectionID: cActive.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryFailed(ctx, "del_fu_failed", "400"); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-fu-deliv-nolink", "<deliv-nolink-root@ex>", []NewIntegrationDelivery{
		{ID: "del_fu_deliv_nolink", NodeID: "n_deliv_nolink", ConnectionID: cActive.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryDeliveredWithLink(ctx, "del_fu_deliv_nolink", "https://acme.atlassian.net/browse/IT-9", "create", "IT-9", nil); err != nil {
		t.Fatal(err)
	}

	// Seed pending deliveries on active connections:
	// - n_pending with <pending-root@ex>
	// - duplicate n_link_active with <root@ex> (must deduplicate against thread link)
	clk.Advance(time.Second)
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-fu-pending", "<pending-root@ex>", []NewIntegrationDelivery{
		{ID: "del_fu_pending", NodeID: "n_pending", ConnectionID: cActive2.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})
	seedDeliveryWithInternetMsgID(t, ra, va.ID, "m-fu-dup", "<root@ex>", []NewIntegrationDelivery{
		{ID: "del_fu_dup", NodeID: "n_link_active", ConnectionID: cActive.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})

	// Seed Bob's pending delivery for the exact same conversation_id + reply target (must never leak to Alice).
	seedDeliveryWithInternetMsgID(t, rb, vb.ID, "m-bob-fu", "<pending-root@ex>", []NewIntegrationDelivery{
		{ID: "del_bob_fu", NodeID: "n_bob_only", ConnectionID: cBob.ID, ConversationID: "conv-fu", PayloadCiphertext: []byte("p")},
	})

	// 1. Empty replyTargetIDs returns empty even when thread links and pending/sending deliveries exist.
	if emptyNodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", nil); err != nil || len(emptyNodes) != 0 {
		t.Fatalf("ListThreadFollowUpNodes(nil) = %v, err=%v, want empty", emptyNodes, err)
	}

	// 2. Anti-spoofing (INV-5): unrelated replyTargetID returns empty EVEN WHILE pending/sending deliveries exist on conv-fu.
	if unrelated, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"<unrelated@ex>"}); err != nil || len(unrelated) != 0 {
		t.Fatalf("ListThreadFollowUpNodes(unrelated) = %v, err=%v, want empty", unrelated, err)
	}

	// 3. Matches root_internet_msg_id on active connection only (deduplicates link + pending delivery, excludes paused, other conv, bob).
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"<root@ex>"}); err != nil || !slices.Equal(nodes, []string{"n_link_active"}) {
		t.Fatalf("ListThreadFollowUpNodes(root) = %v, err=%v, want [n_link_active]", nodes, err)
	}

	// 4. Matches last_internet_msg_id on thread link.
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"<last@ex>"}); err != nil || !slices.Equal(nodes, []string{"n_link_active"}) {
		t.Fatalf("ListThreadFollowUpNodes(last) = %v, err=%v, want [n_link_active]", nodes, err)
	}

	// 5. Matching pending delivery's decision internet_message_id returns ONLY n_pending (not unrelated links or sending rows, not Bob's row).
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"<pending-root@ex>"}); err != nil || !slices.Equal(nodes, []string{"n_pending"}) {
		t.Fatalf("ListThreadFollowUpNodes(pending-root) = %v, err=%v, want [n_pending]", nodes, err)
	}

	// 6. Matching sending delivery's decision internet_message_id returns ONLY n_sending.
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"<sending-root@ex>"}); err != nil || !slices.Equal(nodes, []string{"n_sending"}) {
		t.Fatalf("ListThreadFollowUpNodes(sending-root) = %v, err=%v, want [n_sending]", nodes, err)
	}

	// 7. Combined replyTargetIDs returns the deduplicated union of active link + pending + sending.
	gotUnion, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"<root@ex>", "<pending-root@ex>", "<sending-root@ex>"})
	if err != nil {
		t.Fatalf("ListThreadFollowUpNodes(union): %v", err)
	}
	slices.Sort(gotUnion)
	wantUnion := []string{"n_link_active", "n_pending", "n_sending"}
	if !slices.Equal(gotUnion, wantUnion) {
		t.Fatalf("ListThreadFollowUpNodes(union) = %v, want %v", gotUnion, wantUnion)
	}

	// 8. Pending/sending deliveries on paused or deleted connections, failed deliveries, and delivered-without-link rows are excluded.
	if excluded, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{
		"<paused-pend@ex>",
		"<paused-mid@ex>",
		"<deleted-send@ex>",
		"<failed-root@ex>",
		"<deliv-nolink-root@ex>",
	}); err != nil || len(excluded) != 0 {
		t.Fatalf("ListThreadFollowUpNodes(paused/deleted/failed/deliv-nolink) = %v, err=%v, want empty", excluded, err)
	}

	// 9. Case-insensitive & trimmed Message-ID matching across thread links and pending deliveries.
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"  <ROOT@EX>  "}); err != nil || !slices.Equal(nodes, []string{"n_link_active"}) {
		t.Fatalf("ListThreadFollowUpNodes(case/trim root) = %v, err=%v, want [n_link_active]", nodes, err)
	}
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"\t<LAST@EX> "}); err != nil || !slices.Equal(nodes, []string{"n_link_active"}) {
		t.Fatalf("ListThreadFollowUpNodes(case/trim last) = %v, err=%v, want [n_link_active]", nodes, err)
	}
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{" <PENDING-ROOT@EX>\n"}); err != nil || !slices.Equal(nodes, []string{"n_pending"}) {
		t.Fatalf("ListThreadFollowUpNodes(case/trim pending) = %v, err=%v, want [n_pending]", nodes, err)
	}

	// 10. Multi-hop branching reply matching an intermediate delivered message's decisions.internet_message_id
	// when an active integration_thread_links row exists for (conversation_id, connection_id, node_id).
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"<mid-branch@ex>"}); err != nil || !slices.Equal(nodes, []string{"n_link_active"}) {
		t.Fatalf("ListThreadFollowUpNodes(intermediate delivered branch) = %v, err=%v, want [n_link_active]", nodes, err)
	}
	if nodes, err := ra.ListThreadFollowUpNodes(ctx, "conv-fu", []string{"  <MID-BRANCH@EX>  "}); err != nil || !slices.Equal(nodes, []string{"n_link_active"}) {
		t.Fatalf("ListThreadFollowUpNodes(case/trim intermediate branch) = %v, err=%v, want [n_link_active]", nodes, err)
	}
}

func TestCountDeliveredIssueCommentsSince(t *testing.T) {
	d, clk := openTest(t)
	_, ra, va := setupLiveUser(t, d)
	_, rb, vb := setupLiveUser(t, d)

	c1, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "J1", ConfigJSON: []byte(`{"origin":"https://acme.atlassian.net"}`), SecretsCiphertext: []byte("s"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "J2", ConfigJSON: []byte(`{"origin":"https://acme.atlassian.net"}`), SecretsCiphertext: []byte("s"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cBob, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "JB", ConfigJSON: []byte(`{"origin":"https://acme.atlassian.net"}`), SecretsCiphertext: []byte("s"),
	})
	if err != nil {
		t.Fatal(err)
	}

	deliver := func(r *UserRepo, verID int64, msgID, delID, connID, kind, issueKey string) {
		t.Helper()
		seedDeliveryViaComplete(t, r, verID, msgID, []NewIntegrationDelivery{
			{ID: delID, NodeID: "n1", ConnectionID: connID, PayloadCiphertext: []byte("p")},
		})
		if err := d.MarkDeliveryDeliveredWithLink(ctx, delID, "https://acme.atlassian.net/browse/"+issueKey, kind, issueKey, nil); err != nil {
			t.Fatalf("MarkDeliveryDeliveredWithLink(%s): %v", delID, err)
		}
	}

	// T0: old comment (before since cutoff).
	deliver(ra, va.ID, "m-old", "del_c_old", c1.ID, "comment", "ITHELP-42")

	clk.Advance(2 * time.Hour)
	since := clk.Now()

	// Exact boundary comment (must count).
	deliver(ra, va.ID, "m-exact", "del_c_exact", c1.ID, "comment", "ITHELP-42")
	clk.Advance(5 * time.Minute)
	// Second recent comment (must count).
	deliver(ra, va.ID, "m-recent", "del_c_recent", c1.ID, "comment", "ITHELP-42")
	// Delivered "create" on same issue (must NOT count).
	deliver(ra, va.ID, "m-create", "del_c_create", c1.ID, "create", "ITHELP-42")
	// Delivered comment on different issue (must NOT count).
	deliver(ra, va.ID, "m-other-issue", "del_c_other_issue", c1.ID, "comment", "ITHELP-99")
	// Delivered comment on different connection (must NOT count).
	deliver(ra, va.ID, "m-other-conn", "del_c_other_conn", c2.ID, "comment", "ITHELP-42")
	// Delivered comment for Bob on same issueKey (must NOT count for Alice).
	deliver(rb, vb.ID, "m-bob", "del_c_bob", cBob.ID, "comment", "ITHELP-42")
	// Failed and pending deliveries (must NOT count).
	seedDeliveryViaComplete(t, ra, va.ID, "m-fail", []NewIntegrationDelivery{
		{ID: "del_c_fail", NodeID: "n1", ConnectionID: c1.ID, PayloadCiphertext: []byte("p")},
	})
	if err := d.MarkDeliveryFailed(ctx, "del_c_fail", "403"); err != nil {
		t.Fatal(err)
	}
	seedDeliveryViaComplete(t, ra, va.ID, "m-pend", []NewIntegrationDelivery{
		{ID: "del_c_pend", NodeID: "n1", ConnectionID: c1.ID, PayloadCiphertext: []byte("p")},
	})

	cnt, err := ra.CountDeliveredIssueCommentsSince(ctx, c1.ID, "ITHELP-42", since)
	if err != nil {
		t.Fatalf("CountDeliveredIssueCommentsSince: %v", err)
	}
	if cnt != 2 {
		t.Fatalf("CountDeliveredIssueCommentsSince(since) = %d, want 2", cnt)
	}

	// 1ms past `since` excludes the exact-boundary delivery.
	cntAfter, err := ra.CountDeliveredIssueCommentsSince(ctx, c1.ID, "ITHELP-42", since.Add(time.Millisecond))
	if err != nil {
		t.Fatalf("CountDeliveredIssueCommentsSince(since+1ms): %v", err)
	}
	if cntAfter != 1 {
		t.Fatalf("CountDeliveredIssueCommentsSince(since+1ms) = %d, want 1", cntAfter)
	}
}

func TestClaimDueDeliveriesPerConversationFIFO(t *testing.T) {
	d, clk := openTest(t)
	_, ra, va := setupLiveUser(t, d)

	c1, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "jira", Name: "C1", SecretsCiphertext: []byte("s1")})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ra.CreateConnection(ctx, CreateConnectionInput{Provider: "slack", Name: "C2", SecretsCiphertext: []byte("s2")})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Strict INV-6 FIFO scoped to (user_id, connection_id, conversation_id):
	// Two deliveries for the same conversation on the SAME connection c1.
	// Putting del_fifo_1 into future retry backoff leaves connInFlight[c1] == 0 so
	// blocking del_fifo_2 proves FIFO independently of maxInFlightPerConnection = 1.
	seedDeliveryViaComplete(t, ra, va.ID, "m-fifo-1", []NewIntegrationDelivery{
		{ID: "del_fifo_1", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "conv-fifo", PayloadCiphertext: []byte("p1")},
	})
	clk.Advance(time.Second)
	seedDeliveryViaComplete(t, ra, va.ID, "m-fifo-2", []NewIntegrationDelivery{
		{ID: "del_fifo_2", NodeID: "n2", ConnectionID: c1.ID, ConversationID: "conv-fifo", PayloadCiphertext: []byte("p2")},
	})

	batch1, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(batch1) != 1 || batch1[0].Delivery.ID != "del_fifo_1" {
		t.Fatalf("FIFO batch1 = %+v, err=%v, want only del_fifo_1", batch1, err)
	}
	// Put del_fifo_1 into pending retry backoff (future next_attempt_at -> connInFlight[c1] == 0).
	// del_fifo_2 is pending and due now on c1, yet MUST stay blocked behind earlier del_fifo_1.
	if err := d.MarkDeliveryRetry(ctx, "del_fifo_1", clk.Now().Add(5*time.Minute), "503"); err != nil {
		t.Fatal(err)
	}
	if blocked, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(blocked) != 0 {
		t.Fatalf("del_fifo_2 claimed while earlier del_fifo_1 in retry backoff (connInFlight=0): %+v, err=%v", blocked, err)
	}
	// Once del_fifo_1 is delivered, del_fifo_2 immediately unblocks.
	clk.Advance(5 * time.Minute)
	if cl, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_fifo_1" {
		t.Fatalf("reclaim del_fifo_1 = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_fifo_1", "https://acme.atlassian.net/browse/IT-1"); err != nil {
		t.Fatal(err)
	}
	batch2, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(batch2) != 1 || batch2[0].Delivery.ID != "del_fifo_2" {
		t.Fatalf("FIFO batch2 after del_fifo_1 delivered = %+v, err=%v, want del_fifo_2", batch2, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_fifo_2", "https://acme.atlassian.net/browse/IT-1#c2"); err != nil {
		t.Fatal(err)
	}

	// 2. Failing earlier delivery on same connection c1 unblocks later delivery on conv-fail-unblock.
	seedDeliveryViaComplete(t, ra, va.ID, "m-fail-1", []NewIntegrationDelivery{
		{ID: "del_fail_1", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "conv-fail-unblock", PayloadCiphertext: []byte("p1")},
	})
	clk.Advance(time.Second)
	seedDeliveryViaComplete(t, ra, va.ID, "m-fail-2", []NewIntegrationDelivery{
		{ID: "del_fail_2", NodeID: "n2", ConnectionID: c1.ID, ConversationID: "conv-fail-unblock", PayloadCiphertext: []byte("p2")},
	})
	if cl, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_fail_1" {
		t.Fatalf("claim del_fail_1 = %+v, err=%v", cl, err)
	}
	if err := d.MarkDeliveryRetry(ctx, "del_fail_1", clk.Now().Add(time.Minute), "temp"); err != nil {
		t.Fatal(err)
	}
	if blocked, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(blocked) != 0 {
		t.Fatalf("del_fail_2 claimed while del_fail_1 in retry backoff: %+v, err=%v", blocked, err)
	}
	if err := d.MarkDeliveryFailed(ctx, "del_fail_1", "permanent 400"); err != nil {
		t.Fatal(err)
	}
	if cl, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(cl) != 1 || cl[0].Delivery.ID != "del_fail_2" {
		t.Fatalf("after del_fail_1 failed, expected del_fail_2 unblocked, got %+v err=%v", cl, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_fail_2", "https://ok"); err != nil {
		t.Fatal(err)
	}

	// 3. Identical created_at siblings on the SAME connection c1 and conversation do NOT deadlock
	// (strict tie-break (prev.created_at, prev.id) < (d.created_at, d.id)).
	seedDeliveryViaComplete(t, ra, va.ID, "m-tie", []NewIntegrationDelivery{
		{ID: "del_tie_b", NodeID: "n2", ConnectionID: c1.ID, ConversationID: "conv-tie", PayloadCiphertext: []byte("pb")},
		{ID: "del_tie_a", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "conv-tie", PayloadCiphertext: []byte("pa")},
	})
	tie1, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(tie1) != 1 || tie1[0].Delivery.ID != "del_tie_a" {
		t.Fatalf("identical created_at tie1 = %+v, err=%v, want del_tie_a (no deadlock)", tie1, err)
	}
	if err := d.MarkDeliveryRetry(ctx, "del_tie_a", clk.Now().Add(time.Minute), "temp"); err != nil {
		t.Fatal(err)
	}
	if blocked, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(blocked) != 0 {
		t.Fatalf("del_tie_b claimed while earlier-id sibling del_tie_a pending retry: %+v, err=%v", blocked, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_tie_a", "https://ok"); err != nil {
		t.Fatal(err)
	}
	tie2, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(tie2) != 1 || tie2[0].Delivery.ID != "del_tie_b" {
		t.Fatalf("identical created_at tie2 = %+v, err=%v, want del_tie_b", tie2, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_tie_b", "https://ok"); err != nil {
		t.Fatal(err)
	}

	// 4. Same conversation_id across TWO DIFFERENT connections (c1 vs c2) MUST NOT block each other.
	seedDeliveryViaComplete(t, ra, va.ID, "m-diff-conn-1", []NewIntegrationDelivery{
		{ID: "del_dc_1", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "conv-shared-across-conns", PayloadCiphertext: []byte("p1")},
	})
	clk.Advance(time.Second)
	seedDeliveryViaComplete(t, ra, va.ID, "m-diff-conn-2", []NewIntegrationDelivery{
		{ID: "del_dc_2", NodeID: "n2", ConnectionID: c2.ID, ConversationID: "conv-shared-across-conns", PayloadCiphertext: []byte("p2")},
	})
	diffConnBatch, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(diffConnBatch) != 2 {
		t.Fatalf("same conversation across different connections (c1 vs c2) must not block each other: got %d (%+v), err=%v, want 2", len(diffConnBatch), diffConnBatch, err)
	}
	for _, cl := range diffConnBatch {
		if err := d.MarkDeliveryDelivered(ctx, cl.Delivery.ID, "https://ok"); err != nil {
			t.Fatal(err)
		}
	}

	// 5. Deliveries with empty conversation_id do NOT block each other (neither on same connection in backoff nor across connections).
	seedDeliveryViaComplete(t, ra, va.ID, "m-empty-c1-1", []NewIntegrationDelivery{
		{ID: "del_empty_c1_1", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "", PayloadCiphertext: []byte("p1")},
	})
	if err := d.MarkDeliveryRetry(ctx, "del_empty_c1_1", clk.Now().Add(5*time.Minute), "temp"); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	seedDeliveryViaComplete(t, ra, va.ID, "m-empty-c1-2", []NewIntegrationDelivery{
		{ID: "del_empty_c1_2", NodeID: "n2", ConnectionID: c1.ID, ConversationID: "", PayloadCiphertext: []byte("p2")},
	})
	seedDeliveryViaComplete(t, ra, va.ID, "m-empty-c2", []NewIntegrationDelivery{
		{ID: "del_empty_c2", NodeID: "n3", ConnectionID: c2.ID, ConversationID: "", PayloadCiphertext: []byte("p3")},
	})
	emptyBatch, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(emptyBatch) != 2 {
		t.Fatalf("empty conversation_id deliveries must not block each other: got %d (%+v), err=%v, want 2", len(emptyBatch), emptyBatch, err)
	}
	for _, cl := range emptyBatch {
		if err := d.MarkDeliveryDelivered(ctx, cl.Delivery.ID, "https://ok"); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_empty_c1_1", "https://ok"); err != nil {
		t.Fatal(err)
	}

	// 6. Distinct non-empty conversations on the SAME connection c1 do NOT block each other when earlier conv is in backoff.
	seedDeliveryViaComplete(t, ra, va.ID, "m-distinct-1", []NewIntegrationDelivery{
		{ID: "del_dist_alpha", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "conv-alpha", PayloadCiphertext: []byte("p1")},
	})
	if err := d.MarkDeliveryRetry(ctx, "del_dist_alpha", clk.Now().Add(5*time.Minute), "temp"); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	seedDeliveryViaComplete(t, ra, va.ID, "m-distinct-2", []NewIntegrationDelivery{
		{ID: "del_dist_beta", NodeID: "n2", ConnectionID: c1.ID, ConversationID: "conv-beta", PayloadCiphertext: []byte("p2")},
	})
	distBatch, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(distBatch) != 1 || distBatch[0].Delivery.ID != "del_dist_beta" {
		t.Fatalf("distinct conversations on same connection must not block each other: got %+v, err=%v, want [del_dist_beta]", distBatch, err)
	}
}

func TestClaimDueDeliveriesSameMillisecondOrdersByDecisionID(t *testing.T) {
	d, clk := openTest(t)
	_, ra, va := setupLiveUser(t, d)

	c1, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "SameMS Jira", SecretsCiphertext: []byte("s1"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed two distinct messages at the EXACT same created_at millisecond (no clk.Advance):
	// m1 gets the earlier monotonic decision_id but lexicographically larger delivery ID (del_zzz),
	// while m2 gets the later decision_id but lexicographically smaller delivery ID (del_aaa).
	seedDeliveryViaComplete(t, ra, va.ID, "m-samems-1", []NewIntegrationDelivery{
		{ID: "del_zzz", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "conv-same-ms", PayloadCiphertext: []byte("p1")},
	})
	seedDeliveryViaComplete(t, ra, va.ID, "m-samems-2", []NewIntegrationDelivery{
		{ID: "del_aaa", NodeID: "n1", ConnectionID: c1.ID, ConversationID: "conv-same-ms", PayloadCiphertext: []byte("p2")},
	})

	var dec1, dec2, ct1, ct2 int64
	if err := d.sql.QueryRowContext(ctx, `SELECT decision_id, created_at FROM integration_deliveries WHERE id = 'del_zzz'`).Scan(&dec1, &ct1); err != nil {
		t.Fatal(err)
	}
	if err := d.sql.QueryRowContext(ctx, `SELECT decision_id, created_at FROM integration_deliveries WHERE id = 'del_aaa'`).Scan(&dec2, &ct2); err != nil {
		t.Fatal(err)
	}
	if ct1 != ct2 || dec1 >= dec2 {
		t.Fatalf("test setup invariant broken: del_zzz=(dec:%d,ct:%d) del_aaa=(dec:%d,ct:%d)", dec1, ct1, dec2, ct2)
	}

	// del_zzz (smaller decision_id) MUST claim first despite "del_aaa" < "del_zzz".
	first, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(first) != 1 || first[0].Delivery.ID != "del_zzz" {
		t.Fatalf("same-ms FIFO first claim = %+v, err=%v, want [del_zzz]", first, err)
	}

	// Putting del_zzz into future retry backoff leaves connInFlight[c1] == 0; del_aaa MUST remain blocked.
	if err := d.MarkDeliveryRetry(ctx, "del_zzz", clk.Now().Add(5*time.Minute), "503"); err != nil {
		t.Fatal(err)
	}
	if blocked, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(blocked) != 0 {
		t.Fatalf("del_aaa claimed while earlier decision_id del_zzz in retry backoff: %+v, err=%v", blocked, err)
	}

	// Once del_zzz completes, del_aaa unblocks cleanly.
	clk.Advance(5 * time.Minute)
	if reclaim, err := d.ClaimDueDeliveries(ctx, 10); err != nil || len(reclaim) != 1 || reclaim[0].Delivery.ID != "del_zzz" {
		t.Fatalf("reclaim del_zzz = %+v, err=%v", reclaim, err)
	}
	if err := d.MarkDeliveryDelivered(ctx, "del_zzz", "https://acme.atlassian.net/browse/IT-1"); err != nil {
		t.Fatal(err)
	}
	second, err := d.ClaimDueDeliveries(ctx, 10)
	if err != nil || len(second) != 1 || second[0].Delivery.ID != "del_aaa" {
		t.Fatalf("same-ms FIFO second claim = %+v, err=%v, want [del_aaa]", second, err)
	}
}

func TestSoftDeleteConnectionPurgesThreadLinks(t *testing.T) {
	d, _ := openTest(t)
	_, ra, va := setupLiveUser(t, d)
	_, rb, vb := setupLiveUser(t, d)

	c1, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "DeleteMe", ConfigJSON: []byte(`{"origin":"https://a.atlassian.net"}`), SecretsCiphertext: []byte("s1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "KeepMe", ConfigJSON: []byte(`{"origin":"https://a.atlassian.net"}`), SecretsCiphertext: []byte("s2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cBob, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "BobJira", ConfigJSON: []byte(`{"origin":"https://b.atlassian.net"}`), SecretsCiphertext: []byte("sb"),
	})
	if err != nil {
		t.Fatal(err)
	}

	seedLink := func(r *UserRepo, verID int64, msgID, delID, connID, origin, convID, issueKey string) {
		t.Helper()
		seedDeliveryViaComplete(t, r, verID, msgID, []NewIntegrationDelivery{
			{ID: delID, NodeID: "n1", ConnectionID: connID, ConversationID: convID, PayloadCiphertext: []byte("p")},
		})
		if err := d.MarkDeliveryDeliveredWithLink(ctx, delID, origin+"/browse/"+issueKey, "create", issueKey, &IntegrationThreadLinkUpsert{
			ConversationID: convID, ConnectionID: connID, ProjectKey: "IT", OriginNodeID: "n1",
			Origin: origin, IssueKey: issueKey, InternetMsgID: "<" + msgID + "@ex>",
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedLink(ra, va.ID, "m1", "del_sd_1", c1.ID, "https://a.atlassian.net", "conv-1", "IT-1")
	seedLink(ra, va.ID, "m2", "del_sd_2", c2.ID, "https://a.atlassian.net", "conv-1", "IT-2")
	seedLink(rb, vb.ID, "m3", "del_sd_3", cBob.ID, "https://b.atlassian.net", "conv-1", "IT-3")

	if err := ra.SoftDeleteConnection(ctx, c1.ID); err != nil {
		t.Fatalf("SoftDeleteConnection(c1): %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, c1.ID, "IT", "n1", "conv-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("c1 thread link survived SoftDeleteConnection: %v", err)
	}
	if got, err := ra.GetThreadLink(ctx, c2.ID, "IT", "n1", "conv-1"); err != nil || got.IssueKey != "IT-2" {
		t.Fatalf("c2 thread link disturbed by c1 soft-delete: %+v, err=%v", got, err)
	}
	if got, err := rb.GetThreadLink(ctx, cBob.ID, "IT", "n1", "conv-1"); err != nil || got.IssueKey != "IT-3" {
		t.Fatalf("bob thread link disturbed by alice soft-delete: %+v, err=%v", got, err)
	}
}

func TestUpdateConnectionOriginChangePurgesOrPreservesThreadLinks(t *testing.T) {
	d, _ := openTest(t)
	_, ra, va := setupLiveUser(t, d)

	c1, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "Site A", ConfigJSON: []byte(`{"origin":"https://site-a.atlassian.net"}`), SecretsCiphertext: []byte("s1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "Other Conn", ConfigJSON: []byte(`{"origin":"https://site-a.atlassian.net"}`), SecretsCiphertext: []byte("s2"),
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range []struct{ msg, del, cid, key string }{
		{"m1", "del_u1", c1.ID, "IT-10"},
		{"m2", "del_u2", c2.ID, "IT-20"},
	} {
		seedDeliveryViaComplete(t, ra, va.ID, s.msg, []NewIntegrationDelivery{
			{ID: s.del, NodeID: "n1", ConnectionID: s.cid, ConversationID: "conv-upd", PayloadCiphertext: []byte("p")},
		})
		if err := d.MarkDeliveryDeliveredWithLink(ctx, s.del, "https://site-a.atlassian.net/browse/"+s.key, "create", s.key, &IntegrationThreadLinkUpsert{
			ConversationID: "conv-upd", ConnectionID: s.cid, ProjectKey: "IT", OriginNodeID: "n1",
			Origin: "https://site-a.atlassian.net", IssueKey: s.key, InternetMsgID: "<" + s.msg + "@ex>",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Name-only change (same $.origin) MUST preserve thread links.
	if _, err := ra.UpdateConnection(ctx, c1.ID, UpdateConnectionInput{
		Name:       "Site A Renamed",
		ConfigJSON: []byte(`{"origin":"https://site-a.atlassian.net"}`),
	}); err != nil {
		t.Fatalf("UpdateConnection(same origin): %v", err)
	}
	if got, err := ra.GetThreadLink(ctx, c1.ID, "IT", "n1", "conv-upd"); err != nil || got.IssueKey != "IT-10" {
		t.Fatalf("name-only UpdateConnection must preserve thread links: got %+v err=%v", got, err)
	}

	// Changing $.origin MUST purge thread links for c1 while preserving c2.
	if _, err := ra.UpdateConnection(ctx, c1.ID, UpdateConnectionInput{
		Name:       "Site B",
		ConfigJSON: []byte(`{"origin":"https://site-b.atlassian.net"}`),
	}); err != nil {
		t.Fatalf("UpdateConnection(new origin): %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, c1.ID, "IT", "n1", "conv-upd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("origin change must purge c1 thread links, got %v", err)
	}
	if got, err := ra.GetThreadLink(ctx, c2.ID, "IT", "n1", "conv-upd"); err != nil || got.IssueKey != "IT-20" {
		t.Fatalf("c2 thread links disturbed by c1 origin change: %+v err=%v", got, err)
	}
}

func TestPublishDraftAndActivateVersionPruneThreadLinks(t *testing.T) {
	d, _ := openTest(t)
	_, ra, _ := setupLiveUser(t, d)
	_, rb, _ := setupLiveUser(t, d)

	cAlice, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "Alice Jira", ConfigJSON: []byte(`{"origin":"https://acme.atlassian.net"}`), SecretsCiphertext: []byte("sa"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cAlice2, err := ra.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "Alice Jira 2", ConfigJSON: []byte(`{"origin":"https://acme2.atlassian.net"}`), SecretsCiphertext: []byte("sa2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cBob, err := rb.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "Bob Jira", ConfigJSON: []byte(`{"origin":"https://bob.atlassian.net"}`), SecretsCiphertext: []byte("sb"),
	})
	if err != nil {
		t.Fatal(err)
	}

	type threadNodeSpec struct {
		connID     string
		projectKey string
		tcVal      string
	}
	wfWithThreadNodeSpecs := func(nodes map[string]threadNodeSpec) []byte {
		var branches []string
		var nodeParts []string
		i := 0
		for nid, spec := range nodes {
			i++
			branches = append(branches, fmt.Sprintf(`{"id":"b%d","label":"B%d","next_id":%q}`, i, i, nid))
			paramsJSON := `{}`
			if spec.tcVal != "" {
				paramsJSON = fmt.Sprintf(`{"project_key":%q,"thread_comments":%q}`, spec.projectKey, spec.tcVal)
			}
			nodeParts = append(nodeParts, fmt.Sprintf(
				`%q:{"id":%q,"type":"integration","title":"Node %s","connection_id":%q,"params":%s}`,
				nid, nid, nid, spec.connID, paramsJSON,
			))
		}
		andNode := fmt.Sprintf(`"n_and":{"id":"n_and","type":"and","title":"Fan","branches":[%s]}`, strings.Join(branches, ","))
		all := append([]string{andNode}, nodeParts...)
		return []byte(fmt.Sprintf(`{"ir_version":1,"root_id":"n_and","nodes":{%s}}`, strings.Join(all, ",")))
	}

	v1 := publish(t, ra, wfWithThreadNodeSpecs(map[string]threadNodeSpec{
		"n_keep":          {connID: cAlice.ID, projectKey: "IT", tcVal: "1"},
		"n_disable":       {connID: cAlice.ID, projectKey: "IT", tcVal: "1"},
		"n_remove":        {connID: cAlice.ID, projectKey: "IT", tcVal: "1"},
		"n_retarget_proj": {connID: cAlice.ID, projectKey: "IT", tcVal: "1"},
		"n_retarget_conn": {connID: cAlice.ID, projectKey: "IT", tcVal: "1"},
	}))
	vBob := publish(t, rb, wfWithThreadNodeSpecs(map[string]threadNodeSpec{
		"n_disable": {connID: cBob.ID, projectKey: "IT", tcVal: "1"},
		"n_remove":  {connID: cBob.ID, projectKey: "IT", tcVal: "1"},
	}))

	seedLinks := func(r *UserRepo, verID int64, connID, projectKey, origin, prefix string, nodeIDs []string) {
		t.Helper()
		for _, nid := range nodeIDs {
			msgID := prefix + "-" + nid
			delID := "del_" + prefix + "_" + nid
			seedDeliveryViaComplete(t, r, verID, msgID, []NewIntegrationDelivery{
				{ID: delID, NodeID: nid, ConnectionID: connID, ConversationID: "conv-pub", PayloadCiphertext: []byte("p")},
			})
			if err := d.MarkDeliveryDeliveredWithLink(ctx, delID, origin+"/browse/"+projectKey+"-1", "create", projectKey+"-1", &IntegrationThreadLinkUpsert{
				ConversationID: "conv-pub", ConnectionID: connID, ProjectKey: projectKey, OriginNodeID: nid,
				Origin: origin, IssueKey: projectKey + "-1", InternetMsgID: "<" + msgID + "@ex>",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	seedLinks(ra, v1.ID, cAlice.ID, "IT", "https://acme.atlassian.net", "p1", []string{
		"n_keep", "n_disable", "n_remove", "n_retarget_proj", "n_retarget_conn",
	})
	seedLinks(rb, vBob.ID, cBob.ID, "IT", "https://bob.atlassian.net", "bob", []string{"n_disable", "n_remove"})

	// Publish v2:
	// - n_keep stays (cAlice, IT, thread_comments="1")
	// - n_disable becomes thread_comments="0"
	// - n_remove is removed
	// - n_retarget_proj keeps thread_comments="1" and cAlice, but changes project_key IT -> OPS in-place
	// - n_retarget_conn keeps thread_comments="1" and project_key IT, but changes connection_id cAlice -> cAlice2 in-place
	v2 := publish(t, ra, wfWithThreadNodeSpecs(map[string]threadNodeSpec{
		"n_keep":          {connID: cAlice.ID, projectKey: "IT", tcVal: "1"},
		"n_disable":       {connID: cAlice.ID, projectKey: "IT", tcVal: "0"},
		"n_retarget_proj": {connID: cAlice.ID, projectKey: "OPS", tcVal: "1"},
		"n_retarget_conn": {connID: cAlice2.ID, projectKey: "IT", tcVal: "1"},
	}))

	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_keep", "conv-pub"); err != nil {
		t.Fatalf("PublishDraft pruned active thread_comments=1 link n_keep: %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_disable", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PublishDraft must prune link n_disable when thread_comments!=1, got %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_remove", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PublishDraft must prune removed node link n_remove, got %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_retarget_proj", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PublishDraft must prune stale (cAlice, IT) link when n_retarget_proj changes project_key IT->OPS in-place, got %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_retarget_conn", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PublishDraft must prune stale (cAlice, IT) link when n_retarget_conn changes connection_id cAlice->cAlice2 in-place, got %v", err)
	}
	// Bob's links with the same origin_node_id must be completely untouched.
	if _, err := rb.GetThreadLink(ctx, cBob.ID, "IT", "n_disable", "conv-pub"); err != nil {
		t.Fatalf("alice PublishDraft disturbed bob's n_disable link: %v", err)
	}

	// Seed new links matching v2's updated (connection_id, project_key) targets, then test ActivateVersion both directions.
	seedLinks(ra, v2.ID, cAlice.ID, "OPS", "https://acme.atlassian.net", "v2p", []string{"n_retarget_proj"})
	seedLinks(ra, v2.ID, cAlice2.ID, "IT", "https://acme2.atlassian.net", "v2c", []string{"n_retarget_conn"})

	// Reverting to v1 must prune v2's retargeted links (OPS on n_retarget_proj and cAlice2 on n_retarget_conn).
	if err := ra.ActivateVersion(ctx, v1.ID); err != nil {
		t.Fatalf("ActivateVersion(v1): %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "OPS", "n_retarget_proj", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ActivateVersion(v1) must prune v2 OPS link on n_retarget_proj, got %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice2.ID, "IT", "n_retarget_conn", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ActivateVersion(v1) must prune v2 cAlice2 link on n_retarget_conn, got %v", err)
	}

	// Re-seed v1 links on n_disable, n_remove, n_retarget_proj, n_retarget_conn, then activate v2 -> all four must be pruned.
	seedLinks(ra, v1.ID, cAlice.ID, "IT", "https://acme.atlassian.net", "p2", []string{
		"n_disable", "n_remove", "n_retarget_proj", "n_retarget_conn",
	})
	if err := ra.ActivateVersion(ctx, v2.ID); err != nil {
		t.Fatalf("ActivateVersion(v2): %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_keep", "conv-pub"); err != nil {
		t.Fatalf("ActivateVersion pruned live link n_keep: %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_disable", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ActivateVersion must prune n_disable (thread_comments=0), got %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_remove", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ActivateVersion must prune removed node n_remove, got %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_retarget_proj", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ActivateVersion must prune stale IT link on n_retarget_proj (now OPS), got %v", err)
	}
	if _, err := ra.GetThreadLink(ctx, cAlice.ID, "IT", "n_retarget_conn", "conv-pub"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ActivateVersion must prune stale cAlice link on n_retarget_conn (now cAlice2), got %v", err)
	}
}

func TestPruneIntegrationThreadLinks(t *testing.T) {
	d, clk := openTest(t)
	u, r, v := setupLiveUser(t, d)

	conn, err := r.CreateConnection(ctx, CreateConnectionInput{
		Provider: "jira", Name: "Jira", ConfigJSON: []byte(`{"origin":"https://acme.atlassian.net"}`), SecretsCiphertext: []byte("s"),
	})
	if err != nil {
		t.Fatal(err)
	}

	oldDelMs := clk.Now().Add(-15 * 24 * time.Hour).UnixMilli()
	oldLinkMs := clk.Now().Add(-181 * 24 * time.Hour).UnixMilli()
	keep179Ms := clk.Now().Add(-179 * 24 * time.Hour).UnixMilli()
	keep30Ms := clk.Now().Add(-30 * 24 * time.Hour).UnixMilli()

	var decID int64
	if err := d.sql.QueryRowContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, workflow_version_id, decided_at) VALUES (?, 'd-tl', ?, ?) RETURNING id`,
		u.ID, v.ID, clk.Now().UnixMilli()).Scan(&decID); err != nil {
		t.Fatal(err)
	}

	const oldLinksCount = pruneChunkSize + 5
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// One 15-day-old delivery (must be pruned by 14-day delivery retention).
	if _, err := tx.ExecContext(ctx, `INSERT INTO integration_deliveries (id, user_id, decision_id, immutable_msg_id, workflow_version_id, node_id, connection_id, payload_ciphertext, status, attempts, next_attempt_at, created_at, updated_at)
		VALUES ('del_tl_old', ?, ?, 'm-tl-old', ?, 'n1', ?, x'', 'delivered', 1, ?, ?, ?)`,
		u.ID, decID, v.ID, conn.ID, oldDelMs, oldDelMs, oldDelMs); err != nil {
		t.Fatal(err)
	}
	// >pruneChunkSize thread links older than 180 days (must be pruned).
	for i := 0; i < oldLinksCount; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO integration_thread_links (user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
			VALUES (?, ?, ?, 'IT', 'n1', 'https://acme.atlassian.net', ?, 0, '<r@ex>', '<r@ex>', ?)`,
			u.ID, fmt.Sprintf("conv-old-%04d", i), conn.ID, fmt.Sprintf("IT-%d", i), oldLinkMs); err != nil {
			t.Fatal(err)
		}
	}
	// 30-day-old and 179-day-old thread links (must survive).
	if _, err := tx.ExecContext(ctx, `INSERT INTO integration_thread_links (user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'conv-30d', ?, 'IT', 'n1', 'https://acme.atlassian.net', 'IT-30', 0, '<r30@ex>', '<r30@ex>', ?)`,
		u.ID, conn.ID, keep30Ms); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO integration_thread_links (user_id, conversation_id, connection_id, project_key, origin_node_id, origin, issue_key, is_jsm, root_internet_msg_id, last_internet_msg_id, updated_at)
		VALUES (?, 'conv-179d', ?, 'IT', 'n1', 'https://acme.atlassian.net', 'IT-179', 0, '<r179@ex>', '<r179@ex>', ?)`,
		u.ID, conn.ID, keep179Ms); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	res, err := d.Prune(ctx)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.ThreadLinks != oldLinksCount {
		t.Fatalf("PruneResult.ThreadLinks = %d, want %d (full=%+v)", res.ThreadLinks, oldLinksCount, res)
	}
	if res.Deliveries != 1 {
		t.Fatalf("PruneResult.Deliveries = %d, want 1", res.Deliveries)
	}
	if got, err := r.GetThreadLink(ctx, conn.ID, "IT", "n1", "conv-30d"); err != nil || got.IssueKey != "IT-30" {
		t.Fatalf("30-day-old thread link must survive Prune: got %+v err=%v", got, err)
	}
	if got, err := r.GetThreadLink(ctx, conn.ID, "IT", "n1", "conv-179d"); err != nil || got.IssueKey != "IT-179" {
		t.Fatalf("179-day-old thread link must survive Prune: got %+v err=%v", got, err)
	}
	var left int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_thread_links`).Scan(&left)
	if left != 2 {
		t.Fatalf("expected exactly 2 thread links remaining, got %d", left)
	}
}
