package migration

import (
	"context"
	"io"
	"os"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/filesystem/s3filesystem/aws"
)

// DefaultStore is the production Store adapter, bridging the migration engine to the
// local data directory, the AWS driver and the metadata database.
type DefaultStore struct{}

// NewDefaultStore returns the Store adapter used by a running Gokapi instance.
func NewDefaultStore() Store {
	return &DefaultStore{}
}

// GetMetadata returns the current metadata record for a file.
func (s *DefaultStore) GetMetadata(fileId string) (models.File, error) {
	file, ok := database.GetMetaDataById(fileId)
	if !ok {
		return models.File{}, ErrorFileNotFound
	}
	return file, nil
}

// OpenLocalObject opens the locally stored object for reading.
func (s *DefaultStore) OpenLocalObject(sha1 string) (io.ReadCloser, int64, error) {
	path := configuration.Get().DataDir + "/" + sha1
	file, err := os.OpenFile(path, os.O_RDONLY, 0600)
	if err != nil {
		return nil, 0, err
	}
	size, err := helper.GetFileSize(file)
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, size, nil
}

// LocalObjectExists returns true if the local source object is still present.
func (s *DefaultStore) LocalObjectExists(sha1 string) bool {
	exists, err := helper.FileExists(configuration.Get().DataDir + "/" + sha1)
	if err != nil {
		return false
	}
	return exists
}

// RemoveLocalObject deletes the locally stored object. A missing object is not an
// error, which makes repeated cleanup calls idempotent.
func (s *DefaultStore) RemoveLocalObject(sha1 string) error {
	err := os.Remove(configuration.Get().DataDir + "/" + sha1)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// IsLocalObjectInUse returns true if another metadata record still points at the local
// object with the same sha1. This protects deduplicated files whose content is shared
// by several download links.
func (s *DefaultStore) IsLocalObjectInUse(sha1 string) bool {
	for _, file := range database.GetAllMetadata() {
		if file.SHA1 == sha1 && file.IsLocalStorage() {
			return true
		}
	}
	return false
}

// RemoteObjectExists checks the target bucket for the object.
func (s *DefaultStore) RemoteObjectExists(_ context.Context, file models.File) (bool, int64, error) {
	exists, size, err := aws.FileExists(file)
	return exists, size, err
}

// UploadObject copies the reader to the target bucket in fixed-size chunks.
func (s *DefaultStore) UploadObject(ctx context.Context, file models.File, reader io.Reader, bufferSize int) error {
	return aws.UploadStream(ctx, reader, file, int64(bufferSize))
}

// ReadRemoteObject streams the object back for verification.
func (s *DefaultStore) ReadRemoteObject(ctx context.Context, file models.File) (io.ReadCloser, int64, error) {
	return aws.GetObjectStream(ctx, file)
}

// DeleteRemoteObject removes an object that failed verification.
func (s *DefaultStore) DeleteRemoteObject(_ context.Context, file models.File) error {
	_, err := aws.DeleteObject(file)
	return err
}

// SwitchStoragePointer only changes the bucket on the stored record. The record is
// re-read by the caller under the metadata mutex, so all other fields - the public
// link, password and remaining downloads - are preserved byte for byte.
func (s *DefaultStore) SwitchStoragePointer(file models.File, bucket string) error {
	file.AwsBucket = bucket
	database.SaveMetaData(file)
	return nil
}

// TargetBucket returns the configured default bucket.
func (s *DefaultStore) TargetBucket() string {
	return aws.GetDefaultBucketName()
}
