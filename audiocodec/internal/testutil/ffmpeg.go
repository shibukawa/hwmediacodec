package testutil

import (
	"strings"
	"testing"
)

// RequireFFmpeg skips the test when ffmpeg is not installed.
func RequireFFmpeg(t testing.TB) string {
	t.Helper()
	p, err := LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH; skipping reference comparison")
	}
	return p
}

// HasEncoder reports whether the installed ffmpeg offers the named encoder.
func HasEncoder(t testing.TB, name string) bool {
	t.Helper()
	out, err := Command(RequireFFmpeg(t), "-hide_banner", "-encoders").Output()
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

// Stream describes a generated elementary stream.
