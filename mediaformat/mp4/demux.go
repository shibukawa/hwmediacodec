// Package mp4 reads and writes MP4 (and M4A and MOV) files, turning
// their samples into packets and back. It is deliberately small:
// progressive (non-fragmented) MP4 and MOV files with one H.264, HEVC or AV1
// video track, one AAC or Opus audio track and any number of other tracks
// that are copied through untouched, a progressive writer whose video
// and audio samples come straight from encoder packets, and a
// fragmented-MP4 segmenter for HLS. It reads and writes the ISOBMFF boxes
// itself and needs no other module.
package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/annexb"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/timescale"
)

// MaxSamples bounds the number of samples NewDemuxer indexes per track.
// The index costs 24 bytes per sample (plus the composition offsets and
// the sync sample table the file carries), and the sample count is a
// 32-bit field a hostile file fills freely: with a uniform sample size of
// 1 the count may be the whole mdat length, so without a limit a 100 MB
// file would cost 4 GB of memory. The default of 8 million samples is
// about 37 hours of 60 fps video or 47 hours of AAC at 48 kHz. A track
// with more samples fails NewDemuxer with an error naming this limit;
// raise it before opening a longer file.
var MaxSamples = 8_000_000

// Sample is one sample of a track: a video access unit (already converted
// to Annex-B for H.264 and HEVC, one temporal unit for AV1) or an untouched
// audio/subtitle sample. Times are in the track's time scale.
type Sample struct {
	Data     []byte
	DTS      int64
	PTS      int64
	Duration uint32
	Keyframe bool
}

// sampleInfo is the per-sample part of the index: 24 bytes. The duration
// is the gap to the next sample's decode time (the last sample's is kept
// on the Track) and the sync flag lives in the Track's sync sample index,
// so that a long file costs as little as possible per sample.
type sampleInfo struct {
	// offset counts from the first byte of the file, like the chunk
	// offsets in the file do; Demuxer.start maps it to the reader.
	offset uint64
	dts    int64
	size   uint32
	cto    int32
}

// Track is a track of a demuxed file. Audio and other non-video tracks are
// exposed as plain Tracks so that a transcoder can copy them to its output.
type Track struct {
	ID        uint32
	Handler   string // "vide", "soun", "subt", ...
	TimeScale uint32
	// MediaTimeOffset is the media time that lies at the start of the
	// presentation according to the track's edit list (0 without one):
	// sample PTS minus this offset is the time a player shows the sample
	// at. Encoders with B-frames give the first picture a PTS above its
	// DTS, and muxers hide that delay with an edit list; an audio track
	// starts behind its encoder's delay. A track that starts later than
	// the presentation (an empty edit in front) has the wait taken off, so
	// the offset can be negative.
	MediaTimeOffset int64
	trak            *box
	tkhd            tkhdBox
	mdhd            mdhdBox
	// edits is the track's edit list (nil without one).
	edits []elstEntry
	// entry is the first sample description.
	entry *sampleEntry

	d       *Demuxer
	samples []sampleInfo
	// lastDur is the duration of the last sample; every other sample's
	// duration is the decode-time gap to its successor.
	lastDur uint32
	// syncs lists the sync samples (0-based, ascending) when the track has
	// an stss box; allSync says that it has none, so every sample is one.
	syncs   []uint32
	allSync bool
	// presEnd is the end of the last presented sample in media time, from
	// which PresentationLength is answered without walking the samples.
	presEnd int64
	// movieTimeScale is the mvhd time scale of the source file (0 when
	// unknown), the unit of the edit list's segment durations.
	movieTimeScale uint32
	// editStart is the media time of the first edit that plays media,
	// without the wait of an empty edit in front of it.
	editStart int64
}

// VideoTrack is the decodable video track of a file.
type VideoTrack struct {
	Track
	Codec  mediaformat.Codec
	Width  int
	Height int

	nalLength int
	// paramSets are the parameter-set NAL units (without start codes) from
	// avcC/hvcC. They are prepended to every keyframe so that a decoder can
	// start at any sync sample.
	paramSets [][]byte
}

