//go:build js && wasm

package audiocodec

import (
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/webcodecs"
)

func init() {
	// WebCodecs AudioDecoder and AudioEncoder. Outside a browser (Node.js)
	// and on a page that is not a secure context the backend reports no
	// capability.
	codec.RegisterAudio(webcodecs.Backend{})
}
