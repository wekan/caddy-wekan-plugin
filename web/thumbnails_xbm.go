package web

import (
	"bytes"
	"errors"
	"image"
	"regexp"
	"strconv"
	"strings"
)

var (
	xbmComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	xbmDefine  = regexp.MustCompile(`^\s*#\s*define\s+([A-Za-z0-9_]+)\s+([0-9]+)\s*`)
	xbmArray   = regexp.MustCompile(`^\s*static\s+(?:unsigned\s+)?(char|short)\s+[A-Za-z0-9_]+_bits\s*\[\s*\]\s*=\s*\{`)
	xbmValue   = regexp.MustCompile(`^\s*0[xX]([0-9a-fA-F]+)\s*`)
)

func decodeThumbnailXBM(data []byte) (image.Image, error) {
	invalid := errors.New("invalid XBM image")
	data = xbmComment.ReplaceAll(data, []byte(" "))
	var width, height int
	for {
		match := xbmDefine.FindSubmatchIndex(data)
		if match == nil {
			break
		}
		name := string(data[match[2]:match[3]])
		value, err := strconv.Atoi(string(data[match[4]:match[5]]))
		if err != nil {
			return nil, invalid
		}
		switch {
		case strings.HasSuffix(name, "_width"):
			width = value
		case strings.HasSuffix(name, "_height"):
			height = value
		}
		data = data[match[1]:]
	}
	header := xbmArray.FindSubmatchIndex(data)
	if header == nil || width <= 0 || height <= 0 || width > thumbnailMaxPixels/height {
		return nil, invalid
	}
	bits := 8
	if string(data[header[2]:header[3]]) == "short" {
		bits = 16
	}
	data = data[header[1]:]
	units := (width + bits - 1) / bits
	if units*height > len(data)/3 {
		return nil, invalid
	}
	out := image.NewGray(image.Rect(0, 0, width, height))
	for y := range height {
		for unit := range units {
			match := xbmValue.FindSubmatchIndex(data)
			if match == nil || match[3]-match[2] > bits/4 {
				return nil, invalid
			}
			value, _ := strconv.ParseUint(string(data[match[2]:match[3]]), 16, bits)
			for bit := 0; bit < bits && unit*bits+bit < width; bit++ {
				out.Pix[y*out.Stride+unit*bits+bit] = 255 * byte(1-(value>>bit)&1)
			}
			data = data[match[1]:]
			if len(data) > 0 && data[0] == ',' {
				data = data[1:]
			} else if unit+1 != units || y+1 != height {
				return nil, invalid
			}
		}
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '}' || !bytes.Equal(bytes.TrimSpace(data[1:]), []byte(";")) {
		return nil, invalid
	}
	return out, nil
}
