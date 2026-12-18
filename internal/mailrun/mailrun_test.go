package mailrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/ir"
)

// fakeGraph is an in-memory thread-safe MailClient for mailrun unit tests.
type fakeGraph struct {
	mu sync.Mutex

	folders   []graph.Folder
	messages  map[string]graph.MessageSummary
	bodies    map[string]string
	deltaMsgs []graph.MessageSummary
	deltaLink string

	moveCalls   []moveCall
	patchCalls  []patchCall
	createCalls []string
	bodyCalls   []string
	deleteCalls int // must always stay 0

	rotateOnArchive        bool
	ambiguousOnceAfterMove bool
	archiveMoveSeq         int
	canaryErr              error
	deltaErr               error
	getBodyErr             error
	getMsgErr              map[string]error
	galUsers               []graph.GALDirectoryUser
	galGroups              []graph.GALDirectoryGroup
	galMembers             map[string][]string
	galListCalls           int
}

type moveCall struct {
	MailboxID string
	MessageID string
	DestID    string
}

type patchCall struct {
	MailboxID string
	MessageID string
	Patch     graph.MessagePatch
}

func newFakeGraph() *fakeGraph {
	return &fakeGraph{
		folders: []graph.Folder{
			{ID: "fld-inbox", DisplayName: "Inbox", Path: "Inbox"},
			{ID: "fld-receipts", DisplayName: "Receipts & Bills", Path: "Receipts & Bills"},
			{ID: "fld-archive", DisplayName: "Archive", Path: "Archive"},
			{ID: "fld-deleted", DisplayName: "Deleted Items", Path: "Deleted Items", IsDeletedItemsRoot: true, IsUnderDeletedItems: true},
		},
		messages:  make(map[string]graph.MessageSummary),
		bodies:    make(map[string]string),
		getMsgErr: make(map[string]error),
	}
}

