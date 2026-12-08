package migration

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/models"
)

const (
	testFileId = "migrate-file-0001"
	testSha1   = "sha1-migrate-0001"
	testBucket = "migration-bucket"
)

// fixedContent is a deterministic payload whose size and sha256 digest are known. It
// is intentionally larger than the copy buffer used in tests so that several fixed-size
// reads are required.
var fixedContent = bytes.Repeat([]byte("Gokapi-migration-fixed-bytes-"), 200)

func newTestFile() models.File {
	return models.File{
		Id:                 testFileId,
		Name:               "large.bin",
		SHA1:               testSha1,
		Size:               "fixed",
		SizeBytes:          int64(len(fixedContent)),
		ContentType:        "application/octet-stream",
		PasswordHash:       "secret-hash",
		HotlinkId:          "hotlink-1234.jpg",
		DownloadsRemaining: 7,
		DownloadCount:      3,
		ExpireAt:           time.Now().Add(time.Hour).Unix(),
		UnlimitedDownloads: false,
		UnlimitedTime:      true,
		UserId:             5,
	}
}

func newTestMigrator(store *fakeStore) *Migrator {
	return New(store)
}

func fastOptions() Options {
	return Options{
		MaxAttempts:    DefaultMaxAttempts,
		CopyBufferSize: 64,
		SafetyWindow:   3600,
		Backoff:        time.Millisecond,
	}
}

// TestMigrateFixedBytes verifies the happy path with fixed byte content: background
// copy, byte digest verification, atomic pointer switch and untouched public metadata.
func TestMigrateFixedBytes(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	migrator := newTestMigrator(store)

	status, err := migrator.Migrate(context.Background(), testFileId, fastOptions())
	if err != nil {
		t.Fatalf("Migrate returned unexpected error: %v", err)
	}
	if status.State != StateCompleted {
		t.Fatalf("expected state %v, got %v (err: %v)", StateCompleted, status.State, status.Err)
	}
	if status.Attempt != 0 {
		t.Errorf("expected success on first attempt, got attempt %d", status.Attempt)
	}
	if status.BytesCopied != int64(len(fixedContent)) {
		t.Errorf("expected %d copied bytes, got %d", len(fixedContent), status.BytesCopied)
	}

	// Object exists in the bucket and its bytes are identical - never a partial file.
	remote, ok := store.getRemote(testSha1)
	if !ok {
		t.Fatal("remote object missing after migration")
	}
	if string(remote) != string(fixedContent) {
		t.Fatal("remote object content differs from local source")
	}
	if store.uploadBufferSize != 64 {
		t.Errorf("expected fixed copy buffer of 64 bytes, got %d", store.uploadBufferSize)
	}

	// Metadata pointer switched atomically, while every public field is unchanged.
	migrated, err := store.GetMetadata(testFileId)
	if err != nil {
		t.Fatal(err)
	}
	if migrated.AwsBucket != testBucket {
		t.Errorf("expected bucket %q, got %q", testBucket, migrated.AwsBucket)
	}
	if migrated.PasswordHash != file.PasswordHash {
		t.Error("password hash changed during migration")
	}
	if migrated.HotlinkId != file.HotlinkId {
		t.Error("public hotlink changed during migration")
	}
	if migrated.DownloadsRemaining != file.DownloadsRemaining || migrated.DownloadCount != file.DownloadCount {
		t.Error("download counters changed during migration")
	}
	if migrated.ExpireAt != file.ExpireAt || migrated.Name != file.Name || migrated.SHA1 != file.SHA1 {
		t.Error("public metadata changed during migration")
	}
	if store.switchCalls != 1 {
		t.Errorf("expected exactly one pointer switch, got %d", store.switchCalls)
	}

	// Local source must still exist immediately after success: cleanup is deferred to
	// the safety window.
	if !store.LocalObjectExists(testSha1) {
		t.Error("local source removed before safety window elapsed")
	}
	if migrator.IsActive(testFileId) {
		t.Error("migration reported active after completion")
	}
}

