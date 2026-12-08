package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/webserver/api/mutex/apimutex"
	"github.com/forceu/gokapi/internal/webserver/errorHandling/errorcodes"
)

// MaxRotationOverlapSeconds is the longest permitted overlap period when rotating an API key.
// The overlap is intentionally short: both values work concurrently so that deployed scripts can
// be switched over without downtime, after which the old value is invalidated.
const MaxRotationOverlapSeconds = 24 * 60 * 60

// currentTime can be overridden in unit tests to simulate a frozen or advancing clock
var currentTime = func() time.Time {
	return time.Now()
}

// apiRotateApiKey starts a controlled one-time rotation of an existing API key.
// A successor key is created with exactly the same permissions and the same expiry ceiling as
// the predecessor. Both values accept requests during the short overlap period. The predecessor
// is invalidated either when the rotation is confirmed via apiConfirmKeyRotation or once the
// overlap period ends. A key can only have a single successor at a time.
func apiRotateApiKey(w http.ResponseWriter, r requestParser, user models.User, _ models.ApiKey) {
	request, ok := r.(*paramAuthRotate)
	if !ok {
		panic("invalid parameter passed")
	}

	if configuration.GetEnvironment().DisableApiMenu && !user.IsAdmin() {
		sendError(w, http.StatusForbidden, errorcodes.NoPermission, "User API keys are disabled for this instance")
		return
	}

	if request.OverlapSeconds <= 0 || request.OverlapSeconds > MaxRotationOverlapSeconds {
		sendError(w, http.StatusBadRequest, errorcodes.InvalidUserInput, "overlapSeconds must be between 1 and 86400")
		return
	}

	owner, predecessor, ok := isValidKeyForEditing(request.KeyId)
	if !ok {
		sendError(w, http.StatusNotFound, errorcodes.NotFound, "Invalid key ID provided.")
		return
	}
	if owner.Id != user.Id && !user.HasPermission(models.UserPermManageApiKeys) {
		sendError(w, http.StatusUnauthorized, errorcodes.NoPermission, "No permission to rotate this API key")
		return
	}
	if predecessor.IsSystemKey || predecessor.IsUploadRequestKey() {
		sendError(w, http.StatusForbidden, errorcodes.NoPermission, "Only regular API keys can be rotated")
		return
	}

	successor, err := startRotation(predecessor, request.OverlapSeconds)
	if err != nil {
		switch {
		case errors.Is(err, errRotationAlreadyActive):
			sendError(w, http.StatusConflict, errorcodes.AlreadyExists, "Key rotation already in progress")
		case errors.Is(err, errKeyNotEligible):
			sendError(w, http.StatusForbidden, errorcodes.NoPermission, "Key cannot be rotated in its current state")
		default:
			sendError(w, http.StatusInternalServerError, errorcodes.InternalServer, err.Error())
		}
		return
	}

	result, err := json.Marshal(models.ApiKeyRotationOutput{
		Result:                 "OK",
		Id:                     successor.Id,
		PublicId:               successor.PublicId,
		RotationEndsAt:         successor.RotationEndsAt,
		RotationParent:         predecessor.Id,
		PredecessorInvalidTime: successor.RotationEndsAt,
	})
	helper.Check(err)
	_, _ = w.Write(result)
}

// apiConfirmKeyRotation completes a controlled rotation ahead of the overlap deadline:
// the predecessor is deleted immediately and the successor is converted into a standalone key,
// keeping its permissions and expiry untouched. It can be called with either the predecessor's
// or the successor's public or private ID.
func apiConfirmKeyRotation(w http.ResponseWriter, r requestParser, user models.User, _ models.ApiKey) {
	request, ok := r.(*paramAuthRotateConfirm)
	if !ok {
		panic("invalid parameter passed")
	}

	owner, key, ok := isValidKeyForEditing(request.KeyId)
	if !ok {
		sendError(w, http.StatusNotFound, errorcodes.NotFound, "Invalid key ID provided.")
		return
	}
	if owner.Id != user.Id && !user.HasPermission(models.UserPermManageApiKeys) {
		sendError(w, http.StatusUnauthorized, errorcodes.NoPermission, "No permission to confirm this key rotation")
		return
	}
	if err := confirmRotation(key); err != nil {
		switch {
		case errors.Is(err, errNoActiveRotation):
			sendError(w, http.StatusBadRequest, errorcodes.InvalidUserInput, "No active key rotation found for the provided key")
		default:
			sendError(w, http.StatusInternalServerError, errorcodes.InternalServer, err.Error())
		}
	}
}

