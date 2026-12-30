package winedit

import (
	"strings"
	"testing"

	ntfs "github.com/go-filesystems/ntfs"
)

func TestExtentsSharingClustersRefused(t *testing.T) {
	dev := &memDisk{b: make([]byte, 4096)}
	for _, c := range []struct {
		name string
		ext  []ntfs.Extent
	}{
		{"the same range twice", []ntfs.Extent{{FileOffset: 0, DiskOffset: 512, Length: 512}, {FileOffset: 512, DiskOffset: 512, Length: 512}}},
		{"one byte, in disk order", []ntfs.Extent{{FileOffset: 0, DiskOffset: 512, Length: 512}, {FileOffset: 512, DiskOffset: 1023, Length: 512}}},
		{"one byte, against disk order", []ntfs.Extent{{FileOffset: 0, DiskOffset: 1023, Length: 512}, {FileOffset: 512, DiskOffset: 512, Length: 512}}},
		{"one inside the other", []ntfs.Extent{{FileOffset: 0, DiskOffset: 0, Length: 2048}, {FileOffset: 2048, DiskOffset: 512, Length: 8}}},
		{"not neighbours in the file", []ntfs.Extent{
			{FileOffset: 0, DiskOffset: 512, Length: 512},
			{FileOffset: 512, DiskOffset: 2048, Length: 512},
			{FileOffset: 1024, DiskOffset: 600, Length: 8},
		}},
	} {
		// a base moves every extent alike and must not change the answer
		for _, base := range []int64{0, 1024} {
			_, err := newExtentFile(dev, base, 3072, 4096, c.ext)
			if err == nil || !strings.Contains(err.Error(), "share the same clusters") {
				t.Errorf("%s, base %d: err = %v", c.name, base, err)
			}
		}
	}
}

func TestTouchingExtentsAccepted(t *testing.T) {
	dev := &memDisk{b: make([]byte, 4096)}
	// Three extents side by side on the disk, in another order than in the file.
	ext := []ntfs.Extent{
		{FileOffset: 0, DiskOffset: 1024, Length: 512},
		{FileOffset: 512, DiskOffset: 0, Length: 512},
		{FileOffset: 1024, DiskOffset: 512, Length: 512},
	}
	f, err := newExtentFile(dev, 0, 4096, 4096, ext)
	if err != nil {
		t.Fatal(err)
	}
	// The check sorts a copy: the file must still be read in its own order.
	if n, err := f.WriteAt([]byte{7}, 0); n != 1 || err != nil || dev.b[1024] != 7 {
		t.Fatalf("first byte of the file: %d %v, device holds %d", n, err, dev.b[1024])
	}
}

func TestWriteOutsideTheFileSaysSo(t *testing.T) {
	dev := &memDisk{b: make([]byte, 64)}
	f, err := newExtentFile(dev, 0, 64, 64, []ntfs.Extent{{FileOffset: 0, DiskOffset: 0, Length: 32}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		n   int
		off int64
	}{{1, -1}, {0, 33}, {1, 32}, {2, 31}, {33, 0}} {
		n, err := f.WriteAt(make([]byte, c.n), c.off)
		if n != 0 || err == nil || !strings.Contains(err.Error(), "outside the file") {
			t.Errorf("write of %d at %d: %d %v", c.n, c.off, n, err)
		}
	}
	if len(dev.writes) != 0 {
		t.Error("a refused write reached the device")
	}
}
