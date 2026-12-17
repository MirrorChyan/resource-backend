package ipa

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"howett.net/plist"
)

const cpuTypeX8664 = 0x01000007

func signature(ents map[string]any) []byte {
	be := binary.BigEndian
	blob := func(magic uint32, payload []byte) []byte {
		b := make([]byte, 8, 8+len(payload))
		be.PutUint32(b, magic)
		be.PutUint32(b[4:], uint32(8+len(payload)))
		return append(b, payload...)
	}
	blobs := [][]byte{blob(0xfade0c02, make([]byte, 32))}
	types := []uint32{0}
	if ents != nil {
		xml, err := plist.Marshal(ents, plist.XMLFormat)
		if err != nil {
			panic(err)
		}
		blobs = append(blobs, blob(csMagicEmbeddedEntitlements, xml))
		types = append(types, 5)
	}
	header := make([]byte, 12+8*len(blobs))
	be.PutUint32(header, csMagicEmbeddedSignature)
	be.PutUint32(header[8:], uint32(len(blobs)))
	off := len(header)
	for i, b := range blobs {
		be.PutUint32(header[12+i*8:], types[i])
		be.PutUint32(header[12+i*8+4:], uint32(off))
		off += len(b)
	}
	be.PutUint32(header[4:], uint32(off))
	return append(header, slices.Concat(blobs...)...)
}

func machO(cpu uint32, signed bool, ents map[string]any) []byte {
	le := binary.LittleEndian
	// a segment command stands for the load commands an executable has besides
	seg := make([]byte, 72)
	le.PutUint32(seg, 0x19)
	le.PutUint32(seg[4:], 72)
	cmds := seg
	var sig []byte
	if signed {
		sig = signature(ents)
		cs := make([]byte, 16)
		le.PutUint32(cs, lcCodeSignature)
		le.PutUint32(cs[4:], 16)
		cmds = append(cmds, cs...)
	}
	header := make([]byte, 32)
	le.PutUint32(header, machMagic64)
	le.PutUint32(header[4:], cpu)
	le.PutUint32(header[12:], 2)
	if signed {
		le.PutUint32(header[16:], 2)
	} else {
		le.PutUint32(header[16:], 1)
	}
	le.PutUint32(header[20:], uint32(len(cmds)))
	// the text of the executable comes between its load commands and its signature
	out := append(append(header, cmds...), bytes.Repeat([]byte{0x90}, 300)...)
	if signed {
		le.PutUint32(out[32+72+8:], uint32(len(out)))
		le.PutUint32(out[32+72+12:], uint32(len(sig)))
		out = append(out, sig...)
	}
	return out
}

type slice struct {
	cpu  uint32
	data []byte
}

func fat(slices ...slice) []byte {
	be := binary.BigEndian
	const align = 1 << 14
	header := make([]byte, 8+20*len(slices))
	be.PutUint32(header, fatMagic)
	be.PutUint32(header[4:], uint32(len(slices)))
	out := header
	for i, s := range slices {
		off := (len(out) + align - 1) / align * align
		out = append(out, make([]byte, off-len(out))...)
		e := header[8+20*i:]
		be.PutUint32(e, s.cpu)
		be.PutUint32(e[8:], uint32(off))
		be.PutUint32(e[12:], uint32(len(s.data)))
		be.PutUint32(e[16:], 14)
		out = append(out, s.data...)
	}
	copy(out, header)
	return out
}

func gradient(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			o := img.PixOffset(x, y)
			copy(img.Pix[o:], []byte{byte(x * 7), byte(y * 3), byte(x*y + 11), 0xff})
		}
	}
	return img
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func chunkBytes(typ string, data []byte) []byte {
	b := make([]byte, 8, 12+len(data))
	binary.BigEndian.PutUint32(b, uint32(len(data)))
	copy(b[4:], typ)
	b = append(b, data...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b[4:]))
}

