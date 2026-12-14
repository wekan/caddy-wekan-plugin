package web

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"strconv"
	"unicode/utf16"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

func (a Attachment) ExcelThumbnail() bool {
	switch thumbnailMIME(&a) {
	case "application/vnd.ms-excel":
		return true
	case "", "application/octet-stream":
		return a.Ext() == "xls"
	}
	return false
}

const excelPreviewRows, excelPreviewCols = 13, 6

type biffPreviewCell struct {
	text   string
	shared int
}

func scanBIFF(data []byte, visit func(uint16, []byte) error) error {
	for records := 0; records < 250000 && len(data) >= 4; records++ {
		kind := binary.LittleEndian.Uint16(data)
		size := int(binary.LittleEndian.Uint16(data[2:]))
		data = data[4:]
		if size > len(data) {
			return errCompound
		}
		if err := visit(kind, data[:size]); err != nil {
			return err
		}
		if kind == 0x000a {
			return nil
		}
		data = data[size:]
	}
	return errCompound
}

type biffStrings struct {
	chunks     [][]byte
	chunk, pos int
}

func (s *biffStrings) advance() bool {
	s.chunk++
	s.pos = 0
	return s.chunk < len(s.chunks) && len(s.chunks[s.chunk]) > 0
}

func (s *biffStrings) number(size int) (uint32, error) {
	var result uint32
	for i := 0; i < size; i++ {
		if s.pos == len(s.chunks[s.chunk]) && !s.advance() {
			return 0, errCompound
		}
		result |= uint32(s.chunks[s.chunk][s.pos]) << (8 * i)
		s.pos++
	}
	return result, nil
}

func (s *biffStrings) skip(size uint64) error {
	for size > 0 {
		if s.pos == len(s.chunks[s.chunk]) && !s.advance() {
			return errCompound
		}
		step := min(size, uint64(len(s.chunks[s.chunk])-s.pos))
		s.pos += int(step)
		size -= step
	}
	return nil
}

func (s *biffStrings) read(wanted bool) (string, error) {
	left, err := s.number(2)
	if err != nil {
		return "", err
	}
	flags, err := s.number(1)
	if err != nil {
		return "", err
	}
	width := 1 + int(flags&1)
	var runs, phonetics uint32
	if flags&8 != 0 {
		if runs, err = s.number(2); err != nil {
			return "", err
		}
	}
	if flags&4 != 0 {
		if phonetics, err = s.number(4); err != nil {
			return "", err
		}
	}
	var text []uint16
	for left > 0 {
		if s.pos == len(s.chunks[s.chunk]) {
			if !s.advance() {
				return "", errCompound
			}
			width = 1 + int(s.chunks[s.chunk][0]&1)
			s.pos++
		}
		data := s.chunks[s.chunk][s.pos:]
		n := min(int(left), len(data)/width)
		if n == 0 {
			return "", errCompound
		}
		if wanted {
			for i := 0; i < min(n, 100-len(text)); i++ {
				unit := uint16(data[i*width])
				if width == 2 {
					unit = binary.LittleEndian.Uint16(data[i*width:])
				}
				text = append(text, unit)
			}
		}
		s.pos += n * width
		left -= uint32(n)
	}
	return string(utf16.Decode(text)), s.skip(uint64(runs)*4 + uint64(phonetics))
}

