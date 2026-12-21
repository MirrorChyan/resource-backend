package logic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/logic/misc"
	. "github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/MirrorChyan/resource-backend/internal/pkg/publiccdk"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const (
	// caches the cdk validation by the hash of the cdk: signing tools fetch their sources
	// on every launch
	altSourceCDKPrefix = "altsource:cdk"
	// shorter, so that a renewed cdk works soon
	altSourceCDKAcceptedTTL = 10 * time.Minute
	altSourceCDKRefusedTTL  = time.Minute
)

// AltSourceLogic serves the AltSource of the iOS app of a resource to signing tools such
// as SideStore and Feather. Its URLs carry the cdk, as the tools send no other credential.
type AltSourceLogic struct {
	logger *zap.Logger
	v      *VersionLogic
}

func NewAltSourceLogic(logger *zap.Logger, versionLogic *VersionLogic) *AltSourceLogic {
	return &AltSourceLogic{
		logger: logger,
		v:      versionLogic,
	}
}

type AltSourceRequest struct {
	ResourceID string
	CDK        string
	Channel    string
	IP         string
	UA         string
	// BaseURL has no trailing slash
	BaseURL string
}

func (r *AltSourceRequest) link(elems ...string) string {
	parts := []string{r.BaseURL, "resources", url.PathEscape(r.ResourceID), "altsource"}
	for _, e := range elems {
		parts = append(parts, url.PathEscape(e))
	}
	return strings.Join(parts, "/")
}

// GetSource lists the latest version of the channel. For a refused cdk it lists no app
// and tells why: signing tools show the text of a source, not the body of an error.
func (l *AltSourceLogic) GetSource(ctx context.Context, req AltSourceRequest) (*AltSource, error) {
	var (
		rid = req.ResourceID
	)
	latest, err := l.v.GetMultiLatestVersionInfo(ctx, rid, misc.OSiOS, misc.IOSArch, req.Channel)
	if err != nil {
		return nil, err
	}
	res, err := l.v.resourceLogic.servingInfo(ctx, rid)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, errs.ErrResourceNotFound
	}
	full, err := l.v.getFullUpdateStorageByCache(ctx, latest.VersionId, misc.OSiOS, misc.IOSArch)
	if err != nil {
		return nil, err
	}
	st := full.storage
	meta, err := l.appMeta(ctx, st.ID)
	if ent.IsNotFound(err) {
		l.logger.Error("the latest iOS package has no app meta",
			zap.String("resource id", rid),
			zap.Int("storage id", st.ID),
		)
		return nil, errs.ErrResourceNotFound
	}
	if err != nil {
		return nil, err
	}

	name := res.Name
	if req.Channel != types.ChannelStable.String() {
		name = fmt.Sprintf("%s (%s)", res.Name, req.Channel)
	}
	var (
		sid     = strconv.Itoa(st.ID)
		iconURL = req.link("icon", sid)
	)
	source := &AltSource{
		Name:        name,
		Identifier:  strings.Join([]string{"mirrorchyan", rid, req.Channel}, "."),
		Description: res.Description,
		IconURL:     iconURL,
		Apps:        []AltSourceApp{},
		News:        []AltSourceNews{},
	}

	if refusal := l.cdkRefusal(ctx, req); refusal != "" {
		now := time.Now().UTC()
		source.Subtitle = refusal
		source.News = append(source.News, AltSourceNews{
			Title:      "CDK 无法使用 / CDK not usable",
			Identifier: "cdk-refused-" + now.Format("20060102"),
			Caption:    refusal,
			Date:       now.Format(time.DateOnly),
		})
		return source, nil
	}

	var (
		date        = st.CreatedAt.UTC().Format(time.RFC3339)
		downloadURL = req.link(req.CDK, "ipa", sid)
		description = res.Description
	)
	if description == "" {
		description = res.Name
	}
	entitlements := meta.Entitlements
	if entitlements == nil {
		entitlements = []string{}
	}
	privacy := meta.Privacy
	if privacy == nil {
		privacy = map[string]string{}
	}
	source.Apps = append(source.Apps, AltSourceApp{
		Name:             res.Name,
		BundleIdentifier: meta.BundleID,
		// neither the IPA nor the upload tells who develops the app
		DeveloperName:        res.Name,
		LocalizedDescription: description,
		IconURL:              iconURL,
		Versions: []AltSourceVersion{{
			Version:              meta.Version,
			BuildVersion:         meta.Build,
			MarketingVersion:     latest.VersionName,
			Date:                 date,
			LocalizedDescription: latest.ReleaseNote,
			DownloadURL:          downloadURL,
			Size:                 st.FileSize,
			SHA256:               st.PackageHashSha256,
			MinOSVersion:         meta.MinOsVersion,
		}},
		AppPermissions: AltSourcePermissions{
			Entitlements: entitlements,
			Privacy:      privacy,
		},
		Version:            meta.Version,
		VersionDate:        date,
		VersionDescription: latest.ReleaseNote,
		DownloadURL:        downloadURL,
		Size:               st.FileSize,
	})
	return source, nil
}

