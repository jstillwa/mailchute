package mailrun

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
)

var _ LeaseWorker = (*integration.Dispatcher)(nil)

// fakeGraph is an in-memory thread-safe MailClient for mailrun unit tests.
type fakeGraph struct {
	mu sync.Mutex

	folders      []graph.Folder
	messages     map[string]graph.MessageSummary
	bodies       map[string]string
	uniqueBodies map[string]string
	webLinks     map[string]string
	deltaMsgs    []graph.MessageSummary
	deltaLink    string

	moveCalls        []moveCall
	patchCalls       []patchCall
	createCalls      []string
	bodyCalls        []string
	plainBodyCalls   []string
	messageBodyCalls []messageBodyCall
	webLinkCalls     []string
	deleteCalls      int // must always stay 0

	rotateOnArchive        bool
	ambiguousOnceAfterMove bool
	archiveMoveSeq         int
	canaryErr              error
	deltaErr               error
	walkFoldersErr         error
	patchErr               error
	moveErrFn              func(mailboxID, messageID, destID string) error
	onDelta                func()
	getBodyErr             error
	getWebLinkErr          error
	getMsgErr              map[string]error
	onMove                 func(mailboxID, messageID, destID string)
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

type messageBodyCall struct {
	MailboxID  string
	MessageID  string
	MaxRunes   int
	UniqueOnly bool
}

func truncateFakeRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func newFakeGraph() *fakeGraph {
	return &fakeGraph{
		folders: []graph.Folder{
			{ID: "fld-inbox", DisplayName: "Inbox", Path: "Inbox"},
			{ID: "fld-receipts", DisplayName: "Receipts & Bills", Path: "Receipts & Bills"},
			{ID: "fld-archive", DisplayName: "Archive", Path: "Archive"},
			{ID: "fld-deleted", DisplayName: "Deleted Items", Path: "Deleted Items", IsDeletedItemsRoot: true, IsUnderDeletedItems: true},
		},
		messages:     make(map[string]graph.MessageSummary),
		bodies:       make(map[string]string),
		uniqueBodies: make(map[string]string),
		webLinks:     make(map[string]string),
		getMsgErr:    make(map[string]error),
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
	if f.walkFoldersErr != nil {
		return nil, f.walkFoldersErr
	}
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
	hook := f.onDelta
	f.mu.Unlock()
	if hook != nil {
		hook()
	}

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
	f.plainBodyCalls = append(f.plainBodyCalls, msgID)
	if f.getBodyErr != nil {
		return "", f.getBodyErr
	}
	return truncateFakeRunes(f.bodies[msgID], graph.MaxBodyRunes), nil
}
func (f *fakeGraph) GetMessageBody(_ context.Context, mailboxID, messageID string, maxRunes int, uniqueOnly bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodyCalls = append(f.bodyCalls, messageID)
	f.messageBodyCalls = append(f.messageBodyCalls, messageBodyCall{
		MailboxID:  mailboxID,
		MessageID:  messageID,
		MaxRunes:   maxRunes,
		UniqueOnly: uniqueOnly,
	})
	if f.getBodyErr != nil {
		return "", f.getBodyErr
	}
	text := f.bodies[messageID]
	if uniqueOnly {
		if u, ok := f.uniqueBodies[messageID]; ok {
			text = u
		}
	}
	if maxRunes > 0 {
		return truncateFakeRunes(text, maxRunes), nil
	}
	return text, nil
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
func (f *fakeGraph) GetWebLink(_ context.Context, _ string, msgID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.webLinkCalls = append(f.webLinkCalls, msgID)
	if f.getWebLinkErr != nil {
		return "", f.getWebLinkErr
	}
	if _, ok := f.messages[msgID]; !ok {
		return "", &graph.GraphError{Method: http.MethodGet, Status: 404, Code: "ErrorItemNotFound"}
	}
	if wl, ok := f.webLinks[msgID]; ok {
		return wl, nil
	}
	return "https://outlook.office.com/mail/id/" + msgID, nil
}
func (f *fakeGraph) MoveMessage(_ context.Context, mailboxID, messageID, destinationFolderID string) (graph.MoveResult, error) {
	f.mu.Lock()
	hook := f.onMove
	f.mu.Unlock()
	if hook != nil {
		hook(mailboxID, messageID, destinationFolderID)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveCalls = append(f.moveCalls, moveCall{MailboxID: mailboxID, MessageID: messageID, DestID: destinationFolderID})
	if f.moveErrFn != nil {
		if mErr := f.moveErrFn(mailboxID, messageID, destinationFolderID); mErr != nil {
			return graph.MoveResult{}, mErr
		}
	}
	msg, ok := f.messages[messageID]
	if !ok {
		return graph.MoveResult{}, &graph.GraphError{Method: http.MethodPost, Status: 404, Code: "ErrorItemNotFound"}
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
		return graph.MoveResult{}, graph.ErrAmbiguousOutcome
	}
	wl, hasWL := f.webLinks[newID]
	if !hasWL {
		wl, hasWL = f.webLinks[messageID]
	}
	if !hasWL {
		wl = "https://outlook.office.com/mail/id/" + newID
	}
	return graph.MoveResult{ID: newID, WebLink: wl}, nil
}
func (f *fakeGraph) PatchMessage(_ context.Context, mailboxID, messageID string, patch graph.MessagePatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patchCalls = append(f.patchCalls, patchCall{MailboxID: mailboxID, MessageID: messageID, Patch: patch})
	if f.patchErr != nil {
		return f.patchErr
	}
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

func openTestDBWithPath(t *testing.T) (*db.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := db.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, path
}

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, _ := openTestDBWithPath(t)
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

	// Test single-flight dirty-flag coalescer: block first sweep inside DeltaInbox
	// while overlapping callers arrive so we assert at least one sweep ran,
	// follow-up coalesced cleanly, and sweeps serialized strictly (maxConcurrent == 1).
	fg.canaryErr = nil
	fg.deltaMsgs = nil
	var activeSweeps atomic.Int32
	var maxConcurrentSweeps atomic.Int32
	var actualSweeps atomic.Int32
	firstSweepStarted := make(chan struct{})
	releaseFirstSweep := make(chan struct{})
	var firstOnce sync.Once
	fg.onDelta = func() {
		cur := activeSweeps.Add(1)
		for {
			prev := maxConcurrentSweeps.Load()
			if cur <= prev || maxConcurrentSweeps.CompareAndSwap(prev, cur) {
				break
			}
		}
		n := actualSweeps.Add(1)
		if n == 1 {
			firstOnce.Do(func() { close(firstSweepStarted) })
			<-releaseFirstSweep
		}
		activeSweeps.Add(-1)
	}
	defer func() { fg.onDelta = nil }()

	r3, err := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		OwnerID:            "runner-3",
		AllowEmptyCanaries: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- r3.TriggerUser(context.Background(), user.ID)
	}()
	<-firstSweepStarted

	var swg sync.WaitGroup
	coalescedErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		swg.Add(1)
		go func() {
			defer swg.Done()
			coalescedErrs <- r3.TriggerUser(context.Background(), user.ID)
		}()
	}
	swg.Wait()
	close(coalescedErrs)
	for cErr := range coalescedErrs {
		if cErr != nil {
			t.Fatalf("coalesced TriggerUser failed: %v", cErr)
		}
	}

	close(releaseFirstSweep)
	if fErr := <-firstDone; fErr != nil {
		t.Fatalf("primary TriggerUser failed: %v", fErr)
	}
	if got := actualSweeps.Load(); got != 2 {
		t.Fatalf("expected exactly 2 serialized sweeps (initial + coalesced dirty pass), got %d", got)
	}
	if got := maxConcurrentSweeps.Load(); got != 1 {
		t.Fatalf("expected strict per-user serialization (maxConcurrentSweeps=1), got %d", got)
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

func (g *serializedCheckGraph) MoveMessage(ctx context.Context, mailboxID, messageID, destinationFolderID string) (graph.MoveResult, error) {
	g.trackEnter()
	defer g.trackExit()
	return g.fakeGraph.MoveMessage(ctx, mailboxID, messageID, destinationFolderID)
}

func (g *serializedCheckGraph) GetWebLink(ctx context.Context, mailboxID, messageID string) (string, error) {
	g.trackEnter()
	defer g.trackExit()
	return g.fakeGraph.GetWebLink(ctx, mailboxID, messageID)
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

func newTestKeystore(t *testing.T) *integration.Keystore {
	t.Helper()
	key := []byte("0123456789abcdef0123456789abcdef")
	ks, err := integration.NewKeystore(key)
	if err != nil {
		t.Fatalf("NewKeystore: %v", err)
	}
	return ks
}

func seedUserWithConnections(
	t *testing.T,
	d *db.DB,
	dryRun bool,
	connInputs []db.CreateConnectionInput,
	buildWF func(connIDs []string) *ir.Workflow,
) (db.User, db.WorkflowVersion, []db.IntegrationConnection) {
	t.Helper()
	ctx := context.Background()
	seq := testUserSeq.Add(1)
	suffix := fmt.Sprintf("%s-%d-%d", t.Name(), seq, time.Now().UnixNano())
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

	conns := make([]db.IntegrationConnection, 0, len(connInputs))
	connIDs := make([]string, 0, len(connInputs))
	for _, ci := range connInputs {
		c, cErr := repo.CreateConnection(ctx, ci)
		if cErr != nil {
			t.Fatalf("CreateConnection: %v", cErr)
		}
		conns = append(conns, c)
		connIDs = append(connIDs, c.ID)
	}

	wf := buildWF(connIDs)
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
	return u, ver, conns
}

func listAllUserDeliveries(t *testing.T, d *db.DB, userID string) []db.IntegrationDelivery {
	t.Helper()
	ctx := context.Background()
	repo := d.ForUser(userID)
	decs, err := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 1000})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	ids := make([]int64, 0, len(decs))
	for _, dc := range decs {
		ids = append(ids, dc.ID)
	}
	byDec, err := repo.ListDeliveriesForDecisions(ctx, ids)
	if err != nil {
		t.Fatalf("ListDeliveriesForDecisions: %v", err)
	}
	var all []db.IntegrationDelivery
	for _, dc := range decs {
		all = append(all, byDec[dc.ID]...)
	}
	return all
}

func decryptDeliveryPayload(t *testing.T, ks *integration.Keystore, dl db.IntegrationDelivery) integration.DeliveryPayload {
	t.Helper()
	pt, err := ks.Decrypt(dl.PayloadCiphertext, integration.DeliveryAAD(dl.UserID, dl.ID))
	if err != nil {
		t.Fatalf("Decrypt delivery %s: %v", dl.ID, err)
	}
	var payload integration.DeliveryPayload
	if err := json.Unmarshal(pt, &payload); err != nil {
		t.Fatalf("Unmarshal DeliveryPayload %s: %v", dl.ID, err)
	}
	return payload
}

func openReadOnlySQL(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ro, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=query_only(ON)")
	if err != nil {
		t.Fatalf("sql.Open readonly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	return ro
}

func countRawDeliveries(t *testing.T, ro *sql.DB, userID, msgID string) int {
	t.Helper()
	var n int
	if err := ro.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM integration_deliveries WHERE user_id = ? AND immutable_msg_id = ?`,
		userID, msgID,
	).Scan(&n); err != nil {
		t.Fatalf("countRawDeliveries: %v", err)
	}
	return n
}

func queryLeaseOwner(t *testing.T, ro *sql.DB, leaseKey string) (string, bool) {
	t.Helper()
	var owner string
	err := ro.QueryRowContext(context.Background(),
		`SELECT owner_id FROM runner_leases WHERE lease_key = ?`, leaseKey,
	).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatalf("queryLeaseOwner: %v", err)
	}
	return owner, true
}

func TestIntegrationMoveReusesWebLinkZeroBodyAndScrubsIntent(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{Provider: "webhook", Name: "Ops Hook", ConfigJSON: []byte(`{"origin":"https://hooks.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("enc")},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Move and notify",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b_move", Label: "File", NextID: "n_move"},
						{ID: "b_int", Label: "Webhook", NextID: "n_int"},
					}},
				},
				"n_move": {
					ID: "n_move", Type: ir.TypeAction, Title: "Move to Receipts",
					Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills", Category: "Paid", MarkRead: true},
				},
				"n_int": {
					ID: "n_int", Type: ir.TypeIntegration, Title: "Notify Ops",
					Integration: &ir.Integration{
						ConnectionID:    connIDs[0],
						TitleTemplate:   "Receipt: {{subject}}",
						MessageTemplate: "From {{from}} in {{folder}} ({{web_link}})",
						IncludeBody:     false,
						Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
					},
				},
			},
		}
	})

	const canaryBody = "CANARY_SECRET_BODY_MUST_NEVER_HIT_INTENT_OR_TRACE_9911"
	const moveWebLink = "https://outlook.office.com/mail/id/msg-int-move-1-moved"

	fg := newFakeGraph()
	fg.bodies["msg-int-move-1"] = canaryBody
	fg.webLinks["msg-int-move-1"] = moveWebLink

	var sawMovingIntent atomic.Bool
	var movingPlannedRaw string
	fg.onMove = func(_, msgID, _ string) {
		in, err := d.ForUser(user.ID).Intent(ctx, msgID, ver.ID)
		if err != nil {
			t.Errorf("read IntentMoving inside onMove: %v", err)
			return
		}
		if in.Status != db.IntentMoving {
			t.Errorf("expected IntentMoving during MoveMessage, got %s", in.Status)
		}
		movingPlannedRaw = string(in.PlannedEffectsJSON)
		sawMovingIntent.Store(true)
	}

	var enqueuedCallbacks atomic.Int32
	exec, err := NewExecutor(ExecutorConfig{
		DB:                   d,
		Graph:                fg,
		Keystore:             ks,
		AllowsBody:           func(string) bool { return true }, // allowed globally, but node has IncludeBody=false
		OnDeliveriesEnqueued: func() { enqueuedCallbacks.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                "msg-int-move-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<int-move-1@example.com>",
		ConversationID:    "conv-int-move-1",
		Subject:           "Invoice #404",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Name: "Vendor Billing", Address: "billing@vendor.example"}},
		BodyPreview:       "Preview summary line",
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	// Verify MoveMessage ran, reused WebLink with ZERO GetWebLink and ZERO GetBodyPlainText calls.
	if len(fg.moveCalls) != 1 {
		t.Fatalf("expected 1 MoveMessage call, got %d", len(fg.moveCalls))
	}
	if len(fg.webLinkCalls) != 0 {
		t.Fatalf("expected 0 GetWebLink calls when MoveResult.WebLink is populated, got %v", fg.webLinkCalls)
	}
	if len(fg.bodyCalls) != 0 {
		t.Fatalf("expected 0 GetBodyPlainText calls for IncludeBody=false, got %v", fg.bodyCalls)
	}
	if enqueuedCallbacks.Load() != 1 {
		t.Fatalf("expected OnDeliveriesEnqueued fired once, got %d", enqueuedCallbacks.Load())
	}

	// Verify IntentMoving planned_effects_json had PlannedIntegration metadata and zero canary body.
	if !sawMovingIntent.Load() {
		t.Fatal("onMove hook did not observe IntentMoving")
	}
	if strings.Contains(movingPlannedRaw, canaryBody) {
		t.Fatal("execution_intents.planned_effects_json leaked email body during IntentMoving")
	}
	var movingPE PlannedEffects
	if err := json.Unmarshal([]byte(movingPlannedRaw), &movingPE); err != nil {
		t.Fatalf("unmarshal moving PlannedEffects: %v", err)
	}
	if len(movingPE.Integrations) != 1 || movingPE.Integrations[0].NodeID != "n_int" || movingPE.Integrations[0].ConnectionID != conns[0].ID {
		t.Fatalf("unexpected PlannedEffects.Integrations at IntentMoving: %+v", movingPE.Integrations)
	}

	// Verify IntentDone scrubbed planned_effects_json to '{}' and recorded AppliedEffects.WebLink.
	repo := d.ForUser(user.ID)
	doneIntent, err := repo.Intent(ctx, msg.ID, ver.ID)
	if err != nil || doneIntent.Status != db.IntentDone {
		t.Fatalf("expected IntentDone, got %+v err=%v", doneIntent, err)
	}
	if string(doneIntent.PlannedEffectsJSON) != "{}" {
		t.Fatalf("expected planned_effects_json scrubbed to '{}', got %q", string(doneIntent.PlannedEffectsJSON))
	}
	var ae AppliedEffects
	if err := json.Unmarshal(doneIntent.AppliedEffectsJSON, &ae); err != nil {
		t.Fatalf("unmarshal AppliedEffects: %v", err)
	}
	if !ae.Moved || ae.WebLink != moveWebLink {
		t.Fatalf("unexpected AppliedEffects: %+v", ae)
	}

	// Verify atomic Decision + encrypted IntegrationDelivery.
	decs, err := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	if err != nil || len(decs) != 1 {
		t.Fatalf("expected 1 live decision, got %+v err=%v", decs, err)
	}
	if decs[0].DryRun || decs[0].DestinationFolder != "Receipts & Bills" {
		t.Fatalf("unexpected decision: %+v", decs[0])
	}
	if strings.Contains(string(decs[0].TraceJSON), canaryBody) {
		t.Fatal("decisions.trace_json leaked email body")
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 1 {
		t.Fatalf("expected 1 integration delivery, got %d", len(dels))
	}
	dl := dels[0]
	if dl.Status != db.DeliveryPending || dl.NodeID != "n_int" || dl.ConnectionID != conns[0].ID || dl.DecisionID != decs[0].ID {
		t.Fatalf("unexpected delivery metadata: %+v", dl)
	}
	payload := decryptDeliveryPayload(t, ks, dl)
	if payload.Email.WebLink != moveWebLink {
		t.Fatalf("payload.Email.WebLink = %q, want %q", payload.Email.WebLink, moveWebLink)
	}
	if payload.Email.Body != "" {
		t.Fatalf("expected empty payload.Email.Body when IncludeBody=false, got %q", payload.Email.Body)
	}
	if payload.Email.From != "billing@vendor.example" || payload.Email.FromName != "Vendor Billing" || payload.Email.Subject != "Invoice #404" || payload.Email.BodyPreview != "Preview summary line" {
		t.Fatalf("unexpected payload.Email metadata: %+v", payload.Email)
	}
	if payload.Email.Folder != "Receipts & Bills" || payload.Email.DeliveryID != dl.ID || payload.Email.ImmutableMsgID != msg.ID || payload.Email.MatchedPath == "" {
		t.Fatalf("unexpected payload.Email routing fields: %+v", payload.Email)
	}
	if payload.Node.NodeID != "n_int" || payload.Node.TitleTemplate != "Receipt: {{subject}}" || payload.Node.IncludeBody || payload.Node.Params["project_key"] != "OPS" {
		t.Fatalf("unexpected payload.Node: %+v", payload.Node)
	}
}

func TestIntegrationKeepInboxLazyGetWebLinkOnce(t *testing.T) {
	t.Parallel()

	t.Run("keep_inbox_with_two_integrations_calls_get_weblink_once", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "slack", Name: "Slack 1", ConfigJSON: []byte(`{"origin":"https://hooks.slack.com"}`), SecretsCiphertext: []byte("enc1")},
			{Provider: "teams", Name: "Teams 1", ConfigJSON: []byte(`{"origin":"https://org.environment.api.powerplatform.com"}`), SecretsCiphertext: []byte("enc2")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Keep and fan out",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Keep", NextID: "n_keep"},
							{ID: "b2", Label: "Slack", NextID: "n_int_1"},
							{ID: "b3", Label: "Teams", NextID: "n_int_2"},
						}},
					},
					"n_keep": {
						ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
						Action: &ir.Action{Placement: ir.PlacementKeepInbox, Category: "Alert"},
					},
					"n_int_1": {
						ID: "n_int_1", Type: ir.TypeIntegration, Title: "Slack Alert",
						Integration: &ir.Integration{ConnectionID: connIDs[0], IncludeBody: false, MessageTemplate: "{{subject}}"},
					},
					"n_int_2": {
						ID: "n_int_2", Type: ir.TypeIntegration, Title: "Teams Alert",
						Integration: &ir.Integration{ConnectionID: connIDs[1], IncludeBody: false, MessageTemplate: "{{subject}}"},
					},
				},
			}
		})

		const expectedLink = "https://outlook.office.com/mail/id/msg-keep-1"
		fg := newFakeGraph()
		fg.webLinks["msg-keep-1"] = expectedLink
		fg.bodies["msg-keep-1"] = "DO_NOT_FETCH_BODY"

		var enqueued atomic.Int32
		exec, err := NewExecutor(ExecutorConfig{
			DB:                   d,
			Graph:                fg,
			Keystore:             ks,
			AllowsBody:           func(string) bool { return true },
			OnDeliveriesEnqueued: func() { enqueued.Add(1) },
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := graph.MessageSummary{
			ID:                "msg-keep-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<keep-1@example.com>",
			Subject:           "Urgent ping",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "boss@example.com"}},
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if len(fg.moveCalls) != 0 {
			t.Fatalf("expected 0 MoveMessage calls, got %d", len(fg.moveCalls))
		}
		if len(fg.webLinkCalls) != 1 || fg.webLinkCalls[0] != "msg-keep-1" {
			t.Fatalf("expected exactly 1 lazy GetWebLink call for msg-keep-1, got %v", fg.webLinkCalls)
		}
		if len(fg.bodyCalls) != 0 {
			t.Fatalf("expected 0 GetBodyPlainText calls, got %v", fg.bodyCalls)
		}
		if enqueued.Load() != 1 {
			t.Fatalf("expected OnDeliveriesEnqueued called once, got %d", enqueued.Load())
		}

		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 2 {
			t.Fatalf("expected 2 deliveries, got %d", len(dels))
		}
		for _, dl := range dels {
			p := decryptDeliveryPayload(t, ks, dl)
			if p.Email.WebLink != expectedLink || p.Email.Body != "" {
				t.Fatalf("delivery %s unexpected payload: weblink=%q body=%q", dl.NodeID, p.Email.WebLink, p.Email.Body)
			}
		}
	})

	t.Run("keep_inbox_without_integrations_skips_get_weblink", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_keep",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_keep": {ID: "n_keep", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
			},
		}
		user, ver := seedUserAndVersion(t, d, false, wf)
		fg := newFakeGraph()
		var enqueued atomic.Int32
		exec, err := NewExecutor(ExecutorConfig{
			DB:                   d,
			Graph:                fg,
			Keystore:             ks,
			OnDeliveriesEnqueued: func() { enqueued.Add(1) },
		})
		if err != nil {
			t.Fatal(err)
		}
		msg := graph.MessageSummary{
			ID:                "msg-no-int",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<no-int@example.com>",
			Subject:           "Plain",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg
		if err := exec.ProcessMessage(context.Background(), user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if len(fg.webLinkCalls) != 0 || len(fg.bodyCalls) != 0 || enqueued.Load() != 0 {
			t.Fatalf("expected 0 webLink/body calls and 0 enqueue callbacks, got wl=%v body=%v enq=%d", fg.webLinkCalls, fg.bodyCalls, enqueued.Load())
		}
	})
}

