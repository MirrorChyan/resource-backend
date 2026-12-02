package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MirrorChyan/resource-backend/internal/config"
	"github.com/MirrorChyan/resource-backend/internal/ent"
	. "github.com/MirrorChyan/resource-backend/internal/logic/misc"
	"github.com/MirrorChyan/resource-backend/internal/middleware"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/MirrorChyan/resource-backend/internal/pkg/publiccdk"
	"github.com/MirrorChyan/resource-backend/internal/pkg/validator"
	"github.com/MirrorChyan/resource-backend/internal/pkg/vercomp"
	"github.com/bytedance/sonic"
	"github.com/redis/go-redis/v9"
	"github.com/valyala/fasthttp"

	"github.com/MirrorChyan/resource-backend/internal/logic"
	. "github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/pkg/restserver/response"
	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"
)

type VersionHandler struct {
	logger        *zap.Logger
	resourceLogic *logic.ResourceLogic
	versionLogic  *logic.VersionLogic
	verComparator *vercomp.VersionComparator
	collect       func(string, string, string)
}

func NewVersionHandler(
	logger *zap.Logger,
	resourceLogic *logic.ResourceLogic,
	versionLogic *logic.VersionLogic,
	verComparator *vercomp.VersionComparator,
) *VersionHandler {
	handler := &VersionHandler{
		logger:        logger,
		resourceLogic: resourceLogic,
		versionLogic:  versionLogic,
		verComparator: verComparator,
	}

	handler.collect = handler.getCollector()
	return handler
}

type tuple struct {
	rid     string
	version string
	ip      string
}

const (
	hllKeyPrefix    = "hll:resource:"
	activeSetPrefix = "active:resources:"
	viewKeyPrefix   = "sort:resources:request:"
	keyTTL          = time.Hour * 24 * 9
	longKeyTTL      = time.Hour * 24 * 32
	syncInterval    = 15 * time.Minute
)

func (h *VersionHandler) getCollector() func(string, string, string) {
	rdb := h.versionLogic.GetRedisClient()

	var ch = make(chan tuple, 1000)

	go func() {
		var (
			ctx           = context.Background()
			expiredHLL    = make(map[string]struct{})
			expiredActive = make(map[string]struct{})
			lastDate      string
		)
		for val := range ch {
			date := time.Now().Format("20060102")
			if date != lastDate {
				clear(expiredHLL)
				clear(expiredActive)
				lastDate = date
			}

			hllKey := hllKeyPrefix + val.rid + ":" + date
			if _, err := rdb.PFAdd(ctx, hllKey, val.ip).Result(); err != nil {
				h.logger.Warn("collector PFAdd error", zap.String("rid", val.rid), zap.Error(err))
				continue
			}
			if _, ok := expiredHLL[val.rid]; !ok {
				rdb.Expire(ctx, hllKey, keyTTL)
				expiredHLL[val.rid] = struct{}{}
			}

			activeKey := activeSetPrefix + date
			added, err := rdb.SAdd(ctx, activeKey, val.rid).Result()
			if err != nil {
				h.logger.Warn("collector SAdd error", zap.String("rid", val.rid), zap.Error(err))
				continue
			}
			if added > 0 {
				if _, ok := expiredActive[date]; !ok {
					rdb.Expire(ctx, activeKey, keyTTL)
					expiredActive[date] = struct{}{}
				}
			}
		}
	}()

	go func() {
		var (
			ctx      = context.Background()
			ticker   = time.NewTicker(syncInterval)
			lastDate = time.Now().Format("20060102")
		)
		defer ticker.Stop()
		for range ticker.C {
			currentDate := time.Now().Format("20060102")
			if currentDate != lastDate {
				h.doSyncDAU(ctx, lastDate)
				lastDate = currentDate
			}
			h.doSyncDAU(ctx, currentDate)
		}
	}()

	return func(rid string, version string, ip string) {
		arr := strings.Split(ip, ",")
		if len(arr) >= 2 {
			ip = arr[0]
		}
		ch <- tuple{
			rid:     strings.Clone(rid),
			version: strings.Clone(version),
			ip:      strings.Clone(ip),
		}
	}
}

