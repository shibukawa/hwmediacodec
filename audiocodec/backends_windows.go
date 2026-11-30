//go:build windows && (amd64 || arm64)

package audiocodec

import (
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/mediafoundation"
)

func init() {
	// The audio codecs are the software transforms of Media Foundation.
	codec.RegisterAudio(mediafoundation.Backend{})
}
