package mailrun

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/ir"
)

// ProcessMessage evaluates and optionally executes one message for user under wfVersion.
func (e *Executor) ProcessMessage(
	ctx context.Context,
	user db.User,
	wfVersion db.WorkflowVersion,
	msg graph.MessageSummary,
	opts ProcessOptions,
) error {
	repo := e.db.ForUser(user.ID)
	mailboxID, err := mailboxForUser(user)
	if err != nil {
		return err
	}

	// Poison guard: skip already-quarantined poison messages.
	if f, fErr := repo.Failure(ctx, FailureScopeInbox, msg.ID); fErr == nil && f.Kind == db.FailurePoison && f.Attempts >= MaxPoisonAttempts {
		return nil
	}

	// Freshness & human-action guards.
	if msg.IsDraft || hasCategory(msg.Categories, ProcessedCategory) {
		return nil
	}
	if !opts.AllowBackfill && !user.EnabledAt.IsZero() && !msg.ReceivedDateTime.IsZero() && msg.ReceivedDateTime.Before(user.EnabledAt) {
		return nil
	}
	if msg.IsRead || msg.IsFlagged() {
		return nil
	}

	wf, err := ir.Parse(wfVersion.IRJSON)
	if err != nil {
		return e.handleMessageError(ctx, repo, msg.ID, fmt.Errorf("parse workflow IR: %w", err))
	}

	// Lazy body fetch: GetBodyPlainText runs ONLY when Trace reaches a decider node.
	var (
		bodyFetched bool
		cachedBody  string
		bodyErr     error
	)
	var deciderFn engine.DeciderFunc
	if e.decider != nil {
		baseDecide := decider.ToEngineFunc(e.decider, user.ID, e.stormLimiter)
		deciderFn = func(dCtx context.Context, node *ir.Node, em engine.Email) (engine.DeciderAnswer, error) {
			if !bodyFetched {
				bodyFetched = true
				cachedBody, bodyErr = e.graph.GetBodyPlainText(dCtx, mailboxID, msg.ID)
			}
			if bodyErr != nil {
				return engine.DeciderAnswer{}, bodyErr
			}
			em.Body = cachedBody
			return baseDecide(dCtx, node, em)
		}
	}

	em := graphMessageToEngineEmail(msg)
	res, err := engine.Trace(ctx, wf, em, engine.Deps{
		Now:             e.now(),
		GALMemberLookup: e.db.IsGALMember,
		KnownThread: func(kCtx context.Context, conversationID string) (engine.ThreadRoute, bool, error) {
			cr, kErr := repo.ConversationRoute(kCtx, conversationID)
			if errors.Is(kErr, db.ErrNotFound) {
				return engine.ThreadRoute{}, false, nil
			}
			if kErr != nil {
				return engine.ThreadRoute{}, false, kErr
			}
			return engine.ThreadRoute{
				OriginNodeID:      ir.NodeID(cr.OriginNodeID),
				DestinationFolder: cr.DestinationFolder,
				WorkflowVersionID: cr.WorkflowVersionID,
			}, true, nil
		},
		Decide: deciderFn,
	})
	if err != nil {
		return e.handleMessageError(ctx, repo, msg.ID, err)
	}

	// Enforce folder_cache + Deleted Items guard for PlacementMoveFolder.
	destFolderID := ""
	if res.Effects.Placement == ir.PlacementMoveFolder {
		resolvedID, safeOK, fErr := e.resolveDestinationFolder(ctx, user, repo, mailboxID, res.Effects.Folder)
		if fErr != nil {
			return e.handleMessageError(ctx, repo, msg.ID, fErr)
		}
		if !safeOK {
			e.logger.Warn("mailrun: rejected move to folder under Deleted Items; keeping in Inbox",
				"user_id", user.ID,
				"msg_id", msg.ID,
			)
			res.Effects.Placement = ir.PlacementKeepInbox
			res.Effects.Folder = ir.BinInbox
			res.Effects.TrackThread = false
			res.Effects.TrackNodeID = ""
		} else {
			destFolderID = resolvedID
		}
	} else if res.Effects.Placement == ir.PlacementArchive {
		destFolderID = "archive"
	} else if res.Effects.Placement == ir.PlacementDelete {
		destFolderID = "deleteditems"
	}

	traceJSON, err := encodeJSON(res)
	if err != nil {
		return err
	}
	pre := PreActionState{
		ParentFolderID: msg.ParentFolderID,
		IsRead:         msg.IsRead,
		FlagStatus:     msg.Flag.FlagStatus,
		Categories:     append([]string(nil), msg.Categories...),
	}
	preJSON, err := encodeJSON(pre)
	if err != nil {
		return err
	}

	src := sourceOrDefault(opts.Source)

	// Shadow Mode: log dry-run decision only, perform ZERO Graph mutations.
	if user.DryRunOnly {
		if _, err := repo.InsertDecision(ctx, db.Decision{
			ImmutableMsgID:      msg.ID,
			FinalImmutableMsgID: msg.ID,
			InternetMessageID:   msg.InternetMessageID,
			ConversationID:      msg.ConversationID,
			WorkflowVersionID:   wfVersion.ID,
			Sender:              msg.FromAddress(),
			Subject:             msg.Subject,
			ReceivedAt:          msg.ReceivedDateTime,
			TraceJSON:           traceJSON,
			DestinationFolder:   res.Effects.Folder,
			PreActionJSON:       preJSON,
			DeciderProvider:     res.Usage.Provider,
			DeciderModel:        res.Usage.Model,
			InputTokens:         int64(res.Usage.InputTokens),
			OutputTokens:        int64(res.Usage.OutputTokens),
			DryRun:              true,
			Source:              src,
			DecidedAt:           e.now(),
		}); err != nil {
			return err
		}
		return repo.ClearFailure(ctx, FailureScopeInbox, msg.ID)
	}

	// Move-rate safety circuit breaker before executing live moves.
	if isMovePlacement(res.Effects.Placement) && e.moveRates.wouldExceed(user.ID, 1) {
		if sErr := repo.SetSortingEnabled(ctx, false); sErr != nil {
			e.logger.Error("mailrun: failed to auto-pause sorting on move-rate breach", "user_id", user.ID, "error", sErr.Error())
		}
		e.logger.Error("mailrun: move-rate circuit breaker tripped (>50 moves in 10m); paused user sorting",
			"user_id", user.ID,
			"msg_id", msg.ID,
		)
		return ErrMoveRateExceeded
	}

	// Loop guard: drop Jira/JSM integrations for Atlassian notification emails before rate and cap checks.
	if len(res.Effects.Integrations) > 0 {
		kept, fErr := e.filterJiraLoopIntegrations(ctx, repo, user.ID, msg, res.Effects.Integrations)
		if fErr != nil {
			return fErr
		}
		res.Effects.Integrations = kept
	}

	// Integration-rate circuit breaker and per-user pending-delivery cap.
	if len(res.Effects.Integrations) > 0 {
		if e.intRates.wouldExceed(user.ID, len(res.Effects.Integrations)) {
			if sErr := repo.SetSortingEnabled(ctx, false); sErr != nil {
				e.logger.Error("mailrun: failed to auto-pause sorting on integration-rate breach", "user_id", user.ID, "error", sErr.Error())
			}
			e.logger.Error("mailrun: integration-rate circuit breaker tripped; paused user sorting",
				"user_id", user.ID,
				"msg_id", msg.ID,
			)
			return ErrIntegrationRateExceeded
		}
		pending, pErr := repo.CountPendingDeliveries(ctx)
		if pErr != nil {
			return pErr
		}
		if pending+int64(len(res.Effects.Integrations)) > int64(e.maxPendingDeliveries) {
			return db.ErrPendingDeliveriesLimit
		}
	}

	planned := PlannedEffects{
		Placement:           res.Effects.Placement,
		Folder:              res.Effects.Folder,
		DestinationFolderID: destFolderID,
		Categories:          append([]string(nil), res.Effects.Categories...),
		MarkRead:            res.Effects.MarkRead,
		Flag:                res.Effects.Flag,
		TrackThread:         res.Effects.TrackThread,
		TrackNodeID:         res.Effects.TrackNodeID,
		Sender:              msg.FromAddress(),
		Subject:             msg.Subject,
		ConversationID:      msg.ConversationID,
		TraceJSON:           traceJSON,
		DeciderProvider:     res.Usage.Provider,
		DeciderModel:        res.Usage.Model,
		InputTokens:         int64(res.Usage.InputTokens),
		OutputTokens:        int64(res.Usage.OutputTokens),
		Source:              src,
		Integrations:        res.Effects.Integrations,
	}
	plannedJSON, err := encodeJSON(planned)
	if err != nil {
		return err
	}

	intent := db.Intent{
		ImmutableMsgID:     msg.ID,
		WorkflowVersionID:  wfVersion.ID,
		InternetMessageID:  msg.InternetMessageID,
		ReceivedAt:         msg.ReceivedDateTime,
		PlannedEffectsJSON: plannedJSON,
		AppliedEffectsJSON: []byte("{}"),
		PreActionJSON:      preJSON,
		Status:             db.IntentPlanned,
	}

	created, err := repo.CreateIntent(ctx, intent)
	if err != nil {
		return err
	}
	if !created {
		existing, gErr := repo.Intent(ctx, msg.ID, wfVersion.ID)
		if gErr != nil {
			return gErr
		}
		if existing.Status == db.IntentDone || existing.Status == db.IntentOutcomeUnknown {
			return nil
		}
		return e.reconcileOneIntent(ctx, user, repo, mailboxID, existing)
	}

	if err := e.executeLiveIntent(ctx, user, repo, mailboxID, intent, planned, pre, msg, bodyFetched, cachedBody); err != nil {
		return e.handleMessageError(ctx, repo, msg.ID, err)
	}
	return nil
}

