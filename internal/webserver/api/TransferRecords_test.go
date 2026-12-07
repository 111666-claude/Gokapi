//go:build test

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

func TestListTransferRecords(t *testing.T) {
	const apiUrl = "/files/transfers/"
	_ = testAuthorisation(t, apiUrl, models.ApiPermView)
	apiKey := testAuthorisation(t, apiUrl+idFileUser, models.ApiPermView)

	// Seed two successful transfer records for the user-owned file
	database.SaveTransferRecord(models.TransferRecord{
		Id:         "tx-seed-1",
		FileId:     idFileUser,
		Timestamp:  100,
		BytesSent:  4,
		HttpStatus: http.StatusPartialContent,
		ClientId:   "client-anon-1",
	})
	database.SaveTransferRecord(models.TransferRecord{
		Id:           "tx-seed-2",
		FileId:       idFileUser,
		Timestamp:    200,
		BytesSent:    6,
		HttpStatus:   http.StatusPartialContent,
		ClientId:     "client-anon-1",
		ContentRange: "bytes 4-9/10",
	})
	defer database.DeleteTransferRecords(idFileUser)

	// The owner can read their own records, newest first
	w, r := getRecorder(apiUrl+idFileUser, apiKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusOK)
	var result struct {
		FileId  string                        `json:"FileId"`
		Records []models.TransferRecordOutput `json:"Records"`
	}
	err := json.Unmarshal(w.Body.Bytes(), &result)
	test.IsNil(t, err)
	test.IsEqualString(t, result.FileId, idFileUser)
	test.IsEqualInt(t, len(result.Records), 2)
	test.IsEqualString(t, result.Records[0].Id, "tx-seed-2")
	test.IsEqualInt64(t, result.Records[0].BytesSent, 6)
	test.IsEqualString(t, result.Records[1].Id, "tx-seed-1")
	test.IsEqualInt64(t, result.Records[1].BytesSent, 4)
	// The seeded anonymised identifiers are returned verbatim; raw IPs are
	// never part of this model (enforced separately in the transferlog tests)
	test.IsEqualString(t, result.Records[0].ClientId, "client-anon-1")
	test.IsEqualString(t, result.Records[1].ClientId, "client-anon-1")

	// A different user's file cannot be inspected, even with the LIST permission
	grantUserPermission(t, idUser, models.UserPermListOtherUploads)
	w, r = getRecorder(apiUrl+idFileAdmin, apiKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)
	test.ResponseBodyContains(t, w, "No permission to view transfer records")
	removeUserPermission(t, idUser, models.UserPermListOtherUploads)

	// Without the LIST permission it is still denied
	w, r = getRecorder(apiUrl+idFileAdmin, apiKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusUnauthorized)

	// An unknown file id returns 404 and does not leak existence details
	w, r = getRecorder(apiUrl+"doesNotExist123", apiKey.Id, []test.Header{})
	Process(w, r)
	test.IsEqualInt(t, w.Code, http.StatusNotFound)
}
