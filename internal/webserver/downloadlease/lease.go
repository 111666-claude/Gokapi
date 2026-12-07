// Package downloadlease implements short-lived logical download leases for
// files that have a finite number of allowed downloads.
//
// The problem this solves: when a browser downloads a large file and segments
// or resumes it with HTTP Range requests, every request used to decrement the
// file's download quota. A single legitimate download could therefore consume
// several quota tokens.
//
// Lease model
//
//   - The first authorized request for a limited file atomically occupies
//     exactly one quota token (see QuotaStore.TryConsumeDownload). A random,
//     opaque lease token is issued to the client and bound to the client
//     identity (hash of IP address and User-Agent).
//   - Any subsequent request that presents the same token through one of the
//     supported channels (X-Gokapi-Download-Lease header, "lease" query
//     parameter or the per-file lease cookie) and passes the client binding
//     check is served from the same lease and does not touch the quota.
//     Range requests and interrupted-resume retries therefore count as one
//     logical download.
//   - A lease is valid for its idle TTL; every validated request slides the
//     expiry forward. Byte intervals actually served are recorded and merged.
//     Once their union covers the complete file, the lease is settled: the
//     occupied quota is charged permanently.
//   - If a lease expires while the recorded intervals do not cover the whole
//     file, it is released and the occupied quota is refunded exactly once.
//     DownloadCount is an audit counter of authorized logical downloads and
//     is never rolled back.
//   - A process restart discards the in-memory lease table. Outstanding
//     occupations remain settled in the durable metadata counters (no
//     refund), and a client presenting a stale token must authorize a new
//     logical download. Because quota occupation is a conditional atomic
//     update on the persisted metadata row, a restart can never issue more
//     grants than the remaining quota allows.
package downloadlease

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/environment"
	"github.com/forceu/gokapi/internal/helper"
)

const (
	// HeaderToken is the request/response header used to transport the lease
	// token for scripted and API clients.
	HeaderToken = "X-Gokapi-Download-Lease"
	// QueryToken is the query parameter name used to transport the lease token.
	QueryToken = "lease"
	// CookiePrefix is the prefix of the per-file cookie that stores the lease
	// token for browser navigations and cookie-jar clients.
	CookiePrefix = "gokapi_dl_lease_"

	// DefaultTTL is the default idle lifetime of a lease. It can be overridden
	// with the GOKAPI_DOWNLOAD_LEASE_TTL_SECONDS environment variable.
	DefaultTTL = 10 * time.Minute

	// janitorInterval is how often expired leases are reconciled while the
	// default manager is running.
	janitorInterval = time.Minute

	// tokenLength is the length of the random lease token.
	tokenLength = 40
)

// State is the lifecycle state of a lease.
type State int

const (
	// StateActive means the lease is currently usable for range requests.
	StateActive State = iota
	// StateCompleted means all bytes of the file have been served under this
	// lease; the quota charge is final. The lease remains usable until its
	// expiry so that a late duplicate resume request still works.
	StateCompleted
	// StateReleased means the lease expired before the file was fully served
	// and its quota was refunded. The lease is removed from the table.
	StateReleased
)

// Interval is an inclusive byte range [Start, End].
type Interval struct {
	Start int64
	End   int64
}

// Lease is a single logical download authorization.
type Lease struct {
	Token     string
	FileId    string
	ClientKey string
	SizeBytes int64

	CreatedAt time.Time
	ExpiresAt time.Time
	State     State

	// Covered contains merged, sorted, non-overlapping inclusive intervals
	// that have been served under this lease.
	Covered []Interval
}

// QuotaStore is the durable accounting backend the manager operates on. The
// production implementation is backed by the Gokapi database abstraction;
// tests use an in-memory fake.
type QuotaStore interface {
	// TryConsumeDownload atomically occupies one download quota for the file.
	// It returns true if a quota was consumed, false if no quota remains.
	TryConsumeDownload(fileId string) bool
	// RefundDownload returns one previously occupied quota for the file. It is
	// called at most once per released lease.
	RefundDownload(fileId string)
}

