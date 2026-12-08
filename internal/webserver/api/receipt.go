package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/forceu/gokapi/internal/configuration"
	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/logging"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/chunking"
	"github.com/forceu/gokapi/internal/storage/chunking/chunkreservation"
	"github.com/forceu/gokapi/internal/storage/filerequest"
	"github.com/forceu/gokapi/internal/storage/receipt"
	"github.com/forceu/gokapi/internal/webserver/errorHandling/errorcodes"
	"github.com/forceu/gokapi/internal/webserver/fileupload"
	"github.com/forceu/gokapi/internal/webserver/ratelimiter"
)

// fileRequestCompleteResponse is the JSON returned by
// /api/uploadrequest/chunk/complete for a File Request upload. It keeps the
// legacy upload result shape (Result/FileInfo/IncludeFilename) and adds the
// opaque receipt for this exact submission.
type fileRequestCompleteResponse struct {
	Result          string               `json:"Result"`
	IncludeFilename bool                 `json:"IncludeFilename"`
	FileInfo        models.FileApiOutput `json:"FileInfo"`
	Receipt         string               `json:"Receipt"`
	ReceiptURL      string               `json:"ReceiptUrl,omitempty"`
	Status          string               `json:"Status"`
}

// receiptStatusOutput is the JSON returned by
// /api/uploadrequest/receipt. It only describes the one submission the
// receipt token belongs to; it never lists the File Request's other files.
type receiptStatusOutput struct {
	Result        string `json:"Result"`
	Receipt       string `json:"Receipt"`
	Status        string `json:"Status"`
	FileID        string `json:"FileId,omitempty"`
	FileName      string `json:"FileName,omitempty"`
	FileRequestID string `json:"FileRequestId,omitempty"`
	UpdatedAt     int64  `json:"UpdatedAt"`
	ExpiresAt     int64  `json:"ExpiresAt,omitempty"`
}

// apiUploadRequestReceiptStatus handles GET /api/uploadrequest/receipt.
// The caller authenticates solely with the opaque receipt token; no API key
// or login session is accepted or required.
func apiUploadRequestReceiptStatus(w http.ResponseWriter, r requestParser, _ models.User, _ models.ApiKey) {
	request, ok := r.(*paramUploadRequestReceipt)
	if !ok {
		panic("invalid parameter passed")
	}

	record, found := receipt.Get(request.Receipt)
	if !found {
		// Throttle enumeration attempts per IP. In unit-test mode the
		// rate limiter is disabled and returns immediately.
		ratelimiter.WaitOnFailedId(request.Request)
		sendReceiptInvalid(w)
		return
	}

	// Defense in depth: a revoked/deleted File Request must not reveal any
	// status even if an in-memory receipt record somehow survived.
	if _, requestExists := database.GetFileRequest(record.FileRequestId); !requestExists {
		receipt.Invalidate(record.Token)
		ratelimiter.WaitOnFailedId(request.Request)
		sendReceiptInvalid(w)
		return
	}

	file, fileExists := database.GetMetaDataById(record.FileId)
	if record.Status == receipt.StatusCompleted &&
		(!fileExists || file.UploadRequestId != record.FileRequestId) {
		fileExists = false
	}

	status := resolveReceiptStatus(record, fileExists, time.Now().Unix())
	output := receiptStatusOutput{
		Result:    "OK",
		Receipt:   record.Token,
		Status:    status,
		UpdatedAt: record.UpdatedAt,
		ExpiresAt: record.ExpiresAt,
	}
	if status == receipt.StatusCompleted && fileExists {
		output.FileID = file.Id
		output.FileName = file.Name
		output.FileRequestID = record.FileRequestId
	}
	writeReceiptJSON(w, output)
}

// sendReceiptInvalid returns the same generic response for unknown, guessed
// and revoked receipts so that token probing cannot distinguish the cases
// and cannot learn anything about existing submissions.
func sendReceiptInvalid(w http.ResponseWriter) {
	sendError(w, http.StatusNotFound, errorcodes.NotFound, "Receipt not found or no longer valid")
}

// resolveReceiptStatus maps the stored receipt state and the current state of
// the referenced file to the public status reported to the uploader.
func resolveReceiptStatus(record receipt.Receipt, submissionFileExists bool, now int64) string {
	if receipt.IsExpired(record, now) {
		return receipt.StatusExpired
	}
	switch record.Status {
	case receipt.StatusCompleted:
		if !submissionFileExists {
			// The file was removed after the receipt was issued (e.g. the
			// owner deleted just this submission).
			return receipt.StatusExpired
		}
		return receipt.StatusCompleted
	case receipt.StatusFailed:
		return receipt.StatusFailed
	default:
		return receipt.StatusPending
	}
}

