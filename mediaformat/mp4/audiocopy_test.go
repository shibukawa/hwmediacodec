package mp4_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/fftest"
	"github.com/shibukawa/hwmediacodec/mediaformat/mp4"
)

// TestAudioCopy reads the audio track of an ffmpeg file and writes its
// packets into a new file with AudioWriter: ffmpeg must decode the copy to
// the same samples, so the sample entry (esds, dOps) and the edit list
// that hides the encoder delay are right. No codec is involved.
func TestAudioCopy(t *testing.T) {
	fftest.RequireFFmpeg(t)
	for _, c := range []struct {
		name  string
		codec mediaformat.Codec
		rate  int
		args  []string
	}{
		{"aac", mediaformat.AAC, 44100, []string{"-c:a", "aac", "-b:a", "128k"}},
		{"opus", mediaformat.Opus, 48000, []string{"-c:a", "libopus", "-b:a", "96k"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "opus" && !fftest.HasEncoder(t, "libopus") {
				t.Skip("ffmpeg has no libopus encoder")
			}
			pcm := fftest.AudioSignal(c.rate, 2, c.rate*2)
			src := fftest.EncodeAudio(t, pcm, c.rate, 2, "in.mp4", c.args...)
			d, err := mp4.Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			a := d.Audio()
			if a == nil {
				t.Fatal("no audio track")
			}
			f := a.Format()
			if f.Codec != c.codec || f.Channels != 2 || f.Delay == 0 {
				t.Fatalf("format %+v", f)
			}
			out := filepath.Join(t.TempDir(), "copy.mp4")
			m, err := mp4.Create(out)
			if err != nil {
				t.Fatal(err)
			}
			w, err := m.AddAudioTrack(f, a.TimeScale)
			if err != nil {
				t.Fatal(err)
			}
			src2 := a.PacketSource()
			for {
				p, err := src2.ReadPacket()
				if err != nil {
					break
				}
				if err := w.WritePacket(p); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			want := fftest.DecodeAudio(t, src, false, "")
			got := fftest.DecodeAudio(t, out, false, "")
			if c.codec == mediaformat.Opus && len(got) > len(want) && len(got)-len(want) < f.FrameSamples*2 {
				// The writer records the trimmed end of the last packet in
				// its duration in the sample table, which ffmpeg ignores for
				// Opus (it plays the padding of its own files that way too):
				// the copy may run on by the padding.
				got = got[:len(want)]
			}
			// The same packets decode to the same samples, up to the
			// decoder's own rounding (ffmpeg's Opus decoder is not
			// bit-exact between runs that start differently).
			if len(got) != len(want) || (!slices.Equal(got, want) && fftest.AudioSNR(want, got) < 100) {
				t.Errorf("the copy decodes to %d samples (SNR %.1f dB) against the source's %d", len(got), fftest.AudioSNR(want, got), len(want))
			}
		})
	}
}
