package mp4

import (
	"bytes"
	"math"
	"runtime"
	"strings"
	"testing"
)

// manySamplesTrack is a track of n one-byte samples in one chunk over a
// lazy mdat of n bytes: the layout a hostile file uses to make the sample
// count as large as the media data.
func manySamplesSpec(n uint32) tableSpec {
	return tableSpec{
		timeScale: 90000,
		sttsCount: []uint32{n}, sttsDelta: []uint32{1},
		uniform: 1, count: n,
		stsc: []stscEntry{{firstChunk: 1, samplesPerChunk: n}},
		stco: []uint32{8},
	}
}

func manySamplesTrack(n uint32) (*Demuxer, *box) {
	return demuxerOver(uint64(n)), manySamplesSpec(n).trak()
}

func TestTrackRejectsMoreThanMaxSamples(t *testing.T) {
	defer func(n int) { MaxSamples = n }(MaxSamples)
	MaxSamples = 1000
	d, trak := manySamplesTrack(1001)
	_, err := d.newTrack(trak)
	if err == nil || !strings.Contains(err.Error(), "MaxSamples (1000)") {
		t.Fatalf("1001 samples over a limit of 1000: %v", err)
	}
	d, trak = manySamplesTrack(1000)
	if _, err := d.newTrack(trak); err != nil {
		t.Fatalf("1000 samples at a limit of 1000: %v", err)
	}
}

// TestSampleIndexMemory measures what the index costs per sample: a
// million one-byte samples must stay within 24 bytes each (the size of
// sampleInfo), with the allocator's rounding allowed for.
func TestSampleIndexMemory(t *testing.T) {
	const n = 1 << 20
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	d, trak := manySamplesTrack(n)
	tr, err := d.newTrack(trak)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	used := after.HeapAlloc - before.HeapAlloc
	perSample := float64(used) / n
	t.Logf("%d samples: %d bytes of index (%.1f bytes per sample)", n, used, perSample)
	if perSample > 25 {
		t.Errorf("index costs %.1f bytes per sample, want at most 24", perSample)
	}
	if tr.SampleCount() != n || tr.Duration() != n {
		t.Errorf("index has %d samples lasting %d", tr.SampleCount(), tr.Duration())
	}
	runtime.KeepAlive(tr)
}

// TestTrackDerivedFields checks what the slimmer index derives instead of
// storing: durations, sync flags and the presentation end.
func TestTrackDerivedFields(t *testing.T) {
	spec := manySamplesSpec(6)
	spec.sttsCount, spec.sttsDelta = []uint32{3, 3}, []uint32{10, 20}
	// The sync table is deliberately out of order and includes an index
	// beyond the track, which must be ignored.
	spec.stss = []uint32{4, 1, 9}
	spec.cttsCount, spec.cttsOffset = []uint32{1, 5}, []int32{0, 5}
	tr, err := demuxerOver(6).newTrack(spec.trak())
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []uint32{10, 10, 10, 20, 20, 20} {
		if got := tr.dur(i); got != want {
			t.Errorf("sample %d lasts %d, want %d", i, got, want)
		}
	}
	if tr.Duration() != 90 {
		t.Errorf("track lasts %d, want 90", tr.Duration())
	}
	// Last sample: dts 70, cto 5, dur 20.
	if tr.presEnd != 95 {
		t.Errorf("presentation ends at %d, want 95", tr.presEnd)
	}
	for i, want := range []bool{true, false, false, true, false, false} {
		if _, _, got := tr.Info(i); got != want {
			t.Errorf("sample %d sync = %v, want %v", i, got, want)
		}
	}
	v := &VideoTrack{Track: *tr}
	if kf := v.Keyframes(); len(kf) != 2 || kf[0] != 0 || kf[1] != 3 {
		t.Errorf("Keyframes() = %v, want [0 3]", kf)
	}
	// Sync samples present at 5 and 35 (of 90000 per second); the search
	// returns the first one before it and the last one after it.
	for _, c := range []struct {
		at   int64
		want int
	}{{0, 0}, {5, 0}, {34, 0}, {35, 3}, {1000, 3}} {
		if got := v.KeyframeAtOrBefore(v.TimeOf(c.at)); got != c.want {
			t.Errorf("KeyframeAtOrBefore(%d) = %d, want %d", c.at, got, c.want)
		}
	}
	if got := (&VideoTrack{Track: Track{TimeScale: 90000}}).KeyframeAtOrBefore(0); got != -1 {
		t.Errorf("KeyframeAtOrBefore on an empty track = %d, want -1", got)
	}
}

func TestInfoOutOfRangeGivesZeroValues(t *testing.T) {
	d, trak := manySamplesTrack(2)
	tr, err := d.newTrack(trak)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{-1, 2, math.MaxInt} {
		if dts, pts, sync := tr.Info(i); dts != 0 || pts != 0 || sync {
			t.Errorf("Info(%d) = %d, %d, %v; want zero values", i, dts, pts, sync)
		}
		if _, err := tr.Sample(i); err == nil {
			t.Errorf("Sample(%d) succeeded", i)
		}
	}
}

func TestStartCodesInPlace(t *testing.T) {
	sample := []byte{0, 0, 0, 2, 0x65, 0xAA, 0, 0, 0, 1, 0x41, 0xFF, 0xFF}
	n, err := startCodesInPlace(sample)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0, 0, 0, 1, 0x65, 0xAA, 0, 0, 0, 1, 0x41}
	if n != len(want) || !bytes.Equal(sample[:n], want) {
		t.Errorf("rewrote %d bytes to % x, want % x", n, sample[:n], want)
	}
	for _, bad := range [][]byte{
		{0, 0, 0, 0, 0x65},       // zero length
		{0, 0, 0, 2, 0x65},       // runs past the sample
		{0xFF, 0xFF, 0xFF, 0xFF}, // would wrap on a 32-bit int
	} {
		if _, err := startCodesInPlace(bad); err == nil {
			t.Errorf("% x accepted", bad)
		}
	}
}

