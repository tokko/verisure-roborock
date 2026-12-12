package controller

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"verisure-roborock/internal/roborock"
	"verisure-roborock/internal/store"
	"verisure-roborock/internal/verisure"
)

// ControlState is the controller's state machine state.
type ControlState int

const (
	StateIdle           ControlState = iota // alarm disarmed, nothing active
	StateArmedAway                          // alarm armed-away, vacuums idle or skipped
	StateCleaningActive                     // at least one vacuum running under our control
)

func (s ControlState) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateArmedAway:
		return "armed_away"
	case StateCleaningActive:
		return "cleaning_active"
	default:
		return fmt.Sprintf("unknown(%d)", int(s))
	}
}

// AlarmSource abstracts Verisure for testing.
type AlarmSource interface {
	ArmState(ctx context.Context) (verisure.ArmState, error)
}

// VacuumCommander abstracts a single Roborock vacuum for testing.
type VacuumCommander interface {
	Name() string
	Host() string
	Status(ctx context.Context) (roborock.VacuumStatus, error)
	CleanSummary(ctx context.Context) (roborock.CleanSummary, error)
	StartOrResume(ctx context.Context, paused bool) error
	Pause(ctx context.Context) error
	Charge(ctx context.Context) error
}

// lockExitDelay gives time to close the door after arming before the locks
// engage, matching Verisure's 45 s exit delay.
const lockExitDelay = 45 * time.Second

// LockCommander abstracts a single door lock for testing.
type LockCommander interface {
	Name() string
	Lock(ctx context.Context) error
	Unlock(ctx context.Context) error
}

type lockAction int

const (
	lockActionNone lockAction = iota
	lockActionLock
	lockActionUnlock
)

func (a lockAction) String() string {
	switch a {
	case lockActionLock:
		return "lock"
	case lockActionUnlock:
		return "unlock"
	default:
		return "none"
	}
}

type alarmRoomCleaner interface {
	AlarmRooms() []int
	CleanRooms(ctx context.Context, rooms []int, repeat int) error
}

// Controller owns the main poll loop and state machine.
type Controller struct {
	alarm           AlarmSource
	vacuums         []VacuumCommander
	store           *store.Store
	pollInterval    time.Duration
	cleanCooldown   time.Duration
	cooldownEnabled bool

	// Door locks. Only touched by the poll goroutine.
	locks    []LockCommander
	lockWant lockAction      // pending command; retried each poll until all locks confirm
	lockDone map[string]bool // locks that confirmed lockWant
	lockAt   time.Time       // earliest time a pending lock may be sent (exit delay)

	mu        sync.RWMutex // protects state (read by HTTP handler, written by poll goroutine)
	state     ControlState
	lastAlarm verisure.ArmState
}

// SetLocks configures door locks to lock when the alarm arms and unlock when
// it is disarmed. Must be called before Run.
func (c *Controller) SetLocks(locks []LockCommander) {
	c.locks = locks
}

// New creates a Controller.
func New(
	alarm AlarmSource,
	vacuums []VacuumCommander,
	st *store.Store,
	pollInterval time.Duration,
	cleanCooldown time.Duration,
	cleanCooldownEnabled ...bool,
) *Controller {
	enabled := true
	if len(cleanCooldownEnabled) > 0 {
		enabled = cleanCooldownEnabled[0]
	}
	return &Controller{
		alarm:           alarm,
		vacuums:         vacuums,
		store:           st,
		pollInterval:    pollInterval,
		cleanCooldown:   cleanCooldown,
		cooldownEnabled: enabled,
	}
}

// Run reconciles state on startup then enters the poll loop.
// It blocks until ctx is cancelled.
//
// The poll interval backs off exponentially on consecutive Verisure errors
// (base = pollInterval, cap = 5 min) and resets on the next success.
// This prevents hammering Verisure when they are rate-limiting or down.
func (c *Controller) Run(ctx context.Context) error {
	slog.Info("controller: starting")
	c.reconcileOnStartup(ctx)

	failures := 0
	for {
		wait := backoffDuration(failures, c.pollInterval, 5*time.Minute)
		if failures > 0 {
			slog.Debug("controller: poll back-off", "failures", failures, "wait", wait)
		}
		// Wake early to send a delayed lock command once its exit delay ends.
		if d := time.Until(c.lockAt); c.lockWant == lockActionLock && d > 0 && d < wait {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
			}
			c.applyLocks(ctx)
			continue
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}

		if c.poll(ctx) {
			failures = 0
		} else {
			failures++
		}
	}
}

