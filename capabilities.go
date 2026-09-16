package libxfs

// What this filesystem can record, as opposed to what it happens to hold.
//
// A change report that cannot tell "XFS does not record this" from "this was
// absent on this volume" will present an absence as an observation - a report
// claiming every file's birth time changed, on a filesystem that stores no
// birth time at all. [Capabilities] is the answer to the first question, so the
// caller never has to infer it from the second.

// Capabilities describes what this volume's format can record.
//
// Every field is a fact about the FORMAT as this volume is configured, never
// about the contents of this volume. CreationTimes being true does not mean any
// file here has a birth time; it means a file here could have one, so a missing
// one is a fact about that file. CreationTimes being false means the question
// cannot be asked at all.
//
// XFS makes this distinction load-bearing in a way most formats do not, because
// very little of it is constant. A v4 filesystem and a v5 one differ on birth
// times, on metadata checksums and on most of the optional structures, and
// within v5 the feature words decide the rest. So most fields below are read
// from this volume's superblock, and each says which. A v4 volume and a v5
// volume opened by this package do not report the same capabilities.
//
// The first block is the set shared across filesystem formats, so that a caller
// handling several can treat them uniformly. The second is XFS-specific.
type Capabilities struct {
	// UnicodeNames reports whether the format defines an encoding for names.
	// Always false: XFS stores a name as an opaque byte string with no encoding
	// recorded anywhere, so how to decode one is the mounting system's
	// convention rather than something the volume states. Format constant.
	UnicodeNames bool `json:"unicode_names"`
	// CaseSensitive reports whether names differing only in case are distinct.
	// Always true for XFS. Format constant.
	CaseSensitive bool `json:"case_sensitive"`

	// CreationTimes reports whether inodes carry a birth time (di_crtime).
	// Volume state: v5 only, since di_crtime exists only in the v3 inode.
	CreationTimes bool `json:"creation_times"`
	// ModificationTimes reports whether inodes carry a data modification time
	// (di_mtime). Always true. Format constant.
	ModificationTimes bool `json:"modification_times"`
	// AccessTimes reports whether inodes carry an access time (di_atime).
	// Always true as a format matter. It says nothing about whether the volume
	// was mounted in a way that updates it - noatime and relatime both leave
	// the field present and stale, which is a fact about the file rather than
	// about the format. Format constant.
	AccessTimes bool `json:"access_times"`
	// MetadataChangeTimes reports whether inodes carry an inode change time
	// (di_ctime). Always true. Format constant.
	MetadataChangeTimes bool `json:"metadata_change_times"`
	// SubSecondTimestamps reports whether timestamps resolve below one second.
	// Always true: XFS records nanoseconds on v4 and v5 alike, whether in the
	// legacy seconds/nanoseconds pair or in the bigtime encoding. Format
	// constant; see BigTimestamps for which encoding this volume uses.
	SubSecondTimestamps bool `json:"sub_second_timestamps"`
	// TimezoneOffsets reports whether a timestamp carries a UTC offset. Always
	// false: every XFS timestamp is UTC, and the local time it was written in
	// is not recoverable from the volume. Format constant.
	TimezoneOffsets bool `json:"timezone_offsets"`

	// POSIXPermissions reports whether inodes carry a mode, owner and group.
	// Always true. Format constant.
	POSIXPermissions bool `json:"posix_permissions"`
	// HardLinks reports whether several directory entries may name one inode.
	// Always true. Format constant.
	HardLinks bool `json:"hard_links"`
	// SymbolicLinks reports whether the format has symbolic links. Always true.
	// Format constant.
	SymbolicLinks bool `json:"symbolic_links"`
	// ExtendedAttributes reports whether inodes may carry named attributes.
	// Always true: the attribute fork is part of the inode on both v4 and v5.
	// Format constant.
	ExtendedAttributes bool `json:"extended_attributes"`
	// SparseFiles reports whether a file may have unallocated holes. Always
	// true: a gap in the extent list is a hole on both v4 and v5. Format
	// constant.
	SparseFiles bool `json:"sparse_files"`
	// Compression reports whether the format compresses file data. Always
	// false: XFS has no transparent compression, so a file's bytes on the
	// medium are its bytes. Format constant.
	Compression bool `json:"compression"`
	// Journaled reports whether this volume's changes are recorded in a log
	// that this image contains.
	//
	// Volume state, and the one common field that can be false on a perfectly
	// ordinary XFS filesystem: it is false when sb_logstart is zero, meaning
	// the log lives on a separate device that this image does not include. The
	// filesystem is still journaled; its journal is simply not here, and
	// [Volume.LogRecords] will return [ErrLogNotPresent].
	Journaled bool `json:"journaled"`

	// FormatVersion is the on-disk format this volume is: 4 or 5. It is what
	// most of the fields above and below are decided by, reported alongside
	// them so a consumer can see why they came out as they did.
	FormatVersion uint8 `json:"format_version"`
	// MetadataChecksums reports whether metadata blocks carry a CRC32c that
	// this package can verify. Volume state: v5 only.
	MetadataChecksums bool `json:"metadata_checksums"`
	// DirectoryEntryFileTypes reports whether a directory entry carries an
	// ftype byte, so an entry's kind is known without reading its inode.
	// Volume state: always set on v5, and on v4 only when the ftype bit is set
	// in sb_features2.
	DirectoryEntryFileTypes bool `json:"directory_entry_file_types"`
	// BigTimestamps reports whether this volume uses the 64-bit bigtime
	// timestamp encoding. Volume state, from sb_features_incompat. It decides
	// whether timestamps past 2038 are representable, not whether sub-second
	// resolution exists.
	BigTimestamps bool `json:"big_timestamps"`
	// LargeExtentCounts reports whether inodes use the 64-bit nrext64 extent
	// counters. Volume state, from sb_features_incompat.
	LargeExtentCounts bool `json:"large_extent_counts"`
	// SparseInodes reports whether inode chunks may be sparsely allocated,
	// which changes the inode b-tree record layout. Volume state, from
	// sb_features_incompat.
	SparseInodes bool `json:"sparse_inodes"`
	// SeparateMetadataUUID reports whether metadata headers are stamped with
	// sb_meta_uuid rather than sb_uuid, which is the case on a filesystem whose
	// UUID was reassigned after it was made. Volume state, from
	// sb_features_incompat.
	SeparateMetadataUUID bool `json:"separate_metadata_uuid"`
	// Reflink reports whether data extents may be shared between files.
	//
	// Volume state, from sb_features_ro_compat. It matters to anything mapping
	// a block back to the file that owns it: with reflink enabled a block may
	// belong to several files at once, so "which file is at this offset" stops
	// having a single answer.
	Reflink bool `json:"reflink"`
	// FreeInodeBtree reports whether the filesystem keeps a free-inode b-tree.
	// Volume state, from sb_features_ro_compat.
	FreeInodeBtree bool `json:"free_inode_btree"`
	// ReverseMapping reports whether the filesystem keeps a reverse-mapping
	// b-tree, which maps a block back to its owner. Volume state, from
	// sb_features_ro_compat.
	//
	// This package does not read that b-tree; the field says the structure is
	// present on the medium, which is what makes it worth examining.
	ReverseMapping bool `json:"reverse_mapping"`
	// NeedsRepair reports that the filesystem was marked as needing repair and
	// was not cleanly shut down. Volume state, from sb_features_incompat.
	NeedsRepair bool `json:"needs_repair"`
}