func (e *Executor) filterJiraLoopIntegrations(
	ctx context.Context,
	repo *db.UserRepo,
	userID string,
	msg graph.MessageSummary,
	integrations []engine.PlannedIntegration,
) ([]engine.PlannedIntegration, error) {
	if len(integrations) == 0 {
		return integrations, nil
	}
	reason, isLoop := graph.IsAtlassianNotification(msg)
	if !isLoop {
		return integrations, nil
	}
	kept := make([]engine.PlannedIntegration, 0, len(integrations))
	for _, pi := range integrations {
		conn, cErr := repo.GetConnection(ctx, pi.ConnectionID)
		if cErr != nil {
			if errors.Is(cErr, db.ErrNotFound) {
				kept = append(kept, pi)
				continue
			}
			return nil, cErr
		}
		if conn.Provider == "jira" {
			e.jiraLoopSkipped.Add(1)
			e.logger.Info("skipped jira integration for atlassian notification email",
				"user_id", userID,
				"msg_id", msg.ID,
				"node_id", pi.NodeID,
				"connection_id", pi.ConnectionID,
				"provider", conn.Provider,
				"reason", reason,
			)
			continue
		}
		kept = append(kept, pi)
	}
	return kept, nil
}

func (e *Executor) resolveDestinationFolder(
	ctx context.Context,
	user db.User,
	repo *db.UserRepo,
	mailboxID string,
	folderPath string,
) (folderID string, safe bool, err error) {
	allowCreate := !user.DryRunOnly
	folders, err := repo.FolderCache(ctx)
	if err != nil {
		return "", false, err
	}
	if folderCacheStale(folders, e.now()) {
		return e.refreshAndResolveFolder(ctx, repo, mailboxID, folderPath, allowCreate)
	}
	if f, ok := findCachedFolder(folders, folderPath); ok {
		if f.IsUnderDeletedItems {
			return "", false, nil
		}
		return f.FolderID, true, nil
	}
	return e.refreshAndResolveFolder(ctx, repo, mailboxID, folderPath, allowCreate)
}

