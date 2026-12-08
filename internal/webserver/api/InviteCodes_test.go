//go:build test

package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/chunking/chunkreservation"
	"github.com/forceu/gokapi/internal/storage/filerequest"
	"github.com/forceu/gokapi/internal/storage/invitecode"
	"github.com/forceu/gokapi/internal/test"
)

// --- helpers ---------------------------------------------------------------

func newInviteOwnerKey(t *testing.T) models.ApiKey {
	t.Helper()
	key := generateNewKey(false, idAdmin, "InviteCodeTestOwner", "")
	key.GrantPermission(models.ApiPermManageFileRequests)
	database.SaveApiKey(key)
	t.Cleanup(func() { database.DeleteApiKey(key.Id) })
	return key
}

func inviteHeaders(apikey string, extra ...test.Header) []test.Header {
	h := []test.Header{{Name: "apikey", Value: apikey}}
	return append(h, extra...)
}

func createInviteRequest(t *testing.T, ownerKey models.ApiKey, maxFiles int) models.FileRequest {
	t.Helper()
	headers := inviteHeaders(ownerKey.Id,
		test.Header{Name: "id", Value: ""},
		test.Header{Name: "name", Value: "Invite Test Request"},
	)
	if maxFiles > 0 {
		headers = append(headers, test.Header{Name: "maxfiles", Value: strconv.Itoa(maxFiles)})
	}
	w, r := test.GetRecorder("POST", "/api/uploadrequest/save", nil, headers, nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var fr models.FileRequest
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &fr))
	test.IsNotEmpty(t, fr.Id)
	test.IsNotEmpty(t, fr.ApiKey)
	t.Cleanup(func() {
		stored, ok := database.GetFileRequest(fr.Id)
		if ok {
			filerequest.Delete(stored)
		}
	})
	return fr
}

func createInviteCodesAPI(t *testing.T, ownerKey string, requestId string, count int) []models.InviteCode {
	t.Helper()
	headers := inviteHeaders(ownerKey, test.Header{Name: "id", Value: requestId})
	if count > 0 {
		headers = append(headers, test.Header{Name: "count", Value: strconv.Itoa(count)})
	}
	w, r := test.GetRecorder("POST", "/api/uploadrequest/codes/create", nil, headers, nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var resp struct {
		Result string              `json:"Result"`
		Codes  []models.InviteCode `json:"Codes"`
	}
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &resp))
	test.IsEqualString(t, resp.Result, "OK")
	return resp.Codes
}

func listInviteCodesAPI(t *testing.T, ownerKey string, requestId string) []models.InviteCode {
	t.Helper()
	w, r := test.GetRecorder("POST", "/api/uploadrequest/codes/list", nil,
		inviteHeaders(ownerKey, test.Header{Name: "id", Value: requestId}), nil)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var resp struct {
		Codes []models.InviteCode `json:"Codes"`
	}
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp.Codes
}

