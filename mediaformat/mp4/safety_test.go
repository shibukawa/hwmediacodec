package mp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"github.com/shibukawa/hwmediacodec/mediaformat"
)

func TestDemuxerRejectsTruncatedLazyMdat(t *testing.T) {
	data := binary.BigEndian.AppendUint32(nil, 8)
	data = append(data, "moov"...)
	data = binary.BigEndian.AppendUint32(data, 1<<30)
	data = append(data, "mdat"...)
	if _, err := NewDemuxer(bytes.NewReader(data)); err == nil {
		t.Fatal("lazy mdat beyond the file accepted")
	}
}

type shortWriteSeeker struct{}

func (shortWriteSeeker) Write(p []byte) (int, error)    { return len(p) / 2, nil }
func (shortWriteSeeker) Seek(int64, int) (int64, error) { return 0, nil }

func TestMuxerRejectsShortWrites(t *testing.T) {
	if _, err := NewMuxer(shortWriteSeeker{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("NewMuxer = %v", err)
	}
}

func TestAudioWriterRejectsUnsupportedTimeScale(t *testing.T) {
	m := &Muxer{}
	if _, err := m.AddAudioTrack(mediaformat.AudioFormat{Codec: mediaformat.AAC, SampleRate: 48000, Channels: 2}, 1<<31); err == nil {
		t.Fatal("time scale outside PacketReader's signed 32-bit range accepted")
	}
}

func TestMuxerRejectsUnrepresentableSampleTiming(t *testing.T) {
	for _, samples := range [][]outSample{
		{{dts: 0, pts: 0}, {dts: math.MaxUint32 + 1, pts: math.MaxUint32 + 1}},
		{{dts: 0, pts: math.MaxInt32 + 1}},
	} {
		tr := &trackWriter{samples: samples}
		if _, _, _, _, _, err := tr.sampleTable(); err == nil {
			t.Fatal("timing that truncates a 32-bit field accepted")
		}
	}
}

func TestSegmenterReleasesPacketReferences(t *testing.T) {
	s := &Segmenter{timeScale: 90000, pending: []pendingSample{{data: []byte{1}, sync: true}}}
	backing := s.pending
	if err := s.emit(-1); err != nil {
		t.Fatal(err)
	}
	if backing[0].data != nil {
		t.Fatal("emitted packet data retained in pending buffer")
	}
}

func safetySpec() tableSpec {
	return tableSpec{
		timeScale: 90000,
		sttsCount: []uint32{1}, sttsDelta: []uint32{3000},
		uniform: 1, count: 1,
		stsc: []stscEntry{{firstChunk: 1, samplesPerChunk: 1}},
		stco: []uint32{8},
	}
}

func TestTrackRejectsMalformedTables(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*tableSpec)
	}{
		{"missing tkhd", func(s *tableSpec) { s.noTkhd = true }},
		{"zero time scale", func(s *tableSpec) { s.timeScale = 0 }},
		{"sample count", func(s *tableSpec) {
			s.count = math.MaxUint32
			s.sttsCount[0] = math.MaxUint32
		}},
		{"time count", func(s *tableSpec) { s.sttsCount[0] = 0 }},
		{"zero chunk", func(s *tableSpec) { s.stsc[0].firstChunk = 0 }},
		{"overflow chunk", func(s *tableSpec) {
			s.stsc = append(s.stsc, stscEntry{firstChunk: 0, samplesPerChunk: 1})
		}},
		{"sample outside mdat", func(s *tableSpec) { s.stco[0] = math.MaxUint32 }},
		{"ctts beyond samples", func(s *tableSpec) { s.cttsCount, s.cttsOffset = []uint32{2}, []int32{0} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := safetySpec()
			test.change(&spec)
			if _, err := demuxerOver(1).newTrack(spec.trak()); err == nil {
				t.Fatal("malformed track accepted")
			}
		})
	}
}

func TestTrackLongRunningTimes(t *testing.T) {
	tr := Track{TimeScale: 90000}
	const ts = 48 * 60 * 60 * 90000
	if got := tr.TimeOf(ts); got != 48*time.Hour {
		t.Fatalf("48-hour timestamp = %v", got)
	}
	v := &VideoTrack{Track: tr}
	v.samples = []sampleInfo{{dts: 0}, {dts: ts}}
	v.allSync = true
	if got := v.KeyframeAtOrBefore(49 * time.Hour); got != 1 {
		t.Fatalf("long-stream seek = %d", got)
	}
}
