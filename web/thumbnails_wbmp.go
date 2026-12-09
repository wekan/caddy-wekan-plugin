package web

import (
	"errors"
	"image"
)

// WBMP type 0 stores top-down rows of one-bit pixels, with white encoded as 1.
func decodeThumbnailWBMP(data []byte) (image.Image, error) {
	invalid := errors.New("invalid WBMP image")
	if len(data) < 5 || data[0] != 0 || data[1]&0x9f != 0 {
		return nil, invalid
	}
	data = data[2:]
	dimension := func() int {
		value := 0
		for i := 0; i < 5 && len(data) != 0; i++ {
			if value > thumbnailMaxPixels/128 {
				break
			}
			b := data[0]
			data = data[1:]
			value = value*128 + int(b&0x7f)
			if value > thumbnailMaxPixels {
				break
			}
			if b&0x80 == 0 {
				return value
			}
		}
		return 0
	}
	width := dimension()
	height := dimension()
	if width == 0 || height == 0 || int64(width)*int64(height) > thumbnailMaxPixels {
		return nil, invalid
	}
	stride := (width + 7) / 8
	if int64(len(data)) != int64(stride)*int64(height) {
		return nil, invalid
	}
	out := image.NewGray(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		row := data[y*stride : (y+1)*stride]
		for x := 0; x < width; x++ {
			if row[x/8]&(0x80>>(x%8)) != 0 {
				out.Pix[y*out.Stride+x] = 255
			}
		}
	}
	return out, nil
}
