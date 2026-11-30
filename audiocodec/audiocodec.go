// Package audiocodec decodes and encodes AAC and Opus with the codecs the
// platform already has: packets in, interleaved PCM out, and back.
//
// The codecs are the operating system's own and run in software on every
// platform; nothing is bundled and nothing needs cgo:
//
//   - macOS and iOS: AudioToolbox
//   - Windows: the Media Foundation transforms
//   - Linux: libopus for Opus, libavcodec (FFmpeg) and libfdk-aac for AAC,
//     whichever the distribution installed
//   - Android: the NDK MediaCodec framework codecs
//   - browsers (GOOS=js): WebCodecs AudioDecoder and AudioEncoder
//
// The native libraries are loaded at run time (github.com/ebitengine/purego,
// golang.org/x/sys on Windows); a platform without them reports no
// capability and NewDecoder and NewEncoder return ErrUnsupported.
//
// The package knows nothing about files. Packets and the stream format
// come from a container library such as
// github.com/shibukawa/hwmediacodec/mediaformat, whose Packet and
// AudioFormat have the same fields as Packet and Format here, so a plain
// conversion carries them across:
//
//	src := track.PacketSource() // *mp4.AudioPacketSource
//	dec, err := audiocodec.NewDecoder(ctx, audiocodec.Format(src.Format()))
//	...
//	p, err := src.ReadPacket()
//	if err := dec.Send(ctx, audiocodec.Packet(p)); err != nil { ... }
//	f, err := dec.Receive(ctx) // interleaved samples in f.Data, see f.Int16s
//
//	enc, err := audiocodec.NewEncoder(ctx, audiocodec.AAC, 48000, 2,
//		audiocodec.WithBitrate(128_000))
//	...
//	if err := enc.Send(ctx, audiocodec.S16Frame(samples, 48000, 2, pts)); err != nil { ... }
//	p, err := enc.Receive(ctx) // one raw AAC access unit; enc.Format() describes the stream
//	w.WritePacket(mediaformat.Packet(p))
package audiocodec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
)

// Codec names a compressed audio format. It is a plain string, like the
// codec names of mediaformat.
type Codec = codec.Codec

const (
	// AAC is MPEG-4 AAC. A Packet holds one raw access unit (no ADTS
	// header); see Format.Config.
	AAC = codec.AAC
	// Opus is the Opus codec (RFC 6716). A Packet holds one Opus packet.
	Opus = codec.Opus
)

type (
	// Packet is one compressed audio packet. Its fields are those of
	// mediaformat.Packet, so the two convert into each other.
	Packet = codec.Packet
	// Format describes a compressed audio stream: what a decoder needs
	// before the first packet and what an encoder produces. Its fields are
	// those of mediaformat.AudioFormat, so the two convert into each other.
	Format = codec.AudioFormat
	// SampleFormat is the memory layout of the samples of a Frame.
	SampleFormat = codec.SampleFormat
	// Frame is a run of interleaved PCM samples in Go memory.
	Frame = codec.AudioFrame
	// Decoder turns packets into frames.
	Decoder = codec.AudioDecoder
	// Encoder turns frames into packets.
	Encoder = codec.AudioEncoder
	// Direction selects decoding or encoding.
	Direction = codec.Direction
	// RateControl selects how an encoder spends its bitrate.
	RateControl = codec.RateControl
	// Capability is one codec/direction pair a backend serves.
	Capability = codec.Capability
	// UnsupportedError explains which combination is unsupported and why.
	UnsupportedError = codec.UnsupportedError
	// BackendError carries a native status code from a backend call.
	BackendError = codec.BackendError
)

const (
	// S16 is signed 16-bit integer PCM.
	S16 = codec.S16
	// F32 is 32-bit floating point PCM with full scale at -1 and 1.
	F32 = codec.F32

	Decode = codec.Decode
	Encode = codec.Encode

	// VBR (the default) targets the bitrate on average.
	VBR = codec.VBR
	// CBR holds the bitrate constant.
	CBR = codec.CBR
)

var (
	// ErrUnsupported is matched by errors.Is for every unsupported codec,
	// direction, format or platform.
	ErrUnsupported = codec.ErrUnsupported
	// ErrAgain means "nothing to do right now": Receive has no output and
	// the caller should Send more input, or Send cannot accept input until
	// Receive has drained output.
	ErrAgain = codec.ErrAgain
	// ErrClosed is returned after Close.
	ErrClosed = codec.ErrClosed
	// ErrInvalidData is returned for input that is not a usable packet or
	// frame.
	ErrInvalidData = codec.ErrInvalidData
)

// maxConfig bounds Format.Config. An AudioSpecificConfig or an OpusHead is
// a few dozen bytes, a program config element included.
const maxConfig = 1 << 16

