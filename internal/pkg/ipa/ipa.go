// Package ipa reads what an AltSource lists about an iOS app from its IPA.
package ipa

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"howett.net/plist"
)

// ErrInvalid reports an IPA that cannot be listed; trying again cannot help.
var ErrInvalid = errors.New("invalid ipa")

const (
	payloadDir = "Payload/"
	infoPlist  = "Info.plist"

	maxPlistSize = 8 << 20
)

// implicitEntitlements are added to every app by signing tools, which ignore them.
var implicitEntitlements = []string{
	"application-identifier",
	"com.apple.developer.team-identifier",
}

// extensionDirs hold the app extensions, whose permissions count as the app's.
var extensionDirs = []string{"PlugIns", "Extensions"}

type Info struct {
	BundleID string
	// Version is CFBundleShortVersionString, Build CFBundleVersion
	Version      string
	Build        string
	MinOSVersion string

	// Entitlements, Privacy and Icon are left empty by Probe
	Entitlements []string
	Privacy      map[string]string
	// Icon is a standard PNG, nil when the app has none outside its asset catalog
	Icon []byte
}

type bundle struct {
	// dir is the directory of the bundle in the archive, with a trailing slash
	dir   string
	plist map[string]any
}

type archive struct {
	*zip.ReadCloser
	files map[string]*zip.File
	app   bundle
}

func open(path string) (*archive, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return nil, err
	}
	a := &archive{ReadCloser: zr, files: make(map[string]*zip.File, len(zr.File))}
	var apps []string
	for _, f := range zr.File {
		a.files[f.Name] = f
		// Payload/<name>.app/Info.plist
		rest, ok := strings.CutPrefix(f.Name, payloadDir)
		if !ok {
			continue
		}
		dir, file, ok := strings.Cut(rest, "/")
		if ok && file == infoPlist && strings.HasSuffix(dir, ".app") {
			apps = append(apps, payloadDir+dir+"/")
		}
	}
	if len(apps) != 1 {
		_ = zr.Close()
		return nil, fmt.Errorf("%w: found %d apps in %s, want one", ErrInvalid, len(apps), payloadDir)
	}
	a.app.dir = apps[0]
	if a.app.plist, err = a.readPlist(a.app.dir + infoPlist); err != nil {
		_ = zr.Close()
		return nil, err
	}
	return a, nil
}

func (a *archive) readPlist(name string) (map[string]any, error) {
	data, err := a.read(name, maxPlistSize)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if _, err := plist.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
	}
	return m, nil
}

func (a *archive) read(name string, limit int64) ([]byte, error) {
	f, ok := a.files[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s is missing", ErrInvalid, name)
	}
	if f.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrInvalid, name, limit)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
	}
	defer func() {
		_ = rc.Close()
	}()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrInvalid, name, limit)
	}
	return data, nil
}

func (a *archive) extensions() ([]bundle, error) {
	var dirs []string
	for name := range a.files {
		rest, ok := strings.CutPrefix(name, a.app.dir)
		if !ok {
			continue
		}
		// <PlugIns|Extensions>/<name>.appex/Info.plist
		parts := strings.Split(rest, "/")
		if len(parts) == 3 && slices.Contains(extensionDirs, parts[0]) &&
			strings.HasSuffix(parts[1], ".appex") && parts[2] == infoPlist {
			dirs = append(dirs, a.app.dir+parts[0]+"/"+parts[1]+"/")
		}
	}
	slices.Sort(dirs)
	exts := make([]bundle, 0, len(dirs))
	for _, dir := range dirs {
		m, err := a.readPlist(dir + infoPlist)
		if err != nil {
			return nil, err
		}
		exts = append(exts, bundle{dir: dir, plist: m})
	}
	return exts, nil
}

func stringValue(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

// Probe reads the Info.plist only.
func Probe(path string) (*Info, error) {
	a, err := open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = a.Close()
	}()
	return probe(a)
}

func probe(a *archive) (*Info, error) {
	m := a.app.plist
	info := &Info{
		BundleID:     stringValue(m, "CFBundleIdentifier"),
		Version:      stringValue(m, "CFBundleShortVersionString"),
		Build:        stringValue(m, "CFBundleVersion"),
		MinOSVersion: stringValue(m, "MinimumOSVersion"),
	}
	for _, key := range []string{"CFBundleIdentifier", "CFBundleShortVersionString", "CFBundleVersion", "CFBundleExecutable"} {
		if stringValue(m, key) == "" {
			return nil, fmt.Errorf("%w: %s%s has no %s", ErrInvalid, a.app.dir, infoPlist, key)
		}
	}
	return info, nil
}

// Inspect also reads the permissions of the app and its extensions, and the app icon.
func Inspect(path string) (*Info, error) {
	a, err := open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = a.Close()
	}()
	info, err := probe(a)
	if err != nil {
		return nil, err
	}
	exts, err := a.extensions()
	if err != nil {
		return nil, err
	}

	var (
		entitlements = make(map[string]struct{})
		privacy      = make(map[string]string)
	)
	for i, b := range append([]bundle{a.app}, exts...) {
		// signing tools take any key naming a usage description for a privacy permission
		for key, value := range b.plist {
			text, ok := value.(string)
			if !ok || !strings.Contains(key, "UsageDescription") {
				continue
			}
			if _, seen := privacy[key]; !seen {
				privacy[key] = text
			}
		}
		keys, err := a.entitlements(b)
		if err != nil {
			// the app is broken without its executable, an extension is left out
			if i > 0 && errors.Is(err, errNoExecutable) {
				continue
			}
			return nil, err
		}
		for _, key := range keys {
			entitlements[key] = struct{}{}
		}
	}
	for _, key := range implicitEntitlements {
		delete(entitlements, key)
	}
	info.Entitlements = make([]string, 0, len(entitlements))
	for key := range entitlements {
		info.Entitlements = append(info.Entitlements, key)
	}
	slices.Sort(info.Entitlements)
	info.Privacy = privacy
	info.Icon = a.icon()
	return info, nil
}

var errNoExecutable = fmt.Errorf("%w: the bundle has no executable", ErrInvalid)

func (a *archive) entitlements(b bundle) ([]string, error) {
	exe := stringValue(b.plist, "CFBundleExecutable")
	f, ok := a.files[b.dir+exe]
	if exe == "" || !ok {
		return nil, errNoExecutable
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, f.Name, err)
	}
	defer func() {
		_ = rc.Close()
	}()
	m, err := readEntitlements(rc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name, err)
	}
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys, nil
}
