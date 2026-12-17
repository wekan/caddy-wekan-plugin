package web

import (
	"encoding/binary"
	"image/color"
	"testing"
)

func TestThumbnailSGI(t *testing.T) {
	data := make([]byte, 512)
	copy(data, []byte{1, 218, 0, 2, 0, 2, 0, 1, 0, 2, 0, 1})
	data = append(data, 0, 0, 255, 255)
	img, err := decodeThumbnailSGI(data)
	if err != nil || img.At(0, 0) != (color.NRGBA{255, 255, 255, 255}) || img.At(0, 1) != (color.NRGBA{0, 0, 0, 255}) {
		t.Fatalf("16-bit grayscale orientation: %v", err)
	}
	for _, change := range []struct {
		offset int
		value  uint16
	}{{0, 0}, {2, 3}, {4, 4}, {6, 0}, {8, 0}, {10, 5}, {104, 1}} {
		broken := append([]byte(nil), data...)
		binary.BigEndian.PutUint16(broken[change.offset:], change.value)
		if _, err := decodeThumbnailSGI(broken); err == nil {
			t.Errorf("accepted invalid field at %d", change.offset)
		}
	}
	row := make([]byte, 2)
	if !sgiScanline(row, []byte{0, 2, 128, 0, 0, 0}, 2) || row[0] != 128 || row[1] != 128 {
		t.Fatal("16-bit repeat")
	}
	for _, bad := range [][]byte{{0}, {3, 0, 0}, {2, 0}, {130, 1}, {2, 1, 0, 0}} {
		if sgiScanline(row, bad, 1) {
			t.Errorf("accepted bad packet %v", bad)
		}
	}
}