// Manager keeps the active leases for one Gokapi process.
type Manager struct {
	mu     sync.Mutex
	leases map[string]*Lease

	quota QuotaStore
	ttl   time.Duration
	now   func() time.Time

	janitorOnce sync.Once
	stopCh      chan struct{}
}

// NewManager creates a lease manager. A nil quota store is only acceptable
// for managers whose acquisition path is never used in tests.
func NewManager(quota QuotaStore, ttl time.Duration) *Manager {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Manager{
		leases: make(map[string]*Lease),
		quota:  quota,
		ttl:    ttl,
		now:    time.Now,
		stopCh: make(chan struct{}),
	}
}

// SetClock replaces the time source. It is intended for deterministic tests.
func (m *Manager) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now != nil {
		m.now = now
	}
}

// TTL returns the configured lease lifetime.
func (m *Manager) TTL() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ttl
}

// Acquire creates and stores a new lease for a quota occupation that has
// already been performed.
func (m *Manager) Acquire(fileId, clientKey string, sizeBytes int64) *Lease {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	lease := &Lease{
		Token:     helper.GenerateRandomString(tokenLength),
		FileId:    fileId,
		ClientKey: clientKey,
		SizeBytes: sizeBytes,
		CreatedAt: now,
		ExpiresAt: now.Add(m.ttl),
		State:     StateActive,
	}
	m.leases[lease.Token] = lease
	return lease
}

// Validate returns the lease if the token refers to an existing, unexpired
// lease for the given file and the client identity matches the one bound at
// acquisition. It also slides the expiry forward. It returns nil otherwise
// (unknown token, wrong file, foreign client or expired lease).
func (m *Manager) Validate(token, fileId, clientKey string) *Lease {
	if token == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[token]
	if !ok {
		return nil
	}
	if lease.FileId != fileId || lease.ClientKey != clientKey {
		return nil
	}
	if !m.now().Before(lease.ExpiresAt) {
		return nil
	}
	lease.ExpiresAt = m.now().Add(m.ttl)
	return lease
}

// RecordInterval records that the given byte interval was served under the
// lease and updates the settlement state. It returns true when the whole
// file is now covered. Unknown tokens are ignored.
func (m *Manager) RecordInterval(token string, interval Interval) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[token]
	if !ok {
		return false
	}
	lease.Covered = AddInterval(lease.Covered, clampInterval(interval, lease.SizeBytes))
	if lease.State == StateActive && CoversFullFile(lease.Covered, lease.SizeBytes) {
		lease.State = StateCompleted
	}
	return lease.State == StateCompleted
}

// RecordRequest parses the Range header of r and records the interval(s)
// served by http.ServeContent under the lease. For a plain GET without a
// Range header the whole file is recorded. It returns true if the lease is
// now settled as fully delivered.
func (m *Manager) RecordRequest(token string, r *http.Request, sizeBytes int64) bool {
	intervals := ParseServedIntervals(r, sizeBytes)
	if len(intervals) == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[token]
	if !ok {
		return false
	}
	for _, interval := range intervals {
		lease.Covered = AddInterval(lease.Covered, clampInterval(interval, lease.SizeBytes))
	}
	if lease.State == StateActive && CoversFullFile(lease.Covered, lease.SizeBytes) {
		lease.State = StateCompleted
	}
	return lease.State == StateCompleted
}

// ReapExpired reconciles all leases whose idle TTL has elapsed. Completed
// leases are dropped without refund; incomplete active leases are released
// and their quota is refunded exactly once. The number of released leases is
// returned.
func (m *Manager) ReapExpired() int {
	m.mu.Lock()
	now := m.now()
	var released []*Lease
	for token, lease := range m.leases {
		if now.Before(lease.ExpiresAt) {
			continue
		}
		if lease.State == StateCompleted || CoversFullFile(lease.Covered, lease.SizeBytes) {
			lease.State = StateCompleted
			delete(m.leases, token)
			continue
		}
		lease.State = StateReleased
		released = append(released, lease)
		delete(m.leases, token)
	}
	m.mu.Unlock()

	for _, lease := range released {
		if m.quota != nil {
			m.quota.RefundDownload(lease.FileId)
		}
	}
	return len(released)
}

