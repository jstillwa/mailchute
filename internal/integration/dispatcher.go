package integration

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jstillwa/mailchute/internal/db"
)

const (
	// DefaultWorkers is the default worker pool size.
	DefaultWorkers = 4
	// DefaultPollInterval is the default interval between outbox polls.
	DefaultPollInterval = 5 * time.Second
	// DefaultScrubInterval is the default interval between expired payload scrubs.
	DefaultScrubInterval = 15 * time.Minute
	// DefaultHourlyUserQuota is the default per-user hourly delivery cap.
	DefaultHourlyUserQuota = 60
	// MaxDeliveryAttempts is the maximum number of delivery attempts before failing permanently.
	MaxDeliveryAttempts = 5

	authOrGonePauseThreshold = 5
	transientPauseThreshold  = 10
	retryAfterFloor          = 10 * time.Second
	retryAfterCeiling        = 15 * time.Minute
	jiraMinRetryBackoff      = 30 * time.Second
	quotaDeferDelay          = time.Minute
	staleSendingReclaimAfter = 45 * time.Second
	commitTimeout            = 6 * time.Second
	drainTimeout             = 6 * time.Second
)

// DispatcherConfig configures the durable integration outbox Dispatcher.
type DispatcherConfig struct {
	DB              *db.DB
	Keystore        *Keystore
	Client          *SafeHTTPClient
	Registry        *Registry
	Workers         int
	PollInterval    time.Duration
	ScrubInterval   time.Duration
	HourlyUserQuota int
	DisallowBody    bool
	Logger          *slog.Logger
}

// Dispatcher claims due integration_deliveries and executes them via a lease-fenced worker pool.
type Dispatcher struct {
	db              *db.DB
	ks              *Keystore
	client          *SafeHTTPClient
	registry        *Registry
	workers         int
	pollInterval    time.Duration
	scrubInterval   time.Duration
	hourlyUserQuota int
	disallowBody    bool
	logger          *slog.Logger
	notifyCh        chan struct{}
	inFlight        atomic.Int64
	quotaMu         sync.Mutex
	inFlightQuota   map[string]int
}

// NewDispatcher validates cfg and constructs a Dispatcher.
func NewDispatcher(cfg DispatcherConfig) (*Dispatcher, error) {
	switch {
	case cfg.DB == nil:
		return nil, errors.New("integration: dispatcher requires DB")
	case cfg.Keystore == nil:
		return nil, errors.New("integration: dispatcher requires Keystore")
	case cfg.Client == nil:
		return nil, errors.New("integration: dispatcher requires Client")
	case cfg.Registry == nil:
		return nil, errors.New("integration: dispatcher requires Registry")
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = DefaultWorkers
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	scrub := cfg.ScrubInterval
	if scrub <= 0 {
		scrub = DefaultScrubInterval
	}
	quota := cfg.HourlyUserQuota
	if quota <= 0 {
		quota = DefaultHourlyUserQuota
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		db:              cfg.DB,
		ks:              cfg.Keystore,
		client:          cfg.Client,
		registry:        cfg.Registry,
		workers:         workers,
		pollInterval:    poll,
		scrubInterval:   scrub,
		hourlyUserQuota: quota,
		disallowBody:    cfg.DisallowBody,
		logger:          logger,
		notifyCh:        make(chan struct{}, 1),
		inFlightQuota:   make(map[string]int),
	}, nil
}

// Notify wakes the claim loop immediately when new deliveries are queued.
func (d *Dispatcher) Notify() {
	select {
	case d.notifyCh <- struct{}{}:
	default:
	}
}

// Run resets orphaned sending rows, runs periodic payload scrubbing, and dispatches
// due deliveries until ctx is canceled, draining in-flight commits within drainTimeout.
func (d *Dispatcher) Run(ctx context.Context) {
	if _, err := d.db.ResetOrphanedSendingDeliveries(ctx); err != nil {
		d.logger.Warn("integration reset orphaned deliveries failed", "error", "db error")
	}

	jobs := make(chan db.ClaimedDelivery)
	var workersWG sync.WaitGroup
	for i := 0; i < d.workers; i++ {
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			for item := range jobs {
				d.processDelivery(ctx, item)
			}
		}()
	}

	var scrubWG sync.WaitGroup
	scrubWG.Add(1)
	go func() {
		defer scrubWG.Done()
		d.runScrubber(ctx)
	}()

	ticker := time.NewTicker(d.pollInterval)
	defer ticker.Stop()

loop:
	for {
		if ctx.Err() != nil {
			break loop
		}
		free := d.workers - int(d.inFlight.Load())
		if free > 0 {
			claimed, err := d.db.ClaimDueDeliveries(ctx, free)
			if err != nil {
				if ctx.Err() != nil {
					break loop
				}
				d.logger.Warn("integration claim due deliveries failed", "error", "db error")
			} else if len(claimed) > 0 {
				deferRemaining := func(rest []db.ClaimedDelivery) {
					for _, rem := range rest {
						d.commitWithRetry(func(cctx context.Context) error {
							return d.db.MarkDeliveryDeferred(cctx, rem.Delivery.ID, time.Now())
						})
					}
				}
				for i, item := range claimed {
					if ctx.Err() != nil {
						deferRemaining(claimed[i:])
						break loop
					}
					d.inFlight.Add(1)
					select {
					case jobs <- item:
					case <-ctx.Done():
						d.inFlight.Add(-1)
						deferRemaining(claimed[i:])
						break loop
					}
				}
				if len(claimed) == free {
					continue
				}
			}
		}

		select {
		case <-ctx.Done():
			break loop
		case <-d.notifyCh:
		case <-ticker.C:
		}
	}

	close(jobs)
	done := make(chan struct{})
	go func() {
		workersWG.Wait()
		scrubWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(drainTimeout):
		d.logger.Warn("integration dispatcher drain timeout exceeded")
	}
}

