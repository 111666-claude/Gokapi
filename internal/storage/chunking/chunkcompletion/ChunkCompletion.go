// Package chunkcompletion serialises the finalisation of chunk uploads.
//
// A chunk upload is identified by the client-generated UUID used as the chunk
// file name. Without serialisation, two concurrent completion requests for the
// same UUID (e.g. a client retrying while the first request is still running)
// can both pass the existence checks and publish the upload twice. The locks
// here ensure only one goroutine finalises a given chunk, and the stored
// result makes a repeated completion idempotent: successful retries return the
// already created file and failed retries return the original error instead of
// creating any additional files.
package chunkcompletion

import (
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/models"
)

// retentionTime is how long the outcome of a completion is kept. It matches the
// lifetime of other upload-related state (processing statuses, chunk
// reservations). After it elapses, a client may legitimately reuse the UUID.
const retentionTime = 24 * time.Hour

// Result is the outcome of a chunk completion. Exactly one of File or Err is
// populated.
type Result struct {
	File      models.File
	Err       error
	createdAt time.Time
}

var (
	mutexes   = make(map[string]*sync.Mutex)
	mutexLock sync.Mutex

	results     = make(map[string]Result)
	resultsLock sync.RWMutex

	runGcOnce sync.Once
)

// GetResult returns the stored result of a previous completion and whether one
// exists. A failed completion is stored as well, so retries do not reprocess a
// chunk that has already been rejected.
func GetResult(chunkId string) (Result, bool) {
	resultsLock.RLock()
	defer resultsLock.RUnlock()
	result, ok := results[chunkId]
	return result, ok
}

// Lock acquires the lock that guards the finalisation of the given chunk. It
// must be paired with Unlock. Repeated calls on the same goroutine without an
// intervening Unlock will deadlock, as the underlying lock is not reentrant.
func Lock(chunkId string) {
	mutexLock.Lock()
	lock, ok := mutexes[chunkId]
	if !ok {
		lock = &sync.Mutex{}
		mutexes[chunkId] = lock
	}
	mutexLock.Unlock()
	lock.Lock()
}

// Unlock releases the lock acquired by Lock.
func Unlock(chunkId string) {
	mutexLock.Lock()
	lock, ok := mutexes[chunkId]
	mutexLock.Unlock()
	if ok {
		lock.Unlock()
	}
}

// SetResult stores the outcome of a completed finalisation attempt.
func SetResult(chunkId string, result Result) {
	result.createdAt = time.Now()
	resultsLock.Lock()
	results[chunkId] = result
	resultsLock.Unlock()
	runGcOnce.Do(func() { go garbageCollection(true) })
}

// Delete removes all state kept for the given chunk. It is used by tests and
// cleanup paths that need a pristine state.
func Delete(chunkId string) {
	resultsLock.Lock()
	delete(results, chunkId)
	resultsLock.Unlock()

	mutexLock.Lock()
	delete(mutexes, chunkId)
	mutexLock.Unlock()
}

// garbageCollection removes result entries older than retentionTime. The
// per-chunk mutexes are intentionally not removed: a lock entry must survive
// for as long as any goroutine can hold it, and the entries are small (one
// mutex per client-generated UUID).
func garbageCollection(runPeriodically bool) {
	cutOff := time.Now().Add(-retentionTime)

	resultsLock.Lock()
	for chunkId, result := range results {
		if result.createdAt.Before(cutOff) {
			delete(results, chunkId)
		}
	}
	resultsLock.Unlock()

	if runPeriodically {
		time.Sleep(time.Hour)
		go garbageCollection(true)
	}
}
