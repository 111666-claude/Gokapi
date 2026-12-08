package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// migrationStatusResponse mirrors the JSON produced by outputMigrationStatusJson.
type migrationStatusResponse struct {
	Result       string `json:"Result"`
	FileId       string `json:"FileId"`
	State        string `json:"State"`
	Attempt      int    `json:"Attempt"`
	MaxAttempts  int    `json:"MaxAttempts"`
	BytesCopied  int64  `json:"BytesCopied"`
	TotalBytes   int64  `json:"TotalBytes"`
	ErrorMessage string `json:"ErrorMessage"`
}

func callMigrateEndpoint(t *testing.T, url, apiKey, fileId string) (int, migrationStatusResponse) {
	t.Helper()
	w, r := getRecorder(url, apiKey, []test.Header{{}, {Name: "id", Value: fileId}})
	Process(w, r)
	response := migrationStatusResponse{}
	if w.Code == http.StatusOK {
		test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &response))
	}
	return w.Code, response
}

// TestMigrateFileValidation covers request validation that works without object
// storage: unknown files, the admin gate and unavailable cloud storage.
func TestMigrateFileValidation(t *testing.T) {
	const startUrl = "/files/migrate"
	const cancelUrl = "/files/migrate/cancel"
	const statusUrl = "/files/migrate/status"

	// An API key with the required permission, but owned by the non-admin test user.
	userKey := testAuthorisation(t, startUrl, models.ApiPermEdit)

	// Create a file owned by the non-admin user themselves. It exists and is owned by
	// the caller, but the AdminOnly gate rejects the request before the handler runs.
	ownFile := models.File{
		Id:                 "migration-api-user-file",
		Name:               "migration-api-user-file",
		SHA1:               "migration-api-user-sha1",
		ExpireAt:           2147483646,
		DownloadsRemaining: 1,
		UserId:             idUser,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(ownFile)
	defer database.DeleteMetaData(ownFile.Id)
	code, _ := callMigrateEndpoint(t, startUrl, userKey.Id, ownFile.Id)
	test.IsEqualInt(t, code, http.StatusUnauthorized)

	// An admin key reaches the handler and gets the not-found result for an unknown id.
	adminKey := generateNewKey(true, idAdmin, "", "")
	code, _ = callMigrateEndpoint(t, startUrl, adminKey.Id, "no-such-file")
	test.IsEqualInt(t, code, http.StatusNotFound)

	// Create a file owned by the super admin.
	file := models.File{
		Id:                 "migration-api-file",
		Name:               "migration-api-file",
		SHA1:               "migration-api-sha1",
		ExpireAt:           2147483646,
		DownloadsRemaining: 1,
		UserId:             idSuperAdmin,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)
	defer database.DeleteMetaData(file.Id)

	// An admin key passes the admin and ownership gates, but object storage is not
	// configured in this test run, so the request is a clean 400 rather than a crash.
	code, response := callMigrateEndpoint(t, startUrl, adminKey.Id, file.Id)
	test.IsEqualInt(t, code, http.StatusBadRequest)
	test.IsEqualString(t, response.Result, "")

	// Status of a never-started migration is still available to admins.
	w, r := getRecorder(statusUrl, adminKey.Id, []test.Header{{}, {Name: "id", Value: file.Id}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &response))
	test.IsEqualString(t, response.State, "idle")
	test.IsEqualString(t, response.FileId, file.Id)

	// Cancelling without an active migration reports 404.
	w, r = getRecorder(cancelUrl, adminKey.Id, []test.Header{{}, {Name: "id", Value: file.Id}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusNotFound)

	// A VIEW-only key cannot start a migration, but can read the status.
	viewKey := generateNewKey(false, idAdmin, "", "")
	viewKey.GrantPermission(models.ApiPermView)
	database.SaveApiKey(viewKey)
	code, _ = callMigrateEndpoint(t, startUrl, viewKey.Id, file.Id)
	test.IsEqualInt(t, code, http.StatusUnauthorized)
	code, response = callMigrateEndpoint(t, statusUrl, viewKey.Id, file.Id)
	test.IsEqualInt(t, code, http.StatusOK)
	test.IsEqualString(t, response.State, "idle")
}

// TestMigrateFilePendingDeletion verifies that a file scheduled for deletion cannot be
// migrated.
func TestMigrateFilePendingDeletion(t *testing.T) {
	file := models.File{
		Id:                 "migration-pending-file",
		Name:               "migration-pending-file",
		SHA1:               "migration-pending-sha1",
		ExpireAt:           2147483646,
		DownloadsRemaining: 1,
		UserId:             idAdmin,
		PendingDeletion:    2147483646,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)
	defer database.DeleteMetaData(file.Id)

	adminKey := generateNewKey(true, idAdmin, "", "")
	code, _ := callMigrateEndpoint(t, "/files/migrate", adminKey.Id, file.Id)
	test.IsEqualInt(t, code, http.StatusBadRequest)
}