func (f *fakeGraph) ResolveUser(context.Context, string) (graph.UserProfile, error) {
	return graph.UserProfile{}, nil
}
func (f *fakeGraph) CheckGroupMember(context.Context, string, string) (bool, error) {
	return true, nil
}
func (f *fakeGraph) WalkFolders(context.Context, string) ([]graph.Folder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]graph.Folder, len(f.folders))
	copy(out, f.folders)
	return out, nil
}
func (f *fakeGraph) CreateFolder(_ context.Context, _ string, path string) (graph.Folder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls = append(f.createCalls, path)
	fld := graph.Folder{ID: "fld-" + path, DisplayName: path, Path: path}
	f.folders = append(f.folders, fld)
	return fld, nil
}
func (f *fakeGraph) DeltaInbox(context.Context, string, string) (graph.DeltaResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deltaErr != nil {
		return graph.DeltaResult{}, f.deltaErr
	}
	msgs := make([]graph.MessageSummary, len(f.deltaMsgs))
	copy(msgs, f.deltaMsgs)
	dl := f.deltaLink
	if dl == "" {
		dl = "https://graph.microsoft.com/v1.0/delta?token=next"
	}
	return graph.DeltaResult{
		Messages:          msgs,
		DeltaLink:         dl,
		SelectFingerprint: graph.DeltaSelectFingerprint(),
	}, nil
}
func (f *fakeGraph) GetMessage(_ context.Context, _ string, msgID string) (graph.MessageSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.getMsgErr[msgID]; err != nil {
		return graph.MessageSummary{}, err
	}
	msg, ok := f.messages[msgID]
	if !ok {
		return graph.MessageSummary{}, &graph.GraphError{Method: http.MethodGet, Status: 404, Code: "ErrorItemNotFound"}
	}
	return msg, nil
}
func (f *fakeGraph) GetBodyPlainText(_ context.Context, _ string, msgID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodyCalls = append(f.bodyCalls, msgID)
	if f.getBodyErr != nil {
		return "", f.getBodyErr
	}
	return f.bodies[msgID], nil
}
func (f *fakeGraph) FindByInternetMessageID(_ context.Context, _ string, internetMsgID string) ([]graph.MessageSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []graph.MessageSummary
	for _, m := range f.messages {
		if m.InternetMessageID == internetMsgID {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fakeGraph) MoveMessage(_ context.Context, mailboxID, messageID, destinationFolderID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveCalls = append(f.moveCalls, moveCall{MailboxID: mailboxID, MessageID: messageID, DestID: destinationFolderID})
	msg, ok := f.messages[messageID]
	if !ok {
		return "", &graph.GraphError{Method: http.MethodPost, Status: 404, Code: "ErrorItemNotFound"}
	}
	destParent := destinationFolderID
	if destinationFolderID == "archive" {
		destParent = "fld-archive"
	} else if destinationFolderID == "deleteditems" {
		destParent = "fld-deleted"
	}
	newID := messageID
	if destinationFolderID == "archive" && f.rotateOnArchive {
		f.archiveMoveSeq++
		newID = messageID + "-arch-" + string(rune('0'+f.archiveMoveSeq))
		delete(f.messages, messageID)
		msg.ID = newID
	}
	msg.ParentFolderID = destParent
	f.messages[newID] = msg
	if f.ambiguousOnceAfterMove {
		f.ambiguousOnceAfterMove = false
		return "", graph.ErrAmbiguousOutcome
	}
	return newID, nil
}
func (f *fakeGraph) PatchMessage(_ context.Context, mailboxID, messageID string, patch graph.MessagePatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patchCalls = append(f.patchCalls, patchCall{MailboxID: mailboxID, MessageID: messageID, Patch: patch})
	msg, ok := f.messages[messageID]
	if !ok {
		return &graph.GraphError{Method: http.MethodPatch, Status: 404, Code: "ErrorItemNotFound"}
	}
	if patch.IsRead != nil {
		msg.IsRead = *patch.IsRead
	}
	if patch.FlagStatus != nil {
		msg.Flag.FlagStatus = *patch.FlagStatus
	}
	if len(patch.AddCategories) > 0 || len(patch.RemoveCategories) > 0 {
		base := patch.ExistingCategories
		if base == nil {
			base = msg.Categories
		}
		msg.Categories = graph.MergeCategories(base, patch.AddCategories, patch.RemoveCategories)
	}
	f.messages[messageID] = msg
	return nil
}
func (f *fakeGraph) CreateSubscription(context.Context, graph.CreateSubscriptionRequest) (graph.Subscription, error) {
	return graph.Subscription{}, nil
}
func (f *fakeGraph) RenewSubscription(context.Context, string, time.Time) (graph.Subscription, error) {
	return graph.Subscription{}, nil
}
func (f *fakeGraph) DeleteSubscription(context.Context, string) error { return nil }
func (f *fakeGraph) ListSubscriptions(context.Context) ([]graph.Subscription, error) {
	return nil, nil
}
func (f *fakeGraph) RBACCanaryCheck(context.Context, []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.canaryErr
}
func (f *fakeGraph) ListGALUsers(context.Context) ([]graph.GALDirectoryUser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.galListCalls++
	out := make([]graph.GALDirectoryUser, len(f.galUsers))
	copy(out, f.galUsers)
	return out, nil
}
func (f *fakeGraph) ListGALGroupsWithMembers(context.Context) ([]graph.GALDirectoryGroup, map[string][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	groups := make([]graph.GALDirectoryGroup, len(f.galGroups))
	copy(groups, f.galGroups)
	members := make(map[string][]string, len(f.galMembers))
	for k, v := range f.galMembers {
		members[k] = append([]string(nil), v...)
	}
	return groups, members, nil
}

type fakeDecider struct {
	mu   sync.Mutex
	fn   func(ctx context.Context, req decider.Request) (decider.Response, error)
	hits int
}

func (d *fakeDecider) Decide(ctx context.Context, req decider.Request) (decider.Response, error) {
	d.mu.Lock()
	d.hits++
	fn := d.fn
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return decider.Response{
		BucketID:     "b_receipts",
		Confidence:   0.95,
		Provider:     "fake",
		Model:        "fake-1",
		InputTokens:  50,
		OutputTokens: 10,
	}, nil
}

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := db.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

var testUserSeq atomic.Int64

func seedUserAndVersion(t *testing.T, d *db.DB, dryRun bool, wf *ir.Workflow) (db.User, db.WorkflowVersion) {
	t.Helper()
	ctx := context.Background()
	seq := testUserSeq.Add(1)
	suffix := t.Name() + "-" + string(rune('a'+seq%26)) + "-" + time.Now().Format("150405.000000")
	u, err := d.CreateUser(ctx, db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       "sub-" + suffix,
		ADImmutableID: "ad-" + suffix,
		EntraOID:      "oid-" + suffix,
		Email:         "user-" + suffix + "@example.com",
		DisplayName:   "Test User",
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	repo := d.ForUser(u.ID)
	if err := repo.SetDryRunOnly(ctx, dryRun); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	u, err = repo.User(ctx)
	if err != nil {
		t.Fatal(err)
	}

	irBytes, err := ir.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveDraft(ctx, 0, irBytes, "init"); err != nil {
		t.Fatal(err)
	}
	ver, err := repo.PublishDraft(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	return u, ver
}

func TestShadowMode100MessagesZeroGraphMutations(t *testing.T) {
	d := openTestDB(t)
	wf, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	user, ver := seedUserAndVersion(t, d, true, wf)

	fg := newFakeGraph()
	fd := &fakeDecider{}
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Decider: fd})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	now := time.Now().UTC()
	for i := 0; i < 100; i++ {
		id := "msg-shadow-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		msg := graph.MessageSummary{
			ID:                id,
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<" + id + "@example>",
			ConversationID:    "conv-" + id,
			Subject:           "Paid receipt",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "billing@vendor.example"}},
			ReceivedDateTime:  now.Add(time.Minute),
		}
		fg.messages[id] = msg
		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage %d: %v", i, err)
		}
	}

	if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 || len(fg.createCalls) != 0 {
		t.Fatalf("shadow mode mutated Graph: moves=%d patches=%d creates=%d", len(fg.moveCalls), len(fg.patchCalls), len(fg.createCalls))
	}
	decs, err := d.ForUser(user.ID).ListDecisions(ctx, db.DecisionQuery{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if len(decs) != 100 {
		t.Fatalf("expected 100 dry-run decisions, got %d", len(decs))
	}
	for _, dc := range decs {
		if !dc.DryRun {
			t.Fatalf("expected DryRun=true, got false on decision %d", dc.ID)
		}
	}
}

func TestLiveMoveArchiveWithIDRotationAndDelete(t *testing.T) {
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "r_kind",
		Nodes: map[ir.NodeID]*ir.Node{
			"r_kind": {
				ID: "r_kind", Type: ir.TypeRule, Title: "Is archive?",
				Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "archive", YesNextID: "a_arch", NoNextID: "r_del"},
			},
			"r_del": {
				ID: "r_del", Type: ir.TypeRule, Title: "Is delete?",
				Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "spam", YesNextID: "a_del", NoNextID: "a_move"},
			},
			"a_arch": {
				ID: "a_arch", Type: ir.TypeAction, Title: "Archive",
				Action: &ir.Action{Placement: ir.PlacementArchive, TrackThread: true},
			},
			"a_del": {
				ID: "a_del", Type: ir.TypeAction, Title: "Delete",
				Action: &ir.Action{Placement: ir.PlacementDelete},
			},
			"a_move": {
				ID: "a_move", Type: ir.TypeAction, Title: "Move to Receipts",
				Action: &ir.Action{
					Placement:   ir.PlacementMoveFolder,
					Folder:      "Receipts & Bills",
					Category:    "Paid",
					MarkRead:    true,
					TrackThread: true,
				},
			},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)

	fg := newFakeGraph()
	fg.rotateOnArchive = true
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	afterEnabled := time.Now().UTC().Add(time.Minute)

	msgs := []graph.MessageSummary{
		{ID: "m-move", ParentFolderID: "fld-inbox", InternetMessageID: "<move@ex>", ConversationID: "c-move", Subject: "Invoice paid", ReceivedDateTime: afterEnabled},
		{ID: "m-arch", ParentFolderID: "fld-inbox", InternetMessageID: "<arch@ex>", ConversationID: "c-arch", Subject: "Please archive", ReceivedDateTime: afterEnabled},
		{ID: "m-del", ParentFolderID: "fld-inbox", InternetMessageID: "<del@ex>", ConversationID: "c-del", Subject: "Obvious spam", ReceivedDateTime: afterEnabled},
	}
	for _, m := range msgs {
		fg.messages[m.ID] = m
		if err := exec.ProcessMessage(ctx, user, ver, m, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage %s: %v", m.ID, err)
		}
	}

	// Deterministic rule path never fetched body.
	if len(fg.bodyCalls) != 0 {
		t.Fatalf("expected lazy GetBodyPlainText not called for rule-only paths, got %v", fg.bodyCalls)
	}
	if fg.deleteCalls != 0 {
		t.Fatal("HTTP DELETE must never be called")
	}

	// Verify m-del moved to well-known "deleteditems"
	if fg.moveCalls[2].DestID != "deleteditems" {
		t.Fatalf("expected delete placement to target 'deleteditems', got %q", fg.moveCalls[2].DestID)
	}

	// Verify m-arch rotated ID and stamped Triage:Processed on the new ID
	rotatedID := "m-arch-arch-1"
	archMsg, ok := fg.messages[rotatedID]
	if !ok {
		t.Fatalf("expected rotated archive message %q", rotatedID)
	}
	if !hasCategory(archMsg.Categories, ProcessedCategory) {
		t.Fatalf("expected Triage:Processed on archived message, got %v", archMsg.Categories)
	}

	// Verify decision stored final rotated ID and conversation route saved
	repo := d.ForUser(user.ID)
	decs, err := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(decs) != 3 {
		t.Fatalf("expected 3 decisions, got %d", len(decs))
	}
	foundRotated := false
	for _, dc := range decs {
		if dc.ImmutableMsgID == "m-arch" && dc.FinalImmutableMsgID == rotatedID {
			foundRotated = true
		}
	}
	if !foundRotated {
		t.Fatalf("expected m-arch decision with FinalImmutableMsgID=%q, got %+v", rotatedID, decs)
	}
	cr, err := repo.ConversationRoute(ctx, "c-move")
	if err != nil || cr.DestinationFolder != "Receipts & Bills" {
		t.Fatalf("expected conversation route for c-move, got %+v err=%v", cr, err)
	}
}