// Demuxer is an open MP4 file. Its tracks may be read from different
// goroutines (a player decodes pictures and sound side by side); the
// reads of the file itself take turns.
type Demuxer struct {
	rs     io.ReadSeeker
	closer io.Closer
	mvhd   *mvhdBox
	// mdats are the media data boxes of the file; every sample must lie
	// inside one.
	mdats []span
	// start is where the file begins in rs. The chunk offsets in the file
	// count from there, so every offset this package keeps is added to
	// start before a seek.
	start  int64
	video  *VideoTrack
	audio  *AudioTrack
	others []*Track
	mu     sync.Mutex // sample reads share the seek position of rs
}

// Open opens the file at path.
func Open(path string) (*Demuxer, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	d, err := NewDemuxer(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	d.closer = f
	return d, nil
}

// NewDemuxer parses the movie header of rs. Sample data is read on demand,
// so rs must stay open while the Demuxer is used. The file is taken to
// start at the current position of rs, which need not be 0.
func NewDemuxer(rs io.ReadSeeker) (*Demuxer, error) {
	start, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, fmt.Errorf("mp4: reader position: %w", err)
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, fmt.Errorf("mp4: reader size: %w", err)
	}
	if _, err := rs.Seek(start, io.SeekStart); err != nil {
		return nil, fmt.Errorf("mp4: restore reader position: %w", err)
	}
	if start < 0 || end < start {
		return nil, errors.New("mp4: reader position lies beyond its end")
	}
	// Everything below is in the file's own frame, where the first byte
	// of the file is 0; only the reader's end has to be moved into it.
	fileSize := uint64(end - start)
	spans, err := scanTopLevel(rs, start, fileSize)
	if err != nil {
		return nil, fmt.Errorf("mp4: parse: %w", err)
	}
	d := &Demuxer{rs: rs, start: start}
	var moov *box
	for _, sp := range spans {
		switch sp.typ {
		case "moof":
			return nil, errors.New("mp4: fragmented MP4 files are not supported by this demuxer")
		case "mdat":
			d.mdats = append(d.mdats, sp)
		case "moov":
			if moov != nil {
				continue
			}
			if sp.payloadSize > uint64(max(MaxMovieHeaderSize, 0)) {
				return nil, fmt.Errorf("mp4: movie header of %d bytes exceeds MaxMovieHeaderSize (%d)", sp.payloadSize, MaxMovieHeaderSize)
			}
			buf := make([]byte, sp.payloadSize)
			if _, err := rs.Seek(start+int64(sp.payloadOffset), io.SeekStart); err != nil {
				return nil, err
			}
			if _, err := io.ReadFull(rs, buf); err != nil {
				return nil, fmt.Errorf("mp4: read moov: %w", err)
			}
			children, err := parseBoxes(buf, 1)
			if err != nil {
				return nil, fmt.Errorf("mp4: parse: %w", err)
			}
			moov = &box{typ: "moov", payload: buf, children: children}
		}
	}
	if moov == nil || len(d.mdats) == 0 {
		return nil, errors.New("mp4: file has no moov or mdat box")
	}
	if moov.child("mvex") != nil {
		return nil, errors.New("mp4: fragmented MP4 files are not supported by this demuxer")
	}
	if b := moov.child("mvhd"); b != nil {
		m, err := parseMvhd(b)
		if err != nil {
			return nil, fmt.Errorf("mp4: mvhd: %w", err)
		}
		d.mvhd = &m
	}
	var traks []*box
	for _, c := range moov.children {
		if c.typ == "trak" {
			traks = append(traks, c)
		}
	}
	for _, trak := range traks {
		t, err := d.newTrack(trak)
		if err != nil {
			return nil, err
		}
		if t.Handler == "vide" && d.video == nil {
			v, err := d.newVideoTrack(t)
			if err != nil {
				return nil, err
			}
			if v != nil {
				d.video = v
				continue
			}
		}
		if t.Handler == "soun" && d.audio == nil {
			d.audio = d.newAudioTrack(t)
		}
		d.others = append(d.others, t)
	}
	return d, nil
}

