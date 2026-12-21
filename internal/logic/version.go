package logic

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"

	"entgo.io/ent/dialect/sql/sqlgraph"
	"github.com/hibiken/asynq"

	"github.com/MirrorChyan/resource-backend/internal/cache"
	. "github.com/MirrorChyan/resource-backend/internal/config"
	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/ent/version"
	"github.com/MirrorChyan/resource-backend/internal/logic/dispense"
	"github.com/MirrorChyan/resource-backend/internal/logic/misc"
	. "github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
	"github.com/MirrorChyan/resource-backend/internal/oss"
	"github.com/MirrorChyan/resource-backend/internal/pkg/archiver"
	"github.com/MirrorChyan/resource-backend/internal/pkg/filehash"
	"github.com/MirrorChyan/resource-backend/internal/pkg/fileops"
	"github.com/MirrorChyan/resource-backend/internal/pkg/ipa"
	"github.com/MirrorChyan/resource-backend/internal/pkg/patcher"
	"github.com/MirrorChyan/resource-backend/internal/pkg/vercomp"
	"github.com/MirrorChyan/resource-backend/internal/repo"
	"github.com/MirrorChyan/resource-backend/internal/tasks"
	"github.com/bytedance/sonic"
	"github.com/go-redsync/redsync/v4"
	"github.com/redis/go-redis/v9"
	"github.com/segmentio/ksuid"
	"go.uber.org/zap"
)

type VersionLogic struct {
	logger          *zap.Logger
	repo            *repo.Repo
	rawQuery        *repo.RawQuery
	versionRepo     *repo.Version
	distributeLogic *dispense.DistributeLogic
	storageLogic    *StorageLogic
	resourceLogic   *ResourceLogic
	comparator      *vercomp.VersionComparator
	taskQueue       *tasks.TaskQueue
	rdb             *redis.Client
	sync            *redsync.Redsync
	cacheGroup      *cache.MultiCacheGroup
}

func NewVersionLogic(
	logger *zap.Logger,
	repo *repo.Repo,
	versionRepo *repo.Version,
	rawQuery *repo.RawQuery,
	verComparator *vercomp.VersionComparator,
	distributeLogic *dispense.DistributeLogic,
	resourceLogic *ResourceLogic,
	storageLogic *StorageLogic,
	rdb *redis.Client,
	sync *redsync.Redsync,
	taskQueue *tasks.TaskQueue,
	cacheGroup *cache.MultiCacheGroup,
) *VersionLogic {
	l := &VersionLogic{
		logger:          logger,
		repo:            repo,
		versionRepo:     versionRepo,
		storageLogic:    storageLogic,
		resourceLogic:   resourceLogic,
		distributeLogic: distributeLogic,
		comparator:      verComparator,
		rawQuery:        rawQuery,
		taskQueue:       taskQueue,
		rdb:             rdb,
		sync:            sync,
		cacheGroup:      cacheGroup,
	}
	InitAsynqServer(logger, l)
	return l
}

func (l *VersionLogic) GetRedisClient() *redis.Client {
	return l.rdb
}

func (l *VersionLogic) GetCacheGroup() *cache.MultiCacheGroup {
	return l.cacheGroup
}

func (l *VersionLogic) GetVersionChannel(channel string) version.Channel {
	switch channel {
	case types.ChannelStable.String():
		return version.ChannelStable
	case types.ChannelBeta.String():
		return version.ChannelBeta
	case types.ChannelAlpha.String():
		return version.ChannelAlpha
	default:
		return version.ChannelStable
	}
}

func (l *VersionLogic) GetVersionByName(ctx context.Context, param GetVersionByNameParam) (*ent.Version, error) {
	return l.versionRepo.GetVersionByName(ctx, param.ResourceID, param.VersionName)

}

func (l *VersionLogic) ExistNameWithOSAndArch(ctx context.Context, param ExistVersionNameWithOSAndArchParam) (bool, error) {
	ver, err := l.versionRepo.GetVersionByName(ctx, param.ResourceId, param.VersionName)
	if err != nil {
		if ent.IsNotFound(err) {
			return false, nil
		}
		l.logger.Error("Failed to check version name exists",
			zap.Error(err),
		)
		return false, err
	}
	return l.storageLogic.CheckStorageExist(ctx, ver.ID, param.OS, param.Arch)
}

func (l *VersionLogic) GetVersionNumber(ctx context.Context, resID string) (uint64, error) {
	maxNumVer, err := l.versionRepo.GetMaxNumberVersion(ctx, resID)
	if err == nil {
		return maxNumVer.Number + 1, nil
	}

	if ent.IsNotFound(err) {
		return 1, nil
	}

	return 0, err
}

func (l *VersionLogic) CreateVersion(ctx context.Context, resourceId, channel, name string) (*ent.Version, error) {

	number, err := l.GetVersionNumber(ctx, resourceId)
	if err != nil {
		l.logger.Error("Failed to get version number",
			zap.String("resource id", resourceId),
			zap.Error(err),
		)
		return nil, err
	}

	verChannel := l.GetVersionChannel(channel)

	return l.versionRepo.CreateVersion(ctx, resourceId, verChannel, name, number)
}