var (
	errRotationAlreadyActive = errors.New("a key rotation is already in progress for this key")
	errKeyNotEligible        = errors.New("key is not eligible for rotation")
	errNoActiveRotation      = errors.New("no active rotation found")
)

// startRotation creates the successor key and marks the predecessor as rotating.
// All state changes are performed while holding the predecessor's lock, so concurrent
// rotation attempts are serialised and at most one successor is ever created.
func startRotation(predecessor models.ApiKey, overlapSeconds int) (models.ApiKey, error) {
	apimutex.Lock(apimutex.TypeApiKey, predecessor.Id)
	defer apimutex.Unlock(apimutex.TypeApiKey, predecessor.Id)

	// Re-read under the lock so that a concurrent rotation cannot be overwritten
	stored, ok := database.GetApiKey(predecessor.Id)
	if !ok {
		return models.ApiKey{}, errKeyNotEligible
	}
	if stored.IsSystemKey || stored.IsUploadRequestKey() {
		return models.ApiKey{}, errKeyNotEligible
	}
	// Keys created by an active rotation must first be confirmed (or the overlap must end)
	// before they can be rotated themselves, otherwise rotation chains would create multiple
	// valid successors of one logical key.
	if stored.IsInRotation() {
		return models.ApiKey{}, errRotationAlreadyActive
	}
	if _, exists := database.GetRotationSuccessor(stored.Id); exists {
		return models.ApiKey{}, errRotationAlreadyActive
	}

	now := currentTime().Unix()
	rotationEndsAt := now + int64(overlapSeconds)
	// The overlap must never extend the lifetime of the key: if the key expires earlier,
	// both values cease to be valid at the original expiry ceiling. Rotating an already
	// expired or immediately expiring key is rejected outright.
	if stored.Expiry != 0 {
		if stored.Expiry <= now {
			return models.ApiKey{}, errKeyNotEligible
		}
		if rotationEndsAt > stored.Expiry {
			rotationEndsAt = stored.Expiry
		}
	}

	successor := models.ApiKey{
		Id:               helper.GenerateRandomString(LengthApiKey),
		PublicId:         helper.GenerateRandomString(LengthPublicId),
		FriendlyName:     stored.FriendlyName,
		Permissions:      stored.Permissions,
		Expiry:           stored.Expiry,
		IsSystemKey:      false,
		UserId:           stored.UserId,
		RotationParentId: stored.Id,
		RotationEndsAt:   rotationEndsAt,
	}
	// Save the successor first; if this fails there is no half-finished rotation state
	database.SaveApiKey(successor)

	stored.RotationEndsAt = rotationEndsAt
	database.SaveApiKey(stored)

	return successor, nil
}

// confirmRotation finalizes an active rotation. The provided key may be the predecessor
// (RotationParentId empty, RotationEndsAt set) or the successor (RotationParentId set).
func confirmRotation(key models.ApiKey) error {
	var parentId string
	switch {
	case key.IsRotationParent():
		parentId = key.Id
	case key.IsRotationSuccessor():
		parentId = key.RotationParentId
	default:
		return errNoActiveRotation
	}

	apimutex.Lock(apimutex.TypeApiKey, parentId)
	defer apimutex.Unlock(apimutex.TypeApiKey, parentId)

	predecessor, ok := database.GetApiKey(parentId)
	if !ok {
		// Predecessor was already removed (e.g. overlap ended); ensure the successor is standalone
		return clearSuccessorRotationState(key.Id)
	}
	if !predecessor.IsRotationParent() {
		return errNoActiveRotation
	}

	if successor, exists := database.GetRotationSuccessor(parentId); exists {
		successor.ClearRotationState()
		database.SaveApiKey(successor)
	}
	database.DeleteApiKey(parentId)
	return nil
}

// clearSuccessorRotationState removes rotation fields from a successor whose predecessor
// record no longer exists, so that a rotation that finalised via expiry cannot be "revived"
func clearSuccessorRotationState(successorId string) error {
	successor, ok := database.GetApiKey(successorId)
	if !ok {
		return errNoActiveRotation
	}
	if !successor.IsRotationSuccessor() {
		return nil
	}
	successor.ClearRotationState()
	database.SaveApiKey(successor)
	return nil
}

// isRotationPredecessorInvalid returns true if a key used for authentication is the
// predecessor of a rotation whose overlap period has already ended. Such a key must be
// rejected even if the garbage collection that deletes it has not run yet.
func isRotationPredecessorInvalid(key models.ApiKey, nowUnix int64) bool {
	return key.RotationExpired(nowUnix)
}
