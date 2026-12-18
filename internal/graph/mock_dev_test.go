//go:build devmode

package graph

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMockMailClientConcurrentAndFullLifecycle(t *testing.T) {
	t.Parallel()

	mock := NewMockMailClient("grp-mailsorter-enabled")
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
	inGroup, err := mock.CheckGroupMember(ctx, "oid-user-1", "grp-mailsorter-enabled")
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

	// Move to Archive rotates ID and records removal in subsequent Inbox delta.
	newArchiveID, err := mock.MoveMessage(ctx, "oid-user-1", "imm-1", "archive")
	if err != nil || newArchiveID == "imm-1" {
		t.Fatalf("expected rotated Archive ID, got newID=%q err=%v", newArchiveID, err)
	}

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
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			msgID := fmt.Sprintf("race-msg-%d", idx)
			mock.SeedMessage("oid-user-1", MessageSummary{
				ID:                msgID,
				InternetMessageID: fmt.Sprintf("<%s@example.com>", msgID),
				Subject:           "Concurrent",
			}, "text", "Hello")
			_, _ = mock.WalkFolders(ctx, "oid-user-1")
			_, _ = mock.DeltaInbox(ctx, "oid-user-1", "")
			_ = mock.PatchMessage(ctx, "oid-user-1", msgID, MessagePatch{AddCategories: []string{"Tag"}})
			sub, sErr := mock.CreateSubscription(ctx, CreateSubscriptionRequest{
				Resource:           "users/oid-user-1/mailFolders('Inbox')/messages",
				ChangeType:         "created",
				NotificationURL:    "https://mailchute-hooks.example.com/webhooks/graph",
				ExpirationDateTime: time.Now().Add(24 * time.Hour),
				ClientState:        "cs",
			})
			if sErr == nil {
				_, _ = mock.RenewSubscription(ctx, sub.ID, time.Now().Add(48*time.Hour))
				_, _ = mock.ListSubscriptions(ctx)
				_ = mock.DeleteSubscription(ctx, sub.ID)
			}
		}(i)
	}
	wg.Wait()
}