func (l *VersionLogic) CreatePreSignedUrl(ctx context.Context, param CreateVersionParam) (*oss.SignaturePolicyToken, error) {
	var (
		resourceId  = param.ResourceID
		versionName = param.Name
		system      = param.OS
		arch        = param.Arch
		channel     = param.Channel
		filename    = param.Filename
	)

	if ok, err := l.resourceLogic.Available(ctx, resourceId); err != nil {
		return nil, err
	} else if !ok {
		return nil, errs.ErrResourceNotFound
	}

	ut, _, err := l.resourceLogic.resolveUploadUpdateType(ctx, resourceId, system, arch, filename)
	if err != nil {
		l.logger.Error("Failed to resolve update type",
			zap.String("resource id", resourceId),
			zap.String("os", system),
			zap.String("arch", arch),
			zap.Error(err),
		)
		return nil, err
	}
	if system == misc.OSiOS {
		if err := checkIOSUpload(ut, arch, filename); err != nil {
			return nil, err
		}
	}

	if exists, err := l.ExistNameWithOSAndArch(ctx, ExistVersionNameWithOSAndArchParam{
		ResourceId:  resourceId,
		VersionName: versionName,
		OS:          system,
		Arch:        arch,
	}); err != nil {
		return nil, err
	} else if exists && ut != types.UpdatePack {
		// a pack resource takes a stored version again to publish it again
		return nil, errs.ErrResourceVersionNameConflict
	}

	ver, err := l.LoadStoreNewVersionTx(ctx, resourceId, versionName, channel)
	if err != nil {
		return nil, err
	}

	mk := strings.Join([]string{misc.ProcessStoragePendingKey,
		resourceId, strconv.Itoa(ver.ID), channel, system, arch,
	}, ":")

	val, err := l.rdb.Get(ctx, mk).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	} else if err == nil || val == misc.ProcessFlag {
		return nil, errs.ErrResourceVersionStorageProcessing
	}

	dest := l.storageLogic.BuildVersionStorageDirPath(resourceId, ver.ID, system, arch)

	switch ut {
	case types.UpdateIncremental:
		fileType := types.IncrementalFileType(filename)
		if fileType == "" {
			text := fmt.Sprintf("incremental resource %s file ext not supported", filename)
			return nil, errs.NewUnchecked(text)
		}
		filename = misc.DefaultResourceName + types.GetFileSuffix(fileType)
	case types.UpdatePack:
		if !types.IsPackFile(filename) {
			text := fmt.Sprintf("pack resource %s file ext not supported, upload a git pack", filename)
			return nil, errs.NewUnchecked(text)
		}
		filename = misc.PackSnapshotName + misc.PackSuffix
	}

	token, err := oss.AcquirePolicyToken(l.cleanRootStoragePath(dest), filename)
	if err != nil {
		return nil, err
	}
	return token, err
}

// doVerifyRequiredFileType detects a zip, tar.gz or git pack by its name and first bytes
func (l *VersionLogic) doVerifyRequiredFileType(dest string) FileDetectResult {
	f, err := os.Open(dest)
	if err != nil {
		l.logger.Error("Failed to open file please check file",
			zap.String("file", dest),
			zap.Error(err),
		)
		return FileDetectResult{
			Valid: false,
		}
	}
	defer func(f *os.File) {
		_ = f.Close()
	}(f)
	sniff := make([]byte, misc.SniffLen)
	_, _ = f.Read(sniff)
	fileType := types.IncrementalFileType(dest)
	if fileType == types.Zip && bytes.HasPrefix(sniff, misc.ZipMagicHeader) {
		return FileDetectResult{
			Valid:    true,
			FileType: types.Zip,
		}
	}

	if fileType == types.Tgz && bytes.HasPrefix(sniff, misc.TgzMagicHeader) {
		return FileDetectResult{
			Valid:    true,
			FileType: types.Tgz,
		}
	}

	if types.IsPackFile(dest) && bytes.HasPrefix(sniff, misc.PackMagicHeader) {
		return FileDetectResult{
			Valid:    true,
			FileType: types.Pack,
		}
	}

	return FileDetectResult{
		Valid: false,
	}
}

// doVerifyUploadFile checks that the uploaded file is in a format the update type serves,
// and returns that format; a full update takes any file as it is.
func (l *VersionLogic) doVerifyUploadFile(ut types.Update, source string) (types.FileType, error) {
	switch ut {
	case types.UpdateIncremental:
		val := l.doVerifyRequiredFileType(source)
		if !val.Valid || val.FileType == types.Pack {
			return "", misc.NotAllowedFileTypeError
		}
		// the task unpacks the zip: one it cannot is turned down here, as no retry of the
		// task would help
		if val.FileType == types.Zip {
			if err := archiver.CheckZip(source); err != nil {
				if archiver.IsBadZip(err) {
					text := fmt.Sprintf("the zip cannot be unpacked: %v", err)
					if errors.Is(err, zip.ErrAlgorithm) {
						text += "; compress its files with deflate"
					}
					return "", errs.NewUnchecked(text)
				}
				return "", err
			}
		}
		return val.FileType, nil
	case types.UpdatePack:
		val := l.doVerifyRequiredFileType(source)
		if !val.Valid || val.FileType != types.Pack {
			return "", misc.NotAllowedFileTypeError
		}
		return types.Pack, nil
	default:
		return "", nil
	}
}

func checkIOSUpload(ut types.Update, arch, filename string) error {
	if arch != misc.IOSArch {
		return errs.NewUnchecked(fmt.Sprintf("iOS packages are uploaded for %s, not %q", misc.IOSArch, arch))
	}
	if !strings.HasSuffix(strings.ToLower(filename), misc.IPASuffix) {
		return errs.NewUnchecked(fmt.Sprintf("an iOS package must be an IPA, not %s", filepath.Base(filename)))
	}
	if ut != types.UpdateFull {
		return errs.NewUnchecked(fmt.Sprintf("iOS packages are served full, but the platform serves %s updates", ut))
	}
	return nil
}

// doVerifyIPA refuses the CFBundleShortVersionString of the latest package of the channel,
// whatever its CFBundleVersion: signing tools such as SideStore tell an update by that
// version alone, so they would not offer a new build of it to the installed app.
func (l *VersionLogic) doVerifyIPA(ctx context.Context, ut types.Update, resourceId, channel, arch, source string) error {
	if err := checkIOSUpload(ut, arch, source); err != nil {
		return err
	}
	app, err := ipa.Probe(source)
	if errors.Is(err, ipa.ErrInvalid) {
		return errs.NewUnchecked(err.Error())
	}
	if err != nil {
		return err
	}
	latest, err := l.rawQuery.GetSpecifiedLatestVersion(resourceId, misc.OSiOS, arch)
	if err != nil {
		return err
	}
	for _, v := range latest {
		if v.Channel != channel {
			continue
		}
		full, err := l.getFullUpdateStorageByCache(ctx, v.VersionId, misc.OSiOS, arch)
		if err != nil {
			return err
		}
		meta, err := l.storageLogic.GetAppMeta(ctx, full.storage.ID)
		if ent.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if meta.Version == app.Version {
			return errs.NewUnchecked(fmt.Sprintf(
				"the IPA has version %s like %s, the latest %s version: raise CFBundleShortVersionString, "+
					"as signing tools offer no update for a new CFBundleVersion alone",
				app.Version, v.VersionName, channel,
			))
		}
	}
	return nil
}

