package api

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage"
	"github.com/forceu/gokapi/internal/test"
)

// Fixture IDs are in a high, explicit range so the test is independent of the
// auto-incremented IDs created by the other API tests in this package.
const (
	uid61HoOldUserID  = 9301
	uid61HoNewUserID  = 9302
	uid61HoFileID     = "handoverUnitFile0001"
	uid61HoRaceFileID = "handoverRaceFile0001"
)

type uid61HandoverFixture struct {
	payload  []byte
	sha1     string
	expireAt int64
}

// uid61SetupHandoverFixture creates the content file (local storage resolves content by
// SHA1 under the configured test data directory) and the metadata row owned by ownerID.
func uid61SetupHandoverFixture(t *testing.T, fileID string, ownerID int, payload []byte, remaining, count int) uid61HandoverFixture {
	t.Helper()
	sum := sha1.Sum(payload)
	hash := hex.EncodeToString(sum[:])
	contentPath := filepath.Join("test", "data", hash)
	if err := os.MkdirAll(filepath.Dir(contentPath), 0o777); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	if err := os.WriteFile(contentPath, payload, 0o644); err != nil {
		t.Fatalf("write content file: %v", err)
	}
	expireAt := time.Now().Add(48 * time.Hour).Unix()
	database.SaveMetaData(models.File{
		Id:                 fileID,
		Name:               fileID + ".bin",
		Size:               strconv.Itoa(len(payload)) + " B",
		SHA1:               hash,
		PasswordHash:       "handover-preserved-password-hash",
		ContentType:        "application/octet-stream",
		AwsBucket:          "",
		ExpireAt:           expireAt,
		SizeBytes:          int64(len(payload)),
		UploadDate:         time.Now().Unix(),
		DownloadsRemaining: remaining,
		DownloadCount:      count,
		UserId:             ownerID,
	})
	return uid61HandoverFixture{payload: payload, sha1: hash, expireAt: expireAt}
}

// uid61CreateHandoverActors creates the two users and one default-permission API key per
// user, plus an EDIT-capable key for the seeded admin (idAdmin has all user permissions
// and the Admin rank).
func uid61CreateHandoverActors(t *testing.T) (models.ApiKey, models.ApiKey, models.ApiKey) {
	t.Helper()
	database.SaveUser(models.User{
		Id: uid61HoOldUserID, Name: "handover-old-holder", UserLevel: models.UserLevelUser,
		Permissions: models.UserPermissionNone,
	}, false)
	database.SaveUser(models.User{
		Id: uid61HoNewUserID, Name: "handover-new-owner", UserLevel: models.UserLevelUser,
		Permissions: models.UserPermissionNone,
	}, false)
	adminKey := generateNewKey(true, idAdmin, "handover-admin-key", "")
	oldKey := generateNewKey(true, uid61HoOldUserID, "handover-old-key", "")
	newKey := generateNewKey(true, uid61HoNewUserID, "handover-new-key", "")
	return adminKey, oldKey, newKey
}

func uid61CallChangeOwner(t *testing.T, apiKey string, headers ...test.Header) *httptest.ResponseRecorder {
	t.Helper()
	w, r := getRecorder("/files/changeOwner", apiKey, headers)
	Process(w, r)
	return w
}

func uid61CallApi(t *testing.T, methodURL, apiKey string, headers ...test.Header) *httptest.ResponseRecorder {
	t.Helper()
	w, r := getRecorder(methodURL, apiKey, headers)
	Process(w, r)
	return w
}

func uid61DecodeFileOutput(t *testing.T, w *httptest.ResponseRecorder) models.FileApiOutput {
	t.Helper()
	var out models.FileApiOutput
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("could not parse JSON response %q: %v", w.Body.String(), err)
	}
	return out
}

func uid61Header(name, value string) test.Header {
	return test.Header{Name: name, Value: value}
}

