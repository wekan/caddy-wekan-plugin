package web

import (
	"encoding/binary"
	"errors"
	"image"
)

// SGI stores each channel separately, starting with the bottom scanline.
// Compressed rows have independent byte offsets and lengths, sometimes shared.
func decodeThumbnailSGI(data []byte) (image.Image, error) {
	invalid := errors.New("invalid SGI image")
	be := binary.BigEndian
	if len(data) < 512 || be.Uint16(data) != 474 || data[2] > 1 || be.Uint32(data[104:]) != 0 {
		return nil, invalid
	}
	bpc, dim := int(data[3]), be.Uint16(data[4:])
	w, h, planes := int(be.Uint16(data[6:])), int(be.Uint16(data[8:])), int(be.Uint16(data[10:]))
	if bpc < 1 || bpc > 2 || dim < 1 || dim > 3 || w == 0 || h == 0 || int64(w)*int64(h) > thumbnailMaxPixels || planes < 1 || planes > 4 {
		return nil, invalid
	}
	rows := h * planes
	packed := data[2] == 1
	if packed && len(data) < 512+8*rows || !packed && len(data) != 512+rows*w*bpc {
		return nil, invalid
	}
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 3; i < len(out.Pix); i += 4 {
		out.Pix[i] = 255
	}
	row := make([]byte, w)
	for i := 0; i < rows; i++ {
		if packed {
			start := int(be.Uint32(data[512+i*4:]))
			size := int(be.Uint32(data[512+(rows+i)*4:]))
			if start < 512+8*rows || start > len(data) || size < 1 || size > len(data)-start || !sgiScanline(row, data[start:start+size], bpc) {
				return nil, invalid
			}
		} else {
			start := 512 + i*w*bpc
			for x := range row {
				row[x] = data[start+x*bpc]
			}
		}
		channel := i / h
		if planes == 2 && channel == 1 {
			channel = 3
		}
		pos := (h - 1 - i%h) * out.Stride
		for _, sample := range row {
			out.Pix[pos+channel] = sample
			if planes <= 2 && channel == 0 {
				out.Pix[pos+1], out.Pix[pos+2] = sample, sample
			}
			pos += 4
		}
	}
	return out, nil
}

func sgiScanline(row, data []byte, bpc int) bool {
	x := 0
	for len(data) >= bpc {
		control := data[bpc-1]
		data = data[bpc:]
		count := int(control & 127)
		if count == 0 {
			return x == len(row) && len(data) == 0
		}
		if count > len(row)-x || len(data) < bpc {
			return false
		}
		if control&128 != 0 {
			if len(data) < count*bpc {
				return false
			}
			for j := 0; j < count; j++ {
				row[x+j] = data[j*bpc]
			}
			data = data[count*bpc:]
		} else {
			for j := 0; j < count; j++ {
				row[x+j] = data[0]
			}
			data = data[bpc:]
		}
		x += count
	}
	return false
}
