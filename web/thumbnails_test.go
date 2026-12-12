package web

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

func TestJPEGThumbnailOrientation(t *testing.T) {
	photo := image.NewRGBA(image.Rect(0, 0, 32, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 32; x++ {
			pixel := color.RGBA{R: 255, A: 255}
			if x >= 16 {
				pixel = color.RGBA{B: 255, A: 255}
			}
			photo.SetRGBA(x, y, pixel)
		}
	}
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, photo, nil); err != nil {
		t.Fatal(err)
	}
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			app := make([]byte, 32)
			copy(app, []byte{0xff, 0xe1, 0, 30, 'E', 'x', 'i', 'f', 0, 0})
			tiff := app[10:]
			if order == binary.LittleEndian {
				copy(tiff, "II")
			} else {
				copy(tiff, "MM")
			}
			order.PutUint16(tiff[2:], 42)
			order.PutUint32(tiff[4:], 8)
			order.PutUint16(tiff[8:], 1)
			order.PutUint16(tiff[10:], 0x0112)
			order.PutUint16(tiff[12:], 3)
			order.PutUint32(tiff[14:], 1)
			order.PutUint16(tiff[18:], 6)
			input := append([]byte{0xff, 0xd8}, app...)
			input = append(input, plain.Bytes()[2:]...)
			data, _, err := makeThumbnail(bytes.NewReader(input), "")
			if err != nil {
				t.Fatal(err)
			}
			got, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if got.Bounds().Size() != (image.Point{X: 16, Y: 32}) {
				t.Fatalf("rotated size: %v", got.Bounds())
			}
			topR, _, topB, _ := got.At(8, 4).RGBA()
			bottomR, _, bottomB, _ := got.At(8, 27).RGBA()
			if topR <= topB || bottomB <= bottomR {
				t.Fatal("expected red above blue after clockwise rotation")
			}
		})
	}
}

func pngIcon(t *testing.T, frames ...image.Image) []byte {
	t.Helper()
	header := make([]byte, 6+16*len(frames))
	binary.LittleEndian.PutUint16(header[2:], 1)
	binary.LittleEndian.PutUint16(header[4:], uint16(len(frames)))
	var encoded bytes.Buffer
	offset := len(header)
	for i, frame := range frames {
		length := encoded.Len()
		if err := png.Encode(&encoded, frame); err != nil {
			t.Fatal(err)
		}
		entry := header[6+16*i:]
		entry[0], entry[1] = byte(frame.Bounds().Dx()), byte(frame.Bounds().Dy())
		binary.LittleEndian.PutUint32(entry[8:], uint32(encoded.Len()-length))
		binary.LittleEndian.PutUint32(entry[12:], uint32(offset+length))
	}
	return append(header, encoded.Bytes()...)
}

