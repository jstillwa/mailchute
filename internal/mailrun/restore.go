package mailrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/ir"
)

// RestoreRequest targets either explicit DecisionIDs or all un-restored live
// decisions since Since.
type RestoreRequest struct {
	DecisionIDs []int64
	Since       time.Time
}

// RestoreItemStatus reports the per-message outcome of a bulk undo.
type RestoreItemStatus string

const (
	RestoreStatusRestored RestoreItemStatus = "restored"
	RestoreStatusConflict RestoreItemStatus = "conflict"
	RestoreStatusMissing  RestoreItemStatus = "missing"
	RestoreStatusSkipped  RestoreItemStatus = "skipped"
	RestoreStatusError    RestoreItemStatus = "error"
)

// RestoreItemResult is one per-decision outcome inside RestoreReport.
type RestoreItemResult struct {
	DecisionID int64
	Status     RestoreItemStatus
	Reason     string
}

// RestoreReport summarizes a conflict-aware Bulk Mail Undo run.
type RestoreReport struct {
	Results       []RestoreItemResult
	RestoredCount int
	ConflictCount int
	MissingCount  int
	SkippedCount  int
	ErrorCount    int
	SortingPaused bool
}

// RestoreMoves reverses only app-changed fields on each targeted decision,
// preserves Triage:Processed so restored items are not immediately re-filed,
// atomically pauses user sorting when restoring live decisions, and reports
// per-row conflicts or purged messages without aborting the batch.
func (e *Executor) RestoreMoves(ctx context.Context, user db.User, req RestoreRequest) (RestoreReport, error) {
	var report RestoreReport
	repo := e.db.ForUser(user.ID)
	mailboxID, err := mailboxForUser(user)
	if err != nil {
		return report, err
	}

	var decisions []db.Decision
	if len(req.DecisionIDs) > 0 {
		for _, id := range req.DecisionIDs {
			dc, dErr := repo.Decision(ctx, id)
			if errors.Is(dErr, db.ErrNotFound) {
				report.MissingCount++
				report.Results = append(report.Results, RestoreItemResult{
					DecisionID: id,
					Status:     RestoreStatusMissing,
					Reason:     "decision record not found for user",
				})
				continue
			}
			if dErr != nil {
				return report, dErr
			}
			decisions = append(decisions, dc)
		}
	} else if !req.Since.IsZero() {
		listed, lErr := repo.ListDecisions(ctx, db.DecisionQuery{
			Since:          req.Since,
			UnrestoredOnly: true,
			LiveOnly:       true,
			Limit:          1000,
		})
		if lErr != nil {
			return report, lErr
		}
		decisions = listed
	}

	if len(decisions) == 0 {
		return report, nil
	}

	hasUnrestoredLive := false
	for _, dc := range decisions {
		if !dc.DryRun && dc.RestoredAt.IsZero() {
			hasUnrestoredLive = true
			break
		}
	}
	if hasUnrestoredLive {
		// Pause sorting immediately so the broken workflow cannot re-sort restored mail.
		if err := repo.SetSortingEnabled(ctx, false); err != nil {
			return report, fmt.Errorf("mailrun: pause sorting before restore: %w", err)
		}
		report.SortingPaused = true
	}

	folders, _ := repo.FolderCache(ctx)
	if folderCacheStale(folders, e.now()) {
		if walked, wErr := e.graph.WalkFolders(ctx, mailboxID); wErr == nil {
			folders = toDBFolders(walked)
			_ = repo.ReplaceFolderCache(ctx, folders)
		}
	}

	for _, dc := range decisions {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		item := e.restoreSingleDecision(ctx, repo, mailboxID, folders, dc)
		report.Results = append(report.Results, item)
		switch item.Status {
		case RestoreStatusRestored:
			report.RestoredCount++
		case RestoreStatusConflict:
			report.ConflictCount++
		case RestoreStatusMissing:
			report.MissingCount++
		case RestoreStatusSkipped:
			report.SkippedCount++
		case RestoreStatusError:
			report.ErrorCount++
		}
	}

	return report, nil
}

