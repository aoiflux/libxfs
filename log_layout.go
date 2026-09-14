package libxfs

// On-disk layout of the XFS log (XLOG).
//
// Every numeric offset the log parser uses lives here, for the same reason the
// rest of the format's offsets live in format_layout.go: a magic number buried
// in a parser is a magic number nobody can check against the specification.
//
// # The three layers
//
// A log is a circular array of fixed-size *records*. Each record has a
// 512-byte header followed by a payload, and the payload holds a run of
// *operations*, each with its own 12-byte header. Operations belonging to one
// transaction share a transaction id and may span records; reassembled, they
// give a transaction header followed by *items* — the buffers, inodes and
// extents the transaction touched.
//
// # Byte order is not uniform
//
// Record headers and operation headers are big-endian, like the rest of XFS.
// Log *item* formats are not: the kernel writes those structures in its own
// CPU byte order, because a log must be empty before a filesystem moves
// between machines of different endianness. So item decoding detects the order
// from the type field rather than assuming one. xfs_icreate_log is the
// exception that proves the rule — its body is explicitly big-endian even
// though its two-field header is not.

// Log record framing.
const (
	// xlogRecordMagic is h_magicno, 0xFEEDbabe.
	xlogRecordMagic uint32 = 0xFEEDBABE

	// xlogVersion1 has no h_fmt, h_fs_uuid or h_size. xlogVersion2 added them
	// along with the extension headers that carry cycle data for records
	// larger than one cycle block.
	xlogVersion1 uint32 = 1
	xlogVersion2 uint32 = 2

	// xlogHeaderSize is what a record header occupies on disk: one basic
	// block, even though the structure itself is shorter.
	xlogHeaderSize = diskBlockSize
	// xlogHeaderStructSize is sizeof(xlog_rec_header), the span the record
	// checksum covers.
	//
	// The fields stop at 324: h_size is the last one, a uint32 at 320. The
	// structure does not, because h_lsn and h_tail_lsn are 64-bit and so align
	// it to eight, which pads it out to 328. The checksum is seeded with
	// sizeof(), so those four padding bytes -- zero on every image, but part of
	// the span -- are covered too, and stopping at 324 gives a plausible wrong
	// answer for every record on a real filesystem.
	xlogHeaderStructSize = 328

	// xlogHeaderCycleSize is how much payload one header's worth of cycle data
	// describes. A record longer than this carries extension headers.
	xlogHeaderCycleSize = 32 * 1024
	// xlogCycleDataEntries is how many basic blocks that covers, and therefore
	// the length of h_cycle_data.
	xlogCycleDataEntries = xlogHeaderCycleSize / diskBlockSize
)

// xlog_rec_header field offsets.
const (
	xlogOffsetMagic     = 0
	xlogOffsetCycle     = 4
	xlogOffsetVersion   = 8
	xlogOffsetLength    = 12
	xlogOffsetLSN       = 16
	xlogOffsetTailLSN   = 24
	xlogOffsetChecksum  = 32
	xlogOffsetPrevBlock = 36
	xlogOffsetNumLogOps = 40
	xlogOffsetCycleData = 44
	xlogOffsetFormat    = 300
	xlogOffsetUUID      = 304
	xlogOffsetSize      = 320
)

// xlog_rec_ext_header field offsets, within an extension header's own basic
// block.
const (
	xlogExtOffsetCycle     = 0
	xlogExtOffsetCycleData = 4
	// xlogExtHeaderStructSize is sizeof(xlog_rec_ext_header), the span the
	// record checksum covers for each extension header.
	xlogExtHeaderStructSize = 4 + xlogCycleDataEntries*4
)

// xlog_op_header: the framing around one region of one transaction.
const (
	xlogOpHeaderSize      = 12
	xlogOpOffsetTID       = 0
	xlogOpOffsetLength    = 4
	xlogOpOffsetClientID  = 8
	xlogOpOffsetFlags     = 9
	xlogOpOffsetReserved2 = 10
)

