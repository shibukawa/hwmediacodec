package mp4_test

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/fftest"
	"github.com/shibukawa/hwmediacodec/mediaformat/mp4"
)

// quickTimeScale rewrites an ffmpeg file into the shape of a QuickTime
// or iPhone recording: movie time scale 600, with the movie, track and
// edit durations in that unit.
func quickTimeScale(t *testing.T, src, dst string) {
	t.Helper()
	// (ffmpeg writes 1000, or the audio sample rate when there is sound.)
	edits, err := mp4.RescaleMovie(src, dst, 600)
	if err != nil {
		t.Fatal(err)
	}
	if edits == 0 {
		t.Fatal("the source has no edit list to rescale")
	}
}

// TestPassthroughRescalesEditList copies the tracks of a file with a
// movie time scale of 600 into the writer's 1000. The edit lists' segment
// durations are in the movie time scale, so copying them unchanged would
// make a player cut every track to 60 percent of its length.
func TestPassthroughRescalesEditList(t *testing.T) {
	fftest.RequireFFmpeg(t)
	dir := t.TempDir()
	orig := fftest.GenerateMP4(t, dir, fftest.MP4Options{Codec: mediaformat.H264, Width: 160, Height: 120, Frames: 60, BFrames: 2, GOP: 15, Audio: true})
	src := filepath.Join(dir, "mov600.mp4")
	quickTimeScale(t, orig, src)
	d, err := mp4.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.MovieTimeScale() != 600 {
		t.Fatalf("movie time scale %d, want 600", d.MovieTimeScale())
	}
	if d.Duration() < 1900e6 || d.Duration() > 2100e6 {
		t.Fatalf("movie lasts %v, want about 2 s", d.Duration())
	}

	out := filepath.Join(dir, "copy.mp4")
	m, err := mp4.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	tracks := append([]*mp4.Track{&d.Video().Track}, d.Others()...)
	for _, tr := range tracks {
		w := m.AddPassthroughTrack(tr)
		for i := range tr.SampleCount() {
			s, err := tr.Sample(i)
			if err != nil {
				t.Fatal(err)
			}
			if err := w.WriteSample(s); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	fftest.CheckDecodes(t, out)

	// The boxes: every segment duration is the source's, rounded up into
	// the new scale, and the track header carries their sum.
	scale, traks, err := mp4.MovieBoxes(out)
	if err != nil {
		t.Fatal(err)
	}
	if scale != 1000 {
		t.Fatalf("output movie time scale %d", scale)
	}
	if len(traks) != len(tracks) {
		t.Fatalf("%d output tracks, want %d", len(traks), len(tracks))
	}
	for i, trak := range traks {
		srcEdits := mp4.SourceEdits(tracks[i])
		if (trak.Edits == nil) != (srcEdits == nil) {
			t.Fatalf("track %d: edit list present %v, source %v", i, trak.Edits != nil, srcEdits != nil)
		}
		var total uint64
		for k, e := range trak.Edits {
			want := srcEdits[k]
			wantDur := (want.SegmentDuration*1000 + 599) / 600
			if e.SegmentDuration != wantDur || e.MediaTime != want.MediaTime {
				t.Errorf("track %d edit %d: %d/%d, want %d/%d", i, k, e.SegmentDuration, e.MediaTime, wantDur, want.MediaTime)
			}
			total += e.SegmentDuration
		}
		if trak.Edits != nil && trak.TkhdDuration != total {
			t.Errorf("track %d header lasts %d, edits sum to %d", i, trak.TkhdDuration, total)
		}
	}
	// And ffprobe, which honours edit lists, sees streams as long as the
	// source's; without the rescaling they would be 0.6 times as long.
	srcStreams, outStreams := fftest.Streams(t, src), fftest.Streams(t, out)
	if len(srcStreams) != len(outStreams) {
		t.Fatalf("%d streams, want %d", len(outStreams), len(srcStreams))
	}
	for i := range srcStreams {
		s, o := srcStreams[i].Seconds(), outStreams[i].Seconds()
		if math.Abs(s-o) > 0.01 {
			t.Errorf("%s stream lasts %.3f s, source %.3f s", outStreams[i].CodecType, o, s)
		}
	}
}
