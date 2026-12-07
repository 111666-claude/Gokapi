package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/chunking/chunkreservation"
	"github.com/forceu/gokapi/internal/storage/filerequest"
	"github.com/forceu/gokapi/internal/test"
)

// createLimitedFileRequest creates a file request with the given cumulative
// byte budget (0 = unlimited) and its matching public API key.
func createLimitedFileRequest(t *testing.T, maxTotalSizeBytes int64) (models.FileRequest, models.ApiKey) {
	t.Helper()
	user, ok := database.GetUser(idUser)
	test.IsEqualBool(t, ok, true)
	request := filerequest.New(user)
	request.MaxTotalSizeBytes = maxTotalSizeBytes
	apiKey := generateNewKey(false, user.Id, "Test File Request Key", request.Id)
	request.ApiKey = apiKey.Id
	database.SaveApiKey(apiKey)
	database.SaveFileRequest(request)
	return request, apiKey
}

func reserveChunkForRequest(t *testing.T, request models.FileRequest, apiKey models.ApiKey, fileSize string) (*httptest.ResponseRecorder, *http.Request) {
	t.Helper()
	headers := []test.Header{
		{Name: "apikey", Value: apiKey.Id},
		{Name: "id", Value: request.Id},
	}
	if fileSize != "" {
		headers = append(headers, test.Header{Name: "filesize", Value: fileSize})
	}
	w, r := test.GetRecorder("POST", "/api/uploadrequest/chunk/reserve", nil, headers, nil)
	Process(w, r)
	return w, r
}

func parseReserveUuid(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	result := struct {
		Result string `json:"Result"`
		Uuid   string `json:"Uuid"`
	}{}
	err := json.Unmarshal(w.Body.Bytes(), &result)
	test.IsNil(t, err)
	test.IsEqualString(t, result.Result, "OK")
	if len(result.Uuid) < 10 {
		t.Fatalf("expected valid uuid, got %q", result.Uuid)
	}
	return result.Uuid
}

// TestChunkReserve_TotalSizeLimit exercises the exact scenario from the
// feature request: a 10-byte budget with two concurrent 6-byte uploads.
func TestChunkReserve_TotalSizeLimit(t *testing.T) {
	request, apiKey := createLimitedFileRequest(t, 10)
	defer database.DeleteFileRequest(request)

	// First 6-byte reservation fits within the 10-byte budget.
	w, _ := reserveChunkForRequest(t, request, apiKey, "6")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuid1 := parseReserveUuid(t, w)

	// A second concurrent 6-byte reservation would cross the limit and must be rejected.
	w, _ = reserveChunkForRequest(t, request, apiKey, "6")
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	test.ResponseBodyIs(t, w, `{"Result":"error","ErrorMessage":"The cumulative size limit of this file request does not have enough remaining capacity for the requested file size","ErrorCode":20}`)

	// State check: one reservation of 6 bytes, remaining capacity is 4.
	populated, ok := filerequest.Get(request.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, populated.ReservedUploads, 1)
	test.IsEqualInt64(t, populated.ReservedBytes, 6)
	test.IsEqualInt64(t, populated.BytesRemaining(), 4)

	// Cancelling the first upload releases the reservation and its bytes.
	w2, r2 := test.GetRecorder("POST", "/api/uploadrequest/chunk/unreserve", nil, []test.Header{
		{Name: "apikey", Value: apiKey.Id},
		{Name: "id", Value: request.Id},
		{Name: "uuid", Value: uuid1},
	}, nil)
	Process(w2, r2)
	test.IsEqualInt(t, w2.Code, http.StatusOK)
	test.ResponseBodyIs(t, w2, `{"Result":"OK"}`)

	populated, ok = filerequest.Get(request.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, populated.ReservedUploads, 0)
	test.IsEqualInt64(t, populated.ReservedBytes, 0)
	test.IsEqualInt64(t, populated.BytesRemaining(), 10)
}

