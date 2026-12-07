package storage

import (
	"errors"
	"fmt"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/webserver/api/mutex/apimutex"
)

// Sentinel errors for a controlled single-file ownership handover. The API layer maps
// these to HTTP status codes; callers outside the web layer can use errors.Is.
var (
	// ErrHandoverFileNotFound is returned when the file ID does not resolve to a
	// valid, available file (missing, expired, pending deletion or content absent).
	ErrHandoverFileNotFound = errors.New("file not found")
	// ErrHandoverOldOwnerMismatch is returned when the caller asserts a current
	// owner that differs from the UserId recorded on the file.
	ErrHandoverOldOwnerMismatch = errors.New("the file is not owned by the specified current owner")
	// ErrHandoverSameOwner is returned when the new owner is already the current owner.
	ErrHandoverSameOwner = errors.New("new owner is identical to the current owner")
	// ErrHandoverOldOwnerMissing is returned when the recorded current owner no longer
	// exists as a user account.
	ErrHandoverOldOwnerMissing = errors.New("current owner does not exist")
	// ErrHandoverNewOwnerMissing is returned when the requested successor user does not exist.
	ErrHandoverNewOwnerMissing = errors.New("new owner does not exist")
)

// HandoverResult contains the state after a successful controlled handover.
type HandoverResult struct {
	File     models.File // File with UserId set to the new owner; all share attributes preserved
	OldOwner models.User // The verified identity of the previous holder
	NewOwner models.User // The verified identity of the successor
}

// HandoverFile transfers ownership of a single file from its recorded current owner to
// newOwnerId.
//
// expectedOldOwnerId is the identity of the departing holder asserted by the caller
// (e.g. the admin submitting the handover). When it is non-zero it must equal the
// UserId stored on the file; this verifies both parties explicitly and prevents a
// stale or confused request from reassigning the wrong file. When it is zero the
// recorded owner is used as the source identity and is still resolved as a user.
//
// The operation is serialized per file with metadata edits and the download-counter
// critical section (via apimutex.TypeMetaData), and the ownership change is committed
// with a single atomic column update. Consequently a concurrent download or metadata
// read can only observe the complete metadata of either the old or the new owner -
// never a mixed state - and any validation or commit failure leaves the original
// ownership untouched (no half handover).
//
// The file ID and every public-share attribute (password hash, expiry, download
// counts/limits, hotlink id, content and encryption info) are not modified, so the
// existing external link and its settings remain valid.
func HandoverFile(fileId string, expectedOldOwnerId, newOwnerId int) (HandoverResult, error) {
	if fileId == "" {
		return HandoverResult{}, ErrHandoverFileNotFound
	}
	if newOwnerId <= 0 {
		return HandoverResult{}, ErrHandoverNewOwnerMissing
	}

	apimutex.Lock(apimutex.TypeMetaData, fileId)
	defer apimutex.Unlock(apimutex.TypeMetaData, fileId)

	// Read through GetFile so that an expired, pending-deletion or content-missing
	// file is rejected exactly like every other download/management path.
	file, ok := GetFile(fileId)
	if !ok {
		return HandoverResult{}, ErrHandoverFileNotFound
	}

	oldOwnerId := file.UserId
	oldOwner, oldOwnerExists := database.GetUser(oldOwnerId)
	if !oldOwnerExists {
		return HandoverResult{}, ErrHandoverOldOwnerMissing
	}
	newOwner, newOwnerExists := database.GetUser(newOwnerId)
	if !newOwnerExists {
		return HandoverResult{}, ErrHandoverNewOwnerMissing
	}

	if expectedOldOwnerId != 0 && expectedOldOwnerId != oldOwnerId {
		return HandoverResult{}, fmt.Errorf("%w: recorded owner is user #%d, request asserted user #%d",
			ErrHandoverOldOwnerMismatch, oldOwnerId, expectedOldOwnerId)
	}
	if newOwnerId == oldOwnerId {
		return HandoverResult{}, ErrHandoverSameOwner
	}

	// Atomic single-column commit. Only UserId changes; the returned file is re-read
	// from the database so the caller responds with the persisted state.
	updatedFile, committed := database.ChangeFileOwner(fileId, newOwnerId)
	if !committed {
		return HandoverResult{}, ErrHandoverFileNotFound
	}

	return HandoverResult{
		File:     updatedFile,
		OldOwner: oldOwner,
		NewOwner: newOwner,
	}, nil
}
