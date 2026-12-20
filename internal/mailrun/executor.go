// Package mailrun implements the durable per-message execution state machine,
// conflict-aware bulk undo, and single-flight lease-fenced delta runner.
package mailrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	ProcessedCategory            = "Triage:Processed"
	FailureScopeInbox            = "inbox"
	MaxPoisonAttempts            = 3
	MoveRateLimit                = 50
	MoveRateWindow               = 10 * time.Minute
	DefaultIntegrationRateLimit  = 50
	DefaultIntegrationRateWindow = 10 * time.Minute
	DeferredExpiry               = 24 * time.Hour
	FolderCacheTTL               = 60 * time.Minute
	DefaultDeferredWait          = 5 * time.Minute
)

var (
	ErrMoveRateExceeded        = errors.New("mailrun: per-user move-rate safety limit exceeded")
	ErrIntegrationRateExceeded = errors.New("mailrun: per-user integration-rate safety limit exceeded")
)

// PreActionState captures the message properties observed before any app mutation.
type PreActionState struct {
	ParentFolderID string   `json:"parent_folder_id"`
	IsRead         bool     `json:"is_read"`
	FlagStatus     string   `json:"flag_status,omitempty"`
	Categories     []string `json:"categories,omitempty"`
}

// PlannedEffects captures the deterministic + AI trace outcome persisted in execution_intents.
type PlannedEffects struct {
	Placement           ir.Placement                `json:"placement"`
	Folder              string                      `json:"folder"`
	DestinationFolderID string                      `json:"destination_folder_id,omitempty"`
	Categories          []string                    `json:"categories,omitempty"`
	MarkRead            bool                        `json:"mark_read,omitempty"`
	Flag                bool                        `json:"flag,omitempty"`
	TrackThread         bool                        `json:"track_thread,omitempty"`
	TrackNodeID         ir.NodeID                   `json:"track_node_id,omitempty"`
	Sender              string                      `json:"sender"`
	Subject             string                      `json:"subject"`
	ConversationID      string                      `json:"conversation_id,omitempty"`
	TraceJSON           []byte                      `json:"trace_json,omitempty"`
	DeciderProvider     string                      `json:"decider_provider,omitempty"`
	DeciderModel        string                      `json:"decider_model,omitempty"`
	InputTokens         int64                       `json:"input_tokens,omitempty"`
	OutputTokens        int64                       `json:"output_tokens,omitempty"`
	Source              string                      `json:"source,omitempty"`
	Integrations        []engine.PlannedIntegration `json:"integrations,omitempty"`
}

// AppliedEffects captures what external Graph mutations actually completed.
type AppliedEffects struct {
	Moved            bool   `json:"moved,omitempty"`
	FinalImmutableID string `json:"final_immutable_msg_id,omitempty"`
	Patched          bool   `json:"patched,omitempty"`
	WebLink          string `json:"web_link,omitempty"`
}

// ProcessOptions controls per-message processing behavior.
type ProcessOptions struct {
	AllowBackfill bool
	Source        string // e.g., "delta", "deferred"
}

// Executor processes individual messages and reconciles crashed intents.
type Executor struct {
	db                    *db.DB
	graph                 graph.MailClient
	decider               decider.Decider
	stormLimiter          *decider.StormLimiter
	keystore              *integration.Keystore
	integrationAllowBody  bool
	onDeliveriesEnqueued  func()
	integrationRateLimit  int
	integrationRateWindow time.Duration
	maxPendingDeliveries  int
	logger                *slog.Logger
	now                   func() time.Time
	deferredWait          time.Duration

	moveRates       *rateWindow
	intRates        *rateWindow
	jiraLoopSkipped atomic.Int64
}

// JiraLoopGuardSkipped returns the count of Jira/JSM integration nodes skipped by the loop guard.
func (e *Executor) JiraLoopGuardSkipped() int64 {
	return e.jiraLoopSkipped.Load()
}