func TestIntegrationBodyFetchGateAndSingleFetch(t *testing.T) {
	t.Parallel()

	t.Run("allow_body_true_fetches_once_and_keeps_intent_and_trace_body_free", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "Hook A", ConfigJSON: []byte(`{"origin":"https://a.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("a")},
			{Provider: "webhook", Name: "Hook B", ConfigJSON: []byte(`{"origin":"https://b.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("b")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + 2 body integrations",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Move", NextID: "n_move"},
							{ID: "b2", Label: "Int 1", NextID: "n_int_1"},
							{ID: "b3", Label: "Int 2", NextID: "n_int_2"},
						}},
					},
					"n_move": {
						ID: "n_move", Type: ir.TypeAction, Title: "Move",
						Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"},
					},
					"n_int_1": {
						ID: "n_int_1", Type: ir.TypeIntegration, Title: "Hook A",
						Integration: &ir.Integration{ConnectionID: connIDs[0], IncludeBody: true, MessageTemplate: "{{body}}"},
					},
					"n_int_2": {
						ID: "n_int_2", Type: ir.TypeIntegration, Title: "Hook B",
						Integration: &ir.Integration{ConnectionID: connIDs[1], IncludeBody: true, MessageTemplate: "Copy: {{body}}"},
					},
				},
			}
		})

		const canaryBody = "CANARY_FULL_EMAIL_BODY_SECRET_4242"
		fg := newFakeGraph()
		fg.bodies["msg-body-1"] = canaryBody
		var movingPlanned string
		fg.onMove = func(_, msgID, _ string) {
			if in, err := d.ForUser(user.ID).Intent(ctx, msgID, ver.ID); err == nil {
				movingPlanned = string(in.PlannedEffectsJSON)
			}
		}

		exec, err := NewExecutor(ExecutorConfig{
			DB:         d,
			Graph:      fg,
			Keystore:   ks,
			AllowsBody: func(string) bool { return true },
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := graph.MessageSummary{
			ID:                "msg-body-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<body-1@example.com>",
			Subject:           "Detailed invoice",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if len(fg.bodyCalls) != 1 {
			t.Fatalf("expected GetBodyPlainText called exactly ONCE across 2 IncludeBody nodes, got %d (%v)", len(fg.bodyCalls), fg.bodyCalls)
		}
		if len(fg.webLinkCalls) != 0 {
			t.Fatalf("expected 0 GetWebLink calls on moved message, got %v", fg.webLinkCalls)
		}
		if strings.Contains(movingPlanned, canaryBody) {
			t.Fatal("execution_intents.planned_effects_json leaked email body at IntentMoving")
		}

		repo := d.ForUser(user.ID)
		inDone, err := repo.Intent(ctx, msg.ID, ver.ID)
		if err != nil || inDone.Status != db.IntentDone || string(inDone.PlannedEffectsJSON) != "{}" {
			t.Fatalf("expected scrubbed IntentDone, got %+v err=%v", inDone, err)
		}
		decs, err := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
		if err != nil || len(decs) != 1 {
			t.Fatalf("expected 1 decision, got %+v err=%v", decs, err)
		}
		if strings.Contains(string(decs[0].TraceJSON), canaryBody) {
			t.Fatal("decisions.trace_json leaked email body")
		}

		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 2 {
			t.Fatalf("expected 2 deliveries, got %d", len(dels))
		}
		for _, dl := range dels {
			if strings.Contains(string(dl.PayloadCiphertext), canaryBody) {
				t.Fatalf("delivery %s stored plaintext body in payload_ciphertext", dl.NodeID)
			}
			p := decryptDeliveryPayload(t, ks, dl)
			if !p.AllowBody || !p.Node.IncludeBody || p.Email.Body != canaryBody {
				t.Fatalf("delivery %s decrypted unexpected body/flags: allow=%v inc=%v body=%q", dl.NodeID, p.AllowBody, p.Node.IncludeBody, p.Email.Body)
			}
		}
	})

	t.Run("allow_body_false_never_fetches_body_and_redacts_payload", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "Hook NoBody", ConfigJSON: []byte(`{"origin":"https://nb.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("nb")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + gated body",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Move", NextID: "n_move"},
							{ID: "b2", Label: "Int", NextID: "n_int"},
						}},
					},
					"n_move": {
						ID: "n_move", Type: ir.TypeAction, Title: "Move",
						Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"},
					},
					"n_int": {
						ID: "n_int", Type: ir.TypeIntegration, Title: "Hook",
						Integration: &ir.Integration{ConnectionID: connIDs[0], IncludeBody: true, MessageTemplate: "{{body}}"},
					},
				},
			}
		})

		fg := newFakeGraph()
		fg.bodies["msg-body-2"] = "CANARY_FORBIDDEN_BODY_8888"

		exec, err := NewExecutor(ExecutorConfig{
			DB:         d,
			Graph:      fg,
			Keystore:   ks,
			AllowsBody: nil,
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := graph.MessageSummary{
			ID:                "msg-body-2",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<body-2@example.com>",
			Subject:           "Gated",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if len(fg.bodyCalls) != 0 {
			t.Fatalf("expected 0 GetBodyPlainText calls when IntegrationAllowBody=false, got %v", fg.bodyCalls)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 {
			t.Fatalf("expected 1 delivery, got %d", len(dels))
		}
		p := decryptDeliveryPayload(t, ks, dels[0])
		if p.AllowBody || p.Email.Body != "" {
			t.Fatalf("expected AllowBody=false and empty Email.Body, got allow=%v body=%q", p.AllowBody, p.Email.Body)
		}
	})

	t.Run("mixed_include_body_populates_only_opted_in_node", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "WithBody", ConfigJSON: []byte(`{"origin":"https://wb.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("1")},
			{Provider: "webhook", Name: "NoBody", ConfigJSON: []byte(`{"origin":"https://nb2.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("2")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Mixed body",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Keep", NextID: "n_keep"},
							{ID: "b2", Label: "WithBody", NextID: "n_wb"},
							{ID: "b3", Label: "NoBody", NextID: "n_nb"},
						}},
					},
					"n_keep": {ID: "n_keep", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
					"n_wb":   {ID: "n_wb", Type: ir.TypeIntegration, Title: "WB", Integration: &ir.Integration{ConnectionID: connIDs[0], IncludeBody: true}},
					"n_nb":   {ID: "n_nb", Type: ir.TypeIntegration, Title: "NB", Integration: &ir.Integration{ConnectionID: connIDs[1], IncludeBody: false}},
				},
			}
		})

		const canaryBody = "MIXED_NODE_CANARY_BODY"
		fg := newFakeGraph()
		fg.bodies["msg-mixed"] = canaryBody
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks, AllowsBody: func(string) bool { return true }})
		if err != nil {
			t.Fatal(err)
		}
		msg := graph.MessageSummary{
			ID:                "msg-mixed",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<mixed@example.com>",
			Subject:           "Mixed",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg
		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if len(fg.bodyCalls) != 1 {
			t.Fatalf("expected 1 GetBodyPlainText call, got %d", len(fg.bodyCalls))
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 2 {
			t.Fatalf("expected 2 deliveries, got %d", len(dels))
		}
		for _, dl := range dels {
			p := decryptDeliveryPayload(t, ks, dl)
			switch dl.NodeID {
			case "n_wb":
				if p.Email.Body != canaryBody {
					t.Fatalf("n_wb expected body %q, got %q", canaryBody, p.Email.Body)
				}
			case "n_nb":
				if p.Email.Body != "" {
					t.Fatalf("n_nb expected empty body when IncludeBody=false, got %q", p.Email.Body)
				}
			default:
				t.Fatalf("unexpected delivery node %q", dl.NodeID)
			}
		}
	})
}

func TestIntegrationShadowModeZeroDeliveriesAndZeroGraphCalls(t *testing.T) {
	t.Parallel()

	d, dbPath := openTestDBWithPath(t)
	ro := openReadOnlySQL(t, dbPath)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, true, []db.CreateConnectionInput{
		{Provider: "slack", Name: "Shadow Slack", ConfigJSON: []byte(`{"origin":"https://hooks.slack.com"}`), SecretsCiphertext: []byte("enc")},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Move + Slack",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Move", NextID: "n_move"},
						{ID: "b2", Label: "Slack", NextID: "n_int"},
					}},
				},
				"n_move": {ID: "n_move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"}},
				"n_int":  {ID: "n_int", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: connIDs[0], IncludeBody: true}},
			},
		}
	})

	fg := newFakeGraph()
	fg.bodies["msg-shadow-int"] = "SHADOW_BODY_NO_FETCH"
	var enqueued atomic.Int32
	exec, err := NewExecutor(ExecutorConfig{
		DB:                   d,
		Graph:                fg,
		Keystore:             ks,
		AllowsBody:           func(string) bool { return true },
		OnDeliveriesEnqueued: func() { enqueued.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                "msg-shadow-int",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<shadow-int@example.com>",
		Subject:           "Shadow test",
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage shadow: %v", err)
	}

	if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 || len(fg.webLinkCalls) != 0 || len(fg.bodyCalls) != 0 {
		t.Fatalf("shadow mode must not touch Graph: moves=%d patches=%d weblinks=%d bodies=%d",
			len(fg.moveCalls), len(fg.patchCalls), len(fg.webLinkCalls), len(fg.bodyCalls))
	}
	if enqueued.Load() != 0 {
		t.Fatalf("shadow mode must not fire OnDeliveriesEnqueued, got %d", enqueued.Load())
	}
	if rawCount := countRawDeliveries(t, ro, user.ID, msg.ID); rawCount != 0 {
		t.Fatalf("shadow mode must enqueue 0 deliveries, got %d", rawCount)
	}

	decs, err := d.ForUser(user.ID).ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	if err != nil || len(decs) != 1 || !decs[0].DryRun {
		t.Fatalf("expected 1 dry-run decision, got %+v err=%v", decs, err)
	}
	var trace engine.Result
	if err := json.Unmarshal(decs[0].TraceJSON, &trace); err != nil {
		t.Fatalf("unmarshal dry-run TraceJSON: %v", err)
	}
	if len(trace.Effects.Integrations) != 1 || trace.Effects.Integrations[0].NodeID != "n_int" {
		t.Fatalf("expected dry-run trace to record planned integration step, got %+v", trace.Effects.Integrations)
	}
}

func TestIntegrationCrashReconciliationExactlyOneDelivery(t *testing.T) {
	t.Parallel()

	t.Run("crash_after_intent_moving_post_remote_move", func(t *testing.T) {
		d, dbPath := openTestDBWithPath(t)
		ro := openReadOnlySQL(t, dbPath)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "Crash Hook", ConfigJSON: []byte(`{"origin":"https://crash.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("enc")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Archive + Hook",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Archive", NextID: "n_arch"},
							{ID: "b2", Label: "Hook", NextID: "n_int"},
						}},
					},
					"n_arch": {ID: "n_arch", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive}},
					"n_int":  {ID: "n_int", Type: ir.TypeIntegration, Title: "Hook", Integration: &ir.Integration{ConnectionID: connIDs[0], MessageTemplate: "{{subject}}"}},
				},
			}
		})

		const rotatedLink = "https://outlook.office.com/mail/id/rec-arch-1"
		fg := newFakeGraph()
		fg.messages["rec-arch-1"] = graph.MessageSummary{
			ID:                "rec-arch-1",
			ParentFolderID:    "fld-archive",
			InternetMessageID: "<crash-int-mov@example.com>",
			ConversationID:    "conv-crash-mov",
			Subject:           "Crash after move",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Name: "Sender", Address: "sender@example.com"}},
			BodyPreview:       "Preview",
		}
		fg.webLinks["rec-arch-1"] = rotatedLink

		plannedJSON, _ := json.Marshal(PlannedEffects{
			Placement:           ir.PlacementArchive,
			Folder:              ir.BinArchive,
			DestinationFolderID: "archive",
			Sender:              "sender@example.com",
			Subject:             "Crash after move",
			ConversationID:      "conv-crash-mov",
			Source:              "delta",
			Integrations: []engine.PlannedIntegration{
				{
					NodeID:          "n_int",
					Title:           "Hook",
					ConnectionID:    conns[0].ID,
					MessageTemplate: "{{subject}}",
					MatchedPath:     "n_and:b2 > n_int",
				},
			},
		})
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

		repo := d.ForUser(user.ID)
		if _, err := repo.CreateIntent(ctx, db.Intent{
			ImmutableMsgID:     "orig-mov-1",
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  "<crash-int-mov@example.com>",
			ReceivedAt:         time.Now().UTC(),
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: []byte("{}"),
			PreActionJSON:      preJSON,
			Status:             db.IntentMoving,
		}); err != nil {
			t.Fatal(err)
		}

		var enqueued atomic.Int32
		exec, err := NewExecutor(ExecutorConfig{
			DB:                   d,
			Graph:                fg,
			Keystore:             ks,
			OnDeliveriesEnqueued: func() { enqueued.Add(1) },
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents #1: %v", err)
		}
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents #2: %v", err)
		}

		in, err := repo.Intent(ctx, "orig-mov-1", ver.ID)
		if err != nil || in.Status != db.IntentDone {
			t.Fatalf("expected IntentDone, got %+v err=%v", in, err)
		}
		if !hasCategory(fg.messages["rec-arch-1"].Categories, ProcessedCategory) {
			t.Fatalf("expected rotated message patched with Triage:Processed")
		}
		if rawCount := countRawDeliveries(t, ro, user.ID, "orig-mov-1"); rawCount != 1 {
			t.Fatalf("expected exactly 1 delivery row after IntentMoving crash recovery, got %d", rawCount)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 || dels[0].Status != db.DeliveryPending {
			t.Fatalf("unexpected deliveries: %+v", dels)
		}
		p := decryptDeliveryPayload(t, ks, dels[0])
		if p.Email.WebLink != rotatedLink {
			t.Fatalf("expected recovered delivery WebLink %q, got %q", rotatedLink, p.Email.WebLink)
		}
		if enqueued.Load() != 1 {
			t.Fatalf("expected OnDeliveriesEnqueued fired once, got %d", enqueued.Load())
		}
	})

	t.Run("crash_after_intent_moving_pre_remote_move", func(t *testing.T) {
		d, dbPath := openTestDBWithPath(t)
		ro := openReadOnlySQL(t, dbPath)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "PreMove Hook", ConfigJSON: []byte(`{"origin":"https://pre.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("enc")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + Hook",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Move", NextID: "n_move"},
							{ID: "b2", Label: "Hook", NextID: "n_int"},
						}},
					},
					"n_move": {ID: "n_move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"}},
					"n_int":  {ID: "n_int", Type: ir.TypeIntegration, Title: "Hook", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
				},
			}
		})

		const moveLink = "https://outlook.office.com/mail/id/pre-mov-int-1-moved"
		fg := newFakeGraph()
		fg.messages["pre-mov-int-1"] = graph.MessageSummary{
			ID:                "pre-mov-int-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<pre-mov-int-1@example.com>",
			Subject:           "Pre-move crash",
		}
		fg.webLinks["pre-mov-int-1"] = moveLink

		plannedJSON, _ := json.Marshal(PlannedEffects{
			Placement:           ir.PlacementMoveFolder,
			Folder:              "Receipts & Bills",
			DestinationFolderID: "fld-receipts",
			Sender:              "sender@example.com",
			Subject:             "Pre-move crash",
			Integrations: []engine.PlannedIntegration{
				{NodeID: "n_int", Title: "Hook", ConnectionID: conns[0].ID},
			},
		})
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

		repo := d.ForUser(user.ID)
		if _, err := repo.CreateIntent(ctx, db.Intent{
			ImmutableMsgID:     "pre-mov-int-1",
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  "<pre-mov-int-1@example.com>",
			ReceivedAt:         time.Now().UTC(),
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: []byte("{}"),
			PreActionJSON:      preJSON,
			Status:             db.IntentMoving,
		}); err != nil {
			t.Fatal(err)
		}

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents: %v", err)
		}
		if len(fg.moveCalls) != 1 || len(fg.webLinkCalls) != 0 {
			t.Fatalf("expected 1 move and 0 GetWebLink calls, got moves=%d weblinks=%d", len(fg.moveCalls), len(fg.webLinkCalls))
		}
		if rawCount := countRawDeliveries(t, ro, user.ID, "pre-mov-int-1"); rawCount != 1 {
			t.Fatalf("expected exactly 1 delivery row, got %d", rawCount)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if p := decryptDeliveryPayload(t, ks, dels[0]); p.Email.WebLink != moveLink {
			t.Fatalf("expected MoveResult WebLink %q, got %q", moveLink, p.Email.WebLink)
		}
	})

	t.Run("crash_after_intent_patching", func(t *testing.T) {
		d, dbPath := openTestDBWithPath(t)
		ro := openReadOnlySQL(t, dbPath)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "slack", Name: "Patch Hook", ConfigJSON: []byte(`{"origin":"https://hooks.slack.com"}`), SecretsCiphertext: []byte("enc")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + Slack",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Move", NextID: "n_move"},
							{ID: "b2", Label: "Slack", NextID: "n_int"},
						}},
					},
					"n_move": {ID: "n_move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"}},
					"n_int":  {ID: "n_int", Type: ir.TypeIntegration, Title: "Slack", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
				},
			}
		})

		const savedLink = "https://outlook.office.com/mail/id/patch-crash-1"
		fg := newFakeGraph()
		fg.messages["patch-crash-1"] = graph.MessageSummary{
			ID:                "patch-crash-1",
			ParentFolderID:    "fld-receipts",
			InternetMessageID: "<patch-crash-1@example.com>",
			Subject:           "Crash during patching",
		}

		plannedJSON, _ := json.Marshal(PlannedEffects{
			Placement:           ir.PlacementMoveFolder,
			Folder:              "Receipts & Bills",
			DestinationFolderID: "fld-receipts",
			Sender:              "sender@example.com",
			Subject:             "Crash during patching",
			Integrations: []engine.PlannedIntegration{
				{NodeID: "n_int", Title: "Slack", ConnectionID: conns[0].ID},
			},
		})
		appliedJSON, _ := json.Marshal(AppliedEffects{
			Moved:            true,
			FinalImmutableID: "patch-crash-1",
			WebLink:          savedLink,
		})
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

		repo := d.ForUser(user.ID)
		if _, err := repo.CreateIntent(ctx, db.Intent{
			ImmutableMsgID:     "patch-crash-1",
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  "<patch-crash-1@example.com>",
			ReceivedAt:         time.Now().UTC(),
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: appliedJSON,
			PreActionJSON:      preJSON,
			Status:             db.IntentPatching,
		}); err != nil {
			t.Fatal(err)
		}

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents #1: %v", err)
		}
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents #2: %v", err)
		}

		if len(fg.moveCalls) != 0 {
			t.Fatalf("expected 0 MoveMessage calls during IntentPatching recovery, got %d", len(fg.moveCalls))
		}
		if len(fg.webLinkCalls) != 0 {
			t.Fatalf("expected AppliedEffects.WebLink reused with 0 GetWebLink calls, got %v", fg.webLinkCalls)
		}
		if rawCount := countRawDeliveries(t, ro, user.ID, "patch-crash-1"); rawCount != 1 {
			t.Fatalf("expected exactly 1 delivery row after IntentPatching recovery, got %d", rawCount)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 || dels[0].Status != db.DeliveryPending {
			t.Fatalf("unexpected deliveries: %+v", dels)
		}
		if p := decryptDeliveryPayload(t, ks, dels[0]); p.Email.WebLink != savedLink {
			t.Fatalf("expected reused AppliedEffects.WebLink %q, got %q", savedLink, p.Email.WebLink)
		}
	})
}

func TestIntegrationDeletedConnectionCompletesMoveAndMarksDeliveryFailed(t *testing.T) {
	t.Parallel()

	t.Run("single_deleted_connection", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "Doomed Hook", ConfigJSON: []byte(`{"origin":"https://doomed.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("enc")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + Deleted Hook",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Move", NextID: "n_move"},
							{ID: "b2", Label: "Hook", NextID: "n_int"},
						}},
					},
					"n_move": {ID: "n_move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"}},
					"n_int":  {ID: "n_int", Type: ir.TypeIntegration, Title: "Hook", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
				},
			}
		})

		repo := d.ForUser(user.ID)
		if err := repo.SoftDeleteConnection(ctx, conns[0].ID); err != nil {
			t.Fatalf("SoftDeleteConnection: %v", err)
		}

		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}

		msg := graph.MessageSummary{
			ID:                "msg-del-conn",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<del-conn@example.com>",
			Subject:           "Still move me",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage must not error when connection was soft-deleted: %v", err)
		}
		if len(fg.moveCalls) != 1 || fg.messages[msg.ID].ParentFolderID != "fld-receipts" {
			t.Fatalf("expected mailbox move to complete, got moves=%+v msg=%+v", fg.moveCalls, fg.messages[msg.ID])
		}
		if !hasCategory(fg.messages[msg.ID].Categories, ProcessedCategory) {
			t.Fatalf("expected Triage:Processed stamped on moved message")
		}
		in, err := repo.Intent(ctx, msg.ID, ver.ID)
		if err != nil || in.Status != db.IntentDone {
			t.Fatalf("expected IntentDone, got %+v err=%v", in, err)
		}
		decs, err := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
		if err != nil || len(decs) != 1 || decs[0].DestinationFolder != "Receipts & Bills" {
			t.Fatalf("expected completed decision, got %+v err=%v", decs, err)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 {
			t.Fatalf("expected 1 failed delivery row, got %d", len(dels))
		}
		if dels[0].Status != db.DeliveryFailed || dels[0].LastError != "connection deleted" || len(dels[0].PayloadCiphertext) != 0 {
			t.Fatalf("expected failed delivery with last_error='connection deleted' and empty payload, got %+v", dels[0])
		}
	})

	t.Run("mixed_deleted_and_active_connections", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, conns := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "Deleted Hook", ConfigJSON: []byte(`{"origin":"https://d1.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("1")},
			{Provider: "webhook", Name: "Active Hook", ConfigJSON: []byte(`{"origin":"https://a1.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("2")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Move + Mixed",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Move", NextID: "n_move"},
							{ID: "b2", Label: "Deleted", NextID: "n_del"},
							{ID: "b3", Label: "Active", NextID: "n_act"},
						}},
					},
					"n_move": {ID: "n_move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"}},
					"n_del":  {ID: "n_del", Type: ir.TypeIntegration, Title: "Deleted", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
					"n_act":  {ID: "n_act", Type: ir.TypeIntegration, Title: "Active", Integration: &ir.Integration{ConnectionID: connIDs[1]}},
				},
			}
		})

		if err := d.ForUser(user.ID).SoftDeleteConnection(ctx, conns[0].ID); err != nil {
			t.Fatal(err)
		}
		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
		if err != nil {
			t.Fatal(err)
		}
		msg := graph.MessageSummary{
			ID:                "msg-mixed-del",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<mixed-del@example.com>",
			Subject:           "Mixed",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg
		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 2 {
			t.Fatalf("expected 2 deliveries, got %d", len(dels))
		}
		for _, dl := range dels {
			switch dl.NodeID {
			case "n_del":
				if dl.Status != db.DeliveryFailed || dl.LastError != "connection deleted" {
					t.Fatalf("expected n_del failed with 'connection deleted', got %+v", dl)
				}
			case "n_act":
				if dl.Status != db.DeliveryPending || len(dl.PayloadCiphertext) == 0 {
					t.Fatalf("expected n_act pending with ciphertext, got %+v", dl)
				}
				_ = decryptDeliveryPayload(t, ks, dl)
			default:
				t.Fatalf("unexpected node %q", dl.NodeID)
			}
		}
	})
}

