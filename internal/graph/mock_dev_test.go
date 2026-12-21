//go:build devmode

package graph

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMockMailClientConcurrentAndFullLifecycle(t *testing.T) {
	t.Parallel()

	mock := NewMockMailClient("grp-mailchute-enabled")
	mock.SeedUser(UserProfile{
		ID:                    "oid-user-1",
		UserPrincipalName:     "pilot@example.com",
		Mail:                  "pilot@example.com",
		DisplayName:           "Pilot User",
		OnPremisesImmutableID: "ad-guid-1",
		AccountEnabled:        true,
	}, true)
	mock.SeedUser(UserProfile{
		ID:                "oid-canary-1",
		UserPrincipalName: "canary1@example.com",
		Mail:              "canary1@example.com",
		AccountEnabled:    true,
	}, false)
	mock.SeedUser(UserProfile{
		ID:                "oid-canary-2",
		UserPrincipalName: "canary2@example.com",
		Mail:              "canary2@example.com",
		AccountEnabled:    true,
	}, false)

	ctx := context.Background()

	// RBAC canary check passes for 2 out-of-scope seeded canaries, fails if one is added to RBAC group or missing.
	if err := mock.RBACCanaryCheck(ctx, []string{"canary1@example.com", "canary2@example.com"}); err != nil {
		t.Fatalf("expected mock RBACCanaryCheck pass, got %v", err)
	}
	if err := mock.RBACCanaryCheck(ctx, []string{"canary1@example.com", "missing@example.com"}); !errors.Is(err, ErrCanaryFailed) {
		t.Fatalf("expected ErrCanaryFailed for missing canary, got %v", err)
	}

	u, err := mock.ResolveUser(ctx, "pilot@example.com")
	if err != nil || u.ID != "oid-user-1" {
		t.Fatalf("ResolveUser: %v %+v", err, u)
	}
	inGroup, err := mock.CheckGroupMember(ctx, "oid-user-1", "grp-mailchute-enabled")
	if err != nil || !inGroup {
		t.Fatalf("expected inGroup=true, got %v %v", inGroup, err)
	}

	// Nested Deleted Items parent-chain propagation in MockMailClient.
	mock.SeedFolder("oid-user-1", Folder{
		ID:             "del-child-1",
		ParentFolderID: "wk-deleted-oid-user-1",
		DisplayName:    "SubTrash",
	})
	mock.SeedFolder("oid-user-1", Folder{
		ID:             "del-child-2",
		ParentFolderID: "del-child-1",
		DisplayName:    "DeepTrash",
	})
	folders, err := mock.WalkFolders(ctx, "oid-user-1")
	if err != nil {
		t.Fatalf("WalkFolders: %v", err)
	}
	foundDeepTrash := false
	for _, f := range folders {
		if f.ID == "del-child-2" {
			foundDeepTrash = true
			if !f.IsUnderDeletedItems {
				t.Fatalf("expected del-child-2 IsUnderDeletedItems=true")
			}
		}
	}
	if !foundDeepTrash {
		t.Fatalf("missing del-child-2 in WalkFolders")
	}

	if _, err := mock.CreateFolder(ctx, "oid-user-1", "Deleted Items/Nope"); !errors.Is(err, ErrDeletedItemsDestination) {
		t.Fatalf("expected ErrDeletedItemsDestination, got %v", err)
	}
	finFolder, err := mock.CreateFolder(ctx, "oid-user-1", "Finance/Invoices")
	if err != nil || finFolder.Path != "Finance/Invoices" {
		t.Fatalf("CreateFolder: %v %+v", err, finFolder)
	}

	seeded := mock.SeedMessage("oid-user-1", MessageSummary{
		ID:                "imm-1",
		InternetMessageID: "<msg-1@example.com>",
		Subject:           "AWS Receipt",
		Categories:        []string{"Existing"},
	}, "html", "<head><style>bad</style></head><p>Invoice body "+strings.Repeat("x", 4500)+"</p>")

	delta1, err := mock.DeltaInbox(ctx, "oid-user-1", "")
	if err != nil || len(delta1.Messages) != 1 || delta1.Messages[0].ID != seeded.ID {
		t.Fatalf("DeltaInbox initial: %v %+v", err, delta1)
	}

	bodyText, err := mock.GetBodyPlainText(ctx, "oid-user-1", "imm-1")
	if err != nil || strings.Contains(bodyText, "bad") || utf8.RuneCountInString(bodyText) != MaxBodyRunes {
		t.Fatalf("GetBodyPlainText unexpected: err=%v runes=%d", err, utf8.RuneCountInString(bodyText))
	}

	// Move to Archive rotates ID, returns OWA WebLink, and records removal in subsequent Inbox delta.
	moved, err := mock.MoveMessage(ctx, "oid-user-1", "imm-1", "archive")
	if err != nil || moved.ID == "imm-1" {
		t.Fatalf("expected rotated Archive ID, got moved=%+v err=%v", moved, err)
	}
	if !strings.HasPrefix(moved.WebLink, "https://outlook.office.com/") {
		t.Fatalf("expected OWA WebLink from MoveMessage, got %q", moved.WebLink)
	}
	newArchiveID := moved.ID

	found, err := mock.FindByInternetMessageID(ctx, "oid-user-1", "<msg-1@example.com>")
	if err != nil || len(found) != 1 || found[0].ID != newArchiveID {
		t.Fatalf("FindByInternetMessageID after Archive move failed: %v %+v", err, found)
	}

	if err := mock.PatchMessage(ctx, "oid-user-1", newArchiveID, MessagePatch{
		AddCategories: []string{"Triage:Processed"},
	}); err != nil {
		t.Fatalf("PatchMessage: %v", err)
	}
	patched, err := mock.GetMessage(ctx, "oid-user-1", newArchiveID)
	if err != nil || strings.Join(patched.Categories, ",") != "Existing,Triage:Processed" {
		t.Fatalf("GetMessage categories: %v %+v", err, patched.Categories)
	}

	delta2, err := mock.DeltaInbox(ctx, "oid-user-1", delta1.DeltaLink)
	if err != nil || len(delta2.Messages) != 0 || len(delta2.RemovedIDs) != 1 {
		t.Fatalf("DeltaInbox incremental expected 0 messages and 1 removal: %v %+v", err, delta2)
	}

	mock.InvalidateDeltaTokens("oid-user-1")
	if _, err := mock.DeltaInbox(ctx, "oid-user-1", delta2.DeltaLink); !errors.Is(err, ErrResyncRequired) {
		t.Fatalf("expected ErrResyncRequired after token invalidation, got %v", err)
	}

	// Subscriptions CRUD + concurrent race hammer.
	const workers = 16
	errCh := make(chan error, workers*8)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			msgID := fmt.Sprintf("race-msg-%d", idx)
			mock.SeedMessage("oid-user-1", MessageSummary{
				ID:                msgID,
				InternetMessageID: fmt.Sprintf("<%s@example.com>", msgID),
				Subject:           "Concurrent",
			}, "text", "Hello")
			if _, err := mock.WalkFolders(ctx, "oid-user-1"); err != nil {
				errCh <- fmt.Errorf("worker %d WalkFolders: %w", idx, err)
			}
			if _, err := mock.DeltaInbox(ctx, "oid-user-1", ""); err != nil {
				errCh <- fmt.Errorf("worker %d DeltaInbox: %w", idx, err)
			}
			if err := mock.PatchMessage(ctx, "oid-user-1", msgID, MessagePatch{AddCategories: []string{"Tag"}}); err != nil {
				errCh <- fmt.Errorf("worker %d PatchMessage: %w", idx, err)
			}
			sub, sErr := mock.CreateSubscription(ctx, CreateSubscriptionRequest{
				Resource:           "users/oid-user-1/mailFolders('Inbox')/messages",
				ChangeType:         "created",
				NotificationURL:    "https://mailchute-hooks.example.com/webhooks/graph",
				ExpirationDateTime: time.Now().Add(24 * time.Hour),
				ClientState:        "cs",
			})
			if sErr != nil {
				errCh <- fmt.Errorf("worker %d CreateSubscription: %w", idx, sErr)
				return
			}
			if _, err := mock.RenewSubscription(ctx, sub.ID, time.Now().Add(48*time.Hour)); err != nil {
				errCh <- fmt.Errorf("worker %d RenewSubscription(%s): %w", idx, sub.ID, err)
			}
			if _, err := mock.ListSubscriptions(ctx); err != nil {
				errCh <- fmt.Errorf("worker %d ListSubscriptions: %w", idx, err)
			}
			if err := mock.DeleteSubscription(ctx, sub.ID); err != nil {
				errCh <- fmt.Errorf("worker %d DeleteSubscription(%s): %w", idx, sub.ID, err)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for opErr := range errCh {
		t.Errorf("concurrent mock operation failed: %v", opErr)
	}
	subs, err := mock.ListSubscriptions(ctx)
	if err != nil {
		t.Fatalf("ListSubscriptions after concurrent hammer: %v", err)
	}
	if len(subs) != 0 {
		t.Fatalf("expected all concurrent subscriptions deleted, got %d remaining: %+v", len(subs), subs)
	}
}

func TestMockMailClientReturnToInboxClearsStaleRemoval(t *testing.T) {
	t.Parallel()

	mock := NewMockMailClient("grp-dev")
	mock.SeedUser(UserProfile{
		ID:                "oid-ret-1",
		UserPrincipalName: "ret@example.com",
		Mail:              "ret@example.com",
		AccountEnabled:    true,
	}, true)
	receipts := mock.SeedFolder("oid-ret-1", Folder{DisplayName: "Receipts", Path: "Receipts"})
	mock.SeedMessage("oid-ret-1", MessageSummary{
		ID:                "msg-ret-1",
		InternetMessageID: "<msg-ret-1@example.com>",
		Subject:           "Roundtrip",
	}, "text", "Hello")

	ctx := context.Background()
	delta1, err := mock.DeltaInbox(ctx, "oid-ret-1", "")
	if err != nil || len(delta1.Messages) != 1 || delta1.Messages[0].ID != "msg-ret-1" {
		t.Fatalf("initial DeltaInbox: err=%v res=%+v", err, delta1)
	}

	// Move out of Inbox (records removal), then move back to Inbox before next delta poll.
	if _, err := mock.MoveMessage(ctx, "oid-ret-1", "msg-ret-1", receipts.ID); err != nil {
		t.Fatalf("MoveMessage out of Inbox: %v", err)
	}
	if _, err := mock.MoveMessage(ctx, "oid-ret-1", "msg-ret-1", "inbox"); err != nil {
		t.Fatalf("MoveMessage back to Inbox: %v", err)
	}

	delta2, err := mock.DeltaInbox(ctx, "oid-ret-1", delta1.DeltaLink)
	if err != nil {
		t.Fatalf("DeltaInbox after return to Inbox: %v", err)
	}
	if len(delta2.Messages) != 1 || delta2.Messages[0].ID != "msg-ret-1" {
		t.Fatalf("expected msg-ret-1 present in delta Messages after returning to Inbox, got %+v", delta2.Messages)
	}
	if len(delta2.RemovedIDs) != 0 {
		t.Fatalf("expected stale removal record cleared when message returns to Inbox, got RemovedIDs=%+v", delta2.RemovedIDs)
	}
}

func TestMockMailClientMoveWebLinkAndGetWebLink(t *testing.T) {
	t.Parallel()

	mock := NewMockMailClient("grp-dev")
	mock.SeedUser(UserProfile{
		ID:                "oid-link-1",
		UserPrincipalName: "link@example.com",
		Mail:              "link@example.com",
		AccountEnabled:    true,
	}, true)
	mock.SeedUser(UserProfile{
		ID:                "oid-out-of-scope",
		UserPrincipalName: "denied@example.com",
		Mail:              "denied@example.com",
		AccountEnabled:    true,
	}, false)

	receipts := mock.SeedFolder("oid-link-1", Folder{DisplayName: "Receipts", Path: "Receipts"})
	mock.SeedMessage("oid-link-1", MessageSummary{
		ID:                "msg-link-1",
		InternetMessageID: "<msg-link-1@example.com>",
		Subject:           "Receipt",
	}, "text", "body")

	ctx := context.Background()

	assertValidOWALink := func(t *testing.T, raw string) {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() != "outlook.office.com" || u.User != nil {
			t.Fatalf("expected valid https://outlook.office.com/... OWA link, got %q (err=%v)", raw, err)
		}
		if u.Path == "" || u.Path == "/" {
			t.Fatalf("expected non-root OWA link path, got %q", raw)
		}
	}

	// GetWebLink on existing message returns valid OWA URL.
	wl, err := mock.GetWebLink(ctx, "oid-link-1", "msg-link-1")
	if err != nil {
		t.Fatalf("GetWebLink existing: %v", err)
	}
	assertValidOWALink(t, wl)

	// MoveMessage to normal folder returns MoveResult with matching ID and valid OWA WebLink.
	movedFolder, err := mock.MoveMessage(ctx, "oid-link-1", "msg-link-1", receipts.ID)
	if err != nil {
		t.Fatalf("MoveMessage folder: %v", err)
	}
	if movedFolder.ID != "msg-link-1" {
		t.Fatalf("expected ID msg-link-1, got %q", movedFolder.ID)
	}
	assertValidOWALink(t, movedFolder.WebLink)

	// MoveMessage to Archive rotates ID and returns valid OWA WebLink for rotated ID.
	movedArch, err := mock.MoveMessage(ctx, "oid-link-1", "msg-link-1", "archive")
	if err != nil {
		t.Fatalf("MoveMessage archive: %v", err)
	}
	if movedArch.ID == "" || movedArch.ID == "msg-link-1" {
		t.Fatalf("expected rotated Archive ID, got %+v", movedArch)
	}
	assertValidOWALink(t, movedArch.WebLink)

	// GetWebLink on rotated ID succeeds; old ID returns NotFound.
	wlArch, err := mock.GetWebLink(ctx, "oid-link-1", movedArch.ID)
	if err != nil {
		t.Fatalf("GetWebLink rotated: %v", err)
	}
	assertValidOWALink(t, wlArch)

	if _, err := mock.GetWebLink(ctx, "oid-link-1", "msg-link-1"); !IsNotFound(err) {
		t.Fatalf("expected IsNotFound for rotated-away ID, got %v", err)
	}

	// GetWebLink on missing message returns NotFound.
	if _, err := mock.GetWebLink(ctx, "oid-link-1", "does-not-exist"); !IsNotFound(err) {
		t.Fatalf("expected IsNotFound for missing message, got %v", err)
	}

	// GetWebLink enforces RBAC access checks on out-of-scope mailbox.
	if _, err := mock.GetWebLink(ctx, "oid-out-of-scope", "msg-link-1"); !IsAccessDenied(err) {
		t.Fatalf("expected IsAccessDenied for out-of-scope mailbox, got %v", err)
	}
}
