package mp4

import (
	"errors"
	"fmt"

	"github.com/shibukawa/hwmediacodec/mediaformat/internal/bitstream"
)

// The decoder configuration records of H.264 (avcC, ISO/IEC 14496-15
// section 5.3.3.1) and HEVC (hvcC, section 8.3.3.1), and the few fields
// of a sequence parameter set they and the sample entry need.

// spsInfo is what a sample entry needs from a sequence parameter set.
type spsInfo struct {
	width, height  int
	chromaFormat   uint32
	bitDepthLuma   uint32
	bitDepthChroma uint32
	// HEVC: the general profile_tier_level, 12 bytes as coded.
	ptl              []byte
	maxSubLayers     uint32
	temporalIDNested bool
}

// parseH264SPS reads an H.264 SPS NAL unit (with its header byte).
func parseH264SPS(nal []byte) (spsInfo, error) {
	if len(nal) < 4 {
		return spsInfo{}, errors.New("SPS too short")
	}
	r := bitstream.NewRBSP(nal[1:])
	info := spsInfo{chromaFormat: 1, bitDepthLuma: 8, bitDepthChroma: 8}
	profile, _ := r.ReadBits(8)
	if err := r.SkipBits(16); err != nil { // constraint flags, level
		return info, err
	}
	ue := func() uint32 {
		v, _ := r.ReadUE()
		return v
	}
	flag := func() bool {
		f, _ := r.ReadFlag()
		return f
	}
	ue() // seq_parameter_set_id
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		info.chromaFormat = ue()
		if info.chromaFormat == 3 {
			flag() // separate_colour_plane_flag
		}
		info.bitDepthLuma = ue() + 8
		info.bitDepthChroma = ue() + 8
		flag()      // qpprime_y_zero_transform_bypass_flag
		if flag() { // seq_scaling_matrix_present_flag
			lists := 8
			if info.chromaFormat == 3 {
				lists = 12
			}
			for i := 0; i < lists; i++ {
				if !flag() {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				last, next := int32(8), int32(8)
				for j := 0; j < size; j++ {
					if next != 0 {
						delta, err := r.ReadSE()
						if err != nil {
							return info, err
						}
						next = (last + delta + 256) % 256
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	ue()          // log2_max_frame_num_minus4
	switch ue() { // pic_order_cnt_type
	case 0:
		ue() // log2_max_pic_order_cnt_lsb_minus4
	case 1:
		flag()
		r.ReadSE()
		r.ReadSE()
		n := ue()
		if n > 255 {
			return info, errors.New("SPS: too many reference frames in the POC cycle")
		}
		for i := uint32(0); i < n; i++ {
			r.ReadSE()
		}
	}
	ue()   // max_num_ref_frames
	flag() // gaps_in_frame_num_value_allowed_flag
	widthMBs := ue() + 1
	heightUnits := ue() + 1
	frameMBsOnly := flag()
	if !frameMBsOnly {
		flag() // mb_adaptive_frame_field_flag
	}
	flag() // direct_8x8_inference_flag
	var cropL, cropR, cropT, cropB uint32
	if flag() {
		cropL, cropR, cropT, cropB = ue(), ue(), ue(), ue()
	}
	if _, err := r.ReadBit(); err != nil {
		return info, fmt.Errorf("SPS truncated: %w", err)
	}
	if widthMBs > 1<<12 || heightUnits > 1<<12 {
		return info, errors.New("SPS: picture size out of range")
	}
	frameHeightMBs := heightUnits
	if !frameMBsOnly {
		frameHeightMBs *= 2
	}
	cropX, cropY := uint32(1), uint32(2)
	if frameMBsOnly {
		cropY = 1
	}
	switch info.chromaFormat {
	case 1:
		cropX, cropY = 2, 2*cropY
	case 2:
		cropX = 2
	}
	w := int64(widthMBs)*16 - int64(cropX)*int64(cropL+cropR)
	h := int64(frameHeightMBs)*16 - int64(cropY)*int64(cropT+cropB)
	if w <= 0 || h <= 0 {
		return info, errors.New("SPS: cropping removes the whole picture")
	}
	info.width, info.height = int(w), int(h)
	return info, nil
}

// parseHEVCSPS reads an HEVC SPS NAL unit (with its two header bytes).
func parseHEVCSPS(nal []byte) (spsInfo, error) {
	if len(nal) < 16 {
		return spsInfo{}, errors.New("SPS too short")
	}
	rbsp := unescape(nal[2:])
	if len(rbsp) < 13 {
		return spsInfo{}, errors.New("SPS too short")
	}
	info := spsInfo{
		maxSubLayers:     uint32(rbsp[0]>>1&7) + 1,
		temporalIDNested: rbsp[0]&1 != 0,
		ptl:              append([]byte(nil), rbsp[1:13]...),
	}
	r := bitstream.New(rbsp[13:])
	// Sub-layer profile_tier_level (7.3.3).
	sub := int(info.maxSubLayers) - 1
	present := make([][2]bool, sub)
	for i := range present {
		p, _ := r.ReadFlag()
		l, _ := r.ReadFlag()
		present[i] = [2]bool{p, l}
	}
	if sub > 0 {
		r.SkipBits(2 * (8 - sub))
	}
	for _, p := range present {
		if p[0] {
			r.SkipBits(88)
		}
		if p[1] {
			r.SkipBits(8)
		}
	}
	ue := func() uint32 {
		v, _ := r.ReadUE()
		return v
	}
	ue() // sps_seq_parameter_set_id
	info.chromaFormat = ue()
	if info.chromaFormat == 3 {
		r.ReadFlag()
	}
	w, h := ue(), ue()
	if conf, _ := r.ReadFlag(); conf {
		l, rr, t, b := ue(), ue(), ue(), ue()
		sx, sy := uint32(1), uint32(1)
		switch info.chromaFormat {
		case 1:
			sx, sy = 2, 2
		case 2:
			sx = 2
		}
		if uint64(sx)*uint64(l+rr) >= uint64(w) || uint64(sy)*uint64(t+b) >= uint64(h) {
			return info, errors.New("SPS: cropping removes the whole picture")
		}
		w -= sx * (l + rr)
		h -= sy * (t + b)
	}
	info.bitDepthLuma = ue() + 8
	bdc, err := r.ReadUE()
	if err != nil {
		return info, fmt.Errorf("SPS truncated: %w", err)
	}
	info.bitDepthChroma = bdc + 8
	if w == 0 || h == 0 || w > 1<<16 || h > 1<<16 {
		return info, errors.New("SPS: picture size out of range")
	}
	info.width, info.height = int(w), int(h)
	return info, nil
}

// unescape removes the emulation prevention bytes of a NAL unit payload.
func unescape(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return out
}

// avcConfig is a parsed avcC or hvcC: the parameter sets in the order a
// decoder wants them and the size of the sample's NAL unit lengths.
type avcConfig struct {
	lengthSize int
	paramSets  [][]byte
}

func parseAvcC(b []byte) (avcConfig, error) {
	r := reader{b: b}
	if r.u8() != 1 {
		return avcConfig{}, errors.New("avcC: unknown version")
	}
	r.skip(3)
	c := avcConfig{lengthSize: int(r.u8()&3) + 1}
	nsps := int(r.u8() & 0x1F)
	for range nsps {
		c.paramSets = append(c.paramSets, r.take(int(r.u16())))
	}
	npps := int(r.u8())
	for range npps {
		c.paramSets = append(c.paramSets, r.take(int(r.u16())))
	}
	if r.err != nil {
		return avcConfig{}, fmt.Errorf("avcC: %w", r.err)
	}
	if c.lengthSize == 3 {
		return avcConfig{}, errors.New("avcC: 3-byte NAL unit lengths")
	}
	return c, nil
}

func parseHvcC(b []byte) (avcConfig, error) {
	r := reader{b: b}
	if r.u8() != 1 {
		return avcConfig{}, errors.New("hvcC: unknown version")
	}
	r.skip(20)
	c := avcConfig{lengthSize: int(r.u8()&3) + 1}
	arrays := int(r.u8())
	byType := map[uint8][][]byte{}
	for range arrays {
		t := r.u8() & 0x3F
		n := int(r.u16())
		for range n {
			nal := r.take(int(r.u16()))
			if r.err != nil {
				break
			}
			byType[t] = append(byType[t], nal)
		}
	}
	if r.err != nil {
		return avcConfig{}, fmt.Errorf("hvcC: %w", r.err)
	}
	if c.lengthSize == 3 {
		return avcConfig{}, errors.New("hvcC: 3-byte NAL unit lengths")
	}
	for _, t := range []uint8{32, 33, 34} { // VPS, SPS, PPS
		c.paramSets = append(c.paramSets, byType[t]...)
	}
	return c, nil
}

// buildAvcC encodes an avcC box (with header) for the parameter sets.
func buildAvcC(sps, pps [][]byte, info spsInfo) ([]byte, error) {
	if len(sps) == 0 || len(pps) == 0 || len(sps[0]) < 4 || len(sps) > 31 || len(pps) > 255 {
		return nil, errors.New("avcC: unusable parameter sets")
	}
	var w writer
	p := w.start("avcC")
	w.u8(1)
	w.u8(sps[0][1]) // profile_idc
	w.u8(sps[0][2]) // constraint flags
	w.u8(sps[0][3]) // level_idc
	w.u8(0xFF)      // lengthSizeMinusOne 3
	w.u8(0xE0 | byte(len(sps)))
	for _, s := range sps {
		w.u16(uint16(len(s)))
		w.bytes(s)
	}
	w.u8(byte(len(pps)))
	for _, s := range pps {
		w.u16(uint16(len(s)))
		w.bytes(s)
	}
	switch sps[0][1] {
	case 100, 110, 122, 144:
		w.u8(0xFC | byte(info.chromaFormat&3))
		w.u8(0xF8 | byte((info.bitDepthLuma-8)&7))
		w.u8(0xF8 | byte((info.bitDepthChroma-8)&7))
		w.u8(0) // no SPS extensions
	}
	w.end(p)
	return w.b, nil
}

// buildHvcC encodes an hvcC box (with header) for the parameter sets.
func buildHvcC(vps, sps, pps [][]byte, info spsInfo) ([]byte, error) {
	if len(vps) == 0 || len(sps) == 0 || len(pps) == 0 || len(info.ptl) != 12 {
		return nil, errors.New("hvcC: unusable parameter sets")
	}
	var w writer
	p := w.start("hvcC")
	w.u8(1)
	w.bytes(info.ptl) // profile space/tier/idc, compatibility, constraints, level
	w.u16(0xF000)     // min_spatial_segmentation_idc 0
	w.u8(0xFC)        // parallelismType 0
	w.u8(0xFC | byte(info.chromaFormat&3))
	w.u8(0xF8 | byte((info.bitDepthLuma-8)&7))
	w.u8(0xF8 | byte((info.bitDepthChroma-8)&7))
	w.u16(0) // avgFrameRate
	nested := byte(0)
	if info.temporalIDNested {
		nested = 1
	}
	// constantFrameRate 0, numTemporalLayers, temporalIdNested,
	// lengthSizeMinusOne 3.
	w.u8(byte(info.maxSubLayers&7)<<3 | nested<<2 | 3)
	w.u8(3)
	for i, set := range [][][]byte{vps, sps, pps} {
		w.u8(0x80 | byte(32+i)) // array_completeness 1
		w.u16(uint16(len(set)))
		for _, s := range set {
			w.u16(uint16(len(s)))
			w.bytes(s)
		}
	}
	w.end(p)
	return w.b, nil
}
