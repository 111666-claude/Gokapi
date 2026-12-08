//go:build test && awstest

package migration

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/cloudconfig"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/filesystem/s3filesystem/aws"
	"github.com/forceu/gokapi/internal/test"
	"github.com/forceu/gokapi/internal/test/testconfiguration"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// flakyBackend wraps the in-memory gofakes3 backend and rejects the first
// failingAttempts upload attempts on their first PutObject call, simulating a network
// interruption at the start of a copy. Subsequent attempts - including every part of a
// multipart upload within the same attempt - are served normally.
// flakyBackend wraps the in-memory gofakes3 backend and rejects the first
// failingAttempts PutObject calls. Since the test payload stays below the 5 MB
// multipart threshold, each migration attempt performs exactly one PutObject, so each
// rejection models one interrupted copy attempt.
type flakyBackend struct {
	gofakes3.Backend
	failingAttempts atomic.Int32
}

func (b *flakyBackend) PutObject(bucketName, key string, meta map[string]string, input io.Reader, size int64, conditions *gofakes3.PutConditions) (gofakes3.PutObjectResult, error) {
	if b.failingAttempts.Load() > 0 {
		b.failingAttempts.Add(-1)
		_, _ = io.Copy(io.Discard, input)
		return gofakes3.PutObjectResult{}, errors.New("simulated connection reset during copy")
	}
	return b.Backend.PutObject(bucketName, key, meta, input, size, conditions)
}

var _ gofakes3.Backend = (*flakyBackend)(nil)

// TestDefaultStoreCopyInterruptionAndRetries verifies with the real AWS driver that an
// interrupted copy never switches the pointer, that two retries eventually complete the
// migration and that the resulting object and metadata are byte- and field-identical.
func TestDefaultStoreCopyInterruptionAndRetries(t *testing.T) {
	backend := &flakyBackend{Backend: s3mem.New()}
	test.IsNil(t, backend.CreateBucket("gokapi-test"))
	// Reject the first two migration attempts; the engine makes three attempts, so the
	// third one completes.
	backend.failingAttempts.Store(2)
	server := gofakes3.New(backend)
	testServer := httptest.NewServer(server.Server())
	defer testServer.Close()
	test.IsNil(t, os.Setenv("GOKAPI_AWS_ENDPOINT", testServer.URL))
	test.IsNil(t, os.Setenv("GOKAPI_AWS_BUCKET", "gokapi-test"))
	test.IsNil(t, os.Setenv("GOKAPI_AWS_REGION", "mock-region-1"))
	test.IsNil(t, os.Setenv("GOKAPI_AWS_KEY", "accId"))
	test.IsNil(t, os.Setenv("GOKAPI_AWS_KEY_SECRET", "accKey"))

	testconfiguration.EnableS3()
	config, ok := cloudconfig.Load()
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, aws.Init(config.Aws), true)
	defer testconfiguration.DisableS3()

	content := []byte(strings.Repeat("interruption-retry-fixed-bytes-", 2000)) // ~60 KB
	sha1Name := "migration-flaky-sha1"
	localPath := configuration.Get().DataDir + "/" + sha1Name
	test.IsNil(t, os.WriteFile(localPath, content, 0600))

	file := models.File{
		Id:                 "migration-flaky-id",
		Name:               "flaky.bin",
		SHA1:               sha1Name,
		SizeBytes:          int64(len(content)),
		ContentType:        "application/octet-stream",
		PasswordHash:       "flaky-pw",
		HotlinkId:          "flaky-hotlink.jpg",
		DownloadsRemaining: 11,
		UnlimitedTime:      true,
		UserId:             5,
	}
	database.SaveMetaData(file)
	defer database.DeleteMetaData(file.Id)

	migrator := New(NewDefaultStore())
	status, err := migrator.Migrate(context.Background(), file.Id, Options{
		MaxAttempts:    3,
		CopyBufferSize: 8 * 1024,
		SafetyWindow:   0,
		Backoff:        time.Millisecond,
	})
	test.IsNil(t, err)
	test.IsEqualInt(t, int(status.State), int(StateCompleted))
	if status.Attempt != 2 {
		t.Fatalf("expected success on the third attempt (index 2), got %d", status.Attempt)
	}

	// The object must contain the complete source, never a partial part.
	target := file
	target.AwsBucket = aws.GetDefaultBucketName()
	reader, size, err := NewDefaultStore().ReadRemoteObject(context.Background(), target)
	test.IsNil(t, err)
	test.IsEqualInt64(t, size, int64(len(content)))
	got, err := io.ReadAll(reader)
	test.IsNil(t, err)
	test.IsNil(t, reader.Close())
	test.IsEqualByteSlice(t, got, content)

	// Pointer switched, public fields intact, local source retained until cleanup.
	migrated, exists := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, exists, true)
	test.IsEqualBool(t, migrated.IsLocalStorage(), false)
	test.IsEqualString(t, migrated.PasswordHash, file.PasswordHash)
	test.IsEqualString(t, migrated.HotlinkId, file.HotlinkId)
	test.IsEqualInt(t, migrated.DownloadsRemaining, file.DownloadsRemaining)
	if _, statErr := os.Stat(localPath); statErr != nil {
		t.Fatalf("local source must survive until cleanup: %v", statErr)
	}
}
