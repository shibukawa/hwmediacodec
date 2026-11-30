package mp4

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"math/bits"
	"os"

	"github.com/shibukawa/hwmediacodec/mediaformat"
)

const movieTimeScale = 1000

// Muxer writes a progressive MP4 file: ftyp, then one mdat that grows as
// samples arrive, then moov when Close is called. The output must be
// seekable because the mdat size and the sample tables are only known at
// the end.
type Muxer struct {
	w      io.WriteSeeker
	closer io.Closer
	tracks []*trackWriter
	pos    int64
	mdat   int64 // offset of the mdat box header
	last   *trackWriter
	closed bool
	err    error
}

type outSample struct {
	size uint32
	dts  int64
	pts  int64
	dur  uint32
	sync bool
}

type trackWriter struct {
	m         *Muxer
	id        uint32
	timeScale uint32
	samples   []outSample
	chunkOff  []uint64
	chunkN    []uint32
	build     func(t *trackWriter) (trakParts, error)
	edts      []elstEntry // copied from a source track
	hasEdts   bool
	// srcMovieTimeScale is the movie time scale of the file edts came from
	// (0 when unknown): the unit of its segment durations.
	srcMovieTimeScale uint32
	// skip is the media time after the first presented sample at which
	// the presentation really starts: the delay of an audio encoder.
	skip int64
}