func TestIntegrationRateCircuitBreakerAutoPausesUser(t *testing.T) {
	t.Parallel()

	runBreakerCase := func(t *testing.T, configuredLimit int, expectedLimit int) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "Burst Hook", ConfigJSON: []byte(`{"origin":"https://burst.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("enc")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Keep + Hook",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Keep", NextID: "n_keep"},
							{ID: "b2", Label: "Hook", NextID: "n_int"},
						}},
					},
					"n_keep": {ID: "n_keep", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
					"n_int":  {ID: "n_int", Type: ir.TypeIntegration, Title: "Hook", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
				},
			}
		})

		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{
			DB:                    d,
			Graph:                 fg,
			Keystore:              ks,
			IntegrationRateLimit:  configuredLimit,
			IntegrationRateWindow: 10 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}

		after := time.Now().UTC().Add(time.Minute)
		for i := 0; i < expectedLimit; i++ {
			id := fmt.Sprintf("irate-%03d", i)
			m := graph.MessageSummary{
				ID:                id,
				ParentFolderID:    "fld-inbox",
				InternetMessageID: "<" + id + "@ex>",
				Subject:           "Burst " + id,
				ReceivedDateTime:  after,
			}
			fg.messages[id] = m
			if err := exec.ProcessMessage(ctx, user, ver, m, ProcessOptions{Source: "delta"}); err != nil {
				t.Fatalf("message %d failed unexpectedly: %v", i, err)
			}
		}

		// Zero moves happened; next message must trip ErrIntegrationRateExceeded (not ErrMoveRateExceeded).
		if len(fg.moveCalls) != 0 {
			t.Fatalf("expected 0 MoveMessage calls, got %d", len(fg.moveCalls))
		}
		overMsg := graph.MessageSummary{
			ID:                "irate-over",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<irate-over@ex>",
			Subject:           "Over limit",
			ReceivedDateTime:  after,
		}
		fg.messages[overMsg.ID] = overMsg
		err = exec.ProcessMessage(ctx, user, ver, overMsg, ProcessOptions{Source: "delta"})
		if !errors.Is(err, ErrIntegrationRateExceeded) {
			t.Fatalf("expected ErrIntegrationRateExceeded on message %d, got %v", expectedLimit+1, err)
		}

		reloaded, err := d.UserByID(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.SortingEnabled {
			t.Fatal("expected SortingEnabled=false after tripping integration-rate circuit breaker")
		}
		pending, err := d.ForUser(user.ID).CountPendingDeliveries(ctx)
		if err != nil || pending != int64(expectedLimit) {
			t.Fatalf("expected %d pending deliveries (overflow rejected), got %d err=%v", expectedLimit, pending, err)
		}
	}

	t.Run("custom_rate_limit_5", func(t *testing.T) {
		runBreakerCase(t, 5, 5)
	})

	t.Run("default_rate_limit_50", func(t *testing.T) {
		runBreakerCase(t, 0, 50)
	})
}

func TestIntegrationPendingDeliveriesCapRejectsExcess(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{Provider: "webhook", Name: "Cap Hook", ConfigJSON: []byte(`{"origin":"https://cap.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("enc")},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Keep + Cap Hook",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Keep", NextID: "n_keep"},
						{ID: "b2", Label: "Hook", NextID: "n_int"},
					}},
				},
				"n_keep": {ID: "n_keep", Type: ir.TypeAction, Title: "Keep", Action: &ir.Action{Placement: ir.PlacementKeepInbox}},
				"n_int":  {ID: "n_int", Type: ir.TypeIntegration, Title: "Hook", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
			},
		}
	})

	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{
		DB:                   d,
		Graph:                fg,
		Keystore:             ks,
		IntegrationRateLimit: 100, // keep rate breaker above pending cap
		MaxPendingDeliveries: 3,
	})
	if err != nil {
		t.Fatal(err)
	}

	after := time.Now().UTC().Add(time.Minute)
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("cap-%d", i)
		m := graph.MessageSummary{
			ID:                id,
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<" + id + "@ex>",
			Subject:           "Cap " + id,
			ReceivedDateTime:  after,
		}
		fg.messages[id] = m
		if err := exec.ProcessMessage(ctx, user, ver, m, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("cap message %d: %v", i, err)
		}
	}

	repo := d.ForUser(user.ID)
	if n, err := repo.CountPendingDeliveries(ctx); err != nil || n != 3 {
		t.Fatalf("expected 3 pending deliveries, got %d err=%v", n, err)
	}

	excess := graph.MessageSummary{
		ID:                "cap-excess",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<cap-excess@ex>",
		Subject:           "Excess",
		ReceivedDateTime:  after,
	}
	fg.messages[excess.ID] = excess
	err = exec.ProcessMessage(ctx, user, ver, excess, ProcessOptions{Source: "delta"})
	if !errors.Is(err, db.ErrPendingDeliveriesLimit) {
		t.Fatalf("expected db.ErrPendingDeliveriesLimit, got %v", err)
	}
	if n, err := repo.CountPendingDeliveries(ctx); err != nil || n != 3 {
		t.Fatalf("expected pending count unchanged at 3 after rejection, got %d err=%v", n, err)
	}

	// Completing one pending delivery opens capacity for another message.
	dels := listAllUserDeliveries(t, d, user.ID)
	if err := d.MarkDeliveryDelivered(ctx, dels[0].ID, ""); err != nil {
		t.Fatalf("MarkDeliveryDelivered: %v", err)
	}
	recovered := graph.MessageSummary{
		ID:                "cap-after-drain",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<cap-after-drain@ex>",
		Subject:           "After drain",
		ReceivedDateTime:  after,
	}
	fg.messages[recovered.ID] = recovered
	if err := exec.ProcessMessage(ctx, user, ver, recovered, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("expected ProcessMessage to succeed once pending < MaxPendingDeliveries: %v", err)
	}
	if n, err := repo.CountPendingDeliveries(ctx); err != nil || n != 3 {
		t.Fatalf("expected 3 pending deliveries after refill, got %d err=%v", n, err)
	}
}

