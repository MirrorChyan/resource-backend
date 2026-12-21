package logic

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"howett.net/plist"

	"github.com/MirrorChyan/resource-backend/internal/cache"
	"github.com/MirrorChyan/resource-backend/internal/config"
	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/ent/storage"
	"github.com/MirrorChyan/resource-backend/internal/ent/version"
	"github.com/MirrorChyan/resource-backend/internal/logic/dispense"
	"github.com/MirrorChyan/resource-backend/internal/logic/misc"
	"github.com/MirrorChyan/resource-backend/internal/model"
	"github.com/MirrorChyan/resource-backend/internal/model/types"
	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
	"github.com/MirrorChyan/resource-backend/internal/pkg/publiccdk"
	"github.com/MirrorChyan/resource-backend/internal/pkg/vercomp"
	"github.com/MirrorChyan/resource-backend/internal/repo"
)

// validationService stands in for the cdk service, refusing a cdk with its message: /cdk
// refuses the cdks of refused, and /download only those of exhausted, out of downloads for
// the day.
type validationService struct {
	*httptest.Server
	requests  atomic.Int32
	downloads atomic.Int32
	last      atomic.Pointer[model.DownloadValidateCDKRequest]
	refused   map[string]string
	exhausted map[string]string
}

func newValidationService(t *testing.T, refused, exhausted map[string]string) *validationService {
	t.Helper()
	s := &validationService{refused: refused, exhausted: exhausted}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		var req model.DownloadValidateCDKRequest
		_ = sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req)
		s.last.Store(&req)
		refused := s.refused
		if r.URL.Path == "/download" {
			s.downloads.Add(1)
			refused = s.exhausted
		}
		if msg, ok := refused[req.CDK]; ok {
			_, _ = w.Write([]byte(`{"code":7001,"msg":"` + msg + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":1900000000}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func useAltSourceConfig(t *testing.T, svc *validationService) {
	t.Helper()
	conf := config.GConfig
	auth, extra := conf.Auth, conf.Extra
	t.Cleanup(func() {
		conf.Auth, conf.Extra = auth, extra
		publiccdk.Reload()
	})
	conf.Auth.CDKValidationURL = svc.URL + "/cdk"
	conf.Auth.DownloadValidationURL = svc.URL + "/download"
	conf.Auth.PrivateKey = "pk"
	conf.Auth.PublicCDK = config.PublicCDKConfig{
		Enabled: true,
		Keys:    []config.PublicCDKEntry{{Key: "public", Resources: []string{"*"}}},
	}
	conf.Extra.CdnPrefix = "https://cdn.example.com"
	publiccdk.Reload()
}

func newAltSourceTestLogic(t *testing.T) (*AltSourceLogic, *ent.Client) {
	t.Helper()
	l, client := newPatchTestLogic(t)
	l.rawQuery = repo.NewRawQuery(l.repo)
	l.comparator = vercomp.NewComparator()
	l.distributeLogic = dispense.NewDistributeLogic(zap.NewNop(), l.rdb)
	l.cacheGroup.MultiVersionInfoCache = cache.NewCache[string, *model.MultiVersionInfo](-1, 1024)
	l.cacheGroup.FullUpdateStorageCache = cache.NewCache[string, *model.FullStorage](-1, 1024)
	return NewAltSourceLogic(zap.NewNop(), l), client
}

func testIcon(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 9)
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func testIPA(t *testing.T, ver, build string) []byte {
	t.Helper()
	info, err := plist.Marshal(map[string]any{
		"CFBundleIdentifier":         "com.example.app",
		"CFBundleShortVersionString": ver,
		"CFBundleVersion":            build,
		"CFBundleExecutable":         "App",
		"MinimumOSVersion":           "15.0",
		"NSCameraUsageDescription":   "Scan codes.",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{"CFBundleIconFiles": []any{"AppIcon60x60"}},
		},
	}, plist.XMLFormat)
	require.NoError(t, err)
	// a 64-bit arm64 executable of no load commands
	exe := make([]byte, 32)
	binary.LittleEndian.PutUint32(exe, 0xfeedfacf)
	binary.LittleEndian.PutUint32(exe[4:], 0x0100000c)
	binary.LittleEndian.PutUint32(exe[12:], 2)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{
		"Payload/App.app/Info.plist":          info,
		"Payload/App.app/App":                 exe,
		"Payload/App.app/AppIcon60x60@2x.png": testIcon(t),
	} {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// uploadIPA uploads the IPA and runs the storage task.
func uploadIPA(t *testing.T, l *VersionLogic, name, channel string, data []byte) (*ent.Storage, error) {
	t.Helper()
	ctx := context.Background()
	param := model.CreateVersionParam{
		ResourceID: "res", Name: name, OS: misc.OSiOS, Arch: misc.IOSArch, Channel: channel, Filename: "App.ipa",
	}
	token, err := l.CreatePreSignedUrl(ctx, param)
	require.NoError(t, err)
	require.Equal(t, "App.ipa", token.Name)
	source := filepath.Join(l.storageLogic.OSSDir, token.Key)
	require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
	require.NoError(t, os.WriteFile(source, data, 0o644))

	statusKey, err := l.ProcessCreateVersionCallback(ctx, model.CreateVersionCallBackParam{
		ResourceID: param.ResourceID, Name: name, OS: param.OS, Arch: param.Arch, Channel: channel, Key: token.Key,
	})
	if err != nil {
		return nil, err
	}
	require.NotEmpty(t, statusKey)
	queued := pendingUploads(t, l)
	require.Len(t, queued, 1)
	require.NoError(t, doHandleCalculatePackageHash(l.logger, l)(ctx, asynq.NewTask(queued[0].Type, queued[0].Payload)))
	_, err = asynq.NewInspector(asynq.RedisClientOpt{Addr: l.rdb.Options().Addr}).DeleteAllPendingTasks("default")
	require.NoError(t, err)

	var payload model.StorageInfoCreatePayload
	require.NoError(t, sonic.Unmarshal(queued[0].Payload, &payload))
	return l.storageLogic.GetFullUpdateStorage(ctx, payload.VersionId, misc.OSiOS, misc.IOSArch)
}

func TestIOSUpload(t *testing.T) {
	ctx := context.Background()
	a, client := newAltSourceTestLogic(t)
	l := a.v
	client.Resource.Create().SetID("res").SetName("App").SetDescription("").
		SetUpdateType(types.UpdateIncremental.String()).SaveX(ctx)

	for _, c := range []struct{ arch, filename, err string }{
		{"amd64", "App.ipa", "uploaded for arm64"},
		{misc.IOSArch, "App.zip", "must be an IPA"},
	} {
		_, err := l.CreatePreSignedUrl(ctx, model.CreateVersionParam{
			ResourceID: "res", Name: "v1", OS: misc.OSiOS, Arch: c.arch, Channel: "stable", Filename: c.filename,
		})
		require.ErrorContains(t, err, c.err)
	}

	// an upload that is no app pins nothing
	_, err := uploadIPA(t, l, "v1", "stable", []byte("not a zip"))
	require.ErrorIs(t, err, errs.NewUnchecked(""))
	require.ErrorContains(t, err, "invalid ipa")
	require.Zero(t, client.ResourcePlatformConfig.Query().CountX(ctx))

	st, err := uploadIPA(t, l, "v1", "stable", testIPA(t, "1.2", "34"))
	require.NoError(t, err)
	got, err := l.resourceLogic.ResolveUpdateType(ctx, "res", misc.OSiOS, misc.IOSArch)
	require.NoError(t, err)
	require.Equal(t, types.UpdateFull, got, "an IPA is served full whatever the resource serves")

	meta, err := l.storageLogic.GetAppMeta(ctx, st.ID)
	require.NoError(t, err)
	require.Equal(t, "com.example.app", meta.BundleID)
	require.Equal(t, "1.2", meta.Version)
	require.Equal(t, "34", meta.Build)
	require.Equal(t, "15.0", meta.MinOsVersion)
	require.Empty(t, meta.Entitlements)
	require.Equal(t, map[string]string{"NSCameraUsageDescription": "Scan codes."}, meta.Privacy)
	require.Nil(t, meta.Icon, "the icon is read on its own")
	icon, err := l.storageLogic.GetAppIcon(ctx, st.ID)
	require.NoError(t, err)
	require.Equal(t, testIcon(t), icon)

	_, err = uploadIPA(t, l, "v2", "stable", testIPA(t, "1.2", "34"))
	require.ErrorContains(t, err, "raise CFBundleShortVersionString")
	// signing tools would not offer a new build of the installed version
	_, err = uploadIPA(t, l, "v3", "stable", testIPA(t, "1.2", "35"))
	require.ErrorContains(t, err, "raise CFBundleShortVersionString")
	// another channel has no package of it yet
	_, err = uploadIPA(t, l, "v2-beta", "beta", testIPA(t, "1.2", "34"))
	require.NoError(t, err)
	_, err = uploadIPA(t, l, "v4", "stable", testIPA(t, "1.3", "35"))
	require.NoError(t, err)
}

// seedIOSApp stores the stable version v1 of resource res, an IPA, and a windows package.
func seedIOSApp(t *testing.T, a *AltSourceLogic, client *ent.Client) (ios, windows *ent.Storage) {
	t.Helper()
	ctx := context.Background()
	client.Resource.Create().SetID("res").SetName("App").SetDescription("An app.").
		SetUpdateType(types.UpdateFull.String()).SaveX(ctx)
	ios, err := uploadIPA(t, a.v, "v1", "stable", testIPA(t, "1.2", "34"))
	require.NoError(t, err)
	v := client.Version.Query().Where(version.Name("v1")).OnlyX(ctx)
	client.Version.UpdateOne(v).SetReleaseNote("Fixes.").ExecX(ctx)
	windows = client.Storage.Create().SetVersion(v).SetOs("windows").SetArch("amd64").
		SetUpdateType(storage.UpdateTypeFull).SetPackagePath(filepath.Join(a.v.storageLogic.OSSDir, "app.zip")).
		SetPackageHashSha256("hash").SetFileSize(1).SaveX(ctx)
	return ios, windows
}

func altSourceRequest(cdk, channel string) AltSourceRequest {
	return AltSourceRequest{
		ResourceID: "res", CDK: cdk, Channel: channel, IP: "1.2.3.4", UA: "SideStore", BaseURL: "https://example.com/api",
	}
}

func TestAltSource(t *testing.T) {
	ctx := context.Background()
	svc := newValidationService(t, map[string]string{"expired": "CDK 已过期"}, nil)
	useAltSourceConfig(t, svc)
	a, client := newAltSourceTestLogic(t)
	ios, _ := seedIOSApp(t, a, client)
	sid := strconv.Itoa(ios.ID)

	source, err := a.GetSource(ctx, altSourceRequest("good", "stable"))
	require.NoError(t, err)
	icon := "https://example.com/api/resources/res/altsource/icon/" + sid
	download := "https://example.com/api/resources/res/altsource/good/ipa/" + sid
	date := ios.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	require.Equal(t, &model.AltSource{
		Name:        "App",
		Identifier:  "mirrorchyan.res.stable",
		Description: "An app.",
		IconURL:     icon,
		News:        []model.AltSourceNews{},
		Apps: []model.AltSourceApp{{
			Name:                 "App",
			BundleIdentifier:     "com.example.app",
			DeveloperName:        "App",
			LocalizedDescription: "An app.",
			IconURL:              icon,
			Versions: []model.AltSourceVersion{{
				Version:              "1.2",
				BuildVersion:         "34",
				MarketingVersion:     "v1",
				Date:                 date,
				LocalizedDescription: "Fixes.",
				DownloadURL:          download,
				Size:                 ios.FileSize,
				SHA256:               ios.PackageHashSha256,
				MinOSVersion:         "15.0",
			}},
			AppPermissions: model.AltSourcePermissions{
				Entitlements: []string{},
				Privacy:      map[string]string{"NSCameraUsageDescription": "Scan codes."},
			},
			Version:            "1.2",
			VersionDate:        date,
			VersionDescription: "Fixes.",
			DownloadURL:        download,
			Size:               ios.FileSize,
		}},
	}, source)
	require.EqualValues(t, 1, svc.requests.Load())
	require.Equal(t, "res", svc.last.Load().Resource)
	require.Equal(t, "SideStore", svc.last.Load().UA)

	// signing tools fetch their sources on every launch: the validation is kept
	_, err = a.GetSource(ctx, altSourceRequest("good", "stable"))
	require.NoError(t, err)
	require.EqualValues(t, 1, svc.requests.Load())

	// the beta channel takes the stable version when it has none newer
	beta, err := a.GetSource(ctx, altSourceRequest("good", "beta"))
	require.NoError(t, err)
	require.Equal(t, "App (beta)", beta.Name)
	require.Equal(t, "mirrorchyan.res.beta", beta.Identifier)
	require.Len(t, beta.Apps, 1)

	t.Run("refused cdk", func(t *testing.T) {
		source, err := a.GetSource(ctx, altSourceRequest("expired", "stable"))
		require.NoError(t, err)
		require.Empty(t, source.Apps)
		require.Equal(t, "CDK 已过期", source.Subtitle)
		require.Len(t, source.News, 1)
		require.Equal(t, "CDK 已过期", source.News[0].Caption)
		n := svc.requests.Load()
		_, err = a.GetSource(ctx, altSourceRequest("expired", "stable"))
		require.NoError(t, err)
		require.Equal(t, n, svc.requests.Load(), "a refusal is kept too")
	})

	t.Run("public cdk", func(t *testing.T) {
		n := svc.requests.Load()
		source, err := a.GetSource(ctx, altSourceRequest("public", "stable"))
		require.NoError(t, err)
		require.Empty(t, source.Apps, "it lists no app that it cannot download")
		require.Equal(t, misc.PublicCDKNotDownloadableError.Message(), source.Subtitle)
		_, err = a.GetDownloadLocation(ctx, AltSourceDownloadRequest{ResourceID: "res", CDK: "public", StorageID: ios.ID})
		require.Equal(t, misc.PublicCDKNotDownloadableError, err)
		require.Equal(t, n, svc.requests.Load(), "an open-access cdk reaches no validation service")
	})

	t.Run("validation service down", func(t *testing.T) {
		config.GConfig.Auth.CDKValidationURL = "http://127.0.0.1:1/cdk"
		t.Cleanup(func() { config.GConfig.Auth.CDKValidationURL = svc.URL + "/cdk" })
		source, err := a.GetSource(ctx, altSourceRequest("other", "stable"))
		require.NoError(t, err)
		require.Len(t, source.Apps, 1, "a source does not lose its app for a failure of the service")
	})

	t.Run("no iOS package", func(t *testing.T) {
		client.Resource.Create().SetID("win").SetName("Win").SetDescription("").SaveX(ctx)
		req := altSourceRequest("good", "stable")
		req.ResourceID = "win"
		_, err := a.GetSource(ctx, req)
		require.Equal(t, errs.ErrResourceNotFound, err)
		req.ResourceID = "missing"
		_, err = a.GetSource(ctx, req)
		require.Equal(t, errs.ErrResourceNotFound, err)
	})
}

func TestAltSourceDownload(t *testing.T) {
	ctx := context.Background()
	svc := newValidationService(t,
		map[string]string{"expired": "CDK 已过期"},
		map[string]string{"exhausted": "今日下载次数已用完"},
	)
	useAltSourceConfig(t, svc)
	a, client := newAltSourceTestLogic(t)
	ios, windows := seedIOSApp(t, a, client)
	n := svc.requests.Load()

	headers, err := a.GetDownloadHeaders(ctx, "res", ios.ID)
	require.NoError(t, err)
	require.Equal(t, strconv.FormatInt(ios.FileSize, 10), headers["Content-Length"])
	require.Equal(t, n, svc.requests.Load(), "a HEAD request counts no download")

	location, err := a.GetDownloadLocation(ctx, AltSourceDownloadRequest{
		ResourceID: "res", CDK: "good", StorageID: ios.ID, IP: "1.2.3.4", UA: "SideStore",
	})
	require.NoError(t, err)
	rel, err := filepath.Rel(a.v.storageLogic.OSSDir, ios.PackagePath)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(location, "https://cdn.example.com/"+filepath.ToSlash(rel)+"?auth_key="), location)
	require.Equal(t, n+2, svc.requests.Load(), "the cdk is validated, then the download counted")
	require.EqualValues(t, 1, svc.downloads.Load())
	require.Equal(t, &model.DownloadValidateCDKRequest{
		CDK: "good", Resource: "res", UA: "SideStore", IP: "1.2.3.4", Version: "v1", Filesize: ios.FileSize,
	}, svc.last.Load(), "the download is counted like the one of a download key")

	// the cdk is validated like the one of /latest, before the download is counted
	_, err = a.GetDownloadLocation(ctx, AltSourceDownloadRequest{ResourceID: "res", CDK: "expired", StorageID: ios.ID})
	require.ErrorContains(t, err, "CDK 已过期")
	require.EqualValues(t, 1, svc.downloads.Load(), "a refused cdk counts no download")

	_, err = a.GetDownloadLocation(ctx, AltSourceDownloadRequest{ResourceID: "res", CDK: "exhausted", StorageID: ios.ID})
	require.ErrorContains(t, err, "今日下载次数已用完")

	// unlike a source, a download is refused for a failure of the validation service
	config.GConfig.Auth.CDKValidationURL = "http://127.0.0.1:1/cdk"
	downloads := svc.downloads.Load()
	_, err = a.GetDownloadLocation(ctx, AltSourceDownloadRequest{ResourceID: "res", CDK: "good", StorageID: ios.ID})
	require.Error(t, err)
	require.Equal(t, downloads, svc.downloads.Load())
	config.GConfig.Auth.CDKValidationURL = svc.URL + "/cdk"

	icon, err := a.GetIcon(ctx, "res", ios.ID)
	require.NoError(t, err)
	require.Equal(t, testIcon(t), icon)

	client.Resource.Create().SetID("other").SetName("Other").SetDescription("").SaveX(ctx)
	for name, c := range map[string]struct {
		rid string
		id  int
	}{
		"other resource":  {"other", ios.ID},
		"other platform":  {"res", windows.ID},
		"no such package": {"res", ios.ID + 100},
	} {
		_, err := a.GetDownloadLocation(ctx, AltSourceDownloadRequest{ResourceID: c.rid, CDK: "good", StorageID: c.id})
		require.Equal(t, errs.ErrResourceNotFound, err, name)
		_, err = a.GetIcon(ctx, c.rid, c.id)
		require.Equal(t, errs.ErrResourceNotFound, err, name)
	}

	// a purged package is gone
	client.Storage.UpdateOneID(ios.ID).ClearPackagePath().ExecX(ctx)
	_, err = a.GetDownloadHeaders(ctx, "res", ios.ID)
	require.Equal(t, errs.ErrResourceNotFound, err)
	client.Storage.UpdateOneID(ios.ID).SetPackagePath(ios.PackagePath).ExecX(ctx)

	_, err = a.v.resourceLogic.Ban(ctx, "res", "")
	require.NoError(t, err)
	_, err = a.GetSource(ctx, altSourceRequest("good", "stable"))
	require.Equal(t, errs.ErrResourceNotFound, err)
	_, err = a.GetDownloadLocation(ctx, AltSourceDownloadRequest{ResourceID: "res", CDK: "good", StorageID: ios.ID})
	require.ErrorIs(t, err, redis.Nil, "answered like an expired download key")
	_, err = a.GetIcon(ctx, "res", ios.ID)
	require.ErrorIs(t, err, redis.Nil)
}
