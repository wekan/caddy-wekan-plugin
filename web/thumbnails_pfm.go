package web

import (
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"math"
	"strconv"
)

func pfmSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isThumbnailPFM(data []byte) bool {
	return len(data) >= 3 && data[0] == 'P' &&
		(data[1] == 'F' || data[1] == 'f') && pfmSpace(data[2])
}

func decodeThumbnailPFM(data []byte) (image.Image, error) {
	invalid := errors.New("invalid PFM image")
	if !isThumbnailPFM(data) {
		return nil, invalid
	}
	channels := 1
	if data[1] == 'F' {
		channels = 3
	}
	pos := 2
	headerLimit := min(len(data), 1024)
	nextToken := func() string {
		for pos < headerLimit && pfmSpace(data[pos]) {
			pos++
		}
		start := pos
		for pos < headerLimit && !pfmSpace(data[pos]) {
			pos++
		}
		if pos == headerLimit || pos-start > 64 {
			return ""
		}
		token := string(data[start:pos])
		if data[pos] == '\r' && pos+1 < headerLimit && data[pos+1] == '\n' {
			pos++
		}
		pos++
		return token
	}
	width, widthErr := strconv.Atoi(nextToken())
	height, heightErr := strconv.Atoi(nextToken())
	scale, scaleErr := strconv.ParseFloat(nextToken(), 64)
	if widthErr != nil || heightErr != nil || scaleErr != nil ||
		width <= 0 || height <= 0 || width > thumbnailMaxPixels/height ||
		width*height*channels*4 != len(data)-pos ||
		scale == 0 || math.IsNaN(scale) || math.IsInf(scale, 0) {
		return nil, invalid
	}
	var order binary.ByteOrder = binary.BigEndian
	if scale < 0 {
		order = binary.LittleEndian
		scale = -scale
	}

	img := image.NewRGBA64(image.Rect(0, 0, width, height))
	for y := height - 1; y >= 0; y-- {
		for x := 0; x < width; x++ {
			var samples [3]uint16
			for c := 0; c < channels; c++ {
				value := float64(math.Float32frombits(order.Uint32(data[pos:])))
				pos += 4
				if math.IsNaN(value) || math.IsInf(value, 0) {
					return nil, invalid
				}
				scaled := min(1, max(0, value*scale))
				samples[c] = uint16(math.Round(scaled * 65535))
			}
			if channels == 1 {
				samples[1], samples[2] = samples[0], samples[0]
			}
			img.SetRGBA64(x, y, color.RGBA64{R: samples[0], G: samples[1], B: samples[2], A: 65535})
		}
	}
	return img, nil
}
