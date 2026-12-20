package audio

import (
	"encoding/binary"
	"testing"
)

func TestApplyGainMuteAndScaling(t *testing.T) {
	makeBuf := func(v int16) []byte {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint16(b[0:2], uint16(v))
		binary.LittleEndian.PutUint16(b[2:4], uint16(-v))
		return b
	}

	// Volume 0% must mute (all samples zeroed), not pass through at 100%
	muted := makeBuf(10000)
	ApplyGain(muted, 0)
	for i, b := range muted {
		if b != 0 {
			t.Fatalf("ApplyGain(0) byte[%d] = %d, want 0", i, b)
		}
	}

	// Volume 50% scales samples by 0.5
	half := makeBuf(10000)
	ApplyGain(half, 50)
	got := int16(binary.LittleEndian.Uint16(half[0:2]))
	if got != 5000 {
		t.Fatalf("ApplyGain(50) = %d, want 5000", got)
	}

	// Volume 100% is a no-op
	unity := makeBuf(12345)
	ApplyGain(unity, 100)
	if got := int16(binary.LittleEndian.Uint16(unity[0:2])); got != 12345 {
		t.Fatalf("ApplyGain(100) = %d, want 12345", got)
	}
}
