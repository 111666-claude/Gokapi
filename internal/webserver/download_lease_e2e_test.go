//go:build !integration && test

package webserver

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/webserver/downloadlease"
)

// This file contains end-to-end verification of the short-lived download
// lease against the real HTTP mux started by TestMain on 127.0.0.1:53843
// with the real SQLite database and local file storage. It exercises the exact
// scenarios requested for the feature:
//   - two Range segments of one lease reassemble the original bytes and
//     consume exactly one quota / one download count,
//   - a broken connection followed by a retry works through the cookie channel,
//   - a lease token cannot be borrowed by a different client,
//   - concurrent unfamiliar clients are bounded by the remaining quota,
//   - a fresh lease manager over the durable database (process restart
//     simulation) cannot over-issue,
//   - a plain full download keeps the legacy contract.

const leaseE2EBaseURL = "http://127.0.0.1:53843"

var leaseE2EServerReady bool

func waitForLeaseE2EServer(t *testing.T) {
	t.Helper()
	if leaseE2EServerReady {
		return
	}
	deadline := time.Now().Add(20 * time.Second)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		resp, err := client.Get(leaseE2EBaseURL + "/index")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusTemporaryRedirect {
				leaseE2EServerReady = true
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("test webserver on 127.0.0.1:53843 did not become ready")
}

// leaseTestContent returns deterministic pseudo-random content of the given
// size so that segment byte comparisons are meaningful.
func leaseTestContent(size int) []byte {
	content := make([]byte, size)
	for i := range content {
		content[i] = byte((i*31 + 7) % 251)
	}
	return content
}

// createLeaseE2EFile persists a limited file metadata row and its content in
// the test data directory. The returned cleanup removes both.
func createLeaseE2EFile(t *testing.T, name string, remaining int, content []byte) models.File {
	t.Helper()
	suffix := helper.GenerateRandomString(8)
	id := "leasee2e-" + name + "-" + suffix
	sha := "leasee2esha-" + name + "-" + suffix
	dataPath := filepath.Join("test", "data", sha)
	if err := os.MkdirAll(filepath.Dir(dataPath), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dataPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	file := models.File{
		Id:                 id,
		Name:               name + ".bin",
		SHA1:               sha,
		Size:               helper.ByteCountSI(int64(len(content))),
		SizeBytes:          int64(len(content)),
		ContentType:        "application/octet-stream",
		ExpireAt:           time.Now().Add(time.Hour).Unix(),
		UploadDate:         time.Now().Unix(),
		DownloadsRemaining: remaining,
		DownloadCount:      0,
		UserId:             0,
		UnlimitedDownloads: false,
		UnlimitedTime:      true,
	}
	database.SaveMetaData(file)
	t.Cleanup(func() {
		database.DeleteMetaData(id)
		_ = os.Remove(dataPath)
	})
	return file
}

func leaseNoRedirectClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func leaseDo(t *testing.T, client *http.Client, method, target string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request %s %s failed: %v", method, target, err)
	}
	return resp
}

func leaseReadBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func leaseDBRemainingAndCount(t *testing.T, id string) (int, int) {
	t.Helper()
	file, ok := database.GetMetaDataById(id)
	if !ok {
		t.Fatalf("file %s not found in database", id)
	}
	return file.DownloadsRemaining, file.DownloadCount
}

// TestDownloadLeaseTwoRangeSegments verifies that two Range requests carrying
// the same lease token deliver the exact file bytes while quota and count are
// decremented exactly once.
func TestDownloadLeaseTwoRangeSegments(t *testing.T) {
	waitForLeaseE2EServer(t)
	content := leaseTestContent(100000)
	file := createLeaseE2EFile(t, "tworange", 3, content)
	client := leaseNoRedirectClient()
	const ua = "lease-e2e-two-range-client"
	url := leaseE2EBaseURL + "/downloadFile?id=" + file.Id

	// First segment: the first authorized request creates the lease and
	// atomically occupies one quota.
	resp1 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":      "bytes=0-49999",
		"User-Agent": ua,
	})
	if resp1.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(resp1.Body)
		t.Fatalf("first range: expected 206, got %d, body: %s", resp1.StatusCode, string(body))
	}
	if got := resp1.Header.Get("Content-Range"); got != "bytes 0-49999/100000" {
		t.Fatalf("unexpected Content-Range: %q", got)
	}
	seg1 := leaseReadBody(t, resp1)
	_ = resp1.Body.Close()
	if len(seg1) != 50000 || !bytes.Equal(seg1, content[:50000]) {
		t.Fatal("first segment bytes do not match content[0:50000]")
	}
	token := resp1.Header.Get(downloadlease.HeaderToken)
	if token == "" {
		t.Fatal("first response did not return the lease token header")
	}
	var cookieFound bool
	for _, c := range resp1.Cookies() {
		if c.Name == downloadlease.CookieName(file.Id) && c.Value == token {
			cookieFound = true
		}
	}
	if !cookieFound {
		t.Fatal("first response did not set the per-file lease cookie")
	}

	// Second segment reuses the lease token: no additional quota consumption.
	resp2 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":                   "bytes=50000-99999",
		"User-Agent":              ua,
		downloadlease.HeaderToken: token,
	})
	if resp2.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("second range: expected 206, got %d, body: %s", resp2.StatusCode, string(body))
	}
	if got := resp2.Header.Get("Content-Range"); got != "bytes 50000-99999/100000" {
		t.Fatalf("unexpected Content-Range: %q", got)
	}
	seg2 := leaseReadBody(t, resp2)
	_ = resp2.Body.Close()
	if len(seg2) != 50000 || !bytes.Equal(seg2, content[50000:]) {
		t.Fatal("second segment bytes do not match content[50000:100000]")
	}

	if assembled := append(append([]byte{}, seg1...), seg2...); !bytes.Equal(assembled, content) {
		t.Fatal("reassembled two segments do not equal the original file")
	}

	// A late retry of the first segment under the same lease must still work
	// and must not change the counters.
	resp3 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":                   "bytes=0-49999",
		"User-Agent":              ua,
		downloadlease.HeaderToken: token,
	})
	if resp3.StatusCode != http.StatusPartialContent {
		t.Fatalf("retry range: expected 206, got %d", resp3.StatusCode)
	}
	seg3 := leaseReadBody(t, resp3)
	_ = resp3.Body.Close()
	if !bytes.Equal(seg3, content[:50000]) {
		t.Fatal("retry segment bytes do not match")
	}

	remaining, count := leaseDBRemainingAndCount(t, file.Id)
	if remaining != 2 { // 3 initial minus exactly one lease occupation
		t.Errorf("DownloadsRemaining = %d, want 2 (one quota for the whole lease)", remaining)
	}
	if count != 1 {
		t.Errorf("DownloadCount = %d, want 1", count)
	}

	leases := downloadlease.Default().Snapshot(file.Id)
	if len(leases) != 1 {
		t.Fatalf("expected exactly 1 lease, got %d", len(leases))
	}
	if leases[0].Token != token {
		t.Error("stored lease token does not match the issued token")
	}
	if leases[0].State != downloadlease.StateCompleted {
		t.Errorf("lease state = %v, want StateCompleted after both segments", leases[0].State)
	}
}

