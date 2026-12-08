package migration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/webserver/api/mutex/apimutex"
)

// job tracks one in-memory migration. It is created when a migration starts and
// discarded when it ends; the database remains the only durable source of truth, so a
// server restart simply leaves the file on local storage and the migration can be
// started again.
type job struct {
	mu sync.RWMutex

	fileId              string
	sha1                string
	totalBytes          int64
	maxAttempts         int
	bufferSize          int
	backoff             time.Duration
	state               State
	attempt             int
	bytesCopied         int64
	lastErr             error
	safetyWindowSeconds int64
	safetyWindowEnd     int64
}

func (j *job) snapshot() Status {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return Status{
		FileId:      j.fileId,
		State:       j.state,
		Attempt:     j.attempt,
		MaxAttempts: j.maxAttempts,
		BytesCopied: j.bytesCopied,
		TotalBytes:  j.totalBytes,
		Err:         j.lastErr,
	}
}

func (j *job) isActive() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.state == StateCopying || j.state == StateVerifying || j.state == StateSwitching
}

func (j *job) setState(state State) {
	j.mu.Lock()
	j.state = state
	j.mu.Unlock()
}

func (j *job) setProgress(copied int64) {
	j.mu.Lock()
	j.bytesCopied = copied
	j.mu.Unlock()
}

func (j *job) fail(err error) {
	j.mu.Lock()
	j.state = StateFailed
	j.lastErr = err
	j.mu.Unlock()
}

func (j *job) cancel() {
	j.mu.Lock()
	j.state = StateCancelled
	j.lastErr = ErrCancelled
	j.mu.Unlock()
}

// registryMu guards the active and history maps. One mutex per process is enough:
// migration is a rare, administrator-triggered operation.
var registryMu sync.RWMutex

func (m *Migrator) register(fileId string, file models.File, options Options) (*job, error) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, ok := m.active[fileId]; ok {
		return nil, ErrAlreadyRunning
	}
	// A previous run may have failed, been cancelled or completed. Its history entry is
	// replaced so that a migration can be retried; an already-migrated file is rejected
	// up-front by Migrate before this point.
	j := &job{
		fileId:              fileId,
		sha1:                file.SHA1,
		totalBytes:          file.SizeBytes,
		maxAttempts:         options.MaxAttempts,
		bufferSize:          options.CopyBufferSize,
		backoff:             options.Backoff,
		state:               StateCopying,
		safetyWindowSeconds: options.SafetyWindow,
	}
	m.active[fileId] = j
	delete(m.history, fileId)
	return j, nil
}

// finishedJob looks up the terminal state of a migration from the history map.
func (m *Migrator) finishedJob(fileId string) *job {
	registryMu.RLock()
	defer registryMu.RUnlock()
	if j, ok := m.active[fileId]; ok {
		return j
	}
	return m.history[fileId]
}

func (m *Migrator) run(ctx context.Context, j *job) (Status, error) {
	var lastErr error
	for attempt := 0; attempt < j.maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			j.cancel()
			m.moveToHistory(j)
			return j.snapshot(), ErrCancelled
		}
		j.mu.Lock()
		j.attempt = attempt
		j.bytesCopied = 0
		j.state = StateCopying
		j.lastErr = nil
		j.mu.Unlock()

		digest, size, result, err := m.runAttempt(ctx, j)
		if err == nil && result == attemptVerified {
			return m.switchPointer(ctx, j, digest, size)
		}
		if err != nil {
			lastErr = err
			j.fail(err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			j.cancel()
			m.moveToHistory(j)
			return j.snapshot(), ErrCancelled
		}
		if attempt < j.maxAttempts-1 {
			if !m.waitRetry(ctx, j, attempt) {
				j.cancel()
				m.moveToHistory(j)
				return j.snapshot(), ErrCancelled
			}
		}
	}
	if lastErr == nil {
		lastErr = ErrDigestMismatch
	}
	j.fail(lastErr)
	m.moveToHistory(j)
	return j.snapshot(), errors.Join(ErrExhausted, lastErr)
}

