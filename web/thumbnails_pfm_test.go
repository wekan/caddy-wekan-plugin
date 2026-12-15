package web

import (
	"encoding/binary"
	"image/color"
	"math"
	"testing"
)

const pfmSample = "PF\n1 2\n1.0\n" +
	"\x00\x00\x00\x00\x3f\x80\x00\x00\x00\x00\x00\x00" +
	"\x3f\x80\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"

func TestPFMThumbnail(t *testing.T) {
	img, err := decodeThumbnailPFM([]byte(pfmSample))
	if err != nil {
		t.Fatal(err)
	}
	if top, bottom := img.At(0, 0), img.At(0, 1); top != (color.RGBA64{R: 65535, A: 65535}) ||
		bottom != (color.RGBA64{G: 65535, A: 65535}) {
		t.Fatalf("PFM rows: %v, %v", top, bottom)
	}

	gray := binary.LittleEndian.AppendUint32([]byte("Pf\r\n1 1\r\n-2\r\n"), math.Float32bits(.25))
	img, err = decodeThumbnailPFM(gray)
	if err != nil {
		t.Fatal(err)
	}
	if got := img.At(0, 0); got != (color.RGBA64{R: 32768, G: 32768, B: 32768, A: 65535}) {
		t.Errorf("scaled grayscale pixel: %v", got)
	}
	nonfinite := binary.BigEndian.AppendUint32([]byte("Pf\n1 1\n1\n"), 0x7f800000)
	for _, data := range [][]byte{
		[]byte(pfmSample[:len(pfmSample)-1]), nonfinite,
		[]byte("Pf\n-1 1\n1\n"), []byte("Pf\n0 1\n1\n"),
		[]byte("Pf\n2147483647 2147483647\n1\n"),
		[]byte("Pf\n9223372036854775807 2\n1\n"),
	} {
		if _, err := decodeThumbnailPFM(data); err == nil {
			t.Errorf("accepted malformed PFM: %x", data)
		}
	}
}
