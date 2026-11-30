// Package fftest drives ffmpeg and ffprobe as test oracles for the
// container packages: it generates inputs, inspects outputs and makes and
// measures test sound. Nothing here is used at run time.
package fftest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/shibukawa/hwmediacodec/mediaformat"
)

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RequireFFmpeg skips the test when ffmpeg or ffprobe is missing.
func RequireFFmpeg(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}
}

// HasEncoder reports whether ffmpeg offers the named encoder.
func HasEncoder(t testing.TB, name string) bool {
	t.Helper()
	RequireFFmpeg(t)
	out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == name {
			return true
		}
	}
	return false
}

// MP4Options describes a synthetic test movie.
type MP4Options struct {
	Codec   mediaformat.Codec // H264 or HEVC
	Width   int
	Height  int
	Frames  int
	FPS     int
	BFrames int
	GOP     int
	Audio   bool // add an AAC sine tone
	HEV1    bool // HEVC: keep ffmpeg's default hev1 sample entry instead of hvc1
}

// GenerateMP4 writes a test movie with ffmpeg into dir and returns its path.
func GenerateMP4(t testing.TB, dir string, o MP4Options) string {
	t.Helper()
	RequireFFmpeg(t)
	if o.FPS == 0 {
		o.FPS = 30
	}
	if o.GOP == 0 {
		o.GOP = 25
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=%d", o.Width, o.Height, o.FPS)}
	if o.Audio {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000")
	}
	args = append(args, "-frames:v", fmt.Sprint(o.Frames), "-pix_fmt", "yuv420p")
	name := fmt.Sprintf("test_%s_%dx%d_%d_b%d", o.Codec, o.Width, o.Height, o.Frames, o.BFrames)
	switch o.Codec {
	case mediaformat.H264:
		if !HasEncoder(t, "libx264") {
			t.Skip("ffmpeg has no libx264")
		}
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-bf", fmt.Sprint(o.BFrames), "-g", fmt.Sprint(o.GOP))
	case mediaformat.HEVC:
		if !HasEncoder(t, "libx265") {
			t.Skip("ffmpeg has no libx265")
		}
		args = append(args, "-c:v", "libx265", "-preset", "veryfast",
			"-x265-params", fmt.Sprintf("log-level=error:bframes=%d:keyint=%d:min-keyint=%d:scenecut=0", o.BFrames, o.GOP, o.GOP))
		if !o.HEV1 {
			args = append(args, "-tag:v", "hvc1")
		}
	default:
		t.Fatalf("unsupported codec %s", o.Codec)
	}
	if o.Audio {
		args = append(args, "-c:a", "aac", "-b:a", "96k", "-shortest")
	}
	path := filepath.Join(dir, name+".mp4")
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return path
}

// Stream is one stream of an ffprobe report.
type Stream struct {
	Index     int    `json:"index"`
	CodecType string `json:"codec_type"`
	CodecName string `json:"codec_name"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Packets   string `json:"nb_read_packets"`
	Frames    string `json:"nb_read_frames"`
	HasB      int    `json:"has_b_frames"`
	Duration  string `json:"duration"`
	TimeBase  string `json:"time_base"`
	Tag       string `json:"codec_tag_string"`
	// Audio streams.
	SampleRate string `json:"sample_rate"`
	Channels   int    `json:"channels"`
	StartTime  string `json:"start_time"`
}

// PacketCount is nb_read_packets as an int.
func (s Stream) PacketCount() int { n, _ := strconv.Atoi(s.Packets); return n }

// FrameCount is nb_read_frames as an int.
func (s Stream) FrameCount() int { n, _ := strconv.Atoi(s.Frames); return n }

// Start is the stream start time in seconds.
func (s Stream) Start() float64 { f, _ := strconv.ParseFloat(s.StartTime, 64); return f }

// Rate is the audio sample rate in Hz.
func (s Stream) Rate() int { n, _ := strconv.Atoi(s.SampleRate); return n }

// Seconds is the stream duration in seconds.
func (s Stream) Seconds() float64 { f, _ := strconv.ParseFloat(s.Duration, 64); return f }

// Streams runs ffprobe on path and returns its streams with packet and
// frame counts.
func Streams(t testing.TB, path string) []Stream {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-count_packets", "-count_frames",
		"-show_entries", "stream=index,codec_type,codec_name,width,height,nb_read_packets,nb_read_frames,has_b_frames,duration,time_base,codec_tag_string,sample_rate,channels,start_time",
		"-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var rep struct {
		Streams []Stream `json:"streams"`
	}
	if err := json.Unmarshal(out, &rep); err != nil {
		t.Fatalf("ffprobe json: %v", err)
	}
	return rep.Streams
}

// VideoStream returns the first video stream of path.
func VideoStream(t testing.TB, path string) Stream {
	t.Helper()
	for _, s := range Streams(t, path) {
		if s.CodecType == "video" {
			return s
		}
	}
	t.Fatalf("%s has no video stream", path)
	return Stream{}
}

// Frame is one video frame as ffprobe reports it, in display order.
type Frame struct {
	PTS      int64
	Keyframe bool
	PictType string
}

// Frames lists the video frames of path in display order with their PTS
// in the stream time base.
func Frames(t testing.TB, path string) []Frame {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "frame=pts,key_frame,pict_type", "-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe frames %s: %v", path, err)
	}
	var rep struct {
		Frames []struct {
			PTS      int64  `json:"pts"`
			Key      int    `json:"key_frame"`
			PictType string `json:"pict_type"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(out, &rep); err != nil {
		t.Fatalf("ffprobe frames json: %v", err)
	}
	frames := make([]Frame, len(rep.Frames))
	for i, f := range rep.Frames {
		frames[i] = Frame{PTS: f.PTS, Keyframe: f.Key == 1, PictType: f.PictType}
	}
	return frames
}

// FrameMD5 decodes the video of path with ffmpeg and returns one MD5 per
// output frame in display order. input is an optional "-f" format for raw
// elementary streams.
func FrameMD5(t testing.TB, path string, format string) []string {
	t.Helper()
	args := []string{"-v", "error"}
	if format != "" {
		args = append(args, "-f", format)
	}
	args = append(args, "-i", path, "-an", "-f", "framemd5", "-")
	out, err := exec.Command("ffmpeg", args...).Output()
	if err != nil {
		t.Fatalf("ffmpeg framemd5 %s: %v", path, err)
	}
	var sums []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, ",")
		sums = append(sums, strings.TrimSpace(f[len(f)-1]))
	}
	return sums
}

