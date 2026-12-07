package downloadlease

import "github.com/forceu/gokapi/internal/configuration/database"

// dbQuotaStore adapts the global database to the QuotaStore interface.
type dbQuotaStore struct{}

// NewDbQuotaStore returns a QuotaStore backed by the configured Gokapi
// database. It is mainly intended for tests that simulate a process restart
// by creating a fresh lease manager over the same durable database.
func NewDbQuotaStore() QuotaStore {
	return dbQuotaStore{}
}

func (dbQuotaStore) TryConsumeDownload(fileId string) bool {
	return database.TryConsumeDownload(fileId)
}

func (dbQuotaStore) RefundDownload(fileId string) {
	database.RefundDownload(fileId)
}
