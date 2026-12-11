package web

import (
	"image/color"
	"strings"
	"testing"
)

const xbmSample = "#define sample_width 2\n#define sample_height 1\nstatic unsigned char sample_bits[] = {0x01};"

func TestXBMThumbnail(t *testing.T) {
	header := "#define example_width 2\n#define example_height 2\n"
	for _, source := range []string{
		"static unsigned char example_bits[] = {0x01, /* row */ 0x02};",
		"static short example_bits[] = {0x0001, 0x0002,};",
		"static unsigned char example_bits[] = {0x01, 0x02}; /* trailing comment */",
	} {
		img, err := decodeThumbnailXBM([]byte(header + source))
		if err != nil {
			t.Fatal(err)
		}
		for y := range 2 {
			for x := range 2 {
				want := color.Gray{Y: 255}
				if x == y {
					want.Y = 0
				}
				if got := img.At(x, y); got != want {
					t.Errorf("pixel %d,%d = %v, want %v", x, y, got, want)
				}
			}
		}
		if _, _, err := makeThumbnail(strings.NewReader(header+source), "xbm"); err != nil {
			t.Fatal(err)
		}
	}
	for _, source := range []string{
		"static char example_bits[] = {0x01};",
		"static char example_bits[] = {0x100, 0x02};",
		"static char example_bits[] = {0x01 0x02};",
		"static char example_bits[] = {0x01, 0x02}; extra",
		"static char example_bits[] = {0x01, 0x02}; /* unfinished",
	} {
		if _, err := decodeThumbnailXBM([]byte(header + source)); err == nil {
			t.Errorf("accepted malformed bitmap: %s", source)
		}
	}
	a := Attachment{Name: "example.XBM", Type: "application/octet-stream"}
	if !a.Thumbnail() || thumbnailFormatHint(&a) != "xbm" {
		t.Fatal("generic upload does not select XBM decoder")
	}
}
