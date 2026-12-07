package models

// UploadParameters is used to set parameters for a new upload
type UploadParameters struct {
	UserId              int
	AllowedDownloads    int
	Expiry              int
	MaxMemory           int
	ExpiryTimestamp     int64
	RealSize            int64
	UnlimitedDownload   bool
	UnlimitedTime       bool
	IsEndToEndEncrypted bool
	Password            string
	ExternalUrl         string
	FileRequestId       string
	// ClientSha256 is an optional hex-encoded SHA-256 checksum of the complete
	// file as computed by the client. When set, the server verifies the actual
	// assembled bytes against it before the upload is published. An empty string
	// disables the check, which keeps legacy clients without a declaration working.
	ClientSha256 string
}
