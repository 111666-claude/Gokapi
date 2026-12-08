// Package receipt stores the opaque, one-per-submission receipts that are
// issued to visitors after a successful File Request upload.
//
// A receipt is a capability token: its high-entropy value is the only
// credential needed to query the status of exactly one submission. It does
// not grant access to the owner's file list or to any other submission.
//
// The store is in-memory and process-local, similar to chunk reservations.
// Receipts are removed immediately when their File Request is revoked
// (deleted), and expired records are garbage-collected.
package receipt

import (
	"hash/fnv"
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/helper"
)

const (
	// StatusPending means the completion request was accepted but the file
	// has not been finalised yet (used for non-blocking uploads).
	StatusPending = "pending"
	// StatusCompleted means the submission was finalised and the file exists.
	StatusCompleted = "completed"
	// StatusFailed means finalisation of the submission failed.
	StatusFailed = "failed"
	// StatusExpired means the receipt or its submission is no longer valid,
	// e.g. the receipt retention time elapsed or the file was removed.
	StatusExpired = "expired"

	// tokenLength is the length of the opaque receipt token. With the
	// alphanumeric alphabet used by helper.GenerateRandomString this is
	// roughly 238 bits of entropy, so enumeration is infeasible.
	tokenLength = 40

	// receiptLifetime is how long a receipt can be used to query the status
	// of its submission. Revocation of the File Request invalidates it
	// immediately regardless of this lifetime.
	receiptLifetime = 30 * 24 * time.Hour

	// gcInterval controls how often expired receipts are removed.
	gcInterval = 10 * time.Minute

	// completionLockStripes is the number of striped mutexes used to serialise
	// completion requests with the same chunk UUID.
	completionLockStripes = 256
)

// Receipt is the server-side record behind an opaque receipt token.
// Instances returned by Get are copies and safe to read without holding locks.
type Receipt struct {
	// Token is the opaque, unguessable receipt value handed to the uploader.
	Token string
	// FileRequestId is the File Request this submission belongs to.
	FileRequestId string
	// ChunkUuid is the chunk upload UUID, used as the idempotency key for
	// repeated completion requests (e.g. after a disconnect retry).
	ChunkUuid string
	// FileId is the identity of the created file once StatusCompleted.
	FileId string
	// Status is one of the Status* constants.
	Status string
	// ErrorMessage contains a safe-ish internal error for StatusFailed.
	// It must not be forwarded verbatim to clients.
	ErrorMessage string
	// CreatedAt is the creation timestamp in unix seconds.
	CreatedAt int64
	// UpdatedAt is the last state change timestamp in unix seconds.
	UpdatedAt int64
	// ExpiresAt is the unix timestamp after which the receipt is expired.
	ExpiresAt int64
}

type store struct {
	mu sync.RWMutex
	// byToken maps receipt token to the receipt record.
	byToken map[string]*Receipt
	// byCompletion maps "<fileRequestId>\x00<chunkUuid>" to a receipt token.
	// This makes repeated completion requests return the same receipt.
	byCompletion map[string]string
	// byRequest maps a File Request ID to the set of its receipt tokens, so
	// revoking a request invalidates all of its receipts immediately.
	byRequest map[string]map[string]struct{}

	completionLocks [completionLockStripes]sync.Mutex
}

var defaultStore = newStore()

func newStore() *store {
	s := &store{
		byToken:      make(map[string]*Receipt),
		byCompletion: make(map[string]string),
		byRequest:    make(map[string]map[string]struct{}),
	}
	go s.runGC()
	return s
}

// NewToken generates a fresh opaque receipt token.
func NewToken() string {
	return helper.GenerateRandomString(tokenLength)
}

// CompletionKey builds the idempotency key for a completion request.
func CompletionKey(fileRequestId, chunkUuid string) string {
	return fileRequestId + "\x00" + chunkUuid
}

// LockCompletion serialises completion processing for the given completion
// key. The returned function must be called when the critical section ends.
// Locks are striped so unrelated uploads do not contend.
func LockCompletion(key string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	lock := &defaultStore.completionLocks[h.Sum32()%completionLockStripes]
	lock.Lock()
	return lock.Unlock
}