type blockingLeaseWorker struct {
	started   chan struct{}
	ctxDone   chan struct{}
	allowExit chan struct{}
	exited    chan struct{}
	exitOnce  sync.Once
	runCalls  atomic.Int32
}

func newBlockingLeaseWorker() *blockingLeaseWorker {
	return &blockingLeaseWorker{
		started:   make(chan struct{}),
		ctxDone:   make(chan struct{}),
		allowExit: make(chan struct{}),
		exited:    make(chan struct{}),
	}
}

func (w *blockingLeaseWorker) release() {
	w.exitOnce.Do(func() { close(w.allowExit) })
}

func (w *blockingLeaseWorker) Run(ctx context.Context) {
	w.runCalls.Add(1)
	close(w.started)
	<-ctx.Done()
	close(w.ctxDone)
	<-w.allowExit
	close(w.exited)
}

func TestRunnerLeaseCoordinatedDispatcherShutdown(t *testing.T) {
	t.Parallel()

	d, dbPath := openTestDBWithPath(t)
	ro := openReadOnlySQL(t, dbPath)
	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	worker := newBlockingLeaseWorker()
	t.Cleanup(worker.release)

	const ownerID = "runner-drain-owner"
	runner, err := NewRunner(RunnerConfig{
		DB:                    d,
		Graph:                 fg,
		Executor:              exec,
		OwnerID:               ownerID,
		LeaseKey:              DefaultLeaseKey,
		LeaseTTL:              5 * time.Second,
		LeaseRenewInterval:    200 * time.Millisecond,
		SweepInterval:         100 * time.Millisecond,
		AllowEmptyCanaries:    true,
		IntegrationDispatcher: worker,
	})
	if err != nil {
		t.Fatal(err)
	}

	parentCtx, cancelParent := context.WithCancel(context.Background())
	t.Cleanup(cancelParent)

	runDone := make(chan error, 1)
	go func() {
		runDone <- runner.Run(parentCtx)
	}()

	// 1. Runner acquires mailrun:global and starts IntegrationDispatcher.Run(leaseCtx).
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for IntegrationDispatcher.Run to start")
	}

	owner, exists := queryLeaseOwner(t, ro, DefaultLeaseKey)
	if !exists || owner != ownerID {
		t.Fatalf("expected runner_leases row for %s held by %s, got exists=%v owner=%q", DefaultLeaseKey, ownerID, exists, owner)
	}

	// 2. Cancel parentCtx -> leaseCtx cancels, notifying IntegrationDispatcher to drain.
	cancelParent()
	select {
	case <-worker.ctxDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for leaseCtx cancellation inside IntegrationDispatcher.Run")
	}

	// 3. While IntegrationDispatcher is still draining, Runner MUST NOT release runner_leases.
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-runDone:
		t.Fatalf("Runner.Run exited before IntegrationDispatcher finished draining (err=%v)", err)
	default:
	}

	ownerMidDrain, existsMidDrain := queryLeaseOwner(t, ro, DefaultLeaseKey)
	if !existsMidDrain || ownerMidDrain != ownerID {
		t.Fatalf("runner_leases row was released while IntegrationDispatcher was still draining: exists=%v owner=%q", existsMidDrain, ownerMidDrain)
	}
	if stolen, err := d.AcquireLease(context.Background(), DefaultLeaseKey, "rival-runner", time.Minute); err != nil || stolen {
		t.Fatalf("rival must not acquire lease during dispatcher drain: stolen=%v err=%v", stolen, err)
	}

	// 4. Allow IntegrationDispatcher to finish draining -> Runner releases runner_leases and exits cleanly.
	worker.release()
	select {
	case <-worker.exited:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for IntegrationDispatcher to exit")
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Runner.Run returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Runner.Run to return after dispatcher drained")
	}

	if ownerAfter, existsAfter := queryLeaseOwner(t, ro, DefaultLeaseKey); existsAfter {
		t.Fatalf("expected runner_leases row released after dispatcher exit, still held by %q", ownerAfter)
	}
	if acquired, err := d.AcquireLease(context.Background(), DefaultLeaseKey, "rival-runner", time.Minute); err != nil || !acquired {
		t.Fatalf("expected rival to acquire released lease, got acquired=%v err=%v", acquired, err)
	}
	if worker.runCalls.Load() != 1 {
		t.Fatalf("expected IntegrationDispatcher.Run called exactly once, got %d", worker.runCalls.Load())
	}
}

func TestShadowModeMissingFolderZeroCreateFolderCalls(t *testing.T) {
	d := openTestDB(t)
	const missingFolder = "BrandNew/MissingFolder"
	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "a_move_missing",
		Nodes: map[ir.NodeID]*ir.Node{
			"a_move_missing": {
				ID:    "a_move_missing",
				Type:  ir.TypeAction,
				Title: "Move to missing folder",
				Action: &ir.Action{
					Placement: ir.PlacementMoveFolder,
					Folder:    missingFolder,
				},
			},
		},
	}
	user, ver := seedUserAndVersion(t, d, true, wf)
	if !user.DryRunOnly {
		t.Fatal("expected seeded user to have DryRunOnly=true")
	}

	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	msg := graph.MessageSummary{
		ID:                "msg-shadow-missing-folder",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<shadow-missing@example>",
		ConversationID:    "conv-shadow-missing",
		Subject:           "Invoice for new project",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "vendor@example.com"}},
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage in shadow mode: %v", err)
	}
	if len(fg.createCalls) != 0 {
		t.Fatalf("Shadow Mode must make ZERO CreateFolder calls for missing folder, got %v", fg.createCalls)
	}
	if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 {
		t.Fatalf("Shadow Mode mutated Graph: moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
	}

	decs, err := d.ForUser(user.ID).ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(decs) != 1 || !decs[0].DryRun || decs[0].DestinationFolder != missingFolder {
		t.Fatalf("expected 1 dry-run decision targeting %q, got %+v", missingFolder, decs)
	}
}

