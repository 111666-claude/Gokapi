package storage

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/cloudconfig"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/encryption"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/chunking"
	"github.com/forceu/gokapi/internal/storage/filesystem/s3filesystem/aws"
	"github.com/forceu/gokapi/internal/test"
	"github.com/forceu/gokapi/internal/test/testconfiguration"
	"github.com/forceu/gokapi/internal/webserver/downloadstatus"
)

func TestMain(m *testing.M) {
	testconfiguration.Create(true)
	configuration.Load()
	configuration.ConnectDatabase()
	var testserver *httptest.Server
	if testconfiguration.UseMockS3Server() {
		testserver = testconfiguration.StartS3TestServer()
	}
	exitVal := m.Run()
	testconfiguration.Delete()
	if testserver != nil {
		testserver.Close()
	}
	os.Exit(exitVal)
}

var idNewFile string

func TestGetFile(t *testing.T) {
	_, result := GetFile("invalid")
	test.IsEqualBool(t, result, false)

	file, result := GetFile("Wzol7LyY2QVczXynJtVo")
	fmt.Println(configuration.Get().DataDir)
	fmt.Println(configuration.Get().DatabaseUrl)
	test.IsEqualBool(t, result, true)
	test.IsEqualString(t, file.Id, "Wzol7LyY2QVczXynJtVo")
	test.IsEqualString(t, file.Name, "smallfile2")
	test.IsEqualString(t, file.Size, "8 B")
	test.IsEqualInt(t, file.DownloadsRemaining, 1)
	_, result = GetFile("deletedfile1234")
	test.IsEqualBool(t, result, false)
	_, result = GetFile("")
	test.IsEqualBool(t, result, false)
	file = models.File{
		Id:                 "testget",
		Name:               "testget",
		SHA1:               "testget",
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)
	_, result = GetFile(file.Id)
	test.IsEqualBool(t, result, false)

	// Test pending deletion - file should not be retrievable when pending deletion
	pendingFile := models.File{
		Id:                 "testpendingdelete",
		Name:               "testpendingdelete",
		SHA1:               "e017693e4a04a59d0b0f400fe98177fe7ee13cf7",
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		PendingDeletion:    time.Now().Add(time.Hour).Unix(),
	}
	database.SaveMetaData(pendingFile)
	_, result = GetFile(pendingFile.Id)
	test.IsEqualBool(t, result, false)
	// Clean up - cancel pending deletion to allow normal retrieval
	pendingFile.PendingDeletion = 0
	database.SaveMetaData(pendingFile)
	_, result = GetFile(pendingFile.Id)
	test.IsEqualBool(t, result, true)
	// Clean up test data
	database.DeleteMetaData(pendingFile.Id)
}

func TestGetEncInfoFromExistingFile(t *testing.T) {
	configuration.Get().Encryption.Level = 0
	_, result := getEncInfoFromExistingFile("testhash")
	test.IsEqualBool(t, result, true)
	file := models.File{
		Id:   "testhash",
		Name: "testhash",
		SHA1: "testhash",
		Encryption: models.EncryptionInfo{
			IsEncrypted:   true,
			DecryptionKey: nil,
			Nonce:         nil,
		},
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)
	encinfo, result := getEncInfoFromExistingFile("testhash")
	test.IsEqualBool(t, encinfo.IsEncrypted, false)
	test.IsEqualBool(t, result, true)
	configuration.Get().Encryption.Level = 1
	encinfo, result = getEncInfoFromExistingFile("testhash")
	test.IsEqualBool(t, result, true)
	test.IsEqualBool(t, encinfo.IsEncrypted, true)
	_, result = getEncInfoFromExistingFile("testhashinvalid")
	test.IsEqualBool(t, result, false)
	configuration.Get().Encryption.Level = 0
}

func TestGetFileByHotlink(t *testing.T) {
	_, result := GetFileByHotlink("invalid")
	test.IsEqualBool(t, result, false)
	_, result = GetFileByHotlink("")
	test.IsEqualBool(t, result, false)
	file, ok := GetFileByHotlink("PhSs6mFtf8O5YGlLMfNw9rYXx9XRNkzCnJZpQBi7inunv3Z4A.jpg")
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, file.Id, "n1tSTAGj8zan9KaT4u6p")
	test.IsEqualString(t, file.Name, "picture.jpg")
	test.IsEqualString(t, file.Size, "4 B")
	test.IsEqualInt(t, file.DownloadsRemaining, 1)
}

func TestAddHotlink(t *testing.T) {
	file := models.File{Name: "test.dat", Id: "testId", ContentType: "image/jpg"}
	AddHotlink(&file)
	test.IsEqualString(t, file.HotlinkId, "")
	file = models.File{Name: "test.jpg", Id: "testId", ExpireAt: time.Now().Add(time.Hour).Unix(), ContentType: "image/jpg"}
	AddHotlink(&file)
	test.IsEqualInt(t, len(file.HotlinkId), 44)
	lastCharacters := file.HotlinkId[len(file.HotlinkId)-4:]
	test.IsEqualBool(t, lastCharacters == ".jpg", true)
	link, ok := database.GetHotlink(file.HotlinkId)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, link, "testId")
	file = models.File{Name: "test.jpg", Id: "testId", ExpireAt: time.Now().Add(time.Hour).Unix(), ContentType: "image/jpg"}
	file.Encryption.IsEncrypted = true
	file.AwsBucket = "test"
	AddHotlink(&file)
	test.IsEqualString(t, file.HotlinkId, "")
}

type testFile struct {
	File    models.File
	Request models.UploadParameters
	Header  multipart.FileHeader
	UserId  int
	Content []byte
}

func createRawTestFile(content []byte) (multipart.FileHeader, models.UploadParameters) {
	os.Setenv("TZ", "UTC")
	mimeHeader := make(textproto.MIMEHeader)
	mimeHeader.Set("Content-Disposition", "form-data; name=\"file\"; filename=\"test.dat\"")
	mimeHeader.Set("Content-Type", "text/plain")
	header := multipart.FileHeader{
		Filename: "test.dat",
		Header:   mimeHeader,
		Size:     int64(len(content)),
	}
	request := models.UploadParameters{
		AllowedDownloads: 1,
		Expiry:           999,
		ExpiryTimestamp:  2147483600,
		MaxMemory:        10,
	}
	return header, request
}

func createTestFile() (testFile, error) {
	content := []byte("This is a file for testing purposes")
	header, request := createRawTestFile(content)
	file, err := NewFile(bytes.NewReader(content), &header, 63, request)
	return testFile{
		File:    file,
		Request: request,
		Header:  header,
		Content: content,
		UserId:  63,
	}, err
}

func createTestChunk() (string, chunking.FileHeader, models.UploadParameters, error) {
	content := []byte("This is a file for chunk testing purposes")
	header, request := createRawTestFile(content)
	chunkId := helper.GenerateRandomString(15)
	fileheader := chunking.FileHeader{
		Filename:    header.Filename,
		ContentType: header.Header.Get("Content-Type"),
		Size:        header.Size,
	}
	err := os.WriteFile("test/data/chunk-"+chunkId, content, 0600)
	if err != nil {
		return "", chunking.FileHeader{}, models.UploadParameters{}, err
	}
	return chunkId, fileheader, request, nil
}

