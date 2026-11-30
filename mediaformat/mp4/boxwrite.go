package mp4

import "encoding/binary"

// writer assembles boxes in memory. start opens a box and returns its
// position, end patches its size; boxes nest by calling start again
// before end.
type writer struct {
	b []byte
}

func (w *writer) start(typ string) int {
	pos := len(w.b)
	w.b = append(w.b, 0, 0, 0, 0)
	w.b = append(w.b, typ...)
	return pos
}

// startFull opens a full box.
func (w *writer) startFull(typ string, version uint8, flags uint32) int {
	pos := w.start(typ)
	w.u8(version)
	w.u24(flags)
	return pos
}

func (w *writer) end(pos int) {
	binary.BigEndian.PutUint32(w.b[pos:], uint32(len(w.b)-pos))
}

func (w *writer) u8(v uint8)   { w.b = append(w.b, v) }
func (w *writer) u16(v uint16) { w.b = binary.BigEndian.AppendUint16(w.b, v) }
func (w *writer) u24(v uint32) { w.b = append(w.b, byte(v>>16), byte(v>>8), byte(v)) }
func (w *writer) u32(v uint32) { w.b = binary.BigEndian.AppendUint32(w.b, v) }
func (w *writer) u64(v uint64) { w.b = binary.BigEndian.AppendUint64(w.b, v) }
func (w *writer) bytes(p []byte) {
	w.b = append(w.b, p...)
}
func (w *writer) zeros(n int) {
	for range n {
		w.b = append(w.b, 0)
	}
}

// unityMatrix is the identity transformation of mvhd and tkhd.
func (w *writer) unityMatrix() {
	for _, v := range []uint32{0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000} {
		w.u32(v)
	}
}

// ftyp writes a file type box.
func (w *writer) ftyp(typ, major string, minor uint32, compatible ...string) {
	p := w.start(typ)
	w.bytes([]byte(major))
	w.u32(minor)
	for _, c := range compatible {
		w.bytes([]byte(c))
	}
	w.end(p)
}

// mvhd writes a version 1 movie header.
func (w *writer) mvhd(timeScale uint32, duration uint64, nextTrackID uint32) {
	p := w.startFull("mvhd", 1, 0)
	w.u64(0) // creation time
	w.u64(0) // modification time
	w.u32(timeScale)
	w.u64(duration)
	w.u32(0x00010000) // rate 1.0
	w.u16(0x0100)     // volume 1.0
	w.zeros(10)
	w.unityMatrix()
	w.zeros(24) // pre_defined
	w.u32(nextTrackID)
	w.end(p)
}

// tkhd writes a version 1 track header, enabled and in the movie.
func (w *writer) tkhd(trackID uint32, duration uint64, alternateGroup, volume uint16, width, height uint32) {
	p := w.startFull("tkhd", 1, 3)
	w.u64(0)
	w.u64(0)
	w.u32(trackID)
	w.u32(0)
	w.u64(duration)
	w.zeros(8)
	w.u16(0) // layer
	w.u16(alternateGroup)
	w.u16(volume)
	w.u16(0)
	w.unityMatrix()
	w.u32(width)
	w.u32(height)
	w.end(p)
}

// mdhd writes a version 1 media header.
func (w *writer) mdhd(timeScale uint32, duration uint64, language uint16) {
	p := w.startFull("mdhd", 1, 0)
	w.u64(0)
	w.u64(0)
	w.u32(timeScale)
	w.u64(duration)
	w.u16(language)
	w.u16(0)
	w.end(p)
}

// hdlr writes a handler box.
func (w *writer) hdlr(handler, name string) {
	p := w.startFull("hdlr", 0, 0)
	w.u32(0)
	w.bytes([]byte(handler))
	w.zeros(12)
	w.bytes([]byte(name))
	w.u8(0)
	w.end(p)
}

// mediaHeader writes the vmhd, smhd or nmhd box that goes with a handler.
func (w *writer) mediaHeader(handler string) {
	switch handler {
	case "vide":
		p := w.startFull("vmhd", 0, 1)
		w.zeros(8)
		w.end(p)
	case "soun":
		p := w.startFull("smhd", 0, 0)
		w.zeros(4)
		w.end(p)
	default:
		p := w.startFull("nmhd", 0, 0)
		w.end(p)
	}
}

// dinf writes a data information box whose one reference is the file
// itself.
func (w *writer) dinf() {
	p := w.start("dinf")
	q := w.startFull("dref", 0, 0)
	w.u32(1)
	r := w.startFull("url ", 0, 1)
	w.end(r)
	w.end(q)
	w.end(p)
}

// visualSampleEntry writes an avc1/hvc1/av01 entry around its
// configuration box (already encoded, with header).
func (w *writer) visualSampleEntry(typ string, width, height uint16, config []byte) {
	p := w.start(typ)
	w.zeros(6)
	w.u16(1) // data_reference_index
	w.zeros(16)
	w.u16(width)
	w.u16(height)
	w.u32(0x00480000) // 72 dpi
	w.u32(0x00480000)
	w.u32(0)
	w.u16(1)    // frame_count
	w.zeros(32) // compressorname
	w.u16(0x0018)
	w.u16(0xFFFF) // pre_defined -1
	w.bytes(config)
	w.end(p)
}

// audioSampleEntry writes an mp4a/Opus entry around its configuration
// box (already encoded, with header).
func (w *writer) audioSampleEntry(typ string, channels, sampleRate uint16, config []byte) {
	p := w.start(typ)
	w.zeros(6)
	w.u16(1)
	w.zeros(8) // version, revision, vendor
	w.u16(channels)
	w.u16(16) // sample size
	w.u32(0)  // compression id, packet size
	w.u32(uint32(sampleRate) << 16)
	w.bytes(config)
	w.end(p)
}

// packLanguage packs an ISO-639-2/T code into the 15 bits of mdhd. An
// unusable code becomes "und".
func packLanguage(lang string) uint16 {
	if len(lang) != 3 {
		lang = "und"
	}
	var v uint16
	for i := 0; i < 3; i++ {
		c := lang[i]
		if c < 0x60 || c > 0x7F {
			return packLanguage("und")
		}
		v = v<<5 | uint16(c-0x60)
	}
	return v
}