func revokeInviteCodeAPI(t *testing.T, ownerKey string, requestId, codeId, secret string) (int, models.InviteCode) {
	t.Helper()
	headers := inviteHeaders(ownerKey, test.Header{Name: "id", Value: requestId})
	if codeId != "" {
		headers = append(headers, test.Header{Name: "codeid", Value: codeId})
	}
	if secret != "" {
		headers = append(headers, test.Header{Name: "code", Value: secret})
	}
	w, r := test.GetRecorder("POST", "/api/uploadrequest/codes/revoke", nil, headers, nil)
	Process(w, r)
	var resp struct {
		Code models.InviteCode `json:"Code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp.Code
}

// reserveInvite calls the reserve endpoint and returns status, UUID and raw body
func reserveInvite(t *testing.T, frKey, requestId, code string) (int, string) {
	t.Helper()
	headers := inviteHeaders(frKey, test.Header{Name: "id", Value: requestId})
	if code != "" {
		headers = append(headers, test.Header{Name: "invitecode", Value: code})
	}
	w, r := test.GetRecorder("POST", "/api/uploadrequest/chunk/reserve", nil, headers, nil)
	Process(w, r)
	var resp struct {
		Uuid string `json:"Uuid"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp.Uuid
}

func uploadInviteChunk(t *testing.T, frKey, requestId, uuid, filename string, content []byte) {
	t.Helper()
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	test.IsNil(t, mw.WriteField("filesize", strconv.Itoa(len(content))))
	test.IsNil(t, mw.WriteField("offset", "0"))
	test.IsNil(t, mw.WriteField("uuid", uuid))
	part, err := mw.CreateFormFile("file", filename)
	test.IsNil(t, err)
	_, err = part.Write(content)
	test.IsNil(t, err)
	test.IsNil(t, mw.Close())

	w, r := test.GetRecorder("POST", "/api/uploadrequest/chunk/add", nil,
		inviteHeaders(frKey,
			test.Header{Name: "fileRequestId", Value: requestId},
			test.Header{Name: "Content-Type", Value: mw.FormDataContentType()},
		), body)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
}

func completeInviteChunk(t *testing.T, frKey, requestId, uuid, filename string, size int64) int {
	t.Helper()
	w, r := test.GetRecorder("POST", "/api/uploadrequest/chunk/complete", nil,
		inviteHeaders(frKey,
			test.Header{Name: "uuid", Value: uuid},
			test.Header{Name: "filename", Value: filename},
			test.Header{Name: "fileRequestId", Value: requestId},
			test.Header{Name: "filesize", Value: strconv.FormatInt(size, 10)},
			test.Header{Name: "contenttype", Value: "text/plain"},
		), nil)
	Process(w, r)
	return w.Code
}

func fullInviteUpload(t *testing.T, fr models.FileRequest, code, filename string, content []byte) {
	t.Helper()
	status, uuid := reserveInvite(t, fr.ApiKey, fr.Id, code)
	test.IsEqualInt(t, status, http.StatusOK)
	test.IsNotEmpty(t, uuid)
	uploadInviteChunk(t, fr.ApiKey, fr.Id, uuid, filename, content)
	status = completeInviteChunk(t, fr.ApiKey, fr.Id, uuid, filename, int64(len(content)))
	test.IsEqualInt(t, status, http.StatusOK)
}

func findCode(t *testing.T, codes []models.InviteCode, secret string) models.InviteCode {
	t.Helper()
	for _, c := range codes {
		if c.Code == invitecode.NormalizeSecret(secret) {
			return c
		}
	}
	t.Fatalf("code %q not found in %+v", secret, codes)
	return models.InviteCode{}
}

func refreshRequest(t *testing.T, id string) models.FileRequest {
	t.Helper()
	fr, ok := filerequest.Get(id)
	test.IsEqualBool(t, ok, true)
	return fr
}

// --- tests -----------------------------------------------------------------

// TestInviteCodeTwoCodes verifies that two codes each allow exactly one
// successful submission and end up in state "used", while the request counts
// exactly the uploaded files.
func TestInviteCodeTwoCodes(t *testing.T) {
	owner := newInviteOwnerKey(t)
	fr := createInviteRequest(t, owner, 10)
	codes := createInviteCodesAPI(t, owner.Id, fr.Id, 2)
	test.IsEqualInt(t, len(codes), 2)
	for _, c := range codes {
		test.IsEqualString(t, c.StateString(), "unused")
	}

	fullInviteUpload(t, fr, codes[0].Code, "invite-one.txt", []byte("content-of-file-one"))
	fr = refreshRequest(t, fr.Id)
	test.IsEqualInt(t, fr.UploadedFiles, 1)

	listed := listInviteCodesAPI(t, owner.Id, fr.Id)
	test.IsEqualString(t, findCode(t, listed, codes[0].Code).StateString(), "used")
	test.IsEqualString(t, findCode(t, listed, codes[1].Code).StateString(), "unused")

	fullInviteUpload(t, fr, codes[1].Code, "invite-two.txt", []byte("content-of-file-two-longer"))
	fr = refreshRequest(t, fr.Id)
	test.IsEqualInt(t, fr.UploadedFiles, 2)

	listed = listInviteCodesAPI(t, owner.Id, fr.Id)
	test.IsEqualString(t, findCode(t, listed, codes[0].Code).StateString(), "used")
	test.IsEqualString(t, findCode(t, listed, codes[1].Code).StateString(), "used")

	// A used code cannot be reserved again.
	status, _ := reserveInvite(t, fr.ApiKey, fr.Id, codes[0].Code)
	test.IsEqualInt(t, status, http.StatusConflict)
}

// TestInviteCodeConcurrentSameCode verifies that concurrent reservations with
// the same code result in exactly one winner; the winner completes the upload
// and the code is consumed once.
func TestInviteCodeConcurrentSameCode(t *testing.T) {
	owner := newInviteOwnerKey(t)
	fr := createInviteRequest(t, owner, 10)
	codes := createInviteCodesAPI(t, owner.Id, fr.Id, 1)
	secret := codes[0].Code

	const goroutines = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	winnerUuid := ""
	statuses := make([]int, goroutines)
	uuids := make([]string, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			status, uuid := reserveInvite(t, fr.ApiKey, fr.Id, secret)
			mu.Lock()
			statuses[i] = status
			uuids[i] = uuid
			if status == http.StatusOK {
				successes++
				winnerUuid = uuid
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	test.IsEqualInt(t, successes, 1)
	test.IsNotEmpty(t, winnerUuid)
	for _, status := range statuses {
		test.IsEqualBool(t, status == http.StatusOK || status == http.StatusConflict, true)
	}

	// The single winner finishes its submission.
	content := []byte("concurrent-winner-content")
	uploadInviteChunk(t, fr.ApiKey, fr.Id, winnerUuid, "concurrent.txt", content)
	test.IsEqualInt(t, completeInviteChunk(t, fr.ApiKey, fr.Id, winnerUuid, "concurrent.txt", int64(len(content))), http.StatusOK)

	fr = refreshRequest(t, fr.Id)
	test.IsEqualInt(t, fr.UploadedFiles, 1)
	listed := listInviteCodesAPI(t, owner.Id, fr.Id)
	test.IsEqualString(t, findCode(t, listed, secret).StateString(), "used")
}

// TestInviteCodeFailureRetry verifies that a failed completion releases the
// code (and its slot) so the same code can be used on a retry, after which it
// is consumed.
func TestInviteCodeFailureRetry(t *testing.T) {
	owner := newInviteOwnerKey(t)
	fr := createInviteRequest(t, owner, 10)
	codes := createInviteCodesAPI(t, owner.Id, fr.Id, 1)
	secret := codes[0].Code

	// First attempt: reserve succeeds but completion fails because no chunk
	// data was uploaded.
	status, failUuid := reserveInvite(t, fr.ApiKey, fr.Id, secret)
	test.IsEqualInt(t, status, http.StatusOK)
	test.IsEqualInt(t, completeInviteChunk(t, fr.ApiKey, fr.Id, failUuid, "missing.txt", 42), http.StatusBadRequest)

	listed := listInviteCodesAPI(t, owner.Id, fr.Id)
	failed := findCode(t, listed, secret)
	test.IsEqualString(t, failed.StateString(), "unused")
	test.IsEqualString(t, failed.ReservationId, "")
	test.IsEqualInt(t, chunkreservation.GetCount(fr.Id), 0)

	// Retry the whole flow with the same code.
	content := []byte("retry-after-failure-content")
	fullInviteUpload(t, fr, secret, "retry.txt", content)

	fr = refreshRequest(t, fr.Id)
	test.IsEqualInt(t, fr.UploadedFiles, 1)
	listed = listInviteCodesAPI(t, owner.Id, fr.Id)
	test.IsEqualString(t, findCode(t, listed, secret).StateString(), "used")
	test.IsEqualInt(t, chunkreservation.GetCount(fr.Id), 0)
}

// TestInviteCodeRevoke verifies that the owner can revoke unused codes and
// revoked codes are rejected, while used codes cannot be revoked.
func TestInviteCodeRevoke(t *testing.T) {
	owner := newInviteOwnerKey(t)
	fr := createInviteRequest(t, owner, 10)
	codes := createInviteCodesAPI(t, owner.Id, fr.Id, 2)

	// Revoke the first code by internal ID.
	status, revoked := revokeInviteCodeAPI(t, owner.Id, fr.Id, codes[0].Id, "")
	test.IsEqualInt(t, status, http.StatusOK)
	test.IsEqualString(t, revoked.StateString(), "revoked")
	status, _ = reserveInvite(t, fr.ApiKey, fr.Id, codes[0].Code)
	test.IsEqualInt(t, status, http.StatusForbidden)

	// Revoke the second code by secret.
	status, revoked2 := revokeInviteCodeAPI(t, owner.Id, fr.Id, "", codes[1].Code)
	test.IsEqualInt(t, status, http.StatusOK)
	test.IsEqualString(t, revoked2.StateString(), "revoked")
	status, _ = reserveInvite(t, fr.ApiKey, fr.Id, codes[1].Code)
	test.IsEqualInt(t, status, http.StatusForbidden)

	// Revoking an already revoked code is rejected.
	status, _ = revokeInviteCodeAPI(t, owner.Id, fr.Id, codes[0].Id, "")
	test.IsEqualInt(t, status, http.StatusConflict)

	// A used code cannot be revoked.
	fr2 := createInviteRequest(t, owner, 10)
	used := createInviteCodesAPI(t, owner.Id, fr2.Id, 1)[0]
	fullInviteUpload(t, fr2, used.Code, "used.txt", []byte("used-code-content"))
	status, _ = revokeInviteCodeAPI(t, owner.Id, fr2.Id, used.Id, "")
	test.IsEqualInt(t, status, http.StatusConflict)
}

// TestLegacyFileRequestWithoutCodes verifies that a request that never had
// codes configured keeps working with the original link/API key flow and no
// invitation code.
func TestLegacyFileRequestWithoutCodes(t *testing.T) {
	owner := newInviteOwnerKey(t)
	fr := createInviteRequest(t, owner, 0) // unlimited files
	test.IsEqualBool(t, invitecode.HasCodes(fr.Id), false)

	// Reserve without any invite code header.
	status, uuid := reserveInvite(t, fr.ApiKey, fr.Id, "")
	test.IsEqualInt(t, status, http.StatusOK)
	test.IsNotEmpty(t, uuid)
	content := []byte("legacy-open-link-content")
	uploadInviteChunk(t, fr.ApiKey, fr.Id, uuid, "legacy.txt", content)
	test.IsEqualInt(t, completeInviteChunk(t, fr.ApiKey, fr.Id, uuid, "legacy.txt", int64(len(content))), http.StatusOK)

	fr = refreshRequest(t, fr.Id)
	test.IsEqualInt(t, fr.UploadedFiles, 1)

	// An invite-code header is simply ignored when the request has no codes.
	status, _ = reserveInvite(t, fr.ApiKey, fr.Id, "WHATEVER-CODE")
	test.IsEqualInt(t, status, http.StatusOK)
}

// TestInviteCodeExplicitCodesBody verifies that explicit codes can be supplied
// through a JSON body and are normalised (upper-cased) for later use.
func TestInviteCodeExplicitCodesBody(t *testing.T) {
	owner := newInviteOwnerKey(t)
	fr := createInviteRequest(t, owner, 10)

	body := strings.NewReader(`{"codes":["EXPLICIT-ONE","explicit-two"]}`)
	w, r := getRecorderWithBody("/api/uploadrequest/codes/create", owner.Id, "POST",
		[]test.Header{
			{Name: "id", Value: fr.Id},
			{Name: "Content-Type", Value: "application/json"},
		}, body)
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var resp struct {
		Codes []models.InviteCode `json:"Codes"`
	}
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &resp))
	test.IsEqualInt(t, len(resp.Codes), 2)
	test.IsEqualString(t, resp.Codes[0].Code, "EXPLICIT-ONE")
	test.IsEqualString(t, resp.Codes[1].Code, "EXPLICIT-TWO")

	// Lower-case presentation of an explicit code still works.
	fullInviteUpload(t, fr, "explicit-one", "explicit.txt", []byte("explicit code content"))
	fr = refreshRequest(t, fr.Id)
	test.IsEqualInt(t, fr.UploadedFiles, 1)
	listed := listInviteCodesAPI(t, owner.Id, fr.Id)
	test.IsEqualString(t, findCode(t, listed, "EXPLICIT-ONE").StateString(), "used")
	test.IsEqualString(t, findCode(t, listed, "EXPLICIT-TWO").StateString(), "unused")

	// Duplicate explicit codes are rejected.
	dupBody := strings.NewReader(`{"codes":["DUP-CODE","DUP-CODE"]}`)
	w2, r2 := getRecorderWithBody("/api/uploadrequest/codes/create", owner.Id, "POST",
		[]test.Header{{Name: "id", Value: fr.Id}, {Name: "Content-Type", Value: "application/json"}}, dupBody)
	Process(w2, r2)
	test.IsEqualInt(t, w2.Code, http.StatusBadRequest)
}

// TestInviteCodeStateMachineDirect exercises the package state machine with
// live chunk reservations and direct concurrent claims.
func TestInviteCodeStateMachineDirect(t *testing.T) {
	const requestId = "invite-unit-request-570"
	database.DeleteInviteCodesByRequest(requestId)
	t.Cleanup(func() { database.DeleteInviteCodesByRequest(requestId) })

	codes, err := invitecode.CreateBatch(requestId, nil, 3)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(codes), 3)

	// Concurrent claims of the same code with distinct live reservations.
	secret := codes[0].Code
	resvWinner := chunkreservation.New(requestId)
	resvLoser := chunkreservation.New(requestId)
	var wg sync.WaitGroup
	var claimMu sync.Mutex
	claimed := 0
	var winnerResv string
	claim := func(resv string) {
		defer wg.Done()
		_, err := invitecode.ClaimForReservation(requestId, secret, resv)
		claimMu.Lock()
		defer claimMu.Unlock()
		if err == nil {
			claimed++
			winnerResv = resv
		}
	}
	wg.Add(2)
	go claim(resvWinner)
	go claim(resvLoser)
	wg.Wait()
	test.IsEqualInt(t, claimed, 1)
	test.IsEqualBool(t, winnerResv == resvWinner || winnerResv == resvLoser, true)

	redeemed, ok := invitecode.RedeemByReservation(requestId, winnerResv)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, redeemed.StateString(), "used")

	// A stale claim (reservation not present/active) can be re-claimed and
	// released back to unused.
	_, err = invitecode.ClaimForReservation(requestId, codes[1].Code, "stale-reservation-uuid")
	test.IsNil(t, err)
	invitecode.ReleaseByReservation(requestId, "stale-reservation-uuid")
	listed := invitecode.List(requestId)
	test.IsEqualString(t, findCode(t, listed, codes[1].Code).StateString(), "unused")

	// Revocation of the third code and rejection afterwards.
	revoked, err := invitecode.Revoke(requestId, codes[2].Id, "")
	test.IsNil(t, err)
	test.IsEqualString(t, revoked.StateString(), "revoked")
	_, err = invitecode.ClaimForReservation(requestId, codes[2].Code, "another-resv")
	test.IsNotNil(t, err)
}
