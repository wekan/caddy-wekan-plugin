package web

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
)

// Farbfeld stores straight, big-endian RGBA samples in the same order as NRGBA64.
func decodeThumbnailFarbfeld(data []byte) (image.Image, error) {
	invalid := errors.New("invalid farbfeld image")
	if len(data) < 16 || !bytes.Equal(data[:8], []byte("farbfeld")) {
		return nil, invalid
	}
	width := uint64(binary.BigEndian.Uint32(data[8:12]))
	height := uint64(binary.BigEndian.Uint32(data[12:16]))
	pixels := width * height
	if pixels == 0 || pixels > thumbnailMaxPixels || pixels*8 != uint64(len(data)-16) {
		return nil, invalid
	}
	return &image.NRGBA64{
		Pix: data[16:], Stride: int(width) * 8, Rect: image.Rect(0, 0, int(width), int(height)),
	}, nil
}
