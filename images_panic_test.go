package main

import (
	"image"
	"testing"
)

// A decoded image whose pixel buffer is smaller than its bounds (as produced by
// GO-2026-5061 in x/image's WebP decoder) must fail the request, not panic.
func TestTranscodeDecodedImageRecoversEncoderPanic(t *testing.T) {
	broken := &image.NRGBA{Pix: make([]uint8, 16), Stride: 64, Rect: image.Rect(0, 0, 16, 16)}
	for _, target := range []string{"png", "jpeg"} {
		out, _, err := transcodeDecodedImage([]byte("x"), broken, "image/webp", target)
		if err == nil || out != nil || asPluginError(err).Code != "agy_image_transcode_failed" {
			t.Fatalf("target %s: expected agy_image_transcode_failed, got out=%d err=%v", target, len(out), err)
		}
	}
}

func TestSafeDecodeImageRejectsGarbage(t *testing.T) {
	if _, _, err := safeDecodeImage([]byte("RIFF\x00\x00\x00\x00WEBPVP8L")); err == nil {
		t.Fatal("expected an error for a truncated WebP")
	}
}
