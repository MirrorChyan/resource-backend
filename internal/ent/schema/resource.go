package schema

import (
	"time"

	"github.com/MirrorChyan/resource-backend/internal/model/types"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// Resource holds the schema definition for the Resource entity.
type Resource struct {
	ent.Schema
}

// Fields of the Resource.
func (Resource) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			NotEmpty().
			Unique(),
		field.String("name").
			NotEmpty(),
		field.String("description"),
		field.Time("created_at").
			Default(time.Now),
		field.String("update_type").
			Default(types.UpdateIncremental.String()),
		// banned_at is set while the resource is banned: it is served as if it did not exist
		field.Time("banned_at").
			Optional().
			Nillable(),
		field.String("ban_reason").
			Default(""),
	}
}

// Edges of the Resource.
func (Resource) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("versions", Version.Type),
		edge.To("platform_configs", ResourcePlatformConfig.Type),
	}
}