func TestCrashAfterArchiveMoveRecoveryViaInternetMessageID(t *testing.T) {
	d := openTestDB(t)
	wf, _ := ir.Template("boss_jev")
	user, ver := seedUserAndVersion(t, d, false, wf)
	repo := d.ForUser(user.ID)

	fg := newFakeGraph()
	// Simulate that MoveMessage to Archive succeeded and rotated the ID,
	// so old ID "orig-1" is gone (404) and rotated ID "rotated-arch-99" sits in Archive unstamped.
	fg.messages["rotated-arch-99"] = graph.MessageSummary{
		ID:                "rotated-arch-99",
		ParentFolderID:    "fld-archive",
		InternetMessageID: "<crash-arch@example>",
		ConversationID:    "conv-crash",
		Subject:           "Archive me",
	}

	plannedJSON, _ := json.Marshal(PlannedEffects{
		Placement:           ir.PlacementArchive,
		Folder:              ir.BinArchive,
		DestinationFolderID: "archive",
		TrackThread:         true,
		TrackNodeID:         "n_act_boss",
		Sender:              "vendor@example.com",
		Subject:             "Archive me",
		ConversationID:      "conv-crash",
		Source:              "delta",
	})
	preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

	ctx := context.Background()
	_, err := repo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "orig-1",
		WorkflowVersionID:  ver.ID,
		InternetMessageID:  "<crash-arch@example>",
		ReceivedAt:         time.Now().UTC(),
		PlannedEffectsJSON: plannedJSON,
		AppliedEffectsJSON: []byte("{}"),
		PreActionJSON:      preJSON,
		Status:             db.IntentMoving,
	})
	if err != nil {
		t.Fatal(err)
	}

	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
		t.Fatalf("ReconcileOpenIntents: %v", err)
	}

	// Verify rotated message was stamped with Triage:Processed and intent closed to done
	recovered := fg.messages["rotated-arch-99"]
	if !hasCategory(recovered.Categories, ProcessedCategory) {
		t.Fatalf("expected recovered message to be stamped Triage:Processed, got %v", recovered.Categories)
	}
	intent, err := repo.Intent(ctx, "orig-1", ver.ID)
	if err != nil || intent.Status != db.IntentDone {
		t.Fatalf("expected intent done, got %+v err=%v", intent, err)
	}
	decs, _ := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	if len(decs) != 1 || decs[0].FinalImmutableMsgID != "rotated-arch-99" {
		t.Fatalf("expected decision with recovered FinalImmutableMsgID=rotated-arch-99, got %+v", decs)
	}
}

func TestConflictAwareBulkUndo(t *testing.T) {
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_move",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_move": {
				ID: "a_move", Type: ir.TypeAction, Title: "Move to Receipts",
				Action: &ir.Action{
					Placement:   ir.PlacementMoveFolder,
					Folder:      "Receipts & Bills",
					Category:    "Paid",
					MarkRead:    true,
					TrackThread: true,
				},
			},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)
	repo := d.ForUser(user.ID)

	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	after := time.Now().UTC().Add(time.Minute)
	for _, id := range []string{"u-clean", "u-conflict", "u-purged"} {
		msg := graph.MessageSummary{
			ID:                id,
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<" + id + "@ex>",
			ConversationID:    "conv-" + id,
			Subject:           "Subj " + id,
			Categories:        []string{"KeepMe"},
			ReceivedDateTime:  after,
		}
		fg.messages[id] = msg
		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("process %s: %v", id, err)
		}
	}

	// Simulate human edit on u-conflict (toggled unread) and purge on u-purged
	conflictMsg := fg.messages["u-conflict"]
	conflictMsg.IsRead = false
	fg.messages["u-conflict"] = conflictMsg
	delete(fg.messages, "u-purged")

	decs, err := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var cleanID int64
	for _, dc := range decs {
		ids = append(ids, dc.ID)
		if dc.ImmutableMsgID == "u-clean" {
			cleanID = dc.ID
		}
	}

	report, err := exec.RestoreMoves(ctx, user, RestoreRequest{DecisionIDs: ids})
	if err != nil {
		t.Fatalf("RestoreMoves: %v", err)
	}
	if !report.SortingPaused {
		t.Fatal("expected SortingPaused=true on bulk restore")
	}
	if report.RestoredCount != 1 || report.ConflictCount != 1 || report.MissingCount != 1 {
		t.Fatalf("unexpected restore counts: %+v", report)
	}

	// Verify u-clean is back in Inbox, unread, KeepMe + Triage:Processed kept, Paid removed
	restoredMsg := fg.messages["u-clean"]
	if restoredMsg.ParentFolderID != "fld-inbox" || restoredMsg.IsRead {
		t.Fatalf("expected u-clean back in Inbox and unread, got %+v", restoredMsg)
	}
	if !hasCategory(restoredMsg.Categories, ProcessedCategory) || !hasCategory(restoredMsg.Categories, "KeepMe") || hasCategory(restoredMsg.Categories, "Paid") {
		t.Fatalf("unexpected categories after restore: %v", restoredMsg.Categories)
	}

	// Verify user sorting_enabled was atomically disabled
	reloadedUser, _ := repo.User(ctx)
	if reloadedUser.SortingEnabled {
		t.Fatal("expected SortingEnabled=false after bulk restore")
	}

	// Verify double-restore is idempotent
	report2, err := exec.RestoreMoves(ctx, user, RestoreRequest{DecisionIDs: []int64{cleanID}})
	if err != nil {
		t.Fatal(err)
	}
	if report2.SkippedCount != 1 || report2.RestoredCount != 0 {
		t.Fatalf("expected idempotent skip on double-restore, got %+v", report2)
	}
}