func (l *VersionLogic) ProcessCreateVersionCallback(ctx context.Context, param CreateVersionCallBackParam) (string, error) {
	var (
		resourceId = param.ResourceID
		// version name is unique in all channels
		versionName = param.Name
		system      = param.OS
		arch        = param.Arch
		channel     = param.Channel
		key         = param.Key
	)
	if banned, err := l.resourceLogic.IsBanned(ctx, resourceId); err != nil {
		return "", err
	} else if banned {
		return "", errs.ErrResourceNotFound
	}
	ver, err := l.versionRepo.GetVersionByName(ctx, resourceId, versionName)
	if err != nil {
		return "", err
	}

	var (
		versionId = ver.ID
	)

	source := filepath.Join(l.storageLogic.OSSDir, key)
	_, err = os.Stat(source)
	if err != nil {
		l.logger.Error("Failed to stat archive file pleas check the oss upload",
			zap.String("archive path", source),
			zap.Error(err),
		)
		return "", err
	}

	ut, inferred, err := l.resourceLogic.resolveUploadUpdateType(ctx, resourceId, system, arch, source)
	if err != nil {
		l.logger.Error("Failed to resolve update type",
			zap.String("resource id", resourceId),
			zap.String("os", system),
			zap.String("arch", arch),
			zap.Error(err),
		)
		return "", err
	}

	exist, err := l.storageLogic.CheckStorageExist(ctx, versionId, system, arch)
	if err != nil {
		l.logger.Error("Failed to check storage exist",
			zap.Error(err),
		)
		return "", err
	}
	// a pack resource processes a stored version again to publish it again
	if exist && ut != types.UpdatePack {
		l.logger.Warn("version storage already exists",
			zap.String("resource id", resourceId),
			zap.String("version name", versionName),
			zap.String("resource os", system),
			zap.String("resource arch", arch),
		)
		return "", nil
	}

	// the pending key holds the status key of the upload, which lets the task free it
	// when the upload fails
	statusKey := ksuid.New().String()
	mk := strings.Join([]string{misc.ProcessStoragePendingKey,
		resourceId, strconv.Itoa(versionId), channel, system, arch,
	}, ":")
	result := l.rdb.SetNX(ctx, mk, statusKey, time.Hour*5)
	if err := result.Err(); err != nil {
		return "", err
	}
	if !result.Val() {
		return "", nil
	}

	rollback := func() {
		l.rdb.Del(ctx, mk, misc.StatusPollingKey(statusKey))
	}

	fileType, err := l.doVerifyUploadFile(ut, source)
	if err != nil {
		rollback()
		return "", err
	}
	if system == misc.OSiOS {
		if err := l.doVerifyIPA(ctx, ut, resourceId, channel, arch, source); err != nil {
			rollback()
			return "", err
		}
	}

	// Save the inferred type before queuing, and keep it if queuing fails: the task must
	// never run for a platform whose type is not saved yet, and a platform's type does
	// not change with later uploads anyway
	if inferred {
		actual, err := l.resourceLogic.initUploadUpdateType(ctx, resourceId, system, arch, ut)
		if err != nil {
			rollback()
			l.logger.Error("Failed to save inferred update type",
				zap.String("resource id", resourceId),
				zap.String("os", system),
				zap.String("arch", arch),
				zap.Error(err),
			)
			return "", err
		}
		// an admin or another upload set the platform first: the file must suit that type,
		// a full platform takes any file as it is
		if actual != ut {
			if fileType, err = l.doVerifyUploadFile(actual, source); err != nil {
				rollback()
				return "", err
			}
			if system == misc.OSiOS {
				if err := checkIOSUpload(actual, arch, source); err != nil {
					rollback()
					return "", err
				}
			}
		}
	}

	if err := l.rdb.Set(ctx, misc.StatusPollingKey(statusKey), int(misc.StatusPending), 30*time.Minute).Err(); err != nil {
		rollback()
		return "", err
	}

	var payload = StorageInfoCreatePayload{
		ResourceId:      resourceId,
		Source:          source,
		VersionId:       versionId,
		VersionName:     versionName,
		OS:              system,
		Arch:            arch,
		Channel:         channel,
		StatusKey:       statusKey,
		IncrementalType: fileType,
		AcceptedAt:      time.Now().UnixMilli(),
	}

	buf, err := sonic.Marshal(payload)
	if err != nil {
		rollback()
		return "", err
	}

	task := asynq.NewTask(misc.ProcessStorageTask, buf, asynq.MaxRetry(5))
	submitted, err := l.taskQueue.Enqueue(task)
	if err != nil {
		rollback()
		l.logger.Error("failed to submit storage task",
			zap.Error(err),
			zap.String("resource id", resourceId),
			zap.Int("version id", versionId),
			zap.String("version name", versionName),
			zap.String("channel", channel),
			zap.String("os", system),
			zap.String("arch", arch),
		)
		return "", err
	}
	l.logger.Info("submit CreateFullUpdateStorage task success",
		zap.String("task id", submitted.ID),
		zap.String("resource id", resourceId),
		zap.Int("version id", versionId),
		zap.String("version name", versionName),
		zap.String("channel", channel),
		zap.String("os", system),
		zap.String("arch", arch),
	)

	return statusKey, nil
}

func (l *VersionLogic) DoProcessStorage(ctx context.Context,
	resourceId string, versionId int,
	versionName, channel, system, arch, dest string,
	fileType types.FileType,
	hashes map[string]string,
	app *ipa.Info,
) error {

	ph, size, err := l.doCalculatePackageHash(dest, resourceId, system, arch)
	if err != nil {
		return err
	}

	_, err = l.storageLogic.CreateFullUpdateStorage(ctx, versionId,
		system, arch, dest, fileType,
		ph, size, hashes, app,
	)
	if err != nil {
		l.logger.Error("Failed to create storage",
			zap.Error(err),
		)
		return err
	}
	l.doPostCreateResources(resourceId)

	go l.doWebhookNotify(resourceId, versionName, channel, system, arch)

	return nil
}