// cdkRefusal returns why the cdk is refused, "" when it is not. A failure of the service
// refuses nothing: GetDownloadLocation validates the cdk again.
func (l *AltSourceLogic) cdkRefusal(ctx context.Context, req AltSourceRequest) string {
	// an open-access cdk would list an app that it cannot download
	if _, ok := publiccdk.Match(req.CDK, req.ResourceID); ok {
		return misc.PublicCDKNotDownloadableError.Message()
	}
	var (
		rdb = l.v.rdb
		sum = sha256.Sum256([]byte(req.CDK))
		key = strings.Join([]string{altSourceCDKPrefix, req.ResourceID, hex.EncodeToString(sum[:])}, ":")
	)
	refusal, err := rdb.Get(ctx, key).Result()
	switch {
	case err == nil:
		return refusal
	case !errors.Is(err, redis.Nil):
		l.logger.Warn("failed to read the cached cdk validation",
			zap.String("resource id", req.ResourceID),
			zap.Error(err),
		)
	}

	_, err = l.v.ValidateCDK(ValidateCDKRequest{
		CDK:      req.CDK,
		Resource: req.ResourceID,
		UA:       req.UA,
		IP:       req.IP,
	})
	ttl := altSourceCDKAcceptedTTL
	if biz, ok := errors.AsType[*errs.Error](err); ok {
		refusal, ttl = biz.Message(), altSourceCDKRefusedTTL
		if refusal == "" {
			refusal = fmt.Sprintf("CDK 校验失败 / CDK refused (%d)", biz.BizCode())
		}
	} else if err != nil {
		l.logger.Warn("cdk validation failed, the source is served",
			zap.String("resource id", req.ResourceID),
			zap.Error(err),
		)
		return ""
	}
	if err := rdb.Set(ctx, key, refusal, ttl).Err(); err != nil {
		l.logger.Warn("failed to cache the cdk validation",
			zap.String("resource id", req.ResourceID),
			zap.Error(err),
		)
	}
	return refusal
}

func (l *AltSourceLogic) appMeta(ctx context.Context, storageID int) (*ent.StorageAppMeta, error) {
	cg := l.v.cacheGroup
	val, err := cg.AppMetaCache.ComputeIfAbsent(cg.GetCacheKey(strconv.Itoa(storageID)), func() (*ent.StorageAppMeta, error) {
		return l.v.storageLogic.GetAppMeta(ctx, storageID)
	})
	if err != nil {
		return nil, err
	}
	return *val, nil
}

type AltSourceDownloadRequest struct {
	ResourceID string
	CDK        string
	StorageID  int
	IP         string
	UA         string
}

// GetDownloadLocation redeems the download like a download key. Its link stays valid as
// long as the package is kept: a signing tool may download what a source lists days later.
//
// The link stands in for a download key, so the cdk is validated first, as /latest does
// before it gives out one. A failure of the validation service refuses the download.
func (l *AltSourceLogic) GetDownloadLocation(ctx context.Context, req AltSourceDownloadRequest) (string, error) {
	pkg, err := l.platformPackage(ctx, req.ResourceID, req.StorageID)
	if err != nil {
		return "", err
	}
	mode := misc.CDKModeNormal
	if _, ok := publiccdk.Match(req.CDK, req.ResourceID); ok {
		// redeemDistribute refuses it before the validation service
		mode = misc.CDKModePublic
	} else if _, err := l.v.ValidateCDK(ValidateCDKRequest{
		CDK:      req.CDK,
		Resource: req.ResourceID,
		UA:       req.UA,
		IP:       req.IP,
	}); err != nil {
		return "", err
	}
	return l.v.redeemDistribute(ctx, &DistributeInfo{
		CDK:      req.CDK,
		UA:       req.UA,
		IP:       req.IP,
		Resource: req.ResourceID,
		Version:  pkg.Edges.Version.Name,
		Filesize: pkg.FileSize,
		RelPath:  l.v.cleanTwiceStoragePath(pkg.PackagePath),
		Mode:     mode,
	})
}

// GetDownloadHeaders counts no download.
func (l *AltSourceLogic) GetDownloadHeaders(ctx context.Context, rid string, storageID int) (map[string]string, error) {
	pkg, err := l.platformPackage(ctx, rid, storageID)
	if err != nil {
		return nil, err
	}
	return downloadHeaders(pkg.PackagePath, pkg.FileSize), nil
}

// GetIcon returns nil when the IPA has no icon.
func (l *AltSourceLogic) GetIcon(ctx context.Context, rid string, storageID int) ([]byte, error) {
	if _, err := l.platformPackage(ctx, rid, storageID); err != nil {
		return nil, err
	}
	icon, err := l.v.storageLogic.GetAppIcon(ctx, storageID)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return icon, err
}

// platformPackage finds no package that is purged, of another resource or platform, or
// of a banned resource.
func (l *AltSourceLogic) platformPackage(ctx context.Context, rid string, storageID int) (*ent.Storage, error) {
	if err := l.v.checkNotBanned(ctx, rid); err != nil {
		return nil, err
	}
	pkg, err := l.v.storageLogic.GetPlatformPackage(ctx, rid, storageID, misc.OSiOS)
	if ent.IsNotFound(err) {
		return nil, errs.ErrResourceNotFound
	}
	return pkg, err
}
