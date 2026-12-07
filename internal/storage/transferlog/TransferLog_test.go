//go:build test

package transferlog

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/test"
	"github.com/forceu/gokapi/internal/test/testconfiguration"
	"github.com/forceu/gokapi/internal/models"
	"os"
)

func TestMain(m *testing.M) {
	testconfiguration.Create(false)
	configuration.Load()
	configuration.ConnectDatabase()
	exitVal := m.Run()
	testconfiguration.Delete()
	os.Exit(exitVal)
}

func testFile() models.File {
	return models.File{Id: "auditfile1", Name: "audit.dat", SizeBytes: 10}
}

func newRequest(remoteAddr, rangeHeader string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/downloadFile?id=auditfile1", nil)
	if remoteAddr != "" {
		r.RemoteAddr = remoteAddr
	}
	if rangeHeader != "" {
		r.Header.Set("Range", rangeHeader)
	}
	return r
}

func TestTrackerRecordsFullSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	r := newRequest("192.0.2.10:1234", "")
	tracker := NewTracker(w, r, testFile(), 10)

	_, err := tracker.Write([]byte("0123456789"))
	test.IsNil(t, err)

	record, ok := tracker.Finalize()
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt64(t, record.BytesSent, 10)
	test.IsEqualInt(t, record.HttpStatus, http.StatusOK)
	test.IsEqualString(t, record.FileId, "auditfile1")
	test.IsEqualBool(t, len(record.Id) == 20, true)
	test.IsEqualBool(t, len(record.ClientId) == 16, true)
	test.IsEqualString(t, w.Header().Get(HeaderTransferId), record.Id)
}

func TestTrackerRecordsPartialContent(t *testing.T) {
	w := httptest.NewRecorder()
	r := newRequest("192.0.2.20:5555", "bytes=0-3")
	tracker := NewTracker(w, r, testFile(), 4)
	tracker.WriteHeader(http.StatusPartialContent)
	w.Header().Set("Content-Range", "bytes 0-3/10")

	_, err := tracker.Write([]byte("0123"))
	test.IsNil(t, err)

	record, ok := tracker.Finalize()
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, record.HttpStatus, http.StatusPartialContent)
	test.IsEqualInt64(t, record.BytesSent, 4)
	test.IsEqualString(t, record.ContentRange, "bytes 0-3/10")
}

func TestTrackerRejectsZeroByteResponse(t *testing.T) {
	w := httptest.NewRecorder()
	r := newRequest("192.0.2.30:1", "")
	tracker := NewTracker(w, r, testFile(), 10)
	tracker.WriteHeader(http.StatusOK)

	_, ok := tracker.Finalize()
	test.IsEqualBool(t, ok, false)
}

func TestTrackerRejectsWriteError(t *testing.T) {
	w := &failingResponseWriter{header: http.Header{}}
	r := newRequest("192.0.2.40:1", "")
	tracker := NewTracker(w, r, testFile(), 10)

	n, err := tracker.Write([]byte("0123"))
	test.IsEqualInt(t, n, 2)
	test.IsNotNil(t, err)

	_, ok := tracker.Finalize()
	test.IsEqualBool(t, ok, false)
}

func TestTrackerRejectsShortTransfer(t *testing.T) {
	w := httptest.NewRecorder()
	r := newRequest("192.0.2.50:1", "bytes=0-5")
	// Client disconnected after 4 of the expected 6 bytes
	tracker := NewTracker(w, r, testFile(), 6)
	tracker.WriteHeader(http.StatusPartialContent)
	_, err := tracker.Write([]byte("0123"))
	test.IsNil(t, err)

	_, ok := tracker.Finalize()
	test.IsEqualBool(t, ok, false)
}

func TestTrackerRejectsNonSuccessStatus(t *testing.T) {
	w := httptest.NewRecorder()
	r := newRequest("192.0.2.60:1", "")
	tracker := NewTracker(w, r, testFile(), 10)
	tracker.WriteHeader(http.StatusTemporaryRedirect)
	_, err := tracker.Write([]byte("redirect"))
	test.IsNil(t, err)

	_, ok := tracker.Finalize()
	test.IsEqualBool(t, ok, false)
}

func TestAnonymiseClient(t *testing.T) {
	id1 := AnonymiseClient("198.51.100.7")
	id2 := AnonymiseClient("198.51.100.7")
	id3 := AnonymiseClient("198.51.100.8")

	test.IsEqualBool(t, len(id1) == 16, true)
	test.IsEqualString(t, id1, id2) // stable identifier
	test.IsEqualBool(t, id1 != id3, true)
	// The raw address must never be part of the stored identifier
	test.IsEqualBool(t, id1 != "198.51.100.7", true)
}

func TestExpectedBytesForRange(t *testing.T) {
	const size int64 = 10
	cases := []struct {
		header string
		want   int64
	}{
		{"", size},
		{"bytes=0-3", 4},
		{"bytes=4-9", 6},
		{"bytes=-4", 4},
		{"bytes=5-", 5},
		{"bytes=0-99", size},  // clamped to content size
		{"bytes=15-20", size}, // out of range -> full response (416 is not emitted by ServeContent here)
		{"bytes=0-2,4-5", size},
		{"garbage", size},
	}
	for _, tc := range cases {
		r := newRequest("", tc.header)
		got := ExpectedBytesForRange(r, size)
		test.IsEqualInt64(t, got, tc.want)
	}
}

func TestTrackerMultipartRangeFallsBackToFullSize(t *testing.T) {
	// A multi-range request is served as a single multipart response by the
	// standard library. The audit layer deliberately expects the full content
	// size in this case; because the MIME wrapping adds framing bytes, the
	// response is conservatively treated as not directly attributable and is
	// not recorded as a clean per-range transfer.
	w := httptest.NewRecorder()
	r := newRequest("192.0.2.70:1", "bytes=0-2,4-5")
	expected := ExpectedBytesForRange(r, 10)
	test.IsEqualInt64(t, expected, 10)

	tracker := NewTracker(w, r, testFile(), expected)
	tracker.WriteHeader(http.StatusPartialContent)
	// Simulate the multipart framing making the response larger than the raw content
	_, err := tracker.Write([]byte("multipart framing plus 012 and 45 bytes"))
	test.IsNil(t, err)

	_, ok := tracker.Finalize()
	test.IsEqualBool(t, ok, false)
}

// failingResponseWriter simulates a client that disconnects mid-response:
// it accepts only part of the payload and then returns an error.
type failingResponseWriter struct {
	header http.Header
}

func (f *failingResponseWriter) Header() http.Header { return f.header }
func (f *failingResponseWriter) WriteHeader(int)     {}
func (f *failingResponseWriter) Write(b []byte) (int, error) {
	if len(b) <= 2 {
		return len(b), nil
	}
	return 2, errors.New("broken pipe")
}