// TestSampleTableRunLengthCtts checks that composition offsets are stored
// as runs: a 3-frame GOP pattern over 300 samples needs a handful of
// entries, not one per sample, and decodes back to the same offsets.
func TestSampleTableRunLengthCtts(t *testing.T) {
	tr := &trackWriter{m: &Muxer{}, id: 1, timeScale: 90000}
	var want []int32
	for i := range 300 {
		cto := int64(0)
		if i >= 2 {
			cto = int64([]int32{6000, 0, 3000}[i%3])
		}
		tr.samples = append(tr.samples, outSample{dts: int64(i) * 3000, pts: int64(i)*3000 + cto, dur: 3000, sync: i%30 == 0})
		want = append(want, int32(cto))
	}
	stbl, _, _, _, _, err := tr.sampleTable()
	if err != nil {
		t.Fatal(err)
	}
	ctts := cttsOf(t, stbl)
	if ctts == nil {
		t.Fatal("no ctts box")
	}
	// The two leading zeros are one run; after them every offset differs
	// from its neighbour, so this pattern checks the round trip (and the
	// leading run), while the flat track below checks that a constant
	// offset collapses into one entry.
	if n := len(ctts.cttsCount); n != 1+298 {
		t.Errorf("ctts has %d entries, want 299", n)
	}
	var got []int32
	for i, c := range ctts.cttsCount {
		for range c {
			got = append(got, ctts.cttsOffset[i])
		}
	}
	if len(got) != len(want) {
		t.Fatalf("ctts covers %d samples, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d has composition offset %d, want %d", i, got[i], want[i])
		}
	}
	flat := &trackWriter{m: &Muxer{}, id: 1, timeScale: 90000}
	for i := range 300 {
		flat.samples = append(flat.samples, outSample{dts: int64(i) * 3000, pts: int64(i)*3000 + 3000, dur: 3000, sync: true})
	}
	flat.chunkOff, flat.chunkN = []uint64{8}, []uint32{300}
	stbl, _, _, _, _, err = flat.sampleTable()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(cttsOf(t, stbl).cttsCount); n != 1 {
		t.Errorf("a constant composition offset takes %d ctts entries, want 1", n)
	}
}

// cttsOf parses the sample table boxes a trackWriter produced.
func cttsOf(t *testing.T, stbl []byte) *sampleTable {
	t.Helper()
	children, err := parseBoxes(stbl, 0)
	if err != nil {
		t.Fatal(err)
	}
	st, err := parseSampleTable(&box{typ: "stbl", children: children})
	if err != nil {
		t.Fatal(err)
	}
	if st.cttsCount == nil {
		return nil
	}
	return st
}

func TestRescaleEdits(t *testing.T) {
	src := []elstEntry{
		{segmentDuration: 300, mediaTime: -1, rateInteger: 1},
		{segmentDuration: 601, mediaTime: 1024, rateInteger: 1},
	}
	e, total := rescaleEdits(src, 600)
	if len(e) != 2 {
		t.Fatalf("copy has %d entries", len(e))
	}
	// 300/600 s = 500/1000 s; 601/600 s rounds up to 1002/1000 s.
	if e[0].segmentDuration != 500 || e[1].segmentDuration != 1002 || total != 1502 {
		t.Errorf("segments %d and %d (total %d), want 500 and 1002 (1502)", e[0].segmentDuration, e[1].segmentDuration, total)
	}
	if e[0].mediaTime != -1 || e[1].mediaTime != 1024 {
		t.Errorf("media times %d and %d changed", e[0].mediaTime, e[1].mediaTime)
	}
	if src[1].segmentDuration != 601 {
		t.Error("the source edit list was modified")
	}
	// Same time scale and an unknown one: copied as they are.
	for _, ts := range []uint32{movieTimeScale, 0} {
		if out, _ := rescaleEdits(src, ts); out[1].segmentDuration != 601 {
			t.Errorf("time scale %d: segment duration %d, want 601", ts, out[1].segmentDuration)
		}
	}
	// A duration that outgrows 32 bits is written in a version 1 box.
	wide, _ := rescaleEdits([]elstEntry{{segmentDuration: math.MaxUint32, rateInteger: 1}}, 600)
	var w writer
	writeTrak(&w, &trackWriter{id: 1, timeScale: 1000}, trakParts{handler: "vide", entry: []byte{0, 0, 0, 8, 'n', 'o', 'n', 'e'}}, 0, 0, wide, nil)
	boxes, err := parseBoxes(w.b, 0)
	if err != nil {
		t.Fatal(err)
	}
	elst := boxes[0].path("edts", "elst")
	if elst == nil || elst.payload[0] != 1 {
		t.Error("a segment duration beyond 32 bits left in a version 0 box")
	}
	if got, err := parseElst(elst); err != nil || got[0].segmentDuration != wide[0].segmentDuration {
		t.Errorf("wide edit read back as %v, %v", got, err)
	}
	if got := rescaleCeil(math.MaxUint64, 600, 1000); got != math.MaxUint64 {
		t.Errorf("rescaleCeil(MaxUint64) = %d, want saturation", got)
	}
}