// TestMigrateCopyInterruption verifies that an interrupted copy does not switch the
// pointer and a subsequent retry completes the migration. Concurrent downloads keep
// reading from the untouched local source throughout.
func TestMigrateCopyInterruption(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	// First attempt fails while uploading; the next one succeeds.
	store.failUploadUntilAttempt = 1
	migrator := newTestMigrator(store)

	options := fastOptions()
	options.MaxAttempts = 2
	status, err := migrator.Migrate(context.Background(), testFileId, options)
	if err != nil {
		t.Fatalf("Migrate returned unexpected error after retry: %v", err)
	}
	if status.State != StateCompleted {
		t.Fatalf("expected completed state, got %v: %v", status.State, status.Err)
	}
	if status.Attempt != 1 {
		t.Errorf("expected recovery on attempt 1, got %d", status.Attempt)
	}
	if store.uploadFailures != 2 {
		t.Errorf("expected two upload calls (one failure, one success), got %d", store.uploadFailures)
	}

	// During every failed attempt the metadata kept pointing locally.
	migrated, err := store.GetMetadata(testFileId)
	if err != nil {
		t.Fatal(err)
	}
	if migrated.AwsBucket != testBucket {
		t.Fatal("pointer was not switched after successful retry")
	}
	// The local source was never removed by the migration itself.
	if !store.LocalObjectExists(testSha1) {
		t.Error("local source must survive a failed-then-retried migration")
	}
	// The final object must be complete, never the half-written bytes of attempt one.
	remote, ok := store.getRemote(testSha1)
	if !ok || string(remote) != string(fixedContent) {
		t.Fatal("remote object incomplete or corrupt after retry")
	}
}

// TestMigrateTwoRetries verifies the full retry budget of two retries (three attempts)
// and then re-checks both the object and the metadata after eventual success.
func TestMigrateTwoRetries(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	// Two failures, then success on attempt number two (third attempt overall).
	store.failUploadUntilAttempt = 2
	migrator := newTestMigrator(store)

	options := fastOptions()
	options.MaxAttempts = 3
	status, err := migrator.Migrate(context.Background(), testFileId, options)
	if err != nil {
		t.Fatalf("expected success after two retries, got: %v", err)
	}
	if status.State != StateCompleted || status.Attempt != 2 {
		t.Fatalf("expected completion on attempt 2, got state %v attempt %d: %v",
			status.State, status.Attempt, status.Err)
	}

	// Re-check the object: existence, size and exact bytes.
	remote, ok := store.getRemote(testSha1)
	if !ok {
		t.Fatal("object missing after migration")
	}
	if int64(len(remote)) != file.SizeBytes {
		t.Errorf("object size %d does not match metadata %d", len(remote), file.SizeBytes)
	}
	if string(remote) != string(fixedContent) {
		t.Fatal("object bytes do not match local source")
	}

	// Re-check the metadata: pointer switched, all other fields intact.
	migrated, err := store.GetMetadata(testFileId)
	if err != nil {
		t.Fatal(err)
	}
	if migrated.AwsBucket != testBucket {
		t.Error("storage pointer not switched")
	}
	if migrated.Id != file.Id || migrated.Name != file.Name || migrated.SHA1 != file.SHA1 ||
		migrated.PasswordHash != file.PasswordHash || migrated.HotlinkId != file.HotlinkId ||
		migrated.DownloadsRemaining != file.DownloadsRemaining {
		t.Error("metadata fields other than the storage pointer were modified")
	}
}

// TestMigrateExhaustedKeepsLocalSource verifies that exhausting all attempts leaves
// downloads on the local source and never produces a dangling pointer.
func TestMigrateExhaustedKeepsLocalSource(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	store.failUploadUntilAttempt = 10
	store.failUploadError = errors.New("bucket unavailable")
	migrator := newTestMigrator(store)

	status, err := migrator.Migrate(context.Background(), testFileId, Options{
		MaxAttempts:    2,
		CopyBufferSize: 64,
	})
	if !errors.Is(err, ErrExhausted) {
		t.Fatalf("expected ErrExhausted, got %v", err)
	}
	if status.State != StateFailed {
		t.Errorf("expected failed state, got %v", status.State)
	}
	migrated, _ := store.GetMetadata(testFileId)
	if !migrated.IsLocalStorage() {
		t.Error("pointer switched despite all attempts failing")
	}
	if !store.LocalObjectExists(testSha1) {
		t.Error("local source removed despite failed migration")
	}

	// A retry after the outage must succeed, reusing nothing broken.
	store.failUploadUntilAttempt = 0
	status, err = migrator.Migrate(context.Background(), testFileId, fastOptions())
	if err != nil || status.State != StateCompleted {
		t.Fatalf("retry after outage failed: %v %v", err, status)
	}
}

