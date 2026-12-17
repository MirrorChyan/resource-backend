package logic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/MirrorChyan/resource-backend/internal/config"
	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/ent/version"
	"github.com/MirrorChyan/resource-backend/internal/logic/misc"
	"github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
	"github.com/MirrorChyan/resource-backend/internal/pkg/ipa"
	"github.com/MirrorChyan/resource-backend/internal/repo"
	"github.com/bytedance/sonic"
	"github.com/go-redsync/redsync/v4"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

type StorageLogic struct {
	logger       *zap.Logger
	storageRepo  *repo.Storage
	resourceRepo *repo.Resource
	rawQuery     *repo.RawQuery
	sync         *redsync.Redsync
	RootDir      string
	OSSDir       string
}

func NewStorageLogic(
	logger *zap.Logger,
	storageRepo *repo.Storage,
	resourceRepo *repo.Resource,
	rawQuery *repo.RawQuery,
	sync *redsync.Redsync,
) *StorageLogic {
	// change to configurable, this is only a temporary solution
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return &StorageLogic{
		logger:       logger,
		resourceRepo: resourceRepo,
		storageRepo:  storageRepo,
		rawQuery:     rawQuery,
		sync:         sync,
		RootDir:      filepath.Join(dir, "storage"),
		OSSDir:       filepath.Join(dir, "oss"),
	}
}

func (l *StorageLogic) CreateFullUpdateStorage(ctx context.Context,
	verID int, os, arch, path string,
	fileType types.FileType, hash string,
	size int64,
	fileHashes map[string]string,
	app *ipa.Info,
) (*ent.Storage, error) {
	storage, err := l.storageRepo.CreateFullUpdateStorage(ctx, verID,
		os, arch, path, hash,
		fileType, size,
		fileHashes, app,
	)
	if err != nil {
		l.logger.Error("create full update storage failed",
			zap.Error(err),
		)
		return nil, err
	}

	return storage, nil
}

func (l *StorageLogic) CreateIncrementalUpdateStorage(ctx context.Context, tx *ent.Tx,
	target, current int, filetype string, filesize int64,
	os, arch, path, hashes string,
) (*ent.Storage, error) {
	storage, err := l.storageRepo.CreateIncrementalUpdateStorage(ctx, tx, target, current,
		filetype, filesize,
		os, arch, path, hashes,
	)
	if err != nil {
		l.logger.Error("create incremental update storage failed",
			zap.Error(err),
		)
		return nil, err
	}

	return storage, nil
}

func (l *StorageLogic) CheckStorageExist(ctx context.Context, verID int, os, arch string) (bool, error) {
	exist, err := l.storageRepo.CheckStorageExist(ctx, verID, os, arch)
	if err != nil {
		l.logger.Error("check storage exist failed",
			zap.Error(err),
		)
		return false, err
	}

	return exist, nil
}

func (l *StorageLogic) GetFullUpdateStorage(ctx context.Context, versionId int, os, arch string) (*ent.Storage, error) {
	return l.storageRepo.GetFullUpdateStorage(ctx, versionId, os, arch)
}

func (l *StorageLogic) GetFullUpdateStorageWithHashes(ctx context.Context, versionId int, os, arch string) (*model.FullStorage, map[string]string, error) {
	return l.storageRepo.GetFullUpdateStorageWithHashes(ctx, versionId, os, arch)
}

func (l *StorageLogic) GetAppMeta(ctx context.Context, storageID int) (*ent.StorageAppMeta, error) {
	return l.storageRepo.GetAppMeta(ctx, storageID)
}

func (l *StorageLogic) GetAppIcon(ctx context.Context, storageID int) ([]byte, error) {
	return l.storageRepo.GetAppIcon(ctx, storageID)
}

func (l *StorageLogic) GetPlatformPackage(ctx context.Context, rid string, storageID int, os string) (*ent.Storage, error) {
	return l.storageRepo.GetPlatformPackage(ctx, rid, storageID, os)
}

