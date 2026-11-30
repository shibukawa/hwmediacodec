package audiocodec

import (
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/audiotoolbox"
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
)

func init() {
	// macOS and iOS: the AudioToolbox converters.
	codec.RegisterAudio(audiotoolbox.Backend{})
}
