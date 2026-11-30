// Command hwmediacodec probes the hardware codecs on this machine, checks
// everything the library does on it, decodes elementary streams, encodes
// raw frames and transcodes between the two.
//
//	hwmediacodec probe
//	hwmediacodec check [-auto] [-o hwmediacodec-report.md] [-playback=false] [-webrtc=false]
//	hwmediacodec decode [-codec h264|hevc|av1] [-format nv12|rgba|bgra] [-decode-order] [-o out.raw] [-hash] file
//	hwmediacodec encode -size WxH [-format nv12|rgba|bgra] [-codec h264|hevc|av1] [encode flags] -o out.h264 in.raw
//	hwmediacodec transcode [-in h264|hevc|av1] [-codec h264|hevc|av1] [encode flags] -o out.hevc in.h264
//	hwmediacodec decode-audio [-format s16|f32] [-o out.pcm] in.aac|in.webm|in.mp4
//	hwmediacodec encode-audio [-codec aac|opus] [-rate 48000] [-channels 2] [-bitrate 128k] [-cbr] -o out.aac|out.webm|out.mp4 in.pcm
//
// H.264 and HEVC input and output is a raw Annex-B stream; AV1 input and
// output is an IVF file (one temporal unit per frame, as ffmpeg -f ivf
// writes it).
//
// Encode flags: -rate 30 -bitrate 4M -cbr -quality 0.7 -gop 60 -bframes
// -lowlatency -profile baseline|main|high -software.
//
// The audio commands go through the system's AAC and Opus codecs:
// decode-audio writes every sample of an .aac file or of the audio track
// of an MP4 file as raw interleaved samples, and encode-audio turns raw
// 16-bit samples into an .aac file or an MP4 file.
//
// check runs the automatic checks (decode, encode round trips and audio,
// once per backend), plays the bundled clip and streams the fireworks show
// to the browser over WebRTC, then saves a Markdown report and prints a
// link that opens a GitHub issue with it; see check.go. It is the
// project's official check: please run it and send the report.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/hwmediacodec"
	"github.com/shibukawa/hwmediacodec/cmd/hwmediacodec/checker"
	"github.com/shibukawa/hwmediacodec/mediaformat/annexb"
	"github.com/shibukawa/hwmediacodec/mediaformat/ivf"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "probe":
		err = probe()
	case "check":
		os.Exit(check(os.Args[2:]))
	case "decode":
		err = decode(os.Args[2:])
	case "encode":
		err = encode(os.Args[2:])
	case "transcode":
		err = transcode(os.Args[2:])
	case "decode-audio":
		err = decodeAudio(os.Args[2:])
	case "encode-audio":
		err = encodeAudio(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hwmediacodec:", strings.TrimPrefix(err.Error(), "hwmediacodec: "))
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  hwmediacodec probe
  hwmediacodec check [-auto] [-o hwmediacodec-report.md] [-playback=false] [-webrtc=false]
  hwmediacodec decode [-codec h264|hevc|av1] [-format nv12|rgba|bgra] [-decode-order] [-o out.raw] [-hash] file
  hwmediacodec encode -size WxH [-format nv12|rgba|bgra] [-codec h264|hevc|av1] [encode flags] -o out.h264 in.raw
  hwmediacodec transcode [-in h264|hevc|av1] [-codec h264|hevc|av1] [encode flags] -o out.hevc in.h264
  hwmediacodec decode-audio [-format s16|f32] [-o out.pcm] in.aac|in.webm|in.mp4
  hwmediacodec encode-audio [-codec aac|opus] [-rate 48000] [-channels 2] [-bitrate 128k] [-cbr] -o out.aac|out.webm|out.mp4 in.pcm
h264/hevc input and output is a raw Annex-B stream, av1 an IVF file
encode flags: -rate 30 -bitrate 4M -cbr -quality 0.7 -gop 60 -bframes -lowlatency -profile baseline|main|high -software`)
}

func probe() error {
	caps, err := checker.Probe(context.Background())
	if err != nil {
		return err
	}
	if len(caps) == 0 {
		fmt.Println("no codec backend available on this machine")
		return nil
	}
	for _, c := range caps {
		hw := "software"
		if c.Hardware {
			hw = "hardware"
		}
		line := fmt.Sprintf("%-15s %-5s %-7s %-8s", c.Backend, c.Codec, c.Direction, hw)
		if c.Device != "" {
			line += " " + c.Device
		}
		fmt.Println(strings.TrimRight(line, " "))
	}
	return nil
}

func parseCodec(name string) (hwmediacodec.Codec, error) {
	switch strings.ToLower(name) {
	case "h264", "avc":
		return hwmediacodec.H264, nil
	case "hevc", "h265":
		return hwmediacodec.HEVC, nil
	case "av1":
		return hwmediacodec.AV1, nil
	}
	return "", fmt.Errorf("unknown codec %q", name)
}

// packetReader yields the packets of an input file: Annex-B access units
// for H.264 and HEVC, stamped as 30 fps, or IVF frames (temporal units) for
// AV1 with the file's own timestamps rescaled to DefaultTimeScale.
type packetReader struct {
	codec hwmediacodec.Codec
	next  func() (data []byte, pts int64, err error)
}

func newPacketReader(in io.Reader, c hwmediacodec.Codec) (*packetReader, error) {
	if c != hwmediacodec.AV1 {
		r := annexb.NewReader(in, c)
		var pts int64
		return &packetReader{codec: c, next: func() ([]byte, int64, error) {
			au, err := r.Next()
			if err != nil {
				return nil, 0, err
			}
			p := pts
			pts += ptsStep(30)
			return au, p, nil
		}}, nil
	}
	r, err := ivf.NewReader(in)
	if err != nil {
		return nil, err
	}
	h := r.Header()
	var index int64
	return &packetReader{codec: c, next: func() ([]byte, int64, error) {
		tu, ts, err := r.Next()
		if err != nil {
			return nil, 0, err
		}
		pts := index * ptsStep(30)
		if h.TimebaseDen > 0 {
			pts = int64(ts) * int64(h.TimebaseNum) * int64(hwmediacodec.DefaultTimeScale) / int64(h.TimebaseDen)
		}
		index++
		return tu, pts, nil
	}}, nil
}

// packetReader is a hwmediacodec.PacketReader, which is what a
// DecodeReader pulls from.
func (r *packetReader) Codec() hwmediacodec.Codec { return r.codec }
func (r *packetReader) TimeScale() int32          { return hwmediacodec.DefaultTimeScale }
func (r *packetReader) ReadPacket() (hwmediacodec.Packet, error) {
	data, pts, err := r.next()
	if err != nil {
		return hwmediacodec.Packet{}, err
	}
	return hwmediacodec.Packet{Data: data, PTS: pts}, nil
}

func parseFormat(name string) (hwmediacodec.PixelFormat, error) {
	switch strings.ToLower(name) {
	case "nv12":
		return hwmediacodec.NV12, nil
	case "rgba":
		return hwmediacodec.RGBA, nil
	case "bgra":
		return hwmediacodec.BGRA, nil
	}
	return 0, fmt.Errorf("unknown pixel format %q", name)
}

// rawFrame wraps one tightly packed raw frame.
func rawFrame(buf []byte, f hwmediacodec.PixelFormat, width, height int, pts int64) *hwmediacodec.Frame {
	fr := &hwmediacodec.Frame{Width: width, Height: height, Format: f, PTS: pts}
	off := 0
	for i := 0; i < f.PlaneCount(); i++ {
		rows, rowBytes := f.PlaneLayout(i, width, height)
		fr.Planes = append(fr.Planes, buf[off:off+rows*rowBytes])
		fr.Strides = append(fr.Strides, rowBytes)
		off += rows * rowBytes
	}
	return fr
}

func parseSize(s string) (int, int, error) {
	w, h, ok := strings.Cut(strings.ToLower(s), "x")
	if !ok {
		return 0, 0, fmt.Errorf("size must be WxH, got %q", s)
	}
	width, err1 := strconv.Atoi(w)
	height, err2 := strconv.Atoi(h)
	if err1 != nil || err2 != nil || width <= 0 || height <= 0 {
		return 0, 0, fmt.Errorf("size must be WxH, got %q", s)
	}
	return width, height, nil
}

// parseBitrate accepts plain bits per second or a k/M suffix (e.g. 800k, 4M).
func parseBitrate(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	mult := 1
	switch s[len(s)-1] {
	case 'k', 'K':
		mult, s = 1000, s[:len(s)-1]
	case 'm', 'M':
		mult, s = 1000000, s[:len(s)-1]
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid bitrate %q", s)
	}
	return int(v * float64(mult)), nil
}

// encodeFlags holds the encoder controls shared by encode and transcode.
type encodeFlags struct {
	codec      string
	rate       float64
	bitrate    string
	cbr        bool
	quality    float64
	gop        int
	bframes    bool
	lowLatency bool
	profile    string
	software   bool
}

func addEncodeFlags(fs *flag.FlagSet) *encodeFlags {
	f := &encodeFlags{}
	fs.StringVar(&f.codec, "codec", "h264", "output codec: h264, hevc or av1 (written as IVF)")
	fs.Float64Var(&f.rate, "rate", 30, "frame rate used for timestamps and rate control")
	fs.StringVar(&f.bitrate, "bitrate", "", "target bitrate in bit/s (suffix k or M); default: backend choice")
	fs.BoolVar(&f.cbr, "cbr", false, "constant bitrate instead of variable")
	fs.Float64Var(&f.quality, "quality", 0, "constant quality in (0, 1] instead of a bitrate")
	fs.IntVar(&f.gop, "gop", 0, "keyframe every N frames (0: backend choice)")
	fs.BoolVar(&f.bframes, "bframes", false, "allow B-frames")
	fs.BoolVar(&f.lowLatency, "lowlatency", false, "low-latency live streaming mode")
	fs.StringVar(&f.profile, "profile", "", "coding profile: baseline, main or high")
	fs.BoolVar(&f.software, "software", false, "allow the OS software encoder when no hardware engine exists")
	return f
}

func (f *encodeFlags) options() ([]hwmediacodec.EncoderOption, error) {
	if f.rate <= 0 {
		return nil, errors.New("frame rate must be positive")
	}
	opts := []hwmediacodec.EncoderOption{hwmediacodec.WithFrameRate(f.rate)}
	bitrate, err := parseBitrate(f.bitrate)
	if err != nil {
		return nil, err
	}
	if bitrate > 0 {
		opts = append(opts, hwmediacodec.WithBitrate(bitrate))
	}
	if f.cbr {
		opts = append(opts, hwmediacodec.WithRateControl(hwmediacodec.CBR))
	}
	if f.quality > 0 {
		opts = append(opts, hwmediacodec.WithQuality(f.quality))
	}
	if f.gop > 0 {
		opts = append(opts, hwmediacodec.WithKeyframeInterval(f.gop))
	}
	if f.bframes {
		opts = append(opts, hwmediacodec.WithBFrames())
	}
	if f.lowLatency {
		opts = append(opts, hwmediacodec.WithLowLatency())
	}
	switch strings.ToLower(f.profile) {
	case "":
	case "baseline":
		opts = append(opts, hwmediacodec.WithProfile(hwmediacodec.ProfileBaseline))
	case "main":
		opts = append(opts, hwmediacodec.WithProfile(hwmediacodec.ProfileMain))
	case "high":
		opts = append(opts, hwmediacodec.WithProfile(hwmediacodec.ProfileHigh))
	default:
		return nil, fmt.Errorf("unknown profile %q", f.profile)
	}
	if f.software {
		opts = append(opts, hwmediacodec.WithSoftwareFallback())
	}
	return opts, nil
}

// ptsStep returns the PTS increment per frame for the given rate.
func ptsStep(rate float64) int64 {
	return int64(float64(hwmediacodec.DefaultTimeScale)/rate + 0.5)
}

func openOutput(path string) (*bufio.Writer, func() error, error) {
	if path == "" {
		return bufio.NewWriter(io.Discard), func() error { return nil }, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, err
	}
	return bufio.NewWriter(f), f.Close, nil
}

// packetSink writes encoded packets and keeps statistics. H.264 and HEVC
// access units are concatenated into an Annex-B stream; AV1 temporal units
// go into an IVF file of width x height, stamped in DefaultTimeScale units.
type packetSink struct {
	w             io.Writer
	codec         hwmediacodec.Codec
	width, height int
	ivf           *ivf.Writer
	packets       int
	keyframes     int
	bytes         int
}

// WritePacket makes the sink a hwmediacodec.PacketWriter, which is what an
// EncodeWriter drains the encoder into.
func (s *packetSink) WritePacket(p hwmediacodec.Packet) error {
	if s.codec == hwmediacodec.AV1 {
		if s.ivf == nil {
			s.ivf = ivf.NewWriter(s.w, "AV01", s.width, s.height, 1, uint32(hwmediacodec.DefaultTimeScale))
		}
		if err := s.ivf.WriteFrame(p.Data, uint64(p.PTS)); err != nil {
			return err
		}
	} else if _, err := s.w.Write(p.Data); err != nil {
		return err
	}
	s.packets++
	s.bytes += len(p.Data)
	if p.Keyframe {
		s.keyframes++
	}
	return nil
}

// close finishes an IVF file.
func (s *packetSink) close() error {
	if s.ivf == nil {
		return nil
	}
	return s.ivf.Close()
}

func (s *packetSink) report(what string, width, height int, elapsed time.Duration, rate float64) {
	seconds := float64(s.packets) / rate
	fmt.Fprintf(os.Stderr, "%s %d frames (%dx%d) in %s (%.1f fps); %d bytes, %d keyframes, %.0f kbit/s\n",
		what, s.packets, width, height, elapsed.Round(time.Millisecond), float64(s.packets)/elapsed.Seconds(),
		s.bytes, s.keyframes, float64(s.bytes)*8/seconds/1000)
}

func encode(args []string) (err error) {
	fs := flag.NewFlagSet("encode", flag.ExitOnError)
	size := fs.String("size", "", "input picture size as WxH (required)")
	formatName := fs.String("format", "nv12", "input pixel format: nv12, rgba or bgra")
	out := fs.String("o", "", "write the Annex-B stream (IVF file for av1) to this file")
	ef := addEncodeFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("encode needs exactly one input file of raw frames")
	}
	width, height, err := parseSize(*size)
	if err != nil {
		return err
	}
	format, err := parseFormat(*formatName)
	if err != nil {
		return err
	}
	c, err := parseCodec(ef.codec)
	if err != nil {
		return err
	}
	opts, err := ef.options()
	if err != nil {
		return err
	}
	opts = append(opts, hwmediacodec.WithInputFormat(format))
	in, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer in.Close()
	w, closeOut, err := openOutput(*out)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeOut(); err == nil {
			err = cerr
		}
	}()

	ctx := context.Background()
	enc, err := hwmediacodec.NewEncoder(ctx, c, width, height, opts...)
	if err != nil {
		return err
	}
	defer enc.Close()

	sink := &packetSink{w: w, codec: c, width: width, height: height}
	ew := hwmediacodec.NewEncodeWriter(enc, sink)
	frameSize := format.FrameSize(width, height)
	buf := make([]byte, frameSize)
	r := bufio.NewReaderSize(in, 1<<20)
	step := ptsStep(ef.rate)
	start := time.Now()
	for i := 0; ; i++ {
		if _, err := io.ReadFull(r, buf); err != nil {
			if err == io.EOF {
				break
			}
			if err == io.ErrUnexpectedEOF {
				return fmt.Errorf("input ends inside frame %d (frame size %d bytes)", i, frameSize)
			}
			return err
		}
		f := rawFrame(buf, format, width, height, int64(i)*step)
		if err := ew.WriteFrame(ctx, f); err != nil {
			return fmt.Errorf("encode frame %d: %w", i, err)
		}
	}
	if err := ew.Flush(ctx); err != nil {
		return err
	}
	if err := sink.close(); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	sink.report("encoded", width, height, time.Since(start), ef.rate)
	return nil
}

// transcode decodes an elementary stream and re-encodes it. Frames are
// re-encoded in the order the decoder returns them (decode order), so sources
// with B-frames come out with their pictures reordered; see GUIDE.md.
func transcode(args []string) (err error) {
	fs := flag.NewFlagSet("transcode", flag.ExitOnError)
	inCodec := fs.String("in", "h264", "input codec: h264 or hevc (Annex-B file) or av1 (IVF file)")
	out := fs.String("o", "", "write the Annex-B stream (IVF file for av1) to this file")
	ef := addEncodeFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("transcode needs exactly one input file")
	}
	ic, err := parseCodec(*inCodec)
	if err != nil {
		return err
	}
	oc, err := parseCodec(ef.codec)
	if err != nil {
		return err
	}
	opts, err := ef.options()
	if err != nil {
		return err
	}
	in, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer in.Close()
	w, closeOut, err := openOutput(*out)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeOut(); err == nil {
			err = cerr
		}
	}()

	ctx := context.Background()
	var decOpts []hwmediacodec.DecoderOption
	if ef.software {
		decOpts = append(decOpts, hwmediacodec.WithSoftwareFallback())
	}
	dec, err := hwmediacodec.NewDecoder(ctx, ic, decOpts...)
	if err != nil {
		return err
	}
	defer dec.Close()

	var enc hwmediacodec.Encoder
	defer func() {
		if enc != nil {
			enc.Close()
		}
	}()
	sink := &packetSink{w: w, codec: oc}
	var ew *hwmediacodec.EncodeWriter
	step := ptsStep(ef.rate)
	var width, height, frames int
	start := time.Now()

	r, err := newPacketReader(bufio.NewReaderSize(in, 1<<20), ic)
	if err != nil {
		return err
	}
	decoded := hwmediacodec.NewDecodeReader(dec, r)
	for {
		f, err := decoded.ReadFrame(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("decode: %w", err)
		}
		if enc == nil {
			// The encoder is opened for the size of the first picture.
			width, height = f.Width, f.Height
			sink.width, sink.height = width, height
			if enc, err = hwmediacodec.NewEncoder(ctx, oc, width, height, opts...); err != nil {
				f.Release()
				return err
			}
			ew = hwmediacodec.NewEncodeWriter(enc, sink)
		}
		if f.Width != width || f.Height != height {
			f.Release()
			return fmt.Errorf("picture size changed from %dx%d to %dx%d; transcode needs a constant size", width, height, f.Width, f.Height)
		}
		f.PTS = int64(frames) * step
		frames++
		err = ew.WriteFrame(ctx, f)
		f.Release()
		if err != nil {
			return err
		}
	}
	if enc == nil {
		return errors.New("the input produced no frames")
	}
	if err := ew.Flush(ctx); err != nil {
		return err
	}
	if err := sink.close(); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	sink.report("transcoded", width, height, time.Since(start), ef.rate)
	return nil
}

func decode(args []string) (err error) {
	fs := flag.NewFlagSet("decode", flag.ExitOnError)
	codecName := fs.String("codec", "h264", "input codec: h264 or hevc (Annex-B file) or av1 (IVF file)")
	formatName := fs.String("format", "nv12", "output pixel format: nv12, rgba or bgra")
	decodeOrder := fs.Bool("decode-order", false, "return frames in decode order instead of display order")
	out := fs.String("o", "", "write decoded raw frames to this file")
	hash := fs.Bool("hash", false, "print the SHA-256 of every frame")
	software := fs.Bool("software", false, "allow the OS software decoder when no hardware engine exists")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("decode needs exactly one input file")
	}
	c, err := parseCodec(*codecName)
	if err != nil {
		return err
	}
	format, err := parseFormat(*formatName)
	if err != nil {
		return err
	}

	in, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer in.Close()
	w, closeOut, err := openOutput(*out)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeOut(); err == nil {
			err = cerr
		}
	}()

	ctx := context.Background()
	opts := []hwmediacodec.DecoderOption{hwmediacodec.WithOutputFormat(format)}
	if *software {
		opts = append(opts, hwmediacodec.WithSoftwareFallback())
	}
	if *decodeOrder {
		opts = append(opts, hwmediacodec.WithDecodeOrder())
	}
	dec, err := hwmediacodec.NewDecoder(ctx, c, opts...)
	if err != nil {
		return err
	}
	defer dec.Close()

	start := time.Now()
	frames := 0
	var width, height int
	emit := func(f *hwmediacodec.Frame) error {
		defer f.Release()
		width, height = f.Width, f.Height
		h := sha256.New()
		for i, p := range f.Planes {
			rows, rowBytes := f.Format.PlaneLayout(i, f.Width, f.Height)
			for r := 0; r < rows; r++ {
				row := p[r*f.Strides[i] : r*f.Strides[i]+rowBytes]
				if _, err := w.Write(row); err != nil {
					return err
				}
				if *hash {
					h.Write(row)
				}
			}
		}
		if *hash {
			fmt.Printf("frame %5d pts %10d %dx%d %x\n", frames, f.PTS, f.Width, f.Height, h.Sum(nil))
		}
		frames++
		return nil
	}
	r, err := newPacketReader(bufio.NewReaderSize(in, 1<<20), c)
	if err != nil {
		return err
	}
	decoded := hwmediacodec.NewDecodeReader(dec, r)
	for {
		f, err := decoded.ReadFrame(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("decode: %w", err)
		}
		if err := emit(f); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	elapsed := time.Since(start)
	fmt.Fprintf(os.Stderr, "decoded %d frames (%dx%d) in %s (%.1f fps)\n", frames, width, height, elapsed.Round(time.Millisecond), float64(frames)/elapsed.Seconds())
	return nil
}