// TestDownloadLeaseSingleQuotaTwoRanges is the exact bug scenario from the
// task: a file with exactly one allowed download. The first Range occupies
// the only quota (persisted remaining becomes 0), yet the second Range of
// the same lease must still be served. A naive GetFile expiry check would
// reject the continuation with a redirect.
func TestDownloadLeaseSingleQuotaTwoRanges(t *testing.T) {
	waitForLeaseE2EServer(t)
	content := leaseTestContent(8000)
	file := createLeaseE2EFile(t, "singlequota", 1, content)
	client := leaseNoRedirectClient()
	const ua = "lease-e2e-single-quota-client"
	url := leaseE2EBaseURL + "/downloadFile?id=" + file.Id

	resp1 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":      "bytes=0-3999",
		"User-Agent": ua,
	})
	if resp1.StatusCode != http.StatusPartialContent {
		t.Fatalf("seg1 status = %d, want 206", resp1.StatusCode)
	}
	seg1 := leaseReadBody(t, resp1)
	_ = resp1.Body.Close()
	if !bytes.Equal(seg1, content[:4000]) {
		t.Fatal("single-quota seg1 bytes mismatch")
	}
	token := resp1.Header.Get(downloadlease.HeaderToken)
	if token == "" {
		t.Fatal("missing lease token")
	}
	remaining, count := leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 || count != 1 {
		t.Fatalf("after seg1: remaining=%d count=%d, want 0/1", remaining, count)
	}

	// The continuation must pass the handler-level GetFile expiry gate and
	// the ServeFile lease authorization despite remaining == 0.
	resp2 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":                   "bytes=4000-7999",
		"User-Agent":              ua,
		downloadlease.HeaderToken: token,
	})
	if resp2.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("seg2 of exhausted single-quota lease: status=%d body=%s", resp2.StatusCode, string(body))
	}
	seg2 := leaseReadBody(t, resp2)
	_ = resp2.Body.Close()
	if !bytes.Equal(seg2, content[4000:]) {
		t.Fatal("single-quota seg2 bytes mismatch")
	}
	if assembled := append(append([]byte{}, seg1...), seg2...); !bytes.Equal(assembled, content) {
		t.Fatal("single-quota reassembly mismatch")
	}

	// A retry of the first segment after both segments completed still works.
	resp3 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":                   "bytes=0-3999",
		"User-Agent":              ua,
		downloadlease.HeaderToken: token,
	})
	if resp3.StatusCode != http.StatusPartialContent {
		t.Fatalf("late retry status = %d, want 206", resp3.StatusCode)
	}
	_ = resp3.Body.Close()

	remaining, count = leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 || count != 1 {
		t.Errorf("counters after full lease: remaining=%d count=%d, want 0/1", remaining, count)
	}
	leases := downloadlease.Default().Snapshot(file.Id)
	if len(leases) != 1 || leases[0].State != downloadlease.StateCompleted {
		t.Fatalf("expected one completed lease, got %+v", leases)
	}

	// A brand-new client without the lease token must now be rejected: the
	// single quota is settled.
	respNew := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"User-Agent": "lease-e2e-single-quota-stranger",
	})
	if respNew.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("new client after quota consumed: status=%d, want 307", respNew.StatusCode)
	}
	_ = respNew.Body.Close()
	remaining, count = leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 || count != 1 {
		t.Errorf("counters changed after stranger rejection: remaining=%d count=%d", remaining, count)
	}
}