// crushedPNG takes filtered scanlines of BGR(A) pixels.
func crushedPNG(t *testing.T, ihdr, raw []byte) []byte {
	t.Helper()
	var idat bytes.Buffer
	w, err := flate.NewWriter(&idat, flate.BestCompression)
	require.NoError(t, err)
	_, err = w.Write(raw)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return slices.Concat(pngSignature,
		chunkBytes("CgBI", []byte{0x50, 0x00, 0x20, 0x06}),
		chunkBytes("IHDR", ihdr),
		chunkBytes("IDAT", idat.Bytes()),
		chunkBytes("IEND", nil),
	)
}

// crush crushes a PNG of opaque pixels like Xcode. PNG filters predict each byte from the
// same channel, so swapping red and blue in the filtered scanlines swaps them in the pixels.
func crush(t *testing.T, std []byte) []byte {
	t.Helper()
	chunks, err := pngChunks(std)
	require.NoError(t, err)
	var ihdr []byte
	var idat bytes.Buffer
	for _, c := range chunks {
		switch c.typ {
		case "IHDR":
			ihdr = c.data
		case "IDAT":
			idat.Write(c.data)
		}
	}
	zr, err := zlib.NewReader(&idat)
	require.NoError(t, err)
	raw, err := io.ReadAll(zr)
	require.NoError(t, err)
	bpp := 3
	if ihdr[9] == 6 {
		bpp = 4
	}
	stride := int(binary.BigEndian.Uint32(ihdr))*bpp + 1
	for row := 0; row < len(raw); row += stride {
		for p := row + 1; p < row+stride; p += bpp {
			raw[p], raw[p+2] = raw[p+2], raw[p]
		}
	}
	return crushedPNG(t, ihdr, raw)
}

func decodePNG(t *testing.T, data []byte) *image.NRGBA {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	require.NoError(t, err)
	out := image.NewNRGBA(img.Bounds())
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			out.Set(x, y, img.At(x, y))
		}
	}
	return out
}

func binaryPlist(t *testing.T, m map[string]any) []byte {
	t.Helper()
	data, err := plist.Marshal(m, plist.BinaryFormat)
	require.NoError(t, err)
	return data
}

func writeIPA(t *testing.T, files map[string][]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.ipa")
	f, err := os.Create(path)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(files[name])
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
	return path
}