// TestChunkReserve_RetryAfterFailure verifies that a failed upload attempt
// releases its reservation so a retry can reserve the capacity again.
func TestChunkReserve_RetryAfterFailure(t *testing.T) {
	request, apiKey := createLimitedFileRequest(t, 10)
	defer database.DeleteFileRequest(request)

	// Reserve the full budget.
	w, _ := reserveChunkForRequest(t, request, apiKey, "10")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuid := parseReserveUuid(t, w)

	// No room for another reservation while the first is active.
	w, _ = reserveChunkForRequest(t, request, apiKey, "1")
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)

	// Upload fails: the client unreserves the uuid, releasing all capacity.
	chunkreservation.SetComplete(request.Id, uuid)

	// A retry can now reserve the full budget again.
	w, _ = reserveChunkForRequest(t, request, apiKey, "10")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuidRetry := parseReserveUuid(t, w)

	populated, ok := filerequest.Get(request.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, populated.ReservedUploads, 1)
	test.IsEqualInt64(t, populated.ReservedBytes, 10)
	test.IsEqualInt64(t, populated.BytesRemaining(), 0)

	chunkreservation.SetComplete(request.Id, uuidRetry)
}

// TestChunkReserve_UnlimitedByDefault verifies that requests without a
// cumulative limit (the default for all pre-existing requests) never reject
// reservations based on byte capacity.
func TestChunkReserve_UnlimitedByDefault(t *testing.T) {
	request, apiKey := createLimitedFileRequest(t, 0)
	defer database.DeleteFileRequest(request)

	for i := 0; i < 3; i++ {
		w, _ := reserveChunkForRequest(t, request, apiKey, "1073741824")
		test.IsEqualInt(t, w.Code, http.StatusOK)
	}
	populated, ok := filerequest.Get(request.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, populated.IsUnlimitedTotalSize(), true)
	test.IsEqualInt(t, populated.ReservedUploads, 3)
}

// TestChunkReserve_NegativeFileSize verifies that a negative declared size
// is rejected without creating a reservation.
func TestChunkReserve_NegativeFileSize(t *testing.T) {
	request, apiKey := createLimitedFileRequest(t, 10)
	defer database.DeleteFileRequest(request)

	w, _ := reserveChunkForRequest(t, request, apiKey, "-1")
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	populated, ok := filerequest.Get(request.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, populated.ReservedUploads, 0)
}