func TestNewFile(t *testing.T) {
	newFile, err := createTestFile()
	file := newFile.File
	request := newFile.Request
	content := newFile.Content
	header := newFile.Header

	test.IsNil(t, err)
	retrievedFile, ok := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, retrievedFile.Name, "test.dat")
	test.IsEqualString(t, retrievedFile.SHA1, "f1474c19eff0fc8998fa6e1b1f7bf31793b103a6")
	test.IsEqualString(t, retrievedFile.HotlinkId, "")
	test.IsEqualString(t, retrievedFile.PasswordHash, "")
	test.IsEqualString(t, retrievedFile.Size, "35 B")
	test.IsEqualInt(t, retrievedFile.DownloadsRemaining, 1)
	test.IsEqualInt(t, len(retrievedFile.Id), 15)
	test.IsEqualInt(t, int(retrievedFile.ExpireAt), 2147483600)
	test.IsEqualBool(t, file.UnlimitedTime, false)
	test.IsEqualBool(t, file.UnlimitedDownloads, false)
	idNewFile = file.Id

	request.UnlimitedDownload = true
	file, err = NewFile(bytes.NewReader(content), &header, 99, request)
	test.IsNil(t, err)
	test.IsEqualInt(t, file.UserId, 99)
	test.IsEqualBool(t, file.UnlimitedTime, false)
	test.IsEqualBool(t, file.UnlimitedDownloads, true)
	request.UnlimitedDownload = false
	request.UnlimitedTime = true
	file, err = NewFile(bytes.NewReader(content), &header, 99, request)
	test.IsNil(t, err)
	test.IsEqualBool(t, file.UnlimitedTime, true)
	test.IsEqualBool(t, file.UnlimitedDownloads, false)
	request.UnlimitedDownload = true
	file, err = NewFile(bytes.NewReader(content), &header, 99, request)
	test.IsNil(t, err)
	test.IsEqualBool(t, file.UnlimitedTime, true)
	test.IsEqualBool(t, file.UnlimitedDownloads, true)

	withinLastSecond := file.UploadDate >= time.Now().Add(-1*time.Second).Unix() && file.UploadDate <= time.Now().Unix()
	test.IsEqualBool(t, withinLastSecond, true)

	createBigFile("bigfile", 20)
	bigFile, _ := os.Open("bigfile")
	mimeHeader := make(textproto.MIMEHeader)
	mimeHeader.Set("Content-Disposition", "form-data; name=\"file\"; filename=\"bigfile\"")
	mimeHeader.Set("Content-Type", "application/binary")
	header = multipart.FileHeader{
		Filename: "bigfile",
		Header:   mimeHeader,
		Size:     int64(20) * 1024 * 1024,
	}
	request = models.UploadParameters{
		AllowedDownloads: 1,
		Expiry:           999,
		ExpiryTimestamp:  2147483600,
		MaxMemory:        10,
	}
	// Also testing renaming of temp file
	file, err = NewFile(bigFile, &header, 99, request)
	test.IsNil(t, err)
	retrievedFile, ok = database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, retrievedFile.Name, "bigfile")
	test.IsEqualString(t, retrievedFile.SHA1, "9674344c90c2f0646f0b78026e127c9b86e3ad77")
	test.IsEqualString(t, retrievedFile.Size, "20.0 MB")
	_, err = bigFile.Seek(0, io.SeekStart)
	test.IsNil(t, err)
	// Testing removal of temp file
	test.IsEqualString(t, retrievedFile.Name, "bigfile")
	test.IsEqualString(t, retrievedFile.SHA1, "9674344c90c2f0646f0b78026e127c9b86e3ad77")
	test.IsEqualString(t, retrievedFile.Size, "20.0 MB")
	bigFile.Close()
	os.Remove("bigfile")

	createBigFile("bigfile", 50)
	bigFile, _ = os.Open("bigfile")
	mimeHeader = make(textproto.MIMEHeader)
	mimeHeader.Set("Content-Disposition", "form-data; name=\"file\"; filename=\"bigfile\"")
	mimeHeader.Set("Content-Type", "application/binary")
	header = multipart.FileHeader{
		Filename: "bigfile",
		Header:   mimeHeader,
		Size:     int64(50) * 1024 * 1024,
	}
	request = models.UploadParameters{
		AllowedDownloads: 1,
		Expiry:           999,
		ExpiryTimestamp:  2147483600,
		MaxMemory:        10,
	}
	file, err = NewFile(bigFile, &header, 99, request)
	test.IsNotNil(t, err)
	retrievedFile, ok = database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, false)
	bigFile.Close()
	os.Remove("bigfile")

	configuration.Get().Encryption.Level = 1
	previousSalt := configuration.Get().Authentication.SaltFiles
	configuration.Get().Authentication.SaltFiles = "testsaltfiles"
	cipher, err := encryption.GetRandomCipher()
	test.IsNil(t, err)
	encryption.Init(models.Configuration{Encryption: models.Encryption{
		Level:  encryption.LocalEncryptionStored,
		Cipher: cipher,
	}})

	newFile, err = createTestFile()
	test.IsNil(t, err)
	retrievedFile, ok = database.GetMetaDataById(newFile.File.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, retrievedFile.SHA1, "5bbfa18805eb12c678cfd284c956718d57039e37")

	createBigFile("bigfile", 20)
	header.Size = int64(20) * 1024 * 1024
	bigFile, _ = os.Open("bigfile")
	file, err = NewFile(bigFile, &header, 99, request)
	test.IsNil(t, err)
	retrievedFile, ok = database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, retrievedFile.Name, "bigfile")
	test.IsEqualString(t, retrievedFile.SHA1, "c1c165c30d0def15ba2bc8f1bd243be13b8c8fe7")

	bigFile.Close()
	database.DeleteMetaData(retrievedFile.Id)

	bigFile, _ = os.Open("bigfile")
	file, err = NewFile(bigFile, &header, 99, request)
	test.IsNil(t, err)
	retrievedFile, ok = database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	os.Remove("bigfile")

	configuration.Get().Authentication.SaltFiles = previousSalt
	configuration.Get().Encryption.Level = 0

	if aws.IsIncludedInBuild {
		header = multipart.FileHeader{
			Filename: "bigfile",
			Header:   mimeHeader,
			Size:     int64(20) * 1024 * 1024,
		}
		request = models.UploadParameters{
			AllowedDownloads: 1,
			Expiry:           999,
			ExpiryTimestamp:  2147483600,
			MaxMemory:        10,
		}
		testconfiguration.EnableS3()
		config, ok := cloudconfig.Load()
		test.IsEqualBool(t, ok, true)
		ok = aws.Init(config.Aws)
		test.IsEqualBool(t, ok, true)
		file, err = NewFile(bytes.NewReader(content), &header, 99, request)
		test.IsNil(t, err)
		retrievedFile, ok = database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, true)
		test.IsEqualString(t, retrievedFile.Name, "bigfile")
		test.IsEqualString(t, retrievedFile.SHA1, "f1474c19eff0fc8998fa6e1b1f7bf31793b103a6")
		test.IsEqualString(t, retrievedFile.Size, "20.0 MB")
		testconfiguration.DisableS3()
	}
}

