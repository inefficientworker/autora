package scheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/inefficientworker/autora/oci"
	"github.com/inefficientworker/autora/store"
)

type fakeCall struct {
	spec store.InstanceSpec
	ad   string
}

type fakeLauncher struct {
	mu      sync.Mutex
	calls   []fakeCall
	handler func(callIdx int, spec store.InstanceSpec, ad string) (*oci.LaunchResult, error)
}

func (f *fakeLauncher) LaunchInstance(ctx context.Context, spec store.InstanceSpec, adName string) (*oci.LaunchResult, error) {
	f.mu.Lock()
	idx := len(f.calls)
	f.calls = append(f.calls, fakeCall{spec: spec, ad: adName})
	h := f.handler
	f.mu.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return h(idx, spec, adName)
}

func (f *fakeLauncher) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeLauncher) Calls() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

type notification struct {
	task   *store.Task
	result *oci.LaunchResult
}

type fakeNotifier struct {
	mu     sync.Mutex
	events []notification
	ch     chan notification
}

func newFakeNotifier() *fakeNotifier {
	return &fakeNotifier{
		ch: make(chan notification, 16),
	}
}

func (n *fakeNotifier) NotifySuccess(_ context.Context, task *store.Task, result *oci.LaunchResult) {
	n.mu.Lock()
	n.events = append(n.events, notification{task: task, result: result})
	n.mu.Unlock()
	n.ch <- notification{task: task, result: result}
}

func (n *fakeNotifier) Count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.events)
}

func newTestTask(name string, intervalSec int, ads ...string) *store.Task {
	return &store.Task{
		Name:      name,
		ChatID:    99,
		CreatedBy: 1,
		Status:    store.StatusActive,
		InstanceSpec: store.InstanceSpec{
			Profile:             "sg",
			CompartmentOCID:     "comp",
			DisplayName:         name,
			Shape:               "VM.Standard.A1.Flex",
			OCPUs:               4,
			MemoryInGBs:         24,
			BootVolumeSizeGB:    50,
			AvailabilityDomains: ads,
			SubnetOCID:          "sub",
			ImageOCID:           "img",
			AssignPublicIP:      true,
		},
		ScheduleSpec: store.ScheduleSpec{
			Type:        store.ScheduleInterval,
			IntervalSec: intervalSec,
		},
	}
}

