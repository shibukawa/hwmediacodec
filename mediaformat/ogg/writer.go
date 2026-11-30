package ogg

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/timescale"
	"github.com/shibukawa/hwmediacodec/mediaformat/opus"
)

// Serial is the serial number the Writer gives its stream. Ogg wants it
// unique among the streams of a file, and a file written here has one.
const Serial = 0x4F707573 // "Opus"

// Vendor is the vendor string of the comment header the Writer writes.
const Vendor = "hwmediacodec/mediaformat"

// A page is closed once it holds this much audio or data.
const (
	pageDuration = opus.SampleRate // one second at 48 kHz
	pageBytes    = 8 << 10
)

// Writer writes an Ogg Opus file: the identification and comment headers
// on pages of their own, then the packets of an Opus encoder.
type Writer struct {
	w         io.Writer
	closer    io.Closer
	timeScale int64
	preSkip   int64
	seq       uint32
	started   bool
	end       int64 // granule position at the end of the last packet
	// The page being filled.
	segments []byte
	body     []byte
	samples  int64
	closed   bool
	err      error
}

// Create creates the file at path; see NewWriter.
func Create(path string, format mediaformat.AudioFormat, timeScale uint32) (*Writer, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w, err := NewWriter(f, format, timeScale)
	if err != nil {
		f.Close()
		return nil, err
	}
	w.closer = f
	return w, nil
}

// NewWriter writes the headers of an Opus stream to w. format is what an
// Opus encoder reports: its Config (an OpusHead) is used when present,
// otherwise one is made from Channels, and Delay becomes the pre-skip.
// timeScale is the unit of the packets' PTS and Duration, for an encoder
// opened without a time scale option the sample rate.
func NewWriter(w io.Writer, format mediaformat.AudioFormat, timeScale uint32) (*Writer, error) {
	if format.Codec != mediaformat.Opus {
		return nil, fmt.Errorf("ogg: cannot write %s audio (the Writer carries Opus)", format.Codec)
	}
	if timeScale == 0 || timeScale > math.MaxInt32 {
		return nil, errors.New("ogg: the Writer needs a positive 32-bit time scale")
	}
	head := opus.Head{Channels: format.Channels, PreSkip: format.Delay, InputSampleRate: format.SampleRate}
	if len(format.Config) > 0 {
		var err error
		if head, err = opus.ParseHead(format.Config); err != nil {
			return nil, fmt.Errorf("ogg: %w", err)
		}
		head.PreSkip = format.Delay
	}
	if head.Channels <= 0 || head.Channels > 255 || format.Delay < 0 || format.Delay > math.MaxUint16 {
		return nil, fmt.Errorf("ogg: an Opus stream needs 1 to 255 channels and a delay below 65536 samples, got %d and %d", head.Channels, format.Delay)
	}
	if head.InputSampleRate <= 0 {
		head.InputSampleRate = opus.SampleRate
	}
	ow := &Writer{w: w, timeScale: int64(timeScale), preSkip: int64(head.PreSkip)}
	idHeader := head.Marshal()
	tags := []byte("OpusTags")
	tags = binary.LittleEndian.AppendUint32(tags, uint32(len(Vendor)))
	tags = append(tags, Vendor...)
	tags = binary.LittleEndian.AppendUint32(tags, 0) // no comments
	if err := ow.writePage(&page{flags: flagFirst, granule: 0, segments: lacing(len(idHeader)), body: idHeader}); err != nil {
		return nil, err
	}
	if err := ow.writePackets(tags, 0, false); err != nil {
		return nil, err
	}
	return ow, nil
}

func (w *Writer) writePage(p *page) error {
	if w.err != nil {
		return w.err
	}
	p.serial, p.sequence = Serial, w.seq
	w.seq++
	b := p.encode()
	n, err := w.w.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	w.err = err
	return err
}

// writePackets writes one packet on pages of its own (the comment header,
// which may need several).
func (w *Writer) writePackets(data []byte, granule int64, last bool) error {
	lace := lacing(len(data))
	flags := byte(0)
	for {
		n := min(len(lace), 255)
		size := 0
		for _, l := range lace[:n] {
			size += int(l)
		}
		p := &page{flags: flags, granule: -1, segments: lace[:n], body: data[:size]}
		lace, data = lace[n:], data[size:]
		if len(lace) == 0 {
			p.granule = granule
			if last {
				p.flags |= flagLast
			}
			return w.writePage(p)
		}
		if err := w.writePage(p); err != nil {
			return err
		}
		flags = flagContinued
	}
}

// WritePacket writes one Opus packet. Its PTS is on the presentation's
// time line, as an encoder gives it: the first packet starts Delay
// samples before 0. The packets follow each other without gaps (Ogg
// counts samples, not time), so only the first packet's PTS places the
// stream; a Duration shorter than the packet's samples trims the end of
// the stream and must come last.
func (w *Writer) WritePacket(p mediaformat.Packet) error {
	if w.closed {
		return errors.New("ogg: writer is closed")
	}
	if w.err != nil {
		return w.err
	}
	if len(p.Data) == 0 {
		return nil
	}
	n, err := opus.PacketSamples(p.Data)
	if err != nil {
		return fmt.Errorf("ogg: %w", err)
	}
	if !w.started {
		w.started = true
		w.end = max(timescale.Rescale(p.PTS, w.timeScale, opus.SampleRate)+w.preSkip, 0)
	}
	dur := int64(n)
	if p.Duration > 0 {
		if d := timescale.Rescale(p.Duration, w.timeScale, opus.SampleRate); d < dur {
			dur = max(d, 0)
		}
	}
	lace := lacing(len(p.Data))
	if len(w.segments)+len(lace) > 255 || len(w.body) >= pageBytes || w.samples >= pageDuration {
		if len(w.segments) > 0 {
			if err := w.flush(false); err != nil {
				return err
			}
		}
	}
	if len(lace) > 255 {
		w.end += dur
		return w.writePackets(p.Data, w.end, false)
	}
	w.segments = append(w.segments, lace...)
	w.body = append(w.body, p.Data...)
	w.samples += int64(n)
	w.end += dur
	return nil
}

// flush writes the page being filled.
func (w *Writer) flush(last bool) error {
	p := &page{granule: w.end, segments: w.segments, body: w.body}
	if last {
		p.flags |= flagLast
	}
	err := w.writePage(p)
	w.segments, w.body, w.samples = w.segments[:0], w.body[:0], 0
	return err
}

// Close writes the last page, marked as the end of the stream, and closes
// the file when the Writer was made by Create.
func (w *Writer) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	err := w.err
	if err == nil {
		err = w.flush(true)
	}
	if w.closer != nil {
		if cerr := w.closer.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

var _ mediaformat.PacketWriteCloser = (*Writer)(nil)