func TestNewFileFromChunk(t *testing.T) {
	test.FileDoesNotExist(t, "test/data/6cca7a6905774e6d61a77dca3ad7a1f44581d6ab")
	id, header, request, err := createTestChunk()
	test.IsNil(t, err)
	file, err := NewFileFromChunk(id, header, 99, request)
	test.IsNil(t, err)
	test.IsEqualString(t, file.Name, "test.dat")
	test.IsEqualString(t, file.Size, "41 B")
	test.IsEqualString(t, file.SHA1, "6cca7a6905774e6d61a77dca3ad7a1f44581d6ab")
	test.IsEqualInt64(t, file.ExpireAt, 2147483600)
	test.IsEqualInt(t, file.DownloadsRemaining, 1)
	test.IsEqualInt(t, file.DownloadCount, 0)
	test.IsEmpty(t, file.PasswordHash)
	test.IsEmpty(t, file.HotlinkId)
	test.IsEqualString(t, file.ContentType, "text/plain")
	test.IsEqualBool(t, file.UnlimitedTime, false)
	test.IsEqualBool(t, file.UnlimitedDownloads, false)
	test.FileExists(t, "test/data/6cca7a6905774e6d61a77dca3ad7a1f44581d6ab")
	test.FileDoesNotExist(t, "test/data/chunk-"+id)
	retrievedFile, ok := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqual(t, file, retrievedFile)

	id, header, request, err = createTestChunk()
	header.Filename = "newfile"
	request.UnlimitedTime = true
	request.UnlimitedDownload = true
	test.IsNil(t, err)
	file, err = NewFileFromChunk(id, header, 99, request)
	test.IsNil(t, err)
	test.IsEqualString(t, file.Name, "newfile")
	test.IsEqualString(t, file.Size, "41 B")
	test.IsEqualString(t, file.SHA1, "6cca7a6905774e6d61a77dca3ad7a1f44581d6ab")
	test.IsEqualInt64(t, file.ExpireAt, 2147483600)
	test.IsEqualInt(t, file.DownloadsRemaining, 1)
	test.IsEqualInt(t, file.DownloadCount, 0)
	test.IsEmpty(t, file.PasswordHash)
	test.IsEmpty(t, file.HotlinkId)
	test.IsEqualString(t, file.ContentType, "text/plain")
	test.IsEqualBool(t, file.UnlimitedTime, true)
	test.IsEqualBool(t, file.UnlimitedDownloads, true)
	test.FileExists(t, "test/data/6cca7a6905774e6d61a77dca3ad7a1f44581d6ab")
	test.FileDoesNotExist(t, "test/data/chunk-"+id)
	retrievedFile, ok = database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqual(t, file, retrievedFile)
	withinLastSecond := file.UploadDate >= time.Now().Add(-1*time.Second).Unix() && file.UploadDate <= time.Now().Unix()
	test.IsEqualBool(t, withinLastSecond, true)
	err = os.Remove("test/data/6cca7a6905774e6d61a77dca3ad7a1f44581d6ab")
	test.IsNil(t, err)

	_, err = NewFileFromChunk("invalid", header, 99, request)
	test.IsNotNil(t, err)
	id, header, request, err = createTestChunk()
	test.IsNil(t, err)
	header.Size = 100000
	file, err = NewFileFromChunk(id, header, 99, request)
	test.IsNotNil(t, err)

	_, err = NewFileFromChunk("", header, 99, request)
	test.IsNotNil(t, err)

	if aws.IsIncludedInBuild {
		testconfiguration.EnableS3()
		config, ok := cloudconfig.Load()
		test.IsEqualBool(t, ok, true)
		ok = aws.Init(config.Aws)
		test.IsEqualBool(t, ok, true)
		id, header, request, err = createTestChunk()
		test.IsNil(t, err)
		file, err = NewFileFromChunk(id, header, 99, request)
		test.IsNil(t, err)
		test.IsEqualBool(t, file.AwsBucket != "", true)
		test.IsEqualString(t, file.SHA1, "6cca7a6905774e6d61a77dca3ad7a1f44581d6ab")
		retrievedFile, ok = database.GetMetaDataById(file.Id)
		test.IsEqual(t, file, retrievedFile)
		test.IsEqualBool(t, ok, true)
		testconfiguration.DisableS3()
	}
}

func TestDuplicateFile(t *testing.T) {

	tempFile, err := createTestFile()
	file := tempFile.File
	test.IsNil(t, err)
	retrievedFile, ok := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	retrievedFile.DownloadCount = 5
	database.SaveMetaData(retrievedFile)

	newFile, err := DuplicateFile(retrievedFile, 0, "123", models.UploadParameters{})
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 1)
	test.IsEqualInt64(t, newFile.ExpireAt, 2147483600)
	test.IsEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, false)
	test.IsEqualBool(t, newFile.UnlimitedTime, false)
	test.IsEqualString(t, newFile.Name, "test.dat")

	uploadRequest := models.UploadParameters{
		AllowedDownloads:  5,
		Expiry:            5,
		ExpiryTimestamp:   200000,
		Password:          "1234",
		UnlimitedDownload: true,
		UnlimitedTime:     true,
	}

	newFile, err = DuplicateFile(retrievedFile, 0, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 1)
	test.IsEqualInt64(t, newFile.ExpireAt, 2147483600)
	test.IsEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, false)
	test.IsEqualBool(t, newFile.UnlimitedTime, false)
	test.IsEqualString(t, newFile.Name, "test.dat")

	newFile, err = DuplicateFile(retrievedFile, ParamName, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 1)
	test.IsEqualInt64(t, newFile.ExpireAt, 2147483600)
	test.IsEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, false)
	test.IsEqualBool(t, newFile.UnlimitedTime, false)
	test.IsEqualString(t, newFile.Name, "123")

	newFile, err = DuplicateFile(retrievedFile, ParamExpiry, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 1)
	test.IsEqualInt64(t, newFile.ExpireAt, 200000)
	test.IsEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, false)
	test.IsEqualBool(t, newFile.UnlimitedTime, true)
	test.IsEqualString(t, newFile.Name, "test.dat")

	newFile, err = DuplicateFile(retrievedFile, ParamDownloads, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 5)
	test.IsEqualInt64(t, newFile.ExpireAt, 2147483600)
	test.IsEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, true)
	test.IsEqualBool(t, newFile.UnlimitedTime, false)
	test.IsEqualString(t, newFile.Name, "test.dat")

	newFile, err = DuplicateFile(retrievedFile, ParamPassword, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 1)
	test.IsEqualInt64(t, newFile.ExpireAt, 2147483600)
	test.IsNotEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, false)
	test.IsEqualBool(t, newFile.UnlimitedTime, false)
	test.IsEqualString(t, newFile.Name, "test.dat")

	retrievedFile.PasswordHash = "ahash"
	newFile, err = DuplicateFile(retrievedFile, 0, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 1)
	test.IsEqualInt64(t, newFile.ExpireAt, 2147483600)
	test.IsEqualString(t, newFile.PasswordHash, "ahash")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, false)
	test.IsEqualBool(t, newFile.UnlimitedTime, false)
	test.IsEqualString(t, newFile.Name, "test.dat")

	uploadRequest.Password = ""
	newFile, err = DuplicateFile(retrievedFile, ParamPassword, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 1)
	test.IsEqualInt64(t, newFile.ExpireAt, 2147483600)
	test.IsEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, false)
	test.IsEqualBool(t, newFile.UnlimitedTime, false)
	test.IsEqualString(t, newFile.Name, "test.dat")

	uploadRequest.Password = "123"
	newFile, err = DuplicateFile(retrievedFile, ParamExpiry|ParamPassword|ParamDownloads|ParamName, "123", uploadRequest)
	test.IsNil(t, err)
	test.IsEqualInt(t, newFile.DownloadCount, 0)
	test.IsEqualInt(t, newFile.DownloadsRemaining, 5)
	test.IsEqualInt64(t, newFile.ExpireAt, 200000)
	test.IsNotEqualString(t, newFile.PasswordHash, "")
	test.IsEqualBool(t, newFile.UnlimitedDownloads, true)
	test.IsEqualBool(t, newFile.UnlimitedTime, true)
	test.IsEqualString(t, newFile.Name, "123")

}

