package sqlite

import (
	"bytes"
	"database/sql"
	"encoding/gob"
	"errors"

	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
)

type schemaMetaData struct {
	Id                 string
	Name               string
	Size               string
	SHA1               string
	ExpireAt           int64
	SizeBytes          int64
	DownloadsRemaining int
	DownloadCount      int
	PasswordHash       string
	HotlinkId          string
	ContentType        string
	AwsBucket          string
	Encryption         []byte
	UnlimitedDownloads int
	UnlimitedTime      int
	UserId             int
	UploadDate         int64
	PendingDeletion    int64
	UploadRequestId    string
	Tags               []byte
	Version            int64
}

func (rowData schemaMetaData) ToFileModel() (models.File, error) {
	result := models.File{
		Id:                 rowData.Id,
		Name:               rowData.Name,
		Size:               rowData.Size,
		SHA1:               rowData.SHA1,
		ExpireAt:           rowData.ExpireAt,
		SizeBytes:          rowData.SizeBytes,
		DownloadsRemaining: rowData.DownloadsRemaining,
		DownloadCount:      rowData.DownloadCount,
		PasswordHash:       rowData.PasswordHash,
		HotlinkId:          rowData.HotlinkId,
		ContentType:        rowData.ContentType,
		AwsBucket:          rowData.AwsBucket,
		Encryption:         models.EncryptionInfo{},
		UnlimitedDownloads: rowData.UnlimitedDownloads == 1,
		UnlimitedTime:      rowData.UnlimitedTime == 1,
		UserId:             rowData.UserId,
		UploadDate:         rowData.UploadDate,
		PendingDeletion:    rowData.PendingDeletion,
		UploadRequestId:    rowData.UploadRequestId,
		Version:            rowData.Version,
	}

	buf := bytes.NewBuffer(rowData.Encryption)
	dec := gob.NewDecoder(buf)
	err := dec.Decode(&result.Encryption)
	if err != nil {
		return result, err
	}
	if len(rowData.Tags) > 0 {
		tagBuf := bytes.NewBuffer(rowData.Tags)
		tagDec := gob.NewDecoder(tagBuf)
		err = tagDec.Decode(&result.Tags)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

const selectMetaDataColumns = `Id, Name, Size, SHA1, ExpireAt, SizeBytes,
			DownloadsRemaining, DownloadCount, PasswordHash, HotlinkId, ContentType,
			AwsBucket, Encryption, UnlimitedDownloads, UnlimitedTime, UserId,
			UploadDate, PendingDeletion, UploadRequestId, Tags, Version`

// GetAllMetadata returns a map of all available files
func (p DatabaseProvider) GetAllMetadata() map[string]models.File {
	result := make(map[string]models.File)
	rows, err := p.sqliteDb.Query("SELECT " + selectMetaDataColumns + " FROM FileMetaData")
	helper.Check(err)
	defer rows.Close()
	for rows.Next() {
		rowData := schemaMetaData{}
		err = scanMetaDataRow(rows.Scan, &rowData)
		helper.Check(err)
		var metaData models.File
		metaData, err = rowData.ToFileModel()
		helper.Check(err)
		result[metaData.Id] = metaData
	}
	return result
}

// GetMetaDataById returns a models.File from the ID passed or false if the id is not valid
func (p DatabaseProvider) GetMetaDataById(id string) (models.File, bool) {
	result := models.File{}
	rowData := schemaMetaData{}

	row := p.sqliteDb.QueryRow("SELECT "+selectMetaDataColumns+" FROM FileMetaData WHERE Id = ?", id)
	err := scanMetaDataRow(row.Scan, &rowData)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return result, false
		}
		helper.Check(err)
		return result, false
	}
	result, err = rowData.ToFileModel()
	helper.Check(err)
	return result, true
}

type rowScanner func(dest ...any) error

