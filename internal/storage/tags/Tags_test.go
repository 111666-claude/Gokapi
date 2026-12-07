package tags

import (
	"os"
	"testing"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
	"github.com/forceu/gokapi/internal/test/testconfiguration"
)

func TestMain(m *testing.M) {
	testconfiguration.Create(true)
	configuration.Load()
	configuration.ConnectDatabase()
	exitVal := m.Run()
	testconfiguration.Delete()
	os.Exit(exitVal)
}

func saveTagFile(t *testing.T, id, name string, owner int, tagSet models.TagSet) models.File {
	t.Helper()
	return database.SaveMetaData(models.File{
		Id:                 id,
		Name:               name,
		SHA1:               "sha-" + id,
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
		UserId:             owner,
		Tags:               tagSet,
	})
}

func TestParseTagHeader(t *testing.T) {
	filter, err := ParseTagHeader(" Contract, contract,renewal ,")
	test.IsNil(t, err)
	test.IsEqual(t, filter, models.TagSet{"contract", "renewal"})

	empty, err := ParseTagHeader("   ")
	test.IsNil(t, err)
	test.IsEqualInt(t, len(empty), 0)
}

func TestListFilteringAndCursor(t *testing.T) {
	owner := models.User{Id: 700}
	other := models.User{Id: 701}
	saveTagFile(t, "srv1", "alpha.txt", owner.Id, models.TagSet{"contract"})
	saveTagFile(t, "srv2", "bravo.txt", owner.Id, models.TagSet{"contract", "renewal"})
	saveTagFile(t, "srv3", "charlie.txt", owner.Id, models.TagSet{}) // untagged, must stay listable
	saveTagFile(t, "srv4", "delta.txt", other.Id, models.TagSet{"contract"})
	defer func() {
		for _, id := range []string{"srv1", "srv2", "srv3", "srv4"} {
			database.DeleteMetaData(id)
		}
	}()

	// No filter: all three own files, including the untagged one
	page, err := List(owner, models.TagSet{}, "", 50, false, false)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(page.Files), 3)
	test.IsEqualBool(t, page.HasMore, false)

	// Tag intersection excludes the untagged file
	page, err = List(owner, models.TagSet{"contract"}, "", 50, false, false)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(page.Files), 2)
	for _, f := range page.Files {
		test.IsEqualBool(t, contains(f.Tags, "contract"), true)
	}

	// Two-tag intersection leaves a single file
	page, err = List(owner, models.TagSet{"contract", "renewal"}, "", 50, false, false)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(page.Files), 1)
	test.IsEqualString(t, page.Files[0].Id, "srv2")

	// Owner scoping: the other user sees only their own file
	page, err = List(other, models.TagSet{"contract"}, "", 50, false, false)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(page.Files), 1)
	test.IsEqualString(t, page.Files[0].Id, "srv4")

	// Cursor traversal over the two "contract" files in stable (name, id) order
	first, err := List(owner, models.TagSet{"contract"}, "", 1, false, false)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(first.Files), 1)
	test.IsEqualString(t, first.Files[0].Id, "srv1")
	test.IsEqualBool(t, first.HasMore, true)
	test.IsNotEmpty(t, first.NextCursor)

	second, err := List(owner, models.TagSet{"contract"}, first.NextCursor, 1, false, false)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(second.Files), 1)
	test.IsEqualString(t, second.Files[0].Id, "srv2")
	test.IsEqualBool(t, second.HasMore, false)
	test.IsEmpty(t, second.NextCursor)

	// A corrupted cursor is rejected rather than silently ignored
	_, err = List(owner, models.TagSet{}, "!!!not-base64!!!", 50, false, false)
	if err == nil {
		t.Fatal("expected invalid cursor error")
	}
}

func contains(set []string, wanted string) bool {
	for _, value := range set {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestBatchAddRemove(t *testing.T) {
	owner := models.User{Id: 800}
	fileA := saveTagFile(t, "bat1", "bat1.txt", owner.Id, models.TagSet{})
	fileB := saveTagFile(t, "bat2", "bat2.txt", owner.Id, models.TagSet{"existing"})
	defer func() {
		database.DeleteMetaData("bat1")
		database.DeleteMetaData("bat2")
	}()

	updated, err := AddTags([]string{"bat1", "bat2"}, []int64{fileA.Version, fileB.Version},
		models.TagSet{"contract", "renewal"}, owner)
	test.IsNil(t, err)
	test.IsEqualInt(t, len(updated), 2)
	storedA, ok := database.GetMetaDataById("bat1")
	test.IsEqualBool(t, ok, true)
	test.IsEqual(t, storedA.Tags, models.TagSet{"contract", "renewal"})
	storedB, _ := database.GetMetaDataById("bat2")
	test.IsEqual(t, storedB.Tags, models.TagSet{"contract", "existing", "renewal"})

	// Stale version rejects the whole batch without writing
	_, err = RemoveTags([]string{"bat1", "bat2"}, []int64{storedA.Version, 1},
		models.TagSet{"contract"}, owner)
	if err != ErrVersionMismatch {
		t.Fatalf("expected ErrVersionMismatch, got %v", err)
	}
	storedA, _ = database.GetMetaDataById("bat1")
	test.IsEqual(t, storedA.Tags, models.TagSet{"contract", "renewal"})

	// Current versions allow removal
	_, err = RemoveTags([]string{"bat1", "bat2"}, []int64{storedA.Version, storedB.Version},
		models.TagSet{"renewal"}, owner)
	test.IsNil(t, err)
	storedA, _ = database.GetMetaDataById("bat1")
	storedB, _ = database.GetMetaDataById("bat2")
	test.IsEqual(t, storedA.Tags, models.TagSet{"contract"})
	test.IsEqual(t, storedB.Tags, models.TagSet{"contract", "existing"})
}

func TestBatchValidationErrors(t *testing.T) {
	owner := models.User{Id: 900}
	other := models.User{Id: 901}
	file := saveTagFile(t, "val1", "val1.txt", owner.Id, models.TagSet{})
	defer database.DeleteMetaData("val1")

	if _, err := AddTags(nil, nil, models.TagSet{"x"}, owner); err != ErrEmptyBatch {
		t.Fatalf("expected ErrEmptyBatch, got %v", err)
	}
	if _, err := AddTags([]string{"val1"}, []int64{file.Version}, models.TagSet{}, owner); err != ErrEmptyTags {
		t.Fatalf("expected ErrEmptyTags, got %v", err)
	}
	if _, err := AddTags([]string{"val1"}, []int64{file.Version}, models.TagSet{"x"}, other); err != ErrNoPermission {
		t.Fatalf("expected ErrNoPermission, got %v", err)
	}
	if _, err := AddTags([]string{"missing"}, []int64{1}, models.TagSet{"x"}, owner); err != ErrFileNotFound {
		t.Fatalf("expected ErrFileNotFound, got %v", err)
	}
	if _, err := AddTags([]string{"val1", "val1"}, []int64{file.Version, file.Version},
		models.TagSet{"x"}, owner); err != ErrDuplicateFileInId {
		t.Fatalf("expected ErrDuplicateFileInId, got %v", err)
	}
}