// Operation flags (oh_flags).
const (
	// LogOpStartTransaction marks the region carrying a transaction header.
	LogOpStartTransaction uint8 = 0x01
	// LogOpCommitTransaction marks the last region of a committed
	// transaction. A transaction without one was in flight when the image was
	// captured and was never made durable.
	LogOpCommitTransaction uint8 = 0x02
	// LogOpContinueTransaction marks a region that runs on into the next
	// record.
	LogOpContinueTransaction uint8 = 0x04
	// LogOpWasContinued marks the region that continues a previous one.
	LogOpWasContinued uint8 = 0x08
	// LogOpEndTransaction marks the end of a multi-record transaction.
	LogOpEndTransaction uint8 = 0x10
	// LogOpUnmountTransaction marks the record the kernel writes when a
	// filesystem is unmounted cleanly. Its presence at the head of the log is
	// direct evidence that the image was not captured from a running system.
	LogOpUnmountTransaction uint8 = 0x20
)

// Operation client ids (oh_clientid), which say what wrote the region.
const (
	// LogClientTransaction is XFS_TRANSACTION, ordinary filesystem work.
	LogClientTransaction uint8 = 0x69
	// LogClientVolume is XFS_VOLUME.
	LogClientVolume uint8 = 0x02
	// LogClientLog is XFS_LOG, the log's own bookkeeping, including unmount
	// records.
	LogClientLog uint8 = 0xaa
)

// xfs_trans_header.
const (
	// xlogTransactionMagic is th_magic, 0x5452414e, which is "TRAN".
	xlogTransactionMagic uint32 = 0x5452414E

	xlogTransHeaderSize      = 16
	xlogTransOffsetMagic     = 0
	xlogTransOffsetType      = 4
	xlogTransOffsetTID       = 8
	xlogTransOffsetNumItems  = 12
	xlogUnmountTransactionID = 0
)

// Log item types (XFS_LI_*). These identify the format structure at the start
// of an item's first region, and are what the byte-order detection keys on.
const (
	LogItemEFI      uint16 = 0x1236
	LogItemEFD      uint16 = 0x1237
	LogItemIUnlink  uint16 = 0x1238
	LogItemInode    uint16 = 0x123b
	LogItemBuffer   uint16 = 0x123c
	LogItemDquot    uint16 = 0x123d
	LogItemQuotaOff uint16 = 0x123e
	LogItemICreate  uint16 = 0x123f
	LogItemRUI      uint16 = 0x1240
	LogItemRUD      uint16 = 0x1241
	LogItemCUI      uint16 = 0x1242
	LogItemCUD      uint16 = 0x1243
	LogItemBUI      uint16 = 0x1244
	LogItemBUD      uint16 = 0x1245
	LogItemAttrI    uint16 = 0x1246
	LogItemAttrD    uint16 = 0x1247
	LogItemXMI      uint16 = 0x1248
	LogItemXMD      uint16 = 0x1249

	// logItemTypeMin and logItemTypeMax bound the range above. A value inside
	// it is what tells the decoder it guessed the byte order right.
	logItemTypeMin = LogItemEFI
	logItemTypeMax = LogItemXMD
)

// xfs_buf_log_format: the item that names changed disk blocks.
const (
	xlogBufOffsetType    = 0
	xlogBufOffsetSize    = 2
	xlogBufOffsetFlags   = 4
	xlogBufOffsetLength  = 6
	xlogBufOffsetBlockNo = 8
	xlogBufOffsetMapSize = 16
	xlogBufFormatMinSize = 20
)

// xfs_inode_log_format, the 64-bit layout.
const (
	xlogInodeOffsetType         = 0
	xlogInodeOffsetSize         = 2
	xlogInodeOffsetFields       = 4
	xlogInodeOffsetAttrSize     = 8
	xlogInodeOffsetDataSize     = 10
	xlogInodeOffsetInodeNumber  = 16
	xlogInodeOffsetBlockNo      = 40
	xlogInodeOffsetLength       = 48
	xlogInodeOffsetBufferOffset = 52
	xlogInodeFormatSize         = 56
)