func scanMetaDataRow(scan rowScanner, rowData *schemaMetaData) error {
	return scan(&rowData.Id, &rowData.Name, &rowData.Size, &rowData.SHA1, &rowData.ExpireAt, &rowData.SizeBytes,
		&rowData.DownloadsRemaining, &rowData.DownloadCount, &rowData.PasswordHash,
		&rowData.HotlinkId, &rowData.ContentType, &rowData.AwsBucket, &rowData.Encryption,
		&rowData.UnlimitedDownloads, &rowData.UnlimitedTime, &rowData.UserId, &rowData.UploadDate,
		&rowData.PendingDeletion, &rowData.UploadRequestId, &rowData.Tags, &rowData.Version)
}

// SaveMetaData stores the metadata of a file to the disk. The version of the stored row is
// incremented on every save; the returned model carries the new version so callers can keep
// working with an up-to-date optimistic-concurrency token.
func (p DatabaseProvider) SaveMetaData(file models.File) models.File {
	newData := schemaMetaData{
		Id:                 file.Id,
		Name:               file.Name,
		Size:               file.Size,
		SHA1:               file.SHA1,
		ExpireAt:           file.ExpireAt,
		SizeBytes:          file.SizeBytes,
		DownloadsRemaining: file.DownloadsRemaining,
		DownloadCount:      file.DownloadCount,
		PasswordHash:       file.PasswordHash,
		HotlinkId:          file.HotlinkId,
		ContentType:        file.ContentType,
		AwsBucket:          file.AwsBucket,
		UserId:             file.UserId,
		UploadDate:         file.UploadDate,
		PendingDeletion:    file.PendingDeletion,
		UploadRequestId:    file.UploadRequestId,
	}

	if file.UnlimitedDownloads {
		newData.UnlimitedDownloads = 1
	}
	if file.UnlimitedTime {
		newData.UnlimitedTime = 1
	}

	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	err := enc.Encode(file.Encryption)
	helper.Check(err)
	newData.Encryption = buf.Bytes()

	var tagBuf bytes.Buffer
	tagEnc := gob.NewEncoder(&tagBuf)
	err = tagEnc.Encode(file.Tags)
	helper.Check(err)
	newData.Tags = tagBuf.Bytes()

	newData.Version = p.getNextMetaDataVersion(file.Id)
	file.Version = newData.Version

	_, err = p.sqliteDb.Exec(`INSERT OR REPLACE INTO FileMetaData (Id, Name, Size, SHA1, ExpireAt, SizeBytes,
	                                   DownloadsRemaining, DownloadCount, PasswordHash, HotlinkId, ContentType, AwsBucket, Encryption,
	                                   UnlimitedDownloads, UnlimitedTime, UserId, UploadDate, PendingDeletion, UploadRequestId, Tags, Version)
          VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		newData.Id, newData.Name, newData.Size, newData.SHA1, newData.ExpireAt, newData.SizeBytes,
		newData.DownloadsRemaining, newData.DownloadCount, newData.PasswordHash, newData.HotlinkId, newData.ContentType,
		newData.AwsBucket, newData.Encryption, newData.UnlimitedDownloads, newData.UnlimitedTime, newData.UserId, newData.UploadDate,
		newData.PendingDeletion, newData.UploadRequestId, newData.Tags, newData.Version)
	helper.Check(err)
	return file
}

// getNextMetaDataVersion returns Version+1 of the current row, or 1 if the file does not exist yet
func (p DatabaseProvider) getNextMetaDataVersion(id string) int64 {
	var currentVersion int64
	row := p.sqliteDb.QueryRow("SELECT Version FROM FileMetaData WHERE Id = ?", id)
	err := row.Scan(&currentVersion)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 1
		}
		helper.Check(err)
	}
	return currentVersion + 1
}

// UpdateMetaDataTagsAtomically modifies the tags of multiple files inside a single transaction.
// It writes nothing and returns ErrVersionMismatch (wrapping the offending file id) when a file
// is missing or its current version differs from the expected one, guaranteeing zero partial writes.
func (p DatabaseProvider) UpdateMetaDataTagsAtomically(changes []models.TagChange) error {
	tx, err := p.sqliteDb.Begin()
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	updatedFiles := make([]models.File, 0, len(changes))
	for _, change := range changes {
		rowData := schemaMetaData{}
		row := tx.QueryRow("SELECT "+selectMetaDataColumns+" FROM FileMetaData WHERE Id = ?", change.FileId)
		err = scanMetaDataRow(row.Scan, &rowData)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return &models.ErrFileNotFound{FileId: change.FileId}
			}
			return err
		}
		if rowData.Version != change.ExpectedVersion {
			return &models.ErrVersionMismatch{FileId: change.FileId}
		}
		file, err := rowData.ToFileModel()
		if err != nil {
			return err
		}
		file.Tags = change.NewTags
		newData, err := fileToSchemaWithVersion(file, rowData.Version+1)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE FileMetaData SET Tags = ?, Version = ? WHERE Id = ? AND Version = ?`,
			newData.Tags, newData.Version, file.Id, rowData.Version)
		if err != nil {
			return err
		}
		file.Version = newData.Version
		updatedFiles = append(updatedFiles, file)
	}

	if err = tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func fileToSchemaWithVersion(file models.File, version int64) (schemaMetaData, error) {
	newData := schemaMetaData{
		Id:                 file.Id,
		Name:               file.Name,
		Size:               file.Size,
		SHA1:               file.SHA1,
		ExpireAt:           file.ExpireAt,
		SizeBytes:          file.SizeBytes,
		DownloadsRemaining: file.DownloadsRemaining,
		DownloadCount:      file.DownloadCount,
		PasswordHash:       file.PasswordHash,
		HotlinkId:          file.HotlinkId,
		ContentType:        file.ContentType,
		AwsBucket:          file.AwsBucket,
		UserId:             file.UserId,
		UploadDate:         file.UploadDate,
		PendingDeletion:    file.PendingDeletion,
		UploadRequestId:    file.UploadRequestId,
		Version:            version,
	}
	if file.UnlimitedDownloads {
		newData.UnlimitedDownloads = 1
	}
	if file.UnlimitedTime {
		newData.UnlimitedTime = 1
	}
	var tagBuf bytes.Buffer
	if err := gob.NewEncoder(&tagBuf).Encode(file.Tags); err != nil {
		return schemaMetaData{}, err
	}
	newData.Tags = tagBuf.Bytes()
	return newData, nil
}

