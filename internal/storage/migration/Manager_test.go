package migration

import (
	"errors"
	"testing"
	"time"
)

// waitForTerminalState polls until the migration of fileId leaves the transient states.
func waitForTerminalState(t *testing.T, manager *Manager, fileId string) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status := manager.Status(fileId)
		switch status.State {
		case StateCompleted, StateFailed, StateCancelled:
			return status
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("migration of %s did not reach a terminal state within the timeout", fileId)
	return Status{}
}

// TestManagerLifecycle verifies background start, status polling, the duplicate guard
// and the terminal state through the Manager facade.
func TestManagerLifecycle(t *testing.T) {
	const fileId = "manager-lifecycle-id"
	store := newFakeStore(testBucket)
	file := newTestFile()
	file.Id = fileId
	store.addLocalFile(file, fixedContent)
	manager := NewManager(store, Options{
		MaxAttempts:    2,
		CopyBufferSize: 64,
		SafetyWindow:   0,
		Backoff:        time.Millisecond,
	})

	// Unknown file cannot start.
	if err := manager.Start("missing", nil); !errors.Is(err, ErrorFileNotFound) {
		t.Fatalf("expected ErrorFileNotFound, got %v", err)
	}

	if err := manager.Start(fileId, nil); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if err := manager.Start(fileId, nil); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("expected ErrAlreadyRunning, got %v", err)
	}

	status := waitForTerminalState(t, manager, fileId)
	if status.State != StateCompleted {
		t.Fatalf("expected completed state, got %v: %v", status.State, status.Err)
	}

	// A second start after completion is rejected up-front because the pointer has
	// switched to remote storage.
	if err := manager.Start(fileId, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument on re-migration, got %v", err)
	}
}

// TestManagerCancel verifies cancellation through the Manager stops a running job and
// that a subsequent migration can complete.
func TestManagerCancel(t *testing.T) {
	const fileId = "manager-cancel-id"
	store := newFakeStore(testBucket)
	file := newTestFile()
	file.Id = fileId
	store.addLocalFile(file, fixedContent)
	manager := NewManager(store, Options{
		MaxAttempts:    3,
		CopyBufferSize: 64,
		Backoff:        time.Millisecond,
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	store.blockUpload(entered, release)

	if err := manager.Start(fileId, nil); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	<-entered
	if !manager.Cancel(fileId) {
		t.Fatal("expected Cancel to return true for an active job")
	}
	if manager.Cancel(fileId) {
		t.Fatal("second Cancel must return false")
	}
	close(release)

	status := waitForTerminalState(t, manager, fileId)
	if status.State != StateCancelled {
		t.Fatalf("expected cancelled state, got %v", status.State)
	}
	migrated, _ := store.GetMetadata(fileId)
	if !migrated.IsLocalStorage() {
		t.Fatal("pointer switched despite cancellation")
	}

	// The registry entry is removed once the goroutine winds down, allowing a retry.
	waitUntilInactive(t, manager, fileId)
	if err := manager.Start(fileId, nil); err != nil {
		t.Fatalf("retry after cancellation failed: %v", err)
	}
	// The new job registers asynchronously; first wait until it leaves the cancelled
	// history of the previous run, then for its terminal state.
	waitForState(t, manager, fileId, StateCopying, StateVerifying, StateSwitching,
		StateCompleted, StateFailed)
	status = waitForTerminalState(t, manager, fileId)
	if status.State != StateCompleted {
		t.Fatalf("retry did not complete: %v (err: %v)", status.State, status.Err)
	}
}

// waitForState polls until the migration reports one of the wanted states.
func waitForState(t *testing.T, manager *Manager, fileId string, wanted ...State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current := manager.Status(fileId).State
		for _, state := range wanted {
			if current == state {
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("migration of %s never reached %v", fileId, wanted)
}

// waitUntilInactive blocks until the background goroutine has released its slot.
func waitUntilInactive(t *testing.T, manager *Manager, fileId string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !manager.isRegistered(fileId) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("migration of %s stayed active", fileId)
}

// TestManagerCustomOptions verifies per-call options override the defaults.
func TestManagerCustomOptions(t *testing.T) {
	const fileId = "manager-options-id"
	store := newFakeStore(testBucket)
	file := newTestFile()
	file.Id = fileId
	store.addLocalFile(file, fixedContent)
	manager := NewManager(store, Options{
		MaxAttempts:    5,
		CopyBufferSize: 128,
		Backoff:        time.Millisecond,
	})
	options := Options{MaxAttempts: 1, CopyBufferSize: 32, SafetyWindow: 0, Backoff: time.Millisecond}
	if err := manager.Start(fileId, &options); err != nil {
		t.Fatalf("Start with custom options failed: %v", err)
	}
	status := waitForTerminalState(t, manager, fileId)
	if status.State != StateCompleted {
		t.Fatalf("expected completed, got %v: %v", status.State, status.Err)
	}
	if status.MaxAttempts != 1 {
		t.Errorf("expected custom max attempts 1, got %d", status.MaxAttempts)
	}
}