// attemptResult tells the retry loop how to continue.
type attemptResult int

const (
	// attemptVerified means the object passed byte-level verification and the pointer
	// may be switched.
	attemptVerified attemptResult = iota
	// attemptRecoverable means the attempt failed; a retry must copy the source again
	// because any object left behind has been removed.
	attemptRecoverable
)

// runAttempt performs one copy+verify cycle. When a complete object already exists
// (e.g. a previous attempt uploaded successfully but failed during verification), the
// copy is skipped and only the read-back verification runs. If that object turns out to
// be damaged, it is deleted so the next attempt starts from a clean copy.
func (m *Migrator) runAttempt(ctx context.Context, j *job) (digest string, size int64, result attemptResult, err error) {
	file, err := m.store.GetMetadata(j.fileId)
	if err != nil {
		return "", 0, attemptRecoverable, err
	}
	target := file
	target.AwsBucket = m.store.TargetBucket()

	exists, remoteSize, err := m.store.RemoteObjectExists(ctx, target)
	if err != nil {
		return "", 0, attemptRecoverable, err
	}
	if exists {
		// A previous attempt left a complete object. Its size must match before we
		// invest in the read-back.
		if remoteSize != j.totalBytes {
			if deleteErr := m.store.DeleteRemoteObject(ctx, target); deleteErr != nil {
				return "", 0, attemptRecoverable, deleteErr
			}
			return "", 0, attemptRecoverable, ErrSizeMismatch
		}
		digest, err = m.localDigest(j.sha1)
		if err != nil {
			return "", 0, attemptRecoverable, err
		}
	} else {
		digest, size, err = m.copyWithDigest(ctx, j, target)
		if err != nil {
			return "", 0, attemptRecoverable, err
		}
		if size != j.totalBytes {
			if deleteErr := m.store.DeleteRemoteObject(ctx, target); deleteErr != nil {
				return "", 0, attemptRecoverable, deleteErr
			}
			return "", 0, attemptRecoverable, ErrSizeMismatch
		}
		// Re-check existence: some object stores answer HEAD only once the upload is
		// fully committed.
		exists, remoteSize, err = m.store.RemoteObjectExists(ctx, target)
		if err != nil {
			return "", 0, attemptRecoverable, err
		}
		if !exists || remoteSize != size {
			return "", 0, attemptRecoverable, ErrSizeMismatch
		}
	}

	j.setState(StateVerifying)
	remoteDigest, err := m.verifyRemoteObject(ctx, target)
	if err != nil {
		return "", 0, attemptRecoverable, err
	}
	if remoteDigest != digest {
		// The stored bytes do not match the source. Remove the damaged object so the
		// next retry cannot keep re-verifying the same corrupt data.
		if deleteErr := m.store.DeleteRemoteObject(ctx, target); deleteErr != nil {
			return "", 0, attemptRecoverable, deleteErr
		}
		return "", 0, attemptRecoverable, ErrDigestMismatch
	}
	return digest, j.totalBytes, attemptVerified, nil
}

// copyWithDigest streams the local object into object storage with a fixed-size
// buffer and computes the sha256 of the bytes that were sent. A fixed buffer keeps the
// memory footprint constant regardless of file size; on interruption the partial
// object is simply overwritten by the next attempt.
func (m *Migrator) copyWithDigest(ctx context.Context, j *job, target models.File) (string, int64, error) {
	source, _, err := m.store.OpenLocalObject(j.sha1)
	if err != nil {
		return "", 0, err
	}
	defer source.Close()

	hasher := sha256.New()
	progress := &progressReader{
		reader: source,
		ctx:    ctx,
		onProgress: func(copied int64) {
			j.setProgress(copied)
		},
	}
	// Tee into the hasher: the digest covers exactly the bytes handed to the uploader.
	// The store adapter reads through a fixed-size buffer, keeping the memory footprint
	// constant regardless of the file size.
	tee := io.TeeReader(progress, hasher)
	if err := m.store.UploadObject(ctx, target, tee, j.bufferSize); err != nil {
		return "", progress.copied, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), progress.copied, nil
}