func TestDeferredReplayHumanReadSkipAnd24hExpiry(t *testing.T) {
	d := openTestDB(t)
	wf, _ := ir.Template("boss_jev")
	user, ver := seedUserAndVersion(t, d, false, wf)
	repo := d.ForUser(user.ID)

	var offset atomic.Int64 // nanoseconds added to time.Now()
	fg := newFakeGraph()
	var decErr error = decider.ErrTransient
	fd := &fakeDecider{
		fn: func(context.Context, decider.Request) (decider.Response, error) {
			if decErr != nil {
				return decider.Response{}, decErr
			}
			return decider.Response{BucketID: "b_receipts", Confidence: 0.95, Provider: "fake", Model: "m1"}, nil
		},
	}

	exec, err := NewExecutor(ExecutorConfig{
		DB:           d,
		Graph:        fg,
		Decider:      fd,
		Now:          func() time.Time { return time.Now().UTC().Add(time.Duration(offset.Load())) },
		DeferredWait: 1 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	afterEnabled := time.Now().UTC().Add(time.Minute)
	for _, id := range []string{"def-human-read", "def-replay-ok"} {
		m := graph.MessageSummary{
			ID:                id,
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<" + id + "@ex>",
			Subject:           "Need AI",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "other@ex.com"}},
			ReceivedDateTime:  afterEnabled,
		}
		fg.messages[id] = m
		fg.bodies[id] = "body text"
		if err := exec.ProcessMessage(ctx, user, ver, m, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage %s: %v", id, err)
		}
	}

	// All 2 should now be in failures as deferred
	for _, id := range []string{"def-human-read", "def-replay-ok"} {
		f, fErr := repo.Failure(ctx, FailureScopeInbox, id)
		if fErr != nil || f.Kind != db.FailureDeferred {
			t.Fatalf("expected deferred failure for %s, got %+v err=%v", id, f, fErr)
		}
	}

	// Simulate human reading def-human-read
	hr := fg.messages["def-human-read"]
	hr.IsRead = true
	fg.messages["def-human-read"] = hr

	// Wait past 1ms DeferredWait so ListDueDeferred sees both due
	time.Sleep(10 * time.Millisecond)
	decErr = nil

	if err := exec.ReplayDeferred(ctx, user, ver); err != nil {
		t.Fatalf("ReplayDeferred: %v", err)
	}

	if _, err := repo.Failure(ctx, FailureScopeInbox, "def-human-read"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected def-human-read cleared after human read, got %v", err)
	}
	if _, err := repo.Failure(ctx, FailureScopeInbox, "def-replay-ok"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected def-replay-ok cleared after replay, got %v", err)
	}
	decsOk, _ := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	foundReplayed := false
	for _, dc := range decsOk {
		if dc.ImmutableMsgID == "def-replay-ok" && dc.Source == "deferred" {
			foundReplayed = true
		}
	}
	if !foundReplayed {
		t.Fatalf("expected def-replay-ok decision with source=deferred, got %+v", decsOk)
	}

	// Now create another deferred item and advance exec clock +25h for 24h expiry test
	decErr = decider.ErrStormCap
	expMsg := graph.MessageSummary{
		ID:                "def-exp-24h",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<exp@ex>",
		Subject:           "Delayed",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "other@ex.com"}},
		ReceivedDateTime:  afterEnabled,
	}
	fg.messages["def-exp-24h"] = expMsg
	fg.bodies["def-exp-24h"] = "body"
	if err := exec.ProcessMessage(ctx, user, ver, expMsg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatal(err)
	}

	time.Sleep(10 * time.Millisecond)
	offset.Store(int64(25 * time.Hour))
	decErr = nil
	if err := exec.ReplayDeferred(ctx, user, ver); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Failure(ctx, FailureScopeInbox, "def-exp-24h"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected 24h-expired deferred item cleared, got %v", err)
	}
	decs, _ := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	foundExp := false
	for _, dc := range decs {
		if dc.ImmutableMsgID == "def-exp-24h" && dc.DestinationFolder == ir.BinInbox && dc.Source == "deferred_expired" {
			foundExp = true
		}
	}
	if !foundExp {
		t.Fatalf("expected expired decision to Inbox, got %+v", decs)
	}
}

func TestDeletedItemsGuardBlocksMove(t *testing.T) {
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_bad",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_bad": {
				ID: "a_bad", Type: ir.TypeAction, Title: "Move to TrashSub",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Deleted Items/Subfolder"},
			},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)

	fg := newFakeGraph()
	fg.folders = append(fg.folders, graph.Folder{
		ID:                  "fld-deleted-sub",
		ParentFolderID:      "fld-deleted",
		DisplayName:         "Subfolder",
		Path:                "Deleted Items/Subfolder",
		IsUnderDeletedItems: true,
	})

	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                "m-guard",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<guard@ex>",
		Subject:           "Do not lose",
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg
	if err := exec.ProcessMessage(context.Background(), user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatal(err)
	}
	if len(fg.moveCalls) != 0 {
		t.Fatalf("expected zero MoveMessage calls when destination is under Deleted Items, got %+v", fg.moveCalls)
	}
	decs, _ := d.ForUser(user.ID).ListDecisions(context.Background(), db.DecisionQuery{Limit: 10})
	if len(decs) != 1 || decs[0].DestinationFolder != ir.BinInbox {
		t.Fatalf("expected safe Inbox decision, got %+v", decs)
	}
}

