package winedit

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	filesystem "github.com/go-filesystems/interface"
	ntfs "github.com/go-filesystems/ntfs"
	"github.com/go-mswin/regf"
)

// hiveWithHeader wraps the cells of b into a hive file whose root is rootOff.
func hiveWithHeader(b *hbuilder, rootOff uint32) []byte {
	b.closeBin()
	hdr := make([]byte, 4096)
	copy(hdr, "regf")
	binary.LittleEndian.PutUint32(hdr[4:], 7)
	binary.LittleEndian.PutUint32(hdr[8:], 7)
	binary.LittleEndian.PutUint32(hdr[20:], 1)
	binary.LittleEndian.PutUint32(hdr[24:], 5)
	binary.LittleEndian.PutUint32(hdr[32:], 1)
	binary.LittleEndian.PutUint32(hdr[36:], rootOff)
	binary.LittleEndian.PutUint32(hdr[40:], uint32(len(b.data)))
	binary.LittleEndian.PutUint32(hdr[44:], 1)
	copy(hdr[48:], u16("SYSTEM"))
	binary.LittleEndian.PutUint32(hdr[508:], hiveChecksum(hdr))
	return append(hdr, b.data...)
}

// repeatedRootHive is a SYSTEM hive whose root subkey list names the one
// ControlSet001 key n times (the reproduction of the security review).
func repeatedRootHive(t testing.TB, n int) []byte {
	t.Helper()
	b := &hbuilder{}
	rootOff := b.node(systemTree([]string{"ControlSet001"}, 32), 0xFFFFFFFF, true)
	root := b.data[rootOff+4:]
	list := binary.LittleEndian.Uint32(root[28:])
	cs := binary.LittleEndian.Uint32(b.data[list+4+4:]) // CONTROLSET001 sorts before SELECT
	p := []byte("lh")
	p = binary.LittleEndian.AppendUint16(p, uint16(n))
	for i := 0; i < n; i++ {
		p = binary.LittleEndian.AppendUint32(p, cs)
		p = binary.LittleEndian.AppendUint32(p, lhHash("ControlSet001"))
	}
	nl := b.alloc(p)
	b.alloc(make([]byte, n*160))
	root = b.data[rootOff+4:]
	binary.LittleEndian.PutUint32(root[20:], uint32(n))
	binary.LittleEndian.PutUint32(root[28:], nl)
	return hiveWithHeader(b, rootOff)
}

func envOfHive(hive []byte) *env {
	d := buildDisk(buildNTFS(hive, false), nil, false)
	return &env{d: d, md: &memDisk{b: append([]byte(nil), d.img...)}}
}

func envOfTree(tree *hnode) *env { return envOfHive(buildHive(tree)) }

func (e *env) refused(t *testing.T, want error) {
	t.Helper()
	err := e.edit("runner-1")
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if len(e.md.writes) != 0 {
		t.Fatalf("wrote %d times before refusing", len(e.md.writes))
	}
}

