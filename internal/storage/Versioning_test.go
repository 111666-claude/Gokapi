package storage

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"net/textproto"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
	"github.com/forceu/gokapi/internal/webserver/downloadstatus"
)

const versionTestContentA = "AAAA-version-A-content"
const versionTestContentB = "BBBB-version-B-content-longer"

func versionUploadParams() models.UploadParameters {
	return models.UploadParameters{
		AllowedDownloads: 1,
		Expiry:           999,
		ExpiryTimestamp:  time.Now().Add(24 * time.Hour).Unix(),
		MaxMemory:        10,
	}
}

func uploadVersionedTestFile(t *testing.T, content, name string) models.File {
	t.Helper()
	mimeHeader := make(textproto.MIMEHeader)
	mimeHeader.Set("Content-Disposition", "form-data; name=\"file\"; filename=\""+name+"\"")
	mimeHeader.Set("Content-Type", "text/plain")
	header := multipart.FileHeader{
		Filename: name,
		Header:   mimeHeader,
		Size:     int64(len(content)),
	}
	file, err := NewFile(bytes.NewReader([]byte(content)), &header, 63, versionUploadParams())
	test.IsNil(t, err)
	return file
}

func serveFileContent(t *testing.T, file models.File) string {
	t.Helper()
	downloadsRemaining := file.DownloadsRemaining
	file.DownloadsRemaining = 1000
	file.UnlimitedDownloads = true
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	ServeFile(file, w, r, true, false, false, false)
	content, err := io.ReadAll(w.Result().Body)
	test.IsNil(t, err)
	file.DownloadsRemaining = downloadsRemaining
	return string(content)
}

// TestVersioningReplaceKeepsPreviousVersion verifies that after a replacement, the previous
// content is retained as a version and the public link serves the new content
func TestVersioningReplaceKeepsPreviousVersion(t *testing.T) {
	originalMaxVersions := configuration.Get().MaxFileVersions
	configuration.Get().MaxFileVersions = 3
	defer func() { configuration.Get().MaxFileVersions = originalMaxVersions }()

	fileA := uploadVersionedTestFile(t, versionTestContentA, "fileA.txt")
	fileB := uploadVersionedTestFile(t, versionTestContentB, "fileB.txt")
	defer database.DeleteMetaData(fileA.Id)
	defer database.DeleteMetaData(fileB.Id)

	modified, err := ReplaceFile(fileA.Id, fileB.Id, false)
	test.IsNil(t, err)
	test.IsEqualString(t, modified.SHA1, fileB.SHA1)
	test.IsEqualInt(t, len(modified.Versions), 1)
	test.IsEqualString(t, modified.Versions[0].SHA1, fileA.SHA1)
	test.IsEqualString(t, modified.Versions[0].Name, "fileA.txt")

	// The public link still uses the same Id but serves the new bytes
	current, ok := GetFile(fileA.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, current.Id, fileA.Id)
	test.IsEqualString(t, serveFileContent(t, current), versionTestContentB)

	versions, ok := GetFileVersions(fileA.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, len(versions), 2)
	test.IsEqualInt(t, versions[0].Version, 1)
	test.IsEqualString(t, versions[0].Name, "fileA.txt")
	test.IsEqualInt(t, versions[1].Version, 2)
	test.IsEqualString(t, versions[1].Name, "fileB.txt")

	// The object of the previous version is still present on disk
	test.FileExists(t, configuration.Get().DataDir+"/"+fileA.SHA1)
}

