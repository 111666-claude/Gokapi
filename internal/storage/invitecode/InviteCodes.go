// Package invitecode implements the optional one-time upload invitation codes
// that can be attached to a FileRequest.
//
// Lifecycle of a code:
//
//	unused --ClaimForReservation--> reserved --RedeemByReservation--> used (terminal)
//	   |                                |
//	   |--Revoke----------------------> revoked (terminal)
//	   |                                |
//	   +<--ReleaseByReservation--------+  (upload failed / cancelled / timed out)
//
// The "reserved" state is bound to a chunk reservation UUID, which is the same
// reservation that temporarily occupies a file slot in chunkreservation.
// All state transitions for a request are serialised by a per-request mutex,
// so concurrent use of the same code can only claim it once. Persistence is
// handled by the configured database provider.
package invitecode

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/storage/chunking/chunkreservation"
)

const (
	// CodeLength is the length of server-generated invitation codes
	CodeLength = 12
	// MaxCodesPerBatch limits how many codes can be created in one request
	MaxCodesPerBatch = 100
	// reaperInterval is how often stale code claims are released
	reaperInterval = 30 * time.Second
)

// Err... are the domain errors returned by the package
var (
	ErrCodeNotFound      = errors.New("invitation code does not exist for this file request")
	ErrCodeUsed          = errors.New("invitation code has already been used")
	ErrCodeRevoked       = errors.New("invitation code has been revoked")
	ErrCodeInUse         = errors.New("invitation code is already being used by another upload")
	ErrCodeInvalid       = errors.New("invalid invitation code")
	ErrDuplicateCode     = errors.New("one or more invitation codes already exist")
	ErrRevokeOnlyUnused  = errors.New("only unused invitation codes can be revoked")
	ErrTooManyCodes      = fmt.Errorf("at most %d invitation codes can be created at once", MaxCodesPerBatch)
	ErrMissingIdentifier = errors.New("either codeid or code must be provided")
)

// codeAlphabet avoids ambiguous characters (0/O, 1/I/L) and is URL/header safe
const codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

var validExplicitCode = regexp.MustCompile(`^[A-Za-z0-9_-]{4,64}$`)

var (
	requestLocks sync.Map // requestId -> *sync.Mutex
	reaperOnce   sync.Once
)

