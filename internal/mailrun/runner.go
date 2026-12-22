package mailrun

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/graph"
)

const (
	DefaultLeaseKey           = "mailrun:global"
	DefaultLeaseTTL           = 30 * time.Second
	DefaultLeaseRenewInterval = 10 * time.Second
	DefaultSweepInterval      = 60 * time.Second
	DefaultCanaryInterval     = 1 * time.Hour
	DefaultPruneInterval      = 24 * time.Hour
	DefaultRetentionDays      = db.DefaultRetentionDays
	DefaultGALRefreshInterval = 1 * time.Hour
	DefaultUserStagger        = 50 * time.Millisecond

	maxDeltaChunksPerSweep = 20
)

type userFlightState struct {
	sem     chan struct{} // cap-1 per-user mailbox lock serializing ReconcileUser and TriggerUser
	refs    int
	running bool
	dirty   bool
}

// LeaseWorker runs a background subsystem scoped to the global runner lease.
type LeaseWorker interface {
	Run(ctx context.Context)
}

// RunnerConfig configures the lease-fenced single-flight mail runner.
type RunnerConfig struct {
	DB                    *db.DB
	Graph                 graph.MailClient
	Executor              *Executor
	IntegrationDispatcher LeaseWorker
	OwnerID               string
	LeaseKey              string
	LeaseTTL              time.Duration
	LeaseRenewInterval    time.Duration
	SweepInterval         time.Duration
	CanaryInterval        time.Duration
	PruneInterval         time.Duration
	GALRefreshInterval    time.Duration
	UserStagger           time.Duration
	CanaryUPNs            []string
	AllowEmptyCanaries    bool // strictly for unit tests without canary mailboxes
	OnCanaryHalt          func(ctx context.Context, reason string)
	Logger                *slog.Logger
	Now                   func() time.Time
}

// Runner coordinates multi-container lease exclusivity, RBAC canary gates,
// startup/pre-delta intent reconciliation, per-user single-flight sweeps with
// dirty-flag coalescing, and daily 14-day chunked pruning.
type Runner struct {
	db                    *db.DB
	graph                 graph.MailClient
	executor              *Executor
	integrationDispatcher LeaseWorker
	ownerID               string
	leaseKey              string
	leaseTTL              time.Duration
	leaseRenewInterval    time.Duration
	sweepInterval         time.Duration
	canaryInterval        time.Duration
	pruneInterval         time.Duration
	galRefreshInterval    time.Duration
	userStagger           time.Duration
	canaryUPNs            []string
	allowEmptyCanaries    bool
	onCanaryHalt          func(ctx context.Context, reason string)
	logger                *slog.Logger
	now                   func() time.Time

	flightMu   sync.Mutex
	userFlight map[string]*userFlightState

	stateMu         sync.Mutex
	leaseHeld       bool
	leaseCtx        context.Context
	wakeWG          sync.WaitGroup
	canaryHealthy   bool
	canaryHalted    bool
	lastCanaryCheck time.Time
	lastPrune       time.Time
	lastGALRefresh  time.Time
}

// NewRunner constructs a Runner.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.DB == nil {
		return nil, errors.New("mailrun: DB is required")
	}
	if cfg.Graph == nil {
		return nil, errors.New("mailrun: Graph client is required")
	}
	if cfg.Executor == nil {
		return nil, errors.New("mailrun: Executor is required")
	}
	ownerID := cfg.OwnerID
	if ownerID == "" {
		ownerID = rand.Text()
	}
	leaseKey := cfg.LeaseKey
	if leaseKey == "" {
		leaseKey = DefaultLeaseKey
	}
	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	renewInterval := cfg.LeaseRenewInterval
	if renewInterval <= 0 {
		renewInterval = DefaultLeaseRenewInterval
	}
	sweepInterval := cfg.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = DefaultSweepInterval
	}
	canaryInterval := cfg.CanaryInterval
	if canaryInterval <= 0 {
		canaryInterval = DefaultCanaryInterval
	}
	pruneInterval := cfg.PruneInterval
	if pruneInterval <= 0 {
		pruneInterval = DefaultPruneInterval
	}
	galInterval := cfg.GALRefreshInterval
	if galInterval <= 0 {
		galInterval = DefaultGALRefreshInterval
	}
	stagger := cfg.UserStagger
	if stagger < 0 {
		stagger = 0
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Runner{
		db:                    cfg.DB,
		graph:                 cfg.Graph,
		executor:              cfg.Executor,
		integrationDispatcher: cfg.IntegrationDispatcher,
		ownerID:               ownerID,
		leaseKey:              leaseKey,
		leaseTTL:              leaseTTL,
		leaseRenewInterval:    renewInterval,
		sweepInterval:         sweepInterval,
		canaryInterval:        canaryInterval,
		pruneInterval:         pruneInterval,
		galRefreshInterval:    galInterval,
		userStagger:           stagger,
		canaryUPNs:            append([]string(nil), cfg.CanaryUPNs...),
		allowEmptyCanaries:    cfg.AllowEmptyCanaries,
		onCanaryHalt:          cfg.OnCanaryHalt,
		logger:                logger,
		now:                   nowFn,
		userFlight:            make(map[string]*userFlightState),
	}, nil
}

