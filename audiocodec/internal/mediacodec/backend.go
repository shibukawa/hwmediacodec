//go:build android || mediacodec_typecheck

package mediacodec

import (
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/mediacodec/sys"
)

// Name is the backend name in Capability.Backend.
const Name = "mediacodec"

// Backend is the audio side of Android's NDK MediaCodec: the framework's
// software AAC and Opus codecs.
type Backend struct{}

// Name implements codec.AudioBackend.
func (Backend) Name() string { return Name }

func unsupported(c codec.Codec, dir codec.Direction, reason string) error {
	return &codec.UnsupportedError{Backend: Name, Codec: c, Direction: dir, Reason: reason}
}

func backendErr(op string, st int32) error {
	return &codec.BackendError{Backend: Name, Op: op, Status: int64(st), Message: sys.StatusString(st)}
}

// probeCodec creates the default codec for the MIME type and reports
// whether one exists. Audio codecs are software on every device, so the
// first result is always false; it is kept for the shape of the video
// backend's helper.
func probeCodec(mime string, encoder bool) (hardware, exists bool) {
	var c uintptr
	if encoder {
		c = sys.AMediaCodec_createEncoderByType(mime)
	} else {
		c = sys.AMediaCodec_createDecoderByType(mime)
	}
	if c == 0 {
		return false, false
	}
	sys.AMediaCodec_delete(c)
	return false, true
}