func TestServeFile(t *testing.T) {
	file, result := GetFile(idNewFile)
	test.IsEqualBool(t, result, true)
	r := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	ServeFile(file, w, r, true, true, false, false)
	_, result = GetFile(idNewFile)
	test.IsEqualBool(t, result, false)

	test.IsEqualString(t, w.Result().Header.Get("Content-Disposition"), "attachment; filename=\"test.dat\"; filename*=UTF-8''test.dat")
	test.IsEqualString(t, w.Result().Header.Get("Content-Length"), "35")
	test.IsEqualString(t, w.Result().Header.Get("Content-Type"), "text/plain")
	content, err := io.ReadAll(w.Result().Body)
	test.IsNil(t, err)
	test.IsEqualString(t, string(content), "This is a file for testing purposes")

	if aws.IsIncludedInBuild {
		testconfiguration.EnableS3()
		config, ok := cloudconfig.Load()
		test.IsEqualBool(t, ok, true)
		ok = aws.Init(config.Aws)
		test.IsEqualBool(t, ok, true)
		r = httptest.NewRequest("GET", "/", nil)
		w = httptest.NewRecorder()
		file, result = GetFile("awsTest1234567890123")
		test.IsEqualBool(t, result, true)
		ServeFile(file, w, r, false, true, false, false)
		if aws.IsMockApi {
			test.ResponseBodyContains(t, w, "https://redirect.url")
		} else {
			test.ResponseBodyContains(t, w, "<a href=\"http")
		}
		testconfiguration.DisableS3()
	}
	newFile, err := createTestFile()
	test.IsNil(t, err)
	file = newFile.File
	database.SaveMetaData(file)
	cipher, err := encryption.GetRandomCipher()
	test.IsNil(t, err)
	nonce, err := encryption.GetRandomNonce()
	test.IsNil(t, err)
	encryption.Init(models.Configuration{Encryption: models.Encryption{
		Level:  encryption.LocalEncryptionStored,
		Cipher: cipher,
	}})
	file.Encryption.IsEncrypted = true
	file.Encryption.DecryptionKey = cipher
	file.Encryption.Nonce = nonce
	r = httptest.NewRequest("GET", "/", nil)
	w = httptest.NewRecorder()
	ServeFile(file, w, r, true, true, false, false)
	test.ResponseBodyContains(t, w, "Error decrypting file")
}

func TestCleanUp(t *testing.T) {
	files := database.GetAllMetadata()
	downloadstatus.DeleteAll()
	downloadstatus.SetDownload(files["cleanuptest123456789"])

	test.IsEqualString(t, files["cleanuptest123456789"].Name, "cleanup")
	test.IsEqualString(t, files["Wzol7LyY2QVczXynJtVo"].Name, "smallfile2")
	test.IsEqualString(t, files["e4TjE7CokWK0giiLNxDL"].Name, "smallfile2")
	test.IsEqualString(t, files["wefffewhtrhhtrhtrhtr"].Name, "smallfile3")
	test.IsEqualString(t, files["n1tSTAGj8zan9KaT4u6p"].Name, "picture.jpg")
	test.IsEqualString(t, files["deletedfile123456789"].Name, "DeletedFile")
	test.IsEqualString(t, files["unlimitedDownload"].Name, "unlimitedDownload")
	test.IsEqualString(t, files["unlimitedTime"].Name, "unlimitedTime")
	test.FileExists(t, "test/data/2341354656543213246465465465432456898794")

	CleanUp(false)
	files = database.GetAllMetadata()
	test.IsEqualString(t, files["cleanuptest123456789"].Name, "cleanup")
	test.FileExists(t, "test/data/2341354656543213246465465465432456898794")
	test.IsEqualString(t, files["deletedfile123456789"].Name, "")
	test.IsEqualString(t, files["Wzol7LyY2QVczXynJtVo"].Name, "smallfile2")
	test.IsEqualString(t, files["e4TjE7CokWK0giiLNxDL"].Name, "smallfile2")
	test.IsEqualString(t, files["wefffewhtrhhtrhtrhtr"].Name, "smallfile3")
	test.IsEqualString(t, files["unlimitedDownload"].Name, "unlimitedDownload")
	test.IsEqualString(t, files["unlimitedTime"].Name, "unlimitedTime")
	test.IsEqualString(t, files["n1tSTAGj8zan9KaT4u6p"].Name, "picture.jpg")

	file, _ := GetFile("n1tSTAGj8zan9KaT4u6p")
	file.DownloadsRemaining = 0
	database.SaveMetaData(file)

	CleanUp(false)
	files = database.GetAllMetadata()
	test.FileDoesNotExist(t, "test/data/a8fdc205a9f19cc1c7507a60c4f01b13d11d7fd0")
	test.IsEqualString(t, files["n1tSTAGj8zan9KaT4u6p"].Name, "")
	test.IsEqualString(t, files["deletedfile123456789"].Name, "")
	test.IsEqualString(t, files["Wzol7LyY2QVczXynJtVo"].Name, "smallfile2")
	test.IsEqualString(t, files["e4TjE7CokWK0giiLNxDL"].Name, "smallfile2")
	test.IsEqualString(t, files["wefffewhtrhhtrhtrhtr"].Name, "smallfile3")

	file, _ = GetFile("Wzol7LyY2QVczXynJtVo")
	file.DownloadsRemaining = 0
	database.SaveMetaData(file)

	CleanUp(false)
	files = database.GetAllMetadata()
	test.FileExists(t, "test/data/e017693e4a04a59d0b0f400fe98177fe7ee13cf7")
	test.IsEqualString(t, files["Wzol7LyY2QVczXynJtVo"].Name, "")
	test.IsEqualString(t, files["n1tSTAGj8zan9KaT4u6p"].Name, "")
	test.IsEqualString(t, files["deletedfile123456789"].Name, "")
	test.IsEqualString(t, files["e4TjE7CokWK0giiLNxDL"].Name, "smallfile2")
	test.IsEqualString(t, files["wefffewhtrhhtrhtrhtr"].Name, "smallfile3")

	file, _ = GetFile("e4TjE7CokWK0giiLNxDL")
	file.DownloadsRemaining = 0
	database.SaveMetaData(file)
	file, _ = GetFile("wefffewhtrhhtrhtrhtr")
	file.DownloadsRemaining = 0
	database.SaveMetaData(file)

	CleanUp(false)
	files = database.GetAllMetadata()
	test.FileDoesNotExist(t, "test/data/e017693e4a04a59d0b0f400fe98177fe7ee13cf7")
	test.IsEqualString(t, files["Wzol7LyY2QVczXynJtVo"].Name, "")
	test.IsEqualString(t, files["n1tSTAGj8zan9KaT4u6p"].Name, "")
	test.IsEqualString(t, files["deletedfile123456789"].Name, "")
	test.IsEqualString(t, files["e4TjE7CokWK0giiLNxDL"].Name, "")
	test.IsEqualString(t, files["wefffewhtrhhtrhtrhtr"].Name, "")

	test.IsEqualString(t, files["cleanuptest123456789"].Name, "cleanup")
	test.FileExists(t, "test/data/2341354656543213246465465465432456898794")

	downloadstatus.DeleteAll()
	CleanUp(false)
	files = database.GetAllMetadata()
	test.IsEqualString(t, files["cleanuptest123456789"].Name, "")
	test.FileDoesNotExist(t, "test/data/2341354656543213246465465465432456898794")

	if aws.IsIncludedInBuild {
		testconfiguration.EnableS3()
		config, ok := cloudconfig.Load()
		test.IsEqualBool(t, ok, true)
		ok = aws.Init(config.Aws)
		test.IsEqualBool(t, ok, true)
		test.IsEqualString(t, files["awsTest1234567890123"].Name, "Aws Test File")
		testconfiguration.DisableS3()
	}
	// Doesn't really test anything
	CleanUp(true)
}

