package libxfs

import (
	"encoding/binary"
	"fmt"
)

// Decoding the items inside a log transaction.
//
// An item is what a transaction actually changed: a disk buffer, an inode, a
// newly created inode chunk, an extent being freed. The first region of an item
// is a format structure naming the thing; the regions after it are the new
// contents, which this package records the extent of but does not interpret.
//
// # Byte order
//
// These structures are the one part of XFS that is not big-endian. The kernel
// writes them in its own CPU order, because a log has to be empty before a
// filesystem can move between machines that disagree — so nothing ever has to
// read a log it did not write. An image handed to a forensic tool is exactly
// the case the format did not plan for, so the order is detected rather than
// assumed: every item format begins with a type field from a small known set,
// and only one of the two readings of those two bytes can land inside it.

// LogItem is one thing a transaction changed.
//
// The typed field matching Type is populated where this package decodes that
// item; everything else is nil. Raw always holds the format region as it was
// read, so an item this package does not decode is still evidence.
type LogItem struct {
	Type     uint16 `json:"type"`
	TypeName string `json:"type_name"`
	// HostByteOrder names the byte order the item was written in: "little" or
	// "big". It is a property of the machine that wrote the log, not of the
	// filesystem, and is worth recording because it is not otherwise knowable.
	HostByteOrder string `json:"host_byte_order"`
	// RegionCount is the item's ilf_size: how many log regions it spans,
	// counting the format region itself.
	RegionCount uint16 `json:"region_count"`

	Buffer     *LogBufferItem     `json:"buffer,omitempty"`
	Inode      *LogInodeItem      `json:"inode,omitempty"`
	InodeChunk *LogInodeChunkItem `json:"inode_chunk,omitempty"`
	ExtentFree *LogExtentFreeItem `json:"extent_free,omitempty"`
	Dquot      *LogDquotItem      `json:"dquot,omitempty"`

	// Raw is the format region's bytes.
	Raw []byte `json:"-"`
	// DataBytes is how many bytes of new contents followed the format region.
	DataBytes int `json:"data_bytes"`

	Anomalies []ReportAnomaly `json:"anomalies,omitempty"`
}

// LogBufferItem is a changed disk buffer: the item that says which bytes of the
// volume a transaction rewrote.
//
// Unlike almost every other block number in XFS, blf_blkno is an absolute
// address in 512-byte units rather than a filesystem block number with an
// allocation group packed into it, so it converts to a byte offset by
// multiplication alone.
type LogBufferItem struct {
	BlockNumber int64  `json:"block_number"`
	BlockCount  uint16 `json:"block_count"`
	Flags       uint16 `json:"flags"`
	// StartOffset and EndOffset locate the buffer. They include
	// [Options.BaseOffset], like every other offset this package reports.
	StartOffset uint64 `json:"start_offset"`
	EndOffset   uint64 `json:"end_offset"`
	// DirtyMapWords is blf_map_size, the length of the bitmap saying which
	// chunks of the buffer were actually dirtied. The buffer is the unit this
	// package reports; the bitmap is preserved in LogItem.Raw.
	DirtyMapWords uint32 `json:"dirty_map_words"`
}

// LogInodeItem is a changed inode.
type LogInodeItem struct {
	InodeNumber uint64 `json:"inode_number"`
	// Fields is ilf_fields, a bitmap of which parts of the inode were logged.
	Fields uint32 `json:"fields"`
	// BlockNumber and BlockCount locate the inode buffer, in 512-byte units,
	// and BufferOffset is where in it this inode sits. The byte offsets derived
	// from them below include [Options.BaseOffset]; BlockNumber itself does
	// not, because it is a block number and not an offset.
	BlockNumber   int64  `json:"block_number"`
	BlockCount    int32  `json:"block_count"`
	BufferOffset  int32  `json:"buffer_offset"`
	DataForkSize  uint16 `json:"data_fork_size"`
	AttrForkSize  uint16 `json:"attribute_fork_size"`
	StartOffset   uint64 `json:"start_offset"`
	EndOffset     uint64 `json:"end_offset"`
	InodeLocation uint64 `json:"inode_location"`
}