// verifyRemoteObject reads the complete object back from object storage and hashes it.
// Read-back is the decisive check: HEAD alone cannot prove that every byte is
// retrievable, which is what concurrent downloads require after the pointer switch.
func (m *Migrator) verifyRemoteObject(ctx context.Context, target models.File) (string, error) {
	reader, size, err := m.store.ReadRemoteObject(ctx, target)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	if size != target.SizeBytes {
		return "", ErrSizeMismatch
	}
	hasher := sha256.New()
	buf := make([]byte, DefaultCopyBufferSize)
	if _, err := io.CopyBuffer(hasher, &ctxReader{ctx: ctx, reader: reader}, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// localDigest hashes the local source object without moving it. It is used when an
// object from a previous attempt is reused, so that the verification digest is always
// derived from the current local source.
func (m *Migrator) localDigest(sha1 string) (string, error) {
	reader, _, err := m.store.OpenLocalObject(sha1)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, reader); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// switchPointer performs the only metadata change of the whole migration. It runs
// under the per-file metadata mutex so it is atomic against downloads and other
// metadata operations, and it re-reads the record to avoid overwriting concurrent
// changes (e.g. an exhausted download counter).
func (m *Migrator) switchPointer(ctx context.Context, j *job, digest string, size int64) (Status, error) {
	j.setState(StateSwitching)
	apimutex.Lock(apimutex.TypeMetaData, j.fileId)
	defer apimutex.Unlock(apimutex.TypeMetaData, j.fileId)

	current, err := m.store.GetMetadata(j.fileId)
	if err != nil {
		j.fail(err)
		m.moveToHistory(j)
		return j.snapshot(), err
	}
	// Another actor may have changed or migrated the record in the meantime.
	if !current.IsLocalStorage() {
		j.mu.Lock()
		j.state = StateCompleted
		j.lastErr = nil
		j.mu.Unlock()
		m.moveToHistory(j)
		return j.snapshot(), nil
	}
	// Final guard: verify the object is still present and readable before the pointer
	// is switched, so a concurrent bucket cleanup can never win the race.
	target := current
	target.AwsBucket = m.store.TargetBucket()
	exists, remoteSize, err := m.store.RemoteObjectExists(ctx, target)
	if err != nil || !exists || remoteSize != size {
		if err == nil {
			err = ErrSizeMismatch
		}
		j.fail(err)
		m.moveToHistory(j)
		return j.snapshot(), err
	}
	if err := m.store.SwitchStoragePointer(current, m.store.TargetBucket()); err != nil {
		j.fail(err)
		m.moveToHistory(j)
		return j.snapshot(), err
	}
	j.mu.Lock()
	j.state = StateCompleted
	j.lastErr = nil
	j.safetyWindowEnd = time.Now().Unix() + j.safetyWindowSeconds
	j.mu.Unlock()
	m.moveToHistory(j)
	return j.snapshot(), nil
}

func (m *Migrator) waitRetry(ctx context.Context, j *job, attempt int) bool {
	delay := j.backoff
	if delay <= 0 {
		delay = backoff(attempt)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// backoff returns the default delay before the next attempt. It starts at one second
// and doubles up to 30 seconds.
func backoff(attempt int) time.Duration {
	d := time.Duration(1<<uint(attempt)) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func (m *Migrator) moveToHistory(j *job) {
	registryMu.Lock()
	delete(m.active, j.fileId)
	if m.history == nil {
		m.history = make(map[string]*job)
	}
	m.history[j.fileId] = j
	registryMu.Unlock()
}

// progressReader counts the bytes read from the source and aborts early when the
// context is cancelled, so a cancelled copy stops promptly instead of draining a huge
// file to completion.
type progressReader struct {
	reader     io.Reader
	ctx        context.Context
	copied     int64
	onProgress func(int64)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.reader.Read(buf)
	p.copied += int64(n)
	if p.onProgress != nil && n > 0 {
		p.onProgress(p.copied)
	}
	return n, err
}

// ctxReader makes a remote object reader context-aware during verification.
type ctxReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *ctxReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buf)
}
