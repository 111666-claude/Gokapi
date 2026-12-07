package models

// TagChange is a single entry of a batch tag modification. The change is only applied if the
// file still exists and its stored Version equals ExpectedVersion, otherwise the whole batch
// is rejected without writing anything.
type TagChange struct {
	FileId          string
	NewTags         TagSet
	ExpectedVersion int64
}