// LogInodeChunkItem is a newly initialised run of inodes.
//
// It is the only log item that carries a generation number, which is what a
// whole chunk of inodes was stamped with when it was created. An inode whose
// generation matches a chunk creation logged after an earlier capture is a new
// file in a reused slot, not the old one modified.
type LogInodeChunkItem struct {
	AllocationGroup uint32 `json:"allocation_group"`
	GroupBlock      uint32 `json:"group_block"`
	InodeCount      uint32 `json:"inode_count"`
	InodeSize       uint32 `json:"inode_size"`
	BlockCount      uint32 `json:"block_count"`
	Generation      uint32 `json:"generation"`
}

// LogExtentFreeItem is an intent to free extents, or the record that it was
// done. The extents name blocks whose contents were still on the medium when
// the log was written.
type LogExtentFreeItem struct {
	// Intent is true for an EFI, false for the matching EFD.
	Intent bool   `json:"intent"`
	ID     uint64 `json:"id"`
	// ExtentCount is what the item claims. Extents holds what could actually
	// be decoded from the region, which is fewer when the region was cut short.
	ExtentCount uint32      `json:"extent_count"`
	Extents     []ByteRange `json:"extents,omitempty"`
}

// LogDquotItem is a changed quota record.
type LogDquotItem struct {
	ID           uint32 `json:"id"`
	BlockNumber  int64  `json:"block_number"`
	BlockCount   int32  `json:"block_count"`
	BufferOffset uint32 `json:"buffer_offset"`
}

// LogItemTypeName names a log item type, or renders the number when it is one
// this package does not know.
func LogItemTypeName(itemType uint16) string {
	switch itemType {
	case LogItemEFI:
		return "extent_free_intent"
	case LogItemEFD:
		return "extent_free_done"
	case LogItemIUnlink:
		return "inode_unlink"
	case LogItemInode:
		return "inode"
	case LogItemBuffer:
		return "buffer"
	case LogItemDquot:
		return "dquot"
	case LogItemQuotaOff:
		return "quota_off"
	case LogItemICreate:
		return "inode_create"
	case LogItemRUI:
		return "refcount_update_intent"
	case LogItemRUD:
		return "refcount_update_done"
	case LogItemCUI:
		return "copy_on_write_intent"
	case LogItemCUD:
		return "copy_on_write_done"
	case LogItemBUI:
		return "block_map_update_intent"
	case LogItemBUD:
		return "block_map_update_done"
	case LogItemAttrI:
		return "attribute_intent"
	case LogItemAttrD:
		return "attribute_done"
	case LogItemXMI:
		return "exchange_map_intent"
	case LogItemXMD:
		return "exchange_map_done"
	default:
		return fmt.Sprintf("unknown_0x%04x", itemType)
	}
}

// detectLogItemOrder reads an item's type field, working out the byte order it
// was written in.
//
// Only one reading of the two bytes can land inside the narrow range XFS
// assigns to item types, so the guess is not really a guess. An item whose type
// is outside the range under both readings is not an item format at all.
func detectLogItemOrder(data []byte) (binary.ByteOrder, uint16, bool) {
	if len(data) < 2 {
		return nil, 0, false
	}
	if itemType := binary.LittleEndian.Uint16(data); isKnownLogItemType(itemType) {
		return binary.LittleEndian, itemType, true
	}
	if itemType := binary.BigEndian.Uint16(data); isKnownLogItemType(itemType) {
		return binary.BigEndian, itemType, true
	}
	return nil, 0, false
}

func isKnownLogItemType(itemType uint16) bool {
	return itemType >= logItemTypeMin && itemType <= logItemTypeMax
}

func byteOrderName(order binary.ByteOrder) string {
	if order == binary.BigEndian {
		return "big"
	}
	return "little"
}

