package audiocodec

import (
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/mediacodec"
)

func init() {
	// The framework's own codecs, in software on every device.
	codec.RegisterAudio(mediacodec.Backend{})
}
