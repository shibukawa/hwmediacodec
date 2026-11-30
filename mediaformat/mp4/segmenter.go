package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/timescale"
)

// MaxSegmentBytes bounds the sample data a Segmenter holds back for the
// segment it is building. A segment closes at a keyframe, so a stream
// without keyframes would otherwise grow in memory without end; the time
// bound in WritePacket (four times the target) catches that when the
// timestamps advance, and this catches it when they barely do. The
// default of 256 MiB is far above any real segment (a 50 Mbit/s stream
// fills it in 40 s).
var MaxSegmentBytes = 256 << 20

// Segment is one fragmented-MP4 media segment (styp + moof + mdat) that
// starts with a keyframe.
type Segment struct {
	Seq      int
	Data     []byte
	Start    time.Duration // presentation time of the first sample
	Duration time.Duration
}

// Segmenter turns a live stream of encoder packets into CMAF/fMP4
// segments for HLS (or DASH, or a MediaSource buffer). The init segment
// (ftyp + moov) is produced once the first keyframe has delivered the
// parameter sets; a media segment is closed at the first keyframe after
// Target has elapsed, so the encoder's keyframe interval decides the real
// segment length. B-frames are not supported here: every sample's PTS
// must equal its DTS.
type Segmenter struct {
	ps        paramSets
	timeScale uint32
	target    time.Duration
	onInit    func([]byte) error
	onSegment func(Segment) error

	initDone bool
	seq      int
	base     int64 // DTS of the first sample, so decode times start at 0
	pending  []pendingSample
	// pendingBytes is the sample data in pending, checked against
	// MaxSegmentBytes.
	pendingBytes int
	lastDur      int64
	closed       bool
}

type pendingSample struct {
	data []byte
	dts  int64
	pts  int64
	sync bool
}

// NewSegmenter creates a segmenter for H.264 or HEVC packets whose PTS
// and DTS are in timeScale units. onInit receives the init segment once,
// onSegment every media segment in order.
//
// Segments close only at keyframes, so the encoder's keyframe interval
// must not exceed target by much: when the samples held back span more
// than four times target without a keyframe arriving, or more than
// MaxSegmentBytes, WritePacket returns an error instead of holding on to
// the whole stream (an encoder with its keyframe interval set to 0, or a
// stream that lost its IDR pictures, would otherwise exhaust memory).
func NewSegmenter(c mediaformat.Codec, timeScale uint32, target time.Duration, onInit func([]byte) error, onSegment func(Segment) error) (*Segmenter, error) {
	if c != mediaformat.H264 && c != mediaformat.HEVC {
		return nil, fmt.Errorf("mp4: cannot segment %s", c)
	}
	if timeScale == 0 || target <= 0 {
		return nil, errors.New("mp4: segmenter needs a time scale and a target duration")
	}
	return &Segmenter{ps: paramSets{codec: c}, timeScale: timeScale, target: target, onInit: onInit, onSegment: onSegment}, nil
}

// WritePacket adds one Annex-B access unit.
func (s *Segmenter) WritePacket(p mediaformat.Packet) error {
	if s.closed {
		return errors.New("mp4: segmenter is closed")
	}
	data, sync, err := s.ps.sample(p)
	if err != nil {
		return err
	}
	if data == nil {
		return nil
	}
	if p.PTS != p.DTS {
		return errors.New("mp4: the segmenter needs PTS == DTS (encode without B-frames)")
	}
	if !s.initDone {
		if !sync {
			return nil // wait for the first keyframe
		}
		if err := s.writeInit(); err != nil {
			return err
		}
		s.base = p.DTS
	}
	if sync && len(s.pending) > 0 {
		first := s.pending[0]
		if s.toDuration(p.PTS-first.pts) >= s.target {
			if err := s.emit(p.DTS); err != nil {
				return err
			}
		}
	}
	if len(s.pending) > 0 && p.DTS <= s.pending[len(s.pending)-1].dts {
		return fmt.Errorf("mp4: decode time %d does not increase", p.DTS)
	}
	// A segment that cannot close is a stream without keyframes: report it
	// instead of buffering until memory runs out (see NewSegmenter).
	if len(s.pending) > 0 {
		limit := time.Duration(math.MaxInt64)
		if s.target <= limit/4 {
			limit = 4 * s.target
		}
		if held := s.toDuration(p.PTS - s.pending[0].pts); held > limit {
			return fmt.Errorf("mp4: segmenter: no keyframe for %v, more than four times the %v target; the encoder must emit keyframes at least that often", held, s.target)
		}
		if len(data) > MaxSegmentBytes-s.pendingBytes {
			return fmt.Errorf("mp4: segmenter: %d bytes without a keyframe exceed MaxSegmentBytes (%d)", s.pendingBytes+len(data), MaxSegmentBytes)
		}
	}
	s.pending = append(s.pending, pendingSample{data: data, dts: p.DTS, pts: p.PTS, sync: sync})
	s.pendingBytes += len(data)
	return nil
}

