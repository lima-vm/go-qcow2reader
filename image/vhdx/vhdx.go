package vhdx

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/lima-vm/go-qcow2reader/image"
	"github.com/lima-vm/go-qcow2reader/image/stub"
)

const Type = image.Type("vhdx")

const (
	metadataTableSize = 64 * kiB

	// The region table and the metadata table have the same entry size
	// (sections 2.2.3.2 and 2.6.1.2) and the same maximum entry count
	// (sections 2.2.3.1 and 2.6.1.1).
	tableEntrySize  = 32
	maxTableEntries = 2047
)

// Open returns a VHDX image. Only its size and its VirtualDiskID are available.
// Reading the data is not implemented.
func Open(ra io.ReaderAt) (*Vhdx, error) {
	stub, err := stub.New(ra, Type, stub.SimpleProber(fileTypeSignature))
	if err != nil {
		return nil, err
	}
	img := &Vhdx{Stub: *stub}
	// Section 2.3.3 says not to open an image whose log has entries, unless they
	// can be replayed. Open accepts such an image anyway. After a crash of the
	// host, entries can stay in the log until the disk is attached again, and a
	// caller may need the size or the ID before that.
	if err := img.readMetadata(ra); err != nil {
		return nil, fmt.Errorf("failed to read the VHDX metadata: %w", err)
	}
	return img, nil
}

// Vhdx implements [image.Image].
type Vhdx struct {
	size          int64
	virtualDiskID guid
	stub.Stub
}

var _ image.Image = (*Vhdx)(nil)

// Size returns the virtual disk size from the metadata region. The log is not
// replayed, so the size is stale if the log holds a resize that was not yet
// written to the metadata region.
func (img *Vhdx) Size() int64 {
	return img.size
}

// VirtualDiskID returns the VirtualDiskId metadata item, in the byte order of
// the file: a GUID in the Windows binary form, whose first three fields are
// little-endian.
func (img *Vhdx) VirtualDiskID() [16]byte {
	return img.virtualDiskID
}

// readMetadata reads the virtual disk size and ID from the metadata region
// (section 2.6).
func (img *Vhdx) readMetadata(ra io.ReaderAt) error {
	regionOffset, regionLength, err := findMetadataRegion(ra)
	if err != nil {
		return err
	}
	table := make([]byte, metadataTableSize)
	if err := readFull(ra, table, regionOffset); err != nil {
		return fmt.Errorf("failed to read the metadata table: %w", err)
	}
	if !bytes.HasPrefix(table, metadataTableSignature) {
		return errors.New("metadata table has a wrong signature")
	}
	entryCount := uint32(binary.LittleEndian.Uint16(table[10:]))

	readItem := func(id guid, b []byte) error {
		entry, err := findTableEntry(table[32:], entryCount, func(entry []byte) bool {
			// A user item may have the same GUID as the system item.
			return bytes.HasPrefix(entry, id[:]) && entry[24]&metadataIsUser == 0
		})
		if err != nil {
			return err
		}
		offset := int64(binary.LittleEndian.Uint32(entry[16:]))
		length := int64(binary.LittleEndian.Uint32(entry[20:]))
		if length != int64(len(b)) {
			return fmt.Errorf("item length is %d, expected %d", length, len(b))
		}
		if offset < metadataTableSize {
			return fmt.Errorf("item at offset %d is inside the metadata table", offset)
		}
		if offset+length > regionLength {
			return fmt.Errorf("item at offset %d extends past the end of the metadata region", offset)
		}
		return readFull(ra, b, regionOffset+offset)
	}

	sizeItem := make([]byte, 8)
	if err := readItem(virtualDiskSizeGUID, sizeItem); err != nil {
		return fmt.Errorf("failed to read the virtual disk size: %w", err)
	}
	size := binary.LittleEndian.Uint64(sizeItem)
	if size > uint64(MaxVirtualDiskSize) {
		return fmt.Errorf("virtual disk size %d exceeds the maximum %d", size, MaxVirtualDiskSize)
	}
	if size%LogicalSectorSize != 0 {
		return fmt.Errorf("virtual disk size %d is not a multiple of %d", size, LogicalSectorSize)
	}
	img.size = int64(size)

	if err := readItem(virtualDiskIDGUID, img.virtualDiskID[:]); err != nil {
		return fmt.Errorf("failed to read the virtual disk ID: %w", err)
	}
	return nil
}

// findMetadataRegion returns the file offset and the length of the metadata
// region. Their sum fits in an int64.
func findMetadataRegion(ra io.ReaderAt) (int64, int64, error) {
	table, err := readRegionTable(ra, regionTable1Offset)
	if err != nil {
		var err2 error
		if table, err2 = readRegionTable(ra, regionTable2Offset); err2 != nil {
			return 0, 0, fmt.Errorf("no valid region table: %w; %w", err, err2)
		}
	}
	entry, err := findTableEntry(table[16:], binary.LittleEndian.Uint32(table[8:]), func(entry []byte) bool {
		return bytes.HasPrefix(entry, metadataRegionGUID[:])
	})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to find the metadata region: %w", err)
	}
	offset := binary.LittleEndian.Uint64(entry[16:])
	length := int64(binary.LittleEndian.Uint32(entry[24:]))
	if offset > uint64(math.MaxInt64-length) {
		return 0, 0, fmt.Errorf("metadata region offset %d is too large", offset)
	}
	return int64(offset), length, nil
}

// readRegionTable reads and verifies the region table at offset (section
// 2.2.3).
func readRegionTable(ra io.ReaderAt, offset int64) ([]byte, error) {
	b := make([]byte, regionTableSize)
	if err := readFull(ra, b, offset); err != nil {
		return nil, fmt.Errorf("failed to read the region table at offset %d: %w", offset, err)
	}
	if !bytes.HasPrefix(b, regionTableSignature) {
		return nil, fmt.Errorf("region table at offset %d has a wrong signature", offset)
	}
	// The checksum is computed with the checksum field set to zero.
	checksum := binary.LittleEndian.Uint32(b[4:])
	clear(b[4:8])
	if crc32c(b) != checksum {
		return nil, fmt.Errorf("region table at offset %d has a wrong checksum", offset)
	}
	return b, nil
}

// findTableEntry searches the entries of a region table or a metadata table,
// and returns the one that match accepts. It is an error if match accepts
// several entries.
func findTableEntry(entries []byte, count uint32, match func(entry []byte) bool) ([]byte, error) {
	if count > maxTableEntries {
		return nil, fmt.Errorf("table entry count %d exceeds the maximum %d", count, maxTableEntries)
	}
	var found []byte
	for i := range int(count) {
		entry := entries[i*tableEntrySize:][:tableEntrySize]
		if !match(entry) {
			continue
		}
		if found != nil {
			return nil, errors.New("duplicate table entry")
		}
		found = entry
	}
	if found == nil {
		return nil, errors.New("no such table entry")
	}
	return found, nil
}

// readFull fills b with the data at offset off. If it fills b, it returns nil,
// even if ReadAt returns [io.EOF] because the data ends at the end of the file.
func readFull(ra io.ReaderAt, b []byte, off int64) error {
	n, err := ra.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	return err
}
