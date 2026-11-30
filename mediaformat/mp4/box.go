package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// MaxMovieHeaderSize bounds the size of the moov box NewDemuxer reads into
// memory. The sample tables live there, about 12 bytes per sample in the
// common case, so the default of 512 MiB covers far more than MaxSamples
// samples per track; a hostile size field cannot make NewDemuxer allocate
// more than this (or than the file holds).
var MaxMovieHeaderSize int64 = 512 << 20

// box is a parsed ISOBMFF box. For the boxes this package understands
// (the containers of the movie header and the sample tables) the payload
// holds the bytes after the header; children are parsed from it for the
// container types.
type box struct {
	typ      string
	payload  []byte
	children []*box
}

// containerTypes are the boxes whose payload is nothing but child boxes.
var containerTypes = map[string]bool{
	"moov": true, "trak": true, "edts": true, "mdia": true, "minf": true,
	"dinf": true, "stbl": true, "mvex": true, "moof": true, "traf": true,
}

// child returns the first child of type typ, or nil.
func (b *box) child(typ string) *box {
	if b == nil {
		return nil
	}
	for _, c := range b.children {
		if c.typ == typ {
			return c
		}
	}
	return nil
}

// path follows a chain of child types.
func (b *box) path(types ...string) *box {
	for _, t := range types {
		b = b.child(t)
	}
	return b
}

// raw returns the box as it is encoded: header and payload.
func (b *box) raw() []byte {
	out := make([]byte, 0, 8+len(b.payload))
	out = binary.BigEndian.AppendUint32(out, uint32(8+len(b.payload)))
	out = append(out, b.typ...)
	return append(out, b.payload...)
}

// parseBoxes splits data into boxes, descending into containers. depth
// bounds the recursion a hostile file can ask for.
func parseBoxes(data []byte, depth int) ([]*box, error) {
	if depth > 16 {
		return nil, errors.New("mp4: boxes nested too deeply")
	}
	var out []*box
	for len(data) > 0 {
		if len(data) < 8 {
			// Some writers pad containers with a few zero bytes.
			break
		}
		size := uint64(binary.BigEndian.Uint32(data))
		typ := string(data[4:8])
		hdr := uint64(8)
		switch size {
		case 0:
			size = uint64(len(data))
		case 1:
			if len(data) < 16 {
				return nil, fmt.Errorf("mp4: truncated %q box header", typ)
			}
			size, hdr = binary.BigEndian.Uint64(data[8:]), 16
		}
		if size < hdr || size > uint64(len(data)) {
			return nil, fmt.Errorf("mp4: %q box size %d out of range", typ, size)
		}
		b := &box{typ: typ, payload: data[hdr:size]}
		if containerTypes[typ] {
			children, err := parseBoxes(b.payload, depth+1)
			if err != nil {
				return nil, err
			}
			b.children = children
		}
		out = append(out, b)
		data = data[size:]
	}
	return out, nil
}

// span is a top-level box located in the file without reading it.
type span struct {
	typ           string
	start         uint64 // offset of the header
	payloadOffset uint64
	payloadSize   uint64
}

// scanTopLevel walks the top-level boxes of a file of the given size
// that starts at base in rs.
func scanTopLevel(rs io.ReadSeeker, base int64, fileSize uint64) ([]span, error) {
	var out []span
	var pos uint64
	var hdr [16]byte
	for pos < fileSize {
		if fileSize-pos < 8 {
			break // trailing garbage too short for a box
		}
		if _, err := rs.Seek(base+int64(pos), io.SeekStart); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(rs, hdr[:8]); err != nil {
			return nil, err
		}
		size := uint64(binary.BigEndian.Uint32(hdr[:]))
		typ := string(hdr[4:8])
		hlen := uint64(8)
		switch size {
		case 0:
			size = fileSize - pos
		case 1:
			if fileSize-pos < 16 {
				return nil, fmt.Errorf("mp4: truncated %q box header", typ)
			}
			if _, err := io.ReadFull(rs, hdr[8:16]); err != nil {
				return nil, err
			}
			size, hlen = binary.BigEndian.Uint64(hdr[8:]), 16
		}
		if size < hlen || size > fileSize-pos {
			return nil, fmt.Errorf("mp4: %q box at %d has size %d beyond the file", typ, pos, size)
		}
		out = append(out, span{typ: typ, start: pos, payloadOffset: pos + hlen, payloadSize: size - hlen})
		pos += size
	}
	return out, nil
}

