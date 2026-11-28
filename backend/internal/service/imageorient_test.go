package service

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// buildJPEGWithOrientation makes a tiny landscape JPEG (wxh) and prepends a
// minimal APP1/EXIF segment carrying the given Orientation tag (little-endian).
func buildJPEGWithOrientation(t *testing.T, w, h, orientation int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	// Left half red, right half blue — solid blocks survive JPEG so we can verify
	// which way the image rotated.
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x < w/2 {
				img.Set(x, y, color.RGBA{220, 20, 20, 255})
			} else {
				img.Set(x, y, color.RGBA{20, 20, 220, 255})
			}
		}
	}
	var base bytes.Buffer
	if err := jpeg.Encode(&base, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode base: %v", err)
	}
	raw := base.Bytes()
	if orientation == 0 {
		return raw // no EXIF at all
	}

	// Build TIFF: "II", 42, IFD offset 8, 1 entry (Orientation), next IFD 0.
	tiff := []byte{'I', 'I', 42, 0, 8, 0, 0, 0}
	tiff = append(tiff, 0x01, 0x00) // entry count = 1
	// entry: tag 0x0112, type SHORT(3), count 1, value=orientation
	tiff = append(tiff,
		0x12, 0x01, // tag
		0x03, 0x00, // type SHORT
		0x01, 0x00, 0x00, 0x00, // count 1
		byte(orientation), 0x00, 0x00, 0x00, // value
	)
	tiff = append(tiff, 0x00, 0x00, 0x00, 0x00) // next IFD = 0

	exif := append([]byte("Exif"), 0x00, 0x00)
	exif = append(exif, tiff...)
	segLen := len(exif) + 2
	app1 := []byte{0xFF, 0xE1, byte(segLen >> 8), byte(segLen & 0xFF)}
	app1 = append(app1, exif...)

	// Insert APP1 right after SOI (first 2 bytes).
	out := make([]byte, 0, len(raw)+len(app1))
	out = append(out, raw[0:2]...)
	out = append(out, app1...)
	out = append(out, raw[2:]...)
	return out
}

func TestReadJPEGOrientation(t *testing.T) {
	for want := 1; want <= 8; want++ {
		data := buildJPEGWithOrientation(t, 8, 4, want)
		if got := readJPEGOrientation(data); got != want {
			t.Errorf("orientation %d: got %d", want, got)
		}
	}
	// No EXIF → defaults to 1.
	if got := readJPEGOrientation(buildJPEGWithOrientation(t, 8, 4, 0)); got != 1 {
		t.Errorf("no-exif: got %d want 1", got)
	}
	// Non-JPEG → 1.
	if got := readJPEGOrientation([]byte{0x89, 0x50, 0x4E, 0x47}); got != 1 {
		t.Errorf("png: got %d want 1", got)
	}
	// Garbage/short → 1, no panic.
	if got := readJPEGOrientation([]byte{0xFF}); got != 1 {
		t.Errorf("short: got %d want 1", got)
	}
}

func TestAutoOrientJPEG_RotatesAndSwapsDims(t *testing.T) {
	// Orientation 6 = rotate 90° CW. A 16x8 landscape (left red, right blue)
	// becomes 8x16 portrait; rotating CW sends the LEFT edge to the TOP, so the
	// top half must be red and the bottom half blue.
	data := buildJPEGWithOrientation(t, 16, 8, 6)
	out, changed := autoOrientJPEG(data)
	if !changed {
		t.Fatal("expected changed=true for orientation 6")
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode out: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != 8 || b.Dy() != 16 {
		t.Fatalf("dims after rotate: got %dx%d want 8x16", b.Dx(), b.Dy())
	}
	// EXIF must be gone → orientation reads as 1.
	if got := readJPEGOrientation(out); got != 1 {
		t.Errorf("exif not stripped: orientation=%d", got)
	}
	if !isReddish(img, 4, 3) {
		t.Errorf("top half should be red after 90°CW rotation")
	}
	if !isBluish(img, 4, 12) {
		t.Errorf("bottom half should be blue after 90°CW rotation")
	}
}

func TestAutoOrientJPEG_NoopWhenUpright(t *testing.T) {
	data := buildJPEGWithOrientation(t, 8, 4, 1)
	out, changed := autoOrientJPEG(data)
	if changed {
		t.Error("orientation 1 should not rewrite")
	}
	if !bytes.Equal(out, data) {
		t.Error("upright image bytes should be returned unchanged")
	}
	// Also: no EXIF at all → unchanged.
	raw := buildJPEGWithOrientation(t, 8, 4, 0)
	if _, c := autoOrientJPEG(raw); c {
		t.Error("no-exif image should not rewrite")
	}
}

func isReddish(img image.Image, x, y int) bool {
	r, g, bl, _ := img.At(x, y).RGBA()
	return r>>8 > 140 && g>>8 < 110 && bl>>8 < 110
}

func isBluish(img image.Image, x, y int) bool {
	r, g, bl, _ := img.At(x, y).RGBA()
	return bl>>8 > 140 && r>>8 < 110 && g>>8 < 110
}
