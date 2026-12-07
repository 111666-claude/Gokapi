package apimutex

import (
	"hash/fnv"
	"sort"
	"sync"
)

const numStripes = 256

var stripes [numStripes]sync.Mutex

func getStripe(objectType int, key string) *sync.Mutex {
	switch objectType {
	case TypeUser, TypeApiKey, TypeMetaData:
		// valid
	default:
		panic("invalid object type")
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte{byte(objectType)})
	_, _ = h.Write([]byte(key))
	return &stripes[h.Sum32()%numStripes]
}

func getStripeIndex(objectType int, key string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte{byte(objectType)})
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % numStripes)
}

const (
	TypeUser = iota
	TypeApiKey
	TypeMetaData
)

func Lock(objectType int, key string) {
	getStripe(objectType, key).Lock()
}

func Unlock(objectType int, key string) {
	getStripe(objectType, key).Unlock()
}

// LockMultiple locks all stripes needed for the supplied keys, deduplicating keys that map to
// the same stripe so the caller never re-locks a mutex it already holds. Stripes are acquired
// in a deterministic order to keep lock acquisition consistent across requests. The returned
// function unlocks everything and must be called exactly once when the operation is finished.
func LockMultiple(objectType int, keys []string) func() {
	unique := make(map[int]bool, len(keys))
	indices := make([]int, 0, len(keys))
	for _, key := range keys {
		index := getStripeIndex(objectType, key)
		if unique[index] {
			continue
		}
		unique[index] = true
		indices = append(indices, index)
	}
	sort.Ints(indices)
	for _, index := range indices {
		stripes[index].Lock()
	}
	return func() {
		for _, index := range indices {
			stripes[index].Unlock()
		}
	}
}