// CreateOrGet returns the receipt for the given completion key, creating a
// new pending receipt if none exists. If a receipt already exists (for
// example because the completion request is retried after a lost response),
// the existing receipt — and therefore its token — is returned unchanged.
func CreateOrGet(fileRequestId, chunkUuid string) Receipt {
	defaultStore.mu.Lock()
	defer defaultStore.mu.Unlock()

	key := CompletionKey(fileRequestId, chunkUuid)
	if token, ok := defaultStore.byCompletion[key]; ok {
		if rec, exists := defaultStore.byToken[token]; exists {
			return *rec
		}
	}

	now := time.Now().Unix()
	rec := &Receipt{
		Token:         NewToken(),
		FileRequestId: fileRequestId,
		ChunkUuid:     chunkUuid,
		Status:        StatusPending,
		CreatedAt:     now,
		UpdatedAt:     now,
		ExpiresAt:     now + int64(receiptLifetime/time.Second),
	}
	defaultStore.byToken[rec.Token] = rec
	defaultStore.byCompletion[key] = rec.Token
	if defaultStore.byRequest[fileRequestId] == nil {
		defaultStore.byRequest[fileRequestId] = make(map[string]struct{})
	}
	defaultStore.byRequest[fileRequestId][rec.Token] = struct{}{}
	return *rec
}

// Get returns a copy of the receipt for the given token.
func Get(token string) (Receipt, bool) {
	defaultStore.mu.RLock()
	defer defaultStore.mu.RUnlock()
	rec, ok := defaultStore.byToken[token]
	if !ok {
		return Receipt{}, false
	}
	return *rec, true
}

// GetByCompletion returns the receipt associated with a completion key.
func GetByCompletion(fileRequestId, chunkUuid string) (Receipt, bool) {
	defaultStore.mu.RLock()
	defer defaultStore.mu.RUnlock()
	token, ok := defaultStore.byCompletion[CompletionKey(fileRequestId, chunkUuid)]
	if !ok {
		return Receipt{}, false
	}
	rec, ok := defaultStore.byToken[token]
	if !ok {
		return Receipt{}, false
	}
	return *rec, true
}

// MarkCompleted transitions a receipt to completed and records the file
// identity. It is a no-op if the receipt does not exist.
func MarkCompleted(token, fileId string) {
	defaultStore.mu.Lock()
	defer defaultStore.mu.Unlock()
	rec, ok := defaultStore.byToken[token]
	if !ok {
		return
	}
	rec.Status = StatusCompleted
	rec.FileId = fileId
	rec.ErrorMessage = ""
	rec.UpdatedAt = time.Now().Unix()
}

// MarkFailed transitions a receipt to failed and records the error message.
func MarkFailed(token, errMessage string) {
	defaultStore.mu.Lock()
	defer defaultStore.mu.Unlock()
	rec, ok := defaultStore.byToken[token]
	if !ok {
		return
	}
	rec.Status = StatusFailed
	rec.ErrorMessage = errMessage
	rec.UpdatedAt = time.Now().Unix()
}

// Invalidate deletes a single receipt (used when its submission is gone).
func Invalidate(token string) {
	defaultStore.mu.Lock()
	defer defaultStore.mu.Unlock()
	defaultStore.deleteLocked(token)
}

// InvalidateByFileRequest immediately removes every receipt belonging to the
// given File Request. This is called when the request is revoked/deleted, so
// all issued receipts stop working at once.
func InvalidateByFileRequest(fileRequestId string) {
	defaultStore.mu.Lock()
	defer defaultStore.mu.Unlock()
	tokens := defaultStore.byRequest[fileRequestId]
	for token := range tokens {
		defaultStore.deleteLocked(token)
	}
	delete(defaultStore.byRequest, fileRequestId)
}

// IsExpired reports whether the receipt's retention time has elapsed.
func IsExpired(rec Receipt, now int64) bool {
	return rec.ExpiresAt > 0 && now > rec.ExpiresAt
}

// deleteLocked removes the receipt and all its indexes. Callers must hold
// the write lock.
func (s *store) deleteLocked(token string) {
	rec, ok := s.byToken[token]
	if !ok {
		return
	}
	delete(s.byToken, token)
	delete(s.byCompletion, CompletionKey(rec.FileRequestId, rec.ChunkUuid))
	if tokens, ok := s.byRequest[rec.FileRequestId]; ok {
		delete(tokens, token)
		if len(tokens) == 0 {
			delete(s.byRequest, rec.FileRequestId)
		}
	}
}

// runGC periodically removes expired receipts so the store cannot grow
// unbounded. It runs for the lifetime of the process.
func (s *store) runGC() {
	ticker := time.NewTicker(gcInterval)
	defer ticker.Stop()
	for range ticker.C {
		s.gc()
	}
}

func (s *store) gc() {
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, rec := range s.byToken {
		if IsExpired(*rec, now) {
			s.deleteLocked(token)
		}
	}
}

// resetForTesting clears the store. It is intended for tests only.
func resetForTesting() {
	defaultStore.mu.Lock()
	defer defaultStore.mu.Unlock()
	defaultStore.byToken = make(map[string]*Receipt)
	defaultStore.byCompletion = make(map[string]string)
	defaultStore.byRequest = make(map[string]map[string]struct{})
}