func (l *VersionLogic) doCalculatePackageHash(dest, resourceId, system, arch string) (string, int64, error) {
	stat, err := os.Stat(dest)
	if err != nil {
		return "", 0, err
	}

	l.logger.Debug("start calculate package hash",
		zap.String("package path", dest),
		zap.Int64("size", stat.Size()),
	)

	hash, err := filehash.Calculate(dest)
	if err != nil {
		l.logger.Error("Failed to calculate full update package hash",
			zap.String("resource id", resourceId),
			zap.String("os", system),
			zap.String("arch", arch),
			zap.Error(err),
		)
		return "", 0, err
	}

	l.logger.Debug("end calculate package hash",
		zap.String("package path", dest),
	)

	return hash, stat.Size(), nil
}

func (l *VersionLogic) LoadStoreNewVersionTx(ctx context.Context, resourceId, versionName, channel string) (*ent.Version, error) {
	var (
		// a version name is unique in all channels
		mutexKey = strings.Join([]string{misc.LoadStoreNewVersionKey, resourceId, versionName}, ":")
	)
	mutex := l.sync.NewMutex(mutexKey, redsync.WithExpiry(10*time.Second))

	if err := mutex.Lock(); err != nil {
		return nil, err
	}

	c, cancel := context.WithCancel(ctx)
	defer cancel()

	go renewMutex(c, mutex)

	defer func() {
		if ok, err := mutex.Unlock(); !ok || err != nil {
			l.logger.Error("Failed to unlock patch mutex")
		}
	}()

	ver, err := l.versionRepo.GetVersionByName(ctx, resourceId, versionName)
	if err == nil {
		return ver, nil
	}

	if !ent.IsNotFound(err) {
		return nil, err
	}

	ver, err = l.CreateVersion(ctx, resourceId, channel, versionName)
	if err != nil {
		l.logger.Error("Failed to create new version",
			zap.String("resource id", resourceId),
			zap.String("channel", channel),
			zap.String("version name", versionName),
			zap.Error(err),
		)
		return nil, err
	}
	return ver, err
}

func (l *VersionLogic) doWebhookNotify(resourceId, versionName, channel, os, arch string) {
	var (
		cfg     = GConfig
		webhook = cfg.Extra.CreateNewVersionWebhook
	)
	if webhook == "" {
		return
	}

	if slices.Contains(cfg.Extra.CreateNewVersionBlacklist, resourceId) {
		return
	}

	throttleKey := misc.WebhookNotifyThrottlePrefix + ":" + resourceId
	ok, err := l.rdb.SetNX(context.Background(), throttleKey, 1, 2*time.Minute).Result()
	if err != nil {
		l.logger.Warn("Failed to check webhook throttle", zap.Error(err))
	}
	if !ok {
		return
	}

	buf, e := sonic.Marshal(map[string]string{
		"resource_id":  resourceId,
		"version_name": versionName,
		"channel":      channel,
		"os":           os,
		"arch":         arch,
		"ok":           strconv.FormatBool(true),
	})
	if e != nil {
		l.logger.Warn("Failed to marshal CreateNewVersion callback")
		return
	}
	resp, err := http.Post(webhook, "application/json", bytes.NewBuffer(buf))
	if err != nil {
		l.logger.Warn("Failed to send CreateNewVersion callback")
		return
	}
	_ = resp.Body.Close()
}

func (l *VersionLogic) doPostCreateResources(resourceId string) {
	cg := l.GetCacheGroup()
	for _, system := range misc.TotalOs {
		for _, arch := range misc.TotalArch {
			for _, channel := range misc.TotalChannel {
				key := cg.GetCacheKey(resourceId, system, arch, channel)
				cg.MultiVersionInfoCache.Delete(key)
			}
		}
	}
	cg.ResourceSummaryCache.Delete(cg.GetCacheKey(resourceId))
}

func (l *VersionLogic) GetProcessingStatus(ctx context.Context, key string) (misc.PollingStatus, error) {
	val, err := l.rdb.Get(ctx, misc.StatusPollingKey(key)).Result()
	if errors.Is(err, redis.Nil) {
		return misc.StatusNotFound, nil
	}
	if err != nil {
		return 0, err
	}
	if status, ok := misc.ParsePollingStatus(val); ok {
		return status, nil
	}
	return misc.StatusNotFound, nil
}

func (l *VersionLogic) GenerateIncrementalPackage(ctx context.Context, resourceId string, target, current int, system, arch string) error {
	cacheKey := l.cacheGroup.GetCacheKey(
		strconv.Itoa(target),
		strconv.Itoa(current),
		system,
		arch,
	)

	// asynq runs a task at least once: a run that stored the package but died before the
	// task was acked is run again, and must not build the package a second time
	_, err := l.storageLogic.GetIncrementalUpdateStorage(ctx, target, current, system, arch)
	switch {
	case err == nil:
		l.logger.Info("incremental update package already stored, skip generating",
			zap.String("resource id", resourceId),
			zap.Int("target version id", target),
			zap.Int("current version id", current),
			zap.String("os", system),
			zap.String("arch", arch),
		)
		l.cacheGroup.IncrementalUpdateInfoCache.Delete(cacheKey)
		return nil
	case !ent.IsNotFound(err):
		return err
	}

	// the platform may have been switched to full updates since the task was queued
	ut, err := l.resourceLogic.ResolveUpdateType(ctx, resourceId, system, arch)
	if err != nil {
		return err
	}
	if ut == types.UpdateFull {
		l.logger.Info("platform serves full updates, skip generating incremental update package",
			zap.String("resource id", resourceId),
			zap.Int("target version id", target),
			zap.Int("current version id", current),
			zap.String("os", system),
			zap.String("arch", arch),
		)
		// no skip flag, so the pair can be queued again once the platform returns to incremental
		// updates; its generate tag is only shortened, not dropped, so an instance that still
		// serves the platform incrementally does not queue the pair on every request
		key := misc.PatchGenerateTagKey(resourceId, target, current, system, arch)
		if err := l.rdb.Expire(ctx, key, patchRequeueAfterFull).Err(); err != nil {
			// the tag then just keeps its own expiry
			l.logger.Warn("failed to shorten generate tag",
				zap.String("key", key),
				zap.Error(err),
			)
		}
		return nil
	}

	// only use package hash and file hash
	targetInfo, currentInfo, err := l.fetchStorageInfoTuple(ctx, target, current, system, arch)
	if err != nil {
		// only versions exist but no storage exist
		if ent.IsNotFound(err) {
			l.logger.Warn("versions exist but no storage exist please check storage",
				zap.Int("target version id", target),
				zap.Int("current version id", current),
				zap.String("os", system),
				zap.String("arch", arch),
			)
			return nil
		}
		l.logger.Error("failed to get storage info",
			zap.Error(err),
		)
		return err
	}

	param := PatchTaskExecuteParam{
		ResourceId:           resourceId,
		TargetOriginPackage:  targetInfo.storage.PackagePath,
		TargetVersionId:      target,
		CurrentVersionId:     current,
		TargetFileType:       targetInfo.storage.FileType,
		TargetFileSize:       targetInfo.storage.FileSize,
		CurrentFileType:      currentInfo.storage.FileType,
		TargetStorageHashes:  targetInfo.fileHashes,
		CurrentStorageHashes: currentInfo.fileHashes,
		OS:                   system,
		Arch:                 arch,
	}
	if ut == types.UpdatePack {
		err = l.doCreatePackIncrementalPackage(ctx, param, currentInfo.storage.PackCommit)
	} else {
		err = l.doCreateIncrementalUpdatePackage(ctx, param)
	}
	if err != nil {
		return err
	}

	l.cacheGroup.IncrementalUpdateInfoCache.Delete(cacheKey)

	return nil
}

