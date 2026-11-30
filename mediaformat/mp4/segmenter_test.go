package mp4_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/fftest"
	"github.com/shibukawa/hwmediacodec/mediaformat/mp4"
)

// segmentSource feeds the access units of an ffmpeg-made file (no
// B-frames, keyframe every 10 frames at 30 fps) through a Segmenter, so
// the segmenter is tested without a hardware encoder.
func segmentSource(t *testing.T, dir string, c mediaformat.Codec, target time.Duration) (src string, init []byte, segs []mp4.Segment) {
	t.Helper()
	src = fftest.GenerateMP4(t, dir, fftest.MP4Options{Codec: c, Width: 160, Height: 120, Frames: 90, BFrames: 0, GOP: 10})
	d, err := mp4.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	v := d.Video()
	seg, err := mp4.NewSegmenter(c, v.TimeScale, target,
		func(b []byte) error { init = b; return nil },
		func(s mp4.Segment) error { segs = append(segs, s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	for i := range v.SampleCount() {
		p, err := v.Packet(i)
		if err != nil {
			t.Fatal(err)
		}
		if err := seg.WritePacket(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := seg.Close(); err != nil {
		t.Fatal(err)
	}
	return src, init, segs
}

func TestSegmenter(t *testing.T) {
	fftest.RequireFFmpeg(t)
	for _, c := range []mediaformat.Codec{mediaformat.H264, mediaformat.HEVC} {
		t.Run(c, func(t *testing.T) {
			dir := t.TempDir()
			src, init, segs := segmentSource(t, dir, c, time.Second)
			if init == nil {
				t.Fatal("no init segment")
			}
			// Keyframes every 1/3 s and a 1 s target give three 1 s segments.
			if len(segs) != 3 {
				t.Fatalf("%d segments, want 3", len(segs))
			}
			for i, s := range segs {
				if s.Seq != i+1 {
					t.Errorf("segment %d has seq %d", i, s.Seq)
				}
				if d := s.Duration; d < 990*time.Millisecond || d > 1010*time.Millisecond {
					t.Errorf("segment %d lasts %v, want 1 s", i, d)
				}
				if s.Start != time.Duration(i)*time.Second {
					t.Errorf("segment %d starts at %v", i, s.Start)
				}
				// Each segment is one fragment of 30 samples starting with a
				// sync sample and decode times continuing from the previous.
				frag, err := mp4.ParseSegment(s.Data)
				if err != nil {
					t.Fatalf("segment %d: %v", i, err)
				}
				if len(frag.Flags) != 30 {
					t.Errorf("segment %d has %d samples", i, len(frag.Flags))
				}
				if !mp4.IsSyncFlags(frag.Flags[0]) || mp4.IsSyncFlags(frag.Flags[1]) {
					t.Errorf("segment %d: sample flags %x %x", i, frag.Flags[0], frag.Flags[1])
				}
				if got, want := frag.BaseDecodeTime, uint64(i)*30*512; got != want {
					t.Errorf("segment %d decodes from %d, want %d", i, got, want)
				}
			}
			// init + all segments is a complete fragmented MP4 that decodes to
			// the same pictures as the source.
			all := filepath.Join(dir, "all.mp4")
			var data []byte
			data = append(data, init...)
			for _, s := range segs {
				data = append(data, s.Data...)
			}
			if err := os.WriteFile(all, data, 0o644); err != nil {
				t.Fatal(err)
			}
			fftest.CheckDecodes(t, all)
			if got, want := fftest.FrameMD5(t, all, ""), fftest.FrameMD5(t, src, ""); !slices.Equal(got, want) {
				t.Errorf("segments decode differently from the source (%d vs %d frames)", len(got), len(want))
			}
			if vs := fftest.VideoStream(t, all); vs.CodecName != c || vs.Width != 160 {
				t.Errorf("stream is %s %dx%d", vs.CodecName, vs.Width, vs.Height)
			}
		})
	}
}

func TestSegmenterShortTarget(t *testing.T) {
	fftest.RequireFFmpeg(t)
	// A target shorter than the keyframe interval cuts at every keyframe.
	_, _, segs := segmentSource(t, t.TempDir(), mediaformat.H264, 100*time.Millisecond)
	if len(segs) != 9 {
		t.Fatalf("%d segments, want 9 (one per keyframe)", len(segs))
	}
	for _, s := range segs {
		if d := s.Duration; d < 330*time.Millisecond || d > 336*time.Millisecond {
			t.Errorf("segment %d lasts %v", s.Seq, d)
		}
	}
}

// TestSegmenterRejectsOverdueKeyframe feeds a stream with a single
// keyframe: the segmenter must give up once the samples it holds back
// span four times the target, instead of buffering the stream for ever.
func TestSegmenterRejectsOverdueKeyframe(t *testing.T) {
	fftest.RequireFFmpeg(t)
	src := fftest.GenerateMP4(t, t.TempDir(), fftest.MP4Options{Codec: mediaformat.H264, Width: 160, Height: 120, Frames: 90, BFrames: 0, GOP: 1000})
	d, err := mp4.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	v := d.Video()
	if len(v.Keyframes()) != 1 {
		t.Fatalf("%d keyframes, want 1", len(v.Keyframes()))
	}
	var segs int
	seg, err := mp4.NewSegmenter(mediaformat.H264, v.TimeScale, 100*time.Millisecond, nil, func(mp4.Segment) error { segs++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	failedAt := -1
	for i := range v.SampleCount() {
		p, err := v.Packet(i)
		if err != nil {
			t.Fatal(err)
		}
		if err := seg.WritePacket(p); err != nil {
			if !strings.Contains(err.Error(), "keyframe") {
				t.Fatalf("packet %d: %v", i, err)
			}
			failedAt = i
			break
		}
	}
	// Four times 100 ms at 30 fps is 12 frames; the 14th packet (index
	// 13, 433 ms after the first) is the first beyond it.
	if failedAt != 13 {
		t.Errorf("WritePacket failed at packet %d, want 13", failedAt)
	}
	if segs != 0 {
		t.Errorf("%d segments emitted without a second keyframe", segs)
	}
}

// TestSegmenterRejectsOversizedSegment lowers MaxSegmentBytes so that the
// byte bound trips before the time bound does.
func TestSegmenterRejectsOversizedSegment(t *testing.T) {
	fftest.RequireFFmpeg(t)
	defer func(n int) { mp4.MaxSegmentBytes = n }(mp4.MaxSegmentBytes)
	mp4.MaxSegmentBytes = 1
	src := fftest.GenerateMP4(t, t.TempDir(), fftest.MP4Options{Codec: mediaformat.H264, Width: 160, Height: 120, Frames: 30, BFrames: 0, GOP: 10})
	d, err := mp4.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	v := d.Video()
	seg, err := mp4.NewSegmenter(mediaformat.H264, v.TimeScale, time.Second, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The first packet opens the segment whatever its size; the second
	// would take the segment over the limit.
	for i := range 2 {
		p, err := v.Packet(i)
		if err != nil {
			t.Fatal(err)
		}
		err = seg.WritePacket(p)
		if i == 0 && err != nil {
			t.Fatalf("first packet: %v", err)
		}
		if i == 1 && (err == nil || !strings.Contains(err.Error(), "MaxSegmentBytes")) {
			t.Fatalf("second packet: %v, want the MaxSegmentBytes error", err)
		}
	}
}
