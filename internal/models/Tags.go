package models

import (
	"sort"
	"strings"
)

const (
	// MaxTagLength is the maximum number of bytes of a single tag
	MaxTagLength = 64
	// MaxTagsPerFile is the maximum number of tags that can be stored on a single file
	MaxTagsPerFile = 50
	// MaxTagBatchSize is the maximum number of files that can be modified in a single batch request
	MaxTagBatchSize = 100
)

// TagSet is an owner-scoped, deduplicated and sorted set of tags belonging to a file.
// The zero value is an empty set, so files without tags continue to work without migration data.
type TagSet []string

// SanitizeTags normalises the supplied tags: surrounding whitespace is removed, empty and
// overly long entries are dropped, the remainder is lower-cased, deduplicated and sorted.
// It returns false if more than MaxTagsPerFile valid tags remain after normalisation.
func SanitizeTags(tags []string) (TagSet, bool) {
	result := make(TagSet, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" || len(tag) > MaxTagLength {
			continue
		}
		tag = strings.ToLower(tag)
		if seen[tag] {
			continue
		}
		seen[tag] = true
		result = append(result, tag)
	}
	sort.Strings(result)
	if len(result) > MaxTagsPerFile {
		return nil, false
	}
	return result, true
}

// ContainsAll returns true if the set contains every tag of the supplied filter.
// An empty filter matches every set, including files without tags.
func (t TagSet) ContainsAll(filter TagSet) bool {
	for _, required := range filter {
		if !contains(t, required) {
			return false
		}
	}
	return true
}

// Add returns a new set containing the union of the current set and the supplied tags.
// The result is sorted and deduplicated. The boolean is false if the result would exceed
// MaxTagsPerFile, in which case the original set is returned unchanged.
func (t TagSet) Add(tags TagSet) (TagSet, bool) {
	merged := make(TagSet, 0, len(t)+len(tags))
	merged = append(merged, t...)
	merged = append(merged, tags...)
	sort.Strings(merged)
	result := merged[:0]
	var last string
	for _, tag := range merged {
		if len(result) > 0 && tag == last {
			continue
		}
		result = append(result, tag)
		last = tag
	}
	if len(result) > MaxTagsPerFile {
		return t, false
	}
	return result, true
}

// Remove returns a new set with all supplied tags removed. The result remains sorted.
func (t TagSet) Remove(tags TagSet) TagSet {
	if len(tags) == 0 {
		return append(TagSet{}, t...)
	}
	result := make(TagSet, 0, len(t))
	for _, tag := range t {
		if !contains(tags, tag) {
			result = append(result, tag)
		}
	}
	return result
}

// Equal reports whether two sets contain the same tags
func (t TagSet) Equal(other TagSet) bool {
	if len(t) != len(other) {
		return false
	}
	for i := range t {
		if t[i] != other[i] {
			return false
		}
	}
	return true
}

func contains(set TagSet, tag string) bool {
	// Sets are sorted, so a binary search keeps filtering cheap for large libraries
	index := sort.SearchStrings(set, tag)
	return index < len(set) && set[index] == tag
}
