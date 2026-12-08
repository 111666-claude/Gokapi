// Package migration implements a retryable, single-file migration of a locally stored
// file to object storage.
//
// The migration never changes the public identity of a file: the file ID, download
// link, password and remaining downloads are untouched. Until the copied object has
// been fully verified byte-by-byte, the metadata keeps pointing at the local copy, so
// concurrent downloads can never observe a half-written object. Only after the object
// is confirmed readable is the storage pointer (AwsBucket) switched atomically.
package migration

import (
	"context"
	"errors"
	"time"
)

// State describes the current phase of a migration.
type State int

const (
	// StateIdle means that no migration is in progress for the file.
	StateIdle State = iota
	// StateCopying means that the bytes are currently being copied to object storage.
	StateCopying
	// StateVerifying means that the copied object is being read back and checked.
	StateVerifying
	// StateSwitching means that the metadata storage pointer is being switched.
	StateSwitching
	// StateCompleted means that the pointer has been switched. The local source is kept
	// until the safety window has passed.
	StateCompleted
	// StateFailed means that the last attempt failed and either a retry is pending or
	// the migration was given up. The metadata still points at the local source.
	StateFailed
	// StateCancelled means that the migration was cancelled before the pointer switch.
	// The metadata still points at the local source.
	StateCancelled
)

// String returns a human-readable name of the state, used in API responses.
func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateCopying:
		return "copying"
	case StateVerifying:
		return "verifying"
	case StateSwitching:
		return "switching"
	case StateCompleted:
		return "completed"
	case StateFailed:
		return "failed"
	case StateCancelled:
		return "cancelled"
	default:
		return "unknown"
	}
}

// Status is the observable state of one migration.
type Status struct {
	// FileId is the ID of the migrated file.
	FileId string
	// State is the current phase.
	State State
	// Attempt is the zero-based number of the attempt currently running or last run.
	Attempt int
	// MaxAttempts is the total number of attempts that will be made.
	MaxAttempts int
	// BytesCopied is the number of bytes already copied in the current attempt.
	BytesCopied int64
	// TotalBytes is the size of the local source file.
	TotalBytes int64
	// Err contains the error of the last failed attempt, if any.
	Err error
}

// ErrInvalidArgument is returned when the migration cannot even be started because the
// input or the current state of the file does not allow it.
var ErrInvalidArgument = errors.New("invalid migration request")

// ErrAlreadyRunning is returned when a migration for the same file is already active.
var ErrAlreadyRunning = errors.New("migration already in progress")

// ErrExhausted is returned when all attempts have failed. The metadata still points at
// the local source.
var ErrExhausted = errors.New("all migration attempts failed")

// ErrCancelled is returned from Migrate when the context was cancelled before the
// storage pointer was switched.
var ErrCancelled = errors.New("migration cancelled")

// ErrDigestMismatch is returned when the byte digest of the object in object storage
// does not match the digest computed while copying the local source.
var ErrDigestMismatch = errors.New("digest mismatch between local source and remote object")

// ErrSizeMismatch is returned when the remote object does not have the expected size.
var ErrSizeMismatch = errors.New("size mismatch between local source and remote object")

// ErrorFileNotFound is returned when no metadata record exists for the given file ID.
var ErrorFileNotFound = errors.New("file not found")

// Options configures a migration run.
type Options struct {
	// MaxAttempts is the total number of copy attempts. Values below 1 are corrected to 1.
	MaxAttempts int
	// CopyBufferSize is the fixed size in bytes of the buffer used for the copy. Values
	// below 1 are corrected to DefaultCopyBufferSize.
	CopyBufferSize int
	// SafetyWindow is the time in seconds to wait after a successful pointer switch
	// before the local source may be deleted. Zero keeps the source indefinitely until
	// Cleanup is called with an elapsed window.
	SafetyWindow int64
	// Backoff is the delay between two attempts. Zero uses the default exponential
	// backoff. Tests set this to a short duration so they do not wait on real time.
	Backoff time.Duration
}

// DefaultCopyBufferSize is the fixed buffer size used when Options.CopyBufferSize is 0.
const DefaultCopyBufferSize = 4 * 1024 * 1024

// DefaultMaxAttempts is the number of attempts used when Options.MaxAttempts is 0.
const DefaultMaxAttempts = 3

func (o *Options) normalize() {
	if o.MaxAttempts < 1 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.CopyBufferSize < 1 {
		o.CopyBufferSize = DefaultCopyBufferSize
	}
}

// Migrator runs single-file migrations against the configured storage backends.
type Migrator struct {
	store   Store
	active  map[string]*job
	history map[string]*job
}

// New creates a Migrator using the given store adapter.
func New(store Store) *Migrator {
	return &Migrator{
		store:   store,
		active:  make(map[string]*job),
		history: make(map[string]*job),
	}
}

// GetStatus returns the current status of the migration for fileId. StateIdle is
// returned when no migration has run or the status has been cleared.
func (m *Migrator) GetStatus(fileId string) Status {
	registryMu.RLock()
	defer registryMu.RUnlock()
	if j, ok := m.active[fileId]; ok {
		return j.snapshot()
	}
	if j, ok := m.history[fileId]; ok {
		return j.snapshot()
	}
	return Status{FileId: fileId, State: StateIdle}
}

// IsActive returns true while a migration for fileId is running, i.e. before it has
// completed, failed permanently or been cancelled.
func (m *Migrator) IsActive(fileId string) bool {
	registryMu.RLock()
	defer registryMu.RUnlock()
	j, ok := m.active[fileId]
	if !ok {
		return false
	}
	return j.isActive()
}

// Migrate migrates a single file to object storage. It blocks until the migration has
// completed, failed permanently or the context was cancelled.
//
// The metadata storage pointer is only switched after the remote object has been read
// back and its byte digest and size match the local source. On failure or cancellation
// the metadata is left untouched and all downloads continue from the local source.
// The method is safe to call again after a failure or cancellation: an existing,
// fully verified object is detected and the migration resumes at the pointer switch.
func (m *Migrator) Migrate(ctx context.Context, fileId string, options Options) (Status, error) {
	options.normalize()

	file, err := m.store.GetMetadata(fileId)
	if err != nil {
		return Status{FileId: fileId, State: StateFailed, MaxAttempts: options.MaxAttempts, Err: err}, err
	}
	if !file.IsLocalStorage() {
		return Status{FileId: fileId, State: StateFailed, MaxAttempts: options.MaxAttempts, Err: ErrInvalidArgument},
			ErrInvalidArgument
	}

	j, err := m.register(fileId, file, options)
	if err != nil {
		return m.GetStatus(fileId), err
	}

	return m.run(ctx, j)
}

// Cleanup deletes the local source of a successfully migrated file once the safety
// window has elapsed and no other metadata record still references the same local
// object. It never deletes a source whose metadata still points at local storage.
//
// It is safe to call repeatedly: a not-yet-eligible file is skipped without error.
func (m *Migrator) Cleanup(fileId string, now int64) error {
	file, err := m.store.GetMetadata(fileId)
	if err != nil {
		return err
	}
	if file.IsLocalStorage() {
		return nil
	}
	if m.IsActive(fileId) {
		return nil
	}
	j := m.finishedJob(fileId)
	if j == nil || j.state != StateCompleted {
		return nil
	}
	if j.safetyWindowEnd > now {
		return nil
	}
	if m.store.IsLocalObjectInUse(file.SHA1) {
		return nil
	}
	return m.store.RemoveLocalObject(file.SHA1)
}
