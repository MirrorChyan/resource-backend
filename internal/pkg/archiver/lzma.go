package archiver

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"github.com/ulikunitz/xz/lzma"
	"golang.org/x/sync/semaphore"
)

// ZipLZMA is the zip compression method of LZMA, as Python's zipfile.ZIP_LZMA writes.
const ZipLZMA uint16 = 14

const (
	// lzmaEOSFlag is the general purpose flag of an LZMA entry that ends with an end marker
	lzmaEOSFlag = 1 << 1
	// lzmaDictCap bounds the dictionary an entry may ask for; 7-Zip's ultra preset asks
	// for 64 MiB, Python's zipfile for 8 MiB
	lzmaDictCap = 64 << 20
	// lzmaMaxProps bounds the byte holding lc, lp and pb: (pb*5+lp)*9+lc
	lzmaMaxProps = 9 * 5 * 5
	// lzmaMaxLcLp bounds lc+lp, as liblzma does: the literal coder takes 0x300<<(lc+lp)
	// probabilities at once, 6 MiB at the most otherwise
	lzmaMaxLcLp = 4
)

// lzmaBudget bounds the dictionaries of the LZMA entries read at once. A dictionary grows
// with what an entry unpacks up to its size, while deflate's window is 32 KiB, and patches
// read many entries at once.
var lzmaBudget = semaphore.NewWeighted(lzmaDictCap)

func init() {
	zip.RegisterDecompressor(ZipLZMA, newLZMAReader)
}

// readLZMAProps reads the header of an LZMA entry: the LZMA SDK version in 2 bytes, the
// size of the properties in 2 bytes, then the 5 bytes of properties, which it checks.
func readLZMAProps(r io.Reader) ([5]byte, error) {
	var (
		props [5]byte
		head  [9]byte
	)
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return props, fmt.Errorf("%w: lzma header: %w", zip.ErrFormat, err)
	}
	if size := binary.LittleEndian.Uint16(head[2:4]); int(size) != len(props) {
		return props, fmt.Errorf("%w: lzma properties of %d bytes", zip.ErrFormat, size)
	}
	copy(props[:], head[4:])

	if props[0] >= lzmaMaxProps {
		return props, fmt.Errorf("%w: lzma properties %#x", zip.ErrFormat, props[0])
	}
	if lc, lp := props[0]%9, props[0]/9%5; lc+lp > lzmaMaxLcLp {
		return props, fmt.Errorf("lzma lc %d with lp %d: %w", lc, lp, zip.ErrAlgorithm)
	}
	if dict := lzmaDict(props); dict > lzmaDictCap {
		return props, fmt.Errorf("lzma dictionary of %d bytes, over %d: %w", dict, lzmaDictCap, zip.ErrAlgorithm)
	}
	return props, nil
}

func lzmaDict(props [5]byte) int64 {
	return int64(binary.LittleEndian.Uint32(props[1:]))
}

// newLZMAReader reads an LZMA entry as a .lzma stream. A decompressor is not told the
// size of its entry, so the stream must end with an end marker, which CheckZip demands.
func newLZMAReader(r io.Reader) io.ReadCloser {
	props, err := readLZMAProps(r)
	if err != nil {
		return errReader{err}
	}
	weight := max(lzmaDict(props), lzma.MinDictCap)
	// cannot fail: the context is never done, and no dictionary is over the budget
	_ = lzmaBudget.Acquire(context.Background(), weight)

	// a .lzma header is the properties and the size, all ones when unknown
	var head [lzma.HeaderLen]byte
	copy(head[:], props[:])
	binary.LittleEndian.PutUint64(head[len(props):], math.MaxUint64)
	// the decoder reads a byte at a time, each a read of the file without a buffer
	in := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(head[:]), r), 64<<10)
	lr, err := lzma.ReaderConfig{DictCap: lzmaDictCap}.NewReader(in)
	if err != nil {
		lzmaBudget.Release(weight)
		return errReader{fmt.Errorf("%w: lzma: %w", zip.ErrFormat, err)}
	}
	return &lzmaReader{r: lr, weight: weight}
}

// lzmaReader holds its share of lzmaBudget until closed
type lzmaReader struct {
	r      *lzma.Reader
	weight int64
	once   sync.Once
}

func (r *lzmaReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		// the stream is broken: reading it again cannot help
		err = fmt.Errorf("%w: lzma: %w", zip.ErrFormat, err)
	}
	return n, err
}

func (r *lzmaReader) Close() error {
	r.once.Do(func() {
		lzmaBudget.Release(r.weight)
	})
	return nil
}

type errReader struct {
	err error
}

func (r errReader) Read([]byte) (int, error) {
	return 0, r.err
}

func (r errReader) Close() error {
	return nil
}

// CheckZip checks that UnpackZip reads the compression of every file of the archive, so
// that an upload it cannot read is turned down at once rather than failing its task. It
// does not read the files, so a broken one gets past it. The error wraps zip.ErrAlgorithm
// or zip.ErrFormat when the archive is at fault.
func CheckZip(src string) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer func(r *zip.ReadCloser) {
		_ = r.Close()
	}(r)

	for _, f := range r.File {
		// UnpackZip does not read directories
		if f.FileInfo().IsDir() {
			continue
		}
		switch f.Method {
		case zip.Store, zip.Deflate:
		case ZipLZMA:
			if err := checkLZMA(f); err != nil {
				return fmt.Errorf("%s: %w", f.Name, err)
			}
		default:
			return fmt.Errorf("%s: compression method %d: %w", f.Name, f.Method, zip.ErrAlgorithm)
		}
	}
	return nil
}

func checkLZMA(f *zip.File) error {
	if f.Flags&lzmaEOSFlag == 0 {
		return fmt.Errorf("lzma without an end marker: %w", zip.ErrAlgorithm)
	}
	raw, err := f.OpenRaw()
	if err != nil {
		return err
	}
	_, err = readLZMAProps(raw)
	return err
}

// IsBadZip reports whether err tells of an archive that no try can unpack.
func IsBadZip(err error) bool {
	var corrupt flate.CorruptInputError
	return errors.Is(err, zip.ErrAlgorithm) || errors.Is(err, zip.ErrFormat) ||
		errors.Is(err, zip.ErrChecksum) || errors.As(err, &corrupt)
}
