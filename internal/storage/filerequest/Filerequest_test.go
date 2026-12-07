package filerequest

import (
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage"
	"github.com/forceu/gokapi/internal/test"
	"github.com/forceu/gokapi/internal/test/testconfiguration"
)

func TestMain(m *testing.M) {
	testconfiguration.Create(true)
	configuration.Load()
	configuration.ConnectDatabase()
	exitVal := m.Run()
	testconfiguration.Delete()
	os.Exit(exitVal)
}

func createTestRequest(t *testing.T, id string, requiresConfirm bool, maxFiles int) models.FileRequest {
	t.Helper()
	request := models.FileRequest{
		Id:              id,
		UserId:          5,
		MaxFiles:        maxFiles,
		CreationDate:    time.Now().Unix(),
		Name:            "Test Request " + id,
		RequiresConfirm: requiresConfirm,
	}
	database.SaveFileRequest(request)
	return request
}

// addPendingFile stores a temporary file for a complete submission, simulating
// a finished upload that has not been confirmed yet
func addPendingFile(t *testing.T, requestId, id, sha string, expireAt int64) models.File {
	t.Helper()
	content := []byte("content-of-" + id)
	err := os.WriteFile(configuration.Get().DataDir+"/"+sha, content, 0o600)
	test.IsNil(t, err)
	file := models.File{
		Id:                 id,
		Name:               id + ".txt",
		SHA1:               sha,
		Size:               "10 B",
		SizeBytes:          int64(len(content)),
		UploadRequestId:    requestId,
		UploadDate:         time.Now().Unix(),
		UnlimitedDownloads: true,
		PendingPublish:     true,
		ExpireAt:           expireAt,
	}
	database.SaveMetaData(file)
	return file
}

// TestCompleteSubmission verifies the complete submission mode with three files:
// While the second file is invalid, confirming fails and nothing becomes visible.
// After fixing it, two concurrent confirmations result in exactly one atomic
// publication of all three files.
func TestCompleteSubmission(t *testing.T) {
	request := createTestRequest(t, "confirmTestRequest1", true, 3)
	sha1 := "confirmsha00000000000000000000000000001"
	sha2 := "confirmsha00000000000000000000000000002"
	sha3 := "confirmsha00000000000000000000000000003"
	expireFuture := time.Now().Add(time.Hour).Unix()

	addPendingFile(t, request.Id, "confirmFile1", sha1, expireFuture)
	addPendingFile(t, request.Id, "confirmFile2", sha2, expireFuture)
	addPendingFile(t, request.Id, "confirmFile3", sha3, expireFuture)

	// The visible set must be empty before confirmation, pending files count towards the limit
	visible, ok := Get(request.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, visible.RequiresConfirm, true)
	test.IsEqualInt(t, visible.UploadedFiles, 0)
	test.IsEqualInt(t, visible.PendingUploads, 3)
	test.IsEqualInt(t, visible.FilesRemaining(), 0)

	// Pending files must not be downloadable
	_, ok = storage.GetFile("confirmFile1")
	test.IsEqualBool(t, ok, false)

	// The pending list (manifest for the uploader) contains all three files
	test.IsEqualInt(t, len(GetPendingFiles(request)), 3)

	// The second file does not match anymore, its data is missing
	err := os.Remove(configuration.Get().DataDir + "/" + sha2)
	test.IsNil(t, err)

	// Confirmation must fail and must not publish any file
	_, err = Publish(request)
	test.IsNotNil(t, err)
	visible, _ = Get(request.Id)
	test.IsEqualInt(t, visible.UploadedFiles, 0)
	_, ok = storage.GetFile("confirmFile1")
	test.IsEqualBool(t, ok, false)
	_, ok = storage.GetFile("confirmFile3")
	test.IsEqualBool(t, ok, false)

	// The invalid file has been discarded, the valid files remain pending
	storage.CleanUp(false)
	pending := GetPendingFiles(request)
	test.IsEqualInt(t, len(pending), 2)

	// The uploader replaces the invalid file
	addPendingFile(t, request.Id, "confirmFile2", sha2, expireFuture)

	// Two concurrent confirmations: exactly one may succeed
	var wg sync.WaitGroup
	results := make([]error, 2)
	published := make([][]models.File, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			files, err := Publish(request)
			published[index] = files
			results[index] = err
		}(i)
	}
	wg.Wait()

	successCount := 0
	for i := 0; i < 2; i++ {
		if results[i] == nil {
			successCount++
			test.IsEqualInt(t, len(published[i]), 3)
		} else {
			test.IsEqualBool(t, errors.Is(results[i], ErrNoPendingFiles), true)
		}
	}
	test.IsEqualInt(t, successCount, 1)

	// The visible set now contains exactly the three published files
	visible, _ = Get(request.Id)
	test.IsEqualInt(t, visible.UploadedFiles, 3)
	test.IsEqualInt(t, visible.PendingUploads, 0)
	test.IsEqualInt(t, len(visible.FileIdList), 3)
	for _, fileId := range []string{"confirmFile1", "confirmFile2", "confirmFile3"} {
		publishedFile, ok := storage.GetFile(fileId)
		test.IsEqualBool(t, ok, true)
		test.IsEqualBool(t, publishedFile.IsPendingPublish(), false)
		test.IsEqualBool(t, publishedFile.UnlimitedTime, true)
	}

	// A further confirmation fails, as nothing is pending anymore
	_, err = Publish(request)
	test.IsEqualBool(t, errors.Is(err, ErrNoPendingFiles), true)
}