// Close closes the file when the Demuxer was created with Open.
func (d *Demuxer) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closer != nil {
		err := d.closer.Close()
		d.closer = nil
		return err
	}
	return nil
}

// Video returns the decodable video track, or nil when the file has none
// that this package understands (H.264, HEVC, AV1).
func (d *Demuxer) Video() *VideoTrack { return d.video }

// Audio returns the first audio track this package describes (AAC or
// Opus), or nil when the file has none. The track is also one of Others,
// for copying it through instead of decoding it.
func (d *Demuxer) Audio() *AudioTrack { return d.audio }

// Others returns every track that is not the video track, in file order.
func (d *Demuxer) Others() []*Track { return d.others }

// MovieTimeScale is the time scale of the movie header: the unit of the
// movie duration and of the edit lists' segment durations. ffmpeg writes
// 1000, QuickTime and iPhone recordings 600. It is 0 when the file has no
// movie header.
func (d *Demuxer) MovieTimeScale() uint32 {
	if d.mvhd == nil {
		return 0
	}
	return d.mvhd.timeScale
}

// Duration is the movie duration from the movie header.
func (d *Demuxer) Duration() time.Duration {
	mvhd := d.mvhd
	if mvhd == nil || mvhd.timeScale == 0 {
		return 0
	}
	seconds, remainder := mvhd.duration/uint64(mvhd.timeScale), mvhd.duration%uint64(mvhd.timeScale)
	if seconds > math.MaxInt64/uint64(time.Second) {
		return time.Duration(math.MaxInt64)
	}
	ns := seconds*uint64(time.Second) + remainder*uint64(time.Second)/uint64(mvhd.timeScale)
	return time.Duration(min(ns, uint64(math.MaxInt64)))
}

// readAt fills buf with the sample data at off, an offset in the file's
// own frame.
func (d *Demuxer) readAt(off uint64, buf []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := d.rs.Seek(d.start+int64(off), io.SeekStart); err != nil {
		return err
	}
	_, err := io.ReadFull(d.rs, buf)
	return err
}

// inMdat reports whether size bytes at off (in the file's frame) lie
// inside one media data box.
func (d *Demuxer) inMdat(off, size uint64) bool {
	for _, m := range d.mdats {
		if off >= m.payloadOffset && off-m.payloadOffset <= m.payloadSize && size <= m.payloadSize-(off-m.payloadOffset) {
			return true
		}
	}
	return false
}

// mdatSize is the total size of the media data.
func (d *Demuxer) mdatSize() uint64 {
	var n uint64
	for _, m := range d.mdats {
		n += m.payloadSize
	}
	return n
}

