package libxfs

import (
	"context"
	"encoding/binary"
	"testing"
)

// Identity: the fields that say which volume this is, and which file an inode
// number currently names.

func fixtureUUID(seed byte) [16]byte {
	var uuid [16]byte
	for i := range uuid {
		uuid[i] = seed + byte(i)
	}
	return uuid
}

func TestSuperblockParsesUUIDs(t *testing.T) {
	volumeUUID := fixtureUUID(0x10)
	metaUUID := fixtureUUID(0xa0)

	image := newFixtureImage(5, 0)
	image.setUUIDs(volumeUUID, metaUUID)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	volume := image.open(t)
	defer volume.Close()

	sb := volume.Superblock()
	if sb.UUID != volumeUUID {
		t.Errorf("UUID = %x, want %x", sb.UUID, volumeUUID)
	}
	if sb.MetaUUID != metaUUID {
		t.Errorf("MetaUUID = %x, want %x", sb.MetaUUID, metaUUID)
	}

	// Without the meta-uuid feature bit, v5 metadata is stamped with sb_uuid
	// even though sb_meta_uuid holds something else.
	if sb.HasMetaUUID() {
		t.Error("HasMetaUUID is true with the feature bit clear")
	}
	if sb.MetadataUUID() != volumeUUID {
		t.Errorf("MetadataUUID = %x, want sb_uuid %x", sb.MetadataUUID(), volumeUUID)
	}

	image.setFeaturesIncompat(FeatureIncompatMetaUUID)
	withFeature := image.open(t)
	defer withFeature.Close()

	sb = withFeature.Superblock()
	if !sb.HasMetaUUID() {
		t.Fatal("HasMetaUUID is false with the feature bit set")
	}
	if sb.MetadataUUID() != metaUUID {
		t.Errorf("MetadataUUID = %x, want sb_meta_uuid %x", sb.MetadataUUID(), metaUUID)
	}
}

// TestSuperblockUUIDAbsentOnV4 checks that sb_meta_uuid, which does not exist
// before v5, is not read out of whatever occupies that space on a v4 image.
func TestSuperblockUUIDAbsentOnV4(t *testing.T) {
	image := newFixtureImage(4, 0)
	image.setUUIDs(fixtureUUID(0x10), fixtureUUID(0xa0))
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	volume := image.open(t)
	defer volume.Close()

	sb := volume.Superblock()
	if sb.UUID != fixtureUUID(0x10) {
		t.Errorf("v4 UUID = %x, want %x", sb.UUID, fixtureUUID(0x10))
	}
	if sb.MetaUUID != ([16]byte{}) {
		t.Errorf("v4 MetaUUID = %x, want zero: the field does not exist before v5", sb.MetaUUID)
	}
	if sb.MetadataUUID() != sb.UUID {
		t.Error("a v4 filesystem stamps metadata with sb_uuid")
	}
}

func TestSuperblockUUIDString(t *testing.T) {
	var sb Superblock

	// An image that never carried a UUID must not be reported as carrying the
	// zero one, which would compare equal across unrelated volumes.
	if got := sb.UUIDString(); got != "" {
		t.Errorf("zero UUID formatted as %q, want the empty string", got)
	}

	sb.UUID = [16]byte{
		0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0,
		0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88,
	}
	const want = "12345678-9abc-def0-1122-334455667788"
	if got := sb.UUIDString(); got != want {
		t.Errorf("UUIDString = %q, want %q", got, want)
	}
}

func TestVolumeIntegrityReportCarriesUUID(t *testing.T) {
	volumeUUID := fixtureUUID(0x10)

	image := newFixtureImage(5, 0)
	image.setUUIDs(volumeUUID, [16]byte{})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	volume := image.open(t)
	defer volume.Close()

	report, err := volume.VolumeIntegrityReport()
	if err != nil {
		t.Fatalf("VolumeIntegrityReport failed: %v", err)
	}
	want := Superblock{UUID: volumeUUID}.UUIDString()
	if report.VolumeUUID != want {
		t.Errorf("VolumeUUID = %q, want %q", report.VolumeUUID, want)
	}
	if report.MetadataUUID != want {
		t.Errorf("MetadataUUID = %q, want %q without the meta-uuid feature", report.MetadataUUID, want)
	}
}

// TestInodeParsesGeneration is the field that makes inode reuse detectable.
func TestInodeParsesGeneration(t *testing.T) {
	const generation = 0xdeadbeef

	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.addExtentFile(fixtureFirstInode, fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 40, blockCount: 1},
	})
	image.setInodeGeneration(fixtureFirstInode, generation)

	volume := image.open(t)
	defer volume.Close()

	inode, err := volume.OpenInode(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInode failed: %v", err)
	}
	if inode.Generation != generation {
		t.Errorf("Generation = %#x, want %#x", inode.Generation, generation)
	}

	report, err := volume.InodeForensicReport(fixtureFirstInode)
	if err != nil {
		t.Fatalf("InodeForensicReport failed: %v", err)
	}
	if report.Generation != generation {
		t.Errorf("report Generation = %#x, want %#x", report.Generation, generation)
	}
}

