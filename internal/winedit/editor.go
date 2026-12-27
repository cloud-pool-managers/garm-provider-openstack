package winedit

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/cloudbase/garm-provider-openstack/client"
	ntfs "github.com/go-filesystems/ntfs"
	"github.com/go-mswin/regf"
	"github.com/go-volumes/gpt"
)

// HivePath is the SYSTEM hive inside the Windows volume.
const HivePath = "/Windows/System32/config/SYSTEM"

// DefaultMaxHive bounds the size of the hive the editor loads in memory for
// its dry run. A SYSTEM hive of a fresh Windows is about 12 MB.
const DefaultMaxHive = 256 << 20

// BasicDataGUID is the GPT partition type "Microsoft basic data",
// EBD0A0A2-B9E5-4433-87C0-68B6B72699C7, in on-disk byte order: the first
// three groups little-endian, the last two as written.
var BasicDataGUID = [16]byte{
	0xA2, 0xA0, 0xD0, 0xEB, 0xE5, 0xB9, 0x33, 0x44,
	0x87, 0xC0, 0x68, 0xB6, 0xB7, 0x26, 0x99, 0xC7,
}

var (
	// ErrNoWindows means no Basic Data partition holds the SYSTEM hive.
	ErrNoWindows = errors.New("no NTFS Basic Data partition holds " + HivePath)
	// ErrAmbiguous means two partitions hold a SYSTEM hive.
	ErrAmbiguous = errors.New("more than one partition holds " + HivePath)
	// ErrDirtyVolume means the NTFS dirty flag is set: Windows did not shut
	// down cleanly, so its $LogFile may hold changes not yet applied.
	ErrDirtyVolume = errors.New("the NTFS volume is marked dirty")
	// ErrDirtyHive means the hive has pending transaction logs.
	ErrDirtyHive = errors.New("the SYSTEM hive has pending transaction logs")
	// ErrNoRoom means a name does not fit in the space the hive already has
	// for its value. It wraps regf.ErrNoRoom.
	ErrNoRoom = regf.ErrNoRoom
	// ErrVerify means the hive read back after the write differs from what
	// was written.
	ErrVerify = errors.New("the hive read back differs from what was written")
	// ErrTooManyKeys means the hive root, or its set of ControlSet00N keys, is
	// wider than any Windows installation: a crafted hive, refused before any
	// write.
	ErrTooManyKeys = errors.New("the SYSTEM hive has more keys than a Windows installation")
	// ErrDuplicateControlSet means the root lists the same ControlSet00N name
	// twice.
	ErrDuplicateControlSet = errors.New("the SYSTEM hive names a ControlSet twice")
	// ErrGeneralized means SYSTEM\Setup says Windows Setup has not finished
	// (a sysprep-generalized image, whose specialize pass sets the computer
	// name again at first boot): the name written here would not survive.
	ErrGeneralized = errors.New("the Windows image is generalized or still in Setup")
	// ErrMalformedHive means the hive holds a value of a type Windows never
	// writes there: a damaged or crafted hive, not a generalized image.
	ErrMalformedHive = errors.New("the SYSTEM hive is malformed")
	// ErrReadLimit means a directory of the NTFS volume is larger than the
	// editor agrees to read (Editor.MaxNTFSRead). It is a limit of the editor,
	// not a sign of a wrong disk: raise the limit if the volume is genuine.
	ErrReadLimit = errors.New("an NTFS read is over the editor's limit")
)

const (
	// MaxControlSets bounds the ControlSet00N keys a hive may hold. Windows
	// keeps two (ControlSet001, ControlSet002) beside CurrentControlSet, which
	// is a link and does not match.
	MaxControlSets = 8
	// MaxRootKeys bounds the subkeys of the hive root. A SYSTEM hive has about
	// a dozen.
	MaxRootKeys = 256
	// MaxNTFSRead bounds what the NTFS driver materialises for one read. The
	// editor only resolves four directories on the way to the hive and maps
	// its extents; the hive itself is never read through the driver. A System32
	// directory index is about a megabyte.
	MaxNTFSRead = 8 << 20
	// VerifyTimeout bounds the re-read of the written hive, which runs under
	// its own context once the write has begun (the edit deadline no longer
	// applies, so a good volume is never discarded for a late deadline). The
	// bound is checked between targets; it does not interrupt a single read.
	VerifyTimeout = time.Minute
)

// setupFlags are the DWORD values of SYSTEM\Setup that are zero on an
// installed, specialized Windows and non-zero while Setup has work to do.
var setupFlags = []string{"SystemSetupInProgress", "OOBEInProgress", "SetupType"}

