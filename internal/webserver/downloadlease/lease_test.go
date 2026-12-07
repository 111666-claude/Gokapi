package downloadlease

import (
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/test"
)

// fakeQuota is an in-memory QuotaStore used to exercise accounting rules
// without a database.
type fakeQuota struct {
	mu        sync.Mutex
	remaining map[string]int
	consumes  map[string]int
	refunds   map[string]int
}

func newFakeQuota(initial map[string]int) *fakeQuota {
	q := &fakeQuota{
		remaining: make(map[string]int),
		consumes:  make(map[string]int),
		refunds:   make(map[string]int),
	}
	for id, n := range initial {
		q.remaining[id] = n
	}
	return q
}

func (q *fakeQuota) TryConsumeDownload(fileId string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.remaining[fileId] <= 0 {
		return false
	}
	q.remaining[fileId]--
	q.consumes[fileId]++
	return true
}

func (q *fakeQuota) RefundDownload(fileId string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.remaining[fileId]++
	q.refunds[fileId]++
}

func (q *fakeQuota) snapshot(fileId string) (remaining, consumes, refunds int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.remaining[fileId], q.consumes[fileId], q.refunds[fileId]
}

// newTestManager creates a manager with a controllable clock.
func newTestManager(q QuotaStore, ttl time.Duration) (*Manager, *time.Time) {
	now := time.Unix(1700000000, 0)
	m := NewManager(q, ttl)
	m.SetClock(func() time.Time { return now })
	return m, &now
}

// simulateAuthorization mirrors storage.authorizeDownloadLease for the first
// request: atomically consume quota, then create the lease.
func simulateAuthorization(m *Manager, q *fakeQuota, fileId, clientKey string, size int64) *Lease {
	if !q.TryConsumeDownload(fileId) {
		return nil
	}
	return m.Acquire(fileId, clientKey, size)
}

func TestLeaseTwoRangesSettleOnce(t *testing.T) {
	q := newFakeQuota(map[string]int{"f1": 1})
	m, now := newTestManager(q, time.Minute)
	const size int64 = 100000
	const clientA = "key-a"

	lease := simulateAuthorization(m, q, "f1", clientA, size)
	test.IsNotNil(t, lease)
	rem, consumes, refunds := q.snapshot("f1")
	test.IsEqualInt(t, rem, 0)
	test.IsEqualInt(t, consumes, 1)
	test.IsEqualInt(t, refunds, 0)

	// First segment: bytes 0..49999.
	completed := m.RecordInterval(lease.Token, Interval{Start: 0, End: 49999})
	test.IsEqualBool(t, completed, false)
	test.IsEqualInt(t, m.ActiveCount("f1"), 1)

	// Same lease resumes with the second segment: bytes 50000..99999.
	validated := m.Validate(lease.Token, "f1", clientA)
	test.IsNotNil(t, validated)
	completed = m.RecordInterval(lease.Token, Interval{Start: 50000, End: 99999})
	test.IsEqualBool(t, completed, true)
	test.IsEqual(t, lease.State, StateCompleted)

	// Duplicate/retry of an already-covered segment must not change state.
	completed = m.RecordInterval(lease.Token, Interval{Start: 0, End: 49999})
	test.IsEqualBool(t, completed, true)

	// The lease stays usable until its TTL so a late retry still works.
	*now = now.Add(30 * time.Second)
	test.IsNotNil(t, m.Validate(lease.Token, "f1", clientA))

	// After expiry a completed lease is dropped but never refunded.
	*now = now.Add(2 * time.Minute)
	released := m.ReapExpired()
	test.IsEqualInt(t, released, 0)
	_, _, refunds = q.snapshot("f1")
	test.IsEqualInt(t, refunds, 0)
	test.IsEqualInt(t, m.ActiveCount("f1"), 0)

	// Quota accounting: exactly one occupation for the whole two-range download.
	rem, consumes, _ = q.snapshot("f1")
	test.IsEqualInt(t, consumes, 1)
	test.IsEqualInt(t, rem, 0)
}

