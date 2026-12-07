package models

import "fmt"

// ErrFileNotFound is returned by atomic tag updates when a target file does not exist.
// The missing file id is embedded for error reporting.
type ErrFileNotFound struct {
	FileId string
}

func (e *ErrFileNotFound) Error() string {
	return fmt.Sprintf("file not found: %s", e.FileId)
}

// ErrVersionMismatch is returned by atomic tag updates when the stored version of a file no
// longer matches the version the client based its modification on. The caller must re-read
// the file and retry.
type ErrVersionMismatch struct {
	FileId string
}

func (e *ErrVersionMismatch) Error() string {
	return fmt.Sprintf("version mismatch for file: %s", e.FileId)
}
