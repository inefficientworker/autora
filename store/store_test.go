package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func sampleTask(name string) *Task {
	return &Task{
		Name:      name,
		ChatID:    1001,
		CreatedBy: 2002,
		Status:    StatusActive,
		InstanceSpec: InstanceSpec{
			Profile:             "sg",
			CompartmentOCID:     "ocid1.tenancy.oc1..test",
			DisplayName:         name,
			Shape:               "VM.Standard.A1.Flex",
			OCPUs:               4,
			MemoryInGBs:         24,
			BootVolumeSizeGB:    50,
			AvailabilityDomains: []string{"AD-1", "AD-2"},
			SubnetOCID:          "ocid1.subnet.oc1..test",
			ImageOCID:           "ocid1.image.oc1..test",
			AssignPublicIP:      true,
			SSHAuthorizedKeys:   "ssh-ed25519 AAAA test",
		},
		ScheduleSpec: ScheduleSpec{
			Type:        ScheduleInterval,
			IntervalSec: 60,
			JitterSec:   5,
			MaxAttempts: 10,
		},
	}
}

func TestStoreCRUDAndRecovery(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "autora.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	created, err := st.CreateTask(ctx, sampleTask("arm-4c24g"))
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if created.ID != 1 {
		t.Fatalf("expected ID 1, got %d", created.ID)
	}
	if created.Status != StatusActive {
		t.Fatalf("expected active status, got %s", created.Status)
	}

	// Record attempt error
	now := time.Now().UTC()
	nextRun := now.Add(time.Minute)
	if err := st.RecordAttemptError(ctx, created.ID, now, "Out of host capacity", 1, &nextRun); err != nil {
		t.Fatalf("RecordAttemptError failed: %v", err)
	}

	got, err := st.GetTask(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	if got.AttemptCount != 1 || got.NextADIndex != 1 || got.LastError != "Out of host capacity" {
		t.Fatalf("unexpected task state after error: %+v", got)
	}
	if got.NextRunAt == nil || got.LastAttemptAt == nil {
		t.Fatalf("expected timestamps to be set")
	}

	// Close and reopen to verify persistence across restarts
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	st, err = Open(dbPath)
	if err != nil {
		t.Fatalf("re-Open failed: %v", err)
	}
	defer st.Close()

	active, err := st.ListActiveTasks(ctx)
	if err != nil {
		t.Fatalf("ListActiveTasks failed: %v", err)
	}
	if len(active) != 1 || active[0].ID != created.ID {
		t.Fatalf("expected 1 active task on reopen, got %d", len(active))
	}

	// Pause and resume
	if err := st.UpdateTaskStatus(ctx, created.ID, StatusPaused); err != nil {
		t.Fatalf("UpdateTaskStatus paused failed: %v", err)
	}
	active, err = st.ListActiveTasks(ctx)
	if err != nil {
		t.Fatalf("ListActiveTasks failed: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active tasks when paused, got %d", len(active))
	}

	if err := st.UpdateTaskStatus(ctx, created.ID, StatusActive); err != nil {
		t.Fatalf("UpdateTaskStatus active failed: %v", err)
	}

	// Record success
	if err := st.RecordSuccess(ctx, created.ID, now.Add(2*time.Minute), "ocid1.instance.oc1..ok", "1.2.3.4", "10.0.0.2", "2603:c020:1::10", "AD-2"); err != nil {
		t.Fatalf("RecordSuccess failed: %v", err)
	}
	got, err = st.GetTask(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetTask after success failed: %v", err)
	}
	if got.Status != StatusSucceeded || got.AttemptCount != 2 || got.LaunchedPublicIP != "1.2.3.4" || got.LaunchedIPv6 != "2603:c020:1::10" || got.LastError != "" || got.NextRunAt != nil {
		t.Fatalf("unexpected state after success: %+v", got)
	}

	// Delete
	if err := st.DeleteTask(ctx, created.ID); err != nil {
		t.Fatalf("DeleteTask failed: %v", err)
	}
	if _, err := st.GetTask(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestStoreConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open memory db failed: %v", err)
	}
	defer st.Close()

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			task, err := st.CreateTask(ctx, sampleTask("concurrent"))
			if err != nil {
				t.Errorf("worker %d CreateTask: %v", idx, err)
				return
			}
			if err := st.RecordAttemptError(ctx, task.ID, time.Now(), "err", 1, nil); err != nil {
				t.Errorf("worker %d RecordAttemptError: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	tasks, err := st.ListTasks(ctx)
	if err != nil {
		t.Fatalf("ListTasks failed: %v", err)
	}
	if len(tasks) != 10 {
		t.Fatalf("expected 10 tasks, got %d", len(tasks))
	}
}