// TestURequestSave_PersistsMaxTotalSize verifies the new header is stored and
// returned, including the edit path.
func TestURequestSave_PersistsMaxTotalSize(t *testing.T) {
	adminKey := models.ApiKey{
		Id:           idApiKeyAdmin,
		PublicId:     idApiKeyAdmin,
		FriendlyName: "Admin",
		Permissions:  models.ApiPermManageFileRequests,
		UserId:       idAdmin,
	}
	database.SaveApiKey(adminKey)

	w, r := test.GetRecorder("POST", "/api/uploadrequest/save", nil, []test.Header{
		{Name: "apikey", Value: adminKey.Id},
		{Name: "name", Value: "Total limit request"},
		{Name: "maxtotalsizebytes", Value: "1048576"},
	}, nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)

	var saved models.FileRequest
	err := json.Unmarshal(w.Body.Bytes(), &saved)
	test.IsNil(t, err)
	test.IsEqualInt64(t, saved.MaxTotalSizeBytes, 1048576)
	defer database.DeleteFileRequest(saved)

	stored, ok := database.GetFileRequest(saved.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt64(t, stored.MaxTotalSizeBytes, 1048576)

	// Editing without the header leaves the value untouched.
	w, r = test.GetRecorder("POST", "/api/uploadrequest/save", nil, []test.Header{
		{Name: "apikey", Value: adminKey.Id},
		{Name: "id", Value: saved.Id},
		{Name: "name", Value: "Renamed request"},
	}, nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	stored, ok = database.GetFileRequest(saved.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt64(t, stored.MaxTotalSizeBytes, 1048576)
	test.IsEqualString(t, stored.Name, "Renamed request")

	// Explicitly setting the header to 0 removes the limit.
	w, r = test.GetRecorder("POST", "/api/uploadrequest/save", nil, []test.Header{
		{Name: "apikey", Value: adminKey.Id},
		{Name: "id", Value: saved.Id},
		{Name: "maxtotalsizebytes", Value: "0"},
	}, nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	stored, ok = database.GetFileRequest(saved.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt64(t, stored.MaxTotalSizeBytes, 0)
}

// writeChunkAndComplete drives the full chunked upload lifecycle for a file
// request: add the chunk and finalise it. Returns the finalised file metadata.
func writeChunkAndComplete(t *testing.T, request models.FileRequest, apiKey models.ApiKey, uuid, fileName string, content []byte) models.FileApiOutput {
	t.Helper()
	// Small test files are single final chunks; allow them by lowering the
	// configured chunk size so the low minimum-chunk-size rule applies.
	previousChunkSize := configuration.Get().ChunkSize
	configuration.Get().ChunkSize = 1
	defer func() { configuration.Get().ChunkSize = previousChunkSize }()

	tmpPath := "test/tmpcapacityupload"
	err := os.WriteFile(tmpPath, content, 0600)
	test.IsNil(t, err)
	defer os.Remove(tmpPath)

	body, formContent := test.FileToMultipartFormBody(t, test.HttpTestConfig{
		UploadFileName:  tmpPath,
		UploadFieldName: "file",
		PostValues: []test.PostBody{
			{Key: "filesize", Value: strconv.Itoa(len(content))},
			{Key: "offset", Value: "0"},
			{Key: "uuid", Value: uuid},
		},
	})
	w, r := test.GetRecorder("POST", "/api/uploadrequest/chunk/add", nil, []test.Header{
		{Name: "apikey", Value: apiKey.Id},
		{Name: "fileRequestId", Value: request.Id},
	}, body)
	r.Header.Add("Content-Type", formContent)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	test.ResponseBodyIs(t, w, `{"result":"OK"}`)

	w, r = test.GetRecorder("POST", "/api/uploadrequest/chunk/complete", nil, []test.Header{
		{Name: "apikey", Value: apiKey.Id},
		{Name: "uuid", Value: uuid},
		{Name: "fileRequestId", Value: request.Id},
		{Name: "filename", Value: fileName},
		{Name: "filesize", Value: strconv.Itoa(len(content))},
		{Name: "contenttype", Value: "application/octet-stream"},
	}, nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)

	result := struct {
		FileInfo models.FileApiOutput `json:"FileInfo"`
	}{}
	err = json.Unmarshal(w.Body.Bytes(), &result)
	test.IsNil(t, err)
	return result.FileInfo
}

// TestChunkUpload_SettlesActualBytes verifies the full lifecycle against a
// 10-byte budget: reservation, upload, finalisation settles the real byte
// count and frees the reservation, after which the remaining budget is usable.
func TestChunkUpload_SettlesActualBytes(t *testing.T) {
	configuration.Get().MaxFileSizeMB = 100
	request, apiKey := createLimitedFileRequest(t, 10)
	defer database.DeleteFileRequest(request)

	// Reserve 6 of 10 bytes.
	w, _ := reserveChunkForRequest(t, request, apiKey, "6")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuid := parseReserveUuid(t, w)

	populated, _ := filerequest.Get(request.Id)
	test.IsEqualInt64(t, populated.ReservedBytes, 6)
	test.IsEqualInt64(t, populated.BytesRemaining(), 4)

	// Upload and finalise a 6-byte file.
	fileInfo := writeChunkAndComplete(t, request, apiKey, uuid, "capacity-a.bin", []byte("abcdef"))
	defer database.DeleteMetaData(fileInfo.Id)

	populated, _ = filerequest.Get(request.Id)
	test.IsEqualInt(t, populated.ReservedUploads, 0)
	test.IsEqualInt64(t, populated.ReservedBytes, 0)
	test.IsEqualInt64(t, populated.TotalFileSize, 6)
	test.IsEqualInt64(t, populated.BytesRemaining(), 4)
	test.IsEqualInt(t, populated.UploadedFiles, 1)

	// Exactly the remaining 4 bytes can be reserved and uploaded.
	w, _ = reserveChunkForRequest(t, request, apiKey, "4")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuid2 := parseReserveUuid(t, w)

	// A 5-byte reservation no longer fits.
	w, _ = reserveChunkForRequest(t, request, apiKey, "5")
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)

	fileInfo2 := writeChunkAndComplete(t, request, apiKey, uuid2, "capacity-b.bin", []byte("ghij"))
	defer database.DeleteMetaData(fileInfo2.Id)

	populated, _ = filerequest.Get(request.Id)
	test.IsEqualInt64(t, populated.TotalFileSize, 10)
	test.IsEqualInt64(t, populated.BytesRemaining(), 0)
	test.IsEqualInt(t, populated.UploadedFiles, 2)

	// Budget exhausted: no further reservation possible.
	w, _ = reserveChunkForRequest(t, request, apiKey, "1")
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
}

// TestChunkComplete_RejectsOverBudgetFinalisation verifies the settlement
// guard: even if a reservation exists, a finalised upload that would cross the
// cumulative limit is rejected and removed, and the reservation is released.
func TestChunkComplete_RejectsOverBudgetFinalisation(t *testing.T) {
	configuration.Get().MaxFileSizeMB = 100
	request, apiKey := createLimitedFileRequest(t, 10)
	defer database.DeleteFileRequest(request)

	// First finalise a 6-byte file.
	w, _ := reserveChunkForRequest(t, request, apiKey, "6")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuid1 := parseReserveUuid(t, w)
	fileInfo1 := writeChunkAndComplete(t, request, apiKey, uuid1, "settle-a.bin", []byte("abcdef"))
	defer database.DeleteMetaData(fileInfo1.Id)

	// Reserve 4 more (fills the budget), then finalise a 5-byte file whose
	// actual size exceeds what was declared.
	w, _ = reserveChunkForRequest(t, request, apiKey, "4")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuid2 := parseReserveUuid(t, w)

	previousChunkSize := configuration.Get().ChunkSize
	configuration.Get().ChunkSize = 1
	defer func() { configuration.Get().ChunkSize = previousChunkSize }()

	tmpPath := "test/tmpcapacityoversize"
	content := []byte("12345")
	err := os.WriteFile(tmpPath, content, 0600)
	test.IsNil(t, err)
	defer os.Remove(tmpPath)
	body, formContent := test.FileToMultipartFormBody(t, test.HttpTestConfig{
		UploadFileName:  tmpPath,
		UploadFieldName: "file",
		PostValues: []test.PostBody{
			{Key: "filesize", Value: "5"},
			{Key: "offset", Value: "0"},
			{Key: "uuid", Value: uuid2},
		},
	})
	w, r := test.GetRecorder("POST", "/api/uploadrequest/chunk/add", nil, []test.Header{
		{Name: "apikey", Value: apiKey.Id},
		{Name: "fileRequestId", Value: request.Id},
	}, body)
	r.Header.Add("Content-Type", formContent)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)

	w, r = test.GetRecorder("POST", "/api/uploadrequest/chunk/complete", nil, []test.Header{
		{Name: "apikey", Value: apiKey.Id},
		{Name: "uuid", Value: uuid2},
		{Name: "fileRequestId", Value: request.Id},
		{Name: "filename", Value: "settle-oversize.bin"},
		{Name: "filesize", Value: "5"},
		{Name: "contenttype", Value: "application/octet-stream"},
	}, nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	test.ResponseBodyIs(t, w, `{"Result":"error","ErrorMessage":"The cumulative size limit of this file request would be exceeded by this upload","ErrorCode":20}`)

	// The rejected file must not count, and its reservation must be released.
	populated, _ := filerequest.Get(request.Id)
	test.IsEqualInt64(t, populated.TotalFileSize, 6)
	test.IsEqualInt(t, populated.UploadedFiles, 1)
	test.IsEqualInt(t, populated.ReservedUploads, 0)
	test.IsEqualInt64(t, populated.BytesRemaining(), 4)

	// Ensure no stray metadata for the rejected file remains.
	for _, file := range database.GetAllMetadata() {
		if file.UploadRequestId == request.Id && file.Name == "settle-oversize.bin" {
			t.Fatal("rejected over-budget file must not be stored as metadata")
		}
	}

	// Capacity is available again for a conforming upload.
	w, _ = reserveChunkForRequest(t, request, apiKey, "4")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uuid3 := parseReserveUuid(t, w)
	chunkreservation.SetComplete(request.Id, uuid3)
}
