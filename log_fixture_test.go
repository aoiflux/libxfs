package libxfs

import (
	"encoding/binary"
	"hash/crc32"
	"testing"
)

// Synthetic XFS log builder.
//
// Offsets, magics and sizes here are written out from the on-disk definitions
// in xfs_log_format.h rather than taken from log_layout.go. If both sides
// shared a constant, a wrong offset in the parser would be mirrored by the
// fixture and the test would pass against a parser that cannot read a real log.
//
// The builder is the write side of the format, which means it has to do the
// cycle stuffing and the checksum itself — the two things a reader is most
// likely to get wrong.

const (
	fixtureBasicBlock     = 512
	fixtureLogMagic       = uint32(0xFEEDBABE)
	fixtureLogVersion2    = uint32(2)
	fixtureCycleBlockSize = 32 * 1024
	fixtureCycleEntries   = fixtureCycleBlockSize / fixtureBasicBlock

	// xlog_rec_header field offsets.
	fixtureLogOffMagic     = 0
	fixtureLogOffCycle     = 4
	fixtureLogOffVersion   = 8
	fixtureLogOffLength    = 12
	fixtureLogOffLSN       = 16
	fixtureLogOffTailLSN   = 24
	fixtureLogOffCRC       = 32
	fixtureLogOffPrevBlock = 36
	fixtureLogOffNumOps    = 40
	fixtureLogOffCycleData = 44
	fixtureLogOffFormat    = 300
	fixtureLogOffUUID      = 304
	fixtureLogOffSize      = 320
	// The last field ends at 324; the structure ends at 328, because the two
	// 64-bit LSN fields align it to eight and it is padded out to match. The
	// kernel seeds the record checksum with sizeof(), so the padding counts.
	// This fixture said 324 for as long as the parser did, and the two agreed
	// with each other on every synthetic image while disagreeing with every
	// record mkfs.xfs has ever written.
	fixtureLogHeaderStruct = 328

	// xlog_rec_ext_header field offsets.
	fixtureLogExtOffCycleData = 4
	fixtureLogExtHeaderStruct = 4 + fixtureCycleEntries*4

	// xlog_op_header.
	fixtureOpHeaderSize = 12

	// Operation flags, client ids and the transaction header magic.
	fixtureOpStart    = uint8(0x01)
	fixtureOpCommit   = uint8(0x02)
	fixtureOpContinue = uint8(0x04)
	fixtureOpWasCont  = uint8(0x08)
	fixtureOpUnmount  = uint8(0x20)

	fixtureClientTransaction = uint8(0x69)
	fixtureClientLog         = uint8(0xaa)

	fixtureTransMagic = uint32(0x5452414E) // "TRAN"

	// Item types.
	fixtureItemEFI     = uint16(0x1236)
	fixtureItemInode   = uint16(0x123b)
	fixtureItemBuffer  = uint16(0x123c)
	fixtureItemICreate = uint16(0x123f)

	// Where the log sits in the fixture image, matching sb_logstart, which
	// newFixtureImage already writes as block 32.
	fixtureLogStartBlock = 32
	fixtureLogBlocks     = 64
)

// fixtureLogOperation is one region of one transaction.
type fixtureLogOperation struct {
	transactionID uint32
	clientID      uint8
	flags         uint8
	payload       []byte
}

// fixtureLogRecord is one xlog record to be written.
type fixtureLogRecord struct {
	cycle      uint32
	lsnBlock   uint32
	tailCycle  uint32
	tailBlock  uint32
	sizeBytes  uint32
	operations []fixtureLogOperation
	// corruptPayloadByte, when non-negative, flips one payload byte after the
	// checksum has been computed, so the record is exactly as damaged as a torn
	// write leaves it.
	corruptPayloadByte int
}

// enableLog points the image's superblock at a log region and returns the byte
// offset it starts at.
func (f *fixtureImage) enableLog() uint64 {
	binary.BigEndian.PutUint64(f.data[48:56], fixtureLogStartBlock)
	binary.BigEndian.PutUint32(f.data[96:100], fixtureLogBlocks)

	// Keep block allocation away from the log region.
	if f.nextBlock < fixtureLogStartBlock+fixtureLogBlocks {
		f.nextBlock = fixtureLogStartBlock + fixtureLogBlocks
	}
	return fixtureLogStartBlock * uint64(f.blockSize)
}

// setLogFeaturesIncompat sets sb_features_log_incompat.
func (f *fixtureImage) setLogFeaturesIncompat(features uint32) {
	binary.BigEndian.PutUint32(f.data[220:224], features)
}

