package web

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
)

type iconBitmap struct {
	data                          []byte
	pixels, stride, depth, colors int
}

func readIconBitmap(data []byte, width, height int) (iconBitmap, bool) {
	const header = 40
	le := binary.LittleEndian
	if len(data) < header || le.Uint32(data) != header ||
		le.Uint32(data[4:]) != uint32(width) || le.Uint32(data[8:]) != uint32(2*height) ||
		le.Uint16(data[12:]) != 1 || le.Uint32(data[16:]) != 0 {
		return iconBitmap{}, false
	}
	depth := int(le.Uint16(data[14:]))
	colors := 0
	switch depth {
	case 1, 4, 8:
		count := le.Uint32(data[32:])
		if count == 0 {
			count = 1 << depth
		}
		if count > 1<<depth {
			return iconBitmap{}, false
		}
		colors = int(count)
	case 16, 24, 32:
	default:
		return iconBitmap{}, false
	}
	pixels, stride := header+4*colors, ((width*depth+31)/32)*4
	if pixels+stride*height > len(data) {
		return iconBitmap{}, false
	}
	return iconBitmap{data: data, pixels: pixels, stride: stride, depth: depth, colors: colors}, true
}

func iconColor5(v uint16) uint8 {
	v &= 31
	return uint8(v<<3 | v>>2)
}

func (b iconBitmap) decode(width, height int) (image.Image, error) {
	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	hasAlpha := false
	for y := 0; y < height; y++ {
		offset := b.pixels + (height-1-y)*b.stride
		row := b.data[offset : offset+b.stride]
		for x := 0; x < width; x++ {
			px := color.NRGBA{A: 255}
			switch {
			case b.depth <= 8:
				bit := x * b.depth
				index := int(row[bit/8]>>(8-b.depth-bit%8)) & ((1 << b.depth) - 1)
				if index >= b.colors {
					return nil, errors.New("invalid ICO palette index")
				}
				p := 40 + 4*index
				px.B, px.G, px.R = b.data[p], b.data[p+1], b.data[p+2]
			case b.depth == 16:
				p := binary.LittleEndian.Uint16(row[x*2:])
				px.B, px.G, px.R = iconColor5(p), iconColor5(p>>5), iconColor5(p>>10)
			default:
				p := x * (b.depth / 8)
				px.B, px.G, px.R = row[p], row[p+1], row[p+2]
				if b.depth == 32 {
					px.A = row[p+3]
					hasAlpha = hasAlpha || px.A != 0
				}
			}
			out.SetNRGBA(x, y, px)
		}
	}
	if hasAlpha {
		return out, nil
	}
	mask := b.data[b.pixels+b.stride*height:]
	maskStride := ((width + 31) / 32) * 4
	if len(mask) < maskStride*height {
		return nil, errors.New("truncated ICO transparency mask")
	}
	for y := 0; y < height; y++ {
		row := mask[(height-1-y)*maskStride:]
		for x := 0; x < width; x++ {
			alpha := uint8(255)
			if row[x/8]&(0x80>>(x%8)) != 0 {
				alpha = 0
			}
			out.Pix[out.PixOffset(x, y)+3] = alpha
		}
	}
	return out, nil
}

// decodeThumbnailIcon selects the largest supported frame without decoding
// any of the other images in the icon directory.
func decodeThumbnailIcon(data []byte) (image.Image, error) {
	const headerSize, entrySize = 6, 16
	if len(data) < headerSize {
		return nil, errors.New("truncated ICO directory")
	}
	le := binary.LittleEndian
	directoryEnd := headerSize + int(le.Uint16(data[4:]))*entrySize
	if directoryEnd > len(data) {
		return nil, errors.New("truncated ICO directory")
	}
	var bestPNG []byte
	var bestBMP iconBitmap
	bestWidth, bestHeight := 0, 0
	for entry := headerSize; entry < directoryEnd; entry += entrySize {
		width, height := int(data[entry]), int(data[entry+1])
		if width == 0 {
			width = 256
		}
		if height == 0 {
			height = 256
		}
		if width*height <= bestWidth*bestHeight {
			continue
		}
		size := uint64(le.Uint32(data[entry+8:]))
		offset := uint64(le.Uint32(data[entry+12:]))
		if size < 33 || offset < uint64(directoryEnd) || offset+size > uint64(len(data)) {
			continue
		}
		frame := data[offset : offset+size]
		if bytes.HasPrefix(frame, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")) {
			if binary.BigEndian.Uint32(frame[16:]) != uint32(width) || binary.BigEndian.Uint32(frame[20:]) != uint32(height) {
				continue
			}
			bestPNG = frame
		} else {
			bitmap, ok := readIconBitmap(frame, width, height)
			if !ok {
				continue
			}
			bestBMP, bestPNG = bitmap, nil
		}
		bestWidth, bestHeight = width, height
	}
	if bestPNG != nil {
		return png.Decode(bytes.NewReader(bestPNG))
	}
	if bestWidth != 0 {
		return bestBMP.decode(bestWidth, bestHeight)
	}
	return nil, errors.New("ICO has no supported frame")
}