// State returns the current controller state (for the /status handler).
// Safe to call from any goroutine.
func (c *Controller) State() ControlState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

// AlarmState returns the last alarm state observed by the controller.
// Safe to call from any goroutine.
func (c *Controller) AlarmState() verisure.ArmState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastAlarm
}

// poll fetches the current alarm state and triggers transitions on change.
// Returns true on success, false on error.
func (c *Controller) poll(ctx context.Context) bool {
	alarm, err := c.alarm.ArmState(ctx)
	if err != nil {
		slog.Warn("controller: poll failed", "err", err)
		return false
	}

	slog.Debug("controller: polled alarm", "state", alarm)

	if alarm == c.lastAlarm {
		c.applyLocks(ctx)
		if alarm.IsDisengaged() && c.hasStartedVacuums() {
			slog.Info("controller: alarm disengaged with pending vacuum — retrying dock")
			c.onDisengaged(ctx)
		}
		// If armed-away but no vacuums are running yet, retry on every poll.
		// This handles the common case where vacuums are sleeping or still
		// re-connecting to WiFi when the alarm is first set — they'll be
		// retried each poll interval until they respond.
		if alarm.IsArmedAway() && (c.State() == StateArmedAway || (c.State() == StateCleaningActive && c.hasUnstartedVacuums())) {
			slog.Info("controller: armed-away with pending vacuums — retrying start")
			c.onArmedAway(ctx)
		}
		return true
	}

	slog.Info("controller: alarm state changed", "from", c.lastAlarm, "to", alarm)
	prev := c.lastAlarm
	c.lastAlarm = alarm

	// Locks first so slow vacuum calls cannot delay them. Unlock only on an
	// observed armed → disarmed transition, never from an unknown prior state.
	switch {
	case alarm.IsArmed():
		c.setLockWant(lockActionLock)
		c.lockAt = time.Now().Add(lockExitDelay)
		slog.Info("controller: locking after exit delay", "delay", lockExitDelay)
	case alarm == verisure.ArmStateDisarmed && prev.IsArmed():
		c.setLockWant(lockActionUnlock)
	default:
		c.setLockWant(lockActionNone)
	}
	c.applyLocks(ctx)
	if err := c.store.SetAlarmState(string(alarm)); err != nil {
		slog.Error("controller: store alarm state", "err", err)
	}

	if alarm.IsArmedAway() {
		c.onArmedAway(ctx)
	} else if alarm.IsDisengaged() {
		c.onDisengaged(ctx)
	}
	return true
}

// onArmedAway iterates all vacuums and starts/resumes any that need cleaning.
func (c *Controller) onArmedAway(ctx context.Context) {
	slog.Info("controller: alarm armed-away — checking vacuums")
	st := c.store.Get()
	anyKnownStarted := false
	anyStarted := false
	countStarted := 0

	for _, v := range c.vacuums {
		if st.Vacuums[v.Host()].StartedByUs {
			anyKnownStarted = true
			slog.Debug("controller: vacuum already started by us, skipping restart", "name", v.Name())
			continue
		}
		started, err := c.maybeStartVacuum(ctx, v)
		if err != nil {
			slog.Error("controller: vacuum check failed", "name", v.Name(), "err", err)
			continue
		}
		if started {
			anyStarted = true
			countStarted++
		}
	}

	newState := StateArmedAway
	if anyKnownStarted || anyStarted {
		newState = StateCleaningActive
	}
	slog.Info("controller: onArmedAway complete",
		"started", countStarted,
		"total", len(c.vacuums),
		"new_state", newState,
	)
	c.setState(newState)
}

