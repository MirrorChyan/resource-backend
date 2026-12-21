package model

// AltSource follows https://faq.altstore.io/developers/make-a-source.
type AltSource struct {
	Name string `json:"name"`
	// Identifier names the source in older tools; newer ones name it by its URL
	Identifier  string          `json:"identifier"`
	Subtitle    string          `json:"subtitle,omitempty"`
	Description string          `json:"description,omitempty"`
	IconURL     string          `json:"iconURL,omitempty"`
	Apps        []AltSourceApp  `json:"apps"`
	News        []AltSourceNews `json:"news"`
}

type AltSourceApp struct {
	Name                 string               `json:"name"`
	BundleIdentifier     string               `json:"bundleIdentifier"`
	DeveloperName        string               `json:"developerName"`
	LocalizedDescription string               `json:"localizedDescription"`
	IconURL              string               `json:"iconURL"`
	Versions             []AltSourceVersion   `json:"versions"`
	AppPermissions       AltSourcePermissions `json:"appPermissions"`

	// the latest version again, for tools reading the legacy format only
	Version            string `json:"version"`
	VersionDate        string `json:"versionDate"`
	VersionDescription string `json:"versionDescription,omitempty"`
	DownloadURL        string `json:"downloadURL"`
	Size               int64  `json:"size"`
}

type AltSourceVersion struct {
	// signing tools refuse an app whose versions differ from these
	Version              string `json:"version"`
	BuildVersion         string `json:"buildVersion"`
	MarketingVersion     string `json:"marketingVersion,omitempty"`
	Date                 string `json:"date"`
	LocalizedDescription string `json:"localizedDescription,omitempty"`
	DownloadURL          string `json:"downloadURL"`
	Size                 int64  `json:"size"`
	SHA256               string `json:"sha256,omitempty"`
	MinOSVersion         string `json:"minOSVersion,omitempty"`
}

// AltSourcePermissions must list every permission of the app and its extensions, or
// signing tools refuse the app.
type AltSourcePermissions struct {
	Entitlements []string          `json:"entitlements"`
	Privacy      map[string]string `json:"privacy"`
}

type AltSourceNews struct {
	Title      string `json:"title"`
	Identifier string `json:"identifier"`
	Caption    string `json:"caption"`
	Date       string `json:"date"`
	Notify     bool   `json:"notify"`
}