func (e *Executor) refreshAndResolveFolder(
	ctx context.Context,
	repo *db.UserRepo,
	mailboxID string,
	folderPath string,
	allowCreate bool,
) (string, bool, error) {
	walked, err := e.graph.WalkFolders(ctx, mailboxID)
	if err != nil {
		return "", false, err
	}
	dbFolders := toDBFolders(walked)
	if err := repo.ReplaceFolderCache(ctx, dbFolders); err != nil {
		return "", false, err
	}
	if f, ok := findCachedFolder(dbFolders, folderPath); ok {
		if f.IsUnderDeletedItems {
			return "", false, nil
		}
		return f.FolderID, true, nil
	}

	if isDeletedItemsName(folderPath) {
		return "", false, nil
	}
	if !allowCreate {
		return "", true, nil
	}
	created, err := e.graph.CreateFolder(ctx, mailboxID, folderPath)
	if err != nil {
		if errors.Is(err, graph.ErrDeletedItemsDestination) {
			return "", false, nil
		}
		return "", false, err
	}
	if created.IsUnderDeletedItems || created.IsDeletedItemsRoot {
		return "", false, nil
	}

	// Refresh cache after creating folder.
	if walked2, wErr := e.graph.WalkFolders(ctx, mailboxID); wErr == nil {
		_ = repo.ReplaceFolderCache(ctx, toDBFolders(walked2))
	}
	return created.ID, true, nil
}

