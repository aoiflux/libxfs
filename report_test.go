package libxfs

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
	"testing"
)

func buildMinimalReportDisk() []byte {
	disk := make([]byte, 32768)

	copy(disk[0:4], []byte("XFSB"))
	binary.BigEndian.PutUint32(disk[4:8], 4096)
	binary.BigEndian.PutUint64(disk[8:16], 1024)
	binary.BigEndian.PutUint64(disk[48:56], 32)
	binary.BigEndian.PutUint64(disk[56:64], 32)
	binary.BigEndian.PutUint32(disk[84:88], 8)
	binary.BigEndian.PutUint32(disk[88:92], 1)
	binary.BigEndian.PutUint16(disk[100:102], 0x0015)
	binary.BigEndian.PutUint16(disk[102:104], 512)
	binary.BigEndian.PutUint16(disk[104:106], 256)
	binary.BigEndian.PutUint16(disk[106:108], 16)
	copy(disk[108:120], []byte("TESTVOL"))
	disk[123] = 4
	disk[124] = 3
	binary.BigEndian.PutUint32(disk[204:208], 0)

	copy(disk[1024:1028], []byte("XAGI"))
	binary.BigEndian.PutUint32(disk[1028:1032], 1)
	binary.BigEndian.PutUint32(disk[1044:1048], 5)
	binary.BigEndian.PutUint32(disk[1048:1052], 1)
	binary.BigEndian.PutUint32(disk[1056:1060], 0)

	btreeOff := 5 * 4096
	copy(disk[btreeOff:btreeOff+4], []byte("IAB3"))
	binary.BigEndian.PutUint16(disk[btreeOff+4:btreeOff+6], 0)
	binary.BigEndian.PutUint16(disk[btreeOff+6:btreeOff+8], 1)
	binary.BigEndian.PutUint32(disk[btreeOff+56:btreeOff+60], 0)
	binary.BigEndian.PutUint32(disk[btreeOff+60:btreeOff+64], 0)
	binary.BigEndian.PutUint64(disk[btreeOff+64:btreeOff+72], 0)

	inodeOff := 32 * 256
	copy(disk[inodeOff:inodeOff+2], []byte("IN"))
	binary.BigEndian.PutUint16(disk[inodeOff+2:inodeOff+4], FileTypeDirectory|0755)
	disk[inodeOff+4] = 3
	disk[inodeOff+5] = ForkTypeInlineData
	binary.BigEndian.PutUint32(disk[inodeOff+8:inodeOff+12], 1000)
	binary.BigEndian.PutUint32(disk[inodeOff+12:inodeOff+16], 1000)
	binary.BigEndian.PutUint32(disk[inodeOff+16:inodeOff+20], 2)
	binary.BigEndian.PutUint64(disk[inodeOff+56:inodeOff+64], 5)
	binary.BigEndian.PutUint32(disk[inodeOff+76:inodeOff+80], 0)
	binary.BigEndian.PutUint16(disk[inodeOff+80:inodeOff+82], 0)
	disk[inodeOff+82] = 0
	disk[inodeOff+83] = 0
	copy(disk[inodeOff+176:inodeOff+181], []byte("root/"))

	return disk
}

func TestReportBuildsRootEntryAndSummary(t *testing.T) {
	vol, err := Open(&mockReaderAt{data: buildMinimalReportDisk()})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	report, err := vol.Report()
	if err != nil {
		t.Fatalf("Report failed: %v", err)
	}
	if report.Volume.Type != "XFS" {
		t.Fatalf("unexpected volume type: %+v", report.Volume)
	}
	if len(report.Files) != 1 {
		t.Fatalf("expected one file report (root only), got %d", len(report.Files))
	}
	if report.Files[0].Path != "/" || report.Files[0].InodeNumber != 32 {
		t.Fatalf("unexpected root file report: %+v", report.Files[0])
	}
	if report.Summary() == "" {
		t.Fatalf("expected non-empty human summary")
	}
	if report.Provenance.VerificationMode != VerificationModeBestEffort {
		t.Fatalf("expected best-effort mode, got %q", report.Provenance.VerificationMode)
	}
}

func TestReportWithOptionsMaxEntries(t *testing.T) {
	vol, err := Open(&mockReaderAt{data: buildMinimalReportDisk()})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	report, err := vol.ReportWithOptions(ReportOptions{
		RootPath:   "/",
		MaxEntries: 1,
	})
	if err != nil {
		t.Fatalf("ReportWithOptions failed: %v", err)
	}
	if len(report.Files) != 1 {
		t.Fatalf("expected report to honor max entries, got %d", len(report.Files))
	}
}

