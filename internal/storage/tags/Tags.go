// Package tags implements owner-scoped file tagging: tag-intersection filtering with stable
// cursor pagination and all-or-nothing batch modifications guarded by optimistic concurrency.
package tags

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage"
)

const (
	// DefaultPageSize is used when no limit is supplied
	DefaultPageSize = 50
	// MaxPageSize limits how many files a single page may contain
	MaxPageSize = 500
)

// Errors returned by the tag service. Callers translate these into HTTP responses.
var (
	ErrEmptyBatch        = errors.New("no file ids supplied")
	ErrBatchTooLarge     = errors.New("too many files in batch")
	ErrEmptyTags         = errors.New("no tags supplied")
	ErrInvalidCursor     = errors.New("invalid pagination cursor")
	ErrFileNotFound      = errors.New("file not found")
	ErrNoPermission      = errors.New("no permission to modify this file")
	ErrVersionMismatch   = errors.New("file has been modified since it was read, please re-read and retry")
	ErrInvalidTag        = errors.New("invalid tag supplied")
	ErrTooManyTags       = errors.New("too many tags on file")
	ErrDuplicateFileInId = errors.New("duplicate file id in batch")
)

// ListPage is one page of a filtered file listing together with the cursor for the next page.
type ListPage struct {
	Files        []models.FileApiOutput `json:"Files"`
	NextCursor   string                 `json:"NextCursor"`
	HasMore      bool                   `json:"HasMore"`
	FilteredTags models.TagSet          `json:"FilteredTags"`
}

// ParseTagHeader splits a comma-separated tag header into a sanitised, deduplicated and sorted
// filter set. An empty header yields an empty filter that matches every file, including untagged ones.
func ParseTagHeader(raw string) (models.TagSet, error) {
	if strings.TrimSpace(raw) == "" {
		return models.TagSet{}, nil
	}
	parts := strings.Split(raw, ",")
	result, ok := models.SanitizeTags(parts)
	if !ok {
		return nil, ErrTooManyTags
	}
	return result, nil
}

type cursorPayload struct {
	Name string `json:"n"`
	Id   string `json:"i"`
}

// EncodeCursor builds an opaque cursor pointing at the last returned file. Sorting is by
// (Name, Id), both ascending, so the cursor remains stable as long as the name does not change.
func EncodeCursor(file models.FileApiOutput) string {
	payload := cursorPayload{Name: file.Name, Id: file.Id}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(raw string) (cursorPayload, error) {
	if raw == "" {
		return cursorPayload{}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return cursorPayload{}, ErrInvalidCursor
	}
	var payload cursorPayload
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return cursorPayload{}, ErrInvalidCursor
	}
	if payload.Id == "" {
		return cursorPayload{}, ErrInvalidCursor
	}
	return payload, nil
}

// List returns one page of files visible to the user, restricted to files containing every
// supplied tag. Files without tags are included whenever the filter is empty. Pagination uses
// an opaque cursor over the stable (Name, Id) order, so concurrent uploads never duplicate or
// skip a row inside a traversal.
func List(user models.User, tagFilter models.TagSet, cursor string, limit int, includeFileRequests, onlyEndToEndEncrypted bool) (ListPage, error) {
	if limit <= 0 {
		limit = DefaultPageSize
	}
	if limit > MaxPageSize {
		limit = MaxPageSize
	}
	start, err := decodeCursor(cursor)
	if err != nil {
		return ListPage{}, err
	}

	config := configuration.Get()
	timeNow := time.Now().Unix()
	var matching []models.FileApiOutput
	for _, element := range database.GetAllMetadata() {
		if !includeFileRequests && element.IsFileRequest() {
			continue
		}
		if onlyEndToEndEncrypted && !element.Encryption.IsEndToEndEncrypted {
			continue
		}
		if element.UserId != user.Id && !user.HasPermission(models.UserPermListOtherUploads) {
			continue
		}
		if storage.IsExpiredFile(element, timeNow) {
			continue
		}
		if !element.Tags.ContainsAll(tagFilter) {
			continue
		}
		output, err := element.ToFileApiOutput(config.ServerUrl, config.IncludeFilename)
		if err != nil {
			return ListPage{}, err
		}
		matching = append(matching, output)
	}

	sort.Slice(matching, func(i, j int) bool {
		if matching[i].Name != matching[j].Name {
			return matching[i].Name < matching[j].Name
		}
		return matching[i].Id < matching[j].Id
	})

	pageStart := 0
	if cursor != "" {
		pageStart = sort.Search(len(matching), func(i int) bool {
			if matching[i].Name != start.Name {
				return matching[i].Name > start.Name
			}
			return matching[i].Id > start.Id
		})
	}

	page := ListPage{Files: []models.FileApiOutput{}, FilteredTags: tagFilter}
	end := pageStart + limit
	hasMore := end < len(matching)
	if end > len(matching) {
		end = len(matching)
	}
	page.Files = matching[pageStart:end]
	page.HasMore = hasMore
	if hasMore && len(page.Files) > 0 {
		page.NextCursor = EncodeCursor(page.Files[len(page.Files)-1])
	}
	return page, nil
}

