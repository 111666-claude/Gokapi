package migration

import (
	"context"
	"io"

	"github.com/forceu/gokapi/internal/models"
)

// Store abstracts the local filesystem, the object storage and the metadata database.
// The production adapter is created with NewDefaultStore, tests can provide their own
// implementation to inject failures.
type Store interface {
	// GetMetadata returns the current metadata record for a file.
	GetMetadata(fileId string) (models.File, error)
	// OpenLocalObject opens the locally stored object for reading. The caller closes
	// the returned reader.
	OpenLocalObject(sha1 string) (io.ReadCloser, int64, error)
	// LocalObjectExists returns true if the local source object is still present.
	LocalObjectExists(sha1 string) bool
	// RemoveLocalObject deletes the locally stored object. It is only called after the
	// safety window has passed and no other record references the object.
	RemoveLocalObject(sha1 string) error
	// IsLocalObjectInUse returns true if at least one metadata record still points at
	// the local object with the given sha1. This protects deduplicated files.
	IsLocalObjectInUse(sha1 string) bool
	// RemoteObjectExists returns true and the object size if the object exists in the
	// target bucket. A missing object returns (false, 0, nil).
	RemoteObjectExists(ctx context.Context, file models.File) (bool, int64, error)
	// UploadObject copies the reader to the target bucket using the file's sha1 as the
	// object key, reading in fixed-size chunks of bufferSize bytes. Implementations
	// must replace any partially written object when called again after a failed
	// attempt.
	UploadObject(ctx context.Context, file models.File, reader io.Reader, bufferSize int) error
	// ReadRemoteObject streams the object back for verification. The caller closes the
	// reader. This proves that the object is actually readable, not only present.
	ReadRemoteObject(ctx context.Context, file models.File) (io.ReadCloser, int64, error)
	// DeleteRemoteObject removes an object that failed verification, so that the next
	// attempt copies the source again instead of reusing the damaged object. Deleting a
	// missing object must not be an error.
	DeleteRemoteObject(ctx context.Context, file models.File) error
	// SwitchStoragePointer atomically sets the target bucket on the metadata record
	// while leaving every other field (links, password, download counters) untouched.
	SwitchStoragePointer(file models.File, bucket string) error
	// TargetBucket returns the bucket that newly migrated objects are stored in.
	TargetBucket() string
}