// Capabilities reports what this volume's format can record.
//
// The values are read from this volume's superblock, so a v4 image and a v5
// image do not report the same thing. See [Capabilities] for what each field
// means and which of them are format constants rather than volume state.
//
// It is cheap: the superblock is already parsed, so this reads no disk. On a
// volume whose superblock could not be parsed it reports the format constants
// and leaves every volume-dependent field false.
func (v *Volume) Capabilities() Capabilities {
	capabilities := Capabilities{
		// Format constants. True for every XFS filesystem there is.
		UnicodeNames:        false,
		CaseSensitive:       true,
		ModificationTimes:   true,
		AccessTimes:         true,
		MetadataChangeTimes: true,
		SubSecondTimestamps: true,
		TimezoneOffsets:     false,
		POSIXPermissions:    true,
		HardLinks:           true,
		SymbolicLinks:       true,
		ExtendedAttributes:  true,
		SparseFiles:         true,
		Compression:         false,
	}

	if v == nil || v.sb == nil {
		return capabilities
	}
	sb := *v.sb

	capabilities.FormatVersion = sb.FormatVersion
	capabilities.CreationTimes = sb.FormatVersion == 5
	capabilities.MetadataChecksums = sb.FormatVersion == 5
	capabilities.Journaled = sb.HasInternalLog()
	capabilities.DirectoryEntryFileTypes =
		directoryHasFileType(sb.FormatVersion, sb.SecondaryFeatureFlags)
	capabilities.BigTimestamps = sb.HasBigTimestamps()
	capabilities.LargeExtentCounts = sb.HasLargeExtentCounts()
	capabilities.SparseInodes = sb.HasSparseInodes()
	capabilities.SeparateMetadataUUID = sb.HasMetaUUID()
	capabilities.Reflink = sb.HasReflink()
	capabilities.FreeInodeBtree = sb.HasFreeInodeBtree()
	capabilities.ReverseMapping = sb.HasReverseMapping()
	capabilities.NeedsRepair = sb.NeedsRepair()

	return capabilities
}