func TestRunnerCanaryHaltedLatchAndOnCanaryHaltOnce(t *testing.T) {
	t.Parallel()

	t.Run("transient_does_not_halt_fatal_latches_and_notifies_once", func(t *testing.T) {
		d := openTestDB(t)
		wf, _ := ir.Template("boss_jev")
		_, _ = seedUserAndVersion(t, d, true, wf)
		fg := newFakeGraph()
		fg.canaryErr = graph.ErrCanaryTransient

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
		if err != nil {
			t.Fatal(err)
		}

		var haltCalls atomic.Int32
		var haltReasons []string
		var mu sync.Mutex
		r, err := NewRunner(RunnerConfig{
			DB:         d,
			Graph:      fg,
			Executor:   exec,
			CanaryUPNs: []string{"c1@example.com", "c2@example.com"},
			OnCanaryHalt: func(_ context.Context, reason string) {
				haltCalls.Add(1)
				mu.Lock()
				haltReasons = append(haltReasons, reason)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if r.CanaryHalted() {
			t.Fatal("expected CanaryHalted()=false initially")
		}

		// Transient failure skips cycle without latching halt or notifying.
		if err := r.RunOnce(context.Background()); !errors.Is(err, graph.ErrCanaryFailed) {
			t.Fatalf("expected ErrCanaryFailed on transient skip, got %v", err)
		}
		if r.CanaryHalted() {
			t.Fatal("expected CanaryHalted()=false after transient canary failure")
		}
		if haltCalls.Load() != 0 {
			t.Fatalf("expected 0 OnCanaryHalt calls on transient failure, got %d", haltCalls.Load())
		}

		// Fatal canary breach latches CanaryHalted()=true and fires OnCanaryHalt exactly once even across concurrent calls.
		fg.mu.Lock()
		fg.canaryErr = fmt.Errorf("%w: canary returned HTTP 200", graph.ErrCanaryFailed)
		fg.mu.Unlock()

		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = r.ensureCanaryHealthy(context.Background())
			}()
		}
		wg.Wait()

		if !r.CanaryHalted() {
			t.Fatal("expected CanaryHalted()=true after fatal ErrCanaryFailed")
		}
		if got := haltCalls.Load(); got != 1 {
			t.Fatalf("expected OnCanaryHalt called exactly once on latch, got %d", got)
		}
		mu.Lock()
		reason := ""
		if len(haltReasons) > 0 {
			reason = haltReasons[0]
		}
		mu.Unlock()
		if !strings.Contains(reason, "HTTP 200") {
			t.Fatalf("unexpected OnCanaryHalt reason: %q", reason)
		}
	})

	t.Run("empty_canary_upns_latches_and_notifies_once", func(t *testing.T) {
		d := openTestDB(t)
		fg := newFakeGraph()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
		if err != nil {
			t.Fatal(err)
		}

		var haltCalls atomic.Int32
		r, err := NewRunner(RunnerConfig{
			DB:       d,
			Graph:    fg,
			Executor: exec,
			OnCanaryHalt: func(_ context.Context, _ string) {
				haltCalls.Add(1)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = r.ensureCanaryHealthy(context.Background())
		_ = r.ensureCanaryHealthy(context.Background())
		if !r.CanaryHalted() {
			t.Fatal("expected CanaryHalted()=true when CanaryUPNs is empty")
		}
		if haltCalls.Load() != 1 {
			t.Fatalf("expected OnCanaryHalt called once for empty canaries, got %d", haltCalls.Load())
		}
	})
}

func TestRunnerLogsCycleErrorsAndDistinguishesLeaseRenewalErrors(t *testing.T) {
	t.Parallel()

	t.Run("logs_cycle_errors_from_runWithLease", func(t *testing.T) {
		d := openTestDB(t)
		fg := newFakeGraph()
		fg.canaryErr = fmt.Errorf("%w: canary 200", graph.ErrCanaryFailed)
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
		if err != nil {
			t.Fatal(err)
		}

		logger, logBuf := newCaptureLogger()
		r, err := NewRunner(RunnerConfig{
			DB:                 d,
			Graph:              fg,
			Executor:           exec,
			OwnerID:            "owner-cycle-err",
			CanaryUPNs:         []string{"c1@example.com", "c2@example.com"},
			LeaseTTL:           2 * time.Second,
			LeaseRenewInterval: 200 * time.Millisecond,
			SweepInterval:      25 * time.Millisecond,
			Logger:             logger,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		_ = r.Run(ctx)

		recs := parseJSONLogRecords(t, logBuf.String())
		foundCycleErr := false
		for _, rec := range recs {
			if rec["msg"] == "mailrun: sweep cycle failed" && rec["owner_id"] == "owner-cycle-err" {
				if errStr, _ := rec["error"].(string); errStr != "" {
					foundCycleErr = true
				}
			}
		}
		if !foundCycleErr {
			t.Fatalf("expected structured sweep cycle error log, got logs:\n%s", logBuf.String())
		}
	})

	t.Run("distinguishes_lease_renewal_db_error_from_genuine_lease_loss", func(t *testing.T) {
		// Case A: Genuine lease loss/takeover (ok=false, err=nil) logs without "error".
		dLoss := openTestDB(t)
		fgLoss := newFakeGraph()
		execLoss, err := NewExecutor(ExecutorConfig{DB: dLoss, Graph: fgLoss})
		if err != nil {
			t.Fatal(err)
		}
		lossLogger, lossBuf := newCaptureLogger()
		rLoss, err := NewRunner(RunnerConfig{
			DB:                 dLoss,
			Graph:              fgLoss,
			Executor:           execLoss,
			OwnerID:            "owner-a",
			LeaseKey:           "lease:test-loss",
			LeaseTTL:           20 * time.Millisecond,
			LeaseRenewInterval: 15 * time.Millisecond,
			SweepInterval:      time.Hour,
			AllowEmptyCanaries: true,
			Logger:             lossLogger,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctxA, cancelA := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelA()
		// Pre-hold lease as another owner so owner-a's renewal immediately gets ok=false, err=nil (genuine takeover).
		if ok, err := dLoss.AcquireLease(ctxA, "lease:test-loss", "owner-b", time.Minute); err != nil || !ok {
			t.Fatalf("AcquireLease owner-b: ok=%v err=%v", ok, err)
		}
		doneA := make(chan struct{})
		go func() {
			defer close(doneA)
			rLoss.runWithLease(ctxA)
		}()
		<-doneA

		lossRecs := parseJSONLogRecords(t, lossBuf.String())
		sawGenuineLoss := false
		for _, rec := range lossRecs {
			if rec["msg"] == "mailrun: lost runner lease; cancelling active work" {
				if _, hasErr := rec["error"]; hasErr {
					t.Fatalf("genuine lease loss should not include error field: %+v", rec)
				}
				sawGenuineLoss = true
			}
		}
		if !sawGenuineLoss {
			t.Fatalf("expected genuine lease loss log, got:\n%s", lossBuf.String())
		}

		// Case B: Lease renewal DB error (closed DB) logs with "error".
		dErr := openTestDB(t)
		fgErr := newFakeGraph()
		execErr, err := NewExecutor(ExecutorConfig{DB: dErr, Graph: fgErr})
		if err != nil {
			t.Fatal(err)
		}
		errLogger, errBuf := newCaptureLogger()
		rErr, err := NewRunner(RunnerConfig{
			DB:                 dErr,
			Graph:              fgErr,
			Executor:           execErr,
			OwnerID:            "owner-db-err",
			LeaseKey:           "lease:test-err",
			LeaseTTL:           time.Minute,
			LeaseRenewInterval: 15 * time.Millisecond,
			SweepInterval:      time.Hour,
			AllowEmptyCanaries: true,
			Logger:             errLogger,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctxB, cancelB := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelB()
		if ok, err := dErr.AcquireLease(ctxB, "lease:test-err", "owner-db-err", time.Minute); err != nil || !ok {
			t.Fatalf("AcquireLease: ok=%v err=%v", ok, err)
		}
		doneB := make(chan struct{})
		go func() {
			defer close(doneB)
			rErr.runWithLease(ctxB)
		}()
		// Wait until runner holds lease, then close DB so RenewLease returns a DB error.
		for !rErr.HasLease() {
			time.Sleep(2 * time.Millisecond)
		}
		_ = dErr.Close()
		<-doneB

		errRecs := parseJSONLogRecords(t, errBuf.String())
		sawRenewErr := false
		for _, rec := range errRecs {
			if rec["msg"] == "mailrun: renew runner lease failed; cancelling active work" {
				if errStr, _ := rec["error"].(string); errStr != "" {
					sawRenewErr = true
				}
			}
		}
		if !sawRenewErr {
			t.Fatalf("expected lease renewal DB error log with error field, got:\n%s", errBuf.String())
		}
	})
}

func TestTriggerUserCoalescedWakeupRace(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	wf, _ := ir.Template("boss_jev")
	user, _ := seedUserAndVersion(t, d, true, wf)
	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
	if err != nil {
		t.Fatal(err)
	}

	var sweepSeq atomic.Int64
	fg.onDelta = func() {
		sweepSeq.Add(1)
	}

	r, err := NewRunner(RunnerConfig{
		DB:                 d,
		Graph:              fg,
		Executor:           exec,
		OwnerID:            "runner-race",
		AllowEmptyCanaries: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Repeatedly race two TriggerUser calls around sweep exit; every round must
	// observe at least one sweep that started AFTER the second caller was triggered.
	ctx := context.Background()
	for iter := 0; iter < 40; iter++ {
		before := sweepSeq.Load()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := r.TriggerUser(ctx, user.ID); err != nil {
				t.Errorf("iter %d caller 1: %v", iter, err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := r.TriggerUser(ctx, user.ID); err != nil {
				t.Errorf("iter %d caller 2: %v", iter, err)
			}
		}()
		wg.Wait()
		if sweepSeq.Load() <= before {
			t.Fatalf("iter %d: expected at least 1 sweep to run", iter)
		}
		r.flightMu.Lock()
		leaked := len(r.userFlight)
		r.flightMu.Unlock()
		if leaked != 0 {
			t.Fatalf("iter %d: expected clean userFlight map (no orphaned dirty/running state), got %d entries", iter, leaked)
		}
	}
}

func TestDeferredReplayHardening(t *testing.T) {
	t.Parallel()

	t.Run("persistent_fetch_errors_backoff_and_expire_at_24h", func(t *testing.T) {
		d := openTestDB(t)
		wf, _ := ir.Template("boss_jev")
		user, ver := seedUserAndVersion(t, d, false, wf)
		repo := d.ForUser(user.ID)
		ctx := context.Background()

		var offset atomic.Int64
		nowFn := func() time.Time { return time.Now().UTC().Add(time.Duration(offset.Load())) }

		fg := newFakeGraph()
		fg.getMsgErr["def-400"] = &graph.GraphError{Method: http.MethodGet, Status: 400, Code: "ErrorInvalidIdMalformed"}
		fg.getMsgErr["def-500"] = &graph.GraphError{Method: http.MethodGet, Status: 500, Code: "ErrorInternalServerError"}

		exec, err := NewExecutor(ExecutorConfig{
			DB:           d,
			Graph:        fg,
			Now:          nowFn,
			DeferredWait: 1 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		for _, id := range []string{"def-400", "def-500"} {
			if _, err := repo.RecordFailure(ctx, db.Failure{
				Scope:          FailureScopeInbox,
				ImmutableMsgID: id,
				Kind:           db.FailureDeferred,
				LastError:      "initial outage",
				NextRetryAt:    time.Now().UTC().Add(-time.Second),
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Before 24h: def-400 records backoff (attempts incremented, NextRetryAt pushed forward), def-500 returns outage error.
		err = exec.ReplayDeferred(ctx, user, ver)
		if err == nil {
			t.Fatal("expected outage error from def-500 before expiry")
		}
		f400, err := repo.Failure(ctx, FailureScopeInbox, "def-400")
		if err != nil || f400.Attempts < 2 || !f400.NextRetryAt.After(time.Now().UTC().Add(-time.Second)) {
			t.Fatalf("expected def-400 to record backoff before expiry, got %+v err=%v", f400, err)
		}

		// Force both due again and advance clock past 24h DeferredExpiry: both must expire cleanly instead of retrying forever.
		time.Sleep(15 * time.Millisecond)
		offset.Store(int64(25 * time.Hour))
		if err := exec.ReplayDeferred(ctx, user, ver); err != nil {
			t.Fatalf("ReplayDeferred at 25h: %v", err)
		}
		for _, id := range []string{"def-400", "def-500"} {
			if _, err := repo.Failure(ctx, FailureScopeInbox, id); !errors.Is(err, db.ErrNotFound) {
				t.Fatalf("expected expired persistent-error failure %s cleared, got %v", id, err)
			}
		}
		decs, err := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10})
		if err != nil || len(decs) != 2 {
			t.Fatalf("expected 2 deferred_expired decisions, got %+v err=%v", decs, err)
		}
		for _, dc := range decs {
			if dc.Source != "deferred_expired" || dc.DestinationFolder != ir.BinInbox {
				t.Fatalf("unexpected expired decision: %+v", dc)
			}
		}
	})

	t.Run("unknown_or_empty_inbox_location_not_confirmed_match", func(t *testing.T) {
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
		ctx := context.Background()

		fg := newFakeGraph()
		fg.walkFoldersErr = &graph.GraphError{Method: http.MethodGet, Status: 503, Code: "ServiceUnavailable"}
		fg.messages["def-moved-by-human"] = graph.MessageSummary{
			ID:                "def-moved-by-human",
			ParentFolderID:    "fld-receipts", // human already moved out of Inbox!
			InternetMessageID: "<moved@ex>",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		if _, err := repo.RecordFailure(ctx, db.Failure{
			Scope:          FailureScopeInbox,
			ImmutableMsgID: "def-moved-by-human",
			Kind:           db.FailureDeferred,
			NextRetryAt:    time.Now().UTC().Add(-time.Second),
		}); err != nil {
			t.Fatal(err)
		}

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, DeferredWait: 1 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}

		// Case 1: WalkFolders fails -> Inbox ID is unknown -> must return error and NOT move message or clear failure.
		if err := exec.ReplayDeferred(ctx, user, ver); err == nil {
			t.Fatal("expected error when Inbox folder ID cannot be resolved")
		}
		if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 {
			t.Fatalf("must not mutate message when Inbox ID is unknown: moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
		}
		if _, err := repo.Failure(ctx, FailureScopeInbox, "def-moved-by-human"); err != nil {
			t.Fatalf("expected failure retained when Inbox lookup failed, got %v", err)
		}

		// Case 2: Inbox ID is known, but msg.ParentFolderID is empty -> must NOT treat as confirmed Inbox match.
		fg.walkFoldersErr = nil
		if err := repo.ClearFailure(ctx, FailureScopeInbox, "def-moved-by-human"); err != nil {
			t.Fatal(err)
		}
		fg.messages["def-empty-parent"] = graph.MessageSummary{
			ID:                "def-empty-parent",
			ParentFolderID:    "",
			InternetMessageID: "<empty-parent@ex>",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		if _, err := repo.RecordFailure(ctx, db.Failure{
			Scope:          FailureScopeInbox,
			ImmutableMsgID: "def-empty-parent",
			Kind:           db.FailureDeferred,
			NextRetryAt:    time.Now().UTC().Add(-time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		if err := exec.ReplayDeferred(ctx, user, ver); err != nil {
			t.Fatalf("ReplayDeferred with empty ParentFolderID: %v", err)
		}
		if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 {
			t.Fatalf("must not mutate message with empty ParentFolderID: moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
		}
		if _, err := repo.Failure(ctx, FailureScopeInbox, "def-empty-parent"); err != nil {
			t.Fatalf("expected deferred failure retained with backoff for unknown parent, got %v", err)
		}
	})

	t.Run("expired_message_not_finalized_when_patch_fails", func(t *testing.T) {
		d := openTestDB(t)
		wf, _ := ir.Template("boss_jev")
		user, ver := seedUserAndVersion(t, d, false, wf)
		repo := d.ForUser(user.ID)
		ctx := context.Background()

		fg := newFakeGraph()
		fg.patchErr = &graph.GraphError{Method: http.MethodPatch, Status: 503, Code: "ServiceUnavailable"}
		fg.messages["def-patch-fail"] = graph.MessageSummary{
			ID:                "def-patch-fail",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<patch-fail@ex>",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		if _, err := repo.RecordFailure(ctx, db.Failure{
			Scope:          FailureScopeInbox,
			ImmutableMsgID: "def-patch-fail",
			Kind:           db.FailureDeferred,
			NextRetryAt:    time.Now().UTC().Add(-time.Second),
		}); err != nil {
			t.Fatal(err)
		}

		exec, err := NewExecutor(ExecutorConfig{
			DB:    d,
			Graph: fg,
			Now:   func() time.Time { return time.Now().UTC().Add(25 * time.Hour) },
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := exec.ReplayDeferred(ctx, user, ver); err == nil {
			t.Fatal("expected error when expiry PatchMessage fails")
		}
		if _, err := repo.Failure(ctx, FailureScopeInbox, "def-patch-fail"); err != nil {
			t.Fatalf("expected deferred failure preserved after PatchMessage failure, got %v", err)
		}
		if decs, _ := repo.ListDecisions(ctx, db.DecisionQuery{Limit: 10}); len(decs) != 0 {
			t.Fatalf("expected 0 decisions when expiry PatchMessage fails, got %+v", decs)
		}
	})

	t.Run("deferred_state_not_cleared_when_insert_decision_fails", func(t *testing.T) {
		d := openTestDB(t)
		wf, _ := ir.Template("boss_jev")
		user, _ := seedUserAndVersion(t, d, false, wf)
		repo := d.ForUser(user.ID)
		ctx := context.Background()

		fg := newFakeGraph()
		fg.messages["def-db-fail"] = graph.MessageSummary{
			ID:                "def-db-fail",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<db-fail@ex>",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		if _, err := repo.RecordFailure(ctx, db.Failure{
			Scope:          FailureScopeInbox,
			ImmutableMsgID: "def-db-fail",
			Kind:           db.FailureDeferred,
			NextRetryAt:    time.Now().UTC().Add(-time.Second),
		}); err != nil {
			t.Fatal(err)
		}

		exec, err := NewExecutor(ExecutorConfig{
			DB:    d,
			Graph: fg,
			Now:   func() time.Time { return time.Now().UTC().Add(25 * time.Hour) },
		})
		if err != nil {
			t.Fatal(err)
		}

		// Passing a non-existent workflow version ID triggers an FK failure in InsertDecision.
		badVer := db.WorkflowVersion{ID: 999999}
		if err := exec.ReplayDeferred(ctx, user, badVer); err == nil {
			t.Fatal("expected error when InsertDecision fails")
		}
		if _, err := repo.Failure(ctx, FailureScopeInbox, "def-db-fail"); err != nil {
			t.Fatalf("expected deferred failure NOT cleared when InsertDecision fails, got %v", err)
		}
	})
}

func TestExecutorRecoveryHardening(t *testing.T) {
	t.Parallel()

	t.Run("intent_moving_checks_human_read_and_flag_and_logs_outcome_unknown", func(t *testing.T) {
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
		ctx := context.Background()

		plannedJSON, _ := json.Marshal(PlannedEffects{
			Placement:           ir.PlacementArchive,
			Folder:              ir.BinArchive,
			DestinationFolderID: "archive",
			Sender:              "vendor@example.com",
			Subject:             "Human intervened",
		})
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

		// Case 1: Pre-move crash where human read message before recovery.
		// Case 2: Post-move crash where human flagged message before recovery patch.
		fg := newFakeGraph()
		fg.messages["mov-human-read"] = graph.MessageSummary{
			ID:                "mov-human-read",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<mov-human-read@ex>",
			IsRead:            true,
		}
		fg.messages["mov-post-flagged-arch"] = graph.MessageSummary{
			ID:                "mov-post-flagged-arch",
			ParentFolderID:    "fld-archive",
			InternetMessageID: "<mov-post-flagged@ex>",
			Flag:              graph.FollowupFlag{FlagStatus: "flagged"},
		}
		for _, tc := range []struct {
			id   string
			imid string
		}{
			{"mov-human-read", "<mov-human-read@ex>"},
			{"mov-post-flagged", "<mov-post-flagged@ex>"},
		} {
			if _, err := repo.CreateIntent(ctx, db.Intent{
				ImmutableMsgID:     tc.id,
				WorkflowVersionID:  ver.ID,
				InternetMessageID:  tc.imid,
				PlannedEffectsJSON: plannedJSON,
				PreActionJSON:      preJSON,
				Status:             db.IntentMoving,
			}); err != nil {
				t.Fatal(err)
			}
		}

		logger, logBuf := newCaptureLogger()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Logger: logger})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents: %v", err)
		}
		if len(fg.moveCalls) != 0 || len(fg.patchCalls) != 0 {
			t.Fatalf("expected 0 Graph mutations after human read/flag, got moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
		}
		for _, id := range []string{"mov-human-read", "mov-post-flagged"} {
			in, err := repo.Intent(ctx, id, ver.ID)
			if err != nil || in.Status != db.IntentOutcomeUnknown {
				t.Fatalf("expected %s -> outcome_unknown, got %+v err=%v", id, in, err)
			}
		}

		// C-264: verify outcome_unknown transitions were logged with reason and IDs.
		recs := parseJSONLogRecords(t, logBuf.String())
		unknownLogs := 0
		for _, rec := range recs {
			if rec["msg"] == "mailrun: intent transitioned to outcome_unknown" &&
				rec["reason"] == "human_changed_read_or_flag" &&
				rec["user_id"] == user.ID {
				unknownLogs++
			}
		}
		if unknownLogs != 2 {
			t.Fatalf("expected 2 structured outcome_unknown logs, got %d; logs:\n%s", unknownLogs, logBuf.String())
		}
	})

	t.Run("recovery_verifies_identity_and_parent_before_patching", func(t *testing.T) {
		d := openTestDB(t)
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a_move",
			Nodes: map[ir.NodeID]*ir.Node{
				"a_move": {ID: "a_move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"}},
			},
		}
		user, ver := seedUserAndVersion(t, d, false, wf)
		repo := d.ForUser(user.ID)
		ctx := context.Background()

		plannedJSON, _ := json.Marshal(PlannedEffects{
			Placement:           ir.PlacementMoveFolder,
			Folder:              "Receipts & Bills",
			DestinationFolderID: "fld-receipts",
			Sender:              "vendor@example.com",
			Subject:             "Copy guard",
		})
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

		fg := newFakeGraph()
		// Case 1 (IntentMoving): original ID gone; only an unrelated Sent Items copy shares the InternetMessageID.
		fg.messages["sent-copy-1"] = graph.MessageSummary{
			ID:                "sent-copy-1",
			ParentFolderID:    "fld-sent",
			InternetMessageID: "<shared-mov@ex>",
		}
		// Case 2 (IntentPatching): FinalImmutableID gone; another copy exists even in the target folder with a different ID.
		fg.messages["dup-copy-2"] = graph.MessageSummary{
			ID:                "dup-copy-2",
			ParentFolderID:    "fld-receipts",
			InternetMessageID: "<shared-patch@ex>",
		}
		// Case 3 (IntentPatching): message found by ID, but user moved it to another folder before patch.
		fg.messages["moved-away-3"] = graph.MessageSummary{
			ID:                "moved-away-3",
			ParentFolderID:    "fld-archive",
			InternetMessageID: "<moved-away-3@ex>",
		}

		if _, err := repo.CreateIntent(ctx, db.Intent{
			ImmutableMsgID:     "orig-mov-missing",
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  "<shared-mov@ex>",
			PlannedEffectsJSON: plannedJSON,
			PreActionJSON:      preJSON,
			Status:             db.IntentMoving,
		}); err != nil {
			t.Fatal(err)
		}
		applied2, _ := json.Marshal(AppliedEffects{Moved: true, FinalImmutableID: "orig-patch-missing"})
		if _, err := repo.CreateIntent(ctx, db.Intent{
			ImmutableMsgID:     "orig-patch-missing",
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  "<shared-patch@ex>",
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: applied2,
			PreActionJSON:      preJSON,
			Status:             db.IntentPatching,
		}); err != nil {
			t.Fatal(err)
		}
		applied3, _ := json.Marshal(AppliedEffects{Moved: true, FinalImmutableID: "moved-away-3"})
		if _, err := repo.CreateIntent(ctx, db.Intent{
			ImmutableMsgID:     "moved-away-3",
			WorkflowVersionID:  ver.ID,
			InternetMessageID:  "<moved-away-3@ex>",
			PlannedEffectsJSON: plannedJSON,
			AppliedEffectsJSON: applied3,
			PreActionJSON:      preJSON,
			Status:             db.IntentPatching,
		}); err != nil {
			t.Fatal(err)
		}

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents: %v", err)
		}
		if len(fg.patchCalls) != 0 || len(fg.moveCalls) != 0 {
			t.Fatalf("must not mutate unrelated copies or moved messages: moves=%d patches=%d", len(fg.moveCalls), len(fg.patchCalls))
		}
		for _, id := range []string{"orig-mov-missing", "orig-patch-missing", "moved-away-3"} {
			in, err := repo.Intent(ctx, id, ver.ID)
			if err != nil || in.Status != db.IntentOutcomeUnknown {
				t.Fatalf("expected %s -> outcome_unknown, got %+v err=%v", id, in, err)
			}
		}
	})

	t.Run("move_and_integration_rate_limits_enforced_during_recovery", func(t *testing.T) {
		// Part A: Move circuit breaker during ReconcileOpenIntents (F-069).
		dMove := openTestDB(t)
		wfMove := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a_arch",
			Nodes: map[ir.NodeID]*ir.Node{
				"a_arch": {ID: "a_arch", Type: ir.TypeAction, Title: "Archive", Action: &ir.Action{Placement: ir.PlacementArchive}},
			},
		}
		userMove, verMove := seedUserAndVersion(t, dMove, false, wfMove)
		repoMove := dMove.ForUser(userMove.ID)
		ctx := context.Background()

		plannedMoveJSON, _ := json.Marshal(PlannedEffects{
			Placement:           ir.PlacementArchive,
			Folder:              ir.BinArchive,
			DestinationFolderID: "archive",
			Sender:              "vendor@example.com",
			Subject:             "Burst recovery move",
		})
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})
		fgMove := newFakeGraph()
		for i := 0; i < MoveRateLimit+2; i++ {
			id := fmt.Sprintf("rec-mov-%03d", i)
			fgMove.messages[id] = graph.MessageSummary{
				ID:                id,
				ParentFolderID:    "fld-inbox",
				InternetMessageID: "<" + id + "@ex>",
			}
			if _, err := repoMove.CreateIntent(ctx, db.Intent{
				ImmutableMsgID:     id,
				WorkflowVersionID:  verMove.ID,
				InternetMessageID:  "<" + id + "@ex>",
				PlannedEffectsJSON: plannedMoveJSON,
				PreActionJSON:      preJSON,
				Status:             db.IntentMoving,
			}); err != nil {
				t.Fatal(err)
			}
		}
		execMove, err := NewExecutor(ExecutorConfig{DB: dMove, Graph: fgMove})
		if err != nil {
			t.Fatal(err)
		}
		if err := execMove.ReconcileOpenIntents(ctx, userMove); !errors.Is(err, ErrMoveRateExceeded) {
			t.Fatalf("expected ErrMoveRateExceeded during recovery, got %v", err)
		}
		if len(fgMove.moveCalls) != MoveRateLimit {
			t.Fatalf("expected exactly %d moves before circuit breaker tripped, got %d", MoveRateLimit, len(fgMove.moveCalls))
		}
		reloadedMove, _ := dMove.UserByID(ctx, userMove.ID)
		if reloadedMove.SortingEnabled {
			t.Fatal("expected SortingEnabled=false after move breaker tripped in recovery")
		}

		// Part B: Integration rate limit during ReconcileOpenIntents (F-071).
		dInt := openTestDB(t)
		ks := newTestKeystore(t)
		userInt, verInt, conns := seedUserWithConnections(t, dInt, false, []db.CreateConnectionInput{
			{Provider: "webhook", Name: "Rec Hook", ConfigJSON: []byte(`{"origin":"https://rec.example.com","auth_mode":"hmac"}`), SecretsCiphertext: []byte("enc")},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_int",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_int": {ID: "n_int", Type: ir.TypeIntegration, Title: "Hook", Integration: &ir.Integration{ConnectionID: connIDs[0]}},
				},
			}
		})
		repoInt := dInt.ForUser(userInt.ID)
		fgInt := newFakeGraph()
		plannedIntJSON, _ := json.Marshal(PlannedEffects{
			Placement: ir.PlacementKeepInbox,
			Folder:    ir.BinInbox,
			Sender:    "vendor@example.com",
			Subject:   "Burst recovery int",
			Integrations: []engine.PlannedIntegration{
				{NodeID: "n_int", Title: "Hook", ConnectionID: conns[0].ID},
			},
		})
		for i := 0; i < 4; i++ {
			id := fmt.Sprintf("rec-int-%02d", i)
			fgInt.messages[id] = graph.MessageSummary{
				ID:                id,
				ParentFolderID:    "fld-inbox",
				InternetMessageID: "<" + id + "@ex>",
			}
			appliedIntJSON, _ := json.Marshal(AppliedEffects{FinalImmutableID: id})
			if _, err := repoInt.CreateIntent(ctx, db.Intent{
				ImmutableMsgID:     id,
				WorkflowVersionID:  verInt.ID,
				InternetMessageID:  "<" + id + "@ex>",
				PlannedEffectsJSON: plannedIntJSON,
				AppliedEffectsJSON: appliedIntJSON,
				PreActionJSON:      preJSON,
				Status:             db.IntentPatching,
			}); err != nil {
				t.Fatal(err)
			}
		}
		execInt, err := NewExecutor(ExecutorConfig{
			DB:                   dInt,
			Graph:                fgInt,
			Keystore:             ks,
			IntegrationRateLimit: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := execInt.ReconcileOpenIntents(ctx, userInt); !errors.Is(err, ErrIntegrationRateExceeded) {
			t.Fatalf("expected ErrIntegrationRateExceeded during recovery, got %v", err)
		}
		if pending, _ := repoInt.CountPendingDeliveries(ctx); pending != 2 {
			t.Fatalf("expected exactly 2 deliveries before integration breaker tripped, got %d", pending)
		}
		reloadedInt, _ := dInt.UserByID(ctx, userInt.ID)
		if reloadedInt.SortingEnabled {
			t.Fatal("expected SortingEnabled=false after integration breaker tripped in recovery")
		}
	})

	t.Run("persists_refreshed_move_destination_id_before_retrying_move", func(t *testing.T) {
		d := openTestDB(t)
		wf := &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "a_move",
			Nodes: map[ir.NodeID]*ir.Node{
				"a_move": {ID: "a_move", Type: ir.TypeAction, Title: "Move", Action: &ir.Action{Placement: ir.PlacementMoveFolder, Folder: "Receipts & Bills"}},
			},
		}
		user, ver := seedUserAndVersion(t, d, false, wf)
		repo := d.ForUser(user.ID)
		ctx := context.Background()

		// Seed stale destination ID in folder cache and on initial intent.
		if err := repo.ReplaceFolderCache(ctx, []db.Folder{
			{Path: "Inbox", FolderID: "fld-inbox"},
			{Path: "Receipts & Bills", FolderID: "fld-receipts-stale"},
		}); err != nil {
			t.Fatal(err)
		}

		fg := newFakeGraph()
		// Live Graph now has a NEW folder ID for "Receipts & Bills".
		fg.folders = []graph.Folder{
			{ID: "fld-inbox", DisplayName: "Inbox", Path: "Inbox"},
			{ID: "fld-receipts-new", DisplayName: "Receipts & Bills", Path: "Receipts & Bills"},
			{ID: "fld-deleted", DisplayName: "Deleted Items", Path: "Deleted Items", IsDeletedItemsRoot: true, IsUnderDeletedItems: true},
		}
		fg.messages["stale-dest-1"] = graph.MessageSummary{
			ID:                "stale-dest-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<stale-dest-1@ex>",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}

		var persistedBeforeSecondMove string
		fg.onMove = func(_, msgID, destID string) {
			if destID == "fld-receipts-new" {
				if in, err := repo.Intent(ctx, msgID, ver.ID); err == nil {
					var pe PlannedEffects
					if json.Unmarshal(in.PlannedEffectsJSON, &pe) == nil {
						persistedBeforeSecondMove = pe.DestinationFolderID
					}
				}
			}
		}
		fg.moveErrFn = func(_, _, destID string) error {
			if destID == "fld-receipts-stale" {
				return &graph.GraphError{Method: http.MethodPost, Path: "/move", Status: 404, Code: "ErrorFolderNotFound"}
			}
			return nil
		}
		// Simulate crash / ambiguous outcome AFTER the second move to fld-receipts-new completes remotely!
		fg.ambiguousOnceAfterMove = true

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.ProcessMessage(ctx, user, ver, fg.messages["stale-dest-1"], ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage stale dest + ambiguous: %v", err)
		}
		if persistedBeforeSecondMove != "fld-receipts-new" {
			t.Fatalf("expected refreshed destination ID persisted BEFORE second MoveMessage, got %q", persistedBeforeSecondMove)
		}

		// Recovery must read persisted fld-receipts-new, recognize message is already in destination, and finish cleanly.
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents after stale-dest crash: %v", err)
		}
		in, err := repo.Intent(ctx, "stale-dest-1", ver.ID)
		if err != nil || in.Status != db.IntentDone {
			t.Fatalf("expected IntentDone using persisted refreshed destination, got %+v err=%v", in, err)
		}
		if !hasCategory(fg.messages["stale-dest-1"].Categories, ProcessedCategory) {
			t.Fatal("expected recovered message stamped Triage:Processed")
		}
	})

	t.Run("closes_open_intent_on_permanent_graph_4xx_keeps_open_on_transient", func(t *testing.T) {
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
		ctx := context.Background()

		plannedJSON, _ := json.Marshal(PlannedEffects{
			Placement:           ir.PlacementArchive,
			Folder:              ir.BinArchive,
			DestinationFolderID: "archive",
			Sender:              "vendor@example.com",
			Subject:             "4xx vs 5xx",
		})
		preJSON, _ := json.Marshal(PreActionState{ParentFolderID: "fld-inbox"})

		fg := newFakeGraph()
		fg.messages["perm-400"] = graph.MessageSummary{ID: "perm-400", ParentFolderID: "fld-inbox", InternetMessageID: "<perm-400@ex>"}
		fg.messages["trans-401"] = graph.MessageSummary{ID: "trans-401", ParentFolderID: "fld-inbox", InternetMessageID: "<trans-401@ex>"}
		fg.moveErrFn = func(_, msgID, _ string) error {
			if msgID == "perm-400" {
				return &graph.GraphError{Method: http.MethodPost, Path: "/messages/perm-400/move", Status: 400, Code: "ErrorInvalidRequest"}
			}
			return &graph.GraphError{Method: http.MethodPost, Path: "/messages/trans-401/move", Status: 401, Code: "InvalidAuthenticationToken"}
		}

		for _, id := range []string{"perm-400", "trans-401"} {
			if _, err := repo.CreateIntent(ctx, db.Intent{
				ImmutableMsgID:     id,
				WorkflowVersionID:  ver.ID,
				InternetMessageID:  "<" + id + "@ex>",
				PlannedEffectsJSON: plannedJSON,
				PreActionJSON:      preJSON,
				Status:             db.IntentMoving,
			}); err != nil {
				t.Fatal(err)
			}
		}

		logger, logBuf := newCaptureLogger()
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Logger: logger})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
			t.Fatalf("ReconcileOpenIntents: %v", err)
		}

		in400, err := repo.Intent(ctx, "perm-400", ver.ID)
		if err != nil || in400.Status != db.IntentOutcomeUnknown {
			t.Fatalf("expected permanent Graph 400 to close intent to outcome_unknown, got %+v err=%v", in400, err)
		}
		in401, err := repo.Intent(ctx, "trans-401", ver.ID)
		if err != nil || in401.Status != db.IntentMoving {
			t.Fatalf("expected Graph 401 auth error to keep intent open, got %+v err=%v", in401, err)
		}
		if !strings.Contains(logBuf.String(), "permanent_graph_400") {
			t.Fatalf("expected permanent_graph_400 reason in logs, got:\n%s", logBuf.String())
		}
	})
}

type chunkedDeltaGraph struct {
	*fakeGraph
	mu          sync.Mutex
	calls       []string
	failOnToken string
	failedOnce  bool
	chunks      map[string]graph.DeltaResult
}

func (g *chunkedDeltaGraph) DeltaInbox(_ context.Context, _ string, deltaLink string) (graph.DeltaResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, deltaLink)
	if g.failOnToken != "" && deltaLink == g.failOnToken && !g.failedOnce {
		g.failedOnce = true
		return graph.DeltaResult{}, &graph.GraphError{
			Method: http.MethodGet,
			Path:   "/v1.0/users/u1/mailFolders/Inbox/messages/delta",
			Status: http.StatusServiceUnavailable,
			Code:   "ServiceUnavailable",
		}
	}
	res, ok := g.chunks[deltaLink]
	if !ok {
		return graph.DeltaResult{}, fmt.Errorf("unexpected deltaLink %q", deltaLink)
	}
	return res, nil
}

func TestRunnerResumableNextLinkChunkConvergenceAndHistoricalSkip(t *testing.T) {
	t.Parallel()

	t.Run("converges_across_nextLink_chunks_and_skips_historical_mail_in_O1", func(t *testing.T) {
		d := openTestDB(t)
		wf, err := ir.Template("boss_jev")
		if err != nil {
			t.Fatal(err)
		}
		user, _ := seedUserAndVersion(t, d, false, wf)
		ctx := context.Background()

		// Historical messages before user.EnabledAt must be skipped without body/decider/move calls.
		hist1 := graph.MessageSummary{
			ID:                "hist-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<hist-1@vendor.example>",
			Subject:           "Old Receipt from 2024",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "billing@vendor.example"}},
			ReceivedDateTime:  user.EnabledAt.Add(-48 * time.Hour),
		}
		hist2 := graph.MessageSummary{
			ID:                "hist-2",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<hist-2@vendor.example>",
			Subject:           "Old Quote from 2025",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "sales@vendor.example"}},
			ReceivedDateTime:  user.EnabledAt.Add(-24 * time.Hour),
		}
		fresh := graph.MessageSummary{
			ID:                "fresh-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<fresh-1@vendor.example>",
			ConversationID:    "conv-fresh-1",
			Subject:           "New Receipt After Enable",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "billing@vendor.example"}},
			ReceivedDateTime:  user.EnabledAt.Add(2 * time.Minute),
		}

		base := newFakeGraph()
		base.messages[hist1.ID] = hist1
		base.messages[hist2.ID] = hist2
		base.messages[fresh.ID] = fresh
		base.bodies[fresh.ID] = "Paid receipt for your order."

		const (
			next1 = "https://graph.microsoft.com/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=51"
			next2 = "https://graph.microsoft.com/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=101"
			final = "https://graph.microsoft.com/v1.0/users/u1/mailFolders/Inbox/messages/delta?$deltatoken=done"
		)

		cg := &chunkedDeltaGraph{
			fakeGraph:   base,
			failOnToken: next1, // fail transiently on chunk 2 to prove chunk 1 progress is persisted & resumed!
			chunks: map[string]graph.DeltaResult{
				"": {
					Messages:          []graph.MessageSummary{hist1},
					NextLink:          next1,
					SelectFingerprint: graph.DeltaSelectFingerprint(),
				},
				next1: {
					Messages:          []graph.MessageSummary{hist2},
					NextLink:          next2,
					SelectFingerprint: graph.DeltaSelectFingerprint(),
				},
				next2: {
					Messages:          []graph.MessageSummary{fresh},
					DeltaLink:         final,
					SelectFingerprint: graph.DeltaSelectFingerprint(),
				},
			},
		}

		var deciderCalls atomic.Int32
		dec := &fakeDecider{
			fn: func(_ context.Context, _ decider.Request) (decider.Response, error) {
				deciderCalls.Add(1)
				return decider.Response{
					BucketID:   "b_receipts",
					Confidence: 0.95,
					Provider:   "fake",
					Model:      "fake-1",
				}, nil
			},
		}

		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: cg, Decider: dec})
		if err != nil {
			t.Fatal(err)
		}
		runner, err := NewRunner(RunnerConfig{
			DB:                 d,
			Graph:              cg,
			Executor:           exec,
			AllowEmptyCanaries: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Pass 1: chunk 1 succeeds and saves next1 into folder_deltas; chunk 2 hits transient 503.
		if err := runner.TriggerUser(ctx, user.ID); err == nil {
			t.Fatal("expected pass 1 to return transient 503 error on chunk 2")
		}
		storedMid, err := d.ForUser(user.ID).FolderDelta(ctx, "Inbox")
		if err != nil {
			t.Fatalf("FolderDelta after chunk 1: %v", err)
		}
		if storedMid.DeltaLink != next1 {
			t.Fatalf("expected intermediate NextLink %q persisted after chunk 1, got %q", next1, storedMid.DeltaLink)
		}

		// Pass 2: resumes directly at next1 (never re-fetches ""), finishes next2 -> final DeltaLink.
		if err := runner.TriggerUser(ctx, user.ID); err != nil {
			t.Fatalf("pass 2 TriggerUser: %v", err)
		}
		storedFinal, err := d.ForUser(user.ID).FolderDelta(ctx, "Inbox")
		if err != nil {
			t.Fatalf("FolderDelta after convergence: %v", err)
		}
		if storedFinal.DeltaLink != final {
			t.Fatalf("expected final DeltaLink %q, got %q", final, storedFinal.DeltaLink)
		}

		cg.mu.Lock()
		gotCalls := append([]string(nil), cg.calls...)
		cg.mu.Unlock()
		wantCalls := []string{"", next1, next1, next2}
		if strings.Join(gotCalls, "|") != strings.Join(wantCalls, "|") {
			t.Fatalf("DeltaInbox cursor progression = %v, want %v", gotCalls, wantCalls)
		}

		// Only fresh-1 was sorted; hist-1 & hist-2 caused zero body fetches, zero decider calls, zero moves.
		if got := deciderCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 decider call (for fresh-1 only), got %d", got)
		}
		if len(base.bodyCalls) != 1 || base.bodyCalls[0] != "fresh-1" {
			t.Fatalf("expected body fetch only for fresh-1, got %v", base.bodyCalls)
		}
		if len(base.moveCalls) != 1 || base.moveCalls[0].MessageID != "fresh-1" {
			t.Fatalf("expected move only for fresh-1, got %+v", base.moveCalls)
		}
		decs, err := d.ForUser(user.ID).ListDecisions(ctx, db.DecisionQuery{Limit: 10})
		if err != nil || len(decs) != 1 || decs[0].ImmutableMsgID != "fresh-1" {
			t.Fatalf("expected 1 decision for fresh-1, got %+v err=%v", decs, err)
		}
	})

	t.Run("errors_cleanly_if_nextLink_does_not_advance", func(t *testing.T) {
		d := openTestDB(t)
		wf, err := ir.Template("boss_jev")
		if err != nil {
			t.Fatal(err)
		}
		user, _ := seedUserAndVersion(t, d, false, wf)
		ctx := context.Background()

		const stuck = "https://graph.microsoft.com/v1.0/users/u1/mailFolders/Inbox/messages/delta?page=stuck"
		cg := &chunkedDeltaGraph{
			fakeGraph: newFakeGraph(),
			chunks: map[string]graph.DeltaResult{
				"":    {NextLink: stuck, SelectFingerprint: graph.DeltaSelectFingerprint()},
				stuck: {NextLink: stuck, SelectFingerprint: graph.DeltaSelectFingerprint()},
			},
		}
		exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: cg})
		if err != nil {
			t.Fatal(err)
		}
		runner, err := NewRunner(RunnerConfig{
			DB:                 d,
			Graph:              cg,
			Executor:           exec,
			AllowEmptyCanaries: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.TriggerUser(ctx, user.ID); err == nil || !strings.Contains(err.Error(), "did not advance") {
			t.Fatalf("expected non-advancing nextLink error, got %v", err)
		}
	})
}

func TestExecutorJiraIncludeBodyBypassesDeciderCachedBodyAndFetchesFull128K(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Jira Full Body",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "d_ai",
			Nodes: map[ir.NodeID]*ir.Node{
				"d_ai": {
					ID: "d_ai", Type: ir.TypeDecider, Title: "Is incident?",
					Decider: &ir.Decider{
						Mode:        ir.ModeYesNo,
						Question:    "Is this an incident?",
						YesCriteria: "Outage report",
						NoCriteria:  "Normal email",
						Threshold:   50,
						YesNextID:   "n_jira",
						NoNextID:    "n_keep",
					},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Create Jira Incident",
					Integration: &ir.Integration{
						ConnectionID:    connIDs[0],
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
					},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
	})

	const tailMarker = "TAIL_MARKER_BEYOND_4000_RUNES_99182"
	longBody := strings.Repeat("A", 5000) + tailMarker

	fg := newFakeGraph()
	fg.bodies["msg-long-ai-jira"] = longBody

	var deciderSawBody string
	fd := &fakeDecider{
		fn: func(_ context.Context, req decider.Request) (decider.Response, error) {
			deciderSawBody = req.Email.BodyPreview
			return decider.Response{Probability: 0.95, Provider: "fake", Model: "fake-1"}, nil
		},
	}

	exec, err := NewExecutor(ExecutorConfig{
		DB:         d,
		Graph:      fg,
		Decider:    fd,
		Keystore:   ks,
		AllowsBody: func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                "msg-long-ai-jira",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<long-ai-jira@example.com>",
		ConversationID:    "conv-long-ai-jira",
		Subject:           "Production outage details",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "ops@vendor.example"}},
		BodyPreview:       "Short preview",
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	if strings.Contains(deciderSawBody, tailMarker) {
		t.Fatal("precondition failed: decider cachedBody should be capped at 4,000 runes")
	}

	var sawFull128K bool
	for _, c := range fg.messageBodyCalls {
		if c.MessageID == msg.ID && c.MaxRunes == 128000 && !c.UniqueOnly {
			sawFull128K = true
		}
	}
	if !sawFull128K {
		t.Fatalf("expected GetMessageBody(msg, 128000, false) bypassing decider cachedBody, got calls: %+v", fg.messageBodyCalls)
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 1 {
		t.Fatalf("expected 1 Jira delivery, got %d", len(dels))
	}
	pl := decryptDeliveryPayload(t, ks, dels[0])
	if !pl.AllowBody || !strings.Contains(pl.Email.Body, tailMarker) {
		t.Fatalf("Jira payload did not receive full >4,000-rune body (AllowBody=%v, body len=%d)", pl.AllowBody, len(pl.Email.Body))
	}
}

func TestExecutorProviderScopedAllowsBodyFetchesForJiraAndStripsForSlack(t *testing.T) {
	t.Parallel()

	t.Run("jira_allowed_slack_denied", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{
				Provider:          "jira",
				Name:              "Ops Jira",
				ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
				SecretsCiphertext: []byte("enc-jira"),
			},
			{
				Provider:          "slack",
				Name:              "Ops Slack",
				ConfigJSON:        []byte(`{"origin":"https://hooks.slack.com"}`),
				SecretsCiphertext: []byte("enc-slack"),
			},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_and",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_and": {
						ID: "n_and", Type: ir.TypeAnd, Title: "Jira + Slack",
						And: &ir.And{Branches: []ir.AndBranch{
							{ID: "b1", Label: "Jira", NextID: "n_jira"},
							{ID: "b2", Label: "Slack", NextID: "n_slack"},
						}},
					},
					"n_jira": {
						ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira",
						Integration: &ir.Integration{
							ConnectionID: connIDs[0],
							IncludeBody:  true,
							Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
						},
					},
					"n_slack": {
						ID: "n_slack", Type: ir.TypeIntegration, Title: "Slack",
						Integration: &ir.Integration{
							ConnectionID:    connIDs[1],
							MessageTemplate: "{{body}}",
							IncludeBody:     true,
						},
					},
				},
			}
		})

		const fullBodyCanary = "FULL_BODY_ONLY_FOR_JIRA_CANARY_7766"
		fg := newFakeGraph()
		fg.bodies["msg-scoped-1"] = strings.Repeat("J", 4200) + fullBodyCanary

		exec, err := NewExecutor(ExecutorConfig{
			DB:         d,
			Graph:      fg,
			Keystore:   ks,
			AllowsBody: func(providerID string) bool { return providerID == "jira" },
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := graph.MessageSummary{
			ID:                "msg-scoped-1",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<scoped-1@example.com>",
			ConversationID:    "conv-scoped-1",
			Subject:           "Scoped body policy",
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "customer@example.com"}},
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}

		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 2 {
			t.Fatalf("expected 2 deliveries, got %d", len(dels))
		}
		for _, dl := range dels {
			pl := decryptDeliveryPayload(t, ks, dl)
			switch dl.NodeID {
			case "n_jira":
				if !pl.AllowBody || !strings.Contains(pl.Email.Body, fullBodyCanary) {
					t.Fatalf("Jira delivery should receive full body: AllowBody=%v bodyLen=%d", pl.AllowBody, len(pl.Email.Body))
				}
			case "n_slack":
				if pl.AllowBody || pl.Email.Body != "" {
					t.Fatalf("Slack delivery must receive empty body when AllowsBody(\"slack\")=false: AllowBody=%v body=%q", pl.AllowBody, pl.Email.Body)
				}
			default:
				t.Fatalf("unexpected delivery node %q", dl.NodeID)
			}
		}
	})

	t.Run("nil_AllowsBody_fails_closed_for_all_providers", func(t *testing.T) {
		d := openTestDB(t)
		ks := newTestKeystore(t)
		ctx := context.Background()

		user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
			{
				Provider:          "jira",
				Name:              "Ops Jira",
				ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
				SecretsCiphertext: []byte("enc-jira"),
			},
		}, func(connIDs []string) *ir.Workflow {
			return &ir.Workflow{
				IRVersion: ir.Version,
				RootID:    "n_jira",
				Nodes: map[ir.NodeID]*ir.Node{
					"n_jira": {
						ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira",
						Integration: &ir.Integration{
							ConnectionID: connIDs[0],
							IncludeBody:  true,
							Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"},
						},
					},
				},
			}
		})

		fg := newFakeGraph()
		fg.bodies["msg-nil-ab"] = "MUST_NOT_FETCH_WHEN_NIL"
		exec, err := NewExecutor(ExecutorConfig{
			DB:         d,
			Graph:      fg,
			Keystore:   ks,
			AllowsBody: nil,
		})
		if err != nil {
			t.Fatal(err)
		}

		msg := graph.MessageSummary{
			ID:                "msg-nil-ab",
			ParentFolderID:    "fld-inbox",
			InternetMessageID: "<nil-ab@example.com>",
			Subject:           "Nil AllowsBody",
			ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
		}
		fg.messages[msg.ID] = msg

		if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
			t.Fatalf("ProcessMessage: %v", err)
		}
		if len(fg.bodyCalls) != 0 || len(fg.messageBodyCalls) != 0 {
			t.Fatalf("nil AllowsBody must fetch 0 bodies, got bodyCalls=%v msgBodyCalls=%+v", fg.bodyCalls, fg.messageBodyCalls)
		}
		dels := listAllUserDeliveries(t, d, user.ID)
		if len(dels) != 1 {
			t.Fatalf("expected 1 delivery, got %d", len(dels))
		}
		pl := decryptDeliveryPayload(t, ks, dels[0])
		if pl.AllowBody || pl.Email.Body != "" {
			t.Fatalf("nil AllowsBody must set AllowBody=false and empty Body: %+v", pl)
		}
	})
}