// TestUid61HandoverControlled exercises the full controlled handover contract:
// caller qualification, both-party identity checks, atomic failure behaviour, ownership
// transition for list/modify/delete, revocation of the old holder's file access and
// preservation of every public-share attribute.
func TestUid61HandoverControlled(t *testing.T) {
	payload := bytes.Repeat([]byte("handover-payload-0123456789-"), 64)
	fixture := uid61SetupHandoverFixture(t, uid61HoFileID, uid61HoOldUserID, payload, 42, 7)
	adminKey, oldKey, newKey := uid61CreateHandoverActors(t)

	ownerHeaders := []test.Header{
		uid61Header("id", uid61HoFileID),
		uid61Header("newOwner", strconv.Itoa(uid61HoNewUserID)),
		uid61Header("oldOwner", strconv.Itoa(uid61HoOldUserID)),
	}

	// A non-admin caller (the departing holder themselves) is rejected by the
	// AdminOnly route guard even though their key carries the EDIT API scope.
	w := uid61CallChangeOwner(t, oldKey.Id, ownerHeaders...)
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)

	// Missing required file id is a parse error.
	w = uid61CallChangeOwner(t, adminKey.Id, uid61Header("newOwner", strconv.Itoa(uid61HoNewUserID)))
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	test.ResponseBodyContains(t, w, "header id is required")

	// Unknown successor user.
	w = uid61CallChangeOwner(t, adminKey.Id,
		uid61Header("id", uid61HoFileID), uid61Header("newOwner", "999999"), uid61Header("oldOwner", strconv.Itoa(uid61HoOldUserID)))
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	test.ResponseBodyContains(t, w, "does not exist")

	// Explicit source identity that does not match the recorded owner.
	w = uid61CallChangeOwner(t, adminKey.Id,
		uid61Header("id", uid61HoFileID), uid61Header("newOwner", strconv.Itoa(uid61HoNewUserID)), uid61Header("oldOwner", "9399"))
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	test.ResponseBodyContains(t, w, "not owned by the specified current owner")

	// Handing over to the current owner is a no-op and must be rejected.
	w = uid61CallChangeOwner(t, adminKey.Id,
		uid61Header("id", uid61HoFileID), uid61Header("newOwner", strconv.Itoa(uid61HoOldUserID)), uid61Header("oldOwner", strconv.Itoa(uid61HoOldUserID)))
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	test.ResponseBodyContains(t, w, "already the current owner")

	// Unknown file id.
	w = uid61CallChangeOwner(t, adminKey.Id,
		uid61Header("id", "handover-does-not-exist"), uid61Header("newOwner", strconv.Itoa(uid61HoNewUserID)))
	test.IsEqualInt(t, w.Code, http.StatusNotFound)

	// Every failed attempt must have left the original ownership and metadata intact
	// (no half handover).
	before, ok := database.GetMetaDataById(uid61HoFileID)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, before.UserId, uid61HoOldUserID)
	test.IsEqualInt(t, before.DownloadCount, 7)
	test.IsEqualInt(t, before.DownloadsRemaining, 42)
	test.IsEqualString(t, before.PasswordHash, "handover-preserved-password-hash")
	test.IsEqualInt64(t, before.ExpireAt, fixture.expireAt)

	// Successful controlled handover with explicit oldOwner assertion.
	w = uid61CallChangeOwner(t, adminKey.Id, ownerHeaders...)
	if w.Code != http.StatusOK {
		t.Fatalf("handover expected 200, got %d: %s", w.Code, w.Body.String())
	}
	out := uid61DecodeFileOutput(t, w)
	test.IsEqualString(t, out.Id, uid61HoFileID) // external link ID is unchanged
	test.IsEqualInt(t, out.UploaderId, uid61HoNewUserID)
	test.IsEqualInt(t, out.DownloadCount, 7) // download count preserved
	test.IsEqualInt(t, out.DownloadsRemaining, 42)
	test.IsEqualInt64(t, out.ExpireAt, fixture.expireAt) // expiry preserved
	test.IsEqualBool(t, out.IsPasswordProtected, true)   // password preserved
	test.IsEqualInt64(t, out.SizeBytes, int64(len(payload)))

	// Persisted state: only UserId changed.
	after, ok := database.GetMetaDataById(uid61HoFileID)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, after.UserId, uid61HoNewUserID)
	test.IsEqualString(t, after.PasswordHash, "handover-preserved-password-hash")
	test.IsEqualInt(t, after.DownloadCount, 7)
	test.IsEqualInt(t, after.DownloadsRemaining, 42)
	test.IsEqualInt64(t, after.ExpireAt, fixture.expireAt)
	test.IsEqualString(t, after.SHA1, fixture.sha1)

	// The former holder's API key can no longer view, modify or delete the file.
	w = uid61CallApi(t, "/files/list/"+uid61HoFileID, oldKey.Id)
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)

	w = uid61CallApi(t, "/files/modify", oldKey.Id,
		uid61Header("id", uid61HoFileID), uid61Header("originalPassword", "true"))
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)

	w = uid61CallApi(t, "/files/delete", oldKey.Id, uid61Header("id", uid61HoFileID))
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)
	_, ok = database.GetMetaDataById(uid61HoFileID)
	test.IsEqualBool(t, ok, true) // denied delete did not remove the file

	// The old owner's listing no longer contains the handed-over file.
	w = uid61CallApi(t, "/files/list", oldKey.Id, uid61Header("showFileRequests", "false"))
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var oldList []models.FileApiOutput
	if err := json.Unmarshal(w.Body.Bytes(), &oldList); err != nil {
		t.Fatalf("parse old list: %v", err)
	}
	for _, f := range oldList {
		if f.Id == uid61HoFileID {
			t.Fatalf("handed-over file still visible in old owner's list")
		}
	}

	// The new owner can view the single file and sees it in their list with the new id.
	w = uid61CallApi(t, "/files/list/"+uid61HoFileID, newKey.Id)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	test.IsEqualInt(t, uid61DecodeFileOutput(t, w).UploaderId, uid61HoNewUserID)

	w = uid61CallApi(t, "/files/list", newKey.Id, uid61Header("showFileRequests", "false"))
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var newList []models.FileApiOutput
	if err := json.Unmarshal(w.Body.Bytes(), &newList); err != nil {
		t.Fatalf("parse new list: %v", err)
	}
	found := false
	for _, f := range newList {
		if f.Id == uid61HoFileID {
			found = true
			test.IsEqualInt(t, f.UploaderId, uid61HoNewUserID)
		}
	}
	test.IsEqualBool(t, found, true)

	// The new owner can modify the file (keeping the password) and the metadata stays.
	w = uid61CallApi(t, "/files/modify", newKey.Id,
		uid61Header("id", uid61HoFileID), uid61Header("originalPassword", "true"))
	if w.Code != http.StatusOK {
		t.Fatalf("new owner modify expected 200, got %d: %s", w.Code, w.Body.String())
	}
	test.IsEqualInt(t, uid61DecodeFileOutput(t, w).UploaderId, uid61HoNewUserID)
	modified, _ := database.GetMetaDataById(uid61HoFileID)
	test.IsEqualString(t, modified.PasswordHash, "handover-preserved-password-hash")

	// The new owner is the only party that can delete the file. Deletion marks the
	// file expired and the background cleanup removes the metadata row shortly after.
	w = uid61CallApi(t, "/files/delete", newKey.Id, uid61Header("id", uid61HoFileID))
	test.IsEqualInt(t, w.Code, http.StatusOK)
	uid61WaitForMetadataGone(t, uid61HoFileID, 3*time.Second)
}

