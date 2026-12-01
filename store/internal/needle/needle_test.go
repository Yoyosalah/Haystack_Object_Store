package needle

import (
	"bytes"
	"testing"
)

func TestEncodeAndVerifyRoundTrip(t *testing.T) {
	payload := []byte("RIFF....WEBPVP8 ")
	raw, err := Encode("photo-123", SizeFull, FlagActive, payload)
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	id, sizeByte, flags, gotData, err := VerifyAndExtract(raw)
	if err != nil {
		t.Fatalf("VerifyAndExtract failed: %v", err)
	}
	if id != "photo-123" || sizeByte != SizeFull || flags != FlagActive {
		t.Fatalf("unexpected metadata: id=%s size=%d flags=%d", id, sizeByte, flags)
	}
	if !bytes.Equal(gotData, payload) {
		t.Fatalf("payload mismatch: got %q, want %q", gotData, payload)
	}
}

func TestTombstoneRoundTrip(t *testing.T) {
	raw, err := Encode("photo-123", SizeThumb, FlagDeleted, nil)
	if err != nil {
		t.Fatalf("Encode tombstone failed: %v", err)
	}

	id, sizeByte, flags, gotData, err := VerifyAndExtract(raw)
	if err != nil {
		t.Fatalf("VerifyAndExtract tombstone failed: %v", err)
	}
	if id != "photo-123" || sizeByte != SizeThumb || flags != FlagDeleted || len(gotData) != 0 {
		t.Fatalf("unexpected tombstone result: id=%s size=%d flags=%d len=%d", id, sizeByte, flags, len(gotData))
	}
}

func TestCorruptionAndTruncationDetection(t *testing.T) {
	raw, err := Encode("photo-abc", SizeFull, FlagActive, []byte("image-bytes"))
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	// Flip a single bit in the payload
	corrupted := append([]byte(nil), raw...)
	corrupted[len(corrupted)-6] ^= 0x01
	if _, _, _, _, err := VerifyAndExtract(corrupted); err == nil {
		t.Fatal("expected CRC error on bit-flipped needle, got nil")
	}

	// Truncate trailing bytes (simulates crash mid-write)
	if _, _, _, _, err := VerifyAndExtract(raw[:len(raw)-2]); err == nil {
		t.Fatal("expected error on truncated needle, got nil")
	}

	// Corrupt magic header
	badMagic := append([]byte(nil), raw...)
	badMagic[0] = 0x00
	if _, _, _, _, err := DecodeHeader(badMagic[:HeaderSize]); err != ErrInvalidMagic {
		t.Fatalf("expected ErrInvalidMagic, got %v", err)
	}
}