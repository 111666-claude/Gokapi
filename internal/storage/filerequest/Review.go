package filerequest

import (
	"errors"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage"
	"github.com/forceu/gokapi/internal/webserver/api/mutex/apimutex"
)

// ErrorFileNotReviewable is returned when a file does not belong to a moderated file request
var ErrorFileNotReviewable = errors.New("file is not part of a file request that requires review")

// ErrorReviewVersionMismatch is returned when the supplied review version does not match the stored one.
// This indicates that another review operation has already changed the file.
var ErrorReviewVersionMismatch = errors.New("review version mismatch, the file has already been reviewed")

// ApproveFile marks a pending file as approved.
// The call is idempotent under the version condition: the file is only changed if its current
// review state is still ReviewPending and equal to expectedVersion. If another operation already
// changed the state, ErrorReviewVersionMismatch is returned and no modification is performed.
func ApproveFile(fileId string, expectedVersion models.ReviewStatus) (models.File, error) {
	apimutex.Lock(apimutex.TypeMetaData, fileId)
	defer apimutex.Unlock(apimutex.TypeMetaData, fileId)

	file, ok := database.GetMetaDataById(fileId)
	if !ok {
		return models.File{}, storage.ErrorFileNotFound
	}
	if !file.IsReviewable() {
		return models.File{}, ErrorFileNotReviewable
	}
	if file.Review != expectedVersion {
		return file, ErrorReviewVersionMismatch
	}
	file.Review = models.ReviewApproved
	database.SaveMetaData(file)
	return file, nil
}

// RejectFile marks a pending file as rejected and removes the stored object.
// As with ApproveFile, the operation only succeeds while the stored state equals the supplied
// expectedVersion. A repeated rejection therefore never deletes a second time.
func RejectFile(fileId string, expectedVersion models.ReviewStatus) (models.File, error) {
	apimutex.Lock(apimutex.TypeMetaData, fileId)
	defer apimutex.Unlock(apimutex.TypeMetaData, fileId)

	file, ok := database.GetMetaDataById(fileId)
	if !ok {
		return models.File{}, storage.ErrorFileNotFound
	}
	if !file.IsReviewable() {
		return models.File{}, ErrorFileNotReviewable
	}
	if file.Review != expectedVersion {
		return file, ErrorReviewVersionMismatch
	}
	file.Review = models.ReviewRejected
	database.SaveMetaData(file)
	storage.DeleteFile(file.Id, true)
	return file, nil
}