// completeFileRequestSubmission performs the idempotent completion of a
// File Request chunk upload and writes the response, including the receipt.
// Repeated calls with the same chunk UUID (e.g. a disconnect retry after the
// response was lost) return the same receipt token and the same file identity.
func completeFileRequestSubmission(w http.ResponseWriter, request *paramChunkUploadRequestComplete, fileRequest models.FileRequest, user models.User) {
	// Fast path: a previous completion for this exact chunk UUID already
	// finished. Replay its receipt and file identity without touching chunks.
	if existing, ok := receipt.GetByCompletion(fileRequest.Id, request.Uuid); ok &&
		existing.Status == receipt.StatusCompleted && existing.FileId != "" {
		replayFileRequestCompletion(w, existing)
		return
	}

	// CreateOrGet makes sure concurrent/retried calls with the same UUID share
	// one receipt token.
	record := receipt.CreateOrGet(fileRequest.Id, request.Uuid)

	if request.IsNonBlocking {
		// The legacy public uploader asks for non-blocking completion: the
		// HTTP acknowledgement is sent immediately and finalisation runs in
		// the background. The receipt lets the uploader poll the outcome.
		go func(token string, req *paramChunkUploadRequestComplete, u models.User, requestID string) {
			_, _, _ = processFileRequestCompletion(token, req, u, requestID)
		}(record.Token, request, user, fileRequest.Id)
		writeReceiptAccepted(w, record)
		return
	}

	file, updated, err := processFileRequestCompletion(record.Token, request, user, fileRequest.Id)
	if err != nil {
		// The receipt has been marked failed; the client may query it, but
		// the immediate completion call still returns the error as before.
		_ = updated
		sendError(w, http.StatusBadRequest, errorcodes.UnspecifiedError, err.Error())
		return
	}
	writeFileRequestCompletion(w, file, record.Token)
}

// processFileRequestCompletion finalises the chunks exactly once per
// completion key. The per-key lock serialises duplicate completion requests;
// a caller that finds the receipt already completed replays the stored file
// instead of finalising the chunks a second time (which would fail because the
// assembled chunk file has been moved into storage).
func processFileRequestCompletion(token string, request *paramChunkUploadRequestComplete, user models.User, fileRequestID string) (models.File, receipt.Receipt, error) {
	unlock := receipt.LockCompletion(receipt.CompletionKey(fileRequestID, request.Uuid))
	defer unlock()

	record, ok := receipt.Get(token)
	if !ok {
		return models.File{}, receipt.Receipt{}, errors.New("receipt for this submission does not exist")
	}

	// A concurrent duplicate (or a retry that raced the first finalisation)
	// may already have completed the submission.
	if record.Status == receipt.StatusCompleted && record.FileId != "" {
		if file, found := database.GetMetaDataById(record.FileId); found && file.UploadRequestId == fileRequestID {
			return file, record, nil
		}
	}
	if record.Status == receipt.StatusFailed {
		return models.File{}, record, errors.New(firstNonEmpty(record.ErrorMessage, "upload finalisation failed"))
	}

	uploadParameters := fileupload.CreateUploadConfig(0, 0, "", true, true, false, request.FileSize, fileRequestID)
	file, err := fileupload.CompleteChunk(request.Uuid, request.FileHeader, user.Id, uploadParameters)
	if err != nil {
		_ = chunking.DeleteChunk(request.Uuid)
		receipt.MarkFailed(token, err.Error())
		updated, _ := receipt.Get(token)
		return models.File{}, updated, err
	}

	chunkreservation.SetComplete(fileRequestID, request.Uuid)
	fr, _ := filerequest.Get(fileRequestID)
	logging.LogUpload(file, user, fr)
	receipt.MarkCompleted(token, file.Id)
	updated, _ := receipt.Get(token)
	return file, updated, nil
}

// replayFileRequestCompletion writes the same success response that was
// returned for the original completion, using the stored receipt token.
func replayFileRequestCompletion(w http.ResponseWriter, record receipt.Receipt) {
	file, found := database.GetMetaDataById(record.FileId)
	if !found || file.UploadRequestId != record.FileRequestId {
		sendError(w, http.StatusNotFound, errorcodes.NotFound, "The submission is no longer available")
		return
	}
	writeFileRequestCompletion(w, file, record.Token)
}

// writeFileRequestCompletion writes the upload result together with the
// receipt for the submission.
func writeFileRequestCompletion(w http.ResponseWriter, file models.File, token string) {
	config := configuration.Get()
	fileInfo, err := file.ToFileApiOutput(config.ServerUrl, config.IncludeFilename)
	if err != nil {
		sendError(w, http.StatusInternalServerError, errorcodes.InternalServer, err.Error())
		return
	}
	output := fileRequestCompleteResponse{
		Result:          "OK",
		IncludeFilename: config.IncludeFilename,
		FileInfo:        fileInfo,
		Receipt:         token,
		ReceiptURL:      receiptPageURL(config.ServerUrl, token),
		Status:          receipt.StatusCompleted,
	}
	writeReceiptJSON(w, output)
}

// writeReceiptAccepted writes the immediate acknowledgement for a
// non-blocking completion. The legacy lowercase "result" key is kept for
// backwards compatibility; the receipt fields are added.
func writeReceiptAccepted(w http.ResponseWriter, record receipt.Receipt) {
	output := struct {
		Result     string `json:"result"`
		Receipt    string `json:"Receipt"`
		ReceiptURL string `json:"ReceiptUrl,omitempty"`
		Status     string `json:"Status"`
	}{
		Result:     "OK",
		Receipt:    record.Token,
		ReceiptURL: receiptPageURL(configuration.Get().ServerUrl, record.Token),
		Status:     record.Status,
	}
	writeReceiptJSON(w, output)
}

// receiptPageURL returns the human-facing status page URL for a receipt.
func receiptPageURL(serverURL, token string) string {
	return strings.TrimSuffix(serverURL, "/") + "/receipt?r=" + token
}

func writeReceiptJSON(w http.ResponseWriter, output any) {
	data, err := json.Marshal(output)
	if err != nil {
		sendError(w, http.StatusInternalServerError, errorcodes.InternalServer, err.Error())
		return
	}
	_, _ = w.Write(data)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
