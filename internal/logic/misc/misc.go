package misc

import (
	"strconv"
	"strings"

	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/gofiber/fiber/v2"
)

const ResourceKey = "rid"

// the platform of iOS apps, served full as IPAs and listed in an AltSource
const (
	OSiOS   = "ios"
	IOSArch = "arm64"
)

const (
	ZipSuffix  = ".zip"
	TgzSuffix  = ".tar.gz"
	PackSuffix = ".pack"
	IPASuffix  = ".ipa"

	DefaultResourceName = "resource"
	// PackSnapshotName names the snapshot uploaded to a pack resource
	PackSnapshotName = "snapshot"

	DispensePrefix = "dispense"
)

// cdk mode carried by DistributeInfo
const (
	// CDKModeNormal keeps the zero value so the legacy payload in redis stays valid
	CDKModeNormal = ""
	CDKModePublic = "public"
)

const (
	ContentTypeZip   = "application/zip"
	ContentTypeTarGz = "application/x-gtar"
)

// used by diff
const (
	GenerateTagKey           = "generate"
	LoadStoreNewVersionKey   = "LoadStoreNewVersionTx"
	ProcessStoragePendingKey = "ProcessStoragePending"
)

const (
	ProcessFlag = "1"
)

// ResourceStorageLockPrefix locks which packages of a resource are the newest
const ResourceStorageLockPrefix = "ResourceStorage"

func ResourceStorageLockKey(resourceId string) string {
	return ResourceStorageLockPrefix + ":" + resourceId
}

const WebhookNotifyThrottlePrefix = "webhook:notify:throttle"

// PatchSkipPrefix records a target/current version pair whose incremental package is not
// worth building, so the full package is served without enqueuing the diff task again
const PatchSkipPrefix = "patch:skip"

func PatchSkipKey(target, current int, os, arch string) string {
	return strings.Join([]string{PatchSkipPrefix, strconv.Itoa(target), strconv.Itoa(current), os, arch}, ":")
}

// PatchGenerateTagKey marks the diff task of a target/current version pair as queued
func PatchGenerateTagKey(resourceId string, target, current int, os, arch string) string {
	return strings.Join([]string{GenerateTagKey,
		strings.Join([]string{resourceId, os, arch}, "-"),
		strconv.Itoa(target), strconv.Itoa(current),
	}, ":")
}

// StatusPollingPrefix status polling
const StatusPollingPrefix = "status:polling"

func StatusPollingKey(id string) string {
	return StatusPollingPrefix + ":" + id
}

type PollingStatus int

const (
	StatusPending PollingStatus = iota + 1
	StatusCompleted
	StatusFailed
	StatusNotFound
)

func ParsePollingStatus(s string) (PollingStatus, bool) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	status := PollingStatus(n)
	switch status {
	case StatusPending, StatusCompleted, StatusFailed, StatusNotFound:
		return status, true
	default:
		return 0, false
	}
}

// used by task
const (
	ProcessStorageTask = "storage"
	DiffTask           = "diff"
	PurgeTask          = "purge"
)

const (
	// DefaultQueue is where asynq puts the tasks given no queue: the uploads and the purge
	DefaultQueue = "default"
	// DiffQueue holds the diff tasks, so that they need not wait for every upload queued
	// before them
	DiffQueue = "diff"
)

const (
	VersionPrefix = "ver"
)

const SniffLen = 4

var (
	ZipMagicHeader  = []byte("PK\x03\x04")
	TgzMagicHeader  = []byte("\x1F\x8B\x08")
	PackMagicHeader = []byte("PACK")
)

var (
	StorageInfoNotFoundError = errs.NewUnchecked("storage info not found")

	NotAllowedFileTypeError = errs.NewUnchecked("not allowed file type")

	ResourceLimitError = errs.NewUnchecked("your cdkey has reached the most downloads today").WithHttpCode(fiber.StatusForbidden)

	PublicCDKNotDownloadableError = errs.New(
		errs.BizCodePublicCDKNotDownloadable,
		fiber.StatusForbidden,
		"流程测试 CDK 不支持下载，请获取正式 CDK / this is an open-access cdk for evaluation only, please get a valid cdk to download",
		nil,
	)
)

var (
	OsMap = map[string]string{
		// any
		"": "",

		// windows
		"windows": "windows",
		"win":     "windows",
		"win32":   "windows",

		// linux
		"linux": "linux",

		// darwin
		"darwin": "darwin",
		"macos":  "darwin",
		"mac":    "darwin",
		"osx":    "darwin",

		// android
		"android": "android",

		// ios
		"ios":      "ios",
		"iphoneos": "ios",
	}

	ArchMap = map[string]string{
		// any
		"":    "",
		"any": "",

		// 386
		"386":    "386",
		"x86":    "386",
		"x86_32": "386",
		"i386":   "386",

		// amd64
		"amd64":   "amd64",
		"x64":     "amd64",
		"x86_64":  "amd64",
		"intel64": "amd64",

		// arm
		"arm": "arm",

		// arm64
		"arm64":   "arm64",
		"aarch64": "arm64",
	}

	ChannelMap = map[string]string{
		// stable
		"":       "stable",
		"stable": "stable",

		// beta
		"beta": "beta",

		// alpha
		"alpha": "alpha",
	}

	TotalChannel = []string{"stable", "beta", "alpha"}
	TotalOs      = []string{"", "windows", "linux", "darwin", "android", OSiOS}
	TotalArch    = []string{"", "386", "arm64", "amd64", "arm"}
)
