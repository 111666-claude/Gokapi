package sqlite

import (
	"bytes"
	"encoding/gob"
	"os"
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// TestUpgradeAddsVersionsColumn creates a database with the pre-versioning schema (v15),
// runs the upgrade and verifies that the Versions column exists and round-trips data.
func TestUpgradeAddsVersionsColumn(t *testing.T) {
	dbPath := "test/upgradeversions.sqlite"
	_ = os.Remove(dbPath)

	legacy, err := New(models.DbConnection{HostUrl: dbPath, Type: 0})
	test.IsNil(t, err)
	// Recreate the exact v15 FileMetaData table without the Versions column
	err = legacy.rawSqlite(`DROP TABLE FileMetaData;
		CREATE TABLE "FileMetaData" (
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
		);`)
	test.IsNil(t, err)
	legacy.SetDbVersion(15)
	var encBuf bytes.Buffer
	test.IsNil(t, gob.NewEncoder(&encBuf).Encode(models.EncryptionInfo{}))
	_, err = legacy.sqliteDb.Exec(`INSERT INTO FileMetaData (Id, Name, Size, SHA1, ExpireAt, SizeBytes,
		DownloadsRemaining, DownloadCount, PasswordHash, HotlinkId, ContentType, AwsBucket, Encryption,
		UnlimitedDownloads, UnlimitedTime, UserId, UploadDate, PendingDeletion, UploadRequestId)
		VALUES ('legacyfile','legacy.txt','1 B','legacysha',0,1,0,0,'','','text/plain','',?,0,0,1,0,0,'')`, encBuf.Bytes())
	test.IsNil(t, err)
	legacy.Close()

	upgraded, err := New(models.DbConnection{HostUrl: dbPath, Type: 0})
	test.IsNil(t, err)
	defer upgraded.Close()
	test.IsEqualInt(t, upgraded.GetDbVersion(), 15)
	upgraded.Upgrade(15)
	upgraded.SetDbVersion(upgraded.GetSchemaVersion())
	test.IsEqualInt(t, upgraded.GetSchemaVersion(), DatabaseSchemeVersion)

	// Existing files survive the upgrade with an empty version history
	existing, ok := upgraded.GetMetaDataById("legacyfile")
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, existing.Name, "legacy.txt")
	test.IsEqualInt(t, len(existing.Versions), 0)

	// New version data can be stored and read back
	existing.Versions = []models.FileVersion{{Name: "v1.txt", SHA1: "oldsha", SizeBytes: 5}}
	upgraded.SaveMetaData(existing)
	reread, ok := upgraded.GetMetaDataById("legacyfile")
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, len(reread.Versions), 1)
	test.IsEqualString(t, reread.Versions[0].SHA1, "oldsha")
}
