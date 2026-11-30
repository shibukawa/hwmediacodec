package mp4

import (
	"errors"
	"fmt"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/annexb"
)

// paramSets collects the VPS/SPS/PPS seen in Annex-B packets and turns
// access units into length-prefixed MP4 samples.
type paramSets struct {
	codec mediaformat.Codec
	vps   [][]byte
	sps   [][]byte
	pps   [][]byte
}

func (ps *paramSets) complete() bool {
	return len(ps.sps) > 0 && len(ps.pps) > 0 && (ps.codec == mediaformat.H264 || len(ps.vps) > 0)
}

func (ps *paramSets) add(t int, nal []byte) {
	kind, _, ok := annexb.ParameterSetID(ps.codec, t, nal)
	if !ok {
		return
	}
	set := &ps.sps
	switch kind {
	case annexb.ParamVPS:
		set = &ps.vps
	case annexb.ParamPPS:
		set = &ps.pps
	}
	for _, have := range *set {
		if string(have) == string(nal) {
			return
		}
	}
	*set = append(*set, append([]byte(nil), nal...))
}

// sample converts one Annex-B access unit into an MP4 sample (4-byte
// length prefixes), recording parameter sets and dropping them and the
// access-unit delimiter from the sample. It returns nil data when the
// packet held parameter sets only.
func (ps *paramSets) sample(p mediaformat.Packet) (data []byte, sync bool, err error) {
	nals := annexb.Split(p.Data)
	if len(nals) == 0 {
		return nil, false, errors.New("mp4: empty access unit")
	}
	sync = p.Keyframe
	for _, nal := range nals {
		t := annexb.NALUnitType(ps.codec, nal)
		switch {
		case t < 0:
			continue
		case annexb.IsParameterSet(ps.codec, t):
			ps.add(t, nal)
			continue
		case ps.codec == mediaformat.H264 && t == annexb.H264NALAUD,
			ps.codec == mediaformat.HEVC && t == annexb.HEVCNALAUD:
			continue
		case annexb.IsVCL(ps.codec, t) && annexb.IsKeyframe(ps.codec, t):
			sync = true
		}
		data = annexb.AppendLengthPrefixed(data, nal)
	}
	if data == nil {
		return nil, false, nil
	}
	if !ps.complete() {
		return nil, false, errors.New("mp4: the first video packet must carry the parameter sets (VPS/SPS/PPS)")
	}
	return data, sync, nil
}

// sampleEntry encodes the avc1/hvc1 sample entry (with header) and
// reports the picture size from the SPS.
func (ps *paramSets) sampleEntry() (entry []byte, width, height int, err error) {
	if !ps.complete() {
		return nil, 0, 0, errors.New("mp4: no parameter sets")
	}
	var info spsInfo
	var config []byte
	typ := "avc1"
	switch ps.codec {
	case mediaformat.H264:
		if info, err = parseH264SPS(ps.sps[0]); err != nil {
			return nil, 0, 0, fmt.Errorf("mp4: parse SPS: %w", err)
		}
		config, err = buildAvcC(ps.sps, ps.pps, info)
	case mediaformat.HEVC:
		if info, err = parseHEVCSPS(ps.sps[0]); err != nil {
			return nil, 0, 0, fmt.Errorf("mp4: parse SPS: %w", err)
		}
		typ = "hvc1"
		config, err = buildHvcC(ps.vps, ps.sps, ps.pps, info)
	default:
		return nil, 0, 0, fmt.Errorf("mp4: cannot describe %s samples", ps.codec)
	}
	if err != nil {
		return nil, 0, 0, fmt.Errorf("mp4: %w", err)
	}
	if info.width > 0xFFFF || info.height > 0xFFFF {
		return nil, 0, 0, errors.New("mp4: picture size exceeds the sample entry fields")
	}
	var w writer
	w.visualSampleEntry(typ, uint16(info.width), uint16(info.height), config)
	return w.b, info.width, info.height, nil
}
