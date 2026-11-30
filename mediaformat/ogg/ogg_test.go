package ogg_test

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/fftest"
	"github.com/shibukawa/hwmediacodec/mediaformat/ogg"
	"github.com/shibukawa/hwmediacodec/mediaformat/opus"
)

// opusFile has ffmpeg encode 1.5 s of the test signal into an Ogg Opus
// file: 75 packets of 20 ms, the last one trimmed.
func opusFile(t *testing.T, channels int) (string, []int16) {
	t.Helper()
	fftest.RequireFFmpeg(t)
	if !fftest.HasEncoder(t, "libopus") {
		t.Skip("ffmpeg has no libopus encoder")
	}
	pcm := fftest.AudioSignal(48000, channels, 48000*3/2-100)
	return fftest.EncodeAudio(t, pcm, 48000, channels, "in.opus", "-c:a", "libopus", "-b:a", "96k"), pcm
}

func readAll(t *testing.T, r *ogg.Reader) []mediaformat.Packet {
	t.Helper()
	var out []mediaformat.Packet
	for {
		p, err := r.ReadPacket()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
}

func TestReaderMatchesFFprobe(t *testing.T) {
	for _, channels := range []int{1, 2} {
		path, pcm := opusFile(t, channels)
		r, err := ogg.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		f := r.Format()
		head, err := opus.ParseHead(f.Config)
		if err != nil {
			t.Fatal(err)
		}
		if f.Codec != mediaformat.Opus || f.SampleRate != 48000 || f.Channels != channels || f.Delay != head.PreSkip || f.Delay == 0 || f.FrameSamples != 960 {
			t.Fatalf("format %+v", f)
		}
		packets := readAll(t, r)
		as := fftest.AudioStream(t, path)
		if len(packets) != as.PacketCount() {
			t.Errorf("%d packets, ffprobe counts %d", len(packets), as.PacketCount())
		}
		if packets[0].PTS != -int64(f.Delay) {
			t.Errorf("first packet at %d, want %d", packets[0].PTS, -f.Delay)
		}
		var total int64
		for i, p := range packets {
			if i > 0 && p.PTS != packets[i-1].PTS+960 {
				t.Fatalf("packet %d at %d after %d", i, p.PTS, packets[i-1].PTS)
			}
			total += p.Duration
		}
		// The durations add up to the delay plus the recording.
		if want := int64(f.Delay + len(pcm)/channels); total != want {
			t.Errorf("packets last %d samples, want %d", total, want)
		}
		if l, want := r.Length(), time.Duration(len(pcm)/channels)*time.Second/48000; l != want {
			t.Errorf("Length() = %v, want %v", l, want)
		}
	}
}

// TestRoundTrip copies the packets of an ffmpeg file through the Writer:
// ffmpeg must decode the copy to exactly the same samples, so the headers,
// the granule positions and the end trimming all survive.
func TestRoundTrip(t *testing.T) {
	path, pcm := opusFile(t, 2)
	r, err := ogg.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := filepath.Join(t.TempDir(), "copy.opus")
	w, err := ogg.Create(out, r.Format(), 48000)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range readAll(t, r) {
		if err := w.WritePacket(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	want := fftest.DecodeAudio(t, path, false, "")
	got := fftest.DecodeAudio(t, out, false, "")
	if len(want) != len(pcm) {
		t.Fatalf("ffmpeg decodes the source to %d samples, want %d", len(want), len(pcm))
	}
	if !slices.Equal(got, want) {
		t.Errorf("the copy decodes to %d samples (SNR %.1f dB against the source's %d)", len(got), fftest.AudioSNR(want, got), len(want))
	}
	// And it reads back to the same packets.
	r2, err := ogg.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if _, err := r.SeekKeyframe(0); err != nil {
		t.Fatal(err)
	}
	a, b := readAll(t, r), readAll(t, r2)
	if len(a) != len(b) {
		t.Fatalf("%d packets read back, want %d", len(b), len(a))
	}
	for i := range a {
		if !bytes.Equal(a[i].Data, b[i].Data) || a[i].PTS != b[i].PTS || a[i].Duration != b[i].Duration {
			t.Fatalf("packet %d: %d/%d, want %d/%d", i, b[i].PTS, b[i].Duration, a[i].PTS, a[i].Duration)
		}
	}
}

func TestSeek(t *testing.T) {
	path, _ := opusFile(t, 1)
	r, err := ogg.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	all := readAll(t, r)
	for _, target := range []time.Duration{0, 300 * time.Millisecond, time.Second, 10 * time.Second} {
		at, err := r.SeekKeyframe(target)
		if err != nil {
			t.Fatal(err)
		}
		if at > max(target-80*time.Millisecond, 0) {
			t.Errorf("seek to %v lands at %v, after the preroll", target, at)
		}
		p, err := r.ReadPacket()
		if err != nil {
			t.Fatal(err)
		}
		if got := time.Duration(p.PTS) * time.Second / 48000; got != at {
			t.Errorf("seek to %v reports %v, the packet is at %v", target, at, got)
		}
		i := slices.IndexFunc(all, func(q mediaformat.Packet) bool { return q.PTS == p.PTS })
		if i < 0 || !bytes.Equal(all[i].Data, p.Data) {
			t.Fatalf("seek to %v gave a packet the stream does not have", target)
		}
	}
}

func TestStreamingReader(t *testing.T) {
	path, _ := opusFile(t, 1)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A plain io.Reader reads, but neither seeks nor knows its length.
	r, err := ogg.NewReader(struct{ io.Reader }{bytes.NewReader(data)})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(readAll(t, r)); n != fftest.AudioStream(t, path).PacketCount() {
		t.Errorf("%d packets", n)
	}
	if r.Length() != 0 {
		t.Error("a plain reader reports a length")
	}
	if _, err := r.SeekKeyframe(0); err == nil {
		t.Error("a plain reader seeks")
	}
}

func TestReaderRejectsDamage(t *testing.T) {
	path, _ := opusFile(t, 1)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func([]byte) []byte{
		"not ogg":   func(b []byte) []byte { b[0] = 'X'; return b },
		"checksum":  func(b []byte) []byte { b[30] ^= 1; return b },
		"truncated": func(b []byte) []byte { return b[:40] },
		"empty":     func([]byte) []byte { return nil },
	} {
		_, err := ogg.NewReader(bytes.NewReader(change(slices.Clone(data))))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if name != "truncated" && !errors.Is(err, mediaformat.ErrInvalidData) {
			t.Errorf("%s: %v does not match ErrInvalidData", name, err)
		}
	}
	// A page body damaged later is reported when it is read.
	bad := slices.Clone(data)
	bad[len(bad)-10] ^= 0xFF
	r, err := ogg.NewReader(bytes.NewReader(bad))
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, err := r.ReadPacket()
		if err == io.EOF {
			t.Fatal("damaged last page read without an error")
		}
		if err != nil {
			break
		}
	}
}

// TestWriterLargePacket writes a packet too big for one page, which must
// continue on the next.
func TestWriterLargePacket(t *testing.T) {
	var buf bytes.Buffer
	w, err := ogg.NewWriter(&buf, mediaformat.AudioFormat{Codec: mediaformat.Opus, SampleRate: 48000, Channels: 1, Delay: 312}, 48000)
	if err != nil {
		t.Fatal(err)
	}
	// TOC 0xF8: CELT fullband 20 ms, one frame; the payload length is
	// what the test is about, not its content.
	big := append([]byte{0xF8}, bytes.Repeat([]byte{0x55}, 70000)...)
	small := []byte{0xF8, 1, 2, 3}
	for i, p := range [][]byte{small, big, small} {
		if err := w.WritePacket(mediaformat.Packet{Data: p, PTS: int64(i*960 - 312)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := ogg.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got := readAll(t, r)
	if len(got) != 3 || !bytes.Equal(got[1].Data, big) || !bytes.Equal(got[2].Data, small) {
		t.Fatalf("read back %d packets", len(got))
	}
	for i, p := range got {
		if p.PTS != int64(i*960-312) || p.Duration != 960 {
			t.Errorf("packet %d at %d lasting %d", i, p.PTS, p.Duration)
		}
	}
}

func TestWriterRejects(t *testing.T) {
	for name, f := range map[string]mediaformat.AudioFormat{
		"aac":         {Codec: mediaformat.AAC, SampleRate: 48000, Channels: 2},
		"no channels": {Codec: mediaformat.Opus, SampleRate: 48000},
		"long delay":  {Codec: mediaformat.Opus, SampleRate: 48000, Channels: 2, Delay: math.MaxUint16 + 1},
	} {
		if _, err := ogg.NewWriter(io.Discard, f, 48000); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
