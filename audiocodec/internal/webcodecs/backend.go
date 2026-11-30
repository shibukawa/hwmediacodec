//go:build js && wasm

package webcodecs

// Name is the backend name in Capability.Backend.
const Name = "webcodecs"

// Backend is the audio side of WebCodecs: the browser's AudioDecoder and
// AudioEncoder.
type Backend struct{}

// Name implements codec.AudioBackend.
func (Backend) Name() string { return Name }
