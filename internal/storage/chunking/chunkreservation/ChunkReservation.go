package chunkreservation

import (
	"errors"
	"sync"
	"time"

	"github.com/forceu/gokapi/internal/helper"
)

var reservedChunks = make(map[string]map[string]reservation)
var reservationMutex sync.RWMutex
var runGcOnce = sync.Once{}

const timeReservationWithoutUpload = 4 * 60
const timeReservationWithUpload = 23 * 60 * 60

// ErrorCapacityExceeded is returned when a new reservation does not fit within
// the cumulative byte budget of the file request.
var ErrorCapacityExceeded = errors.New("cumulative size limit of the file request would be exceeded")

type reservation struct {
	Uuid          string
	Expiry        int64
	ReservedBytes int64
}

// GetCount returns the number of chunks reserved for the given file request
func GetCount(id string) int {
	reservationMutex.RLock()
	defer reservationMutex.RUnlock()
	length := len(reservedChunks[id])
	return length
}

// GetReservedBytes returns the total number of bytes currently reserved
// for the given file request.
func GetReservedBytes(id string) int64 {
	reservationMutex.RLock()
	defer reservationMutex.RUnlock()
	var result int64
	for _, chunk := range reservedChunks[id] {
		result += chunk.ReservedBytes
	}
	return result
}

// New creates a new chunk reservation without reserving any byte capacity.
// Deprecated: use NewWithCapacity for uploads that count towards a cumulative
// size limit. Kept for callers that only need a count-based reservation.
func New(id string) string {
	uuid, _ := NewWithCapacity(id, 0, 0, 0)
	return uuid
}

// NewWithCapacity atomically creates a new chunk reservation and reserves
// requestedBytes of the file request's cumulative byte budget. usedBytes is
// the size of all finalised uploads and maxTotalBytes is the cumulative
// budget; a maxTotalBytes of 0 means that no cumulative limit exists.
// It returns ErrorCapacityExceeded without creating a reservation if the
// finalised usage plus existing reservations and the new reservation would
// exceed the budget.
func NewWithCapacity(id string, usedBytes, requestedBytes int64, maxTotalBytes int64) (string, error) {
	if requestedBytes < 0 {
		return "", errors.New("requested byte capacity cannot be negative")
	}
	if usedBytes < 0 {
		return "", errors.New("used byte capacity cannot be negative")
	}
	reservationMutex.Lock()
	defer reservationMutex.Unlock()

	if maxTotalBytes != 0 {
		var alreadyReserved int64
		for _, chunk := range reservedChunks[id] {
			alreadyReserved += chunk.ReservedBytes
		}
		if usedBytes+alreadyReserved+requestedBytes > maxTotalBytes {
			return "", ErrorCapacityExceeded
		}
	}

	uuid := helper.GenerateRandomString(32)
	if reservedChunks[id] == nil {
		reservedChunks[id] = make(map[string]reservation)
	}
	reservedChunks[id][uuid] = reservation{
		Uuid:          uuid,
		Expiry:        time.Now().Unix() + timeReservationWithoutUpload,
		ReservedBytes: requestedBytes,
	}

	runGcOnce.Do(func() { go cleanUp(true) })
	return uuid, nil
}

// SetComplete marks a chunk as complete or cancelled and releases its
// reserved byte capacity.
func SetComplete(id, uuid string) {
	reservationMutex.Lock()
	delete(reservedChunks[id], uuid)
	reservationMutex.Unlock()
}

// GetReservedBytesForUuid returns the byte capacity reserved by a single
// reservation, or 0 if no reservation exists for the given uuid.
func GetReservedBytesForUuid(id, uuid string) int64 {
	reservationMutex.RLock()
	defer reservationMutex.RUnlock()
	return reservedChunks[id][uuid].ReservedBytes
}

// SetUploading marks a chunk as uploading and extends the reservation time
func SetUploading(id string, uuid string) bool {
	reservationMutex.Lock()
	defer reservationMutex.Unlock()

	if reservedChunks[id] == nil {
		return false
	}
	chunk, ok := reservedChunks[id][uuid]
	if !ok {
		return false
	}
	if chunk.Expiry < time.Now().Unix() {
		return false
	}
	chunk.Expiry = time.Now().Unix() + timeReservationWithUpload
	reservedChunks[id][uuid] = chunk
	return true
}

func cleanUp(isPeriodic bool) {
	reservationMutex.Lock()
	for id, chunks := range reservedChunks {
		now := time.Now().Unix()
		for uuid, reservedChunk := range chunks {
			if reservedChunk.Expiry < now {
				delete(reservedChunks[id], uuid)
			}
		}
	}
	reservationMutex.Unlock()

	if isPeriodic {
		go func() {
			time.Sleep(time.Minute * 5)
			cleanUp(true)
		}()
	}
}