func (d *Demuxer) newTrack(trak *box) (*Track, error) {
	tkhdBox, mdhdBox, hdlrBox := trak.child("tkhd"), trak.path("mdia", "mdhd"), trak.path("mdia", "hdlr")
	stbl := trak.path("mdia", "minf", "stbl")
	if tkhdBox == nil || mdhdBox == nil || hdlrBox == nil || stbl == nil {
		return nil, errors.New("mp4: track is missing mandatory boxes")
	}
	tkhd, err := parseTkhd(tkhdBox)
	if err != nil {
		return nil, fmt.Errorf("mp4: tkhd: %w", err)
	}
	mdhd, err := parseMdhd(mdhdBox)
	if err != nil {
		return nil, fmt.Errorf("mp4: mdhd: %w", err)
	}
	handler, err := parseHdlr(hdlrBox)
	if err != nil {
		return nil, fmt.Errorf("mp4: hdlr: %w", err)
	}
	t := &Track{
		ID:             tkhd.trackID,
		Handler:        handler,
		TimeScale:      mdhd.timeScale,
		trak:           trak,
		tkhd:           tkhd,
		mdhd:           mdhd,
		d:              d,
		movieTimeScale: d.MovieTimeScale(),
	}
	if t.TimeScale == 0 || t.TimeScale > math.MaxInt32 {
		return nil, fmt.Errorf("mp4: track %d has an unsupported time scale %d", t.ID, t.TimeScale)
	}
	if elst := trak.path("edts", "elst"); elst != nil {
		entries, err := parseElst(elst)
		if err != nil {
			return nil, fmt.Errorf("mp4: track %d elst: %w", t.ID, err)
		}
		t.edits = entries
		// Empty edits in front make the track start later; the first
		// edit with media says where in the media it starts.
		var wait uint64
		for _, e := range entries {
			if e.mediaTime >= 0 {
				t.editStart = e.mediaTime
				break
			}
			wait += e.segmentDuration
		}
		t.MediaTimeOffset = t.editStart
		if wait > 0 && wait <= math.MaxInt64 && t.movieTimeScale > 0 {
			w := timescale.Trunc(int64(wait), int64(t.movieTimeScale), int64(t.TimeScale))
			if t.MediaTimeOffset >= math.MinInt64+w {
				t.MediaTimeOffset -= w
			}
		}
	}
	if stsd := stbl.child("stsd"); stsd != nil {
		// An entry this package cannot read leaves the track a plain
		// one: it is still copied through.
		t.entry, _ = parseStsd(stsd)
	}
	st, err := parseSampleTable(stbl)
	if err != nil {
		return nil, fmt.Errorf("mp4: track %d has an %w", t.ID, err)
	}
	n := st.sampleCount
	var timedSamples, timedDuration uint64
	for i, count := range st.sttsCount {
		timedSamples += uint64(count)
		duration := uint64(count) * uint64(st.sttsDelta[i])
		if duration > math.MaxInt64-timedDuration {
			return nil, fmt.Errorf("mp4: track %d decoding duration overflows", t.ID)
		}
		timedDuration += duration
	}
	if timedSamples != uint64(n) {
		return nil, fmt.Errorf("mp4: track %d: time table covers %d of %d samples", t.ID, timedSamples, n)
	}
	// Even a uniform-size stsz stores n in four bytes. Verify that its
	// samples fit in the actual media data, and that the index they need
	// is one this process is willing to hold, before allocating it.
	mdatSize := d.mdatSize()
	if MaxSamples < 0 || uint64(n) > uint64(MaxSamples) {
		return nil, fmt.Errorf("mp4: track %d has %d samples, more than MaxSamples (%d)", t.ID, n, MaxSamples)
	}
	if st.uniformSize > 0 && uint64(n)*uint64(st.uniformSize) > mdatSize {
		return nil, fmt.Errorf("mp4: track %d sample sizes exceed the media data", t.ID)
	}
	t.samples = make([]sampleInfo, n)
	for i := range t.samples {
		t.samples[i].size = st.sampleSize(i)
	}

	// Decode times from stts. Durations are the gaps between them; only
	// the last one has to be remembered.
	var dts int64
	idx := 0
	for i := range st.sttsCount {
		for c := uint32(0); c < st.sttsCount[i] && idx < int(n); c++ {
			t.samples[idx].dts = dts
			dts += int64(st.sttsDelta[i])
			idx++
		}
		if st.sttsCount[i] > 0 {
			t.lastDur = st.sttsDelta[i]
		}
	}
	if st.cttsCount != nil {
		idx := 0
		for i, count := range st.cttsCount {
			if uint64(count) > uint64(int(n)-idx) {
				return nil, fmt.Errorf("mp4: track %d ctts: covers more than the %d samples", t.ID, n)
			}
			for c := uint32(0); c < count; c++ {
				t.samples[idx].cto = st.cttsOffset[i]
				idx++
			}
		}
	}
	for i := range t.samples {
		if e := t.samples[i].dts + int64(t.samples[i].cto) + int64(t.dur(i)); e > t.presEnd {
			t.presEnd = e
		}
	}
	// An edit list may end the presentation before the last sample does:
	// encoders pad the last audio packet and ffmpeg records where the
	// recording ends in the segment duration of the edit.
	if end, ok := t.editEnd(); ok && end < t.presEnd {
		t.presEnd = end
	}
	// Sync samples: an ascending index for binary search. The file's list
	// should already be ascending, but a wrong one must not break seeking.
	if !st.hasStss {
		t.allSync = true
	} else {
		t.syncs = make([]uint32, 0, len(st.stss))
		for _, nr := range st.stss {
			if nr >= 1 && nr <= n {
				t.syncs = append(t.syncs, nr-1)
			}
		}
		slices.Sort(t.syncs)
		t.syncs = slices.Compact(t.syncs)
	}
	// File offsets from stsc + stco/co64.
	chunkOffsets := st.chunkOffsets
	sample := 0
	entries := st.stsc
	for ei, e := range entries {
		if e.firstChunk == 0 || e.samplesPerChunk == 0 || (ei == 0 && e.firstChunk != 1) ||
			(ei > 0 && e.firstChunk <= entries[ei-1].firstChunk) || uint64(e.firstChunk) > uint64(len(chunkOffsets)) {
			return nil, fmt.Errorf("mp4: track %d has an invalid chunk table entry %d", t.ID, ei+1)
		}
	}
	// The chunk offsets and the mdat positions both count from the first
	// byte of the file, so they compare directly.
	for ei, e := range entries {
		last := uint32(len(chunkOffsets))
		if ei+1 < len(entries) {
			last = entries[ei+1].firstChunk - 1
		}
		for chunk := e.firstChunk; chunk <= last; chunk++ {
			if int(chunk) > len(chunkOffsets) {
				break
			}
			off := chunkOffsets[chunk-1]
			for s := uint32(0); s < e.samplesPerChunk && sample < int(n); s++ {
				if !d.inMdat(off, uint64(t.samples[sample].size)) {
					return nil, fmt.Errorf("mp4: track %d sample %d is outside the media data", t.ID, sample)
				}
				t.samples[sample].offset = off
				off += uint64(t.samples[sample].size)
				sample++
			}
		}
	}
	if sample != int(n) {
		return nil, fmt.Errorf("mp4: track %d: chunk table covers %d of %d samples", t.ID, sample, n)
	}
	return t, nil
}

