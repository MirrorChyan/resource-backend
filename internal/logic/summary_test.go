package logic

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/ent/storage"
	"github.com/MirrorChyan/resource-backend/internal/ent/version"
	"github.com/MirrorChyan/resource-backend/internal/model"
)

var summaryEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

type summaryFixture struct {
	t      *testing.T
	l      *VersionLogic
	client *ent.Client
	res    *ent.Resource
}

func newSummaryFixture(t *testing.T) *summaryFixture {
	t.Helper()
	l, client, res := newServingTestLogic(t)
	return &summaryFixture{t: t, l: l, client: client, res: res}
}

// version creates a version released day days after the epoch.
func (f *summaryFixture) version(channel version.Channel, name string, day int) *ent.Version {
	return f.client.Version.Create().SetResource(f.res).SetName(name).SetNumber(uint64(day)).
		SetChannel(channel).SetCreatedAt(summaryEpoch.AddDate(0, 0, day)).SaveX(context.Background())
}

// store adds a package of the version for the platform, stored day days after the epoch.
func (f *summaryFixture) store(v *ent.Version, os string, updateType storage.UpdateType, day int) {
	f.client.Storage.Create().SetVersion(v).SetOs(os).SetArch("amd64").
		SetUpdateType(updateType).SetPackagePath(f.t.TempDir()).SetPackageHashSha256("hash").
		SetFileSize(1).SetCreatedAt(summaryEpoch.AddDate(0, 0, day)).SaveX(context.Background())
}

func (f *summaryFixture) summary() *model.ResourceSummary {
	f.t.Helper()
	got, err := f.l.GetResourceSummaries(context.Background(), []string{"res"})
	require.NoError(f.t, err)
	return got["res"]
}

func channelVersion(name string, day int) *model.ChannelVersion {
	return &model.ChannelVersion{VersionName: name, UpdatedAt: summaryEpoch.AddDate(0, 0, day)}
}

func requireSummary(t *testing.T, want, got *model.ResourceSummary) {
	t.Helper()
	require.NotNil(t, got)
	for _, c := range []struct {
		name      string
		want, got *model.ChannelVersion
	}{{"stable", want.Stable, got.Stable}, {"beta", want.Beta, got.Beta}, {"alpha", want.Alpha, got.Alpha}} {
		if c.want == nil {
			require.Nil(t, c.got, c.name)
			continue
		}
		require.NotNil(t, c.got, c.name)
		require.Equal(t, c.want.VersionName, c.got.VersionName, c.name)
		require.True(t, c.want.UpdatedAt.Equal(c.got.UpdatedAt), "%s released at %s", c.name, c.got.UpdatedAt)
	}
}

// Each channel gets the greatest version any platform serves, even when another platform
// stored an older one later; a channel without a version of its own gets the one of the
// more stable channel, as the latest version does.
func TestSummaryTakesTheGreatestVersionOfThePlatforms(t *testing.T) {
	f := newSummaryFixture(t)
	v110 := f.version(version.ChannelStable, "v1.1.0", 2)
	f.store(v110, "windows", storage.UpdateTypeFull, 2)
	v100 := f.version(version.ChannelStable, "v1.0.0", 1)
	f.store(v100, "android", storage.UpdateTypeFull, 3)

	stable := channelVersion("v1.1.0", 2)
	requireSummary(t, &model.ResourceSummary{Stable: stable, Beta: stable, Alpha: stable}, f.summary())
}

// A beta newer than stable is the beta and alpha channels' version; one older than stable
// is not.
func TestSummaryResolvesTheChannels(t *testing.T) {
	f := newSummaryFixture(t)
	f.store(f.version(version.ChannelStable, "v1.1.0", 2), "windows", storage.UpdateTypeFull, 2)
	f.store(f.version(version.ChannelBeta, "v1.0.0-beta.1", 1), "windows", storage.UpdateTypeFull, 1)
	stable := channelVersion("v1.1.0", 2)
	requireSummary(t, &model.ResourceSummary{Stable: stable, Beta: stable, Alpha: stable}, f.summary())

	f.store(f.version(version.ChannelBeta, "v1.2.0-beta.1", 3), "windows", storage.UpdateTypeFull, 3)
	f.l.doPostCreateResources("res")
	beta := channelVersion("v1.2.0-beta.1", 3)
	requireSummary(t, &model.ResourceSummary{Stable: stable, Beta: beta, Alpha: beta}, f.summary())
}

// Only full packages count, as for the latest version: a version with an incremental
// package alone is not served to a new install.
func TestSummaryCountsFullPackagesOnly(t *testing.T) {
	f := newSummaryFixture(t)
	f.store(f.version(version.ChannelStable, "v1.0.0", 1), "windows", storage.UpdateTypeFull, 1)
	f.store(f.version(version.ChannelStable, "v1.1.0", 2), "windows", storage.UpdateTypeIncremental, 2)

	stable := channelVersion("v1.0.0", 1)
	requireSummary(t, &model.ResourceSummary{Stable: stable, Beta: stable, Alpha: stable}, f.summary())
}

// Stable names that do not compare fall back to the version created last.
func TestSummaryOfNamesThatDoNotCompare(t *testing.T) {
	f := newSummaryFixture(t)
	f.store(f.version(version.ChannelStable, "build-b", 2), "windows", storage.UpdateTypeFull, 2)
	f.store(f.version(version.ChannelStable, "build-a", 1), "android", storage.UpdateTypeFull, 3)

	stable := channelVersion("build-b", 2)
	requireSummary(t, &model.ResourceSummary{Stable: stable, Beta: stable, Alpha: stable}, f.summary())
}

