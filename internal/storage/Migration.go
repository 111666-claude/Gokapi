package storage

/**
Administrative migration of individual files from local storage to object storage.

A migration copies the bytes of one file into object storage, verifies the object by
reading it back and comparing a byte digest, and only then switches the storage pointer
in the metadata. The public identity of the file - its ID, download link, password and
remaining downloads - is never touched, and while the migration runs every download is
served from the untouched local source, so a concurrent request can never observe a
half-written object.
*/

import (
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/storage/filesystem/s3filesystem/aws"
	"github.com/forceu/gokapi/internal/storage/migration"
)

var (
	migrationManager     *migration.Manager
	migrationManagerOnce sync.Once

	// migrationSafetyWindowSeconds is how long a migrated local source is retained after
	// the pointer switch. It covers the maximum lifetime of a presigned URL handed out
	// before the switch and leaves a rollback margin.
	migrationSafetyWindowSeconds int64 = 24 * 60 * 60
)

func getMigrationManager() *migration.Manager {
	migrationManagerOnce.Do(func() {
		migrationManager = migration.NewManager(migration.NewDefaultStore(), migration.Options{
			MaxAttempts:    migration.DefaultMaxAttempts,
			CopyBufferSize: migration.DefaultCopyBufferSize,
			SafetyWindow:   migrationSafetyWindowSeconds,
		})
	})
	return migrationManager
}

// StartFileMigration starts a background migration of the given locally stored file to
// object storage. It returns an error when the file is missing, already stored remotely
// or already being migrated. Downloads continue from the local source until the
// verified pointer switch.
func StartFileMigration(fileId string) error {
	if !aws.IsAvailable() {
		return migration.ErrInvalidArgument
	}
	return getMigrationManager().Start(fileId, nil)
}

// CancelFileMigration cancels a running migration. The local source and the metadata
// pointer remain untouched, so downloads keep working from local storage.
func CancelFileMigration(fileId string) bool {
	return getMigrationManager().Cancel(fileId)
}

// GetMigrationStatus returns the current migration status of a file.
func GetMigrationStatus(fileId string) migration.Status {
	return getMigrationManager().Status(fileId)
}

// IsFileMigrating reports whether a migration is currently running for the file.
func IsFileMigrating(fileId string) bool {
	return getMigrationManager().IsActive(fileId)
}

// CleanupMigratedFile removes the local source of a migrated file once the safety
// window has elapsed and no other metadata record references the same object.
func CleanupMigratedFile(fileId string) error {
	return getMigrationManager().Cleanup(fileId, time.Now().Unix())
}

// Re-exported migration errors so callers do not have to import the migration package.
var (
	// ErrMigrationInvalidArgument indicates that the file cannot be migrated in its
	// current state (missing, already remote or object storage unavailable).
	ErrMigrationInvalidArgument = migration.ErrInvalidArgument
	// ErrMigrationAlreadyRunning indicates that a migration for the file is active.
	ErrMigrationAlreadyRunning = migration.ErrAlreadyRunning
)