var controlSet = regexp.MustCompile(`(?i)^ControlSet[0-9]{3}$`)

// Editor sets the computer name inside the SYSTEM hive of a Windows disk.
// The zero value is ready to use.
type Editor struct {
	// MaxHive bounds the hive size; 0 means DefaultMaxHive.
	MaxHive int64
	// MaxNTFSRead bounds what the NTFS driver materialises for one directory
	// read; 0 means the MaxNTFSRead constant. A read over it gives ErrReadLimit.
	MaxNTFSRead int64
}

// readGuard refuses a read once its context is done, so that a slow or hung
// device cannot hold the walk past the deadline. Writes pass through: a write
// phase is never cut half way (the caller drops the context before it starts).
type readGuard struct {
	readWriterAt
	ctx context.Context
	// err is the context error that cut a read: the partition and NTFS
	// parsers above wrap read errors in their own text, so the editor reports
	// this one instead.
	err error
}

func (g *readGuard) ReadAt(p []byte, off int64) (int, error) {
	if g.ctx != nil {
		if err := g.ctx.Err(); err != nil {
			g.err = err
			return 0, err
		}
	}
	return g.readWriterAt.ReadAt(p, off)
}

// syncGuard is a readGuard over a device that can flush: the editor flushes
// the disk only when the device offers it.
type syncGuard struct{ *readGuard }

func (g syncGuard) Sync() error { return g.readWriterAt.(interface{ Sync() error }).Sync() }

func guardReads(ctx context.Context, dev readWriterAt) (*readGuard, readWriterAt) {
	g := &readGuard{readWriterAt: dev, ctx: ctx}
	if _, ok := dev.(interface{ Sync() error }); ok {
		return g, syncGuard{g}
	}
	return g, g
}

// target is one value to set.
type target struct {
	key, value, want string
}

// Edit implements the client's Editor: dev is the whole disk, size its
// length. The disk is changed only when the dry run on a memory copy of the
// hive succeeded for every value; the hive is then written through the extent
// map of its file, flushed, re-opened and re-read.
func (e Editor) Edit(ctx context.Context, dev client.ReadWriterAt, size int64, runnerName string) error {
	if err := e.edit(ctx, dev, size, runnerName); err != nil {
		return fmt.Errorf("offline_hostname: %w", err)
	}
	return nil
}

func (e Editor) edit(ctx context.Context, dev readWriterAt, size int64, runnerName string) error {
	host, err := Hostname(runnerName)
	if err != nil {
		return err
	}
	netbios, err := netbiosOf(host)
	if err != nil {
		return err
	}
	limit := e.MaxHive
	if limit <= 0 {
		limit = DefaultMaxHive
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	guard, dev := guardReads(ctx, dev)
	ntfsLimit := e.MaxNTFSRead
	if ntfsLimit <= 0 {
		ntfsLimit = MaxNTFSRead
	}
	hive, err := locateHiveLimit(dev, size, ntfsLimit)
	if err != nil {
		if guard.err != nil {
			return guard.err
		}
		return err
	}
	if hive.Size() > limit {
		return fmt.Errorf("the SYSTEM hive is %d bytes, more than the %d the editor loads", hive.Size(), limit)
	}

	// dry run on a memory copy
	scratch := make(memFile, hive.Size())
	if _, err := hive.ReadAt(scratch, 0); err != nil {
		return fmt.Errorf("reading the SYSTEM hive: %w", err)
	}
	h, err := regf.Open(scratch, int64(len(scratch)))
	if err != nil {
		return fmt.Errorf("opening the SYSTEM hive: %w", err)
	}
	if h.Dirty() {
		return fmt.Errorf("%w; the golden image must be shut down cleanly with no .LOG1/.LOG2 left to replay", ErrDirtyHive)
	}
	if err := notGeneralized(h); err != nil {
		return err
	}
	targets, err := plan(ctx, h, host, netbios)
	if err != nil {
		return err
	}
	if err := apply(ctx, h, dryRun{scratch, hive}, targets); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// the real write, only through the extents of the hive file: from here on
	// no read is cut by the context, so a deadline cannot leave a half write
	guard.ctx = nil
	onDisk, err := regf.Open(hive, hive.Size())
	if err != nil {
		return fmt.Errorf("opening the SYSTEM hive: %w", err)
	}
	if err := apply(context.WithoutCancel(ctx), onDisk, hive, targets); err != nil {
		return err
	}
	if err := hive.Sync(); err != nil {
		return fmt.Errorf("flushing the hive: %w", err)
	}
	if s, ok := dev.(interface{ Sync() error }); ok {
		if err := s.Sync(); err != nil {
			return fmt.Errorf("flushing the disk: %w", err)
		}
	}
	// the volume is written: its verification must not be lost to an edit
	// deadline that expires now, so it runs under its own bound, detached
	// from the caller's context.
	vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), VerifyTimeout)
	defer cancel()
	return verify(vctx, hive, targets)
}