func TestLeaseExpiredIncompleteRefundsOnce(t *testing.T) {
	q := newFakeQuota(map[string]int{"f2": 1})
	m, now := newTestManager(q, 10*time.Second)

	lease := simulateAuthorization(m, q, "f2", "key-a", 1000)
	test.IsNotNil(t, lease)
	m.RecordInterval(lease.Token, Interval{Start: 0, End: 99})

	// Within TTL the lease is valid.
	*now = now.Add(5 * time.Second)
	test.IsNotNil(t, m.Validate(lease.Token, "f2", "key-a"))

	// After TTL the incomplete lease is released and the quota refunded.
	*now = now.Add(20 * time.Second)
	released := m.ReapExpired()
	test.IsEqualInt(t, released, 1)
	rem, consumes, refunds := q.snapshot("f2")
	test.IsEqualInt(t, rem, 1)
	test.IsEqualInt(t, consumes, 1) // DownloadCount-equivalent occupation count unchanged
	test.IsEqualInt(t, refunds, 1)

	// Reaping again must not refund a second time.
	released = m.ReapExpired()
	test.IsEqualInt(t, released, 0)
	_, _, refunds = q.snapshot("f2")
	test.IsEqualInt(t, refunds, 1)

	// The stale token is now unknown; a retry must authorize a new lease,
	// which consumes the refunded quota again (no over-issuance).
	test.IsEqualBool(t, m.Validate(lease.Token, "f2", "key-a") == nil, true)
	lease2 := simulateAuthorization(m, q, "f2", "key-a", 1000)
	test.IsNotNil(t, lease2)
	rem, consumes, refunds = q.snapshot("f2")
	test.IsEqualInt(t, rem, 0)
	test.IsEqualInt(t, consumes, 2)
	test.IsEqualInt(t, refunds, 1)
}

func TestLeaseClientBindingCannotBeBorrowed(t *testing.T) {
	q := newFakeQuota(map[string]int{"f3": 2})
	m, _ := newTestManager(q, time.Minute)

	owner := simulateAuthorization(m, q, "f3", ClientKey("10.0.0.1", "ClientA"), 100)
	strangerKey := ClientKey("10.0.0.2", "ClientB")

	// The owner can use the token.
	test.IsNotNil(t, m.Validate(owner.Token, "f3", ClientKey("10.0.0.1", "ClientA")))

	// A different IP/UA combination cannot use the token.
	test.IsEqualBool(t, m.Validate(owner.Token, "f3", strangerKey) == nil, true)
	// The token is also bound to the file id.
	test.IsEqualBool(t, m.Validate(owner.Token, "other-file", ClientKey("10.0.0.1", "ClientA")) == nil, true)
	// Empty token never validates.
	test.IsEqualBool(t, m.Validate("", "f3", ClientKey("10.0.0.1", "ClientA")) == nil, true)

	// A stranger presenting the stolen token falls through to a fresh
	// authorization and receives a distinct lease.
	strangerLease := simulateAuthorization(m, q, "f3", strangerKey, 100)
	test.IsNotNil(t, strangerLease)
	test.IsNotEqualString(t, strangerLease.Token, owner.Token)
	test.IsNotNil(t, m.Validate(strangerLease.Token, "f3", strangerKey))

	rem, consumes, _ := q.snapshot("f3")
	test.IsEqualInt(t, rem, 0)
	test.IsEqualInt(t, consumes, 2)
}

func TestLeaseRestartStartsWithEmptyTableButDurableQuota(t *testing.T) {
	q := newFakeQuota(map[string]int{"f4": 1})
	m1, _ := newTestManager(q, time.Minute)
	old := simulateAuthorization(m1, q, "f4", "key-a", 100)
	test.IsNotNil(t, old)

	// Simulate a process restart: a brand-new manager with an empty in-memory
	// lease table over the same durable quota store.
	m2 := NewManager(q, time.Minute)
	test.IsEqualBool(t, m2.Validate(old.Token, "f4", "key-a") == nil, true)
	test.IsEqualInt(t, m2.ActiveCount("f4"), 0)

	// A new client must re-authorize through the durable quota store; the last
	// quota was already occupied, so the conditional consume fails and no new
	// lease is granted. Restart therefore cannot over-issue.
	test.IsEqualBool(t, q.TryConsumeDownload("f4"), false)
	test.IsEqualInt(t, m2.ActiveCount("f4"), 0)
	rem, consumes, _ := q.snapshot("f4")
	test.IsEqualInt(t, rem, 0)
	test.IsEqualInt(t, consumes, 1)
}

