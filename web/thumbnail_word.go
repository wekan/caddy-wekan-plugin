package web

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"strings"
	"unicode/utf16"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	"golang.org/x/text/encoding/charmap"
)

func (a Attachment) WordThumbnail() bool {
	switch thumbnailMIME(&a) {
	case "application/msword":
		return true
	case "", "application/octet-stream":
		return a.Ext() == "doc"
	}
	return false
}

func wordThumbnailText(c *compoundThumbnail) (string, error) {
	doc, err := c.stream("WordDocument")
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	if err != nil || len(doc) < 34 || u16(doc) != 0xa5ec || u16(doc[2:]) < 0xc1 {
		return "", errCompound
	}
	flags := u16(doc[10:])
	if flags&0x8100 != 0 {
		return "", errCompound
	}
	tableName := "0Table"
	if flags&0x0200 != 0 {
		tableName = "1Table"
	}
	table, err := c.stream(tableName)
	if err != nil {
		return "", err
	}
	longs := 34 + int(u16(doc[32:]))*2
	if longs+18 > len(doc) || u16(doc[longs:]) < 4 {
		return "", errCompound
	}
	pairs := longs + 2 + int(u16(doc[longs:]))*4
	if pairs+274 > len(doc) || u16(doc[pairs:]) < 34 {
		return "", errCompound
	}
	start, length := uint64(u32(doc[pairs+266:])), uint64(u32(doc[pairs+270:]))
	if start+length > uint64(len(table)) || length == 0 {
		return "", errCompound
	}
	clx := table[start : start+length]
	for len(clx) >= 3 && clx[0] == 1 {
		skip := 3 + int(u16(clx[1:]))
		if skip > len(clx) {
			return "", errCompound
		}
		clx = clx[skip:]
	}
	if len(clx) < 5 || clx[0] != 2 {
		return "", errCompound
	}
	length = uint64(u32(clx[1:]))
	if length < 16 || (length-4)%12 != 0 || length > uint64(len(clx)-5) {
		return "", errCompound
	}
	pieces := clx[5 : 5+length]
	count := int((length - 4) / 12)
	limit := min(uint32(2400), u32(doc[longs+14:]))
	var text strings.Builder
	var previous uint32
	for i := 0; i < count; i++ {
		from, to := u32(pieces[i*4:]), u32(pieces[(i+1)*4:])
		if from != previous || to <= from {
			return "", errCompound
		}
		if from >= limit {
			break
		}
		previous = to
		characters := uint64(min(to, limit) - from)
		fc := u32(pieces[(count+1)*4+i*8+2:])
		offset, width := uint64(fc&0x3fffffff), uint64(2)
		if fc&0x40000000 != 0 {
			if offset%2 != 0 {
				return "", errCompound
			}
			offset, width = offset/2, 1
		}
		end := offset + characters*width
		if end > uint64(len(doc)) {
			return "", errCompound
		}
		data := doc[offset:end]
		if width == 1 {
			decoded, err := charmap.Windows1252.NewDecoder().Bytes(data)
			if err != nil {
				return "", err
			}
			text.Write(decoded)
		} else {
			units := make([]uint16, len(data)/2)
			for j := range units {
				units[j] = u16(data[j*2:])
			}
			text.WriteString(string(utf16.Decode(units)))
		}
	}
	return text.String(), nil
}

func renderWordThumbnail(input io.Reader) ([]byte, string, error) {
	c, err := openThumbnailCompound(input)
	if err != nil {
		return nil, "", err
	}
	text, err := wordThumbnailText(c)
	if err != nil {
		return nil, "", err
	}
	return renderOfficeTextThumbnail(text)
}

func renderOfficeTextThumbnail(text string) ([]byte, string, error) {
	var rows []string
	var row []rune
	field := false
	flush := func() {
		if line := strings.TrimSpace(string(row)); line != "" {
			rows = append(rows, line)
		}
		row = row[:0]
	}
	for _, r := range text {
		switch {
		case r == 0x13:
			field = true
		case r == 0x14 || r == 0x15:
			field = false
		case field:
		case r == '\r' || r == '\n' || r == '\v' || r == '\f':
			flush()
		case r == '\t':
			row = append(row, ' ')
		case r >= 32:
			row = append(row, r)
		}
		if len(row) == 64 {
			flush()
		}
		if len(rows) == 20 {
			break
		}
	}
	if len(rows) < 20 {
		flush()
	}
	if len(rows) == 0 {
		return nil, "", errCompound
	}
	img := image.NewRGBA(image.Rect(0, 0, thumbnailEdge, thumbnailEdge))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	d := font.Drawer{Dst: img, Src: image.NewUniform(color.RGBA{34, 49, 63, 255}), Face: basicfont.Face7x13}
	for i, line := range rows {
		d.Dot = fixed.P(24, 42+i*21)
		d.DrawString(line)
	}
	var output bytes.Buffer
	err := png.Encode(&output, img)
	return output.Bytes(), "image/png", err
}