func (l *StorageLogic) GetFileHashes(ctx context.Context, storageID int) (map[string]string, error) {
	return l.storageRepo.GetFileHashes(ctx, storageID)
}

func (l *StorageLogic) GetIncrementalUpdateStorage(ctx context.Context, targerVerID, currentVerID int, os, arch string) (*ent.Storage, error) {
	return l.storageRepo.GetIncrementalUpdateStorage(ctx, targerVerID, currentVerID, os, arch)
}

func (l *StorageLogic) BuildVersionStorageDirPath(resID string, verID int, os, arch string) string {
	platformDir := l.getPlatformDirName(os, arch)
	verIDStr := strconv.Itoa(verID)
	return filepath.Join(l.RootDir, resID, verIDStr, platformDir)
}

func (l *StorageLogic) getPlatformDirName(os, arch string) string {
	if os == "" && arch == "" {
		return "any"
	}
	if os == "" {
		return fmt.Sprintf("any-%s", arch)
	}
	if arch == "" {
		return fmt.Sprintf("%s-any", os)
	}
	return fmt.Sprintf("%s-%s", os, arch)
}

func (l *StorageLogic) BuildVersionResourceStorageDirPath(resID string, verID int, os, arch string) string {
	return filepath.Join(l.BuildVersionStorageDirPath(resID, verID, os, arch), "resource")
}

func (l *StorageLogic) BuildVersionResourceStoragePath(resID string, verID int, os, arch, filename string) string {
	return filepath.Join(l.BuildVersionStorageDirPath(resID, verID, os, arch), filename)
}

func (l *StorageLogic) BuildVersionPatchStorageDirPath(resID string, verID int, os, arch string) string {
	return filepath.Join(l.BuildVersionStorageDirPath(resID, verID, os, arch), "patch")
}

func (l *StorageLogic) UpdateStoragePackageHash(ctx context.Context, id int, hash string) error {
	return l.storageRepo.UpdateStoragePackageHash(ctx, id, hash)
}

func (l *StorageLogic) CreatePackStorage(ctx context.Context, verID int,
	os, arch, path, hash string, size int64,
	objects map[string]string, commit string, createdAt time.Time,
) (*ent.Storage, error) {
	return l.storageRepo.CreatePackStorage(ctx, verID, os, arch, path, hash, size, objects, commit, createdAt)
}

func (l *StorageLogic) RepublishStorage(ctx context.Context, id, verID int, at time.Time,
	channel *version.Channel, pkg *repo.RestoredPackage,
) (bool, error) {
	return l.storageRepo.RepublishStorage(ctx, id, verID, at, channel, pkg)
}

func (l *StorageLogic) ListPurgedIncrementalStorages(ctx context.Context, verID int, os, arch string) ([]*ent.Storage, error) {
	return l.storageRepo.ListPurgedIncrementalStorages(ctx, verID, os, arch)
}

func (l *StorageLogic) DeleteStorages(ctx context.Context, ids ...int) error {
	return l.storageRepo.DeleteStorages(ctx, ids...)
}

// LockResource serializes the changes to which packages of a resource are the newest:
// the purge removes the packages of all but the newest versions, and republishing a pack
// version makes an older one the newest, so neither may act on what the other just read.
// The lock is held until unlock is called.
func (l *StorageLogic) LockResource(ctx context.Context, resourceId string) (unlock func(), err error) {
	mutex := l.sync.NewMutex(misc.ResourceStorageLockKey(resourceId),
		redsync.WithExpiry(10*time.Second),
		// purging a resource or writing a package may take minutes
		redsync.WithTries(600),
		redsync.WithRetryDelay(time.Second),
	)
	if err := mutex.LockContext(ctx); err != nil {
		return nil, fmt.Errorf("failed to lock the storages of resource %s: %w", resourceId, err)
	}
	renew, stop := context.WithCancel(context.Background())
	go renewMutex(renew, mutex)
	return func() {
		stop()
		if ok, err := mutex.Unlock(); !ok || err != nil {
			l.logger.Warn("failed to unlock the storages of resource",
				zap.String("resource id", resourceId),
				zap.Error(err),
			)
		}
	}, nil
}

