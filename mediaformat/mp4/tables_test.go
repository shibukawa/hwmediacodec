package mp4

// tableSpec describes a hand-built trak box for the index tests.
type tableSpec struct {
	timeScale            uint32
	noTkhd               bool
	sttsCount, sttsDelta []uint32
	cttsCount            []uint32
	cttsOffset           []int32
	stss                 []uint32 // nil: no stss box
	uniform, count       uint32
	stsc                 []stscEntry
	stco                 []uint32
}

// trak encodes the spec and parses it back into a box tree.
func (s tableSpec) trak() *box {
	var w writer
	trak := w.start("trak")
	if !s.noTkhd {
		w.tkhd(1, 0, 0, 0, 0, 0)
	}
	mdia := w.start("mdia")
	w.mdhd(s.timeScale, 0, packLanguage("und"))
	w.hdlr("vide", "")
	minf := w.start("minf")
	w.mediaHeader("vide")
	stbl := w.start("stbl")
	p := w.startFull("stts", 0, 0)
	w.u32(uint32(len(s.sttsCount)))
	for i := range s.sttsCount {
		w.u32(s.sttsCount[i])
		w.u32(s.sttsDelta[i])
	}
	w.end(p)
	if s.cttsCount != nil {
		p := w.startFull("ctts", 0, 0)
		w.u32(uint32(len(s.cttsCount)))
		for i := range s.cttsCount {
			w.u32(s.cttsCount[i])
			w.u32(uint32(s.cttsOffset[i]))
		}
		w.end(p)
	}
	if s.stss != nil {
		p := w.startFull("stss", 0, 0)
		w.u32(uint32(len(s.stss)))
		for _, v := range s.stss {
			w.u32(v)
		}
		w.end(p)
	}
	p = w.startFull("stsz", 0, 0)
	w.u32(s.uniform)
	w.u32(s.count)
	w.end(p)
	p = w.startFull("stsc", 0, 0)
	w.u32(uint32(len(s.stsc)))
	for _, e := range s.stsc {
		w.u32(e.firstChunk)
		w.u32(e.samplesPerChunk)
		w.u32(1)
	}
	w.end(p)
	p = w.startFull("stco", 0, 0)
	w.u32(uint32(len(s.stco)))
	for _, o := range s.stco {
		w.u32(o)
	}
	w.end(p)
	w.end(stbl)
	w.end(minf)
	w.end(mdia)
	w.end(trak)
	boxes, err := parseBoxes(w.b, 0)
	if err != nil {
		panic(err)
	}
	return boxes[0]
}

// demuxerOver is a Demuxer whose one mdat holds size bytes right after
// an 8-byte header.
func demuxerOver(size uint64) *Demuxer {
	return &Demuxer{mdats: []span{{typ: "mdat", start: 0, payloadOffset: 8, payloadSize: size}}}
}
