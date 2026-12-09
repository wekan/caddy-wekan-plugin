package web

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"strings"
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
	return len(data) >= 3 && data[0] == 'P' && data[1] >= '1' && data[1] <= '7' &&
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
	if format == '7' {
		return decodeThumbnailPAM(data, invalid)
	}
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

// decodeThumbnailPAM uses the first visual image in the PAM stream.
func decodeThumbnailPAM(data []byte, invalid error) (image.Image, error) {
	const maxHeaderBytes = 8192
	header := data[:min(len(data), maxHeaderBytes)]
	magic, header, ok := bytes.Cut(header, []byte{'\n'})
	if !ok || strings.TrimRight(string(magic), " \t\r") != "P7" {
		return nil, invalid
	}
	var width, height, depth, maximum int
	var tuple string
	for {
		line, rest, ok := bytes.Cut(header, []byte{'\n'})
		if !ok {
			return nil, invalid
		}
		header = rest
		text := strings.TrimSpace(string(line))
		if text == "" || text[0] == '#' {
			continue
		}
		if text == "ENDHDR" {
			break
		}
		key, value := text, ""
		if split := strings.IndexAny(text, " \t\r\v\f"); split >= 0 {
			key, value = text[:split], strings.TrimSpace(text[split:])
		}
		var number *int
		switch key {
		case "WIDTH":
			number = &width
		case "HEIGHT":
			number = &height
		case "DEPTH":
			number = &depth
		case "MAXVAL":
			number = &maximum
		case "TUPLTYPE":
			if value == "" {
				return nil, invalid
			}
			if tuple != "" {
				tuple += " "
			}
			tuple += value
			continue
		default:
			return nil, invalid
		}
		if *number != 0 || value == "" || value[0] < '0' || value[0] > '9' {
			return nil, invalid
		}
		in := netpbmInput{rest: []byte(value)}
		n := in.number(thumbnailMaxPixels)
		if n <= 0 || len(in.rest) != 0 {
			return nil, invalid
		}
		*number = n
	}
	if width <= 0 || height <= 0 || int64(width)*int64(height) > thumbnailMaxPixels ||
		depth <= 0 || maximum <= 0 || maximum > 65535 {
		return nil, invalid
	}
	if tuple == "" && depth <= 4 {
		tuple = [...]string{"GRAYSCALE", "GRAYSCALE_ALPHA", "RGB", "RGB_ALPHA"}[depth-1]
	}
	colorPlanes := 1
	switch tuple {
	case "BLACKANDWHITE", "BLACKANDWHITE_ALPHA":
		if maximum != 1 {
			return nil, invalid
		}
	case "GRAYSCALE", "GRAYSCALE_ALPHA":
	case "RGB", "RGB_ALPHA":
		colorPlanes = 3
	default:
		return nil, invalid
	}
	requiredPlanes := colorPlanes
	hasAlpha := strings.HasSuffix(tuple, "_ALPHA")
	if hasAlpha {
		requiredPlanes++
	}
	bytesPerSample := 1
	if maximum > 255 {
		bytesPerSample = 2
	}
	raster := data[min(len(data), maxHeaderBytes)-len(header):]
	if depth < requiredPlanes || depth > len(raster)/bytesPerSample/width/height {
		return nil, invalid
	}

	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	for offset := 0; offset < len(out.Pix); offset += 4 {
		var samples [4]byte
		for plane := 0; plane < depth; plane++ {
			sample := int(raster[0])
			if bytesPerSample == 2 {
				sample = int(binary.BigEndian.Uint16(raster))
			}
			raster = raster[bytesPerSample:]
			if sample > maximum {
				return nil, invalid
			}
			if plane < requiredPlanes {
				samples[plane] = byte((sample*255 + maximum/2) / maximum)
			}
		}
		pixel := out.Pix[offset : offset+4]
		pixel[0], pixel[1], pixel[2], pixel[3] = samples[0], samples[0], samples[0], 255
		if colorPlanes == 3 {
			pixel[1], pixel[2] = samples[1], samples[2]
		}
		if hasAlpha {
			pixel[3] = samples[colorPlanes]
		}
	}
	return out, nil
}
