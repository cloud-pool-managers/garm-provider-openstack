package regf

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/go-volumes/safeio"
)

// Key is a registry key (an nk cell).
type Key struct {
	h       *Hive
	off     uint32
	dataOff int64 // file offset of the nk cell data
	name    string
	nsub    uint32
	subList uint32
	nval    uint32
	valList uint32
	cost    int // bytes of the cell the node was read from
}

// sameName compares two names the way the Windows registry does in principle:
// UTF-16 code unit by code unit, after mapping each unit to upper case on its
// own (a surrogate maps to itself, so non-BMP letters are never folded). It is
// not Unicode case folding: the Kelvin sign (U+212A) does not match "k", which
// strings.EqualFold would accept. The mapping is Go's simple upper-casing, not
// Windows' own $UpCase table, so exotic letters (Georgian, Cherokee, dotless i)
// may differ from Windows; ASCII and Latin-1 names behave the same.
func sameName(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if upcase(ua[i]) != upcase(ub[i]) {
			return false
		}
	}
	return len(ua) == len(ub)
}

func upcase(u uint16) uint16 { return uint16(unicode.ToUpper(rune(u))) }

// Name returns the key's own name.
func (k *Key) Name() string { return k.name }

func decodeName(b []byte, ascii bool) string {
	if ascii {
		r := make([]rune, len(b))
		for i, c := range b {
			r[i] = rune(c)
		}
		return string(r)
	}
	return string(utf16.Decode(utf16Units(b)))
}

func utf16Units(b []byte) []uint16 {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = le16(b[2*i:])
	}
	return u
}

func (h *Hive) nk(off uint32) (*Key, error) {
	d, fo, err := h.cell(off)
	if err != nil {
		return nil, err
	}
	if len(d) < 76 || string(d[:2]) != "nk" {
		return nil, corrupt("cell %#x is not a key node", off)
	}
	nl := int(le16(d[72:]))
	if 76+nl > len(d) {
		return nil, corrupt("key node %#x name length %d overruns its cell", off, nl)
	}
	return &Key{
		h: h, off: off, dataOff: fo,
		name:    decodeName(d[76:76+nl], le16(d[2:])&0x20 != 0),
		nsub:    le32(d[20:]),
		subList: le32(d[28:]),
		nval:    le32(d[36:]),
		valList: le32(d[40:]),
		cost:    len(d),
	}, nil
}

// Root returns the root key.
func (h *Hive) Root() (*Key, error) { return h.nk(h.rootOff) }

