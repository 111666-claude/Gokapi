//go:build test

package storage

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// createAuditTestFile creates a 10-byte local file with unlimited downloads and time,
// owned by user 77, and returns its metadata.
func createAuditTestFile(t *testing.T) models.File {
	t.Helper()
	content := []byte("0123456789") // exactly 10 bytes
	header, request := createRawTestFile(content)
	request.UnlimitedDownload = true
	request.UnlimitedTime = true
	request.AllowedDownloads = 0
	file, err := NewFile(bytes.NewReader(content), &header, 77, request)
	test.IsNil(t, err)
	file.UnlimitedDownloads = true
	file.UnlimitedTime = true
	database.SaveMetaData(file)
	return file
}

// TestServeFileTransferAudit verifies the complete audit scenario:
// two successful Range responses (4 bytes + 6 bytes, each 206) are recorded
// per response, a failed/incomplete response is not recorded, and the
// original DownloadCount semantics are unchanged.
func TestServeFileTransferAudit(t *testing.T) {
	file := createAuditTestFile(t)
	t.Cleanup(func() {
		database.DeleteTransferRecords(file.Id)
		database.DeleteMetaData(file.Id)
	})
	test.IsEqualInt(t, database.CountTransferRecords(file.Id), 0)

	// --- First successful segment: bytes 0-3 (4 bytes, 206) ---
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.5:4000"
	r.Header.Set("Range", "bytes=0-3")
	w := httptest.NewRecorder()
	ok := ServeFile(file, w, r, true, false, false, false)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, w.Result().StatusCode, http.StatusPartialContent)
	body, err := io.ReadAll(w.Result().Body)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(body), 4)
	test.IsEqualString(t, string(body), "0123")
	firstTransferId := w.Header().Get("X-Transfer-Id")
	test.IsEqualBool(t, firstTransferId != "", true)

	records := database.GetTransferRecords(file.Id)
	test.IsEqualInt(t, len(records), 1)
	test.IsEqualString(t, records[0].Id, firstTransferId)
	test.IsEqualInt64(t, records[0].BytesSent, 4)
	test.IsEqualInt(t, records[0].HttpStatus, http.StatusPartialContent)
	test.IsEqualBool(t, len(records[0].ClientId) == 16, true)
	test.IsEqualString(t, records[0].ContentRange, "bytes 0-3/10")

	// --- Second successful segment: bytes 4-9 (6 bytes, 206) ---
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.5:4001"
	r.Header.Set("Range", "bytes=4-9")
	w = httptest.NewRecorder()
	ok = ServeFile(file, w, r, true, false, false, false)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, w.Result().StatusCode, http.StatusPartialContent)
	body, err = io.ReadAll(w.Result().Body)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(body), 6)
	test.IsEqualString(t, string(body), "456789")
	secondTransferId := w.Header().Get("X-Transfer-Id")
	test.IsEqualBool(t, secondTransferId != firstTransferId, true)

	records = database.GetTransferRecords(file.Id)
	test.IsEqualInt(t, len(records), 2)
	// Newest first: the 6-byte response is the first entry
	test.IsEqualInt64(t, records[0].BytesSent, 6)
	test.IsEqualInt(t, records[0].HttpStatus, http.StatusPartialContent)
	test.IsEqualString(t, records[0].ContentRange, "bytes 4-9/10")
	test.IsEqualInt64(t, records[1].BytesSent, 4)
	// Both requests come from the same anonymised client
	test.IsEqualString(t, records[0].ClientId, records[1].ClientId)
	// The recorded bytes match what was actually transmitted
	test.IsEqualInt64(t, records[0].BytesSent+records[1].BytesSent, 10)

	// --- One failed response: a client that disconnects mid-transfer is not recorded ---
	failingW := newFailingRecorder(3) // accepts 3 of the 10 bytes then fails
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "198.51.100.66:9000"
	ok = ServeFile(file, failingW, r, true, false, false, false)
	test.IsEqualBool(t, ok, true)

	records = database.GetTransferRecords(file.Id)
	test.IsEqualInt(t, len(records), 2)
	if len(records) != 2 {
		t.Fatal("incomplete transfer must not be recorded")
	}

	// --- A complete 200 download is recorded as a third success ---
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "198.51.100.77:9000"
	w = httptest.NewRecorder()
	ok = ServeFile(file, w, r, true, false, false, false)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, w.Result().StatusCode, http.StatusOK)
	body, err = io.ReadAll(w.Result().Body)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(body), 10)
	records = database.GetTransferRecords(file.Id)
	test.IsEqualInt(t, len(records), 3)
	test.IsEqualInt64(t, records[0].BytesSent, 10)
	test.IsEqualInt(t, records[0].HttpStatus, http.StatusOK)
	test.IsEqualBool(t, records[0].ContentRange == "", true)

	// The DownloadCount was never increased in this test (increaseCounter=false),
	// so the original download-count semantics stay independent of transfer records.
	stored, ok := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, stored.DownloadCount, 0)
}

// TestServeFileTransferAuditCounterIncreased verifies that increasing the
// download counter still works while transfer records are kept separately.
func TestServeFileTransferAuditCounterIncreased(t *testing.T) {
	content := []byte("abcdefghij") // 10 bytes
	header, request := createRawTestFile(content)
	request.UnlimitedDownload = true
	request.UnlimitedTime = true
	file, err := NewFile(bytes.NewReader(content), &header, 77, request)
	test.IsNil(t, err)
	t.Cleanup(func() {
		database.DeleteTransferRecords(file.Id)
		database.DeleteMetaData(file.Id)
	})

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	ServeFile(file, w, r, true, true, false, false)
	test.IsEqualInt(t, w.Result().StatusCode, http.StatusOK)

	stored, ok := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, stored.DownloadCount, 1)
	records := database.GetTransferRecords(file.Id)
	test.IsEqualInt(t, len(records), 1)
	test.IsEqualInt64(t, records[0].BytesSent, 10)
}

// failingRecorder is an http.ResponseWriter that accepts at most acceptBytes
// successful bytes, then returns a broken-pipe error on further writes. It
// simulates a client disconnecting while the server is still streaming.
type failingRecorder struct {
	header      http.Header
	written     int
	acceptBytes int
	status      int
}

func newFailingRecorder(acceptBytes int) *failingRecorder {
	return &failingRecorder{header: http.Header{}, acceptBytes: acceptBytes}
}

func (f *failingRecorder) Header() http.Header { return f.header }

func (f *failingRecorder) WriteHeader(statusCode int) { f.status = statusCode }

func (f *failingRecorder) Write(b []byte) (int, error) {
	remaining := f.acceptBytes - f.written
	if remaining <= 0 {
		return 0, errors.New("broken pipe")
	}
	if len(b) > remaining {
		f.written += remaining
		return remaining, errors.New("broken pipe")
	}
	f.written += len(b)
	return len(b), nil
}