func TestExecutorSameSweepTwoEmailKnownThreadFollowUpPopulatesBodyAndUniqueBody(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Threaded Jira",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_known",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "r_outage"},
				},
				"r_outage": {
					ID: "r_outage", Type: ir.TypeRule, Title: "Outage rule",
					Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "outage", YesNextID: "n_jira", NoNextID: "n_keep"},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Create Threaded Ticket",
					Integration: &ir.Integration{
						ConnectionID:    connIDs[0],
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params:          map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
	})

	fg := newFakeGraph()
	fg.bodies["msg-sweep-1"] = "Initial outage description."
	fg.bodies["msg-sweep-2"] = "Here is the update.\n> Initial outage description."
	fg.uniqueBodies["msg-sweep-2"] = "Here is the update."

	exec, err := NewExecutor(ExecutorConfig{
		DB:         d,
		Graph:      fg,
		Keystore:   ks,
		AllowsBody: func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}

	const convID = "conv-same-sweep-1"
	after := time.Now().UTC().Add(time.Minute)

	// Email #1 creates the initial threaded Jira delivery (no Dispatcher has run yet!).
	msg1 := graph.MessageSummary{
		ID:                "msg-sweep-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<sweep-root-1@example.com>",
		ConversationID:    convID,
		Subject:           "Database outage in prod",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "alice@example.com"}},
		BodyPreview:       "Initial outage description.",
		ReceivedDateTime:  after,
	}
	fg.messages[msg1.ID] = msg1

	// Email #2 arrives in the SAME sweep with In-Reply-To matching Email #1 and a subject that does NOT match "outage".
	msg2 := graph.MessageSummary{
		ID:                "msg-sweep-2",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<sweep-reply-2@example.com>",
		ConversationID:    convID,
		Subject:           "Re: Follow-up details",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "bob@example.com"}},
		BodyPreview:       "Here is the update.",
		ReceivedDateTime:  after.Add(10 * time.Second),
		InternetMessageHeaders: []graph.InternetMessageHeader{
			{Name: "In-Reply-To", Value: "<sweep-root-1@example.com>"},
		},
	}
	fg.messages[msg2.ID] = msg2

	if err := exec.ProcessMessage(ctx, user, ver, msg1, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage(msg1): %v", err)
	}
	if err := exec.ProcessMessage(ctx, user, ver, msg2, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage(msg2): %v", err)
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 2 {
		t.Fatalf("expected 2 deliveries across same-sweep root + reply, got %d (%+v)", len(dels), dels)
	}

	byMsg := make(map[string]db.IntegrationDelivery, 2)
	for _, dl := range dels {
		byMsg[dl.ImmutableMsgID] = dl
	}

	dl1 := byMsg["msg-sweep-1"]
	if dl1.NodeID != "n_jira" || dl1.ConversationID != convID {
		t.Fatalf("Email #1 delivery = node:%q conv:%q, want n_jira / %q", dl1.NodeID, dl1.ConversationID, convID)
	}

	dl2 := byMsg["msg-sweep-2"]
	if dl2.NodeID != "n_jira" || dl2.ConversationID != convID {
		t.Fatalf("Email #2 follow-up delivery = node:%q conv:%q, want n_jira / %q", dl2.NodeID, dl2.ConversationID, convID)
	}

	pl2 := decryptDeliveryPayload(t, ks, dl2)
	if pl2.Email.ConversationID != convID || pl2.Email.InternetMessageID != "<sweep-reply-2@example.com>" {
		t.Fatalf("Email #2 payload metadata = conv:%q imid:%q", pl2.Email.ConversationID, pl2.Email.InternetMessageID)
	}
	if pl2.Email.Body != "Here is the update.\n> Initial outage description." {
		t.Fatalf("Email #2 payload.Email.Body = %q, want full body", pl2.Email.Body)
	}
	if pl2.Email.UniqueBody != "Here is the update." {
		t.Fatalf("Email #2 payload.Email.UniqueBody = %q, want unique reply body", pl2.Email.UniqueBody)
	}

	var sawFull2, sawUnique2 bool
	for _, c := range fg.messageBodyCalls {
		if c.MessageID == "msg-sweep-2" && c.MaxRunes == 128000 && !c.UniqueOnly {
			sawFull2 = true
		}
		if c.MessageID == "msg-sweep-2" && c.MaxRunes == 128000 && c.UniqueOnly {
			sawUnique2 = true
		}
	}
	if !sawFull2 || !sawUnique2 {
		t.Fatalf("expected GetMessageBody(msg-sweep-2, 128000, false) AND (true), got %+v", fg.messageBodyCalls)
	}
}

