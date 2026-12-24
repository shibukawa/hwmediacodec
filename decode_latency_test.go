package hwmediacodec_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/shibukawa/hwmediacodec"
	"github.com/shibukawa/hwmediacodec/mediaformat/mp4"
)

// TestDecodeLatency decodes the H.264 waterfall clip (x264 with B-frames,
// half of its access units before one of an earlier picture) and checks
// that pictures come back in display order and that the first one does not
// wait for a full DPB: the Media Foundation decoder without low latency
// gave its first picture after 15 access units.
func TestDecodeLatency(t *testing.T) {
	const path = "cmd/hwmediacodec/assets/waterfall-720p-h264.mp4"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("%s: %v", path, err)
	}
	requireHardwareDecode(t, hwmediacodec.H264)
	d, err := mp4.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	v := d.Video()
	ctx := context.Background()
	dec, err := hwmediacodec.NewDecoder(ctx, hwmediacodec.H264)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()

	n := min(v.SampleCount(), 60)
	var pts []int64
	first := -1
	drain := func(sent int) {
		for {
			f, err := dec.Receive(ctx)
			if err != nil {
				return
			}
			if first < 0 {
				first = sent
			}
			pts = append(pts, f.PTS)
			f.Release()
		}
	}
	reordered := 0
	for i := 0; i < n; i++ {
		s, err := v.AccessUnit(i)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			if prev, _ := v.AccessUnit(i - 1); s.PTS < prev.PTS {
				reordered++
			}
		}
		for {
			err = dec.Send(ctx, hwmediacodec.Packet{Data: s.Data, PTS: s.PTS, Keyframe: s.Keyframe})
			if !errors.Is(err, hwmediacodec.ErrAgain) {
				break
			}
			drain(i)
		}
		if err != nil {
			t.Fatalf("access unit %d: %v", i, err)
		}
		drain(i + 1)
	}
	if err := dec.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	drain(n)
	t.Logf("%d access units (%d reordered): the first picture after %d", n, reordered, first)
	if reordered == 0 {
		t.Fatal("the clip has no B-frames")
	}
	if len(pts) != n {
		t.Fatalf("%d pictures from %d access units", len(pts), n)
	}
	for i := 1; i < len(pts); i++ {
		if pts[i] <= pts[i-1] {
			t.Errorf("picture %d has pts %d after %d", i, pts[i], pts[i-1])
		}
	}
	if first < 0 || first > 8 {
		t.Errorf("the first picture came after %d access units", first)
	}
}