// CheckDecodes fails the test when ffmpeg reports any error decoding path.
func CheckDecodes(t testing.TB, path string) {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-f", "null", "-").CombinedOutput()
	if err != nil || len(bytes.TrimSpace(out)) > 0 {
		t.Fatalf("ffmpeg reports problems in %s: %v\n%s", path, err, out)
	}
}

var psnrRE = regexp.MustCompile(`average:([0-9.]+|inf)`)

// PSNR compares the video of a with the video of b frame by frame and
// returns ffmpeg's average PSNR in dB (positive infinity when identical).
func PSNR(t testing.TB, a, b string) float64 {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-i", a, "-i", b,
		"-lavfi", "[0:v][1:v]psnr", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg psnr: %v\n%s", err, out)
	}
	m := psnrRE.FindSubmatch(out)
	if m == nil {
		t.Fatalf("no PSNR in ffmpeg output:\n%s", out)
	}
	if string(m[1]) == "inf" {
		return math.Inf(1)
	}
	v, _ := strconv.ParseFloat(string(m[1]), 64)
	return v
}

// ExtractFrame decodes frame n (0-based, display order) of path to a PNG
// file and returns its path.
func ExtractFrame(t testing.TB, path string, n int, dir string) string {
	t.Helper()
	out := filepath.Join(dir, fmt.Sprintf("ref_%d.png", n))
	args := []string{"-v", "error", "-y", "-i", path, "-vf", fmt.Sprintf("select=eq(n\\,%d)", n), "-frames:v", "1", out}
	if o, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg extract frame %d: %v\n%s", n, err, o)
	}
	return out
}