func TestExecutorNonThreadedJiraAndSlackStoreEmptyConversationIDOnDeliveries(t *testing.T) {
	t.Parallel()

	d, dbPath := openTestDBWithPath(t)
	ro := openReadOnlySQL(t, dbPath)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Non-Threaded Jira",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
		{
			Provider:          "slack",
			Name:              "Ops Slack",
			ConfigJSON:        []byte(`{"origin":"https://hooks.slack.com"}`),
			SecretsCiphertext: []byte("enc-slack"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Jira (no thread) + Slack",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Jira", NextID: "n_jira"},
						{ID: "b2", Label: "Slack", NextID: "n_slack"},
					}},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira",
					Integration: &ir.Integration{
						ConnectionID: connIDs[0],
						IncludeBody:  true,
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task"}, // thread_comments omitted
					},
				},
				"n_slack": {
					ID: "n_slack", Type: ir.TypeIntegration, Title: "Slack",
					Integration: &ir.Integration{
						ConnectionID: connIDs[1],
						IncludeBody:  true,
					},
				},
			},
		}
	})

	fg := newFakeGraph()
	fg.bodies["msg-non-threaded-1"] = "Full non-threaded body"
	fg.uniqueBodies["msg-non-threaded-1"] = "Should not fetch unique body"
	exec, err := NewExecutor(ExecutorConfig{
		DB:         d,
		Graph:      fg,
		Keystore:   ks,
		AllowsBody: func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                "msg-non-threaded-1",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<non-threaded-1@example.com>",
		ConversationID:    "conv-must-not-be-stored-on-delivery",
		Subject:           "Non-threaded event",
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	for _, c := range fg.messageBodyCalls {
		if c.UniqueOnly {
			t.Fatalf("non-threaded Jira/Slack must not call GetMessageBody with uniqueOnly=true, got calls: %+v", fg.messageBodyCalls)
		}
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 2 {
		t.Fatalf("expected 2 deliveries, got %d", len(dels))
	}
	for _, dl := range dels {
		if dl.ConversationID != "" {
			t.Fatalf("delivery %s (%s) ConversationID = %q, want empty string", dl.ID, dl.NodeID, dl.ConversationID)
		}
		pl := decryptDeliveryPayload(t, ks, dl)
		if pl.Email.UniqueBody != "" {
			t.Fatalf("non-threaded delivery %s unexpectedly populated UniqueBody = %q", dl.NodeID, pl.Email.UniqueBody)
		}
		var rawConv string
		if err := ro.QueryRowContext(ctx, `SELECT conversation_id FROM integration_deliveries WHERE id = ?`, dl.ID).Scan(&rawConv); err != nil {
			t.Fatalf("query conversation_id(%s): %v", dl.ID, err)
		}
		if rawConv != "" {
			t.Fatalf("SQLite integration_deliveries.conversation_id(%s) = %q, want empty string", dl.ID, rawConv)
		}
	}
}

func TestExecutorSubjectOnlyReplyWithoutMatchingHeadersDoesNotTriggerJiraFollowUp(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Threaded Jira",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_known",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "r_trigger"},
				},
				"r_trigger": {
					ID: "r_trigger", Type: ir.TypeRule, Title: "Create trigger",
					Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "CREATE-TICKET", YesNextID: "n_jira", NoNextID: "n_keep"},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Threaded Jira",
					Integration: &ir.Integration{
						ConnectionID: connIDs[0],
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
	})

	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{DB: d, Graph: fg, Keystore: ks})
	if err != nil {
		t.Fatal(err)
	}

	const convID = "conv-subject-collision-1"
	after := time.Now().UTC().Add(time.Minute)

	rootMsg := graph.MessageSummary{
		ID:                "msg-subj-root",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<subj-root@example.com>",
		ConversationID:    convID,
		Subject:           "CREATE-TICKET: Weekly status",
		ReceivedDateTime:  after,
	}
	fg.messages[rootMsg.ID] = rootMsg
	if err := exec.ProcessMessage(ctx, user, ver, rootMsg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage(root): %v", err)
	}

	// Same ConversationID (as Exchange groups by subject), NO In-Reply-To / References headers.
	noHeaderReply := graph.MessageSummary{
		ID:                "msg-subj-nohdr",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<subj-nohdr@example.com>",
		ConversationID:    convID,
		Subject:           "Re: Weekly status",
		ReceivedDateTime:  after.Add(time.Minute),
	}
	fg.messages[noHeaderReply.ID] = noHeaderReply
	if err := exec.ProcessMessage(ctx, user, ver, noHeaderReply, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage(noHeaderReply): %v", err)
	}

	// Same ConversationID, non-matching In-Reply-To header.
	wrongHeaderReply := graph.MessageSummary{
		ID:                "msg-subj-wronghdr",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<subj-wronghdr@example.com>",
		ConversationID:    convID,
		Subject:           "Re: Weekly status",
		ReceivedDateTime:  after.Add(2 * time.Minute),
		InternetMessageHeaders: []graph.InternetMessageHeader{
			{Name: "In-Reply-To", Value: "<unrelated-message-id@example.com>"},
		},
	}
	fg.messages[wrongHeaderReply.ID] = wrongHeaderReply
	if err := exec.ProcessMessage(ctx, user, ver, wrongHeaderReply, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage(wrongHeaderReply): %v", err)
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 1 || dels[0].ImmutableMsgID != "msg-subj-root" {
		t.Fatalf("subject-only reply without matching In-Reply-To/References must not trigger Jira follow-up, got deliveries: %+v", dels)
	}
}

