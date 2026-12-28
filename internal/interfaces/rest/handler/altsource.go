package handler

import (
	"errors"
	"net/url"
	"strings"

	"github.com/MirrorChyan/resource-backend/internal/config"
	"github.com/MirrorChyan/resource-backend/internal/logic"
	. "github.com/MirrorChyan/resource-backend/internal/logic/misc"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const (
	altSourcePath = "/resources/:rid/altsource"
	altSourceIcon = "icon"
)

// registerAltSource mounts the AltSource routes; all but the icon carry the cdk.
func (h *VersionHandler) registerAltSource(r fiber.Router, dau fiber.Handler) {
	g := r.Group(altSourcePath)
	g.Get("/"+altSourceIcon+"/:sid", h.GetAltSourceIcon)
	// answers a probe without counting it as a download
	g.Head("/:cdk/ipa/:sid", h.HeadAltSourcePackage)
	g.Get("/:cdk/ipa/:sid", h.RedirectToAltSourcePackage)
	g.Get("/:cdk", dau, h.GetAltSource)
}

func publicBaseURL(c fiber.Ctx) string {
	if base := config.GConfig.Extra.PublicBaseURL; base != "" {
		return strings.TrimRight(base, "/")
	}
	return c.BaseURL()
}

func (h *VersionHandler) GetAltSource(c fiber.Ctx) error {
	var (
		rid = c.Params(ResourceKey)
		ip  = c.IP()
	)
	channel, ok := ChannelMap[strings.ToLower(c.Query("channel"))]
	if !ok {
		return errs.ErrResourceInvalidChannel
	}

	source, err := h.altSourceLogic.GetSource(c.Context(), logic.AltSourceRequest{
		ResourceID: rid,
		CDK:        altSourceCDK(c),
		Channel:    channel,
		IP:         ip,
		UA:         c.Get(fiber.HeaderUserAgent),
		BaseURL:    publicBaseURL(c),
	})
	if err != nil {
		return err
	}
	h.collect(rid, "", ip)

	// a new version must show on the next refresh
	c.Set(fiber.HeaderCacheControl, "no-cache")
	return c.JSON(source)
}

// altSourceCDK unescapes the cdk, which the links of the source escape.
func altSourceCDK(c fiber.Ctx) string {
	cdk := c.Params("cdk")
	if unescaped, err := url.PathUnescape(cdk); err == nil {
		return unescaped
	}
	return cdk
}

func altSourcePackageID(c fiber.Ctx) int {
	// 0 when it is no number
	return max(fiber.Params[int](c, "sid"), 0)
}

// altSourceNotFound answers like an expired download key.
func altSourceNotFound(err error) error {
	if errors.Is(err, redis.Nil) || errors.Is(err, errs.ErrResourceNotFound) {
		return errResourceNotFound
	}
	return err
}

func (h *VersionHandler) RedirectToAltSourcePackage(c fiber.Ctx) error {
	var (
		rid = c.Params(ResourceKey)
		sid = altSourcePackageID(c)
	)
	if sid == 0 {
		return errResourceNotFound
	}
	url, err := h.altSourceLogic.GetDownloadLocation(c.Context(), logic.AltSourceDownloadRequest{
		ResourceID: rid,
		CDK:        altSourceCDK(c),
		StorageID:  sid,
		IP:         c.IP(),
		UA:         c.Get(fiber.HeaderUserAgent),
	})
	if err != nil {
		return altSourceNotFound(err)
	}
	h.logger.Info("RedirectToAltSourcePackage",
		zap.String("rid", rid),
		zap.Int("storage id", sid),
	)
	return c.Redirect().Status(fiber.StatusFound).To(url)
}

func (h *VersionHandler) HeadAltSourcePackage(c fiber.Ctx) error {
	sid := altSourcePackageID(c)
	if sid == 0 {
		return errResourceNotFound
	}
	headers, err := h.altSourceLogic.GetDownloadHeaders(c.Context(), c.Params(ResourceKey), sid)
	if err != nil {
		return altSourceNotFound(err)
	}
	for k, v := range headers {
		c.Response().Header.Set(k, v)
	}
	return nil
}

func (h *VersionHandler) GetAltSourceIcon(c fiber.Ctx) error {
	sid := altSourcePackageID(c)
	if sid == 0 {
		return errResourceNotFound
	}
	icon, err := h.altSourceLogic.GetIcon(c.Context(), c.Params(ResourceKey), sid)
	if err != nil {
		return altSourceNotFound(err)
	}
	if icon == nil {
		if u := config.GConfig.Extra.AltSourceDefaultIconURL; u != "" {
			return c.Redirect().Status(fiber.StatusFound).To(u)
		}
		return errResourceNotFound
	}
	// the icon of a package never changes
	c.Set(fiber.HeaderCacheControl, "public, max-age=604800, immutable")
	c.Set(fiber.HeaderContentType, "image/png")
	return c.Send(icon)
}

// LogURL returns the URL of the request for logs, the cdk of an AltSource masked. It takes
// the path the router matched: the one sent may spell a route another way, as /%61ltsource.
func LogURL(c fiber.Ctx) string {
	uri := c.Path()
	if query := c.Request().URI().QueryString(); len(query) > 0 {
		uri += "?" + string(query)
	}
	return MaskAltSourceCDK(uri)
}

// MaskAltSourceCDK hides the cdk of an AltSource URL, for logs. Routes match in any case.
func MaskAltSourceCDK(uri string) string {
	path, query, hasQuery := strings.Cut(uri, "?")
	// /resources/<rid>/altsource/<cdk>[/...]
	parts := strings.SplitN(path, "/", 6)
	if len(parts) < 5 || parts[0] != "" || !strings.EqualFold(parts[1], "resources") || !strings.EqualFold(parts[3], "altsource") ||
		parts[4] == "" || strings.EqualFold(parts[4], altSourceIcon) {
		return uri
	}
	parts[4] = "***"
	masked := strings.Join(parts, "/")
	if hasQuery {
		masked += "?" + query
	}
	return masked
}
