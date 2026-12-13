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
type extentFile struct {
	dev  readWriterAt
	ext  []ntfs.Extent
	size int64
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
	return &extentFile{dev: dev, ext: out, size: size}, nil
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
	read := 0
	err := f.span(off, n, func(devOff int64, lo, hi int) error {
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
	if short {
		return read, io.EOF
	}
	return read, nil
}

// WriteAt implements io.WriterAt. A write that does not lie wholly inside the
// file is refused with nothing written.
func (f *extentFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > f.size || int64(len(p)) > f.size-off {
		return 0, fmt.Errorf("write of %d bytes at %d is outside the file (%d bytes)", len(p), off, f.size)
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
