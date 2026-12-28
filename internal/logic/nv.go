package logic

import (
	"context"
	"time"

	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/logic/misc"
	. "github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
	"github.com/bytedance/sonic"
	"github.com/hibiken/asynq"
	"go.uber.org/zap"
)

func (l *VersionLogic) doProcessUpdateRequest(ctx context.Context, param UpdateRequestParam) (*UpdateInfoTuple, error) {
	result, err := l.doPickUpdatePackage(ctx, param)
	if err != nil {
		return nil, err
	}
	target := param.TargetVersionInfo
	ut, err := l.resourceLogic.ResolveUpdateType(ctx, param.ResourceId, target.OS, target.Arch)
	if err != nil {
		return nil, err
	}
	if ut == types.UpdatePack {
		// a client applies both packages of a pack resource the same way: the commit and
		// the base it needs are in the meta.json of the package
		result.UpdateType = types.UpdatePack.String()
	}
	return result, nil
}

// doPickUpdatePackage picks the incremental package from the current version when it is
// stored, the full package otherwise, and queues the diff task for a missing pair.
func (l *VersionLogic) doPickUpdatePackage(ctx context.Context, param UpdateRequestParam) (*UpdateInfoTuple, error) {
	var (
		cg = l.GetCacheGroup()

		resourceId         = param.ResourceId
		currentVersionName = param.CurrentVersionName
		currentVersionId   int
		targetInfo         = param.TargetVersionInfo
		isFull             = currentVersionName == ""
		full               = &UpdateInfoTuple{
			PackageHash: targetInfo.PackageHash.String,
			PackagePath: targetInfo.PackagePath.String,
			UpdateType:  types.UpdateFull.String(),
			Filesize:    targetInfo.FileSize,
		}
	)

	if isFull {
		return full, nil
	}
	ut, err := l.resourceLogic.ResolveUpdateType(ctx, resourceId, targetInfo.OS, targetInfo.Arch)
	if err != nil {
		return nil, err
	}
	if ut == types.UpdateFull {
		return full, nil
	}

	var ck = cg.GetCacheKey(resourceId, currentVersionName)
	vid, err := cg.VersionNameIdCache.ComputeIfAbsent(ck, func() (int, error) {
		v, err := l.versionRepo.GetVersionByName(ctx, resourceId, currentVersionName)
		if err != nil {
			return 0, err
		}
		return v.ID, nil
	})
	switch {
	case err == nil:
		currentVersionId = *vid
	case !ent.IsNotFound(err):
		return nil, err
	default:
		return full, nil
	}

	incremental, err := l.getIncrementalInfoOrEmpty(ctx,
		targetInfo.VersionId,
		currentVersionId,
		targetInfo.OS,
		targetInfo.Arch,
	)
	if err != nil {
		l.logger.Error("failed to get incremental update info",
			zap.String("resource id", resourceId),
			zap.Int("target version id", targetInfo.VersionId),
			zap.Int("current version id", currentVersionId),
			zap.Error(err),
		)
		return nil, err
	}
	if incremental.Storage != nil {
		s := incremental.Storage
		return &UpdateInfoTuple{
			PackageHash: s.PackageHashSha256,
			PackagePath: s.PackagePath,
			UpdateType:  types.UpdateIncremental.String(),
			Filesize:    s.FileSize,
		}, nil
	}

	skipped, err := l.rdb.Exists(ctx,
		misc.PatchSkipKey(targetInfo.VersionId, currentVersionId, targetInfo.OS, targetInfo.Arch),
	).Result()
	if err != nil {
		return nil, err
	}
	if skipped > 0 {
		return full, nil
	}

	key := misc.PatchGenerateTagKey(resourceId,
		targetInfo.VersionId, currentVersionId,
		targetInfo.OS, targetInfo.Arch,
	)

	l.logger.Info("incremental fallback to full update",
		zap.String("resourceId", resourceId),
		zap.Int("currentVersionId", currentVersionId),
		zap.Int("targetVersionId", targetInfo.VersionId),
	)

	result := l.rdb.SetNX(ctx, key, 1, time.Hour*168)
	if err := result.Err(); err != nil {
		return nil, err
	}
	if !result.Val() {
		return full, nil
	}

	rollback := func() {
		l.rdb.Del(ctx, key)
	}

	payload, err := sonic.Marshal(PatchTaskPayload{
		ResourceId:       resourceId,
		CurrentVersionId: currentVersionId,
		TargetVersionId:  targetInfo.VersionId,
		OS:               targetInfo.OS,
		Arch:             targetInfo.Arch,
	})

	if err != nil {
		rollback()
		return nil, err
	}

	task := asynq.NewTask(misc.DiffTask, payload, asynq.MaxRetry(5), asynq.Queue(misc.DiffQueue))
	submitted, err := l.taskQueue.Enqueue(task)
	if err != nil {
		rollback()
		return nil, err
	}
	l.logger.Info("submit generate incremental update package task success",
		zap.String("resource id", resourceId),
		zap.Int("target version", targetInfo.VersionId),
		zap.Int("current version", currentVersionId),
		zap.String("task id", submitted.ID),
	)

	return full, nil
}

func (l *VersionLogic) GetUpdateInfo(ctx context.Context, param UpdateRequestParam) (*UpdateInfo, error) {
	result, err := l.doProcessUpdateRequest(ctx, param)
	if err != nil {
		return nil, err
	}

	rel := l.cleanTwiceStoragePath(result.PackagePath)

	return &UpdateInfo{
		RelPath:    rel,
		SHA256:     result.PackageHash,
		UpdateType: result.UpdateType,
		Filesize:   result.Filesize,
	}, nil
}
