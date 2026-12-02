package model

type CreateResourceRequest struct {
	ID          string `json:"id" validate:"required,min=3,max=64,slug"`
	Name        string `json:"name" validate:"required"`
	Description string `json:"description" validate:"max=255"`
	UpdateType  string `json:"update_type" validate:"omitempty,oneof=full incremental pack"`
}

type CreateVersionRequest struct {
	Name     string `json:"name" form:"name" validate:"required"`
	OS       string `json:"os" form:"os"`
	Arch     string `json:"arch" form:"arch"`
	Channel  string `json:"channel" form:"channel"`
	Filename string `json:"filename" form:"filename" validate:"required"`
}

type CreateVersionCallBackRequest struct {
	Name    string `json:"name" form:"name" validate:"required"`
	OS      string `json:"os" form:"os"`
	Arch    string `json:"arch" form:"arch"`
	Channel string `json:"channel" form:"channel"`
	Key     string `json:"key" form:"key" validate:"required"`
}

type GetLatestVersionRequest struct {
	ResourceID     string
	CurrentVersion string `query:"current_version"`
	OS             string `query:"os"`
	Arch           string `query:"arch"`
	Channel        string `query:"channel"`
	CDK            string `query:"cdk"`
	UserAgent      string `query:"user_agent"`
}

// UpdateVersionMetaRequest is the shared body of the version metadata update
// endpoints (release note, custom data).
type UpdateVersionMetaRequest struct {
	VersionName string `json:"version_name"`
	Channel     string `json:"channel"`
	Content     string `json:"content"`
}

type GetVersionStatusRequest struct {
	Key string `query:"key" validate:"required"`
}

// ListResourcesRequest is the query for the admin resource list endpoint.
type ListResourcesRequest struct {
	Page     int    `query:"page"`
	PageSize int    `query:"page_size"`
	ID       string `query:"id"`
	Name     string `query:"name"`
}

// ListVersionsRequest is the query for the admin version list endpoint.
type ListVersionsRequest struct {
	Page     int    `query:"page"`
	PageSize int    `query:"page_size"`
	Channel  string `query:"channel"`
}

// SetPlatformUpdateTypeRequest is the body of the admin endpoint that gives a platform
// of a resource its own update type. os and arch must be given, "" included: "" names
// the platform-independent package, so a missing one must not default to it.
type SetPlatformUpdateTypeRequest struct {
	OS         *string `json:"os" validate:"required"`
	Arch       *string `json:"arch" validate:"required"`
	UpdateType string  `json:"update_type" validate:"required,oneof=full incremental pack"`
}

// BanResourceRequest is the body of the admin endpoint that bans a resource; the reason
// may be left empty.
type BanResourceRequest struct {
	Reason string `json:"reason" validate:"max=200"`
}
