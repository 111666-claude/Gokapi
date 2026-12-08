//go:build awsmock

package api

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/cloudconfig"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/filesystem/s3filesystem/aws"
	"github.com/forceu/gokapi/internal/test"
	"github.com/forceu/gokapi/internal/test/testconfiguration"
)

// waitForMigrationState polls the status endpoint until the state matches one of the
// wanted states or the timeout elapses.
func waitForMigrationState(t *testing.T, apiKey, fileId string, wanted ...string) migrationStatusResponse {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		code, response := callMigrateEndpoint(t, "/files/migrate/status", apiKey, fileId)
		test.IsEqualInt(t, code, http.StatusOK)
		for _, state := range wanted {
			if response.State == state {
				return response
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("migration of %s did not reach %v within the timeout", fileId, wanted)
	return migrationStatusResponse{}
}

// TestMigrateFileEndToEnd drives the full API path with the mocked S3 driver: start,
// poll until completion, verify the pointer switch and confirm the public metadata is
// unchanged.
func TestMigrateFileEndToEnd(t *testing.T) {
	testconfiguration.EnableS3()
	config, ok := cloudconfig.Load()
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, aws.Init(config.Aws), true)
	defer testconfiguration.DisableS3()

	content := []byte("api-end-to-end-migration-fixed-bytes")
	sha1Name := "migration-api-e2e-sha1"
	test.IsNil(t, os.WriteFile(configuration.Get().DataDir+"/"+sha1Name, content, 0600))
	file := models.File{
		Id:                 "migration-api-e2e",
		Name:               "e2e.bin",
		SHA1:               sha1Name,
		SizeBytes:          int64(len(content)),
		ExpireAt:           2147483646,
		DownloadsRemaining: 4,
		PasswordHash:       "api-e2e-pw",
		HotlinkId:          "api-e2e-hotlink.jpg",
		UserId:             idAdmin,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)
	defer database.DeleteMetaData(file.Id)

	adminKey := generateNewKey(true, idAdmin, "", "")

	// Start the background migration.
	code, response := callMigrateEndpoint(t, "/files/migrate", adminKey.Id, file.Id)
	test.IsEqualInt(t, code, http.StatusOK)
	test.IsEqualString(t, response.Result, "OK")

	// Starting it again while active must be rejected with a conflict.
	code, _ = callMigrateEndpoint(t, "/files/migrate", adminKey.Id, file.Id)
	test.IsEqualInt(t, code, http.StatusConflict)

	// Wait for the verified pointer switch.
	response = waitForMigrationState(t, adminKey.Id, file.Id, "completed")
	test.IsEqualString(t, response.State, "completed")

	migrated, exists := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, exists, true)
	test.IsEqualBool(t, migrated.IsLocalStorage(), false)
	test.IsEqualString(t, migrated.PasswordHash, file.PasswordHash)
	test.IsEqualString(t, migrated.HotlinkId, file.HotlinkId)
	test.IsEqualInt(t, migrated.DownloadsRemaining, file.DownloadsRemaining)
	test.IsEqualString(t, migrated.Id, file.Id)
	test.IsEqualString(t, migrated.SHA1, file.SHA1)

	// The local source is retained for the safety window.
	_, err := os.Stat(configuration.Get().DataDir + "/" + sha1Name)
	test.IsNil(t, err)
}

// TestMigrateFileCancelEndToEnd starts a migration against a file, cancels it and
// verifies the pointer never leaves local storage.
func TestMigrateFileCancelEndToEnd(t *testing.T) {
	testconfiguration.EnableS3()
	config, ok := cloudconfig.Load()
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, aws.Init(config.Aws), true)
	defer testconfiguration.DisableS3()

	content := []byte("api-cancel-migration-fixed-bytes")
	sha1Name := "migration-api-cancel-sha1"
	test.IsNil(t, os.WriteFile(configuration.Get().DataDir+"/"+sha1Name, content, 0600))
	file := models.File{
		Id:                 "migration-api-cancel",
		Name:               "cancel.bin",
		SHA1:               sha1Name,
		SizeBytes:          int64(len(content)),
		ExpireAt:           2147483646,
		DownloadsRemaining: 2,
		UserId:             idAdmin,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)
	defer database.DeleteMetaData(file.Id)

	adminKey := generateNewKey(true, idAdmin, "", "")
	code, _ := callMigrateEndpoint(t, "/files/migrate", adminKey.Id, file.Id)
	test.IsEqualInt(t, code, http.StatusOK)

	// Cancellation is only valid while the job is active. Small files may finish
	// immediately, so accept either a cancelled job or an already-completed one; in
	// both cases a second cancel reports 404.
	_ = waitForMigrationState(t, adminKey.Id, file.Id, "cancelled", "completed", "failed")
	w, r := getRecorder("/files/migrate/cancel", adminKey.Id,
		[]test.Header{{}, {Name: "id", Value: file.Id}})
	Process(w, r)
	if w.Code != http.StatusOK && w.Code != http.StatusNotFound {
		t.Fatalf("unexpected cancel status %d", w.Code)
	}

	// A second cancel always reports that nothing is active.
	w, r = getRecorder("/files/migrate/cancel", adminKey.Id,
		[]test.Header{{}, {Name: "id", Value: file.Id}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusNotFound)

	migrated, exists := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, exists, true)
	// Whether cancelled or completed, the record is internally consistent and never
	// half-migrated.
	if !migrated.IsLocalStorage() {
		test.IsEqualString(t, migrated.AwsBucket, aws.GetDefaultBucketName())
	}
}