func (h *VersionHandler) doSyncDAU(ctx context.Context, date string) {
	rdb := h.versionLogic.GetRedisClient()
	activeKey := activeSetPrefix + date
	rids, err := rdb.SMembers(ctx, activeKey).Result()
	if err != nil {
		h.logger.Warn("doSyncDAU SMembers error", zap.String("date", date), zap.Error(err))
		return
	}
	if len(rids) == 0 {
		return
	}

	viewKey := viewKeyPrefix + date
	for _, rid := range rids {
		hllKey := hllKeyPrefix + rid + ":" + date
		count, err := rdb.PFCount(ctx, hllKey).Result()
		if err != nil {
			h.logger.Warn("doSyncDAU PFCount error", zap.String("rid", rid), zap.Error(err))
			continue
		}
		if _, err := rdb.ZAdd(ctx, viewKey, redis.Z{
			Score:  float64(count),
			Member: rid,
		}).Result(); err != nil {
			h.logger.Warn("doSyncDAU ZAdd error", zap.String("rid", rid), zap.Error(err))
		}
	}
	rdb.Expire(ctx, viewKey, longKeyTTL)
}

func (h *VersionHandler) Register(r fiber.Router) {

	// for daily active user
	dau := middleware.NewDailyActiveUserRecorder(h.versionLogic.GetRedisClient())

	r.Get("/resources/:rid/latest", dau, h.GetLatest)
	r.Head("/resources/download/:key", h.HeadDownloadInfo)
	r.Get("/resources/download/:key", h.RedirectToDownload)

	// For Developer
	versions := r.Group("/resources/:rid/versions")
	versions.Use("/", middleware.NewValidateUploader())
	versions.Post("/", h.Create)
	versions.Post("/callback", h.CreateVersionCallBack)
	versions.Get("/status", h.GetVersionStatus)

	versions.Put("/release-note", h.UpdateReleaseNote)
	versions.Put("/custom-data", h.UpdateCustomData)
}

func (h *VersionHandler) bindRequiredParams(os, arch, channel *string) error {
	if err := bindPlatform(os, arch); err != nil {
		return err
	}

	*channel = strings.ToLower(*channel)
	if c, ok := ChannelMap[*channel]; !ok {
		return errs.ErrResourceInvalidChannel
	} else {
		*channel = c
	}
	return nil
}

// bindPlatform normalizes os and arch to the values packages are stored under.
func bindPlatform(os, arch *string) error {
	o, ok := OsMap[strings.ToLower(*os)]
	if !ok {
		return errs.ErrResourceInvalidOS
	}
	a, ok := ArchMap[strings.ToLower(*arch)]
	if !ok {
		return errs.ErrResourceInvalidArch
	}
	*os, *arch = o, a
	return nil
}

func (h *VersionHandler) Create(c *fiber.Ctx) error {

	resourceId := c.Params(ResourceKey)

	var req CreateVersionRequest
	if err := validator.ValidateBody(c, &req); err != nil {
		return err
	}

	if err := h.bindRequiredParams(&req.OS, &req.Arch, &req.Channel); err != nil {
		return err
	}

	token, err := h.versionLogic.CreatePreSignedUrl(c.UserContext(), CreateVersionParam{
		ResourceID: resourceId,
		Name:       req.Name,
		OS:         req.OS,
		Arch:       req.Arch,
		Channel:    req.Channel,
		Filename:   req.Filename,
	})
	if err != nil {
		return err
	}

	return c.JSON(response.Success(token))
}

