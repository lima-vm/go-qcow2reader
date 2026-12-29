package vhdx_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lima-vm/go-qcow2reader"
	"github.com/lima-vm/go-qcow2reader/image"
	"github.com/lima-vm/go-qcow2reader/image/vhdx"
	"github.com/lima-vm/go-qcow2reader/test/qemuimg"
)

const (
	imageSize = 5 * GiB

	// File offsets in an image created by vhdx.Writer.
	regionTable1    = 192 * KiB
	regionTable2    = 256 * KiB
	metadataTable   = 2 * MiB
	virtualDiskSize = metadataTable + 64*KiB + 8
	virtualDiskID   = metadataTable + 64*KiB + 16
)

func TestOpenWriterImage(t *testing.T) {
	b := newImage(t)
	img, err := qcow2reader.Open(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if img.Type() != vhdx.Type {
		t.Errorf("expected type %q, got %q", vhdx.Type, img.Type())
	}
	if img.Size() != imageSize {
		t.Errorf("expected size %d, got %d", imageSize, img.Size())
	}
	id := img.(*vhdx.Vhdx).VirtualDiskID()
	if expected := b[virtualDiskID:][:16]; !bytes.Equal(id[:], expected) {
		t.Errorf("expected virtual disk ID %x, got %x", expected, id)
	}
	if img.Readable() == nil {
		t.Error("expected the image to be unreadable")
	}
}

// TestOpenQemuImage opens an image whose metadata region is at a different
// offset than in an image created by vhdx.Writer.
func TestOpenQemuImage(t *testing.T) {
	for _, size := range []int64{0, imageSize} {
		path := filepath.Join(t.TempDir(), "image.vhdx")
		if err := qemuimg.Create(path, qemuimg.FormatVhdx, size, "", ""); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close() //nolint:errcheck
		img, err := qcow2reader.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		if img.Size() != size {
			t.Errorf("expected size %d, got %d", size, img.Size())
		}
	}
}

// TestOpenUserMetadata opens an image with a user metadata item that has the
// same GUID as the virtual disk size, and comes before it in the table.
func TestOpenUserMetadata(t *testing.T) {
	b := newImage(t)
	entries := b[metadataTable+32:]
	copy(entries[:16], entries[32:48])
	entries[24] |= 1 // IsUser
	img, err := vhdx.Open(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if img.Size() != imageSize {
		t.Errorf("expected size %d, got %d", imageSize, img.Size())
	}
}

func TestOpenRegionTableCopy(t *testing.T) {
	b := newImage(t)
	b[regionTable1+100] ^= 0xff
	img, err := vhdx.Open(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if img.Size() != imageSize {
		t.Errorf("expected size %d, got %d", imageSize, img.Size())
	}
}

func TestOpenMalformed(t *testing.T) {
	le := binary.LittleEndian
	valid := newImage(t)
	testCases := []struct {
		name  string
		patch func(b []byte)
		err   string
	}{
		{
			name: "both region tables corrupted",
			patch: func(b []byte) {
				b[regionTable1+100] ^= 0xff
				b[regionTable2+100] ^= 0xff
			},
			err: "wrong checksum",
		},
		{
			name: "region entry count too large",
			patch: func(b []byte) {
				patchRegionTables(b, func(table []byte) { le.PutUint32(table[8:], 1<<31) })
			},
			err: "entry count",
		},
		{
			name: "metadata region offset too large",
			patch: func(b []byte) {
				// The metadata region is the second entry.
				patchRegionTables(b, func(table []byte) { table[16+32+16+7] |= 0x80 })
			},
			err: "metadata region offset",
		},
		{
			name:  "wrong metadata signature",
			patch: func(b []byte) { b[metadataTable] ^= 0xff },
			err:   "wrong signature",
		},
		{
			name:  "metadata entry count too large",
			patch: func(b []byte) { le.PutUint16(b[metadataTable+10:], 2048) },
			err:   "entry count",
		},
		{
			name: "item offset past the end of the metadata region",
			patch: func(b []byte) {
				// The virtual disk ID is the third entry.
				le.PutUint32(b[metadataTable+32+2*32+16:], uint32(1*MiB))
			},
			err: "past the end of the metadata region",
		},
		{
			name:  "item offset inside the metadata table",
			patch: func(b []byte) { le.PutUint32(b[metadataTable+32+2*32+16:], 0) },
			err:   "inside the metadata table",
		},
		{
			name: "duplicate item",
			patch: func(b []byte) {
				entries := b[metadataTable+32:]
				copy(entries[:16], entries[32:48])
			},
			err: "duplicate table entry",
		},
		{
			name:  "virtual size not a multiple of the sector size",
			patch: func(b []byte) { le.PutUint64(b[virtualDiskSize:], 1000) },
			err:   "virtual disk size 1000",
		},
		{
			name:  "virtual size with the top bit set",
			patch: func(b []byte) { b[virtualDiskSize+7] |= 0x80 },
			err:   "virtual disk size 9223372",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			b := bytes.Clone(valid)
			tc.patch(b)
			checkOpenFails(t, b, tc.err)
		})
	}
	t.Run("truncated before the metadata", func(t *testing.T) {
		checkOpenFails(t, valid[:metadataTable], "failed to read the metadata table")
	})
}

// checkOpenFails checks that vhdx.Open fails with an error that contains
// expected. The error must not be image.ErrWrongType, because qcow2reader.Open
// would then open b as a raw image.
func checkOpenFails(t *testing.T, b []byte, expected string) {
	t.Helper()
	_, err := vhdx.Open(bytes.NewReader(b))
	if err == nil || !strings.Contains(err.Error(), expected) {
		t.Fatalf("expected an error containing %q, got %v", expected, err)
	}
	if errors.Is(err, image.ErrWrongType) {
		t.Errorf("unexpected image.ErrWrongType: %v", err)
	}
}

// patchRegionTables applies patch to both region tables and updates their
// checksums.
func patchRegionTables(b []byte, patch func(table []byte)) {
	for _, offset := range []int64{regionTable1, regionTable2} {
		table := b[offset:][:64*KiB]
		patch(table)
		clear(table[4:8])
		checksum := crc32.Checksum(table, crc32.MakeTable(crc32.Castagnoli))
		binary.LittleEndian.PutUint32(table[4:], checksum)
	}
}

// newImage returns the contents of an empty image created by vhdx.Writer.
func newImage(t *testing.T) []byte {
	path := filepath.Join(t.TempDir(), "image.vhdx")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck
	w, err := vhdx.NewWriter(f, imageSize, vhdx.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