// maxPatchSizeRatio caps an incremental package relative to the full package of its target
// version: a larger patch saves the client little over the full package, so it is not kept.
const maxPatchSizeRatio = 0.8

// patchSkipTTL keeps a skip decision; it never changes for a pair, the expiry only
// drops the flags of target versions that are long gone
const patchSkipTTL = 30 * 24 * time.Hour

// patchRequeueAfterFull is how soon a pair whose diff task found its platform on full
// updates can be queued again
const patchRequeueAfterFull = time.Hour

func patchTooLarge(patchSize, fullSize int64) bool {
	return fullSize > 0 && float64(patchSize) >= maxPatchSizeRatio*float64(fullSize)
}

// patchSkipper records that the pair is not worth an incremental package, so its full
// package is served without queuing the diff task again.
func (l *VersionLogic) patchSkipper(ctx context.Context, param PatchTaskExecuteParam) func(reason string, fields ...zap.Field) {
	var (
		target  = param.TargetVersionId
		current = param.CurrentVersionId
		system  = param.OS
		arch    = param.Arch
	)
	return func(reason string, fields ...zap.Field) {
		l.logger.Info("skip incremental update package, full package is served instead",
			append([]zap.Field{
				zap.String("reason", reason),
				zap.String("resource id", param.ResourceId),
				zap.Int("target version id", target),
				zap.Int("current version id", current),
				zap.String("os", system),
				zap.String("arch", arch),
			}, fields...)...,
		)
		key := misc.PatchSkipKey(target, current, system, arch)
		if err := l.rdb.Set(ctx, key, misc.ProcessFlag, patchSkipTTL).Err(); err != nil {
			// without the flag the pair is just judged again once its generate tag expires
			l.logger.Warn("failed to record skipped incremental update package",
				zap.String("key", key),
				zap.Error(err),
			)
		}
	}
}

func (l *VersionLogic) doCreateIncrementalUpdatePackage(ctx context.Context, param PatchTaskExecuteParam) error {

	var (
		current       = param.CurrentVersionId
		originPackage = param.TargetOriginPackage
		skip          = l.patchSkipper(ctx, param)
	)

	// without the file hashes of both versions the diff would put every file
	// into the patch and lose the deletions
	if len(param.TargetStorageHashes) == 0 || len(param.CurrentStorageHashes) == 0 {
		skip("missing file hashes")
		return nil
	}

	changes, err := patcher.CalculateDiff(param.TargetStorageHashes, param.CurrentStorageHashes)
	if err != nil {
		l.logger.Error("Failed to calculate diff",
			zap.Error(err),
		)
		return err
	}

	addedDirs, deletedDirs := patcher.CalculateDirDiff(param.TargetStorageHashes, param.CurrentStorageHashes)

	// a zip patch is estimated from the entries it would copy, so an oversized one is not even
	// built; the estimate tends to be low, the size check of the built patch below is the one that counts
	if param.TargetFileType == string(types.Zip) {
		estimated, err := patcher.EstimateZipPatchSize(originPackage, changes)
		if err != nil {
			l.logger.Error("Failed to estimate incremental update package size",
				zap.String("package", originPackage),
				zap.Error(err),
			)
			return err
		}
		if patchTooLarge(estimated, param.TargetFileSize) {
			skip("estimated patch too large",
				zap.Int64("estimated size", estimated),
				zap.Int64("full size", param.TargetFileSize),
			)
			return nil
		}
	}

	suffix := types.GetFileSuffix(types.FileType(param.TargetFileType))
	name := strconv.Itoa(current) + suffix

	// only the OSS copy is kept, so the patch is built in a private temp dir: no local
	// patch dir is left behind, and concurrent patch tasks of one target never share one
	tmp, err := os.MkdirTemp("", "patch-")
	if err != nil {
		return fmt.Errorf("failed to create patch temp directory: %w", err)
	}
	defer l.doRemoveDir(tmp)
	destPackage := filepath.Join(tmp, name)

	tuple := PatchInfoTuple{
		SrcPackage:  originPackage,
		DestPackage: destPackage,
		FileType:    param.TargetFileType,
	}

	err = patcher.GenerateV2(tuple, changes, addedDirs, deletedDirs)
	if err != nil {
		l.logger.Error("Failed to generate patch package",
			zap.Error(err),
		)
		return err
	}
	return l.doStoreIncrementalPackage(ctx, param, destPackage, suffix, skip)
}

