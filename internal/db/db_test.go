package db

import (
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
	d := openAt(t, filepath.Join(t.TempDir(), "mailsorter.db"))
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
	got := dsn("/data/mailsorter.db")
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
		"folder_deltas", "gal_group_members", "gal_groups", "gal_users", "graph_subscriptions", "runner_leases", "schema_migrations", "sessions", "users",
		"workflow_drafts", "workflow_versions"}
	if !slices.Equal(got, want) {
		t.Fatalf("tables = %v\nwant     %v", got, want)
	}
	if v, _ := d.SchemaVersion(ctx); v != latestVersion() {
		t.Fatalf("schema version = %d", v)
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
	old := clk.Now().Add(-15 * 24 * time.Hour).UnixMilli()
	fresh := clk.Now().Add(-13 * 24 * time.Hour).UnixMilli()
	const oldDecisions = 2*pruneChunkSize + 205
	tx, _ := d.sql.BeginTx(ctx, nil)
	for i := 0; i < oldDecisions; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, decided_at) VALUES (?, ?, ?)`, u.ID, fmt.Sprintf("old-%d", i), old); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		tx.ExecContext(ctx, `INSERT INTO decisions (user_id, immutable_msg_id, decided_at) VALUES (?, ?, ?)`, u.ID, fmt.Sprintf("new-%d", i), fresh)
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
	want := PruneResult{Decisions: oldDecisions, Intents: 1, Failures: 1, Sessions: 1, Chunks: 3 + 1 + 1 + 1}
	if res != want {
		t.Fatalf("prune = %+v, want %+v", res, want)
	}
	var left int
	d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions`).Scan(&left)
	if left != 3 {
		t.Fatalf("decisions left = %d", left)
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
	if v, err := d.SchemaVersion(ctx); err != nil || v != 4 {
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