// xfs_icreate_log. Everything from icl_ag on is big-endian regardless of the
// host that wrote it.
const (
	xlogICreateOffsetType       = 0
	xlogICreateOffsetSize       = 2
	xlogICreateOffsetGroup      = 4
	xlogICreateOffsetGroupBlock = 8
	xlogICreateOffsetCount      = 12
	xlogICreateOffsetInodeSize  = 16
	xlogICreateOffsetLength     = 20
	xlogICreateOffsetGeneration = 24
	xlogICreateFormatSize       = 28
)

// xfs_efi_log_format and xfs_efd_log_format. Both are followed by an array of
// xfs_extent_t, which is an 8-byte start block and a 4-byte length padded to
// 16 bytes.
const (
	xlogExtentFreeOffsetType     = 0
	xlogExtentFreeOffsetSize     = 2
	xlogExtentFreeOffsetCount    = 4
	xlogExtentFreeOffsetID       = 8
	xlogExtentFreeOffsetExtents  = 16
	xlogExtentFreeExtentSize     = 16
	xlogExtentOffsetStartBlock   = 0
	xlogExtentOffsetBlockCount   = 8
	xlogExtentFreeFormatMinSize  = 16
	xlogExtentFreeDoneOffsetSize = 2
)

// xfs_dq_logformat.
const (
	xlogDquotOffsetType         = 0
	xlogDquotOffsetSize         = 2
	xlogDquotOffsetID           = 4
	xlogDquotOffsetBlockNo      = 8
	xlogDquotOffsetLength       = 16
	xlogDquotOffsetBufferOffset = 20
	xlogDquotFormatSize         = 24
)

// Log feature bits (sb_features_log_incompat).
const (
	// FeatureLogIncompatExtendedAttributes marks a log that may carry
	// extended-attribute intent items.
	FeatureLogIncompatExtendedAttributes uint32 = 1 << 0
)

// knownFeaturesLogIncompat is the set of log features this parser understands.
// A log carrying anything outside it is framed in a way that cannot be read
// correctly, so it is refused rather than guessed at — the same policy the
// superblock applies to sb_features_incompat.
const knownFeaturesLogIncompat = FeatureLogIncompatExtendedAttributes

// Work bounds for log scanning.
//
// None of these is a format limit. They stop a crafted or damaged log from
// turning a scan into unbounded work, and sit far above anything a real
// filesystem produces: the largest log XFS supports is 2 GiB, an in-core log
// buffer tops out at 256 KiB, and a transaction holds tens of items rather
// than thousands.
const (
	maxLogRecords = 1 << 22

	// maxLogRecordPayloadBytes is the one real format limit here:
	// XLOG_MAX_RECORD_BSIZE, the largest in-core log buffer XFS will use, and
	// therefore the most h_len can legitimately be. Honouring it matters for
	// more than tidiness — h_len is read straight off the disk and sizes an
	// allocation, so a generous bound lets a few bytes of crafted header ask
	// for hundreds of megabytes per record.
	maxLogRecordPayloadBytes = 256 * 1024

	maxLogOperationsPerRecord = 1 << 20
	maxLogItemsPerTransaction = 1 << 16

	// maxOpenLogTransactions bounds transactions that have started and not yet
	// committed, which is a much smaller number than the transactions a log
	// holds in total: real ones commit and drain away, and XFS's own log
	// reservation keeps only hundreds in flight at once. A crafted record can
	// otherwise open one per operation header, each with its own accumulator.
	maxOpenLogTransactions = 1 << 14

	// maxLogScanBlocks bounds the walk itself rather than its result. A record
	// cap cannot bound a scan that finds no records, and sb_logblocks is
	// attacker controlled, so the number of basic blocks examined is limited
	// directly. The largest log XFS supports is 2 GiB, which is 1<<22 basic
	// blocks; this sits an order of magnitude above that.
	maxLogScanBlocks = 1 << 26

	// maxLogScanReadFailures is how many consecutive unreadable blocks a scan
	// tolerates before concluding the log region is not in the image rather
	// than that it crossed a damaged patch. Real damage is localised.
	maxLogScanReadFailures = 8
)
