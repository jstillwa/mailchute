package mailrun

import (
	"context"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/ir"
)

// ReplayDeferred processes due deferred failures after re-fetching live Graph state.
func (e *Executor) ReplayDeferred(ctx context.Context, user db.User, wfVersion db.WorkflowVersion) error {
	repo := e.db.ForUser(user.ID)
	due, err := repo.ListDueDeferred(ctx)
	if err != nil {
		return err
	}
	if len(due) == 0 {
		return nil
	}
	mailboxID, err := mailboxForUser(user)
	if err != nil {
		return err
	}

	inboxID := e.lookupInboxFolderID(ctx, repo, mailboxID)

	for _, f := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		user, err = e.db.UserByID(ctx, user.ID)
		if err != nil {
			return err
		}
		if !user.SortingEnabled || !user.InRBACGroup {
			return nil
		}
		msg, err := e.graph.GetMessage(ctx, mailboxID, f.ImmutableMsgID)
		if err != nil {
			if graph.IsNotFound(err) {
				_ = repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID)
				continue
			}
			if isOutageError(err) {
				return err
			}
			continue
		}

		// Drop if human already acted (read, flagged, stamped, moved out of Inbox)
		// or if message predates user.EnabledAt (e.g. sorting was paused/re-enabled).
		if msg.IsDraft || msg.IsRead || msg.IsFlagged() || hasCategory(msg.Categories, ProcessedCategory) ||
			(!user.EnabledAt.IsZero() && !msg.ReceivedDateTime.IsZero() && msg.ReceivedDateTime.Before(user.EnabledAt)) ||
			(inboxID != "" && msg.ParentFolderID != "" && msg.ParentFolderID != inboxID) {
			_ = repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID)
			continue
		}

		// Expire after 24h safely to Inbox.
		if !f.CreatedAt.IsZero() && e.now().Sub(f.CreatedAt) >= DeferredExpiry {
			if !user.DryRunOnly {
				_ = e.graph.PatchMessage(ctx, mailboxID, msg.ID, graph.MessagePatch{
					ExistingCategories: msg.Categories,
					AddCategories:      []string{ProcessedCategory},
				})
			}
			_, _ = repo.InsertDecision(ctx, db.Decision{
				ImmutableMsgID:      msg.ID,
				FinalImmutableMsgID: msg.ID,
				InternetMessageID:   msg.InternetMessageID,
				ConversationID:      msg.ConversationID,
				WorkflowVersionID:   wfVersion.ID,
				Sender:              msg.FromAddress(),
				Subject:             msg.Subject,
				ReceivedAt:          msg.ReceivedDateTime,
				TraceJSON:           []byte("{}"),
				DestinationFolder:   ir.BinInbox,
				PreActionJSON:       []byte("{}"),
				DryRun:              user.DryRunOnly,
				Source:              "deferred_expired",
				DecidedAt:           e.now(),
			})
			_ = repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID)
			continue
		}

		if err := e.ProcessMessage(ctx, user, wfVersion, msg, ProcessOptions{Source: "deferred"}); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) lookupInboxFolderID(ctx context.Context, repo *db.UserRepo, mailboxID string) string {
	folders, err := repo.FolderCache(ctx)
	if err == nil && len(folders) > 0 {
		if f, ok := findCachedFolder(folders, ir.BinInbox); ok {
			return f.FolderID
		}
	}
	walked, err := e.graph.WalkFolders(ctx, mailboxID)
	if err != nil {
		return ""
	}
	dbFolders := toDBFolders(walked)
	_ = repo.ReplaceFolderCache(ctx, dbFolders)
	if f, ok := findCachedFolder(dbFolders, ir.BinInbox); ok {
		return f.FolderID
	}
	return ""
}