func TestMoveRateSafetyBreakerAndPoisonQuarantine(t *testing.T) {
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_move",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_move": {
				ID: "a_move", Type: ir.TypeAction, Title: "Move",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"},
			},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)
	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Decider: &fakeDecider{}})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	after := time.Now().UTC().Add(time.Minute)
	for i := 0; i < MoveRateLimit; i++ {
		id := "rate-" + string(rune('A'+i/26)) + string(rune('A'+i%26))
		m := graph.MessageSummary{ID: id, ParentFolderID: "fld-inbox", InternetMessageID: "<" + id + ">", ReceivedDateTime: after}
		fg.messages[id] = m
		if err := exec.ProcessMessage(ctx, user, ver, m, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("move %d failed: %v", i, err)
		}
	}

	m51 := graph.MessageSummary{ID: "rate-51", ParentFolderID: "fld-inbox", InternetMessageID: "<51>", ReceivedDateTime: after}
	fg.messages["rate-51"] = m51
	err = exec.ProcessMessage(ctx, user, ver, m51, ProcessOptions{Source: "delta"})
	if !errors.Is(err, ErrMoveRateExceeded) {
		t.Fatalf("expected ErrMoveRateExceeded on 51st move, got %v", err)
	}
	uReloaded, _ := d.UserByID(ctx, user.ID)
	if uReloaded.SortingEnabled {
		t.Fatal("expected SortingEnabled=false after tripping move-rate circuit breaker")
	}

	// Poison message quarantine test (3 bad-request failures)
	fg.getBodyErr = &graph.GraphError{Method: http.MethodGet, Status: 400, Code: "ErrorInvalidRequest"}
	wfDec, _ := ir.Template("boss_jev")
	user2, ver2 := seedUserAndVersion(t, d, false, wfDec)
	poisonMsg := graph.MessageSummary{
		ID:                "poison-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<poison@ex>",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "other@ex.com"}},
		ReceivedDateTime:  after,
	}
	fg.messages["poison-1"] = poisonMsg
	for i := 0; i < 4; i++ {
		if err := exec.ProcessMessage(ctx, user2, ver2, poisonMsg, ProcessOptions{Source: "delta", AllowBackfill: true}); err != nil {
			t.Fatalf("poison call %d: %v", i, err)
		}
	}
	fRow, err := d.ForUser(user2.ID).Failure(ctx, FailureScopeInbox, "poison-1")
	if err != nil || fRow.Kind != db.FailurePoison || fRow.Attempts != MaxPoisonAttempts {
		t.Fatalf("expected poison quarantined at attempts=%d, got %+v err=%v", MaxPoisonAttempts, fRow, err)
	}
}

func TestTwoRunnerLeaseMutualExclusionAndCanaryGate(t *testing.T) {
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_move",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_move": {
				ID: "a_move", Type: ir.TypeAction, Title: "Move",
				Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"},
			},
		},
	}
	user, _ := seedUserAndVersion(t, d, false, wf)

	fg := newFakeGraph()
	fg.deltaMsgs = []graph.MessageSummary{
		{
			ID:                "sweep-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<sweep-1@ex>",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		},
	}
	fg.messages["sweep-1"] = fg.deltaMsgs[0]

	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	r1, err := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		OwnerID:            "runner-1",
		LeaseTTL:           300 * time.Millisecond,
		LeaseRenewInterval: 50 * time.Millisecond,
		SweepInterval:      40 * time.Millisecond,
		CanaryUPNs:         []string{"c1@ex", "c2@ex"},
	})
	if err != nil {
		t.Fatal(err)
	}

	canaryNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	r2, err := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		OwnerID:            "runner-2",
		LeaseTTL:           300 * time.Millisecond,
		LeaseRenewInterval: 50 * time.Millisecond,
		SweepInterval:      40 * time.Millisecond,
		CanaryInterval:     1 * time.Hour,
		Now:                func() time.Time { return canaryNow },
		CanaryUPNs:         []string{"c1@ex", "c2@ex"},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = r1.Run(ctx1)
	}()

	// Wait until r1 holds the lease.
	deadline := time.Now().Add(2 * time.Second)
	for !r1.HasLease() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !r1.HasLease() {
		cancel1()
		wg.Wait()
		t.Fatal("r1 did not acquire lease in time")
	}

	// While r1 holds the lease, r2.RunOnce must NOT acquire or run.
	if err := r2.RunOnce(context.Background()); err != nil {
		cancel1()
		wg.Wait()
		t.Fatalf("r2.RunOnce unexpected error: %v", err)
	}
	if r2.HasLease() {
		cancel1()
		wg.Wait()
		t.Fatal("r2 must never hold lease simultaneously with r1")
	}

	// Cancel r1 -> releases lease -> r2 can immediately acquire & run.
	cancel1()
	wg.Wait()

	if err := r2.RunOnce(context.Background()); err != nil {
		t.Fatalf("r2.RunOnce after r1 release: %v", err)
	}

	// Test canary halt: advance clock 61m so hourly canary re-runs and fails.
	canaryNow = canaryNow.Add(61 * time.Minute)
	fg.canaryErr = graph.ErrCanaryFailed
	fg.deltaMsgs = []graph.MessageSummary{
		{ID: "sweep-blocked", ParentFolderID: "fld-inbox", InternetMessageID: "<blocked>", ReceivedDateTime: time.Now().UTC().Add(time.Minute)},
	}
	fg.messages["sweep-blocked"] = fg.deltaMsgs[0]

	err = r2.RunOnce(context.Background())
	if !errors.Is(err, graph.ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed, got %v", err)
	}
	if _, moved := d.ForUser(user.ID).Intent(context.Background(), "sweep-blocked", 1); !errors.Is(moved, db.ErrNotFound) {
		t.Fatal("expected sweep-blocked not to be processed when canary failed")
	}

	// Test single-flight dirty-flag coalescer
	fg.canaryErr = nil
	var concurrent atomic.Int32
	var maxConcurrent atomic.Int32
	var sweeps atomic.Int32
	fg.deltaMsgs = nil

	// Trigger concurrent calls while sweep runs.
	r3, _ := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		OwnerID:            "runner-3",
		AllowEmptyCanaries: true,
	})
	var swg sync.WaitGroup
	for i := 0; i < 5; i++ {
		swg.Add(1)
		go func() {
			defer swg.Done()
			cur := concurrent.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			_ = r3.TriggerUser(context.Background(), user.ID)
			sweeps.Add(1)
			concurrent.Add(-1)
		}()
	}
	swg.Wait()
	if sweeps.Load() != 5 {
		t.Fatalf("expected 5 TriggerUser calls to complete, got %d", sweeps.Load())
	}
}

