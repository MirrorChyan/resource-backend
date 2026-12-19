package logic

import (
	"archive/zip"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MirrorChyan/resource-backend/internal/cache"
	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/logic/misc"
	"github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/pkg/archiver"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// lzmaFixture is written by Python's zipfile with ZIP_LZMA
const lzmaFixture = "../pkg/archiver/testdata/lzma.zip"

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// writeZipEntry writes a zip of one file app.txt, whose compressed bytes are raw
func writeZipEntry(t *testing.T, dest string, method, flags uint16, raw []byte) {
	t.Helper()
	out, err := os.Create(dest)
	require.NoError(t, err)
	w := zip.NewWriter(out)
	w.RegisterCompressor(method, func(w io.Writer) (io.WriteCloser, error) { return nopWriteCloser{w}, nil })
	fw, err := w.CreateHeader(&zip.FileHeader{Name: "app.txt", Method: method, Flags: flags})
	require.NoError(t, err)
	_, err = fw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, out.Close())
}

func newZipUploadTest(t *testing.T) (*VersionLogic, *ent.Client, model.CreateVersionCallBackParam) {
	t.Helper()
	l, client := newPatchTestLogic(t)
	l.cacheGroup.MultiVersionInfoCache = cache.NewCache[string, *model.MultiVersionInfo](-1, 1024)
	l.cacheGroup.FullUpdateStorageCache = cache.NewCache[string, *model.FullStorage](-1, 1024)
	ctx := context.Background()
	client.Resource.Create().SetID("res").SetName("res").SetDescription("").SaveX(ctx)
	client.Version.Create().SetResourceID("res").SetName("v1").SetNumber(1).SaveX(ctx)
	require.NoError(t, os.MkdirAll(l.storageLogic.OSSDir, 0o755))
	return l, client, model.CreateVersionCallBackParam{
		ResourceID: "res", Name: "v1", OS: "android", Arch: "arm64", Channel: "stable", Key: "app.zip",
	}
}

func TestUploadLZMAZip(t *testing.T) {
	ctx := context.Background()
	l, _, param := newZipUploadTest(t)
	data, err := os.ReadFile(lzmaFixture)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.storageLogic.OSSDir, param.Key), data, 0o644))

	statusKey, err := l.ProcessCreateVersionCallback(ctx, param)
	require.NoError(t, err)
	queued := pendingUploads(t, l)
	require.Len(t, queued, 1)
	require.NoError(t, doHandleCalculatePackageHash(l.logger, l)(ctx, asynq.NewTask(queued[0].Type, queued[0].Payload)))

	status, err := l.GetProcessingStatus(ctx, statusKey)
	require.NoError(t, err)
	require.Equal(t, misc.StatusCompleted, status)
	ver, err := l.versionRepo.GetVersionByName(ctx, "res", "v1")
	require.NoError(t, err)
	stored, err := l.storageLogic.GetFullUpdateStorage(ctx, ver.ID, param.OS, param.Arch)
	require.NoError(t, err)
	hashes, err := l.storageLogic.GetFileHashes(ctx, stored.ID)
	require.NoError(t, err)
	require.Contains(t, hashes, filepath.FromSlash("glossary/ja-zh.json"))
	require.Contains(t, hashes, "deflated.txt")
}

// a zip the task cannot unpack is turned down by the callback, before anything is held
// or saved for it
func TestCallbackRejectsUnreadableZip(t *testing.T) {
	for _, c := range []struct {
		name          string
		method, flags uint16
		want          string
		hint          bool
	}{
		{"bzip2", 12, 0, "app.txt: compression method 12", true},
		{"lzma header", archiver.ZipLZMA, 2, "lzma header", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			l, client, param := newZipUploadTest(t)
			writeZipEntry(t, filepath.Join(l.storageLogic.OSSDir, param.Key), c.method, c.flags, []byte("data"))

			_, err := l.ProcessCreateVersionCallback(ctx, param)
			var e *errs.Error
			require.ErrorAs(t, err, &e)
			require.Equal(t, http.StatusBadRequest, e.HTTPCode())
			require.Contains(t, e.Message(), c.want)
			// the hint suits an unsupported compression only, not a broken archive
			require.Equal(t, c.hint, strings.Contains(e.Message(), "compress its files with deflate"), e.Message())

			keys, err := l.rdb.Keys(ctx, "*").Result()
			require.NoError(t, err)
			require.Empty(t, keys, "nothing is queued, and the version is free for a corrected upload")
			require.Zero(t, client.ResourcePlatformConfig.Query().CountX(ctx), "the platform is not pinned")
		})
	}
}

// should a zip get past the callback and fail to unpack, its upload fails at once rather
// than staying pending through retries that cannot help
func TestStorageTaskSkipsRetryOfUnreadableZip(t *testing.T) {
	ctx := context.Background()
	l, _, param := newZipUploadTest(t)
	source := filepath.Join(l.storageLogic.OSSDir, param.Key)
	data, err := os.ReadFile(lzmaFixture)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(source, data, 0o644))
	statusKey, err := l.ProcessCreateVersionCallback(ctx, param)
	require.NoError(t, err)
	queued := pendingUploads(t, l)
	require.Len(t, queued, 1)

	writeZipEntry(t, source, 12, 0, []byte("data"))
	err = doHandleCalculatePackageHash(l.logger, l)(ctx, asynq.NewTask(queued[0].Type, queued[0].Payload))
	require.ErrorIs(t, err, zip.ErrAlgorithm)
	require.ErrorIs(t, err, asynq.SkipRetry)

	// out of a worker the task has no retries left anyway, so a failure is final with or
	// without SkipRetry: the status shows only that the upload is freed
	status, err := l.GetProcessingStatus(ctx, statusKey)
	require.NoError(t, err)
	require.Equal(t, misc.StatusFailed, status)
}
