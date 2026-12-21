package logic

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/MirrorChyan/resource-backend/internal/cache"
	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/ent/storage"
	"github.com/MirrorChyan/resource-backend/internal/ent/version"
	"github.com/MirrorChyan/resource-backend/internal/logic/misc"
	"github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/MirrorChyan/resource-backend/internal/pkg/vercomp"
	"github.com/MirrorChyan/resource-backend/internal/repo"
)

// newServingTestLogic returns a logic that serves latest versions, and resource res
// without a version.
func newServingTestLogic(t *testing.T) (*VersionLogic, *ent.Client, *ent.Resource) {
	t.Helper()
	l, client := newPatchTestLogic(t)
	l.rawQuery = repo.NewRawQuery(l.repo)
	l.comparator = vercomp.NewComparator()
	l.cacheGroup.MultiVersionInfoCache = cache.NewCache[string, *model.MultiVersionInfo](-1, 1024)
	res := client.Resource.Create().SetID("res").SetName("res").SetDescription("").
		SetUpdateType(types.UpdateFull.String()).SaveX(context.Background())
	return l, client, res
}

// newBanTestLogic returns a logic serving resource res with a stable version v1 for
// windows-amd64.
func newBanTestLogic(t *testing.T) (*VersionLogic, *ent.Client) {
	t.Helper()
	ctx := context.Background()
	l, client, res := newServingTestLogic(t)
	v := client.Version.Create().SetResource(res).SetName("v1").SetNumber(1).
		SetChannel(version.ChannelStable).SaveX(ctx)
	client.Storage.Create().SetVersion(v).SetOs("windows").SetArch("amd64").
		SetUpdateType(storage.UpdateTypeFull).SetPackagePath(filepath.Join(t.TempDir(), "app.zip")).
		SetPackageHashSha256("hash").SetFileSize(1).SaveX(ctx)
	return l, client
}

func TestBannedResourceIsServedAsMissing(t *testing.T) {
	ctx := context.Background()
	l, _ := newBanTestLogic(t)

	_, missing := l.GetMultiLatestVersionInfo(ctx, "missing", "windows", "amd64", "stable")
	require.Equal(t, errs.ErrResourceNotFound, missing)

	// cached before the ban: the ban must not wait for the entry to go
	latest, err := l.GetMultiLatestVersionInfo(ctx, "res", "windows", "amd64", "stable")
	require.NoError(t, err)
	require.Equal(t, "v1", latest.VersionName)

	_, err = l.resourceLogic.Ban(ctx, "res", "abuse")
	require.NoError(t, err)

	hits := testutil.ToFloat64(bannedRequests.WithLabelValues("res"))
	_, err = l.GetMultiLatestVersionInfo(ctx, "res", "windows", "amd64", "stable")
	require.Equal(t, missing, err, "a banned resource answers like one that does not exist")
	require.Equal(t, hits+1, testutil.ToFloat64(bannedRequests.WithLabelValues("res")))

	_, err = l.CreatePreSignedUrl(ctx, model.CreateVersionParam{
		ResourceID: "res", Name: "v2", OS: "windows", Arch: "amd64", Channel: "stable", Filename: "app.zip",
	})
	require.Equal(t, errs.ErrResourceNotFound, err)
	_, err = l.ProcessCreateVersionCallback(ctx, model.CreateVersionCallBackParam{
		ResourceID: "res", Name: "v1", OS: "windows", Arch: "amd64", Channel: "stable", Key: "key",
	})
	require.Equal(t, errs.ErrResourceNotFound, err)
	available, err := l.resourceLogic.Available(ctx, "res")
	require.NoError(t, err)
	require.False(t, available)

	_, err = l.resourceLogic.Unban(ctx, "res")
	require.NoError(t, err)
	latest, err = l.GetMultiLatestVersionInfo(ctx, "res", "windows", "amd64", "stable")
	require.NoError(t, err)
	require.Equal(t, "v1", latest.VersionName)
	available, err = l.resourceLogic.Available(ctx, "res")
	require.NoError(t, err)
	require.True(t, available)
}

