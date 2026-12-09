package web

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math/bits"
)

type iconBitmap struct {
	data                          []byte
	pixels, stride, depth, colors int
	palette, paletteStride        int
	masks                         [4]uint32 // red, green, blue, alpha
}

func readIconBitmap(data []byte, width, height int) (iconBitmap, bool) {
	le := binary.LittleEndian
	if len(data) < 12 {
		return iconBitmap{}, false
	}
	var bitmap iconBitmap
	var count, compression uint32
	switch le.Uint32(data) {
	case 12:
		if int(le.Uint16(data[4:])) != width || int(le.Uint16(data[6:])) != 2*height || le.Uint16(data[8:]) != 1 {
			return iconBitmap{}, false
		}
		bitmap.depth = int(le.Uint16(data[10:]))
		if bitmap.depth != 1 && bitmap.depth != 4 && bitmap.depth != 8 && bitmap.depth != 24 {
			return iconBitmap{}, false
		}
		bitmap.palette, bitmap.paletteStride = 12, 3
	case 40, 108, 124:
		header := int(le.Uint32(data))
		if len(data) < header || le.Uint32(data[4:]) != uint32(width) ||
			le.Uint32(data[8:]) != uint32(2*height) || le.Uint16(data[12:]) != 1 {
			return iconBitmap{}, false
		}
		bitmap.depth = int(le.Uint16(data[14:]))
		compression, count = le.Uint32(data[16:]), le.Uint32(data[32:])
		bitmap.palette, bitmap.paletteStride = header, 4
		if compression == 3 {
			if bitmap.depth != 16 && bitmap.depth != 32 || len(data) < 52 {
				return iconBitmap{}, false
			}
			bitmap.masks = [4]uint32{le.Uint32(data[40:]), le.Uint32(data[44:]), le.Uint32(data[48:]), 0}
			if header == 40 {
				bitmap.palette += 12
			} else {
				bitmap.masks[3] = le.Uint32(data[52:])
			}
			var used uint32
			for i, mask := range bitmap.masks {
				if i == 3 && mask == 0 {
					continue
				}
				if mask == 0 || used&mask != 0 || (bitmap.depth == 16 && mask > 0xffff) {
					return iconBitmap{}, false
				}
				field := mask >> bits.TrailingZeros32(mask)
				if field&(field+1) != 0 {
					return iconBitmap{}, false
				}
				used |= mask
			}
		} else if compression != 0 {
			return iconBitmap{}, false
		}
	default:
		return iconBitmap{}, false
	}
	switch bitmap.depth {
	case 1, 4, 8:
		if count == 0 {
			count = 1 << bitmap.depth
		}
		if count > 1<<bitmap.depth {
			return iconBitmap{}, false
		}
		bitmap.colors = int(count)
	case 16, 24, 32:
	default:
		return iconBitmap{}, false
	}
	bitmap.pixels = bitmap.palette + bitmap.paletteStride*bitmap.colors
	bitmap.stride = ((width*bitmap.depth + 31) / 32) * 4
	if bitmap.pixels+bitmap.stride*height > len(data) {
		return iconBitmap{}, false
	}
	bitmap.data = data
	return bitmap, true
}

func iconMaskedColor(pixel, mask uint32) uint8 {
	if mask == 0 {
		return 255
	}
	shift := bits.TrailingZeros32(mask)
	maximum := uint64(mask >> shift)
	return uint8((uint64((pixel&mask)>>shift)*255 + maximum/2) / maximum)
}

func expand5BitColor(v uint16) uint8 {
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
				p := b.palette + b.paletteStride*index
				px.B, px.G, px.R = b.data[p], b.data[p+1], b.data[p+2]
			case b.masks[0] != 0:
				rowPixel := row[x*(b.depth/8):]
				var packed uint32
				if b.depth == 16 {
					packed = uint32(binary.LittleEndian.Uint16(rowPixel))
				} else {
					packed = binary.LittleEndian.Uint32(rowPixel)
				}
				px.R = iconMaskedColor(packed, b.masks[0])
				px.G = iconMaskedColor(packed, b.masks[1])
				px.B = iconMaskedColor(packed, b.masks[2])
				px.A = iconMaskedColor(packed, b.masks[3])
				hasAlpha = hasAlpha || (b.masks[3] != 0 && px.A != 0)
			case b.depth == 16:
				p := binary.LittleEndian.Uint16(row[x*2:])
				px.B, px.G, px.R = expand5BitColor(p), expand5BitColor(p>>5), expand5BitColor(p>>10)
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
		if size < 12 || offset < uint64(directoryEnd) || offset+size > uint64(len(data)) {
			continue
		}
		frame := data[offset : offset+size]
		if len(frame) >= 33 && bytes.HasPrefix(frame, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")) {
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
