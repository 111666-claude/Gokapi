package models

// MaxTransferRecordsPerFile is the maximum number of successful transfer records
// kept per file. Older records are removed once the limit is exceeded.
const MaxTransferRecordsPerFile = 50

// TransferRecord contains the audit data of a single successful (part of a)
// download. Range requests are accounted per HTTP response, so one logical
// download can produce several records.
type TransferRecord struct {
	Id            string `json:"Id" redis:"Id"`                       // Unique request ID of the transfer, also returned to the client as header
	FileId        string `json:"FileId" redis:"FileId"`               // The internal ID of the downloaded file
	Timestamp     int64  `json:"Timestamp" redis:"Timestamp"`         // UTC timestamp when the response completed
	BytesSent     int64  `json:"BytesSent" redis:"BytesSent"`         // Number of bytes that were actually written to the client
	HttpStatus    int    `json:"HttpStatus" redis:"HttpStatus"`       // The HTTP status code of the response (200 or 206)
	ClientId      string `json:"ClientId" redis:"ClientId"`           // Anonymised, non-reversible identifier of the requesting client
	ContentRange  string `json:"ContentRange" redis:"ContentRange"`   // The byte range that was served, empty for full responses
}

// TransferRecordOutput is the JSON representation returned to the file owner.
// It never contains the raw client IP address.
type TransferRecordOutput struct {
	Id           string `json:"Id"`
	Timestamp    int64  `json:"Timestamp"`
	BytesSent    int64  `json:"BytesSent"`
	HttpStatus   int    `json:"HttpStatus"`
	ClientId     string `json:"ClientId"`
	ContentRange string `json:"ContentRange"`
}

// ToOutput converts the database model into the public output model
func (r TransferRecord) ToOutput() TransferRecordOutput {
	return TransferRecordOutput{
		Id:           r.Id,
		Timestamp:    r.Timestamp,
		BytesSent:    r.BytesSent,
		HttpStatus:   r.HttpStatus,
		ClientId:     r.ClientId,
		ContentRange: r.ContentRange,
	}
}