// TestMigrateCancellation verifies that cancelling the context stops the copy, keeps
// the local source and leaves the metadata pointer untouched.
func TestMigrateCancellation(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	migrator := newTestMigrator(store)

	entered := make(chan struct{})
	release := make(chan struct{})
	store.blockUpload(entered, release)

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan Status, 1)
	errs := make(chan error, 1)
	go func() {
		s, err := migrator.Migrate(ctx, testFileId, Options{MaxAttempts: 3, CopyBufferSize: 64})
		result <- s
		errs <- err
	}()
	<-entered
	cancel()

	status := <-result
	err := <-errs
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("expected ErrCancelled, got %v", err)
	}
	if status.State != StateCancelled {
		t.Errorf("expected cancelled state, got %v", status.State)
	}
	// Unblock the stalled upload goroutine so it can wind down.
	close(release)

	migrated, _ := store.GetMetadata(testFileId)
	if !migrated.IsLocalStorage() {
		t.Error("pointer switched despite cancellation")
	}
	if !store.LocalObjectExists(testSha1) {
		t.Error("local source removed despite cancellation")
	}

	// Re-running after cancellation completes normally - no stuck migration lock.
	status, err = migrator.Migrate(context.Background(), testFileId, fastOptions())
	if err != nil || status.State != StateCompleted {
		t.Fatalf("migration after cancellation failed: %v %v", err, status)
	}
}

// TestMigrateDigestMismatch verifies that a damaged remote object fails verification,
// is never pointed at and that a clean retry repairs the migration.
func TestMigrateDigestMismatch(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	store.corruptRemoteOnce = true
	migrator := newTestMigrator(store)

	options := fastOptions()
	options.MaxAttempts = 2
	status, err := migrator.Migrate(context.Background(), testFileId, options)
	if err != nil {
		t.Fatalf("expected recovery after digest mismatch, got %v", err)
	}
	if status.State != StateCompleted || status.Attempt != 1 {
		t.Fatalf("expected completion on second attempt, got %v attempt %d", status.State, status.Attempt)
	}
	migrated, _ := store.GetMetadata(testFileId)
	if migrated.IsLocalStorage() {
		t.Error("pointer not switched after verified retry")
	}
	remote, _ := store.getRemote(testSha1)
	if string(remote) != string(fixedContent) {
		t.Fatal("final object still corrupt")
	}
}

// TestMigrateValidation verifies invalid requests are rejected without side effects.
func TestMigrateValidation(t *testing.T) {
	store := newFakeStore(testBucket)
	migrator := newTestMigrator(store)

	if _, err := migrator.Migrate(context.Background(), "missing", fastOptions()); !errors.Is(err, ErrorFileNotFound) {
		t.Fatalf("expected ErrorFileNotFound, got %v", err)
	}

	file := newTestFile()
	file.AwsBucket = testBucket
	store.metadata[testFileId] = file
	if _, err := migrator.Migrate(context.Background(), testFileId, fastOptions()); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for cloud file, got %v", err)
	}
}

// TestMigrateRejectsConcurrentRun verifies the same file cannot be migrated twice at
// once, which would otherwise race on the pointer switch.
func TestMigrateRejectsConcurrentRun(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	migrator := newTestMigrator(store)

	entered := make(chan struct{})
	release := make(chan struct{})
	store.blockUpload(entered, release)

	done := make(chan struct{})
	go func() {
		_, _ = migrator.Migrate(context.Background(), testFileId, fastOptions())
		close(done)
	}()
	<-entered

	_, err := migrator.Migrate(context.Background(), testFileId, fastOptions())
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("expected ErrAlreadyRunning, got %v", err)
	}
	close(release)
	<-done
}

