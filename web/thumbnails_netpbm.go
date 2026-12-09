package web

import (
	"encoding/binary"
	"errors"
	"image"
	"image/color"
)

type netpbmInput struct {
	rest []byte
}

func netpbmSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\v', '\f':
		return true
	}
	return false
}

func isThumbnailNetpbm(data []byte) bool {
	return len(data) >= 3 && data[0] == 'P' && data[1] >= '1' && data[1] <= '6' &&
		(netpbmSpace(data[2]) || data[2] == '#')
}

func (in *netpbmInput) skipComment() {
	for len(in.rest) > 0 && in.rest[0] != '\r' && in.rest[0] != '\n' {
		in.rest = in.rest[1:]
	}
}

func (in *netpbmInput) skipLayout() {
	for len(in.rest) > 0 {
		switch {
		case netpbmSpace(in.rest[0]):
			in.rest = in.rest[1:]
		case in.rest[0] == '#':
			in.skipComment()
		default:
			return
		}
	}
}

// number returns -1 for a missing, invalid, or out-of-range decimal token.
func (in *netpbmInput) number(maximum int) int {
	in.skipLayout()
	value, length := 0, 0
	for length < len(in.rest) && in.rest[length] >= '0' && in.rest[length] <= '9' {
		value = value*10 + int(in.rest[length]-'0')
		if value > maximum {
			return -1
		}
		length++
	}
	if length == 0 || (length < len(in.rest) && !netpbmSpace(in.rest[length]) && in.rest[length] != '#') {
		return -1
	}
	in.rest = in.rest[length:]
	return value
}

func decodeThumbnailNetpbm(data []byte) (image.Image, error) {
	invalid := errors.New("invalid Netpbm image")
	if !isThumbnailNetpbm(data) {
		return nil, invalid
	}
	format := data[1]
	in := netpbmInput{rest: data[2:]}
	width, height := in.number(thumbnailMaxPixels), in.number(thumbnailMaxPixels)
	if width <= 0 || height <= 0 || int64(width)*int64(height) > thumbnailMaxPixels {
		return nil, invalid
	}
	bitmap, plain := format == '1' || format == '4', format <= '3'
	maximum, channels := 1, 1
	if !bitmap {
		maximum = in.number(65535)
		if maximum <= 0 {
			return nil, invalid
		}
	}
	if format == '3' || format == '6' {
		channels = 3
	}
	bytesPerSample := 1
	if !plain {
		if len(in.rest) > 0 && in.rest[0] == '#' {
			in.skipComment()
		}
		if len(in.rest) == 0 || !netpbmSpace(in.rest[0]) {
			return nil, invalid
		}
		// Once the raster starts, whitespace and '#' are pixel bytes.
		in.rest = in.rest[1:]
		if maximum > 255 {
			bytesPerSample = 2
		}
	}
	if format == '4' {
		stride := (width + 7) / 8
		if len(in.rest) < stride*height {
			return nil, invalid
		}
		out := image.NewGray(image.Rect(0, 0, width, height))
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				if in.rest[y*stride+x/8]&(0x80>>(x%8)) == 0 {
					out.SetGray(x, y, color.Gray{Y: 255})
				}
			}
		}
		return out, nil
	}
	if len(in.rest) < width*height*channels*bytesPerSample {
		return nil, invalid
	}
	sample := func() int {
		if format == '1' {
			in.skipLayout()
			if len(in.rest) == 0 || (in.rest[0] != '0' && in.rest[0] != '1') {
				return -1
			}
			value := int('1' - in.rest[0])
			in.rest = in.rest[1:]
			return value
		}
		if plain {
			return in.number(maximum)
		}
		value := int(in.rest[0])
		if bytesPerSample == 2 {
			value = int(binary.BigEndian.Uint16(in.rest))
		}
		in.rest = in.rest[bytesPerSample:]
		return value
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	for offset := 0; offset < len(out.Pix); offset += 4 {
		r := sample()
		g, b := r, r
		if channels == 3 {
			g, b = sample(), sample()
		}
		if r < 0 || g < 0 || b < 0 || r > maximum || g > maximum || b > maximum {
			return nil, invalid
		}
		out.Pix[offset] = uint8((r*255 + maximum/2) / maximum)
		out.Pix[offset+1] = uint8((g*255 + maximum/2) / maximum)
		out.Pix[offset+2] = uint8((b*255 + maximum/2) / maximum)
		out.Pix[offset+3] = 255
	}
	return out, nil
}
