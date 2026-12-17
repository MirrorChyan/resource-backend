package repo

import (
	"context"

	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/ent/resource"
	"github.com/MirrorChyan/resource-backend/internal/ent/storage"
	"github.com/MirrorChyan/resource-backend/internal/ent/storageappmeta"
	"github.com/MirrorChyan/resource-backend/internal/ent/version"
	"github.com/MirrorChyan/resource-backend/internal/pkg/ipa"
)

// saveAppMeta saves nothing for a package that is no IPA.
func (r *Storage) saveAppMeta(ctx context.Context, tx *ent.Tx, storageID int, app *ipa.Info) error {
	if app == nil {
		return nil
	}
	create := tx.StorageAppMeta.Create().
		SetStorageID(storageID).
		SetBundleID(app.BundleID).
		SetVersion(app.Version).
		SetBuild(app.Build).
		SetMinOsVersion(app.MinOSVersion).
		SetEntitlements(app.Entitlements).
		SetPrivacy(app.Privacy)
	if len(app.Icon) > 0 {
		create.SetIcon(app.Icon)
	}
	return create.Exec(ctx)
}

// GetAppMeta leaves out the icon.
func (r *Storage) GetAppMeta(ctx context.Context, storageID int) (*ent.StorageAppMeta, error) {
	return r.db.StorageAppMeta.Query().
		Where(storageappmeta.StorageID(storageID)).
		Select(
			storageappmeta.FieldStorageID,
			storageappmeta.FieldBundleID,
			storageappmeta.FieldVersion,
			storageappmeta.FieldBuild,
			storageappmeta.FieldMinOsVersion,
			storageappmeta.FieldEntitlements,
			storageappmeta.FieldPrivacy,
		).
		Only(ctx)
}

func (r *Storage) GetAppIcon(ctx context.Context, storageID int) ([]byte, error) {
	m, err := r.db.StorageAppMeta.Query().
		Where(storageappmeta.StorageID(storageID)).
		Select(storageappmeta.FieldIcon).
		Only(ctx)
	if err != nil {
		return nil, err
	}
	if m.Icon == nil {
		return nil, nil
	}
	return *m.Icon, nil
}

// GetPlatformPackage finds no package that is purged, or of another resource or platform.
func (r *Storage) GetPlatformPackage(ctx context.Context, rid string, storageID int, os string) (*ent.Storage, error) {
	return r.db.Storage.Query().
		Where(
			storage.ID(storageID),
			storage.UpdateTypeEQ(storage.UpdateTypeFull),
			storage.Os(os),
			storage.PackagePathNotNil(),
			storage.PackagePathNEQ(""),
			storage.HasVersionWith(version.HasResourceWith(resource.ID(rid))),
		).
		WithVersion().
		Only(ctx)
}