// TestDownloadLeaseBrokenLineRetryCookie simulates a connection that breaks
// after the first segment and a retry that carries the lease cookie (the
// browser/native download path) instead of an explicit token header.
func TestDownloadLeaseBrokenLineRetryCookie(t *testing.T) {
	waitForLeaseE2EServer(t)
	content := leaseTestContent(60000)
	file := createLeaseE2EFile(t, "retrycookie", 2, content)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	const ua = "lease-e2e-cookie-client"
	url := leaseE2EBaseURL + "/downloadFile?id=" + file.Id
	jarURL, _ := neturl.Parse(leaseE2EBaseURL + "/")

	// First segment through the cookie channel.
	resp1 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":      "bytes=0-29999",
		"User-Agent": ua,
	})
	if resp1.StatusCode != http.StatusPartialContent {
		t.Fatalf("first segment status = %d, want 206", resp1.StatusCode)
	}
	seg1 := leaseReadBody(t, resp1)
	_ = resp1.Body.Close()
	if !bytes.Equal(seg1, content[:30000]) {
		t.Fatal("first cookie segment mismatch")
	}

	cookies := jar.Cookies(jarURL)
	var leaseCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == downloadlease.CookieName(file.Id) {
			leaseCookie = c
		}
	}
	if leaseCookie == nil || leaseCookie.Value == "" {
		t.Fatal("lease cookie was not stored in the jar")
	}

	// Simulate a broken connection: start a small range and abort after a
	// partial read.
	ctx, cancel := context.WithCancel(context.Background())
	brokenReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	brokenReq.Header.Set("Range", "bytes=0-999")
	brokenReq.Header.Set("User-Agent", ua)
	brokenResp, err := client.Do(brokenReq)
	if err == nil {
		buf := make([]byte, 100)
		_, _ = brokenResp.Body.Read(buf)
		_ = brokenResp.Body.Close()
	}
	cancel()

	// Disconnect retry of the first segment: only the cookie is presented.
	respRetry := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":      "bytes=0-29999",
		"User-Agent": ua,
	})
	if respRetry.StatusCode != http.StatusPartialContent {
		t.Fatalf("retry segment status = %d, want 206", respRetry.StatusCode)
	}
	retrySeg := leaseReadBody(t, respRetry)
	_ = respRetry.Body.Close()
	if !bytes.Equal(retrySeg, content[:30000]) {
		t.Fatal("retried first segment mismatch")
	}

	// Second segment completes the file.
	resp2 := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":      "bytes=30000-59999",
		"User-Agent": ua,
	})
	if resp2.StatusCode != http.StatusPartialContent {
		t.Fatalf("second segment status = %d, want 206", resp2.StatusCode)
	}
	seg2 := leaseReadBody(t, resp2)
	_ = resp2.Body.Close()
	if !bytes.Equal(seg2, content[30000:]) {
		t.Fatal("second cookie segment mismatch")
	}

	if assembled := append(append([]byte{}, retrySeg...), seg2...); !bytes.Equal(assembled, content) {
		t.Fatal("cookie-retry reassembly mismatch")
	}

	remaining, count := leaseDBRemainingAndCount(t, file.Id)
	if remaining != 1 {
		t.Errorf("DownloadsRemaining = %d, want 1", remaining)
	}
	if count != 1 {
		t.Errorf("DownloadCount = %d, want 1", count)
	}
	leases := downloadlease.Default().Snapshot(file.Id)
	if len(leases) != 1 || leases[0].State != downloadlease.StateCompleted {
		t.Fatalf("expected one completed lease, got %+v", leases)
	}
}