func lockForRequest(requestId string) *sync.Mutex {
	mu, _ := requestLocks.LoadOrStore(requestId, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// GenerateCode returns a cryptographically random invitation code
func GenerateCode() string {
	buf := make([]byte, CodeLength)
	for i := range buf {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
		if err != nil {
			// rand.Reader failure is not recoverable in practice
			panic(err)
		}
		buf[i] = codeAlphabet[n.Int64()]
	}
	return string(buf)
}

// NormalizeSecret trims and upper-cases a presented code for comparison.
// Generated codes are upper-case; accepting lower-case input is user-friendly.
func NormalizeSecret(secret string) string {
	return strings.ToUpper(strings.TrimSpace(secret))
}

func newCode(requestId, secret string, now int64) models.InviteCode {
	return models.InviteCode{
		Id:        generateCodeId(),
		RequestId: requestId,
		Code:      secret,
		State:     models.InviteCodeUnused,
		CreatedAt: now,
	}
}

func generateCodeId() string {
	// Internal row ID; helper.GenerateRandomString would create an import of
	// the helper package which is fine, but a local random is sufficient and
	// keeps the package self-contained.
	return GenerateCode() + GenerateCode()[:8]
}

// populate fills the derived StateText for API output
func populate(codes []models.InviteCode) []models.InviteCode {
	for i := range codes {
		codes[i].PopulateStateText()
	}
	return codes
}

// List returns all codes of a request with derived state text
func List(requestId string) []models.InviteCode {
	return populate(database.GetInviteCodesByRequest(requestId))
}

// HasCodes returns true if the request has at least one invitation code.
// A request without any codes keeps the legacy open-link behaviour.
func HasCodes(requestId string) bool {
	return len(database.GetInviteCodesByRequest(requestId)) > 0
}

// CreateBatch creates invitation codes for a request.
// If explicit codes are provided they are validated and used verbatim
// (normalised to upper case); otherwise count random codes are generated.
func CreateBatch(requestId string, explicit []string, count int) ([]models.InviteCode, error) {
	mu := lockForRequest(requestId)
	mu.Lock()
	defer mu.Unlock()

	existing := database.GetInviteCodesByRequest(requestId)
	knownSecrets := make(map[string]bool, len(existing))
	for _, c := range existing {
		knownSecrets[c.Code] = true
	}
	now := time.Now().Unix()
	result := make([]models.InviteCode, 0)

	if len(explicit) > 0 {
		seen := make(map[string]bool)
		for _, raw := range explicit {
			secret := NormalizeSecret(raw)
			if !validExplicitCode.MatchString(secret) {
				return nil, fmt.Errorf("%w: %q", ErrCodeInvalid, raw)
			}
			if knownSecrets[secret] || seen[secret] {
				return nil, ErrDuplicateCode
			}
			seen[secret] = true
			knownSecrets[secret] = true
			code := newCode(requestId, secret, now)
			database.SaveInviteCode(code)
			result = append(result, code)
		}
		return populate(result), nil
	}

	if count <= 0 {
		count = 1
	}
	if count > MaxCodesPerBatch {
		return nil, ErrTooManyCodes
	}
	for i := 0; i < count; i++ {
		secret := GenerateCode()
		for knownSecrets[secret] {
			secret = GenerateCode()
		}
		knownSecrets[secret] = true
		code := newCode(requestId, secret, now)
		database.SaveInviteCode(code)
		result = append(result, code)
	}
	return populate(result), nil
}

// ClaimForReservation atomically claims a code for the given chunk reservation.
// It returns nil error and the updated code when the claim succeeded. A code
// that is already bound to a live reservation returns ErrCodeInUse (the
// concurrency guard: only one concurrent party can win). A claim whose
// reservation is no longer active (failed, cancelled, timed out or a server
// restart) is treated as stale and may be re-claimed.
func ClaimForReservation(requestId, secret, reservationId string) (models.InviteCode, error) {
	secret = NormalizeSecret(secret)
	if secret == "" {
		return models.InviteCode{}, ErrCodeInvalid
	}
	mu := lockForRequest(requestId)
	mu.Lock()
	defer mu.Unlock()

	code, ok := database.GetInviteCodeBySecret(requestId, secret)
	if !ok {
		return models.InviteCode{}, ErrCodeNotFound
	}
	now := time.Now().Unix()
	switch code.State {
	case models.InviteCodeUnused:
		code.State = models.InviteCodeReserved
		code.ReservationId = reservationId
		code.ReservedAt = now
		database.SaveInviteCode(code)
		code.PopulateStateText()
		return code, nil
	case models.InviteCodeReserved:
		if code.ReservationId != "" && chunkreservation.IsActive(requestId, code.ReservationId) {
			return code, ErrCodeInUse
		}
		// Stale claim: the previous reservation was released or expired.
		code.ReservationId = reservationId
		code.ReservedAt = now
		database.SaveInviteCode(code)
		code.PopulateStateText()
		return code, nil
	case models.InviteCodeUsed:
		return code, ErrCodeUsed
	case models.InviteCodeRevoked:
		return code, ErrCodeRevoked
	default:
		return code, ErrCodeNotFound
	}
}

// RedeemByReservation marks the code bound to the given reservation as used.
// It is called after a file submission completed successfully.
func RedeemByReservation(requestId, reservationId string) (models.InviteCode, bool) {
	mu := lockForRequest(requestId)
	mu.Lock()
	defer mu.Unlock()

	for _, code := range database.GetInviteCodesByRequest(requestId) {
		if code.State == models.InviteCodeReserved && code.ReservationId == reservationId {
			code.State = models.InviteCodeUsed
			code.UsedAt = time.Now().Unix()
			code.ReservationId = ""
			code.ReservedAt = 0
			database.SaveInviteCode(code)
			code.PopulateStateText()
			return code, true
		}
	}
	return models.InviteCode{}, false
}

// ReleaseByReservation returns the code bound to the given reservation to the
// unused state. Called when a reservation is explicitly cancelled, a completion
// fails or the reservation times out. No-op if the code is not in the
// reserved state for this reservation (e.g. already redeemed).
func ReleaseByReservation(requestId, reservationId string) {
	mu := lockForRequest(requestId)
	mu.Lock()
	defer mu.Unlock()

	for _, code := range database.GetInviteCodesByRequest(requestId) {
		if code.State == models.InviteCodeReserved && code.ReservationId == reservationId {
			code.State = models.InviteCodeUnused
			code.ReservationId = ""
			code.ReservedAt = 0
			database.SaveInviteCode(code)
			return
		}
	}
}

// Revoke revokes an unused code identified by its internal ID (codeId) or by
// its secret (identifier). Codes that are reserved, used or already revoked
// cannot be revoked.
func Revoke(requestId, codeId, secret string) (models.InviteCode, error) {
	mu := lockForRequest(requestId)
	mu.Lock()
	defer mu.Unlock()

	var code models.InviteCode
	var ok bool
	if codeId != "" {
		code, ok = database.GetInviteCode(requestId, codeId)
	} else if secret != "" {
		code, ok = database.GetInviteCodeBySecret(requestId, NormalizeSecret(secret))
	} else {
		return models.InviteCode{}, ErrMissingIdentifier
	}
	if !ok {
		return models.InviteCode{}, ErrCodeNotFound
	}
	if code.State != models.InviteCodeUnused {
		return code, ErrRevokeOnlyUnused
	}
	code.State = models.InviteCodeRevoked
	code.RevokedAt = time.Now().Unix()
	database.SaveInviteCode(code)
	code.PopulateStateText()
	return code, nil
}

// StartReaper starts the background loop that releases code claims whose
// chunk reservation is no longer active. It is safe to call multiple times.
func StartReaper() {
	reaperOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(reaperInterval)
			defer ticker.Stop()
			for range ticker.C {
				ReapStaleClaims()
			}
		}()
	})
}

// ReapStaleClaims releases all reserved codes whose bound reservation is gone
// or expired. It is exported for tests that want deterministic cleanup.
func ReapStaleClaims() {
	for _, request := range database.GetAllFileRequests() {
		for _, code := range database.GetInviteCodesByRequest(request.Id) {
			if code.State != models.InviteCodeReserved {
				continue
			}
			if code.ReservationId != "" && chunkreservation.IsActive(request.Id, code.ReservationId) {
				continue
			}
			ReleaseByReservation(request.Id, code.ReservationId)
		}
	}
}