// TestVersioningRestoreAppendsNewVersion verifies that a restore appends a new version
// instead of rewriting history and that password, expiry and counters stay continuous
func TestVersioningRestoreAppendsNewVersion(t *testing.T) {
	originalMaxVersions := configuration.Get().MaxFileVersions
	configuration.Get().MaxFileVersions = 3
	defer func() { configuration.Get().MaxFileVersions = originalMaxVersions }()

	fileA := uploadVersionedTestFile(t, versionTestContentA, "fileA.txt")
	fileB := uploadVersionedTestFile(t, versionTestContentB, "fileB.txt")
	defer database.DeleteMetaData(fileA.Id)
	defer database.DeleteMetaData(fileB.Id)

	_, err := ReplaceFile(fileA.Id, fileB.Id, false)
	test.IsNil(t, err)

	// Set continuous state that must survive the restore
	meta, ok := database.GetMetaDataById(fileA.Id)
	test.IsEqualBool(t, ok, true)
	meta.PasswordHash = "continuous-password-hash"
	meta.DownloadCount = 7
	meta.DownloadsRemaining = 42
	meta.ExpireAt = 2147483600
	database.SaveMetaData(meta)

	restored, err := RestoreFileVersion(fileA.Id, 1)
	test.IsNil(t, err)

	// Restored content is version A, but history was appended, not rewritten
	test.IsEqualString(t, restored.SHA1, fileA.SHA1)
	test.IsEqualInt(t, len(restored.Versions), 2)
	test.IsEqualString(t, restored.Versions[0].SHA1, fileA.SHA1)
	test.IsEqualString(t, restored.Versions[1].SHA1, fileB.SHA1)
	test.IsEqualString(t, serveFileContent(t, restored), versionTestContentA)

	// Continuous state
	test.IsEqualString(t, restored.PasswordHash, "continuous-password-hash")
	test.IsEqualInt(t, restored.DownloadCount, 7)
	test.IsEqualInt(t, restored.DownloadsRemaining, 42)
	test.IsEqualInt64(t, restored.ExpireAt, 2147483600)
	test.IsEqualString(t, restored.Id, fileA.Id)

	// The full version sequence is A, B, A(current)
	versions, _ := GetFileVersions(fileA.Id)
	test.IsEqualInt(t, len(versions), 3)
	test.IsEqualString(t, versions[0].Name, "fileA.txt")
	test.IsEqualString(t, versions[1].Name, "fileB.txt")
	test.IsEqualString(t, versions[2].Name, "fileA.txt")

	// Invalid version numbers are rejected without changing anything
	_, err = RestoreFileVersion(fileA.Id, 0)
	test.IsNotNil(t, err)
	_, err = RestoreFileVersion(fileA.Id, 99)
	test.IsNotNil(t, err)

	// A file without versions cannot be restored
	noVersionFile := uploadVersionedTestFile(t, versionTestContentA, "plain.txt")
	defer database.DeleteMetaData(noVersionFile.Id)
	_, err = RestoreFileVersion(noVersionFile.Id, 1)
	test.IsNotNil(t, err)
}

// TestVersioningInterruptedRestore verifies that an interrupted restore leaves the current
// object untouched, and retrying succeeds with the exact version sequence A -> B -> A
func TestVersioningInterruptedRestore(t *testing.T) {
	originalMaxVersions := configuration.Get().MaxFileVersions
	configuration.Get().MaxFileVersions = 3
	defer func() { configuration.Get().MaxFileVersions = originalMaxVersions }()

	fileA := uploadVersionedTestFile(t, versionTestContentA, "fileA.txt")
	fileB := uploadVersionedTestFile(t, versionTestContentB, "fileB.txt")
	defer database.DeleteMetaData(fileA.Id)
	defer database.DeleteMetaData(fileB.Id)

	_, err := ReplaceFile(fileA.Id, fileB.Id, false)
	test.IsNil(t, err)
	shaAfterReplace := fileB.SHA1

	// Simulate an interrupted restore: the stored version object has vanished from disk.
	// The restore must fail and must not change or delete the current object.
	err = os.Remove(configuration.Get().DataDir + "/" + fileA.SHA1)
	test.IsNil(t, err)
	_, err = RestoreFileVersion(fileA.Id, 1)
	test.IsNotNil(t, err)

	current, ok := GetFile(fileA.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, current.SHA1, shaAfterReplace)
	test.IsEqualString(t, serveFileContent(t, current), versionTestContentB)
	test.IsEqualInt(t, len(current.Versions), 1)
	test.FileExists(t, configuration.Get().DataDir+"/"+shaAfterReplace)

	// Reinstate the object and retry: the version sequence must now be exactly A -> B -> A
	err = os.WriteFile(configuration.Get().DataDir+"/"+fileA.SHA1, []byte(versionTestContentA), 0600)
	test.IsNil(t, err)
	restored, err := RestoreFileVersion(fileA.Id, 1)
	test.IsNil(t, err)
	test.IsEqualString(t, restored.SHA1, fileA.SHA1)
	test.IsEqualInt(t, len(restored.Versions), 2)
	test.IsEqualString(t, restored.Versions[0].SHA1, fileA.SHA1)
	test.IsEqualString(t, restored.Versions[1].SHA1, fileB.SHA1)
	test.IsEqualString(t, serveFileContent(t, restored), versionTestContentA)
}

