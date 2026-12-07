package api

import (
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/filerequest"
	"github.com/forceu/gokapi/internal/test"
)

const (
	reviewApiRequestId = "reviewapirequest"
	reviewApiFileId    = "reviewapifile"
	reviewApiFile2     = "reviewapifile2"
)

func setupReviewApiTest(t *testing.T) (models.FileRequest, models.ApiKey, models.ApiKey) {
	t.Helper()
	request := models.FileRequest{
		Id:              reviewApiRequestId,
		UserId:          idAdmin,
		Name:            "API review request",
		ApiKey:          "reviewapirequestkey",
		Expiry:          0,
		RequireApproval: true,
		CreationDate:    time.Now().Unix(),
	}
	database.SaveFileRequest(request)

	adminKey := models.ApiKey{
		Id:           "reviewAdminKey1",
		PublicId:     "reviewAdminKey1",
		FriendlyName: "Review admin 1",
		Permissions:  getPermissionAll(),
		UserId:       idAdmin,
	}
	otherAdminKey := models.ApiKey{
		Id:           "reviewAdminKey2",
		PublicId:     "reviewAdminKey2",
		FriendlyName: "Review admin 2",
		Permissions:  getPermissionAll(),
		UserId:       idSuperAdmin,
	}
	database.SaveApiKey(adminKey)
	database.SaveApiKey(otherAdminKey)
	return request, adminKey, otherAdminKey
}

func writeReviewApiFile(t *testing.T, id string, review models.ReviewStatus) models.File {
	t.Helper()
	file := models.File{
		Id:                 id,
		Name:               id,
		SHA1:               "e017693e4a04a59d0b0f400fe98177fe7ee13cf7",
		Size:               "3 B",
		SizeBytes:          3,
		ContentType:        "text/plain",
		UserId:             idAdmin,
		UploadRequestId:    reviewApiRequestId,
		Review:             review,
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		UploadDate:         time.Now().Unix(),
	}
	database.SaveMetaData(file)
	return file
}

func TestURequestSave_StoresApprovalFlag(t *testing.T) {
	setupReviewApiTest(t)
	headers := []test.Header{
		{Name: "name", Value: "Created with approval"},
		{Name: "requireapproval", Value: "true"},
	}
	w, r := getRecorder("/uploadrequest/save", "reviewAdminKey1", headers)
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)

	// The pre-existing request was created directly in the DB; update it through the API
	headers = []test.Header{
		{Name: "id", Value: reviewApiRequestId},
		{Name: "requireapproval", Value: "true"},
	}
	w, r = getRecorder("/uploadrequest/save", "reviewAdminKey1", headers)
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	stored, ok := database.GetFileRequest(reviewApiRequestId)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, stored.RequireApproval, true)
}

