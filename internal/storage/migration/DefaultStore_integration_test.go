//go:build test && !noaws

package migration

import (
	"context"
	"os"
	"strings"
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

// TestDefaultStoreEndToEnd drives the production DefaultStore through a complete
// migration, exercising the real AWS driver. With the awstest build tag the driver
// talks to the gofakes3 server started in TestMain, with awsmock it uses the in-memory
// mock; both variants verify the full path: fixed-byte copy, digest verification,
// atomic pointer switch and safety-window cleanup.
func TestDefaultStoreEndToEnd(t *testing.T) {
	if !aws.IsMockApi {
		// The gofakes3 server is started in TestMain; provide matching credentials.
		test.IsNil(t, os.Setenv("GOKAPI_AWS_BUCKET", "gokapi-test"))
		test.IsNil(t, os.Setenv("GOKAPI_AWS_REGION", "mock-region-1"))
		test.IsNil(t, os.Setenv("GOKAPI_AWS_KEY", "accId"))
		test.IsNil(t, os.Setenv("GOKAPI_AWS_KEY_SECRET", "accKey"))
	}
	testconfiguration.EnableS3()
	config, ok := cloudconfig.Load()
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, aws.Init(config.Aws), true)
	defer testconfiguration.DisableS3()

	content := []byte(strings.Repeat("default-store-fixed-bytes-", 1500)) // ~33 KB
	sha1Name := "migration-defaultstore-sha1"
	localPath := configuration.Get().DataDir + "/" + sha1Name
	test.IsNil(t, os.WriteFile(localPath, content, 0600))

	file := models.File{
		Id:                 "migration-defaultstore-id",
		Name:               "e2e.bin",
		SHA1:               sha1Name,
		SizeBytes:          int64(len(content)),
		ContentType:        "application/octet-stream",
		PasswordHash:       "pw-hash",
		HotlinkId:          "e2e-hotlink.jpg",
		DownloadsRemaining: 9,
		UnlimitedTime:      true,
		UserId:             5,
	}
	database.SaveMetaData(file)
	defer database.DeleteMetaData(file.Id)

	store := NewDefaultStore()
	migrator := New(store)

	// A part size below the payload size forces the real s3manager through its
	// multipart upload path, while the engine still reads through a fixed buffer.
	status, err := migrator.Migrate(context.Background(), file.Id, Options{
		MaxAttempts:    2,
		CopyBufferSize: 8 * 1024,
		SafetyWindow:   0,
		Backoff:        time.Millisecond,
	})
	test.IsNil(t, err)
	test.IsEqualInt(t, int(status.State), int(StateCompleted))

	// The object is readable back and has the exact source size.
	target := file
	target.AwsBucket = store.TargetBucket()
	exists, remoteSize, err := store.RemoteObjectExists(context.Background(), target)
	test.IsNil(t, err)
	test.IsEqualBool(t, exists, true)
	test.IsEqualInt64(t, remoteSize, int64(len(content)))

	reader, size, err := store.ReadRemoteObject(context.Background(), target)
	test.IsNil(t, err)
	test.IsEqualInt64(t, size, int64(len(content)))
	test.IsNil(t, reader.Close())

	// The pointer switched, every public field survived.
	migrated, ok := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, migrated.IsLocalStorage(), false)
	test.IsEqualString(t, migrated.PasswordHash, file.PasswordHash)
	test.IsEqualString(t, migrated.HotlinkId, file.HotlinkId)
	test.IsEqualInt(t, migrated.DownloadsRemaining, file.DownloadsRemaining)

	// With a zero safety window the local source is now eligible for cleanup.
	test.IsNil(t, migrator.Cleanup(file.Id, time.Now().Unix()))
	if _, statErr := os.Stat(localPath); !os.IsNotExist(statErr) {
		t.Fatalf("local source not removed by cleanup: %v", statErr)
	}
}