// writeLogRecord lays one record down at offset and returns the offset just
// past it.
func (f *fixtureImage) writeLogRecord(t testing.TB, offset uint64, record fixtureLogRecord) uint64 {
	t.Helper()

	if record.sizeBytes == 0 {
		record.sizeBytes = fixtureCycleBlockSize
	}

	payload := buildFixtureLogPayload(record.operations)
	length := uint32(len(payload))

	// The payload occupies whole basic blocks on disk.
	payloadBlocks := (int(length) + fixtureBasicBlock - 1) / fixtureBasicBlock
	stuffed := make([]byte, payloadBlocks*fixtureBasicBlock)
	copy(stuffed, payload)

	headerBlocks := 1
	if record.sizeBytes > fixtureCycleBlockSize {
		headerBlocks = int(record.sizeBytes) / fixtureCycleBlockSize
		if record.sizeBytes%fixtureCycleBlockSize != 0 {
			headerBlocks++
		}
	}

	header := make([]byte, fixtureBasicBlock)
	extensions := make([][]byte, headerBlocks-1)
	for i := range extensions {
		extensions[i] = make([]byte, fixtureBasicBlock)
		binary.BigEndian.PutUint32(extensions[i][0:4], record.cycle)
	}

	binary.BigEndian.PutUint32(header[fixtureLogOffMagic:], fixtureLogMagic)
	binary.BigEndian.PutUint32(header[fixtureLogOffCycle:], record.cycle)
	binary.BigEndian.PutUint32(header[fixtureLogOffVersion:], fixtureLogVersion2)
	binary.BigEndian.PutUint32(header[fixtureLogOffLength:], length)
	binary.BigEndian.PutUint64(header[fixtureLogOffLSN:],
		uint64(record.cycle)<<32|uint64(record.lsnBlock))
	binary.BigEndian.PutUint64(header[fixtureLogOffTailLSN:],
		uint64(record.tailCycle)<<32|uint64(record.tailBlock))
	binary.BigEndian.PutUint32(header[fixtureLogOffPrevBlock:], 0)
	binary.BigEndian.PutUint32(header[fixtureLogOffNumOps:], uint32(len(record.operations)))
	binary.BigEndian.PutUint32(header[fixtureLogOffFormat:], 1)
	binary.BigEndian.PutUint32(header[fixtureLogOffSize:], record.sizeBytes)

	// Cycle stuffing: the first word of every basic block of the payload is
	// replaced with the cycle number and the original saved in the header, so
	// that a block the disk never wrote can be told from one it did.
	for block := 0; block < payloadBlocks; block++ {
		at := block * fixtureBasicBlock
		saved := make([]byte, 4)
		copy(saved, stuffed[at:at+4])

		if block < fixtureCycleEntries {
			copy(header[fixtureLogOffCycleData+block*4:], saved)
		} else {
			which := block/fixtureCycleEntries - 1
			within := block % fixtureCycleEntries
			if which >= len(extensions) {
				t.Fatalf("fixture record needs more extension headers than h_size allows")
			}
			copy(extensions[which][fixtureLogExtOffCycleData+within*4:], saved)
		}
		binary.BigEndian.PutUint32(stuffed[at:at+4], record.cycle)
	}

	// The checksum covers the header with its own field zeroed, then the
	// extension headers, then the payload as written — stuffing included.
	//
	// How many extension headers it covers follows this record's own length,
	// not h_size: h_size decides how many blocks sit between the header and the
	// payload on disk, and a record shorter than the log buffer leaves some of
	// them out of its checksum entirely.
	table := crc32.MakeTable(crc32.Castagnoli)
	sum := crc32.Checksum(header[:fixtureLogHeaderStruct], table)
	covered := (int(length) + fixtureCycleBlockSize - 1) / fixtureCycleBlockSize
	for i := 1; i < covered && i-1 < len(extensions); i++ {
		sum = crc32.Update(sum, table, extensions[i-1][:fixtureLogExtHeaderStruct])
	}
	sum = crc32.Update(sum, table, stuffed[:length])
	binary.LittleEndian.PutUint32(header[fixtureLogOffCRC:], sum)

	if record.corruptPayloadByte >= 0 && record.corruptPayloadByte < len(stuffed) {
		stuffed[record.corruptPayloadByte] ^= 0xff
	}

	f.writeAt(offset, header)
	for i, extension := range extensions {
		f.writeAt(offset+uint64(1+i)*fixtureBasicBlock, extension)
	}
	f.writeAt(offset+uint64(headerBlocks)*fixtureBasicBlock, stuffed)

	return offset + uint64(headerBlocks+payloadBlocks)*fixtureBasicBlock
}

// writeClearedLogBlocks lays down the stamp mkfs.xfs writes across a fresh log:
// a well-formed record header in every basic block, carrying cycle zero, no
// payload and no checksum, so that the kernel's head-and-tail search reads
// something valid wherever it looks.
//
// These are the overwhelming majority of the blocks in any real log — a 64 MiB
// log holds over a hundred thousand of them — so a reader that mistakes them
// for records buries the handful of real ones and reports a checksum failure on
// each. It returns the offset just past the blocks it wrote.
func (f *fixtureImage) writeClearedLogBlocks(offset uint64, firstBlock, count uint32) uint64 {
	for i := uint32(0); i < count; i++ {
		header := make([]byte, fixtureBasicBlock)
		binary.BigEndian.PutUint32(header[fixtureLogOffMagic:], fixtureLogMagic)
		binary.BigEndian.PutUint32(header[fixtureLogOffCycle:], 0)
		binary.BigEndian.PutUint32(header[fixtureLogOffVersion:], fixtureLogVersion2)
		binary.BigEndian.PutUint32(header[fixtureLogOffLength:], 0)
		// The LSN carries cycle zero and the block's own number, which is what
		// makes it read as never written rather than as a torn record.
		binary.BigEndian.PutUint64(header[fixtureLogOffLSN:], uint64(firstBlock+i))
		f.writeAt(offset+uint64(i)*fixtureBasicBlock, header)
	}
	return offset + uint64(count)*fixtureBasicBlock
}