func (c *Controller) hasUnstartedVacuums() bool {
	st := c.store.Get()
	for _, v := range c.vacuums {
		if !st.Vacuums[v.Host()].StartedByUs {
			return true
		}
	}
	return false
}

func (c *Controller) hasStartedVacuums() bool {
	st := c.store.Get()
	for _, v := range c.vacuums {
		if st.Vacuums[v.Host()].StartedByUs {
			return true
		}
	}
	return false
}

// maybeStartVacuum checks and optionally starts a single vacuum.
// Returns true if we started it.
func (c *Controller) maybeStartVacuum(ctx context.Context, v VacuumCommander) (bool, error) {
	status, err := v.Status(ctx)
	if err != nil {
		return false, fmt.Errorf("get status: %w", err)
	}

	slog.Info("controller: vacuum status", "name", v.Name(), "state", status.State, "battery", status.Battery)

	switch {
	case status.State.IsError():
		slog.Warn("controller: vacuum in error state, skipping", "name", v.Name(), "code", status.ErrorCode)
		return false, nil

	case status.State.IsInTransit():
		slog.Info("controller: vacuum returning/docking, skipping", "name", v.Name())
		return false, nil

	case status.State.IsActiveClean():
		// Already cleaning — not started by us (we didn't set StartedByUs).
		slog.Info("controller: vacuum already cleaning (manual), noting", "name", v.Name())
		return false, nil

	case !status.State.IsIdle() && !status.State.IsPaused():
		slog.Warn("controller: vacuum in unexpected state, skipping", "name", v.Name(), "state", status.State)
		return false, nil
	}

	if !c.cooldownEnabled {
		slog.Info("controller: clean cooldown disabled — starting", "name", v.Name())
		return c.startVacuum(ctx, v, status, time.Time{})
	}

	// Check cleaning history.
	summary, err := v.CleanSummary(ctx)
	if err != nil {
		// Safe default: don't start if we don't know the history.
		return false, fmt.Errorf("get clean summary: %w", err)
	}

	lastClean := summary.LastCleanTime()
	if !lastClean.IsZero() && time.Since(lastClean) < c.cleanCooldown {
		slog.Info("controller: skipping — cleaned recently",
			"name", v.Name(),
			"last_clean", lastClean,
			"cooldown_remaining", (c.cleanCooldown - time.Since(lastClean)).Round(time.Minute),
		)
		return false, nil
	}

	if lastClean.IsZero() {
		slog.Info("controller: no clean history — starting first clean", "name", v.Name())
	} else {
		slog.Info("controller: last clean was too long ago — starting",
			"name", v.Name(),
			"last_clean", lastClean,
			"age", time.Since(lastClean).Round(time.Minute),
		)
	}

	return c.startVacuum(ctx, v, status, lastClean)
}

func (c *Controller) startVacuum(ctx context.Context, v VacuumCommander, status roborock.VacuumStatus, lastClean time.Time) (bool, error) {
	slog.Info("controller: starting vacuum",
		"name", v.Name(),
		"battery", status.Battery,
		"last_clean", lastClean,
	)
	if cleaner, ok := v.(alarmRoomCleaner); ok && len(cleaner.AlarmRooms()) > 0 {
		rooms := cleaner.AlarmRooms()
		slog.Info("controller: starting room clean", "name", v.Name(), "rooms", rooms)
		if err := cleaner.CleanRooms(ctx, rooms, 1); err != nil {
			return false, fmt.Errorf("room clean: %w", err)
		}
	} else {
		if err := v.StartOrResume(ctx, status.State.IsPaused()); err != nil {
			return false, fmt.Errorf("start: %w", err)
		}
	}

	if err := c.store.SetVacuumStartedByUs(v.Host(), true); err != nil {
		slog.Error("controller: persist StartedByUs", "name", v.Name(), "err", err)
	}
	return true, nil
}