// doStoreIncrementalPackage keeps a built incremental package unless it is too large: it is
// copied to OSS and recorded as the storage of the pair. The caller removes the local file.
func (l *VersionLogic) doStoreIncrementalPackage(ctx context.Context, param PatchTaskExecuteParam,
	destPackage, suffix string, skip func(reason string, fields ...zap.Field),
) error {
	var (
		resourceId = param.ResourceId
		target     = param.TargetVersionId
		current    = param.CurrentVersionId
		system     = param.OS
		arch       = param.Arch
	)
	cleanupOSS := func(path string) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			l.logger.Warn("failed to remove oss patch package",
				zap.String("path", path),
				zap.Error(err),
			)
		}
	}

	hashes, err := filehash.Calculate(destPackage)
	if err != nil {
		l.logger.Error("Failed to calculate incremental update package hash",
			zap.String("resource id", resourceId),
			zap.Int("target version id", target),
			zap.Int("current version id", current),
			zap.String("os", system),
			zap.String("arch", arch),
			zap.Error(err),
		)
		return err
	}
	stat, err := os.Stat(destPackage)
	if err != nil {
		l.logger.Error("Failed to stat incremental update package",
			zap.String("path", destPackage),
			zap.Error(err),
		)
		return err
	}
	if patchTooLarge(stat.Size(), param.TargetFileSize) {
		skip("patch too large",
			zap.Int64("patch size", stat.Size()),
			zap.Int64("full size", param.TargetFileSize),
		)
		return nil
	}
	// a patch is not byte-identical across runs, so the content hash in its name keeps
	// another run of the pair from overwriting the package a stored storage points to
	stored := strings.Join([]string{strconv.Itoa(current), "-", hashes[:16], suffix}, "")
	patchPath := filepath.Join(l.storageLogic.BuildVersionPatchStorageDirPath(resourceId, target, system, arch), stored)
	ossPackage := filepath.Join(l.storageLogic.OSSDir, l.cleanRootStoragePath(patchPath))
	_, statErr := os.Stat(ossPackage)
	ossExisted := statErr == nil
	if err := os.MkdirAll(filepath.Dir(ossPackage), os.ModePerm); err != nil {
		return err
	}
	err = fileops.CopyFile(destPackage, ossPackage)
	if err != nil {
		l.logger.Error("failed to copy local to oss",
			zap.String("source", destPackage),
			zap.String("destination", ossPackage),
			zap.Error(err),
		)
		return err
	}

	err = l.repo.WithTx(ctx, func(tx *ent.Tx) (err error) {
		_, err = l.storageLogic.CreateIncrementalUpdateStorage(ctx, tx,
			target, current, param.TargetFileType, stat.Size(),
			system, arch, ossPackage, hashes,
		)
		if err != nil {
			l.logger.Error("Failed to create incremental update storage",
				zap.Error(err),
			)
			return err
		}

		return nil
	})

	if err != nil {
		if !ossExisted {
			cleanupOSS(ossPackage)
		}
		if sqlgraph.IsUniqueConstraintError(err) {
			// another run stored the pair first, its package is the one served
			l.logger.Info("incremental update package already stored by another run",
				zap.String("resource id", resourceId),
				zap.Int("target version id", target),
				zap.Int("current version id", current),
				zap.String("os", system),
				zap.String("arch", arch),
			)
			return nil
		}
		l.logger.Error("Failed to commit transaction",
			zap.Error(err),
		)
		return err
	}
	return nil
}

// GetMultiLatestVersionInfo returns the latest version of the platform in the channel; a
// banned resource has none, as if it did not exist.
func (l *VersionLogic) GetMultiLatestVersionInfo(ctx context.Context, resourceId, os, arch, channel string) (*LatestVersionInfo, error) {
	if banned, err := l.resourceLogic.IsBanned(ctx, resourceId); err != nil {
		return nil, err
	} else if banned {
		return nil, errs.ErrResourceNotFound
	}

	var (
		key = l.cacheGroup.GetCacheKey(resourceId, os, arch, channel)
	)
	val, err := l.cacheGroup.MultiVersionInfoCache.ComputeIfAbsent(key, func() (*MultiVersionInfo, error) {
		info, err := l.doGetLatestVersionInfo(resourceId, os, arch, channel)
		switch {
		case err == nil:
			return &MultiVersionInfo{LatestVersionInfo: info}, nil
		case errors.Is(err, errs.ErrResourceNotFound):
			return &MultiVersionInfo{}, nil
		}
		return nil, err
	})
	if err != nil {
		return nil, err
	}

	if info := (*val).LatestVersionInfo; info != nil {
		if !info.PackagePath.Valid || info.PackagePath.String == "" {
			l.logger.Error("latest resource version storage not found please check storage path",
				zap.String("resource id", resourceId),
				zap.String("os", os),
				zap.String("arch", arch),
				zap.String("channel", channel),
			)
			return nil, misc.StorageInfoNotFoundError
		}
		return info, nil
	}
	return nil, errs.ErrResourceNotFound
}

func (l *VersionLogic) doGetLatestVersionInfo(resourceId, os, arch, channel string) (*LatestVersionInfo, error) {
	info, err := l.rawQuery.GetSpecifiedLatestVersion(resourceId, os, arch)
	if err != nil {
		return nil, err
	}
	if len(info) == 0 {
		return nil, errs.ErrResourceNotFound
	}

	var stable, beta, alpha *LatestVersionInfo

	for i := range info {
		data := info[i]
		switch data.Channel {
		case types.ChannelStable.String():
			stable = &data
		case types.ChannelBeta.String():
			beta = &data
		case types.ChannelAlpha.String():
			alpha = &data
		}
	}

	v, ok := l.resolveChannel(channel, stable, beta, alpha)
	if !ok {
		l.logger.Error("failed to compare stable version",
			zap.String("channel", channel),
			zap.Any("stable", stable),
			zap.Any("beta", beta),
			zap.Any("alpha", alpha),
		)
	}
	if v != nil {
		return v, nil
	}
	return nil, errs.ErrResourceNotFound
}

// resolveChannel returns the version users of the channel get, given the latest version
// of each channel: beta gets the greater of stable and beta, alpha the greatest of the
// three. When two of the names do not compare, the channel gets its own and ok is false.
func (l *VersionLogic) resolveChannel(channel string, stable, beta, alpha *LatestVersionInfo) (*LatestVersionInfo, bool) {
	switch channel {
	case types.ChannelStable.String():
		return stable, true
	case types.ChannelBeta.String():
		if v, ok := l.greatestVersion(stable, beta); ok {
			return v, true
		}
		return beta, false
	case types.ChannelAlpha.String():
		if v, ok := l.greatestVersion(stable, beta, alpha); ok {
			return v, true
		}
		return alpha, false
	}
	return nil, true
}