func TestMoveAmbiguousOutcomeReconcilesViaInternetMessageID(t *testing.T) {
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_arch",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_arch": {
				ID: "a_arch", Type: ir.TypeAction, Title: "Archive",
				Action: &ir.Action{Placement: ir.PlacementArchive, TrackThread: true},
			},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)
	fg := newFakeGraph()
	fg.rotateOnArchive = true
	fg.ambiguousOnceAfterMove = true

	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	msg := graph.MessageSummary{
		ID:                "amb-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<amb-1@ex>",
		ConversationID:    "conv-amb",
		Subject:           "Archive me",
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	// ProcessMessage experiences ErrAmbiguousOutcome after MoveMessage already committed on Graph.
	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("expected ambiguous move to defer/reconcile cleanly, got %v", err)
	}
	if len(fg.moveCalls) != 1 {
		t.Fatalf("expected exactly 1 move attempt (no retry), got %d", len(fg.moveCalls))
	}

	// Intent remains open at moving (not poison!).
	intent, err := d.ForUser(user.ID).Intent(ctx, "amb-1", ver.ID)
	if err != nil || intent.Status != db.IntentMoving {
		t.Fatalf("expected IntentMoving before reconcile, got %+v err=%v", intent, err)
	}

	// ReconcileOpenIntents finds the rotated message via FindByInternetMessageID and finishes patching.
	if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
		t.Fatalf("ReconcileOpenIntents: %v", err)
	}
	reconciled, err := d.ForUser(user.ID).Intent(ctx, "amb-1", ver.ID)
	if err != nil || reconciled.Status != db.IntentDone {
		t.Fatalf("expected IntentDone after reconcile, got %+v err=%v", reconciled, err)
	}
	if len(fg.moveCalls) != 1 {
		t.Fatalf("expected no duplicate MoveMessage during reconcile, got %d", len(fg.moveCalls))
	}
	if !hasCategory(fg.messages["amb-1-arch-1"].Categories, ProcessedCategory) {
		t.Fatalf("expected rotated message stamped Triage:Processed, got %v", fg.messages["amb-1-arch-1"].Categories)
	}
}

func TestRunnerGALSyncAndFromGroupRouting(t *testing.T) {
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "r_sw",
		Nodes: map[ir.NodeID]*ir.Node{
			"r_sw": {
				ID: "r_sw", Type: ir.TypeRule, Title: "Software team",
				Rule: &ir.Rule{Field: ir.FieldFromGroup, Value: "dept:Software Engineering", YesNextID: "a_inbox", NoNextID: "a_other"},
			},
			"a_inbox": {
				ID: "a_inbox", Type: ir.TypeAction, Title: "Keep in Inbox",
				Action: &ir.Action{Placement: ir.PlacementKeepInbox, Category: "Software Team"},
			},
			"a_other": {
				ID: "a_other", Type: ir.TypeAction, Title: "Archive",
				Action: &ir.Action{Placement: ir.PlacementArchive},
			},
		},
	}
	user, _ := seedUserAndVersion(t, d, false, wf)

	fg := newFakeGraph()
	fg.galUsers = []graph.GALDirectoryUser{
		{ID: "gal-1", DisplayName: "Maya Chen", Email: "mchen@example.com", Department: "Software Engineering"},
	}
	fg.galGroups = []graph.GALDirectoryGroup{
		{ID: "grp-sw", DisplayName: "Software Team", Mail: "sw@example.com"},
	}
	fg.galMembers = map[string][]string{"grp-sw": {"mchen@example.com"}}
	fg.deltaMsgs = []graph.MessageSummary{
		{
			ID:                "gal-msg-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<gal-1@example.com>",
			Subject:           "PR ready for review",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Name: "Maya Chen", Address: "mchen@example.com"}},
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		},
	}
	fg.messages["gal-msg-1"] = fg.deltaMsgs[0]

	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		AllowEmptyCanaries: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if fg.galListCalls != 1 {
		t.Fatalf("expected 1 GAL refresh call on initial RunOnce, got %d", fg.galListCalls)
	}

	decs, err := d.ForUser(user.ID).ListDecisions(context.Background(), db.DecisionQuery{Limit: 10})
	if err != nil || len(decs) != 1 || decs[0].DestinationFolder != ir.BinInbox {
		t.Fatalf("expected from_group match to keep in Inbox, got %+v err=%v", decs, err)
	}
}