func (d *Demuxer) newVideoTrack(t *Track) (*VideoTrack, error) {
	e := t.entry
	if e == nil {
		return nil, nil
	}
	v := &VideoTrack{Track: *t, Width: int(e.width), Height: int(e.height)}
	switch e.typ {
	case "avc1", "avc3":
		b := e.child("avcC")
		if b == nil {
			return nil, errors.New("mp4: avc1 sample entry without avcC")
		}
		c, err := parseAvcC(b.payload)
		if err != nil {
			return nil, fmt.Errorf("mp4: %w", err)
		}
		v.Codec = mediaformat.H264
		v.nalLength, v.paramSets = c.lengthSize, c.paramSets
	case "hvc1", "hev1":
		b := e.child("hvcC")
		if b == nil {
			return nil, errors.New("mp4: hvc1 sample entry without hvcC")
		}
		c, err := parseHvcC(b.payload)
		if err != nil {
			return nil, fmt.Errorf("mp4: %w", err)
		}
		v.Codec = mediaformat.HEVC
		v.nalLength, v.paramSets = c.lengthSize, c.paramSets
	case "av01":
		v.Codec = mediaformat.AV1
	default:
		return nil, nil
	}
	return v, nil
}

// editEnd is the media time at which the edit list ends the
// presentation, for the usual list of one edit with media (behind any
// number of empty ones) whose segment duration is given in a known movie
// time scale.
func (t *Track) editEnd() (int64, bool) {
	var media *elstEntry
	for i := range t.edits {
		e := &t.edits[i]
		if e.mediaTime < 0 {
			continue
		}
		if media != nil {
			return 0, false // several media edits: a real edit, not a trim
		}
		media = e
	}
	if media == nil || media.segmentDuration == 0 || t.movieTimeScale == 0 || media.segmentDuration > math.MaxInt64 {
		return 0, false
	}
	d := timescale.Rescale(int64(media.segmentDuration), int64(t.movieTimeScale), int64(t.TimeScale))
	if media.mediaTime > math.MaxInt64-d {
		return 0, false
	}
	return media.mediaTime + d, true
}