// TestVersioningLimitAndCleanup verifies that the version limit is enforced without
// deleting the current object and that cleanup keeps objects referenced by versions
func TestVersioningLimitAndCleanup(t *testing.T) {
	configuration.Get().MaxFileVersions = 1
	defer func() { configuration.Get().MaxFileVersions = 3 }()

	files := make([]models.File, 0, 3)
	target := uploadVersionedTestFile(t, versionTestContentA, "target.txt")
	previousSha := target.SHA1
	contents := []string{versionTestContentB, "CCCC-third-content-xx", "DDDD-fourth-content-yy"}
	for _, content := range contents {
		f := uploadVersionedTestFile(t, content, "content.txt")
		files = append(files, f)
		_, err := ReplaceFile(target.Id, f.Id, false)
		test.IsNil(t, err)
		// At most one historical version is kept, and it is the previous current content.
		// The current content is never evicted.
		meta, ok := database.GetMetaDataById(target.Id)
		test.IsEqualBool(t, ok, true)
		test.IsEqualInt(t, len(meta.Versions), 1)
		test.IsEqualString(t, meta.Versions[0].SHA1, previousSha)
		current, ok := GetFile(target.Id)
		test.IsEqualBool(t, ok, true)
		test.IsEqualString(t, current.SHA1, f.SHA1)
		previousSha = f.SHA1
	}
	defer func() {
		database.DeleteMetaData(target.Id)
		for _, f := range files {
			database.DeleteMetaData(f.Id)
		}
	}()

	lastContent := files[2]
	previousContent := files[1]
	current, ok := GetFile(target.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, current.SHA1, lastContent.SHA1)
	// The one retained version still has its object on disk
	test.FileExists(t, configuration.Get().DataDir+"/"+previousContent.SHA1)

	// Disabling version history means replacements do not retain anything
	configuration.Get().MaxFileVersions = 0
	noHistoryTarget := uploadVersionedTestFile(t, versionTestContentA, "nohistory.txt")
	extra := uploadVersionedTestFile(t, "EEEE-no-history", "extra.txt")
	defer database.DeleteMetaData(noHistoryTarget.Id)
	defer database.DeleteMetaData(extra.Id)
	modified, err := ReplaceFile(noHistoryTarget.Id, extra.Id, false)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(modified.Versions), 0)

	// Cleanup must not delete an object that is still referenced by a version of another file
	configuration.Get().MaxFileVersions = 3
	holder := uploadVersionedTestFile(t, versionTestContentA, "holder.txt")
	defer database.DeleteMetaData(holder.Id)
	replacement := uploadVersionedTestFile(t, versionTestContentB, "replacement.txt")
	defer database.DeleteMetaData(replacement.Id)
	_, err = ReplaceFile(holder.Id, replacement.Id, true)
	test.IsNil(t, err)
	// replacement metadata is deleted asynchronously, but its object is now the current
	// content of holder and must survive the cleanup
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, exists := database.GetMetaDataById(replacement.Id)
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replacement metadata was not cleaned up")
		}
		time.Sleep(20 * time.Millisecond)
	}
	test.FileExists(t, configuration.Get().DataDir+"/"+replacement.SHA1)
	holderCurrent, ok := GetFile(holder.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, holderCurrent.SHA1, replacement.SHA1)
}

// TestVersioningFailedReplacementKeepsCurrent verifies that a failed replacement never
// modifies the current object
func TestVersioningFailedReplacementKeepsCurrent(t *testing.T) {
	originalMaxVersions := configuration.Get().MaxFileVersions
	configuration.Get().MaxFileVersions = 3
	defer func() { configuration.Get().MaxFileVersions = originalMaxVersions }()

	fileA := uploadVersionedTestFile(t, versionTestContentA, "fileA.txt")
	defer database.DeleteMetaData(fileA.Id)

	_, err := ReplaceFile(fileA.Id, "does-not-exist", false)
	test.IsNotNil(t, err)
	current, ok := GetFile(fileA.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, current.SHA1, fileA.SHA1)
	test.IsEqualInt(t, len(current.Versions), 0)
	test.IsEqualString(t, serveFileContent(t, current), versionTestContentA)
}

// TestVersioningConcurrentDownloads verifies that downloads concurrent with a replacement
// only ever see a complete version, never a partial one
func TestVersioningConcurrentDownloads(t *testing.T) {
	originalMaxVersions := configuration.Get().MaxFileVersions
	configuration.Get().MaxFileVersions = 3
	defer func() { configuration.Get().MaxFileVersions = originalMaxVersions }()

	fileA := uploadVersionedTestFile(t, versionTestContentA, "fileA.txt")
	fileB := uploadVersionedTestFile(t, versionTestContentB, "fileB.txt")
	defer database.DeleteMetaData(fileA.Id)
	defer database.DeleteMetaData(fileB.Id)

	downloadstatus.DeleteAll()
	const workers = 30
	var wg sync.WaitGroup
	results := make(chan string, workers)
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			file, ok := GetFile(fileA.Id)
			if !ok {
				results <- ""
				return
			}
			file.UnlimitedDownloads = true
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/", nil)
			ServeFile(file, w, r, true, false, false, false)
			content, _ := io.ReadAll(w.Result().Body)
			results <- string(content)
		}()
	}

	close(start)
	_, err := ReplaceFile(fileA.Id, fileB.Id, false)
	test.IsNil(t, err)
	wg.Wait()
	close(results)

	for content := range results {
		if content != versionTestContentA && content != versionTestContentB {
			t.Errorf("download observed partial or corrupted content: %q", content)
		}
	}

	// After all downloads finish, the link serves version B and retains A as a version
	current, ok := GetFile(fileA.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, current.SHA1, fileB.SHA1)
	test.IsEqualInt(t, len(current.Versions), 1)
}