func TestExecutorDisableThreadCommentsSuppressesKnownThreadJiraFollowUp(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Threaded Jira",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_known",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "r_trigger"},
				},
				"r_trigger": {
					ID: "r_trigger", Type: ir.TypeRule, Title: "Create trigger",
					Rule: &ir.Rule{Field: ir.FieldSubjectContains, Value: "CREATE-TICKET", YesNextID: "n_jira", NoNextID: "n_keep"},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Threaded Jira",
					Integration: &ir.Integration{
						ConnectionID: connIDs[0],
						Params:       map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
				"n_keep": {
					ID: "n_keep", Type: ir.TypeAction, Title: "Keep Inbox",
					Action: &ir.Action{Placement: ir.PlacementKeepInbox},
				},
			},
		}
	})

	fg := newFakeGraph()
	exec, err := NewExecutor(ExecutorConfig{
		DB:                    d,
		Graph:                 fg,
		Keystore:              ks,
		DisableThreadComments: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	const convID = "conv-disable-tc-1"
	after := time.Now().UTC().Add(time.Minute)

	rootMsg := graph.MessageSummary{
		ID:                "msg-dtc-root",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<dtc-root@example.com>",
		ConversationID:    convID,
		Subject:           "CREATE-TICKET: Kill switch",
		ReceivedDateTime:  after,
	}
	fg.messages[rootMsg.ID] = rootMsg
	if err := exec.ProcessMessage(ctx, user, ver, rootMsg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage(root): %v", err)
	}

	replyMsg := graph.MessageSummary{
		ID:                "msg-dtc-reply",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<dtc-reply@example.com>",
		ConversationID:    convID,
		Subject:           "Re: Kill switch",
		ReceivedDateTime:  after.Add(time.Minute),
		InternetMessageHeaders: []graph.InternetMessageHeader{
			{Name: "In-Reply-To", Value: "<dtc-root@example.com>"},
		},
	}
	fg.messages[replyMsg.ID] = replyMsg
	if err := exec.ProcessMessage(ctx, user, ver, replyMsg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage(reply): %v", err)
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 1 || dels[0].ImmutableMsgID != "msg-dtc-root" {
		t.Fatalf("DisableThreadComments=true must suppress known_thread Jira follow-up, got deliveries: %+v", dels)
	}
}

func TestExecutorPostMoveRotatedFinalIDUsedForJiraFullBodyFetch(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Jira Archive Rotate",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_and",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_and": {
					ID: "n_and", Type: ir.TypeAnd, Title: "Archive + Jira",
					And: &ir.And{Branches: []ir.AndBranch{
						{ID: "b1", Label: "Archive", NextID: "n_arch"},
						{ID: "b2", Label: "Jira", NextID: "n_jira"},
					}},
				},
				"n_arch": {
					ID: "n_arch", Type: ir.TypeAction, Title: "Archive",
					Action: &ir.Action{Placement: ir.PlacementArchive},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira Full Body",
					Integration: &ir.Integration{
						ConnectionID:    connIDs[0],
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
					},
				},
			},
		}
	})

	const (
		origID      = "msg-rot-body"
		rotatedID   = "msg-rot-body-arch-1"
		bodyCanary  = "ROTATED_FINAL_ID_FULL_BODY_CANARY_5544"
		wrongCanary = "WRONG_PRE_MOVE_ID_BODY_MUST_NOT_USE"
	)

	fg := newFakeGraph()
	fg.rotateOnArchive = true
	fg.bodies[origID] = wrongCanary
	fg.bodies[rotatedID] = strings.Repeat("R", 4500) + bodyCanary

	exec, err := NewExecutor(ExecutorConfig{
		DB:         d,
		Graph:      fg,
		Keystore:   ks,
		AllowsBody: func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                origID,
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<rot-body@example.com>",
		ConversationID:    "conv-rot-body",
		Subject:           "Archive with ID rotation",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "vendor@example.com"}},
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	if len(fg.messageBodyCalls) == 0 {
		t.Fatal("expected GetMessageBody called for Jira IncludeBody after Archive move")
	}
	var sawRotated bool
	for _, c := range fg.messageBodyCalls {
		if c.MessageID == origID {
			t.Fatalf("INV-2 violation: GetMessageBody called with pre-move ID %q instead of rotated finalID %q", origID, rotatedID)
		}
		if c.MessageID == rotatedID && c.MaxRunes == 128000 && !c.UniqueOnly {
			sawRotated = true
		}
	}
	if !sawRotated {
		t.Fatalf("expected GetMessageBody(%q, 128000, false), got calls: %+v", rotatedID, fg.messageBodyCalls)
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 1 {
		t.Fatalf("expected 1 Jira delivery, got %d", len(dels))
	}
	pl := decryptDeliveryPayload(t, ks, dels[0])
	if !strings.Contains(pl.Email.Body, bodyCanary) || strings.Contains(pl.Email.Body, wrongCanary) {
		t.Fatalf("Jira payload body did not come from rotated finalID (len=%d)", len(pl.Email.Body))
	}
}

func TestExecutorJiraFullBodyTransientTransportErrorDoesNotCommitEmptyIntentDone(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Ops Jira",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_jira",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Jira Full Body",
					Integration: &ir.Integration{
						ConnectionID:    connIDs[0],
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params:          map[string]string{"project_key": "OPS", "issue_type": "Task"},
					},
				},
			},
		}
	})

	const bodyCanary = "FULL_BODY_AFTER_TRANSIENT_RECOVERY_9911"
	fg := newFakeGraph()
	fg.bodies["msg-transient-body"] = bodyCanary
	fg.getBodyErr = fmt.Errorf("graph: GET /users/u/messages/msg-transient-body transport failure: %w", graph.ErrTransientTransport)

	exec, err := NewExecutor(ExecutorConfig{
		DB:         d,
		Graph:      fg,
		Keystore:   ks,
		AllowsBody: func(providerID string) bool { return providerID == "jira" },
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                "msg-transient-body",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<transient-body@example.com>",
		ConversationID:    "conv-transient-body",
		Subject:           "Transient transport on body fetch",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "user@example.com"}},
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	repo := d.ForUser(user.ID)
	procErr := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"})
	if procErr != nil && !errors.Is(procErr, graph.ErrTransientTransport) {
		t.Fatalf("ProcessMessage returned unexpected error: %v", procErr)
	}

	intent, err := repo.Intent(ctx, msg.ID, ver.ID)
	if err != nil {
		t.Fatalf("expected open intent after transient GetMessageBody error, got err=%v", err)
	}
	if intent.Status == db.IntentDone {
		t.Fatalf("transient GetMessageBody error must NOT silently commit IntentDone with empty body (status=%s)", intent.Status)
	}
	if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
		t.Fatalf("transient GetMessageBody error must enqueue 0 deliveries, got %d (%+v)", len(dels), dels)
	}
	if procErr == nil {
		fail, fErr := repo.Failure(ctx, FailureScopeInbox, msg.ID)
		if fErr != nil || fail.Kind != db.FailureDeferred {
			t.Fatalf("expected deferred failure recorded when ProcessMessage defers outage, got fail=%+v err=%v", fail, fErr)
		}
	}

	// ReconcileOpenIntents while GetMessageBody still fails with ErrTransientTransport must return the error and keep intent open.
	recErr := exec.ReconcileOpenIntents(ctx, user)
	if !errors.Is(recErr, graph.ErrTransientTransport) {
		t.Fatalf("ReconcileOpenIntents err = %v, want errors.Is(_, graph.ErrTransientTransport)", recErr)
	}
	intentAfterRec, err := repo.Intent(ctx, msg.ID, ver.ID)
	if err != nil || intentAfterRec.Status == db.IntentDone {
		t.Fatalf("ReconcileOpenIntents must keep intent open on ErrTransientTransport, got intent=%+v err=%v", intentAfterRec, err)
	}
	if dels := listAllUserDeliveries(t, d, user.ID); len(dels) != 0 {
		t.Fatalf("expected still 0 deliveries while GetMessageBody fails, got %d", len(dels))
	}

	// Once transport recovers, ReconcileOpenIntents completes the intent with the full body intact.
	fg.getBodyErr = nil
	if err := exec.ReconcileOpenIntents(ctx, user); err != nil {
		t.Fatalf("ReconcileOpenIntents after transport recovery: %v", err)
	}
	intentDone, err := repo.Intent(ctx, msg.ID, ver.ID)
	if err != nil || intentDone.Status != db.IntentDone {
		t.Fatalf("expected IntentDone after recovery, got %+v err=%v", intentDone, err)
	}
	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 1 {
		t.Fatalf("expected 1 delivery after recovery, got %d", len(dels))
	}
	pl := decryptDeliveryPayload(t, ks, dels[0])
	if pl.Email.Body != bodyCanary {
		t.Fatalf("recovered delivery body = %q, want %q", pl.Email.Body, bodyCanary)
	}
}

func TestExecutorDisableThreadCommentsSkipsUniqueBodyAndStoresEmptyConversationID(t *testing.T) {
	t.Parallel()

	d, dbPath := openTestDBWithPath(t)
	ro := openReadOnlySQL(t, dbPath)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, ver, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Threaded Jira KillSwitch",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "n_jira",
			Nodes: map[ir.NodeID]*ir.Node{
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Threaded Jira",
					Integration: &ir.Integration{
						ConnectionID:    connIDs[0],
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params:          map[string]string{"project_key": "OPS", "issue_type": "Task", "thread_comments": "1"},
					},
				},
			},
		}
	})

	fg := newFakeGraph()
	fg.bodies["msg-dtc-body"] = "Full email body while thread comments disabled"
	fg.uniqueBodies["msg-dtc-body"] = "Unique body must not be fetched"

	exec, err := NewExecutor(ExecutorConfig{
		DB:                    d,
		Graph:                 fg,
		Keystore:              ks,
		AllowsBody:            func(providerID string) bool { return providerID == "jira" },
		DisableThreadComments: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := graph.MessageSummary{
		ID:                "msg-dtc-body",
		ParentFolderID:    "fld-inbox",
		InternetMessageID: "<dtc-body@example.com>",
		ConversationID:    "conv-dtc-must-not-persist",
		Subject:           "Kill switch full body",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "alice@example.com"}},
		ReceivedDateTime:  time.Now().UTC().Add(time.Minute),
	}
	fg.messages[msg.ID] = msg

	if err := exec.ProcessMessage(ctx, user, ver, msg, ProcessOptions{Source: "delta"}); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	var sawFull bool
	for _, c := range fg.messageBodyCalls {
		if c.UniqueOnly {
			t.Fatalf("DisableThreadComments=true must skip uniqueOnly=true GetMessageBody call, got calls: %+v", fg.messageBodyCalls)
		}
		if c.MessageID == msg.ID && !c.UniqueOnly {
			sawFull = true
		}
	}
	if !sawFull {
		t.Fatalf("expected full body GetMessageBody(uniqueOnly=false) still called for Jira IncludeBody, got calls: %+v", fg.messageBodyCalls)
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 1 {
		t.Fatalf("expected 1 delivery, got %d", len(dels))
	}
	if dels[0].ConversationID != "" {
		t.Fatalf("DisableThreadComments=true must leave delivery ConversationID empty, got %q", dels[0].ConversationID)
	}
	var rawConv string
	if err := ro.QueryRowContext(ctx, `SELECT conversation_id FROM integration_deliveries WHERE id = ?`, dels[0].ID).Scan(&rawConv); err != nil {
		t.Fatalf("query conversation_id: %v", err)
	}
	if rawConv != "" {
		t.Fatalf("SQLite integration_deliveries.conversation_id = %q, want empty string", rawConv)
	}

	pl := decryptDeliveryPayload(t, ks, dels[0])
	if pl.Email.Body != "Full email body while thread comments disabled" {
		t.Fatalf("payload.Email.Body = %q, want full body", pl.Email.Body)
	}
	if pl.Email.UniqueBody != "" {
		t.Fatalf("DisableThreadComments=true must leave payload.Email.UniqueBody empty, got %q", pl.Email.UniqueBody)
	}
}

func TestRunnerDeltaChunkProcessesMessagesOldestFirstByReceivedDateTime(t *testing.T) {
	t.Parallel()

	d := openTestDB(t)
	ks := newTestKeystore(t)
	ctx := context.Background()

	user, _, _ := seedUserWithConnections(t, d, false, []db.CreateConnectionInput{
		{
			Provider:          "jira",
			Name:              "Threaded Jira",
			ConfigJSON:        []byte(`{"site_host":"nucleix.atlassian.net","origin":"https://nucleix.atlassian.net"}`),
			SecretsCiphertext: []byte("enc-jira"),
		},
	}, func(connIDs []string) *ir.Workflow {
		return &ir.Workflow{
			IRVersion: ir.Version,
			RootID:    "r_known",
			Nodes: map[ir.NodeID]*ir.Node{
				"r_known": {
					ID: "r_known", Type: ir.TypeRule, Title: "Known thread",
					Rule: &ir.Rule{Field: ir.FieldKnownThread, YesNextID: "", NoNextID: "n_jira"},
				},
				"n_jira": {
					ID: "n_jira", Type: ir.TypeIntegration, Title: "Create Threaded Jira Ticket",
					Integration: &ir.Integration{
						ConnectionID:    connIDs[0],
						TitleTemplate:   "{{subject}}",
						MessageTemplate: "{{body_preview}}",
						IncludeBody:     true,
						Params: map[string]string{
							"project_key":     "OPS",
							"issue_type":      "Task",
							"thread_comments": "1",
						},
					},
				},
			},
		}
	})

	const convID = "conv-delta-oldest-first-1"
	t0 := user.EnabledAt.Add(1 * time.Minute)
	t2 := t0.Add(2 * time.Minute)

	parentMsg := graph.MessageSummary{
		ID:                "msg-delta-parent",
		ParentFolderID:    "fld-inbox",
		IsRead:            false,
		InternetMessageID: "<delta-parent@example.com>",
		ConversationID:    convID,
		Subject:           "Production outage",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "alice@example.com"}},
		BodyPreview:       "Initial outage report.",
		ReceivedDateTime:  t0,
	}
	replyMsg := graph.MessageSummary{
		ID:                "msg-delta-reply",
		ParentFolderID:    "fld-inbox",
		IsRead:            false,
		InternetMessageID: "<delta-reply@example.com>",
		ConversationID:    convID,
		Subject:           "Re: Production outage",
		From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Address: "bob@example.com"}},
		BodyPreview:       "Follow-up diagnostics.",
		ReceivedDateTime:  t2,
		InternetMessageHeaders: []graph.InternetMessageHeader{
			{Name: "In-Reply-To", Value: "<delta-parent@example.com>"},
		},
	}

	fg := newFakeGraph()
	fg.messages[parentMsg.ID] = parentMsg
	fg.messages[replyMsg.ID] = replyMsg
	fg.bodies[parentMsg.ID] = "Initial outage report full body."
	fg.bodies[replyMsg.ID] = "Follow-up diagnostics.\n> Initial outage report full body."
	fg.uniqueBodies[replyMsg.ID] = "Follow-up diagnostics."
	// Return Reply (T+2m) BEFORE Parent (T+0m) to reproduce Graph delta reverse chronological ordering.
	fg.deltaMsgs = []graph.MessageSummary{replyMsg, parentMsg}

	exec, err := NewExecutor(ExecutorConfig{
		DB:         d,
		Graph:      fg,
		Keystore:   ks,
		AllowsBody: func(providerID string) bool { return providerID == "jira" },
	})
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

	if err := runner.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	decs, err := d.ForUser(user.ID).ListDecisions(ctx, db.DecisionQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	if len(decs) != 2 {
		t.Fatalf("expected 2 decisions, got %d (%+v)", len(decs), decs)
	}
	decByMsg := make(map[string]db.Decision, 2)
	for _, dc := range decs {
		decByMsg[dc.ImmutableMsgID] = dc
	}
	parentDec, okP := decByMsg[parentMsg.ID]
	replyDec, okR := decByMsg[replyMsg.ID]
	if !okP || !okR {
		t.Fatalf("missing decision(s): parent=%v reply=%v", okP, okR)
	}
	if parentDec.ID >= replyDec.ID {
		t.Fatalf("expected Parent processed before Reply (parent decision_id=%d < reply decision_id=%d)", parentDec.ID, replyDec.ID)
	}

	var parentTrace, replyTrace engine.Result
	if err := json.Unmarshal(parentDec.TraceJSON, &parentTrace); err != nil {
		t.Fatalf("unmarshal parent TraceJSON: %v", err)
	}
	if err := json.Unmarshal(replyDec.TraceJSON, &replyTrace); err != nil {
		t.Fatalf("unmarshal reply TraceJSON: %v", err)
	}
	if len(parentTrace.Steps) < 2 || parentTrace.Steps[0].NodeID != "r_known" || parentTrace.Steps[0].BranchID != ir.BranchNo {
		t.Fatalf("expected Parent to take r_known No branch -> Jira create, got steps=%+v", parentTrace.Steps)
	}
	if len(parentTrace.Effects.Integrations) != 1 || parentTrace.Effects.Integrations[0].NodeID != "n_jira" || parentTrace.Effects.Integrations[0].FollowThread {
		t.Fatalf("expected Parent PlannedIntegration n_jira with FollowThread=false, got %+v", parentTrace.Effects.Integrations)
	}
	if len(replyTrace.Steps) < 2 || replyTrace.Steps[0].NodeID != "r_known" || replyTrace.Steps[0].BranchID != ir.BranchYes ||
		replyTrace.Steps[1].NodeID != "n_jira" || replyTrace.Steps[1].BranchID != engine.BranchFollowThread {
		t.Fatalf("expected Reply to match r_known Yes -> follow_thread on n_jira, got steps=%+v", replyTrace.Steps)
	}
	if len(replyTrace.Effects.Integrations) != 1 || replyTrace.Effects.Integrations[0].NodeID != "n_jira" || !replyTrace.Effects.Integrations[0].FollowThread {
		t.Fatalf("expected Reply PlannedIntegration n_jira with FollowThread=true, got %+v", replyTrace.Effects.Integrations)
	}

	dels := listAllUserDeliveries(t, d, user.ID)
	if len(dels) != 2 {
		t.Fatalf("expected 2 deliveries, got %d (%+v)", len(dels), dels)
	}
	delByMsg := make(map[string]db.IntegrationDelivery, 2)
	for _, dl := range dels {
		delByMsg[dl.ImmutableMsgID] = dl
	}
	parentDel := delByMsg[parentMsg.ID]
	replyDel := delByMsg[replyMsg.ID]
	if parentDel.DecisionID != parentDec.ID || replyDel.DecisionID != replyDec.ID || parentDel.DecisionID >= replyDel.DecisionID {
		t.Fatalf("expected parent delivery decision_id (%d) < reply delivery decision_id (%d)", parentDel.DecisionID, replyDel.DecisionID)
	}

	parentPl := decryptDeliveryPayload(t, ks, parentDel)
	if parentPl.FollowThread {
		t.Fatalf("expected Parent DeliveryPayload.FollowThread=false, got true")
	}
	replyPl := decryptDeliveryPayload(t, ks, replyDel)
	if !replyPl.FollowThread {
		t.Fatalf("expected Reply DeliveryPayload.FollowThread=true, got false")
	}
}