// uid61WaitForMetadataGone polls the database until the metadata row for id is removed by
// the asynchronous cleanup triggered by DeleteFile.
func uid61WaitForMetadataGone(t *testing.T, id string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, ok := database.GetMetaDataById(id); !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := database.GetMetaDataById(id); ok {
		t.Fatalf("metadata for %s was not removed after deletion within %s", id, timeout)
	}
}

// TestUid61HandoverConcurrent races the handover against many concurrent
// byte downloads and metadata reads. Every downloaded body must match the original
// payload, every metadata observation must be a complete record owned by one of the
// two users, and the atomic owner update must not clobber download counters.
func TestUid61HandoverConcurrent(t *testing.T) {
	payload := bytes.Repeat([]byte("race-concurrent-bytes-0123456789abcdef-"), 4096) // ~160 KiB
	fixture := uid61SetupHandoverFixture(t, uid61HoRaceFileID, uid61HoOldUserID, payload, 1000, 0)
	adminKey, _, _ := uid61CreateHandoverActors(t)

	const downloaders = 16
	const iterations = 4
	var downloads atomic.Int64
	var mismatchedBodies atomic.Int64
	var mixedOwners atomic.Int64
	var parseErrors atomic.Int64
	observedOwners := make(map[int]bool)
	var ownerMu sync.Mutex

	start := make(chan struct{})
	stop := make(chan struct{})
	var downloadWG, readWG sync.WaitGroup

	for i := 0; i < downloaders; i++ {
		downloadWG.Add(1)
		go func() {
			defer downloadWG.Done()
			<-start
			for j := 0; j < iterations; j++ {
				file, ok := storage.GetFile(uid61HoRaceFileID)
				if !ok {
					t.Errorf("concurrent download: file disappeared before serving")
					return
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/downloadFile?id="+uid61HoRaceFileID, nil)
				served := storage.ServeFile(file, rec, req, true, true, false, true)
				if !served {
					t.Errorf("concurrent download: ServeFile reported expiry/failure")
					return
				}
				if !bytes.Equal(rec.Body.Bytes(), fixture.payload) {
					mismatchedBodies.Add(1)
				}
				downloads.Add(1)
			}
		}()
	}

	for i := 0; i < 4; i++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			<-start
			for {
				_, r := getRecorder("/files/list/"+uid61HoRaceFileID, adminKey.Id, nil)
				rec := httptest.NewRecorder()
				Process(rec, r)
				if rec.Code == http.StatusOK {
					var out models.FileApiOutput
					if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
						parseErrors.Add(1)
					} else {
						ownerMu.Lock()
						observedOwners[out.UploaderId] = true
						ownerMu.Unlock()
						if out.UploaderId != uid61HoOldUserID && out.UploaderId != uid61HoNewUserID {
							mixedOwners.Add(1)
						}
					}
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}

	close(start)

	// Perform the handover concurrently with the download/read burst. The alias header
	// "currentOwner" is accepted as an alternative spelling of the source identity.
	w := uid61CallChangeOwner(t, adminKey.Id,
		uid61Header("id", uid61HoRaceFileID),
		uid61Header("newOwner", strconv.Itoa(uid61HoNewUserID)),
		uid61Header("currentOwner", strconv.Itoa(uid61HoOldUserID)))
	if w.Code != http.StatusOK {
		t.Fatalf("concurrent handover expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// Let readers observe a couple more iterations, then stop them.
	time.Sleep(20 * time.Millisecond)
	close(stop)
	downloadWG.Wait()
	readWG.Wait()

	if mismatchedBodies.Load() != 0 {
		t.Fatalf("%d concurrent downloads returned bytes that do not match the original payload", mismatchedBodies.Load())
	}
	if parseErrors.Load() != 0 {
		t.Fatalf("%d concurrent metadata responses could not be parsed", parseErrors.Load())
	}
	if mixedOwners.Load() != 0 {
		t.Fatalf("metadata reads observed an owner that is neither old nor new holder")
	}
	ownerMu.Lock()
	if len(observedOwners) == 0 {
		t.Fatal("no metadata reads were recorded")
	}
	ownerMu.Unlock()

	final, ok := database.GetMetaDataById(uid61HoRaceFileID)
	if !ok {
		t.Fatal("race file metadata missing after handover")
	}
	test.IsEqualInt(t, final.UserId, uid61HoNewUserID)
	expectedDownloads := int(downloads.Load())
	test.IsEqualInt(t, final.DownloadCount, expectedDownloads)
	test.IsEqualInt(t, final.DownloadsRemaining, 1000-expectedDownloads)
	test.IsEqualString(t, final.SHA1, fixture.sha1)
	test.IsEqualInt64(t, final.ExpireAt, fixture.expireAt)
}
