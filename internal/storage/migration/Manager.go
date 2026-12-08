package migration

import (
	"context"
	"sync"
)

// Manager wraps a Migrator with the lifecycle operations needed by an administrative
// endpoint: migrations run in the background, can be queried for progress and cancelled,
// and a completed migration can be cleaned up after its safety window.
type Manager struct {
	mu       sync.Mutex
	migrator *Migrator
	cancels  map[string]context.CancelFunc
	defaults Options
}

// NewManager creates a Manager using the given store and default options for migrations
// that do not override them.
func NewManager(store Store, defaults Options) *Manager {
	defaults.normalize()
	return &Manager{
		migrator: New(store),
		cancels:  make(map[string]context.CancelFunc),
		defaults: defaults,
	}
}

// Start begins a background migration for the given file. It returns an error
// immediately when the file is invalid or a migration is already running; the migration
// itself continues in the background and its progress is available via Status.
func (m *Manager) Start(fileId string, options *Options) error {
	runOptions := m.defaults
	if options != nil {
		runOptions = *options
		runOptions.normalize()
	}

	// Validate up-front and synchronously, so callers learn about missing or
	// non-migratable files instead of having to poll for a background failure.
	file, err := m.migrator.store.GetMetadata(fileId)
	if err != nil {
		return err
	}
	if !file.IsLocalStorage() {
		return ErrInvalidArgument
	}

	m.mu.Lock()
	if _, ok := m.cancels[fileId]; ok {
		m.mu.Unlock()
		return ErrAlreadyRunning
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancels[fileId] = cancel
	m.mu.Unlock()
	go func() {
		_, _ = m.migrator.Migrate(ctx, fileId, runOptions)
		m.mu.Lock()
		// Only delete when this entry still belongs to the current run; a Cancel call
		// may have removed it already.
		if _, ok := m.cancels[fileId]; ok {
			delete(m.cancels, fileId)
		}
		m.mu.Unlock()
	}()
	return nil
}

// Cancel requests cancellation of a running migration. The copy stops at the next
// fixed-size read and the metadata pointer is never switched. It returns false when no
// migration is currently running for the file, so repeated cancels are idempotent.
func (m *Manager) Cancel(fileId string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cancel, ok := m.cancels[fileId]
	if !ok {
		return false
	}
	// Remove the entry immediately: cancellation is a one-shot signal, and the
	// background goroutine only deletes this same key when it winds down.
	delete(m.cancels, fileId)
	cancel()
	return true
}

// Status returns the current migration status for a file.
func (m *Manager) Status(fileId string) Status {
	return m.migrator.GetStatus(fileId)
}

// IsActive reports whether a migration is currently running for the file.
func (m *Manager) IsActive(fileId string) bool {
	return m.migrator.IsActive(fileId)
}

// isRegistered reports whether a background goroutine slot is still held for the file.
// Unlike IsActive it stays true until the finishing goroutine has released its slot, so
// callers waiting to start a replacement migration know when Start will succeed.
func (m *Manager) isRegistered(fileId string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.cancels[fileId]
	return ok
}

// Cleanup deletes the local source of a successfully migrated file once its safety
// window has elapsed and no other record references the object. See Migrator.Cleanup.
func (m *Manager) Cleanup(fileId string, now int64) error {
	return m.migrator.Cleanup(fileId, now)
}
