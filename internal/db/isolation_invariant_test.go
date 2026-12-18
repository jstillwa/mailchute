package db_test

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/ir"
)

func openIsolationDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "isolation.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestCrossTableForUserIsolation(t *testing.T) {
	ctx := context.Background()
	d := openIsolationDB(t)

	alice, err := d.CreateUser(ctx, db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       "alice-sub",
		ADImmutableID: "alice-ad-anchor",
		EntraOID:      "alice-oid",
		Email:         "alice@example.com",
		DisplayName:   "Alice",
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := d.CreateUser(ctx, db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       "bob-sub",
		ADImmutableID: "bob-ad-anchor",
		EntraOID:      "bob-oid",
		Email:         "bob@example.com",
		DisplayName:   "Bob",
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	aliceRepo := d.ForUser(alice.ID)
	bobRepo := d.ForUser(bob.ID)

	// 1. users & sessions
	if err := aliceRepo.SetSortingEnabled(ctx, true); err != nil {
		t.Fatalf("alice SetSortingEnabled: %v", err)
	}
	if err := aliceRepo.SetDryRunOnly(ctx, false); err != nil {
		t.Fatalf("alice SetDryRunOnly: %v", err)
	}
	aliceSessionHash := []byte("alice-session-hash-32-bytes-0001")
	if err := aliceRepo.CreateSession(ctx, aliceSessionHash, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("alice CreateSession: %v", err)
	}

	// 2. workflow_drafts & draft_history & workflow_versions
	bossWF, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatalf("ir.Template(boss_jev): %v", err)
	}
	bossBytes, err := ir.Marshal(bossWF)
	if err != nil {
		t.Fatalf("ir.Marshal(boss_jev): %v", err)
	}
	itWF, err := ir.Template("it_ops")
	if err != nil {
		t.Fatalf("ir.Template(it_ops): %v", err)
	}
	itBytes, err := ir.Marshal(itWF)
	if err != nil {
		t.Fatalf("ir.Marshal(it_ops): %v", err)
	}

	rev1, err := aliceRepo.SaveDraft(ctx, 0, bossBytes, "initial boss template")
	if err != nil {
		t.Fatalf("alice SaveDraft rev1: %v", err)
	}
	if err := aliceRepo.SetDraftDeck(ctx, []byte(`[{"id":"alice-deck"}]`)); err != nil {
		t.Fatalf("alice SetDraftDeck: %v", err)
	}
	if err := aliceRepo.SetPendingCoach(ctx, []byte(`{"proposal":"alice"}`)); err != nil {
		t.Fatalf("alice SetPendingCoach: %v", err)
	}
	v1, err := aliceRepo.PublishDraft(ctx, rev1)
	if err != nil {
		t.Fatalf("alice PublishDraft v1: %v", err)
	}
	rev2, err := aliceRepo.SaveDraft(ctx, rev1, itBytes, "switch to it_ops")
	if err != nil {
		t.Fatalf("alice SaveDraft rev2: %v", err)
	}
	v2, err := aliceRepo.PublishDraft(ctx, rev2)
	if err != nil {
		t.Fatalf("alice PublishDraft v2: %v", err)
	}

	// 3. folder_cache, folder_deltas, graph_subscriptions
	if err := aliceRepo.ReplaceFolderCache(ctx, []db.Folder{
		{Path: "Inbox/Receipts", FolderID: "alice-folder-1", ItemCount: 4},
	}); err != nil {
		t.Fatalf("alice ReplaceFolderCache: %v", err)
	}
	if err := aliceRepo.SaveFolderDelta(ctx, db.FolderDelta{
		FolderID:          "inbox",
		DeltaLink:         "https://graph.microsoft.com/delta/alice",
		SelectFingerprint: "fp-alice",
	}); err != nil {
		t.Fatalf("alice SaveFolderDelta: %v", err)
	}
	if err := aliceRepo.SaveSubscription(ctx, db.Subscription{
		ID:              "sub-alice-1",
		FolderID:        "inbox",
		ClientStateHash: []byte("alice-state-hash"),
		ExpiresAt:       time.Now().Add(time.Hour),
		Status:          "active",
	}); err != nil {
		t.Fatalf("alice SaveSubscription: %v", err)
	}

	// 4. conversation_routes, execution_intents, decisions, failures
	if err := aliceRepo.SaveConversationRoute(ctx, db.ConversationRoute{
		ConversationID:    "conv-alice-1",
		WorkflowVersionID: v2.ID,
		OriginNodeID:      "it_act_purch",
		DestinationFolder: "Receipts & Orders",
	}); err != nil {
		t.Fatalf("alice SaveConversationRoute: %v", err)
	}
	created, err := aliceRepo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:     "msg-alice-1",
		WorkflowVersionID:  v2.ID,
		PlannedEffectsJSON: []byte(`{"placement":"move_folder"}`),
		Status:             db.IntentPlanned,
	})
	if err != nil || !created {
		t.Fatalf("alice CreateIntent: created=%v err=%v", created, err)
	}
	aliceDecisionID, err := aliceRepo.InsertDecision(ctx, db.Decision{
		ImmutableMsgID:    "msg-alice-1",
		ConversationID:    "conv-alice-1",
		WorkflowVersionID: v2.ID,
		Sender:            "billing@acme.example",
		Subject:           "Alice Confidential Invoice",
		DestinationFolder: "Receipts & Orders",
	})
	if err != nil {
		t.Fatalf("alice InsertDecision: %v", err)
	}
	if _, err := aliceRepo.RecordFailure(ctx, db.Failure{
		Scope:          "inbox",
		ImmutableMsgID: "msg-alice-fail",
		Kind:           db.FailurePoison,
		LastError:      "alice error",
	}); err != nil {
		t.Fatalf("alice RecordFailure poison: %v", err)
	}
	if _, err := aliceRepo.RecordFailure(ctx, db.Failure{
		Scope:          "inbox",
		ImmutableMsgID: "msg-alice-defer",
		Kind:           db.FailureDeferred,
		LastError:      "alice deferred",
		NextRetryAt:    time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("alice RecordFailure deferred: %v", err)
	}

	// ---- Verify Bob cannot read any of Alice's rows ----
	if bu, err := bobRepo.User(ctx); err != nil || bu.ID != bob.ID {
		t.Fatalf("bob User() = %+v, %v", bu, err)
	}
	if _, err := bobRepo.Draft(ctx); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob Draft() = %v, want ErrNotFound", err)
	}
	if hist, err := bobRepo.DraftHistory(ctx); err != nil || len(hist) != 0 {
		t.Errorf("bob DraftHistory() = %d, %v", len(hist), err)
	}
	if _, err := bobRepo.ActiveVersion(ctx); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob ActiveVersion() = %v, want ErrNotFound", err)
	}
	if _, err := bobRepo.Version(ctx, v1.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob Version(v1) = %v, want ErrNotFound", err)
	}
	if _, err := bobRepo.Version(ctx, v2.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob Version(v2) = %v, want ErrNotFound", err)
	}
	if vers, err := bobRepo.ListVersions(ctx); err != nil || len(vers) != 0 {
		t.Errorf("bob ListVersions() = %d, %v", len(vers), err)
	}
	if fc, err := bobRepo.FolderCache(ctx); err != nil || len(fc) != 0 {
		t.Errorf("bob FolderCache() = %d, %v", len(fc), err)
	}
	if _, err := bobRepo.FolderDelta(ctx, "inbox"); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob FolderDelta() = %v, want ErrNotFound", err)
	}
	if subs, err := bobRepo.Subscriptions(ctx); err != nil || len(subs) != 0 {
		t.Errorf("bob Subscriptions() = %d, %v", len(subs), err)
	}
	if _, err := bobRepo.ConversationRoute(ctx, "conv-alice-1"); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob ConversationRoute() = %v, want ErrNotFound", err)
	}
	if _, err := bobRepo.Intent(ctx, "msg-alice-1", v2.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob Intent() = %v, want ErrNotFound", err)
	}
	if intents, err := bobRepo.ListOpenIntents(ctx); err != nil || len(intents) != 0 {
		t.Errorf("bob ListOpenIntents() = %d, %v", len(intents), err)
	}
	if _, err := bobRepo.Decision(ctx, aliceDecisionID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob Decision() = %v, want ErrNotFound", err)
	}
	if decs, err := bobRepo.ListDecisions(ctx, db.DecisionQuery{Search: "Alice"}); err != nil || len(decs) != 0 {
		t.Errorf("bob ListDecisions() = %d, %v", len(decs), err)
	}
	if _, err := bobRepo.Failure(ctx, "inbox", "msg-alice-fail"); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob Failure() = %v, want ErrNotFound", err)
	}
	if due, err := bobRepo.ListDueDeferred(ctx); err != nil || len(due) != 0 {
		t.Errorf("bob ListDueDeferred() = %d, %v", len(due), err)
	}

	// ---- Verify Bob cannot mutate, publish, undo, activate, restore, hijack, or clear Alice's rows ----
	if err := bobRepo.SetSortingEnabled(ctx, false); err != nil {
		t.Fatalf("bob SetSortingEnabled(false): %v", err)
	}
	if err := bobRepo.SetDryRunOnly(ctx, true); err != nil {
		t.Fatalf("bob SetDryRunOnly(true): %v", err)
	}
	if err := bobRepo.SetInRBACGroup(ctx, false); err != nil {
		t.Fatalf("bob SetInRBACGroup(false): %v", err)
	}
	_ = bobRepo.DeleteSessions(ctx)

	if _, err := bobRepo.SaveDraft(ctx, rev2, bossBytes, "bob overwrite"); !errors.Is(err, db.ErrRevisionConflict) {
		t.Errorf("bob SaveDraft(rev2) = %v, want ErrRevisionConflict", err)
	}
	if err := bobRepo.SetDraftDeck(ctx, []byte(`[{"id":"bob"}]`)); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob SetDraftDeck = %v, want ErrNotFound", err)
	}
	if err := bobRepo.SetPendingCoach(ctx, []byte(`{"proposal":"bob"}`)); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob SetPendingCoach = %v, want ErrNotFound", err)
	}
	if _, err := bobRepo.UndoDraft(ctx, rev2); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob UndoDraft = %v, want ErrNotFound", err)
	}
	if _, err := bobRepo.PublishDraft(ctx, rev2); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob PublishDraft = %v, want ErrNotFound", err)
	}

	// Even when Bob has his own draft at rev 1, UndoDraft cannot touch Alice's draft_history.
	bobRev1, err := bobRepo.SaveDraft(ctx, 0, bossBytes, "bob init")
	if err != nil {
		t.Fatalf("bob SaveDraft rev1: %v", err)
	}
	if _, err := bobRepo.UndoDraft(ctx, bobRev1); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob UndoDraft with empty own history = %v, want ErrNotFound", err)
	}

	if err := bobRepo.ActivateVersion(ctx, v1.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob ActivateVersion(alice v1) = %v, want ErrNotFound", err)
	}
	if err := bobRepo.ReplaceFolderCache(ctx, []db.Folder{{Path: "Bob", FolderID: "bob-f1"}}); err != nil {
		t.Fatalf("bob ReplaceFolderCache: %v", err)
	}
	if err := bobRepo.SaveFolderDelta(ctx, db.FolderDelta{
		FolderID:          "inbox",
		DeltaLink:         "https://graph.microsoft.com/delta/bob",
		SelectFingerprint: "fp-bob",
	}); err != nil {
		t.Fatalf("bob SaveFolderDelta: %v", err)
	}
	if err := bobRepo.DeleteFolderDelta(ctx, "inbox"); err != nil {
		t.Fatalf("bob DeleteFolderDelta: %v", err)
	}
	if err := bobRepo.SaveSubscription(ctx, db.Subscription{
		ID:              "sub-alice-1",
		FolderID:        "inbox",
		ClientStateHash: []byte("bob-hijack"),
		ExpiresAt:       time.Now().Add(time.Hour),
		Status:          "active",
	}); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob SaveSubscription hijack = %v, want ErrNotFound", err)
	}
	_ = bobRepo.DeleteSubscription(ctx, "sub-alice-1")

	if err := bobRepo.SaveConversationRoute(ctx, db.ConversationRoute{
		ConversationID:    "conv-bob-hijack",
		WorkflowVersionID: v2.ID,
		OriginNodeID:      "it_act_purch",
		DestinationFolder: "Other",
	}); err == nil {
		t.Error("bob SaveConversationRoute referencing alice version must fail composite FK")
	}
	_ = bobRepo.DeleteConversationRoute(ctx, "conv-alice-1")

	if _, err := bobRepo.CreateIntent(ctx, db.Intent{
		ImmutableMsgID:    "msg-bob-hijack",
		WorkflowVersionID: v2.ID,
	}); err == nil {
		t.Error("bob CreateIntent referencing alice version must fail composite FK")
	}
	if err := bobRepo.UpdateIntent(ctx, "msg-alice-1", v2.ID, db.IntentDone, nil); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob UpdateIntent(alice) = %v, want ErrNotFound", err)
	}

	if _, err := bobRepo.InsertDecision(ctx, db.Decision{
		ImmutableMsgID:    "msg-bob-hijack",
		WorkflowVersionID: v2.ID,
	}); err == nil {
		t.Error("bob InsertDecision referencing alice version must fail composite FK")
	}
	if err := bobRepo.MarkDecisionRestored(ctx, aliceDecisionID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("bob MarkDecisionRestored(alice) = %v, want ErrNotFound", err)
	}
	_ = bobRepo.ClearFailure(ctx, "inbox", "msg-alice-fail")
	_ = bobRepo.ClearFailure(ctx, "inbox", "msg-alice-defer")

	// ---- Re-verify Alice's state across every table is completely intact ----
	au, err := aliceRepo.User(ctx)
	if err != nil || !au.SortingEnabled || au.DryRunOnly || !au.InRBACGroup {
		t.Errorf("alice user mutated by bob: %+v, %v", au, err)
	}
	if s, err := d.SessionByTokenHash(ctx, aliceSessionHash); err != nil || s.UserID != alice.ID {
		t.Errorf("alice session affected by bob: %+v, %v", s, err)
	}
	adr, err := aliceRepo.Draft(ctx)
	if err != nil || adr.Revision != rev2 || string(adr.DeckJSON) != `[{"id":"alice-deck"}]` || string(adr.PendingCoachJSON) != `{"proposal":"alice"}` {
		t.Errorf("alice draft mutated: %+v, %v", adr, err)
	}
	if hist, err := aliceRepo.DraftHistory(ctx); err != nil || len(hist) != 1 {
		t.Errorf("alice draft_history affected: %d, %v", len(hist), err)
	}
	if act, err := aliceRepo.ActiveVersion(ctx); err != nil || act.ID != v2.ID {
		t.Errorf("alice active version mutated: %+v, %v", act, err)
	}
	if fc, err := aliceRepo.FolderCache(ctx); err != nil || len(fc) != 1 || fc[0].FolderID != "alice-folder-1" {
		t.Errorf("alice folder_cache mutated: %+v, %v", fc, err)
	}
	if fd, err := aliceRepo.FolderDelta(ctx, "inbox"); err != nil || fd.DeltaLink != "https://graph.microsoft.com/delta/alice" {
		t.Errorf("alice folder_delta mutated: %+v, %v", fd, err)
	}
	if subs, err := aliceRepo.Subscriptions(ctx); err != nil || len(subs) != 1 || string(subs[0].ClientStateHash) != "alice-state-hash" {
		t.Errorf("alice subscription mutated: %+v, %v", subs, err)
	}
	if cr, err := aliceRepo.ConversationRoute(ctx, "conv-alice-1"); err != nil || cr.WorkflowVersionID != v2.ID {
		t.Errorf("alice conversation_route mutated: %+v, %v", cr, err)
	}
	if intent, err := aliceRepo.Intent(ctx, "msg-alice-1", v2.ID); err != nil || intent.Status != db.IntentPlanned {
		t.Errorf("alice execution_intent mutated: %+v, %v", intent, err)
	}
	if dec, err := aliceRepo.Decision(ctx, aliceDecisionID); err != nil || !dec.RestoredAt.IsZero() {
		t.Errorf("alice decision mutated: %+v, %v", dec, err)
	}
	if f, err := aliceRepo.Failure(ctx, "inbox", "msg-alice-fail"); err != nil || f.Attempts != 1 {
		t.Errorf("alice poison failure mutated: %+v, %v", f, err)
	}
	if due, err := aliceRepo.ListDueDeferred(ctx); err != nil || len(due) != 1 {
		t.Errorf("alice deferred failure mutated: %+v, %v", due, err)
	}

	// ---- Fail-closed empty user scope ----
	empty := d.ForUser("")
	for name, opErr := range map[string]error{
		"User":            func() error { _, err := empty.User(ctx); return err }(),
		"Draft":           func() error { _, err := empty.Draft(ctx); return err }(),
		"DraftHistory":    func() error { _, err := empty.DraftHistory(ctx); return err }(),
		"ActiveVersion":   func() error { _, err := empty.ActiveVersion(ctx); return err }(),
		"FolderCache":     func() error { _, err := empty.FolderCache(ctx); return err }(),
		"FolderDelta":     func() error { _, err := empty.FolderDelta(ctx, "inbox"); return err }(),
		"Subscriptions":   func() error { _, err := empty.Subscriptions(ctx); return err }(),
		"Conversation":    func() error { _, err := empty.ConversationRoute(ctx, "c"); return err }(),
		"ListOpenIntents": func() error { _, err := empty.ListOpenIntents(ctx); return err }(),
		"ListDecisions":   func() error { _, err := empty.ListDecisions(ctx, db.DecisionQuery{}); return err }(),
		"ListDueDeferred": func() error { _, err := empty.ListDueDeferred(ctx); return err }(),
	} {
		if !errors.Is(opErr, db.ErrEmptyUserID) {
			t.Errorf("ForUser(\"\").%s = %v, want ErrEmptyUserID", name, opErr)
		}
	}
}

