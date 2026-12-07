package redis

import (
	"bytes"
	"encoding/gob"
	"errors"
	"strings"

	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	redigo "github.com/gomodule/redigo/redis"
)

const (
	prefixMetaData = "fmeta:"
)

// GetAllMetadata returns a map of all available files
func (p DatabaseProvider) GetAllMetadata() map[string]models.File {
	result := make(map[string]models.File)
	maps := p.getAllHashesWithPrefix(prefixMetaData)
	for k, v := range maps {
		file, err := dbToMetadata(k, v)
		helper.Check(err)
		result[file.Id] = file
	}
	return result
}

func dbToMetadata(id string, input []any) (models.File, error) {
	var result models.File
	err := redigo.ScanStruct(input, &result)
	if err != nil {
		return models.File{}, err
	}
	result.Id = strings.Replace(id, prefixMetaData, "", 1)
	result, err = unmarshalEncryptionInfo(result)
	if err != nil {
		return models.File{}, err
	}
	return unmarshalTags(result)
}

func marshalEncryptionInfo(f models.File) (models.File, error) {
	var encInfo bytes.Buffer
	enc := gob.NewEncoder(&encInfo)
	err := enc.Encode(f.Encryption)
	if err != nil {
		return f, err
	}
	f.InternalRedisEncryption = encInfo.Bytes()
	return marshalTags(f)
}

func unmarshalEncryptionInfo(f models.File) (models.File, error) {
	if f.InternalRedisEncryption == nil {
		f.Encryption = models.EncryptionInfo{}
		return f, nil
	}
	var result models.EncryptionInfo
	buf := bytes.NewBuffer(f.InternalRedisEncryption)
	dec := gob.NewDecoder(buf)
	err := dec.Decode(&result)
	if err != nil {
		return f, err
	}
	f.Encryption = result
	f.InternalRedisEncryption = nil
	return f, nil
}

func marshalTags(f models.File) (models.File, error) {
	var tagBuf bytes.Buffer
	if err := gob.NewEncoder(&tagBuf).Encode(f.Tags); err != nil {
		return f, err
	}
	f.InternalRedisTags = tagBuf.Bytes()
	return f, nil
}

func unmarshalTags(f models.File) (models.File, error) {
	if len(f.InternalRedisTags) == 0 {
		f.Tags = nil
		return f, nil
	}
	var result models.TagSet
	buf := bytes.NewBuffer(f.InternalRedisTags)
	if err := gob.NewDecoder(buf).Decode(&result); err != nil {
		return f, err
	}
	f.Tags = result
	f.InternalRedisTags = nil
	return f, nil
}

// GetMetaDataById returns a models.File from the ID passed or false if the id is not valid
func (p DatabaseProvider) GetMetaDataById(id string) (models.File, bool) {
	result, ok := p.getHashMap(prefixMetaData + id)
	if !ok {
		return models.File{}, false
	}
	file, err := dbToMetadata(id, result)
	helper.Check(err)
	return file, true
}

// SaveMetaData stores the metadata of a file to the disk. The stored version is incremented on
// every save and the returned model carries the new optimistic-concurrency version.
func (p DatabaseProvider) SaveMetaData(file models.File) models.File {
	existing, exists := p.GetMetaDataById(file.Id)
	if exists && file.Version == 0 {
		file.Version = existing.Version
	}
	file.Version++
	marshalledFile, err := marshalEncryptionInfo(file)
	helper.Check(err)
	p.setHashMap(p.buildArgs(prefixMetaData + file.Id).AddFlat(marshalledFile))
	return file
}

// UpdateMetaDataTagsAtomically modifies the tags of multiple files using a Redis transaction.
// Every target is checked with WATCH: if a file is missing or its version has changed since the
// client read it, the whole transaction aborts and nothing is written.
func (p DatabaseProvider) UpdateMetaDataTagsAtomically(changes []models.TagChange) error {
	conn := p.pool.Get()
	defer conn.Close()

	keys := make([]string, len(changes))
	for i, change := range changes {
		keys[i] = p.dbPrefix + prefixMetaData + change.FileId
	}
	if err := conn.Send("WATCH", redigo.Args{}.AddFlat(keys)...); err != nil {
		return err
	}
	if err := conn.Flush(); err != nil {
		return err
	}

	currentFiles := make([]models.File, len(changes))
	for i, change := range changes {
		values, err := redigo.Values(conn.Do("HGETALL", keys[i]))
		if err != nil {
			conn.Send("UNWATCH")
			return err
		}
		if len(values) == 0 {
			conn.Send("UNWATCH")
			return &models.ErrFileNotFound{FileId: change.FileId}
		}
		file, err := dbToMetadata(change.FileId, values)
		if err != nil {
			conn.Send("UNWATCH")
			return err
		}
		if file.Version != change.ExpectedVersion {
			conn.Send("UNWATCH")
			return &models.ErrVersionMismatch{FileId: change.FileId}
		}
		currentFiles[i] = file
	}

	if err := conn.Send("MULTI"); err != nil {
		return err
	}
	for i, change := range changes {
		file := currentFiles[i]
		file.Tags = change.NewTags
		file.Version++
		marshalledFile, err := marshalEncryptionInfo(file)
		if err != nil {
			return err
		}
		if err = conn.Send("HMSET", p.buildArgs(prefixMetaData+file.Id).AddFlat(marshalledFile)...); err != nil {
			return err
		}
	}
	replies, err := redigo.Values(conn.Do("EXEC"))
	if err != nil {
		if errors.Is(err, redigo.ErrNil) {
			// EXEC returns nil when a WATCHed key was modified concurrently: treat as version conflict
			return &models.ErrVersionMismatch{FileId: changes[0].FileId}
		}
		return err
	}
	if replies == nil {
		return &models.ErrVersionMismatch{FileId: changes[0].FileId}
	}
	return nil
}

// DeleteMetaData deletes information about a file
func (p DatabaseProvider) DeleteMetaData(id string) {
	p.deleteKey(prefixMetaData + id)
}

// IncreaseDownloadCount increases the download count of a file atomically
func (p DatabaseProvider) IncreaseDownloadCount(id string, decreaseRemainingDownloads bool) {
	if decreaseRemainingDownloads {
		p.decreaseHashmapIntField(prefixMetaData+id, "DownloadsRemaining")
	}
	p.increaseHashmapIntField(prefixMetaData+id, "DownloadCount")
}

// GetDownloadsRemaining returns the remaining downloads of a file that does not implement UnlimitedDownloads
func (p DatabaseProvider) GetDownloadsRemaining(id string) int {
	file, ok := p.GetMetaDataById(id)
	if !ok {
		return 0
	}
	return file.DownloadsRemaining
}