func TestDeleteFile(t *testing.T) {
	testconfiguration.Create(true)
	configuration.Load()
	configuration.ConnectDatabase()
	files := database.GetAllMetadata()
	test.IsEqualString(t, files["n1tSTAGj8zan9KaT4u6p"].Name, "picture.jpg")
	test.FileExists(t, "test/data/a8fdc205a9f19cc1c7507a60c4f01b13d11d7fd0")
	result := DeleteFile("n1tSTAGj8zan9KaT4u6p", true)
	time.Sleep(time.Second)
	test.IsEqualBool(t, result, true)
	files = database.GetAllMetadata()
	test.IsEqualString(t, files["n1tSTAGj8zan9KaT4u6p"].Name, "")
	test.FileDoesNotExist(t, "test/data/a8fdc205a9f19cc1c7507a60c4f01b13d11d7fd0")
	result = DeleteFile("invalid", true)
	time.Sleep(time.Second)
	test.IsEqualBool(t, result, false)
	result = DeleteFile("", true)
	time.Sleep(time.Second)
	test.IsEqualBool(t, result, false)

	testfile := models.File{Id: "testfiledownload", DownloadsRemaining: 1, ExpireAt: 2147483646}
	database.SaveMetaData(testfile)
	downloadstatus.SetDownload(testfile)
	file, ok := database.GetMetaDataById("testfiledownload")
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, file.ExpireAt != 0, true)
	DeleteFile(file.Id, false)
	file, ok = database.GetMetaDataById("testfiledownload")
	test.IsEqualInt(t, int(file.ExpireAt), 0)
	test.IsEqualBool(t, ok, true)

	if aws.IsIncludedInBuild {
		testconfiguration.EnableS3()
		config, ok := cloudconfig.Load()
		test.IsEqualBool(t, ok, true)
		ok = aws.Init(config.Aws)
		test.IsEqualBool(t, ok, true)
		awsFile := models.File{
			Id:        "awsTest1234567890123",
			Name:      "aws Test File",
			Size:      "20 MB",
			SHA1:      "x341354656543213246465465465432456898794",
			AwsBucket: "gokapi-test",
		}
		database.SaveMetaData(awsFile)
		files = database.GetAllMetadata()
		result, _, err := aws.FileExists(files["awsTest1234567890123"])
		test.IsEqualBool(t, result, true)
		test.IsNil(t, err)
		DeleteFile("awsTest1234567890123", true)
		time.Sleep(5 * time.Second)
		result, size, err := aws.FileExists(awsFile)
		test.IsEqualBool(t, result, false)
		test.IsEqualInt(t, int(size), 0)
		test.IsNil(t, err)
		testconfiguration.DisableS3()
	}
}

func createBigFile(name string, megabytes int64) {
	size := megabytes * 1024 * 1024
	file, _ := os.Create(name)
	_, _ = file.Seek(size-1, 0)
	_, _ = file.Write([]byte{0})
	_ = file.Close()
}

func TestDeleteAllEncrypted(t *testing.T) {
	file := models.File{
		Id:            "testEncDelEnc",
		UnlimitedTime: true,
		Encryption: models.EncryptionInfo{
			IsEncrypted: true,
		},
	}
	database.SaveMetaData(file)
	file = models.File{
		Id:            "testEncDelUn",
		UnlimitedTime: true,
		Encryption: models.EncryptionInfo{
			IsEncrypted: false,
		},
	}
	database.SaveMetaData(file)
	data, ok := database.GetMetaDataById("testEncDelEnc")
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, data.UnlimitedTime, true)
	data, ok = database.GetMetaDataById("testEncDelUn")
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, data.UnlimitedTime, true)
}

