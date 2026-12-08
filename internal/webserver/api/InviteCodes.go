package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/invitecode"
	"github.com/forceu/gokapi/internal/webserver/errorHandling/errorcodes"
)

// checkInviteCodeRequestOwner loads the file request and verifies that the
// authenticated user is its owner or may edit other users' requests.
func checkInviteCodeRequestOwner(w http.ResponseWriter, requestId string, user models.User) (models.FileRequest, bool) {
	uploadRequest, ok := database.GetFileRequest(requestId)
	if !ok {
		sendError(w, http.StatusNotFound, errorcodes.NotFound, "FileRequest does not exist with the given ID")
		return models.FileRequest{}, false
	}
	if uploadRequest.UserId != user.Id && !user.HasPermission(models.UserPermEditOtherUploads) {
		sendError(w, http.StatusUnauthorized, errorcodes.NoPermission, "No permission to manage invitation codes of this upload request")
		return models.FileRequest{}, false
	}
	return uploadRequest, true
}

func writeCodesResponse(w http.ResponseWriter, codes []models.InviteCode) {
	result, err := json.Marshal(struct {
		Result string              `json:"Result"`
		Codes  []models.InviteCode `json:"Codes"`
	}{Result: "OK", Codes: codes})
	if err != nil {
		sendError(w, http.StatusInternalServerError, errorcodes.InternalServer, err.Error())
		return
	}
	_, _ = w.Write(result)
}

func apiInviteCodesCreate(w http.ResponseWriter, r requestParser, user models.User, _ models.ApiKey) {
	request, ok := r.(*paramInviteCodesCreate)
	if !ok {
		panic("invalid parameter passed")
	}
	if _, ok := checkInviteCodeRequestOwner(w, request.RequestId, user); !ok {
		return
	}
	codes, err := invitecode.CreateBatch(request.RequestId, request.ExplicitCodes, request.Count)
	if err != nil {
		sendInviteCodeError(w, err)
		return
	}
	writeCodesResponse(w, codes)
}

func apiInviteCodesList(w http.ResponseWriter, r requestParser, user models.User, _ models.ApiKey) {
	request, ok := r.(*paramInviteCodesList)
	if !ok {
		panic("invalid parameter passed")
	}
	if _, ok := checkInviteCodeRequestOwner(w, request.RequestId, user); !ok {
		return
	}
	writeCodesResponse(w, invitecode.List(request.RequestId))
}

func apiInviteCodesRevoke(w http.ResponseWriter, r requestParser, user models.User, _ models.ApiKey) {
	request, ok := r.(*paramInviteCodesRevoke)
	if !ok {
		panic("invalid parameter passed")
	}
	if _, ok := checkInviteCodeRequestOwner(w, request.RequestId, user); !ok {
		return
	}
	code, err := invitecode.Revoke(request.RequestId, request.CodeId, request.Code)
	if err != nil {
		sendInviteCodeError(w, err)
		return
	}
	result, err := json.Marshal(struct {
		Result string            `json:"Result"`
		Code   models.InviteCode `json:"Code"`
	}{Result: "OK", Code: code})
	if err != nil {
		sendError(w, http.StatusInternalServerError, errorcodes.InternalServer, err.Error())
		return
	}
	_, _ = w.Write(result)
}

// sendInviteCodeError maps invitation-code domain errors to HTTP responses
func sendInviteCodeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, invitecode.ErrCodeNotFound):
		sendError(w, http.StatusBadRequest, errorcodes.InviteCodeError, "Invalid invitation code for this file request")
	case errors.Is(err, invitecode.ErrCodeRevoked):
		sendError(w, http.StatusForbidden, errorcodes.InviteCodeError, "Invitation code has been revoked")
	case errors.Is(err, invitecode.ErrCodeUsed):
		sendError(w, http.StatusConflict, errorcodes.InviteCodeError, "Invitation code has already been used")
	case errors.Is(err, invitecode.ErrCodeInUse):
		sendError(w, http.StatusConflict, errorcodes.InviteCodeError, "Invitation code is already being used by another upload")
	case errors.Is(err, invitecode.ErrRevokeOnlyUnused):
		sendError(w, http.StatusConflict, errorcodes.ResourceCanNotBeEdited, err.Error())
	case errors.Is(err, invitecode.ErrMissingIdentifier):
		sendError(w, http.StatusBadRequest, errorcodes.CannotParse, err.Error())
	case errors.Is(err, invitecode.ErrCodeInvalid),
		errors.Is(err, invitecode.ErrDuplicateCode),
		errors.Is(err, invitecode.ErrTooManyCodes):
		sendError(w, http.StatusBadRequest, errorcodes.InvalidUserInput, err.Error())
	default:
		sendError(w, http.StatusBadRequest, errorcodes.InviteCodeError, err.Error())
	}
}