// buildFixtureLogPayload frames operations the way a record body holds them.
func buildFixtureLogPayload(operations []fixtureLogOperation) []byte {
	var payload []byte
	for _, operation := range operations {
		header := make([]byte, fixtureOpHeaderSize)
		binary.BigEndian.PutUint32(header[0:4], operation.transactionID)
		binary.BigEndian.PutUint32(header[4:8], uint32(len(operation.payload)))
		header[8] = operation.clientID
		header[9] = operation.flags
		payload = append(payload, header...)
		payload = append(payload, operation.payload...)
	}
	return payload
}

// fixtureTransactionHeader builds an xfs_trans_header in the given byte order.
func fixtureTransactionHeader(order binary.ByteOrder, transactionType uint32, transactionID uint32,
	itemCount uint32) []byte {

	header := make([]byte, 16)
	order.PutUint32(header[0:4], fixtureTransMagic)
	order.PutUint32(header[4:8], transactionType)
	order.PutUint32(header[8:12], transactionID)
	order.PutUint32(header[12:16], itemCount)
	return header
}

// fixtureBufferItem builds an xfs_buf_log_format naming a run of basic blocks.
func fixtureBufferItem(order binary.ByteOrder, blockNumber int64, blockCount uint16,
	regionCount uint16) []byte {

	item := make([]byte, 24)
	order.PutUint16(item[0:2], fixtureItemBuffer)
	order.PutUint16(item[2:4], regionCount)
	order.PutUint16(item[4:6], 0)
	order.PutUint16(item[6:8], blockCount)
	order.PutUint64(item[8:16], uint64(blockNumber))
	order.PutUint32(item[16:20], 1)
	order.PutUint32(item[20:24], 0xffffffff)
	return item
}

// fixtureInodeItem builds an xfs_inode_log_format.
func fixtureInodeItem(order binary.ByteOrder, inodeNumber uint64, blockNumber int64,
	blockCount int32, bufferOffset int32, regionCount uint16) []byte {

	item := make([]byte, 56)
	order.PutUint16(item[0:2], fixtureItemInode)
	order.PutUint16(item[2:4], regionCount)
	order.PutUint32(item[4:8], 0x0001)
	order.PutUint16(item[8:10], 0)
	order.PutUint16(item[10:12], 0)
	order.PutUint64(item[16:24], inodeNumber)
	order.PutUint64(item[40:48], uint64(blockNumber))
	order.PutUint32(item[48:52], uint32(blockCount))
	order.PutUint32(item[52:56], uint32(bufferOffset))
	return item
}

// fixtureICreateItem builds an xfs_icreate_log. Only its first two fields are
// written in host order; everything after them is big-endian by definition.
func fixtureICreateItem(order binary.ByteOrder, group, groupBlock, count, inodeSize,
	length, generation uint32) []byte {

	item := make([]byte, 28)
	order.PutUint16(item[0:2], fixtureItemICreate)
	order.PutUint16(item[2:4], 1)
	binary.BigEndian.PutUint32(item[4:8], group)
	binary.BigEndian.PutUint32(item[8:12], groupBlock)
	binary.BigEndian.PutUint32(item[12:16], count)
	binary.BigEndian.PutUint32(item[16:20], inodeSize)
	binary.BigEndian.PutUint32(item[20:24], length)
	binary.BigEndian.PutUint32(item[24:28], generation)
	return item
}

// fixtureExtentFreeItem builds an xfs_efi_log_format with its extent array.
func fixtureExtentFreeItem(order binary.ByteOrder, id uint64, extents [][2]uint64) []byte {
	item := make([]byte, 16+len(extents)*16)
	order.PutUint16(item[0:2], fixtureItemEFI)
	order.PutUint16(item[2:4], 1)
	order.PutUint32(item[4:8], uint32(len(extents)))
	order.PutUint64(item[8:16], id)
	for i, extent := range extents {
		at := 16 + i*16
		order.PutUint64(item[at:at+8], extent[0])
		order.PutUint32(item[at+8:at+12], uint32(extent[1]))
	}
	return item
}

// newLogFixture builds an image with an empty log region ready to be written.
func newLogFixture(t testing.TB) (*fixtureImage, uint64) {
	t.Helper()

	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	return image, image.enableLog()
}
