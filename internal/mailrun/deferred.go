package mailrun

import (
	"context"
	"errors"
	"strings"
	"time"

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

	inboxID, err := e.lookupInboxFolderID(ctx, repo, mailboxID)
	if err != nil {
		return err
	}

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

		expired := !f.CreatedAt.IsZero() && e.now().Sub(f.CreatedAt) >= DeferredExpiry

		msg, err := e.graph.GetMessage(ctx, mailboxID, f.ImmutableMsgID)
		if err != nil {
			if graph.IsNotFound(err) {
				if cErr := repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID); cErr != nil {
					return cErr
				}
				continue
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if expired {
				e.logger.Warn("mailrun: expiring deferred message after persistent fetch failure",
					"user_id", user.ID,
					"msg_id", f.ImmutableMsgID,
					"error", scrubErrorForDB(err),
				)
				if _, dErr := repo.InsertDecision(ctx, db.Decision{
					ImmutableMsgID:      f.ImmutableMsgID,
					FinalImmutableMsgID: f.ImmutableMsgID,
					WorkflowVersionID:   wfVersion.ID,
					TraceJSON:           []byte("{}"),
					DestinationFolder:   ir.BinInbox,
					PreActionJSON:       []byte("{}"),
					DryRun:              user.DryRunOnly,
					Source:              "deferred_expired",
					DecidedAt:           e.now(),
				}); dErr != nil {
					return dErr
				}
				if cErr := repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID); cErr != nil {
					return cErr
				}
				continue
			}
			if isOutageError(err) {
				return err
			}
			if rErr := e.recordDeferredBackoff(ctx, repo, f, err); rErr != nil {
				return rErr
			}
			continue
		}

		// Do not treat an empty/unknown ParentFolderID as a confirmed Inbox match.
		parentID := strings.TrimSpace(msg.ParentFolderID)
		if parentID == "" {
			if expired {
				e.logger.Warn("mailrun: expiring deferred message with unknown parent folder",
					"user_id", user.ID,
					"msg_id", f.ImmutableMsgID,
				)
				if _, dErr := repo.InsertDecision(ctx, db.Decision{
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
				}); dErr != nil {
					return dErr
				}
				if cErr := repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID); cErr != nil {
					return cErr
				}
				continue
			}
			if rErr := e.recordDeferredBackoff(ctx, repo, f, errors.New("mailrun: message parent folder unknown")); rErr != nil {
				return rErr
			}
			continue
		}

		// Drop if human already acted (read, flagged, stamped, moved out of Inbox)
		// or if message predates user.EnabledAt (e.g. sorting was paused/re-enabled).
		if msg.IsDraft || msg.IsRead || msg.IsFlagged() || hasCategory(msg.Categories, ProcessedCategory) ||
			(!user.EnabledAt.IsZero() && !msg.ReceivedDateTime.IsZero() && msg.ReceivedDateTime.Before(user.EnabledAt)) ||
			parentID != inboxID {
			if cErr := repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID); cErr != nil {
				return cErr
			}
			continue
		}

		// Expire after 24h safely to Inbox.
		if expired {
			if !user.DryRunOnly {
				if pErr := e.graph.PatchMessage(ctx, mailboxID, msg.ID, graph.MessagePatch{
					ExistingCategories: msg.Categories,
					AddCategories:      []string{ProcessedCategory},
					ETag:               msg.ETag,
				}); pErr != nil {
					if graph.IsNotFound(pErr) {
						if cErr := repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID); cErr != nil {
							return cErr
						}
						continue
					}
					return pErr
				}
			}
			if _, dErr := repo.InsertDecision(ctx, db.Decision{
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
			}); dErr != nil {
				return dErr
			}
			if cErr := repo.ClearFailure(ctx, FailureScopeInbox, f.ImmutableMsgID); cErr != nil {
				return cErr
			}
			continue
		}

		if err := e.ProcessMessage(ctx, user, wfVersion, msg, ProcessOptions{Source: "deferred"}); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) recordDeferredBackoff(ctx context.Context, repo *db.UserRepo, f db.Failure, err error) error {
	shift := min(f.Attempts, 4)
	delay := min(e.deferredWait*time.Duration(1<<shift), time.Hour)
	_, rErr := repo.RecordFailure(ctx, db.Failure{
		Scope:          FailureScopeInbox,
		ImmutableMsgID: f.ImmutableMsgID,
		Kind:           db.FailureDeferred,
		LastError:      scrubErrorForDB(err),
		NextRetryAt:    e.now().Add(delay),
	})
	return rErr
}

func (e *Executor) lookupInboxFolderID(ctx context.Context, repo *db.UserRepo, mailboxID string) (string, error) {
	folders, err := repo.FolderCache(ctx)
	if err == nil && len(folders) > 0 {
		if f, ok := findCachedFolder(folders, ir.BinInbox); ok && strings.TrimSpace(f.FolderID) != "" {
			return strings.TrimSpace(f.FolderID), nil
		}
	}
	walked, err := e.graph.WalkFolders(ctx, mailboxID)
	if err != nil {
		return "", err
	}
	dbFolders := toDBFolders(walked)
	if err := repo.ReplaceFolderCache(ctx, dbFolders); err != nil {
		return "", err
	}
	if f, ok := findCachedFolder(dbFolders, ir.BinInbox); ok && strings.TrimSpace(f.FolderID) != "" {
		return strings.TrimSpace(f.FolderID), nil
	}
	return "", errors.New("mailrun: Inbox folder not found")
}