// Key resolves a `\`-separated path below the root, case-insensitively. An
// empty path (or "\") is the root.
func (h *Hive) Key(path string) (*Key, error) {
	k, err := h.Root()
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(path, `\`) {
		if part == "" {
			continue
		}
		subs, err := k.Subkeys()
		if err != nil {
			return nil, err
		}
		var next *Key
		for _, s := range subs {
			if sameName(s.name, part) {
				next = s
				break
			}
		}
		if next == nil {
			return nil, fmt.Errorf("%w: %q", ErrKeyNotFound, path)
		}
		k = next
	}
	return k, nil
}

// Subkeys lists the direct subkeys of k.
func (k *Key) Subkeys() ([]*Key, error) {
	if k.nsub == 0 {
		return nil, nil
	}
	h := k.h
	// each subkey needs a nk of >= 80 bytes, so no hive holds more
	if uint64(k.nsub) > uint64(h.binsSize)/80 {
		return nil, corrupt("key %q claims %d subkeys", k.name, k.nsub)
	}
	offs, err := h.subkeyOffsets(k.subList, k.nsub)
	if err != nil {
		return nil, err
	}
	// Distinct nodes occupy distinct cells, so their names total at most the
	// bins; a list that repeats one node with a long name exceeds that.
	var spent uint64
	out := make([]*Key, 0, len(offs))
	for _, o := range offs {
		c, err := h.nk(o)
		if err != nil {
			return nil, err
		}
		spent += uint64(c.cost)
		if spent > uint64(h.binsSize) {
			return nil, corrupt("key %q subkeys repeat nodes beyond the hive size", k.name)
		}
		out = append(out, c)
	}
	return out, nil
}

// subkeyOffsets expands a li/lf/lh/ri list into at most max node offsets.
func (h *Hive) subkeyOffsets(listOff, max uint32) ([]uint32, error) {
	budget := safeio.NewLoopGuard(int(max))
	var spent uint64
	var out []uint32
	var visit func(off uint32, top bool) error
	visit = func(off uint32, top bool) error {
		d, _, err := h.cell(off)
		if err != nil {
			return err
		}
		// distinct lists are distinct cells: repeats of one big list are refused
		spent += uint64(len(d))
		if spent > uint64(h.binsSize) {
			return corrupt("subkey lists repeat cells beyond the hive size")
		}
		// cell() returns at least 4 bytes (a cell is >= 8 including its size)
		n := int(le16(d[2:]))
		var stride int
		switch string(d[:2]) {
		case "li":
			stride = 4
		case "lf", "lh":
			stride = 8
		case "ri":
			if !top {
				return corrupt("ri list %#x nested in another ri", off)
			}
			if 4+4*n > len(d) {
				return corrupt("ri list %#x overruns its cell", off)
			}
			for i := 0; i < n; i++ {
				if err := visit(le32(d[4+4*i:]), false); err != nil {
					return err
				}
			}
			return nil
		default:
			return corrupt("cell %#x is not a subkey list", off)
		}
		if 4+stride*n > len(d) {
			return corrupt("subkey list %#x overruns its cell", off)
		}
		for i := 0; i < n; i++ {
			if err := budget.Next(); err != nil {
				return corrupt("subkey lists hold more than the %d keys declared", max)
			}
			out = append(out, le32(d[4+stride*i:]))
		}
		return nil
	}
	if err := visit(listOff, true); err != nil {
		return nil, err
	}
	return out, nil
}

// Value types.
const (
	TypeNone            = 0
	TypeSZ              = 1
	TypeExpandSZ        = 2
	TypeBinary          = 3
	TypeDWord           = 4
	TypeDWordBE         = 5
	TypeLink            = 6
	TypeMultiSZ         = 7
	TypeQWord           = 11
	inlineBit    uint32 = 1 << 31
)

// Value is one registry value with its raw data.
type Value struct {
	Name string
	Type uint32
	Data []byte
}

// String decodes REG_SZ and REG_EXPAND_SZ data (UTF-16LE, cut at the first
// NUL). Any other type yields [ErrNotString].
func (v Value) String() (string, error) {
	if v.Type != TypeSZ && v.Type != TypeExpandSZ {
		return "", ErrNotString
	}
	u := utf16Units(v.Data)
	for i, c := range u {
		if c == 0 {
			u = u[:i]
			break
		}
	}
	return string(utf16.Decode(u)), nil
}

// vk is a parsed value record, with what an in-place edit needs.
type vk struct {
	Value
	off     uint32
	dataOff int64  // file offset of the vk cell data
	rawSize uint32 // data size field, inline bit included
	dataRef uint32
	inline  bool
	size    uint32
	cellOff int64 // file offset of the data cell data (not inline)
	cellCap int   // capacity of that cell data
	bigData bool
	hasCell bool
	cost    int // bytes read for this record: its cell plus its data cell
}

func (k *Key) vks() ([]*vk, error) {
	if k.nval == 0 {
		return nil, nil
	}
	h := k.h
	d, _, err := h.cell(k.valList)
	if err != nil {
		return nil, err
	}
	if uint64(k.nval)*4 > uint64(len(d)) {
		return nil, corrupt("key %q value list overruns its cell", k.name)
	}
	// Distinct values occupy distinct cells, so the data and names they hold
	// total at most the bins; a list that repeats one big value exceeds that.
	var spent uint64
	out := make([]*vk, 0, k.nval)
	for i := 0; i < int(k.nval); i++ {
		v, err := h.readVK(le32(d[4*i:]))
		if err != nil {
			return nil, err
		}
		spent += uint64(v.cost)
		if spent > uint64(h.binsSize) {
			return nil, corrupt("key %q values repeat records beyond the hive size", k.name)
		}
		out = append(out, v)
	}
	return out, nil
}

func (h *Hive) readVK(off uint32) (*vk, error) {
	d, fo, err := h.cell(off)
	if err != nil {
		return nil, err
	}
	if len(d) < 20 || string(d[:2]) != "vk" {
		return nil, corrupt("cell %#x is not a value record", off)
	}
	nl := int(le16(d[2:]))
	if 20+nl > len(d) {
		return nil, corrupt("value %#x name length %d overruns its cell", off, nl)
	}
	v := &vk{off: off, dataOff: fo, rawSize: le32(d[4:]), dataRef: le32(d[8:]), cost: len(d)}
	v.Name = decodeName(d[20:20+nl], le16(d[16:])&1 != 0)
	v.Type = le32(d[12:])
	v.inline = v.rawSize&inlineBit != 0
	v.size = v.rawSize &^ inlineBit
	switch {
	case v.size == 0:
	case v.inline:
		if v.size > maxInline {
			return nil, corrupt("value %q inline size %d", v.Name, v.size)
		}
		v.Data = append([]byte(nil), d[8:8+v.size]...)
	case h.minor >= 4 && v.size > bigDataSeg:
		v.bigData = true
		v.Data, err = h.readBig(v.dataRef, v.size)
		if err != nil {
			return nil, err
		}
		v.cost += len(v.Data)
	default:
		c, cfo, err := h.cell(v.dataRef)
		if err != nil {
			return nil, err
		}
		if uint64(v.size) > uint64(len(c)) {
			return nil, corrupt("value %q size %d exceeds its cell (%d)", v.Name, v.size, len(c))
		}
		v.hasCell, v.cellOff, v.cellCap = true, cfo, len(c)
		v.cost += len(c)
		v.Data = c[:v.size]
	}
	return v, nil
}

// readBig reassembles a db (big data) value of the declared size.
func (h *Hive) readBig(off, size uint32) ([]byte, error) {
	if size > h.binsSize {
		return nil, corrupt("big data size %d exceeds the hive", size)
	}
	d, _, err := h.cell(off)
	if err != nil {
		return nil, err
	}
	if len(d) < 8 || string(d[:2]) != "db" {
		return nil, corrupt("cell %#x is not a db record", off)
	}
	n := int(le16(d[2:]))
	if uint64(n)*bigDataSeg < uint64(size) {
		return nil, corrupt("db %#x has %d segments for %d bytes", off, n, size)
	}
	l, _, err := h.cell(le32(d[4:]))
	if err != nil {
		return nil, err
	}
	if 4*n > len(l) {
		return nil, corrupt("db %#x segment list overruns its cell", off)
	}
	out := make([]byte, 0, size)
	for i := 0; i < n && uint32(len(out)) < size; i++ {
		s, _, err := h.cell(le32(l[4*i:]))
		if err != nil {
			return nil, err
		}
		want := int(size) - len(out)
		if want > bigDataSeg {
			want = bigDataSeg
		}
		if len(s) < want {
			return nil, corrupt("db %#x segment %d holds %d bytes, need %d", off, i, len(s), want)
		}
		out = append(out, s[:want]...)
	}
	// n*bigDataSeg >= size (checked above) and each of the n segments adds
	// min(bigDataSeg, remaining) bytes, so len(out) == size here.
	return out, nil
}

// Values lists the values of k.
func (k *Key) Values() ([]Value, error) {
	vs, err := k.vks()
	if err != nil {
		return nil, err
	}
	out := make([]Value, len(vs))
	for i, v := range vs {
		out[i] = v.Value
	}
	return out, nil
}

func (k *Key) findVK(name string) (*vk, error) {
	vs, err := k.vks()
	if err != nil {
		return nil, err
	}
	for _, v := range vs {
		if sameName(v.Name, name) {
			return v, nil
		}
	}
	return nil, fmt.Errorf("%w: %q under %q", ErrValueNotFound, name, k.name)
}

// Value returns the named value, case-insensitively; "" is the default value.
func (k *Key) Value(name string) (Value, error) {
	v, err := k.findVK(name)
	if err != nil {
		return Value{}, err
	}
	return v.Value, nil
}

// CurrentControlSet resolves Select\Current to the key name, "ControlSet001".
func (h *Hive) CurrentControlSet() (string, error) {
	k, err := h.Key("Select")
	if err != nil {
		return "", err
	}
	v, err := k.Value("Current")
	if err != nil {
		return "", err
	}
	if v.Type != TypeDWord || len(v.Data) != 4 {
		return "", corrupt("Select\\Current is not a REG_DWORD")
	}
	n := le32(v.Data)
	if n < 1 || n > 999 {
		return "", corrupt("Select\\Current = %d", n)
	}
	name := fmt.Sprintf("ControlSet%03d", n)
	if _, err := h.Key(name); err != nil {
		return "", err
	}
	return name, nil
}