// S16Frame wraps interleaved 16-bit samples as an encoder input frame
// without copying: the frame shares the slice, which must stay untouched
// until Encoder.Send has returned. The opposite direction is
// Frame.Int16s.
func S16Frame(samples []int16, sampleRate, channels int, pts int64) *Frame {
	return codec.S16Frame(samples, sampleRate, channels, pts)
}

// F32Frame wraps interleaved floating point samples as an encoder input
// frame without copying, for an encoder opened with WithSampleFormat(F32).
// The opposite direction is Frame.Float32s.
func F32Frame(samples []float32, sampleRate, channels int, pts int64) *Frame {
	return codec.F32Frame(samples, sampleRate, channels, pts)
}

// backendsEnv names the environment variable that restricts the backends
// Probe, NewDecoder and NewEncoder consider and sets their order: a
// comma-separated list of backend names as reported in Capability.Backend
// (for example "libavcodec" to decode AAC with FFmpeg's library on a Linux
// machine that has libfdk-aac as well). Unset or empty means every
// backend in its built-in order.
const backendsEnv = "AUDIOCODEC_BACKENDS"

// backends returns the backends to consult, honouring backendsEnv.
func backends() []codec.AudioBackend {
	all := codec.AudioBackends()
	list := os.Getenv(backendsEnv)
	if strings.TrimSpace(list) == "" {
		return all
	}
	out := []codec.AudioBackend{}
	seen := map[string]bool{}
	for _, name := range strings.Split(list, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if seen[name] {
			continue
		}
		seen[name] = true
		for _, b := range all {
			if b.Name() == name {
				out = append(out, b)
			}
		}
	}
	return out
}

// Probe lists what the backends of this platform offer. It returns an
// empty (non-nil) slice, not an error, when nothing is present.
func Probe(ctx context.Context) ([]Capability, error) {
	out := []Capability{}
	for _, b := range backends() {
		caps, err := b.ProbeAudio(ctx)
		if err != nil {
			return out, fmt.Errorf("audiocodec: probe %s: %w", b.Name(), err)
		}
		out = append(out, caps...)
	}
	return out, nil
}

// NewDecoder opens a decoder for the stream format describes on the first
// backend that supports it. A container track reports its format and an
// Encoder reports the one of its output; for a stream from elsewhere fill
// in the codec, the sample rate and the channel count. The error matches
// ErrUnsupported (and is an *UnsupportedError) when no backend can serve
// the request.
//
// Every packet yields one frame of interleaved samples (S16 unless
// WithSampleFormat says otherwise) that carries the packet's PTS. The
// decoder returns all the samples a stream codes: the Format.Delay
// samples at its start, which lie before PTS 0 in a stream that starts
// there, and the padding of its last packet are for the caller to drop.
func NewDecoder(ctx context.Context, format Format, opts ...DecoderOption) (Decoder, error) {
	cfg := codec.AudioDecoderConfig{Format: format, SampleFormat: S16}
	for _, o := range opts {
		o.applyDecoder(&cfg)
	}
	switch {
	case !codec.IsAudio(format.Codec):
		return nil, &UnsupportedError{Codec: format.Codec, Direction: Decode, Reason: "not an audio codec of this package (AAC, Opus)"}
	case format.SampleRate < 0 || format.Channels < 0:
		return nil, fmt.Errorf("audiocodec: sample rate and channel count must not be negative, got %d Hz and %d channels", format.SampleRate, format.Channels)
	case format.SampleRate > math.MaxInt32 || format.Channels > math.MaxInt32 || format.FrameSamples < 0 || format.FrameSamples > math.MaxInt32 || format.Delay < 0 || format.Delay > math.MaxInt32:
		return nil, fmt.Errorf("audiocodec: audio stream format is out of range")
	case len(format.Config) > maxConfig:
		return nil, fmt.Errorf("audiocodec: an audio configuration of %d bytes is larger than %d", len(format.Config), maxConfig)
	}
	var unsupported error
	for _, b := range backends() {
		d, err := b.NewAudioDecoder(ctx, cfg)
		if err == nil {
			return d, nil
		}
		if !errors.Is(err, ErrUnsupported) {
			return nil, err
		}
		unsupported = codec.PreferUnsupported(unsupported, err)
	}
	if unsupported != nil {
		return nil, codec.PlainUnsupported(unsupported)
	}
	return nil, &UnsupportedError{Codec: format.Codec, Direction: Decode, Reason: "no audio backend is available on this platform"}
}