// OwnerID returns this runner's lease owner identifier.
func (r *Runner) OwnerID() string { return r.ownerID }

// HasLease reports whether this runner currently holds the global runner lease.
func (r *Runner) HasLease() bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.leaseHeld
}

// CanaryHalted reports whether the RBAC canary failure latch has halted sorting.
func (r *Runner) CanaryHalted() bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.canaryHalted
}

// LeaseContext returns the active lease-scoped context while this runner holds
// the global runner lease. Losing the lease cancels the returned context.
func (r *Runner) LeaseContext() (context.Context, bool) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if !r.leaseHeld || r.leaseCtx == nil {
		return nil, false
	}
	return r.leaseCtx, true
}

// Run executes the lease-fenced runner loop until ctx is cancelled, then drains
// in-flight sweeps and releases the lease.
func (r *Runner) Run(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		acquired, err := r.db.AcquireLease(ctx, r.leaseKey, r.ownerID, r.leaseTTL)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			r.logger.Warn("mailrun: acquire lease failed", "owner_id", r.ownerID, "error", err.Error())
		} else if acquired {
			r.runWithLease(ctx)
		}

		wait := min(r.leaseRenewInterval, r.sweepInterval)
		if wait <= 0 {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (r *Runner) runWithLease(parentCtx context.Context) {
	leaseCtx, cancelLease := context.WithCancel(parentCtx)
	r.setLeaseContext(true, leaseCtx)
	r.logger.Info("mailrun: acquired runner lease", "lease_key", r.leaseKey, "owner_id", r.ownerID)

	var wg sync.WaitGroup

	// Lease renewal watchdog.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(r.leaseRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				ok, err := r.db.RenewLease(leaseCtx, r.leaseKey, r.ownerID, r.leaseTTL)
				if err != nil {
					if leaseCtx.Err() != nil {
						return
					}
					r.logger.Warn("mailrun: renew runner lease failed; cancelling active work",
						"lease_key", r.leaseKey,
						"owner_id", r.ownerID,
						"error", err.Error(),
					)
					cancelLease()
					return
				}
				if !ok {
					r.logger.Warn("mailrun: lost runner lease; cancelling active work",
						"lease_key", r.leaseKey,
						"owner_id", r.ownerID,
					)
					cancelLease()
					return
				}
			}
		}
	}()

	// Lease-scoped integration outbox dispatcher (drained before releasing lease).
	if r.integrationDispatcher != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.integrationDispatcher.Run(leaseCtx)
		}()
	}

	// Initial startup cycle immediately upon acquiring lease.
	r.runLoggedCycle(leaseCtx)

	sweepTicker := time.NewTicker(r.sweepInterval)
	defer sweepTicker.Stop()

	for {
		select {
		case <-leaseCtx.Done():
			cancelLease()
			r.setLeaseContext(false, nil)
			wg.Wait()
			r.wakeWG.Wait()
			relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = r.db.ReleaseLease(relCtx, r.leaseKey, r.ownerID)
			relCancel()
			r.logger.Info("mailrun: released runner lease", "lease_key", r.leaseKey, "owner_id", r.ownerID)
			return
		case <-sweepTicker.C:
			r.runLoggedCycle(leaseCtx)
		}
	}
}

