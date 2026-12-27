package winedit

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"strings"
	"testing"

	filesystem "github.com/go-filesystems/interface"
	ntfs "github.com/go-filesystems/ntfs"
	"github.com/go-mswin/regf"
)

// These tests hold each refusal of the editor to ITS OWN cause: a guard whose
// removal only changes which later error the caller sees is not held by a test
// that merely expects some error.

func (e *env) hiveStart() int64 { return e.d.hiveOffsets()[0][0] }

// patchHive writes b at a byte offset of the hive FILE, on the device.
func (e *env) patchHive(t testing.TB, fileOff int, b []byte) {
	t.Helper()
	left := int64(fileOff)
	for _, r := range e.d.hiveOffsets() {
		if n := r[1] - r[0]; left < n {
			copy(e.md.b[r[0]+left:], b)
			return
		} else {
			left -= n
		}
	}
	t.Fatalf("offset %d is outside the hive", fileOff)
}

func (e *env) fixSum() {
	h := e.md.b[e.hiveStart() : e.hiveStart()+512]
	binary.LittleEndian.PutUint32(h[508:], hiveChecksum(h))
}

func (e *env) hiveU32(off int) uint32 {
	d := &disk{img: e.md.b, volStart: e.d.volStart, vol: e.d.vol}
	return binary.LittleEndian.Uint32(d.hiveBytes()[off:])
}

func (e *env) mustFailWith(t *testing.T, name, want string) error {
	t.Helper()
	err := e.edit(name)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want a message with %q", err, want)
	}
	return err
}

func TestEachNameRefusalKeepsItsCause(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	e.mustFailWith(t, "", "empty")
	e.mustFailWith(t, "12345", "digits only")
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
	for _, bad := range []string{"-x", "x-", "a.b", "1234", ""} {
		if _, err := NetBIOS(bad); err == nil {
			t.Errorf("NetBIOS(%q) accepted", bad)
		}
	}
	if got, err := NetBIOS("0123456789-abcdef"); err != nil || got != "23456789-ABCDEF" {
		t.Fatal(got, err)
	}
	for bad, want := range map[string]string{"a.b": "letters, digits and hyphens", "-x": "hyphen", "": "empty"} {
		if _, err := NetBIOS(bad); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("NetBIOS(%q): %v, want %q", bad, err, want)
		}
	}
}

func TestCancelledContextReadsNothing(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (Editor{}).Edit(ctx, e.md, int64(len(e.md.b)), "runner-1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if e.md.reads != 0 {
		t.Fatalf("%d reads before the context was looked at", e.md.reads)
	}
}

func TestCancelAfterTheDryRunWritesNothing(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	ctx, cancel := context.WithCancel(context.Background())
	e.md.onRead = func(m *memDisk, off int64, n int) {
		if off == e.hiveStart() {
			cancel()
		}
	}
	err := (Editor{}).Edit(ctx, e.md, int64(len(e.md.b)), "runner-1")
	if !errors.Is(err, context.Canceled) || len(e.md.writes) != 0 {
		t.Fatalf("%v, %d writes", err, len(e.md.writes))
	}
}

func TestHiveReadFailureIsReported(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	e.md.readFail = [2]int64{e.hiveStart(), e.hiveStart() + 1}
	err := e.mustFailWith(t, "runner-1", "reading the SYSTEM hive")
	if !errors.Is(err, errInjected) || len(e.md.writes) != 0 {
		t.Fatal(err)
	}
}

