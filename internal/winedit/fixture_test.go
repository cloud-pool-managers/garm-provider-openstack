package winedit

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"sort"
	"strings"
	"unicode/utf16"
)

// This file builds, with no external tool, a genuine on-disk image: a GPT
// disk whose Windows partition is a real NTFS volume (boot sector, MFT with
// update sequence fixups, directory indexes, non-resident runlists) holding
// /Windows/System32/config/SYSTEM, a real regf hive. The hive file is
// fragmented in two runs with filler between them, so a write that ignored the
// extent map would land in the filler and be seen.

// ---- regf hive -------------------------------------------------------------

type hval struct {
	name  string
	typ   uint32
	data  []byte
	slack int // extra bytes allocated after the data
}

type hnode struct {
	name string
	vals []hval
	kids []*hnode
}

func u16(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return b
}

func sz(s string) []byte    { return u16(s + "\x00") }
func dword(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

func lhHash(name string) uint32 {
	var h uint32
	for _, c := range utf16.Encode([]rune(strings.ToUpper(name))) {
		h = 37*h + uint32(c)
	}
	return h
}

type hbuilder struct {
	data    []byte
	binAt   int
	binSize int
}

func (b *hbuilder) closeBin() {
	if b.binSize == 0 {
		return
	}
	if rest := b.binAt + b.binSize - len(b.data); rest > 0 {
		c := make([]byte, rest)
		binary.LittleEndian.PutUint32(c, uint32(rest)) // positive: free
		b.data = append(b.data, c...)
	}
	b.binSize = 0
}

func (b *hbuilder) alloc(payload []byte) uint32 {
	total := (len(payload) + 4 + 7) &^ 7
	if b.binSize == 0 || b.binAt+b.binSize-len(b.data) < total {
		b.closeBin()
		size := 4096
		for size < total+32 {
			size += 4096
		}
		b.binAt, b.binSize = len(b.data), size
		hdr := make([]byte, 32)
		copy(hdr, "hbin")
		binary.LittleEndian.PutUint32(hdr[4:], uint32(b.binAt))
		binary.LittleEndian.PutUint32(hdr[8:], uint32(size))
		b.data = append(b.data, hdr...)
	}
	off := uint32(len(b.data))
	c := make([]byte, total)
	binary.LittleEndian.PutUint32(c, uint32(int32(-total)))
	copy(c[4:], payload)
	b.data = append(b.data, c...)
	return off
}

func (b *hbuilder) value(v hval) uint32 {
	vk := make([]byte, 20+len(v.name))
	copy(vk, "vk")
	binary.LittleEndian.PutUint16(vk[2:], uint16(len(v.name)))
	binary.LittleEndian.PutUint32(vk[12:], v.typ)
	binary.LittleEndian.PutUint16(vk[16:], 1) // ascii name
	copy(vk[20:], v.name)
	n := len(v.data)
	if n <= 4 && v.slack == 0 {
		binary.LittleEndian.PutUint32(vk[4:], uint32(n)|1<<31)
		copy(vk[8:12], v.data)
	} else {
		binary.LittleEndian.PutUint32(vk[4:], uint32(n))
		binary.LittleEndian.PutUint32(vk[8:], b.alloc(append(append([]byte(nil), v.data...), make([]byte, v.slack)...)))
	}
	return b.alloc(vk)
}

func (b *hbuilder) node(n *hnode, parent uint32, root bool) uint32 {
	flags := uint16(0x20)
	if root {
		flags |= 4
	}
	nk := make([]byte, 76+len(n.name))
	copy(nk, "nk")
	binary.LittleEndian.PutUint16(nk[2:], flags)
	binary.LittleEndian.PutUint32(nk[16:], parent)
	for _, o := range []int{28, 32, 40, 44, 48} {
		binary.LittleEndian.PutUint32(nk[o:], 0xFFFFFFFF)
	}
	binary.LittleEndian.PutUint16(nk[72:], uint16(len(n.name)))
	copy(nk[76:], n.name)
	off := b.alloc(nk)

	var vlist []byte
	var maxData uint32
	for _, v := range n.vals {
		vlist = binary.LittleEndian.AppendUint32(vlist, b.value(v))
		if uint32(len(v.data)) > maxData {
			maxData = uint32(len(v.data))
		}
	}
	type kid struct {
		off  uint32
		name string
	}
	var kids []kid
	for _, k := range n.kids {
		kids = append(kids, kid{b.node(k, off, false), k.name})
	}
	sort.Slice(kids, func(i, j int) bool { return strings.ToUpper(kids[i].name) < strings.ToUpper(kids[j].name) })
	sub := uint32(0xFFFFFFFF)
	if len(kids) > 0 {
		p := []byte("lh")
		p = binary.LittleEndian.AppendUint16(p, uint16(len(kids)))
		for _, k := range kids {
			p = binary.LittleEndian.AppendUint32(p, k.off)
			p = binary.LittleEndian.AppendUint32(p, lhHash(k.name))
		}
		sub = b.alloc(p)
	}
	vl := uint32(0xFFFFFFFF)
	if len(vlist) > 0 {
		vl = b.alloc(vlist)
	}
	p := b.data[off+4:]
	binary.LittleEndian.PutUint32(p[20:], uint32(len(kids)))
	binary.LittleEndian.PutUint32(p[28:], sub)
	binary.LittleEndian.PutUint32(p[36:], uint32(len(n.vals)))
	binary.LittleEndian.PutUint32(p[40:], vl)
	binary.LittleEndian.PutUint32(p[64:], maxData)
	return off
}

func hiveChecksum(b []byte) uint32 {
	var c uint32
	for i := 0; i+4 <= 508; i += 4 {
		c ^= binary.LittleEndian.Uint32(b[i:])
	}
	switch c {
	case 0xFFFFFFFF:
		return 0xFFFFFFFE
	case 0:
		return 1
	}
	return c
}

// buildHive lays out a tree as a complete, clean hive file (format 1.5).
func buildHive(root *hnode) []byte {
	b := &hbuilder{}
	rootOff := b.node(root, 0xFFFFFFFF, true)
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

// systemTree is a miniature SYSTEM hive with the given control sets. chars is
// the number of characters each name value has room for in place.
func systemTree(sets []string, chars int) *hnode {
	pad := func(cur string) hval { return hval{typ: 1, data: sz(cur), slack: 2 * (chars - len(cur))} }
	cn := func(name string) hval { v := pad("WIN-GOLDEN"); v.name = name; return v }
	hn := func(name string) hval { v := pad("golden"); v.name = name; return v }
	root := &hnode{name: "ROOT", kids: []*hnode{{name: "Select", vals: []hval{
		{name: "Current", typ: 4, data: dword(1)}, {name: "Default", typ: 4, data: dword(1)},
	}}}}
	for _, s := range sets {
		root.kids = append(root.kids, &hnode{name: s, kids: []*hnode{
			{name: "Control", kids: []*hnode{{name: "ComputerName", kids: []*hnode{{name: "ComputerName", vals: []hval{cn("ComputerName")}}}}}},
			{name: "Services", kids: []*hnode{{name: "Tcpip", kids: []*hnode{{name: "Parameters", vals: []hval{hn("Hostname"), hn("NV Hostname")}}}}}},
		}})
	}
	return root
}

// ---- NTFS ------------------------------------------------------------------

const (
	cluster    = 512
	recSize    = 1024
	mftCluster = 4
	mftLen     = 60

	recMFT, recVolume, recRoot           = 0, 3, 5
	recWindows, recSystem32, recConfig   = 24, 25, 26
	recSystemHive, recSoftwareHive       = 27, 28
	attrStdInfo, attrFileNameT, attrVolI = 0x10, 0x30, 0x70
	attrDataT, attrIndexRootT            = 0x80, 0x90
	volumeDirty                          = 0x0001
	hiveFillerLen                        = 5 // clusters between the two runs
	trailer                              = 8 // sentinel clusters after the volume data
	fillByte, trailByte, softwareByte    = 0xEE, 0xDD, 0xCC
	softwareClusters                     = 3
	softwareLCN                          = 64
)

type attrs struct{ buf bytes.Buffer }

func (a *attrs) resident(typ uint32, name string, content []byte) {
	nb := u16(name)
	contentOff := 0x18 + len(nb)
	if contentOff%8 != 0 {
		contentOff += 8 - contentOff%8
	}
	total := contentOff + len(content)
	if total%8 != 0 {
		total += 8 - total%8
	}
	r := make([]byte, total)
	binary.LittleEndian.PutUint32(r[0:], typ)
	binary.LittleEndian.PutUint32(r[4:], uint32(total))
	r[9] = byte(len(nb) / 2)
	binary.LittleEndian.PutUint16(r[0x0A:], 0x18)
	binary.LittleEndian.PutUint32(r[0x10:], uint32(len(content)))
	binary.LittleEndian.PutUint16(r[0x14:], uint16(contentOff))
	copy(r[0x18:], nb)
	copy(r[contentOff:], content)
	a.buf.Write(r)
}

func (a *attrs) nonResident(typ uint32, size uint64, runlist []byte, lastVCN uint64) {
	a.nonResidentInit(typ, size, size, runlist, lastVCN)
}

// nonResidentInit is nonResident with an initialized size of its own.
func (a *attrs) nonResidentInit(typ uint32, size, initialized uint64, runlist []byte, lastVCN uint64) {
	runOff := 0x40
	total := runOff + len(runlist)
	if total%8 != 0 {
		total += 8 - total%8
	}
	r := make([]byte, total)
	binary.LittleEndian.PutUint32(r[0:], typ)
	binary.LittleEndian.PutUint32(r[4:], uint32(total))
	r[8] = 1
	binary.LittleEndian.PutUint64(r[0x18:], lastVCN)
	binary.LittleEndian.PutUint16(r[0x20:], uint16(runOff))
	binary.LittleEndian.PutUint64(r[0x28:], size)
	binary.LittleEndian.PutUint64(r[0x30:], size)
	binary.LittleEndian.PutUint64(r[0x38:], initialized)
	copy(r[runOff:], runlist)
	a.buf.Write(r)
}

func (a *attrs) done() []byte {
	return append(append([]byte(nil), a.buf.Bytes()...), 0xFF, 0xFF, 0xFF, 0xFF)
}

func fileRecord(dir bool, body []byte) []byte {
	r := make([]byte, recSize)
	copy(r, "FILE")
	const usa, count, start = 0x30, recSize/cluster + 1, 0x38
	binary.LittleEndian.PutUint16(r[4:], usa)
	binary.LittleEndian.PutUint16(r[6:], count)
	binary.LittleEndian.PutUint16(r[0x14:], start)
	flags := uint16(1)
	if dir {
		flags |= 2
	}
	binary.LittleEndian.PutUint16(r[0x16:], flags)
	binary.LittleEndian.PutUint32(r[0x18:], uint32(start+len(body)))
	binary.LittleEndian.PutUint32(r[0x1C:], recSize)
	copy(r[start:], body)
	r[usa], r[usa+1] = 1, 0
	for i := 0; i < count-1; i++ {
		end := (i + 1) * cluster
		r[usa+2+2*i], r[usa+3+2*i] = r[end-2], r[end-1]
		r[end-2], r[end-1] = 1, 0
	}
	return r
}

func fileNameBody(parent uint64, name string, dir bool) []byte {
	nb := u16(name)
	b := make([]byte, 0x42+len(nb))
	binary.LittleEndian.PutUint64(b, parent&0x0000FFFFFFFFFFFF)
	if dir {
		binary.LittleEndian.PutUint32(b[0x38:], 0x10000000)
	}
	b[0x40], b[0x41] = byte(len(nb)/2), 1
	copy(b[0x42:], nb)
	return b
}

type child struct {
	rec  uint64
	name string
	dir  bool
}

func indexRoot(kids []child) []byte {
	var ents bytes.Buffer
	for _, c := range kids {
		key := fileNameBody(c.rec, c.name, c.dir)
		n := 0x10 + len(key)
		if n%8 != 0 {
			n += 8 - n%8
		}
		e := make([]byte, n)
		binary.LittleEndian.PutUint64(e, c.rec&0x0000FFFFFFFFFFFF)
		binary.LittleEndian.PutUint16(e[8:], uint16(n))
		binary.LittleEndian.PutUint16(e[10:], uint16(len(key)))
		copy(e[0x10:], key)
		ents.Write(e)
	}
	last := make([]byte, 0x10)
	binary.LittleEndian.PutUint16(last[8:], 0x10)
	binary.LittleEndian.PutUint16(last[12:], 2)
	ents.Write(last)
	body := make([]byte, 0x20+ents.Len())
	binary.LittleEndian.PutUint32(body[0:], attrFileNameT)
	binary.LittleEndian.PutUint32(body[4:], 1)
	binary.LittleEndian.PutUint32(body[8:], 4096)
	body[0x0C] = 1
	binary.LittleEndian.PutUint32(body[0x10:], 0x10)
	binary.LittleEndian.PutUint32(body[0x14:], uint32(0x10+ents.Len()))
	binary.LittleEndian.PutUint32(body[0x18:], uint32(0x10+ents.Len()))
	copy(body[0x20:], ents.Bytes())
	return body
}

type run struct{ length, lcn int64 }

// runlist encodes runs with signed deltas of their start cluster.
func runlist(runs ...run) []byte {
	var out []byte
	prev := int64(0)
	for _, r := range runs {
		lb := 1
		for v := uint64(r.length) >> 8; v != 0; v >>= 8 {
			lb++
		}
		d := r.lcn - prev
		ob := 8
		for n := 1; n < 8; n++ {
			if lo, hi := int64(-1)<<(8*n-1), int64(1)<<(8*n-1)-1; d >= lo && d <= hi {
				ob = n
				break
			}
		}
		out = append(out, byte(lb)|byte(ob<<4))
		for i := 0; i < lb; i++ {
			out = append(out, byte(uint64(r.length)>>(8*i)))
		}
		for i := 0; i < ob; i++ {
			out = append(out, byte(uint64(d)>>(8*i)))
		}
		prev = r.lcn
	}
	return append(out, 0)
}

type volume struct {
	img      []byte
	hiveRuns []run // the clusters of the SYSTEM hive, in file order
	hiveSize int
}

// buildNTFS makes an NTFS volume holding the hive at HivePath. When dirty is
// set the volume carries the NTFS dirty flag.
func buildNTFS(hive []byte, dirty bool) *volume {
	return buildNTFSInit(hive, len(hive), dirty)
}

// buildNTFSInit is buildNTFS with only the first initialized bytes of the hive
// file initialized: the clusters behind the rest hold hive[initialized:], which
// a reader of the file must never see.
func buildNTFSInit(hive []byte, initialized int, dirty bool) *volume {
	hc := (len(hive) + cluster - 1) / cluster
	a, bn := hc/2, hc-hc/2
	startA := int64(softwareLCN + softwareClusters + 4)
	startB := startA + int64(a) + hiveFillerLen
	total := int(startB) + bn + trailer
	img := make([]byte, total*cluster)

	bs := img[:512]
	copy(bs[3:], "NTFS    ")
	binary.LittleEndian.PutUint16(bs[0x0B:], cluster)
	bs[0x0D] = 1
	binary.LittleEndian.PutUint64(bs[0x28:], uint64(total))
	binary.LittleEndian.PutUint64(bs[0x30:], mftCluster)
	bs[0x40] = 0xF6 // -10: 1024-byte records
	bs[0x44] = 1
	binary.LittleEndian.PutUint16(bs[510:], 0xAA55)

	put := func(rec int, r []byte) { copy(img[mftCluster*cluster+rec*recSize:], r) }
	std := make([]byte, 48)

	var x attrs
	x.resident(attrStdInfo, "", std)
	x.resident(attrFileNameT, "", fileNameBody(recRoot, "$MFT", false))
	x.nonResident(attrDataT, mftLen*cluster, runlist(run{mftLen, mftCluster}), mftLen-1)
	put(recMFT, fileRecord(false, x.done()))

	vinfo := make([]byte, 12)
	vinfo[8], vinfo[9] = 3, 1
	if dirty {
		binary.LittleEndian.PutUint16(vinfo[10:], volumeDirty)
	}
	x = attrs{}
	x.resident(attrStdInfo, "", std)
	x.resident(attrVolI, "", vinfo)
	put(recVolume, fileRecord(false, x.done()))

	dirRec := func(rec int, parent uint64, name string, kids []child) {
		var d attrs
		d.resident(attrStdInfo, "", std)
		d.resident(attrFileNameT, "", fileNameBody(parent, name, true))
		d.resident(attrIndexRootT, "$I30", indexRoot(kids))
		put(rec, fileRecord(true, d.done()))
	}
	dirRec(recRoot, recRoot, ".", []child{{recWindows, "Windows", true}})
	dirRec(recWindows, recRoot, "Windows", []child{{recSystem32, "System32", true}})
	dirRec(recSystem32, recWindows, "System32", []child{{recConfig, "config", true}})
	dirRec(recConfig, recSystem32, "config", []child{{recSoftwareHive, "SOFTWARE", false}, {recSystemHive, "SYSTEM", false}})

	runs := []run{{int64(a), startA}, {int64(bn), startB}}
	x = attrs{}
	x.resident(attrStdInfo, "", std)
	x.resident(attrFileNameT, "", fileNameBody(recConfig, "SYSTEM", false))
	x.nonResidentInit(attrDataT, uint64(len(hive)), uint64(initialized), runlist(runs...), uint64(hc-1))
	put(recSystemHive, fileRecord(false, x.done()))

	// a neighbour whose bytes must survive any edit
	x = attrs{}
	x.resident(attrStdInfo, "", std)
	x.resident(attrFileNameT, "", fileNameBody(recConfig, "SOFTWARE", false))
	x.nonResident(attrDataT, softwareClusters*cluster, runlist(run{softwareClusters, softwareLCN}), softwareClusters-1)
	put(recSoftwareHive, fileRecord(false, x.done()))

	fill := func(from, n int64, v byte) {
		for i := int64(0); i < n*cluster; i++ {
			img[from*cluster+i] = v
		}
	}
	fill(softwareLCN, softwareClusters, softwareByte)
	fill(startA+int64(a), hiveFillerLen, fillByte)
	fill(startB+int64(bn), trailer, trailByte)
	copy(img[startA*cluster:], hive[:a*cluster])
	rest := hive[a*cluster:]
	copy(img[startB*cluster:], rest)
	return &volume{img: img, hiveRuns: runs, hiveSize: len(hive)}
}

// ---- GPT disk --------------------------------------------------------------

var (
	espGUID = [16]byte{0x28, 0x73, 0x2A, 0xC1, 0x1F, 0xF8, 0xD2, 0x11, 0xBA, 0x4B, 0x00, 0xA0, 0xC9, 0x3E, 0xC9, 0x3B}
	// the Microsoft reserved partition, not Basic Data
	msrGUID = [16]byte{0x16, 0xE3, 0xC9, 0xE3, 0x5C, 0x0B, 0xB8, 0x4D, 0x81, 0x7D, 0xF9, 0x2D, 0xF0, 0x02, 0x15, 0xAE}
)

type diskPart struct {
	typ   [16]byte
	name  string
	start int64 // LBA
	data  []byte
}

type disk struct {
	img []byte
	// where the NTFS volume sits on the disk
	volStart int64
	vol      *volume
}

const (
	lbaESP  = 40
	lbaMSR  = 64
	lbaWin  = 128
	lbaData = 128 + 8192 // a second Basic Data partition, away from the first
)

// buildDisk makes a GPT disk: ESP, MSR, the Windows NTFS partition (Basic
// Data), and optionally a second Basic Data partition holding junk, placed
// BEFORE the Windows one in the table when junkFirst is set.
func buildDisk(v *volume, junk []byte, junkFirst bool) *disk {
	winLBA := int64(lbaWin)
	parts := []diskPart{
		{espGUID, "EFI", lbaESP, bytes.Repeat([]byte{0x11}, 8*512)},
		{msrGUID, "MSR", lbaMSR, bytes.Repeat([]byte{0x22}, 8*512)},
	}
	win := diskPart{BasicDataGUID, "Windows", winLBA, v.img}
	data := diskPart{BasicDataGUID, "Recovery", int64(lbaData), junk}
	switch {
	case junk == nil:
		parts = append(parts, win)
	case junkFirst:
		parts = append(parts, data, win)
	default:
		parts = append(parts, win, data)
	}
	last := int64(0)
	for _, p := range parts {
		if e := p.start + int64((len(p.data)+511)/512); e > last {
			last = e
		}
	}
	img := make([]byte, (last+34)*512)

	mbr := img[:512]
	mbr[446+4] = 0xEE
	binary.LittleEndian.PutUint32(mbr[446+8:], 1)
	binary.LittleEndian.PutUint32(mbr[446+12:], uint32(last+33))
	binary.LittleEndian.PutUint16(mbr[510:], 0xAA55)

	const nEnt, entSize = 128, 128
	ents := make([]byte, nEnt*entSize)
	for i, p := range parts {
		e := ents[i*entSize:]
		copy(e, p.typ[:])
		e[16] = byte(i + 1)
		binary.LittleEndian.PutUint64(e[32:], uint64(p.start))
		binary.LittleEndian.PutUint64(e[40:], uint64(p.start+int64((len(p.data)+511)/512)-1))
		copy(e[56:], u16(p.name))
		copy(img[p.start*512:], p.data)
	}
	copy(img[2*512:], ents)
	h := img[512 : 512+92]
	copy(h, "EFI PART")
	binary.LittleEndian.PutUint32(h[8:], 0x00010000)
	binary.LittleEndian.PutUint32(h[12:], 92)
	binary.LittleEndian.PutUint64(h[24:], 1)
	binary.LittleEndian.PutUint64(h[32:], uint64(last+33))
	binary.LittleEndian.PutUint64(h[40:], 34)
	binary.LittleEndian.PutUint64(h[48:], uint64(last-1))
	binary.LittleEndian.PutUint64(h[72:], 2)
	binary.LittleEndian.PutUint32(h[80:], nEnt)
	binary.LittleEndian.PutUint32(h[84:], entSize)
	binary.LittleEndian.PutUint32(h[88:], crc32.ChecksumIEEE(ents))
	binary.LittleEndian.PutUint32(h[16:], crc32.ChecksumIEEE(h))
	return &disk{img: img, volStart: winLBA * 512, vol: v}
}

// hiveBytes returns the SYSTEM hive of the image as the volume sees it.
func (d *disk) hiveBytes() []byte {
	var out []byte
	for _, r := range d.vol.hiveRuns {
		off := d.volStart + r.lcn*cluster
		out = append(out, d.img[off:off+r.length*cluster]...)
	}
	return out[:d.vol.hiveSize]
}

// hiveOffsets lists the device byte ranges [from,to) of the hive file.
func (d *disk) hiveOffsets() [][2]int64 {
	var out [][2]int64
	left := int64(d.vol.hiveSize)
	for _, r := range d.vol.hiveRuns {
		n := r.length * cluster
		if n > left {
			n = left
		}
		out = append(out, [2]int64{d.volStart + r.lcn*cluster, d.volStart + r.lcn*cluster + n})
		left -= n
	}
	return out
}

// memDisk is the device under test: it counts what is written and where.
type memDisk struct {
	b       []byte
	writes  [][2]int64
	syncs   int
	syncErr error
	failAt  int // 1-based write number that fails, 0 never

	reads      int
	readFail   [2]int64                           // a read overlapping [from,to) fails; zero range never
	onRead     func(m *memDisk, off int64, n int) // runs before every read
	syncFailAt int                                // when > 0, only that 1-based Sync returns syncErr
}

func (m *memDisk) ReadAt(p []byte, off int64) (int, error) {
	m.reads++
	if m.onRead != nil {
		m.onRead(m, off, len(p))
	}
	if m.readFail[1] > m.readFail[0] && off < m.readFail[1] && off+int64(len(p)) > m.readFail[0] {
		return 0, errInjected
	}
	if off < 0 || off > int64(len(m.b)) {
		return 0, bytes.ErrTooLarge
	}
	n := copy(p, m.b[off:])
	if n < len(p) {
		return n, errEOF
	}
	return n, nil
}

func (m *memDisk) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(m.b)) {
		return 0, bytes.ErrTooLarge
	}
	m.writes = append(m.writes, [2]int64{off, off + int64(len(p))})
	if m.failAt > 0 && len(m.writes) == m.failAt {
		return 0, errInjected
	}
	return copy(m.b[off:], p), nil
}

func (m *memDisk) Sync() error {
	m.syncs++
	if m.syncFailAt > 0 && m.syncs != m.syncFailAt {
		return nil
	}
	return m.syncErr
}