func (s *Segmenter) toDuration(ts int64) time.Duration {
	return time.Duration(timescale.Trunc(ts, int64(s.timeScale), int64(time.Second)))
}

// Sample flags of a track fragment run (ISO/IEC 14496-12 section
// 8.8.3.1): a sync sample depends on no other, a non-sync sample does and
// is marked as such.
const (
	syncSampleFlags    = 0x02000000
	nonSyncSampleFlags = 0x01010000
)

func (s *Segmenter) writeInit() error {
	entry, width, height, err := s.ps.sampleEntry()
	if err != nil {
		return err
	}
	var w writer
	w.ftyp("ftyp", "iso6", 0, "iso6", "cmfc", "mp41")
	moov := w.start("moov")
	w.mvhd(1000, 0, 2)
	t := &trackWriter{id: 1, timeScale: s.timeScale}
	var stbl writer
	for _, typ := range []string{"stts", "stsc", "stsz", "stco"} {
		p := stbl.startFull(typ, 0, 0)
		if typ == "stsz" {
			stbl.u32(0)
		}
		stbl.u32(0)
		stbl.end(p)
	}
	parts := trakParts{handler: "vide", handlerName: "VideoHandler", entry: entry, width: uint32(width) << 16, height: uint32(height) << 16, language: packLanguage("und")}
	writeTrak(&w, t, parts, 0, 0, nil, stbl.b)
	mvex := w.start("mvex")
	trex := w.startFull("trex", 0, 0)
	w.u32(1) // track ID
	w.u32(1) // default sample description index
	w.u32(0) // default duration
	w.u32(0) // default size
	w.u32(0) // default flags
	w.end(trex)
	w.end(mvex)
	w.end(moov)
	s.initDone = true
	if s.onInit != nil {
		return s.onInit(w.b)
	}
	return nil
}

// emit closes the pending samples into a segment. nextDTS is the decode
// time of the sample that follows (it gives the last sample its duration)
// or -1 at the end of the stream.
func (s *Segmenter) emit(nextDTS int64) error {
	n := len(s.pending)
	if n == 0 {
		return nil
	}
	s.seq++
	type run struct {
		dur, size, flags uint32
	}
	runs := make([]run, n)
	var total int64
	var mdatSize int
	for i, ps := range s.pending {
		var dur int64
		switch {
		case i+1 < n:
			dur = s.pending[i+1].dts - ps.dts
		case nextDTS >= 0:
			dur = nextDTS - ps.dts
		default:
			dur = s.lastDur
		}
		if dur <= 0 {
			dur = 1
		}
		if dur > math.MaxUint32 {
			return errors.New("mp4: segment sample duration exceeds the 32-bit field")
		}
		s.lastDur = dur
		total += dur
		flags := uint32(nonSyncSampleFlags)
		if ps.sync {
			flags = syncSampleFlags
		}
		runs[i] = run{uint32(dur), uint32(len(ps.data)), flags}
		mdatSize += len(ps.data)
	}
	if uint64(mdatSize)+8 > math.MaxUint32 {
		return errors.New("mp4: segment exceeds 4 GiB")
	}
	var w writer
	w.ftyp("styp", "msdh", 0, "msdh", "msix")
	moof := w.start("moof")
	mfhd := w.startFull("mfhd", 0, 0)
	w.u32(uint32(s.seq))
	w.end(mfhd)
	traf := w.start("traf")
	tfhd := w.startFull("tfhd", 0, 0x020000) // default-base-is-moof
	w.u32(1)
	w.end(tfhd)
	tfdt := w.startFull("tfdt", 1, 0)
	w.u64(uint64(s.pending[0].dts - s.base))
	w.end(tfdt)
	// data-offset, sample-duration, sample-size and sample-flags present.
	trun := w.startFull("trun", 0, 0x000701)
	w.u32(uint32(n))
	dataOffset := len(w.b)
	w.u32(0) // patched below
	for _, r := range runs {
		w.u32(r.dur)
		w.u32(r.size)
		w.u32(r.flags)
	}
	w.end(trun)
	w.end(traf)
	w.end(moof)
	// The data offset counts from the moof box to the first sample.
	binary.BigEndian.PutUint32(w.b[dataOffset:], uint32(len(w.b)-moof+8))
	w.u32(uint32(mdatSize + 8))
	w.bytes([]byte("mdat"))
	for _, ps := range s.pending {
		w.bytes(ps.data)
	}
	buf := w
	out := Segment{Seq: s.seq, Data: buf.b, Start: s.toDuration(s.pending[0].pts - s.base), Duration: s.toDuration(total)}
	// pending's backing array survives between segments: clear pointers to
	// encoded packets so a short later segment does not retain old frames.
	clear(s.pending)
	s.pending = s.pending[:0]
	s.pendingBytes = 0
	if s.onSegment != nil {
		return s.onSegment(out)
	}
	return nil
}

// Close emits the last, possibly short, segment.
func (s *Segmenter) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	return s.emit(-1)
}