func (e *Executor) handleMessageError(ctx context.Context, repo *db.UserRepo, msgID string, err error) error {
	if isOutageError(err) {
		prevAttempts := 0
		if existing, fErr := repo.Failure(ctx, FailureScopeInbox, msgID); fErr == nil {
			prevAttempts = existing.Attempts
		}
		shift := min(prevAttempts, 4)
		delay := min(e.deferredWait*time.Duration(1<<shift), time.Hour)
		_, rErr := repo.RecordFailure(ctx, db.Failure{
			Scope:          FailureScopeInbox,
			ImmutableMsgID: msgID,
			Kind:           db.FailureDeferred,
			LastError:      scrubErrorForDB(err),
			NextRetryAt:    e.now().Add(delay),
		})
		if rErr != nil {
			return rErr
		}
		return nil // deferred cleanly so deterministic rules & delta cursor advance
	}

	if isMessagePoisonError(err) {
		attempts, rErr := repo.RecordFailure(ctx, db.Failure{
			Scope:          FailureScopeInbox,
			ImmutableMsgID: msgID,
			Kind:           db.FailurePoison,
			LastError:      scrubErrorForDB(err),
		})
		if rErr != nil {
			return rErr
		}
		if attempts >= MaxPoisonAttempts {
			e.logger.Warn("mailrun: message quarantined as poison",
				"user_id", repo.UserID(),
				"msg_id", msgID,
				"attempts", attempts,
			)
		}
		return nil
	}
	return err
}

func graphMessageToEngineEmail(msg graph.MessageSummary) engine.Email {
	to := make([]string, 0, len(msg.ToRecipients))
	for _, r := range msg.ToRecipients {
		if a := strings.TrimSpace(r.EmailAddress.Address); a != "" {
			to = append(to, a)
		}
	}
	cc := make([]string, 0, len(msg.CcRecipients))
	for _, r := range msg.CcRecipients {
		if a := strings.TrimSpace(r.EmailAddress.Address); a != "" {
			cc = append(cc, a)
		}
	}
	return engine.Email{
		ImmutableID:        msg.ID,
		ConversationID:     msg.ConversationID,
		FromAddress:        msg.FromAddress(),
		FromName:           msg.FromName(),
		To:                 to,
		Cc:                 cc,
		Subject:            msg.Subject,
		Body:               msg.BodyPreview,
		HasAttachments:     msg.HasAttachments,
		HasListUnsubscribe: msg.HasUnsubscribeHeader(),
		ReceivedAt:         msg.ReceivedDateTime,
	}
}

type rateWindow struct {
	limit     int
	window    time.Duration
	now       func() time.Time
	mu        sync.Mutex
	hits      map[string][]time.Time
	lastSweep time.Time
}

func newRateWindow(limit int, window time.Duration, now func() time.Time) *rateWindow {
	return &rateWindow{
		limit:  limit,
		window: window,
		now:    now,
		hits:   make(map[string][]time.Time),
	}
}