// parseLogItem decodes one item's format region.
//
// It never fails outright: an item whose type is unreadable or whose body is
// short is still reported, with an anomaly, because the fact that a transaction
// touched something is evidence even when what it touched cannot be named.
func (v *Volume) parseLogItem(region []byte) LogItem {
	item := LogItem{Raw: append([]byte(nil), region...)}

	order, itemType, ok := detectLogItemOrder(region)
	if !ok {
		item.TypeName = "unrecognised"
		item.Anomalies = append(item.Anomalies, ReportAnomaly{
			Code: "LOG_ITEM_TYPE_UNRECOGNISED", Severity: SeverityMedium,
			Message: "the first region of an item does not begin with a known item type " +
				"under either byte order",
		})
		return item
	}

	item.Type = itemType
	item.TypeName = LogItemTypeName(itemType)
	item.HostByteOrder = byteOrderName(order)
	if len(region) >= 4 {
		item.RegionCount = order.Uint16(region[2:4])
	}

	switch itemType {
	case LogItemBuffer:
		item.Buffer = v.parseLogBufferItem(region, order, &item)
	case LogItemInode:
		item.Inode = v.parseLogInodeItem(region, order, &item)
	case LogItemICreate:
		item.InodeChunk = parseLogInodeChunkItem(region, order, &item)
	case LogItemEFI, LogItemEFD:
		item.ExtentFree = v.parseLogExtentFreeItem(region, order, itemType == LogItemEFI, &item)
	case LogItemDquot, LogItemQuotaOff:
		item.Dquot = parseLogDquotItem(region, order, &item)
	}

	return item
}

// shortItem records that a format region ended before the structure it claims
// to be.
func shortItem(item *LogItem, want int, got int) {
	item.Anomalies = append(item.Anomalies, ReportAnomaly{
		Code: "LOG_ITEM_TRUNCATED", Severity: SeverityMedium,
		Message: fmt.Sprintf("%s item needs %d bytes, the region holds %d",
			item.TypeName, want, got),
	})
}

func (v *Volume) parseLogBufferItem(region []byte, order binary.ByteOrder, item *LogItem) *LogBufferItem {
	if len(region) < xlogBufFormatMinSize {
		shortItem(item, xlogBufFormatMinSize, len(region))
		return nil
	}

	buffer := &LogBufferItem{
		Flags:         order.Uint16(region[xlogBufOffsetFlags:]),
		BlockCount:    order.Uint16(region[xlogBufOffsetLength:]),
		BlockNumber:   int64(order.Uint64(region[xlogBufOffsetBlockNo:])),
		DirtyMapWords: order.Uint32(region[xlogBufOffsetMapSize:]),
	}

	// blf_blkno is already an absolute 512-byte address, so there is no
	// allocation group to unpack here. A negative one cannot address anything.
	if buffer.BlockNumber >= 0 {
		buffer.StartOffset = v.absoluteOffset(uint64(buffer.BlockNumber) * diskBlockSize)
		buffer.EndOffset = buffer.StartOffset + uint64(buffer.BlockCount)*diskBlockSize
	} else {
		item.Anomalies = append(item.Anomalies, ReportAnomaly{
			Code: "LOG_BUFFER_BLOCK_NEGATIVE", Severity: SeverityMedium,
			Message: fmt.Sprintf("buffer item names block %d", buffer.BlockNumber),
		})
	}
	return buffer
}

func (v *Volume) parseLogInodeItem(region []byte, order binary.ByteOrder, item *LogItem) *LogInodeItem {
	if len(region) < xlogInodeFormatSize {
		shortItem(item, xlogInodeFormatSize, len(region))
		return nil
	}

	inode := &LogInodeItem{
		Fields:       order.Uint32(region[xlogInodeOffsetFields:]),
		AttrForkSize: order.Uint16(region[xlogInodeOffsetAttrSize:]),
		DataForkSize: order.Uint16(region[xlogInodeOffsetDataSize:]),
		InodeNumber:  order.Uint64(region[xlogInodeOffsetInodeNumber:]),
		BlockNumber:  int64(order.Uint64(region[xlogInodeOffsetBlockNo:])),
		BlockCount:   int32(order.Uint32(region[xlogInodeOffsetLength:])),
		BufferOffset: int32(order.Uint32(region[xlogInodeOffsetBufferOffset:])),
	}

	if inode.BlockNumber >= 0 && inode.BlockCount >= 0 {
		inode.StartOffset = v.absoluteOffset(uint64(inode.BlockNumber) * diskBlockSize)
		inode.EndOffset = inode.StartOffset + uint64(inode.BlockCount)*diskBlockSize
		if inode.BufferOffset >= 0 {
			inode.InodeLocation = inode.StartOffset + uint64(inode.BufferOffset)
		}
	}
	return inode
}