// NewEncoder opens an encoder for c that takes interleaved samples at the
// given rate and channel count (S16 unless WithSampleFormat says
// otherwise) on the first backend that supports it. The error matches
// ErrUnsupported (and is an *UnsupportedError) when no backend can serve
// the request, including a sample rate or a bitrate the codec does not
// offer.
//
// Without options the encoder uses the backend's default bitrate. PTS and
// Packet.Duration count in samples (the time scale is the sample rate)
// unless WithTimeScale sets another unit. The first packets of a stream
// have a PTS before that of the first frame: an encoder starts
// Format.Delay samples early (see Encoder.Format).
func NewEncoder(ctx context.Context, c Codec, sampleRate, channels int, opts ...EncoderOption) (Encoder, error) {
	cfg := codec.AudioEncoderConfig{
		Codec:        c,
		SampleRate:   sampleRate,
		Channels:     channels,
		SampleFormat: S16,
		RateControl:  VBR,
	}
	for _, o := range opts {
		o.applyEncoder(&cfg)
	}
	if cfg.TimeScale == 0 {
		cfg.TimeScale = int32(min(sampleRate, math.MaxInt32))
	}
	switch {
	case !codec.IsAudio(c):
		return nil, &UnsupportedError{Codec: c, Direction: Encode, Reason: "not an audio codec of this package (AAC, Opus)"}
	case sampleRate <= 0 || channels <= 0:
		return nil, fmt.Errorf("audiocodec: sample rate and channel count must be positive, got %d Hz and %d channels", sampleRate, channels)
	case sampleRate > math.MaxInt32 || channels > math.MaxInt32:
		return nil, fmt.Errorf("audiocodec: audio stream format is out of range")
	case cfg.TimeScale < 0:
		return nil, fmt.Errorf("audiocodec: time scale must be positive, got %d", cfg.TimeScale)
	case cfg.Bitrate < 0 || cfg.Bitrate > math.MaxInt32:
		return nil, fmt.Errorf("audiocodec: bitrate is out of range, got %d", cfg.Bitrate)
	case cfg.RateControl != VBR && cfg.RateControl != CBR:
		return nil, fmt.Errorf("audiocodec: unknown rate control %s", cfg.RateControl)
	}
	var unsupported error
	for _, b := range backends() {
		e, err := b.NewAudioEncoder(ctx, cfg)
		if err == nil {
			return e, nil
		}
		if !errors.Is(err, ErrUnsupported) {
			return nil, err
		}
		unsupported = codec.PreferUnsupported(unsupported, err)
	}
	if unsupported != nil {
		return nil, codec.PlainUnsupported(unsupported)
	}
	return nil, &UnsupportedError{Codec: c, Direction: Encode, Reason: "no audio backend is available on this platform"}
}

// DecoderOption configures NewDecoder.
type DecoderOption interface {
	applyDecoder(*codec.AudioDecoderConfig)
}

// EncoderOption configures NewEncoder.
type EncoderOption interface {
	applyEncoder(*codec.AudioEncoderConfig)
}

// Option is accepted by both NewDecoder and NewEncoder.
type Option interface {
	DecoderOption
	EncoderOption
}

type option struct {
	dec func(*codec.AudioDecoderConfig)
	enc func(*codec.AudioEncoderConfig)
}

func (o option) applyDecoder(c *codec.AudioDecoderConfig) { o.dec(c) }
func (o option) applyEncoder(c *codec.AudioEncoderConfig) { o.enc(c) }

type encoderOption func(*codec.AudioEncoderConfig)

func (f encoderOption) applyEncoder(c *codec.AudioEncoderConfig) { f(c) }

// WithSampleFormat sets the format of the samples a decoder returns and an
// encoder is given: S16 (the default) or F32.
func WithSampleFormat(f SampleFormat) Option {
	return option{
		dec: func(c *codec.AudioDecoderConfig) { c.SampleFormat = f },
		enc: func(c *codec.AudioEncoderConfig) { c.SampleFormat = f },
	}
}

// WithTimeScale sets the number of PTS units per second of an encoder's
// frames and packets. The default is the sample rate, so that timestamps
// count samples. (A decoder hands the PTS of each packet on unchanged,
// whatever its unit.)
func WithTimeScale(unitsPerSecond int32) EncoderOption {
	return encoderOption(func(c *codec.AudioEncoderConfig) { c.TimeScale = unitsPerSecond })
}

// WithBitrate sets the target bitrate in bits per second. The rate
// control mode is VBR unless WithRateControl(CBR) is also given.
func WithBitrate(bitsPerSecond int) EncoderOption {
	return encoderOption(func(c *codec.AudioEncoderConfig) { c.Bitrate = bitsPerSecond })
}

// WithRateControl selects VBR (default) or CBR for the bitrate given with
// WithBitrate. Backends that cannot do CBR report ErrUnsupported.
func WithRateControl(rc RateControl) EncoderOption {
	return encoderOption(func(c *codec.AudioEncoderConfig) { c.RateControl = rc })
}
