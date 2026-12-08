//go:build test

package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/receipt"
	"github.com/forceu/gokapi/internal/test"
)

// receiptScenario sets up one File Request owned by admin user idAdmin with
// a guest upload key (the key embedded in the public upload URL) and a
// separate owner key with PERM_MANAGE_FILE_REQUESTS used to revoke the
// request through the management API.
type receiptScenario struct {
	t          *testing.T
	requestID  string
	guestKeyID string
	ownerKeyID string
}

func setupReceiptScenario(t *testing.T) *receiptScenario {
	t.Helper()
	s := &receiptScenario{
		t:          t,
		requestID:  "rctreq" + helper.GenerateRandomString(14),
		guestKeyID: "rctguest" + helper.GenerateRandomString(18),
		ownerKeyID: "rctowner" + helper.GenerateRandomString(18),
	}
	// Unlimited files/size/time so the scenario focuses on receipts rather
	// than quota enforcement.
	fr := models.FileRequest{
		Id:           s.requestID,
		UserId:       idAdmin,
		MaxFiles:     0,
		MaxSize:      0,
		Expiry:       0,
		CreationDate: time.Now().Unix(),
		Name:         "Receipt visibility scenario",
		ApiKey:       s.guestKeyID,
	}
	database.SaveFileRequest(fr)
	database.SaveApiKey(models.ApiKey{
		Id:              s.guestKeyID,
		PublicId:        s.guestKeyID + "pub",
		FriendlyName:    "Receipt scenario guest upload key",
		Permissions:     models.ApiPermNone,
		UserId:          idAdmin,
		UploadRequestId: s.requestID,
	})
	database.SaveApiKey(models.ApiKey{
		Id:           s.ownerKeyID,
		PublicId:     s.ownerKeyID + "pub",
		FriendlyName: "Receipt scenario owner key",
		Permissions:  models.ApiPermManageFileRequests,
		UserId:       idAdmin,
	})
	return s
}

func receiptDo(t *testing.T, method, target string, headers map[string]string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, body)
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	Process(w, r)
	return w
}

type receiptUploadResult struct {
	uuid       string
	receipt    string
	receiptURL string
	status     string
	fileID     string
	fileName   string
	code       int
	body       string
}

