package web

import (
	"bytes"
	"encoding/binary"
	"image/color"
	"testing"
)

func sunRasterFixture(width, height, depth, format uint32, palette, payload []byte) []byte {
	var buf bytes.Buffer
	mapKind := uint32(0)
	if len(palette) != 0 {
		mapKind = 1
	}
	for _, field := range []uint32{0x59a66a95, width, height, depth, uint32(len(payload)), format, mapKind, uint32(len(palette))} {
		_ = binary.Write(&buf, binary.BigEndian, field)
	}
	buf.Write(palette)
	buf.Write(payload)
	return buf.Bytes()
}

func TestSunRasterThumbnail(t *testing.T) {
	palette := []byte{0, 255, 0, 0, 0, 0}
	for _, tc := range []struct {
		name string
		data []byte
		want [2]color.NRGBA
	}{
		{"monochrome", sunRasterFixture(2, 1, 1, 0, nil, []byte{0x40, 0}),
			[2]color.NRGBA{{255, 255, 255, 255}, {0, 0, 0, 255}}},
		{"grayscale with escaped 0x80", sunRasterFixture(2, 1, 8, 2, nil, []byte{0x80, 0, 42}),
			[2]color.NRGBA{{128, 128, 128, 255}, {42, 42, 42, 255}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img, err := decodeThumbnailSunRaster(tc.data)
			if err != nil {
				t.Fatal(err)
			}
			for x, want := range tc.want {
				if got := img.At(x, 0); got != want {
					t.Errorf("pixel %d: got %v, want %v", x, got, want)
				}
			}
		})
	}

	for _, data := range [][]byte{
		sunRasterFixture(1, 1, 24, 1, nil, []byte{0, 0, 255, 0}),
		sunRasterFixture(1, 1, 32, 3, nil, []byte{0, 255, 0, 0}),
		sunRasterFixture(1, 1, 4, 1, palette, []byte{16, 0}),
		sunRasterFixture(1, 2, 8, 2, palette, []byte{128, 3, 1}),
	} {
		img, err := decodeThumbnailSunRaster(data)
		if err != nil {
			t.Fatal(err)
		}
		for y := range img.Bounds().Dy() {
			if actual := img.At(0, y); actual != (color.NRGBA{R: 255, A: 255}) {
				t.Errorf("row %d: unexpected color %v", y, actual)
			}
		}
		if _, _, err := makeThumbnail(bytes.NewReader(data), ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, data := range [][]byte{
		sunRasterFixture(1, 1, 4, 1, palette, []byte{32, 0}),
		sunRasterFixture(1, 1, 8, 2, palette, []byte{128, 2, 1}),
		sunRasterFixture(1, 1, 8, 2, palette, []byte{1, 0, 128}),
		sunRasterFixture(4096, 2048, 8, 2, nil, []byte{128, 255, 1}),
	} {
		if _, _, err := makeThumbnail(bytes.NewReader(data), ""); err == nil {
			t.Errorf("accepted malformed Sun raster: %x", data)
		}
	}
	for _, attachment := range []Attachment{
		{Name: "sample.sunras", Type: "application/octet-stream"},
		{Name: "sample.IM8"},
		{Type: "image/x-ora-rasf"},
	} {
		if !attachment.Thumbnail() {
			t.Errorf("thumbnail unavailable for %s (%s)", attachment.Name, attachment.Type)
		}
	}
}
