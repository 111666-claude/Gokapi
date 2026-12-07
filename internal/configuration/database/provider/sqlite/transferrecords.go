package sqlite

import (
	"database/sql"
	"errors"

	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
)

type schemaTransferRecord struct {
	Id           string
	FileId       string
	Timestamp    int64
	BytesSent    int64
	HttpStatus   int
	ClientId     string
	ContentRange string
	Seq          int64
}

// SaveTransferRecord stores a successful transfer record. If the file already
// has more than models.MaxTransferRecordsPerFile records, the oldest ones are
// deleted so that the total stays bounded.
func (p DatabaseProvider) SaveTransferRecord(record models.TransferRecord) {
	_, err := p.sqliteDb.Exec(`INSERT OR REPLACE INTO TransferRecords
		(Id, FileId, Timestamp, BytesSent, HttpStatus, ClientId, ContentRange)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		record.Id, record.FileId, record.Timestamp, record.BytesSent,
		record.HttpStatus, record.ClientId, record.ContentRange)
	helper.Check(err)
	p.trimTransferRecords(record.FileId)
}

// trimTransferRecords keeps at most models.MaxTransferRecordsPerFile records
// for the given file, deleting the oldest entries first. Ordering is based on
// the insertion sequence, so records created within the same second keep a
// deterministic order.
func (p DatabaseProvider) trimTransferRecords(fileId string) {
	_, err := p.sqliteDb.Exec(`DELETE FROM TransferRecords WHERE FileId = ? AND Seq NOT IN (
		SELECT Seq FROM TransferRecords WHERE FileId = ? ORDER BY Seq DESC LIMIT ?)`,
		fileId, fileId, models.MaxTransferRecordsPerFile)
	helper.Check(err)
}

// GetTransferRecords returns all stored transfer records of a file, newest first
func (p DatabaseProvider) GetTransferRecords(fileId string) []models.TransferRecord {
	result := make([]models.TransferRecord, 0)
	rows, err := p.sqliteDb.Query(`SELECT Id, FileId, Timestamp, BytesSent, HttpStatus, ClientId, ContentRange
		FROM TransferRecords WHERE FileId = ? ORDER BY Seq DESC`, fileId)
	if err != nil {
		helper.Check(err)
		return result
	}
	defer rows.Close()
	for rows.Next() {
		rowData := schemaTransferRecord{}
		err = rows.Scan(&rowData.Id, &rowData.FileId, &rowData.Timestamp, &rowData.BytesSent,
			&rowData.HttpStatus, &rowData.ClientId, &rowData.ContentRange)
		helper.Check(err)
		result = append(result, rowData.toModel())
	}
	return result
}

// DeleteTransferRecords removes all transfer records associated with a file
func (p DatabaseProvider) DeleteTransferRecords(fileId string) {
	_, err := p.sqliteDb.Exec("DELETE FROM TransferRecords WHERE FileId = ?", fileId)
	helper.Check(err)
}

// CountTransferRecords returns the number of stored transfer records for a file
func (p DatabaseProvider) CountTransferRecords(fileId string) int {
	var count int
	row := p.sqliteDb.QueryRow("SELECT COUNT(*) FROM TransferRecords WHERE FileId = ?", fileId)
	err := row.Scan(&count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		helper.Check(err)
	}
	return count
}

func (r schemaTransferRecord) toModel() models.TransferRecord {
	return models.TransferRecord{
		Id:           r.Id,
		FileId:       r.FileId,
		Timestamp:    r.Timestamp,
		BytesSent:    r.BytesSent,
		HttpStatus:   r.HttpStatus,
		ClientId:     r.ClientId,
		ContentRange: r.ContentRange,
	}
}
