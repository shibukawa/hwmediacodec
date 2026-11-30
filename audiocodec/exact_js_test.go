//go:build js && wasm

package audiocodec_test

import "github.com/shibukawa/hwmediacodec/audiocodec/internal/webcodecs"

// telephonyOpus reports whether the Opus encoder runs in its mode for
// telephony, which filters the low end, so that what it codes compares
// worse with the input. WebKit's does (AudioToolbox's default, which the
// native backend changes and a page cannot).
func telephonyOpus() bool { return webcodecs.WebKit() }