// TestDownloadLeaseStrangerCannotBorrow verifies client binding: a token
// issued to one client (IP+User-Agent key) must not authorize another
// client's range requests. With no quota left the stranger is rejected with
// the same expired-file redirect as any unauthorized request; with quota
// left the stranger receives a brand-new lease instead of borrowing.
func TestDownloadLeaseStrangerCannotBorrow(t *testing.T) {
	waitForLeaseE2EServer(t)

	// File with a single quota: the owner consumes it.
	content := leaseTestContent(4000)
	file := createLeaseE2EFile(t, "stranger-exhausted", 1, content)
	client := leaseNoRedirectClient()
	url := leaseE2EBaseURL + "/downloadFile?id=" + file.Id

	ownerResp := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":      "bytes=0-1999",
		"User-Agent": "lease-stranger-owner",
	})
	if ownerResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("owner status = %d", ownerResp.StatusCode)
	}
	_ = ownerResp.Body.Close()
	ownerToken := ownerResp.Header.Get(downloadlease.HeaderToken)
	if ownerToken == "" {
		t.Fatal("owner did not get a lease token")
	}

	// A different client presents the stolen token for the remaining range.
	strangerResp := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":                   "bytes=2000-3999",
		"User-Agent":              "lease-stranger-intruder",
		downloadlease.HeaderToken: ownerToken,
	})
	body := leaseReadBody(t, strangerResp)
	_ = strangerResp.Body.Close()
	if strangerResp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("stranger with stolen token: expected 307, got %d (body %d bytes)", strangerResp.StatusCode, len(body))
	}
	if loc := strangerResp.Header.Get("Location"); !strings.Contains(loc, "error") {
		t.Fatalf("expected redirect to error page, got Location %q", loc)
	}
	if bytes.Contains(body, content[2000:3999]) {
		t.Fatal("stranger received owner's file bytes")
	}
	remaining, count := leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 || count != 1 {
		t.Errorf("after stranger attempt: remaining=%d count=%d, want 0/1", remaining, count)
	}
	if leases := downloadlease.Default().Snapshot(file.Id); len(leases) != 1 {
		t.Errorf("expected only the owner lease, got %d", len(leases))
	}

	// File with quota remaining: the intruder's token is rejected as a lease
	// and the intruder is authorized as a new, distinct client.
	file2 := createLeaseE2EFile(t, "stranger-fresh", 2, content)
	url2 := leaseE2EBaseURL + "/downloadFile?id=" + file2.Id
	owner2Resp := leaseDo(t, client, http.MethodGet, url2, map[string]string{
		"Range":      "bytes=0-999",
		"User-Agent": "lease-stranger-owner-2",
	})
	if owner2Resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("owner2 status = %d", owner2Resp.StatusCode)
	}
	_ = owner2Resp.Body.Close()
	owner2Token := owner2Resp.Header.Get(downloadlease.HeaderToken)

	intruderResp := leaseDo(t, client, http.MethodGet, url2, map[string]string{
		"Range":                   "bytes=1000-1999",
		"User-Agent":              "lease-stranger-intruder-2",
		downloadlease.HeaderToken: owner2Token,
	})
	if intruderResp.StatusCode != http.StatusPartialContent {
		b, _ := io.ReadAll(intruderResp.Body)
		t.Fatalf("intruder on fresh quota: expected 206, got %d: %s", intruderResp.StatusCode, string(b))
	}
	intruderBody := leaseReadBody(t, intruderResp)
	_ = intruderResp.Body.Close()
	if !bytes.Equal(intruderBody, content[1000:2000]) {
		t.Fatal("intruder range bytes mismatch")
	}
	intruderToken := intruderResp.Header.Get(downloadlease.HeaderToken)
	if intruderToken == "" || intruderToken == owner2Token {
		t.Fatalf("intruder must receive a distinct new lease token, got %q vs owner %q", intruderToken, owner2Token)
	}
	remaining2, count2 := leaseDBRemainingAndCount(t, file2.Id)
	if remaining2 != 0 || count2 != 2 {
		t.Errorf("file2 after two distinct clients: remaining=%d count=%d, want 0/2", remaining2, count2)
	}
	if leases := downloadlease.Default().Snapshot(file2.Id); len(leases) != 2 {
		t.Errorf("expected two distinct leases, got %d", len(leases))
	}
}