func (d *Dispatcher) runScrubber(ctx context.Context) {
	if _, err := d.db.ScrubExpiredDeliveryPayloads(ctx, db.DeliveryPayloadTTL); err != nil && ctx.Err() == nil {
		d.logger.Warn("integration payload scrub failed", "error", "db error")
	}
	ticker := time.NewTicker(d.scrubInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := d.db.ScrubExpiredDeliveryPayloads(ctx, db.DeliveryPayloadTTL); err != nil {
				if ctx.Err() != nil {
					return
				}
				d.logger.Warn("integration payload scrub failed", "error", "db error")
			}
			if _, err := d.db.ReclaimStaleSendingDeliveries(ctx, staleSendingReclaimAfter); err != nil {
				if ctx.Err() != nil {
					return
				}
				d.logger.Warn("integration stale sending reclaim failed", "error", "db error")
			}
		}
	}
}

func (d *Dispatcher) commitWithRetry(fn func(context.Context) error) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		cctx, cancel := context.WithTimeout(context.Background(), commitTimeout)
		err = fn(cctx)
		cancel()
		if err == nil {
			return nil
		}
		if !strings.Contains(strings.ToLower(err.Error()), "busy") && !strings.Contains(strings.ToLower(err.Error()), "locked") {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

func (d *Dispatcher) reserveQuota(ctx context.Context, userID string, now time.Time) (bool, error) {
	d.quotaMu.Lock()
	defer d.quotaMu.Unlock()
	count, err := d.db.ForUser(userID).CountUserDeliveriesSince(ctx, now.Add(-time.Hour))
	if err != nil {
		return false, err
	}
	if count+int64(d.inFlightQuota[userID]) >= int64(d.hourlyUserQuota) {
		return false, nil
	}
	d.inFlightQuota[userID]++
	return true, nil
}

func (d *Dispatcher) releaseQuota(userID string) {
	d.quotaMu.Lock()
	if n := d.inFlightQuota[userID]; n <= 1 {
		delete(d.inFlightQuota, userID)
	} else {
		d.inFlightQuota[userID] = n - 1
	}
	d.quotaMu.Unlock()
}

func (d *Dispatcher) processDelivery(runCtx context.Context, item db.ClaimedDelivery) {
	deferred := false
	defer func() {
		d.inFlight.Add(-1)
		if !deferred {
			d.Notify()
		}
	}()

	dl := item.Delivery
	conn := item.Connection

	commit := func(fn func(context.Context) error) {
		if err := d.commitWithRetry(fn); err != nil {
			d.logger.Warn("integration delivery status commit failed",
				"delivery_id", dl.ID,
				"connection_id", conn.ID,
				"provider", conn.Provider,
			)
		}
	}

	now := time.Now()
	allowed, err := d.reserveQuota(runCtx, dl.UserID, now)
	if err != nil || !allowed {
		deferred = true
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryDeferred(cctx, dl.ID, now.Add(quotaDeferDelay))
		})
		return
	}
	defer d.releaseQuota(dl.UserID)

	provider, ok := d.registry.Get(conn.Provider)
	if !ok {
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryFailed(cctx, dl.ID, "provider not registered")
		})
		return
	}

	var meta struct {
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(conn.ConfigJSON, &meta); err != nil {
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryFailed(cctx, dl.ID, "invalid connection metadata")
		})
		return
	}
	secJSON, err := d.ks.Decrypt(conn.SecretsCiphertext, ConnAAD(conn.UserID, conn.ID, conn.Provider, meta.Origin))
	if err != nil {
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryFailed(cctx, dl.ID, "failed to decrypt connection credentials")
		})
		return
	}
	payloadJSON, err := d.ks.Decrypt(dl.PayloadCiphertext, DeliveryAAD(dl.UserID, dl.ID))
	if err != nil {
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryFailed(cctx, dl.ID, "failed to decrypt delivery payload")
		})
		return
	}
	var payload DeliveryPayload
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryFailed(cctx, dl.ID, "invalid delivery payload")
		})
		return
	}
	if d.disallowBody {
		payload.AllowBody = false
		payload.Email.Body = ""
	}
	payload.PriorClaimed = dl.EverClaimed

	res, derr := provider.Deliver(runCtx, d.client, conn.ConfigJSON, secJSON, payload, dl.Attempts)
	if derr == nil {
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryDelivered(cctx, dl.ID, res.ExternalURL)
		})
		return
	}

	if runCtx.Err() != nil {
		deferred = true
		commit(func(cctx context.Context) error {
			return d.db.MarkDeliveryDeferred(cctx, dl.ID, time.Now())
		})
		return
	}

	scrubMsg := res.ScrubbedError
	if scrubMsg == "" {
		scrubMsg = "delivery failed"
	}
	d.logger.Warn("integration delivery failed",
		"delivery_id", dl.ID,
		"connection_id", conn.ID,
		"provider", conn.Provider,
		"attempt", dl.Attempts+1,
		"error", scrubMsg,
	)

	var minBackoff time.Duration
	if bp, ok := provider.(interface{ MinRetryBackoff() time.Duration }); ok {
		minBackoff = bp.MinRetryBackoff()
	}

	commit(func(cctx context.Context) error {
		switch res.ConnErrorClass {
		case ConnErrAuthOrGone:
			if _, cerr := d.db.RecordConnectionError(cctx, conn.ID, scrubMsg, authOrGonePauseThreshold); cerr != nil {
				d.logger.Warn("integration record connection error failed", "connection_id", conn.ID)
			}
		case ConnErrTransient:
			if _, cerr := d.db.RecordConnectionError(cctx, conn.ID, scrubMsg, transientPauseThreshold); cerr != nil {
				d.logger.Warn("integration record connection error failed", "connection_id", conn.ID)
			}
		}

		if res.Permanent || dl.Attempts+1 >= MaxDeliveryAttempts {
			return d.db.MarkDeliveryFailed(cctx, dl.ID, scrubMsg)
		}
		delay := computeRetryBackoff(minBackoff, dl.Attempts, res.RetryAfter)
		return d.db.MarkDeliveryRetry(cctx, dl.ID, time.Now().Add(delay), scrubMsg)
	})
}

func computeRetryBackoff(minBackoff time.Duration, attempt int, retryAfter time.Duration) time.Duration {
	delay := retryAfter
	if delay <= 0 {
		shift := attempt
		if shift < 0 {
			shift = 0
		}
		if shift > 6 {
			shift = 6
		}
		delay = retryAfterFloor * (1 << shift)
	}
	if delay < retryAfterFloor {
		delay = retryAfterFloor
	}
	if delay > retryAfterCeiling {
		delay = retryAfterCeiling
	}
	if minBackoff > 0 && delay < minBackoff {
		delay = minBackoff
	}
	return delay
}