// dur is the duration of sample i: the decode-time gap to the next sample,
// or the last stts delta for the last sample.
func (t *Track) dur(i int) uint32 {
	if i+1 < len(t.samples) {
		return uint32(t.samples[i+1].dts - t.samples[i].dts)
	}
	return t.lastDur
}

// isSync reports whether sample i is a sync sample.
func (t *Track) isSync(i int) bool {
	if t.allSync {
		return true
	}
	_, found := slices.BinarySearch(t.syncs, uint32(i))
	return found
}

// syncCount is the number of sync samples and syncAt the index of the k-th
// of them, both over the sync sample index or, without an stss box, over
// every sample.
func (t *Track) syncCount() int {
	if t.allSync {
		return len(t.samples)
	}
	return len(t.syncs)
}

func (t *Track) syncAt(k int) int {
	if t.allSync {
		return k
	}
	return int(t.syncs[k])
}

// SampleCount is the number of samples in the track.
func (t *Track) SampleCount() int { return len(t.samples) }

// Duration is the track duration in its time scale.
func (t *Track) Duration() int64 {
	if len(t.samples) == 0 {
		return 0
	}
	return t.samples[len(t.samples)-1].dts + int64(t.lastDur)
}

// PresentationLength is the length of the track as a player sees it: the
// end of the last presented sample minus the edit-list offset.
func (t *Track) PresentationLength() time.Duration {
	if d := t.PresentationTime(t.presEnd); d > 0 {
		return d
	}
	return 0
}

// TimeOf converts a track time to a duration.
func (t *Track) TimeOf(ts int64) time.Duration {
	return time.Duration(timescale.Trunc(ts, int64(t.TimeScale), int64(time.Second)))
}

// PresentationTime is the moment a player shows a sample with the given
// PTS: TimeOf(pts) minus the edit-list offset.
func (t *Track) PresentationTime(pts int64) time.Duration {
	return t.TimeOf(pts - t.MediaTimeOffset)
}

// Sample reads sample i (0-based) as stored in the file.
func (t *Track) Sample(i int) (Sample, error) {
	if i < 0 || i >= len(t.samples) {
		return Sample{}, fmt.Errorf("mp4: sample %d out of range [0, %d)", i, len(t.samples))
	}
	s := t.samples[i]
	data := make([]byte, s.size)
	if err := t.d.readAt(s.offset, data); err != nil {
		return Sample{}, fmt.Errorf("mp4: read sample %d: %w", i, err)
	}
	return Sample{Data: data, DTS: s.dts, PTS: s.dts + int64(s.cto), Duration: t.dur(i), Keyframe: t.isSync(i)}, nil
}

// Info returns the timing of sample i without reading its data. An index
// outside [0, SampleCount()) gives zero values, where Sample returns an
// error: Info is the cheap call in the inner loop of a copy, and a wrong
// index there is the caller's own bug, which the Sample call that follows
// reports.
func (t *Track) Info(i int) (dts, pts int64, keyframe bool) {
	if i < 0 || i >= len(t.samples) {
		return 0, 0, false
	}
	s := t.samples[i]
	return s.dts, s.dts + int64(s.cto), t.isSync(i)
}

// FrameRate is the average frame rate of the track.
func (v *VideoTrack) FrameRate() float64 {
	d := v.Duration()
	if d == 0 {
		return 0
	}
	return float64(len(v.samples)) * float64(v.TimeScale) / float64(d)
}

// Keyframes lists the indexes of the sync samples.
func (v *VideoTrack) Keyframes() []int {
	out := make([]int, v.syncCount())
	for k := range out {
		out[k] = v.syncAt(k)
	}
	return out
}