// Snapshot returns the leases currently known for the given file. The
// returned slice and lease pointers must not be mutated by callers; it is
// intended for tests and diagnostics.
func (m *Manager) Snapshot(fileId string) []*Lease {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]*Lease, 0)
	for _, lease := range m.leases {
		if lease.FileId == fileId {
			result = append(result, lease)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result
}

// ActiveCount returns the number of leases currently held for a file.
func (m *Manager) ActiveCount(fileId string) int {
	return len(m.Snapshot(fileId))
}

// StartJanitor starts a background goroutine that reconciles expired leases
// at the given interval. It is safe to call multiple times; only the first
// call starts the goroutine.
func (m *Manager) StartJanitor(interval time.Duration) {
	m.janitorOnce.Do(func() {
		if interval <= 0 {
			interval = janitorInterval
		}
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-m.stopCh:
					return
				case <-ticker.C:
					m.ReapExpired()
				}
			}
		}()
	})
}

// Stop stops the janitor goroutine (if one was started). It is idempotent.
func (m *Manager) Stop() {
	select {
	case <-m.stopCh:
	default:
		close(m.stopCh)
	}
}

// Default returns the process-wide lease manager used by the download
// handlers. Its TTL is configured via GOKAPI_DOWNLOAD_LEASE_TTL_SECONDS.
func Default() *Manager {
	defaultMu.RLock()
	manager := defaultManager
	defaultMu.RUnlock()
	if manager != nil {
		return manager
	}
	defaultOnce.Do(func() {
		ttl := DefaultTTL
		if seconds := environment.New().DownloadLeaseTTLSeconds; seconds > 0 {
			ttl = time.Duration(seconds) * time.Second
		}
		created := NewManager(dbQuotaStore{}, ttl)
		created.StartJanitor(janitorInterval)
		defaultMu.Lock()
		defaultManager = created
		defaultMu.Unlock()
	})
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultManager
}

// SetDefaultManager replaces the process-wide lease manager. It is intended
// for tests that simulate a process restart by installing a fresh, empty
// manager over the same durable database.
func SetDefaultManager(manager *Manager) {
	defaultMu.Lock()
	defaultManager = manager
	defaultMu.Unlock()
}

var (
	defaultOnce    sync.Once
	defaultMu      sync.RWMutex
	defaultManager *Manager
)

// ReapExpired reconciles expired leases of the default manager. It is called
// by the periodic cleanup routine.
func ReapExpired() int {
	return Default().ReapExpired()
}

// CookieName returns the name of the per-file lease cookie.
func CookieName(fileId string) string {
	return CookiePrefix + fileId
}

// TokenFromRequest extracts the lease token from the request, checking the
// explicit header first, then the query parameter and finally the per-file
// cookie.
func TokenFromRequest(r *http.Request, fileId string) string {
	if token := strings.TrimSpace(r.Header.Get(HeaderToken)); token != "" {
		return token
	}
	if token := strings.TrimSpace(r.URL.Query().Get(QueryToken)); token != "" {
		return token
	}
	if cookie, err := r.Cookie(CookieName(fileId)); err == nil {
		if token := strings.TrimSpace(cookie.Value); token != "" {
			return token
		}
	}
	return ""
}

// ClientKey derives the binding key for a client from its network address
// and User-Agent. The token itself is the secret capability; this binding
// prevents a token handed to (or stolen by) a different client from being
// reused.
func ClientKey(ip, userAgent string) string {
	h := sha256.Sum256([]byte(ip + "\x00" + userAgent))
	return hex.EncodeToString(h[:])
}

