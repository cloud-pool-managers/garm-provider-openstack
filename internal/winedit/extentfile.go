package winedit

import (
	"errors"
	"fmt"
	"io"
	"math"
	"sort"

	ntfs "github.com/go-filesystems/ntfs"
)

// readWriterAt is the random access disk the editor works on; it is
// client.ReadWriterAt without the import.
type readWriterAt interface {
	io.ReaderAt
	io.WriterAt
}

// extentFile is one file of an NTFS volume seen through its extent map: byte
// off of the file is byte base+DiskOffset+(off-FileOffset) of the device. It
// reads and writes ONLY inside the file's own clusters; any access past its
// size is refused before a single byte moves.
//
// Windows allocates a hive larger than what it has written to it so far. The
// last zeros bytes of such a file read as zeros WHATEVER its clusters hold, and
// a byte written there would not become part of the file: reads supply the
// zeros without touching the device, and writes are refused.
type extentFile struct {
	dev   readWriterAt
	ext   []ntfs.Extent
	size  int64
	zeros int64
}

// errUninitialized refuses a write past the initialized size of the file.
var errUninitialized = errors.New("the write reaches the part of the file Windows has not initialized")

// setInitialized declares that only the first n bytes of the file are read
// from and written to its clusters.
func (f *extentFile) setInitialized(n int64) error {
	if n < 0 || n > f.size {
		return fmt.Errorf("initialized size %d is outside the file (%d bytes)", n, f.size)
	}
	f.zeros = f.size - n
	return nil
}

// writable refuses a write of n bytes at off that leaves the initialized part.
func (f *extentFile) writable(n int, off int64) error {
	if init := f.size - f.zeros; int64(n) > init-off {
		return fmt.Errorf("%w: %d bytes at %d, initialized up to %d", errUninitialized, n, off, init)
	}
	return nil
}

// newExtentFile validates an extent map: it must cover [0,size) with no gap
// or overlap, and every extent must lie inside [0,limit) of the volume that
// starts at base on the device. base+limit must not exceed devSize.
func newExtentFile(dev readWriterAt, base, limit, devSize int64, ext []ntfs.Extent) (*extentFile, error) {
	if len(ext) == 0 {
		return nil, errors.New("the file has no extent")
	}
	if base < 0 || limit < 0 || base > devSize || limit > devSize-base {
		return nil, fmt.Errorf("the volume [%d,+%d) is outside the device (%d bytes)", base, limit, devSize)
	}
	out := make([]ntfs.Extent, len(ext))
	var size int64
	for i, e := range ext {
		if e.Length <= 0 || e.DiskOffset < 0 || e.FileOffset != size {
			return nil, fmt.Errorf("extent %d is not contiguous with the previous ones: %+v", i, e)
		}
		if e.DiskOffset > limit || e.Length > limit-e.DiskOffset {
			return nil, fmt.Errorf("extent %d leaves the volume: %+v", i, e)
		}
		if e.Length > math.MaxInt64-size {
			return nil, fmt.Errorf("extent %d overflows the file size", i)
		}
		out[i] = ntfs.Extent{FileOffset: e.FileOffset, DiskOffset: base + e.DiskOffset, Length: e.Length}
		size += e.Length
	}
	if err := disjoint(out); err != nil {
		return nil, err
	}
	return &extentFile{dev: dev, ext: out, size: size}, nil
}

// disjoint refuses two extents that share a byte of the device. Such a file is
// corrupt: a write to one part of it would change another part, which the
// scratch copy of the dry run does not show. The extents must be non-empty and
// end inside the device.
func disjoint(ext []ntfs.Extent) error {
	byDisk := append([]ntfs.Extent(nil), ext...)
	sort.Slice(byDisk, func(i, j int) bool { return byDisk[i].DiskOffset < byDisk[j].DiskOffset })
	for i := 1; i < len(byDisk); i++ {
		a, b := byDisk[i-1], byDisk[i]
		if b.DiskOffset < a.DiskOffset+a.Length {
			return fmt.Errorf("two extents share the same clusters: %+v and %+v", a, b)
		}
	}
	return nil
}

// Size is the file length in bytes.
func (f *extentFile) Size() int64 { return f.size }

// span calls fn for each piece of [off,off+n) with its device offset and the
// slice bounds, in order.
func (f *extentFile) span(off int64, n int, fn func(devOff int64, lo, hi int) error) error {
	i := sort.Search(len(f.ext), func(i int) bool { return f.ext[i].FileOffset+f.ext[i].Length > off })
	done := 0
	for done < n && i < len(f.ext) {
		e := f.ext[i]
		at := off + int64(done)
		inside := at - e.FileOffset
		take := int64(n - done)
		if rest := e.Length - inside; take > rest {
			take = rest
		}
		if err := fn(e.DiskOffset+inside, done, done+int(take)); err != nil {
			return err
		}
		done += int(take)
		i++
	}
	return nil
}

// ReadAt implements io.ReaderAt.
func (f *extentFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= f.size {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	n := len(p)
	short := false
	if int64(n) > f.size-off {
		n, short = int(f.size-off), true
	}
	stored := int(min(int64(n), max(0, f.size-f.zeros-off)))
	read := 0
	err := f.span(off, stored, func(devOff int64, lo, hi int) error {
		m, err := f.dev.ReadAt(p[lo:hi], devOff)
		read += m
		if m == hi-lo {
			return nil
		}
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return err
	})
	if err != nil {
		return read, err
	}
	clear(p[stored:n])
	read += n - stored
	if short {
		return read, io.EOF
	}
	return read, nil
}

// WriteAt implements io.WriterAt. A write that does not lie wholly inside the
// initialized part of the file is refused with nothing written.
func (f *extentFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > f.size || int64(len(p)) > f.size-off {
		return 0, fmt.Errorf("write of %d bytes at %d is outside the file (%d bytes)", len(p), off, f.size)
	}
	if err := f.writable(len(p), off); err != nil {
		return 0, err
	}
	wrote := 0
	err := f.span(off, len(p), func(devOff int64, lo, hi int) error {
		m, err := f.dev.WriteAt(p[lo:hi], devOff)
		wrote += m
		if err == nil && m != hi-lo {
			err = io.ErrShortWrite
		}
		return err
	})
	return wrote, err
}

// Sync flushes the device when it can be flushed. regf calls it between the
// phases of an edit, so a power loss leaves a hive that reads as dirty and
// never a torn one that reads as clean.
func (f *extentFile) Sync() error {
	if s, ok := f.dev.(interface{ Sync() error }); ok {
		return s.Sync()
	}
	return nil
}

// dryRun writes to the scratch copy of a hive and refuses what the hive itself
// would refuse, so that an edit that cannot finish on the disk never starts.
type dryRun struct {
	memFile
	hive *extentFile
}

func (d dryRun) WriteAt(p []byte, off int64) (int, error) {
	if err := d.hive.writable(len(p), off); err != nil {
		return 0, err
	}
	return d.memFile.WriteAt(p, off)
}

// memFile is an in-memory io.ReaderAt and io.WriterAt, the scratch copy a
// dry run edits.
type memFile []byte

func (m memFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(m)) {
		return 0, errors.New("offset out of range")
	}
	n := copy(p, m[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m memFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(m)) || int64(len(p)) > int64(len(m))-off {
		return 0, errors.New("write outside the buffer")
	}
	return copy(m[off:], p), nil
}