// onDisengaged iterates all vacuums we started and pauses + docks them.
func (c *Controller) onDisengaged(ctx context.Context) {
	if !c.hasStartedVacuums() {
		slog.Info("controller: alarm disengaged but nothing active — no action")
		c.setState(StateIdle)
		return
	}

	slog.Info("controller: alarm disengaged — stopping vacuums we started")
	st := c.store.Get()

	for _, v := range c.vacuums {
		entry := st.Vacuums[v.Host()]
		if !entry.StartedByUs {
			continue
		}
		c.stopVacuum(ctx, v)
	}

	c.setState(StateIdle)
}

// stopVacuum pauses and docks a single vacuum. Errors are logged, not returned.
func (c *Controller) stopVacuum(ctx context.Context, v VacuumCommander) {
	status, err := v.Status(ctx)
	if err != nil {
		slog.Warn("controller: cannot get status before stop, attempting pause anyway", "name", v.Name(), "err", err)
	} else if status.State.IsError() {
		slog.Warn("controller: vacuum in error state, attempting dock", "name", v.Name(), "code", status.ErrorCode)
	} else if !status.State.IsActiveClean() && !status.State.IsPaused() {
		slog.Info("controller: vacuum not cleaning, skipping stop", "name", v.Name(), "state", status.State)
		if persistErr := c.store.SetVacuumStartedByUs(v.Host(), false); persistErr != nil {
			slog.Error("controller: persist StartedByUs=false", "err", persistErr)
		}
		return
	}

	slog.Info("controller: stopping vacuum", "name", v.Name(), "state", status.State)
	if err != nil || !status.State.IsError() {
		if err := withRetrySingle(ctx, 3, 2*time.Second, 30*time.Second, func() error {
			return v.Pause(ctx)
		}); err != nil {
			slog.Error("controller: pause failed", "name", v.Name(), "err", err)
			// Continue to try charge anyway.
		}
	}

	if err := withRetrySingle(ctx, 3, 2*time.Second, 30*time.Second, func() error {
		return v.Charge(ctx)
	}); err != nil {
		slog.Error("controller: charge (return to dock) failed", "name", v.Name(), "err", err)
		return // Keep StartedByUs so the next disarmed poll retries.
	}
	if err == nil && status.State.IsError() {
		return // Recheck on the next poll; an accepted command may not clear a latched error.
	}

	if err := c.store.SetVacuumStartedByUs(v.Host(), false); err != nil {
		slog.Error("controller: persist StartedByUs=false", "err", err)
	}
}

// reconcileOnStartup corrects state after a restart.
// It reads the persisted state, fetches current alarm + vacuum states,
// and acts to bring the world into consistency.
func (c *Controller) reconcileOnStartup(ctx context.Context) {
	slog.Info("controller: reconciling state on startup")
	st := c.store.Get()

	// Fetch current alarm state (retry with backoff, give up after ~30 min so
	// the poll loop can take over rather than blocking startup indefinitely).
	const maxReconcileAttempts = 12
	var alarm verisure.ArmState
	var err error
	for attempt := 0; attempt < maxReconcileAttempts; attempt++ {
		alarm, err = c.alarm.ArmState(ctx)
		if err == nil {
			break
		}
		if attempt == maxReconcileAttempts-1 {
			slog.Warn("controller: reconcile giving up after too many failures, poll loop will correct state",
				"attempts", maxReconcileAttempts)
			return
		}
		wait := backoffDuration(attempt, 5*time.Second, 5*time.Minute)
		slog.Warn("controller: reconcile alarm fetch failed", "err", err, "retry_in", wait,
			"attempt", attempt+1, "max", maxReconcileAttempts)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}

	c.lastAlarm = alarm
	slog.Info("controller: current alarm state", "state", alarm)

	// Ensure locks are locked if armed. Never unlock on startup.
	if alarm.IsArmed() {
		c.setLockWant(lockActionLock)
		c.applyLocks(ctx)
	}

	anyActive := false
	for _, v := range c.vacuums {
		entry := st.Vacuums[v.Host()]
		if !entry.StartedByUs {
			continue
		}

		slog.Info("controller: reconciling vacuum we previously started", "name", v.Name())

		status, err := v.Status(ctx)
		if err != nil {
			slog.Warn("controller: cannot get vacuum status during reconcile, will correct on next poll",
				"name", v.Name(), "err", err)
			continue
		}

		switch {
		case alarm.IsDisengaged():
			// We were down while the alarm was disarmed — stop the vacuum.
			slog.Warn("controller: vacuum still running after alarm disarmed, stopping", "name", v.Name())
			c.stopVacuum(ctx, v)

		case alarm.IsArmedAway() && (status.State.IsIdle() || status.State.IsError()):
			// We crashed mid-clean and the vacuum stopped — restart it.
			slog.Warn("controller: vacuum stopped mid-clean, restarting", "name", v.Name())
			if started, err := c.maybeStartVacuum(ctx, v); err != nil {
				slog.Error("controller: restart failed", "name", v.Name(), "err", err)
			} else if started {
				anyActive = true
			}

		case alarm.IsArmedAway() && status.State.IsActiveClean():
			slog.Info("controller: vacuum still cleaning — all good", "name", v.Name())
			anyActive = true
		}
	}

	if anyActive {
		c.setState(StateCleaningActive)
	} else if alarm.IsArmedAway() {
		c.setState(StateArmedAway)
	} else {
		c.setState(StateIdle)
	}

	// Persist the initial alarm state so /status shows it immediately.
	if err := c.store.SetAlarmState(string(alarm)); err != nil {
		slog.Error("controller: persist alarm state on reconcile", "err", err)
	}
	slog.Info("controller: reconcile complete", "state", c.state, "alarm", alarm)
}