func TestRepeatedControlSetRefusedWithBoundedReads(t *testing.T) {
	// the review's hive: 4000 entries naming one key. The root has more
	// subkeys than a Windows SYSTEM hive, refused before any pass.
	// The bound is exact: refusing costs the reads of loading the hive once
	// (the review measured 192 million at this size).
	for _, c := range []struct {
		n    int
		want error
	}{{4000, ErrTooManyKeys}, {100, ErrDuplicateControlSet}} {
		hive := repeatedRootHive(t, c.n)
		ctrl := envOfHive(hive)
		loc, err := locateHive(ctrl.md, int64(len(ctrl.md.b)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loc.ReadAt(make([]byte, loc.Size()), 0); err != nil {
			t.Fatal(err)
		}
		e := envOfHive(hive)
		e.refused(t, c.want)
		if e.md.reads != ctrl.md.reads {
			t.Fatalf("n=%d: %d device reads to refuse, one load of the hive takes %d", c.n, e.md.reads, ctrl.md.reads)
		}
	}
}

func TestTooManyControlSetsRefused(t *testing.T) {
	var sets []string
	for i := 1; i <= MaxControlSets+1; i++ {
		sets = append(sets, fmt.Sprintf("ControlSet%03d", i))
	}
	envOfTree(systemTree(sets, 63)).refused(t, ErrTooManyKeys)
	// exactly the cap is accepted
	e := envOfTree(systemTree(sets[:MaxControlSets], 63))
	if err := e.edit("runner-1"); err != nil {
		t.Fatalf("%d control sets: %v", MaxControlSets, err)
	}
}

func TestTooManyRootKeysRefused(t *testing.T) {
	tree := systemTree(bothSets, 63)
	for i := 0; i < MaxRootKeys; i++ {
		tree.kids = append(tree.kids, &hnode{name: fmt.Sprintf("K%04d", i)})
	}
	envOfTree(tree).refused(t, ErrTooManyKeys)
}

func TestPassesStopOnCancelledContext(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	h := e.hive(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := plan(ctx, h, "runner-1", "RUNNER-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("plan: %v", err)
	}
	targets, err := plan(context.Background(), h, "runner-1", "RUNNER-1")
	if err != nil || len(targets) != 6 {
		t.Fatalf("plan = %v, %v", targets, err)
	}
	if err := apply(ctx, h, &memDisk{b: make([]byte, 1)}, targets); !errors.Is(err, context.Canceled) {
		t.Fatalf("apply: %v", err)
	}
	loc, err := locateHive(e.md, int64(len(e.md.b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(ctx, loc, targets); !errors.Is(err, context.Canceled) {
		t.Fatalf("verify: %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

func TestPlanCountsEachControlSetOnce(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	targets, err := plan(context.Background(), e.hive(t), "runner-1", "RUNNER-1")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, tg := range targets {
		seen[tg.key+"|"+tg.value]++
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("%s planned %d times", k, n)
		}
	}
	if len(seen) != 6 {
		t.Errorf("%d distinct targets, want 6", len(seen))
	}
}

// ---- NTFS read bound ---------------------------------------------------------

func TestOversizedIndexAllocationRefused(t *testing.T) {
	const pad = 48 << 20 // more than MaxNTFSRead
	b := &hbuilder{}
	rootOff := b.node(systemTree([]string{"ControlSet001"}, 32), 0xFFFFFFFF, true)
	b.alloc(make([]byte, pad))
	v := buildNTFS(hiveWithHeader(b, rootOff), false)
	r := v.hiveRuns[0]
	var x attrs
	x.resident(attrStdInfo, "", make([]byte, 48))
	x.resident(attrFileNameT, "", fileNameBody(recRoot, ".", true))
	x.resident(attrIndexRootT, "$I30", indexRoot([]child{{recWindows, "Windows", true}}))
	x.nonResident(0xA0, uint64(r.length*cluster), runlist(r), uint64(r.length-1))
	copy(v.img[mftCluster*cluster+recRoot*recSize:], fileRecord(true, x.done()))
	d := buildDisk(v, nil, false)
	md := &memDisk{b: d.img}

	old := debug.SetMemoryLimit(512 << 20)
	defer debug.SetMemoryLimit(old)
	runtime.GC()
	var a, z runtime.MemStats
	runtime.ReadMemStats(&a)
	err := Editor{}.Edit(context.Background(), md, int64(len(md.b)), "runner-1")
	runtime.ReadMemStats(&z)
	if err == nil {
		t.Fatal("accepted a directory index that maps more than the read bound")
	}
	if !strings.Contains(err.Error(), "ceiling") {
		t.Fatalf("refused for another reason: %v", err)
	}
	// a limit of the editor, not a wrong disk
	if !errors.Is(err, ErrReadLimit) || errors.Is(err, ErrNoWindows) || !strings.Contains(err.Error(), "not a wrong disk") {
		t.Fatalf("the read limit is not reported as such: %v", err)
	}
	if len(md.writes) != 0 {
		t.Fatal("wrote")
	}
	if got := z.TotalAlloc - a.TotalAlloc; got > MaxNTFSRead/2 {
		t.Fatalf("refusing allocated %d MiB, want far less than the %d MiB bound", got>>20, MaxNTFSRead>>20)
	}
}

// limitSpy records the read bound the editor sets and passes everything else
// (including the extent mapper) through.
type limitSpy struct {
	filesystem.Filesystem
	set *int64
}

func (s *limitSpy) SetMaxDataSize(n int64) {
	*s.set = n
	s.Filesystem.(ntfs.DataLimiter).SetMaxDataSize(n)
}
func (s *limitSpy) Extents(p string) ([]ntfs.Extent, error) {
	return s.Filesystem.(ntfs.ExtentMapper).Extents(p)
}
func (s *limitSpy) InitializedExtents(p string) ([]ntfs.Extent, int64, error) {
	return s.Filesystem.(ntfs.InitializedExtentMapper).InitializedExtents(p)
}
func (s *limitSpy) VolumeFlags() (uint16, error) {
	return s.Filesystem.(ntfs.ExtentMapper).VolumeFlags()
}
func (s *limitSpy) Dirty() (bool, error) { return s.Filesystem.(ntfs.ExtentMapper).Dirty() }

func TestEditorReadBoundIsConfigurable(t *testing.T) {
	var got int64
	withDriver(t, func(f filesystem.Filesystem) filesystem.Filesystem { return &limitSpy{Filesystem: f, set: &got} })
	e := newEnv(t, bothSets, 63, false)
	if err := (Editor{MaxNTFSRead: 3 << 20}).Edit(context.Background(), e.md, int64(len(e.md.b)), "runner-1"); err != nil {
		t.Fatal(err)
	}
	if got != 3<<20 {
		t.Fatalf("SetMaxDataSize(%d), want %d", got, 3<<20)
	}
}

// slowDisk makes every read take a while, like a device that stalls.
type slowDisk struct {
	*memDisk
	d time.Duration
}

func (s slowDisk) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(s.d)
	return s.memDisk.ReadAt(p, off)
}

func TestDeadlineStopsTheWalkWithNothingWritten(t *testing.T) {
	e := newEnv(t, bothSets, 63, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := Editor{}.Edit(ctx, slowDisk{e.md, 20 * time.Millisecond}, int64(len(e.md.b)), "runner-1")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatalf("wrote %d times after the deadline", len(e.md.writes))
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the walk did not stop at the deadline")
	}
	// the same device without a deadline succeeds: the refusal was the deadline
	e = newEnv(t, bothSets, 63, false)
	if err := (Editor{}).Edit(context.Background(), slowDisk{e.md, time.Millisecond}, int64(len(e.md.b)), "runner-1"); err != nil {
		t.Fatal(err)
	}
}

// A deadline reached after the first write must not cut the write phase: the
// reads of the write and verify phases are not guarded.
func TestDeadlineDuringTheWritePhaseNeverLeavesAHalfWrite(t *testing.T) {
	full := newEnv(t, bothSets, 63, false)
	if err := full.edit("runner-1"); err != nil {
		t.Fatal(err)
	}
	all := len(full.md.writes)
	if all == 0 {
		t.Fatal("no writes in a successful edit")
	}
	for n := 0; n < 5000; n++ {
		e := newEnv(t, bothSets, 63, false)
		c := &flipCtx{Context: context.Background(), n: n, md: e.md}
		err := Editor{}.Edit(c, e.md, int64(len(e.md.b)), "runner-1")
		if got := len(e.md.writes); got != 0 && got != all {
			t.Fatalf("n=%d: %d of %d writes then %v: a half write", n, got, all, err)
		}
		if len(e.md.writes) != 0 && c.calls > n && c.writesAt == 0 {
			t.Fatalf("n=%d: a cancellation seen before the first write did not stop the edit", n)
		}
		// a deadline that expires once the write is complete must not discard it
		if len(e.md.writes) == all && err != nil {
			t.Fatalf("n=%d: a complete write was discarded: %v", n, err)
		}
		if n == 0 && (!errors.Is(err, context.Canceled) || c.calls != 1 || e.md.reads != 0) {
			t.Fatalf("a cancelled context must stop the edit at once: err=%v, %d checks, %d reads", err, c.calls, e.md.reads)
		}
		if err == nil {
			break
		}
	}
}

// tooLargeFS is a driver that finds its volume over the read bound.
type tooLargeFS struct{ filesystem.Filesystem }

func (tooLargeFS) SetMaxDataSize(int64)                 {}
func (tooLargeFS) Stat(string) (filesystem.Stat, error) { return nil, ntfs.ErrTooLarge }

// A partition over the read bound was not read and may hold the real hive, so
// the disk is refused even when another partition yields a hive.
func TestReadLimitPartitionRefusesEvenWhenAnotherYieldsTheHive(t *testing.T) {
	hive := buildHive(systemTree(bothSets, 63))
	for _, first := range []bool{true, false} {
		v := buildNTFS(hive, false)
		d := buildDisk(v, v.img, first)
		md := &memDisk{b: append([]byte(nil), d.img...)}
		limitedCall, calls := 2, 0
		if first {
			limitedCall = 1
		}
		orig := openVolume
		t.Cleanup(func() { openVolume = orig })
		openVolume = func(r io.ReaderAt, n int64) (filesystem.Filesystem, error) {
			f, err := orig(r, n)
			calls++
			if err == nil && calls == limitedCall {
				return tooLargeFS{f}, nil
			}
			return f, err
		}
		err := (Editor{}).Edit(context.Background(), md, int64(len(md.b)), "runner-1")
		if !errors.Is(err, ErrReadLimit) || len(md.writes) != 0 {
			t.Fatalf("junkFirst=%v: err = %v, writes = %d; want ErrReadLimit and no write", first, err, len(md.writes))
		}
		openVolume = orig
	}
	// every Windows candidate over the limit: refused with the typed error
	v := buildNTFS(hive, false)
	d := buildDisk(v, nil, false)
	md := &memDisk{b: d.img}
	withDriver(t, func(f filesystem.Filesystem) filesystem.Filesystem { return tooLargeFS{f} })
	err := Editor{}.Edit(context.Background(), md, int64(len(md.b)), "runner-1")
	if !errors.Is(err, ErrReadLimit) || errors.Is(err, ErrNoWindows) || len(md.writes) != 0 {
		t.Fatalf("err = %v, writes = %d", err, len(md.writes))
	}
}

func TestEditorSetsTheDriverReadBound(t *testing.T) {
	var got int64
	withDriver(t, func(f filesystem.Filesystem) filesystem.Filesystem { return &limitSpy{Filesystem: f, set: &got} })
	e := newEnv(t, bothSets, 63, false)
	if err := e.edit("runner-1"); err != nil {
		t.Fatal(err)
	}
	if got != MaxNTFSRead {
		t.Fatalf("SetMaxDataSize(%d), want %d", got, MaxNTFSRead)
	}
}

// ---- generalized images ------------------------------------------------------

func setupTree(vals ...hval) *hnode {
	tree := systemTree(bothSets, 63)
	tree.kids = append(tree.kids, &hnode{name: "Setup", vals: vals})
	return tree
}

func TestGeneralizedImageRefused(t *testing.T) {
	for _, name := range setupFlags {
		t.Run(name, func(t *testing.T) {
			e := envOfTree(setupTree(hval{name: name, typ: 4, data: dword(1)}))
			e.refused(t, ErrGeneralized)
			if err := e.edit("runner-1"); !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "then run sysprep") {
				t.Fatalf("message %q", err)
			}
		})
	}
}

func TestSetupFlagsAtZeroOrAbsentAccepted(t *testing.T) {
	trees := map[string]*hnode{
		"zero":     setupTree(hval{name: "SystemSetupInProgress", typ: 4, data: dword(0)}, hval{name: "SetupType", typ: 4, data: dword(0)}),
		"no value": setupTree(hval{name: "Other", typ: 4, data: dword(7)}),
		"no key":   systemTree(bothSets, 63),
	}
	for n, tree := range trees {
		t.Run(n, func(t *testing.T) {
			if err := envOfTree(tree).edit("runner-1"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSetupFlagNotADwordRefused(t *testing.T) {
	for _, v := range []hval{
		{name: "OOBEInProgress", typ: 1, data: sz("1")},
		{name: "OOBEInProgress", typ: 4, data: []byte{1, 0}},
	} {
		e := envOfTree(setupTree(v))
		e.refused(t, ErrMalformedHive)
		if errors.Is(e.edit("runner-1"), ErrGeneralized) {
			t.Fatal("a malformed value is reported as a generalized image")
		}
	}
}

func TestNoRoomMessageDoesNotAskForSysprep(t *testing.T) {
	e := newEnv(t, bothSets, 10, false)
	err := e.edit("a-much-longer-runner-name")
	if !errors.Is(err, ErrNoRoom) || strings.Contains(err.Error(), "then run sysprep") || !strings.Contains(err.Error(), "do not generalize") {
		t.Fatalf("err = %v", err)
	}
}

// ---- names -------------------------------------------------------------------

func TestHostnameRefusesNonASCIILookalikes(t *testing.T) {
	for _, s := range []string{"Kunner-1", "runner-K", "rİnner", "rußner", "\xffabc"} {
		if h, err := Hostname(s); err == nil {
			t.Errorf("Hostname(%q) = %q, want a refusal", s, h)
		}
	}
}

// ---- read errors are named, never swallowed ----------------------------------

func TestPlanNamesAListingFailure(t *testing.T) {
	hive := buildHive(systemTree(bothSets, 63))
	root := int(binary.LittleEndian.Uint32(hive[0x24:]))
	binary.LittleEndian.PutUint32(hive[0x1000+root+4+0x1C:], 0x7FFFFF00)
	h, err := regf.Open(memFile(hive), int64(len(hive)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan(context.Background(), h, "runner-1", "RUNNER-1"); err == nil || !strings.Contains(err.Error(), "listing the control sets") {
		t.Fatalf("err = %v", err)
	}
}

func TestSetupValueReadFailureRefused(t *testing.T) {
	hive := buildHive(setupTree(hval{name: "SystemSetupInProgress", typ: 4, data: dword(0)}))
	i := bytes.Index(hive, []byte("SystemSetupInProgress"))
	if i < 0 {
		t.Fatal("value name not in the hive")
	}
	copy(hive[i-0x14:], "xx") // the vk signature
	e := envOfHive(hive)
	err := e.edit("runner-1")
	if err == nil || errors.Is(err, ErrGeneralized) || !strings.Contains(err.Error(), "reading SYSTEM\\Setup\\SystemSetupInProgress") {
		t.Fatalf("err = %v", err)
	}
	if len(e.md.writes) != 0 {
		t.Fatal("wrote")
	}
}

// flipCtx reports cancellation after n calls to Err and notes the device read
// count at that moment.
type flipCtx struct {
	context.Context
	n, calls int
	md       *memDisk
	readsAt  int
	writesAt int
}

func (c *flipCtx) Err() error {
	c.calls++
	if c.calls > c.n {
		if c.calls == c.n+1 {
			c.readsAt = c.md.reads
			c.writesAt = len(c.md.writes)
		}
		return context.Canceled
	}
	return nil
}

func TestCancellationStopsAllIO(t *testing.T) {
	cancelled := 0
	for n := 0; n < 40; n++ {
		e := newEnv(t, bothSets, 63, false)
		c := &flipCtx{Context: context.Background(), n: n, md: e.md}
		err := Editor{}.Edit(c, e.md, int64(len(e.md.b)), "runner-1")
		if err == nil {
			break
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("n=%d: %v", n, err)
		}
		cancelled++
		if e.md.reads != c.readsAt {
			t.Fatalf("n=%d: %d device reads after the cancellation was seen", n, e.md.reads-c.readsAt)
		}
	}
	if cancelled < 10 {
		t.Fatalf("only %d cancellation points", cancelled)
	}
}