func (e *Executor) restoreSingleDecision(
	ctx context.Context,
	repo *db.UserRepo,
	mailboxID string,
	folders []db.Folder,
	dc db.Decision,
) RestoreItemResult {
	if !dc.RestoredAt.IsZero() {
		return RestoreItemResult{
			DecisionID: dc.ID,
			Status:     RestoreStatusSkipped,
			Reason:     "already restored",
		}
	}
	if dc.DryRun {
		return RestoreItemResult{
			DecisionID: dc.ID,
			Status:     RestoreStatusSkipped,
			Reason:     "dry-run decision made no mailbox changes",
		}
	}

	var pre PreActionState
	if len(dc.PreActionJSON) > 0 {
		_ = json.Unmarshal(dc.PreActionJSON, &pre)
	}

	var traceRes engine.Result
	if len(dc.TraceJSON) > 0 {
		_ = json.Unmarshal(dc.TraceJSON, &traceRes)
	}
	effects := traceRes.Effects
	if effects.Placement == "" {
		effects.Placement, effects.Folder = inferPlacementFromDest(dc.DestinationFolder)
	}

	primaryID := strings.TrimSpace(dc.FinalImmutableMsgID)
	if primaryID == "" {
		primaryID = dc.ImmutableMsgID
	}

	expectedDestFolderID := resolveExpectedDestFolderID(folders, effects)
	msg, found, err := e.lookupMessageWithFallback(ctx, mailboxID, primaryID, dc.InternetMessageID, expectedDestFolderID)
	if err != nil {
		return RestoreItemResult{
			DecisionID: dc.ID,
			Status:     RestoreStatusError,
			Reason:     scrubErrorForDB(err),
		}
	}
	if !found {
		return RestoreItemResult{
			DecisionID: dc.ID,
			Status:     RestoreStatusMissing,
			Reason:     "message not found or permanently purged",
		}
	}

	if reason, conflict := detectRestoreConflict(msg, pre, effects, expectedDestFolderID); conflict {
		return RestoreItemResult{
			DecisionID: dc.ID,
			Status:     RestoreStatusConflict,
			Reason:     reason,
		}
	}

	currentID := msg.ID
	movedBack := false
	if isMovePlacement(effects.Placement) && pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID {
		moved, moveErr := e.graph.MoveMessage(ctx, mailboxID, currentID, pre.ParentFolderID)
		if moveErr != nil {
			if graph.IsNotFound(moveErr) {
				return RestoreItemResult{
					DecisionID: dc.ID,
					Status:     RestoreStatusMissing,
					Reason:     "message disappeared before move reversal",
				}
			}
			return RestoreItemResult{
				DecisionID: dc.ID,
				Status:     RestoreStatusError,
				Reason:     scrubErrorForDB(moveErr),
			}
		}
		currentID = moved.ID
		movedBack = true
	}

	patch := buildReversePatch(msg.Categories, pre, effects)
	if movedBack {
		// Re-read post-move categories and ETag in PatchMessage for conflict-safe If-Match.
		patch.ExistingCategories = nil
	} else {
		patch.ETag = msg.ETag
	}
	if err := e.graph.PatchMessage(ctx, mailboxID, currentID, patch); err != nil {
		if graph.IsNotFound(err) {
			return RestoreItemResult{
				DecisionID: dc.ID,
				Status:     RestoreStatusMissing,
				Reason:     "message disappeared before property reversal",
			}
		}
		return RestoreItemResult{
			DecisionID: dc.ID,
			Status:     RestoreStatusError,
			Reason:     scrubErrorForDB(err),
		}
	}

	if err := repo.MarkDecisionRestored(ctx, dc.ID); err != nil && !errors.Is(err, db.ErrNotFound) {
		return RestoreItemResult{
			DecisionID: dc.ID,
			Status:     RestoreStatusError,
			Reason:     scrubErrorForDB(err),
		}
	}

	if dc.ConversationID != "" && effects.TrackThread {
		_ = repo.DeleteConversationRoute(ctx, dc.ConversationID)
	}

	return RestoreItemResult{
		DecisionID: dc.ID,
		Status:     RestoreStatusRestored,
		Reason:     "restored app-changed fields while keeping Triage:Processed",
	}
}

