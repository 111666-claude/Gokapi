package filerequest

import (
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

const (
	testOwnerId       = 5
	testOtherUserId   = 7
	testRequestId     = "reviewrequest"
	testPendingFileId = "reviewpendingfile"
	testApprovedFile  = "reviewapprovedfile"
	testNonReviewFile = "reviewnonfile"
)

func TestMain(m *testing.M) {
	testconfiguration.Create(true)
	configuration.Load()
	configuration.ConnectDatabase()
	storage.AfterCleanUpHook = CleanExpiredPendingFiles
	exitVal := m.Run()
	testconfiguration.Delete()
	os.Exit(exitVal)
}

func createReviewRequest(t *testing.T, expiry int64) models.FileRequest {
	t.Helper()
	request := models.FileRequest{
		Id:              testRequestId,
		UserId:          testOwnerId,
		Name:            "Review test request",
		ApiKey:          "reviewrequestkey",
		Expiry:          expiry,
		RequireApproval: true,
		CreationDate:    time.Now().Unix(),
	}
	database.SaveFileRequest(request)
	return request
}

func writeFile(t *testing.T, id string, review models.ReviewStatus) models.File {
	t.Helper()
	// Reuse an existing content object from the test configuration
	file := models.File{
		Id:                 id,
		Name:               id,
		SHA1:               "e017693e4a04a59d0b0f400fe98177fe7ee13cf7",
		Size:               "3 B",
		SizeBytes:          3,
		ContentType:        "text/plain",
		UserId:             testOwnerId,
		UploadRequestId:    testRequestId,
		Review:             review,
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		UploadDate:         time.Now().Unix(),
	}
	database.SaveMetaData(file)
	return file
}

// writeUniqueFile writes a file with its own storage object, so a rejection removes
// the object from disk as well as the metadata.
func writeUniqueFile(t *testing.T, id string, review models.ReviewStatus) models.File {
	t.Helper()
	sha1 := "reviewunique-" + id
	dataPath := configuration.Get().DataDir + "/" + sha1
	test.IsNil(t, os.WriteFile(dataPath, []byte("unique-content-"+id), 0600))
	file := models.File{
		Id:                 id,
		Name:               id,
		SHA1:               sha1,
		Size:               "20 B",
		SizeBytes:          20,
		ContentType:        "text/plain",
		UserId:             testOwnerId,
		UploadRequestId:    testRequestId,
		Review:             review,
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		UploadDate:         time.Now().Unix(),
	}
	database.SaveMetaData(file)
	return file
}

func TestApproveFile_VersionConditionAndIdempotency(t *testing.T) {
	createReviewRequest(t, 0)
	writeFile(t, testPendingFileId, models.ReviewPending)

	// A stale version must be rejected without changing the state
	_, err := ApproveFile(testPendingFileId, models.ReviewApproved)
	test.IsNotNil(t, err)
	test.IsEqualBool(t, err == ErrorReviewVersionMismatch, true)
	stored, ok := database.GetMetaDataById(testPendingFileId)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, int(stored.Review), int(models.ReviewPending))

	// First approval with the current version succeeds
	approved, err := ApproveFile(testPendingFileId, models.ReviewPending)
	test.IsNil(t, err)
	test.IsEqualInt(t, int(approved.Review), int(models.ReviewApproved))
	stored, ok = database.GetMetaDataById(testPendingFileId)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, int(stored.Review), int(models.ReviewApproved))

	// Repeating the approval must be a no-op due to the version condition
	_, err = ApproveFile(testPendingFileId, models.ReviewPending)
	test.IsNotNil(t, err)
	test.IsEqualBool(t, err == ErrorReviewVersionMismatch, true)
	stored, _ = database.GetMetaDataById(testPendingFileId)
	test.IsEqualInt(t, int(stored.Review), int(models.ReviewApproved))

	// Non-reviewable files cannot be approved
	writeFile(t, testNonReviewFile, models.ReviewNone)
	_, err = ApproveFile(testNonReviewFile, models.ReviewNone)
	test.IsNotNil(t, err)
	test.IsEqualBool(t, err == ErrorFileNotReviewable, true)

	_, err = ApproveFile("doesnotexist", models.ReviewPending)
	test.IsNotNil(t, err)
}