func (l *StorageLogic) ClearOldStorages(ctx context.Context) error {
	resource, err := l.resourceRepo.GetFullResource(ctx)
	if err != nil {
		l.logger.Error("failed to get resource",
			zap.Error(err),
		)
		return err
	}
	var wg errgroup.Group
	for _, val := range resource {
		wg.Go(func() error {
			defer func() {
				if e := recover(); e != nil {
					l.logger.Error("failed to purge resource",
						zap.String("resource id", val.ID),
						zap.Any("panic error", e),
					)
				}
			}()
			if err := l.doPurgeResource(ctx, val.ID); len(err) > 0 {
				je := errors.Join(err...)
				l.logger.Error("failed to purge resource",
					zap.String("resource id", val.ID),
					zap.Error(je),
				)
				doErrorNotify(l.logger, strings.Join([]string{val.ID, je.Error()}, ","))
				return je
			}
			return nil
		})
	}

	return wg.Wait()
}

func (l *StorageLogic) doPurgeResource(ctx context.Context, resourceId string) []error {
	var el []error
	unlock, err := l.LockResource(ctx, resourceId)
	if err != nil {
		return append(el, err)
	}
	defer unlock()

	info, err := l.rawQuery.GetReadyToPurgeInfo(resourceId)
	switch {
	case err != nil:
		return append(el, err)
	case len(info) == 0:
		return nil
	}

	for _, val := range info {
		var (
			key = filepath.Join(val.ResourceId, strconv.Itoa(val.VersionId), l.getPlatformDirName(val.OS, val.Arch))
			od  = filepath.Join(l.OSSDir, key)
			ld  = filepath.Join(l.RootDir, key)
		)
		l.logger.Info("clear old storage",
			zap.String("oss dir", od),
			zap.String("local dir", ld),
		)
		removed := true
		if err := os.RemoveAll(od); err != nil {
			l.logger.Error("failed to remove old storage",
				zap.String("oss dir", od),
				zap.Error(err),
			)
			el = append(el, err)
			removed = false
		}
		if err := os.RemoveAll(ld); err != nil {
			l.logger.Error("failed to remove local storage",
				zap.String("local dir", ld),
				zap.Error(err),
			)
			el = append(el, err)
			removed = false
		}
		if !removed {
			// keep package_path so the next purge retries; clearing it now would orphan the files
			continue
		}

		// drop the local version directory once its last platform is gone
		// (the OSS mount collapses empty prefixes by itself)
		removeDirIfEmpty(filepath.Dir(ld))

		err := l.storageRepo.PurgeStorageInfo(ctx, val.StorageId)
		if err != nil {
			l.logger.Error("failed to purge storage info",
				zap.Int("storage id", val.StorageId),
				zap.Error(err),
			)
			return append(el, err)
		}
	}
	return el
}

// removeDirIfEmpty removes dir only when it is empty; a non-empty or missing dir is left as is.
func removeDirIfEmpty(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 0 {
		return
	}
	_ = os.Remove(dir)
}

func doErrorNotify(l *zap.Logger, msg string) {
	var (
		cfg = config.GConfig
	)
	webhook := cfg.Extra.PurgeErrorWebhook
	if webhook == "" {
		return
	}
	buf, e := sonic.Marshal(map[string]string{
		"msg": msg,
	})
	if e != nil {
		l.Warn("Failed to marshal CreateNewVersion callback")
		return
	}
	resp, err := http.Post(webhook, "application/json", bytes.NewBuffer(buf))
	if err != nil {
		l.Warn("Failed to send CreateNewVersion callback")
		return
	}
	_ = resp.Body.Close()
}
