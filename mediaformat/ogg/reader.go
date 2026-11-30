package ogg

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/timescale"
	"github.com/shibukawa/hwmediacodec/mediaformat/opus"
)

// MaxHeaderSize bounds the size of the two header packets (OpusTags may
// carry pictures, so it is generous). MaxPacketSize bounds an audio
// packet: an Opus packet is at most a few kilobytes, so the default of 1
// MiB only stops a hostile file whose lacing never ends.
var (
	MaxHeaderSize = 16 << 20
	MaxPacketSize = 1 << 20
)

// preroll is how far before a seek target decoding has to start for the
// output to have converged (RFC 7845, section 4.6).
const preroll = 80 * time.Millisecond

// Reader reads the Opus packets of the first logical stream of an Ogg
// file. It is a mediaformat.PacketReader; over an io.ReadSeeker it is a
// mediaformat.PacketSeeker as well.
type Reader struct {
	r      io.Reader
	rs     io.ReadSeeker // nil when r cannot seek
	closer io.Closer
	base   int64 // position of the file in rs
	pos    int64 // offset (from base) of the next page to read

	serial uint32
	head   opus.Head
	format mediaformat.AudioFormat
	tags   []byte

	// first is the offset of the first audio page and start the granule
	// position at which its first packet starts.
	first int64
	start int64
	// next is the granule position at which the next packet starts.
	next    int64
	partial []byte
	queue   []mediaformat.Packet
	eos     bool

	index []indexEntry // pages of the stream, built on the first seek
}

type indexEntry struct {
	offset    int64
	granule   int64
	continued bool
}

