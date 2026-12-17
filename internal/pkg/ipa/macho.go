package ipa

import (
	"archive/zip"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"

	"howett.net/plist"
)

const (
	fatMagic        = 0xcafebabe
	fatMagic64      = 0xcafebabf
	machMagic       = 0xfeedface
	machMagic64     = 0xfeedfacf
	cpuTypeARM64    = 0x0100000c
	lcCodeSignature = 0x1d

	csMagicEmbeddedSignature    = 0xfade0cc0
	csMagicEmbeddedEntitlements = 0xfade7171

	maxFatArches     = 64
	maxLoadCommands  = 16 << 20
	maxSignatureSize = 64 << 20
)

// readEntitlements returns the entitlements of a Mach-O executable, nil when it is not
// signed. It reads r forward only, so the executable needs no unpacking from the archive.
// Of a universal binary it reads the arm64 slice, or the first one.
func readEntitlements(r io.Reader) (map[string]any, error) {
	s := &stream{r: r}
	magic, err := s.uint32(binary.BigEndian)
	if err != nil {
		return nil, err
	}
	var base int64
	if magic == fatMagic || magic == fatMagic64 {
		if base, err = s.fatSlice(magic == fatMagic64); err != nil {
			return nil, err
		}
		if err := s.skipTo(base); err != nil {
			return nil, err
		}
		if magic, err = s.uint32(binary.BigEndian); err != nil {
			return nil, err
		}
	}
	return s.thin(base, magic)
}

type stream struct {
	r   io.Reader
	off int64
}

func (s *stream) read(n int64) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(s.r, buf); err != nil {
		return nil, readErr(err)
	}
	s.off += n
	return buf, nil
}

func (s *stream) uint32(order binary.ByteOrder) (uint32, error) {
	b, err := s.read(4)
	if err != nil {
		return 0, err
	}
	return order.Uint32(b), nil
}

func (s *stream) skipTo(off int64) error {
	if off < s.off {
		return fmt.Errorf("%w: mach-o data at %d precedes %d", ErrInvalid, off, s.off)
	}
	n, err := io.CopyN(io.Discard, s.r, off-s.off)
	s.off += n
	if err != nil {
		return readErr(err)
	}
	return nil
}

func (s *stream) fatSlice(wide bool) (int64, error) {
	n, err := s.uint32(binary.BigEndian)
	if err != nil {
		return 0, err
	}
	if n == 0 || n > maxFatArches {
		return 0, fmt.Errorf("%w: universal binary of %d architectures", ErrInvalid, n)
	}
	// fat_arch: cputype, cpusubtype, offset, size, align; fat_arch_64 widens offset and size
	size := int64(20)
	if wide {
		size = 32
	}
	table, err := s.read(int64(n) * size)
	if err != nil {
		return 0, err
	}
	first := int64(-1)
	for i := range int64(n) {
		e := table[i*size:]
		off := int64(binary.BigEndian.Uint32(e[8:]))
		if wide {
			u := binary.BigEndian.Uint64(e[8:])
			if u > 1<<62 {
				return 0, fmt.Errorf("%w: universal binary slice at %d", ErrInvalid, u)
			}
			off = int64(u)
		}
		if binary.BigEndian.Uint32(e) == cpuTypeARM64 {
			return off, nil
		}
		if first < 0 {
			first = off
		}
	}
	return first, nil
}

// thin reads the Mach-O image at base, whose magic was read.
func (s *stream) thin(base int64, magic uint32) (map[string]any, error) {
	var order binary.ByteOrder
	switch {
	case magic == machMagic || magic == machMagic64:
		order = binary.BigEndian
	case bits.ReverseBytes32(magic) == machMagic || bits.ReverseBytes32(magic) == machMagic64:
		order = binary.LittleEndian
		magic = bits.ReverseBytes32(magic)
	default:
		return nil, fmt.Errorf("%w: not a mach-o executable", ErrInvalid)
	}
	// cputype, cpusubtype, filetype, ncmds, sizeofcmds, flags, and reserved in 64 bits
	headerSize := int64(24)
	if magic == machMagic64 {
		headerSize = 28
	}
	header, err := s.read(headerSize)
	if err != nil {
		return nil, err
	}
	ncmds, sizeofcmds := order.Uint32(header[12:]), order.Uint32(header[16:])
	if sizeofcmds > maxLoadCommands {
		return nil, fmt.Errorf("%w: %d bytes of load commands", ErrInvalid, sizeofcmds)
	}
	cmds, err := s.read(int64(sizeofcmds))
	if err != nil {
		return nil, err
	}

	var p uint64
	for range ncmds {
		if p+8 > uint64(len(cmds)) {
			return nil, fmt.Errorf("%w: load commands overrun", ErrInvalid)
		}
		cmd, size := order.Uint32(cmds[p:]), uint64(order.Uint32(cmds[p+4:]))
		if size < 8 || p+size > uint64(len(cmds)) {
			return nil, fmt.Errorf("%w: load command of %d bytes", ErrInvalid, size)
		}
		if cmd != lcCodeSignature {
			p += size
			continue
		}
		// linkedit_data_command: cmd, cmdsize, dataoff, datasize
		if size < 16 {
			return nil, fmt.Errorf("%w: code signature command of %d bytes", ErrInvalid, size)
		}
		dataoff, datasize := order.Uint32(cmds[p+8:]), order.Uint32(cmds[p+12:])
		if datasize > maxSignatureSize {
			return nil, fmt.Errorf("%w: code signature of %d bytes", ErrInvalid, datasize)
		}
		if err := s.skipTo(base + int64(dataoff)); err != nil {
			return nil, err
		}
		sig, err := s.read(int64(datasize))
		if err != nil {
			return nil, err
		}
		return parseSignature(sig)
	}
	return nil, nil
}

// parseSignature reads an embedded code signature, big-endian whatever the executable is.
func parseSignature(sig []byte) (map[string]any, error) {
	be := binary.BigEndian
	if len(sig) < 12 || be.Uint32(sig) != csMagicEmbeddedSignature {
		return nil, fmt.Errorf("%w: not an embedded code signature", ErrInvalid)
	}
	count := uint64(be.Uint32(sig[8:]))
	if 12+count*8 > uint64(len(sig)) {
		return nil, fmt.Errorf("%w: code signature of %d blobs", ErrInvalid, count)
	}
	for i := range count {
		off := uint64(be.Uint32(sig[12+i*8+4:]))
		if off+8 > uint64(len(sig)) {
			return nil, fmt.Errorf("%w: code signature blob at %d", ErrInvalid, off)
		}
		if be.Uint32(sig[off:]) != csMagicEmbeddedEntitlements {
			continue
		}
		length := uint64(be.Uint32(sig[off+4:]))
		if length < 8 || off+length > uint64(len(sig)) {
			return nil, fmt.Errorf("%w: entitlements blob of %d bytes", ErrInvalid, length)
		}
		m := map[string]any{}
		if _, err := plist.Unmarshal(sig[off+8:off+length], &m); err != nil {
			return nil, fmt.Errorf("%w: entitlements: %w", ErrInvalid, err)
		}
		return m, nil
	}
	return nil, nil
}

// readErr marks a truncated or corrupted executable as invalid.
func readErr(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, zip.ErrChecksum) {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if _, ok := errors.AsType[flate.CorruptInputError](err); ok {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return err
}