// Create creates the file at path.
func Create(path string) (*Muxer, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	m, err := NewMuxer(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	m.closer = f
	return m, nil
}

// NewMuxer starts writing a file to w.
func NewMuxer(w io.WriteSeeker) (*Muxer, error) {
	w = checkedWriteSeeker{w}
	m := &Muxer{w: w}
	var ftyp writer
	ftyp.ftyp("ftyp", "isom", 512, "isom", "iso2", "avc1", "mp41")
	if _, err := w.Write(ftyp.b); err != nil {
		return nil, err
	}
	m.pos = int64(len(ftyp.b))
	m.mdat = m.pos
	// 16-byte mdat header with a 64-bit size, patched by Close.
	hdr := []byte{0, 0, 0, 1, 'm', 'd', 'a', 't', 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := w.Write(hdr); err != nil {
		return nil, err
	}
	m.pos += int64(len(hdr))
	return m, nil
}

// VideoWriter receives encoder packets for the video track.
type VideoWriter struct {
	*trackWriter
	ps paramSets
}

// AddVideoTrack adds an H.264 or HEVC track whose samples are written with
// WritePacket. Parameter sets are taken from the packets themselves, so the
// first packet must be a keyframe carrying SPS/PPS (hwmediacodec encoders
// always emit them in-band). The time scale is the unit of Packet.PTS and
// Packet.DTS.
func (m *Muxer) AddVideoTrack(c mediaformat.Codec, timeScale uint32) (*VideoWriter, error) {
	if timeScale == 0 || timeScale > math.MaxInt32 {
		return nil, errors.New("mp4: video track needs a positive 32-bit time scale")
	}
	if c != mediaformat.H264 && c != mediaformat.HEVC {
		return nil, fmt.Errorf("mp4: cannot write %s samples", c)
	}
	v := &VideoWriter{ps: paramSets{codec: c}}
	v.trackWriter = m.addTrack(timeScale, v.buildTrak)
	return v, nil
}

// TrackWriter copies samples of a demuxed track into the output.
type TrackWriter struct {
	*trackWriter
	src *Track
}

// AddPassthroughTrack adds a track with the same sample description, time
// scale, handler and edit list as src; feed it with WriteSample. The edit
// list's segment durations are in the movie time scale, which this writer
// sets to 1000 while QuickTime and iPhone recordings use 600, so they are
// rescaled on the way.
func (m *Muxer) AddPassthroughTrack(src *Track) *TrackWriter {
	t := &TrackWriter{src: src}
	t.trackWriter = m.addTrack(src.TimeScale, t.buildTrak)
	t.trackWriter.edts, t.trackWriter.hasEdts = src.edits, src.edits != nil
	t.trackWriter.srcMovieTimeScale = src.movieTimeScale
	return t
}

func (m *Muxer) addTrack(timeScale uint32, build func(*trackWriter) (trakParts, error)) *trackWriter {
	t := &trackWriter{m: m, id: uint32(len(m.tracks) + 1), timeScale: timeScale, build: build}
	m.tracks = append(m.tracks, t)
	return t
}

func (m *Muxer) write(t *trackWriter, data []byte, s outSample) error {
	if m.err != nil {
		return m.err
	}
	if m.closed {
		return errors.New("mp4: muxer is closed")
	}
	if uint64(len(data)) > math.MaxUint32 {
		return errors.New("mp4: sample size exceeds the 32-bit field")
	}
	if m.last != t {
		t.chunkOff = append(t.chunkOff, uint64(m.pos))
		t.chunkN = append(t.chunkN, 0)
		m.last = t
	}
	n, err := m.w.Write(data)
	m.pos += int64(n)
	if err != nil {
		m.err = err
		return err
	}
	s.size = uint32(len(data))
	t.samples = append(t.samples, s)
	t.chunkN[len(t.chunkN)-1]++
	return nil
}

// WritePacket writes one Annex-B access unit from an encoder. Parameter
// sets and access-unit delimiters are removed from the sample and the
// parameter sets go to the sample description instead.
func (v *VideoWriter) WritePacket(p mediaformat.Packet) error {
	data, sync, err := v.ps.sample(p)
	if err != nil {
		return err
	}
	if data == nil {
		return nil // parameter sets only
	}
	return v.m.write(v.trackWriter, data, outSample{dts: p.DTS, pts: p.PTS, sync: sync})
}

func (v *VideoWriter) buildTrak(t *trackWriter) (trakParts, error) {
	entry, width, height, err := v.ps.sampleEntry()
	if err != nil {
		return trakParts{}, err
	}
	return trakParts{handler: "vide", handlerName: "VideoHandler", entry: entry, width: uint32(width) << 16, height: uint32(height) << 16, language: packLanguage("und")}, nil
}

// WriteSample copies one sample of the source track. Samples must come in
// decode order, which Track.Sample(i) with increasing i gives.
func (t *TrackWriter) WriteSample(s Sample) error {
	return t.m.write(t.trackWriter, s.Data, outSample{dts: s.DTS, pts: s.PTS, dur: s.Duration, sync: s.Keyframe})
}

func (t *TrackWriter) buildTrak(*trackWriter) (trakParts, error) {
	src := t.src.trak
	parts := trakParts{
		hdlrRaw:        src.path("mdia", "hdlr").raw(),
		width:          t.src.tkhd.width,
		height:         t.src.tkhd.height,
		volume:         t.src.tkhd.volume,
		alternateGroup: t.src.tkhd.alternateGroup,
		language:       t.src.mdhd.language,
	}
	if stsd := src.path("mdia", "minf", "stbl", "stsd"); stsd != nil {
		parts.stsdRaw = stsd.raw()
	} else {
		return trakParts{}, fmt.Errorf("mp4: track %d has no sample description", t.src.ID)
	}
	for _, typ := range []string{"vmhd", "smhd", "sthd", "hmhd", "nmhd", "gmhd"} {
		if b := src.path("mdia", "minf", typ); b != nil {
			parts.mediaHeaderRaw = b.raw()
			break
		}
	}
	if parts.mediaHeaderRaw == nil {
		parts.handler = "none" // an nmhd
	}
	return parts, nil
}

// trakParts is what a track contributes to its trak box besides the
// sample table: either a handler and a sample entry this package wrote,
// or the raw boxes of a copied track.
type trakParts struct {
	handler, handlerName string
	hdlrRaw              []byte
	mediaHeaderRaw       []byte
	entry                []byte // one sample entry, with header
	stsdRaw              []byte // a whole stsd box, with header
	width, height        uint32 // 16.16 fixed point
	volume               uint16
	alternateGroup       uint16
	language             uint16
}

// writeTrak assembles trak(tkhd, [edts], mdia(mdhd, hdlr, minf(media
// header, dinf, stbl))) around a finished sample table.
func writeTrak(w *writer, t *trackWriter, parts trakParts, tkhdDuration, mediaDuration uint64, edits []elstEntry, stbl []byte) {
	trak := w.start("trak")
	w.tkhd(t.id, tkhdDuration, parts.alternateGroup, parts.volume, parts.width, parts.height)
	if edits != nil {
		edts := w.start("edts")
		version := uint8(0)
		for _, e := range edits {
			if e.segmentDuration > math.MaxUint32 || e.mediaTime > math.MaxInt32 || e.mediaTime < math.MinInt32 {
				version = 1
			}
		}
		elst := w.startFull("elst", version, 0)
		w.u32(uint32(len(edits)))
		for _, e := range edits {
			if version == 1 {
				w.u64(e.segmentDuration)
				w.u64(uint64(e.mediaTime))
			} else {
				w.u32(uint32(e.segmentDuration))
				w.u32(uint32(int32(e.mediaTime)))
			}
			w.u16(uint16(e.rateInteger))
			w.u16(uint16(e.rateFraction))
		}
		w.end(elst)
		w.end(edts)
	}
	mdia := w.start("mdia")
	w.mdhd(t.timeScale, mediaDuration, parts.language)
	if parts.hdlrRaw != nil {
		w.bytes(parts.hdlrRaw)
	} else {
		w.hdlr(parts.handler, parts.handlerName)
	}
	minf := w.start("minf")
	if parts.mediaHeaderRaw != nil {
		w.bytes(parts.mediaHeaderRaw)
	} else {
		w.mediaHeader(parts.handler)
	}
	w.dinf()
	box := w.start("stbl")
	if parts.stsdRaw != nil {
		w.bytes(parts.stsdRaw)
	} else {
		stsd := w.startFull("stsd", 0, 0)
		w.u32(1)
		w.bytes(parts.entry)
		w.end(stsd)
	}
	w.bytes(stbl)
	w.end(box)
	w.end(minf)
	w.end(mdia)
	w.end(trak)
}

// finish normalises the timing of a track and builds its sample table.
// Decode times are shifted so that the first sample decodes at 0;
// composition offsets stay PTS-DTS. The presentation start (the smallest
// PTS, plus the encoder delay of an audio track) is returned so that an
// edit list can hide what lies before it, and origin is the time the
// writer of the packets gave that moment, for lining the tracks up.
func (t *trackWriter) finish() (stbl []byte, mediaDuration uint64, presStart, presEnd, origin int64, err error) {
	stbl, mediaDuration, presStart, presEnd, base, err := t.sampleTable()
	presStart += t.skip
	if presEnd < presStart {
		presEnd = presStart
	}
	return stbl, mediaDuration, presStart, presEnd, base + presStart, err
}

// sampleTable is finish without the encoder delay; base is the decode time
// of the first sample as written, which the table moves to 0.
func (t *trackWriter) sampleTable() (stbl []byte, mediaDuration uint64, presStart, presEnd, base int64, err error) {
	if len(t.samples) == 0 {
		return nil, 0, 0, 0, 0, fmt.Errorf("mp4: track %d has no samples", t.id)
	}
	n := len(t.samples)
	// Some encoders (VideoToolbox with B-frames) number decode times from
	// the first PTS, so a reordered picture can have DTS > PTS. MP4 needs
	// DTS <= PTS; shifting every DTS back by the largest lag keeps the gaps
	// (and so the durations) intact and the edit list below hides the
	// resulting start delay.
	var lag int64
	for _, s := range t.samples {
		if d := s.dts - s.pts; d > lag {
			lag = d
		}
	}
	for i := range t.samples {
		t.samples[i].dts -= lag
	}
	base = t.samples[0].dts
	// Durations: explicit when given (passthrough), otherwise the DTS gap to
	// the next sample; the last sample repeats the previous duration.
	for i := range t.samples {
		s := &t.samples[i]
		if s.dur != 0 {
			continue
		}
		switch {
		case i+1 < n:
			d := t.samples[i+1].dts - s.dts
			if d <= 0 || d > math.MaxUint32 {
				return nil, 0, 0, 0, 0, fmt.Errorf("mp4: track %d: decode time does not increase at sample %d", t.id, i)
			}
			s.dur = uint32(d)
		case i > 0:
			s.dur = t.samples[i-1].dur
		default:
			s.dur = 1
		}
	}
	var sttsCount, sttsDelta []uint32
	// Composition offsets as runs, like stts: a GOP pattern repeats a few
	// values, so the table stays small however long the recording is. The
	// runs are only started once a non-zero offset appears; a track without
	// B-frames gets no ctts box at all.
	var ctoCounts []uint32
	var ctoOffsets []int32
	var stss, sizes []uint32
	allSync := true
	presStart = t.samples[0].pts - base
	presEnd = presStart
	for i, s := range t.samples {
		dts := s.dts - base
		if k := len(sttsCount); k > 0 && sttsDelta[k-1] == s.dur {
			sttsCount[k-1]++
		} else {
			sttsCount = append(sttsCount, 1)
			sttsDelta = append(sttsDelta, s.dur)
		}
		cto := s.pts - s.dts
		if cto < 0 {
			return nil, 0, 0, 0, 0, fmt.Errorf("mp4: track %d: sample %d has PTS before DTS", t.id, i)
		}
		if cto > math.MaxInt32 {
			return nil, 0, 0, 0, 0, fmt.Errorf("mp4: track %d: sample %d composition offset exceeds the 32-bit field", t.id, i)
		}
		if ctoCounts == nil && cto != 0 && i > 0 {
			ctoCounts = append(ctoCounts, uint32(i))
			ctoOffsets = append(ctoOffsets, 0)
		}
		if ctoCounts != nil || cto != 0 {
			if k := len(ctoCounts); k > 0 && ctoOffsets[k-1] == int32(cto) {
				ctoCounts[k-1]++
			} else {
				ctoCounts = append(ctoCounts, 1)
				ctoOffsets = append(ctoOffsets, int32(cto))
			}
		}
		if s.sync {
			stss = append(stss, uint32(i+1))
		} else {
			allSync = false
		}
		sizes = append(sizes, s.size)
		if p := s.pts - base; p < presStart {
			presStart = p
		}
		if e := s.pts - base + int64(s.dur); e > presEnd {
			presEnd = e
		}
		mediaDuration = uint64(dts) + uint64(s.dur)
	}
	var w writer
	p := w.startFull("stts", 0, 0)
	w.u32(uint32(len(sttsCount)))
	for i := range sttsCount {
		w.u32(sttsCount[i])
		w.u32(sttsDelta[i])
	}
	w.end(p)
	if ctoCounts != nil {
		// Version 0 holds unsigned offsets, which these are (PTS >= DTS).
		p := w.startFull("ctts", 0, 0)
		w.u32(uint32(len(ctoCounts)))
		for i := range ctoCounts {
			w.u32(ctoCounts[i])
			w.u32(uint32(ctoOffsets[i]))
		}
		w.end(p)
	}
	if !allSync {
		p := w.startFull("stss", 0, 0)
		w.u32(uint32(len(stss)))
		for _, v := range stss {
			w.u32(v)
		}
		w.end(p)
	}
	type stscRun struct{ first, count uint32 }
	var runs []stscRun
	for i, cnt := range t.chunkN {
		if k := len(runs); k > 0 && runs[k-1].count == cnt {
			continue
		}
		runs = append(runs, stscRun{uint32(i + 1), cnt})
	}
	p = w.startFull("stsc", 0, 0)
	w.u32(uint32(len(runs)))
	for _, r := range runs {
		w.u32(r.first)
		w.u32(r.count)
		w.u32(1)
	}
	w.end(p)
	p = w.startFull("stsz", 0, 0)
	w.u32(0)
	w.u32(uint32(n))
	for _, v := range sizes {
		w.u32(v)
	}
	w.end(p)
	if t.m.pos < 1<<32 {
		p = w.startFull("stco", 0, 0)
		w.u32(uint32(len(t.chunkOff)))
		for _, o := range t.chunkOff {
			w.u32(uint32(o))
		}
	} else {
		p = w.startFull("co64", 0, 0)
		w.u32(uint32(len(t.chunkOff)))
		for _, o := range t.chunkOff {
			w.u64(o)
		}
	}
	w.end(p)
	stbl = w.b
	return stbl, mediaDuration, presStart, presEnd, base, nil
}

// rescaleEdits copies an edit list taken from a file whose movie time
// scale is src into the movie time scale of this writer and returns the
// copy with the sum of its segment durations, which is the track duration
// in the track header. Segment durations are rounded up like presDur in
// writeMoov: a player must not cut the last samples. The source box is
// left untouched because it still belongs to the demuxer. An unknown
// source time scale (0) is taken to be ours.
func rescaleEdits(src []elstEntry, srcTimeScale uint32) ([]elstEntry, uint64) {
	out := make([]elstEntry, len(src))
	var total uint64
	for i, e := range src {
		e.segmentDuration = rescaleCeil(e.segmentDuration, srcTimeScale, movieTimeScale)
		out[i] = e
		total += e.segmentDuration
	}
	return out, total
}

// rescaleCeil converts v from units of 1/from second to units of 1/to
// second, rounded up. The product is formed in 128 bits so that a hostile
// duration cannot wrap; a result beyond uint64 saturates.
func rescaleCeil(v uint64, from, to uint32) uint64 {
	if from == 0 || from == to {
		return v
	}
	hi, lo := bits.Mul64(v, uint64(to))
	lo, carry := bits.Add64(lo, uint64(from)-1, 0)
	hi += carry
	if hi >= uint64(from) {
		return math.MaxUint64
	}
	q, _ := bits.Div64(hi, lo, uint64(from))
	return q
}

// timeBetween returns the time from the moment a (in units of 1/as second)
// to the moment b (in units of 1/bs second) in units of 1/scale second,
// rounded towards zero. The moments may be far from zero (timestamps taken
// from a wall clock), so the products are not left to int64.
func timeBetween(a int64, as uint32, b int64, bs uint32, scale int64) *big.Int {
	x := new(big.Int).Mul(big.NewInt(b), big.NewInt(int64(as)))
	y := new(big.Int).Mul(big.NewInt(a), big.NewInt(int64(bs)))
	x.Sub(x, y)
	x.Mul(x, big.NewInt(scale))
	return x.Quo(x, new(big.Int).Mul(big.NewInt(int64(as)), big.NewInt(int64(bs))))
}

// Close finishes the mdat box, writes moov and closes the file when the
// Muxer was created with Create.
func (m *Muxer) Close() error {
	if m.closed {
		return nil
	}
	m.closed = true
	err := m.err
	if err == nil {
		err = m.writeMoov()
	}
	if m.closer != nil {
		if cerr := m.closer.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

// A partial write must include an error (the io.Writer contract); enforce
// it at the container boundary, where a broken writer would otherwise
// leave a file with wrong offsets.
type checkedWriteSeeker struct{ io.WriteSeeker }

func (w checkedWriteSeeker) Write(p []byte) (int, error) {
	n, err := w.WriteSeeker.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (m *Muxer) writeMoov() error {
	// Patch the mdat size.
	size := uint64(m.pos - m.mdat)
	var buf [8]byte
	for i := range buf {
		buf[i] = byte(size >> (56 - 8*i))
	}
	if _, err := m.w.Seek(m.mdat+8, io.SeekStart); err != nil {
		return err
	}
	if _, err := m.w.Write(buf[:]); err != nil {
		return err
	}
	if _, err := m.w.Seek(m.pos, io.SeekStart); err != nil {
		return err
	}

	type finished struct {
		t                  *trackWriter
		parts              trakParts
		stbl               []byte
		mediaDur           uint64
		presStart, presEnd int64
		origin             int64
	}
	var done []finished
	for _, t := range m.tracks {
		if len(t.samples) == 0 {
			continue // a track that never received a sample is dropped
		}
		stbl, mediaDur, presStart, presEnd, origin, err := t.finish()
		if err != nil {
			return err
		}
		parts, err := t.build(t)
		if err != nil {
			return err
		}
		done = append(done, finished{t: t, parts: parts, stbl: stbl, mediaDur: mediaDur, presStart: presStart, presEnd: presEnd, origin: origin})
	}
	if len(done) == 0 {
		return errors.New("mp4: no track received any sample")
	}
	// The tracks written from packets share a clock: the one that starts
	// first starts the movie and the others wait with an empty edit.
	// Copied tracks bring the edit list of their source instead.
	var first *finished
	for i := range done {
		f := &done[i]
		if !f.t.hasEdts && (first == nil || timeBetween(first.origin, first.t.timeScale, f.origin, f.t.timeScale, 1e9).Sign() < 0) {
			first = f
		}
	}
	var traks writer
	var movieDuration uint64
	for _, f := range done {
		t := f.t
		// Rounded up: a player that cuts the track at the end of the edit
		// must not lose the last samples to the coarser movie time scale
		// (the sample durations bound it exactly).
		presDur := (uint64(f.presEnd-f.presStart)*movieTimeScale + uint64(t.timeScale) - 1) / uint64(t.timeScale)
		tkhdDur := presDur
		var wait uint64
		if !t.hasEdts {
			wait = timeBetween(first.origin, first.t.timeScale, f.origin, t.timeScale, movieTimeScale).Uint64()
		}
		var edits []elstEntry
		switch {
		case t.hasEdts:
			edits, tkhdDur = rescaleEdits(t.edts, t.srcMovieTimeScale)
			if edits == nil {
				edits = []elstEntry{}
			}
		case f.presStart > 0 || wait > 0:
			// Hide what lies before the presentation: the decoder delay of
			// a B-frame stream (it starts at the first PTS, not at decode
			// time 0) and the delay of an audio encoder.
			if wait > 0 {
				edits = append(edits, elstEntry{segmentDuration: wait, mediaTime: -1, rateInteger: 1})
			}
			edits = append(edits, elstEntry{segmentDuration: presDur, mediaTime: f.presStart, rateInteger: 1})
			tkhdDur = wait + presDur
		}
		if tkhdDur > movieDuration {
			movieDuration = tkhdDur
		}
		writeTrak(&traks, t, f.parts, tkhdDur, f.mediaDur, edits, f.stbl)
	}
	var moov writer
	p := moov.start("moov")
	moov.mvhd(movieTimeScale, movieDuration, uint32(len(m.tracks)+1))
	moov.bytes(traks.b)
	moov.end(p)
	_, err := m.w.Write(moov.b)
	return err
}