func (h *VersionHandler) CreateVersionCallBack(c *fiber.Ctx) error {

	resourceId := c.Params(ResourceKey)

	var req CreateVersionCallBackRequest
	if err := validator.ValidateBody(c, &req); err != nil {
		return err
	}

	if err := h.bindRequiredParams(&req.OS, &req.Arch, &req.Channel); err != nil {
		return err
	}

	statusKey, err := h.versionLogic.ProcessCreateVersionCallback(c.UserContext(), CreateVersionCallBackParam{
		ResourceID: resourceId,
		Name:       req.Name,
		OS:         req.OS,
		Arch:       req.Arch,
		Channel:    req.Channel,
		Key:        req.Key,
	})
	if err != nil {
		return err
	}

	return c.JSON(response.Success(&CreateVersionCallBackResponseData{StatusKey: statusKey}))
}

func (h *VersionHandler) doValidateCDK(info *GetLatestVersionRequest, resourceId, ip string) (int64, error) {

	h.logger.Info("Validating CDK")

	body, err := sonic.Marshal(ValidateCDKRequest{
		CDK:      info.CDK,
		Resource: resourceId,
		UA:       info.UserAgent,
		IP:       ip,
	})

	if err != nil {
		h.logger.Error("Failed to marshal JSON",
			zap.Error(err),
		)
		return 0, err
	}

	var (
		conf    = config.GConfig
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
		h.logger.Error("Failed to parse request",
			zap.Error(err),
		)
		return 0, err
	}

	if err := agent.Do(request, resp); err != nil {
		h.logger.Error("Failed to send request",
			zap.Error(err),
		)
		return 0, err
	}

	if err := sonic.Unmarshal(resp.Body(), &result); err != nil {
		h.logger.Error("Failed to decode response",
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
		h.logger.Info("cdk validation failed",
			zap.Int("code", code),
			zap.String("msg", msg),
		)
		return 0, errs.New(code, fiber.StatusForbidden, msg, nil)
	case code < 0:
		h.logger.Error("CDK validation failed",
			zap.Int("code", code),
			zap.String("msg", msg),
		)
		return 0, errors.New("unknown error")
	}

	h.logger.Info("CDK validation success")

	return result.Data, nil
}

func (h *VersionHandler) doHandleGetLatestParam(c *fiber.Ctx) (*GetLatestVersionRequest, error) {

	var req GetLatestVersionRequest
	if err := validator.ValidateQuery(c, &req); err != nil {
		return nil, err
	}

	req.ResourceID = c.Params(ResourceKey)

	err := h.bindRequiredParams(&req.OS, &req.Arch, &req.Channel)
	if err != nil {
		return nil, err
	}

	return &req, nil
}

func (h *VersionHandler) GetLatest(c *fiber.Ctx) error {

	param, err := h.doHandleGetLatestParam(c)
	if err != nil {
		return err
	}

	var (
		ctx            = c.UserContext()
		ip             = c.IP()
		resourceId     = param.ResourceID
		currentVersion = param.CurrentVersion
		cdk            = param.CDK
		system         = param.OS
		arch           = param.Arch
		channel        = param.Channel
	)

	latest, err := h.versionLogic.GetMultiLatestVersionInfo(ctx, resourceId, system, arch, channel)
	if err != nil {
		return err
	}

	var data = &QueryLatestResponseData{
		VersionName:   latest.VersionName,
		VersionNumber: latest.VersionNumber,
		ReleaseNote:   latest.ReleaseNote,
		Channel:       channel,
		OS:            system,
		Arch:          arch,
	}

	h.collect(resourceId, currentVersion, ip)

	if cdk == "" {
		if latest.VersionName == currentVersion {
			data.ReleaseNote = "placeholder"
		}
		resp := response.Success(data, "current resource latest version is "+latest.VersionName)
		return c.JSON(resp)
	}

	var (
		ts   int64
		mode string
	)
	if exp, ok := publiccdk.Match(cdk, resourceId); ok {
		ts, mode = exp, CDKModePublic
		h.logger.Info("public cdk hit",
			zap.String("rid", resourceId),
			zap.String("ip", ip),
		)
	} else {
		ts, err = h.doValidateCDK(param, resourceId, ip)
		if err != nil {
			if biz, ok := errors.AsType[*errs.Error](err); ok {
				return biz.WithDetails(data)
			}
			return err
		}
	}

	if latest.VersionName == currentVersion {
		data.ReleaseNote = "placeholder"
		data.CDKExpiredTime = ts
		resp := response.Success(data, "current version is latest")
		return c.JSON(resp)
	}

	result, err := h.versionLogic.GetUpdateInfo(ctx, UpdateRequestParam{
		ResourceId:         resourceId,
		CurrentVersionName: currentVersion,
		TargetVersionInfo:  latest,
	})
	if err != nil {
		return err
	}

	url, err := h.versionLogic.GetDistributeURL(&DistributeInfo{
		CDK:      cdk,
		UA:       param.UserAgent,
		IP:       ip,
		Resource: resourceId,
		Version:  latest.VersionName,
		Filesize: result.Filesize,
		RelPath:  result.RelPath,
		Mode:     mode,
	})
	if err != nil {
		return err
	}

	data.SHA256 = result.SHA256
	data.Filesize = result.Filesize
	data.UpdateType = result.UpdateType
	data.CustomData = latest.CustomData
	data.CDKExpiredTime = ts
	data.Url = url

	return c.JSON(response.Success(data))
}

func (h *VersionHandler) RedirectToDownload(c *fiber.Ctx) error {
	var (
		rk  = c.Params("key")
		ctx = c.UserContext()
	)

	url, err := h.versionLogic.GetDistributeLocation(ctx, rk)
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return errResourceNotFound
		}
		return err
	}
	h.logger.Info("RedirectToDownload",
		zap.String("distribute key", rk),
		zap.String("download url", url),
	)
	return c.Redirect(url)
}