func TestBadHiveMagicRefusedBeforeAnyWrite(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	e.patchHive(t, 0, []byte("xxxx"))
	e.mustFailWith(t, "runner-1", "opening the SYSTEM hive")
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestOnDiskHiveOpenFailureRefused(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	seen := 0
	e.md.onRead = func(m *memDisk, off int64, n int) {
		if off == e.hiveStart() {
			if seen++; seen == 2 { // the dry run's copy, then the real Open
				copy(m.b[off:], "xxxx")
			}
		}
	}
	err := e.edit("runner-1")
	if err == nil || !strings.Contains(err.Error(), "opening the SYSTEM hive") || len(e.md.writes) != 0 {
		t.Fatalf("%v, %d writes (reads at the start: %d)", err, len(e.md.writes), seen)
	}
}

func TestDirtyHiveMessageNamesTheLogs(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	e.md.b[e.hiveStart()+4] = 9
	e.fixSum()
	err := e.mustFailWith(t, "runner-1", ".LOG1")
	if !errors.Is(err, ErrDirtyHive) {
		t.Fatal(err)
	}
}

func TestPlanRefusesAHiveItCannotWalk(t *testing.T) {
	root := int(binary.LittleEndian.Uint32(func() []byte {
		e := newEnv(t, bothSets, 63, false)
		d := &disk{img: e.md.b, volStart: e.d.volStart, vol: e.d.vol}
		return d.hiveBytes()[0x24:]
	}()))
	// regf.Open already walks to the root key, so a bad root never reaches
	// plan: the guard on Root() is a second line behind Open.
	e := newEnv(t, bothSets, 63, false)
	e.patchHive(t, 0x1000+root+4, []byte("xx")) // the root nk signature
	e.mustFailWith(t, "runner-1", "opening the SYSTEM hive")

	e = newEnv(t, bothSets, 63, false)
	var bogus [4]byte
	binary.LittleEndian.PutUint32(bogus[:], 0x7FFFFF00)
	e.patchHive(t, 0x1000+root+4+0x1C, bogus[:]) // the subkey list of the root
	e.mustFailWith(t, "runner-1", "corrupt hive")
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestPlanRootFailure(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	d := &disk{img: e.md.b, volStart: e.d.volStart, vol: e.d.vol}
	b := d.hiveBytes()
	h, err := regf.Open(memFile(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	root := int(binary.LittleEndian.Uint32(b[0x24:]))
	copy(b[0x1000+root+4:], "xx") // after Open: the root key is no key node any more
	if _, err := plan(context.Background(), h, "runner-1", "RUNNER-1"); err == nil || !strings.Contains(err.Error(), "hive root") {
		t.Fatalf("got %v", err)
	}
}

func TestSyncFailuresKeepTheirStage(t *testing.T) {
	n := totalSyncs(t)
	e := newEnv(t, bothSets, 63, false)
	e.md.syncErr, e.md.syncFailAt = errors.New("boom"), n-1 // the hive's own flush
	e.mustFailWith(t, "runner-1", "flushing the hive")
	e = newEnv(t, bothSets, 63, false)
	e.md.syncErr, e.md.syncFailAt = errors.New("boom"), n // the disk's
	e.mustFailWith(t, "runner-1", "flushing the disk")
}

// totalSyncs counts the flushes of a clean edit: regf flushes after each
// value, then the editor flushes the hive and the disk.
func totalSyncs(t testing.TB) int {
	e := newEnv(t, bothSets, 63, false)
	if err := e.edit("runner-1"); err != nil {
		t.Fatal(err)
	}
	return e.md.syncs
}

// afterSync runs f on the device once the writes are flushed, i.e. before the
// verification reads.
func afterSync(t testing.TB, e *env, f func()) {
	all := totalSyncs(t)
	done := false
	e.md.onRead = func(m *memDisk, off int64, n int) {
		if !done && m.syncs >= all {
			done = true
			f()
		}
	}
}

func TestVerifyStagesKeepTheirCause(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	afterSync(t, e, func() { copy(e.md.b[e.hiveStart():], "xxxx") })
	err := e.mustFailWith(t, "runner-1", "re-opening")
	if !errors.Is(err, ErrVerify) {
		t.Fatal(err)
	}

	e = newEnv(t, bothSets, 63, false)
	afterSync(t, e, func() { e.md.b[e.hiveStart()+4] = 9; e.fixSum() })
	err = e.mustFailWith(t, "runner-1", "dirty after the write")
	if !errors.Is(err, ErrVerify) {
		t.Fatal(err)
	}
}

func TestVerifyCausesAreWrapped(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	loc, err := locateHive(e.md, int64(len(e.md.b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(context.Background(), loc, []target{{`ControlSet001\Nope`, "Hostname", "x"}}); !errors.Is(err, regf.ErrKeyNotFound) {
		t.Errorf("key: %v", err)
	}
	if err := verify(context.Background(), loc, []target{{`ControlSet001\Services\Tcpip\Parameters`, "Nope", "x"}}); !errors.Is(err, regf.ErrValueNotFound) {
		t.Errorf("value: %v", err)
	}
	err = verify(context.Background(), loc, []target{{`Select`, "Current", "x"}}) // a DWORD, not a string
	if !errors.Is(err, ErrVerify) || !strings.Contains(err.Error(), "not a string") {
		t.Errorf("type: %v", err)
	}
}

// ---- partitions ------------------------------------------------------------

func TestPartitionTableFailureNamed(t *testing.T) {
	err := (Editor{}).Edit(context.Background(), &memDisk{b: make([]byte, 1<<20)}, 1<<20, "runner-1")
	if err == nil || !strings.Contains(err.Error(), "partition table") {
		t.Fatal(err)
	}
}

func TestNoBasicDataPartitionMessage(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	// retype the Windows entry (the third) as the ESP and re-seal the table
	ents := e.md.b[1024 : 1024+128*128]
	copy(ents[2*128:], espGUID[:])
	h := e.md.b[512 : 512+92]
	binary.LittleEndian.PutUint32(h[88:], crc32.ChecksumIEEE(ents))
	binary.LittleEndian.PutUint32(h[16:], 0)
	binary.LittleEndian.PutUint32(h[16:], crc32.ChecksumIEEE(h))
	err := e.edit("runner-1")
	if !errors.Is(err, ErrNoWindows) || !strings.Contains(err.Error(), "no Basic Data partition") {
		t.Fatal(err)
	}
	// and a Basic Data partition that is not Windows names why it was skipped
	e = newEnv(t, bothSets, 63, false)
	for i := 0; i < 512; i++ {
		e.md.b[e.d.volStart+int64(i)] = 0
	}
	err = e.edit("runner-1")
	if !errors.Is(err, ErrNoWindows) || !strings.Contains(err.Error(), "not a Windows volume") {
		t.Fatal(err)
	}
}

// fsWrap lets a test fail one step of the NTFS driver.
type fsWrap struct {
	filesystem.Filesystem
	m        ntfs.ExtentMapper
	statErr  error
	dirtyErr error
	extErr   error
	initSize *int64 // the initialized size reported instead of the real one
	ext      []ntfs.Extent
}

func (w *fsWrap) Stat(p string) (filesystem.Stat, error) {
	if w.statErr != nil {
		return nil, w.statErr
	}
	return w.Filesystem.Stat(p)
}
func (w *fsWrap) Extents(p string) ([]ntfs.Extent, error) {
	if w.extErr != nil {
		return nil, w.extErr
	}
	return w.m.Extents(p)
}
func (w *fsWrap) InitializedExtents(p string) ([]ntfs.Extent, int64, error) {
	if w.extErr != nil {
		return nil, 0, w.extErr
	}
	ext, n, err := w.m.(ntfs.InitializedExtentMapper).InitializedExtents(p)
	if w.initSize != nil {
		n = *w.initSize
	}
	if w.ext != nil {
		ext = w.ext
	}
	return ext, n, err
}
func (w *fsWrap) SetMaxDataSize(n int64)       { w.Filesystem.(ntfs.DataLimiter).SetMaxDataSize(n) }
func (w *fsWrap) VolumeFlags() (uint16, error) { return w.m.VolumeFlags() }
func (w *fsWrap) Dirty() (bool, error) {
	if w.dirtyErr != nil {
		return false, w.dirtyErr
	}
	return w.m.Dirty()
}

// plainFS hides the extent mapper of the driver.
type plainFS struct{ filesystem.Filesystem }

func (p plainFS) SetMaxDataSize(n int64) { p.Filesystem.(ntfs.DataLimiter).SetMaxDataSize(n) }

// noLimitFS hides both the extent mapper and the read limit of the driver.
type noLimitFS struct{ filesystem.Filesystem }

func TestDriverWithoutReadLimitRefused(t *testing.T) {
	withDriver(t, func(f filesystem.Filesystem) filesystem.Filesystem { return noLimitFS{f} })
	e := newEnv(t, bothSets, 63, false)
	e.mustFailWith(t, "runner-1", "cannot bound its reads")
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func withDriver(t *testing.T, wrap func(filesystem.Filesystem) filesystem.Filesystem) {
	t.Helper()
	orig := openVolume
	t.Cleanup(func() { openVolume = orig })
	openVolume = func(r io.ReaderAt, n int64) (filesystem.Filesystem, error) {
		fs, err := orig(r, n)
		if err != nil {
			return nil, err
		}
		return wrap(fs), nil
	}
}

func TestDriverStepsKeepTheirCause(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name string
		wrap func(filesystem.Filesystem) filesystem.Filesystem
		want string
		is   error
	}{
		{"stat", func(f filesystem.Filesystem) filesystem.Filesystem {
			return &fsWrap{Filesystem: f, m: f.(ntfs.ExtentMapper), statErr: boom}
		}, "not a Windows volume", ErrNoWindows},
		{"no mapper", func(f filesystem.Filesystem) filesystem.Filesystem { return plainFS{f} }, "cannot map extents", nil},
		{"flags", func(f filesystem.Filesystem) filesystem.Filesystem {
			return &fsWrap{Filesystem: f, m: f.(ntfs.ExtentMapper), dirtyErr: boom}
		}, "volume flags", boom},
		{"extents", func(f filesystem.Filesystem) filesystem.Filesystem {
			return &fsWrap{Filesystem: f, m: f.(ntfs.ExtentMapper), extErr: boom}
		}, "mapping", boom},
		{"extent outside the volume", func(f filesystem.Filesystem) filesystem.Filesystem {
			return &fsWrap{Filesystem: f, m: f.(ntfs.ExtentMapper), ext: []ntfs.Extent{{DiskOffset: 1 << 50, Length: 4096}}}
		}, "extent 0 leaves the volume", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withDriver(t, c.wrap)
			e := newEnv(t, bothSets, 63, false)
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("a driver failure must be refused with an error, got a panic: %v", r)
				}
			}()
			err := e.mustFailWith(t, "runner-1", c.want)
			if c.is != nil && !errors.Is(err, c.is) {
				t.Fatalf("%v is not %v", err, c.is)
			}
			if len(e.md.writes) != 0 {
				t.Fatal("wrote")
			}
		})
	}
}

// ---- extent file -----------------------------------------------------------

func TestExtentFileOverflowAndReadEdges(t *testing.T) {
	dev := &memDisk{b: make([]byte, 16)}
	ext := []ntfs.Extent{
		{FileOffset: 0, DiskOffset: 0, Length: math.MaxInt64 - 5},
		{FileOffset: math.MaxInt64 - 5, DiskOffset: 0, Length: 10},
	}
	if _, err := newExtentFile(dev, 0, math.MaxInt64, math.MaxInt64, ext); err == nil || !strings.Contains(err.Error(), "overflows") {
		t.Fatalf("overflow: %v", err)
	}

	f, err := newExtentFile(dev, 0, 16, 16, []ntfs.Extent{{FileOffset: 0, DiskOffset: 0, Length: 8}})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.ReadAt(nil, 8); n != 0 || err != nil {
		t.Errorf("empty read at the end: %d %v", n, err)
	}
	if n, err := f.ReadAt(nil, 13); n != 0 || err != nil {
		t.Errorf("empty read past the end: %d %v", n, err)
	}
	if n, err := f.ReadAt(make([]byte, 1), 13); n != 0 || err != io.EOF {
		t.Errorf("read past the end: %d %v", n, err)
	}
	dev.readFail = [2]int64{0, 4}
	if _, err := f.ReadAt(make([]byte, 4), 0); !errors.Is(err, errInjected) {
		t.Errorf("device read failure: %v", err)
	}
}
