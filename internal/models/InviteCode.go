package models

// InviteCodeState is the lifecycle state of a one-time upload invitation code
type InviteCodeState int

const (
	// InviteCodeUnused is a code that has been created and not used yet.
	// It can still be revoked by the owner.
	InviteCodeUnused InviteCodeState = 0
	// InviteCodeReserved is a code that has been claimed by an in-progress
	// chunk upload. The corresponding file slot is temporarily reserved as
	// well. The code returns to Unused if the upload fails, is cancelled or
	// the reservation times out.
	InviteCodeReserved InviteCodeState = 1
	// InviteCodeUsed is a code for which a submission has completed successfully.
	// This is a terminal state: the code can never be used again.
	InviteCodeUsed InviteCodeState = 2
	// InviteCodeRevoked is a code that the owner revoked while it was unused.
	// This is a terminal state.
	InviteCodeRevoked InviteCodeState = 3
)

// InviteCode is a single one-time invitation code for a FileRequest.
// A request without any InviteCode rows keeps working with the original
// public link and API key (backwards compatibility).
type InviteCode struct {
	Id            string          `json:"id" redis:"Id"`                                 // Internal ID of the code
	RequestId     string          `json:"requestid" redis:"RequestId"`                   // The FileRequest the code belongs to
	Code          string          `json:"code" redis:"Code"`                             // The secret code presented by the uploader
	State         InviteCodeState `json:"state" redis:"State"`                           // Current lifecycle state
	ReservationId string          `json:"reservationid,omitempty" redis:"ReservationId"` // Chunk reservation UUID while Reserved
	CreatedAt     int64           `json:"createdat" redis:"CreatedAt"`                   // Creation timestamp
	ReservedAt    int64           `json:"reservedat,omitempty" redis:"ReservedAt"`       // Timestamp the code was claimed
	UsedAt        int64           `json:"usedat,omitempty" redis:"UsedAt"`               // Timestamp the submission completed
	RevokedAt     int64           `json:"revokedat,omitempty" redis:"RevokedAt"`         // Timestamp the code was revoked
	StateText     string          `json:"statetext,omitempty" redis:"-"`                 // Human-readable state, populated for API output
}

// StateString returns the stable machine-readable name of the state
func (c InviteCode) StateString() string {
	switch c.State {
	case InviteCodeUnused:
		return "unused"
	case InviteCodeReserved:
		return "reserved"
	case InviteCodeUsed:
		return "used"
	case InviteCodeRevoked:
		return "revoked"
	default:
		return "unknown"
	}
}

// PopulateStateText fills the StateText field for JSON output
func (c *InviteCode) PopulateStateText() {
	c.StateText = c.StateString()
}

// IsTerminal returns true if the code can no longer change state
func (c InviteCode) IsTerminal() bool {
	return c.State == InviteCodeUsed || c.State == InviteCodeRevoked
}