func TestReplaceFile(t *testing.T) {
	originalFile := models.File{
		Id:                 "originalfiletest",
		Name:               "old.txt",
		Size:               "1KB",
		SHA1:               "replacetest1",
		ContentType:        "text/plain",
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		AwsBucket:          "",
		SizeBytes:          1024,
		Encryption: models.EncryptionInfo{
			IsEncrypted:         false,
			IsEndToEndEncrypted: false,
			DecryptionKey:       nil,
			Nonce:               nil,
		},
	}

	newFile := models.File{
		Id:                 "newfiletest",
		Name:               "new.txt",
		Size:               "2KB",
		SHA1:               "replacetest2",
		ContentType:        "text/plain2",
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		AwsBucket:          "",
		SizeBytes:          2048,
		Encryption: models.EncryptionInfo{
			IsEncrypted:         true,
			IsEndToEndEncrypted: false,
			DecryptionKey:       []byte("key"),
			Nonce:               []byte("nonce"),
		},
	}

	e2eFile := models.File{
		Id:                 "e2eFile",
		Name:               "e2eFile",
		Size:               "1KB",
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		SHA1:               "replacetest3",
		Encryption: models.EncryptionInfo{
			IsEncrypted:         true,
			IsEndToEndEncrypted: true,
		},
	}
	database.SaveMetaData(originalFile)
	_, ok := database.GetMetaDataById(originalFile.Id)
	test.IsEqualBool(t, ok, true)
	_, ok = GetFile(originalFile.Id)
	test.IsEqualBool(t, ok, true)
	database.SaveMetaData(newFile)
	_, ok = database.GetMetaDataById(newFile.Id)
	test.IsEqualBool(t, ok, true)
	database.SaveMetaData(e2eFile)
	_, ok = database.GetMetaDataById(e2eFile.Id)
	test.IsEqualBool(t, ok, true)
	_, err := ReplaceFile("invalidfile", originalFile.Id, false)
	test.IsNotNil(t, err)
	_, err = ReplaceFile(originalFile.Id, "invalidfile", false)
	test.IsNotNil(t, err)
	_, err = ReplaceFile(originalFile.Id, e2eFile.Id, false)
	test.IsNotNil(t, err)

	_, err = ReplaceFile(originalFile.Id, newFile.Id, false)
	test.IsNil(t, err)
	file, ok := GetFile(originalFile.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualString(t, file.Name, newFile.Name)
	test.IsEqualString(t, file.SHA1, newFile.SHA1)
	test.IsEqualString(t, file.ContentType, newFile.ContentType)
	test.IsEqualString(t, file.AwsBucket, newFile.AwsBucket)
	test.IsEqualString(t, file.Size, newFile.Size)
	test.IsEqualInt64(t, file.SizeBytes, newFile.SizeBytes)
	test.IsEqual(t, file.Encryption, newFile.Encryption)
	_, ok = GetFile(newFile.Id)
	test.IsEqualBool(t, ok, true)

	_, err = ReplaceFile(originalFile.Id, newFile.Id, true)
	_, ok = GetFile(originalFile.Id)
	test.IsEqualBool(t, ok, true)
	_, ok = GetFile(newFile.Id)
	test.IsEqualBool(t, ok, false)
}
func TestParallelDownloads(t *testing.T) {
	const allowedDownloads = 5

	singleDownloadFile := models.File{
		Id:                 "only5downloads",
		Name:               "only5downloads.txt",
		Size:               "1KB",
		SHA1:               "replacetest1",
		ContentType:        "text/plain",
		DownloadsRemaining: allowedDownloads,
		UnlimitedDownloads: false,
		UnlimitedTime:      true,
		AwsBucket:          "",
		SizeBytes:          1024,
		Encryption: models.EncryptionInfo{
			IsEncrypted:         false,
			IsEndToEndEncrypted: false,
			DecryptionKey:       nil,
			Nonce:               nil,
		},
	}
	database.SaveMetaData(singleDownloadFile)

	synctest.Test(t, func(t *testing.T) {
		const workers = 50
		results := make(chan bool, workers)

		for i := 0; i < workers; i++ {
			go func() {
				w := httptest.NewRecorder()
				r := httptest.NewRequest("GET", "/"+singleDownloadFile.Id, nil)

				// The mutex inside ServeFile should serialize the decrement logic.
				success := ServeFile(singleDownloadFile, w, r, false, true, false, true)
				results <- success
			}()
		}

		synctest.Wait()
		close(results)

		var successCount int
		var failureCount int

		for res := range results {
			if res {
				successCount++
			} else {
				failureCount++
			}
		}

		test.IsEqualInt(t, successCount, allowedDownloads)
		test.IsEqualInt(t, failureCount, workers-allowedDownloads)
	})
}

func TestServeFilesAsZipSanitisation(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)

	// Path traversal in the zip filename must be neutralised before it
	// reaches the Content-Disposition header.
	w := httptest.NewRecorder()
	ServeFilesAsZip([]models.File{}, "../../etc/evil", w, r)
	cd := w.Result().Header.Get("Content-Disposition")
	test.IsEqualBool(t, strings.HasPrefix(cd, ".."), false)
	test.IsEqualBool(t, strings.Contains(cd, "/"), false)
	// The header must still be a valid attachment directive.
	test.IsEqualBool(t, strings.HasPrefix(cd, "attachment;"), true)

	// CRLF in the zip filename must be stripped so it cannot split the
	// HTTP response and inject arbitrary headers.
	w = httptest.NewRecorder()
	ServeFilesAsZip([]models.File{}, "bundle\r\nX-Evil: injected", w, r)
	cd = w.Result().Header.Get("Content-Disposition")
	test.IsEqualBool(t, strings.Contains(cd, "\r"), false)
	test.IsEqualBool(t, strings.Contains(cd, "\n"), false)
	test.IsEqualString(t, r.Header.Get("X-Evil"), "")

	// Null byte in filename must be stripped.
	w = httptest.NewRecorder()
	ServeFilesAsZip([]models.File{}, "file\x00name", w, r)
	cd = w.Result().Header.Get("Content-Disposition")
	test.IsEqualBool(t, strings.Contains(cd, "\x00"), false)

	// An empty filename must fall back to "Gokapi" (the hardcoded default)
	// so the Content-Disposition header is always well-formed.
	w = httptest.NewRecorder()
	ServeFilesAsZip([]models.File{}, "", w, r)
	cd = w.Result().Header.Get("Content-Disposition")
	test.IsEqualBool(t, strings.Contains(cd, "Gokapi"), true)

	// A clean filename must be preserved exactly (plus the .zip suffix).
	w = httptest.NewRecorder()
	ServeFilesAsZip([]models.File{}, "my-archive", w, r)
	cd = w.Result().Header.Get("Content-Disposition")
	test.IsEqualBool(t, strings.Contains(cd, "my-archive.zip"), true)
}

// createExpiringTestFile creates a file metadata entry and its stored object for
// expiry extension tests
func createExpiringTestFile(t *testing.T, id, sha string, expireAt int64, downloadsRemaining int) models.File {
	t.Helper()
	err := os.WriteFile(configuration.Get().DataDir+"/"+sha, []byte("expiry extension test content"), 0600)
	test.IsNil(t, err)
	file := models.File{
		Id:                 id,
		Name:               id + ".txt",
		SHA1:               sha,
		Size:               "29 B",
		SizeBytes:          29,
		ContentType:        "text/plain",
		ExpireAt:           expireAt,
		DownloadsRemaining: downloadsRemaining,
		UploadDate:         time.Now().Unix(),
	}
	database.SaveMetaData(file)
	return file
}

// removeExpiringTestFile removes the metadata and the stored object of a test file
func removeExpiringTestFile(id, sha string) {
	database.DeleteMetaData(id)
	_ = os.Remove(configuration.Get().DataDir + "/" + sha)
}

