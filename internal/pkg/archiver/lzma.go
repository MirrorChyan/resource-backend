package archiver

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/ulikunitz/xz/lzma"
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
)

func init() {
	zip.RegisterDecompressor(ZipLZMA, newLZMAReader)
}

// readLZMAProps reads the header of an LZMA entry: the LZMA SDK version in 2 bytes, the
// size of the properties in 2 bytes, then the 5 bytes of properties.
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
	return props, nil
}

// newLZMAReader reads an LZMA entry as a .lzma stream. A decompressor is not told the
// size of its entry, so the stream must end with an end marker, which CheckZip demands.
func newLZMAReader(r io.Reader) io.ReadCloser {
	props, err := readLZMAProps(r)
	if err != nil {
		return errReader{err}
	}
	// a .lzma header is the properties and the size, all ones when unknown
	var head [lzma.HeaderLen]byte
	copy(head[:], props[:])
	binary.LittleEndian.PutUint64(head[len(props):], math.MaxUint64)
	lr, err := lzma.ReaderConfig{DictCap: lzmaDictCap}.NewReader(io.MultiReader(bytes.NewReader(head[:]), r))
	if err != nil {
		return errReader{fmt.Errorf("%w: %w", zip.ErrFormat, err)}
	}
	return io.NopCloser(lr)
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

// CheckZip makes sure UnpackZip can read every file of the archive, so that an upload it
// cannot is turned down at once rather than failing its task. The error wraps
// zip.ErrAlgorithm or zip.ErrFormat when the archive is at fault.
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
	props, err := readLZMAProps(raw)
	if err != nil {
		return err
	}
	if props[0] >= lzmaMaxProps {
		return fmt.Errorf("%w: lzma properties %#x", zip.ErrFormat, props[0])
	}
	if dict := binary.LittleEndian.Uint32(props[1:]); dict > lzmaDictCap {
		return fmt.Errorf("lzma dictionary of %d bytes, over %d: %w", dict, lzmaDictCap, zip.ErrAlgorithm)
	}
	return nil
}

// IsBadZip reports whether err tells of an archive that no try can unpack.
func IsBadZip(err error) bool {
	return errors.Is(err, zip.ErrAlgorithm) || errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum)
}