// AudioStream returns the first audio stream of path.
func AudioStream(t testing.TB, path string) Stream {
	t.Helper()
	for _, s := range Streams(t, path) {
		if s.CodecType == "audio" {
			return s
		}
	}
	t.Fatalf("%s has no audio stream", path)
	return Stream{}
}

// AudioSignal returns samples of a deterministic test signal as interleaved
// 16-bit PCM: per channel a tone of its own and a slow sweep, at a quarter
// of full scale. The sweep never repeats, so a comparison with a shifted
// copy fails clearly, which is what makes alignment errors visible.
func AudioSignal(sampleRate, channels, samples int) []int16 {
	out := make([]int16, samples*channels)
	for c := range channels {
		tone := 330.0 * float64(c+1)
		phase := 0.0
		for i := range samples {
			t := float64(i) / float64(sampleRate)
			// A sweep from 200 Hz upwards, one octave per second.
			phase += 2 * math.Pi * 200 * math.Pow(2, t+0.37*float64(c)) / float64(sampleRate)
			v := 0.15*math.Sin(2*math.Pi*tone*t) + 0.1*math.Sin(phase)
			out[i*channels+c] = int16(math.Round(v * 32767))
		}
	}
	return out
}

// AudioNoise returns n samples of deterministic white noise at a quarter
// of full scale: a signal that no codec can compress, for bitrate checks.
func AudioNoise(n int) []int16 {
	out := make([]int16, n)
	state := uint32(0x2545F491)
	for i := range out {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		out[i] = int16(state>>16) / 4
	}
	return out
}

// PCMBytes returns the little-endian bytes of 16-bit samples.
func PCMBytes(samples []int16) []byte {
	b := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(s))
	}
	return b
}

