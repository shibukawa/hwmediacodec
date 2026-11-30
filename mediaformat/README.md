# mediaformat

`github.com/shibukawa/hwmediacodec/mediaformat` splits and assembles media
files: it turns the samples of a container into packets with their timing
and track description (codec name, rate, channel count, configuration
bytes), and packets back into a file. It is pure Go and depends on nothing
but the standard library: no cgo, no purego, no other module.

| Package | What it is |
| --- | --- |
| `mediaformat` | `Codec` (a plain string: `"h264"`, `"hevc"`, `"av1"`, `"aac"`, `"opus"`), `Packet`, `AudioFormat`, the `PacketReader` / `PacketSeeker` / `PacketWriter` interfaces, `ErrInvalidData` |
| `mediaformat/mp4` | MP4, M4A and MOV: demuxer (H.264, HEVC and AV1 video, AAC and Opus audio, other tracks copied through), progressive muxer, fMP4 segmenter for HLS |
| `mediaformat/webm` | WebM/Matroska with AV1 video and Opus audio: demuxer (live files of unknown size too) and muxer with Cues |
| `mediaformat/ogg` | Ogg Opus (`.opus`): reader with seeking and end trimming, writer |
| `mediaformat/adts` | AAC in ADTS framing (`.aac` files) |
| `mediaformat/ivf` | IVF, the raw AV1 file |
| `mediaformat/annexb` | H.264/HEVC Annex-B byte streams: NAL units, access units, length-prefixed conversion |
| `mediaformat/aac` | AudioSpecificConfig, the MPEG-4 ES_Descriptor of an esds box, ADTS headers |
| `mediaformat/opus` | OpusHead, packet durations from the TOC |

```go
d, _ := mp4.Open("movie.mp4")
v := d.Video()                          // codec, size, time scale
src := v.PacketSource()                 // a mediaformat.PacketSeeker
p, _ := src.ReadPacket()                // Annex-B access unit, SPS/PPS in front of keyframes

a := d.Audio()                          // AAC or Opus
f := a.Format()                         // codec, rate, channels, Config, Delay

m, _ := mp4.Create("out.mp4")
vw, _ := m.AddVideoTrack(mediaformat.HEVC, 90000) // parameter sets from the first keyframe
aw, _ := m.AddAudioTrack(f, uint32(f.SampleRate))
vw.WritePacket(p)
m.Close()
```

The codecs live elsewhere and use these types directly:
[`hwmediacodec`](..) (hardware video) takes `mediaformat.Packet` as its
`Packet`, and [`audiocodec`](../audiocodec) (AAC and Opus with the
operating system's codecs) has a `Packet` and a `Format` with the same
fields, so `audiocodec.Packet(p)` and `mediaformat.AudioFormat(enc.Format())`
convert between them.

Files are treated as untrusted input: sizes and counts are checked against
the file before anything is allocated (`mp4.MaxSamples`,
`mp4.MaxMovieHeaderSize`, `ogg.MaxPacketSize`, ...). The tests compare
with ffmpeg and ffprobe where they are installed. See the
[guide](../GUIDE.md#mp4-files) for the details of each format.
