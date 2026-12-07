//go:build !integration && test

package webserver

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

const transferAuditFileId = "transferAuditPwFile"

// createTransferAuditPasswordFile creates a password-protected file on disk
// and returns the SHA1 name of its content fixture.
func createTransferAuditPasswordFile(t *testing.T) string {
	t.Helper()
	sha1 := "transferauditpwsha1"
	err := os.WriteFile(configuration.Get().DataDir+"/"+sha1, []byte("auditpw"), 0600)
	test.IsNil(t, err)
	database.SaveMetaData(models.File{
		Id:                 transferAuditFileId,
		Name:               "audit.txt",
		Size:               "7 B",
		SHA1:               sha1,
		ExpireAt:           time.Now().Add(time.Hour).Unix(),
		DownloadsRemaining: 100,
		ContentType:        "text/plain",
		PasswordHash:       configuration.HashPassword("secret", false, ""),
		UserId:             5,
	})
	return sha1
}

func TestTransferAuditPasswordFailuresNotRecorded(t *testing.T) {
	sha1 := createTransferAuditPasswordFile(t)
	t.Cleanup(func() {
		database.DeleteTransferRecords(transferAuditFileId)
		database.DeleteMetaData(transferAuditFileId)
		_ = os.Remove(configuration.Get().DataDir + "/" + sha1)
	})

	base := "http://127.0.0.1:53843"
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	// 1. Download attempt without a valid password cookie is redirected to the
	//    password form and must not create a transfer record.
	resp, err := client.Get(base + "/downloadFile?id=" + transferAuditFileId)
	test.IsNil(t, err)
	test.IsEqualBool(t, resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusTemporaryRedirect, true)
	_ = resp.Body.Close()
	test.IsEqualInt(t, database.CountTransferRecords(transferAuditFileId), 0)

	// 2. Submitting an incorrect password shows the failure page and must not
	//    create a transfer record either.
	req, err := http.NewRequest(http.MethodPost, base+"/d?id="+transferAuditFileId,
		strings.NewReader("password=wrong-password"))
	test.IsNil(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err = client.Do(req)
	test.IsNil(t, err)
	body, err := io.ReadAll(resp.Body)
	test.IsNil(t, err)
	_ = resp.Body.Close()
	test.IsEqualBool(t, strings.Contains(string(body), "Incorrect password"), true)
	test.IsEqualInt(t, database.CountTransferRecords(transferAuditFileId), 0)

	// 3. The correct password sets a cookie; the subsequent successful download
	//    is recorded with the bytes actually sent and a 200 status.
	req, err = http.NewRequest(http.MethodPost, base+"/d?id="+transferAuditFileId,
		strings.NewReader("password=secret"))
	test.IsNil(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err = client.Do(req)
	test.IsNil(t, err)
	_ = resp.Body.Close()
	var pwCookie string
	for _, c := range resp.Cookies() {
		if c.Name == "p"+transferAuditFileId {
			pwCookie = c.Value
		}
	}
	test.IsEqualBool(t, pwCookie != "", true)

	req, err = http.NewRequest(http.MethodGet, base+"/downloadFile?id="+transferAuditFileId, nil)
	test.IsNil(t, err)
	req.AddCookie(&http.Cookie{Name: "p" + transferAuditFileId, Value: pwCookie})
	resp, err = client.Do(req)
	test.IsNil(t, err)
	body, err = io.ReadAll(resp.Body)
	test.IsNil(t, err)
	_ = resp.Body.Close()
	test.IsEqualInt(t, resp.StatusCode, http.StatusOK)
	test.IsEqualString(t, string(body), "auditpw")
	transferId := resp.Header.Get("X-Transfer-Id")
	test.IsEqualBool(t, transferId != "", true)

	records := database.GetTransferRecords(transferAuditFileId)
	test.IsEqualInt(t, len(records), 1)
	test.IsEqualString(t, records[0].Id, transferId)
	test.IsEqualInt64(t, records[0].BytesSent, int64(len("auditpw")))
	test.IsEqualInt(t, records[0].HttpStatus, http.StatusOK)
	test.IsEqualBool(t, len(records[0].ClientId) == 16, true)
}