// notGeneralized refuses an image whose SYSTEM\Setup says Windows Setup has
// work left. A missing Setup key or value is an installed Windows.
func notGeneralized(h *regf.Hive) error {
	k, err := h.Key("Setup")
	if errors.Is(err, regf.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading SYSTEM\\Setup: %w", err)
	}
	for _, name := range setupFlags {
		v, err := k.Value(name)
		if errors.Is(err, regf.ErrValueNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading SYSTEM\\Setup\\%s: %w", name, err)
		}
		if v.Type != regf.TypeDWord || len(v.Data) != 4 {
			return fmt.Errorf("%w: SYSTEM\\Setup\\%s is not a DWORD", ErrMalformedHive, name)
		}
		if n := binary.LittleEndian.Uint32(v.Data); n != 0 {
			return fmt.Errorf("%w: SYSTEM\\Setup\\%s is %d; the golden image must be an installed, specialized Windows (do not run sysprep /generalize on it, or the specialize pass at first boot sets another computer name)", ErrGeneralized, name, n)
		}
	}
	return nil
}

// plan lists every value to set: for each ControlSet00N the ComputerName and
// the two Tcpip host names.
// The number of keys is bounded and each ControlSet name is taken once, so the
// work of the passes that follow (each value re-resolves its path from the
// root) is bounded by the caps and not by the hive.
func plan(ctx context.Context, h *regf.Hive, host, netbios string) ([]target, error) {
	root, err := h.Root()
	if err != nil {
		return nil, fmt.Errorf("reading the hive root: %w", err)
	}
	kids, err := root.Subkeys()
	if err != nil {
		return nil, fmt.Errorf("listing the control sets: %w", err)
	}
	if len(kids) > MaxRootKeys {
		return nil, fmt.Errorf("%w: the root has %d subkeys, at most %d are accepted", ErrTooManyKeys, len(kids), MaxRootKeys)
	}
	var out []target
	seen := make(map[string]bool)
	for _, k := range kids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := k.Name()
		if !controlSet.MatchString(n) {
			continue
		}
		folded := strings.ToUpper(n)
		if seen[folded] {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateControlSet, n)
		}
		seen[folded] = true
		if len(seen) > MaxControlSets {
			return nil, fmt.Errorf("%w: more than %d ControlSet00N keys", ErrTooManyKeys, MaxControlSets)
		}
		out = append(out,
			target{n + `\Control\ComputerName\ComputerName`, "ComputerName", netbios},
			target{n + `\Services\Tcpip\Parameters`, "Hostname", host},
			target{n + `\Services\Tcpip\Parameters`, "NV Hostname", host},
		)
	}
	if len(out) == 0 {
		return nil, errors.New("the SYSTEM hive has no ControlSet00N key")
	}
	return out, nil
}

// apply sets every target through w, naming the golden image requirement
// when a value is missing, dirty or too small.
func apply(ctx context.Context, h *regf.Hive, w io.WriterAt, targets []target) error {
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := h.SetString(w, t.key, t.value, t.want)
		switch {
		case err == nil:
		case errors.Is(err, regf.ErrNoRoom):
			return fmt.Errorf("%w: %s\\%s cannot hold %q in place; the golden image needs a value of at least %d characters there (set it to a placeholder as long as the longest runner name, in the image that is kept as it is: do not generalize it): %v",
				ErrNoRoom, t.key, t.value, t.want, len(t.want), err)
		case errors.Is(err, regf.ErrDirty):
			return fmt.Errorf("%w: %v", ErrDirtyHive, err)
		case errors.Is(err, regf.ErrKeyNotFound), errors.Is(err, regf.ErrValueNotFound):
			return fmt.Errorf("the golden image has no %s\\%s to rewrite: %w", t.key, t.value, err)
		default:
			return fmt.Errorf("setting %s\\%s: %w", t.key, t.value, err)
		}
	}
	return nil
}

