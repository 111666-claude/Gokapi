// Package transferlog accounts bytes that were actually transmitted to a
// download client. It wraps http.ResponseWriter so that every HTTP response
// (including individual Range responses) is measured independently.
package transferlog

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/logging"
	"github.com/forceu/gokapi/internal/models"
)

// HeaderTransferId is the response header containing the unique transfer ID,
// allowing clients to correlate their response with the owner's audit records.
const HeaderTransferId = "X-Transfer-Id"

// Tracker wraps an http.ResponseWriter and records the bytes that were
// actually written to the client for a single HTTP response.
type Tracker struct {
	http.ResponseWriter
	record        models.TransferRecord
	headerWritten bool
	writeFailed   bool
	expectedBytes int64
}

// NewTracker creates a Tracker for the given request. expectedBytes is the
// number of bytes that a complete response should consist of; the transfer is
// only considered successful if the actual count matches it.
func NewTracker(w http.ResponseWriter, r *http.Request, file models.File, expectedBytes int64) *Tracker {
	record := models.TransferRecord{
		Id:           helper.GenerateRandomString(20),
		FileId:       file.Id,
		BytesSent:    0,
		HttpStatus:   0,
		ClientId:     AnonymiseClient(logging.GetIpAddress(r)),
		ContentRange: "",
	}
	t := &Tracker{
		ResponseWriter: w,
		record:         record,
		expectedBytes:  expectedBytes,
	}
	// The header is set before WriteHeader is called, so it is present on
	// successful and failed responses alike.
	w.Header().Set(HeaderTransferId, record.Id)
	return t
}

// WriteHeader records the status code. Only 200 and 206 qualify as successful
// transfer responses.
func (t *Tracker) WriteHeader(statusCode int) {
	if !t.headerWritten {
		t.record.HttpStatus = statusCode
		t.headerWritten = true
	}
	t.ResponseWriter.WriteHeader(statusCode)
}

// Write counts the bytes handed to the client. Any short write or write error
// marks the response as incomplete, for example a disconnected client.
func (t *Tracker) Write(b []byte) (int, error) {
	if !t.headerWritten {
		// net/http implicitly sends a 200 response when Write is called first
		t.WriteHeader(http.StatusOK)
	}
	n, err := t.ResponseWriter.Write(b)
	t.record.BytesSent += int64(n)
	if err != nil || n != len(b) {
		t.writeFailed = true
	}
	return n, err
}

// Flush is forwarded if the underlying writer supports http.Flusher
func (t *Tracker) Flush() {
	if flusher, ok := t.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// ReadFrom is forwarded when the underlying writer implements io.ReaderFrom.
// This is essential because net/http's io.CopyN uses ReadFrom on the concrete
// response writer (bypassing Write), which would otherwise hide the bytes
// actually transmitted and break Range serving.
func (t *Tracker) ReadFrom(r io.Reader) (int64, error) {
	if !t.headerWritten {
		t.WriteHeader(http.StatusOK)
	}
	readerFrom, ok := t.ResponseWriter.(io.ReaderFrom)
	if !ok {
		// Fall back to copying through the tracked Write so the bytes are
		// counted. A manual loop is required because io.Copy would re-enter
		// this ReadFrom method and recurse.
		buf := make([]byte, 32*1024)
		var total int64
		for {
			nr, er := r.Read(buf)
			if nr > 0 {
				nw, ew := t.Write(buf[0:nr])
				if nw < 0 || nr < nw {
					return total, errNegativeWrite
				}
				total += int64(nw)
				if ew != nil {
					t.writeFailed = true
					return total, ew
				}
				if nr != nw {
					t.writeFailed = true
					return total, io.ErrShortWrite
				}
			}
			if er != nil {
				if er == io.EOF {
					return total, nil
				}
				t.writeFailed = true
				return total, er
			}
		}
	}
	n, err := readerFrom.ReadFrom(r)
	t.record.BytesSent += n
	// io.EOF is the normal termination of a bounded CopyN, not a failure.
	if err != nil && !errors.Is(err, io.EOF) {
		t.writeFailed = true
	}
	return n, err
}

// errNegativeWrite mirrors the sentinel used by the standard library's
// io.copyBuffer when a writer reports a negative byte count.
var errNegativeWrite = errors.New("transferlog: writer returned negative count from Write")

// Unwrap allows http.NewResponseController to access Flusher/Hijacker etc.
// of the underlying response writer.
func (t *Tracker) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}

// Finalize returns the recorded transfer and true if the response was a
// successful, complete 200/206 transfer. It returns false for zero-byte
// responses, write errors (e.g. disconnected clients), short transfers and
// any other status code (redirects, 304, errors, ...).
func (t *Tracker) Finalize() (models.TransferRecord, bool) {
	if t.writeFailed || t.record.BytesSent == 0 {
		return models.TransferRecord{}, false
	}
	if t.record.HttpStatus != http.StatusOK && t.record.HttpStatus != http.StatusPartialContent {
		return models.TransferRecord{}, false
	}
	if t.expectedBytes > 0 && t.record.BytesSent != t.expectedBytes {
		return models.TransferRecord{}, false
	}
	t.record.Timestamp = time.Now().Unix()
	t.record.ContentRange = t.Header().Get("Content-Range")
	return t.record, true
}

// ExpectedBytesForRange determines how many bytes a response should carry for
// the request. A single valid byte range results in the range length, every
// other request (no, invalid or multiple ranges) serves the complete content.
func ExpectedBytesForRange(r *http.Request, fileSize int64) int64 {
	start, end, ok := parseSingleRange(r.Header.Get("Range"), fileSize)
	if !ok {
		return fileSize
	}
	return end - start + 1
}

// parseSingleRange parses a single "bytes=start-end" Range header against the
// actual content size. It follows the same semantics as net/http's range
// handling: open-ended and suffix ranges are supported, ranges are clamped to
// the content size and malformed or multi-range headers return ok=false so
// that the caller falls back to serving the complete content.
func parseSingleRange(rangeHeader string, size int64) (start, end int64, ok bool) {
	const prefix = "bytes="
	if rangeHeader == "" || size <= 0 {
		return 0, 0, false
	}
	s, found := strings.CutPrefix(rangeHeader, prefix)
	if !found || strings.Contains(s, ",") {
		return 0, 0, false
	}
	startPart, endPart, hasDash := strings.Cut(s, "-")
	if !hasDash {
		return 0, 0, false
	}
	startPart = strings.TrimSpace(startPart)
	endPart = strings.TrimSpace(endPart)

	if startPart == "" {
		// Suffix range: "bytes=-N" means the last N bytes
		if endPart == "" {
			return 0, 0, false
		}
		suffix, err := strconv.ParseInt(endPart, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix > size {
			suffix = size
		}
		return size - suffix, size - 1, true
	}

	start, err := strconv.ParseInt(startPart, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	if endPart == "" {
		// Open-ended range: "bytes=start-"
		return start, size - 1, true
	}
	end, err = strconv.ParseInt(endPart, 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

// AnonymiseClient creates a stable, non-reversible identifier for the given
// client address. The raw address is never stored. The same address yields the
// same identifier, so repeated requests by one client can be correlated.
func AnonymiseClient(clientAddress string) string {
	mac := hmac.New(sha256.New, []byte(configuration.Get().Authentication.SaltFiles))
	_, _ = mac.Write([]byte(clientAddress))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}