func TestTemplatesValidatePublishAndEngineTrace(t *testing.T) {
	ctx := context.Background()
	d := openIsolationDB(t)
	u, err := d.CreateUser(ctx, db.NewUser{
		OktaIssuer:    "https://idp.example.com",
		OktaSub:       "trace-user",
		ADImmutableID: "trace-anchor",
		InRBACGroup:   true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	repo := d.ForUser(u.ID)

	infos := ir.Templates()
	wantIDs := []string{"empty", "boss_jev", "urgency_scale", "it_ops"}
	var gotIDs []string
	for _, info := range infos {
		gotIDs = append(gotIDs, info.ID)
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("ir.Templates() IDs = %v, want %v", gotIDs, wantIDs)
	}

	var draftRev int64
	for _, id := range wantIDs {
		wf, err := ir.Template(id)
		if err != nil {
			t.Fatalf("ir.Template(%q): %v", id, err)
		}
		if err := ir.Validate(wf); err != nil {
			t.Fatalf("ir.Validate(%q): %v", id, err)
		}
		raw, err := ir.Marshal(wf)
		if err != nil {
			t.Fatalf("ir.Marshal(%q): %v", id, err)
		}
		parsed, err := ir.Parse(raw)
		if err != nil {
			t.Fatalf("ir.Parse(%q): %v", id, err)
		}
		if err := ir.Validate(parsed); err != nil {
			t.Fatalf("ir.Validate(parsed %q): %v", id, err)
		}
		draftRev, err = repo.SaveDraft(ctx, draftRev, raw, "load "+id)
		if err != nil {
			t.Fatalf("SaveDraft(%q): %v", id, err)
		}
		if _, err := repo.PublishDraft(ctx, draftRev); err != nil {
			t.Fatalf("PublishDraft(%q): %v", id, err)
		}
	}

	t.Run("empty", func(t *testing.T) {
		wf, _ := ir.Template("empty")
		res, err := engine.Trace(ctx, wf, engine.Email{Subject: "Hello"}, engine.Deps{})
		if err != nil {
			t.Fatalf("Trace empty: %v", err)
		}
		if res.Effects.Placement != ir.PlacementKeepInbox || res.Effects.Folder != ir.BinInbox || len(res.Steps) != 0 {
			t.Fatalf("empty result = %+v", res)
		}
	})

	t.Run("boss_jev", func(t *testing.T) {
		wf, _ := ir.Template("boss_jev")
		// Deterministic boss rule skips DeciderFunc.
		bossRes, err := engine.Trace(ctx, wf, engine.Email{FromAddress: "elena@example.com"}, engine.Deps{})
		if err != nil {
			t.Fatalf("boss rule trace: %v", err)
		}
		if bossRes.Effects.Placement != ir.PlacementKeepInbox || !bossRes.Effects.Flag || !slices.Equal(bossRes.Effects.Categories, []string{"Leadership"}) {
			t.Fatalf("boss effects = %+v", bossRes.Effects)
		}

		// Non-boss quote requiring PO approval -> stays in Inbox with Needs Approval tag.
		quoteApproveDecider := func(_ context.Context, node *ir.Node, _ engine.Email) (engine.DeciderAnswer, error) {
			switch node.ID {
			case "n_dec_main":
				return engine.DeciderAnswer{BucketID: "b_quotes", Confidence: 0.91, Provider: "mock", Model: "m1"}, nil
			case "n_dec_approve":
				return engine.DeciderAnswer{Probability: 0.85, Provider: "mock", Model: "m1"}, nil
			default:
				return engine.DeciderAnswer{}, errors.New("unexpected decider node")
			}
		}
		res, err := engine.Trace(ctx, wf, engine.Email{FromAddress: "vendor@cdw.example", Subject: "Quote #Q-44108"}, engine.Deps{Decide: quoteApproveDecider})
		if err != nil {
			t.Fatalf("boss_jev quote approve trace: %v", err)
		}
		if res.Effects.Placement != ir.PlacementKeepInbox || !res.Effects.Flag || !slices.Equal(res.Effects.Categories, []string{"Needs Approval"}) {
			t.Fatalf("quote approve effects = %+v", res.Effects)
		}

		// Non-boss routine quote -> moves to Quotes & Estimates.
		quoteFileDecider := func(_ context.Context, node *ir.Node, _ engine.Email) (engine.DeciderAnswer, error) {
			switch node.ID {
			case "n_dec_main":
				return engine.DeciderAnswer{BucketID: "b_quotes", Confidence: 0.91}, nil
			case "n_dec_approve":
				return engine.DeciderAnswer{Probability: 0.15}, nil
			default:
				return engine.DeciderAnswer{}, errors.New("unexpected decider node")
			}
		}
		fileRes, err := engine.Trace(ctx, wf, engine.Email{FromAddress: "vendor@cdw.example"}, engine.Deps{Decide: quoteFileDecider})
		if err != nil {
			t.Fatalf("boss_jev quote file trace: %v", err)
		}
		if fileRes.Effects.Placement != ir.PlacementMoveFolder || fileRes.Effects.Folder != "Quotes & Estimates" {
			t.Fatalf("quote file effects = %+v", fileRes.Effects)
		}
	})

	t.Run("urgency_scale", func(t *testing.T) {
		wf, _ := ir.Template("urgency_scale")
		highRes, err := engine.Trace(ctx, wf, engine.Email{Subject: "Outage"}, engine.Deps{
			Decide: func(_ context.Context, node *ir.Node, _ engine.Email) (engine.DeciderAnswer, error) {
				if node.ID != "u_scale" {
					t.Fatalf("unexpected node %q", node.ID)
				}
				return engine.DeciderAnswer{Rating: 4}, nil
			},
		})
		if err != nil {
			t.Fatalf("urgency high trace: %v", err)
		}
		if highRes.Effects.Placement != ir.PlacementKeepInbox || !highRes.Effects.Flag || !slices.Equal(highRes.Effects.Categories, []string{"Urgent"}) {
			t.Fatalf("urgency high effects = %+v", highRes.Effects)
		}

		lowRes, err := engine.Trace(ctx, wf, engine.Email{Subject: "Invoice #10"}, engine.Deps{
			Decide: func(_ context.Context, node *ir.Node, _ engine.Email) (engine.DeciderAnswer, error) {
				switch node.ID {
				case "u_scale":
					return engine.DeciderAnswer{Rating: 1}, nil
				case "u_pick":
					return engine.DeciderAnswer{BucketID: "ub_bills", Confidence: 0.90}, nil
				default:
					return engine.DeciderAnswer{}, errors.New("unexpected decider node")
				}
			},
		})
		if err != nil {
			t.Fatalf("urgency low trace: %v", err)
		}
		if lowRes.Effects.Placement != ir.PlacementMoveFolder || lowRes.Effects.Folder != "Receipts & Bills" {
			t.Fatalf("urgency low effects = %+v", lowRes.Effects)
		}
	})

	t.Run("it_ops", func(t *testing.T) {
		wf, _ := ir.Template("it_ops")
		// Urgent declined payment stops at rule 1.
		urgentRes, err := engine.Trace(ctx, wf, engine.Email{Subject: "Action Required: Payment was declined"}, engine.Deps{})
		if err != nil {
			t.Fatalf("it_ops urgent trace: %v", err)
		}
		if urgentRes.Effects.Placement != ir.PlacementKeepInbox || !slices.Equal(urgentRes.Effects.Categories, []string{"Urgent Guard"}) {
			t.Fatalf("it_ops urgent effects = %+v", urgentRes.Effects)
		}

		// Calendar RSVP routes without DeciderFunc and without thread tracking.
		rsvpRes, err := engine.Trace(ctx, wf, engine.Email{Subject: "Accepted: Weekly Sync"}, engine.Deps{})
		if err != nil {
			t.Fatalf("it_ops rsvp trace: %v", err)
		}
		if rsvpRes.Effects.Placement != ir.PlacementMoveFolder || rsvpRes.Effects.Folder != "Calendar Responses" || !rsvpRes.Effects.MarkRead || rsvpRes.Effects.TrackThread {
			t.Fatalf("it_ops rsvp effects = %+v", rsvpRes.Effects)
		}

		// Normal IT monitoring mail falls through to choice decider.
		monRes, err := engine.Trace(ctx, wf, engine.Email{Subject: "Build passed"}, engine.Deps{
			Decide: func(_ context.Context, node *ir.Node, _ engine.Email) (engine.DeciderAnswer, error) {
				switch node.ID {
				case "it_helpdesk":
					return engine.DeciderAnswer{Probability: 0.10}, nil
				case "it_buckets":
					return engine.DeciderAnswer{BucketID: "itb_mon", Confidence: 0.94}, nil
				default:
					return engine.DeciderAnswer{}, errors.New("unexpected decider node")
				}
			},
		})
		if err != nil {
			t.Fatalf("it_ops monitoring trace: %v", err)
		}
		if monRes.Effects.Placement != ir.PlacementMoveFolder || monRes.Effects.Folder != "IT Monitoring" || !monRes.Effects.MarkRead {
			t.Fatalf("it_ops monitoring effects = %+v", monRes.Effects)
		}
	})
}

func TestArchiveDeleteAndContinueNextAlgebra(t *testing.T) {
	ctx := context.Background()

	wf := &ir.Workflow{
		IRVersion: ir.Version,
		RootID:    "mod_1",
		Nodes: map[ir.NodeID]*ir.Node{
			"mod_1": {
				ID: "mod_1", Type: ir.TypeAction, Title: "Tag Stage1 + Mark Read",
				Action: &ir.Action{
					Placement: ir.PlacementNone, Category: "Stage1", MarkRead: true,
					ContinueNext: true, NextID: "dec_dispose",
				},
			},
			"dec_dispose": {
				ID: "dec_dispose", Type: ir.TypeDecider, Title: "Archive or Delete?",
				Decider: &ir.Decider{
					Mode: ir.ModeYesNo, Question: "Archive instead of deleting?",
					YesCriteria: "Keep for audit archive.", NoCriteria: "Disposable noise.",
					Threshold: 60, YesNextID: "mod_2", NoNextID: "act_delete",
				},
			},
			"mod_2": {
				ID: "mod_2", Type: ir.TypeAction, Title: "Tag Stage2 + Flag",
				Action: &ir.Action{
					Placement: ir.PlacementNone, Category: "Stage2", Flag: true,
					ContinueNext: true, NextID: "act_archive",
				},
			},
			"act_archive": {
				ID: "act_archive", Type: ir.TypeAction, Title: "Archive",
				Action: &ir.Action{Placement: ir.PlacementArchive, TrackThread: true},
			},
			"act_delete": {
				ID: "act_delete", Type: ir.TypeAction, Title: "Delete",
				Action: &ir.Action{Placement: ir.PlacementDelete},
			},
		},
	}

	if err := ir.Validate(wf); err != nil {
		t.Fatalf("ir.Validate(continue_next algebra): %v", err)
	}
	warnings := ir.PublishWarnings(wf)
	if len(warnings) != 1 || warnings[0].NodeID != "act_delete" {
		t.Fatalf("PublishWarnings = %+v, want warning for act_delete", warnings)
	}

	// Validate rejects continue_next on any terminal placement.
	for _, p := range []ir.Placement{ir.PlacementArchive, ir.PlacementDelete, ir.PlacementKeepInbox, ir.PlacementMoveFolder} {
		bad := wf.Clone()
		bad.Nodes["act_archive"].Action.Placement = p
		if p == ir.PlacementMoveFolder {
			bad.Nodes["act_archive"].Action.Folder = "Receipts"
		}
		bad.Nodes["act_archive"].Action.ContinueNext = true
		if err := ir.Validate(bad); err == nil {
			t.Errorf("ir.Validate must reject continue_next=true on placement %q", p)
		}
	}

	// Yes path -> accumulates Stage1 + Stage2, MarkRead + Flag, and Archives.
	archRes, err := engine.Trace(ctx, wf, engine.Email{Subject: "Audit record"}, engine.Deps{
		Decide: func(context.Context, *ir.Node, engine.Email) (engine.DeciderAnswer, error) {
			return engine.DeciderAnswer{Probability: 0.90}, nil
		},
	})
	if err != nil {
		t.Fatalf("Trace archive path: %v", err)
	}
	if archRes.Effects.Placement != ir.PlacementArchive || archRes.Effects.Folder != ir.BinArchive ||
		!archRes.Effects.MarkRead || !archRes.Effects.Flag || !archRes.Effects.TrackThread ||
		!slices.Equal(archRes.Effects.Categories, []string{"Stage1", "Stage2"}) ||
		!strings.HasPrefix(archRes.Summary, "Archived") {
		t.Fatalf("archive effects/summary = %+v / %q", archRes.Effects, archRes.Summary)
	}

	// No path -> accumulates Stage1 + MarkRead (not Flag/Stage2) and moves to Deleted Items.
	delRes, err := engine.Trace(ctx, wf, engine.Email{Subject: "Noise"}, engine.Deps{
		Decide: func(context.Context, *ir.Node, engine.Email) (engine.DeciderAnswer, error) {
			return engine.DeciderAnswer{Probability: 0.10}, nil
		},
	})
	if err != nil {
		t.Fatalf("Trace delete path: %v", err)
	}
	if delRes.Effects.Placement != ir.PlacementDelete || delRes.Effects.Folder != ir.BinDeletedItems ||
		!delRes.Effects.MarkRead || delRes.Effects.Flag ||
		!slices.Equal(delRes.Effects.Categories, []string{"Stage1"}) ||
		!strings.HasPrefix(delRes.Summary, "Moved to Deleted Items") {
		t.Fatalf("delete effects/summary = %+v / %q", delRes.Effects, delRes.Summary)
	}
}

func TestBuildMarkedTextXSSAndMultiByteUTF8(t *testing.T) {
	xssInput := `Alert <img src=x onerror=alert(1)> and <script>alert('xss')</script> payload`
	spans := engine.BuildMarkedText(xssInput, []string{"<img src=x onerror=alert(1)>", "alert"})
	if len(spans) < 3 {
		t.Fatalf("expected multiple spans, got %+v", spans)
	}
	var rebuilt strings.Builder
	markedHits := 0
	for _, s := range spans {
		if !utf8.ValidString(s.Text) {
			t.Fatalf("invalid UTF-8 in span %+v", s)
		}
		rebuilt.WriteString(s.Text)
		if s.Marked {
			markedHits++
		}
	}
	if rebuilt.String() != xssInput {
		t.Fatalf("rebuilt text = %q, want %q", rebuilt.String(), xssInput)
	}
	if markedHits == 0 {
		t.Fatal("expected at least one marked span")
	}

	tmpl := template.Must(template.New("highlight").Parse(`{{range .}}{{if .Marked}}<mark>{{.Text}}</mark>{{else}}{{.Text}}{{end}}{{end}}`))
	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, spans); err != nil {
		t.Fatalf("template execute: %v", err)
	}
	htmlOut := rendered.String()
	for _, rawDanger := range []string{"<img", "<script"} {
		if strings.Contains(htmlOut, rawDanger) {
			t.Fatalf("rendered HTML leaks unescaped %q: %s", rawDanger, htmlOut)
		}
	}
	if !strings.Contains(htmlOut, "&lt;img src=x onerror=alert(1)&gt;") || !strings.Contains(htmlOut, "&lt;script&gt;") {
		t.Fatalf("expected HTML-escaped payload in %s", htmlOut)
	}
	doc, err := html.Parse(strings.NewReader("<div>" + htmlOut + "</div>"))
	if err != nil {
		t.Fatalf("html.Parse: %v", err)
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "html", "head", "body", "div", "mark":
			default:
				t.Fatalf("unexpected injected HTML element <%s> in %s", n.Data, htmlOut)
			}
			if len(n.Attr) > 0 {
				t.Fatalf("unexpected attribute(s) %+v on <%s>", n.Attr, n.Data)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	// Multi-byte UTF-8 and invalid byte sanitization: must never split a rune or emit invalid UTF-8.
	multiByte := "Café ☕ résumé — 日本語テスト alert 日本語 " + string([]byte{0xff, 0xfe}) + " end"
	mbSpans := engine.BuildMarkedText(multiByte, []string{"café", "résumé", "日本語"})
	var mbRebuilt strings.Builder
	mbMarked := 0
	for _, s := range mbSpans {
		if !utf8.ValidString(s.Text) {
			t.Fatalf("multi-byte span has invalid UTF-8: %x", s.Text)
		}
		mbRebuilt.WriteString(s.Text)
		if s.Marked {
			mbMarked++
		}
	}
	if mbMarked != 4 {
		t.Fatalf("expected 4 marked multi-byte spans (Café, résumé, 2x 日本語), got %d: %+v", mbMarked, mbSpans)
	}
	wantSanitized := strings.ToValidUTF8(multiByte, "\uFFFD")
	if mbRebuilt.String() != wantSanitized {
		t.Fatalf("rebuilt multi-byte = %q, want %q", mbRebuilt.String(), wantSanitized)
	}
}
