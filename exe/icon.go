package exe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

type icoImage struct {
	width      byte
	height     byte
	colorCount byte
	reserved   byte
	planes     uint16
	bitCount   uint16
	data       []byte
}

type icoFile struct {
	images []icoImage
}

func parseICO(data []byte) (*icoFile, error) {
	if len(data) < 6 {
		return nil, errors.New("file is too short to be an ICO image")
	}
	if binary.LittleEndian.Uint16(data) != 0 || binary.LittleEndian.Uint16(data[2:]) != 1 {
		return nil, errors.New("file is not an ICO image")
	}
	count := int(binary.LittleEndian.Uint16(data[4:]))
	if count == 0 {
		return nil, errors.New("ICO image contains no icons")
	}
	if len(data) < 6+count*16 {
		return nil, errors.New("ICO image is truncated")
	}
	ico := &icoFile{images: make([]icoImage, 0, count)}
	for i := 0; i < count; i++ {
		entry := data[6+i*16 : 6+(i+1)*16]
		size := int(binary.LittleEndian.Uint32(entry[8:]))
		offset := int(binary.LittleEndian.Uint32(entry[12:]))
		if size <= 0 || offset < 0 || offset > len(data)-size {
			return nil, fmt.Errorf("ICO image %d has an invalid data range", i)
		}
		imgData := data[offset : offset+size]
		if err := validateIconImage(imgData); err != nil {
			return nil, fmt.Errorf("ICO image %d: %w", i, err)
		}
		ico.images = append(ico.images, icoImage{
			width:      entry[0],
			height:     entry[1],
			colorCount: entry[2],
			reserved:   entry[3],
			planes:     binary.LittleEndian.Uint16(entry[4:]),
			bitCount:   binary.LittleEndian.Uint16(entry[6:]),
			data:       imgData,
		})
	}
	return ico, nil
}

func validateIconImage(data []byte) error {
	pngSignature := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	if bytes.HasPrefix(data, pngSignature) {
		return nil
	}
	if len(data) < 4 {
		return errors.New("image data is too short")
	}
	headerSize := binary.LittleEndian.Uint32(data)
	if headerSize < 40 || uint64(headerSize) > uint64(len(data)) {
		return errors.New("neither PNG nor bitmap icon data")
	}
	return nil
}

func buildGroupIcon(ico *icoFile) []byte {
	count := len(ico.images)
	buf := make([]byte, 6+count*14)
	binary.LittleEndian.PutUint16(buf[2:], 1)
	binary.LittleEndian.PutUint16(buf[4:], uint16(count))
	for i, img := range ico.images {
		entry := buf[6+i*14 : 6+(i+1)*14]
		entry[0] = img.width
		entry[1] = img.height
		entry[2] = img.colorCount
		entry[3] = img.reserved
		binary.LittleEndian.PutUint16(entry[4:], img.planes)
		binary.LittleEndian.PutUint16(entry[6:], img.bitCount)
		binary.LittleEndian.PutUint32(entry[8:], uint32(len(img.data)))
		binary.LittleEndian.PutUint16(entry[12:], uint16(i+1))
	}
	return buf
}

func alignUp(v uint32, alignment uint32) uint32 {
	if alignment <= 1 {
		return v
	}
	rem := v % alignment
	if rem == 0 {
		return v
	}
	return v + alignment - rem
}

func writeResourceDirectory(buf []byte, offset int, ids []uint32, targets []uint32, subdirs []bool) {
	// Characteristics, TimeDateStamp, major/minor versions stay zero.
	binary.LittleEndian.PutUint16(buf[offset+14:], uint16(len(ids)))
	for i := range ids {
		entry := offset + 16 + i*8
		binary.LittleEndian.PutUint32(buf[entry:], ids[i])
		target := targets[i]
		if subdirs[i] {
			target |= 0x80000000
		}
		binary.LittleEndian.PutUint32(buf[entry+4:], target)
	}
}

func writeResourceDataEntry(buf []byte, offset int, rva, size uint32) {
	binary.LittleEndian.PutUint32(buf[offset:], rva)
	binary.LittleEndian.PutUint32(buf[offset+4:], size)
}

