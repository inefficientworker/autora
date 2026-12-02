package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/inefficientworker/autora/oci"
	"github.com/inefficientworker/autora/store"

	"github.com/robfig/cron/v3"
)

// Launcher executes an OCI instance launch request for one availability domain.
type Launcher interface {
	LaunchInstance(ctx context.Context, spec store.InstanceSpec, adName string) (*oci.LaunchResult, error)
}

// TaskStore defines the persistence operations required by Scheduler.
type TaskStore interface {
	GetTask(ctx context.Context, id int64) (*store.Task, error)
	ListActiveTasks(ctx context.Context) ([]*store.Task, error)
	UpdateTaskStatus(ctx context.Context, id int64, status store.TaskStatus) error
	UpdateNextRunAt(ctx context.Context, id int64, nextRunAt *time.Time) error
	RecordAttemptError(ctx context.Context, id int64, attemptAt time.Time, errMsg string, nextADIndex int, nextRunAt *time.Time) error
	RecordSuccess(ctx context.Context, id int64, attemptAt time.Time, instanceID, publicIP, privateIP, ipv6, ad string) error
	DeleteTask(ctx context.Context, id int64) error
}

// Notifier delivers launch success notifications.
type Notifier interface {
	NotifySuccess(ctx context.Context, task *store.Task, result *oci.LaunchResult)
}

// Option configures Scheduler behavior.
type Option func(*Scheduler)

// WithLocation sets the timezone used for cron schedules.
func WithLocation(loc *time.Location) Option {
	return func(s *Scheduler) {
		if loc != nil {
			s.loc = loc
		}
	}
}