// TestPublishRevokedRequest verifies that revoking a request removes all pending
// files and that a confirmation afterwards does not publish anything
func TestPublishRevokedRequest(t *testing.T) {
	request := createTestRequest(t, "confirmTestRequest2", true, 0)
	expireFuture := time.Now().Add(time.Hour).Unix()
	addPendingFile(t, request.Id, "confirmFileRevoked1", "confirmsha00000000000000000000000000011", expireFuture)
	addPendingFile(t, request.Id, "confirmFileRevoked2", "confirmsha00000000000000000000000000012", expireFuture)

	Delete(request)
	storage.CleanUp(false)

	_, ok := database.GetFileRequest(request.Id)
	test.IsEqualBool(t, ok, false)
	_, ok = database.GetMetaDataById("confirmFileRevoked1")
	test.IsEqualBool(t, ok, false)
	_, ok = database.GetMetaDataById("confirmFileRevoked2")
	test.IsEqualBool(t, ok, false)
	test.FileDoesNotExist(t, configuration.Get().DataDir+"/confirmsha00000000000000000000000000011")
	test.FileDoesNotExist(t, configuration.Get().DataDir+"/confirmsha00000000000000000000000000012")

	_, err := Publish(request)
	test.IsEqualBool(t, errors.Is(err, ErrRequestNotFound), true)
}

// TestPendingFilesExpire verifies that unconfirmed temporary files are cleaned
// up after their expiry
func TestPendingFilesExpire(t *testing.T) {
	request := createTestRequest(t, "confirmTestRequest3", true, 0)
	expirePast := time.Now().Add(-time.Hour).Unix()
	addPendingFile(t, request.Id, "confirmFileExpired", "confirmsha00000000000000000000000000021", expirePast)

	storage.CleanUp(false)

	_, ok := database.GetMetaDataById("confirmFileExpired")
	test.IsEqualBool(t, ok, false)
	test.FileDoesNotExist(t, configuration.Get().DataDir+"/confirmsha00000000000000000000000000021")
	test.IsEqualInt(t, len(GetPendingFiles(request)), 0)

	_, err := Publish(request)
	test.IsEqualBool(t, errors.Is(err, ErrNoPendingFiles), true)
}

// TestNonConfirmModeUnchanged verifies that requests without the complete
// submission mode publish each file immediately, as before
func TestNonConfirmModeUnchanged(t *testing.T) {
	request := createTestRequest(t, "confirmTestRequest4", false, 0)
	file := models.File{
		Id:                 "confirmFileDirect",
		Name:               "confirmFileDirect.txt",
		SHA1:               "confirmsha00000000000000000000000000031",
		SizeBytes:          10,
		UploadRequestId:    request.Id,
		UploadDate:         time.Now().Unix(),
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)

	visible, ok := Get(request.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, visible.RequiresConfirm, false)
	test.IsEqualInt(t, visible.UploadedFiles, 1)
	test.IsEqualInt(t, visible.PendingUploads, 0)

	// Publishing is only possible for requests with required confirmation,
	// nothing is pending, so it must fail
	_, err := Publish(request)
	test.IsEqualBool(t, errors.Is(err, ErrNoPendingFiles), true)
}
