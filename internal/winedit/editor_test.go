package winedit

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	ntfs "github.com/go-filesystems/ntfs"
	"github.com/go-mswin/regf"
	"github.com/go-volumes/gpt"
)

var (
	errEOF      = io.EOF
	errInjected = errors.New("injected write failure")
)

var bothSets = []string{"ControlSet001", "ControlSet002"}

type env struct {
	d  *disk
	md *memDisk
}

func newEnv(t testing.TB, sets []string, chars int, dirtyVol bool) *env {
	t.Helper()
	v := buildNTFS(buildHive(systemTree(sets, chars)), dirtyVol)
	d := buildDisk(v, nil, false)
	return &env{d: d, md: &memDisk{b: append([]byte(nil), d.img...)}}
}

func (e *env) edit(name string) error {
	return Editor{}.Edit(context.Background(), e.md, int64(len(e.md.b)), name)
}

// hive reads the SYSTEM hive back from the device bytes.
func (e *env) hive(t testing.TB) *regf.Hive {
	t.Helper()
	d := &disk{img: e.md.b, volStart: e.d.volStart, vol: e.d.vol}
	b := d.hiveBytes()
	h, err := regf.Open(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("regf.Open: %v", err)
	}
	return h
}

func (e *env) value(t testing.TB, key, name string) string {
	t.Helper()
	k, err := e.hive(t).Key(key)
	if err != nil {
		t.Fatal(err)
	}
	v, err := k.Value(name)
	if err != nil {
		t.Fatal(err)
	}
	s, err := v.String()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBasicDataGUIDWireBytes(t *testing.T) {
	want, err := gpt.ParseUUID("EBD0A0A2-B9E5-4433-87C0-68B6B72699C7")
	if err != nil {
		t.Fatal(err)
	}
	if BasicDataGUID != [16]byte(want) {
		t.Fatalf("BasicDataGUID = % x, gpt.ParseUUID gives % x", BasicDataGUID, want)
	}
}

func TestFixtureIsGenuine(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	parts, err := gpt.List(e.md, int64(len(e.md.b)))
	if err != nil || len(parts) != 3 {
		t.Fatalf("gpt.List: %v %v", parts, err)
	}
	p := parts[2]
	fs, err := ntfs.OpenReader(io.NewSectionReader(e.md, p.StartOffset, p.Length), p.Length)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	ext, err := fs.(ntfs.ExtentMapper).Extents(HivePath)
	if err != nil || len(ext) != 2 {
		t.Fatalf("Extents: %v %v", ext, err)
	}
	if e.value(t, `ControlSet002\Services\Tcpip\Parameters`, "Hostname") != "golden" {
		t.Fatal("fixture hive does not read back")
	}
}

func TestEditSetsEveryControlSet(t *testing.T) {
	e := newEnv(t, []string{"ControlSet001", "ControlSet002", "ControlSet003"}, 63, false)
	name := "Runner-Pool-Alpha-Number-0042-extra"
	if err := e.edit(name); err != nil {
		t.Fatal(err)
	}
	host := strings.ToLower(name)
	for _, s := range []string{"ControlSet001", "ControlSet002", "ControlSet003"} {
		if got := e.value(t, s+`\Control\ComputerName\ComputerName`, "ComputerName"); got != strings.ToUpper(host[len(host)-15:]) {
			t.Errorf("%s ComputerName = %q", s, got)
		}
		for _, v := range []string{"Hostname", "NV Hostname"} {
			if got := e.value(t, s+`\Services\Tcpip\Parameters`, v); got != host {
				t.Errorf("%s %s = %q", s, v, got)
			}
		}
	}
	if e.md.syncs == 0 {
		t.Error("the device was never flushed")
	}
}

func TestEditWritesOnlyInsideTheHiveExtents(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	if err := e.edit("runner-1"); err != nil {
		t.Fatal(err)
	}
	inside := func(a, b int64) bool {
		for _, r := range e.d.hiveOffsets() {
			if a >= r[0] && b <= r[1] {
				return true
			}
		}
		return false
	}
	if len(e.md.writes) == 0 {
		t.Fatal("nothing written")
	}
	for _, w := range e.md.writes {
		if !inside(w[0], w[1]) {
			t.Errorf("write [%d,%d) is outside the hive extents %v", w[0], w[1], e.d.hiveOffsets())
		}
	}
	// the filler between the two fragments, the neighbour hive and the tail
	// must be byte for byte unchanged
	runs := e.d.hiveOffsets()
	for _, r := range [][2]int64{
		{runs[0][1], runs[1][0]},
		{e.d.volStart + softwareLCN*cluster, e.d.volStart + (softwareLCN+softwareClusters)*cluster},
		{runs[1][1], int64(len(e.d.img))},
		{0, e.d.volStart},
	} {
		if r[1] > r[0] && !bytes.Equal(e.md.b[r[0]:r[1]], e.d.img[r[0]:r[1]]) {
			t.Errorf("bytes [%d,%d) changed", r[0], r[1])
		}
	}
	if e.hive(t).Dirty() {
		t.Error("hive left dirty")
	}
}

func TestNetBIOSAndCollisions(t *testing.T) {
	cases := []struct{ in, want string }{
		{"short", "SHORT"},
		{"abcdefghijklmno", "ABCDEFGHIJKLMNO"},
		{"runner-pool-alpha-0001", "POOL-ALPHA-0001"},
		{"xx-" + strings.Repeat("b", 14), strings.Repeat("B", 14)}, // the cut leaves a leading hyphen
	}
	for _, c := range cases {
		got, err := NetBIOS(c.in)
		if err != nil || got != c.want {
			t.Errorf("NetBIOS(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
		if len(got) > MaxNetBIOS {
			t.Errorf("NetBIOS(%q) = %q is longer than 15", c.in, got)
		}
	}
	// two names sharing their first 15 characters differ in the last 15
	a, _ := NetBIOS("runner-pool-alpha-aaaa-0001")
	b, _ := NetBIOS("runner-pool-alpha-aaaa-0002")
	if a == b {
		t.Errorf("distinct names collide: %q", a)
	}
	// names of at most 15 characters are kept whole
	for _, n := range []string{"a", "runner-1", "123456789012345", "abc-def-ghi-jk1"} {
		if _, err := NetBIOS(n); err != nil && n != "123456789012345" {
			t.Errorf("NetBIOS(%q): %v", n, err)
		}
	}
	if got, _ := NetBIOS("runner-1"); got != "RUNNER-1" {
		t.Errorf("got %q", got)
	}
	// a leading hyphen produced by the cut is stripped
	if got, err := NetBIOS("aaaaaaaaaaa-bbbbbbbbbbbbbbb"); err != nil || strings.HasPrefix(got, "-") {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := NetBIOS("1234567890123456789"); err == nil {
		t.Error("an all-digit NetBIOS name was accepted")
	}
}

func TestHostnameValidation(t *testing.T) {
	for _, bad := range []string{"", "-x", "x-", "a.b", "a b", "a_b", "é", strings.Repeat("a", 64)} {
		if _, err := Hostname(bad); err == nil {
			t.Errorf("Hostname(%q) accepted", bad)
		}
	}
	if got, err := Hostname("Runner-A1"); err != nil || got != "runner-a1" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := Hostname(strings.Repeat("a", 63)); err != nil {
		t.Error(err)
	}
}

func TestEditRefusesBadNameBeforeTouchingTheDisk(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	if err := e.edit("bad.name"); err == nil {
		t.Fatal("accepted")
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestDirtyVolumeRefused(t *testing.T) {
	e := newEnv(t, bothSets, 63, true)
	err := e.edit("runner-1")
	if !errors.Is(err, ErrDirtyVolume) {
		t.Fatalf("got %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote to a dirty volume")
	}
}

func TestDirtyHiveRefused(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	off := e.d.hiveOffsets()[0][0]
	e.md.b[off+4] = 9 // sequence 1 != sequence 2
	binary.LittleEndian.PutUint32(e.md.b[off+508:], hiveChecksum(e.md.b[off:off+512]))
	err := e.edit("runner-1")
	if !errors.Is(err, ErrDirtyHive) {
		t.Fatalf("got %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestNoRoomNamesTheGoldenImage(t *testing.T) {
	e := newEnv(t, bothSets, 10, false) // room for the golden 10 characters only
	err := e.edit("a-much-longer-runner-name")
	if !errors.Is(err, ErrNoRoom) || !errors.Is(err, regf.ErrNoRoom) {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(err.Error(), "golden image") {
		t.Errorf("message does not name the golden image: %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote although a value did not fit")
	}
}

func TestDryRunFailureLeavesTheDiskUntouched(t *testing.T) {
	// the dry run fails on a value that does not fit: nothing may be written
	e := newEnv(t, bothSets, 12, false)
	if err := e.edit("a-name-longer-than-twelve"); err == nil {
		t.Fatal("accepted")
	}
	if !bytes.Equal(e.md.b, e.d.img) {
		t.Fatal("disk changed")
	}
}

func TestMissingKeyRefused(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	tree := systemTree(bothSets, 63)
	tree.kids[1].kids = tree.kids[1].kids[:1] // ControlSet001 without Services
	v := buildNTFS(buildHive(tree), false)
	d := buildDisk(v, nil, false)
	e = &env{d: d, md: &memDisk{b: append([]byte(nil), d.img...)}}
	err := e.edit("runner-1")
	if !errors.Is(err, regf.ErrKeyNotFound) {
		t.Fatalf("got %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestNoControlSetRefused(t *testing.T) {
	e := newEnv(t, nil, 63, false)
	if err := e.edit("runner-1"); err == nil || !strings.Contains(err.Error(), "ControlSet") {
		t.Fatalf("got %v", err)
	}
}

func TestPartitionSelection(t *testing.T) {
	hive := buildHive(systemTree(bothSets, 63))
	junk := bytes.Repeat([]byte{0x55}, 64*512)
	for _, first := range []bool{false, true} {
		v := buildNTFS(hive, false)
		d := buildDisk(v, junk, first)
		md := &memDisk{b: append([]byte(nil), d.img...)}
		if err := (Editor{}).Edit(context.Background(), md, int64(len(md.b)), "runner-1"); err != nil {
			t.Fatalf("junkFirst=%v: %v", first, err)
		}
	}
	// two Windows partitions are ambiguous
	v := buildNTFS(hive, false)
	d := buildDisk(v, v.img, false)
	md := &memDisk{b: append([]byte(nil), d.img...)}
	if err := (Editor{}).Edit(context.Background(), md, int64(len(md.b)), "runner-1"); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("got %v", err)
	}
	if len(md.writes) != 0 {
		t.Fatal("wrote")
	}
	// no Windows at all
	v = buildNTFS(hive, false)
	d = buildDisk(v, nil, false)
	md = &memDisk{b: append([]byte(nil), d.img...)}
	for i := range v.img[:512] { // wreck the NTFS boot sector
		md.b[d.volStart+int64(i)] = 0
	}
	if err := (Editor{}).Edit(context.Background(), md, int64(len(md.b)), "runner-1"); !errors.Is(err, ErrNoWindows) {
		t.Fatalf("got %v", err)
	}
	// not a GPT disk
	if err := (Editor{}).Edit(context.Background(), &memDisk{b: make([]byte, 1<<20)}, 1<<20, "runner-1"); err == nil {
		t.Fatal("accepted a blank disk")
	}
}

func TestContextCancelled(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (Editor{}).Edit(ctx, e.md, int64(len(e.md.b)), "runner-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestHiveTooBigRefused(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	err := Editor{MaxHive: 4096}.Edit(context.Background(), e.md, int64(len(e.md.b)), "runner-1")
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("got %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestWriteAndSyncFailuresSurface(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	e.md.failAt = 1
	if err := e.edit("runner-1"); !errors.Is(err, errInjected) {
		t.Fatalf("write failure: %v", err)
	}
	e = newEnv(t, bothSets, 63, false)
	e.md.syncErr = errors.New("flush failed")
	if err := e.edit("runner-1"); err == nil || !strings.Contains(err.Error(), "flush failed") {
		t.Fatalf("sync failure: %v", err)
	}
}

func TestVerifyCatchesAMismatch(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	loc, err := locateHive(e.md, int64(len(e.md.b)))
	if err != nil {
		t.Fatal(err)
	}
	err = verify(context.Background(), loc, []target{{`ControlSet001\Services\Tcpip\Parameters`, "Hostname", "not-written"}})
	if !errors.Is(err, ErrVerify) {
		t.Fatalf("got %v", err)
	}
	err = verify(context.Background(), loc, []target{{`ControlSet001\Nope`, "Hostname", "x"}})
	if !errors.Is(err, ErrVerify) {
		t.Fatalf("got %v", err)
	}
	err = verify(context.Background(), loc, []target{{`ControlSet001\Services\Tcpip\Parameters`, "Nope", "x"}})
	if !errors.Is(err, ErrVerify) {
		t.Fatalf("got %v", err)
	}
}

func TestExtentFileEdges(t *testing.T) {
	dev := &memDisk{b: make([]byte, 4096)}
	for i := range dev.b {
		dev.b[i] = byte(i)
	}
	// 100 bytes at device 1000, then 50 at 3000
	ext := []ntfs.Extent{{FileOffset: 0, DiskOffset: 1000, Length: 100}, {FileOffset: 100, DiskOffset: 3000, Length: 50}}
	f, err := newExtentFile(dev, 0, 4096, 4096, ext)
	if err != nil {
		t.Fatal(err)
	}
	if f.Size() != 150 {
		t.Fatalf("size %d", f.Size())
	}
	got := make([]byte, 20)
	if n, err := f.ReadAt(got, 90); err != nil || n != 20 || got[0] != byte(1090&0xFF) || got[10] != byte(3000&0xFF) {
		t.Fatalf("read across fragments: %d %v % x", n, err, got)
	}
	if n, err := f.ReadAt(got, 140); n != 10 || err != io.EOF {
		t.Fatalf("read at the end: %d %v", n, err)
	}
	if _, err := f.ReadAt(got, -1); err == nil {
		t.Error("negative offset accepted")
	}
	// refused writes leave every byte alone
	before := append([]byte(nil), dev.b...)
	for _, c := range []struct {
		n   int
		off int64
	}{{10, 145}, {1, 150}, {1, -1}, {200, 0}} {
		if _, err := f.WriteAt(make([]byte, c.n), c.off); err == nil {
			t.Errorf("write %d at %d accepted", c.n, c.off)
		}
	}
	if !bytes.Equal(before, dev.b) || len(dev.writes) != 0 {
		t.Fatal("a refused write changed the device")
	}
	if n, err := f.WriteAt(bytes.Repeat([]byte{0xAB}, 20), 90); err != nil || n != 20 {
		t.Fatal(n, err)
	}
	if dev.b[1095] != 0xAB || dev.b[3005] != 0xAB || dev.b[3010] == 0xAB || dev.b[1089] == 0xAB {
		t.Fatal("write landed in the wrong place")
	}
	if err := f.Sync(); err != nil || dev.syncs != 1 {
		t.Fatal("sync not forwarded")
	}
}

func TestExtentFileRefusesBadMaps(t *testing.T) {
	dev := &memDisk{b: make([]byte, 4096)}
	good := ntfs.Extent{FileOffset: 0, DiskOffset: 100, Length: 100}
	bad := map[string][]ntfs.Extent{
		"none":     nil,
		"gap":      {good, {FileOffset: 150, DiskOffset: 300, Length: 10}},
		"start":    {{FileOffset: 5, DiskOffset: 100, Length: 10}},
		"outside":  {{FileOffset: 0, DiskOffset: 4000, Length: 500}},
		"negative": {{FileOffset: 0, DiskOffset: -1, Length: 10}},
		"empty":    {{FileOffset: 0, DiskOffset: 100, Length: 0}},
	}
	for name, ext := range bad {
		if _, err := newExtentFile(dev, 0, 4096, 4096, ext); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := newExtentFile(dev, 0, 8192, 4096, []ntfs.Extent{good}); err == nil {
		t.Error("a volume past the device accepted")
	}
	if _, err := newExtentFile(dev, 3000, 2000, 4096, []ntfs.Extent{good}); err == nil {
		t.Error("a volume past the device accepted")
	}
}

func TestMemFileEdges(t *testing.T) {
	m := make(memFile, 8)
	if _, err := m.WriteAt([]byte{1, 2}, 7); err == nil {
		t.Error("write past the end")
	}
	if _, err := m.WriteAt([]byte{1}, -1); err == nil {
		t.Error("negative write")
	}
	if _, err := m.ReadAt(make([]byte, 1), 9); err == nil {
		t.Error("read past the end")
	}
	if n, err := m.ReadAt(make([]byte, 4), 6); n != 2 || err != io.EOF {
		t.Errorf("short read: %d %v", n, err)
	}
	if n, err := m.WriteAt([]byte{9}, 3); n != 1 || err != nil || m[3] != 9 {
		t.Error("write")
	}
}

func FuzzNetBIOS(f *testing.F) {
	for _, s := range []string{"", "a", "runner-pool-alpha-0001", "-x", "1234567890123456", strings.Repeat("z", 64), "Kunner-1", "rİnner", "\xffabc"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		h, err := Hostname(s)
		if err != nil {
			return
		}
		n, err := NetBIOS(h)
		if err != nil {
			return
		}
		if len(n) == 0 || len(n) > MaxNetBIOS || strings.HasPrefix(n, "-") || n != strings.ToUpper(n) {
			t.Fatalf("NetBIOS(%q) = %q", h, n)
		}
	})
}

// inside reports whether [from,to) lies in one of the extents.
func inside(ext [][2]int64, from, to int64) bool {
	for _, e := range ext {
		if from >= e[0] && to <= e[1] {
			return true
		}
	}
	return false
}

// checkEdit runs the editor on the mutated image b and asserts the contract:
// no write outside the hive file's extents (of the pristine image, a flip
// inside the hive does not move them), the bytes outside them are exactly as
// they were, and a success leaves the new names readable.
func checkEdit(t *testing.T, base *env, b []byte) {
	t.Helper()
	ext := base.d.hiveOffsets()
	before := append([]byte(nil), b...)
	md := &memDisk{b: b}
	err := Editor{MaxHive: 1 << 20}.Edit(context.Background(), md, int64(len(b)), "runner-1")
	for _, w := range md.writes {
		if !inside(ext, w[0], w[1]) {
			t.Fatalf("write [%d,%d) outside the hive extents %v (err=%v)", w[0], w[1], ext, err)
		}
	}
	for i := range b {
		if !inside(ext, int64(i), int64(i)+1) && b[i] != before[i] {
			t.Fatalf("byte %d outside the hive changed (err=%v)", i, err)
		}
	}
	if md.reads > 200000 {
		t.Fatalf("%d device reads", md.reads)
	}
	if err != nil {
		return
	}
	// A flip may rename a key so that it no longer matches ControlSet00N: the
	// editor then (rightly) leaves it alone. Every set that is still there and
	// matches must hold the new names.
	h := (&env{d: base.d, md: md}).hive(t)
	root, err := h.Root()
	if err != nil {
		t.Fatal(err)
	}
	kids, err := root.Subkeys()
	if err != nil {
		t.Fatal(err)
	}
	done := 0
	for _, k := range kids {
		if !controlSet.MatchString(k.Name()) {
			continue
		}
		done++
		for _, tg := range []target{
			{k.Name() + `\Services\Tcpip\Parameters`, "Hostname", "runner-1"},
			{k.Name() + `\Control\ComputerName\ComputerName`, "ComputerName", "RUNNER-1"},
		} {
			if err := verify(context.Background(), mustLocate(t, md), []target{tg}); err != nil {
				t.Fatalf("after a successful edit: %v", err)
			}
		}
	}
	if done == 0 {
		t.Fatal("a successful edit with no control set")
	}
}

func mustLocate(t *testing.T, md *memDisk) *extentFile {
	t.Helper()
	loc, err := locateHive(md, int64(len(md.b)))
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// FuzzEdit flips one byte anywhere in the image.
func FuzzEdit(f *testing.F) {
	base := newEnv(f, bothSets, 63, false)
	f.Add(uint32(0), byte(0))
	f.Add(uint32(512*129), byte(0xFF))
	f.Add(uint32(512*2), byte(0x55))
	f.Fuzz(func(t *testing.T, pos uint32, val byte) {
		b := append([]byte(nil), base.d.img...)
		b[int(pos)%len(b)] ^= val
		checkEdit(t, base, b)
	})
}

// FuzzEditHive flips up to two bytes INSIDE the hive file: cells, the subkey
// lists (lf, lh, ri, li) and the value records, where the regf walk lives.
func FuzzEditHive(f *testing.F) {
	base := newEnv(f, bothSets, 63, false)
	hive := base.d.hiveBytes()
	for _, sig := range []string{"nk", "vk", "lf", "lh", "ri", "li", "sk"} {
		for from := 0; ; {
			i := bytes.Index(hive[from:], []byte(sig))
			if i < 0 {
				break
			}
			f.Add(uint32(from+i), byte(0xFF), uint32(from+i+2), byte(0x01))
			from += i + 1
			if from > 4096*3 {
				break
			}
		}
	}
	f.Add(uint32(0), byte(0), uint32(0), byte(0))
	f.Fuzz(func(t *testing.T, p1 uint32, v1 byte, p2 uint32, v2 byte) {
		b := append([]byte(nil), base.d.img...)
		ext := base.d.hiveOffsets()
		var at []int64
		for _, e := range ext {
			at = append(at, e[1]-e[0])
		}
		flip := func(p uint32, v byte) {
			n := int64(p) % int64(len(hive))
			for k, e := range ext {
				if n < at[k] {
					b[e[0]+n] ^= v
					return
				}
				n -= at[k]
			}
		}
		flip(p1, v1)
		flip(p2, v2)
		checkEdit(t, base, b)
	})
}