// A new version shows once its package is stored, the summary cached before it included.
func TestSummaryShowsANewVersion(t *testing.T) {
	f := newSummaryFixture(t)
	require.Nil(t, f.summary(), "a resource without a version is left out")

	f.store(f.version(version.ChannelStable, "v1.0.0", 1), "windows", storage.UpdateTypeFull, 1)
	require.Nil(t, f.summary(), "cached until a package is stored")
	f.l.doPostCreateResources("res")
	stable := channelVersion("v1.0.0", 1)
	requireSummary(t, &model.ResourceSummary{Stable: stable, Beta: stable, Alpha: stable}, f.summary())
}

// Resources that do not exist or are banned are left out, the ban without waiting for the
// cache and without counting as a refused request.
func TestSummaryLeavesOutResourcesThatAreNotServed(t *testing.T) {
	ctx := context.Background()
	f := newSummaryFixture(t)
	f.store(f.version(version.ChannelStable, "v1.0.0", 1), "windows", storage.UpdateTypeFull, 1)

	got, err := f.l.GetResourceSummaries(ctx, []string{"res", "missing"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got["res"])

	_, err = f.l.resourceLogic.Ban(ctx, "res", "abuse")
	require.NoError(t, err)
	got, err = f.l.GetResourceSummaries(ctx, []string{"res", "missing"})
	require.NoError(t, err)
	require.Empty(t, got)
}

// The latest version resolves the channels as the summary does, from the same function.
func TestLatestVersionResolvesTheChannels(t *testing.T) {
	ctx := context.Background()
	f := newSummaryFixture(t)
	latest := func(channel string) string {
		t.Helper()
		v, err := f.l.GetMultiLatestVersionInfo(ctx, "res", "windows", "amd64", channel)
		require.NoError(t, err)
		return v.VersionName
	}
	f.store(f.version(version.ChannelStable, "v1.1.0", 2), "windows", storage.UpdateTypeFull, 2)
	f.store(f.version(version.ChannelBeta, "v1.0.0-beta.1", 1), "windows", storage.UpdateTypeFull, 1)
	require.Equal(t, "v1.1.0", latest("beta"), "a beta older than stable is not served")
	require.Equal(t, "v1.1.0", latest("alpha"))

	f.store(f.version(version.ChannelBeta, "v1.2.0-beta.1", 3), "windows", storage.UpdateTypeFull, 3)
	f.l.doPostCreateResources("res")
	require.Equal(t, "v1.1.0", latest("stable"))
	require.Equal(t, "v1.2.0-beta.1", latest("beta"))
	require.Equal(t, "v1.2.0-beta.1", latest("alpha"))
}

// A beta whose name does not compare with stable's gets its own version.
func TestLatestBetaOfAStableNameThatDoesNotCompare(t *testing.T) {
	f := newSummaryFixture(t)
	f.store(f.version(version.ChannelStable, "build-a", 2), "windows", storage.UpdateTypeFull, 2)
	f.store(f.version(version.ChannelBeta, "v1.0.0-beta.1", 1), "windows", storage.UpdateTypeFull, 1)

	v, err := f.l.GetMultiLatestVersionInfo(context.Background(), "res", "windows", "amd64", "beta")
	require.NoError(t, err)
	require.Equal(t, "v1.0.0-beta.1", v.VersionName)
	requireSummary(t, &model.ResourceSummary{
		Stable: channelVersion("build-a", 2),
		Beta:   channelVersion("v1.0.0-beta.1", 1),
	}, f.summary())
}

// The channels resolve on each platform before the platforms merge: a channel a client of
// any platform gets a version in is not missing.
func TestSummaryResolvesTheChannelsOfEachPlatform(t *testing.T) {
	f := newSummaryFixture(t)
	f.store(f.version(version.ChannelStable, "build-a", 1), "windows", storage.UpdateTypeFull, 1)
	f.store(f.version(version.ChannelBeta, "v1.0.0-beta.1", 2), "linux", storage.UpdateTypeFull, 2)

	beta := channelVersion("v1.0.0-beta.1", 2)
	requireSummary(t, &model.ResourceSummary{Stable: channelVersion("build-a", 1), Beta: beta, Alpha: beta}, f.summary())
}

// Of names that compare equal, the summary shows the same one each time.
func TestSummaryOfNamesThatCompareEqual(t *testing.T) {
	l, _, _ := newServingTestLogic(t)
	rows := []model.LatestVersionInfo{
		{VersionName: "v1.0.0", Channel: "stable", OS: "windows"},
		{VersionName: "1.0.0", Channel: "stable", OS: "linux"},
		{VersionName: "v1.0.0", Channel: "stable", OS: "android"},
	}
	for range 50 {
		require.Equal(t, "v1.0.0", l.summarize(rows).Stable.VersionName)
	}
}

// A republished version is dated by its republish, not by when it was created.
func TestSummaryDatesARepublishedVersion(t *testing.T) {
	f := newSummaryFixture(t)
	f.store(f.version(version.ChannelStable, "v1.0.0", 1), "windows", storage.UpdateTypeFull, 9)

	stable := channelVersion("v1.0.0", 9)
	requireSummary(t, &model.ResourceSummary{Stable: stable, Beta: stable, Alpha: stable}, f.summary())
}