// TestDownloadLeaseConcurrentStrangers fires many independent clients at a
// file with a small quota and verifies that exactly the quota number of
// clients are authorized (each with its own lease and full bytes) while all
// others are rejected, and the persisted counters never over-issue.
func TestDownloadLeaseConcurrentStrangers(t *testing.T) {
	waitForLeaseE2EServer(t)
	const quota = 8
	const workers = 24
	content := leaseTestContent(12000)
	file := createLeaseE2EFile(t, "concurrent", quota, content)
	url := leaseE2EBaseURL + "/downloadFile?id=" + file.Id

	type result struct {
		status int
		body   []byte
		token  string
		ua     string
	}
	results := make([]result, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			client := leaseNoRedirectClient()
			ua := fmt.Sprintf("lease-concurrent-client-%02d", i)
			resp := leaseDo(t, client, http.MethodGet, url, map[string]string{"User-Agent": ua})
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			results[i] = result{
				status: resp.StatusCode,
				body:   body,
				token:  resp.Header.Get(downloadlease.HeaderToken),
				ua:     ua,
			}
		}(i)
	}
	wg.Wait()

	var winners, redirects, others int
	tokens := make(map[string]bool)
	for _, r := range results {
		switch r.status {
		case http.StatusOK:
			winners++
			if !bytes.Equal(r.body, content) {
				t.Errorf("winner %s received mismatching bytes (%d)", r.ua, len(r.body))
			}
			if r.token == "" {
				t.Errorf("winner %s did not receive a lease token", r.ua)
			}
			tokens[r.token] = true
		case http.StatusTemporaryRedirect:
			redirects++
		default:
			others++
			t.Errorf("client %s got unexpected status %d", r.ua, r.status)
		}
	}

	if winners != quota {
		t.Errorf("authorized winners = %d, want %d", winners, quota)
	}
	if redirects != workers-quota {
		t.Errorf("rejected redirects = %d, want %d", redirects, workers-quota)
	}
	if others != 0 {
		t.Errorf("unexpected responses: %d", others)
	}
	if len(tokens) != quota {
		t.Errorf("distinct lease tokens = %d, want %d", len(tokens), quota)
	}
	remaining, count := leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 {
		t.Errorf("DownloadsRemaining = %d, want 0", remaining)
	}
	if count != quota {
		t.Errorf("DownloadCount = %d, want %d", count, quota)
	}
	if leases := downloadlease.Default().Snapshot(file.Id); len(leases) != quota {
		t.Errorf("active leases = %d, want %d", len(leases), quota)
	}
}