func detectRestoreConflict(
	msg graph.MessageSummary,
	pre PreActionState,
	effects engine.Effects,
	expectedDestFolderID string,
) (string, bool) {
	if isMovePlacement(effects.Placement) {
		if pre.ParentFolderID != "" && msg.ParentFolderID == pre.ParentFolderID {
			return "message was already moved back to its original folder", true
		}
		if expectedDestFolderID != "" && msg.ParentFolderID != expectedDestFolderID {
			return "message was moved to a different folder after sorting", true
		}
	} else if pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID {
		return "message was moved out of its original folder by user", true
	}

	expectedRead := pre.IsRead || effects.MarkRead
	if msg.IsRead != expectedRead {
		return "read state changed after sorting", true
	}

	expectedFlagged := strings.EqualFold(pre.FlagStatus, "flagged") || effects.Flag
	if msg.IsFlagged() != expectedFlagged {
		return "flag state changed after sorting", true
	}

	expectedCats := graph.MergeCategories(
		pre.Categories,
		append(append([]string(nil), effects.Categories...), ProcessedCategory),
		nil,
	)
	if !categoriesEqual(msg.Categories, expectedCats) {
		return "categories changed after sorting", true
	}

	return "", false
}

func buildReversePatch(liveCategories []string, pre PreActionState, effects engine.Effects) graph.MessagePatch {
	var patch graph.MessagePatch

	if effects.MarkRead && !pre.IsRead {
		f := false
		patch.IsRead = &f
	}
	if effects.Flag && !strings.EqualFold(pre.FlagStatus, "flagged") {
		nf := "notFlagged"
		patch.FlagStatus = &nf
	}

	preSet := make(map[string]bool, len(pre.Categories))
	for _, c := range pre.Categories {
		if k := strings.ToLower(strings.TrimSpace(c)); k != "" {
			preSet[k] = true
		}
	}

	// Remove ONLY categories added by the app, keeping Triage:Processed intact.
	var removeCats []string
	for _, added := range effects.Categories {
		trimmed := strings.TrimSpace(added)
		if trimmed == "" || strings.EqualFold(trimmed, ProcessedCategory) {
			continue
		}
		if !preSet[strings.ToLower(trimmed)] {
			removeCats = append(removeCats, trimmed)
		}
	}
	if len(removeCats) > 0 {
		patch.ExistingCategories = liveCategories
		patch.RemoveCategories = removeCats
	}
	return patch
}

func resolveExpectedDestFolderID(folders []db.Folder, effects engine.Effects) string {
	switch effects.Placement {
	case ir.PlacementMoveFolder:
		if f, ok := findCachedFolder(folders, effects.Folder); ok {
			return f.FolderID
		}
	case ir.PlacementArchive:
		if f, ok := findCachedFolder(folders, ir.BinArchive); ok {
			return f.FolderID
		}
	case ir.PlacementDelete:
		if f, ok := findCachedFolder(folders, ir.BinDeletedItems); ok {
			return f.FolderID
		}
	}
	return ""
}

func inferPlacementFromDest(dest string) (ir.Placement, string) {
	switch strings.ToLower(strings.TrimSpace(dest)) {
	case "", "inbox":
		return ir.PlacementKeepInbox, ir.BinInbox
	case "archive":
		return ir.PlacementArchive, ir.BinArchive
	case "deleted items", "deleteditems":
		return ir.PlacementDelete, ir.BinDeletedItems
	default:
		return ir.PlacementMoveFolder, dest
	}
}

func categoriesEqual(a, b []string) bool {
	setA := make(map[string]bool, len(a))
	for _, c := range a {
		if k := strings.ToLower(strings.TrimSpace(c)); k != "" {
			setA[k] = true
		}
	}
	setB := make(map[string]bool, len(b))
	for _, c := range b {
		if k := strings.ToLower(strings.TrimSpace(c)); k != "" {
			setB[k] = true
		}
	}
	if len(setA) != len(setB) {
		return false
	}
	for k := range setA {
		if !setB[k] {
			return false
		}
	}
	return true
}
