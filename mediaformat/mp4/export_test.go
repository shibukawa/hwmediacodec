package mp4

import (
	"encoding/binary"
	"errors"
	"os"
)

// Test hooks for the external tests: views of the boxes of a file.

// Edit is an edit list entry.
type Edit struct {
	SegmentDuration uint64
	MediaTime       int64
}

// TrakInfo is what the tests check of a trak box.
type TrakInfo struct {
	TkhdDuration uint64
	// Edits is nil when the track has no edit list.
	Edits []Edit
}

func edits(entries []elstEntry) []Edit {
	if entries == nil {
		return nil
	}
	out := make([]Edit, len(entries))
	for i, e := range entries {
		out[i] = Edit{e.segmentDuration, e.mediaTime}
	}
	return out
}

// SourceEdits returns the edit list of a demuxed track.
func SourceEdits(t *Track) []Edit { return edits(t.edits) }

func readMoov(data []byte) (*box, error) {
	top, err := parseBoxes(data, 0)
	if err != nil {
		return nil, err
	}
	for _, b := range top {
		if b.typ == "moov" {
			return b, nil
		}
	}
	return nil, errors.New("no moov")
}

// MovieBoxes reads the movie time scale and the trak boxes of a file.
func MovieBoxes(path string) (timeScale uint32, traks []TrakInfo, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, nil, err
	}
	moov, err := readMoov(data)
	if err != nil {
		return 0, nil, err
	}
	mvhd, err := parseMvhd(moov.child("mvhd"))
	if err != nil {
		return 0, nil, err
	}
	for _, c := range moov.children {
		if c.typ != "trak" {
			continue
		}
		tkhd, err := parseTkhd(c.child("tkhd"))
		if err != nil {
			return 0, nil, err
		}
		info := TrakInfo{TkhdDuration: tkhd.duration}
		if elst := c.path("edts", "elst"); elst != nil {
			e, err := parseElst(elst)
			if err != nil {
				return 0, nil, err
			}
			info.Edits = edits(e)
		}
		traks = append(traks, info)
	}
	return mvhd.timeScale, traks, nil
}

// RescaleMovie rewrites src into dst with the movie time scale set to
// to and the movie, track and edit durations converted, in place: box
// sizes do not change, so the chunk offsets stay valid. It returns how
// many edit list entries it converted.
func RescaleMovie(src, dst string, to uint32) (int, error) {
	data, err := os.ReadFile(src)
	if err != nil {
		return 0, err
	}
	moov, err := readMoov(data)
	if err != nil {
		return 0, err
	}
	mvhd := moov.child("mvhd").payload
	be := binary.BigEndian
	var from uint32
	scale := func(v uint64) uint64 { return v * uint64(to) / uint64(from) }
	if mvhd[0] == 1 {
		from = be.Uint32(mvhd[20:])
		be.PutUint32(mvhd[20:], to)
		be.PutUint64(mvhd[24:], scale(be.Uint64(mvhd[24:])))
	} else {
		from = be.Uint32(mvhd[12:])
		be.PutUint32(mvhd[12:], to)
		be.PutUint32(mvhd[16:], uint32(scale(uint64(be.Uint32(mvhd[16:])))))
	}
	if from == to {
		return 0, errors.New("the movie already has that time scale")
	}
	n := 0
	for _, c := range moov.children {
		if c.typ != "trak" {
			continue
		}
		tkhd := c.child("tkhd").payload
		if tkhd[0] == 1 {
			be.PutUint64(tkhd[28:], scale(be.Uint64(tkhd[28:])))
		} else {
			be.PutUint32(tkhd[20:], uint32(scale(uint64(be.Uint32(tkhd[20:])))))
		}
		elst := c.path("edts", "elst")
		if elst == nil {
			continue
		}
		p := elst.payload
		count := int(be.Uint32(p[4:]))
		for i := range count {
			if p[0] == 1 {
				off := 8 + i*20
				be.PutUint64(p[off:], scale(be.Uint64(p[off:])))
			} else {
				off := 8 + i*12
				be.PutUint32(p[off:], uint32(scale(uint64(be.Uint32(p[off:])))))
			}
			n++
		}
	}
	return n, os.WriteFile(dst, data, 0o644)
}

// FragmentInfo describes the one track fragment of a media segment.
type FragmentInfo struct {
	Sequence       uint32
	BaseDecodeTime uint64
	Flags          []uint32
	Durations      []uint32
}

// ParseSegment reads a styp + moof + mdat media segment.
func ParseSegment(data []byte) (FragmentInfo, error) {
	top, err := parseBoxes(data, 0)
	if err != nil {
		return FragmentInfo{}, err
	}
	var info FragmentInfo
	var moofs int
	for _, b := range top {
		if b.typ != "moof" {
			continue
		}
		moofs++
		r := reader{b: b.child("mfhd").payload}
		r.fullHeader()
		info.Sequence = r.u32()
		traf := b.child("traf")
		r = reader{b: traf.child("tfdt").payload}
		if v, _ := r.fullHeader(); v == 1 {
			info.BaseDecodeTime = r.u64()
		} else {
			info.BaseDecodeTime = uint64(r.u32())
		}
		r = reader{b: traf.child("trun").payload}
		_, flags := r.fullHeader()
		n := int(r.u32())
		if flags&1 != 0 {
			r.u32()
		}
		for range n {
			var dur, f uint32
			if flags&0x100 != 0 {
				dur = r.u32()
			}
			if flags&0x200 != 0 {
				r.u32()
			}
			if flags&0x400 != 0 {
				f = r.u32()
			}
			if flags&0x800 != 0 {
				r.u32()
			}
			info.Durations = append(info.Durations, dur)
			info.Flags = append(info.Flags, f)
		}
		if r.err != nil {
			return info, r.err
		}
	}
	if moofs != 1 {
		return info, errors.New("segment does not hold exactly one moof")
	}
	return info, nil
}

// IsSyncFlags reports whether trun sample flags mark a sync sample.
func IsSyncFlags(f uint32) bool { return f&0x00010000 == 0 }