func (w *rateWindow) pruneLocked(now time.Time) time.Time {
	cutoff := now.Add(-w.window)
	if w.lastSweep.IsZero() || now.Sub(w.lastSweep) >= w.window {
		w.lastSweep = now
		for uid, ts := range w.hits {
			kept := ts[:0]
			for _, t := range ts {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(w.hits, uid)
			} else {
				w.hits[uid] = kept
			}
		}
	}
	return cutoff
}

func (w *rateWindow) wouldExceed(userID string, count int) bool {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	cutoff := w.pruneLocked(now)
	ts := w.hits[userID]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(w.hits, userID)
		return count > w.limit
	}
	w.hits[userID] = kept
	return len(kept)+count > w.limit
}

func (w *rateWindow) record(userID string, count int) {
	if count <= 0 {
		return
	}
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	cutoff := w.pruneLocked(now)
	ts := w.hits[userID]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	for i := 0; i < count; i++ {
		kept = append(kept, now)
	}
	w.hits[userID] = kept
}

func isOutageError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, decider.ErrStormCap) ||
		errors.Is(err, decider.ErrRateLimited) ||
		errors.Is(err, decider.ErrTransient) ||
		errors.Is(err, decider.ErrAuth) ||
		errors.Is(err, decider.ErrRedirectRefused) ||
		errors.Is(err, graph.ErrAmbiguousOutcome) {
		return true
	}
	var ge *graph.GraphError
	if errors.As(err, &ge) {
		return ge.Status == http.StatusTooManyRequests || (ge.Status >= 500 && ge.Status <= 599) || ge.IsAccessDenied()
	}
	return false
}

func isMessagePoisonError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, decider.ErrSafetyBlocked) || errors.Is(err, decider.ErrBadRequest) {
		return true
	}
	var ge *graph.GraphError
	if errors.As(err, &ge) {
		return ge.Status >= 400 && ge.Status < 500 && ge.Status != http.StatusTooManyRequests && !ge.IsAccessDenied()
	}
	return strings.Contains(err.Error(), "parse workflow IR")
}

func scrubErrorForDB(err error) string {
	var ge *graph.GraphError
	if errors.As(err, &ge) {
		return ge.Error()
	}
	if errors.Is(err, decider.ErrStormCap) {
		return decider.ErrStormCap.Error()
	}
	if errors.Is(err, decider.ErrRateLimited) {
		return decider.ErrRateLimited.Error()
	}
	if errors.Is(err, decider.ErrTransient) {
		return decider.ErrTransient.Error()
	}
	if errors.Is(err, decider.ErrSafetyBlocked) {
		return decider.ErrSafetyBlocked.Error()
	}
	return err.Error()
}

func folderCacheStale(folders []db.Folder, now time.Time) bool {
	if len(folders) == 0 {
		return true
	}
	oldest := folders[0].UpdatedAt
	for _, f := range folders[1:] {
		if f.UpdatedAt.Before(oldest) {
			oldest = f.UpdatedAt
		}
	}
	return now.Sub(oldest) > FolderCacheTTL
}

func findCachedFolder(folders []db.Folder, path string) (db.Folder, bool) {
	target := strings.TrimSpace(path)
	for _, f := range folders {
		if strings.EqualFold(strings.TrimSpace(f.Path), target) {
			return f, true
		}
	}
	return db.Folder{}, false
}

func toDBFolders(in []graph.Folder) []db.Folder {
	out := make([]db.Folder, 0, len(in))
	for _, f := range in {
		out = append(out, db.Folder{
			Path:                f.Path,
			FolderID:            f.ID,
			ParentID:            f.ParentFolderID,
			IsUnderDeletedItems: f.IsUnderDeletedItems || f.IsDeletedItemsRoot,
			ItemCount:           int64(f.TotalItemCount),
		})
	}
	return out
}

func isDeletedItemsName(path string) bool {
	first := strings.SplitN(strings.TrimSpace(path), "/", 2)[0]
	return strings.EqualFold(first, "Deleted Items") || strings.EqualFold(first, "deleteditems")
}
