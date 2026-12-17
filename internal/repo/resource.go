package repo

import (
	"context"
	"time"

	"github.com/MirrorChyan/resource-backend/internal/ent"
	"github.com/MirrorChyan/resource-backend/internal/ent/resource"
)

type Resource struct {
	*Repo
}

func NewResource(db *Repo) *Resource {
	return &Resource{
		Repo: db,
	}
}

// FindServingInfoById returns what serving the resource needs: its update type, whether
// it is banned, and the name and description its AltSource shows.
func (r *Resource) FindServingInfoById(ctx context.Context, id string) (*ent.Resource, error) {
	return r.db.Resource.Query().
		Select(resource.FieldUpdateType, resource.FieldBannedAt, resource.FieldName, resource.FieldDescription).
		Where(resource.ID(id)).
		First(ctx)
}

// SetBan bans the resource from at, for reason.
func (r *Resource) SetBan(ctx context.Context, id string, at time.Time, reason string) (*ent.Resource, error) {
	return r.db.Resource.UpdateOneID(id).
		SetBannedAt(at).
		SetBanReason(reason).
		Save(ctx)
}

// ClearBan lifts the ban of the resource.
func (r *Resource) ClearBan(ctx context.Context, id string) (*ent.Resource, error) {
	return r.db.Resource.UpdateOneID(id).
		ClearBannedAt().
		SetBanReason("").
		Save(ctx)
}

func (r *Resource) CreateResource(ctx context.Context, resID, name, description, updateType string) (*ent.Resource, error) {
	return r.db.Resource.Create().
		SetID(resID).
		SetName(name).
		SetUpdateType(updateType).
		SetDescription(description).
		Save(ctx)
}

func (r *Resource) CheckResourceExistsByID(ctx context.Context, id string) (bool, error) {
	return r.db.Resource.Query().
		Where(resource.ID(id)).
		Exist(ctx)
}

func (r *Resource) GetFullResource(ctx context.Context) ([]*ent.Resource, error) {
	return r.db.Resource.Query().All(ctx)
}