func appPlist(extra map[string]any) map[string]any {
	m := map[string]any{
		"CFBundleIdentifier":         "com.example.app",
		"CFBundleShortVersionString": "1.2",
		"CFBundleVersion":            "34",
		"CFBundleExecutable":         "App",
		"MinimumOSVersion":           "15.0",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestInspect(t *testing.T) {
	icon := gradient(180)
	path := writeIPA(t, map[string][]byte{
		"Payload/App.app/Info.plist": binaryPlist(t, appPlist(map[string]any{
			"NSCameraUsageDescription": "Scan codes.",
			"CFBundleIcons": map[string]any{
				"CFBundlePrimaryIcon": map[string]any{
					"CFBundleIconFiles": []any{"AppIcon60x60"},
					"CFBundleIconName":  "AppIcon",
				},
			},
		})),
		// the arm64 slice is read, the other one is not
		"Payload/App.app/App": fat(
			slice{cpuTypeX8664, machO(cpuTypeX8664, true, map[string]any{"x86-only": true})},
			slice{cpuTypeARM64, machO(cpuTypeARM64, true, map[string]any{
				"application-identifier":                "TEAM.com.example.app",
				"com.apple.developer.team-identifier":   "TEAM",
				"com.apple.security.application-groups": []any{"group.com.example"},
				"get-task-allow":                        true,
			})},
		),
		"Payload/App.app/AppIcon60x60@2x.png": crush(t, encodePNG(t, gradient(120))),
		"Payload/App.app/AppIcon60x60@3x.png": crush(t, encodePNG(t, icon)),
		"Payload/App.app/Other.png":           encodePNG(t, gradient(512)),
		"Payload/App.app/PlugIns/Widget.appex/Info.plist": binaryPlist(t, map[string]any{
			"CFBundleExecutable":                  "Widget",
			"NSLocationWhenInUseUsageDescription": "Show the weather.",
			"NSCameraUsageDescription":            "Not the app's text.",
		}),
		"Payload/App.app/PlugIns/Widget.appex/Widget": machO(cpuTypeARM64, true, map[string]any{
			"com.apple.developer.networking.wifi-info": true,
		}),
	})

	probed, err := Probe(path)
	require.NoError(t, err)
	require.Equal(t, &Info{BundleID: "com.example.app", Version: "1.2", Build: "34", MinOSVersion: "15.0"}, probed)

	info, err := Inspect(path)
	require.NoError(t, err)
	require.Equal(t, "com.example.app", info.BundleID)
	require.Equal(t, "1.2", info.Version)
	require.Equal(t, "34", info.Build)
	require.Equal(t, "15.0", info.MinOSVersion)
	require.Equal(t, []string{
		"com.apple.developer.networking.wifi-info",
		"com.apple.security.application-groups",
		"get-task-allow",
	}, info.Entitlements)
	require.Equal(t, map[string]string{
		"NSCameraUsageDescription":            "Scan codes.",
		"NSLocationWhenInUseUsageDescription": "Show the weather.",
	}, info.Privacy)
	require.Equal(t, icon, decodePNG(t, info.Icon), "the largest icon the app names, uncrushed")
}

func TestInspectUnsignedApp(t *testing.T) {
	path := writeIPA(t, map[string][]byte{
		"Payload/App.app/Info.plist": binaryPlist(t, appPlist(nil)),
		"Payload/App.app/App":        machO(cpuTypeARM64, false, nil),
		// an extension without its executable is left out
		"Payload/App.app/PlugIns/Widget.appex/Info.plist": binaryPlist(t, map[string]any{"CFBundleExecutable": "Widget"}),
	})
	info, err := Inspect(path)
	require.NoError(t, err)
	require.Empty(t, info.Entitlements)
	require.Empty(t, info.Privacy)
	require.Nil(t, info.Icon, "an app naming no icon files has none")

	// signed without entitlements
	path = writeIPA(t, map[string][]byte{
		"Payload/App.app/Info.plist": binaryPlist(t, appPlist(nil)),
		"Payload/App.app/App":        machO(cpuTypeARM64, true, nil),
	})
	info, err = Inspect(path)
	require.NoError(t, err)
	require.Empty(t, info.Entitlements)
}

func TestInvalidIPA(t *testing.T) {
	valid := func() map[string][]byte {
		return map[string][]byte{
			"Payload/App.app/Info.plist": binaryPlist(t, appPlist(nil)),
			"Payload/App.app/App":        machO(cpuTypeARM64, true, map[string]any{"get-task-allow": true}),
		}
	}
	notZip := filepath.Join(t.TempDir(), "app.ipa")
	require.NoError(t, os.WriteFile(notZip, []byte("not a zip"), 0o644))

	noVersion := valid()
	noVersion["Payload/App.app/Info.plist"] = binaryPlist(t, map[string]any{
		"CFBundleIdentifier": "com.example.app", "CFBundleShortVersionString": "1.2", "CFBundleExecutable": "App",
	})
	twoApps := valid()
	twoApps["Payload/Other.app/Info.plist"] = binaryPlist(t, appPlist(nil))
	noApp := map[string][]byte{"App.app/Info.plist": binaryPlist(t, appPlist(nil))}
	badPlist := valid()
	badPlist["Payload/App.app/Info.plist"] = []byte("<plist>")
	noExecutable := valid()
	delete(noExecutable, "Payload/App.app/App")
	notMachO := valid()
	notMachO["Payload/App.app/App"] = []byte("#!/bin/sh\necho hello\n")
	truncated := valid()
	exe := truncated["Payload/App.app/App"]
	truncated["Payload/App.app/App"] = exe[:len(exe)-10]

	for name, c := range map[string]struct {
		path    string
		inspect bool
	}{
		"not a zip":        {notZip, false},
		"no version":       {writeIPA(t, noVersion), false},
		"two apps":         {writeIPA(t, twoApps), false},
		"no app":           {writeIPA(t, noApp), false},
		"bad plist":        {writeIPA(t, badPlist), false},
		"no executable":    {writeIPA(t, noExecutable), true},
		"not mach-o":       {writeIPA(t, notMachO), true},
		"truncated mach-o": {writeIPA(t, truncated), true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Inspect(c.path)
			require.ErrorIs(t, err, ErrInvalid)
			_, err = Probe(c.path)
			if c.inspect {
				require.NoError(t, err, "probing reads the Info.plist only")
			} else {
				require.ErrorIs(t, err, ErrInvalid)
			}
		})
	}
}

// The scanlines Go encodes take every filter; undoing them must give the pixels back.
func TestUnfilter(t *testing.T) {
	// rows of noise, of smooth ramps across and down, and repeats of the row above, each
	// best predicted by another filter
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	seed := uint32(1)
	for y := range 64 {
		row := img.Pix[y*img.Stride : y*img.Stride+64*4]
		for i := range row {
			switch y % 4 {
			case 0:
				seed = seed*1664525 + 1013904223
				row[i] = byte(seed >> 24)
			case 1:
				row[i] = byte(i/4*3 + i%4*40)
			case 2:
				row[i] = byte(y*5 + i%4*7)
			case 3:
				row[i] = img.Pix[(y-1)*img.Stride+i] + byte(i%2)
			}
		}
	}
	chunks, err := pngChunks(encodePNG(t, img))
	require.NoError(t, err)
	var idat bytes.Buffer
	for _, c := range chunks {
		if c.typ == "IDAT" {
			idat.Write(c.data)
		}
	}
	zr, err := zlib.NewReader(&idat)
	require.NoError(t, err)
	raw, err := io.ReadAll(zr)
	require.NoError(t, err)

	filters := map[byte]bool{}
	stride := 64 * 4
	prev := make([]byte, stride)
	for y := range 64 {
		line := raw[y*(stride+1) : (y+1)*(stride+1)]
		filters[line[0]] = true
		require.NoError(t, unfilter(line[0], line[1:], prev, 4))
		require.Equal(t, img.Pix[y*img.Stride:y*img.Stride+stride], line[1:], "row %d", y)
		prev = line[1:]
	}
	require.GreaterOrEqual(t, len(filters), 4, "the image must exercise most filters: %v", filters)
}

func TestStandardPNG(t *testing.T) {
	t.Run("crushed with alpha", func(t *testing.T) {
		pixels := [][4]byte{{200, 100, 50, 255}, {200, 100, 50, 128}, {255, 0, 7, 1}, {9, 9, 9, 0}}
		ihdr := make([]byte, 13)
		binary.BigEndian.PutUint32(ihdr, uint32(len(pixels)))
		binary.BigEndian.PutUint32(ihdr[4:], 1)
		ihdr[8], ihdr[9] = 8, 6
		raw := []byte{0}
		for _, p := range pixels {
			pm := func(c byte) byte { return byte((int(c)*int(p[3]) + 127) / 255) }
			raw = append(raw, pm(p[2]), pm(p[1]), pm(p[0]), p[3])
		}
		data, err := standardPNG(crushedPNG(t, ihdr, raw))
		require.NoError(t, err)
		img := decodePNG(t, data)
		for x, want := range pixels {
			got := img.Pix[x*4 : x*4+4]
			require.Equal(t, want[3], got[3])
			if want[3] < 0x80 {
				continue // a faint pixel keeps little of its color
			}
			for c := range 3 {
				require.InDelta(t, want[c], got[c], 1, "pixel %d channel %d", x, c)
			}
		}
	})

	t.Run("standard", func(t *testing.T) {
		std := encodePNG(t, gradient(8))
		data, err := standardPNG(std)
		require.NoError(t, err)
		require.Equal(t, std, data, "a standard png is kept as it is")
	})

	t.Run("broken", func(t *testing.T) {
		_, err := standardPNG([]byte("not a png"))
		require.Error(t, err)
		crushed := crush(t, encodePNG(t, gradient(8)))
		_, err = standardPNG(crushed[:len(crushed)-30])
		require.Error(t, err)
	})
}