// Open opens the file at path.
func Open(path string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r, err := NewReader(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	r.closer = f
	return r, nil
}

// NewReader reads the headers of the stream in r. When r is an
// io.ReadSeeker the file is taken to start at its current position and
// SeekKeyframe and Length work.
func NewReader(r io.Reader) (*Reader, error) {
	rd := &Reader{r: r}
	if rs, ok := r.(io.ReadSeeker); ok {
		if base, err := rs.Seek(0, io.SeekCurrent); err == nil {
			rd.rs, rd.base = rs, base
		}
	}
	if err := rd.readHeaders(); err != nil {
		return nil, err
	}
	return rd, nil
}

// Close closes the file when the Reader was made by Open.
func (r *Reader) Close() error {
	if r.closer != nil {
		err := r.closer.Close()
		r.closer = nil
		return err
	}
	return nil
}

func (r *Reader) nextPage() (*page, error) {
	for {
		p, err := readPage(r.r)
		if err != nil {
			return nil, err
		}
		r.pos += int64(p.size)
		if p.serial == r.serial {
			return p, nil
		}
	}
}

// readHeaders reads OpusHead and OpusTags and the first audio page.
func (r *Reader) readHeaders() error {
	p, err := readPage(r.r)
	if err == io.EOF {
		return fmt.Errorf("ogg: empty file: %w", mediaformat.ErrInvalidData)
	}
	if err != nil {
		return err
	}
	r.pos += int64(p.size)
	if p.flags&flagFirst == 0 {
		return fmt.Errorf("ogg: the first page does not begin a stream: %w", mediaformat.ErrInvalidData)
	}
	r.serial = p.serial
	parts, complete := p.packets()
	if len(parts) == 0 || !complete[0] {
		return fmt.Errorf("ogg: the identification header must fill the first page: %w", mediaformat.ErrInvalidData)
	}
	head, err := opus.ParseHead(parts[0])
	if err != nil {
		if len(parts[0]) >= 8 && string(parts[0][:8]) != "OpusHead" {
			return errNotOpus
		}
		return fmt.Errorf("ogg: %w", err)
	}
	r.head = head
	r.format = mediaformat.AudioFormat{
		Codec:      mediaformat.Opus,
		SampleRate: opus.SampleRate,
		Channels:   head.Channels,
		Config:     parts[0],
		Delay:      head.PreSkip,
	}
	// The comment header may span pages; the audio starts on a fresh page
	// after it.
	var tags []byte
	for {
		p, err := r.nextPage()
		if err != nil {
			if err == io.EOF {
				return fmt.Errorf("ogg: no comment header: %w", mediaformat.ErrInvalidData)
			}
			return err
		}
		parts, complete := p.packets()
		if len(parts) == 0 {
			continue
		}
		tags = append(tags, parts[0]...)
		if len(tags) > MaxHeaderSize {
			return fmt.Errorf("ogg: comment header exceeds MaxHeaderSize (%d)", MaxHeaderSize)
		}
		if complete[0] {
			break
		}
	}
	if len(tags) < 8 || string(tags[:8]) != "OpusTags" {
		return fmt.Errorf("ogg: no OpusTags header: %w", mediaformat.ErrInvalidData)
	}
	r.tags = tags
	r.first = r.pos
	// The first audio page says where the stream starts: its granule
	// position is the end of the packets that complete on it.
	p, err = r.nextPage()
	if err == io.EOF {
		r.eos = true
		return nil
	}
	if err != nil {
		return err
	}
	if err := r.takePage(p, true); err != nil {
		return err
	}
	if len(r.queue) > 0 {
		r.format.FrameSamples = int(r.queue[0].Duration)
	}
	return nil
}

// takePage turns the packets that complete on p into queued packets.
// first says that p is the first audio page, whose granule position
// fixes the start of the stream.
func (r *Reader) takePage(p *page, first bool) error {
	parts, complete := p.packets()
	if p.flags&flagContinued == 0 {
		r.partial = r.partial[:0]
	}
	var done [][]byte
	var durs []int64
	var total int64
	for i, part := range parts {
		if len(r.partial)+len(part) > MaxPacketSize {
			return fmt.Errorf("ogg: packet exceeds MaxPacketSize (%d)", MaxPacketSize)
		}
		if !complete[i] {
			r.partial = append(r.partial, part...)
			continue
		}
		data := part
		if len(r.partial) > 0 {
			data = append(append([]byte(nil), r.partial...), part...)
			r.partial = r.partial[:0]
		} else {
			data = append([]byte(nil), part...)
		}
		if len(data) == 0 {
			continue
		}
		n, err := opus.PacketSamples(data)
		if err != nil {
			return fmt.Errorf("ogg: %w", err)
		}
		done = append(done, data)
		durs = append(durs, int64(n))
		total += int64(n)
	}
	if first {
		r.start = 0
		if p.granule >= 0 && p.granule-total > 0 {
			r.start = p.granule - total
		}
		r.next = r.start
	}
	if p.flags&flagLast != 0 {
		r.eos = true
		// The last page's granule position cuts the padding off the last
		// packet.
		if p.granule >= 0 && r.next+total > p.granule && len(durs) > 0 {
			cut := r.next + total - p.granule
			for i := len(durs) - 1; i >= 0 && cut > 0; i-- {
				c := min(cut, durs[i])
				durs[i] -= c
				cut -= c
			}
		}
	}
	for i, data := range done {
		pts := r.next - int64(r.head.PreSkip)
		r.queue = append(r.queue, mediaformat.Packet{Data: data, PTS: pts, DTS: pts, Duration: durs[i], Keyframe: true})
		n, _ := opus.PacketSamples(data)
		r.next += int64(n)
	}
	return nil
}

// Format describes the stream. Config is the OpusHead and Delay its
// pre-skip.
func (r *Reader) Format() mediaformat.AudioFormat {
	f := r.format
	f.Config = append([]byte(nil), f.Config...)
	return f
}

// Tags returns the comment header (OpusTags) as stored.
func (r *Reader) Tags() []byte { return append([]byte(nil), r.tags...) }

// Codec implements mediaformat.PacketReader: Opus.
func (r *Reader) Codec() mediaformat.Codec { return mediaformat.Opus }

// TimeScale implements mediaformat.PacketReader: 48000.
func (r *Reader) TimeScale() int32 { return opus.SampleRate }

// ReadPacket returns the next Opus packet. Its PTS is in 48 kHz samples
// on the presentation's time line (the first packet of a stream that
// starts at 0 has PTS -PreSkip) and Duration the samples it decodes to,
// less the end trimming of the last packet. It returns io.EOF at the end
// of the stream.
func (r *Reader) ReadPacket() (mediaformat.Packet, error) {
	for len(r.queue) == 0 {
		if r.eos {
			return mediaformat.Packet{}, io.EOF
		}
		p, err := r.nextPage()
		if err == io.EOF {
			r.eos = true
			continue
		}
		if err != nil {
			return mediaformat.Packet{}, err
		}
		if err := r.takePage(p, false); err != nil {
			return mediaformat.Packet{}, err
		}
	}
	p := r.queue[0]
	r.queue[0] = mediaformat.Packet{}
	r.queue = r.queue[1:]
	return p, nil
}

// buildIndex lists the pages of the stream by reading their headers.
func (r *Reader) buildIndex() error {
	if r.rs == nil {
		return errors.New("ogg: the reader cannot seek")
	}
	if r.index != nil {
		return nil
	}
	if _, err := r.rs.Seek(r.base+r.first, io.SeekStart); err != nil {
		return err
	}
	off := r.first
	var hdr [headerSize]byte
	var lace [255]byte
	for {
		if _, err := io.ReadFull(r.rs, hdr[:]); err != nil {
			break // a truncated tail ends the index
		}
		if string(hdr[:4]) != "OggS" {
			return fmt.Errorf("ogg: no page at offset %d: %w", off, mediaformat.ErrInvalidData)
		}
		segs := lace[:hdr[26]]
		if _, err := io.ReadFull(r.rs, segs); err != nil {
			break
		}
		n := 0
		for _, s := range segs {
			n += int(s)
		}
		serial := uint32(hdr[14]) | uint32(hdr[15])<<8 | uint32(hdr[16])<<16 | uint32(hdr[17])<<24
		if serial == r.serial {
			g := int64(0)
			for i := 7; i >= 0; i-- {
				g = g<<8 | int64(hdr[6+i])
			}
			r.index = append(r.index, indexEntry{offset: off, granule: g, continued: hdr[5]&flagContinued != 0})
		}
		off += int64(headerSize + len(segs) + n)
		if _, err := r.rs.Seek(int64(n), io.SeekCurrent); err != nil {
			return err
		}
	}
	if r.index == nil {
		r.index = []indexEntry{}
	}
	return nil
}

// Length implements mediaformat.PacketSeeker: the presentation length
// from the granule position of the last page, or 0 when the reader cannot
// seek.
func (r *Reader) Length() time.Duration {
	if r.rs == nil {
		return 0
	}
	cur, err := r.rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0
	}
	defer r.rs.Seek(cur, io.SeekStart)
	if err := r.buildIndex(); err != nil {
		return 0
	}
	var end int64 = -1
	for _, e := range r.index {
		end = max(end, e.granule)
	}
	if end < 0 {
		return 0
	}
	return max(r.toDuration(end-int64(r.head.PreSkip)), 0)
}

