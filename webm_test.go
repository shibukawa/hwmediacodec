package hwmediacodec_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/shibukawa/hwmediacodec"
	"github.com/shibukawa/hwmediacodec/internal/testutil"
	"github.com/shibukawa/hwmediacodec/mediaformat/webm"
)

// These tests take AV1 and Opus through WebM files, with ffmpeg on the
// other side of every comparison. Like the MP4 ones they read and write
// files through testutil, so they also run in a browser.

func openWebM(t *testing.T, data []byte) *webm.Demuxer {
	t.Helper()
	d, err := webm.NewDemuxer(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func readPackets(t *testing.T, src hwmediacodec.PacketReader) []hwmediacodec.Packet {
	t.Helper()
	var out []hwmediacodec.Packet
	for {
		p, err := src.ReadPacket()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
}

// TestDecodeAV1FromWebM writes the temporal units of an SVT-AV1 stream
// into a WebM file, reads them back and decodes them: every picture must
// match ffmpeg's decoding of the original stream bit for bit.
func TestDecodeAV1FromWebM(t *testing.T) {
	requireHardwareDecode(t, hwmediacodec.AV1)
	s := testutil.GenerateStream(t, hwmediacodec.AV1, 320, 240, 60)
	units := splitStream(t, hwmediacodec.AV1, testutil.ReadFile(t, s.Path))

	var file memFile
	m, err := webm.NewMuxer(&file)
	if err != nil {
		t.Fatal(err)
	}
	vw, err := m.AddVideoTrack(hwmediacodec.AV1, 30)
	if err != nil {
		t.Fatal(err)
	}
	for i, u := range units {
		if err := vw.WritePacket(hwmediacodec.Packet{Data: u, PTS: int64(i), DTS: int64(i), Keyframe: i%25 == 0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	v := openWebM(t, file.data).Video()
	if v == nil || v.Width != 320 || v.Height != 240 {
		t.Fatalf("video track %+v", v)
	}
	packets := readPackets(t, v.PacketSource())
	if len(packets) != len(units) {
		t.Fatalf("%d packets read back, %d written", len(packets), len(units))
	}
	data := make([][]byte, len(packets))
	for i, p := range packets {
		if want := int64(i) * 1000 / 30; math.Abs(float64(p.PTS-want)) > 1 {
			t.Fatalf("packet %d at %d ms, want %d", i, p.PTS, want)
		}
		data[i] = p.Data
	}
	dec, err := hwmediacodec.NewDecoder(context.Background(), hwmediacodec.AV1)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	got := checksums(decodePackets(t, dec, data, hwmediacodec.NV12))
	want := testutil.ReferenceNV12(t, s.Path, s.Codec, s.Width, s.Height)
	if len(got) != len(want) {
		t.Fatalf("decoded %d frames, ffmpeg %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("frame %d differs from ffmpeg's", i)
		}
	}
}

// memFile is a file in memory: the io.WriteSeeker an mp4.Muxer writes to.
type memFile struct {
	data []byte
	pos  int
}

func (f *memFile) Write(p []byte) (int, error) {
	if end := f.pos + len(p); end > len(f.data) {
		f.data = append(f.data, make([]byte, end-len(f.data))...)
	}
	copy(f.data[f.pos:], p)
	f.pos += len(p)
	return len(p), nil
}

func (f *memFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += int64(f.pos)
	case io.SeekEnd:
		offset += int64(len(f.data))
	}
	if offset < 0 {
		return 0, errors.New("seek before the start")
	}
	f.pos = int(offset)
	return offset, nil
}
