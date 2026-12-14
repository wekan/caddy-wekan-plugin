package web

import (
	"encoding/binary"
	"io"
	"strings"
	"unicode/utf16"
)

func (a Attachment) PowerPointThumbnail() bool {
	switch thumbnailMIME(&a) {
	case "application/vnd.ms-powerpoint":
		return true
	case "", "application/octet-stream":
		return a.Ext() == "ppt"
	}
	return false
}

type pptPreviewRecord struct {
	kind, instance uint16
	container      bool
	body           []byte
}

func readPPTPreviewRecord(data []byte, offset uint32) (pptPreviewRecord, error) {
	if uint64(offset)+8 > uint64(len(data)) {
		return pptPreviewRecord{}, errCompound
	}
	data = data[offset:]
	length := binary.LittleEndian.Uint32(data[4:])
	if uint64(length) > uint64(len(data)-8) {
		return pptPreviewRecord{}, errCompound
	}
	header := binary.LittleEndian.Uint16(data)
	return pptPreviewRecord{
		kind:      binary.LittleEndian.Uint16(data[2:]),
		instance:  header >> 4,
		container: header&15 == 15,
		body:      data[8 : 8+int(length)],
	}, nil
}

func powerPointThumbnailText(c *compoundThumbnail) (string, error) {
	const textLimit = 2400
	u32 := binary.LittleEndian.Uint32
	current, err := c.stream("Current User")
	if err != nil {
		return "", err
	}
	data, err := c.stream("PowerPoint Document")
	if err != nil {
		return "", err
	}
	user, err := readPPTPreviewRecord(current, 0)
	if err != nil || user.kind != 4086 || len(user.body) < 12 || u32(user.body[4:]) != 0xe391c05f {
		return "", errCompound
	}
	lookup := map[uint32]uint32{}
	editOffset := u32(user.body[8:])
	var documentID uint32
	for edits := 0; editOffset != 0; edits++ {
		edit, err := readPPTPreviewRecord(data, editOffset)
		if err != nil || edits >= 256 || edit.kind != 4085 || len(edit.body) < 28 {
			return "", errCompound
		}
		if edits == 0 {
			documentID = u32(edit.body[16:])
		}
		directory, err := readPPTPreviewRecord(data, u32(edit.body[12:]))
		if err != nil || directory.kind != 6002 {
			return "", errCompound
		}
		for rest := directory.body; len(rest) > 0; {
			if len(rest) < 4 {
				return "", errCompound
			}
			header := u32(rest)
			count, first := header>>20, header&0xfffff
			rest = rest[4:]
			if count == 0 || count > uint32(len(rest)/4) || len(lookup)+int(count) > 100000 {
				return "", errCompound
			}
			for i := uint32(0); i < count; i++ {
				if _, exists := lookup[first+i]; !exists {
					lookup[first+i] = u32(rest)
				}
				rest = rest[4:]
			}
		}
		previous := u32(edit.body[8:])
		if previous >= editOffset {
			return "", errCompound
		}
		editOffset = previous
	}
	documentOffset, found := lookup[documentID]
	if !found {
		return "", errCompound
	}
	document, err := readPPTPreviewRecord(data, documentOffset)
	if err != nil || document.kind != 1000 || !document.container {
		return "", errCompound
	}
	var text strings.Builder
	remaining := textLimit
	collect := func(record pptPreviewRecord) {
		if record.kind != 4000 && record.kind != 4008 {
			return
		}
		size := min(len(record.body), remaining)
		if record.kind == 4000 {
			size = min(len(record.body)/2, remaining)
			units := make([]uint16, size)
			for i := range units {
				units[i] = binary.LittleEndian.Uint16(record.body[i*2:])
			}
			text.WriteString(string(utf16.Decode(units)))
		} else {
			for _, b := range record.body[:size] {
				text.WriteRune(rune(b))
			}
		}
		text.WriteByte('\r')
		remaining -= max(1, size)
	}
	var slideID uint32
	found = false
	for rest := document.body; len(rest) > 0; {
		list, err := readPPTPreviewRecord(rest, 0)
		if err != nil {
			return "", err
		}
		rest = rest[8+len(list.body):]
		if list.kind != 4080 || list.instance != 0 {
			continue
		}
		for items := list.body; len(items) > 0; {
			record, err := readPPTPreviewRecord(items, 0)
			if err != nil {
				return "", err
			}
			items = items[8+len(record.body):]
			if record.kind == 1011 {
				if found {
					break
				}
				if len(record.body) < 4 {
					return "", errCompound
				}
				slideID, found = u32(record.body), true
			} else if found && remaining > 0 {
				collect(record)
			}
		}
		break
	}
	slideOffset, exists := lookup[slideID]
	if !found || !exists {
		return "", errCompound
	}
	slide, err := readPPTPreviewRecord(data, slideOffset)
	if err != nil || slide.kind != 1006 || !slide.container {
		return "", errCompound
	}
	records := 0
	var collectShapes func([]byte, int) error
	collectShapes = func(rest []byte, depth int) error {
		if depth >= 32 {
			return errCompound
		}
		for len(rest) > 0 && remaining > 0 {
			records++
			record, err := readPPTPreviewRecord(rest, 0)
			if err != nil || records > 250000 {
				return errCompound
			}
			rest = rest[8+len(record.body):]
			if record.container || record.kind == 0xf00d {
				if err := collectShapes(record.body, depth+1); err != nil {
					return err
				}
			} else {
				collect(record)
			}
		}
		return nil
	}
	if err := collectShapes(slide.body, 0); err != nil {
		return "", err
	}
	return text.String(), nil
}

func renderPowerPointThumbnail(r io.Reader) ([]byte, string, error) {
	c, err := openThumbnailCompound(r)
	if err != nil {
		return nil, "", err
	}
	text, err := powerPointThumbnailText(c)
	if err != nil {
		return nil, "", err
	}
	return renderOfficeTextThumbnail(text)
}