func (r *Reader) toDuration(samples int64) time.Duration {
	return time.Duration(timescale.Trunc(samples, opus.SampleRate, int64(time.Second)))
}

// SeekKeyframe implements mediaformat.PacketSeeker. Every Opus packet
// decodes on its own, but the output needs 80 ms to converge after a
// jump: the reader is positioned at the start of the last page that
// begins at least that much before t, and the presentation time of its
// first packet is returned. Flush the decoder, decode from there and drop
// the samples before t.
func (r *Reader) SeekKeyframe(t time.Duration) (time.Duration, error) {
	if err := r.buildIndex(); err != nil {
		return 0, err
	}
	target := timescale.Rescale(int64(t-preroll), int64(time.Second), opus.SampleRate) + int64(r.head.PreSkip)
	// Page i starts where the last page before it with a granule
	// position ended (the first audio page at r.start). Only pages that
	// begin with a fresh packet are places to start.
	starts := make([]int64, len(r.index))
	prev := r.start
	for i, e := range r.index {
		starts[i] = prev
		if e.granule >= 0 && e.granule > prev {
			prev = e.granule
		}
	}
	k := sort.Search(len(r.index), func(i int) bool { return starts[i] > target })
	i := max(k-1, 0)
	for i > 0 && r.index[i].continued {
		i--
	}
	r.queue, r.partial, r.eos = r.queue[:0], r.partial[:0], false
	off := r.first
	r.next = r.start
	if len(r.index) > 0 {
		off, r.next = r.index[i].offset, starts[i]
	}
	if _, err := r.rs.Seek(r.base+off, io.SeekStart); err != nil {
		return 0, err
	}
	r.pos = off
	at := r.toDuration(r.next - int64(r.head.PreSkip))
	if off == r.first {
		// The first page sets the start from its own granule position.
		p, err := r.nextPage()
		if err != nil && err != io.EOF {
			return 0, err
		}
		if p != nil {
			if err := r.takePage(p, true); err != nil {
				return 0, err
			}
		}
	}
	return at, nil
}

var _ mediaformat.PacketSeeker = (*Reader)(nil)
