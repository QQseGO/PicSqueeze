package codec

import (
	"bytes"
	"encoding/binary"
)

type jpegHeaderMeta struct {
	orientation int
	hasICC      bool
}

var jpegICCProfileMarker = []byte("ICC_PROFILE\x00")

// parseJPEGHeader scans JPEG header markers up to SOS (0xFFDA) in a single
// pass to extract EXIF orientation and detect whether an APP2 ICC profile is
// present, without touching the compressed scan data.
func parseJPEGHeader(data []byte) jpegHeaderMeta {
	meta := jpegHeaderMeta{orientation: 1}
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return meta
	}
	foundOrientation := false
	for pos := 2; pos+4 <= len(data); {
		if data[pos] != 0xFF {
			break
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xD9 || marker == 0xDA {
			break
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if pos+2 > len(data) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			break
		}
		payload := data[pos+2 : pos+segLen]
		if !foundOrientation && marker == 0xE1 && len(payload) >= 14 && string(payload[:6]) == "Exif\x00\x00" {
			if orientation := tiffOrientation(payload[6:]); orientation >= 1 && orientation <= 8 {
				meta.orientation = orientation
				foundOrientation = true
			}
		} else if !meta.hasICC && marker == 0xE2 && len(payload) >= 14 && bytes.HasPrefix(payload, jpegICCProfileMarker) {
			meta.hasICC = true
		}
		if foundOrientation && meta.hasICC {
			break
		}
		pos += segLen
	}
	return meta
}

// jpegOrientation returns the EXIF orientation (1-8), or 1 when it is absent
// or malformed. The recompressed JPEG has its pixels physically rotated into
// this orientation and no longer carries EXIF, so previews stay upright.
func jpegOrientation(data []byte) int {
	return parseJPEGHeader(data).orientation
}

func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifd := uint64(order.Uint32(tiff[4:8]))
	if ifd+2 > uint64(len(tiff)) {
		return 1
	}
	n := uint64(order.Uint16(tiff[ifd : ifd+2]))
	entries := ifd + 2
	if entries+n*12 > uint64(len(tiff)) {
		return 1
	}
	for i := uint64(0); i < n; i++ {
		entry := entries + i*12
		if order.Uint16(tiff[entry:entry+2]) != 0x0112 {
			continue
		}
		typ := order.Uint16(tiff[entry+2 : entry+4])
		count := order.Uint32(tiff[entry+4 : entry+8])
		if typ != 3 || count < 1 {
			return 1
		}
		var value uint16
		if count == 1 {
			value = order.Uint16(tiff[entry+8 : entry+10])
		} else {
			offset := uint64(order.Uint32(tiff[entry+8 : entry+12]))
			if offset+2 > uint64(len(tiff)) {
				return 1
			}
			value = order.Uint16(tiff[offset : offset+2])
		}
		if value >= 1 && value <= 8 {
			return int(value)
		}
		return 1
	}
	return 1
}