// IncreaseDownloadCount increases the download count of a file atomically
func (p DatabaseProvider) IncreaseDownloadCount(id string, decreaseRemainingDownloads bool) {
	if decreaseRemainingDownloads {
		_, err := p.sqliteDb.Exec(`UPDATE FileMetaData SET DownloadCount = DownloadCount + 1,
	                        DownloadsRemaining = DownloadsRemaining - 1 WHERE id = ?`, id)
		helper.Check(err)
	} else {
		_, err := p.sqliteDb.Exec(`UPDATE FileMetaData SET DownloadCount = DownloadCount + 1 WHERE id = ?`, id)
		helper.Check(err)
	}
}

// GetDownloadsRemaining returns the remaining downloads of a file that does not implement UnlimitedDownloads
func (p DatabaseProvider) GetDownloadsRemaining(id string) int {
	var downloadsRemaining int
	row := p.sqliteDb.QueryRow("SELECT DownloadsRemaining FROM FileMetaData WHERE Id = ?", id)
	err := row.Scan(&downloadsRemaining)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0
		}
		helper.Check(err)
		return downloadsRemaining
	}
	return downloadsRemaining
}

// DeleteMetaData deletes information about a file
func (p DatabaseProvider) DeleteMetaData(id string) {
	_, err := p.sqliteDb.Exec("DELETE FROM FileMetaData WHERE Id = ?", id)
	helper.Check(err)
}