func TestExtendFileExpiry(t *testing.T) {
	now := time.Now().Unix()
	oldExpiry := now + 600
	newExpiry := now + 86400

	// Invalid or unknown IDs
	_, err := ExtendFileExpiry("", oldExpiry, newExpiry)
	test.IsEqualBool(t, errors.Is(err, ErrorFileNotFound), true)
	_, err = ExtendFileExpiry("doesnotexist", oldExpiry, newExpiry)
	test.IsEqualBool(t, errors.Is(err, ErrorFileAlreadyDeleted), true)

	file := createExpiringTestFile(t, "extendbasic1", "extendbasicsha1", oldExpiry, 3)
	defer removeExpiringTestFile(file.Id, file.SHA1)

	// The new expiry has to be in the future
	_, err = ExtendFileExpiry(file.Id, oldExpiry, now-10)
	test.IsEqualBool(t, errors.Is(err, ErrorInvalidExtensionExpiry), true)

	// The version token has to match the stored expiry
	_, err = ExtendFileExpiry(file.Id, oldExpiry+1, newExpiry)
	test.IsEqualBool(t, errors.Is(err, ErrorExpiryVersionMismatch), true)

	// Successful extension
	extended, err := ExtendFileExpiry(file.Id, oldExpiry, newExpiry)
	test.IsNil(t, err)
	test.IsEqualInt64(t, extended.ExpireAt, newExpiry)
	test.IsEqualInt64(t, extended.PendingDeletion, 0)
	// The remaining downloads must not be reset
	test.IsEqualInt(t, extended.DownloadsRemaining, 3)

	// Downloads and listings use the new expiry
	stored, ok := GetFile(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt64(t, stored.ExpireAt, newExpiry)
	test.IsEqualBool(t, IsExpiredFile(stored, now), false)

	// Repeating the same request is idempotent
	repeated, err := ExtendFileExpiry(file.Id, oldExpiry, newExpiry)
	test.IsNil(t, err)
	test.IsEqualInt64(t, repeated.ExpireAt, newExpiry)
	test.IsEqualInt(t, repeated.DownloadsRemaining, 3)

	// A stale version token is still rejected after the extension
	_, err = ExtendFileExpiry(file.Id, oldExpiry, newExpiry+100)
	test.IsEqualBool(t, errors.Is(err, ErrorExpiryVersionMismatch), true)

	// A file pending deletion can be recovered within the recoverable window
	pendingFile := createExpiringTestFile(t, "extendbasic2", "extendbasicsha2", oldExpiry, 2)
	defer removeExpiringTestFile(pendingFile.Id, pendingFile.SHA1)
	ok = DeleteFileSchedule(pendingFile.Id, 60_000, true)
	test.IsEqualBool(t, ok, true)
	stored, ok = database.GetMetaDataById(pendingFile.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, stored.IsPendingForDeletion(), true)
	// Pending files are neither served nor listed
	_, ok = GetFile(pendingFile.Id)
	test.IsEqualBool(t, ok, false)

	extended, err = ExtendFileExpiry(pendingFile.Id, oldExpiry, newExpiry)
	test.IsNil(t, err)
	test.IsEqualInt64(t, extended.PendingDeletion, 0)
	test.IsEqualInt64(t, extended.ExpireAt, newExpiry)
	test.IsEqualInt(t, extended.DownloadsRemaining, 2)
	stored, ok = GetFile(pendingFile.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt64(t, stored.ExpireAt, newExpiry)
	test.FileExists(t, "test/data/extendbasicsha2")

	// A file whose stored object is already gone can neither be extended nor resurrected
	goneFile := createExpiringTestFile(t, "extendbasic3", "extendbasicsha3", oldExpiry, 1)
	err = os.Remove(configuration.Get().DataDir + "/" + goneFile.SHA1)
	test.IsNil(t, err)
	_, err = ExtendFileExpiry(goneFile.Id, oldExpiry, newExpiry)
	test.IsEqualBool(t, errors.Is(err, ErrorFileAlreadyDeleted), true)
	test.FileDoesNotExist(t, "test/data/extendbasicsha3")
	// The metadata is left in place for the cleanup worker
	_, ok = database.GetMetaDataById(goneFile.Id)
	test.IsEqualBool(t, ok, true)
	removeExpiringTestFile(goneFile.Id, goneFile.SHA1)

	// A file whose metadata was already removed by the cleanup cannot be extended
	deletedFile := createExpiringTestFile(t, "extendbasic4", "extendbasicsha4", oldExpiry, 1)
	database.DeleteMetaData(deletedFile.Id)
	_, err = ExtendFileExpiry(deletedFile.Id, oldExpiry, newExpiry)
	test.IsEqualBool(t, errors.Is(err, ErrorFileAlreadyDeleted), true)
	_, ok = database.GetMetaDataById(deletedFile.Id)
	test.IsEqualBool(t, ok, false)
	_ = os.Remove(configuration.Get().DataDir + "/" + deletedFile.SHA1)

	// Files with unlimited time do not match a time-based version token
	unlimitedFile := createExpiringTestFile(t, "extendbasic5", "extendbasicsha5", oldExpiry, 1)
	unlimitedFile.UnlimitedTime = true
	database.SaveMetaData(unlimitedFile)
	_, err = ExtendFileExpiry(unlimitedFile.Id, oldExpiry, newExpiry)
	test.IsEqualBool(t, errors.Is(err, ErrorExpiryVersionMismatch), true)
	removeExpiringTestFile(unlimitedFile.Id, unlimitedFile.SHA1)
}

// TestExtendFileExpiryCleanupRace uses a cleanup pause point to verify that an expiry
// extension is honoured by the cleanup worker, even if the cleanup has already selected
// the expired file for deletion
func TestExtendFileExpiryCleanupRace(t *testing.T) {
	now := time.Now().Unix()
	oldExpiry := now - 10 // already expired, the cleanup worker will select it
	newExpiry := now + 86400
	file := createExpiringTestFile(t, "extendrace", "extendracesha", oldExpiry, 5)
	defer removeExpiringTestFile(file.Id, file.SHA1)

	var once sync.Once
	paused := make(chan struct{})
	release := make(chan struct{})
	hook := func(fileId string) {
		if fileId != file.Id {
			return
		}
		once.Do(func() { close(paused) })
		<-release
	}
	cleanupPauseHook.Store(&hook)
	defer cleanupPauseHook.Store(nil)

	cleanupDone := make(chan struct{})
	go func() {
		cleanupFileIfExpired(file.Id, now)
		close(cleanupDone)
	}()
	// Wait until the cleanup worker is about to evaluate the expired file
	<-paused
	// The owner extends the expiry while the cleanup is paused
	extended, err := ExtendFileExpiry(file.Id, oldExpiry, newExpiry)
	test.IsNil(t, err)
	test.IsEqualInt64(t, extended.ExpireAt, newExpiry)
	close(release)
	select {
	case <-cleanupDone:
	case <-time.After(30 * time.Second):
		t.Fatal("cleanup worker did not resume after the pause point was released")
	}

	// The cleanup must have honoured the new expiry: object and metadata are intact
	test.FileExists(t, "test/data/extendracesha")
	stored, ok := database.GetMetaDataById(file.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt64(t, stored.ExpireAt, newExpiry)
	test.IsEqualInt64(t, stored.PendingDeletion, 0)
	test.IsEqualInt(t, stored.DownloadsRemaining, 5)
	_, ok = GetFile(file.Id)
	test.IsEqualBool(t, ok, true)
}

// TestExtendFileExpiryCleanupIrreversible verifies that an extension is clearly rejected
// once the cleanup has irreversibly removed the file
func TestExtendFileExpiryCleanupIrreversible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().Unix()
		oldExpiry := now - 10
		newExpiry := now + 86400
		file := createExpiringTestFile(t, "extendgone", "extendgonesha", oldExpiry, 1)

		// The cleanup runs to completion before the extension is requested
		CleanUp(false)
		_, ok := database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, false)
		test.FileDoesNotExist(t, "test/data/extendgonesha")

		// The deletion is irreversible: the extension is rejected and nothing is resurrected
		_, err := ExtendFileExpiry(file.Id, oldExpiry, newExpiry)
		test.IsEqualBool(t, errors.Is(err, ErrorFileAlreadyDeleted), true)
		_, ok = database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, false)
		test.FileDoesNotExist(t, "test/data/extendgonesha")
	})
}

