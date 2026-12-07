//go:build test

package redis

import (
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

func TestTransferRecords(t *testing.T) {
	instance, err := New(config)
	test.IsNil(t, err)
	defer instance.Close()

	const fileId = "redisFileWithTransfers"
	instance.deleteAllTransferRecords()
	defer instance.deleteAllTransferRecords()

	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 0)

	instance.SaveTransferRecord(models.TransferRecord{
		Id: "redis-tx-1", FileId: fileId, Timestamp: 100, BytesSent: 4,
		HttpStatus: 206, ClientId: "client-a", ContentRange: "bytes 0-3/10",
	})
	instance.SaveTransferRecord(models.TransferRecord{
		Id: "redis-tx-2", FileId: fileId, Timestamp: 100, BytesSent: 6,
		HttpStatus: 206, ClientId: "client-a", ContentRange: "bytes 4-9/10",
	})

	records := instance.GetTransferRecords(fileId)
	test.IsEqualInt(t, len(records), 2)
	// Same-second records keep insertion order thanks to the monotonic counter score
	test.IsEqualString(t, records[0].Id, "redis-tx-2")
	test.IsEqualInt64(t, records[0].BytesSent, 6)
	test.IsEqualString(t, records[1].Id, "redis-tx-1")
	test.IsEqualString(t, records[1].ContentRange, "bytes 0-3/10")
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 2)

	// Isolation between files
	instance.SaveTransferRecord(models.TransferRecord{
		Id: "redis-other", FileId: "redisOtherFile", Timestamp: 200, BytesSent: 99,
		HttpStatus: 200, ClientId: "client-b",
	})
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 2)
	test.IsEqualInt(t, instance.CountTransferRecords("redisOtherFile"), 1)

	// Bounded history
	for i := 0; i < models.MaxTransferRecordsPerFile+5; i++ {
		instance.SaveTransferRecord(models.TransferRecord{
			Id:        "redis-bulk-" + string(rune('A'+i%26)) + string(rune('a'+i/26)),
			FileId:    fileId,
			Timestamp: 1000,
			BytesSent: 1,
			ClientId:  "client-a",
		})
	}
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), models.MaxTransferRecordsPerFile)
	records = instance.GetTransferRecords(fileId)
	test.IsEqualInt(t, len(records), models.MaxTransferRecordsPerFile)
	for _, record := range records {
		test.IsEqualBool(t, record.Id != "redis-tx-1" && record.Id != "redis-tx-2", true)
	}
	test.IsEqualInt(t, instance.CountTransferRecords("redisOtherFile"), 1)

	instance.DeleteTransferRecords(fileId)
	test.IsEqualInt(t, instance.CountTransferRecords(fileId), 0)
	test.IsEqualInt(t, instance.CountTransferRecords("redisOtherFile"), 1)
}
