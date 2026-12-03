package archiver

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		{"lzma lc+lp over 4", editLZMA(func(fh *zip.FileHeader, raw []byte) {
			raw[4] = 4*9 + 8 // lp 4, lc 8
		}), zip.ErrAlgorithm},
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
		"lc+lp": func(fh *zip.FileHeader, raw []byte) {
			raw[4] = 4*9 + 8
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

// rawEntry returns the compressed bytes of an entry of the fixture
func rawEntry(t *testing.T, name string) []byte {
	t.Helper()
	r, err := zip.OpenReader(lzmaFixture)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	for _, f := range r.File {
		if f.Name == name {
			rr, err := f.OpenRaw()
			require.NoError(t, err)
			raw, err := io.ReadAll(rr)
			require.NoError(t, err)
			return raw
		}
	}
	t.Fatalf("no %s in the fixture", name)
	return nil
}

// countingReader counts the reads of a file, which is no io.ByteReader
type countingReader struct {
	r     io.Reader
	reads int
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

// the decoder takes a byte at a time: without a buffer, each would be a read of the file
func TestLZMAReader_BuffersInput(t *testing.T) {
	raw := rawEntry(t, "glossary/ja-zh.json")
	in := &countingReader{r: bytes.NewReader(raw)}
	rc := newLZMAReader(in)
	got, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("{\"こんにちは\": \"你好\"}\n", 200), string(got))
	require.Greater(t, len(raw), 50)
	require.LessOrEqual(t, in.reads, 5, "%d reads for %d bytes", in.reads, len(raw))
}

// editEntry lets edit replace the compressed bytes of one entry of the fixture
func editEntry(name string, edit func(raw []byte) []byte) func(*zip.FileHeader, []byte) []byte {
	return func(fh *zip.FileHeader, raw []byte) []byte {
		if fh.Name == name {
			return edit(raw)
		}
		return raw
	}
}

var brokenLZMA = map[string]func(raw []byte) []byte{
	"truncated":   func(raw []byte) []byte { return raw[:len(raw)-10] },
	"header only": func(raw []byte) []byte { return raw[:9] },
	"flipped": func(raw []byte) []byte {
		for i := 20; i < 30; i++ {
			raw[i] ^= 0xff
		}
		return raw
	},
}

// a broken stream gets past CheckZip, which reads only the header, and fails to unpack as
// a bad archive, which the storage task does not retry
func TestUnpackZip_BrokenLZMAIsBadZip(t *testing.T) {
	for name, edit := range brokenLZMA {
		t.Run(name, func(t *testing.T) {
			src := rewriteZip(t, lzmaFixture, editEntry("glossary/ja-zh.json", edit))
			require.NoError(t, CheckZip(src))
			err := UnpackZip(src, t.TempDir())
			require.Error(t, err)
			require.True(t, IsBadZip(err), "%v", err)
		})
	}
}

// every reader gives its share of the budget back, however it ends: a leak would block
// the reads to come for good
func TestLZMABudgetReleased(t *testing.T) {
	srcs := []string{lzmaFixture}
	for _, edit := range brokenLZMA {
		srcs = append(srcs, rewriteZip(t, lzmaFixture, editEntry("glossary/ja-zh.json", edit)))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// the fixture asks for 8 MiB dictionaries: a few leaks would use up the budget
		for range 20 {
			for _, src := range srcs {
				_ = UnpackZip(src, t.TempDir())
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("reading LZMA entries blocked: the budget leaks")
	}
	require.True(t, lzmaBudget.TryAcquire(lzmaDictCap), "the whole budget is free again")
	lzmaBudget.Release(lzmaDictCap)
}
