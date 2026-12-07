package redis

import (
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	redigo "github.com/gomodule/redigo/redis"
)

const (
	prefixTransferRecord = "tx:"
	prefixTransferIndex  = "txi:"
	keyTransferCounter   = "txcounter"
)

// SaveTransferRecord stores a successful transfer record. If the file already
// has more than models.MaxTransferRecordsPerFile records, the oldest ones are
// deleted so that the total stays bounded.
func (p DatabaseProvider) SaveTransferRecord(record models.TransferRecord) {
	p.setHashMap(p.buildArgs(prefixTransferRecord + record.Id).AddFlat(record))
	conn := p.pool.Get()
	defer conn.Close()
	// A monotonically increasing counter is used as score so that records keep
	// a deterministic insertion order even when several are created within the
	// same second.
	sequence, err := redigo.Int64(conn.Do("INCR", p.dbPrefix+keyTransferCounter))
	helper.Check(err)
	_, err = conn.Do("ZADD", p.dbPrefix+prefixTransferIndex+record.FileId, sequence, record.Id)
	helper.Check(err)
	p.trimTransferRecords(conn, record.FileId)
}

// trimTransferRecords keeps at most models.MaxTransferRecordsPerFile records
// for the given file, removing the oldest entries from index and storage.
func (p DatabaseProvider) trimTransferRecords(conn redigo.Conn, fileId string) {
	excess, err := redigo.Strings(conn.Do("ZRANGE", p.dbPrefix+prefixTransferIndex+fileId, 0,
		-(models.MaxTransferRecordsPerFile + 1)))
	helper.Check(err)
	for _, recordId := range excess {
		_, err = conn.Do("ZREM", p.dbPrefix+prefixTransferIndex+fileId, recordId)
		helper.Check(err)
		_, err = conn.Do("DEL", p.dbPrefix+prefixTransferRecord+recordId)
		helper.Check(err)
	}
}

// GetTransferRecords returns all stored transfer records of a file, newest first
func (p DatabaseProvider) GetTransferRecords(fileId string) []models.TransferRecord {
	result := make([]models.TransferRecord, 0)
	conn := p.pool.Get()
	defer conn.Close()
	ids, err := redigo.Strings(conn.Do("ZREVRANGE", p.dbPrefix+prefixTransferIndex+fileId, 0, -1))
	helper.Check(err)
	for _, id := range ids {
		hashMap, ok := p.getHashMap(prefixTransferRecord + id)
		if !ok {
			// Orphaned index entry, remove it
			_, _ = conn.Do("ZREM", p.dbPrefix+prefixTransferIndex+fileId, id)
			continue
		}
		var record models.TransferRecord
		err = redigo.ScanStruct(hashMap, &record)
		helper.Check(err)
		result = append(result, record)
	}
	return result
}

// DeleteTransferRecords removes all transfer records associated with a file
func (p DatabaseProvider) DeleteTransferRecords(fileId string) {
	conn := p.pool.Get()
	defer conn.Close()
	ids, err := redigo.Strings(conn.Do("ZRANGE", p.dbPrefix+prefixTransferIndex+fileId, 0, -1))
	helper.Check(err)
	for _, id := range ids {
		_, err = conn.Do("DEL", p.dbPrefix+prefixTransferRecord+id)
		helper.Check(err)
	}
	_, err = conn.Do("DEL", p.dbPrefix+prefixTransferIndex+fileId)
	helper.Check(err)
}

// CountTransferRecords returns the number of stored transfer records for a file
func (p DatabaseProvider) CountTransferRecords(fileId string) int {
	conn := p.pool.Get()
	defer conn.Close()
	count, err := redigo.Int(conn.Do("ZCARD", p.dbPrefix+prefixTransferIndex+fileId))
	helper.Check(err)
	return count
}

// deleteAllTransferRecords removes all transfer records, used by tests
func (p DatabaseProvider) deleteAllTransferRecords() {
	p.deleteAllWithPrefix(prefixTransferRecord)
	p.deleteAllWithPrefix(prefixTransferIndex)
	p.deleteKey(keyTransferCounter)
}