func canModifyFile(file models.File, user models.User) bool {
	return file.UserId == user.Id || user.HasPermission(models.UserPermEditOtherUploads)
}

// validateBatch loads every target once, enforcing ownership/permission rules, unique ids and
// optimistic-concurrency versions. It returns the current file models in the order requested.
func validateBatch(fileIds []string, expectedVersions []int64, user models.User) ([]models.File, error) {
	if len(fileIds) == 0 {
		return nil, ErrEmptyBatch
	}
	if len(fileIds) > models.MaxTagBatchSize {
		return nil, ErrBatchTooLarge
	}
	seen := make(map[string]bool, len(fileIds))
	files := make([]models.File, len(fileIds))
	for i, id := range fileIds {
		if id == "" {
			return nil, ErrFileNotFound
		}
		if seen[id] {
			return nil, ErrDuplicateFileInId
		}
		seen[id] = true
		file, ok := database.GetMetaDataById(id)
		if !ok {
			return nil, ErrFileNotFound
		}
		if !canModifyFile(file, user) {
			return nil, ErrNoPermission
		}
		if file.Version != expectedVersions[i] {
			return nil, ErrVersionMismatch
		}
		files[i] = file
	}
	return files, nil
}

// AddTags applies the supplied tag set to every target file. All permission and version checks
// pass for the complete batch before any write occurs, otherwise the request fails atomically.
// It returns the updated files with their new versions.
func AddTags(fileIds []string, expectedVersions []int64, tags models.TagSet, user models.User) ([]models.File, error) {
	if len(tags) == 0 {
		return nil, ErrEmptyTags
	}
	files, err := validateBatch(fileIds, expectedVersions, user)
	if err != nil {
		return nil, err
	}
	changes := make([]models.TagChange, len(files))
	updated := make([]models.File, len(files))
	for i, file := range files {
		newTags, ok := file.Tags.Add(tags)
		if !ok {
			return nil, ErrTooManyTags
		}
		changes[i] = models.TagChange{FileId: file.Id, NewTags: newTags, ExpectedVersion: file.Version}
		updated[i] = file
		updated[i].Tags = newTags
	}
	if err := database.UpdateMetaDataTagsAtomically(changes); err != nil {
		return nil, mapProviderError(err)
	}
	for i := range updated {
		updated[i].Version = files[i].Version + 1
	}
	return updated, nil
}

// RemoveTags deletes the supplied tags from every target file. All permission and version checks
// pass for the complete batch before any write occurs, otherwise the request fails atomically.
// It returns the updated files with their new versions.
func RemoveTags(fileIds []string, expectedVersions []int64, tags models.TagSet, user models.User) ([]models.File, error) {
	if len(tags) == 0 {
		return nil, ErrEmptyTags
	}
	files, err := validateBatch(fileIds, expectedVersions, user)
	if err != nil {
		return nil, err
	}
	changes := make([]models.TagChange, len(files))
	updated := make([]models.File, len(files))
	for i, file := range files {
		newTags := file.Tags.Remove(tags)
		changes[i] = models.TagChange{FileId: file.Id, NewTags: newTags, ExpectedVersion: file.Version}
		updated[i] = file
		updated[i].Tags = newTags
	}
	if err := database.UpdateMetaDataTagsAtomically(changes); err != nil {
		return nil, mapProviderError(err)
	}
	for i := range updated {
		updated[i].Version = files[i].Version + 1
	}
	return updated, nil
}

// SanitizeInputTags validates tags supplied by a client. Blank entries and entries exceeding
// MaxTagLength are rejected instead of silently dropped, so clients learn about malformed input.
func SanitizeInputTags(raw []string) (models.TagSet, error) {
	for _, tag := range raw {
		trimmed := strings.TrimSpace(tag)
		if trimmed == "" || len(trimmed) > models.MaxTagLength {
			return nil, ErrInvalidTag
		}
	}
	result, ok := models.SanitizeTags(raw)
	if !ok {
		return nil, ErrTooManyTags
	}
	return result, nil
}

func mapProviderError(err error) error {
	var notFound *models.ErrFileNotFound
	if errors.As(err, &notFound) {
		return ErrFileNotFound
	}
	var mismatch *models.ErrVersionMismatch
	if errors.As(err, &mismatch) {
		return ErrVersionMismatch
	}
	return err
}