func TestReportWithOptionsStrictFailsOnSuperblockCRCMismatch(t *testing.T) {
	vol, err := Open(&mockReaderAt{data: buildMinimalReportDisk()})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	_, err = vol.ReportWithOptions(ReportOptions{
		RootPath:         "/",
		VerificationMode: VerificationModeStrict,
	})
	if !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("expected ErrVerificationFailed in strict mode, got %v", err)
	}
}

// TestReportVerifiesChecksumsAsTheKernelWritesThem is XFS-7. XFS stores its
// metadata checksums little-endian, the one exception to its big-endian
// layout, and sums the superblock over a whole sector, not the 512 bytes its
// fields fit in. The report read both checksums big-endian and summed 512
// bytes, so it flagged the superblock and every inode of a healthy v5 volume
// as corrupt, and a strict report refused every such volume.
func TestReportVerifiesChecksumsAsTheKernelWritesThem(t *testing.T) {
	for _, sectorSize := range []int{512, 1024} {
		t.Run("sector"+itoa(sectorSize), func(t *testing.T) {
			volume := newChecksummedReportImage(sectorSize).open(t)
			defer volume.Close()
			report, err := volume.ReportWithOptions(ReportOptions{VerificationMode: VerificationModeStrict})
			if err != nil {
				t.Fatalf("a strict report refused checksums the kernel accepts: %v", err)
			}
			if !report.Volume.SuperblockCRCChecked || !report.Volume.SuperblockCRCValid {
				t.Errorf("superblock checksum checked %v, valid %v; want both",
					report.Volume.SuperblockCRCChecked, report.Volume.SuperblockCRCValid)
			}
			if len(report.Files) != 2 {
				t.Fatalf("report covers %d files, want the root and its file", len(report.Files))
			}
			for _, file := range report.Files {
				if codes := verificationAnomalyCodes(file.Anomalies); len(codes) > 0 {
					t.Errorf("%s: %v on an intact inode", file.Path, codes)
				}
			}

			// The sector's last byte lies past every superblock field, so only a
			// sum over the whole sector notices that it changed.
			image := newChecksummedReportImage(sectorSize)
			image.data[sectorSize-1] ^= 0xff
			volume = image.open(t)
			defer volume.Close()
			report, err = volume.Report()
			if err != nil {
				t.Fatalf("best-effort report failed: %v", err)
			}
			if !report.Volume.SuperblockCRCChecked || report.Volume.SuperblockCRCValid {
				t.Errorf("a changed sector tail left the superblock checksum checked %v, valid %v",
					report.Volume.SuperblockCRCChecked, report.Volume.SuperblockCRCValid)
			}

			// di_pad2 is unused, so changing it alters nothing but the checksum.
			const inodePad2Offset = 132
			image = newChecksummedReportImage(sectorSize)
			image.data[fixtureFirstInode*fixtureInodeSize+inodePad2Offset] ^= 0xff
			volume = image.open(t)
			defer volume.Close()
			report, err = volume.Report()
			if err != nil {
				t.Fatalf("best-effort report failed: %v", err)
			}
			for _, file := range report.Files {
				codes := verificationAnomalyCodes(file.Anomalies)
				changed := file.InodeNumber == fixtureFirstInode
				if flagged := len(codes) == 1 && codes[0] == "VERIFY_INODE_CRC_MISMATCH"; flagged != changed {
					t.Errorf("%s (inode %d, changed %v): verification anomalies %v",
						file.Path, file.InodeNumber, changed, codes)
				}
			}
		})
	}
}

func verificationAnomalyCodes(anomalies []ReportAnomaly) []string {
	var codes []string
	for _, anomaly := range anomalies {
		if strings.HasPrefix(anomaly.Code, "VERIFY_") {
			codes = append(codes, anomaly.Code)
		}
	}
	return codes
}

// newChecksummedReportImage builds a v5 volume with sectors of sectorSize
// bytes, holding a root directory and one empty file, whose superblock and
// inodes carry the checksums the kernel would have written.
func newChecksummedReportImage(sectorSize int) *fixtureImage {
	// Offsets from xfs_format.h, not the parser's constants, so that a wrong
	// reading of the format cannot be mirrored here: sb_sectsize and sb_crc in
	// xfs_dsb, di_crc in xfs_dinode. The AGI is the third sector of the volume.
	const (
		sbSectorSizeOffset = 102
		sbCRCOffset        = 224
		inodeCRCOffset     = 100
		agiSector          = 2
		builtSectorSize    = 512
	)

	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(fixtureFirstInode, FileTypeRegularFile|0644, ForkTypeExtents, 0, 0)

	binary.BigEndian.PutUint16(image.data[sbSectorSizeOffset:], uint16(sectorSize))
	if sectorSize != builtSectorSize {
		built := image.data[agiSector*builtSectorSize : (agiSector+1)*builtSectorSize]
		copy(image.data[agiSector*sectorSize:], built)
		clear(built)
	}

	stampKernelChecksum(image.data[:sectorSize], sbCRCOffset)
	for _, inode := range []uint64{fixtureRootInode, fixtureFirstInode} {
		at := inode * fixtureInodeSize
		stampKernelChecksum(image.data[at:at+fixtureInodeSize], inodeCRCOffset)
	}
	return image
}