func TestURequestApprove_CompetingAdminsAndVisibility(t *testing.T) {
	_, adminKey, otherAdminKey := setupReviewApiTest(t)
	writeReviewApiFile(t, reviewApiFileId, models.ReviewPending)

	// First admin approves with the correct version (pending=1)
	w, r := getRecorder("/uploadrequest/approve", adminKey.Id, []test.Header{
		{Name: "id", Value: reviewApiFileId},
		{Name: "reviewversion", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	stored, ok := database.GetMetaDataById(reviewApiFileId)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, int(stored.Review), int(models.ReviewApproved))

	// Second admin racing the same decision gets a conflict and the state is unchanged
	w, r = getRecorder("/uploadrequest/approve", otherAdminKey.Id, []test.Header{
		{Name: "id", Value: reviewApiFileId},
		{Name: "reviewversion", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 409)
	stored, _ = database.GetMetaDataById(reviewApiFileId)
	test.IsEqualInt(t, int(stored.Review), int(models.ReviewApproved))

	// A stale version on a repeat call is still a conflict, proving idempotency
	w, r = getRecorder("/uploadrequest/approve", adminKey.Id, []test.Header{
		{Name: "id", Value: reviewApiFileId},
		{Name: "reviewversion", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 409)

	// Invalid input handling
	w, r = getRecorder("/uploadrequest/approve", adminKey.Id, []test.Header{
		{Name: "id", Value: "doesnotexist"},
		{Name: "reviewversion", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 404)

	// Visibility: while pending, non-owner downloads are refused; after approval they are allowed
	writeReviewApiFile(t, reviewApiFile2, models.ReviewPending)
	nonOwnerKey := models.ApiKey{
		Id:           "reviewNonOwnerKey",
		PublicId:     "reviewNonOwnerKey",
		FriendlyName: "Non-owner downloader",
		Permissions:  models.ApiPermDownload,
		UserId:       idUser,
	}
	database.SaveApiKey(nonOwnerKey)
	w, r = getRecorder("/files/download/"+reviewApiFile2, nonOwnerKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 403)

	// The owner can still preview the pending file
	w, r = getRecorder("/files/download/"+reviewApiFile2, adminKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)

	w, r = getRecorder("/uploadrequest/approve", adminKey.Id, []test.Header{
		{Name: "id", Value: reviewApiFile2},
		{Name: "reviewversion", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)

	// After approval the non-owner can download the file as well
	w, r = getRecorder("/files/download/"+reviewApiFile2, nonOwnerKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)

	// File that is not part of a moderated request cannot be reviewed
	plainFile := models.File{
		Id:                 "reviewplainfile",
		Name:               "plain",
		SHA1:               "e017693e4a04a59d0b0f400fe98177fe7ee13cf7",
		UserId:             idAdmin,
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(plainFile)
	w, r = getRecorder("/uploadrequest/approve", adminKey.Id, []test.Header{
		{Name: "id", Value: plainFile.Id},
		{Name: "reviewversion", Value: "0"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 400)
}

func TestURequestReject_DeletesOnceAndCleansObject(t *testing.T) {
	_, adminKey, otherAdminKey := setupReviewApiTest(t)
	writeReviewApiFile(t, reviewApiFileId, models.ReviewPending)

	// First admin rejects: 200 and the file is deleted exactly once
	w, r := getRecorder("/uploadrequest/reject", adminKey.Id, []test.Header{
		{Name: "id", Value: reviewApiFileId},
		{Name: "reviewversion", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	test.ResponseBodyIs(t, w, `{"result":"OK"}`)

	test.CompletesWithinTime(t, func() {
		for {
			if _, exists := database.GetMetaDataById(reviewApiFileId); !exists {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}, 5*time.Second)

	// Competing admin's late reject cannot find the file and cannot double-delete
	w, r = getRecorder("/uploadrequest/reject", otherAdminKey.Id, []test.Header{
		{Name: "id", Value: reviewApiFileId},
		{Name: "reviewversion", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 404)

	// Version mismatch on an existing file returns conflict, no deletion
	writeReviewApiFile(t, reviewApiFile2, models.ReviewPending)
	w, r = getRecorder("/uploadrequest/reject", adminKey.Id, []test.Header{
		{Name: "id", Value: reviewApiFile2},
		{Name: "reviewversion", Value: "2"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 409)
	_, ok := database.GetMetaDataById(reviewApiFile2)
	test.IsEqualBool(t, ok, true)
}

func TestExpiredRequest_PendingFilesCleanedAndHidden(t *testing.T) {
	request, adminKey, _ := setupReviewApiTest(t)
	writeReviewApiFile(t, reviewApiFileId, models.ReviewPending)
	writeReviewApiFile(t, reviewApiFile2, models.ReviewApproved)

	// Expire the request and run the periodic cleanup hook
	request.Expiry = time.Now().Unix() - 60
	database.SaveFileRequest(request)
	filerequest.CleanExpiredPendingFiles()

	test.CompletesWithinTime(t, func() {
		for {
			if _, exists := database.GetMetaDataById(reviewApiFileId); !exists {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}, 5*time.Second)

	// Approved files survive the expiry of their request
	_, approvedStillThere := database.GetMetaDataById(reviewApiFile2)
	test.IsEqualBool(t, approvedStillThere, true)

	// The pending file was not downloadable while it existed; now it is gone
	w, r := getRecorder("/files/download/"+reviewApiFileId, adminKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 404)
}
