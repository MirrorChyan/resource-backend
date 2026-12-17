package ipa

import (
	"bytes"
	"cmp"
	"compress/flate"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"io"
	"slices"
	"strings"
)

const (
	maxIconSize   = 4 << 20
	maxIconPixels = 4096 * 4096
)

var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// icon returns the largest icon file the Info.plist names, as a standard PNG. Icons only
// in the asset catalog are not read.
func (a *archive) icon() []byte {
	prefixes := iconNames(a.app.plist)
	if len(prefixes) == 0 {
		return nil
	}
	type candidate struct {
		name  string
		data  []byte
		width uint32
	}
	var found []candidate
	for name := range a.files {
		file, ok := strings.CutPrefix(name, a.app.dir)
		if !ok || strings.Contains(file, "/") || !strings.HasSuffix(strings.ToLower(file), ".png") {
			continue
		}
		if !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(file, p) }) {
			continue
		}
		data, err := a.read(name, maxIconSize)
		if err != nil {
			continue
		}
		if width, ok := pngWidth(data); ok {
			found = append(found, candidate{name: name, data: data, width: width})
		}
	}
	slices.SortFunc(found, func(x, y candidate) int {
		return cmp.Or(cmp.Compare(y.width, x.width), strings.Compare(x.name, y.name))
	})
	for _, c := range found {
		if data, err := standardPNG(c.data); err == nil {
			return data
		}
	}
	return nil
}

func iconNames(m map[string]any) []string {
	var names []string
	add := func(v any) {
		if s, ok := v.(string); ok && s != "" {
			// a name may come with its extension, the files then add a scale before it
			names = append(names, strings.TrimSuffix(s, ".png"))
		}
	}
	for _, key := range []string{"CFBundleIcons", "CFBundleIcons~ipad"} {
		icons, _ := m[key].(map[string]any)
		primary, _ := icons["CFBundlePrimaryIcon"].(map[string]any)
		files, _ := primary["CFBundleIconFiles"].([]any)
		for _, f := range files {
			add(f)
		}
		add(primary["CFBundleIconName"])
	}
	files, _ := m["CFBundleIconFiles"].([]any)
	for _, f := range files {
		add(f)
	}
	add(m["CFBundleIconFile"])
	slices.Sort(names)
	return slices.Compact(names)
}

type pngChunk struct {
	typ  string
	data []byte
}

func pngChunks(data []byte) ([]pngChunk, error) {
	if !bytes.HasPrefix(data, pngSignature) {
		return nil, errors.New("not a png")
	}
	var chunks []pngChunk
	for p := len(pngSignature); p+8 <= len(data); {
		n := uint64(binary.BigEndian.Uint32(data[p:]))
		end := uint64(p) + 12 + n
		if end > uint64(len(data)) {
			return nil, errors.New("png chunk overruns the file")
		}
		c := pngChunk{typ: string(data[p+4 : p+8]), data: data[p+8 : uint64(p)+8+n]}
		if c.typ == "IEND" {
			return chunks, nil
		}
		chunks = append(chunks, c)
		p = int(end)
	}
	return chunks, nil
}

func pngWidth(data []byte) (uint32, bool) {
	chunks, err := pngChunks(data)
	if err != nil {
		return 0, false
	}
	for _, c := range chunks {
		if c.typ == "IHDR" && len(c.data) >= 13 {
			return binary.BigEndian.Uint32(c.data), true
		}
	}
	return 0, false
}

// standardPNG converts a PNG crushed by Xcode, which only Apple reads: it starts with a
// CgBI chunk, its data is deflated without a zlib header, and its pixels are BGRA with
// premultiplied alpha. Any other PNG is returned as it is.
func standardPNG(data []byte) ([]byte, error) {
	chunks, err := pngChunks(data)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 || chunks[0].typ != "CgBI" {
		if _, err := png.Decode(bytes.NewReader(data)); err != nil {
			return nil, err
		}
		return data, nil
	}
	img, err := decodeCrushed(chunks)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeCrushed(chunks []pngChunk) (*image.NRGBA, error) {
	var (
		ihdr []byte
		idat bytes.Buffer
	)
	for _, c := range chunks {
		switch c.typ {
		case "IHDR":
			ihdr = c.data
		case "IDAT":
			idat.Write(c.data)
		}
	}
	if len(ihdr) < 13 {
		return nil, errors.New("png has no header")
	}
	var (
		width     = uint64(binary.BigEndian.Uint32(ihdr))
		height    = uint64(binary.BigEndian.Uint32(ihdr[4:]))
		depth     = ihdr[8]
		colorType = ihdr[9]
		interlace = ihdr[12]
		bpp       uint64
	)
	switch colorType {
	case 2:
		bpp = 3
	case 6:
		bpp = 4
	}
	if depth != 8 || bpp == 0 || interlace != 0 {
		return nil, errors.New("unsupported crushed png")
	}
	if width == 0 || height == 0 || width*height > maxIconPixels {
		return nil, errors.New("crushed png too large")
	}

	stride := width * bpp
	size := height * (stride + 1)
	raw, err := io.ReadAll(io.LimitReader(flate.NewReader(&idat), int64(size)+1))
	if err != nil {
		return nil, err
	}
	if uint64(len(raw)) != size {
		return nil, errors.New("crushed png data has the wrong size")
	}

	img := image.NewNRGBA(image.Rect(0, 0, int(width), int(height)))
	prev := make([]byte, stride)
	for y := range height {
		line := raw[y*(stride+1) : (y+1)*(stride+1)]
		cur := line[1:]
		if err := unfilter(line[0], cur, prev, int(bpp)); err != nil {
			return nil, err
		}
		for x := range width {
			px := cur[x*bpp:]
			b, g, r, alpha := px[0], px[1], px[2], byte(0xff)
			if bpp == 4 {
				alpha = px[3]
			}
			o := img.PixOffset(int(x), int(y))
			img.Pix[o+0] = unpremultiply(r, alpha)
			img.Pix[o+1] = unpremultiply(g, alpha)
			img.Pix[o+2] = unpremultiply(b, alpha)
			img.Pix[o+3] = alpha
		}
		prev = cur
	}
	return img, nil
}

func unpremultiply(c, alpha byte) byte {
	if alpha == 0 || alpha == 0xff {
		return c
	}
	v := (uint32(c)*0xff + uint32(alpha)/2) / uint32(alpha)
	return byte(min(v, 0xff))
}

// unfilter reverses the PNG filter of cur in place; prev is the row above, unfiltered.
func unfilter(filter byte, cur, prev []byte, bpp int) error {
	switch filter {
	case 0:
	case 1:
		for i := bpp; i < len(cur); i++ {
			cur[i] += cur[i-bpp]
		}
	case 2:
		for i := range cur {
			cur[i] += prev[i]
		}
	case 3:
		for i := range cur {
			var left int
			if i >= bpp {
				left = int(cur[i-bpp])
			}
			cur[i] += byte((left + int(prev[i])) / 2)
		}
	case 4:
		for i := range cur {
			var left, upLeft byte
			if i >= bpp {
				left, upLeft = cur[i-bpp], prev[i-bpp]
			}
			cur[i] += paeth(left, prev[i], upLeft)
		}
	default:
		return errors.New("unknown png filter")
	}
	return nil
}

func paeth(a, b, c byte) byte {
	p := int(a) + int(b) - int(c)
	pa, pb, pc := abs(p-int(a)), abs(p-int(b)), abs(p-int(c))
	switch {
	case pa <= pb && pa <= pc:
		return a
	case pb <= pc:
		return b
	}
	return c
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
