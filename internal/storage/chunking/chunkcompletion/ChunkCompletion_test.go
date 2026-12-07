package chunkcompletion

import (
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/models"
)

func TestSetAndGetResult(t *testing.T) {
	chunkId := "result-test"
	Delete(chunkId)

	if _, ok := GetResult(chunkId); ok {
		t.Fatal("expected no stored result before completion")
	}

	expected := models.File{Id: "file-1", Name: "test.dat"}
	SetResult(chunkId, Result{File: expected})
	result, ok := GetResult(chunkId)
	if !ok {
		t.Fatal("expected stored result after SetResult")
	}
	if result.File.Id != expected.Id {
		t.Fatalf("got file id %q, want %q", result.File.Id, expected.Id)
	}
	if result.Err != nil {
		t.Fatalf("got unexpected error %v", result.Err)
	}

	storedErr := errors.New("sha256 mismatch")
	SetResult(chunkId, Result{Err: storedErr})
	result, ok = GetResult(chunkId)
	if !ok {
		t.Fatal("expected stored result after overwriting")
	}
	if !errors.Is(result.Err, storedErr) {
		t.Fatalf("got error %v, want %v", result.Err, storedErr)
	}
	if result.File.Id != "" {
		t.Fatalf("expected empty file on error result, got id %q", result.File.Id)
	}

	Delete(chunkId)
	if _, ok := GetResult(chunkId); ok {
		t.Fatal("expected result to be removed after Delete")
	}
}

func TestLockSerialisesSameChunk(t *testing.T) {
	chunkId := "lock-test"
	Delete(chunkId)

	const goroutines = 16
	var (
		concurrent int32
		maxSeen    int32
		wg         sync.WaitGroup
		mu         sync.Mutex
	)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			Lock(chunkId)
			concurrent++
			mu.Lock()
			if concurrent > maxSeen {
				maxSeen = concurrent
			}
			mu.Unlock()
			// Yield so a broken lock would let another goroutine enter.
			runtime.Gosched()
			concurrent--
			Unlock(chunkId)
		}()
	}
	wg.Wait()

	if maxSeen != 1 {
		t.Fatalf("expected at most one goroutine inside the lock, observed %d", maxSeen)
	}
	Delete(chunkId)
}

func TestDifferentChunksDoNotBlockEachOther(t *testing.T) {
	Delete("chunk-a")
	Delete("chunk-b")

	Lock("chunk-a")
	acquired := make(chan struct{})
	go func() {
		Lock("chunk-b")
		close(acquired)
	}()

	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("locking a different chunk id blocked unexpectedly")
	}
	Unlock("chunk-b")
	Unlock("chunk-a")
	Delete("chunk-a")
	Delete("chunk-b")
}

func TestUnlockWithoutLockIsSafe(t *testing.T) {
	// Unlocking an unknown id must not panic.
	Unlock("never-locked")
}