// WithLogger sets the structured logger used by Scheduler.
func WithLogger(logger *slog.Logger) Option {
	return func(s *Scheduler) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// WithNowFunc overrides time.Now for deterministic tests.
func WithNowFunc(fn func() time.Time) Option {
	return func(s *Scheduler) {
		if fn != nil {
			s.now = fn
		}
	}
}

type taskWorker struct {
	cancel    context.CancelFunc
	triggerCh chan struct{}
}

// Scheduler manages concurrent goroutines for all active instance launch tasks.
type Scheduler struct {
	store    TaskStore
	launcher Launcher
	notifier Notifier
	loc      *time.Location
	logger   *slog.Logger
	now      func() time.Time

	mu        sync.Mutex
	parentCtx context.Context
	workers   map[int64]*taskWorker
	wg        sync.WaitGroup
}

// New constructs a Scheduler with the required dependencies.
func New(st TaskStore, launcher Launcher, notifier Notifier, opts ...Option) *Scheduler {
	s := &Scheduler{
		store:    st,
		launcher: launcher,
		notifier: notifier,
		loc:      time.Local,
		logger:   slog.Default(),
		now:      time.Now,
		workers:  make(map[int64]*taskWorker),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ValidateSchedule checks that a ScheduleSpec is valid and parses cleanly.
func ValidateSchedule(spec store.ScheduleSpec) error {
	switch spec.Type {
	case store.ScheduleInterval:
		if spec.IntervalSec <= 0 {
			return errors.New("interval_sec must be greater than 0")
		}
		if spec.JitterSec < 0 {
			return errors.New("jitter_sec cannot be negative")
		}
	case store.ScheduleCron:
		if spec.CronExpr == "" {
			return errors.New("cron_expr is required")
		}
		if _, err := cron.ParseStandard(spec.CronExpr); err != nil {
			return fmt.Errorf("invalid cron expression %q: %w", spec.CronExpr, err)
		}
	default:
		return fmt.Errorf("unsupported schedule type %q", spec.Type)
	}

	if spec.StartAt != nil && spec.EndAt != nil && !spec.EndAt.After(*spec.StartAt) {
		return errors.New("end_at must be after start_at")
	}
	if spec.MaxAttempts < 0 {
		return errors.New("max_attempts cannot be negative")
	}
	return nil
}

// Start loads all active tasks from SQLite and spawns a worker goroutine for each.
func (s *Scheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	s.parentCtx = ctx
	s.mu.Unlock()

	tasks, err := s.store.ListActiveTasks(ctx)
	if err != nil {
		return fmt.Errorf("loading active tasks: %w", err)
	}

	for _, task := range tasks {
		if err := s.startWorker(task); err != nil {
			s.logger.Error("failed to resume active task", "task_id", task.ID, "error", err)
		}
	}
	s.logger.Info("scheduler started", "resumed_tasks", len(tasks))
	return nil
}

// Stop cancels all active task workers and waits for all goroutines to exit.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	for _, w := range s.workers {
		w.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// AddTask starts scheduling a newly created active task.
func (s *Scheduler) AddTask(task *store.Task) error {
	if err := ValidateSchedule(task.ScheduleSpec); err != nil {
		return err
	}
	if task.Status != store.StatusActive {
		return nil
	}
	return s.startWorker(task)
}

// PauseTask stops the task's worker and sets its status to paused.
func (s *Scheduler) PauseTask(ctx context.Context, id int64) error {
	s.stopWorker(id)
	if err := s.store.UpdateTaskStatus(ctx, id, store.StatusPaused); err != nil {
		return err
	}
	return nil
}

// ResumeTask sets a paused task back to active and starts its worker.
func (s *Scheduler) ResumeTask(ctx context.Context, id int64) error {
	task, err := s.store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	if task.Status == store.StatusSucceeded || task.Status == store.StatusExpired {
		return fmt.Errorf("cannot resume task in %s status", task.Status)
	}
	if err := s.store.UpdateTaskStatus(ctx, id, store.StatusActive); err != nil {
		return err
	}
	task.Status = store.StatusActive
	return s.startWorker(task)
}

// DeleteTask stops any active worker and deletes the task from persistence.
func (s *Scheduler) DeleteTask(ctx context.Context, id int64) error {
	s.stopWorker(id)
	return s.store.DeleteTask(ctx, id)
}

// TriggerNow runs an immediate launch attempt for a task.
// Active tasks wake their existing worker; paused tasks execute a single one-shot attempt.
func (s *Scheduler) TriggerNow(ctx context.Context, id int64) error {
	s.mu.Lock()
	w, ok := s.workers[id]
	parentCtx := s.parentCtx
	s.mu.Unlock()

	if ok {
		select {
		case w.triggerCh <- struct{}{}:
		default:
		}
		return nil
	}

	task, err := s.store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	if task.Status == store.StatusSucceeded || task.Status == store.StatusExpired {
		return fmt.Errorf("cannot trigger task in %s status", task.Status)
	}

	runCtx := parentCtx
	if runCtx == nil {
		runCtx = context.Background()
	}

	s.wg.Go(func() {
		_, _ = s.executeAttempt(runCtx, task, nil)
	})
	return nil
}

func (s *Scheduler) startWorker(task *store.Task) error {
	var cronSched cron.Schedule
	if task.ScheduleSpec.Type == store.ScheduleCron {
		parsed, err := cron.ParseStandard(task.ScheduleSpec.CronExpr)
		if err != nil {
			return fmt.Errorf("parsing cron expression for task %d: %w", task.ID, err)
		}
		cronSched = parsed
	}

	s.mu.Lock()
	if existing, exists := s.workers[task.ID]; exists {
		existing.cancel()
	}
	parentCtx := s.parentCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	workerCtx, cancel := context.WithCancel(parentCtx)
	w := &taskWorker{
		cancel:    cancel,
		triggerCh: make(chan struct{}, 1),
	}
	s.workers[task.ID] = w
	s.mu.Unlock()

	// Clone slice so caller mutations cannot race with worker reads.
	taskCopy := *task
	taskCopy.InstanceSpec.AvailabilityDomains = append([]string(nil), task.InstanceSpec.AvailabilityDomains...)

	s.wg.Go(func() {
		defer func() {
			cancel()
			s.mu.Lock()
			if s.workers[taskCopy.ID] == w {
				delete(s.workers, taskCopy.ID)
			}
			s.mu.Unlock()
		}()
		s.runWorker(workerCtx, &taskCopy, cronSched, w.triggerCh)
	})
	return nil
}

func (s *Scheduler) stopWorker(id int64) {
	s.mu.Lock()
	w, ok := s.workers[id]
	if ok {
		delete(s.workers, id)
	}
	s.mu.Unlock()
	if ok {
		w.cancel()
	}
}

func (s *Scheduler) runWorker(ctx context.Context, task *store.Task, cronSched cron.Schedule, triggerCh <-chan struct{}) {
	if s.checkExpiredBeforeRun(ctx, task) {
		return
	}

	// Wait until StartAt if configured in the future.
	if task.ScheduleSpec.StartAt != nil {
		now := s.now()
		if now.Before(*task.ScheduleSpec.StartAt) {
			next := task.ScheduleSpec.StartAt.UTC()
			_ = s.store.UpdateNextRunAt(ctx, task.ID, &next)
			if !s.waitUntil(ctx, next, triggerCh) {
				return
			}
		}
	}

	// For cron tasks, wait until the first scheduled cron occurrence (unless TriggerNow arrives).
	if task.ScheduleSpec.Type == store.ScheduleCron {
		next := cronSched.Next(s.now().In(s.loc)).UTC()
		if task.ScheduleSpec.EndAt != nil && next.After(*task.ScheduleSpec.EndAt) {
			s.markExpired(ctx, task.ID)
			return
		}
		_ = s.store.UpdateNextRunAt(ctx, task.ID, &next)
		if !s.waitUntil(ctx, next, triggerCh) {
			return
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		if s.checkExpiredBeforeRun(ctx, task) {
			return
		}

		done, nextRun := s.executeAttempt(ctx, task, cronSched)
		if done {
			return
		}
		if nextRun == nil {
			return
		}
		if !s.waitUntil(ctx, *nextRun, triggerCh) {
			return
		}
	}
}

func (s *Scheduler) checkExpiredBeforeRun(ctx context.Context, task *store.Task) bool {
	now := s.now()
	if task.ScheduleSpec.EndAt != nil && !now.Before(*task.ScheduleSpec.EndAt) {
		s.markExpired(ctx, task.ID)
		return true
	}
	if task.ScheduleSpec.MaxAttempts > 0 && task.AttemptCount >= task.ScheduleSpec.MaxAttempts {
		s.markExpired(ctx, task.ID)
		return true
	}
	return false
}

func (s *Scheduler) markExpired(ctx context.Context, id int64) {
	if ctx.Err() != nil {
		return
	}
	if err := s.store.UpdateTaskStatus(ctx, id, store.StatusExpired); err != nil {
		s.logger.Error("failed to mark task expired", "task_id", id, "error", err)
		return
	}
	s.logger.Info("task expired", "task_id", id)
}

func (s *Scheduler) waitUntil(ctx context.Context, target time.Time, triggerCh <-chan struct{}) bool {
	delay := target.Sub(s.now())
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	case <-triggerCh:
		return true
	}
}

// executeAttempt performs one launch attempt, updates SQLite, and returns (finished, nextRunAt).
func (s *Scheduler) executeAttempt(ctx context.Context, task *store.Task, cronSched cron.Schedule) (bool, *time.Time) {
	ads := task.InstanceSpec.AvailabilityDomains
	var adName string
	nextADIdx := task.NextADIndex

	if len(ads) > 0 {
		idx := task.NextADIndex % len(ads)
		adName = ads[idx]
		nextADIdx = (idx + 1) % len(ads)
	}

	attemptAt := s.now().UTC()
	var res *oci.LaunchResult
	var err error
	if adName == "" {
		err = errors.New("no availability domains configured")
	} else {
		res, err = s.launcher.LaunchInstance(ctx, task.InstanceSpec, adName)
	}

	if ctx.Err() != nil {
		// Context cancelled due to shutdown, pause, or delete; do not record spurious error.
		return true, nil
	}

	if err == nil {
		if recErr := s.store.RecordSuccess(ctx, task.ID, attemptAt, res.InstanceID, res.PublicIP, res.PrivateIP, res.IPv6, adName); recErr != nil {
			s.logger.Error("failed to record launch success", "task_id", task.ID, "error", recErr)
		}
		updated, getErr := s.store.GetTask(ctx, task.ID)
		if getErr != nil {
			updated = task
			updated.AttemptCount++
			updated.Status = store.StatusSucceeded
			updated.LaunchedInstanceID = res.InstanceID
			updated.LaunchedPublicIP = res.PublicIP
			updated.LaunchedPrivateIP = res.PrivateIP
			updated.LaunchedIPv6 = res.IPv6
			updated.LaunchedAD = adName
		}
		s.logger.Info("instance launched successfully",
			"task_id", task.ID,
			"task_name", task.Name,
			"instance_id", res.InstanceID,
			"ad", adName,
			"public_ip", res.PublicIP,
			"ipv6", res.IPv6,
		)
		if s.notifier != nil {
			s.notifier.NotifySuccess(ctx, updated, res)
		}
		return true, nil
	}

	// Failure path: record error in DB and log with slog.Warn, never notify Telegram.
	newAttempts := task.AttemptCount + 1
	s.logger.Warn("instance launch attempt failed",
		"task_id", task.ID,
		"task_name", task.Name,
		"profile", task.InstanceSpec.Profile,
		"ad", adName,
		"attempt", newAttempts,
		"error", err,
	)

	nextRun := s.computeNextRun(attemptAt, task.ScheduleSpec, cronSched)
	maxReached := task.ScheduleSpec.MaxAttempts > 0 && newAttempts >= task.ScheduleSpec.MaxAttempts
	endPassed := task.ScheduleSpec.EndAt != nil && (!s.now().Before(*task.ScheduleSpec.EndAt) || (nextRun != nil && nextRun.After(*task.ScheduleSpec.EndAt)))

	persistedNext := nextRun
	if maxReached || endPassed {
		persistedNext = nil
	}

	if recErr := s.store.RecordAttemptError(ctx, task.ID, attemptAt, err.Error(), nextADIdx, persistedNext); recErr != nil {
		s.logger.Error("failed to record attempt error", "task_id", task.ID, "error", recErr)
	}

	task.AttemptCount = newAttempts
	task.NextADIndex = nextADIdx
	task.LastError = err.Error()
	task.LastAttemptAt = &attemptAt
	task.NextRunAt = persistedNext

	if maxReached || endPassed {
		s.markExpired(ctx, task.ID)
		return true, nil
	}
	return false, nextRun
}

func (s *Scheduler) computeNextRun(from time.Time, spec store.ScheduleSpec, cronSched cron.Schedule) *time.Time {
	switch spec.Type {
	case store.ScheduleInterval:
		delay := time.Duration(spec.IntervalSec) * time.Second
		if spec.JitterSec > 0 {
			delay += time.Duration(rand.IntN(spec.JitterSec+1)) * time.Second
		}
		if delay <= 0 {
			delay = time.Second
		}
		next := from.Add(delay).UTC()
		return &next
	case store.ScheduleCron:
		if cronSched == nil {
			parsed, err := cron.ParseStandard(spec.CronExpr)
			if err != nil {
				return nil
			}
			cronSched = parsed
		}
		next := cronSched.Next(from.In(s.loc)).UTC()
		return &next
	default:
		return nil
	}
}