func (c *Controller) setLockWant(a lockAction) {
	c.lockWant = a
	c.lockDone = make(map[string]bool, len(c.locks))
	c.lockAt = time.Time{}
}

// applyLocks sends the pending lock command to every lock that has not yet
// confirmed it. Failures are retried on the next poll.
func (c *Controller) applyLocks(ctx context.Context) {
	if c.lockWant == lockActionNone || len(c.locks) == 0 {
		return
	}
	if c.lockWant == lockActionLock && time.Now().Before(c.lockAt) {
		return
	}
	pending := 0
	for _, l := range c.locks {
		if c.lockDone[l.Name()] {
			continue
		}
		var err error
		if c.lockWant == lockActionLock {
			err = l.Lock(ctx)
		} else {
			err = l.Unlock(ctx)
		}
		if err != nil {
			slog.Error("controller: lock command failed, will retry next poll",
				"lock", l.Name(), "action", c.lockWant, "err", err)
			pending++
			continue
		}
		c.lockDone[l.Name()] = true
	}
	if pending == 0 {
		slog.Info("controller: all locks confirmed", "action", c.lockWant)
		c.lockWant = lockActionNone
	}
}

func (c *Controller) setState(s ControlState) {
	c.mu.Lock()
	c.state = s
	c.mu.Unlock()
	if err := c.store.SetControlState(s.String()); err != nil {
		slog.Error("controller: persist control state", "err", err)
	}
	slog.Debug("controller: state →", "state", s)
}

// --- Retry helpers ---

// backoffDuration computes exponential backoff capped at max.
func backoffDuration(attempt int, base, max time.Duration) time.Duration {
	if attempt > 10 {
		attempt = 10
	}
	d := base * (1 << attempt)
	if d > max {
		return max
	}
	return d
}

// withRetry retries fn up to attempts times, returning the last error.
func withRetry[T any](ctx context.Context, attempts int, base, max time.Duration, fn func() (T, error)) (T, error) {
	var zero T
	var err error
	for i := range attempts {
		var val T
		val, err = fn()
		if err == nil {
			return val, nil
		}
		if i < attempts-1 {
			wait := backoffDuration(i, base, max)
			slog.Debug("retry", "attempt", i+1, "err", err, "wait", wait)
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return zero, err
}

// withRetrySingle is withRetry for functions that return only an error.
func withRetrySingle(ctx context.Context, attempts int, base, max time.Duration, fn func() error) error {
	_, err := withRetry(ctx, attempts, base, max, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}
