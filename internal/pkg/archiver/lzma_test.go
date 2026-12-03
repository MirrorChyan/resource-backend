package archiver

import (
	"archive/zip"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// testdata/lzma.zip is written by Python's zipfile with ZIP_LZMA, as the uploads that need
// LZMA are; deflated.txt is deflated and glossary/ is a directory.
const lzmaFixture = "testdata/lzma.zip"

func TestUnpackZip_LZMA(t *testing.T) {
	require.NoError(t, CheckZip(lzmaFixture))

	dest := t.TempDir()
	require.NoError(t, UnpackZip(lzmaFixture, dest))

	want := map[string]string{
		"glossary/ja-zh.json": strings.Repeat("{\"こんにちは\": \"你好\"}\n", 200),
		"readme.txt":          "an lzma entry written by zipfile.ZIP_LZMA\n",
		"empty.txt":           "",
		"deflated.txt":        strings.Repeat("a deflated entry\n", 50),
	}
	for name, content := range want {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(name)))
		require.NoError(t, err, name)
		require.Equal(t, content, string(got), name)
	}
}

// rewriteZip copies the raw entries of src into a new zip, letting edit change the header
// and compressed bytes of each.
func rewriteZip(t *testing.T, src string, edit func(fh *zip.FileHeader, raw []byte) []byte) string {
	t.Helper()
	r, err := zip.OpenReader(src)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	dest := filepath.Join(t.TempDir(), "edited.zip")
	out, err := os.Create(dest)
	require.NoError(t, err)
	w := zip.NewWriter(out)
	for _, f := range r.File {
		rr, err := f.OpenRaw()
		require.NoError(t, err)
		raw, err := io.ReadAll(rr)
		require.NoError(t, err)
		fh := f.FileHeader
		raw = edit(&fh, raw)
		fh.CompressedSize64 = uint64(len(raw))
		fw, err := w.CreateRaw(&fh)
		require.NoError(t, err)
		_, err = fw.Write(raw)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, out.Close())
	return dest
}

// editLZMA lets edit change the LZMA entries only
func editLZMA(edit func(fh *zip.FileHeader, raw []byte)) func(*zip.FileHeader, []byte) []byte {
	return func(fh *zip.FileHeader, raw []byte) []byte {
		if fh.Method == ZipLZMA {
			edit(fh, raw)
		}
		return raw
	}
}

func TestCheckZip_Rejects(t *testing.T) {
	for _, c := range []struct {
		name    string
		edit    func(fh *zip.FileHeader, raw []byte) []byte
		wantErr error
	}{
		{"unsupported method", func(fh *zip.FileHeader, raw []byte) []byte {
			if fh.Method == zip.Deflate {
				fh.Method = 12 // bzip2
			}
			return raw
		}, zip.ErrAlgorithm},
		{"lzma without an end marker", editLZMA(func(fh *zip.FileHeader, raw []byte) {
			fh.Flags &^= lzmaEOSFlag
		}), zip.ErrAlgorithm},
		{"lzma dictionary too large", editLZMA(func(fh *zip.FileHeader, raw []byte) {
			binary.LittleEndian.PutUint32(raw[5:9], lzmaDictCap+1)
		}), zip.ErrAlgorithm},
		{"lzma properties out of range", editLZMA(func(fh *zip.FileHeader, raw []byte) {
			raw[4] = lzmaMaxProps
		}), zip.ErrFormat},
		{"lzma properties size", editLZMA(func(fh *zip.FileHeader, raw []byte) {
			binary.LittleEndian.PutUint16(raw[2:4], 4)
		}), zip.ErrFormat},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := rewriteZip(t, lzmaFixture, c.edit)
			err := CheckZip(src)
			require.ErrorIs(t, err, c.wantErr)
			require.True(t, IsBadZip(err))
		})
	}
}

// what CheckZip turns down for the dictionary or the properties, UnpackZip cannot read
// either, and tells so as a bad archive
func TestUnpackZip_BadLZMAIsBadZip(t *testing.T) {
	for name, edit := range map[string]func(fh *zip.FileHeader, raw []byte){
		"dictionary": func(fh *zip.FileHeader, raw []byte) {
			binary.LittleEndian.PutUint32(raw[5:9], lzmaDictCap+1)
		},
		"properties size": func(fh *zip.FileHeader, raw []byte) {
			binary.LittleEndian.PutUint16(raw[2:4], 4)
		},
	} {
		t.Run(name, func(t *testing.T) {
			src := rewriteZip(t, lzmaFixture, editLZMA(edit))
			err := UnpackZip(src, t.TempDir())
			require.Error(t, err)
			require.True(t, IsBadZip(err), "%v", err)
		})
	}
}

func TestCheckZip_AcceptsStoreAndDeflate(t *testing.T) {
	files := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(files, "a.txt"), []byte("data"), 0o644))
	deflated := filepath.Join(t.TempDir(), "deflated.zip")
	require.NoError(t, CompressToZip(files, deflated))
	require.NoError(t, CheckZip(deflated))

	stored := filepath.Join(t.TempDir(), "stored.zip")
	out, err := os.Create(stored)
	require.NoError(t, err)
	w := zip.NewWriter(out)
	fw, err := w.CreateHeader(&zip.FileHeader{Name: "a.txt", Method: zip.Store})
	require.NoError(t, err)
	_, err = fw.Write([]byte("data"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, out.Close())
	require.NoError(t, CheckZip(stored))
}

func TestCheckZip_NotAZip(t *testing.T) {
	src := filepath.Join(t.TempDir(), "bad.zip")
	require.NoError(t, os.WriteFile(src, []byte("PK\x03\x04 not a zip"), 0o644))
	err := CheckZip(src)
	require.ErrorIs(t, err, zip.ErrFormat)
	require.True(t, IsBadZip(err))
}
