package sqlite

import (
	"bytes"
	"encoding/gob"
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// TestUpgradeV16ToV17 verifies that a database created with the v16 schema
// is upgraded with the new Review / requireapproval columns and keeps its data.
func TestUpgradeV16ToV17(t *testing.T) {
	legacyConfig := models.DbConnection{
		HostUrl: "./test/newfolder/gokapi_v16.sqlite",
		Type:    0,
	}
	instance, err := New(legacyConfig)
	test.IsNil(t, err)

	// Recreate the v16 table layout without the new columns
	_, err = instance.sqliteDb.Exec(`DROP TABLE IF EXISTS FileMetaData; DROP TABLE IF EXISTS UploadRequests;`)
	test.IsNil(t, err)
	_, err = instance.sqliteDb.Exec(`CREATE TABLE "FileMetaData" (
			"Id"	TEXT NOT NULL UNIQUE,
			"Name"	TEXT NOT NULL,
			"Size"	TEXT NOT NULL,
			"SHA1"	TEXT NOT NULL,
			"ExpireAt"	INTEGER NOT NULL,
			"SizeBytes"	INTEGER NOT NULL,
			"DownloadsRemaining"	INTEGER NOT NULL,
			"DownloadCount"	INTEGER NOT NULL,
			"PasswordHash"	TEXT NOT NULL,
			"HotlinkId"	TEXT NOT NULL,
			"ContentType"	TEXT NOT NULL,
			"AwsBucket"	TEXT NOT NULL,
			"Encryption"	BLOB NOT NULL,
			"UnlimitedDownloads"	INTEGER NOT NULL,
			"UnlimitedTime"	INTEGER NOT NULL,
			"UserId"	INTEGER NOT NULL,
			"UploadDate"	INTEGER NOT NULL,
			"PendingDeletion"	INTEGER NOT NULL,
			"UploadRequestId"	TEXT NOT NULL,
			PRIMARY KEY("Id")
		);
		CREATE TABLE "UploadRequests" (
			"id"	TEXT NOT NULL UNIQUE,
			"name"	TEXT,
			"userid"	INTEGER NOT NULL,
			"expiry"	INTEGER NOT NULL,
			"maxFiles"	INTEGER NOT NULL,
			"maxSize"	INTEGER NOT NULL,
			"creation"	INTEGER NOT NULL,
			"apiKey"	TEXT NOT NULL UNIQUE,
			"note"	TEXT NOT NULL,
			PRIMARY KEY("id")
		);`)
	test.IsNil(t, err)

	var encBuffer bytes.Buffer
	test.IsNil(t, gob.NewEncoder(&encBuffer).Encode(models.EncryptionInfo{}))

	_, err = instance.sqliteDb.Exec(`INSERT INTO FileMetaData
		(Id, Name, Size, SHA1, ExpireAt, SizeBytes, DownloadsRemaining, DownloadCount, PasswordHash,
		 HotlinkId, ContentType, AwsBucket, Encryption, UnlimitedDownloads, UnlimitedTime, UserId,
		 UploadDate, PendingDeletion, UploadRequestId)
		VALUES ('legacyfile','legacyfile','1 B','sha1',0,1,0,0,'','','text/plain','',?,1,1,5,0,0,'legacyrequest');`,
		encBuffer.Bytes())
	test.IsNil(t, err)
	_, err = instance.sqliteDb.Exec(`INSERT INTO UploadRequests
		(id, name, userid, expiry, maxFiles, maxSize, creation, apiKey, note)
		VALUES ('legacyrequest','legacy',5,0,0,0,0,'legacykey','');`)
	test.IsNil(t, err)

	instance.SetDbVersion(16)
	instance.Upgrade(16)
	// Upgrade() itself does not bump the version; database.Upgrade() does that afterwards
	instance.SetDbVersion(17)
	test.IsEqualInt(t, instance.GetSchemaVersion(), 17)

	// Existing rows are readable and default to "no review" / "no approval required"
	file, ok := instance.GetMetaDataById("legacyfile")
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, int(file.Review), int(models.ReviewNone))

	request, ok := instance.GetFileRequest("legacyrequest")
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, request.RequireApproval, false)

	// New columns are fully usable after the upgrade
	instance.SaveMetaData(models.File{Id: "newreview", Name: "newreview", Review: models.ReviewPending})
	reviewFile, ok := instance.GetMetaDataById("newreview")
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, int(reviewFile.Review), int(models.ReviewPending))

	request.RequireApproval = true
	instance.SaveFileRequest(request)
	request, ok = instance.GetFileRequest("legacyrequest")
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, request.RequireApproval, true)

	instance.Close()
}
