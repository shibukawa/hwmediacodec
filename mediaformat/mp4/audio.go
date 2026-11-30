package mp4

import (
	"fmt"
	"io"
	"math"
	"time"

	"github.com/shibukawa/hwmediacodec/mediaformat"
	"github.com/shibukawa/hwmediacodec/mediaformat/aac"
	"github.com/shibukawa/hwmediacodec/mediaformat/internal/timescale"
	"github.com/shibukawa/hwmediacodec/mediaformat/opus"
)

// opusPreroll is how far before a seek target an Opus decoder has to start
// for its output to have converged (RFC 7845, section 4.6).
const opusPreroll = 80 * time.Millisecond

// AudioTrack is the decodable audio track of a file: AAC ("mp4a") or Opus.
type AudioTrack struct {
	Track
	format mediaformat.AudioFormat
}

func (d *Demuxer) newAudioTrack(t *Track) *AudioTrack {
	entry := t.entry
	if entry == nil || t.TimeScale == 0 {
		return nil
	}
	a := &AudioTrack{Track: *t}
	f := &a.format
	switch entry.typ {
	case "mp4a":
		esds := entry.child("esds")
		if esds == nil || len(esds.payload) < 4 {
			return nil
		}
		objectType, asc := aac.ParseESDescriptor(esds.payload[4:])
		if objectType != aac.ObjectTypeIndicationAudio || asc == nil {
			return nil
		}
		cfg, err := aac.ParseConfig(asc)
		if err != nil {
			return nil
		}
		f.Codec = mediaformat.AAC
		f.Config = asc
		f.SampleRate = cfg.OutputSampleRate()
		f.Channels = cfg.OutputChannels()
		if f.Channels == 0 {
			f.Channels = int(entry.channels)
		}
		f.FrameSamples = cfg.OutputFrameSamples()
	case "Opus", "opus":
		dops := entry.child("dOps")
		if dops == nil {
			return nil
		}
		r := reader{b: dops.payload}
		r.u8() // version
		head := opus.Head{Channels: int(r.u8()), PreSkip: int(r.u16()), InputSampleRate: int(r.u32()), OutputGain: int16(r.u16()), MappingFamily: r.u8()}
		if head.MappingFamily != 0 {
			streams, coupled := r.u8(), r.u8()
			head.Mapping = append([]byte{streams, coupled}, r.take(head.Channels)...)
		}
		if r.err != nil {
			return nil
		}
		f.Codec = mediaformat.Opus
		f.Config = head.Marshal()
		f.SampleRate = opus.SampleRate
		f.Channels = head.Channels
		f.Delay = head.PreSkip
		if len(a.samples) > 0 {
			f.FrameSamples = int(timescale.Rescale(int64(a.dur(0)), int64(t.TimeScale), opus.SampleRate))
		}
	default:
		return nil
	}
	if t.editStart > 0 {
		// The edit list is where a muxer records the samples to drop.
		f.Delay = int(timescale.Rescale(t.editStart, int64(t.TimeScale), int64(f.SampleRate)))
	}
	return a
}

// Format describes the stream: hand it to an audio decoder (audiocodec.NewDecoder takes it converted to audiocodec.Format).
// Its Delay is the start of the presentation according to the edit list
// (for Opus without one, the pre-skip of the stream).
func (a *AudioTrack) Format() mediaformat.AudioFormat {
	f := a.format
	f.Config = append([]byte(nil), f.Config...)
	return f
}

// Packet reads sample i as a decoder packet with the times as stored. Its
// Duration ends at the end of the presentation, which the edit list may
// set before the end of the last sample.
func (a *AudioTrack) Packet(i int) (mediaformat.Packet, error) {
	s, err := a.Sample(i)
	if err != nil {
		return mediaformat.Packet{}, err
	}
	p := mediaformat.Packet{Data: s.Data, PTS: s.PTS, DTS: s.DTS, Duration: int64(s.Duration), Keyframe: true}
	// The packets that run past the end of the presentation (the padding
	// of the last one, which the edit list cuts off) are shortened to it.
	if p.PTS+p.Duration > a.presEnd {
		p.Duration = max(a.presEnd-p.PTS, 0)
	}
	return p, nil
}

// AudioPacketSource reads an audio track as a stream of packets: a
// mediaformat.PacketSeeker.
//
// The packets' PTS is in the track's time scale with the edit list
// applied, like PacketSource's: the presentation starts at 0, so the
// packets that carry the encoder's delay start before it and the samples
// decoded from them up to 0 are the ones to drop.
type AudioPacketSource struct {
	a    *AudioTrack
	next int
}

// PacketSource returns a packet source positioned at the first sample.
func (a *AudioTrack) PacketSource() *AudioPacketSource { return &AudioPacketSource{a: a} }

// Format describes the stream (see AudioTrack.Format).
func (s *AudioPacketSource) Format() mediaformat.AudioFormat { return s.a.Format() }

// Codec implements mediaformat.PacketReader.
func (s *AudioPacketSource) Codec() mediaformat.Codec { return s.a.format.Codec }

// TimeScale implements mediaformat.PacketReader: the track's time scale.
func (s *AudioPacketSource) TimeScale() int32 { return int32(s.a.TimeScale) }

// ReadPacket implements mediaformat.PacketReader.
func (s *AudioPacketSource) ReadPacket() (mediaformat.Packet, error) {
	if s.next >= s.a.SampleCount() {
		return mediaformat.Packet{}, io.EOF
	}
	p, err := s.a.Packet(s.next)
	if err != nil {
		return mediaformat.Packet{}, err
	}
	s.next++
	p.PTS -= s.a.MediaTimeOffset
	p.DTS -= s.a.MediaTimeOffset
	return p, nil
}

