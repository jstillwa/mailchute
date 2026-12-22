// Package mailrun implements the durable per-message execution state machine,
// conflict-aware bulk undo, and single-flight lease-fenced delta runner.
package mailrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
	jiraFullBodyMaxRunes         = 128000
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
	allowsBody            func(providerID string) bool
	disableThreadComments bool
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
	AllowsBody            func(providerID string) bool
	DisableThreadComments bool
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
		allowsBody:            cfg.AllowsBody,
		disableThreadComments: cfg.DisableThreadComments,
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

func (e *Executor) allowsBodyFor(providerID string) bool {
	if e.allowsBody == nil || providerID == "" {
		return false
	}
	return e.allowsBody(providerID)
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
			if isOutageError(err) ||
				errors.Is(err, ErrMoveRateExceeded) ||
				errors.Is(err, ErrIntegrationRateExceeded) ||
				errors.Is(err, db.ErrPendingDeliveriesLimit) {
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

func (e *Executor) markIntentOutcomeUnknown(
	ctx context.Context,
	repo *db.UserRepo,
	intent db.Intent,
	reason string,
) error {
	err := repo.UpdateIntent(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, db.IntentOutcomeUnknown, intent.AppliedEffectsJSON)
	attrs := []any{
		"user_id", repo.UserID(),
		"msg_id", intent.ImmutableMsgID,
		"version_id", intent.WorkflowVersionID,
		"from_status", string(intent.Status),
		"reason", reason,
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	e.logger.Warn("mailrun: intent transitioned to outcome_unknown", attrs...)
	return err
}

func (e *Executor) checkMoveRateLimit(ctx context.Context, repo *db.UserRepo, userID, msgID string) error {
	if !e.moveRates.wouldExceed(userID, 1) {
		return nil
	}
	if sErr := repo.SetSortingEnabled(ctx, false); sErr != nil {
		e.logger.Error("mailrun: failed to auto-pause sorting on move-rate breach", "user_id", userID, "error", sErr.Error())
	}
	e.logger.Error("mailrun: move-rate circuit breaker tripped (>50 moves in 10m); paused user sorting",
		"user_id", userID,
		"msg_id", msgID,
	)
	return ErrMoveRateExceeded
}

func (e *Executor) checkIntegrationLimits(ctx context.Context, repo *db.UserRepo, userID, msgID string, count int) error {
	if count <= 0 {
		return nil
	}
	if e.intRates.wouldExceed(userID, count) {
		if sErr := repo.SetSortingEnabled(ctx, false); sErr != nil {
			e.logger.Error("mailrun: failed to auto-pause sorting on integration-rate breach", "user_id", userID, "error", sErr.Error())
		}
		e.logger.Error("mailrun: integration-rate circuit breaker tripped; paused user sorting",
			"user_id", userID,
			"msg_id", msgID,
		)
		return ErrIntegrationRateExceeded
	}
	pending, pErr := repo.CountPendingDeliveries(ctx)
	if pErr != nil {
		return pErr
	}
	if pending+int64(count) > int64(e.maxPendingDeliveries) {
		return db.ErrPendingDeliveriesLimit
	}
	return nil
}

func isPermanentGraphClientError(err error) bool {
	if err == nil || errors.Is(err, graph.ErrAmbiguousOutcome) {
		return false
	}
	var ge *graph.GraphError
	if !errors.As(err, &ge) {
		return false
	}
	if ge.Status == http.StatusTooManyRequests || ge.Status == http.StatusUnauthorized || ge.IsAccessDenied() {
		return false
	}
	return ge.Status >= 400 && ge.Status < 500
}

func humanChangedReadOrFlag(msg graph.MessageSummary, pre PreActionState) bool {
	return (msg.IsRead && !pre.IsRead) || (msg.IsFlagged() && !strings.EqualFold(pre.FlagStatus, "flagged"))
}

func verifyMessageIdentity(msg graph.MessageSummary, intent db.Intent) (string, bool) {
	if msg.IsDraft {
		return "message_is_draft", false
	}
	if want := strings.TrimSpace(intent.InternetMessageID); want != "" {
		if got := strings.TrimSpace(msg.InternetMessageID); got != "" && !strings.EqualFold(got, want) {
			return "internet_message_id_mismatch", false
		}
	}
	return "", true
}

func (e *Executor) reconcileOneIntent(
	ctx context.Context,
	user db.User,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
) error {
	err := e.reconcileOneIntentInner(ctx, user, repo, mailboxID, intent)
	if err != nil && isPermanentGraphClientError(err) {
		var ge *graph.GraphError
		reason := "permanent_graph_4xx"
		if errors.As(err, &ge) {
			reason = fmt.Sprintf("permanent_graph_%d", ge.Status)
		}
		if mErr := e.markIntentOutcomeUnknown(ctx, repo, intent, reason); mErr != nil && !errors.Is(mErr, db.ErrInvalidTransition) {
			return mErr
		}
		return nil
	}
	return err
}

func (e *Executor) reconcileOneIntentInner(
	ctx context.Context,
	user db.User,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
) error {
	var planned PlannedEffects
	if err := json.Unmarshal(intent.PlannedEffectsJSON, &planned); err != nil {
		_ = e.markIntentOutcomeUnknown(ctx, repo, intent, "decode_planned_effects_failed")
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
		msg, found, err := e.lookupMessageWithFallback(ctx, mailboxID, intent.ImmutableMsgID, intent.InternetMessageID, pre.ParentFolderID)
		if err != nil {
			return err
		}
		if !found {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "message_not_found")
		}
		if reason, ok := verifyMessageIdentity(msg, intent); !ok {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, reason)
		}
		if msg.ID != intent.ImmutableMsgID {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "fallback_copy_in_planned")
		}
		if hasCategory(msg.Categories, ProcessedCategory) {
			applied.FinalImmutableID = msg.ID
			applied.Patched = true
			return e.finalizeIntentAndDecision(ctx, repo, mailboxID, intent, planned, applied, msg, false, "")
		}
		if pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "parent_folder_changed")
		}
		if humanChangedReadOrFlag(msg, pre) {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "human_changed_read_or_flag")
		}
		if len(planned.Integrations) > 0 {
			filtered, fErr := e.filterJiraLoopIntegrations(ctx, repo, user.ID, msg, planned.Integrations)
			if fErr != nil {
				return fErr
			}
			planned.Integrations = filtered
			if err := e.checkIntegrationLimits(ctx, repo, user.ID, intent.ImmutableMsgID, len(planned.Integrations)); err != nil {
				return err
			}
		}
		return e.executeLiveIntent(ctx, user, repo, mailboxID, intent, planned, pre, msg, false, "")

	case db.IntentMoving:
		expectedDestID := ""
		if needsMove {
			expectedDestID = e.resolveKnownDestinationID(ctx, repo, mailboxID, planned)
		}
		msg, found, err := e.lookupMessageWithFallback(ctx, mailboxID, intent.ImmutableMsgID, intent.InternetMessageID, expectedDestID)
		if err != nil {
			return err
		}
		if !found {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "message_not_found")
		}
		if reason, ok := verifyMessageIdentity(msg, intent); !ok {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, reason)
		}

		// Determine if Move already took place by checking folder change or rotated ID.
		movedAlready := !needsMove || msg.ID != intent.ImmutableMsgID || (pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID)
		if !movedAlready {
			// Crash happened after DB commit of IntentMoving and before Graph MoveMessage.
			// Check for intervening human mutations before executing the move.
			if hasCategory(msg.Categories, ProcessedCategory) {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "already_processed_before_move")
			}
			if humanChangedReadOrFlag(msg, pre) {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "human_changed_read_or_flag")
			}
			return e.executeMoveFromMovingState(ctx, user, repo, mailboxID, intent, planned, msg, false, "")
		}

		if needsMove {
			if msg.ID != intent.ImmutableMsgID {
				if want := strings.TrimSpace(intent.InternetMessageID); want != "" && !strings.EqualFold(strings.TrimSpace(msg.InternetMessageID), want) {
					return e.markIntentOutcomeUnknown(ctx, repo, intent, "fallback_internet_message_id_mismatch")
				}
				if expectedDestID == "" {
					return e.markIntentOutcomeUnknown(ctx, repo, intent, "unverified_fallback_destination")
				}
			}
			if expectedDestID != "" && strings.TrimSpace(msg.ParentFolderID) != expectedDestID {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "unexpected_parent_folder")
			}
		} else {
			if msg.ID != intent.ImmutableMsgID {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "unexpected_id_change_without_move")
			}
			if pre.ParentFolderID != "" && msg.ParentFolderID != pre.ParentFolderID {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "parent_folder_changed")
			}
		}

		if hasCategory(msg.Categories, ProcessedCategory) {
			applied.Moved = needsMove
			applied.FinalImmutableID = msg.ID
			applied.Patched = true
			return e.finalizeIntentAndDecision(ctx, repo, mailboxID, intent, planned, applied, msg, false, "")
		}
		if humanChangedReadOrFlag(msg, pre) {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "human_changed_read_or_flag")
		}

		applied.Moved = needsMove
		applied.FinalImmutableID = msg.ID
		return e.patchAndCompleteIntent(ctx, repo, mailboxID, intent, planned, applied, msg, false, "")

	case db.IntentPatching:
		targetID := strings.TrimSpace(applied.FinalImmutableID)
		hasFinalID := targetID != ""
		if !hasFinalID {
			targetID = intent.ImmutableMsgID
		}
		expectedParentID := ""
		if needsMove {
			expectedParentID = e.resolveKnownDestinationID(ctx, repo, mailboxID, planned)
		} else {
			expectedParentID = strings.TrimSpace(pre.ParentFolderID)
		}
		msg, found, err := e.lookupMessageWithFallback(ctx, mailboxID, targetID, intent.InternetMessageID, expectedParentID)
		if err != nil {
			return err
		}
		if !found {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "message_not_found")
		}
		if reason, ok := verifyMessageIdentity(msg, intent); !ok {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, reason)
		}
		if msg.ID != targetID {
			if hasFinalID || !needsMove {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "fallback_copy_id_mismatch")
			}
			if want := strings.TrimSpace(intent.InternetMessageID); want != "" && !strings.EqualFold(strings.TrimSpace(msg.InternetMessageID), want) {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "fallback_internet_message_id_mismatch")
			}
			if expectedParentID == "" || strings.TrimSpace(msg.ParentFolderID) != expectedParentID {
				return e.markIntentOutcomeUnknown(ctx, repo, intent, "fallback_parent_mismatch")
			}
		} else if !hasCategory(msg.Categories, ProcessedCategory) && expectedParentID != "" && strings.TrimSpace(msg.ParentFolderID) != expectedParentID {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "parent_folder_changed")
		}
		if !hasCategory(msg.Categories, ProcessedCategory) && humanChangedReadOrFlag(msg, pre) {
			return e.markIntentOutcomeUnknown(ctx, repo, intent, "human_changed_read_or_flag")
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
			if !m.IsDraft && strings.EqualFold(strings.TrimSpace(m.ParentFolderID), preferredDestFolderID) {
				return m, true, nil
			}
		}
		for _, m := range matches {
			if strings.EqualFold(strings.TrimSpace(m.ParentFolderID), preferredDestFolderID) {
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
	patch.ETag = msg.ETag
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

	if len(planned.Integrations) > 0 {
		if err := e.checkIntegrationLimits(ctx, repo, repo.UserID(), intent.ImmutableMsgID, len(planned.Integrations)); err != nil {
			return err
		}
	}

	convID := planned.ConversationID
	if convID == "" {
		convID = msg.ConversationID
	}
	internetMsgID := msg.InternetMessageID
	if internetMsgID == "" {
		internetMsgID = intent.InternetMessageID
	}

	var deliveries []db.NewIntegrationDelivery
	if len(planned.Integrations) > 0 && e.keystore != nil {
		var err error
		deliveries, err = e.buildIntegrationDeliveries(
			ctx, repo, mailboxID, intent, planned, &applied, msg, finalID, convID, internetMsgID, hasCachedBody, cachedBody,
		)
		if err != nil {
			return err
		}
	}

	appliedBytes, _ := json.Marshal(applied)

	var route *db.ConversationRoute
	if planned.TrackThread && planned.TrackNodeID != "" && convID != "" {
		route = &db.ConversationRoute{
			ConversationID:    convID,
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
			InternetMessageID:   internetMsgID,
			ConversationID:      convID,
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

type deliveryBodyCache struct {
	exec          *Executor
	userID        string
	mailboxID     string
	msgID         string
	plainFetched  bool
	plainBody     string
	fullFetched   bool
	fullBody      string
	uniqueFetched bool
	uniqueBody    string
}

func (c *deliveryBodyCache) plain(ctx context.Context) (string, error) {
	if c.plainFetched {
		return c.plainBody, nil
	}
	c.plainFetched = true
	fetched, err := c.exec.graph.GetBodyPlainText(ctx, c.mailboxID, c.msgID)
	if err != nil {
		c.exec.logger.Warn("mailrun: lazy GetBodyPlainText failed",
			"user_id", c.userID,
			"msg_id", c.msgID,
			"error", scrubErrorForDB(err),
		)
		if isOutageError(err) {
			return "", err
		}
		return "", nil
	}
	c.plainBody = fetched
	return c.plainBody, nil
}

func (c *deliveryBodyCache) jira(ctx context.Context, uniqueOnly bool) (string, error) {
	if uniqueOnly {
		if c.uniqueFetched {
			return c.uniqueBody, nil
		}
		c.uniqueFetched = true
	} else {
		if c.fullFetched {
			return c.fullBody, nil
		}
		c.fullFetched = true
	}
	fetched, err := c.exec.graph.GetMessageBody(ctx, c.mailboxID, c.msgID, jiraFullBodyMaxRunes, uniqueOnly)
	if err != nil {
		c.exec.logger.Warn("mailrun: lazy GetMessageBody failed",
			"user_id", c.userID,
			"msg_id", c.msgID,
			"unique_only", uniqueOnly,
			"error", scrubErrorForDB(err),
		)
		if isOutageError(err) {
			return "", err
		}
		return "", nil
	}
	if uniqueOnly {
		c.uniqueBody = fetched
	} else {
		c.fullBody = fetched
	}
	return fetched, nil
}

func loadConnectionsByID(
	ctx context.Context,
	repo *db.UserRepo,
	integrations []engine.PlannedIntegration,
) (map[string]db.IntegrationConnection, error) {
	connIDs := make([]string, 0, len(integrations))
	seen := make(map[string]struct{}, len(integrations))
	for _, pi := range integrations {
		if pi.ConnectionID == "" {
			continue
		}
		if _, ok := seen[pi.ConnectionID]; ok {
			continue
		}
		seen[pi.ConnectionID] = struct{}{}
		connIDs = append(connIDs, pi.ConnectionID)
	}
	conns, err := repo.ListConnectionsByIDs(ctx, connIDs)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]db.IntegrationConnection, len(conns))
	for _, c := range conns {
		byID[c.ID] = c
	}
	return byID, nil
}

func (e *Executor) buildIntegrationDeliveries(
	ctx context.Context,
	repo *db.UserRepo,
	mailboxID string,
	intent db.Intent,
	planned PlannedEffects,
	applied *AppliedEffects,
	msg graph.MessageSummary,
	finalID string,
	convID string,
	internetMsgID string,
	hasCachedBody bool,
	cachedBody string,
) ([]db.NewIntegrationDelivery, error) {
	connByID, err := loadConnectionsByID(ctx, repo, planned.Integrations)
	if err != nil {
		return nil, err
	}

	userID := repo.UserID()
	webLink := strings.TrimSpace(applied.WebLink)
	if webLink == "" {
		wl, wlErr := e.graph.GetWebLink(ctx, mailboxID, finalID)
		if wlErr != nil {
			e.logger.Warn("mailrun: lazy GetWebLink failed",
				"user_id", userID,
				"msg_id", finalID,
				"error", scrubErrorForDB(wlErr),
			)
			if isOutageError(wlErr) {
				return nil, wlErr
			}
		} else {
			webLink = strings.TrimSpace(wl)
			applied.WebLink = webLink
		}
	}

	bodies := deliveryBodyCache{
		exec:         e,
		userID:       userID,
		mailboxID:    mailboxID,
		msgID:        finalID,
		plainFetched: hasCachedBody,
		plainBody:    cachedBody,
	}

	deliveries := make([]db.NewIntegrationDelivery, 0, len(planned.Integrations))
	for _, pi := range planned.Integrations {
		conn := connByID[pi.ConnectionID]
		isJira := conn.Provider == "jira"
		threadedJira := isJira && pi.Params["thread_comments"] == "1" && !e.disableThreadComments
		allowProviderBody := e.allowsBodyFor(conn.Provider)
		incBody := pi.IncludeBody && allowProviderBody

		emBody := ""
		emUniqueBody := ""
		if incBody && conn.Status != db.ConnDeleted {
			if isJira {
				emBody, err = bodies.jira(ctx, false)
				if err != nil {
					return nil, err
				}
				if threadedJira {
					emUniqueBody, err = bodies.jira(ctx, true)
					if err != nil {
						return nil, err
					}
				}
			} else {
				emBody, err = bodies.plain(ctx)
				if err != nil {
					return nil, err
				}
			}
		}

		delID, err := db.NewPrefixedID("del")
		if err != nil {
			return nil, err
		}
		payload := integration.DeliveryPayload{
			Email: integration.EmailContext{
				From:              planned.Sender,
				FromName:          msg.FromName(),
				Subject:           planned.Subject,
				BodyPreview:       msg.BodyPreview,
				Body:              emBody,
				UniqueBody:        emUniqueBody,
				Folder:            planned.Folder,
				MatchedPath:       pi.MatchedPath,
				WebLink:           webLink,
				ReceivedAt:        intent.ReceivedAt,
				WorkflowName:      fmt.Sprintf("v%d", intent.WorkflowVersionID),
				NodeTitle:         pi.Title,
				DeliveryID:        delID,
				ImmutableMsgID:    intent.ImmutableMsgID,
				ConversationID:    convID,
				InternetMessageID: internetMsgID,
				IncludeBody:       incBody,
			},
			Node: integration.NodeConfig{
				NodeID:          string(pi.NodeID),
				Title:           pi.Title,
				TitleTemplate:   pi.TitleTemplate,
				MessageTemplate: pi.MessageTemplate,
				IncludeBody:     pi.IncludeBody,
				Params:          pi.Params,
			},
			AllowBody:    allowProviderBody,
			FollowThread: pi.FollowThread,
		}
		payloadJSON, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		ct, err := e.keystore.Encrypt(payloadJSON, integration.DeliveryAAD(userID, delID))
		if err != nil {
			return nil, err
		}
		deliveryConvID := ""
		if threadedJira {
			deliveryConvID = convID
		}
		deliveries = append(deliveries, db.NewIntegrationDelivery{
			ID:                delID,
			NodeID:            string(pi.NodeID),
			ConnectionID:      pi.ConnectionID,
			ConversationID:    deliveryConvID,
			PayloadCiphertext: ct,
		})
	}
	return deliveries, nil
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
		if err := e.checkMoveRateLimit(ctx, repo, user.ID, intent.ImmutableMsgID); err != nil {
			return err
		}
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
	if err := e.checkMoveRateLimit(ctx, repo, user.ID, intent.ImmutableMsgID); err != nil {
		return err
	}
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
				_ = e.markIntentOutcomeUnknown(ctx, repo, intent, "destination_under_deleted_items")
				return fmt.Errorf("destination folder moved under Deleted Items")
			}
			planned.DestinationFolderID = refreshedID
			plannedJSON, mErr := encodeJSON(planned)
			if mErr != nil {
				return mErr
			}
			if uErr := repo.UpdateIntentPlannedEffects(ctx, intent.ImmutableMsgID, intent.WorkflowVersionID, plannedJSON); uErr != nil {
				return uErr
			}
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

	var (
		cats []string
		etag string
	)
	if !applied.Moved {
		cats = msg.Categories
		etag = msg.ETag
	}
	msgSummary := graph.MessageSummary{
		ID:                     finalID,
		ETag:                   etag,
		InternetMessageID:      intent.InternetMessageID,
		ConversationID:         planned.ConversationID,
		Subject:                planned.Subject,
		From:                   msg.From,
		Sender:                 msg.Sender,
		BodyPreview:            msg.BodyPreview,
		ReceivedDateTime:       intent.ReceivedAt,
		Categories:             cats,
		InternetMessageHeaders: msg.InternetMessageHeaders,
	}
	if err := e.applyPatchIfNeeded(ctx, mailboxID, msgSummary, planned); err != nil {
		return err
	}
	applied.Patched = true
	return e.finalizeIntentAndDecision(ctx, repo, mailboxID, intent, planned, applied, msgSummary, hasCachedBody, cachedBody)
}

func (e *Executor) resolveKnownDestinationID(ctx context.Context, repo *db.UserRepo, mailboxID string, planned PlannedEffects) string {
	if planned.Placement == ir.PlacementMoveFolder {
		if id := strings.TrimSpace(planned.DestinationFolderID); id != "" {
			return id
		}
		return e.lookupCachedOrWalkedFolderID(ctx, repo, mailboxID, planned.Folder)
	}
	switch planned.Placement {
	case ir.PlacementArchive:
		return e.lookupCachedOrWalkedFolderID(ctx, repo, mailboxID, ir.BinArchive)
	case ir.PlacementDelete:
		return e.lookupCachedOrWalkedFolderID(ctx, repo, mailboxID, ir.BinDeletedItems)
	}
	return ""
}

func (e *Executor) lookupCachedOrWalkedFolderID(ctx context.Context, repo *db.UserRepo, mailboxID, path string) string {
	folders, err := repo.FolderCache(ctx)
	if err == nil && len(folders) > 0 {
		if f, ok := findCachedFolder(folders, path); ok && strings.TrimSpace(f.FolderID) != "" {
			return strings.TrimSpace(f.FolderID)
		}
	}
	walked, err := e.graph.WalkFolders(ctx, mailboxID)
	if err != nil {
		return ""
	}
	dbFolders := toDBFolders(walked)
	_ = repo.ReplaceFolderCache(ctx, dbFolders)
	if f, ok := findCachedFolder(dbFolders, path); ok && strings.TrimSpace(f.FolderID) != "" {
		return strings.TrimSpace(f.FolderID)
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