// uploadVisitor runs the real public upload flow (reserve -> chunk add ->
// blocking complete) through api.Process and returns the receipt data.
func (s *receiptScenario) uploadVisitor(label, filename string, content []byte) receiptUploadResult {
	t := s.t
	result := receiptUploadResult{}

	w := receiptDo(t, http.MethodPost, "/api/uploadrequest/chunk/reserve", map[string]string{
		"apikey": s.guestKeyID,
		"id":     s.requestID,
	}, nil, "")
	result.code = w.Code
	result.body = w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("[%s] reserve failed: status %d body %s", label, w.Code, w.Body.String())
	}
	var reserve struct {
		Result string `json:"Result"`
		UUID   string `json:"Uuid"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reserve); err != nil {
		t.Fatalf("[%s] invalid reserve response: %v", label, err)
	}
	result.uuid = reserve.UUID
	if len(result.uuid) < 10 {
		t.Fatalf("[%s] reserve returned invalid uuid %q", label, result.uuid)
	}

	var chunkBody bytes.Buffer
	mw := multipart.NewWriter(&chunkBody)
	if err := mw.WriteField("uuid", result.uuid); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("filesize", strconv.Itoa(len(content))); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("offset", "0"); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("file", "chunk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	w = receiptDo(t, http.MethodPost, "/api/uploadrequest/chunk/add", map[string]string{
		"apikey":        s.guestKeyID,
		"fileRequestId": s.requestID,
	}, &chunkBody, mw.FormDataContentType())
	if w.Code != http.StatusOK {
		t.Fatalf("[%s] chunk add failed: status %d body %s", label, w.Code, w.Body.String())
	}

	result = s.complete(label, filename, content, result.uuid)
	return result
}

// complete sends the completion request; it is shared by the initial upload
// and the disconnect-retry replay.
func (s *receiptScenario) complete(label, filename string, content []byte, uuid string) receiptUploadResult {
	t := s.t
	w := receiptDo(t, http.MethodPost, "/api/uploadrequest/chunk/complete", map[string]string{
		"apikey":        s.guestKeyID,
		"uuid":          uuid,
		"fileRequestId": s.requestID,
		"filename":      "base64:" + base64.StdEncoding.EncodeToString([]byte(filename)),
		"filesize":      strconv.Itoa(len(content)),
		"contenttype":   "text/plain",
	}, nil, "")

	result := receiptUploadResult{code: w.Code, body: w.Body.String(), uuid: uuid}
	if w.Code != http.StatusOK {
		t.Fatalf("[%s] complete failed: status %d body %s", label, w.Code, w.Body.String())
	}
	var response fileRequestCompleteResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("[%s] invalid complete response: %v body %s", label, err, w.Body.String())
	}
	result.receipt = response.Receipt
	result.receiptURL = response.ReceiptURL
	result.status = response.Status
	result.fileID = response.FileInfo.Id
	result.fileName = response.FileInfo.Name
	if result.receipt == "" {
		t.Fatalf("[%s] complete response did not include a receipt: %s", label, w.Body.String())
	}
	if result.fileID == "" {
		t.Fatalf("[%s] complete response did not include file identity", label)
	}
	return result
}

func queryReceipt(t *testing.T, token string, viaQuery bool) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/uploadrequest/receipt"
	headers := map[string]string{}
	if viaQuery {
		target += "?receipt=" + urlQueryEscape(token)
	} else {
		headers["receipt"] = token
	}
	return receiptDo(t, http.MethodGet, target, headers, nil, "")
}

func urlQueryEscape(value string) string {
	return strings.NewReplacer("+", "%2B", "/", "%2F", "=", "%3D").Replace(value)
}

// TestFileRequestReceiptTwoVisitorsRetryRevocation is the end-to-end
// visibility check required by the feature: two independent visitors upload
// to the same File Request, one completion is retried after a simulated
// disconnect, and the owner then revokes the request. It verifies that each
// receipt only exposes its own submission and that revocation invalidates
// every receipt immediately.
func TestFileRequestReceiptTwoVisitorsRetryRevocation(t *testing.T) {
	s := setupReceiptScenario(t)

	const (
		nameA    = "visitor-a-alpha-materials.txt"
		nameB    = "visitor-b-beta-confidential.txt"
		contentA = "Visitor A submission: alpha receipt visibility data\n"
		contentB = "Visitor B submission: beta confidential data, must never be shown to A\n"
	)

	// --- Two visitors, each completing one submission ---------------------
	resA := s.uploadVisitor("visitorA", nameA, []byte(contentA))
	resB := s.uploadVisitor("visitorB", nameB, []byte(contentB))

	test.IsEqualString(t, resA.status, receipt.StatusCompleted)
	test.IsEqualString(t, resB.status, receipt.StatusCompleted)
	test.IsNotEqualString(t, resA.receipt, resB.receipt)
	test.IsNotEqualString(t, resA.fileID, resB.fileID)
	if len(resA.receipt) < 32 || len(resB.receipt) < 32 {
		t.Fatal("receipt tokens must be long, opaque random strings")
	}
	if !strings.HasSuffix(resA.receiptURL, "/receipt?r="+resA.receipt) {
		t.Errorf("receipt URL mismatch: %s", resA.receiptURL)
	}

	// --- Visitor A queries its receipt via the header channel -------------
	w := queryReceipt(t, resA.receipt, false)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var statusA receiptStatusOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &statusA))
	test.IsEqualString(t, statusA.Status, receipt.StatusCompleted)
	test.IsEqualString(t, statusA.Receipt, resA.receipt)
	test.IsEqualString(t, statusA.FileID, resA.fileID)
	test.IsEqualString(t, statusA.FileName, nameA)
	test.IsEqualString(t, statusA.FileRequestID, s.requestID)
	bodyA := w.Body.String()
	if strings.Contains(bodyA, nameB) {
		t.Error("visitor A receipt response leaked visitor B filename")
	}
	if strings.Contains(bodyA, resB.fileID) {
		t.Error("visitor A receipt response leaked visitor B file identity")
	}

	// --- Visitor B queries its receipt via the query-parameter channel ----
	w = queryReceipt(t, resB.receipt, true)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var statusB receiptStatusOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &statusB))
	test.IsEqualString(t, statusB.Status, receipt.StatusCompleted)
	test.IsEqualString(t, statusB.FileID, resB.fileID)
	test.IsEqualString(t, statusB.FileName, nameB)
	bodyB := w.Body.String()
	if strings.Contains(bodyB, nameA) {
		t.Error("visitor B receipt response leaked visitor A filename")
	}
	if strings.Contains(bodyB, resA.fileID) {
		t.Error("visitor B receipt response leaked visitor A file identity")
	}

	// The receipt endpoint must work without any API key / session.
	if strings.Contains(bodyA, "Unauthorized") {
		t.Error("receipt query must not require an API key")
	}

	// --- Enumeration / guessing cannot reveal anything -------------------
	for i := 0; i < 5; i++ {
		guess := receipt.NewToken()
		w = queryReceipt(t, guess, false)
		test.IsEqualInt(t, w.Code, http.StatusNotFound)
		guessBody := w.Body.String()
		if strings.Contains(guessBody, nameA) || strings.Contains(guessBody, nameB) {
			t.Errorf("guessed receipt response leaked a filename: %s", guessBody)
		}
		var errResp struct {
			Result    string `json:"Result"`
			ErrorCode int    `json:"ErrorCode"`
		}
		test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		test.IsEqualString(t, errResp.Result, "error")
	}
	// An empty token is a client error, not a data leak.
	w = receiptDo(t, http.MethodGet, "/api/uploadrequest/receipt", nil, nil, "")
	test.IsEqualInt(t, w.Code, http.StatusBadRequest)

	// The guest upload key is scoped to the file-request upload endpoints
	// and must not grant the owner's file list or request management.
	w = receiptDo(t, http.MethodGet, "/api/files/list", map[string]string{"apikey": s.guestKeyID}, nil, "")
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)
	w = receiptDo(t, http.MethodGet, "/api/uploadrequest/list", map[string]string{"apikey": s.guestKeyID}, nil, "")
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)

	// --- One disconnect retry: identical completion request ---------------
	retry := s.complete("visitorA-retry", nameA, []byte(contentA), resA.uuid)
	test.IsEqualString(t, retry.receipt, resA.receipt) // same receipt
	test.IsEqualString(t, retry.fileID, resA.fileID)   // same file identity

	// The retry must not have created a second file for the same submission.
	fileCountA := 0
	for _, file := range database.GetAllMetadata() {
		if file.UploadRequestId == s.requestID && file.Name == nameA {
			fileCountA++
		}
	}
	test.IsEqualInt(t, fileCountA, 1)

	// The receipt still reports the same completed identity after the retry.
	w = queryReceipt(t, resA.receipt, false)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &statusA))
	test.IsEqualString(t, statusA.Status, receipt.StatusCompleted)
	test.IsEqualString(t, statusA.FileID, resA.fileID)

	// --- Owner revokes (deletes) the File Request -------------------------
	w = receiptDo(t, http.MethodPost, "/api/uploadrequest/delete", map[string]string{
		"apikey": s.ownerKeyID,
		"id":     s.requestID,
	}, nil, "")
	test.IsEqualInt(t, w.Code, http.StatusOK)
	test.ResponseBodyIs(t, w, `{"result":"OK"}`)

	// The request and its guest key are gone.
	_, requestExists := database.GetFileRequest(s.requestID)
	test.IsEqualBool(t, requestExists, false)
	_, guestKeyExists := database.GetApiKey(s.guestKeyID)
	test.IsEqualBool(t, guestKeyExists, false)

	// Both receipts are immediately invalid; generic 404, no filename leak.
	for _, token := range []string{resA.receipt, resB.receipt} {
		w = queryReceipt(t, token, false)
		test.IsEqualInt(t, w.Code, http.StatusNotFound)
		revokedBody := w.Body.String()
		if strings.Contains(revokedBody, nameA) || strings.Contains(revokedBody, nameB) {
			t.Errorf("revoked receipt response leaked a filename: %s", revokedBody)
		}
	}

	// The visitor upload key no longer works for new uploads either.
	w = receiptDo(t, http.MethodPost, "/api/uploadrequest/chunk/reserve", map[string]string{
		"apikey": s.guestKeyID,
		"id":     s.requestID,
	}, nil, "")
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)
}

// TestFileRequestReceiptRevocationIsScoped verifies that revoking one
// request only invalidates that request's receipts; receipts of another
// request keep working.
func TestFileRequestReceiptRevocationIsScoped(t *testing.T) {
	revoked := setupReceiptScenario(t)
	other := setupReceiptScenario(t)

	resRevoked := revoked.uploadVisitor("revoked", "revoked-request-file.txt", []byte("to be revoked\n"))
	resOther := other.uploadVisitor("other", "other-request-file.txt", []byte("must stay visible\n"))

	w := queryReceipt(t, resOther.receipt, false)
	test.IsEqualInt(t, w.Code, http.StatusOK)

	// Revoke only the first request via the management API (the same path
	// the owner UI uses).
	w = receiptDo(t, http.MethodPost, "/api/uploadrequest/delete", map[string]string{
		"apikey": revoked.ownerKeyID,
		"id":     revoked.requestID,
	}, nil, "")
	test.IsEqualInt(t, w.Code, http.StatusOK)

	w = queryReceipt(t, resRevoked.receipt, false)
	test.IsEqualInt(t, w.Code, http.StatusNotFound)

	w = queryReceipt(t, resOther.receipt, false)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var status receiptStatusOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &status))
	test.IsEqualString(t, status.Status, receipt.StatusCompleted)
	test.IsEqualString(t, status.FileName, "other-request-file.txt")
	test.IsEqualString(t, status.FileID, resOther.fileID)
}

// TestReceiptStatusStates covers the failed/expired/pending state mapping and
// the handler behaviour for receipts whose request no longer exists.
func TestReceiptStatusStates(t *testing.T) {
	now := time.Now().Unix()

	// Pure state mapping.
	test.IsEqualString(t, resolveReceiptStatus(receipt.Receipt{Status: receipt.StatusPending}, true, now), receipt.StatusPending)
	test.IsEqualString(t, resolveReceiptStatus(receipt.Receipt{Status: receipt.StatusCompleted}, true, now), receipt.StatusCompleted)
	test.IsEqualString(t, resolveReceiptStatus(receipt.Receipt{Status: receipt.StatusCompleted}, false, now), receipt.StatusExpired)
	test.IsEqualString(t, resolveReceiptStatus(receipt.Receipt{Status: receipt.StatusFailed}, true, now), receipt.StatusFailed)
	test.IsEqualString(t, resolveReceiptStatus(receipt.Receipt{Status: receipt.StatusCompleted, ExpiresAt: now - 1}, true, now), receipt.StatusExpired)

	// A stored failed receipt is reported as failed through the API. The
	// referenced File Request must exist, otherwise the handler treats the
	// receipt as revoked/invalid (defense in depth).
	stateRequestID := "req-state-failed-" + helper.GenerateRandomString(10)
	database.SaveFileRequest(models.FileRequest{
		Id: stateRequestID, UserId: idAdmin, CreationDate: now, Name: "state test",
	})
	rec := receipt.CreateOrGet(stateRequestID, "uuid-state-failed-0001")
	receipt.MarkFailed(rec.Token, "simulated finalisation failure")
	w := queryReceipt(t, rec.Token, false)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var status receiptStatusOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &status))
	test.IsEqualString(t, status.Status, receipt.StatusFailed)
	if strings.Contains(w.Body.String(), "simulated finalisation failure") {
		t.Error("internal failure details must not be exposed to receipt holders")
	}

	// A receipt pointing at a request that does not exist is invalid (404),
	// matching the revocation behaviour even if store invalidation was missed.
	ghost := receipt.CreateOrGet("req-does-not-exist", "uuid-ghost-0000000001")
	w = queryReceipt(t, ghost.Token, false)
	test.IsEqualInt(t, w.Code, http.StatusNotFound)
}
