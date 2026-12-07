package filerequest

import (
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage"
)

// New creates a new file request object. It is not stored yet,
// and an API key has to be generated manually
func New(user models.User) models.FileRequest {
	return models.FileRequest{
		Id:           helper.GenerateRandomString(configuration.GetEnvironment().LengthId),
		UserId:       user.Id,
		CreationDate: time.Now().Unix(),
		Name:         "Unnamed file request",
	}
}

// Get returns a file request object by its ID and populates it
func Get(id string) (models.FileRequest, bool) {
	result, ok := database.GetFileRequest(id)
	if !ok {
		return models.FileRequest{}, false
	}
	result.Populate(database.GetAllMetadata(), configuration.Get().MaxFileSizeMB)
	return result, true
}

// GetAll returns a list of all file requests and populates them
func GetAll() []models.FileRequest {
	result := database.GetAllFileRequests()
	if len(result) == 0 {
		return result
	}
	allFiles := database.GetAllMetadata()
	maxServerSize := configuration.Get().MaxFileSizeMB
	for i, request := range result {
		request.Populate(allFiles, maxServerSize)
		result[i] = request
	}
	return result
}

// Delete all files associated with a file request and the request itself.
// This includes files that have not been published yet, so that revoking a
// request never leaves partial submissions behind
func Delete(request models.FileRequest) {
	lockRequest(request.Id)
	defer unlockRequest(request.Id)
	files := GetAllFiles(request)
	storage.DeleteFiles(files, true)
	database.DeleteFileRequest(request)
	database.DeleteApiKey(request.ApiKey)
}

// GetAllFiles returns a list of all files associated with a file request,
// including files that are still pending publication
func GetAllFiles(request models.FileRequest) []models.File {
	var result []models.File
	files := database.GetAllMetadata()
	for _, file := range files {
		if file.UploadRequestId == request.Id {
			result = append(result, file)
		}
	}
	return result
}

// GetPendingFiles returns all files of a file request that have been uploaded,
// but not published yet. This is only relevant for requests with RequiresConfirm
func GetPendingFiles(request models.FileRequest) []models.File {
	result := make([]models.File, 0)
	for _, file := range database.GetAllMetadata() {
		if file.UploadRequestId == request.Id && file.IsPendingPublish() {
			result = append(result, file)
		}
	}
	return result
}

// ErrNoPendingFiles is returned if a submission is confirmed, but no files are awaiting publication
var ErrNoPendingFiles = errors.New("no files are waiting to be published")

// ErrRequestNotFound is returned if the file request does not exist anymore, e.g. after it was revoked
var ErrRequestNotFound = errors.New("file request does not exist anymore")

// Publish atomically publishes all pending files of a file request that requires
// a complete submission. Either all pending files become visible to the request
// owner or none do.
//
// If any pending file fails validation, no file is published and the invalid
// files are removed, so that a partial submission can never become downloadable.
// Confirming concurrently is safe: only a single confirmation can succeed, any
// other confirmation returns ErrNoPendingFiles. If the request was revoked,
// ErrRequestNotFound is returned and nothing is published.
func Publish(request models.FileRequest) ([]models.File, error) {
	lockRequest(request.Id)
	defer unlockRequest(request.Id)

	// Re-read the request while holding the lock, as it might have been
	// revoked or modified after the caller has retrieved it
	storedRequest, ok := database.GetFileRequest(request.Id)
	if !ok {
		return nil, ErrRequestNotFound
	}
	if !storedRequest.IsUnlimitedTime() && storedRequest.Expiry < time.Now().Unix() {
		return nil, errors.New("file request has expired")
	}

	pendingFiles := GetPendingFiles(storedRequest)
	if len(pendingFiles) == 0 {
		return nil, ErrNoPendingFiles
	}

	invalidFiles := make([]models.File, 0)
	for _, file := range pendingFiles {
		if !isValidPendingFile(file) {
			invalidFiles = append(invalidFiles, file)
		}
	}
	if len(invalidFiles) > 0 {
		// Remove the invalid temporary objects, the remaining files stay
		// unpublished, so the uploader can replace the invalid files and
		// confirm again. Nothing becomes partially downloadable.
		storage.DeleteFiles(invalidFiles, true)
		return nil, fmt.Errorf("%d file(s) failed validation and were discarded", len(invalidFiles))
	}

	for i := range pendingFiles {
		pendingFiles[i].PendingPublish = false
		pendingFiles[i].UnlimitedTime = true
		pendingFiles[i].ExpireAt = 0
		database.SaveMetaData(pendingFiles[i])
	}
	return pendingFiles, nil
}

// isValidPendingFile checks that a temporary file of a complete submission is
// intact and can be published
func isValidPendingFile(file models.File) bool {
	if file.IsPendingForDeletion() {
		return false
	}
	if storage.IsExpiredFile(file, time.Now().Unix()) {
		return false
	}
	return storage.FileExists(file, configuration.Get().DataDir)
}

const numLockStripes = 64

var requestLocks [numLockStripes]sync.Mutex

func getRequestLock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &requestLocks[h.Sum32()%numLockStripes]
}

func lockRequest(id string) {
	getRequestLock(id).Lock()
}

func unlockRequest(id string) {
	getRequestLock(id).Unlock()
}