// ExecutorConfig configures an Executor.
type ExecutorConfig struct {
	DB                    *db.DB
	Graph                 graph.MailClient
	Decider               decider.Decider
	StormLimiter          *decider.StormLimiter
	Keystore              *integration.Keystore
	IntegrationAllowBody  bool
	OnDeliveriesEnqueued  func()
	IntegrationRateLimit  int
	IntegrationRateWindow time.Duration
	MaxPendingDeliveries  int
	Logger                *slog.Logger
	Now                   func() time.Time
	DeferredWait          time.Duration
}

// NewExecutor creates an Executor.
func NewExecutor(cfg ExecutorConfig) (*Executor, error) {
	if cfg.DB == nil {
		return nil, errors.New("mailrun: DB is required")
	}
	if cfg.Graph == nil {
		return nil, errors.New("mailrun: Graph client is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	defWait := cfg.DeferredWait
	if defWait <= 0 {
		defWait = DefaultDeferredWait
	}
	limiter := cfg.StormLimiter
	if limiter == nil {
		limiter = decider.NewStormLimiter(decider.DefaultStormLimitPerHour, nowFn)
	}
	intRateLimit := cfg.IntegrationRateLimit
	if intRateLimit <= 0 {
		intRateLimit = DefaultIntegrationRateLimit
	}
	intRateWindow := cfg.IntegrationRateWindow
	if intRateWindow <= 0 {
		intRateWindow = DefaultIntegrationRateWindow
	}
	maxPending := cfg.MaxPendingDeliveries
	if maxPending <= 0 {
		maxPending = db.MaxPendingDeliveriesPerUser
	}
	return &Executor{
		db:                    cfg.DB,
		graph:                 cfg.Graph,
		decider:               cfg.Decider,
		stormLimiter:          limiter,
		keystore:              cfg.Keystore,
		integrationAllowBody:  cfg.IntegrationAllowBody,
		onDeliveriesEnqueued:  cfg.OnDeliveriesEnqueued,
		integrationRateLimit:  intRateLimit,
		integrationRateWindow: intRateWindow,
		maxPendingDeliveries:  maxPending,
		logger:                logger,
		now:                   nowFn,
		deferredWait:          defWait,
		moveRates:             newRateWindow(MoveRateLimit, MoveRateWindow, nowFn),
		intRates:              newRateWindow(intRateLimit, intRateWindow, nowFn),
	}, nil
}

func mailboxForUser(u db.User) (string, error) {
	if id := strings.TrimSpace(u.EntraOID); id != "" {
		return id, nil
	}
	if em := strings.TrimSpace(u.Email); em != "" {
		return em, nil
	}
	return "", errors.New("mailrun: user has no EntraOID or Email mailbox identifier")
}

func encodeJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}

// ReconcileOpenIntents runs before every Inbox delta sweep and on startup.
// All Graph calls happen strictly outside any SQLite transaction.
func (e *Executor) ReconcileOpenIntents(ctx context.Context, user db.User) error {
	repo := e.db.ForUser(user.ID)
	intents, err := repo.ListOpenIntents(ctx)
	if err != nil {
		return err
	}
	if len(intents) == 0 {
		return nil
	}
	mailboxID, err := mailboxForUser(user)
	if err != nil {
		return err
	}

	for _, intent := range intents {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.reconcileOneIntent(ctx, user, repo, mailboxID, intent); err != nil {
			if isOutageError(err) {
				return err
			}
			e.logger.Warn("mailrun: reconcile intent failed",
				"user_id", user.ID,
				"msg_id", intent.ImmutableMsgID,
				"version_id", intent.WorkflowVersionID,
				"error", err.Error(),
			)
		}
	}
	return nil
}

func (e *Executor) reconcileOneIntent(
	ctx context.Context,
	user db.User,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
) error {
	var planned PlannedEffects
	if err := json.Unmarshal(intent.PlannedEffectsJSON, &planned); err != nil {
		_ = repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
		return fmt.Errorf("decode planned effects: %w", err)
	}
	var applied AppliedEffects
	if len(intent.AppliedEffectsJSON) > 0 {
		_ = json.Unmarshal(intent.AppliedEffectsJSON, &applied)
	}
	var pre PreActionState
	if len(intent.PreActionJSON) > 0 {
		_ = json.Unmarshal(intent.PreActionJSON, &pre)
	}

	needsMove := isMovePlacement(planned.Placement)

	switch intent.Status {
	case db.IntentPlanned:
		msg, found, err := e.lookupMessageWithFallback(ctx, mailboxID, intent.ImmutableMsgID, intent.InternetMessageID, "")
		if err != nil {
			return err
		}
		if !found {
			return repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
		}
		if hasCategory(msg.Categories, ProcessedCategory) {
			applied.FinalImmutableID = msg.ID
			applied.Patched = true
			return e.finalizeIntentAndDecision(ctx, repo, mailboxID, intent, planned, applied, msg, false, "")
		}
		if pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID {
			return repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
		}
		if msg.IsRead && !pre.IsRead || msg.IsFlagged() && !strings.EqualFold(pre.FlagStatus, "flagged") {
			return repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
		}
		return e.executeLiveIntent(ctx, user, repo, mailboxID, intent, planned, pre, msg, false, "")

	case db.IntentMoving:
		msg, found, err := e.lookupMessageWithFallback(ctx, mailboxID, intent.ImmutableMsgID, intent.InternetMessageID, planned.DestinationFolderID)
		if err != nil {
			return err
		}
		if !found {
			return repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
		}

		// Determine if Move already took place by checking folder change or rotated ID.
		movedAlready := !needsMove || msg.ID != intent.ImmutableMsgID || (pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID)
		if !movedAlready {
			// Crash happened after DB commit of IntentMoving and before Graph MoveMessage.
			// Execute from IntentMoving without re-entering planned -> moving.
			return e.executeMoveFromMovingState(ctx, user, repo, mailboxID, intent, planned, msg, false, "")
		}
		if needsMove && pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID && msg.ID == intent.ImmutableMsgID {
			if destID := e.resolveKnownDestinationID(ctx, repo, planned); destID != "" && msg.ParentFolderID != destID {
				return repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
			}
		}

		applied.Moved = needsMove
		applied.FinalImmutableID = msg.ID
		return e.patchAndCompleteIntent(ctx, repo, mailboxID, intent, planned, applied, msg, false, "")

	case db.IntentPatching:
		targetID := applied.FinalImmutableID
		if targetID == "" {
			targetID = intent.ImmutableMsgID
		}
		msg, found, err := e.lookupMessageWithFallback(ctx, mailboxID, targetID, intent.InternetMessageID, planned.DestinationFolderID)
		if err != nil {
			return err
		}
		if !found {
			return repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
		}
		applied.FinalImmutableID = msg.ID
		if err := e.applyPatchIfNeeded(ctx, mailboxID, msg, planned); err != nil {
			return err
		}
		applied.Patched = true
		return e.finalizeIntentAndDecision(ctx, repo, mailboxID, intent, planned, applied, msg, false, "")
	}
	return nil
}

func (e *Executor) lookupMessageWithFallback(
	ctx context.Context,
	mailboxID string,
	primaryID string,
	internetMessageID string,
	preferredDestFolderID string,
) (graph.MessageSummary, bool, error) {
	if strings.TrimSpace(primaryID) != "" {
		msg, err := e.graph.GetMessage(ctx, mailboxID, primaryID)
		if err == nil {
			return msg, true, nil
		}
		if !graph.IsNotFound(err) {
			return graph.MessageSummary{}, false, err
		}
	}

	if strings.TrimSpace(internetMessageID) == "" {
		return graph.MessageSummary{}, false, nil
	}
	matches, err := e.graph.FindByInternetMessageID(ctx, mailboxID, internetMessageID)
	if err != nil {
		return graph.MessageSummary{}, false, err
	}
	if len(matches) == 0 {
		return graph.MessageSummary{}, false, nil
	}
	if preferredDestFolderID != "" {
		for _, m := range matches {
			if strings.EqualFold(m.ParentFolderID, preferredDestFolderID) {
				return m, true, nil
			}
		}
	}
	return matches[0], true, nil
}

func (e *Executor) applyPatchIfNeeded(ctx context.Context, mailboxID string, msg graph.MessageSummary, planned PlannedEffects) error {
	if hasCategory(msg.Categories, ProcessedCategory) {
		return nil
	}
	patch := buildGraphPatch(msg.Categories, planned)
	return e.graph.PatchMessage(ctx, mailboxID, msg.ID, patch)
}

func buildGraphPatch(existingCategories []string, planned PlannedEffects) graph.MessagePatch {
	addCats := make([]string, 0, len(planned.Categories)+1)
	addCats = append(addCats, planned.Categories...)
	addCats = append(addCats, ProcessedCategory)

	patch := graph.MessagePatch{
		ExistingCategories: existingCategories,
		AddCategories:      addCats,
	}
	if planned.MarkRead {
		t := true
		patch.IsRead = &t
	}
	if planned.Flag {
		flagged := "flagged"
		patch.FlagStatus = &flagged
	}
	return patch
}

func (e *Executor) finalizeIntentAndDecision(
	ctx context.Context,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
	planned PlannedEffects,
	applied AppliedEffects,
	msg graph.MessageSummary,
	hasCachedBody bool,
	cachedBody string,
) error {
	finalID := applied.FinalImmutableID
	if finalID == "" {
		finalID = msg.ID
	}

	if len(planned.Integrations) > 0 {
		filtered, err := e.filterJiraLoopIntegrations(ctx, repo, repo.UserID(), msg, planned.Integrations)
		if err != nil {
			return err
		}
		planned.Integrations = filtered
	}

	var deliveries []db.NewIntegrationDelivery
	if len(planned.Integrations) > 0 && e.keystore != nil {
		webLink := strings.TrimSpace(applied.WebLink)
		if webLink == "" {
			wl, wlErr := e.graph.GetWebLink(ctx, mailboxID, finalID)
			if wlErr != nil {
				e.logger.Warn("mailrun: lazy GetWebLink failed",
					"user_id", repo.UserID(),
					"msg_id", finalID,
					"error", scrubErrorForDB(wlErr),
				)
				if isOutageError(wlErr) {
					return wlErr
				}
			} else {
				webLink = strings.TrimSpace(wl)
				applied.WebLink = webLink
			}
		}

		needsBody := false
		for _, pi := range planned.Integrations {
			if pi.IncludeBody {
				needsBody = true
				break
			}
		}
		body := ""
		if needsBody && e.integrationAllowBody {
			if hasCachedBody {
				body = cachedBody
			} else {
				fetched, bErr := e.graph.GetBodyPlainText(ctx, mailboxID, finalID)
				if bErr != nil {
					e.logger.Warn("mailrun: lazy GetBodyPlainText failed",
						"user_id", repo.UserID(),
						"msg_id", finalID,
						"error", scrubErrorForDB(bErr),
					)
					if isOutageError(bErr) {
						return bErr
					}
				} else {
					body = fetched
				}
			}
		}

		userID := repo.UserID()
		deliveries = make([]db.NewIntegrationDelivery, 0, len(planned.Integrations))
		for _, pi := range planned.Integrations {
			delID, err := db.NewPrefixedID("del")
			if err != nil {
				return err
			}
			incBody := pi.IncludeBody && e.integrationAllowBody
			emBody := ""
			if incBody {
				emBody = body
			}
			payload := integration.DeliveryPayload{
				Email: integration.EmailContext{
					From:           planned.Sender,
					FromName:       msg.FromName(),
					Subject:        planned.Subject,
					BodyPreview:    msg.BodyPreview,
					Body:           emBody,
					Folder:         planned.Folder,
					MatchedPath:    pi.MatchedPath,
					WebLink:        webLink,
					ReceivedAt:     intent.ReceivedAt,
					WorkflowName:   fmt.Sprintf("v%d", intent.WorkflowVersionID),
					NodeTitle:      pi.Title,
					DeliveryID:     delID,
					ImmutableMsgID: intent.ImmutableMsgID,
				},
				Node: integration.NodeConfig{
					NodeID:          string(pi.NodeID),
					Title:           pi.Title,
					TitleTemplate:   pi.TitleTemplate,
					MessageTemplate: pi.MessageTemplate,
					IncludeBody:     pi.IncludeBody,
					Params:          pi.Params,
				},
				AllowBody: e.integrationAllowBody,
			}
			payloadJSON, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			ct, err := e.keystore.Encrypt(payloadJSON, integration.DeliveryAAD(userID, delID))
			if err != nil {
				return err
			}
			deliveries = append(deliveries, db.NewIntegrationDelivery{
				ID:                delID,
				NodeID:            string(pi.NodeID),
				ConnectionID:      pi.ConnectionID,
				PayloadCiphertext: ct,
			})
		}
	}

	appliedBytes, _ := json.Marshal(applied)

	var route *db.ConversationRoute
	if planned.TrackThread && planned.TrackNodeID != "" && planned.ConversationID != "" {
		route = &db.ConversationRoute{
			ConversationID:    planned.ConversationID,
			WorkflowVersionID: intent.WorkflowVersionID,
			OriginNodeID:      string(planned.TrackNodeID),
			DestinationFolder: planned.Folder,
		}
	}

	err := repo.CompleteIntentWithDecision(ctx, db.CompleteIntentInput{
		ImmutableMsgID:     intent.ImmutableMsgID,
		WorkflowVersionID:  intent.WorkflowVersionID,
		AppliedEffectsJSON: appliedBytes,
		Decision: db.Decision{
			ImmutableMsgID:      intent.ImmutableMsgID,
			FinalImmutableMsgID: finalID,
			InternetMessageID:   intent.InternetMessageID,
			ConversationID:      planned.ConversationID,
			WorkflowVersionID:   intent.WorkflowVersionID,
			Sender:              planned.Sender,
			Subject:             planned.Subject,
			ReceivedAt:          intent.ReceivedAt,
			TraceJSON:           planned.TraceJSON,
			DestinationFolder:   planned.Folder,
			PreActionJSON:       intent.PreActionJSON,
			DeciderProvider:     planned.DeciderProvider,
			DeciderModel:        planned.DeciderModel,
			InputTokens:         planned.InputTokens,
			OutputTokens:        planned.OutputTokens,
			DryRun:              false,
			Source:              sourceOrDefault(planned.Source),
			DecidedAt:           e.now(),
		},
		Route:             route,
		ClearFailureScope: FailureScopeInbox,
		Deliveries:        deliveries,
	})
	if err != nil {
		return err
	}
	if len(deliveries) > 0 {
		e.intRates.record(repo.UserID(), len(deliveries))
		if e.onDeliveriesEnqueued != nil {
			e.onDeliveriesEnqueued()
		}
	}
	return nil
}

func (e *Executor) executeLiveIntent(
	ctx context.Context,
	user db.User,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
	planned PlannedEffects,
	_ PreActionState,
	msg graph.MessageSummary,
	hasCachedBody bool,
	cachedBody string,
) error {
	if isMovePlacement(planned.Placement) {
		if err := repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentMoving, intent.AppliedEffectsJSON); err != nil {
			return err
		}
		return e.executeMoveFromMovingState(ctx, user, repo, mailboxID, intent, planned, msg, hasCachedBody, cachedBody)
	}
	applied := AppliedEffects{Moved: false, FinalImmutableID: intent.ImmutableMsgID}
	return e.patchAndCompleteIntent(ctx, repo, mailboxID, intent, planned, applied, msg, hasCachedBody, cachedBody)
}

