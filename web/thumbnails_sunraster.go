package web

import (
	"encoding/binary"
	"errors"
	"image"
	"io"
)

// Sun raster stores padded scanlines and, for indexed images, planar RGB.
func decodeThumbnailSunRaster(data []byte) (image.Image, error) {
	invalid := errors.New("invalid Sun raster image")
	if len(data) < 32 || binary.BigEndian.Uint32(data) != 0x59a66a95 {
		return nil, invalid
	}
	field := func(i int) int64 { return int64(binary.BigEndian.Uint32(data[i*4:])) }
	w, h, depth, declared, format, mapKind, mapSize := field(1), field(2), field(3), field(4), field(5), field(6), field(7)
	if w == 0 || h == 0 || w > thumbnailMaxPixels/h || format > 3 {
		return nil, invalid
	}
	switch depth {
	case 1, 4, 8, 24, 32:
	default:
		return nil, invalid
	}
	switch mapKind {
	case 0:
		if mapSize != 0 || depth == 4 {
			return nil, invalid
		}
	case 1:
		if depth > 8 || mapSize == 0 || mapSize%3 != 0 || mapSize/3 > 1<<depth {
			return nil, invalid
		}
	default:
		return nil, invalid
	}
	if mapSize >= int64(len(data)-32) {
		return nil, invalid
	}
	palette := data[32 : 32+mapSize]
	data = data[32+mapSize:]
	stride := (w*depth + 15) / 16 * 2
	total := stride * h
	size := int64(len(data))
	if format == 2 {
		if size != declared || total > size/3*256+size%3 {
			return nil, invalid
		}
	} else if size != total || (declared != 0 && declared != size) {
		return nil, invalid
	}

	out := image.NewNRGBA(image.Rect(0, 0, int(w), int(h)))
	row := make([]byte, int(stride))
	colors := len(palette) / 3
	rle := sunRasterRuns{data: data}
	for y := 0; y < int(h); y++ {
		if format == 2 {
			if err := rle.row(row); err != nil {
				return nil, invalid
			}
		} else {
			row = data[int64(y)*stride : int64(y+1)*stride]
		}
		for x := 0; x < int(w); x++ {
			pixel := out.Pix[y*out.Stride+x*4:][:4]
			pixel[3] = 255
			if depth >= 24 {
				offset := x * int(depth/8)
				if depth == 32 {
					offset++
				}
				pixel[0], pixel[1], pixel[2] = row[offset], row[offset+1], row[offset+2]
				if format != 3 {
					pixel[0], pixel[2] = pixel[2], pixel[0]
				}
				continue
			}
			var index int
			switch depth {
			case 1:
				index = int(row[x/8]>>(7-x%8)) & 1
			case 4:
				index = int(row[x/2]>>(4*(1-x%2))) & 15
			case 8:
				index = int(row[x])
			}
			if colors > 0 {
				if index >= colors {
					return nil, invalid
				}
				pixel[0], pixel[1], pixel[2] = palette[index], palette[colors+index], palette[2*colors+index]
			} else {
				if depth == 1 {
					index = (1 - index) * 255
				}
				pixel[0], pixel[1], pixel[2] = byte(index), byte(index), byte(index)
			}
		}
	}
	if format == 2 && (rle.remaining != 0 || len(rle.data) != 0) {
		return nil, invalid
	}
	return out, nil
}

type sunRasterRuns struct {
	data      []byte
	remaining int
	value     byte
}

func (r *sunRasterRuns) row(row []byte) error {
	for i := range row {
		if r.remaining == 0 {
			if len(r.data) == 0 {
				return io.ErrUnexpectedEOF
			}
			r.value, r.data = r.data[0], r.data[1:]
			r.remaining = 1
			if r.value == 0x80 {
				if len(r.data) == 0 {
					return io.ErrUnexpectedEOF
				}
				r.remaining, r.data = int(r.data[0])+1, r.data[1:]
				if r.remaining > 1 {
					if len(r.data) == 0 {
						return io.ErrUnexpectedEOF
					}
					r.value, r.data = r.data[0], r.data[1:]
				}
			}
		}
		row[i] = r.value
		r.remaining--
	}
	return nil
}