// TestExtendFileExpiryScheduledDeletion verifies with a frozen clock that an expiry
// extension within the recoverable window atomically cancels a scheduled deletion
func TestExtendFileExpiryScheduledDeletion(t *testing.T) {
	// The timestamps are based on the real clock, so that cleanup goroutines from
	// previous tests do not remove the file while the bubble's clock is frozen
	realNow := time.Now().Unix()
	oldExpiry := realNow + 600
	newExpiry := realNow + 86400
	synctest.Test(t, func(t *testing.T) {
		file := createExpiringTestFile(t, "extendsched", "extendschedsha", oldExpiry, 4)
		defer removeExpiringTestFile(file.Id, file.SHA1)

		// The cleanup worker marks the file as pending deletion
		ok := DeleteFileSchedule(file.Id, 60_000, true)
		test.IsEqualBool(t, ok, true)
		stored, ok := database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, true)
		test.IsEqualBool(t, stored.IsPendingForDeletion(), true)

		// The owner extends the expiry within the recoverable window
		extended, err := ExtendFileExpiry(file.Id, oldExpiry, newExpiry)
		test.IsNil(t, err)
		test.IsEqualInt64(t, extended.ExpireAt, newExpiry)
		test.IsEqualInt64(t, extended.PendingDeletion, 0)

		// The scheduled deletion fires, but must not delete the extended file
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		test.FileExists(t, "test/data/extendschedsha")
		stored, ok = database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, true)
		test.IsEqualInt64(t, stored.ExpireAt, newExpiry)
		test.IsEqualInt(t, stored.DownloadsRemaining, 4)
		_, ok = GetFile(file.Id)
		test.IsEqualBool(t, ok, true)
	})
}

// TestExtendFileExpiryAfterScheduledDeletion verifies with a frozen clock that an
// extension is rejected once a scheduled deletion has become irreversible
func TestExtendFileExpiryAfterScheduledDeletion(t *testing.T) {
	// The timestamps are based on the real clock, so that cleanup goroutines from
	// previous tests do not remove the file while the bubble's clock is frozen
	realNow := time.Now().Unix()
	oldExpiry := realNow + 600
	newExpiry := realNow + 86400
	synctest.Test(t, func(t *testing.T) {
		file := createExpiringTestFile(t, "extendlate", "extendlatesha", oldExpiry, 1)

		ok := DeleteFileSchedule(file.Id, 60_000, true)
		test.IsEqualBool(t, ok, true)
		// No extension happens, the scheduled deletion fires and the cleanup removes the file
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		_, ok = database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, false)
		test.FileDoesNotExist(t, "test/data/extendlatesha")

		_, err := ExtendFileExpiry(file.Id, oldExpiry, newExpiry)
		test.IsEqualBool(t, errors.Is(err, ErrorFileAlreadyDeleted), true)
		_, ok = database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, false)
		test.FileDoesNotExist(t, "test/data/extendlatesha")
	})
}

// TestExtendFileExpiryConcurrent verifies that two concurrent extensions are resolved
// by the version token and that identical concurrent requests are idempotent
func TestExtendFileExpiryConcurrent(t *testing.T) {
	// The timestamps are based on the real clock, so that cleanup goroutines from
	// previous tests do not remove the file while the bubble's clock is frozen
	realNow := time.Now().Unix()
	oldExpiry := realNow + 600
	expiryA := realNow + 3600
	expiryB := realNow + 7200
	synctest.Test(t, func(t *testing.T) {
		// Two concurrent extensions with different targets: exactly one wins
		file := createExpiringTestFile(t, "extendconc1", "extendconcsha1", oldExpiry, 7)
		defer removeExpiringTestFile(file.Id, file.SHA1)
		results := make(chan error, 2)
		go func() {
			_, err := ExtendFileExpiry(file.Id, oldExpiry, expiryA)
			results <- err
		}()
		go func() {
			_, err := ExtendFileExpiry(file.Id, oldExpiry, expiryB)
			results <- err
		}()
		synctest.Wait()
		err1 := <-results
		err2 := <-results
		successCount := 0
		for _, err := range []error{err1, err2} {
			if err == nil {
				successCount++
			} else {
				test.IsEqualBool(t, errors.Is(err, ErrorExpiryVersionMismatch), true)
			}
		}
		test.IsEqualInt(t, successCount, 1)
		stored, ok := database.GetMetaDataById(file.Id)
		test.IsEqualBool(t, ok, true)
		winnerExpiry := stored.ExpireAt
		test.IsEqualBool(t, winnerExpiry == expiryA || winnerExpiry == expiryB, true)
		// The remaining downloads must not be reset
		test.IsEqualInt(t, stored.DownloadsRemaining, 7)
		test.FileExists(t, "test/data/extendconcsha1")

		// Replaying the winning request is idempotent
		_, err := ExtendFileExpiry(file.Id, oldExpiry, winnerExpiry)
		test.IsNil(t, err)
		// Replaying the losing request is rejected
		loserExpiry := expiryA
		if winnerExpiry == expiryA {
			loserExpiry = expiryB
		}
		_, err = ExtendFileExpiry(file.Id, oldExpiry, loserExpiry)
		test.IsEqualBool(t, errors.Is(err, ErrorExpiryVersionMismatch), true)

		// Two identical concurrent requests both succeed and are applied only once
		file2 := createExpiringTestFile(t, "extendconc2", "extendconcsha2", oldExpiry, 2)
		defer removeExpiringTestFile(file2.Id, file2.SHA1)
		go func() {
			_, err := ExtendFileExpiry(file2.Id, oldExpiry, expiryA)
			results <- err
		}()
		go func() {
			_, err := ExtendFileExpiry(file2.Id, oldExpiry, expiryA)
			results <- err
		}()
		synctest.Wait()
		test.IsNil(t, <-results)
		test.IsNil(t, <-results)
		stored, ok = database.GetMetaDataById(file2.Id)
		test.IsEqualBool(t, ok, true)
		test.IsEqualInt64(t, stored.ExpireAt, expiryA)
		test.IsEqualInt(t, stored.DownloadsRemaining, 2)
		test.FileExists(t, "test/data/extendconcsha2")
	})
}
