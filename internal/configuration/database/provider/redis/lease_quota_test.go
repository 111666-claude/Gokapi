package redis

import (
	"testing"

	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// TestTryConsumeAndRefundDownload verifies the Lua-based atomic quota
// occupation and refund against miniredis.
func TestTryConsumeAndRefundDownload(t *testing.T) {
	provider, err := New(models.DbConnection{
		RedisPrefix: "leasequota_",
		HostUrl:     "127.0.0.1:16379",
		Type:        1,
	})
	test.IsNil(t, err)
	defer provider.Close()

	const fileId = "lease-quota-redis-file"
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

	// No quota left: the Lua guard must reject and never go negative.
	test.IsEqualBool(t, provider.TryConsumeDownload(fileId), false)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 0)
	file, _ = provider.GetMetaDataById(fileId)
	test.IsEqualInt(t, file.DownloadCount, 2)

	provider.RefundDownload(fileId)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 1)
	test.IsEqualBool(t, provider.TryConsumeDownload(fileId), true)
	test.IsEqualInt(t, provider.GetDownloadsRemaining(fileId), 0)

	test.IsEqualBool(t, provider.TryConsumeDownload("does-not-exist"), false)
}