// verify re-opens the hive from the device and checks every value.
func verify(ctx context.Context, hive *extentFile, targets []target) error {
	h, err := regf.Open(hive, hive.Size())
	if err != nil {
		return fmt.Errorf("%w: re-opening: %v", ErrVerify, err)
	}
	if h.Dirty() {
		return fmt.Errorf("%w: the hive is dirty after the write", ErrVerify)
	}
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		k, err := h.Key(t.key)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrVerify, t.key, err)
		}
		v, err := k.Value(t.value)
		if err != nil {
			return fmt.Errorf("%w: %s\\%s: %w", ErrVerify, t.key, t.value, err)
		}
		got, err := v.String()
		if err != nil {
			return fmt.Errorf("%w: %s\\%s is not a string: %w", ErrVerify, t.key, t.value, err)
		}
		if got != t.want {
			return fmt.Errorf("%w: %s\\%s is %q, want %q", ErrVerify, t.key, t.value, got, t.want)
		}
	}
	return nil
}

// locateHive finds the SYSTEM hive: the Basic Data partitions of the GPT are
// each opened read-only as NTFS, and exactly one must hold the hive. A dirty
// volume is refused. The result is the hive file seen through its extents.
func locateHive(dev readWriterAt, size int64) (*extentFile, error) {
	return locateHiveLimit(dev, size, MaxNTFSRead)
}

func locateHiveLimit(dev readWriterAt, size int64, ntfsLimit int64) (*extentFile, error) {
	parts, err := gpt.List(dev, size)
	if err != nil {
		return nil, fmt.Errorf("reading the partition table: %w", err)
	}
	var found *extentFile
	var skipped []string
	for _, p := range parts {
		if p.Scheme != gpt.SchemeGPT || p.TypeGUID != BasicDataGUID {
			continue
		}
		f, err := hiveOf(dev, size, p, ntfsLimit)
		switch {
		case err == nil && found != nil:
			return nil, ErrAmbiguous
		case err == nil:
			found = f
		case errors.Is(err, errAbsent):
			skipped = append(skipped, fmt.Sprintf("partition %d: %v", p.Index, err))
		default:
			// includes ErrReadLimit: a partition the editor did not read may
			// hold the real hive, so it is refused, never skipped
			return nil, fmt.Errorf("partition %d: %w", p.Index, err)
		}
	}
	if found == nil {
		if len(skipped) == 0 {
			return nil, fmt.Errorf("%w: the disk has no Basic Data partition", ErrNoWindows)
		}
		return nil, fmt.Errorf("%w (%s)", ErrNoWindows, strings.Join(skipped, "; "))
	}
	return found, nil
}

// errAbsent marks a partition that is not a Windows volume, as opposed to one
// that is and cannot be edited.
var errAbsent = errors.New("not a Windows volume")

// openVolume opens a partition as NTFS, read-only; a variable so that a test
// can hand the editor a driver that cannot map extents or fails half way.
var openVolume = ntfs.OpenReader

func hiveOf(dev readWriterAt, size int64, p gpt.Partition, ntfsLimit int64) (*extentFile, error) {
	// read-only: the NTFS driver never sees the writer
	fs, err := openVolume(io.NewSectionReader(dev, p.StartOffset, p.Length), p.Length)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errAbsent, err)
	}
	defer fs.Close()
	// the volume is untrusted: bound what one directory read may allocate
	l, ok := fs.(ntfs.DataLimiter)
	if !ok {
		return nil, errors.New("the NTFS driver cannot bound its reads")
	}
	l.SetMaxDataSize(ntfsLimit)
	if _, err := fs.Stat(HivePath); err != nil {
		if errors.Is(err, ntfs.ErrTooLarge) {
			return nil, fmt.Errorf("%w (%d bytes): %v; this is a limit, not a wrong disk", ErrReadLimit, ntfsLimit, err)
		}
		return nil, fmt.Errorf("%w: %v", errAbsent, err)
	}
	m, ok := fs.(interface {
		ntfs.ExtentMapper
		ntfs.InitializedExtentMapper
	})
	if !ok {
		return nil, errors.New("the NTFS driver cannot map extents")
	}
	dirty, err := m.Dirty()
	if err != nil {
		return nil, fmt.Errorf("reading the NTFS volume flags: %w", err)
	}
	if dirty {
		return nil, fmt.Errorf("%w; the golden image must be shut down cleanly (not hibernated, no Fast Startup)", ErrDirtyVolume)
	}
	ext, initialized, err := m.InitializedExtents(HivePath)
	if err != nil {
		return nil, fmt.Errorf("mapping %s: %w; the hive must be non-resident, uncompressed, unencrypted and not sparse", HivePath, err)
	}
	f, err := newExtentFile(dev, p.StartOffset, p.Length, size, ext)
	if err != nil {
		return nil, err
	}
	if err := f.setInitialized(initialized); err != nil {
		return nil, fmt.Errorf("mapping %s: %w", HivePath, err)
	}
	return f, nil
}
