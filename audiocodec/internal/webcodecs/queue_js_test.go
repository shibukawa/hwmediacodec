//go:build js && wasm

package webcodecs

import (
	"context"
	"errors"
	"testing"

	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
)

func TestSendBoundsOutstandingBrowserWork(t *testing.T) {
	ctx := context.Background()
	ad := &audioDecoder{waiting: make([]audioPacket, maxAudioPending)}
	if err := ad.Send(ctx, codec.Packet{Data: []byte{1}}); !errors.Is(err, codec.ErrAgain) {
		t.Fatalf("audio decoder Send: %v", err)
	}
}
