package web

import (
	"encoding/binary"
	"errors"
	"image"
	"image/color"
)

func decodeThumbnailTarga(data []byte) (image.Image, error) {
	const header = 18
	invalid := errors.New("invalid TGA image")
	if len(data) < header {
		return nil, invalid
	}
	le := binary.LittleEndian
	kind := data[2]
	indexed, grayscale := kind == 1 || kind == 9, kind == 3 || kind == 11
	rle := kind == 9 || kind == 10 || kind == 11
	if !indexed && !grayscale && kind != 2 && kind != 10 ||
		data[1] > 1 || indexed != (data[1] == 1) || data[17]&0xc0 != 0 {
		return nil, invalid
	}
	inputBits := int(data[16])
	colorBits, alphaBits := inputBits, int(data[17]&15)
	if indexed {
		if inputBits != 8 && inputBits != 16 {
			return nil, invalid
		}
		colorBits = int(data[7])
	}
	if grayscale {
		if !(inputBits == 8 && alphaBits == 0 || inputBits == 16 && alphaBits == 8) {
			return nil, invalid
		}
	} else if (colorBits != 15 && colorBits != 16 && colorBits != 24 && colorBits != 32) ||
		(alphaBits != 0 && !(colorBits == 16 && alphaBits == 1 || colorBits == 32 && alphaBits == 8)) {
		return nil, invalid
	}
	width, height := int(le.Uint16(data[12:])), int(le.Uint16(data[14:]))
	if width == 0 || height == 0 || int64(width)*int64(height) > thumbnailMaxPixels {
		return nil, invalid
	}
	start := header + int(data[0])
	if start > len(data) {
		return nil, invalid
	}
	stream := data[start:]
	sampleSize, colorSize := (inputBits+7)/8, (colorBits+7)/8
	paletteBase := int(le.Uint16(data[3:]))
	var palette []byte
	if indexed {
		count := int(le.Uint16(data[5:]))
		paletteSize := count * colorSize
		if count == 0 || paletteBase+count > 1<<inputBits || paletteSize > len(stream) {
			return nil, invalid
		}
		palette, stream = stream[:paletteSize], stream[paletteSize:]
	}
	total := width * height
	if (!rle && total*sampleSize > len(stream)) || (rle && ((total+127)/128)*(1+sampleSize) > len(stream)) {
		return nil, invalid
	}
	readPixel := func() (color.NRGBA, bool) {
		if len(stream) < sampleSize {
			return color.NRGBA{}, false
		}
		sample := stream[:sampleSize]
		stream = stream[sampleSize:]
		if indexed {
			index := int(sample[0])
			if inputBits == 16 {
				index = int(le.Uint16(sample))
			}
			offset := (index - paletteBase) * colorSize
			if offset < 0 || offset+colorSize > len(palette) {
				return color.NRGBA{}, false
			}
			sample = palette[offset : offset+colorSize]
		}
		pixel := color.NRGBA{A: 255}
		switch {
		case grayscale:
			pixel.R, pixel.G, pixel.B = sample[0], sample[0], sample[0]
			if colorSize == 2 {
				pixel.A = sample[1]
			}
		case colorSize == 2:
			packed := le.Uint16(sample)
			pixel.R, pixel.G, pixel.B = expand5BitColor(packed>>10), expand5BitColor(packed>>5), expand5BitColor(packed)
			if alphaBits == 1 && packed&0x8000 == 0 {
				pixel.A = 0
			}
		default:
			pixel.R, pixel.G, pixel.B = sample[2], sample[1], sample[0]
			if colorSize == 4 && (alphaBits == 8 || indexed) {
				pixel.A = sample[3]
			}
		}
		return pixel, true
	}

	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	for position := 0; position < total; {
		count, repeat := total, false
		if rle {
			if len(stream) == 0 {
				return nil, invalid
			}
			count, repeat = int(stream[0]&127)+1, stream[0]&128 != 0
			stream = stream[1:]
		}
		if count > total-position {
			return nil, invalid
		}
		var pixel color.NRGBA
		for i := 0; i < count; i++ {
			if i == 0 || !repeat {
				var ok bool
				pixel, ok = readPixel()
				if !ok {
					return nil, invalid
				}
			}
			x, y := position%width, position/width
			if data[17]&0x10 != 0 {
				x = width - 1 - x
			}
			if data[17]&0x20 == 0 {
				y = height - 1 - y
			}
			out.SetNRGBA(x, y, pixel)
			position++
		}
	}
	return out, nil
}
