//go:build test

package sqlite

import (
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

func TestTransferRecords(t *testing.T) {
	instance, err := New(models.DbConnection{
		HostUrl: "./test/newfolder/gokapi_transfers.sqlite",
		Type:    0,
	})
	test.IsNil(t, err)
	defer func() {
		instance.Close()
	}()

	const fileId = "fileWithTransfers"
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 0)

	first := models.TransferRecord{
		Id:         "record-1",
		FileId:     fileId,
		Timestamp:  100,
		BytesSent:  4,
		HttpStatus: 206,
		ClientId:   "client-a",
	}
	instance.SaveTransferRecord(first)
	instance.SaveTransferRecord(models.TransferRecord{
		Id:         "record-2",
		FileId:     fileId,
		Timestamp:  200,
		BytesSent:  6,
		HttpStatus: 206,
		ClientId:   "client-a",
	})

	records := instance.GetTransferRecords(fileId)
	test.IsEqualInt(t, len(records), 2)
	// Newest first
	test.IsEqualString(t, records[0].Id, "record-2")
	test.IsEqualInt64(t, records[0].BytesSent, 6)
	test.IsEqualString(t, records[1].Id, "record-1")
	test.IsEqualInt64(t, records[1].BytesSent, 4)
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 2)

	// Records of other files are isolated
	instance.SaveTransferRecord(models.TransferRecord{
		Id: "other-1", FileId: "otherFile", Timestamp: 300, BytesSent: 99, HttpStatus: 200, ClientId: "client-b",
	})
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 2)
	test.IsEqualInt(t, instance.CountTransferRecords("otherFile"), 1)

	// Bounded history: saving more than MaxTransferRecordsPerFile trims the oldest entries
	for i := 0; i < models.MaxTransferRecordsPerFile+5; i++ {
		instance.SaveTransferRecord(models.TransferRecord{
			Id:        "bulk-" + string(rune('A'+i%26)) + string(rune('a'+i/26)),
			FileId:    fileId,
			Timestamp: int64(1000 + i),
			BytesSent: 1,
			ClientId:  "client-a",
		})
	}
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), models.MaxTransferRecordsPerFile)
	records = instance.GetTransferRecords(fileId)
	test.IsEqualInt(t, len(records), models.MaxTransferRecordsPerFile)
	// The two original records must have been trimmed away
	for _, record := range records {
		test.IsEqualBool(t, record.Id != "record-1" && record.Id != "record-2", true)
	}
	// The other file's records remain untouched
	test.IsEqualInt(t, instance.CountTransferRecords("otherFile"), 1)

	// Deleting the file removes all of its transfer records
	instance.DeleteTransferRecords(fileId)
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 0)
	test.IsEqualInt(t, instance.CountTransferRecords("otherFile"), 1)
}
