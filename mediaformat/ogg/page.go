// Package ogg reads and writes Ogg Opus files (.opus, .ogg with one Opus
// stream; RFC 3533 for the Ogg framing, RFC 7845 for how Opus lives in
// it).
//
// A Reader hands out the Opus packets of the first logical stream with
// their presentation times at 48 kHz: the first packet of a file that
// starts at 0 has PTS -PreSkip, like an encoder's output, so a player
// drops the decoded samples before 0. Over an io.ReadSeeker it also
// seeks and knows the length. A Writer takes the packets of an Opus
// encoder and writes the two header pages and the audio pages around
// them.
package ogg

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/shibukawa/hwmediacodec/mediaformat"
)

// Header type flags of a page.
const (
	flagContinued = 0x01
	flagFirst     = 0x02
	flagLast      = 0x04
)

const headerSize = 27

// crcTable is the CRC-32 of Ogg: polynomial 0x04C11DB7, not reflected,
// initial value 0.
var crcTable = func() *crc32.Table {
	var t crc32.Table
	for i := range t {
		r := uint32(i) << 24
		for range 8 {
			if r&0x80000000 != 0 {
				r = r<<1 ^ 0x04C11DB7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return &t
}()

func checksum(b []byte) uint32 {
	var crc uint32
	for _, c := range b {
		crc = crc<<8 ^ crcTable[byte(crc>>24)^c]
	}
	return crc
}

// page is one Ogg page.
type page struct {
	flags    byte
	granule  int64 // -1 when no packet ends on the page
	serial   uint32
	sequence uint32
	// segments is the lacing table, body the data it describes.
	segments []byte
	body     []byte
	// size is the encoded size of the page.
	size int
}

// readPage reads the page at the current position of r. It returns
// io.EOF at a clean end of the stream.
func readPage(r io.Reader) (*page, error) {
	var hdr [headerSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		if err == io.ErrUnexpectedEOF {
			return nil, fmt.Errorf("ogg: truncated page header: %w", mediaformat.ErrInvalidData)
		}
		return nil, err
	}
	if string(hdr[:4]) != "OggS" {
		return nil, fmt.Errorf("ogg: no page at this position: %w", mediaformat.ErrInvalidData)
	}
	if hdr[4] != 0 {
		return nil, fmt.Errorf("ogg: page version %d: %w", hdr[4], mediaformat.ErrUnsupported)
	}
	p := &page{
		flags:    hdr[5],
		granule:  int64(binary.LittleEndian.Uint64(hdr[6:])),
		serial:   binary.LittleEndian.Uint32(hdr[14:]),
		sequence: binary.LittleEndian.Uint32(hdr[18:]),
	}
	want := binary.LittleEndian.Uint32(hdr[22:])
	p.segments = make([]byte, hdr[26])
	if _, err := io.ReadFull(r, p.segments); err != nil {
		return nil, fmt.Errorf("ogg: truncated lacing table: %w", mediaformat.ErrInvalidData)
	}
	n := 0
	for _, s := range p.segments {
		n += int(s)
	}
	p.body = make([]byte, n)
	if _, err := io.ReadFull(r, p.body); err != nil {
		return nil, fmt.Errorf("ogg: truncated page: %w", mediaformat.ErrInvalidData)
	}
	p.size = headerSize + len(p.segments) + n
	binary.LittleEndian.PutUint32(hdr[22:], 0)
	crc := checksum(hdr[:])
	for _, b := range [][]byte{p.segments, p.body} {
		for _, c := range b {
			crc = crc<<8 ^ crcTable[byte(crc>>24)^c]
		}
	}
	if crc != want {
		return nil, fmt.Errorf("ogg: page %d checksum mismatch: %w", p.sequence, mediaformat.ErrInvalidData)
	}
	return p, nil
}

// packets splits the page body by its lacing table. Each part is a
// packet or a piece of one; complete reports for each whether the packet
// ends on this page (a lacing value below 255 closes it).
func (p *page) packets() (parts [][]byte, complete []bool) {
	pos, start := 0, 0
	for i, s := range p.segments {
		pos += int(s)
		if s < 255 {
			parts = append(parts, p.body[start:pos])
			complete = append(complete, true)
			start = pos
		} else if i == len(p.segments)-1 {
			parts = append(parts, p.body[start:pos])
			complete = append(complete, false)
		}
	}
	return parts, complete
}

// encode serializes the page with its checksum.
func (p *page) encode() []byte {
	b := make([]byte, headerSize, headerSize+len(p.segments)+len(p.body))
	copy(b, "OggS")
	b[5] = p.flags
	binary.LittleEndian.PutUint64(b[6:], uint64(p.granule))
	binary.LittleEndian.PutUint32(b[14:], p.serial)
	binary.LittleEndian.PutUint32(b[18:], p.sequence)
	b[26] = byte(len(p.segments))
	b = append(b, p.segments...)
	b = append(b, p.body...)
	binary.LittleEndian.PutUint32(b[22:], checksum(b))
	return b
}

// lacing returns the lacing values of a packet of n bytes.
func lacing(n int) []byte {
	out := make([]byte, 0, n/255+1)
	for n >= 255 {
		out = append(out, 255)
		n -= 255
	}
	return append(out, byte(n))
}

var errNotOpus = errors.New("ogg: the first stream is not Opus")