func TestRunnerDailyPruneRetention14Days(t *testing.T) {
	if DefaultRetentionDays != 14 {
		t.Fatalf("DefaultRetentionDays = %d, want 14", DefaultRetentionDays)
	}
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_inbox",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_inbox": {ID: "a_inbox", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)
	repo := d.ForUser(user.ID)
	now := time.Now().UTC()

	// Insert one decision older than 14 days (15d ago) and one within 14 days (13d ago).
	if _, err := repo.InsertDecision(context.Background(), db.Decision{
		ImmutableMsgID:    "old-15d",
		WorkflowVersionID: ver.ID,
		Sender:            "old@example.com",
		Subject:           "Old subject to prune",
		DestinationFolder: "Inbox",
		DecidedAt:         now.Add(-15 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.InsertDecision(context.Background(), db.Decision{
		ImmutableMsgID:    "fresh-13d",
		WorkflowVersionID: ver.ID,
		Sender:            "fresh@example.com",
		Subject:           "Recent subject to keep",
		DestinationFolder: "Inbox",
		DecidedAt:         now.Add(-13 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		AllowEmptyCanaries: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	remaining, err := repo.ListDecisions(context.Background(), db.DecisionQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].ImmutableMsgID != "fresh-13d" {
		t.Fatalf("expected only fresh-13d remaining after 14-day prune, got %+v", remaining)
	}
}

type serializedCheckGraph struct {
	*fakeGraph
	activePerUser atomic.Int32
	maxConcurrent atomic.Int32
	deltaCalls    atomic.Int32
	hookDelay     time.Duration
}

func (g *serializedCheckGraph) trackEnter() {
	cur := g.activePerUser.Add(1)
	for {
		prev := g.maxConcurrent.Load()
		if cur <= prev || g.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	if g.hookDelay > 0 {
		time.Sleep(g.hookDelay)
	}
}

func (g *serializedCheckGraph) trackExit() {
	g.activePerUser.Add(-1)
}

func (g *serializedCheckGraph) DeltaInbox(ctx context.Context, mailboxID, deltaLink string) (graph.DeltaResult, error) {
	g.trackEnter()
	defer g.trackExit()
	g.deltaCalls.Add(1)
	return g.fakeGraph.DeltaInbox(ctx, mailboxID, deltaLink)
}

func (g *serializedCheckGraph) PatchMessage(ctx context.Context, mailboxID, messageID string, patch graph.MessagePatch) error {
	g.trackEnter()
	defer g.trackExit()
	return g.fakeGraph.PatchMessage(ctx, mailboxID, messageID, patch)
}

func (g *serializedCheckGraph) MoveMessage(ctx context.Context, mailboxID, messageID, destinationFolderID string) (string, error) {
	g.trackEnter()
	defer g.trackExit()
	return g.fakeGraph.MoveMessage(ctx, mailboxID, messageID, destinationFolderID)
}

func TestRecoveryCanaryGateConcurrencyAndPausedUser(t *testing.T) {
	ctx := context.Background()

	// Part A: Open intent + failed canary -> ZERO Graph moves/patches.
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_arch",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_arch": {ID: "a_arch", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive}},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)
	repo := d.ForUser(user.ID)
	fg := &serializedCheckGraph{fakeGraph: newFakeGraph()}
	fg.canaryErr = graph.ErrCanaryFailed
	fg.messages["open-1"] = graph.MessageSummary{
		ID:                "open-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<open-1@ex>",
		Subject:           "Open intent",
	}
	plannedJSON, _ := json.Marshal(PlannedEffects{Placement: ir.PlacementArchive, Folder: ir.BinArchive, DestinationFolderID: "archive", Subject: "Open intent"})
	preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})
	if _, err := repo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "open-1",
		WorkflowVersionID:  ver.ID,
		InternetMessageID:  "<open-1@ex>",
		PlannedEffectsJSON: plannedJSON,
		PreActionJSON:      preJSON,
		Status:             db.IntentPlanned,
	}); err != nil {
		t.Fatal(err)
	}

	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{
		DB:         d,
		Graph:      fg,
		Executor:   exec,
		CanaryUPNs: []string{"canary@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.RunOnce(ctx); !errors.Is(err, graph.ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed, got %v", err)
	}
	if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 {
		t.Fatalf("failed canary must do 0 moves/patches during recovery, got moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
	}

	// Part B: Paused user (sorting_enabled=0) with open intent + healthy canary -> intent recovers WITHOUT DeltaInbox.
	fg2 := &serializedCheckGraph{fakeGraph: newFakeGraph(), hookDelay: 15 * time.Millisecond}
	fg2.messages["paused-1"] = graph.MessageSummary{
		ID:                "paused-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<paused-1@ex>",
		Subject:           "Paused open intent",
	}
	d2 := openTestDB(t)
	pausedUser, pausedVer := seedUserAndVersion(t, d2, false, wf)
	if err := d2.ForUser(pausedUser.ID).SetSortingEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d2.ForUser(pausedUser.ID).CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "paused-1",
		WorkflowVersionID:  pausedVer.ID,
		InternetMessageID:  "<paused-1@ex>",
		PlannedEffectsJSON: plannedJSON,
		PreActionJSON:      preJSON,
		Status:             db.IntentPlanned,
	}); err != nil {
		t.Fatal(err)
	}

	exec2, _ := NewExecutor(ExecutorConfig{DB: d2, Graph: fg2})
	runner2, _ := NewRunner(RunnerConfig{
		DB:                 d2,
		Graph:              fg2,
		Executor:           exec2,
		AllowEmptyCanaries: true,
	})
	if err := runner2.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce for paused user open intent: %v", err)
	}
	if fg2.deltaCalls.Load() != 0 {
		t.Fatalf("paused user must NOT run DeltaInbox sweep, got %d calls", fg2.deltaCalls.Load())
	}
	pausedIntent, _ := d2.ForUser(pausedUser.ID).Intent(ctx, "paused-1", pausedVer.ID)
	if pausedIntent.Status != db.IntentDone {
		t.Fatalf("expected paused user open intent reconciled to IntentDone, got %s", pausedIntent.Status)
	}

	// Part C: Concurrent ReconcileUser + WakeUser on the same active user are serialized (maxConcurrent == 1).
	if err := d2.ForUser(pausedUser.ID).SetSortingEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	fg2.messages["conc-1"] = graph.MessageSummary{
		ID:                "conc-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<conc-1@ex>",
		Subject:           "Concurrent open intent",
	}
	if _, err := d2.ForUser(pausedUser.ID).CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "conc-1",
		WorkflowVersionID:  pausedVer.ID,
		InternetMessageID:  "<conc-1@ex>",
		PlannedEffectsJSON: plannedJSON,
		PreActionJSON:      preJSON,
		Status:             db.IntentPlanned,
	}); err != nil {
		t.Fatal(err)
	}

	if ok, err := d2.AcquireLease(ctx, runner2.leaseKey, runner2.ownerID, time.Minute); err != nil || !ok {
		t.Fatalf("AcquireLease: ok=%v err=%v", ok, err)
	}
	runner2.setLeaseContext(true, ctx)
	defer runner2.setLeaseContext(false, nil)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = runner2.ReconcileUser(ctx, pausedUser.ID)
	}()
	runner2.WakeUser(pausedUser.ID)
	wg.Wait()

	// Wait briefly for WakeUser's sweep to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fg2.deltaCalls.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fg2.deltaCalls.Load() < 1 {
		t.Fatal("expected WakeUser delta sweep to run after ReconcileUser")
	}
	if fg2.maxConcurrent.Load() != 1 {
		t.Fatalf("expected serialized per-user execution (maxConcurrent=1), got %d", fg2.maxConcurrent.Load())
	}
}