// TestPlainFullDownloadLegacyBehavior ensures a ordinary complete download
// (no Range, no lease token) keeps the historical contract: 200 with the
// exact bytes, attachment disposition and exactly one quota decrement.
func TestPlainFullDownloadLegacyBehavior(t *testing.T) {
	waitForLeaseE2EServer(t)
	content := []byte("legacy full download content - must stay byte-identical")
	file := createLeaseE2EFile(t, "legacyfull", 1, content)
	client := leaseNoRedirectClient()
	resp := leaseDo(t, client, http.MethodGet, leaseE2EBaseURL+"/downloadFile?id="+file.Id, map[string]string{
		"User-Agent": "lease-legacy-client",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plain download status = %d, want 200", resp.StatusCode)
	}
	body := leaseReadBody(t, resp)
	_ = resp.Body.Close()
	if !bytes.Equal(body, content) {
		t.Fatal("plain full download body mismatch")
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, file.Name) {
		t.Errorf("unexpected Content-Disposition: %q", cd)
	}
	if ar := resp.Header.Get("Accept-Ranges"); ar != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", ar)
	}
	remaining, count := leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 || count != 1 {
		t.Errorf("plain download counters: remaining=%d count=%d, want 0/1", remaining, count)
	}
}

// TestDownloadLeaseTimeoutRefundReleasesQuota verifies the timeout rule with
// the real SQLite quota store wired to a short-TTL manager: an incomplete
// expired lease releases its occupied quota exactly once, while the
// DownloadCount audit counter is not rolled back.
func TestDownloadLeaseTimeoutRefundReleasesQuota(t *testing.T) {
	waitForLeaseE2EServer(t)
	content := leaseTestContent(4096)
	file := createLeaseE2EFile(t, "timeoutrefund", 1, content)

	originalManager := downloadlease.Default()
	shortManager := downloadlease.NewManager(downloadlease.NewDbQuotaStore(), 50*time.Millisecond)
	downloadlease.SetDefaultManager(shortManager)
	t.Cleanup(func() { downloadlease.SetDefaultManager(originalManager) })

	store := downloadlease.NewDbQuotaStore()
	if !store.TryConsumeDownload(file.Id) {
		t.Fatal("initial quota consume failed")
	}
	lease := shortManager.Acquire(file.Id, downloadlease.ClientKey("127.0.0.1", "timeout-client"), file.SizeBytes)
	shortManager.RecordInterval(lease.Token, downloadlease.Interval{Start: 0, End: 99}) // incomplete

	if remaining, count := leaseDBRemainingAndCount(t, file.Id); remaining != 0 || count != 1 {
		t.Fatalf("after occupation: remaining=%d count=%d, want 0/1", remaining, count)
	}

	time.Sleep(150 * time.Millisecond)
	if released := shortManager.ReapExpired(); released != 1 {
		t.Fatalf("ReapExpired released %d leases, want 1", released)
	}
	if remaining, count := leaseDBRemainingAndCount(t, file.Id); remaining != 1 || count != 1 {
		t.Errorf("after timeout refund: remaining=%d count=%d, want remaining 1 / count 1 (count is audit)", remaining, count)
	}

	// Reaping again must not refund twice.
	if released := shortManager.ReapExpired(); released != 0 {
		t.Errorf("second ReapExpired released %d, want 0", released)
	}
	if remaining, _ := leaseDBRemainingAndCount(t, file.Id); remaining != 1 {
		t.Errorf("quota changed after second reap: remaining=%d, want 1 (no double refund)", remaining)
	}

	// The refunded quota allows a new logical download; the stale token is gone.
	if got := shortManager.Validate(lease.Token, file.Id, downloadlease.ClientKey("127.0.0.1", "timeout-client")); got != nil {
		t.Fatal("expired released lease token must not validate")
	}
	if !store.TryConsumeDownload(file.Id) {
		t.Fatal("refunded quota should be consumable by a new lease")
	}
	if remaining, count := leaseDBRemainingAndCount(t, file.Id); remaining != 0 || count != 2 {
		t.Errorf("new occupation after refund: remaining=%d count=%d, want 0/2", remaining, count)
	}
}