// SeekKeyframe implements mediaformat.PacketSeeker. Every audio packet
// decodes on its own, but the first samples after a jump are not right
// until the decoder has run in: the reader is positioned that much before
// t (one packet for AAC, 80 ms for Opus) and the presentation time of the
// packet it stands at is returned. Flush the decoder, decode from there
// and drop the samples before t.
func (s *AudioPacketSource) SeekKeyframe(t time.Duration) (time.Duration, error) {
	a := s.a
	if len(a.samples) == 0 {
		return 0, fmt.Errorf("mp4: track %d has no samples", a.ID)
	}
	if a.format.Codec == mediaformat.Opus {
		t -= opusPreroll
	}
	// The last sample that starts at or before t. Compare durations so
	// converting a long-running stream does not overflow t * TimeScale.
	lo, hi := 0, len(a.samples)
	for lo < hi {
		mid := (lo + hi) / 2
		if a.PresentationTime(a.samples[mid].dts) <= t {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	i := max(lo-1, 0)
	if a.format.Codec == mediaformat.AAC && i > 0 {
		i--
	}
	s.next = i
	return a.PresentationTime(a.samples[i].dts), nil
}

// Length implements mediaformat.PacketSeeker.
func (s *AudioPacketSource) Length() time.Duration { return s.a.PresentationLength() }

var _ mediaformat.PacketSeeker = (*AudioPacketSource)(nil)

// AudioWriter receives encoder packets for an audio track.
type AudioWriter struct {
	*trackWriter
	format mediaformat.AudioFormat
	// frame is the duration of a packet that does not give its own.
	frame uint32
}

// AddAudioTrack adds an AAC or Opus track whose samples are written with
// WritePacket: pass what the encoder reports (audiocodec.Encoder.Format, converted to mediaformat.AudioFormat). The time scale is the unit of
// Packet.PTS and Packet.Duration, which for an encoder opened without
// WithTimeScale is the sample rate. The encoder's delay goes into the
// track's edit list, so that players start at the first real sample.
func (m *Muxer) AddAudioTrack(format mediaformat.AudioFormat, timeScale uint32) (*AudioWriter, error) {
	if format.Codec != mediaformat.AAC && format.Codec != mediaformat.Opus {
		return nil, fmt.Errorf("mp4: cannot write %s samples", format.Codec)
	}
	if format.SampleRate <= 0 || format.Channels <= 0 || timeScale == 0 || timeScale > math.MaxInt32 {
		return nil, fmt.Errorf("mp4: an audio track needs a sample rate, a channel count and a time scale, got %d Hz, %d channels and %d", format.SampleRate, format.Channels, timeScale)
	}
	a := &AudioWriter{format: format}
	a.format.Config = append([]byte(nil), format.Config...)
	if _, err := a.sampleEntry(); err != nil {
		return nil, err
	}
	a.frame = uint32(timescale.Rescale(int64(format.FrameSamples), int64(format.SampleRate), int64(timeScale)))
	a.trackWriter = m.addTrack(timeScale, a.buildTrak)
	a.trackWriter.skip = timescale.Rescale(int64(format.Delay), int64(format.SampleRate), int64(timeScale))
	return a, nil
}

// WritePacket writes one packet from an audio encoder.
func (a *AudioWriter) WritePacket(p mediaformat.Packet) error {
	if p.Duration > math.MaxUint32 {
		return fmt.Errorf("mp4: audio sample duration exceeds the 32-bit field")
	}
	dur := uint32(p.Duration)
	if p.Duration <= 0 {
		dur = a.frame
	}
	return a.m.write(a.trackWriter, p.Data, outSample{dts: p.PTS, pts: p.PTS, dur: dur, sync: true})
}

// sampleEntry encodes the mp4a/Opus sample entry with its header.
func (a *AudioWriter) sampleEntry() ([]byte, error) {
	f := a.format
	rate := uint16(0) // a rate that does not fit the field is left to the codec configuration
	if f.SampleRate < 1<<16 {
		rate = uint16(f.SampleRate)
	}
	var w writer
	switch f.Codec {
	case mediaformat.AAC:
		asc := f.Config
		if len(asc) == 0 {
			var err error
			if asc, err = aac.LCConfig(f.SampleRate, f.Channels); err != nil {
				return nil, fmt.Errorf("mp4: %w", err)
			}
		}
		var esds writer
		p := esds.startFull("esds", 0, 0)
		esds.bytes(aac.ESDescriptor(asc, 0))
		esds.end(p)
		w.audioSampleEntry("mp4a", uint16(f.Channels), rate, esds.b)
	default:
		head := opus.Head{Channels: f.Channels, PreSkip: f.Delay, InputSampleRate: f.SampleRate}
		if len(f.Config) > 0 {
			var err error
			if head, err = opus.ParseHead(f.Config); err != nil {
				return nil, fmt.Errorf("mp4: %w", err)
			}
		}
		var dops writer
		p := dops.start("dOps")
		dops.u8(0)
		dops.u8(byte(head.Channels))
		dops.u16(uint16(head.PreSkip))
		dops.u32(uint32(head.InputSampleRate))
		dops.u16(uint16(head.OutputGain))
		dops.u8(head.MappingFamily)
		if head.MappingFamily != 0 && len(head.Mapping) >= 2 {
			dops.bytes(head.Mapping)
		}
		dops.end(p)
		w.audioSampleEntry("Opus", uint16(head.Channels), opus.SampleRate, dops.b)
	}
	return w.b, nil
}

func (a *AudioWriter) buildTrak(t *trackWriter) (trakParts, error) {
	entry, err := a.sampleEntry()
	if err != nil {
		return trakParts{}, err
	}
	return trakParts{handler: "soun", handlerName: "SoundHandler", entry: entry, volume: 0x0100, language: packLanguage("und")}, nil
}