// A download key issued before the ban is refused like one that has expired.
func TestBannedResourceDownloadKeyIsRefused(t *testing.T) {
	ctx := context.Background()
	l, _ := newBanTestLogic(t)
	info, err := sonic.MarshalString(&model.DistributeInfo{Resource: "res", Version: "v1", Filesize: 1, RelPath: "app.zip"})
	require.NoError(t, err)
	require.NoError(t, l.rdb.Set(ctx, strings.Join([]string{misc.DispensePrefix, "rk"}, ":"), info, time.Minute).Err())

	_, err = l.GetDownloadInfo(ctx, "rk")
	require.NoError(t, err)

	_, err = l.resourceLogic.Ban(ctx, "res", "abuse")
	require.NoError(t, err)
	_, err = l.GetDownloadInfo(ctx, "rk")
	require.ErrorIs(t, err, redis.Nil)
	_, err = l.GetDistributeLocation(ctx, "rk")
	require.ErrorIs(t, err, redis.Nil)
}

// A resource cached as one that does not exist is served once it is created.
func TestCreatedResourceIsNoLongerCachedAsMissing(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newResourceTestLogic(t)

	_, err := l.findUpdateTypeById(ctx, "res")
	require.Equal(t, errs.ErrResourceNotFound, err)

	_, err = l.Create(ctx, model.CreateResourceParam{ID: "res", Name: "res", UpdateType: types.UpdateFull.String()})
	require.NoError(t, err)
	ut, err := l.findUpdateTypeById(ctx, "res")
	require.NoError(t, err)
	require.Equal(t, types.UpdateFull, ut)
}

func TestBanKeepsItsTimeAndTakesEffectAtOnce(t *testing.T) {
	ctx := context.Background()
	l, client, _ := newResourceTestLogic(t)
	client.Resource.Create().SetID("res").SetName("res").SetDescription("").
		SetUpdateType(types.UpdateIncremental.String()).SaveX(ctx)

	// cached as not banned before the ban
	banned, err := l.IsBanned(ctx, "res")
	require.NoError(t, err)
	require.False(t, banned)

	first, err := l.Ban(ctx, "res", "abuse")
	require.NoError(t, err)
	require.Equal(t, model.ResourceBanState{}, first.Before)
	require.True(t, first.After.Banned)
	require.Equal(t, "abuse", first.After.Reason)
	banned, err = l.IsBanned(ctx, "res")
	require.NoError(t, err)
	require.True(t, banned)
	// the update type is still served from the same entry
	ut, err := l.findUpdateTypeById(ctx, "res")
	require.NoError(t, err)
	require.Equal(t, types.UpdateIncremental, ut)

	second, err := l.Ban(ctx, "res", "still abusing")
	require.NoError(t, err)
	require.True(t, second.Before.Banned)
	require.Equal(t, "still abusing", second.After.Reason)
	require.WithinDuration(t, *first.After.BannedAt, *second.After.BannedAt, time.Second)

	lifted, err := l.Unban(ctx, "res")
	require.NoError(t, err)
	require.True(t, lifted.Before.Banned)
	require.Equal(t, "still abusing", lifted.Before.Reason)
	require.Equal(t, model.ResourceBanState{}, lifted.After)
	banned, err = l.IsBanned(ctx, "res")
	require.NoError(t, err)
	require.False(t, banned)

	again, err := l.Unban(ctx, "res")
	require.NoError(t, err)
	require.Equal(t, model.ResourceBanState{}, again.Before)

	banned, err = l.IsBanned(ctx, "missing")
	require.NoError(t, err)
	require.False(t, banned)
	_, err = l.findUpdateTypeById(ctx, "missing")
	require.Equal(t, errs.ErrResourceNotFound, err)
	_, err = l.Ban(ctx, "missing", "abuse")
	require.Equal(t, errs.ErrResourceNotFound, err)
	_, err = l.Unban(ctx, "missing")
	require.Equal(t, errs.ErrResourceNotFound, err)
}
