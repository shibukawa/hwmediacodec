package containertest_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"testing"

	"github.com/shibukawa/hwmediacodec/audiocodec"
	"github.com/shibukawa/hwmediacodec/mediaformat"
)

// Helpers the audio tests share, as audiocodec's own tests have them.

// newAudioDecoderOrSkip opens an audio decoder and skips the test on a
// platform without an audio backend for the codec.
func newAudioDecoderOrSkip(t *testing.T, format mediaformat.AudioFormat, opts ...audiocodec.DecoderOption) audiocodec.Decoder {
	t.Helper()
	dec, err := audiocodec.NewDecoder(context.Background(), audiocodec.Format(format), opts...)
	if errors.Is(err, audiocodec.ErrUnsupported) {
		t.Skipf("no %s decoder on this platform: %v", format.Codec, err)
	}
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	t.Cleanup(func() { dec.Close() })
	return dec
}

// newAudioEncoderOrSkip opens an audio encoder and skips the test on a
// platform without an audio backend for the codec.
func newAudioEncoderOrSkip(t *testing.T, c audiocodec.Codec, sampleRate, channels int, opts ...audiocodec.EncoderOption) audiocodec.Encoder {
	t.Helper()
	enc, err := audiocodec.NewEncoder(context.Background(), c, sampleRate, channels, opts...)
	if errors.Is(err, audiocodec.ErrUnsupported) {
		t.Skipf("no %s encoder on this platform: %v", c, err)
	}
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	t.Cleanup(func() { enc.Close() })
	return enc
}

// decodeAudio runs the Send/Receive loop over every packet and returns the
// frames in order.
func decodeAudio(t *testing.T, dec audiocodec.Decoder, packets []mediaformat.Packet) []*audiocodec.Frame {
	t.Helper()
	frames, err := tryDecodeAudio(dec, packets)
	if err != nil {
		t.Fatal(err)
	}
	return frames
}

// decodeAudioOrSkip is decodeAudio for the streams not every browser
// takes (HE-AAC, more than two channels): a browser's decoder may say yes
// to a configuration and then refuse the packets, some way into the
// stream (Firefox on macOS does), and the test is then skipped.
func decodeAudioOrSkip(t *testing.T, dec audiocodec.Decoder, packets []mediaformat.Packet) []*audiocodec.Frame {
	t.Helper()
	frames, err := tryDecodeAudio(dec, packets)
	if err != nil && runtime.GOOS == "js" && (errors.Is(err, audiocodec.ErrInvalidData) || errors.Is(err, audiocodec.ErrUnsupported)) {
		t.Skipf("this browser's decoder does not take the stream: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return frames
}

func tryDecodeAudio(dec audiocodec.Decoder, packets []mediaformat.Packet) ([]*audiocodec.Frame, error) {
	ctx := context.Background()
	var frames []*audiocodec.Frame
	drain := func() error {
		for {
			f, err := dec.Receive(ctx)
			if errors.Is(err, audiocodec.ErrAgain) || err == io.EOF {
				return nil
			}
			if err != nil {
				return fmt.Errorf("Receive: %w", err)
			}
			frames = append(frames, f)
		}
	}
	for i, p := range packets {
		for {
			err := dec.Send(ctx, audiocodec.Packet(p))
			if errors.Is(err, audiocodec.ErrAgain) {
				if err := drain(); err != nil {
					return nil, err
				}
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("Send packet %d: %w", i, err)
			}
			break
		}
		if err := drain(); err != nil {
			return nil, err
		}
	}
	if err := dec.Flush(ctx); err != nil {
		return nil, fmt.Errorf("Flush: %w", err)
	}
	if err := drain(); err != nil {
		return nil, err
	}
	if _, err := dec.Receive(ctx); err != io.EOF {
		return nil, fmt.Errorf("Receive after Flush: got %v, want io.EOF", err)
	}
	return frames, nil
}

// encodeAudio feeds pcm to the encoder in pieces of chunk samples and
// returns every packet, the ones Flush brings out included.
func encodeAudio(t *testing.T, enc audiocodec.Encoder, pcm []int16, sampleRate, channels, chunk int, pts int64) []mediaformat.Packet {
	t.Helper()
	ctx := context.Background()
	var packets []mediaformat.Packet
	drain := func() {
		for {
			p, err := enc.Receive(ctx)
			if errors.Is(err, audiocodec.ErrAgain) || err == io.EOF {
				return
			}
			if err != nil {
				t.Fatalf("Receive: %v", err)
			}
			packets = append(packets, mediaformat.Packet(p))
		}
	}
	for len(pcm) > 0 {
		n := min(chunk*channels, len(pcm))
		f := audiocodec.S16Frame(pcm[:n], sampleRate, channels, pts)
		for {
			err := enc.Send(ctx, f)
			if errors.Is(err, audiocodec.ErrAgain) {
				drain()
				continue
			}
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			break
		}
		drain()
		pcm = pcm[n:]
		pts += int64(n / channels)
	}
	if err := enc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	drain()
	if _, err := enc.Receive(ctx); err != io.EOF {
		t.Fatalf("Receive after Flush: got %v, want io.EOF", err)
	}
	return packets
}

// framesPCM joins the samples of S16 frames.
func framesPCM(frames []*audiocodec.Frame) []int16 {
	var out []int16
	for _, f := range frames {
		out = append(out, f.Int16s()...)
	}
	return out
}
