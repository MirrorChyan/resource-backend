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

// summarize takes the newest version of each channel among the platforms, then resolves
// the channels as the latest version does.
func (l *VersionLogic) summarize(rows []LatestVersionInfo) *ResourceSummary {
	if len(rows) == 0 {
		return nil
	}
	channels := make(map[string][]*LatestVersionInfo, 3)
	for i := range rows {
		channels[rows[i].Channel] = append(channels[rows[i].Channel], &rows[i])
	}
	var (
		stable = l.newestOfPlatforms(channels[types.ChannelStable.String()])
		beta   = l.newestOfPlatforms(channels[types.ChannelBeta.String()])
		alpha  = l.newestOfPlatforms(channels[types.ChannelAlpha.String()])
	)
	resolve := func(channel types.Channel) *ChannelVersion {
		v, _ := l.resolveChannel(channel.String(), stable, beta, alpha)
		return toChannelVersion(v)
	}
	return &ResourceSummary{
		Stable: resolve(types.ChannelStable),
		Beta:   resolve(types.ChannelBeta),
		Alpha:  resolve(types.ChannelAlpha),
	}
}

// newestOfPlatforms returns the greatest of the latest versions of the platforms, or the
// one created last when their names do not compare, as names of the stable channel may not.
func (l *VersionLogic) newestOfPlatforms(infos []*LatestVersionInfo) *LatestVersionInfo {
	if len(infos) == 0 {
		return nil
	}
	if v, ok := l.greatestVersion(infos...); ok {
		return v
	}
	return slices.MaxFunc(infos, func(a, b *LatestVersionInfo) int {
		return a.CreatedAt.Compare(b.CreatedAt)
	})
}

func toChannelVersion(info *LatestVersionInfo) *ChannelVersion {
	if info == nil {
		return nil
	}
	return &ChannelVersion{VersionName: info.VersionName, UpdatedAt: info.CreatedAt}
}