func excelPreviewGrid(c *compoundThumbnail) ([excelPreviewRows][excelPreviewCols]biffPreviewCell, error) {
	var grid [excelPreviewRows][excelPreviewCols]biffPreviewCell
	book, err := c.stream("Workbook")
	if err != nil {
		book, err = c.stream("Book")
	}
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	isBOF := func(data []byte, subtype uint16) bool {
		return len(data) >= 8 && u16(data) == 0x0809 && u16(data[2:]) >= 4 && u16(data[4:]) == 0x600 && u16(data[6:]) == subtype
	}
	if err != nil || !isBOF(book, 5) {
		return grid, errCompound
	}
	var firstSheet uint32
	var chunks [][]byte
	inStrings := false
	err = scanBIFF(book, func(kind uint16, body []byte) error {
		switch kind {
		case 0x002f:
			return errCompound
		case 0x0085:
			if len(body) < 6 {
				return errCompound
			}
			if firstSheet == 0 && body[5] == 0 {
				firstSheet = u32(body)
			}
		}
		if kind == 0x00fc && len(chunks) != 0 {
			return errCompound
		}
		inStrings = kind == 0x00fc || (inStrings && kind == 0x003c)
		if inStrings {
			chunks = append(chunks, body)
		}
		return nil
	})
	if err != nil || firstSheet == 0 || uint64(firstSheet) > uint64(len(book)) || !isBOF(book[firstSheet:], 0x10) {
		return grid, errCompound
	}
	rk := func(bits uint32) string {
		n := math.Float64frombits(uint64(bits&^3) << 32)
		if bits&2 != 0 {
			n = float64(int32(bits) >> 2)
		}
		if bits&1 != 0 {
			n /= 100
		}
		return strconv.FormatFloat(n, 'g', -1, 64)
	}
	wanted := map[int]bool{}
	last := 0
	err = scanBIFF(book[firstSheet:], func(kind uint16, body []byte) error {
		switch kind {
		case 0x002f:
			return errCompound
		case 0x00fd, 0x0203, 0x027e, 0x00bd, 0x0205, 0x0006, 0x0204:
		default:
			return nil
		}
		if len(body) < 6 {
			return errCompound
		}
		row, col := int(u16(body)), int(u16(body[2:]))
		if row >= excelPreviewRows || col >= excelPreviewCols {
			return nil
		}
		cell := &grid[row][col]
		switch kind {
		case 0x00fd:
			if len(body) < 10 || u32(body[6:]) >= 100000 {
				return errCompound
			}
			cell.shared = int(u32(body[6:])) + 1
			wanted[cell.shared] = true
			last = max(last, cell.shared)
		case 0x0203, 0x0006:
			if len(body) < 14 {
				return errCompound
			}
			if kind == 0x0203 || u16(body[12:]) != 0xffff {
				cell.text = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(body[6:])), 'g', -1, 64)
			}
		case 0x027e:
			if len(body) < 10 {
				return errCompound
			}
			cell.text = rk(u32(body[6:]))
		case 0x00bd:
			if len(body) < 12 || (len(body)-6)%6 != 0 {
				return errCompound
			}
			for offset := 4; offset < len(body)-2 && col < excelPreviewCols; offset, col = offset+6, col+1 {
				grid[row][col].text = rk(u32(body[offset+2:]))
			}
		case 0x0205:
			if len(body) < 8 {
				return errCompound
			}
			if body[7] == 0 {
				cell.text = "FALSE"
				if body[6] != 0 {
					cell.text = "TRUE"
				}
			}
		case 0x0204:
			reader := biffStrings{chunks: [][]byte{body}, pos: 6}
			var err error
			cell.text, err = reader.read(true)
			return err
		}
		return nil
	})
	if err != nil {
		return grid, err
	}
	if last > 0 {
		if len(chunks) == 0 || len(chunks[0]) < 8 || uint32(last) > u32(chunks[0][4:]) {
			return grid, errCompound
		}
		reader := biffStrings{chunks: chunks, pos: 8}
		resolved := map[int]string{}
		for i := 1; i <= last; i++ {
			text, err := reader.read(wanted[i])
			if err != nil {
				return grid, err
			}
			if wanted[i] {
				resolved[i] = text
			}
		}
		for row := range grid {
			for col := range grid[row] {
				cell := &grid[row][col]
				if cell.shared != 0 {
					cell.text = resolved[cell.shared]
				}
			}
		}
	}
	return grid, nil
}

func renderExcelThumbnail(input io.Reader) ([]byte, string, error) {
	c, err := openThumbnailCompound(input)
	if err != nil {
		return nil, "", err
	}
	grid, err := excelPreviewGrid(c)
	if err != nil {
		return nil, "", err
	}
	const width, height, left, top, cellWidth, cellHeight = 512, 320, 16, 20, 80, 21
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	line := image.NewUniform(color.RGBA{220, 226, 232, 255})
	d := font.Drawer{Dst: img, Src: image.NewUniform(color.RGBA{34, 49, 63, 255}), Face: basicfont.Face7x13}
	found := false
	for row := range grid {
		for col, cell := range grid[row] {
			x, y := left+col*cellWidth, top+row*cellHeight
			draw.Draw(img, image.Rect(x, y, x+cellWidth, y+1), line, image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(x, y, x+1, y+cellHeight), line, image.Point{}, draw.Src)
			if cell.text != "" {
				found = true
				runes := []rune(cell.text)
				d.Dot = fixed.P(x+4, y+15)
				d.DrawString(string(runes[:min(10, len(runes))]))
			}
		}
	}
	if !found {
		return nil, "", errCompound
	}
	draw.Draw(img, image.Rect(left, top+excelPreviewRows*cellHeight, left+excelPreviewCols*cellWidth+1, top+excelPreviewRows*cellHeight+1), line, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(left+excelPreviewCols*cellWidth, top, left+excelPreviewCols*cellWidth+1, top+excelPreviewRows*cellHeight), line, image.Point{}, draw.Src)
	var output bytes.Buffer
	err = png.Encode(&output, img)
	return output.Bytes(), "image/png", err
}