// executeMoveFromMovingState executes the Graph move when the intent is already
// committed in IntentMoving, then transitions moving -> patching -> done.
func (e *Executor) executeMoveFromMovingState(
	ctx context.Context,
	user db.User,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
	planned PlannedEffects,
	msg graph.MessageSummary,
	hasCachedBody bool,
	cachedBody string,
) error {
	destID := planned.DestinationFolderID
	if planned.Placement == ir.PlacementArchive {
		destID = "archive"
	} else if planned.Placement == ir.PlacementDelete {
		destID = "deleteditems"
	}
	moved, err := e.graph.MoveMessage(ctx, mailboxID, intent.ImmutableMsgID, destID)
	if err != nil {
		if graph.IsStaleDestination(err) && planned.Placement == ir.PlacementMoveFolder {
			// Refresh folder cache once on stale destination and retry move.
			refreshedID, safeOK, rErr := e.refreshAndResolveFolder(ctx, repo, mailboxID, planned.Folder, true)
			if rErr != nil {
				return rErr
			}
			if !safeOK {
				_ = repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
				return fmt.Errorf("destination folder moved under Deleted Items")
			}
			planned.DestinationFolderID = refreshedID
			moved, err = e.graph.MoveMessage(ctx, mailboxID, intent.ImmutableMsgID, refreshedID)
		}
		if err != nil {
			return err
		}
	}
	e.moveRates.record(user.ID, 1)
	applied := AppliedEffects{Moved: true, FinalImmutableID: moved.ID, WebLink: moved.WebLink}
	return e.patchAndCompleteIntent(ctx, repo, mailboxID, intent, planned, applied, msg, hasCachedBody, cachedBody)
}