// PCMSamples is the opposite of PCMBytes.
func PCMSamples(b []byte) []int16 {
	s := make([]int16, len(b)/2)
	for i := range s {
		s[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return s
}

// EncodeAudio encodes 16-bit PCM with ffmpeg into a file called name in a
// temporary directory and returns its path. args go between the input and
// the output (the encoder and its settings); the container follows from
// the extension of name.
func EncodeAudio(t testing.TB, pcm []int16, sampleRate, channels int, name string, args ...string) string {
	t.Helper()
	RequireFFmpeg(t)
	ffmpeg := "ffmpeg"
	dir := t.TempDir()
	in := dir + "/in.pcm"
	if err := os.WriteFile(in, PCMBytes(pcm), 0o644); err != nil {
		t.Fatal(err)
	}
	out := dir + "/" + name
	all := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "s16le", "-ar", fmt.Sprint(sampleRate), "-ac", fmt.Sprint(channels), "-i", in}
	all = append(append(all, args...), out)
	cmd := exec.Command(ffmpeg, all...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg encode audio failed: %v\n%s", err, stderr.String())
	}
	return out
}

// DecodeAudio decodes the audio of path with ffmpeg into interleaved 16-bit
// PCM at the stream's own rate and channel count. With all set, ffmpeg
// keeps the samples a player drops (the encoder delay a container
// records), which is what a hwmediacodec audio decoder returns too.
// decoder names the ffmpeg decoder to use, or is empty for the default.
func DecodeAudio(t testing.TB, path string, all bool, decoder string) []int16 {
	t.Helper()
	RequireFFmpeg(t)
	ffmpeg := "ffmpeg"
	args := []string{"-hide_banner", "-loglevel", "error"}
	if all {
		args = append(args, "-flags2", "+skip_manual")
	}
	if decoder != "" {
		args = append(args, "-c:a", decoder)
	}
	args = append(args, "-i", path, "-vn", "-f", "s16le", "-c:a", "pcm_s16le", "-")
	cmd := exec.Command(ffmpeg, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg decode audio failed: %v\n%s", err, stderr.String())
	}
	return PCMSamples(stdout)
}

// AudioSNR returns the signal-to-noise ratio in dB of got against ref over
// the samples both have (positive infinity when they are identical).
func AudioSNR(ref, got []int16) float64 {
	n := min(len(ref), len(got))
	var signal, noise float64
	for i := range n {
		r, d := float64(ref[i]), float64(ref[i])-float64(got[i])
		signal += r * r
		noise += d * d
	}
	if noise == 0 {
		return math.Inf(1)
	}
	if signal == 0 {
		return math.Inf(-1)
	}
	return 10 * math.Log10(signal/noise)
}

// AudioAlignment slides got against ref by up to maxShift samples per
// channel in both directions and returns the shift with the best
// signal-to-noise ratio and that ratio: 0 when got lines up with ref,
// positive when got is late.
func AudioAlignment(ref, got []int16, channels, maxShift int) (shift int, snr float64) {
	snr = math.Inf(-1)
	for s := -maxShift; s <= maxShift; s++ {
		r, g := ref, got
		if s > 0 {
			g = g[min(s*channels, len(g)):]
		} else {
			r = r[min(-s*channels, len(r)):]
		}
		if v := AudioSNR(r, g); v > snr {
			shift, snr = s, v
		}
	}
	return shift, snr
}

// AudioInfo is ffprobe's view of the first audio stream of a file.
type AudioInfo struct {
	Codec      string
	SampleRate int
	Channels   int
	Packets    int
	// Start and Duration are in seconds.
	Start    float64
	Duration float64
}

// ProbeAudio runs ffprobe on the first audio stream of path.
func ProbeAudio(t testing.TB, path string) AudioInfo {
	t.Helper()
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}
	cmd := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-count_packets",
		"-show_entries", "stream=codec_name,sample_rate,channels,nb_read_packets,start_time,duration",
		"-of", "default=noprint_wrappers=1", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v\n%s", path, err, stderr.String())
	}
	var info AudioInfo
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "codec_name":
			info.Codec = value
		case "sample_rate":
			info.SampleRate, _ = strconv.Atoi(value)
		case "channels":
			info.Channels, _ = strconv.Atoi(value)
		case "nb_read_packets":
			info.Packets, _ = strconv.Atoi(value)
		case "start_time":
			info.Start, _ = strconv.ParseFloat(value, 64)
		case "duration":
			info.Duration, _ = strconv.ParseFloat(value, 64)
		}
	}
	return info
}

// GenerateAV1 encodes a synthetic test pattern with SVT-AV1 into an IVF
// file: one temporal unit per IVF frame, a keyframe every 25 frames, film
// grain off (so that conformant decoders are bit-exact) and random-access
// GOPs whose hidden alternate reference frames are shown later through
// show_existing_frame. extra holds further ffmpeg output options such as
// "-pix_fmt", "yuv420p10le". It skips the test when ffmpeg lacks libsvtav1.
func GenerateAV1(t testing.TB, width, height, frames int, extra ...string) string {
	t.Helper()
	RequireFFmpeg(t)
	ffmpeg := "ffmpeg"
	if !HasEncoder(t, "libsvtav1") {
		t.Skip("ffmpeg has no libsvtav1 encoder")
	}
	path := filepath.Join(t.TempDir(), fmt.Sprintf("test_%dx%d_%d.ivf", width, height, frames))
	args := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=30", width, height),
		"-frames:v", fmt.Sprint(frames), "-pix_fmt", "yuv420p",
		"-c:v", "libsvtav1", "-preset", "10", "-g", "25", "-svtav1-params", "film-grain=0"}
	args = append(args, extra...)
	args = append(args, "-f", "ivf", path)
	cmd := exec.Command(ffmpeg, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg generate failed: %v\n%s", err, stderr.String())
	}
	return path
}