// WriteToken communicates the lease token to the client via the response
// header and the per-file cookie. It must be called before the response
// status line is written.
func WriteToken(w http.ResponseWriter, fileId, token string, ttl time.Duration, secure bool) {
	w.Header().Set(HeaderToken, token)
	cookie := &http.Cookie{
		Name:     CookieName(fileId),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ttl.Seconds()),
		Expires:  time.Now().Add(ttl),
		Secure:   secure,
	}
	http.SetCookie(w, cookie)
}

// AddInterval inserts an interval into a sorted, merged interval list.
func AddInterval(covered []Interval, add Interval) []Interval {
	if add.End < add.Start {
		return covered
	}
	covered = append(covered, add)
	sort.Slice(covered, func(i, j int) bool {
		if covered[i].Start != covered[j].Start {
			return covered[i].Start < covered[j].Start
		}
		return covered[i].End < covered[j].End
	})
	merged := covered[:0]
	for _, interval := range covered {
		if len(merged) == 0 || interval.Start > merged[len(merged)-1].End+1 {
			merged = append(merged, interval)
			continue
		}
		if interval.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = interval.End
		}
	}
	return merged
}

// CoversFullFile reports whether the merged intervals cover every byte of a
// file with the given size. An empty file is considered fully covered.
func CoversFullFile(covered []Interval, sizeBytes int64) bool {
	if sizeBytes <= 0 {
		return true
	}
	if len(covered) == 0 {
		return false
	}
	first := covered[0]
	last := covered[len(covered)-1]
	return first.Start <= 0 && last.End >= sizeBytes-1
}

func clampInterval(interval Interval, sizeBytes int64) Interval {
	if sizeBytes <= 0 {
		return Interval{Start: 0, End: -1}
	}
	if interval.Start < 0 {
		interval.Start = 0
	}
	if interval.End >= sizeBytes {
		interval.End = sizeBytes - 1
	}
	if interval.Start > sizeBytes-1 {
		interval.Start = sizeBytes - 1
	}
	return interval
}

// ParseServedIntervals parses the Range header the same way net/http's
// ServeContent does for the intervals it will actually send. A request
// without a Range header yields the whole file. An unsatisfiable or
// malformed range yields no intervals (the caller answers 416).
func ParseServedIntervals(r *http.Request, sizeBytes int64) []Interval {
	if sizeBytes <= 0 {
		return []Interval{{Start: 0, End: -1}}
	}
	rangeHeader := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHeader == "" {
		return []Interval{{Start: 0, End: sizeBytes - 1}}
	}
	if !strings.HasPrefix(strings.ToLower(rangeHeader), "bytes=") {
		return nil
	}
	specs := strings.Split(strings.TrimSpace(rangeHeader[len("bytes="):]), ",")
	result := make([]Interval, 0, len(specs))
	for _, spec := range specs {
		spec = strings.TrimSpace(spec)
		interval, ok := parseSingleRange(spec, sizeBytes)
		if !ok {
			return nil
		}
		result = append(result, interval)
	}
	if len(result) == 0 {
		return nil
	}
	// ServeContent ignores the range request entirely if the sum of the
	// requested lengths exceeds the file size.
	total := int64(0)
	for _, interval := range result {
		total += interval.End - interval.Start + 1
	}
	if total > sizeBytes {
		return []Interval{{Start: 0, End: sizeBytes - 1}}
	}
	return result
}

// parseSingleRange parses one "start-end", "start-" or "-suffix" range.
func parseSingleRange(spec string, size int64) (Interval, bool) {
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return Interval{}, false
	}
	startStr := strings.TrimSpace(parts[0])
	endStr := strings.TrimSpace(parts[1])

	if startStr == "" {
		// suffix range: bytes=-N
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return Interval{}, false
		}
		if suffix > size {
			suffix = size
		}
		return Interval{Start: size - suffix, End: size - 1}, true
	}

	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 || start >= size {
		return Interval{}, false
	}
	if endStr == "" {
		return Interval{Start: start, End: size - 1}, true
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return Interval{}, false
	}
	if end >= size {
		end = size - 1
	}
	return Interval{Start: start, End: end}, true
}
