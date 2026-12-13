// Package regf reads a Windows registry hive (the "regf" on-disk format) and
// edits one REG_SZ value in place. It is pure Go, builds with CGO_ENABLED=0
// and on every GOOS: it parses bytes, it never calls the Windows API.
//
// The hive is untrusted input: every offset, size and count read from it is
// bounded by the hive's own size, lists are walked under a budget, and no
// allocation is larger than the hive bins area.
//
// Reference: M. Suhanov, "Windows registry file format specification",
// https://github.com/msuhanov/regf/blob/master/Windows%20registry%20file%20format%20specification.md
package regf

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/go-volumes/safeio"
)

// Typed errors; test with errors.Is.
var (
	// ErrCorrupt wraps every structural defect found in a hive.
	ErrCorrupt = errors.New("regf: corrupt hive")
	// ErrDirty means the primary and secondary sequence numbers differ: a
	// transaction is pending in the .LOG1/.LOG2 files and Windows would
	// replay it over any edit made here.
	ErrDirty = errors.New("regf: hive is dirty (sequence numbers differ); transaction logs are pending")
	// ErrLocked means the base block flags say a kernel transaction (KTM)
	// holds the hive (bit 0x1 at offset 144): its state is not settled, so
	// nothing is written.
	ErrLocked = errors.New("regf: hive is locked by a kernel transaction (base block flags bit 0)")
	// ErrNoRoom means the new data does not fit where the old data lives.
	// Nothing is allocated and the file is never grown.
	ErrNoRoom = errors.New("regf: new data does not fit in the existing cell")
	// ErrKeyNotFound and ErrValueNotFound report an absent key or value.
	ErrKeyNotFound   = errors.New("regf: key not found")
	ErrValueNotFound = errors.New("regf: value not found")
	// ErrNotString is returned when a value is not REG_SZ / REG_EXPAND_SZ.
	ErrNotString = errors.New("regf: value is not REG_SZ or REG_EXPAND_SZ")
)

const (
	baseBlockSize = 4096
	hbinHdrSize   = 32
	checksumOff   = 508
	// flagsOff is the base block Flags field; bit 0 says a kernel
	// transaction locked the hive.
	flagsOff      = 144
	flagKTMLocked = 0x1
	// maxBins bounds the hive bins area: registry hives are limited to 2 GiB.
	maxBins = 1<<31 - 1
	// maxInline is the largest data stored in the vk data offset field.
	maxInline = 4
	// bigDataSeg is the largest db segment, and the largest data a plain
	// cell is used for under minor >= 4.
	bigDataSeg = 16344
)

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrCorrupt}, a...)...)
}

type bin struct{ start, size uint32 }

// Hive is an opened hive. It keeps no copy of the data: cells are read from
// the underlying io.ReaderAt on demand.
type Hive struct {
	r        io.ReaderAt
	size     int64
	minor    uint32
	rootOff  uint32
	binsSize uint32
	seq1     uint32
	seq2     uint32
	bins     []bin // sorted, contiguous, covering [0, binsSize)
}

func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }

// checksum is the base block checksum: XOR of the first 127 words, with
// 0xFFFFFFFF mapped to 0xFFFFFFFE and 0 to 1.
func checksum(b []byte) uint32 {
	var c uint32
	for i := 0; i+4 <= checksumOff; i += 4 {
		c ^= le32(b[i:])
	}
	switch c {
	case 0xFFFFFFFF:
		return 0xFFFFFFFE
	case 0:
		return 1
	}
	return c
}