// reader decodes the fields of a box payload. A read past the end sets
// err and returns zero, so a parser can read a whole structure and check
// once.
type reader struct {
	b   []byte
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > len(r.b) {
		r.err = errors.New("mp4: box payload too short")
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) u8() uint8 {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) u16() uint16 {
	if b := r.take(2); b != nil {
		return binary.BigEndian.Uint16(b)
	}
	return 0
}

func (r *reader) u24() uint32 {
	if b := r.take(3); b != nil {
		return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
	}
	return 0
}

func (r *reader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

func (r *reader) skip(n int) { r.take(n) }

// fullHeader reads the version and flags of a full box.
func (r *reader) fullHeader() (version uint8, flags uint32) {
	return r.u8(), r.u24()
}

// count reads a 32-bit entry count and checks that entries of the given
// size can be present, so that a hostile count cannot make a parser
// allocate more than the payload justifies.
func (r *reader) count(entrySize int) int {
	n := r.u32()
	if r.err != nil {
		return 0
	}
	if entrySize > 0 && uint64(n)*uint64(entrySize) > uint64(len(r.b)) {
		r.err = errors.New("mp4: entry count exceeds the box")
		return 0
	}
	return int(n)
}

// Typed views of the boxes the demuxer reads.

type mvhdBox struct {
	timeScale uint32
	duration  uint64
}

func parseMvhd(b *box) (mvhdBox, error) {
	r := reader{b: b.payload}
	v, _ := r.fullHeader()
	var m mvhdBox
	if v == 1 {
		r.skip(16)
		m.timeScale, m.duration = r.u32(), r.u64()
	} else {
		r.skip(8)
		m.timeScale, m.duration = r.u32(), uint64(r.u32())
	}
	return m, r.err
}

type tkhdBox struct {
	trackID        uint32
	duration       uint64
	alternateGroup uint16
	volume         uint16
	width, height  uint32 // 16.16 fixed point
}

func parseTkhd(b *box) (tkhdBox, error) {
	r := reader{b: b.payload}
	v, _ := r.fullHeader()
	var t tkhdBox
	if v == 1 {
		r.skip(16)
		t.trackID = r.u32()
		r.skip(4)
		t.duration = r.u64()
	} else {
		r.skip(8)
		t.trackID = r.u32()
		r.skip(4)
		t.duration = uint64(r.u32())
	}
	r.skip(8) // reserved
	r.skip(2) // layer
	t.alternateGroup = r.u16()
	t.volume = r.u16()
	r.skip(2)  // reserved
	r.skip(36) // matrix
	t.width, t.height = r.u32(), r.u32()
	return t, r.err
}

type mdhdBox struct {
	timeScale uint32
	duration  uint64
	language  uint16 // packed ISO-639-2/T code
}

func parseMdhd(b *box) (mdhdBox, error) {
	r := reader{b: b.payload}
	v, _ := r.fullHeader()
	var m mdhdBox
	if v == 1 {
		r.skip(16)
		m.timeScale, m.duration = r.u32(), r.u64()
	} else {
		r.skip(8)
		m.timeScale, m.duration = r.u32(), uint64(r.u32())
	}
	m.language = r.u16()
	return m, r.err
}

func parseHdlr(b *box) (string, error) {
	r := reader{b: b.payload}
	r.fullHeader()
	r.skip(4) // pre_defined
	t := r.take(4)
	return string(t), r.err
}

type elstEntry struct {
	segmentDuration uint64
	mediaTime       int64
	rateInteger     int16
	rateFraction    int16
}

func parseElst(b *box) ([]elstEntry, error) {
	r := reader{b: b.payload}
	v, _ := r.fullHeader()
	size := 12
	if v == 1 {
		size = 20
	}
	n := r.count(size)
	out := make([]elstEntry, 0, n)
	for i := 0; i < n && r.err == nil; i++ {
		var e elstEntry
		if v == 1 {
			e.segmentDuration, e.mediaTime = r.u64(), int64(r.u64())
		} else {
			e.segmentDuration, e.mediaTime = uint64(r.u32()), int64(int32(r.u32()))
		}
		e.rateInteger, e.rateFraction = int16(r.u16()), int16(r.u16())
		out = append(out, e)
	}
	return out, r.err
}

// sampleTable is the part of stbl the demuxer indexes.
type sampleTable struct {
	sttsCount, sttsDelta []uint32
	cttsCount            []uint32
	cttsOffset           []int32
	hasStss              bool
	stss                 []uint32
	uniformSize          uint32
	sampleCount          uint32
	sizes                []uint32
	stsc                 []stscEntry
	chunkOffsets         []uint64
}

type stscEntry struct {
	firstChunk, samplesPerChunk, descriptionIndex uint32
}

// parseSampleTable reads stts, ctts, stss, stsz (or stz2), stsc and stco
// (or co64) from stbl. A missing mandatory box is an error.
func parseSampleTable(stbl *box) (*sampleTable, error) {
	st := &sampleTable{}
	stts, stsc := stbl.child("stts"), stbl.child("stsc")
	stsz, stz2 := stbl.child("stsz"), stbl.child("stz2")
	stco, co64 := stbl.child("stco"), stbl.child("co64")
	if stts == nil || stsc == nil || (stsz == nil && stz2 == nil) || (stco == nil && co64 == nil) {
		return nil, errors.New("incomplete sample table")
	}
	r := reader{b: stts.payload}
	r.fullHeader()
	n := r.count(8)
	st.sttsCount, st.sttsDelta = make([]uint32, n), make([]uint32, n)
	for i := 0; i < n; i++ {
		st.sttsCount[i], st.sttsDelta[i] = r.u32(), r.u32()
	}
	if r.err != nil {
		return nil, fmt.Errorf("stts: %w", r.err)
	}
	if ctts := stbl.child("ctts"); ctts != nil {
		r = reader{b: ctts.payload}
		r.fullHeader()
		n := r.count(8)
		st.cttsCount, st.cttsOffset = make([]uint32, n), make([]int32, n)
		for i := 0; i < n; i++ {
			// Version 0 offsets are unsigned in the specification but
			// written negative by many tools; reading both versions as
			// signed is what players do.
			st.cttsCount[i], st.cttsOffset[i] = r.u32(), int32(r.u32())
		}
		if r.err != nil {
			return nil, fmt.Errorf("ctts: %w", r.err)
		}
	}
	if stss := stbl.child("stss"); stss != nil {
		r = reader{b: stss.payload}
		r.fullHeader()
		n := r.count(4)
		st.hasStss, st.stss = true, make([]uint32, n)
		for i := range st.stss {
			st.stss[i] = r.u32()
		}
		if r.err != nil {
			return nil, fmt.Errorf("stss: %w", r.err)
		}
	}
	if stsz != nil {
		r = reader{b: stsz.payload}
		r.fullHeader()
		st.uniformSize = r.u32()
		if st.uniformSize == 0 {
			n := r.count(4)
			st.sampleCount = uint32(n)
			st.sizes = make([]uint32, n)
			for i := range st.sizes {
				st.sizes[i] = r.u32()
			}
		} else {
			st.sampleCount = r.u32()
		}
		if r.err != nil {
			return nil, fmt.Errorf("stsz: %w", r.err)
		}
	} else {
		r = reader{b: stz2.payload}
		r.fullHeader()
		r.skip(3)
		field := int(r.u8())
		if field != 4 && field != 8 && field != 16 {
			return nil, fmt.Errorf("stz2: field size %d", field)
		}
		count := r.u32()
		if r.err == nil && uint64(count)*uint64(field) > uint64(len(r.b))*8 {
			return nil, errors.New("stz2: entry count exceeds the box")
		}
		st.sampleCount = count
		st.sizes = make([]uint32, count)
		for i := range st.sizes {
			switch field {
			case 4:
				b := r.b[i/2]
				if i%2 == 0 {
					st.sizes[i] = uint32(b >> 4)
				} else {
					st.sizes[i] = uint32(b & 0xF)
				}
			case 8:
				st.sizes[i] = uint32(r.u8())
			case 16:
				st.sizes[i] = uint32(r.u16())
			}
		}
		if r.err != nil {
			return nil, fmt.Errorf("stz2: %w", r.err)
		}
	}
	r = reader{b: stsc.payload}
	r.fullHeader()
	n = r.count(12)
	st.stsc = make([]stscEntry, n)
	for i := range st.stsc {
		st.stsc[i] = stscEntry{r.u32(), r.u32(), r.u32()}
	}
	if r.err != nil {
		return nil, fmt.Errorf("stsc: %w", r.err)
	}
	if stco != nil {
		r = reader{b: stco.payload}
		r.fullHeader()
		n := r.count(4)
		st.chunkOffsets = make([]uint64, n)
		for i := range st.chunkOffsets {
			st.chunkOffsets[i] = uint64(r.u32())
		}
	} else {
		r = reader{b: co64.payload}
		r.fullHeader()
		n := r.count(8)
		st.chunkOffsets = make([]uint64, n)
		for i := range st.chunkOffsets {
			st.chunkOffsets[i] = r.u64()
		}
	}
	if r.err != nil {
		return nil, fmt.Errorf("chunk offsets: %w", r.err)
	}
	return st, nil
}

// sampleSize is the size of sample i (0-based).
func (st *sampleTable) sampleSize(i int) uint32 {
	if st.uniformSize != 0 {
		return st.uniformSize
	}
	return st.sizes[i]
}

// sampleEntry is the first entry of an stsd box.
type sampleEntry struct {
	typ string
	// visual entries
	width, height uint16
	// audio entries
	channels   uint16
	sampleRate uint32 // integer part of the 16.16 field
	// children holds the boxes after the fixed fields (avcC, esds, ...).
	children []*box
}

func parseStsd(stsd *box) (*sampleEntry, error) {
	r := reader{b: stsd.payload}
	r.fullHeader()
	if n := r.u32(); n == 0 || r.err != nil {
		return nil, errors.New("stsd has no sample entry")
	}
	entries, err := parseBoxes(r.b, 15)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("stsd has no sample entry")
	}
	e := entries[0]
	se := &sampleEntry{typ: e.typ}
	er := reader{b: e.payload}
	er.skip(8) // reserved, data_reference_index
	var rest []byte
	switch e.typ {
	case "avc1", "avc3", "hvc1", "hev1", "av01", "vp09", "mp4v", "encv":
		er.skip(16)
		se.width, se.height = er.u16(), er.u16()
		er.skip(50)
		rest = er.b
	case "mp4a", "Opus", "opus", "enca", "ac-3", "ec-3", "fLaC", "alac":
		version := er.u16()
		er.skip(6) // revision, vendor
		se.channels = er.u16()
		er.skip(6) // sample size, compression id, packet size
		se.sampleRate = er.u32() >> 16
		switch version {
		case 1:
			er.skip(16)
		case 2:
			er.skip(36)
		}
		rest = er.b
	default:
		return se, nil
	}
	if er.err != nil {
		return nil, fmt.Errorf("%s sample entry: %w", e.typ, er.err)
	}
	if se.children, err = parseBoxes(rest, 15); err != nil {
		return nil, fmt.Errorf("%s sample entry: %w", e.typ, err)
	}
	return se, nil
}

func (se *sampleEntry) child(typ string) *box {
	for _, c := range se.children {
		if c.typ == typ {
			return c
		}
	}
	return nil
}

// fixed16 converts a 16.16 fixed-point value to an integer.
func fixed16(v uint32) int { return int(v >> 16) }

// clampInt64 converts u to int64, saturating.
func clampInt64(u uint64) int64 {
	if u > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(u)
}
