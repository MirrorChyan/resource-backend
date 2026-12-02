package logic

import (
	"context"

	"github.com/MirrorChyan/resource-backend/internal/cache"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"

	. "github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/repo"

	"github.com/MirrorChyan/resource-backend/internal/ent"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// bannedRequests counts the requests refused because their resource is banned.
var bannedRequests = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "resource_banned_requests_total",
	Help: "Requests refused because their resource is banned.",
}, []string{"resource"})

type ResourceLogic struct {
	logger       *zap.Logger
	resourceRepo *repo.Resource
	platformRepo *repo.PlatformConfig
	storageRepo  *repo.Storage
	rdb          *redis.Client
	cg           *cache.MultiCacheGroup
}

func NewResourceLogic(
	logger *zap.Logger,
	resourceRepo *repo.Resource,
	platformRepo *repo.PlatformConfig,
	storageRepo *repo.Storage,
	rdb *redis.Client,
	cg *cache.MultiCacheGroup,
) *ResourceLogic {
	return &ResourceLogic{
		logger:       logger,
		resourceRepo: resourceRepo,
		platformRepo: platformRepo,
		storageRepo:  storageRepo,
		rdb:          rdb,
		cg:           cg,
	}
}

// servingInfo returns the update type and the ban of the resource, nil when it does not
// exist. It is cached by the id as requested, a resource that does not exist included,
// so that requests for one do not reach the database each time.
func (l *ResourceLogic) servingInfo(ctx context.Context, id string) (*ent.Resource, error) {
	key := l.cg.GetCacheKey(id)
	val, err := l.cg.ResourceInfoCache.ComputeIfAbsent(key, func() (*ent.Resource, error) {
		res, err := l.resourceRepo.FindServingInfoById(ctx, id)
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return res, err
	})
	if err != nil {
		return nil, err
	}
	return *val, nil
}

// findUpdateTypeById returns the resource's own update type; serving paths resolve the
// platform's through ResolveUpdateType instead.
func (l *ResourceLogic) findUpdateTypeById(ctx context.Context, id string) (types.Update, error) {
	res, err := l.servingInfo(ctx, id)
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", errs.ErrResourceNotFound
	}
	return types.Update(res.UpdateType), nil
}

// IsBanned reports whether the resource is banned; one that does not exist is not. The
// database matches the id, so every spelling of it the database takes for the resource
// is banned with it.
func (l *ResourceLogic) IsBanned(ctx context.Context, id string) (bool, error) {
	res, err := l.servingInfo(ctx, id)
	if err != nil {
		return false, err
	}
	if res == nil || res.BannedAt == nil {
		return false, nil
	}
	bannedRequests.WithLabelValues(res.ID).Inc()
	return true, nil
}

// Available reports whether the resource exists and is not banned: whether it is served.
func (l *ResourceLogic) Available(ctx context.Context, id string) (bool, error) {
	banned, err := l.IsBanned(ctx, id)
	if err != nil || banned {
		return false, err
	}
	return l.Exists(ctx, id)
}

// ResolveUpdateType returns the update type of the platform: its own when it has one,
// the resource's otherwise.
func (l *ResourceLogic) ResolveUpdateType(ctx context.Context, id, os, arch string) (types.Update, error) {
	own, err := l.platformUpdateTypes(ctx, id)
	if err != nil {
		return "", err
	}
	if t, ok := own[Platform{OS: os, Arch: arch}]; ok {
		return t, nil
	}
	return l.findUpdateTypeById(ctx, id)
}

// resolveUploadUpdateType infers a mode only for a platform with neither a setting
// nor a prior upload. inferred reports that ut comes from the filename, so the platform
// has no mode yet: the callback saves ut after file validation, while requesting an
// upload URL alone must not pin the platform's mode.
func (l *ResourceLogic) resolveUploadUpdateType(ctx context.Context, id, os, arch, filename string) (ut types.Update, inferred bool, err error) {
	// Read settings directly so an upload respects recent admin/concurrent changes.
	row, err := l.platformRepo.Get(ctx, id, os, arch)
	if err == nil {
		return types.Update(row.UpdateType), false, nil
	}
	if !ent.IsNotFound(err) {
		return "", false, err
	}
	exists, err := l.storageRepo.HasPlatform(ctx, id, os, arch)
	if err != nil {
		return "", false, err
	}
	if exists {
		t, err := l.findUpdateTypeById(ctx, id)
		return t, false, err
	}
	if types.IncrementalFileType(filename) != "" {
		return types.UpdateIncremental, true, nil
	}
	// only a pack resource takes git packs: elsewhere a .pack file stays a plain file,
	// as it was before pack resources existed
	if types.IsPackFile(filename) {
		t, err := l.findUpdateTypeById(ctx, id)
		if err != nil {
			return "", false, err
		}
		if t == types.UpdatePack {
			return types.UpdatePack, true, nil
		}
	}
	return types.UpdateFull, true, nil
}

// initUploadUpdateType saves the inferred update type t as the platform's own, unless the
// platform has one already, and returns the type the platform has. The setting is kept
// even when the upload fails later: a platform's update type never changes with uploads.
func (l *ResourceLogic) initUploadUpdateType(ctx context.Context, id, os, arch string, t types.Update) (types.Update, error) {
	actual, created, err := l.platformRepo.InitUpdateType(ctx, id, os, arch, t)
	if err != nil {
		return "", err
	}
	// whoever saved an existing row evicted the cache then. An instance that misses this
	// eviction serves the resource's type for the platform: uploads read the row directly,
	// and downloads fall back to full packages wherever patches are missing
	if created {
		l.evictPlatformUpdateTypes(ctx, id)
	}
	return actual, nil
}

// platformUpdateTypes returns the update types of the platforms of the resource that
// have their own; the map is shared through the cache, never modify it.
func (l *ResourceLogic) platformUpdateTypes(ctx context.Context, id string) (map[Platform]types.Update, error) {
	key := l.cg.GetCacheKey(id)
	val, err := l.cg.PlatformUpdateTypeCache.ComputeIfAbsent(key, func() (map[Platform]types.Update, error) {
		rows, err := l.platformRepo.ListByResource(ctx, id)
		if err != nil {
			return nil, err
		}
		own := make(map[Platform]types.Update, len(rows))
		for _, row := range rows {
			own[Platform{OS: row.Os, Arch: row.Arch}] = types.Update(row.UpdateType)
		}
		return own, nil
	})
	if err != nil {
		return nil, err
	}
	return *val, nil
}

func (l *ResourceLogic) Create(ctx context.Context, param CreateResourceParam) (*ent.Resource, error) {

	exists, err := l.Exists(ctx, param.ID)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, errs.ErrResourceIDAlreadyExists
	}

	res, err := l.resourceRepo.CreateResource(ctx,
		param.ID,
		param.Name, param.Description,
		param.UpdateType,
	)
	if err != nil {
		return nil, err
	}
	// the id may be cached as one that does not exist
	l.evictServingInfo()
	return res, nil
}

func (l *ResourceLogic) Exists(ctx context.Context, id string) (bool, error) {
	return l.resourceRepo.CheckResourceExistsByID(ctx, id)
}
