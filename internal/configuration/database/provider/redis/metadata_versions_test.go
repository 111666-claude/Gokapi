package redis

import (
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// TestMetaDataVersions verifies that the version history survives a Redis round trip
func TestMetaDataVersions(t *testing.T) {
	instance, err := New(config)
	test.IsNil(t, err)
	defer instance.Close()

	fileWithVersions := models.File{
		Id:   "versioned",
		Name: "current.txt",
		SHA1: "sha-current",
		Versions: []models.FileVersion{
			{
				Name:        "old.txt",
				Size:        "10 B",
				SHA1:        "sha-old",
				ContentType: "text/plain",
				SizeBytes:   10,
				UploadDate:  1000,
				Encryption:  models.EncryptionInfo{IsEncrypted: true, DecryptionKey: []byte("key")},
			},
			{
				Name:       "older.txt",
				Size:       "8 B",
				SHA1:       "sha-older",
				SizeBytes:  8,
				UploadDate: 500,
			},
		},
	}
	instance.SaveMetaData(fileWithVersions)
	instance.SaveMetaData(models.File{Id: "plain", Name: "plain.txt", SHA1: "sha-plain"})
	defer instance.DeleteMetaData("versioned")
	defer instance.DeleteMetaData("plain")

	retrieved, ok := instance.GetMetaDataById("versioned")
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, len(retrieved.Versions), 2)
	test.IsEqualString(t, retrieved.Versions[0].SHA1, "sha-old")
	test.IsEqualString(t, retrieved.Versions[0].Name, "old.txt")
	test.IsEqualBool(t, retrieved.Versions[0].Encryption.IsEncrypted, true)
	test.IsEqualByteSlice(t, retrieved.Versions[0].Encryption.DecryptionKey, []byte("key"))
	test.IsEqualString(t, retrieved.Versions[1].SHA1, "sha-older")
	test.IsEqualInt64(t, retrieved.Versions[1].SizeBytes, 8)
	// Internal transport field must not leak into the model
	test.IsEqualInt(t, len(retrieved.InternalRedisVersions), 0)

	plain, ok := instance.GetMetaDataById("plain")
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, len(plain.Versions), 0)

	all := instance.GetAllMetadata()
	test.IsEqualInt(t, len(all["versioned"].Versions), 2)
}
