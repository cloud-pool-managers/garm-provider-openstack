package winedit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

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
)

var controlSet = regexp.MustCompile(`(?i)^ControlSet[0-9]{3}$`)

// Editor sets the computer name inside the SYSTEM hive of a Windows disk.
// The zero value is ready to use.
type Editor struct {
	// MaxHive bounds the hive size; 0 means DefaultMaxHive.
	MaxHive int64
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
	hive, err := locateHive(dev, size)
	if err != nil {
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
	targets, err := plan(h, host, netbios)
	if err != nil {
		return err
	}
	if err := apply(h, scratch, targets); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// the real write, only through the extents of the hive file
	onDisk, err := regf.Open(hive, hive.Size())
	if err != nil {
		return fmt.Errorf("opening the SYSTEM hive: %w", err)
	}
	if err := apply(onDisk, hive, targets); err != nil {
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
	return verify(hive, targets)
}

// plan lists every value to set: for each ControlSet00N the ComputerName and
// the two Tcpip host names.
func plan(h *regf.Hive, host, netbios string) ([]target, error) {
	root, err := h.Root()
	if err != nil {
		return nil, fmt.Errorf("reading the hive root: %w", err)
	}
	kids, err := root.Subkeys()
	if err != nil {
		return nil, fmt.Errorf("listing the control sets: %w", err)
	}
	var out []target
	for _, k := range kids {
		n := k.Name()
		if !controlSet.MatchString(n) {
			continue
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
func apply(h *regf.Hive, w io.WriterAt, targets []target) error {
	for _, t := range targets {
		err := h.SetString(w, t.key, t.value, t.want)
		switch {
		case err == nil:
		case errors.Is(err, regf.ErrNoRoom):
			return fmt.Errorf("%w: %s\\%s cannot hold %q in place; the golden image needs a value of at least %d characters there (set it to a placeholder as long as the longest runner name, then run sysprep): %v",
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
func verify(hive *extentFile, targets []target) error {
	h, err := regf.Open(hive, hive.Size())
	if err != nil {
		return fmt.Errorf("%w: re-opening: %v", ErrVerify, err)
	}
	if h.Dirty() {
		return fmt.Errorf("%w: the hive is dirty after the write", ErrVerify)
	}
	for _, t := range targets {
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
		f, err := hiveOf(dev, size, p)
		switch {
		case err == nil && found != nil:
			return nil, ErrAmbiguous
		case err == nil:
			found = f
		case errors.Is(err, errAbsent):
			skipped = append(skipped, fmt.Sprintf("partition %d: %v", p.Index, err))
		default:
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

func hiveOf(dev readWriterAt, size int64, p gpt.Partition) (*extentFile, error) {
	// read-only: the NTFS driver never sees the writer
	fs, err := openVolume(io.NewSectionReader(dev, p.StartOffset, p.Length), p.Length)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errAbsent, err)
	}
	defer fs.Close()
	if _, err := fs.Stat(HivePath); err != nil {
		return nil, fmt.Errorf("%w: %v", errAbsent, err)
	}
	m, ok := fs.(ntfs.ExtentMapper)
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
	ext, err := m.Extents(HivePath)
	if err != nil {
		return nil, fmt.Errorf("mapping %s: %w; the hive must be non-resident, uncompressed, unencrypted and not sparse", HivePath, err)
	}
	return newExtentFile(dev, p.StartOffset, p.Length, size, ext)
}
