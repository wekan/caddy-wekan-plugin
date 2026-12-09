package web

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
)

// decodeThumbnailQOI reads QOI 1.0 RGBA pixels in raster order.
func decodeThumbnailQOI(data []byte) (image.Image, error) {
	const header, marker = 14, "\x00\x00\x00\x00\x00\x00\x00\x01"
	invalid := errors.New("invalid QOI image")
	if len(data) < header+1+len(marker) || !bytes.HasPrefix(data, []byte("qoif")) ||
		(data[12] != 3 && data[12] != 4) || data[13] > 1 || !bytes.HasSuffix(data, []byte(marker)) {
		return nil, invalid
	}
	width := binary.BigEndian.Uint32(data[4:])
	height := binary.BigEndian.Uint32(data[8:])
	stream := data[header : len(data)-len(marker)]
	pixels := uint64(width) * uint64(height)
	if pixels == 0 || pixels > thumbnailMaxPixels || pixels > uint64(len(stream))*62 {
		return nil, invalid
	}
	result := image.NewNRGBA(image.Rect(0, 0, int(width), int(height)))
	var index [64][4]byte
	pixel := [4]byte{0, 0, 0, 255}
	for offset := 0; offset < len(result.Pix); {
		if len(stream) == 0 {
			return nil, invalid
		}
		tag := stream[0]
		stream = stream[1:]
		run := 1
		switch {
		case tag == 0xfe || tag == 0xff:
			channels := 3
			if tag == 0xff {
				channels = 4
			}
			if len(stream) < channels {
				return nil, invalid
			}
			copy(pixel[:], stream[:channels])
			stream = stream[channels:]
		case tag < 0x40:
			pixel = index[tag]
		case tag < 0x80:
			pixel[0] += ((tag >> 4) & 3) - 2
			pixel[1] += ((tag >> 2) & 3) - 2
			pixel[2] += (tag & 3) - 2
		case tag < 0xc0:
			if len(stream) == 0 {
				return nil, invalid
			}
			green, delta := (tag&63)-32, stream[0]
			stream = stream[1:]
			pixel[0] += green + (delta >> 4) - 8
			pixel[1] += green
			pixel[2] += green + (delta & 15) - 8
		default:
			run = int(tag&63) + 1
		}
		if run > (len(result.Pix)-offset)/4 {
			return nil, invalid
		}
		// Reducing modulo 256 along the way preserves the low six bits.
		hash := pixel[0]*3 + pixel[1]*5 + pixel[2]*7 + pixel[3]*11
		index[hash&63] = pixel
		for range run {
			copy(result.Pix[offset:offset+4], pixel[:])
			offset += 4
		}
	}
	if len(stream) != 0 {
		return nil, invalid
	}
	return result, nil
}
