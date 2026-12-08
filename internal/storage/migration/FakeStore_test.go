package migration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/forceu/gokapi/internal/models"
)

// fakeStore is an in-memory Store implementation for tests. It models local objects,
// remote objects and the metadata table and can inject failures at specific attempt
// numbers to verify the retry behaviour.
type fakeStore struct {
	mu sync.Mutex

	metadata      map[string]models.File
	localObjects  map[string][]byte
	remoteObjects map[string][]byte
	bucket        string

	// Failure injection: failUploadUntilAttempt makes UploadObject fail with the given
	// error for every attempt number strictly below the threshold. Attempt counting
	// starts at zero.
	failUploadUntilAttempt int
	uploadFailures         int
	failUploadError        error
	// corruptRemoteOnce replaces the stored remote bytes after the first successful
	// upload, simulating an object that was damaged before verification.
	corruptRemoteOnce bool
	corruptApplied    bool
	// failHeadUntilAttempt makes RemoteObjectExists fail transiently.
	failHeadUntilAttempt int
	headCalls            int
	// failReadUntilAttempt makes ReadRemoteObject fail transiently.
	failReadUntilAttempt int
	readCalls            int

	// blockEntered/blockRelease stall an upload inside the copy phase.
	blockEntered chan<- struct{}
	blockRelease <-chan struct{}

	switchCalls      int
	localDeletions   []string
	uploadBufferSize int
}

func newFakeStore(bucket string) *fakeStore {
	return &fakeStore{
		metadata:      make(map[string]models.File),
		localObjects:  make(map[string][]byte),
		remoteObjects: make(map[string][]byte),
		bucket:        bucket,
	}
}

func (s *fakeStore) addLocalFile(file models.File, content []byte) {
	file.AwsBucket = ""
	s.metadata[file.Id] = file
	s.localObjects[file.SHA1] = content
}

func (s *fakeStore) GetMetadata(fileId string) (models.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, ok := s.metadata[fileId]
	if !ok {
		return models.File{}, ErrorFileNotFound
	}
	return file, nil
}

func (s *fakeStore) OpenLocalObject(sha1 string) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.localObjects[sha1]
	if !ok {
		return nil, 0, fmt.Errorf("local object %s not found", sha1)
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func (s *fakeStore) LocalObjectExists(sha1 string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.localObjects[sha1]
	return ok
}

func (s *fakeStore) RemoveLocalObject(sha1 string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.localObjects[sha1]; !ok {
		// Idempotent: a second cleanup call must not fail.
		return nil
	}
	delete(s.localObjects, sha1)
	s.localDeletions = append(s.localDeletions, sha1)
	return nil
}

func (s *fakeStore) IsLocalObjectInUse(sha1 string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, file := range s.metadata {
		if file.SHA1 == sha1 && file.IsLocalStorage() {
			return true
		}
	}
	return false
}

func (s *fakeStore) RemoteObjectExists(_ context.Context, file models.File) (bool, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headCalls++
	if s.headCalls <= s.failHeadUntilAttempt {
		return false, 0, fmt.Errorf("simulated HEAD failure")
	}
	data, ok := s.remoteObjects[file.SHA1]
	if !ok {
		return false, 0, nil
	}
	return true, int64(len(data)), nil
}

func (s *fakeStore) UploadObject(ctx context.Context, file models.File, reader io.Reader, bufferSize int) error {
	s.mu.Lock()
	s.uploadBufferSize = bufferSize
	s.uploadFailures++
	blockEntered := s.blockEntered
	blockRelease := s.blockRelease
	if s.uploadFailures <= s.failUploadUntilAttempt {
		err := s.failUploadError
		if err == nil {
			err = fmt.Errorf("simulated upload interruption")
		}
		s.mu.Unlock()
		// Drain so the caller's progress reader reaches the interruption point.
		_, _ = io.Copy(io.Discard, reader)
		return err
	}
	s.mu.Unlock()

	if blockEntered != nil {
		// One-shot hook: clear it before waiting so the next upload (e.g. the recovery
		// run in the same test) is not blocked by a channel nobody is reading anymore.
		s.mu.Lock()
		s.blockEntered = nil
		s.blockRelease = nil
		s.mu.Unlock()
		blockEntered <- struct{}{}
		select {
		case <-blockRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remoteObjects[file.SHA1] = data
	if s.corruptRemoteOnce && !s.corruptApplied {
		s.corruptApplied = true
		s.remoteObjects[file.SHA1] = append([]byte(nil), data...)
		s.remoteObjects[file.SHA1][0] ^= 0xFF
	}
	return nil
}

func (s *fakeStore) ReadRemoteObject(_ context.Context, file models.File) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readCalls++
	if s.readCalls <= s.failReadUntilAttempt {
		return nil, 0, fmt.Errorf("simulated read failure")
	}
	data, ok := s.remoteObjects[file.SHA1]
	if !ok {
		return nil, 0, fmt.Errorf("remote object %s not found", file.SHA1)
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func (s *fakeStore) DeleteRemoteObject(_ context.Context, file models.File) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.remoteObjects, file.SHA1)
	return nil
}

func (s *fakeStore) SwitchStoragePointer(file models.File, bucket string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	file.AwsBucket = bucket
	s.metadata[file.Id] = file
	s.switchCalls++
	return nil
}

func (s *fakeStore) TargetBucket() string {
	return s.bucket
}

func (s *fakeStore) getRemote(sha1 string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.remoteObjects[sha1]
	return append([]byte(nil), data...), ok
}

// blockUpload makes the next UploadObject signal entered and then wait on release,
// holding the migration inside the copy phase for concurrency tests.
func (s *fakeStore) blockUpload(entered chan<- struct{}, release <-chan struct{}) {
	s.mu.Lock()
	s.blockEntered = entered
	s.blockRelease = release
	s.mu.Unlock()
}