func TestSchedulerRetryADRoundRobinAndSingleSuccessNotify(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	launcher := &fakeLauncher{
		handler: func(idx int, _ store.InstanceSpec, ad string) (*oci.LaunchResult, error) {
			if idx < 2 {
				return nil, errors.New("Out of host capacity")
			}
			return &oci.LaunchResult{
				InstanceID:         "ocid1.instance.oc1..win",
				AvailabilityDomain: ad,
				PublicIP:           "129.150.1.2",
				PrivateIP:          "10.0.0.5",
				IPv6:               "2603:c020:1::42",
			}, nil
		},
	}
	notifier := newFakeNotifier()

	sched := New(st, launcher, notifier)
	if err := sched.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sched.Stop()

	task, err := st.CreateTask(t.Context(), newTestTask("arm", 1, "AD-1", "AD-2", "AD-3"))
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.AddTask(task); err != nil {
		t.Fatalf("AddTask: %v", err)
	}

	select {
	case ev := <-notifier.ch:
		if ev.result.InstanceID != "ocid1.instance.oc1..win" {
			t.Fatalf("unexpected instance id: %s", ev.result.InstanceID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for success notification")
	}

	// Give worker a moment to finish cleanup and ensure no extra calls happen
	time.Sleep(150 * time.Millisecond)
	if notifier.Count() != 1 {
		t.Fatalf("expected exactly 1 notification, got %d", notifier.Count())
	}

	calls := launcher.Calls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 attempts, got %d", len(calls))
	}
	if calls[0].ad != "AD-1" || calls[1].ad != "AD-2" || calls[2].ad != "AD-3" {
		t.Fatalf("unexpected AD round-robin sequence: %+v", calls)
	}

	saved, err := st.GetTask(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if saved.Status != store.StatusSucceeded || saved.AttemptCount != 3 || saved.LaunchedPublicIP != "129.150.1.2" || saved.LaunchedIPv6 != "2603:c020:1::42" {
		t.Fatalf("unexpected saved task: %+v", saved)
	}
}

func TestSchedulerMaxAttemptsExpiresSilently(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	launcher := &fakeLauncher{
		handler: func(_ int, _ store.InstanceSpec, _ string) (*oci.LaunchResult, error) {
			return nil, errors.New("TooManyRequests")
		},
	}
	notifier := newFakeNotifier()
	sched := New(st, launcher, notifier)
	if err := sched.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sched.Stop()

	input := newTestTask("limited", 1, "AD-1")
	input.ScheduleSpec.MaxAttempts = 2
	task, err := st.CreateTask(t.Context(), input)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.AddTask(task); err != nil {
		t.Fatalf("AddTask: %v", err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		got, err := st.GetTask(t.Context(), task.ID)
		if err == nil && got.Status == store.StatusExpired {
			if got.AttemptCount != 2 || got.LastError != "TooManyRequests" {
				t.Fatalf("unexpected expired task state: %+v", got)
			}
			if notifier.Count() != 0 {
				t.Fatalf("expected 0 notifications on failure/expiry, got %d", notifier.Count())
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("timed out waiting for task to expire")
}

func TestSchedulerEndAtExpires(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	launcher := &fakeLauncher{
		handler: func(_ int, _ store.InstanceSpec, _ string) (*oci.LaunchResult, error) {
			return nil, errors.New("capacity")
		},
	}
	notifier := newFakeNotifier()
	sched := New(st, launcher, notifier)
	if err := sched.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sched.Stop()

	past := time.Now().UTC().Add(-time.Minute)
	input := newTestTask("past-end", 1, "AD-1")
	input.ScheduleSpec.EndAt = &past
	task, err := st.CreateTask(t.Context(), input)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.AddTask(task); err != nil {
		t.Fatalf("AddTask: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := st.GetTask(t.Context(), task.ID)
		if err == nil && got.Status == store.StatusExpired {
			if launcher.CallCount() != 0 {
				t.Fatalf("expected 0 launch calls past EndAt, got %d", launcher.CallCount())
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("expected task to expire immediately when EndAt is in the past")
}

func TestSchedulerRestartRecoveryAndPauseResumeDelete(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Pre-populate active and paused tasks before scheduler.Start
	activeTask, err := st.CreateTask(t.Context(), newTestTask("active-1", 60, "AD-1"))
	if err != nil {
		t.Fatalf("CreateTask active: %v", err)
	}
	pausedInput := newTestTask("paused-1", 60, "AD-1")
	pausedInput.Status = store.StatusPaused
	pausedTask, err := st.CreateTask(t.Context(), pausedInput)
	if err != nil {
		t.Fatalf("CreateTask paused: %v", err)
	}

	launcher := &fakeLauncher{
		handler: func(_ int, spec store.InstanceSpec, _ string) (*oci.LaunchResult, error) {
			return nil, errors.New("wait")
		},
	}
	notifier := newFakeNotifier()
	sched := New(st, launcher, notifier)
	if err := sched.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait until activeTask executes its initial immediate run
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if launcher.CallCount() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if launcher.CallCount() != 1 {
		t.Fatalf("expected 1 call from recovered active task, got %d", launcher.CallCount())
	}

	// Pause active task, then resume paused task and trigger immediately
	if err := sched.PauseTask(t.Context(), activeTask.ID); err != nil {
		t.Fatalf("PauseTask: %v", err)
	}
	got, _ := st.GetTask(t.Context(), activeTask.ID)
	if got.Status != store.StatusPaused {
		t.Fatalf("expected paused status, got %s", got.Status)
	}

	if err := sched.ResumeTask(t.Context(), pausedTask.ID); err != nil {
		t.Fatalf("ResumeTask: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if launcher.CallCount() >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if launcher.CallCount() < 2 {
		t.Fatalf("expected resumed task to execute, got %d calls", launcher.CallCount())
	}

	if err := sched.DeleteTask(t.Context(), pausedTask.ID); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if _, err := st.GetTask(t.Context(), pausedTask.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteTask, got %v", err)
	}

	sched.Stop()
}

func TestValidateScheduleAndCronNext(t *testing.T) {
	if err := ValidateSchedule(store.ScheduleSpec{Type: store.ScheduleCron, CronExpr: "*/5 * * * *"}); err != nil {
		t.Fatalf("valid cron failed: %v", err)
	}
	if err := ValidateSchedule(store.ScheduleSpec{Type: store.ScheduleCron, CronExpr: "invalid"}); err == nil {
		t.Fatal("expected error for invalid cron expression")
	}
	if err := ValidateSchedule(store.ScheduleSpec{Type: store.ScheduleInterval, IntervalSec: 0}); err == nil {
		t.Fatal("expected error for 0 interval")
	}

	s := New(nil, nil, nil, WithLocation(time.UTC))
	base := time.Date(2026, 5, 1, 10, 2, 0, 0, time.UTC)
	next := s.computeNextRun(base, store.ScheduleSpec{Type: store.ScheduleCron, CronExpr: "*/5 * * * *"}, nil)
	want := time.Date(2026, 5, 1, 10, 5, 0, 0, time.UTC)
	if next == nil || !next.Equal(want) {
		t.Fatalf("expected next cron run %v, got %v", want, next)
	}
}
