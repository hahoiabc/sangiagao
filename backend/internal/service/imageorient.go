package service

import (
	"bytes"
	"image"
	"image/jpeg"
)

// autoOrientJPEGQuality is the re-encode quality used ONLY when a JPEG actually
// needs rotating. Non-rotated images are left byte-identical (no quality loss).
const autoOrientJPEGQuality = 92

// readJPEGOrientation extracts the EXIF Orientation tag (0x0112) from a JPEG.
// Returns a value in 1..8, or 1 when the file is not a JPEG, has no EXIF, or the
// tag is absent/invalid. Orientation 1 means "already upright".
//
// It is a minimal, allocation-light parser: it walks JPEG segment markers to
// find APP1 (Exif), then reads the TIFF/IFD0 to locate the Orientation SHORT.
func readJPEGOrientation(data []byte) int {
	// JPEG SOI
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	i := 2
	for i+4 <= len(data) {
		if data[i] != 0xFF {
			// Not a marker where expected — give up safely.
			return 1
		}
		marker := data[i+1]
		// Standalone markers without length (RSTn, SOI, EOI, TEM).
		if marker == 0xD8 || marker == 0xD9 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			i += 2
			continue
		}
		// SOS (0xDA) — compressed data follows, no EXIF beyond this point.
		if marker == 0xDA {
			return 1
		}
		if i+4 > len(data) {
			return 1
		}
		segLen := int(data[i+2])<<8 | int(data[i+3]) // includes the 2 length bytes
		if segLen < 2 || i+2+segLen > len(data) {
			return 1
		}
		if marker == 0xE1 { // APP1
			seg := data[i+4 : i+2+segLen]
			if o, ok := orientationFromAPP1(seg); ok {
				return o
			}
		}
		i += 2 + segLen
	}
	return 1
}

// orientationFromAPP1 parses the Exif payload of an APP1 segment and returns the
// Orientation value if present. seg is the segment body (after the 2 length bytes).
func orientationFromAPP1(seg []byte) (int, bool) {
	// Must start with "Exif\0\0".
	if len(seg) < 6 || string(seg[0:4]) != "Exif" || seg[4] != 0x00 {
		return 0, false
	}
	tiff := seg[6:]
	if len(tiff) < 8 {
		return 0, false
	}
	var le bool
	switch {
	case tiff[0] == 'I' && tiff[1] == 'I':
		le = true // little-endian
	case tiff[0] == 'M' && tiff[1] == 'M':
		le = false // big-endian
	default:
		return 0, false
	}
	u16 := func(b []byte) uint16 {
		if le {
			return uint16(b[0]) | uint16(b[1])<<8
		}
		return uint16(b[0])<<8 | uint16(b[1])
	}
	u32 := func(b []byte) uint32 {
		if le {
			return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
		}
		return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	}
	// 42 magic at bytes 2..3.
	if u16(tiff[2:4]) != 42 {
		return 0, false
	}
	ifdOff := u32(tiff[4:8])
	if ifdOff+2 > uint32(len(tiff)) {
		return 0, false
	}
	count := u16(tiff[ifdOff : ifdOff+2])
	entryBase := ifdOff + 2
	for e := uint32(0); e < uint32(count); e++ {
		off := entryBase + e*12
		if off+12 > uint32(len(tiff)) {
			return 0, false
		}
		tag := u16(tiff[off : off+2])
		if tag != 0x0112 { // Orientation
			continue
		}
		// type should be SHORT(3); value stored in the first 2 bytes of the
		// value/offset field (bytes off+8..off+10), per endianness.
		v := int(u16(tiff[off+8 : off+10]))
		if v >= 1 && v <= 8 {
			return v, true
		}
		return 0, false
	}
	return 0, false
}

// applyOrientation returns a new image with the EXIF orientation baked into the
// pixels. orientation must be 1..8; 1 returns src unchanged.
func applyOrientation(src image.Image, orientation int) image.Image {
	if orientation <= 1 || orientation > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	// Orientations 5..8 transpose dimensions.
	var dst *image.RGBA
	if orientation >= 5 {
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
	} else {
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	for j := 0; j < h; j++ {
		for i := 0; i < w; i++ {
			c := src.At(b.Min.X+i, b.Min.Y+j)
			var dx, dy int
			switch orientation {
			case 2: // flip horizontal
				dx, dy = w-1-i, j
			case 3: // rotate 180
				dx, dy = w-1-i, h-1-j
			case 4: // flip vertical
				dx, dy = i, h-1-j
			case 5: // transpose
				dx, dy = j, i
			case 6: // rotate 90° CW
				dx, dy = h-1-j, i
			case 7: // transverse
				dx, dy = h-1-j, w-1-i
			case 8: // rotate 90° CCW
				dx, dy = j, w-1-i
			}
			dst.Set(dx, dy, c)
		}
	}
	return dst
}

// autoOrientJPEG inspects a JPEG's EXIF Orientation and, when it is not already
// upright (1), returns a re-encoded JPEG with the rotation baked into the pixels
// and the EXIF stripped. It returns (newBytes, true) when it rewrote the image,
// or (original, false) when nothing was needed or the input is not a rotatable
// JPEG. Any decode/encode failure falls back to (original, false) so uploads
// never break on an odd file.
func autoOrientJPEG(data []byte) ([]byte, bool) {
	o := readJPEGOrientation(data)
	if o <= 1 {
		return data, false
	}
	src, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return data, false
	}
	dst := applyOrientation(src, o)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: autoOrientJPEGQuality}); err != nil {
		return data, false
	}
	return buf.Bytes(), true
}
