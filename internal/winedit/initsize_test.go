package winedit

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	filesystem "github.com/go-filesystems/interface"
	ntfs "github.com/go-filesystems/ntfs"
)

// Windows allocates the SYSTEM hive larger than what it has written to it. The
// clusters behind the rest keep whatever the disk held before: these tests put
// staleByte there and hold the editor to never seeing nor changing it.

const staleByte = 0xEE

func newEnvInit(hive []byte, initialized int) *env {
	d := buildDisk(buildNTFSInit(hive, initialized, false), nil, false)
	return &env{d: d, md: &memDisk{b: append([]byte(nil), d.img...)}}
}

// rawHive is what the clusters of the hive hold on the device now.
func (e *env) rawHive() []byte {
	return (&disk{img: e.md.b, volStart: e.d.volStart, vol: e.d.vol}).hiveBytes()
}

func TestEditHiveWithUninitializedTail(t *testing.T) {
	hive := buildHive(systemTree(bothSets, 63))
	init := len(hive)
	stale := bytes.Repeat([]byte{staleByte}, 5*cluster+100)
	e := newEnvInit(append(hive, stale...), init)

	if err := e.edit("runner-1"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(e.rawHive()[init:], stale) {
		t.Fatal("the clusters past the initialized size changed")
	}
	for _, s := range bothSets {
		if got := e.value(t, s+`\Services\Tcpip\Parameters`, "Hostname"); got != "runner-1" {
			t.Errorf("%s Hostname = %q", s, got)
		}
		if got := e.value(t, s+`\Control\ComputerName\ComputerName`, "ComputerName"); got != "RUNNER-1" {
			t.Errorf("%s ComputerName = %q", s, got)
		}
	}
}

// moveLastValue moves the data of the last "NV Hostname" value to a bin of its
// own at the end of the hive, whose bytes after the current name are all zero.
// It returns the hive and the offset of that data.
func moveLastValue(t *testing.T, hive []byte) ([]byte, int) {
	t.Helper()
	name := bytes.LastIndex(hive, []byte("NV Hostname"))
	if name < 20 || string(hive[name-20:name-18]) != "vk" {
		t.Fatal("no NV Hostname value in the fixture")
	}
	vk := hive[name-20:]
	old := 0x1000 + int(binary.LittleEndian.Uint32(vk[8:])) + 4
	data := append([]byte(nil), hive[old:old+int(binary.LittleEndian.Uint32(vk[4:]))]...)

	binAt := len(hive) - 0x1000
	bin := make([]byte, 4096)
	copy(bin, "hbin")
	binary.LittleEndian.PutUint32(bin[4:], uint32(binAt))
	binary.LittleEndian.PutUint32(bin[8:], uint32(len(bin)))
	cell := int32(len(bin) - 32)
	binary.LittleEndian.PutUint32(bin[32:], uint32(-cell))
	copy(bin[36:], data)
	binary.LittleEndian.PutUint32(vk[8:], uint32(binAt+32))

	hive = append(hive, bin...)
	binary.LittleEndian.PutUint32(hive[40:], uint32(len(hive)-0x1000))
	binary.LittleEndian.PutUint32(hive[508:], hiveChecksum(hive))
	return hive, 0x1000 + binAt + 36
}

// A value whose room lies past the initialized size reads well (its tail is
// zeros) and cannot be written. The dry run must find that out: the other
// values come first, so a refusal by the disk alone would leave half an edit.
func TestEditRefusedWhenAValueReachesTheUninitializedTail(t *testing.T) {
	long := strings.Repeat("r", 40)
	hive, at := moveLastValue(t, buildHive(systemTree(bothSets, 63)))

	e := newEnvInit(append([]byte(nil), hive...), len(hive))
	if err := e.edit(long); err != nil {
		t.Fatalf("the same hive, wholly initialized: %v", err)
	}

	init := at + len(sz("golden"))
	for i := init; i < len(hive); i++ {
		hive[i] = staleByte
	}
	e = newEnvInit(hive, init)
	before := append([]byte(nil), e.md.b...)
	err := e.edit(long)
	if !errors.Is(err, errUninitialized) {
		t.Fatalf("err = %v, want %v", err, errUninitialized)
	}
	if len(e.md.writes) != 0 || !bytes.Equal(before, e.md.b) {
		t.Fatalf("%d writes before the refusal", len(e.md.writes))
	}
}

func TestInitializedSizeOutsideTheFileRefused(t *testing.T) {
	size := int64(len(buildHive(systemTree(bothSets, 63))))
	for _, n := range []int64{-1, size + 1} {
		withDriver(t, func(f filesystem.Filesystem) filesystem.Filesystem {
			return &fsWrap{Filesystem: f, m: f.(ntfs.ExtentMapper), initSize: &n}
		})
		e := newEnv(t, bothSets, 63, false)
		e.mustFailWith(t, "runner-1", "outside the file")
		if len(e.md.writes) != 0 {
			t.Fatal("wrote")
		}
	}
}

func TestExtentFileInitializedBounds(t *testing.T) {
	dev := &memDisk{b: bytes.Repeat([]byte{staleByte}, 64)}
	f, err := newExtentFile(dev, 0, 64, 64, []ntfs.Extent{
		{FileOffset: 0, DiskOffset: 32, Length: 8}, {FileOffset: 8, DiskOffset: 8, Length: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{0, 16, 10} { // both ends are legitimate
		if err := f.setInitialized(n); err != nil {
			t.Fatalf("setInitialized(%d): %v", n, err)
		}
	}
	for _, n := range []int64{-1, 17} {
		if err := f.setInitialized(n); err == nil {
			t.Fatalf("setInitialized(%d) accepted", n)
		}
	}

	read := func(off int64, n int) ([]byte, error) {
		p := bytes.Repeat([]byte{0x55}, n)
		m, err := f.ReadAt(p, off)
		return p[:m], err
	}
	want := func(stale, zeros int) []byte {
		return append(bytes.Repeat([]byte{staleByte}, stale), make([]byte, zeros)...)
	}
	if b, err := read(6, 8); err != nil || !bytes.Equal(b, want(4, 4)) {
		t.Errorf("across the boundary: % x %v", b, err)
	}
	if b, err := read(0, 20); err != io.EOF || !bytes.Equal(b, want(10, 6)) {
		t.Errorf("past the end: % x %v", b, err)
	}
	dev.reads = 0
	if b, err := read(12, 4); err != nil || !bytes.Equal(b, want(0, 4)) || dev.reads != 0 {
		t.Errorf("past the initialized size: % x %v, %d device reads", b, err, dev.reads)
	}

	for _, c := range []struct {
		off int64
		n   int
	}{{9, 2}, {10, 1}, {15, 1}, {0, 16}} {
		if n, err := f.WriteAt(make([]byte, c.n), c.off); n != 0 || !errors.Is(err, errUninitialized) {
			t.Errorf("write of %d at %d: %d %v", c.n, c.off, n, err)
		}
	}
	if len(dev.writes) != 0 {
		t.Fatal("a refused write reached the device")
	}
	if n, err := f.WriteAt([]byte{1, 2}, 8); n != 2 || err != nil || dev.b[8] != 1 || dev.b[9] != 2 {
		t.Errorf("write up to the boundary: %d %v", n, err)
	}
}

func TestDryRunRefusesWhatTheHiveRefuses(t *testing.T) {
	f := &extentFile{size: 16, zeros: 6}
	d := dryRun{make(memFile, 16), f}
	if n, err := d.WriteAt([]byte{1, 1}, 9); n != 0 || !errors.Is(err, errUninitialized) || d.memFile[9] != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if n, err := d.WriteAt([]byte{1, 1}, 8); n != 2 || err != nil || d.memFile[9] != 1 {
		t.Fatalf("%d %v", n, err)
	}
}