// TestDownloadLeaseRestartNoOverIssue simulates a process restart by
// constructing a fresh lease manager over the same durable database: the
// old token is unknown, the persisted quota is exhausted, and no new grant
// can be issued. An HTTP retry with the stale token is rejected as well.
func TestDownloadLeaseRestartNoOverIssue(t *testing.T) {
	waitForLeaseE2EServer(t)
	content := leaseTestContent(5000)
	file := createLeaseE2EFile(t, "restart", 1, content)
	const ua = "lease-restart-client"
	client := leaseNoRedirectClient()
	url := leaseE2EBaseURL + "/downloadFile?id=" + file.Id

	resp := leaseDo(t, client, http.MethodGet, url, map[string]string{"User-Agent": ua})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial download status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	oldToken := resp.Header.Get(downloadlease.HeaderToken)
	if oldToken == "" {
		t.Fatal("missing lease token before restart simulation")
	}

	// Simulate a process restart at the HTTP layer: install a brand-new,
	// empty lease manager over the same durable database (the real server's
	// singleton is what the handlers and the GetDownloadFile bridge use).
	originalManager := downloadlease.Default()
	restartedManager := downloadlease.NewManager(downloadlease.NewDbQuotaStore(), time.Hour)
	downloadlease.SetDefaultManager(restartedManager)
	t.Cleanup(func() { downloadlease.SetDefaultManager(originalManager) })

	clientKey := downloadlease.ClientKey("127.0.0.1", ua)
	if got := restartedManager.Validate(oldToken, file.Id, clientKey); got != nil {
		t.Fatal("lease from before restart must not be valid in the new process")
	}
	store := downloadlease.NewDbQuotaStore()
	if store.TryConsumeDownload(file.Id) {
		t.Fatal("durable quota must already be exhausted; consume after restart succeeded (over-issuance)")
	}
	remaining, count := leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 || count != 1 {
		t.Fatalf("durable counters after restart: remaining=%d count=%d, want 0/1", remaining, count)
	}

	// A real HTTP retry presenting the stale lease cannot download either:
	// the restarted manager does not know the token, the quota is exhausted
	// and the bridge rejects the request, so the handler redirects.
	retry := leaseDo(t, client, http.MethodGet, url, map[string]string{
		"Range":                   "bytes=0-999",
		"User-Agent":              ua,
		downloadlease.HeaderToken: oldToken,
	})
	_ = retry.Body.Close()
	if retry.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("post-restart retry status = %d, want 307", retry.StatusCode)
	}
	remaining, count = leaseDBRemainingAndCount(t, file.Id)
	if remaining != 0 || count != 1 {
		t.Fatalf("counters changed after post-restart retry: remaining=%d count=%d", remaining, count)
	}
}
