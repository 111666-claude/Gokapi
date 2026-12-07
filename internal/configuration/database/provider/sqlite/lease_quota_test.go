//go:build test

package sqlite

import (
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// TestTryConsumeAndRefundDownload verifies the atomic quota occupation and
// refund primitives that back download leases, including the no-over-issuance
// guarantee when the counter reaches zero.
func TestTryConsumeAndRefundDownload(t *testing.T) {
	provider, err := New(models.DbConnection{
		HostUrl: "./test/lease_quota/gokapi.sqlite",
		Type:    0,
	})
	test.IsNil(t, err)
	defer provider.Close()

	const fileId = "lease-quota-file"
	provider.SaveMetaData(models.File{
		Id:                 fileId,
		Name:               "lease-quota.bin",
		SHA1:               "lease-quota-sha",
		SizeBytes:          1024,
		DownloadsRemaining: 2,
		DownloadCount:      0,
		UnlimitedDownloads: false,
		UnlimitedTime:      true,
	})

	test.IsEqualBool(t, provider.TryConsumeDownload(fileId), true)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 1)
	file, ok := provider.GetMetaDataById(fileId)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, file.DownloadCount, 1)

	test.IsEqualBool(t, provider.TryConsumeDownload(fileId), true)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 0)
	file, _ = provider.GetMetaDataById(fileId)
	test.IsEqualInt(t, file.DownloadCount, 2)

	// No quota left: the conditional update must not consume or go negative.
	test.IsEqualBool(t, provider.TryConsumeDownload(fileId), false)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 0)
	file, _ = provider.GetMetaDataById(fileId)
	test.IsEqualInt(t, file.DownloadCount, 2)

	// Refund of an expired incomplete lease restores exactly one quota.
	provider.RefundDownload(fileId)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 1)
	file, _ = provider.GetMetaDataById(fileId)
	test.IsEqualInt(t, file.DownloadCount, 2)

	// The refunded quota can be consumed again by a new logical download.
	test.IsEqualBool(t, provider.TryConsumeDownload(fileId), true)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 0)

	// Unknown file id behaves like no quota.
	test.IsEqualBool(t, provider.TryConsumeDownload("does-not-exist"), false)
}

// TestTryConsumeDownloadUnlimited verifies that the conditional consume never
// touches unlimited-download files (the lease path does not call it for them,
// but the SQL guard must be safe).
func TestTryConsumeDownloadUnlimited(t *testing.T) {
	provider, err := New(models.DbConnection{
		HostUrl: "./test/lease_quota_unlimited/gokapi.sqlite",
		Type:    0,
	})
	test.IsNil(t, err)
	defer provider.Close()

	const fileId = "lease-quota-unlimited"
	provider.SaveMetaData(models.File{
		Id:                 fileId,
		Name:               "unlimited.bin",
		DownloadsRemaining: 0,
		DownloadCount:      0,
		UnlimitedDownloads: true,
		UnlimitedTime:      true,
	})
	test.IsEqualBool(t, provider.TryConsumeDownload(fileId), false)
	file, ok := provider.GetMetaDataById(fileId)
	test.IsEqualBool(t, ok, true)
	test.IsEqualInt(t, file.DownloadCount, 0)
}
