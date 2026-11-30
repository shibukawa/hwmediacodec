// Package codec holds the types the audio backends and the public
// package share.
package codec

import (
	"errors"
	"fmt"
)

// Codec names a compressed audio format; it is a plain string so that the
// codec name a container reports can be handed over as it is.
type Codec = string

const (
	// AAC is MPEG-4 AAC. A Packet holds one raw access unit (no ADTS
	// header); see Format.Config.
	AAC Codec = "aac"
	// Opus is the Opus codec (RFC 6716). A Packet holds one Opus packet.
	Opus Codec = "opus"
)

// IsAudio reports whether c is a codec of this module.
func IsAudio(c Codec) bool { return c == AAC || c == Opus }

// Direction selects decoding or encoding.
type Direction uint8

const (
	Decode Direction = iota + 1
	Encode
)

func (d Direction) String() string {
	switch d {
	case Decode:
		return "decode"
	case Encode:
		return "encode"
	}
	return fmt.Sprintf("direction(%d)", uint8(d))
}

// RateControl selects how an encoder spends its bitrate.
type RateControl uint8

const (
	// VBR targets the configured bitrate on average and lets the size of
	// individual packets vary with content.
	VBR RateControl = iota + 1
	// CBR holds the bitrate constant, for streaming paths that require a
	// steady rate.
	CBR
)

func (r RateControl) String() string {
	switch r {
	case VBR:
		return "vbr"
	case CBR:
		return "cbr"
	}
	return fmt.Sprintf("ratecontrol(%d)", uint8(r))
}

// Capability is one codec/direction pair a backend serves.
type Capability struct {
	Backend   string
	Codec     Codec
	Direction Direction
}

// Packet is one compressed audio packet with its timing. Its fields are
// those of mediaformat.Packet, so the two convert into each other.
type Packet struct {
	Data []byte
	// PTS is the presentation timestamp in time scale units.
	PTS int64
	// DTS is the decode timestamp; for audio it equals PTS.
	DTS int64
	// Keyframe is true for every audio packet.
	Keyframe bool
	// Duration is the presentation duration in time scale units, or 0
	// when it is not known. Encoders set it (the last packet of a stream
	// is shorter than the others by the padding it carries).
	Duration int64
}

var (
	// ErrUnsupported is matched by errors.Is for every unsupported codec,
	// direction, format or platform. The concrete error is
	// *UnsupportedError.
	ErrUnsupported = errors.New("audiocodec: unsupported")
	// ErrAgain means "nothing to do right now": Receive has no output and
	// the caller should Send more input, or Send cannot accept input until
	// Receive has drained output.
	ErrAgain = errors.New("audiocodec: try again")
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("audiocodec: closed")
	// ErrInvalidData is returned for input that is not a usable bitstream
	// or frame.
	ErrInvalidData = errors.New("audiocodec: invalid data")
)

// UnsupportedError explains which combination is unsupported and why.
type UnsupportedError struct {
	Backend   string
	Codec     Codec
	Direction Direction
	Reason    string
}

func (e *UnsupportedError) Error() string {
	b := e.Backend
	if b == "" {
		b = "any backend"
	}
	return fmt.Sprintf("audiocodec: %s %s is unsupported by %s: %s", e.Codec, e.Direction, b, e.Reason)
}

// Is reports true for ErrUnsupported so errors.Is(err, ErrUnsupported) works.
func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

// BackendError carries a native status code from a backend call.
type BackendError struct {
	Backend string
	Op      string
	Status  int64
	Message string
}

func (e *BackendError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("audiocodec: %s: %s failed: %s (status %d)", e.Backend, e.Op, e.Message, e.Status)
	}
	return fmt.Sprintf("audiocodec: %s: %s failed with status %d", e.Backend, e.Op, e.Status)
}