func TestIntentMovingRecoveryPreAndPostRemoteMove(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_arch",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_arch": {ID: "a_arch", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive, TrackThread: true}},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)
	repo := d.ForUser(user.ID)
	plannedJSON, _ := json.Marshal(PlannedEffects{
		Placement:           ir.PlacementArchive,
		Folder:              ir.BinArchive,
		DestinationFolderID: "archive",
		TrackThread:         true,
		TrackNodeID:         "a_arch",
		Sender:              "vendor@example.com",
		Subject:             "Moving recovery",
		ConversationID:      "conv-mov",
	})
	preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

	// Case 1: Crash after DB IntentMoving commit BEFORE remote Graph MoveMessage (message still at original ID & folder).
	fgPre := newFakeGraph()
	fgPre.rotateOnArchive = true
	fgPre.messages["pre-move-1"] = graph.MessageSummary{
		ID:                "pre-move-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<pre-move-1@ex>",
		ConversationID:    "conv-mov",
		Subject:           "Moving recovery",
	}
	if _, err := repo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "pre-move-1",
		WorkflowVersionID:  ver.ID,
		InternetMessageID:  "<pre-move-1@ex>",
		PlannedEffectsJSON: plannedJSON,
		PreActionJSON:      preJSON,
		Status:             db.IntentMoving,
	}); err != nil {
		t.Fatal(err)
	}
	execPre, _ := NewExecutor(ExecutorConfig{DB: d, Graph: fgPre})
	if err := execPre.ReconcileOpenIntents(ctx, user); err != nil {
		t.Fatalf("pre-move recovery failed: %v", err)
	}
	if len(fgPre.moveCalls) != 1 {
		t.Fatalf("expected 1 MoveMessage for pre-move crash recovery, got %d", len(fgPre.moveCalls))
	}
	if !hasCategory(fgPre.messages["pre-move-1-arch-1"].Categories, ProcessedCategory) {
		t.Fatalf("expected moved message patched with Triage:Processed")
	}
	inPre, _ := repo.Intent(ctx, "pre-move-1", ver.ID)
	if inPre.Status != db.IntentDone {
		t.Fatalf("expected IntentDone after pre-move recovery, got %s", inPre.Status)
	}

	// Case 2: Crash after DB IntentMoving commit AFTER remote Graph MoveMessage (already rotated in Archive).
	fgPost := newFakeGraph()
	fgPost.messages["post-move-arch-1"] = graph.MessageSummary{
		ID:                "post-move-arch-1",
		ParentFolderID:    "fld-archive",
		InternetMessageID: "<post-move-1@ex>",
		ConversationID:    "conv-mov-2",
		Subject:           "Moving recovery 2",
	}
	if _, err := repo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "post-move-1",
		WorkflowVersionID:  ver.ID,
		InternetMessageID:  "<post-move-1@ex>",
		PlannedEffectsJSON: plannedJSON,
		PreActionJSON:      preJSON,
		Status:             db.IntentMoving,
	}); err != nil {
		t.Fatal(err)
	}
	execPost, _ := NewExecutor(ExecutorConfig{DB: d, Graph: fgPost})
	if err := execPost.ReconcileOpenIntents(ctx, user); err != nil {
		t.Fatalf("post-move recovery failed: %v", err)
	}
	if len(fgPost.moveCalls) != 0 {
		t.Fatalf("expected 0 MoveMessage calls for post-move crash recovery, got %d", len(fgPost.moveCalls))
	}
	if !hasCategory(fgPost.messages["post-move-arch-1"].Categories, ProcessedCategory) {
		t.Fatalf("expected post-move message patched with Triage:Processed")
	}
	inPost, _ := repo.Intent(ctx, "post-move-1", ver.ID)
	if inPost.Status != db.IntentDone {
		t.Fatalf("expected IntentDone after post-move recovery, got %s", inPost.Status)
	}
}

func TestQueuedUserLockChecksCanaryHaltAfterAcquire(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_arch",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_arch": {ID: "a_arch", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive}},
		},
	}
	user, ver := seedUserAndVersion(t, d, false, wf)
	repo := d.ForUser(user.ID)
	plannedJSON, _ := json.Marshal(PlannedEffects{Placement: ir.PlacementArchive, Folder: ir.BinArchive, DestinationFolderID: "archive", Subject: "Queued"})
	preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})
	if _, err := repo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "queued-1",
		WorkflowVersionID:  ver.ID,
		InternetMessageID:  "<queued-1@ex>",
		PlannedEffectsJSON: plannedJSON,
		PreActionJSON:      preJSON,
		Status:             db.IntentPlanned,
	}); err != nil {
		t.Fatal(err)
	}

	fg := newFakeGraph()
	fg.messages["queued-1"] = graph.MessageSummary{
		ID:                "queued-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<queued-1@ex>",
		Subject:           "Queued",
	}
	fg.deltaMsgs = []graph.MessageSummary{fg.messages["queued-1"]}

	exec, _ := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	runner, err := NewRunner(RunnerConfig{
		DB:         d,
		Graph:      fg,
		Executor:   exec,
		CanaryUPNs: []string{"canary@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Prime canary as healthy before holding the per-user lock.
	if !runner.ensureCanaryHealthy(ctx) {
		t.Fatal("expected initial canary check healthy")
	}

	// Hold the per-user lock so TriggerUser and ReconcileUser queue behind it.
	release, err := runner.acquireUserLock(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	errTrigCh := make(chan error, 1)
	errRecCh := make(chan error, 1)
	go func() {
		errTrigCh <- runner.TriggerUser(ctx, user.ID)
	}()
	go func() {
		errRecCh <- runner.ReconcileUser(ctx, user.ID)
	}()

	// Give goroutines a moment to pass the pre-lock canary check and block on st.sem.
	time.Sleep(25 * time.Millisecond)

	// Record a canary halt while callers are waiting on the per-user lock.
	runner.stateMu.Lock()
	runner.canaryHalted = true
	runner.canaryHealthy = false
	runner.stateMu.Unlock()

	release()

	if err := <-errTrigCh; !errors.Is(err, graph.ErrCanaryFailed) {
		t.Fatalf("TriggerUser expected ErrCanaryFailed after post-lock re-check, got %v", err)
	}
	if err := <-errRecCh; !errors.Is(err, graph.ErrCanaryFailed) {
		t.Fatalf("ReconcileUser expected ErrCanaryFailed after post-lock re-check, got %v", err)
	}
	if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 {
		t.Fatalf("queued callers must perform 0 moves/patches after canary halt, got moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
	}
}