func (h *VersionHandler) HeadDownloadInfo(c *fiber.Ctx) error {
	var (
		rk  = c.Params("key")
		ctx = c.UserContext()
	)

	info, err := h.versionLogic.GetDownloadInfo(ctx, rk)
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return errResourceNotFound
		}
		h.logger.Error("Failed to get download info",
			zap.String("distribute key", rk),
			zap.Error(err),
		)
		return err
	}

	for k, v := range info {
		c.Response().Header.Set(k, v)
	}
	return nil
}

const (
	releaseNoteMaxRunes = 25000
	customDataMaxBytes  = 25000
)

// These mirror what response.BusinessError renders: a plain business response
// carrying no biz code. Deliberately not errs.ErrResourceNotFound & co., whose
// biz codes (8001 ...) are client-visible and would change these responses.
// Note errs.Error.Is compares the biz code only, so all three compare equal to
// each other -- never use them as errors.Is targets.
var (
	errResourceNotFound  = errs.New(response.CodeBusiness, fiber.StatusNotFound, "resource not found", nil)
	errInvalidParam      = errs.New(response.CodeBusiness, fiber.StatusBadRequest, "invalid param", nil)
	errCustomDataTooLong = errs.New(response.CodeBusiness, fiber.StatusBadRequest, fmt.Sprintf("custom data too long, max length is %d", customDataMaxBytes), nil)
)

// doPrepareVersionMetaUpdate runs the prelude shared by UpdateReleaseNote and
// UpdateCustomData: the resource existence check and the request body parse. A banned
// resource is reported as not found.
func (h *VersionHandler) doPrepareVersionMetaUpdate(c *fiber.Ctx, resourceId string) (*UpdateVersionMetaRequest, error) {

	resExist, err := h.resourceLogic.Available(c.UserContext(), resourceId)
	switch {
	case err != nil:
		h.logger.Error("Failed to check if resource exists",
			zap.Error(err),
		)
		return nil, errs.NewUnexpected("internal server error", err)

	case !resExist:
		h.logger.Info("Resource not found",
			zap.String("resource id", resourceId),
		)
		return nil, errResourceNotFound

	}

	req := &UpdateVersionMetaRequest{}
	if err := c.BodyParser(req); err != nil {
		h.logger.Error("failed to parse request body",
			zap.Error(err),
			zap.String("input", string(c.Body())),
		)
		return nil, errInvalidParam
	}

	return req, nil
}