// TestInodeGenerationReadOnV2Inodes checks that di_gen is read without a
// version gate: it sits in the 96 byte core every inode version shares, unlike
// di_crc and di_ino.
func TestInodeGenerationReadOnV2Inodes(t *testing.T) {
	const generation = 0x01020304

	image := newFixtureImage(4, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode},
	})
	image.addExtentFile(fixtureFirstInode, fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 40, blockCount: 1},
	})
	image.setInodeGeneration(fixtureFirstInode, generation)

	volume := image.open(t)
	defer volume.Close()

	inode, err := volume.OpenInode(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInode failed: %v", err)
	}
	if inode.FormatVersion != 2 {
		t.Fatalf("fixture wrote a v%d inode, want v2", inode.FormatVersion)
	}
	if inode.Generation != generation {
		t.Errorf("Generation = %#x, want %#x", inode.Generation, generation)
	}
}

// TestInodeGenerationDoesNotCollideWithNeighbours guards the offset itself.
// di_gen is at 92; 96 is di_next_unlinked and 100 is di_crc, and reading either
// of those by mistake would still produce a plausible-looking number.
func TestInodeGenerationDoesNotCollideWithNeighbours(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.addExtentFile(fixtureFirstInode, fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 40, blockCount: 1},
	})

	base := fixtureFirstInode * fixtureInodeSize
	image.setInodeGeneration(fixtureFirstInode, 0xaaaaaaaa)
	binary.BigEndian.PutUint32(image.data[base+88:base+92], 0xbbbbbbbb) // di_dmstate/di_flags
	binary.BigEndian.PutUint32(image.data[base+96:base+100], 0xcccccccc)
	binary.BigEndian.PutUint32(image.data[base+100:base+104], 0xdddddddd)

	volume := image.open(t)
	defer volume.Close()

	inode, err := volume.OpenInode(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInode failed: %v", err)
	}
	if inode.Generation != 0xaaaaaaaa {
		t.Fatalf("Generation = %#x, want 0xaaaaaaaa: di_gen was read from the wrong offset",
			inode.Generation)
	}
}

// TestDirectoryEntryGenerationUnsetByListing pins the documented contract: a
// plain listing does not resolve generations, because an XFS directory entry
// does not carry one.
func TestDirectoryEntryGenerationUnsetByListing(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.addExtentFile(fixtureFirstInode, fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 40, blockCount: 1},
	})
	image.setInodeGeneration(fixtureFirstInode, 0x99887766)

	volume := image.open(t)
	defer volume.Close()

	entries, err := volume.ListDirectoryEntries(fixtureRootInode)
	if err != nil {
		t.Fatalf("ListDirectoryEntries failed: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	if entries[0].Generation != 0 {
		t.Errorf("Generation = %#x, want 0: a listing does not open child inodes",
			entries[0].Generation)
	}

	// The generation is there to be had, just not for free.
	inode, err := volume.OpenInode(entries[0].InodeNumber)
	if err != nil {
		t.Fatalf("OpenInode failed: %v", err)
	}
	if inode.Generation != 0x99887766 {
		t.Errorf("inode Generation = %#x, want 0x99887766", inode.Generation)
	}
}

// TestUnlinkedInodeCarriesGeneration checks the orphan path: a deleted-but-open
// file reports the generation that says whether it is still the same file.
func TestUnlinkedInodeCarriesGeneration(t *testing.T) {
	const generation = 0x5a5a5a5a

	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	image.addExtentFile(fixtureFirstInode, fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 40, blockCount: 1},
	})
	image.setInodeGeneration(fixtureFirstInode, generation)

	// Put the inode on an AGI unlinked chain, and terminate the chain at it.
	agi := 2 * 512
	binary.BigEndian.PutUint32(image.data[agi+40:agi+44], uint32(fixtureFirstInode))
	base := fixtureFirstInode * fixtureInodeSize
	binary.BigEndian.PutUint32(image.data[base+96:base+100], fixtureNullInode)

	volume := image.open(t)
	defer volume.Close()

	unlinked, anomalies, err := volume.UnlinkedInodes(context.Background())
	if err != nil {
		t.Fatalf("UnlinkedInodes failed: %v", err)
	}
	if len(anomalies) != 0 {
		t.Fatalf("unexpected anomalies: %+v", anomalies)
	}
	if len(unlinked) != 1 {
		t.Fatalf("got %d unlinked inodes, want 1", len(unlinked))
	}
	if unlinked[0].InodeNumber != fixtureFirstInode {
		t.Fatalf("unlinked inode = %d, want %d", unlinked[0].InodeNumber, fixtureFirstInode)
	}
	if unlinked[0].Generation != generation {
		t.Errorf("Generation = %#x, want %#x", unlinked[0].Generation, generation)
	}
}
