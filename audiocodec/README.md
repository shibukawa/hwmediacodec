# audiocodec

`github.com/shibukawa/hwmediacodec/audiocodec` decodes and encodes AAC and
Opus: packets in, interleaved PCM (16-bit or float) out, and back. It
uses the codecs the platform already has and bundles none, loading them
at run time without cgo (purego, `golang.org/x/sys` on Windows):

| Platform | Backend | AAC dec | AAC enc | Opus dec | Opus enc |
| --- | --- | :-: | :-: | :-: | :-: |
| macOS, iOS | AudioToolbox | ✅ | ✅ | ✅ | ✅ |
| Android | NDK MediaCodec | ✅ | ✅ | ✅ | ✅ |
| Linux | libavcodec, libfdk-aac, libopus (when installed) | ✅ | ✅ | ✅ | ✅ |
| Windows | Media Foundation | ✅ | ✅ | ⚠️ | |
| Browser (`GOOS=js`) | WebCodecs | ✅ | ✅ (not Firefox) | ✅ | ✅ |

It depends on no other module of the repository: the stream description
(`Format`) and the packets (`Packet`) are its own, with the fields of
`mediaformat.AudioFormat` and `mediaformat.Packet`, so a conversion takes
them from a container and back:

```go
d, _ := mp4.Open("movie.mp4")                         // mediaformat/mp4
src := d.Audio().PacketSource()
dec, _ := audiocodec.NewDecoder(ctx, audiocodec.Format(src.Format()))
p, _ := src.ReadPacket()
dec.Send(ctx, audiocodec.Packet(p))
f, _ := dec.Receive(ctx)                              // f.Int16s(), f.SampleRate, f.Channels

enc, _ := audiocodec.NewEncoder(ctx, audiocodec.Opus, 48000, 2, audiocodec.WithBitrate(96_000))
enc.Send(ctx, audiocodec.S16Frame(samples, 48000, 2, 0))
q, _ := enc.Receive(ctx)                              // enc.Format() describes the stream
w.WritePacket(mediaformat.Packet(q))
```

`AUDIOCODEC_BACKENDS` restricts and orders the backends (on Linux
`libopus`, `libavcodec`, `fdk-aac`). The codecs run in software
everywhere; the library contains no codec of its own and no resampler.
See the [guide](../GUIDE.md#audio) for timing, encoder delay and the AAC
licensing situation, and the platform reports of the repository for what
each backend was verified on.