func TestPNGIconThumbnail(t *testing.T) {
	icon := pngIcon(t, image.NewNRGBA(image.Rect(0, 0, 16, 16)), image.NewNRGBA(image.Rect(0, 0, 256, 64)))
	data, mediaType, err := makeThumbnail(bytes.NewReader(icon), "")
	if err != nil || mediaType != "image/png" {
		t.Fatalf("ICO preview: %q, %v", mediaType, err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != 256 || cfg.Height != 64 {
		t.Fatalf("ICO frame dimensions: %+v, %v", cfg, err)
	}
	invalid := bytes.Clone(icon)
	binary.LittleEndian.PutUint32(invalid[18:], ^uint32(0))
	binary.LittleEndian.PutUint32(invalid[34:], ^uint32(0))
	if _, _, err := makeThumbnail(bytes.NewReader(invalid), ""); err == nil {
		t.Fatal("ICO with out-of-file frame offsets was accepted")
	}
}

func bitmapIcon(depth uint16, palette, pixels, mask []byte) []byte {
	const offset, header = 22, 40
	data := make([]byte, offset+header)
	le := binary.LittleEndian
	le.PutUint16(data[2:], 1)
	le.PutUint16(data[4:], 1)
	data[6], data[7] = 2, 1
	le.PutUint32(data[14:], uint32(header+len(palette)+len(pixels)+len(mask)))
	le.PutUint32(data[18:], offset)
	dib := data[offset:]
	le.PutUint32(dib, header)
	le.PutUint32(dib[4:], 2)
	le.PutUint32(dib[8:], 2)
	le.PutUint16(dib[12:], 1)
	le.PutUint16(dib[14:], depth)
	le.PutUint32(dib[32:], uint32(len(palette)/4))
	data = append(data, palette...)
	data = append(data, pixels...)
	return append(data, mask...)
}

func TestBitmapIconThumbnail(t *testing.T) {
	mask := []byte{0x40, 0, 0, 0}
	for _, tc := range []struct {
		name                  string
		depth                 uint16
		palette, pixels, mask []byte
		alpha                 uint8
	}{
		{"indexed", 1, []byte{0, 0, 255, 0, 255, 0, 0, 0}, []byte{0x40, 0, 0, 0}, mask, 255},
		{"rgb555", 16, nil, []byte{0, 0x7c, 0x1f, 0}, mask, 255},
		{"rgb", 24, nil, []byte{0, 0, 255, 255, 0, 0, 0, 0}, mask, 255},
		{"rgbx", 32, nil, []byte{0, 0, 255, 0, 255, 0, 0, 0}, mask, 255},
		{"rgba", 32, nil, []byte{0, 0, 255, 128, 255, 0, 0, 0}, nil, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			icon := bitmapIcon(tc.depth, tc.palette, tc.pixels, tc.mask)
			data, mediaType, err := makeThumbnail(bytes.NewReader(icon), "")
			if err != nil || mediaType != "image/png" {
				t.Fatalf("ICO preview: %q, %v", mediaType, err)
			}
			got, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			left := color.NRGBAModel.Convert(got.At(0, 0)).(color.NRGBA)
			_, _, _, rightAlpha := got.At(1, 0).RGBA()
			if left != (color.NRGBA{R: 255, A: tc.alpha}) || rightAlpha != 0 {
				t.Fatalf("ICO color or transparency: left %+v, right alpha %d", left, rightAlpha)
			}
		})
	}
	if _, _, err := makeThumbnail(bytes.NewReader(bitmapIcon(24, nil, make([]byte, 8), nil)), ""); err == nil {
		t.Fatal("ICO with truncated transparency mask was accepted")
	}
}

func TestBitmapIconHeaderVariants(t *testing.T) {
	le := binary.LittleEndian
	wrap := func(frame []byte) []byte {
		header := bitmapIcon(24, nil, nil, nil)[:22]
		le.PutUint32(header[14:], uint32(len(frame)))
		return append(header, frame...)
	}
	core := make([]byte, 12)
	le.PutUint32(core, 12)
	le.PutUint16(core[4:], 2)
	le.PutUint16(core[6:], 2)
	le.PutUint16(core[8:], 1)
	le.PutUint16(core[10:], 1)
	core = append(core, 0, 0, 255, 255, 0, 0)         // red and blue palette entries
	core = append(core, 0x40, 0, 0, 0, 0x40, 0, 0, 0) // pixels and AND mask
	for _, headerSize := range []int{12, 40, 108, 124} {
		t.Run(strconv.Itoa(headerSize), func(t *testing.T) {
			frame := core
			alpha := uint8(255)
			if headerSize != 12 {
				frame = make([]byte, max(headerSize, 52))
				le.PutUint32(frame, uint32(headerSize))
				le.PutUint32(frame[4:], 2)
				le.PutUint32(frame[8:], 2)
				le.PutUint16(frame[12:], 1)
				le.PutUint32(frame[16:], 3)
				if headerSize == 40 {
					le.PutUint16(frame[14:], 16)
					le.PutUint32(frame[40:], 0xf800)
					le.PutUint32(frame[44:], 0x07e0)
					le.PutUint32(frame[48:], 0x001f)
					frame = append(frame, 0, 0xf8, 0x1f, 0, 0x40, 0, 0, 0)
				} else {
					le.PutUint16(frame[14:], 32)
					le.PutUint32(frame[40:], 0x000000ff)
					le.PutUint32(frame[44:], 0x0000ff00)
					le.PutUint32(frame[48:], 0x00ff0000)
					le.PutUint32(frame[52:], 0xff000000)
					frame = append(frame, 255, 0, 0, 128, 0, 0, 255, 0)
					alpha = 128
				}
			}
			data, _, err := makeThumbnail(bytes.NewReader(wrap(frame)), "")
			if err != nil {
				t.Fatal(err)
			}
			got, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			left := color.NRGBAModel.Convert(got.At(0, 0)).(color.NRGBA)
			_, _, _, rightAlpha := got.At(1, 0).RGBA()
			if left != (color.NRGBA{R: 255, A: alpha}) || rightAlpha != 0 {
				t.Fatalf("ICO color or transparency: left %+v, right alpha %d", left, rightAlpha)
			}
			if headerSize != 12 {
				le.PutUint32(frame[44:], le.Uint32(frame[40:]))
				if _, _, err := makeThumbnail(bytes.NewReader(wrap(frame)), ""); err == nil {
					t.Fatal("ICO with overlapping color masks was accepted")
				}
			}
		})
	}
}

func qoiFixture(width uint32, chunks ...byte) []byte {
	header := []byte{'q', 'o', 'i', 'f', 0, 0, 0, 0, 0, 0, 0, 1, 4, 0}
	binary.BigEndian.PutUint32(header[4:], width)
	return append(append(header, chunks...), 0, 0, 0, 0, 0, 0, 0, 1)
}

func TestQOIThumbnail(t *testing.T) {
	input := qoiFixture(7, 0xfe, 8, 9, 10, 0x79, 0xa2, 0x79, 0, 0xff, 100, 200, 40, 128, 0xc1)
	src, err := decodeThumbnailQOI(input)
	if err != nil {
		t.Fatal(err)
	}
	for i, expect := range []color.NRGBA{
		{8, 9, 10, 255}, {9, 9, 9, 255}, {10, 11, 12, 255}, {8, 9, 10, 255},
		{100, 200, 40, 128}, {100, 200, 40, 128}, {100, 200, 40, 128},
	} {
		if got := src.At(i, 0); got != expect {
			t.Errorf("pixel %d: got %v, want %v", i, got, expect)
		}
	}
	for _, bad := range [][]byte{
		qoiFixture(1, 0xc1),
		qoiFixture(1, 0xff, 0, 0),
		qoiFixture(1, 0xc0, 0xc0),
		qoiFixture(^uint32(0), 0xc0),
		input[:len(input)-1],
	} {
		if _, _, err := makeThumbnail(bytes.NewReader(bad), ""); err == nil {
			t.Errorf("invalid QOI accepted: %x", bad)
		}
	}
}

const farbfeldSample = "farbfeld\x00\x00\x00\x01\x00\x00\x00\x01\xff\xff\x00\x00\x00\x00\x80\x80"

func TestFarbfeldThumbnail(t *testing.T) {
	src, err := decodeThumbnailFarbfeld([]byte(farbfeldSample))
	if err != nil {
		t.Fatal(err)
	}
	if got := src.At(0, 0); got != (color.NRGBA64{R: 65535, A: 0x8080}) {
		t.Errorf("farbfeld RGBA sample: %v", got)
	}
	for _, data := range []string{
		farbfeldSample[:len(farbfeldSample)-1], farbfeldSample + "extra",
		farbfeldSample[:8] + "\xff\xff\xff\xff" + farbfeldSample[12:],
	} {
		if _, _, err := makeThumbnail(strings.NewReader(data), ""); err == nil {
			t.Errorf("accepted malformed farbfeld: %x", data)
		}
	}
}

func TestWBMPThumbnail(t *testing.T) {
	row := make([]byte, 17)
	row[0], row[16] = 128, 128
	wbmp := append([]byte{0, 0, 0x81, 1, 2}, append(row, make([]byte, len(row))...)...)
	preview, err := decodeThumbnailWBMP(wbmp)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Bounds().Size() != (image.Point{X: 129, Y: 2}) {
		t.Fatal(preview.Bounds())
	}
	for point, want := range map[image.Point]uint8{{0, 0}: 255, {1, 0}: 0, {128, 0}: 255, {0, 1}: 0} {
		if got := preview.At(point.X, point.Y); got != (color.Gray{Y: want}) {
			t.Errorf("%v: got %v, want %d", point, got, want)
		}
	}
	for _, bad := range [][]byte{wbmp[:len(wbmp)-1], {1, 0, 1, 1, 128}, {0, 128, 1, 1, 128}, {0, 0, 255, 255, 255, 255, 127, 1, 0}} {
		if _, err := decodeThumbnailWBMP(bad); err == nil {
			t.Errorf("accepted malformed WBMP: %x", bad)
		}
	}
}

const pamHeader = "P7\n# 16-bit image with opacity\nWIDTH 2\nHEIGHT 1\nDEPTH 4\nMAXVAL 1023\nTUPLTYPE RGB_ALPHA\nENDHDR\n"
const pamSample = pamHeader + "\x03\xff\x00\x00\x00\x00\x01\x00\x00\x00\x03\xff\x00\x00\x03\xff"

func TestPAMThumbnail(t *testing.T) {
	src, err := decodeThumbnailNetpbm([]byte(pamSample))
	if err != nil {
		t.Fatal(err)
	}
	for x, want := range []color.NRGBA{{R: 255, A: 64}, {G: 255, A: 255}} {
		if got := color.NRGBAModel.Convert(src.At(x, 0)); got != want {
			t.Errorf("pixel %d: got %v, want %v", x, got, want)
		}
	}
	mono := "P7\nWIDTH 2\nHEIGHT 1\nDEPTH 1\nMAXVAL 1\nTUPLTYPE BLACKANDWHITE\nENDHDR\n\x00\x01"
	src, err = decodeThumbnailNetpbm([]byte(mono))
	if err != nil {
		t.Fatal(err)
	}
	if src.At(0, 0) != (color.NRGBA{A: 255}) || src.At(1, 0) != (color.NRGBA{255, 255, 255, 255}) {
		t.Fatal("incorrect monochrome sample polarity")
	}
	for _, input := range []string{
		pamSample[:len(pamSample)-1],
		pamSample[:len(pamSample)-2] + "\x04\x00",
		strings.Replace(pamSample, "WIDTH 2", "WIDTH 2\nWIDTH 2", 1),
		strings.Replace(pamSample, "HEIGHT 1", "HEIGHT 40000000", 1),
	} {
		if _, err := decodeThumbnailNetpbm([]byte(input)); err == nil {
			t.Errorf("accepted malformed PAM: %q", input)
		}
	}
}

func TestNetpbmThumbnail(t *testing.T) {
	white := color.NRGBA{255, 255, 255, 255}
	black := color.NRGBA{0, 0, 0, 255}
	for _, tc := range []struct {
		name, data string
		want       []color.NRGBA
	}{
		{"P1", "P1\n# a comment\n2 1\n01\n", []color.NRGBA{white, black}},
		{"P2", "P2\n2 1\n15\n0 # low\n15", []color.NRGBA{black, white}},
		{"P3", "P3\n1 1\n3\n3 1 0", []color.NRGBA{{255, 85, 0, 255}}},
		{"P4", "P4\n1 2# bottom row is white\n\x80\x00", []color.NRGBA{black, white}},
		{"P5", "P5\n2 1\n255\n#\n", []color.NRGBA{{35, 35, 35, 255}, {10, 10, 10, 255}}},
		{"P6", "P6\n1 1\n65535\n\xff\xff\x80\x00\x00\x00", []color.NRGBA{{255, 128, 0, 255}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, err := decodeThumbnailNetpbm([]byte(tc.data))
			if err != nil {
				t.Fatal(err)
			}
			size := src.Bounds().Size()
			if size.X*size.Y != len(tc.want) {
				t.Fatalf("unexpected size: %v", size)
			}
			for i, want := range tc.want {
				if got := color.NRGBAModel.Convert(src.At(i%size.X, i/size.X)); got != want {
					t.Errorf("pixel %d: got %v, want %v", i, got, want)
				}
			}
		})
	}
	for _, input := range []string{
		"P1 1 1 2",
		"P2 1 1 15 16",
		"P4 9 2\n\x80",
		"P5 10000 10000 255\n\x00",
		"P6 1 1 65535\n\x00\x01",
		"P6 1 1 65536\n\x00\x01",
	} {
		if _, _, err := makeThumbnail(strings.NewReader(input), ""); err == nil {
			t.Errorf("invalid Netpbm accepted: %q", input)
		}
	}
}

func targaFixture(kind, depth, descriptor byte, width, height uint16, pixels ...byte) []byte {
	header := make([]byte, 18)
	header[2], header[16], header[17] = kind, depth, descriptor
	binary.LittleEndian.PutUint16(header[12:], width)
	binary.LittleEndian.PutUint16(header[14:], height)
	return append(header, pixels...)
}

func TestTargaThumbnail(t *testing.T) {
	indexed := targaFixture(9, 16, 0x20, 2, 1, 0, 0, 255, 0x81, 0x23, 1)
	indexed[1], indexed[3], indexed[4], indexed[5], indexed[7] = 1, 0x23, 1, 1, 24
	for _, tc := range []struct {
		name  string
		input []byte
		want  []color.NRGBA
	}{
		{"raw-right-origin", targaFixture(2, 24, 0x30, 2, 1, 255, 0, 0, 0, 0, 255),
			[]color.NRGBA{{255, 0, 0, 255}, {0, 0, 255, 255}}},
		{"raw-bottom-origin", targaFixture(2, 15, 0, 1, 2, 31, 0, 0, 124),
			[]color.NRGBA{{255, 0, 0, 255}, {0, 0, 255, 255}}},
		{"uncompressed-gray", targaFixture(3, 8, 0, 1, 1, 96), []color.NRGBA{{96, 96, 96, 255}}},
		{"rle-gray-alpha", targaFixture(11, 16, 0x28, 2, 1, 0x81, 80, 128),
			[]color.NRGBA{{80, 80, 80, 128}, {80, 80, 80, 128}}},
		{"rle-raw-rgba", targaFixture(10, 32, 0x28, 2, 1, 1, 0, 0, 255, 128, 255, 0, 0, 32),
			[]color.NRGBA{{255, 0, 0, 128}, {0, 0, 255, 32}}},
		{"indexed-with-offset", indexed, []color.NRGBA{{255, 0, 0, 255}, {255, 0, 0, 255}}},
		{"1555-alpha", targaFixture(2, 16, 1, 1, 1, 0, 124), []color.NRGBA{{255, 0, 0, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, err := decodeThumbnailTarga(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			size := src.Bounds().Size()
			if size.X*size.Y != len(tc.want) {
				t.Fatalf("unexpected size: %v", size)
			}
			for i, want := range tc.want {
				if got := color.NRGBAModel.Convert(src.At(i%size.X, i/size.X)); got != want {
					t.Errorf("pixel %d: got %v, want %v", i, got, want)
				}
			}
		})
	}
	badIndex := bytes.Clone(indexed)
	badIndex[len(badIndex)-1] = 0
	for _, bad := range [][]byte{
		targaFixture(10, 24, 0, 1, 1, 0x81, 0, 0, 0),
		targaFixture(2, 24, 0, 65535, 65535, 0, 0, 0),
		targaFixture(2, 24, 0, 1, 1, 0, 0),
		badIndex,
	} {
		if _, _, err := makeThumbnail(bytes.NewReader(bad), "tga"); err == nil {
			t.Errorf("invalid TGA accepted: %x", bad)
		}
	}
}

func pcxFixture(width, height uint16, depth, planes, encoding byte, stride uint16, raster ...byte) []byte {
	header := make([]byte, 128)
	header[0], header[1], header[2], header[3], header[65] = 10, 5, encoding, depth, planes
	binary.LittleEndian.PutUint16(header[8:], width-1)
	binary.LittleEndian.PutUint16(header[10:], height-1)
	binary.LittleEndian.PutUint16(header[66:], stride)
	return append(header, raster...)
}

func TestPCXThumbnail(t *testing.T) {
	red, blue := color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}
	packed := pcxFixture(2, 1, 2, 1, 0, 2, 0x60, 0)
	planar := pcxFixture(2, 1, 1, 4, 0, 2, 0x80, 0, 0x40, 0, 0, 0, 0, 0)
	for _, input := range [][]byte{packed, planar} {
		input[19], input[24] = 255, 255
	}
	indexed := pcxFixture(2, 1, 8, 1, 1, 2, 1, 2)
	palette := make([]byte, 256*3)
	palette[3], palette[8] = 255, 255
	indexed = append(append(indexed, 12), palette...)
	rgb := pcxFixture(1, 1, 8, 3, 1, 2, 0xc1, 255, 0, 128, 0, 64, 0)
	mono := pcxFixture(2, 1, 1, 1, 0, 2, 0x40, 0)
	for _, tc := range []struct {
		name  string
		input []byte
		want  []color.RGBA
	}{
		{"packed", packed, []color.RGBA{red, blue}},
		{"planar-index", planar, []color.RGBA{red, blue}},
		{"indexed", indexed, []color.RGBA{red, blue}},
		{"planar-rgb", rgb, []color.RGBA{{255, 128, 64, 255}}},
		{"monochrome-default", mono, []color.RGBA{{0, 0, 0, 255}, {255, 255, 255, 255}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, err := decodeThumbnailPCX(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			for x, want := range tc.want {
				if got := color.RGBAModel.Convert(src.At(x, 0)); got != want {
					t.Errorf("pixel %d: got %v, want %v", x, got, want)
				}
			}
		})
	}
	for _, bad := range [][]byte{
		pcxFixture(1, 2, 8, 3, 1, 2, 0xc7, 0, 0xc5, 0),
		pcxFixture(1, 1, 8, 3, 1, 2, 0xc0, 0),
		pcxFixture(1, 1, 8, 3, 1, 3, 0xc9, 0),
		pcxFixture(1, 1, 8, 1, 0, 2, 0, 0),
		indexed[:len(indexed)-1],
	} {
		if _, _, err := makeThumbnail(bytes.NewReader(bad), "pcx"); err == nil {
			t.Errorf("invalid PCX accepted: %x", bad[:128])
		}
	}
}

// #3275: an image attachment's thumbnail, behind the original's checks: at
// most 512 on its longest side, never enlarged, JPEG or - with transparency -
// PNG; none for SVG, text or a picture too large to read.
const losslessWebPSample = "RIFF\x1c\x00\x00\x00WEBPVP8L\x10\x00\x00\x00/\x00\x00\x00\x00\x07P\xc2\xfeG\xff\x03\x11\xd1\xff\x00"

func TestAttachmentThumbnails(t *testing.T) {
	w := newTestWeKan(t)
	w.s.FilesDir = filepath.Join(t.TempDir(), "files")
	ann := w.seedUser(t, "ann", "pw")
	w.seedUser(t, "zed", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, ann, "Pictures")
	if err := os.MkdirAll(filepath.Join(w.s.FilesDir, "attachments"), 0o750); err != nil {
		t.Fatal(err)
	}
	img := func(wd, ht int, alpha bool) *image.NRGBA {
		m := image.NewNRGBA(image.Rect(0, 0, wd, ht))
		for y := 0; y < ht; y++ {
			for x := 0; x < wd; x++ {
				a := uint8(255)
				if alpha && x < wd/2 {
					a = 0
				}
				m.SetNRGBA(x, y, color.NRGBA{uint8(x), uint8(y), 99, a})
			}
		}
		return m
	}
	encode := func(m image.Image, asJPEG bool) []byte {
		var buf bytes.Buffer
		if asJPEG {
			_ = jpeg.Encode(&buf, m, nil)
		} else {
			_ = png.Encode(&buf, m)
		}
		return buf.Bytes()
	}
	// A PNG whose header claims 100000 x 100000 pixels: refused unread.
	bomb := func() []byte {
		var buf bytes.Buffer
		buf.Write([]byte("\x89PNG\r\n\x1a\n"))
		ihdr := make([]byte, 13)
		binary.BigEndian.PutUint32(ihdr[0:], 100000)
		binary.BigEndian.PutUint32(ihdr[4:], 100000)
		ihdr[8], ihdr[9] = 8, 2
		chunk := append([]byte("IHDR"), ihdr...)
		_ = binary.Write(&buf, binary.BigEndian, uint32(13))
		buf.Write(chunk)
		_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(chunk))
		return buf.Bytes()
	}()
	file := func(id, name, typ string, data []byte) {
		_, _ = w.db.Collection("attachments").InsertOne(ctx, bson.M{"_id": id, "name": name, "type": typ, "size": len(data),
			"meta": bson.M{"boardId": b.ID, "cardId": "c"}, "uploadedAt": time.Now()})
		_ = os.WriteFile(filepath.Join(w.s.FilesDir, "attachments", id), data, 0o640)
	}
	file("thAlpha", "wide.png", "application/octet-stream", encode(img(2000, 1000, true), false))
	file("thPhoto", "photo.jpg", "application/octet-stream", encode(img(800, 600, false), true))
	file("thSmall", "small.png", "image/png", encode(img(100, 100, false), false))
	file("thIcon", "small.ico", "application/octet-stream", pngIcon(t, img(32, 16, true)))
	cursor := pngIcon(t, img(32, 16, true))
	cursor[2] = 2
	file("thCursor", "sample.CUR", "application/octet-stream", cursor)
	truncatedCursor := cursor[:len(cursor)-1]
	file("thBadCursor", "broken.cur", "application/octet-stream", truncatedCursor)
	icon := bytes.Clone(cursor)
	icon[2] = 1
	file("thWrongCursor", "wrong.cur", "application/octet-stream", icon)
	var gifData, tiffData bytes.Buffer
	if err := gif.Encode(&gifData, img(3, 2, false), nil); err != nil {
		t.Fatal(err)
	}
	if err := tiff.Encode(&tiffData, img(4, 3, true), nil); err != nil {
		t.Fatal(err)
	}
	file("thGIFBinary", "sample.GIF", "application/octet-stream", gifData.Bytes())
	file("thTIFFBinary", "sample.TIFF", "application/octet-stream", tiffData.Bytes())
	file("thWebPBinary", "sample.WEBP", "application/octet-stream", []byte(losslessWebPSample))
	file("thBadWebP", "broken.webp", "application/octet-stream", []byte(losslessWebPSample[:26]))
	var bmpData bytes.Buffer
	if err := bmp.Encode(&bmpData, img(3, 2, false)); err != nil {
		t.Fatal(err)
	}
	file("thBMPBinary", "sample.BMP", "application/octet-stream", bmpData.Bytes())
	file("thQOI", "sample.qoi", "application/octet-stream", qoiFixture(1, 0xff, 100, 200, 40, 128))
	file("thPPM", "sample.ppm", "application/octet-stream", []byte("P6\n2 1\n255\n\xff\x00\x00\x00\x00\xff"))
	file("thFarbfeld", "sample.ff", "image/x-farbfeld", []byte(farbfeldSample))
	raster := sunRasterFixture(1, 2, 8, 2, []byte{0, 255, 0, 0, 0, 0}, []byte{128, 3, 1})
	file("thXBM", "sample.XBM", "application/octet-stream", []byte(xbmSample))
	file("thSunRaster", "sample.sunras", "application/octet-stream", raster)
	file("thBadSunRaster", "broken.ras", "image/x-sun-raster", raster[:len(raster)-1])
	file("thFarbfeldSuffix", "sample.ff", "", []byte(farbfeldSample))
	file("thFarbfeldBinary", "sample.farbfeld", "application/octet-stream", []byte(farbfeldSample))
	file("thWBMP", "sample.wbmp", "image/vnd.wap.wbmp", []byte{0, 0, 2, 1, 128})
	file("thWBMPSuffix", "sample.WBMP", "application/octet-stream", []byte{0, 0, 2, 1, 128})
	file("thPFM", "sample.PFM", "application/octet-stream", []byte(pfmSample))
	file("thBadPFM", "broken.pfm", "image/x-portable-floatmap", []byte(pfmSample[:len(pfmSample)-1]))
	file("thPAM", "sample.pam", "image/x-portable-arbitrarymap", []byte(pamSample))
	file("thPAMSuffix", "sample.PAM", "application/octet-stream", []byte(pamSample))
	file("thTarga", "sample.tga", "image/x-tga", targaFixture(2, 32, 8, 1, 1, 0, 0, 255, 128))
	file("thTGASuffix", "sample.TGA", "application/octet-stream", targaFixture(3, 8, 0, 2, 1, 64, 128))
	file("thPCX", "sample.pcx", "image/vnd.zbrush.pcx", pcxFixture(2, 1, 1, 1, 0, 2, 0x40, 0))
	file("thPCXSuffix", "sample.PCX", "application/octet-stream", pcxFixture(2, 1, 1, 1, 0, 2, 0x40, 0))
	file("thBitmapIcon", "bitmap.ico", "image/x-icon",
		bitmapIcon(32, nil, []byte{0, 0, 255, 128, 255, 0, 0, 0}, nil))
	file("thSVG", "x.svg", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	file("thText", "x.txt", "text/plain", []byte("hello"))
	file("thBomb", "bomb.png", "image/png", bomb)
	cl := w.client(t)
	body(t, w.signIn(t, cl, "ann", "pw"))
	get := func(c *http.Client, id string) (*http.Response, []byte) {
		res, err := c.Get(w.srv.URL + "/cdn/storage/attachments/" + id + "/thumbnail")
		if err != nil {
			t.Fatal(err)
		}
		return res, []byte(body(t, res))
	}
	for id, want := range map[string]struct {
		typ  string
		w, h int
	}{"thBMPBinary": {"image/webp", 3, 2}, "thWebPBinary": {"image/webp", 1, 1}, "thGIFBinary": {"image/webp", 3, 2}, "thTIFFBinary": {"image/webp", 4, 3}, "thCursor": {"image/webp", 32, 16}, "thXBM": {"image/webp", 2, 1}, "thSunRaster": {"image/webp", 1, 2}, "thAlpha": {"image/webp", 512, 256}, "thPhoto": {"image/webp", 512, 384}, "thSmall": {"image/webp", 100, 100}, "thIcon": {"image/webp", 32, 16}, "thQOI": {"image/webp", 1, 1}, "thPPM": {"image/webp", 2, 1}, "thFarbfeld": {"image/webp", 1, 1}, "thFarbfeldSuffix": {"image/webp", 1, 1}, "thFarbfeldBinary": {"image/webp", 1, 1}, "thWBMP": {"image/webp", 2, 1}, "thWBMPSuffix": {"image/webp", 2, 1}, "thPFM": {"image/webp", 1, 2}, "thPAM": {"image/webp", 2, 1}, "thPAMSuffix": {"image/webp", 2, 1}, "thTarga": {"image/webp", 1, 1}, "thTGASuffix": {"image/webp", 2, 1}, "thPCX": {"image/webp", 2, 1}, "thPCXSuffix": {"image/webp", 2, 1}, "thBitmapIcon": {"image/webp", 2, 1}} {
		res, data := get(cl, id)
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != want.typ {
			t.Errorf("%s: %d %s", id, res.StatusCode, res.Header.Get("Content-Type"))
			continue
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width != want.w || cfg.Height != want.h {
			t.Errorf("%s: %dx%d, want %dx%d (%v)", id, cfg.Width, cfg.Height, want.w, want.h, err)
		}
	}
	_, data := get(cl, "thAlpha")
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, alpha := decoded.At(0, 0).RGBA(); alpha != 0 {
		t.Errorf("WebP thumbnail lost transparency: alpha = %d", alpha)
	}
	for _, id := range []string{"thSVG", "thText"} {
		if res, _ := get(cl, id); res.StatusCode != http.StatusNotFound {
			t.Errorf("negative: no thumbnail for %s: %d", id, res.StatusCode)
		}
	}
	// A picture it cannot read falls back to its original, as WeKan's.
	noRedirect := *cl
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if res, _ := get(&noRedirect, "thBomb"); res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/cdn/storage/attachments/thBomb" {
		t.Errorf("negative: an unreadable picture falls back to its original: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res, _ := get(&noRedirect, "thBadSunRaster"); res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/cdn/storage/attachments/thBadSunRaster" {
		t.Errorf("malformed Sun raster fallback: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	for id, original := range map[string][]byte{"thBadCursor": truncatedCursor, "thWrongCursor": icon, "thBadWebP": []byte(losslessWebPSample[:26]), "thBadPFM": []byte(pfmSample[:len(pfmSample)-1])} {
		location := "/cdn/storage/attachments/" + id
		if res, _ := get(&noRedirect, id); res.StatusCode != http.StatusFound || res.Header.Get("Location") != location {
			t.Errorf("%s: malformed image fallback: %d %s", id, res.StatusCode, res.Header.Get("Location"))
		}
		res, err := cl.Get(w.srv.URL + location)
		if err != nil {
			t.Fatal(err)
		}
		if data := body(t, res); res.StatusCode != http.StatusOK || !bytes.Equal([]byte(data), original) {
			t.Errorf("%s: original image response changed (status %d)", id, res.StatusCode)
		}
	}
	originalPFM, err := cl.Get(w.srv.URL + "/cdn/storage/attachments/thPFM")
	if err != nil {
		t.Fatal(err)
	}
	if original := body(t, originalPFM); originalPFM.StatusCode != http.StatusOK || original != pfmSample {
		t.Errorf("PFM original: status %d, bytes %x", originalPFM.StatusCode, original)
	}
	originalResponse, err := cl.Get(w.srv.URL + "/cdn/storage/attachments/thSunRaster")
	if err != nil {
		t.Fatal(err)
	}
	if original := body(t, originalResponse); originalResponse.StatusCode != http.StatusOK || !bytes.Equal([]byte(original), raster) {
		t.Errorf("Sun raster original: status %d, bytes %x", originalResponse.StatusCode, original)
	}
	// The card shows an image's thumbnail, and none for a text file.
	if !(Attachment{Type: "image/png"}).Thumbnail() || (Attachment{Type: "text/plain"}).Thumbnail() || (Attachment{Type: "image/svg+xml"}).Thumbnail() {
		t.Error("a thumbnail in the list for a raster image only")
	}
	// The bomb is refused at its header, before a pixel is decoded.
	if _, _, err := makeThumbnail(bytes.NewReader(bomb), ""); err == nil || err.Error() != "invalid image input" {
		t.Errorf("negative: too many pixels is refused unread: %v", err)
	}
	// The original's checks: signed in, and a reader of its board.
	if res, _ := get(testClient, "thPhoto"); res.StatusCode != http.StatusForbidden {
		t.Errorf("negative: not signed in, a private board: %d", res.StatusCode)
	}
	// Revalidation: the same ETag answers 304; every answer varies by who asks.
	res, _ := get(cl, "thPhoto")
	if v := res.Header.Get("Vary"); v != "Cookie, Authorization, X-Auth-Token" {
		t.Errorf("CacheBleed: Vary %q", v)
	}
	etag := res.Header.Get("ETag")
	for _, validator := range []string{etag, "W/" + etag, `"old,tag", W/` + etag, "*"} {
		req, _ := http.NewRequest("GET", w.srv.URL+"/cdn/storage/attachments/thPhoto/thumbnail", nil)
		req.Header.Set("If-None-Match", validator)
		again, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if data := body(t, again); again.StatusCode != http.StatusNotModified || data != "" ||
			again.Header.Get("Cache-Control") != "private, no-cache" || again.Header.Get("ETag") != etag {
			t.Errorf("validator %q: status %d, headers %v, body length %d", validator, again.StatusCode, again.Header, len(data))
		}
	}
	zed := w.client(t)
	body(t, w.signIn(t, zed, "zed", "pw"))
	if res, _ := get(zed, "thPhoto"); res.StatusCode != http.StatusNotFound {
		t.Errorf("negative: not a reader of the board: %d", res.StatusCode)
	}
	// A public board's attachment is read by anybody.
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"permission": "public"}})
	if res, _ := get(testClient, "thPhoto"); res.StatusCode != http.StatusOK {
		t.Errorf("a public board's thumbnail, signed out: %d", res.StatusCode)
	}
}
