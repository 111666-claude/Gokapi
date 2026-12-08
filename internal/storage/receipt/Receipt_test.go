package receipt

import (
	"testing"
	"time"
)

func TestCreateOrGet_IdempotentPerCompletion(t *testing.T) {
	resetForTesting()

	first := CreateOrGet("req1", "uuid-1")
	second := CreateOrGet("req1", "uuid-1")
	if first.Token != second.Token {
		t.Fatal("repeated CreateOrGet for the same completion must return the same receipt token")
	}
	if first.Status != StatusPending {
		t.Fatalf("new receipt must be pending, got %s", first.Status)
	}

	other := CreateOrGet("req1", "uuid-2")
	if other.Token == first.Token {
		t.Fatal("different chunk UUIDs must yield different receipts")
	}

	crossRequest := CreateOrGet("req2", "uuid-1")
	if crossRequest.Token == first.Token {
		t.Fatal("the same chunk UUID in a different request must yield a different receipt")
	}

	if _, ok := Get(first.Token); !ok {
		t.Fatal("receipt must be retrievable by token")
	}
	if got, ok := GetByCompletion("req1", "uuid-1"); !ok || got.Token != first.Token {
		t.Fatal("receipt must be retrievable by completion key")
	}
	if _, ok := GetByCompletion("req1", "missing"); ok {
		t.Fatal("unknown completion key must not resolve")
	}
}

func TestMarkCompletedAndFailed(t *testing.T) {
	resetForTesting()

	rec := CreateOrGet("req1", "uuid-done")
	MarkCompleted(rec.Token, "file-id-123")
	updated, ok := Get(rec.Token)
	if !ok {
		t.Fatal("receipt missing")
	}
	if updated.Status != StatusCompleted || updated.FileId != "file-id-123" {
		t.Fatalf("unexpected completed receipt: %+v", updated)
	}
	if updated.UpdatedAt < rec.CreatedAt {
		t.Fatal("UpdatedAt should advance")
	}

	failed := CreateOrGet("req1", "uuid-fail")
	MarkFailed(failed.Token, "something broke")
	updatedFailed, _ := Get(failed.Token)
	if updatedFailed.Status != StatusFailed || updatedFailed.ErrorMessage != "something broke" {
		t.Fatalf("unexpected failed receipt: %+v", updatedFailed)
	}

	// Marking an unknown token must not panic.
	MarkCompleted("does-not-exist", "x")
	MarkFailed("does-not-exist", "x")
}

func TestInvalidateByFileRequest_IsImmediateAndScoped(t *testing.T) {
	resetForTesting()

	a1 := CreateOrGet("reqA", "u1")
	a2 := CreateOrGet("reqA", "u2")
	b1 := CreateOrGet("reqB", "u1")

	InvalidateByFileRequest("reqA")

	if _, ok := Get(a1.Token); ok {
		t.Fatal("receipt of revoked request A must be gone immediately")
	}
	if _, ok := Get(a2.Token); ok {
		t.Fatal("all receipts of revoked request A must be gone")
	}
	if _, ok := GetByCompletion("reqA", "u1"); ok {
		t.Fatal("completion index of revoked request must be removed")
	}
	if _, ok := Get(b1.Token); !ok {
		t.Fatal("receipt of the other request B must remain valid")
	}

	// Invalidating again is a no-op.
	InvalidateByFileRequest("reqA")
	if _, ok := Get(b1.Token); !ok {
		t.Fatal("receipt B must still exist after repeated invalidation")
	}

	Invalidate(b1.Token)
	if _, ok := Get(b1.Token); ok {
		t.Fatal("Invalidate must remove the token")
	}
}

func TestIsExpired(t *testing.T) {
	now := time.Now().Unix()
	if IsExpired(Receipt{ExpiresAt: now + 100}, now) {
		t.Error("future expiry must not be expired")
	}
	if !IsExpired(Receipt{ExpiresAt: now - 1}, now) {
		t.Error("past expiry must be expired")
	}
	if IsExpired(Receipt{ExpiresAt: 0}, now) {
		t.Error("zero expiry means no expiry")
	}
}

func TestNewTokenHasEntropyLength(t *testing.T) {
	token := NewToken()
	if len(token) < 32 {
		t.Fatalf("token too short: %q", token)
	}
	seen := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		tk := NewToken()
		if _, dup := seen[tk]; dup {
			t.Fatal("duplicate token generated")
		}
		seen[tk] = struct{}{}
	}
}

func TestCompletionLockSerializes(t *testing.T) {
	key := CompletionKey("req", "uuid-lock")
	unlock := LockCompletion(key)
	done := make(chan struct{})
	go func() {
		unlock2 := LockCompletion(key)
		unlock2()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("second lock acquisition must block while the first lock is held")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("second lock acquisition should succeed after unlock")
	}
}