func (r *Runner) runLoggedCycle(ctx context.Context) {
	if err := r.runHeldCycle(ctx); err != nil && ctx.Err() == nil {
		r.logger.Warn("mailrun: sweep cycle failed",
			"lease_key", r.leaseKey,
			"owner_id", r.ownerID,
			"error", err.Error(),
		)
	}
}

func (r *Runner) setLeaseContext(held bool, ctx context.Context) {
	r.stateMu.Lock()
	r.leaseHeld = held
	r.leaseCtx = ctx
	r.stateMu.Unlock()
}

// RunOnce acquires the lease (or verifies ownership), runs one complete cycle
// (intent reconciliation, RBAC canary, delta sweeps, pruning), and releases the lease.
func (r *Runner) RunOnce(ctx context.Context) error {
	acquired, err := r.db.AcquireLease(ctx, r.leaseKey, r.ownerID, r.leaseTTL)
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}
	r.setLeaseContext(true, ctx)
	defer func() {
		r.setLeaseContext(false, nil)
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.db.ReleaseLease(relCtx, r.leaseKey, r.ownerID)
		cancel()
	}()
	return r.runHeldCycle(ctx)
}

func (r *Runner) runHeldCycle(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// 1. Enforce startup + hourly RBAC canary gate BEFORE any mailbox operation
	// (including open-intent recovery).
	if !r.ensureCanaryHealthy(ctx) {
		return graph.ErrCanaryFailed
	}

	// 2. Reconcile open execution_intents (including users who paused sorting),
	// serialized per user with the same concurrency guard as TriggerUser.
	if err := r.reconcileAllOpenIntents(ctx); err != nil {
		if errors.Is(err, graph.ErrCanaryFailed) {
			return err
		}
		r.logger.Warn("mailrun: startup open-intent reconciliation error", "error", err.Error())
	}

	// 3. Refresh GAL directory snapshot on initial empty cache or hourly interval.
	r.maybeRefreshGAL(ctx)

	// 4. Staggered delta sweep across enabled RBAC users.
	users, err := r.db.ListSortingUsers(ctx)
	if err != nil {
		return err
	}
	for i, u := range users {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i > 0 && r.userStagger > 0 {
			timer := time.NewTimer(r.userStagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		if err := r.TriggerUser(ctx, u.ID); err != nil {
			if errors.Is(err, graph.ErrCanaryFailed) {
				return err
			}
			r.logger.Warn("mailrun: user sweep failed", "user_id", u.ID, "error", err.Error())
		}
	}

	// 5. Daily chunked 14-day pruning.
	r.maybePrune(ctx)
	return nil
}

func (r *Runner) reconcileAllOpenIntents(ctx context.Context) error {
	userIDs, err := r.db.UserIDsWithOpenIntents(ctx)
	if err != nil {
		return err
	}
	for _, uid := range userIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rErr := r.ReconcileUser(ctx, uid); rErr != nil {
			if errors.Is(rErr, graph.ErrCanaryFailed) {
				return rErr
			}
			r.logger.Warn("mailrun: reconcile user open intents failed", "user_id", uid, "error", rErr.Error())
		}
	}
	return nil
}

func (r *Runner) getUserFlightLocked(userID string) *userFlightState {
	st := r.userFlight[userID]
	if st == nil {
		st = &userFlightState{sem: make(chan struct{}, 1)}
		r.userFlight[userID] = st
	}
	return st
}

func (r *Runner) acquireUserFlight(userID string) *userFlightState {
	r.flightMu.Lock()
	defer r.flightMu.Unlock()
	st := r.getUserFlightLocked(userID)
	st.refs++
	return st
}

func (r *Runner) releaseUserFlight(userID string, st *userFlightState) {
	r.flightMu.Lock()
	defer r.flightMu.Unlock()
	st.refs--
	if st.refs <= 0 && !st.running && !st.dirty {
		delete(r.userFlight, userID)
	}
}

func (r *Runner) acquireUserLock(ctx context.Context, userID string) (func(), error) {
	st := r.acquireUserFlight(userID)

	select {
	case st.sem <- struct{}{}:
		return func() {
			<-st.sem
			r.releaseUserFlight(userID, st)
		}, nil
	case <-ctx.Done():
		r.releaseUserFlight(userID, st)
		return nil, ctx.Err()
	}
}

// ReconcileUser runs open-intent recovery for userID under the canary gate and
// the per-user mailbox lock, without running an ordinary delta sweep (so paused
// users still finish in-flight intents safely).
func (r *Runner) ReconcileUser(ctx context.Context, userID string) error {
	if !r.ensureCanaryHealthy(ctx) {
		return graph.ErrCanaryFailed
	}
	release, err := r.acquireUserLock(ctx, userID)
	if err != nil {
		return err
	}
	defer release()

	// Re-check canary health/halt AFTER acquiring the per-user lock so a caller
	// queued during a lock wait cannot touch the mailbox after a canary halt.
	if !r.ensureCanaryHealthy(ctx) {
		return graph.ErrCanaryFailed
	}

	user, err := r.db.UserByID(ctx, userID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if !user.InRBACGroup {
		return nil
	}
	return r.executor.ReconcileOpenIntents(ctx, user)
}

func (r *Runner) ensureCanaryHealthy(ctx context.Context) bool {
	now := r.now()
	r.stateMu.Lock()
	halted := r.canaryHalted
	healthy := r.canaryHealthy
	lastCheck := r.lastCanaryCheck
	r.stateMu.Unlock()

	if halted {
		return false
	}
	if healthy && !lastCheck.IsZero() && now.Sub(lastCheck) < r.canaryInterval {
		return true
	}

	if len(r.canaryUPNs) == 0 {
		if r.allowEmptyCanaries {
			r.stateMu.Lock()
			r.canaryHealthy = true
			r.lastCanaryCheck = now
			r.stateMu.Unlock()
			return true
		}
		var latched bool
		r.stateMu.Lock()
		if !r.canaryHalted {
			r.canaryHalted = true
			latched = true
		}
		r.canaryHealthy = false
		r.stateMu.Unlock()
		if latched {
			const reason = "RBAC_CANARY_UPNS is empty"
			r.logger.Error("mailrun: RBAC_CANARY_UPNS is empty; refusing to run sorting")
			r.notifyCanaryHalt(ctx, reason)
		}
		return false
	}

	err := r.graph.RBACCanaryCheck(ctx, r.canaryUPNs)
	r.stateMu.Lock()
	if r.canaryHalted {
		r.canaryHealthy = false
		r.stateMu.Unlock()
		return false
	}
	if err == nil {
		r.canaryHealthy = true
		r.lastCanaryCheck = now
		r.stateMu.Unlock()
		return true
	}
	if errors.Is(err, graph.ErrCanaryFailed) {
		r.canaryHalted = true
		r.canaryHealthy = false
		r.stateMu.Unlock()
		r.logger.Error("mailrun: RBAC canary check FAILED; halting all sorting", "error", err.Error())
		r.notifyCanaryHalt(ctx, err.Error())
		return false
	}
	// Transient canary failure: skip this cycle without permanently halting.
	r.canaryHealthy = false
	r.stateMu.Unlock()
	r.logger.Warn("mailrun: RBAC canary check transient failure; skipping sweep", "error", err.Error())
	return false
}

func (r *Runner) notifyCanaryHalt(ctx context.Context, reason string) {
	if r.onCanaryHalt == nil {
		return
	}
	r.onCanaryHalt(ctx, reason)
}

func (r *Runner) maybePrune(ctx context.Context) {
	now := r.now()
	r.stateMu.Lock()
	due := r.lastPrune.IsZero() || now.Sub(r.lastPrune) >= r.pruneInterval
	r.stateMu.Unlock()
	if !due {
		return
	}

	res, err := r.db.Prune(ctx)
	if err != nil {
		r.logger.Warn("mailrun: daily prune failed", "error", err.Error())
		return
	}
	r.stateMu.Lock()
	r.lastPrune = now
	r.stateMu.Unlock()
	if res.Decisions+res.Intents+res.Failures+res.Sessions+res.Deliveries+res.ThreadLinks > 0 {
		r.logger.Info("mailrun: daily prune complete",
			"decisions", res.Decisions,
			"intents", res.Intents,
			"failures", res.Failures,
			"sessions", res.Sessions,
			"deliveries", res.Deliveries,
			"thread_links", res.ThreadLinks,
		)
	}
}

// RefreshGAL fetches enabled directory users and mail/security groups from
// Graph (outside any SQLite transaction) and atomically replaces the GAL cache.
func (r *Runner) RefreshGAL(ctx context.Context) error {
	users, err := r.graph.ListGALUsers(ctx)
	if err != nil {
		return err
	}
	groups, members, err := r.graph.ListGALGroupsWithMembers(ctx)
	if err != nil {
		return err
	}

	dbUsers := make([]db.GALUser, 0, len(users))
	for _, u := range users {
		dbUsers = append(dbUsers, db.GALUser{
			EntraOID:    u.ID,
			Email:       u.Email,
			DisplayName: u.DisplayName,
			Department:  u.Department,
			JobTitle:    u.JobTitle,
			Country:     u.Country,
		})
	}
	dbGroups := make([]db.GALGroup, 0, len(groups))
	for _, g := range groups {
		dbGroups = append(dbGroups, db.GALGroup{
			EntraID:     g.ID,
			DisplayName: g.DisplayName,
			Mail:        g.Mail,
			MemberCount: len(members[g.ID]),
		})
	}

	if err := r.db.ReplaceGALSnapshot(ctx, dbUsers, dbGroups, members); err != nil {
		return err
	}
	r.stateMu.Lock()
	r.lastGALRefresh = r.now()
	r.stateMu.Unlock()
	return nil
}

func (r *Runner) maybeRefreshGAL(ctx context.Context) {
	now := r.now()
	r.stateMu.Lock()
	due := r.lastGALRefresh.IsZero() || now.Sub(r.lastGALRefresh) >= r.galRefreshInterval
	r.stateMu.Unlock()

	if !due {
		summary, err := r.db.ListGALSummary(ctx)
		if err == nil && len(summary.Users) == 0 {
			due = true
		}
	}
	if !due {
		return
	}
	if err := r.RefreshGAL(ctx); err != nil {
		r.logger.Warn("mailrun: GAL directory refresh failed", "error", err.Error())
	}
}

// TriggerUser executes a single-flight delta sweep for userID. If a sweep is
// already running for userID, it sets the dirty flag and returns immediately so
// the running sweep performs one follow-up pass upon completion. It shares the
// per-user mailbox lock with ReconcileUser so recovery and sweeps never race.
func (r *Runner) TriggerUser(ctx context.Context, userID string) error {
	if !r.ensureCanaryHealthy(ctx) {
		return graph.ErrCanaryFailed
	}
	r.flightMu.Lock()
	st := r.getUserFlightLocked(userID)
	if st.running {
		st.dirty = true
		r.flightMu.Unlock()
		return nil
	}
	st.running = true
	st.refs++
	r.flightMu.Unlock()

	clearedRunning := false
	releaseFlight := func() {
		r.flightMu.Lock()
		if !clearedRunning {
			st.running = false
			st.dirty = false
		}
		st.refs--
		if st.refs <= 0 && !st.running && !st.dirty {
			delete(r.userFlight, userID)
		}
		r.flightMu.Unlock()
	}

	release, err := r.acquireUserLock(ctx, userID)
	if err != nil {
		releaseFlight()
		return err
	}
	defer release()
	defer releaseFlight()

	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Re-check canary health/halt AFTER acquiring the per-user lock (and on
		// each coalesced pass) so queued callers stop immediately after a halt.
		if !r.ensureCanaryHealthy(ctx) {
			return graph.ErrCanaryFailed
		}
		if err := r.sweepUser(ctx, userID); err != nil {
			lastErr = err
		}

		// Atomically inspect dirty and clear running under flightMu so a wakeup
		// arriving right at sweep exit either coalesces here or starts a new sweep.
		r.flightMu.Lock()
		if st.dirty {
			st.dirty = false
			r.flightMu.Unlock()
			continue
		}
		st.running = false
		clearedRunning = true
		r.flightMu.Unlock()
		break
	}
	return lastErr
}

func (r *Runner) sweepUser(ctx context.Context, userID string) error {
	user, err := r.db.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if !user.SortingEnabled || !user.InRBACGroup {
		return nil
	}
	mailboxID, err := mailboxForUser(user)
	if err != nil {
		return err
	}

	// Reconcile any crashed intents for this user before scanning Inbox delta.
	if err := r.executor.ReconcileOpenIntents(ctx, user); err != nil {
		return err
	}

	repo := r.db.ForUser(user.ID)
	wfVersion, err := repo.ActiveVersion(ctx)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}

	deltaLink := ""
	expectedFP := graph.DeltaSelectFingerprint()
	if stored, err := repo.FolderDelta(ctx, "Inbox"); err == nil {
		if stored.SelectFingerprint == expectedFP {
			deltaLink = stored.DeltaLink
		} else {
			_ = repo.DeleteFolderDelta(ctx, "Inbox")
		}
	}

	for chunk := 0; chunk < maxDeltaChunksPerSweep; chunk++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		deltaRes, err := r.graph.DeltaInbox(ctx, mailboxID, deltaLink)
		if err != nil {
			if graph.IsNeedsResync(err) {
				_ = repo.DeleteFolderDelta(ctx, "Inbox")
				deltaLink = ""
				deltaRes, err = r.graph.DeltaInbox(ctx, mailboxID, "")
			}
			if err != nil {
				return err
			}
		}

		msgs := append([]graph.MessageSummary(nil), deltaRes.Messages...)
		slices.SortStableFunc(msgs, compareMessagesOldestFirst)

		for _, msg := range msgs {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Fast O(1) skip for historical or already-actioned messages during
			// large-mailbox baseline crawls before hitting SQLite per message.
			if msg.IsDraft || msg.IsRead || msg.IsFlagged() || hasCategory(msg.Categories, ProcessedCategory) ||
				(!user.EnabledAt.IsZero() && !msg.ReceivedDateTime.IsZero() && msg.ReceivedDateTime.Before(user.EnabledAt)) {
				continue
			}
			user, err = r.db.UserByID(ctx, userID)
			if err != nil {
				return err
			}
			if !user.SortingEnabled || !user.InRBACGroup {
				return nil
			}
			if pErr := r.executor.ProcessMessage(ctx, user, wfVersion, msg, ProcessOptions{Source: "delta"}); pErr != nil {
				// Do not advance delta cursor when an unexpected systemic failure occurs.
				return pErr
			}
		}

		user, err = r.db.UserByID(ctx, userID)
		if err != nil {
			return err
		}
		if !user.SortingEnabled || !user.InRBACGroup {
			return nil
		}

		fp := deltaRes.SelectFingerprint
		if fp == "" {
			fp = expectedFP
		}

		if deltaRes.DeltaLink != "" {
			if err := repo.SaveFolderDelta(ctx, db.FolderDelta{
				FolderID:          "Inbox",
				DeltaLink:         deltaRes.DeltaLink,
				SelectFingerprint: fp,
			}); err != nil {
				return err
			}
			break
		}

		if deltaRes.NextLink != "" {
			if deltaRes.NextLink == deltaLink {
				return errors.New("mailrun: delta nextLink did not advance")
			}
			if err := repo.SaveFolderDelta(ctx, db.FolderDelta{
				FolderID:          "Inbox",
				DeltaLink:         deltaRes.NextLink,
				SelectFingerprint: fp,
			}); err != nil {
				return err
			}
			deltaLink = deltaRes.NextLink
			if chunk+1 == maxDeltaChunksPerSweep {
				r.logger.Info("mailrun: delta catch-up paused at per-sweep chunk limit; will resume on next sweep",
					"user_id", user.ID,
					"chunks", maxDeltaChunksPerSweep,
				)
			}
			continue
		}

		break
	}

	user, err = r.db.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if !user.SortingEnabled || !user.InRBACGroup {
		return nil
	}
	return r.executor.ReplayDeferred(ctx, user, wfVersion)
}

func compareMessagesOldestFirst(a, b graph.MessageSummary) int {
	aZero, bZero := a.ReceivedDateTime.IsZero(), b.ReceivedDateTime.IsZero()
	if aZero != bZero {
		if aZero {
			return 1
		}
		return -1
	}
	return a.ReceivedDateTime.Compare(b.ReceivedDateTime)
}