// greatestVersion returns the greatest of the versions, nil ones skipped, and false when
// two of them do not compare.
func (l *VersionLogic) greatestVersion(infos ...*LatestVersionInfo) (*LatestVersionInfo, bool) {
	var r *LatestVersionInfo
	for _, info := range infos {
		switch {
		case info == nil:
		case r == nil:
			r = info
		default:
			c := l.comparator.Compare(r.VersionName, info.VersionName)
			if !c.Comparable {
				return nil, false
			}
			if c.Result == vercomp.Less {
				r = info
			}
		}
	}
	return r, true
}

func (l *VersionLogic) cleanRootStoragePath(p string) string {
	rel := strings.TrimPrefix(p, l.storageLogic.RootDir)
	rel = strings.TrimPrefix(rel, string(os.PathSeparator))
	return strings.ReplaceAll(rel, string(os.PathSeparator), "/")
}

func (l *VersionLogic) cleanTwiceStoragePath(p string) string {
	var rel string
	switch {
	case strings.HasPrefix(p, l.storageLogic.RootDir):
		rel = strings.TrimPrefix(p, l.storageLogic.RootDir)
	case strings.HasPrefix(p, l.storageLogic.OSSDir):
		rel = strings.TrimPrefix(p, l.storageLogic.OSSDir)
	}
	rel = strings.TrimPrefix(rel, string(os.PathSeparator))
	return strings.ReplaceAll(rel, string(os.PathSeparator), "/")
}

// errBannedDownload refuses a download key of a resource banned since the key was issued.
// It wraps redis.Nil to be answered like a key that has expired.
var errBannedDownload = fmt.Errorf("resource banned: %w", redis.Nil)

// checkNotBanned refuses the download of a banned resource.
func (l *VersionLogic) checkNotBanned(ctx context.Context, resourceId string) error {
	banned, err := l.resourceLogic.IsBanned(ctx, resourceId)
	if err != nil {
		return err
	}
	if banned {
		return errBannedDownload
	}
	return nil
}

func (l *VersionLogic) GetDistributeURL(info *DistributeInfo) (string, error) {
	// 可以改成无状态的
	var (
		ctx    = context.Background()
		prefix = GConfig.Extra.DownloadRedirectPrefix
		rk     = ksuid.New().String()
	)

	val, err := sonic.MarshalString(info)
	if err != nil {
		l.logger.Error("Failed to marshal string",
			zap.Error(err),
		)
		return "", err
	}

	key := strings.Join([]string{misc.DispensePrefix, rk}, ":")

	_, err = l.rdb.Set(ctx, key, val, time.Minute*30).Result()
	if err != nil {
		l.logger.Error("failed to set distribute info",
			zap.Error(err),
		)
		return "", err
	}

	url := strings.Join([]string{prefix, rk}, "/")
	return url, nil
}

func (l *VersionLogic) GetDistributeLocation(ctx context.Context, rk string) (string, error) {
	info, err := l.loadDistributeInfo(ctx, rk)
	if err != nil {
		return "", err
	}
	return l.redeemDistribute(ctx, info)
}

func (l *VersionLogic) loadDistributeInfo(ctx context.Context, rk string) (*DistributeInfo, error) {
	key := strings.Join([]string{misc.DispensePrefix, rk}, ":")
	val, err := l.rdb.Get(ctx, key).Result()
	if err != nil {
		return nil, err
	}
	info := &DistributeInfo{}
	if err := sonic.UnmarshalString(val, info); err != nil {
		return nil, err
	}
	return info, nil
}

// redeemDistribute has the download validation service count the download, and returns
// the signed CDN URL.
func (l *VersionLogic) redeemDistribute(ctx context.Context, info *DistributeInfo) (string, error) {
	if err := l.checkNotBanned(ctx, info.Resource); err != nil {
		return "", err
	}

	// an open-access cdk never reaches the download validation service
	if info.Mode == misc.CDKModePublic {
		l.logger.Info("public cdk download rejected",
			zap.String("rid", info.Resource),
			zap.String("ip", info.IP),
		)
		return "", misc.PublicCDKNotDownloadableError
	}

	body, err := sonic.Marshal(DownloadValidateCDKRequest{
		CDK:      info.CDK,
		Resource: info.Resource,
		UA:       info.UA,
		IP:       info.IP,
		Version:  info.Version,
		Filesize: info.Filesize,
	})
	if err != nil {
		return "", err
	}

	var (
		conf    = GConfig
		agent   = fiber.AcquireAgent()
		request = agent.Request()
		resp    = fasthttp.AcquireResponse()
		result  CDKAuthResponse
	)

	defer func() {
		fiber.ReleaseAgent(agent)
		fasthttp.ReleaseResponse(resp)
	}()

	request.SetRequestURI(conf.Auth.DownloadValidationURL)
	request.Header.SetMethod(fiber.MethodPost)
	request.Header.SetContentType(fiber.MIMEApplicationJSON)
	request.SetBody(body)

	if err := agent.Parse(); err != nil {
		l.logger.Error("Failed to parse request",
			zap.Error(err),
		)
		return "", err
	}

	if err := agent.Do(request, resp); err != nil {
		l.logger.Error("Failed to send request",
			zap.Error(err),
		)
		return "", err
	}

	if err := sonic.Unmarshal(resp.Body(), &result); err != nil {
		l.logger.Error("Failed to decode response",
			zap.Error(err),
		)
		return "", err
	}
	var (
		code = result.Code
		msg  = result.Msg
	)
	switch {
	case code > 0:
		return "", errs.New(code, fiber.StatusForbidden, msg, nil)
	case code < 0:
		return "", errors.New("unknown error")
	}

	url, err := l.distributeLogic.Distribute(info)
	if err != nil {
		return "", err
	}

	return url, nil
}

