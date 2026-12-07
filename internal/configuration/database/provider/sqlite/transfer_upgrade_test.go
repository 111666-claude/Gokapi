//go:build test

package sqlite

import (
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// TestUpgradeToTransferRecords verifies that a database created at the previous
// schema version (16) gains the TransferRecords table during upgrade and that
// the table is fully functional afterwards.
func TestUpgradeToTransferRecords(t *testing.T) {
	upgradePath := "./test/newfolder/gokapi_upgrade_transfers.sqlite"
	instance, err := New(models.DbConnection{HostUrl: upgradePath, Type: 0})
	test.IsNil(t, err)

	// Simulate a database from the version before transfer records existed
	instance.SetDbVersion(16)
	_, err = instance.sqliteDb.Exec("DROP TABLE IF EXISTS TransferRecords")
	test.IsNil(t, err)

	instance.Upgrade(16)
	test.IsEqualInt(t, instance.GetDbVersion(), 16) // Upgrade does not bump the version itself
	instance.SetDbVersion(DatabaseSchemeVersion)
	test.IsEqualInt(t, instance.GetSchemaVersion(), 17)

	// The table created by the migration must support the full audit workflow
	record := models.TransferRecord{
		Id:         "upgrade-tx-1",
		FileId:     "upgradeFile",
		Timestamp:  12345,
		BytesSent:  7,
		HttpStatus: 200,
		ClientId:   "anon-client",
	}
	instance.SaveTransferRecord(record)
	test.IsEqualInt(t, instance.CountTransferRecords("upgradeFile"), 1)
	records := instance.GetTransferRecords("upgradeFile")
	test.IsEqualInt(t, len(records), 1)
	test.IsEqualString(t, records[0].Id, "upgrade-tx-1")
	test.IsEqualInt64(t, records[0].BytesSent, 7)

	instance.DeleteTransferRecords("upgradeFile")
	test.IsEqualInt(t, instance.CountTransferRecords("upgradeFile"), 0)
	instance.Close()
}