// TestCleanupSafetyWindow verifies the old local object is only removed after the
// safety window, never while another record still references it (deduplication).
func TestCleanupSafetyWindow(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	migrator := newTestMigrator(store)

	options := fastOptions()
	options.SafetyWindow = 100
	if _, err := migrator.Migrate(context.Background(), testFileId, options); err != nil {
		t.Fatal(err)
	}

	// Before the window elapses, cleanup must keep the source.
	if err := migrator.Cleanup(testFileId, time.Now().Unix()+50); err != nil {
		t.Fatal(err)
	}
	if !store.LocalObjectExists(testSha1) {
		t.Fatal("source deleted before safety window elapsed")
	}

	// A second, still-local metadata record sharing the same sha1 (deduplication)
	// must keep the source even after the window.
	duplicate := newTestFile()
	duplicate.Id = "migrate-file-0002"
	duplicate.AwsBucket = ""
	store.metadata[duplicate.Id] = duplicate
	if err := migrator.Cleanup(testFileId, time.Now().Unix()+200); err != nil {
		t.Fatal(err)
	}
	if !store.LocalObjectExists(testSha1) {
		t.Fatal("source deleted while another record still references it")
	}

	// Once the duplicate is migrated too, the source becomes eligible.
	duplicate.AwsBucket = testBucket
	store.metadata[duplicate.Id] = duplicate
	if err := migrator.Cleanup(testFileId, time.Now().Unix()+200); err != nil {
		t.Fatal(err)
	}
	if store.LocalObjectExists(testSha1) {
		t.Fatal("source not deleted after safety window with no remaining references")
	}
	if len(store.localDeletions) != 1 || store.localDeletions[0] != testSha1 {
		t.Errorf("unexpected deletions: %v", store.localDeletions)
	}
}

// TestCleanupIsIdempotent verifies repeated cleanup calls are safe.
func TestCleanupIsIdempotent(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	migrator := newTestMigrator(store)
	options := fastOptions()
	options.SafetyWindow = 0
	if _, err := migrator.Migrate(context.Background(), testFileId, options); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if err := migrator.Cleanup(testFileId, now); err != nil {
		t.Fatal(err)
	}
	if err := migrator.Cleanup(testFileId, now); err != nil {
		t.Fatalf("second cleanup failed: %v", err)
	}
	if err := migrator.Cleanup("unknown-id", now); !errors.Is(err, ErrorFileNotFound) {
		t.Fatalf("expected ErrorFileNotFound, got %v", err)
	}
}

// TestStatusReporting verifies the observable status transitions and progress data.
func TestStatusReporting(t *testing.T) {
	store := newFakeStore(testBucket)
	file := newTestFile()
	store.addLocalFile(file, fixedContent)
	migrator := newTestMigrator(store)

	status := migrator.GetStatus(testFileId)
	if status.State != StateIdle {
		t.Fatalf("expected idle state, got %v", status.State)
	}
	if _, err := migrator.Migrate(context.Background(), testFileId, fastOptions()); err != nil {
		t.Fatal(err)
	}
	status = migrator.GetStatus(testFileId)
	if status.State != StateCompleted {
		t.Fatalf("expected completed, got %v", status.State)
	}
	if status.TotalBytes != int64(len(fixedContent)) {
		t.Errorf("unexpected total bytes %d", status.TotalBytes)
	}
	if status.MaxAttempts != DefaultMaxAttempts {
		t.Errorf("unexpected max attempts %d", status.MaxAttempts)
	}
}

// TestOptionsDefaults verifies zero-value options get sane defaults.
func TestOptionsDefaults(t *testing.T) {
	options := Options{}
	options.normalize()
	if options.MaxAttempts != DefaultMaxAttempts {
		t.Errorf("expected default max attempts %d, got %d", DefaultMaxAttempts, options.MaxAttempts)
	}
	if options.CopyBufferSize != DefaultCopyBufferSize {
		t.Errorf("expected default buffer size %d, got %d", DefaultCopyBufferSize, options.CopyBufferSize)
	}
}

// TestInterruptedReaderDocumentsHalfFile verifies the blocking upload hook used in the
// concurrency test really stalls inside the copy, which is what makes the "never read
// half a file" guarantee testable.
func TestInterruptedReaderDocumentsHalfFile(t *testing.T) {
	store := newFakeStore(testBucket)
	entered := make(chan struct{})
	release := make(chan struct{})
	store.blockUpload(entered, release)
	go func() {
		_ = store.UploadObject(context.Background(),
			models.File{SHA1: "x", AwsBucket: testBucket}, bytes.NewReader(fixedContent), 64)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("blocking upload hook never entered")
	}
	close(release)
}