func buildResourceSection(ico *icoFile, sectionRVA uint32) ([]byte, error) {
	count := len(ico.images)
	if count > math.MaxUint16 {
		return nil, errors.New("too many icon images")
	}
	const langID = 0x0409
	offset := 0
	rootDir := offset
	offset += 16 + 2*8
	iconTypeDir := offset
	offset += 16 + count*8
	groupTypeDir := offset
	offset += 16 + 1*8
	iconLangDirs := make([]int, count)
	for i := range iconLangDirs {
		iconLangDirs[i] = offset
		offset += 16 + 1*8
	}
	groupLangDir := offset
	offset += 16 + 1*8
	iconDataEntries := make([]int, count)
	for i := range iconDataEntries {
		iconDataEntries[i] = offset
		offset += 16
	}
	groupDataEntry := offset
	offset += 16
	blobOffsets := make([]int, count)
	for i, img := range ico.images {
		offset = int(alignUp(uint32(offset), 4))
		blobOffsets[i] = offset
		offset += len(img.data)
	}
	offset = int(alignUp(uint32(offset), 4))
	groupBlobOffset := offset
	groupData := buildGroupIcon(ico)
	offset += len(groupData)

	section := make([]byte, offset)
	writeResourceDirectory(section, rootDir, []uint32{3, 14}, []uint32{uint32(iconTypeDir), uint32(groupTypeDir)}, []bool{true, true})
	iconIDs := make([]uint32, count)
	iconTargets := make([]uint32, count)
	iconSubdirs := make([]bool, count)
	for i := range iconIDs {
		iconIDs[i] = uint32(i + 1)
		iconTargets[i] = uint32(iconLangDirs[i])
		iconSubdirs[i] = true
	}
	writeResourceDirectory(section, iconTypeDir, iconIDs, iconTargets, iconSubdirs)
	writeResourceDirectory(section, groupTypeDir, []uint32{1}, []uint32{uint32(groupLangDir)}, []bool{true})
	for i := range iconIDs {
		writeResourceDirectory(section, iconLangDirs[i], []uint32{langID}, []uint32{uint32(iconDataEntries[i])}, []bool{false})
		writeResourceDataEntry(section, iconDataEntries[i], sectionRVA+uint32(blobOffsets[i]), uint32(len(ico.images[i].data)))
		copy(section[blobOffsets[i]:], ico.images[i].data)
	}
	writeResourceDirectory(section, groupLangDir, []uint32{langID}, []uint32{uint32(groupDataEntry)}, []bool{false})
	writeResourceDataEntry(section, groupDataEntry, sectionRVA+uint32(groupBlobOffset), uint32(len(groupData)))
	copy(section[groupBlobOffset:], groupData)
	return section, nil
}

func peChecksum(data []byte, checksumOffset int) uint32 {
	var sum uint32
	for i := 0; i < len(data); i += 2 {
		if i == checksumOffset || i == checksumOffset+2 {
			continue
		}
		word := uint32(data[i])
		if i+1 < len(data) {
			word |= uint32(data[i+1]) << 8
		}
		sum += word
		sum = (sum & 0xffff) + (sum >> 16)
	}
	sum = (sum & 0xffff) + (sum >> 16)
	return sum + uint32(len(data))
}

