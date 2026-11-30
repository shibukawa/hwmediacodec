//go:build !(js && wasm)

package containertest_test

// telephonyOpus reports whether the Opus encoder runs in its mode for
// telephony; no native backend's does.
func telephonyOpus() bool { return false }
