package web

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"unicode/utf16"
)

const (
	officeMaxBytes = 16 << 20
	compoundEnd    = 0xfffffffe
	compoundFree   = 0xffffffff
)

var errCompound = errors.New("invalid Office compound file")

type compoundEntry struct {
	name                      string
	kind                      byte
	left, right, child, start uint32
	size                      uint64
}

type compoundThumbnail struct {
	data, mini   []byte
	sectorSize   int
	fat, miniFAT []uint32
	entries      []compoundEntry
}

func openThumbnailCompound(r io.Reader) (*compoundThumbnail, error) {
	data, err := io.ReadAll(io.LimitReader(r, officeMaxBytes+1))
	if err != nil {
		return nil, err
	}
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	if len(data) < 512 || len(data) > officeMaxBytes ||
		!bytes.Equal(data[:8], []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}) ||
		u16(data[28:]) != 0xfffe || u16(data[32:]) != 6 || u32(data[56:]) != 4096 {
		return nil, errCompound
	}
	version, shift := u16(data[26:]), u16(data[30:])
	if (version != 3 || shift != 9) && (version != 4 || shift != 12) {
		return nil, errCompound
	}
	c := &compoundThumbnail{data: data, sectorSize: 1 << shift}
	if len(data)%c.sectorSize != 0 {
		return nil, errCompound
	}
	n := uint32(len(data)/c.sectorSize - 1)
	fatCount, difatCount := u32(data[44:]), u32(data[72:])
	if fatCount == 0 || fatCount > n || difatCount > n {
		return nil, errCompound
	}
	var fatIDs []uint32
	seen := map[uint32]bool{}
	add := func(id uint32) error {
		if id == compoundFree {
			return nil
		}
		if id >= n || seen[id] || uint32(len(fatIDs)) >= fatCount {
			return errCompound
		}
		seen[id] = true
		fatIDs = append(fatIDs, id)
		return nil
	}
	for i := 76; i < 512; i += 4 {
		if err := add(u32(data[i:])); err != nil {
			return nil, err
		}
	}
	difat := u32(data[68:])
	for i := uint32(0); i < difatCount; i++ {
		if difat >= n || seen[difat] {
			return nil, errCompound
		}
		seen[difat] = true
		s := c.sector(difat)
		for j := 0; j < len(s)-4; j += 4 {
			if err := add(u32(s[j:])); err != nil {
				return nil, err
			}
		}
		difat = u32(s[len(s)-4:])
	}
	if uint32(len(fatIDs)) != fatCount || (difat != compoundEnd && !(difatCount == 0 && difat == compoundFree)) {
		return nil, errCompound
	}
	for _, id := range fatIDs {
		c.fat = append(c.fat, compoundWords(c.sector(id))...)
	}
	dirs, err := c.readChain(u32(data[48:]), c.fat, -1, false)
	if err != nil || len(dirs) < 128 {
		return nil, errCompound
	}
	for at := 0; at < len(dirs); at += 128 {
		e := dirs[at : at+128]
		entry := compoundEntry{kind: e[66], left: u32(e[68:]), right: u32(e[72:]), child: u32(e[76:]), start: u32(e[116:]), size: uint64(u32(e[120:]))}
		if version == 4 {
			entry.size = binary.LittleEndian.Uint64(e[120:])
		}
		if entry.kind != 0 {
			length := u16(e[64:])
			if length < 2 || length > 64 || length%2 != 0 || u16(e[length-2:]) != 0 {
				return nil, errCompound
			}
			var units []uint16
			for i := uint16(0); i < length-2; i += 2 {
				units = append(units, u16(e[i:]))
			}
			entry.name = string(utf16.Decode(units))
		}
		c.entries = append(c.entries, entry)
	}
	root := c.entries[0]
	if root.kind != 5 || root.size > officeMaxBytes {
		return nil, errCompound
	}
	count := u32(data[64:])
	if count > n {
		return nil, errCompound
	}
	if count > 0 {
		table, err := c.readChain(u32(data[60:]), c.fat, int(count)*c.sectorSize, false)
		if err != nil {
			return nil, err
		}
		c.miniFAT = compoundWords(table)
	}
	c.mini, err = c.readChain(root.start, c.fat, int(root.size), false)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func compoundWords(data []byte) []uint32 {
	out := make([]uint32, len(data)/4)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(data[i*4:])
	}
	return out
}

func (c *compoundThumbnail) sector(id uint32) []byte {
	start := (int(id) + 1) * c.sectorSize
	return c.data[start : start+c.sectorSize]
}

func (c *compoundThumbnail) readChain(id uint32, table []uint32, size int, mini bool) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	unit, count := c.sectorSize, len(c.data)/c.sectorSize-1
	if mini {
		unit, count = 64, len(c.mini)/64
	}
	seen := make([]bool, count)
	var out []byte
	for id != compoundEnd {
		if id >= uint32(count) || id >= uint32(len(table)) || seen[id] || len(out) > officeMaxBytes-unit {
			return nil, errCompound
		}
		seen[id] = true
		if mini {
			out = append(out, c.mini[int(id)*unit:(int(id)+1)*unit]...)
		} else {
			out = append(out, c.sector(id)...)
		}
		id = table[id]
		if size >= 0 && len(out) >= size {
			if id != compoundEnd {
				return nil, errCompound
			}
			return out[:size], nil
		}
	}
	if size >= 0 {
		return nil, errCompound
	}
	return out, nil
}

func (c *compoundThumbnail) stream(name string) ([]byte, error) {
	pending := []uint32{c.entries[0].child}
	seen := make([]bool, len(c.entries))
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if id == compoundFree {
			continue
		}
		if id == 0 || id >= uint32(len(c.entries)) || seen[id] {
			return nil, errCompound
		}
		seen[id] = true
		e := c.entries[id]
		pending = append(pending, e.left, e.right)
		if e.kind == 2 && strings.EqualFold(name, e.name) {
			if e.size > officeMaxBytes {
				return nil, errCompound
			}
			if e.size < 4096 {
				return c.readChain(e.start, c.miniFAT, int(e.size), true)
			}
			return c.readChain(e.start, c.fat, int(e.size), false)
		}
	}
	return nil, errCompound
}