// ValidateCDK returns when the cdk expires; a refusal is an errs.Error.
func (l *VersionLogic) ValidateCDK(req ValidateCDKRequest) (int64, error) {

	l.logger.Info("Validating CDK")

	body, err := sonic.Marshal(req)
	if err != nil {
		l.logger.Error("Failed to marshal JSON",
			zap.Error(err),
		)
		return 0, err
	}

	var (
		conf    = GConfig
		agent   = fiber.AcquireAgent()
		request = agent.Request()
		resp    = fasthttp.AcquireResponse()
		result  ValidateResponse
	)

	defer func() {
		fiber.ReleaseAgent(agent)
		fasthttp.ReleaseResponse(resp)
	}()

	request.SetRequestURI(conf.Auth.CDKValidationURL)
	request.Header.SetMethod(fiber.MethodPost)
	request.Header.SetContentType(fiber.MIMEApplicationJSON)
	request.SetBody(body)

	if err := agent.Parse(); err != nil {
		l.logger.Error("Failed to parse request",
			zap.Error(err),
		)
		return 0, err
	}

	if err := agent.Do(request, resp); err != nil {
		l.logger.Error("Failed to send request",
			zap.Error(err),
		)
		return 0, err
	}

	if err := sonic.Unmarshal(resp.Body(), &result); err != nil {
		l.logger.Error("Failed to decode response",
			zap.Error(err),
		)
		return 0, err
	}

	var (
		code = result.Code
		msg  = result.Msg
	)
	switch {
	case code > 0:
		l.logger.Info("cdk validation failed",
			zap.Int("code", code),
			zap.String("msg", msg),
		)
		return 0, errs.New(code, fiber.StatusForbidden, msg, nil)
	case code < 0:
		l.logger.Error("CDK validation failed",
			zap.Int("code", code),
			zap.String("msg", msg),
		)
		return 0, errors.New("unknown error")
	}

	l.logger.Info("CDK validation success")

	return result.Data, nil
}

func (l *VersionLogic) GetDownloadInfo(ctx context.Context, rk string) (map[string]string, error) {
	info, err := l.loadDistributeInfo(ctx, rk)
	if err != nil {
		return nil, err
	}
	if err := l.checkNotBanned(ctx, info.Resource); err != nil {
		return nil, err
	}
	return downloadHeaders(info.RelPath, info.Filesize), nil
}

func downloadHeaders(relPath string, filesize int64) map[string]string {
	var contentType = fiber.MIMEOctetStream
	if ext := filepath.Ext(relPath); ext != "" {
		// 只要两种其他的先留着
		switch ext {
		case misc.ZipSuffix:
			contentType = misc.ContentTypeZip
		case misc.TgzSuffix:
			contentType = misc.ContentTypeTarGz
		}
	}
	return map[string]string{
		fiber.HeaderContentLength: strconv.FormatInt(filesize, 10),
		fiber.HeaderContentType:   contentType,
	}
}

type fullStorageWithHashes struct {
	storage    *ent.Storage
	fileHashes map[string]string
}

func (l *VersionLogic) fetchStorageInfoTuple(ctx context.Context, target, current int, system string, arch string) (*fullStorageWithHashes, *fullStorageWithHashes, error) {

	targetStorage, err := l.getFullUpdateStorageByCache(ctx, target, system, arch)
	if err != nil {
		return nil, nil, err
	}

	currentStorage, err := l.getFullUpdateStorageByCache(ctx, current, system, arch)
	if err != nil {
		return nil, nil, err
	}

	return targetStorage, currentStorage, nil
}

func (l *VersionLogic) getFullUpdateStorageByCache(ctx context.Context, versionId int, os, arch string) (*fullStorageWithHashes, error) {
	cg := l.cacheGroup
	cacheKey := cg.GetCacheKey(
		strconv.Itoa(versionId),
		os,
		arch,
	)
	var (
		decoded map[string]string
		loaded  bool
	)
	val, err := cg.FullUpdateStorageCache.ComputeIfAbsent(cacheKey, func() (*FullStorage, error) {
		full, hashes, err := l.storageLogic.GetFullUpdateStorageWithHashes(ctx, versionId, os, arch)
		if err != nil {
			return nil, err
		}
		decoded = hashes
		loaded = true
		return full, nil
	})
	if err != nil {
		return nil, err
	}
	full := *val
	if !loaded {
		decoded, err = filehash.DecodeHashes(full.HashFormat, full.HashData)
		if err != nil {
			return nil, err
		}
	}
	return &fullStorageWithHashes{
		storage:    full.Storage,
		fileHashes: decoded,
	}, nil
}

func (l *VersionLogic) getIncrementalInfoOrEmpty(ctx context.Context, target, current int, os, arch string) (*IncrementalUpdateInfo, error) {
	cacheKey := l.cacheGroup.GetCacheKey(
		strconv.Itoa(target),
		strconv.Itoa(current),
		os,
		arch,
	)
	val, err := l.cacheGroup.IncrementalUpdateInfoCache.ComputeIfAbsent(cacheKey, func() (*IncrementalUpdateInfo, error) {
		s, err := l.storageLogic.GetIncrementalUpdateStorage(ctx, target, current, os, arch)
		switch {
		case err != nil && ent.IsNotFound(err):
			return &IncrementalUpdateInfo{}, nil
		case err == nil:
			return &IncrementalUpdateInfo{Storage: s}, nil
		}
		return nil, err
	})
	if err != nil {
		return nil, err
	}
	return *val, err
}

// renewMutex extends the mutex every second until ctx is done. A failed extension is
// tried again on the next tick: a short redis outage must not let the lock expire while
// its holder still works, and once it has expired, extending fails harmlessly.
func renewMutex(ctx context.Context, mutex *redsync.Mutex) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			_, _ = mutex.ExtendContext(ctx)
		case <-ctx.Done():
			return
		}
	}

}

func (l *VersionLogic) UpdateReleaseNote(ctx context.Context, param UpdateReleaseNoteDetailParam) error {
	return l.versionRepo.UpdateVersionReleaseNote(ctx, param.VersionID, param.ReleaseNoteDetail)
}

func (l *VersionLogic) UpdateCustomData(ctx context.Context, param UpdateReleaseNoteSummaryParam) error {
	return l.versionRepo.UpdateVersionCustomData(ctx, param.VersionID, param.ReleaseNoteSummary)
}
