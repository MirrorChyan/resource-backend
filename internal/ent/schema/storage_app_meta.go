package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// StorageAppMeta is read from the IPA of an iOS package on upload: signing tools refuse an
// app whose identity, versions or permissions differ from the ones its AltSource lists.
type StorageAppMeta struct {
	ent.Schema
}

// Annotations of the StorageAppMeta.
func (StorageAppMeta) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "storage_app_metas"},
	}
}

// Fields of the StorageAppMeta.
func (StorageAppMeta) Fields() []ent.Field {
	return []ent.Field{
		field.Int("storage_id").
			Unique().
			Immutable(),
		field.String("bundle_id").
			NotEmpty().
			Comment("CFBundleIdentifier"),
		field.String("version").
			NotEmpty().
			Comment("CFBundleShortVersionString"),
		field.String("build").
			NotEmpty().
			Comment("CFBundleVersion"),
		field.String("min_os_version").
			Default(""),
		field.Strings("entitlements").
			Comment("the entitlement keys of the app and its extensions, without the implicit ones"),
		field.JSON("privacy", map[string]string{}).
			Comment("the usage descriptions of the app and its extensions"),
		field.Bytes("icon").
			Optional().
			Nillable().
			SchemaType(map[string]string{
				dialect.MySQL: "mediumblob",
			}).
			Comment("standard PNG; null when the app has no icon outside its asset catalog"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Edges of the StorageAppMeta.
func (StorageAppMeta) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("storage", Storage.Type).
			Ref("app_meta").
			Field("storage_id").
			Unique().
			Required().
			Immutable(),
	}
}
