package logic

import (
	"context"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"

	. "github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
)

// summaryConcurrency bounds the resources whose summary is queried at once.
const summaryConcurrency = 4

// GetResourceSummaries returns the summary of each resource that is served and has a
// version, keyed by the id as requested. Unlike the latest version of a client, it
// records nothing.
func (l *VersionLogic) GetResourceSummaries(ctx context.Context, ids []string) (map[string]*ResourceSummary, error) {
	var (
		mu     sync.Mutex
		result = make(map[string]*ResourceSummary, len(ids))
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(summaryConcurrency)
	for _, id := range ids {
		g.Go(func() error {
			s, err := l.getResourceSummary(gctx, id)
			if err != nil || s == nil {
				return err
			}
			mu.Lock()
			result[id] = s
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return result, nil
}

// getResourceSummary returns nil for a resource that does not exist, is banned or has no
// version. The ban is read before the cache, as the latest version reads it, so that it
// shows at once; it is not counted as a refused request, the resource was not asked for.
func (l *VersionLogic) getResourceSummary(ctx context.Context, id string) (*ResourceSummary, error) {
	res, err := l.resourceLogic.servingInfo(ctx, id)
	if err != nil {
		return nil, err
	}
	if res == nil || res.BannedAt != nil {
		return nil, nil
	}

	key := l.cacheGroup.GetCacheKey(id)
	val, err := l.cacheGroup.ResourceSummaryCache.ComputeIfAbsent(key, func() (*ResourceSummary, error) {
		rows, err := l.rawQuery.GetPlatformLatestVersions(id)
		if err != nil {
			return nil, err
		}
		return l.summarize(rows), nil
	})
	if err != nil {
		return nil, err
	}
	return *val, nil
}

// summarize resolves the channels of each platform as the latest version does, then takes
// the newest version of each channel among the platforms.
func (l *VersionLogic) summarize(rows []LatestVersionInfo) *ResourceSummary {
	if len(rows) == 0 {
		return nil
	}
	// the channels of each platform, in the order of the rows: of two names that compare
	// equal the first is taken, which is to be the same one each time
	var (
		platforms []map[string]*LatestVersionInfo
		index     = make(map[Platform]int)
	)
	for i := range rows {
		p := Platform{OS: rows[i].OS, Arch: rows[i].Arch}
		n, ok := index[p]
		if !ok {
			n = len(platforms)
			index[p] = n
			platforms = append(platforms, make(map[string]*LatestVersionInfo, 3))
		}
		platforms[n][rows[i].Channel] = &rows[i]
	}
	resolve := func(channel types.Channel) *ChannelVersion {
		var infos []*LatestVersionInfo
		for _, own := range platforms {
			v, _ := l.resolveChannel(channel.String(),
				own[types.ChannelStable.String()],
				own[types.ChannelBeta.String()],
				own[types.ChannelAlpha.String()],
			)
			if v != nil {
				infos = append(infos, v)
			}
		}
		return l.newestOfPlatforms(infos)
	}
	return &ResourceSummary{
		Stable: resolve(types.ChannelStable),
		Beta:   resolve(types.ChannelBeta),
		Alpha:  resolve(types.ChannelAlpha),
	}
}

// newestOfPlatforms returns the greatest of the versions the platforms serve, or the one
// created last when their names do not compare, as names of the stable channel may not. It
// is dated by its last package to be stored, which a republish stores again.
func (l *VersionLogic) newestOfPlatforms(infos []*LatestVersionInfo) *ChannelVersion {
	if len(infos) == 0 {
		return nil
	}
	newest, ok := l.greatestVersion(infos...)
	if !ok {
		newest = slices.MaxFunc(infos, func(a, b *LatestVersionInfo) int {
			return a.CreatedAt.Compare(b.CreatedAt)
		})
	}
	at := newest.StoredAt
	for _, info := range infos {
		if info.VersionName == newest.VersionName && info.StoredAt.After(at) {
			at = info.StoredAt
		}
	}
	return &ChannelVersion{VersionName: newest.VersionName, UpdatedAt: at}
}
