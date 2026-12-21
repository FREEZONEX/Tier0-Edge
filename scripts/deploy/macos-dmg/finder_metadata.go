package main

import (
	"encoding/binary"
	"errors"
)

const hfsBlockSize = 4096

// Offsets follow the HFS+ Volume Header and Catalog File records in TN1150.
// The image writer does not expose Finder flags for the compatibility symlink.
func hideCatalogFile(image []byte, cnid uint32) error {
	be := binary.BigEndian
	if len(image) < 1536 {
		return errors.New("missing HFS+ volume header")
	}
	header := image[1024:1536]
	if be.Uint16(header[:2]) != 0x4858 || be.Uint32(header[40:44]) != hfsBlockSize {
		return errors.New("unexpected HFSX writer format")
	}
	start := int(be.Uint32(header[288:292])) * hfsBlockSize
	size := int(be.Uint32(header[292:296])) * hfsBlockSize
	if start < hfsBlockSize || size < hfsBlockSize || start+size > len(image) ||
		be.Uint16(image[start+32:start+34]) != hfsBlockSize {
		return errors.New("unexpected HFS+ catalog layout")
	}
	for off := start; off < start+size; off += hfsBlockSize {
		node := image[off : off+hfsBlockSize]
		if node[8] != 0xff { // Leaf node.
			continue
		}
		count := int(be.Uint16(node[10:12]))
		for i := 0; i < count; i++ {
			slot := hfsBlockSize - 2*(i+1)
			if slot < 14 {
				return errors.New("invalid HFS+ catalog offset table")
			}
			at := int(be.Uint16(node[slot : slot+2]))
			if at < 14 || at+2 > slot {
				return errors.New("invalid HFS+ catalog record")
			}
			body := at + 2 + int(be.Uint16(node[at:at+2]))
			if body+12 > slot || be.Uint16(node[body:body+2]) != 2 ||
				be.Uint32(node[body+8:body+12]) != cnid {
				continue
			}
			if body+248 > slot {
				return errors.New("truncated HFS+ catalog file record")
			}
			const finderInvisible = 0x4000
			flags := node[body+56 : body+58]
			be.PutUint16(flags, be.Uint16(flags)|finderInvisible)
			return nil
		}
	}
	return errors.New("compatibility symlink catalog record not found")
}
