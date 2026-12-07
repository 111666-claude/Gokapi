package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage"
	"github.com/forceu/gokapi/internal/test"
)

func uploadApiVersionFile(t *testing.T, content, name string, userId int) models.File {
	t.Helper()
	mimeHeader := make(textproto.MIMEHeader)
	mimeHeader.Set("Content-Disposition", "form-data; name=\"file\"; filename=\""+name+"\"")
	mimeHeader.Set("Content-Type", "text/plain")
	header := multipart.FileHeader{
		Filename: name,
		Header:   mimeHeader,
		Size:     int64(len(content)),
	}
	file, err := storage.NewFile(bytes.NewReader([]byte(content)), &header, userId, models.UploadParameters{
		UnlimitedTime:     true,
		UnlimitedDownload: true,
		MaxMemory:         10,
	})
	test.IsNil(t, err)
	return file
}

// TestFileVersionEndpoints verifies the version listing and restore API endpoints,
// including header validation, error handling and the resulting version sequence
func TestFileVersionEndpoints(t *testing.T) {
	originalMaxVersions := configuration.Get().MaxFileVersions
	configuration.Get().MaxFileVersions = 3
	defer func() { configuration.Get().MaxFileVersions = originalMaxVersions }()

	target := uploadApiVersionFile(t, "version-api-content-a", "target.txt", idUser)
	newContent := uploadApiVersionFile(t, "version-api-content-b", "new.txt", idUser)
	defer database.DeleteMetaData(target.Id)
	defer database.DeleteMetaData(newContent.Id)

	replaceKey := testAuthorisation(t, "/files/replace", models.ApiPermReplace)
	viewKey := testAuthorisation(t, "/files/versions", models.ApiPermView)
	restoreKey := testAuthorisation(t, "/files/restoreVersion", models.ApiPermReplace)

	// Before any replacement, only the current version is listed
	w, r := getRecorder("/files/versions", viewKey.Id, []test.Header{{}, {Name: "id", Value: target.Id}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var versions []models.VersionInfo
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &versions))
	test.IsEqualInt(t, len(versions), 1)
	test.IsEqualInt(t, versions[0].Version, 1)
	test.IsEqualString(t, versions[0].Name, "target.txt")

	// Missing required headers
	w, r = getRecorder("/files/versions", viewKey.Id, []test.Header{{}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)
	w, r = getRecorder("/files/restoreVersion", restoreKey.Id, []test.Header{{}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)

	// Restoring without any versions fails
	w, r = getRecorder("/files/restoreVersion", restoreKey.Id, []test.Header{
		{}, {Name: "id", Value: target.Id}, {Name: "version", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)

	// Invalid version header type
	w, r = getRecorder("/files/restoreVersion", restoreKey.Id, []test.Header{
		{}, {Name: "id", Value: target.Id}, {Name: "version", Value: "notanint"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)

	// Unknown file id
	w, r = getRecorder("/files/versions", viewKey.Id, []test.Header{{}, {Name: "id", Value: "unknown"}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusNotFound)

	// Perform a replacement through the API to create a version
	testReplaceFileCall(t, replaceKey, target.Id, newContent.Id, false, http.StatusOK, "")

	w, r = getRecorder("/files/versions", viewKey.Id, []test.Header{{}, {Name: "id", Value: target.Id}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &versions))
	test.IsEqualInt(t, len(versions), 2)
	test.IsEqualString(t, versions[0].Name, "target.txt")
	test.IsEqualString(t, versions[1].Name, "new.txt")

	// Restore version 1 through the API: history becomes A, B and A is current again
	w, r = getRecorder("/files/restoreVersion", restoreKey.Id, []test.Header{
		{}, {Name: "id", Value: target.Id}, {Name: "version", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var restored models.FileApiOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &restored))
	test.IsEqualString(t, restored.Id, target.Id)
	test.IsEqualString(t, restored.Name, "target.txt")

	w, r = getRecorder("/files/versions", viewKey.Id, []test.Header{{}, {Name: "id", Value: target.Id}})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &versions))
	test.IsEqualInt(t, len(versions), 3)
	test.IsEqualString(t, versions[0].Name, "target.txt")
	test.IsEqualString(t, versions[1].Name, "new.txt")
	test.IsEqualString(t, versions[2].Name, "target.txt")

	// Restoring a non-existing version number fails
	w, r = getRecorder("/files/restoreVersion", restoreKey.Id, []test.Header{
		{}, {Name: "id", Value: target.Id}, {Name: "version", Value: "42"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)

	// A key without replace permission cannot restore
	otherUserKey := generateNewKey(false, idUser, "", "")
	w, r = getRecorder("/files/restoreVersion", otherUserKey.Id, []test.Header{
		{}, {Name: "id", Value: target.Id}, {Name: "version", Value: "1"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)

	// The public link still serves complete content after the operations
	current, ok := storage.GetFile(target.Id)
	test.IsEqualBool(t, ok, true)
	current.UnlimitedDownloads = true
	serveRecorder := httptest.NewRecorder()
	serveRequest := httptest.NewRequest("GET", "/", nil)
	storage.ServeFile(current, serveRecorder, serveRequest, true, false, false, false)
	body, err := io.ReadAll(serveRecorder.Result().Body)
	test.IsNil(t, err)
	test.IsEqualString(t, string(body), "version-api-content-a")
}
