package annexb

import (
	"testing"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/bitstream"
)

func TestParameterSetID(t *testing.T) {
	// x264 SPS (id 0) and PPS (id 0) from a 320x240 stream.
	x264SPS := []byte{0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xa0, 0x2f, 0xf9, 0x61, 0x00, 0x00, 0x03, 0x00, 0x01, 0x00, 0x00, 0x03, 0x00, 0x32, 0x0f, 0x16, 0x2d, 0x96}
	x264PPS := []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
	hevcSPS := append([]byte{0x42, 0x01, 0x01}, make([]byte, 12)...) // profile_tier_level(1, 0)
	hevcSPS = append(hevcSPS, 0x80)                                  // sps_seq_parameter_set_id = 0

	tests := []struct {
		name string
		c    mediaformat.Codec
		nal  []byte
		kind int
		id   uint32
		ok   bool
	}{
		{"h264 sps x264", mediaformat.H264, x264SPS, ParamSPS, 0, true},
		{"h264 pps x264", mediaformat.H264, x264PPS, ParamPPS, 0, true},
		{"h264 sps id1", mediaformat.H264, []byte{0x67, 0x42, 0x00, 0x1e, 0x40}, ParamSPS, 1, true},
		{"h264 pps id2", mediaformat.H264, []byte{0x68, 0x60}, ParamPPS, 2, true},
		{"h264 slice", mediaformat.H264, []byte{0x65, 0x88}, 0, 0, false},
		{"h264 short", mediaformat.H264, []byte{0x67}, 0, 0, false},
		{"hevc vps id3", mediaformat.HEVC, []byte{0x40, 0x01, 0x30}, ParamVPS, 3, true},
		{"hevc sps id0", mediaformat.HEVC, hevcSPS, ParamSPS, 0, true},
		{"hevc pps id1", mediaformat.HEVC, []byte{0x44, 0x01, 0x40}, ParamPPS, 1, true},
		{"hevc short", mediaformat.HEVC, []byte{0x44, 0x01}, 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, id, ok := ParameterSetID(tt.c, NALUnitType(tt.c, tt.nal), tt.nal)
			if ok != tt.ok || (ok && (kind != tt.kind || id != tt.id)) {
				t.Fatalf("got kind=%d id=%d ok=%v, want kind=%d id=%d ok=%v", kind, id, ok, tt.kind, tt.id, tt.ok)
			}
		})
	}
}

func TestParameterSetIDRange(t *testing.T) {
	for _, tc := range []struct {
		c      mediaformat.Codec
		typ    int
		header []byte
		maxID  uint32
	}{
		{mediaformat.H264, H264NALSPS, []byte{0x67, 0x64, 0, 0x1e}, 31},
		{mediaformat.H264, H264NALPPS, []byte{0x68}, 255},
		{mediaformat.HEVC, HEVCNALSPS, append([]byte{0x42, 1, 1}, make([]byte, 12)...), 15},
		{mediaformat.HEVC, HEVCNALPPS, []byte{0x44, 1}, 63},
	} {
		for _, id := range []uint32{tc.maxID, tc.maxID + 1, 1<<31 - 1} {
			w := bitstream.NewWriter()
			w.WriteUE(id)
			nal := append(append([]byte{}, tc.header...), w.Bytes()...)
			_, got, ok := ParameterSetID(tc.c, tc.typ, nal)
			if ok != (id <= tc.maxID) || ok && got != id {
				t.Fatalf("codec %s NAL type %d ID %d: got %d, %v", tc.c, tc.typ, id, got, ok)
			}
		}
	}
	if _, _, ok := ParameterSetID(mediaformat.HEVC, HEVCNALSPS, []byte{0x42, 1, 0x0f}); ok {
		t.Fatal("accepted seven sublayers")
	}
}