func (e *Executor) patchAndCompleteIntent(
	ctx context.Context,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
	planned PlannedEffects,
	applied AppliedEffects,
	msg graph.MessageSummary,
	hasCachedBody bool,
	cachedBody string,
) error {
	finalID := applied.FinalImmutableID
	if finalID == "" {
		finalID = intent.ImmutableMsgID
	}
	applied.FinalImmutableID = finalID
	appliedBytes, _ := json.Marshal(applied)
	if err := repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentPatching, appliedBytes); err != nil {
		return err
	}

	msgSummary := graph.MessageSummary{
		ID:                     finalID,
		InternetMessageID:      intent.InternetMessageID,
		ConversationID:         planned.ConversationID,
		Subject:                planned.Subject,
		From:                   msg.From,
		Sender:                 msg.Sender,
		BodyPreview:            msg.BodyPreview,
		ReceivedDateTime:       intent.ReceivedAt,
		Categories:             msg.Categories,
		InternetMessageHeaders: msg.InternetMessageHeaders,
	}
	if err := e.applyPatchIfNeeded(ctx, mailboxID, msgSummary, planned); err != nil {
		return err
	}
	applied.Patched = true
	return e.finalizeIntentAndDecision(ctx, repo, mailboxID, intent, planned, applied, msgSummary, hasCachedBody, cachedBody)
}

func (e *Executor) resolveKnownDestinationID(ctx context.Context, repo *db.UserRepo, planned PlannedEffects) string {
	if planned.Placement == ir.PlacementMoveFolder {
		if id := strings.TrimSpace(planned.DestinationFolderID); id != "" {
			return id
		}
		folders, err := repo.FolderCache(ctx)
		if err == nil {
			if f, ok := findCachedFolder(folders, planned.Folder); ok {
				return f.FolderID
			}
		}
		return ""
	}
	folders, err := repo.FolderCache(ctx)
	if err != nil {
		return ""
	}
	switch planned.Placement {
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

func isMovePlacement(p ir.Placement) bool {
	return p == ir.PlacementMoveFolder || p == ir.PlacementArchive || p == ir.PlacementDelete
}

func hasCategory(categories []string, target string) bool {
	for _, c := range categories {
		if strings.EqualFold(strings.TrimSpace(c), target) {
			return true
		}
	}
	return false
}

func sourceOrDefault(s string) string {
	if strings.TrimSpace(s) == "" {
		return "delta"
	}
	return s
}