// KeyframeAtOrBefore returns the index of the last sync sample whose
// presentation time is not after t, or the first sync sample when t lies
// before it (-1 without any). Sync samples are presented in decode order,
// so the search is a binary one over the sync sample index.
func (v *VideoTrack) KeyframeAtOrBefore(t time.Duration) int {
	n := v.syncCount()
	if n == 0 {
		return -1
	}
	k := sort.Search(n, func(k int) bool {
		s := v.samples[v.syncAt(k)]
		return v.PresentationTime(s.dts+int64(s.cto)) > t
	})
	return v.syncAt(max(k-1, 0))
}

// AccessUnit reads sample i and returns it in the form a decoder takes:
// an Annex-B access unit with the parameter sets in front of keyframes for
// H.264 and HEVC, or the temporal unit as stored for AV1.
//
// The sample is read straight into the buffer that is returned and, with
// the usual 4-byte NAL unit lengths, the length prefixes are overwritten
// with start codes of the same size, so a call costs one allocation.
func (v *VideoTrack) AccessUnit(i int) (Sample, error) {
	if v.Codec == mediaformat.AV1 {
		return v.Sample(i)
	}
	if i < 0 || i >= len(v.samples) {
		return Sample{}, fmt.Errorf("mp4: sample %d out of range [0, %d)", i, len(v.samples))
	}
	s := v.samples[i]
	sync := v.isSync(i)
	head := 0
	if sync {
		for _, ps := range v.paramSets {
			head += 4 + len(ps)
		}
	}
	buf := make([]byte, head+int(s.size))
	if sync {
		pos := 0
		for _, ps := range v.paramSets {
			pos += copy(buf[pos:], []byte{0, 0, 0, 1})
			pos += copy(buf[pos:], ps)
		}
	}
	if err := v.d.readAt(s.offset, buf[head:]); err != nil {
		return Sample{}, fmt.Errorf("mp4: read sample %d: %w", i, err)
	}
	out := buf
	if v.nalLength == 4 {
		n, err := startCodesInPlace(buf[head:])
		if err != nil {
			return Sample{}, fmt.Errorf("mp4: sample %d: %w", i, err)
		}
		out = buf[:head+n]
	} else {
		// Shorter length fields grow when they become start codes, so this
		// (rare: hvcC with lengthSizeMinusOne below 3) form needs a second
		// buffer. It must not share buf: AppendUnit would write over the
		// sample bytes it is still reading.
		var err error
		if out, err = annexb.FromLengthPrefixed(slices.Clone(buf[:head]), buf[head:], v.nalLength); err != nil {
			return Sample{}, fmt.Errorf("mp4: sample %d: %w", i, err)
		}
	}
	return Sample{Data: out, DTS: s.dts, PTS: s.dts + int64(s.cto), Duration: v.dur(i), Keyframe: sync}, nil
}

// startCodesInPlace rewrites the 4-byte NAL unit length prefixes of an MP4
// sample into Annex-B start codes and returns how many bytes of the sample
// the NAL units cover (trailing bytes too short for a length field are
// left out, as annexb.FromLengthPrefixed leaves them out). A length of 0
// or one that runs past the sample is an error, so a corrupt sample
// cannot make a decoder read start codes out of picture data.
func startCodesInPlace(sample []byte) (int, error) {
	pos := 0
	for len(sample)-pos >= 4 {
		n := uint64(binary.BigEndian.Uint32(sample[pos:]))
		if n == 0 || n > uint64(len(sample)-pos-4) {
			return 0, fmt.Errorf("NAL unit length %d out of range", n)
		}
		sample[pos], sample[pos+1], sample[pos+2], sample[pos+3] = 0, 0, 0, 1
		pos += 4 + int(n)
	}
	return pos, nil
}

// Packet returns AccessUnit(i) as a decoder packet.
func (v *VideoTrack) Packet(i int) (mediaformat.Packet, error) {
	s, err := v.AccessUnit(i)
	if err != nil {
		return mediaformat.Packet{}, err
	}
	return mediaformat.Packet{Data: s.Data, PTS: s.PTS, DTS: s.DTS, Keyframe: s.Keyframe}, nil
}