// stampKernelChecksum writes a v5 metadata checksum the way xfs_update_cksum
// does: crc32c over the whole structure with the field zeroed, stored
// little-endian.
func stampKernelChecksum(structure []byte, offset int) {
	clear(structure[offset : offset+4])
	sum := crc32.Checksum(structure, crc32.MakeTable(crc32.Castagnoli))
	binary.LittleEndian.PutUint32(structure[offset:offset+4], sum)
}

func TestInodeForensicReportIncludesFragmentOffsets(t *testing.T) {
	disk := make([]byte, 65536)

	copy(disk[0:4], []byte("XFSB"))
	binary.BigEndian.PutUint32(disk[4:8], 4096)
	binary.BigEndian.PutUint64(disk[8:16], 1024)
	binary.BigEndian.PutUint64(disk[48:56], 32)
	binary.BigEndian.PutUint64(disk[56:64], 33)
	binary.BigEndian.PutUint32(disk[84:88], 8)
	binary.BigEndian.PutUint32(disk[88:92], 1)
	binary.BigEndian.PutUint16(disk[100:102], 0x0015)
	binary.BigEndian.PutUint16(disk[102:104], 512)
	binary.BigEndian.PutUint16(disk[104:106], 256)
	binary.BigEndian.PutUint16(disk[106:108], 16)
	disk[123] = 4
	disk[124] = 3

	copy(disk[1024:1028], []byte("XAGI"))
	binary.BigEndian.PutUint32(disk[1028:1032], 1)
	binary.BigEndian.PutUint32(disk[1044:1048], 5)
	binary.BigEndian.PutUint32(disk[1048:1052], 1)

	btreeOff := 5 * 4096
	copy(disk[btreeOff:btreeOff+4], []byte("IAB3"))
	binary.BigEndian.PutUint16(disk[btreeOff+4:btreeOff+6], 0)
	binary.BigEndian.PutUint16(disk[btreeOff+6:btreeOff+8], 1)
	binary.BigEndian.PutUint32(disk[btreeOff+56:btreeOff+60], 0)
	binary.BigEndian.PutUint32(disk[btreeOff+60:btreeOff+64], 0)
	binary.BigEndian.PutUint64(disk[btreeOff+64:btreeOff+72], 0)

	inodeOff := 33 * 256
	copy(disk[inodeOff:inodeOff+2], []byte("IN"))
	binary.BigEndian.PutUint16(disk[inodeOff+2:inodeOff+4], FileTypeRegularFile|0644)
	disk[inodeOff+4] = 3
	disk[inodeOff+5] = ForkTypeExtents
	binary.BigEndian.PutUint32(disk[inodeOff+8:inodeOff+12], 1000)
	binary.BigEndian.PutUint32(disk[inodeOff+12:inodeOff+16], 1000)
	binary.BigEndian.PutUint32(disk[inodeOff+16:inodeOff+20], 1)
	binary.BigEndian.PutUint64(disk[inodeOff+56:inodeOff+64], 8)
	binary.BigEndian.PutUint32(disk[inodeOff+76:inodeOff+80], 1)
	binary.BigEndian.PutUint16(disk[inodeOff+80:inodeOff+82], 0)
	disk[inodeOff+82] = 0
	disk[inodeOff+83] = 0

	ext := encodeExtent(0, 6, 1, false)
	copy(disk[inodeOff+176:inodeOff+192], ext[:])

	vol, err := Open(&mockReaderAt{data: disk})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	report, err := vol.InodeForensicReport(33)
	if err != nil {
		t.Fatalf("InodeForensicReport failed: %v", err)
	}
	if len(report.Fragments) != 1 {
		t.Fatalf("expected exactly one fragment, got %d", len(report.Fragments))
	}

	fragment := report.Fragments[0]
	if fragment.StartOffset != 6*4096 {
		t.Fatalf("unexpected fragment start offset: got %d", fragment.StartOffset)
	}
	if fragment.EndOffset != 7*4096 {
		t.Fatalf("unexpected fragment end offset: got %d", fragment.EndOffset)
	}
	if fragment.LengthBytes != 4096 {
		t.Fatalf("unexpected fragment length: got %d", fragment.LengthBytes)
	}
}