func TestParseServedIntervals(t *testing.T) {
	cases := []struct {
		name       string
		rangeHdr   string
		size       int64
		want       []Interval
		wantRecord bool
	}{
		{name: "no range is full file", rangeHdr: "", size: 100, want: []Interval{{0, 99}}, wantRecord: true},
		{name: "first half", rangeHdr: "bytes=0-49", size: 100, want: []Interval{{0, 49}}, wantRecord: true},
		{name: "open ended", rangeHdr: "bytes=50-", size: 100, want: []Interval{{50, 99}}, wantRecord: true},
		{name: "suffix", rangeHdr: "bytes=-20", size: 100, want: []Interval{{80, 99}}, wantRecord: true},
		{name: "end clamped", rangeHdr: "bytes=90-500", size: 100, want: []Interval{{90, 99}}, wantRecord: true},
		{name: "unsatisfiable start", rangeHdr: "bytes=100-200", size: 100, want: nil, wantRecord: false},
		{name: "garbage", rangeHdr: "nonsense", size: 100, want: nil, wantRecord: false},
		{name: "multi range", rangeHdr: "bytes=0-9,20-29", size: 100, want: []Interval{{0, 9}, {20, 29}}, wantRecord: true},
		{name: "empty file ignores range", rangeHdr: "bytes=0-10", size: 0, want: []Interval{{0, -1}}, wantRecord: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/downloadFile?id=f", nil)
			if tc.rangeHdr != "" {
				req.Header.Set("Range", tc.rangeHdr)
			}
			got := ParseServedIntervals(req, tc.size)
			if tc.wantRecord {
				test.IsEqualInt(t, len(got), len(tc.want))
				for i := range tc.want {
					test.IsEqualInt64(t, got[i].Start, tc.want[i].Start)
					test.IsEqualInt64(t, got[i].End, tc.want[i].End)
				}
			} else {
				test.IsEqualInt(t, len(got), 0)
			}
		})
	}
}

func TestAddIntervalMerges(t *testing.T) {
	covered := AddInterval(nil, Interval{Start: 50, End: 99})
	covered = AddInterval(covered, Interval{Start: 0, End: 49})
	test.IsEqualInt(t, len(covered), 1)
	test.IsEqualInt64(t, covered[0].Start, 0)
	test.IsEqualInt64(t, covered[0].End, 99)
	test.IsEqualBool(t, CoversFullFile(covered, 100), true)

	covered = AddInterval(nil, Interval{Start: 0, End: 10})
	test.IsEqualBool(t, CoversFullFile(covered, 100), false)
}

func TestTokenAndCookieTransport(t *testing.T) {
	req := httptest.NewRequest("GET", "/downloadFile?id=file123", nil)
	req.Header.Set(HeaderToken, "headertoken")
	test.IsEqualString(t, TokenFromRequest(req, "file123"), "headertoken")

	req = httptest.NewRequest("GET", "/downloadFile?id=file123&lease=querytoken", nil)
	test.IsEqualString(t, TokenFromRequest(req, "file123"), "querytoken")

	rec := httptest.NewRecorder()
	WriteToken(rec, "file123", "cookietoken", time.Minute, false)
	test.IsEqualString(t, rec.Result().Header.Get(HeaderToken), "cookietoken")
	cookies := rec.Result().Cookies()
	test.IsEqualInt(t, len(cookies), 1)
	test.IsEqualString(t, cookies[0].Name, CookieName("file123"))
	test.IsEqualString(t, cookies[0].Value, "cookietoken")
	test.IsEqualBool(t, cookies[0].HttpOnly, true)

	req = httptest.NewRequest("GET", "/downloadFile?id=file123", nil)
	req.AddCookie(cookies[0])
	test.IsEqualString(t, TokenFromRequest(req, "file123"), "cookietoken")

	// A cookie for a different file must not be used.
	req = httptest.NewRequest("GET", "/downloadFile?id=other", nil)
	req.AddCookie(cookies[0])
	test.IsEqualString(t, TokenFromRequest(req, "other"), "")
}

func TestConcurrentAcquisitionsBoundByQuota(t *testing.T) {
	const quota = 5
	q := newFakeQuota(map[string]int{"f": quota})
	m, _ := newTestManager(q, time.Minute)

	const workers = 50
	var wg sync.WaitGroup
	var mu sync.Mutex
	var acquired int
	tokens := make(map[string]bool)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if q.TryConsumeDownload("f") {
				l := m.Acquire("f", "client", 100)
				mu.Lock()
				acquired++
				tokens[l.Token] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	test.IsEqualInt(t, acquired, quota)
	test.IsEqualInt(t, len(tokens), quota)
	rem, consumes, _ := q.snapshot("f")
	test.IsEqualInt(t, rem, 0)
	test.IsEqualInt(t, consumes, quota)
}