// parseLogInodeChunkItem decodes xfs_icreate_log.
//
// Its body is explicitly big-endian, unlike every other item format, even
// though the two-field header it shares with them is not. The type and size
// therefore use the detected order and everything after them does not.
func parseLogInodeChunkItem(region []byte, order binary.ByteOrder, item *LogItem) *LogInodeChunkItem {
	if len(region) < xlogICreateFormatSize {
		shortItem(item, xlogICreateFormatSize, len(region))
		return nil
	}

	group, _ := readUint32BE(region, xlogICreateOffsetGroup)
	groupBlock, _ := readUint32BE(region, xlogICreateOffsetGroupBlock)
	count, _ := readUint32BE(region, xlogICreateOffsetCount)
	inodeSize, _ := readUint32BE(region, xlogICreateOffsetInodeSize)
	length, _ := readUint32BE(region, xlogICreateOffsetLength)
	generation, _ := readUint32BE(region, xlogICreateOffsetGeneration)

	return &LogInodeChunkItem{
		AllocationGroup: group,
		GroupBlock:      groupBlock,
		InodeCount:      count,
		InodeSize:       inodeSize,
		BlockCount:      length,
		Generation:      generation,
	}
}

func (v *Volume) parseLogExtentFreeItem(region []byte, order binary.ByteOrder, intent bool,
	item *LogItem) *LogExtentFreeItem {

	if len(region) < xlogExtentFreeFormatMinSize {
		shortItem(item, xlogExtentFreeFormatMinSize, len(region))
		return nil
	}

	extentFree := &LogExtentFreeItem{
		Intent:      intent,
		ExtentCount: order.Uint32(region[xlogExtentFreeOffsetCount:]),
		ID:          order.Uint64(region[xlogExtentFreeOffsetID:]),
	}

	available := (len(region) - xlogExtentFreeOffsetExtents) / xlogExtentFreeExtentSize
	if available < 0 {
		available = 0
	}
	decodable := int(extentFree.ExtentCount)
	if decodable > available {
		item.Anomalies = append(item.Anomalies, ReportAnomaly{
			Code: "LOG_EXTENT_LIST_TRUNCATED", Severity: SeverityMedium,
			Message: fmt.Sprintf("item claims %d extents, the region holds %d",
				extentFree.ExtentCount, available),
		})
		decodable = available
	}

	for i := 0; i < decodable; i++ {
		at := xlogExtentFreeOffsetExtents + i*xlogExtentFreeExtentSize
		startBlock := order.Uint64(region[at+xlogExtentOffsetStartBlock:])
		blockCount := order.Uint32(region[at+xlogExtentOffsetBlockCount:])

		byteRange := ByteRange{
			PhysicalBlockNumber: startBlock,
			NumberOfBlocks:      blockCount,
			LengthBytes:         uint64(blockCount) * uint64(v.ioh.blockSize),
		}
		// Unlike a buffer item's blkno, an extent start here is a filesystem
		// block number, so the allocation group packed into it has to come out.
		if offset, err := v.fileSystemBlockOffset(startBlock); err == nil {
			byteRange.StartOffset = v.absoluteOffset(uint64(offset))
			byteRange.EndOffset = byteRange.StartOffset + byteRange.LengthBytes
		} else {
			item.Anomalies = append(item.Anomalies, ReportAnomaly{
				Code: "EXTENT_OFFSET_UNRESOLVED", Severity: SeverityMedium,
				Message: err.Error(),
			})
		}
		extentFree.Extents = append(extentFree.Extents, byteRange)
	}

	return extentFree
}

func parseLogDquotItem(region []byte, order binary.ByteOrder, item *LogItem) *LogDquotItem {
	if len(region) < xlogDquotFormatSize {
		shortItem(item, xlogDquotFormatSize, len(region))
		return nil
	}

	return &LogDquotItem{
		ID:           order.Uint32(region[xlogDquotOffsetID:]),
		BlockNumber:  int64(order.Uint64(region[xlogDquotOffsetBlockNo:])),
		BlockCount:   int32(order.Uint32(region[xlogDquotOffsetLength:])),
		BufferOffset: order.Uint32(region[xlogDquotOffsetBufferOffset:]),
	}
}