func injectIcon(stub, icoData []byte) ([]byte, error) {
	ico, err := parseICO(icoData)
	if err != nil {
		return nil, err
	}
	if len(stub) < 0x40 || stub[0] != 'M' || stub[1] != 'Z' {
		return nil, errors.New("stub is not a PE executable")
	}
	peOffset := int(binary.LittleEndian.Uint32(stub[0x3c:]))
	if peOffset < 0 || peOffset+24 > len(stub) || string(stub[peOffset:peOffset+4]) != "PE\x00\x00" {
		return nil, errors.New("stub has an invalid PE header")
	}
	numSections := int(binary.LittleEndian.Uint16(stub[peOffset+6:]))
	optSize := int(binary.LittleEndian.Uint16(stub[peOffset+20:]))
	optOffset := peOffset + 24
	if optOffset+optSize > len(stub) {
		return nil, errors.New("stub has a truncated optional header")
	}
	var dataDirOffset int
	switch binary.LittleEndian.Uint16(stub[optOffset:]) {
	case 0x10b:
		dataDirOffset = 96
	case 0x20b:
		dataDirOffset = 112
	default:
		return nil, errors.New("stub has an unsupported PE optional header")
	}
	if dataDirOffset+3*8 > optSize {
		return nil, errors.New("stub optional header has no resource data directory")
	}
	rsrcEntry := optOffset + dataDirOffset + 2*8
	if binary.LittleEndian.Uint32(stub[rsrcEntry:]) != 0 || binary.LittleEndian.Uint32(stub[rsrcEntry+4:]) != 0 {
		return nil, errors.New("stub already contains a resource section")
	}
	sectionAlign := binary.LittleEndian.Uint32(stub[optOffset+32:])
	fileAlign := binary.LittleEndian.Uint32(stub[optOffset+36:])
	if sectionAlign == 0 || fileAlign == 0 {
		return nil, errors.New("stub has invalid PE alignment")
	}
	sectionTable := optOffset + optSize
	newHeaderEnd := sectionTable + (numSections+1)*40
	sizeOfHeaders := int(binary.LittleEndian.Uint32(stub[optOffset+60:]))
	if newHeaderEnd > sizeOfHeaders || newHeaderEnd > len(stub) {
		return nil, errors.New("stub PE headers have no room for a resource section")
	}
	var maxVAEnd uint64
	maxRawEnd := uint64(len(stub))
	for i := 0; i < numSections; i++ {
		off := sectionTable + i*40
		if off+40 > len(stub) {
			return nil, errors.New("stub section table is truncated")
		}
		vsize := binary.LittleEndian.Uint32(stub[off+8:])
		va := binary.LittleEndian.Uint32(stub[off+12:])
		rawSize := binary.LittleEndian.Uint32(stub[off+16:])
		rawPtr := binary.LittleEndian.Uint32(stub[off+20:])
		extent := vsize
		if rawSize > extent {
			extent = rawSize
		}
		end := uint64(va) + uint64(alignUp(extent, sectionAlign))
		if end > maxVAEnd {
			maxVAEnd = end
		}
		rawEnd := uint64(rawPtr) + uint64(rawSize)
		if rawEnd > maxRawEnd {
			maxRawEnd = rawEnd
		}
	}
	if maxVAEnd > math.MaxUint32 {
		return nil, errors.New("stub virtual size overflows")
	}
	newRVA := alignUp(uint32(maxVAEnd), sectionAlign)
	if uint64(newRVA)+uint64(sectionAlign) > math.MaxUint32 {
		return nil, errors.New("new section RVA overflows")
	}
	rsrc, err := buildResourceSection(ico, newRVA)
	if err != nil {
		return nil, err
	}
	virtualSize := uint32(len(rsrc))
	rawSize := alignUp(virtualSize, fileAlign)
	newRawPtr := alignUp(uint32(maxRawEnd), fileAlign)
	outLen := uint64(newRawPtr) + uint64(rawSize)
	if outLen > uint64(math.MaxInt) {
		return nil, errors.New("output PE is too large")
	}
	out := make([]byte, int(outLen))
	copy(out, stub)
	hdr := sectionTable + numSections*40
	copy(out[hdr:hdr+8], []byte(".rsrc\x00\x00\x00"))
	binary.LittleEndian.PutUint32(out[hdr+8:], virtualSize)
	binary.LittleEndian.PutUint32(out[hdr+12:], newRVA)
	binary.LittleEndian.PutUint32(out[hdr+16:], rawSize)
	binary.LittleEndian.PutUint32(out[hdr+20:], newRawPtr)
	binary.LittleEndian.PutUint32(out[hdr+36:], 0x40000040)

	binary.LittleEndian.PutUint16(out[peOffset+6:], uint16(numSections+1))
	initData := binary.LittleEndian.Uint32(out[optOffset+8:])
	binary.LittleEndian.PutUint32(out[optOffset+8:], initData+rawSize)
	sizeOfImage := newRVA + alignUp(virtualSize, sectionAlign)
	binary.LittleEndian.PutUint32(out[optOffset+56:], sizeOfImage)
	binary.LittleEndian.PutUint32(out[rsrcEntry:], newRVA)
	binary.LittleEndian.PutUint32(out[rsrcEntry+4:], virtualSize)
	copy(out[newRawPtr:], rsrc)
	checksum := peChecksum(out, optOffset+64)
	binary.LittleEndian.PutUint32(out[optOffset+64:], checksum)
	return out, nil
}