// doLoadVersionForMetaUpdate normalizes the channel and resolves (creating it
// when missing) the version the metadata update targets.
func (h *VersionHandler) doLoadVersionForMetaUpdate(ctx context.Context, resourceId string, req *UpdateVersionMetaRequest) (*ent.Version, error) {

	ch, ok := ChannelMap[req.Channel]
	if !ok {
		return nil, errors.New("invalid channel")
	}
	req.Channel = ch

	ver, err := h.versionLogic.LoadStoreNewVersionTx(ctx, resourceId, req.VersionName, req.Channel)
	if err != nil {
		h.logger.Error("failed to load store version",
			zap.String("resource id", resourceId),
			zap.String("version name", req.VersionName),
			zap.Error(err),
		)
		return nil, errs.NewUnexpected("internal server error", err)
	}

	return ver, nil
}

// doReportVersionMetaUpdateErr logs a failed metadata write and reports it as an
// internal error.
func (h *VersionHandler) doReportVersionMetaUpdateErr(what, resourceId, versionName string, err error) error {
	h.logger.Error("failed to update version "+what,
		zap.String("resource id", resourceId),
		zap.String("version name", versionName),
		zap.Error(err),
	)
	return errs.NewUnexpected("internal server error", err)
}

func (h *VersionHandler) UpdateReleaseNote(c *fiber.Ctx) error {

	var (
		ctx        = c.UserContext()
		resourceId = c.Params(ResourceKey)
	)

	req, err := h.doPrepareVersionMetaUpdate(c, resourceId)
	if err != nil {
		return err
	}

	req.Content = truncateUTF8Runes(req.Content, releaseNoteMaxRunes)

	ver, err := h.doLoadVersionForMetaUpdate(ctx, resourceId, req)
	if err != nil {
		return err
	}

	if err := h.versionLogic.UpdateReleaseNote(ctx, UpdateReleaseNoteDetailParam{
		VersionID:         ver.ID,
		ReleaseNoteDetail: req.Content,
	}); err != nil {
		return h.doReportVersionMetaUpdateErr("release note", resourceId, req.VersionName, err)
	}

	h.doEvictCache(resourceId)

	return c.JSON(response.Success(nil))
}

func (h *VersionHandler) UpdateCustomData(c *fiber.Ctx) error {

	var (
		ctx        = c.UserContext()
		resourceId = c.Params(ResourceKey)
	)

	req, err := h.doPrepareVersionMetaUpdate(c, resourceId)
	if err != nil {
		return err
	}

	if len(req.Content) > customDataMaxBytes {
		return errCustomDataTooLong
	}

	ver, err := h.doLoadVersionForMetaUpdate(ctx, resourceId, req)
	if err != nil {
		return err
	}

	if err := h.versionLogic.UpdateCustomData(ctx, UpdateReleaseNoteSummaryParam{
		VersionID:          ver.ID,
		ReleaseNoteSummary: req.Content,
	}); err != nil {
		return h.doReportVersionMetaUpdateErr("custom data", resourceId, req.VersionName, err)
	}

	h.doEvictCache(resourceId)

	return c.JSON(response.Success(nil))
}

func (h *VersionHandler) GetVersionStatus(c *fiber.Ctx) error {
	var req GetVersionStatusRequest
	if err := validator.ValidateQuery(c, &req); err != nil {
		return err
	}

	ctx := c.UserContext()

	status, err := h.versionLogic.GetProcessingStatus(ctx, req.Key)
	if err != nil {
		return err
	}

	return c.JSON(response.Success(&GetVersionStatusResponseData{
		Status: int(status),
	}))
}

func (h *VersionHandler) doEvictCache(resourceId string) {
	// The cache does not support iteration to temporarily clear all
	cg := h.versionLogic.GetCacheGroup()
	for _, system := range TotalOs {
		for _, arch := range TotalArch {
			for _, channel := range TotalChannel {
				key := cg.GetCacheKey(resourceId, system, arch, channel)
				cg.MultiVersionInfoCache.Delete(key)
			}
		}
	}
}

func truncateUTF8Runes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}
