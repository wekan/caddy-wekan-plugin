package web

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
)

func decodeThumbnailPCX(data []byte) (image.Image, error) {
	const header, paletteBytes = 128, 256 * 3
	invalid := errors.New("invalid PCX image")
	if len(data) < header || data[0] != 10 || data[2] > 1 {
		return nil, invalid
	}
	le := binary.LittleEndian
	width := int(le.Uint16(data[8:])) - int(le.Uint16(data[4:])) + 1
	height := int(le.Uint16(data[10:])) - int(le.Uint16(data[6:])) + 1
	if width <= 0 || height <= 0 || int64(width)*int64(height) > thumbnailMaxPixels {
		return nil, invalid
	}
	depth, planes, stride := int(data[3]), int(data[65]), int(le.Uint16(data[66:]))
	switch depth {
	case 1, 2, 4:
		if planes == 0 || depth*planes > 4 {
			return nil, invalid
		}
	case 8:
		if planes != 1 && planes != 3 {
			return nil, invalid
		}
	default:
		return nil, invalid
	}
	rowBytes := stride * planes
	if stride < (width*depth+7)/8 || stride%2 != 0 || int64(rowBytes)*int64(height) > thumbnailMaxPixels*4 {
		return nil, invalid
	}
	stream, palette := data[header:], data[16:64]
	if depth == 8 && planes == 1 {
		end := len(stream) - paletteBytes - 1
		if end <= 0 || stream[end] != 12 {
			return nil, invalid
		}
		palette, stream = stream[end+1:], stream[:end]
	} else if depth*planes == 1 && bytes.Equal(palette[:6], []byte{0, 0, 0, 0, 0, 0}) {
		palette = []byte{0, 0, 0, 255, 255, 255}
	}

	rle := data[2] == 1
	decodedBytes := int64(rowBytes) * int64(height)
	if (!rle && decodedBytes != int64(len(stream))) || (rle && decodedBytes > int64(len(stream))*63) {
		return nil, invalid
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	row := make([]byte, rowBytes)
	sampleMask := byte((1 << depth) - 1)
	for y := 0; y < height; y++ {
		if !rle {
			copy(row, stream[:rowBytes])
			stream = stream[rowBytes:]
		} else {
			for pos := 0; pos < rowBytes; {
				if len(stream) == 0 {
					return nil, invalid
				}
				value, count := stream[0], 1
				stream = stream[1:]
				if value >= 0xc0 {
					count = int(value & 63)
					if count == 0 || len(stream) == 0 || count > rowBytes-pos {
						return nil, invalid
					}
					value, stream = stream[0], stream[1:]
				}
				for i := 0; i < count; i++ {
					row[pos+i] = value
				}
				pos += count
			}
		}

		for x := 0; x < width; x++ {
			px := out.Pix[out.PixOffset(x, y):]
			px[3] = 255
			if depth == 8 && planes == 3 {
				px[0], px[1], px[2] = row[x], row[stride+x], row[2*stride+x]
				continue
			}
			bit, index := x*depth, 0
			for plane := 0; plane < planes; plane++ {
				value := row[plane*stride+bit/8] >> (8 - depth - bit%8)
				index |= int(value&sampleMask) << (plane * depth)
			}
			copy(px[:3], palette[3*index:3*index+3])
		}
	}
	if len(stream) != 0 {
		return nil, invalid
	}
	return out, nil
}