// Open validates the base block (signature, checksum, version 1.3..1.6,
// primary hive file, hive bins size) and walks the hbin chain. A dirty hive
// opens fine for reading; see [Hive.Dirty].
func Open(r io.ReaderAt, size int64) (*Hive, error) {
	if size < baseBlockSize {
		return nil, corrupt("file of %d bytes is smaller than a base block", size)
	}
	hdr, err := safeio.ReadAtFull(r, 0, baseBlockSize, size)
	if err != nil {
		return nil, fmt.Errorf("regf: reading base block: %w", err)
	}
	if string(hdr[:4]) != "regf" {
		return nil, corrupt("bad signature %q", hdr[:4])
	}
	if want, got := checksum(hdr), le32(hdr[checksumOff:]); want != got {
		return nil, corrupt("base block checksum %#x, computed %#x", got, want)
	}
	if maj := le32(hdr[20:]); maj != 1 {
		return nil, corrupt("unsupported major version %d", maj)
	}
	minor := le32(hdr[24:])
	if minor < 3 || minor > 6 {
		return nil, corrupt("unsupported minor version %d", minor)
	}
	if t := le32(hdr[28:]); t != 0 {
		return nil, corrupt("file type %d is not a primary hive", t)
	}
	h := &Hive{
		r: r, size: size, minor: minor,
		seq1: le32(hdr[4:]), seq2: le32(hdr[8:]),
		rootOff: le32(hdr[36:]), binsSize: le32(hdr[40:]),
	}
	if h.binsSize == 0 || h.binsSize%baseBlockSize != 0 || h.binsSize > maxBins {
		return nil, corrupt("hive bins size %d invalid", h.binsSize)
	}
	if int64(h.binsSize) > size-baseBlockSize {
		return nil, corrupt("hive bins size %d exceeds file (%d bytes)", h.binsSize, size)
	}
	if err := h.walkBins(); err != nil {
		return nil, err
	}
	if _, err := h.nk(h.rootOff); err != nil {
		return nil, fmt.Errorf("regf: root key: %w", err)
	}
	return h, nil
}

func (h *Hive) walkBins() error {
	var off uint32
	// At most binsSize/4096 bins, since every bin is >= 4096 bytes: the bound
	// is part of the loop condition, not a guard of its own.
	for pass := uint32(0); pass < h.binsSize/baseBlockSize && off < h.binsSize; pass++ {
		b, err := safeio.ReadAtFull(h.r, baseBlockSize+int64(off), hbinHdrSize, h.size)
		if err != nil {
			return fmt.Errorf("regf: reading hbin at %d: %w", off, err)
		}
		if string(b[:4]) != "hbin" {
			return corrupt("no hbin signature at bin offset %d", off)
		}
		if le32(b[4:]) != off {
			return corrupt("hbin at %d claims offset %d", off, le32(b[4:]))
		}
		sz := le32(b[8:])
		if sz == 0 || sz%baseBlockSize != 0 || sz > h.binsSize-off {
			return corrupt("hbin at %d has size %d", off, sz)
		}
		h.bins = append(h.bins, bin{off, sz})
		off += sz
	}
	return nil
}

// Dirty reports whether the sequence numbers read at Open differed.
func (h *Hive) Dirty() bool { return h.seq1 != h.seq2 }

// MinorVersion returns the hive format minor version (3..6).
func (h *Hive) MinorVersion() uint32 { return h.minor }

// cell returns the data of the allocated cell at rel offset off (the bytes
// after its 4-byte size) and the file offset of that data.
func (h *Hive) cell(off uint32) ([]byte, int64, error) {
	// The bin lookup below subsumes a range check on off: an offset past the
	// bins finds no bin, one before the first bin body fails the header test,
	// and a cell reaching past its bin fails the end test further down.
	i := sort.Search(len(h.bins), func(i int) bool { return h.bins[i].start+h.bins[i].size > off })
	if i == len(h.bins) || off < h.bins[i].start+hbinHdrSize {
		return nil, 0, corrupt("cell offset %#x is not inside a bin body", off)
	}
	end := int64(h.bins[i].start) + int64(h.bins[i].size)
	fo := baseBlockSize + int64(off)
	sb, err := safeio.ReadAtFull(h.r, fo, 4, h.size)
	if err != nil {
		return nil, 0, fmt.Errorf("regf: reading cell %#x: %w", off, err)
	}
	// allocated cells carry a negative size; a free one (>= 0) gives n <= 0
	s := int64(int32(le32(sb)))
	n := -s
	if n < 8 || int64(off)+n > end {
		return nil, 0, corrupt("cell %#x is free or has size %d", off, s)
	}
	// cells are allocated in multiples of 8 bytes, starting on an 8-byte boundary
	if off%8 != 0 {
		return nil, 0, corrupt("cell offset %#x is not 8-byte aligned", off)
	}
	if n%8 != 0 {
		return nil, 0, corrupt("cell %#x has size %d, not a multiple of 8", off, n)
	}
	d, err := safeio.ReadAtFull(h.r, fo+4, n-4, h.size)
	if err != nil {
		return nil, 0, fmt.Errorf("regf: reading cell %#x: %w", off, err)
	}
	return d, fo + 4, nil
}