func TestRejectFile_DeletesOnceAndIsIdempotent(t *testing.T) {
	createReviewRequest(t, 0)
	pending := writeUniqueFile(t, testPendingFileId, models.ReviewPending)
	dataPath := configuration.Get().DataDir + "/" + pending.SHA1

	// Rejecting with a stale version must not delete anything
	_, err := RejectFile(testPendingFileId, models.ReviewApproved)
	test.IsNotNil(t, err)
	_, ok := database.GetMetaDataById(testPendingFileId)
	test.IsEqualBool(t, ok, true)

	// Actual rejection
	rejected, err := RejectFile(testPendingFileId, models.ReviewPending)
	test.IsNil(t, err)
	test.IsEqualInt(t, int(rejected.Review), int(models.ReviewRejected))

	// CleanUp runs asynchronously; wait for metadata and storage object to disappear
	test.CompletesWithinTime(t, func() {
		for {
			if _, exists := database.GetMetaDataById(testPendingFileId); !exists {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}, 5*time.Second)
	test.FileDoesNotExist(t, dataPath)

	// A repeated rejection must fail on the version condition instead of deleting again
	_, err = RejectFile(testPendingFileId, models.ReviewPending)
	test.IsNotNil(t, err)
}

func TestCompetingReviews_OnlyOneWins(t *testing.T) {
	createReviewRequest(t, 0)
	writeFile(t, testApprovedFile, models.ReviewPending)

	firstApproved := make(chan struct{})
	go func() {
		_, err := ApproveFile(testApprovedFile, models.ReviewPending)
		if err == nil {
			close(firstApproved)
		}
	}()
	<-firstApproved

	// The competing rejection now sees a changed version and must not delete
	_, err := RejectFile(testApprovedFile, models.ReviewPending)
	test.IsNotNil(t, err)
	test.IsEqualBool(t, err == ErrorReviewVersionMismatch, true)
	stored, ok := database.GetMetaDataById(testApprovedFile)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, int(stored.Review), int(models.ReviewApproved))
}

// TestCompetingApprovals_Parallel fires many competing approvals and rejections at the same
// time and asserts that exactly one decision is applied, exactly once.
func TestCompetingApprovals_Parallel(t *testing.T) {
	createReviewRequest(t, 0)
	writeUniqueFile(t, testPendingFileId, models.ReviewPending)

	const goroutines = 20
	var wg sync.WaitGroup
	results := make(chan error, goroutines)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		i := i
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_, err := ApproveFile(testPendingFileId, models.ReviewPending)
				results <- err
			} else {
				_, err := RejectFile(testPendingFileId, models.ReviewPending)
				results <- err
			}
		}()
	}
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		// A losing goroutine either loses the version race or finds the file already cleaned
		// up after the single rejection won. Both are valid non-success outcomes.
		if err != ErrorReviewVersionMismatch && err != storage.ErrorFileNotFound {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	test.IsEqualInt(t, successes, 1)

	stored, exists := database.GetMetaDataById(testPendingFileId)
	if !exists || stored.Review == models.ReviewRejected {
		// The single winning operation was a rejection: metadata is either already gone or
		// marked for the asynchronous cleanup, and the object is removed exactly once.
		test.CompletesWithinTime(t, func() {
			for {
				if _, stillThere := database.GetMetaDataById(testPendingFileId); !stillThere {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}, 5*time.Second)
		test.FileDoesNotExist(t, configuration.Get().DataDir+"/reviewunique-"+testPendingFileId)
		return
	}
	test.IsEqualInt(t, int(stored.Review), int(models.ReviewApproved))
}

func TestVisibility_PendingBlockedForPublicAllowedForOwner(t *testing.T) {
	createReviewRequest(t, 0)
	pending := writeFile(t, testPendingFileId, models.ReviewPending)
	approved := writeFile(t, testApprovedFile, models.ReviewApproved)

	owner := models.User{Id: testOwnerId}
	otherAdmin := models.User{Id: 999, Permissions: models.UserPermissionAll}
	otherUser := models.User{Id: 1000}

	// Owner can always preview a pending file
	test.IsEqualBool(t, storage.IsDownloadBlockedByReview(pending, owner), false)
	// At the storage layer, even an admin is blocked unless they own the file;
	// the web layer grants admins preview access separately
	test.IsEqualBool(t, storage.IsDownloadBlockedByReview(pending, otherAdmin), true)
	// A regular user is blocked from the pending file
	test.IsEqualBool(t, storage.IsDownloadBlockedByReview(pending, otherUser), true)
	// An approved file is never blocked
	test.IsEqualBool(t, storage.IsDownloadBlockedByReview(approved, otherUser), false)
}

func TestCleanExpiredPendingFiles(t *testing.T) {
	// Expired request: pending file must be removed, approved file must survive
	expiredRequest := createReviewRequest(t, time.Now().Unix()-100)
	pending := writeUniqueFile(t, testPendingFileId, models.ReviewPending)
	approved := writeUniqueFile(t, testApprovedFile, models.ReviewApproved)
	_ = expiredRequest

	CleanExpiredPendingFiles()

	test.CompletesWithinTime(t, func() {
		for {
			if _, exists := database.GetMetaDataById(pending.Id); !exists {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}, 5*time.Second)
	test.FileDoesNotExist(t, configuration.Get().DataDir+"/"+pending.SHA1)
	_, stillThere := database.GetMetaDataById(approved.Id)
	test.IsEqualBool(t, stillThere, true)
}

func TestCleanupPendingFiles_OnRevokedRequest(t *testing.T) {
	request := createReviewRequest(t, 0)
	pending := writeUniqueFile(t, testPendingFileId, models.ReviewPending)

	CleanupPendingFiles(request)
	test.CompletesWithinTime(t, func() {
		for {
			if _, exists := database.GetMetaDataById(pending.Id); !exists {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}, 5*time.Second)
	test.FileDoesNotExist(t, configuration.Get().DataDir+"/"+pending.SHA1)
}

func TestPopulate_CountsPendingFiles(t *testing.T) {
	createReviewRequest(t, 0)
	files := map[string]models.File{
		"p1": {Id: "p1", UploadRequestId: testRequestId, Review: models.ReviewPending, SizeBytes: 10, UploadDate: 1},
		"p2": {Id: "p2", UploadRequestId: testRequestId, Review: models.ReviewPending, SizeBytes: 20, UploadDate: 2},
		"a1": {Id: "a1", UploadRequestId: testRequestId, Review: models.ReviewApproved, SizeBytes: 30, UploadDate: 3},
	}
	request, ok := Get(testRequestId)
	test.IsEqualBool(t, ok, true)
	request.Populate(files, 25)
	test.IsEqualInt(t, request.PendingFiles, 2)
	test.IsEqualInt(t, request.UploadedFiles, 3)
}
