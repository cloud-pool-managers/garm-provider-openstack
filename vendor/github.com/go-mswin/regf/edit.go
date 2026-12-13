package regf

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"unicode/utf16"

	"github.com/go-volumes/safeio"
)

func encodeSZ(s string) ([]byte, error) {
	if strings.ContainsRune(s, 0) {
		return nil, fmt.Errorf("regf: string contains a NUL")
	}
	u := append(utf16.Encode([]rune(s)), 0)
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return b, nil
}

func writeFull(w io.WriterAt, p []byte, off int64) error {
	n, err := w.WriteAt(p, off)
	if err != nil {
		return err
	}
	if n != len(p) {
		return fmt.Errorf("regf: short write (%d of %d bytes)", n, len(p))
	}
	return nil
}

// SetString replaces the data of an existing REG_SZ or REG_EXPAND_SZ value
// with s (UTF-16LE plus the terminating NUL), in place and only in place:
//
//   - the new data goes into the value's existing data cell, or into the vk
//     itself when the old data was stored inline and the new data is at most
//     4 bytes;
//   - if it does not fit, the result is [ErrNoRoom] and nothing was written:
//     no cell is allocated and the file is never grown (nor are big-data
//     values rewritten).
//
// The hive must be clean: if its sequence numbers differ it is refused with
// [ErrDirty], because Windows would replay the pending .LOG1/.LOG2 over the
// edit. The base block is rewritten around the edit: the primary sequence is
// incremented (with a fresh checksum) before the data is touched, and the
// secondary sequence is set equal to it (checksum again) afterwards, so a
// crash in between leaves a hive that reads as dirty, not as a torn clean one.
//
// A hive whose base block flags say a kernel transaction holds it (bit 0x1)
// is refused with [ErrLocked].
//
// An interrupted edit leaves the hive DIRTY: the primary sequence number was
// already incremented. If .LOG1/.LOG2 files of an older state sit beside the
// hive, Windows may then replay them over it, so delete or regenerate them
// when an edit did not finish (a hive without logs, as in a clone's golden
// image, has nothing to replay). A later SetString refuses the dirty hive
// with [ErrDirty] until its sequence numbers are made equal again.
func (h *Hive) SetString(w io.WriterAt, keyPath, valueName, s string) error {
	data, err := encodeSZ(s)
	if err != nil {
		return err
	}
	hdr, err := safeio.ReadAtFull(h.r, 0, baseBlockSize, h.size)
	if err != nil {
		return fmt.Errorf("regf: reading base block: %w", err)
	}
	if string(hdr[:4]) != "regf" {
		return corrupt("bad signature %q", hdr[:4])
	}
	seq1, seq2 := le32(hdr[4:]), le32(hdr[8:])
	if seq1 != seq2 {
		return ErrDirty
	}
	if want, got := checksum(hdr), le32(hdr[checksumOff:]); want != got {
		return corrupt("base block checksum %#x, computed %#x", got, want)
	}
	if le32(hdr[flagsOff:])&flagKTMLocked != 0 {
		return ErrLocked
	}
	if le32(hdr[24:]) != h.minor || le32(hdr[36:]) != h.rootOff || le32(hdr[40:]) != h.binsSize {
		return corrupt("base block changed since Open")
	}
	k, err := h.Key(keyPath)
	if err != nil {
		return err
	}
	v, err := k.findVK(valueName)
	if err != nil {
		return err
	}
	if v.Type != TypeSZ && v.Type != TypeExpandSZ {
		return ErrNotString
	}
	n := len(data)
	if v.bigData {
		return fmt.Errorf("%w: value uses big data", ErrNoRoom)
	}
	if n > bigDataSeg && h.minor >= 4 {
		return fmt.Errorf("%w: %d bytes would need big data", ErrNoRoom, n)
	}

	type patch struct {
		off int64
		b   []byte
	}
	var patches []patch
	size := make([]byte, 4)
	switch {
	case (v.inline || v.size == 0) && n <= maxInline:
		// the data lives in the vk's data offset field
		inl := make([]byte, 4)
		copy(inl, data)
		binary.LittleEndian.PutUint32(size, uint32(n)|inlineBit)
		patches = append(patches, patch{v.dataOff + 4, size}, patch{v.dataOff + 8, inl})
	case v.hasCell && n <= v.cellCap:
		pad := n
		if int(v.size) > pad {
			pad = int(v.size) // clear what the old data left behind
		}
		buf := make([]byte, pad)
		copy(buf, data)
		binary.LittleEndian.PutUint32(size, uint32(n))
		patches = append(patches, patch{v.cellOff, buf}, patch{v.dataOff + 4, size})
	default:
		return fmt.Errorf("%w: need %d bytes", ErrNoRoom, n)
	}
	// nk: largest value data size, raised if needed
	mv, err := safeio.ReadAtFull(h.r, k.dataOff+64, 4, h.size)
	if err != nil {
		return fmt.Errorf("regf: reading key node: %w", err)
	}
	if uint32(n) > le32(mv) {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(n))
		patches = append(patches, patch{k.dataOff + 64, b})
	}

	// phase 1: primary sequence + 1, so a crash from here on reads as dirty
	begin := append([]byte(nil), hdr[:512]...)
	binary.LittleEndian.PutUint32(begin[4:], seq1+1)
	binary.LittleEndian.PutUint32(begin[checksumOff:], checksum(begin))
	if err := writeFull(w, begin, 0); err != nil {
		return err
	}
	if err := syncIf(w); err != nil {
		return err
	}
	// phase 2: the data
	for _, p := range patches {
		if err := writeFull(w, p.b, p.off); err != nil {
			return err
		}
	}
	if err := syncIf(w); err != nil {
		return err
	}
	// phase 3: secondary sequence = primary, checksum
	end := append([]byte(nil), begin...)
	binary.LittleEndian.PutUint32(end[8:], seq1+1)
	binary.LittleEndian.PutUint32(end[checksumOff:], checksum(end))
	if err := writeFull(w, end, 0); err != nil {
		return err
	}
	return syncIf(w)
}

// syncIf flushes w to stable storage when it can (an *os.File can), so the
// phases reach the disk in order: a power loss then leaves a hive that reads
// as dirty, never a torn one that reads as clean.
func syncIf(w io.WriterAt) error {
	if s, ok := w.(interface{ Sync() error }); ok {
		if err := s.Sync(); err != nil {
			return fmt.Errorf("regf: sync: %w", err)
		}
	}
	return nil
}
