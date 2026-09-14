package libxfs

import "io"

// InodeReader reads one inode's data fork as an [io.ReaderAt].
//
// It is safe for concurrent use: the volume beneath it is, and the inode it
// holds is never written to after it is opened. A reader keeps no position of
// its own, so parallel ReadAt calls on the same reader do not interfere.
//
// It does not own the volume. Closing the volume makes every reader over it
// fail with [ErrVolumeClosed]; readers themselves need no closing.
type InodeReader struct {
	volume      *Volume
	inode       *Inode
	inodeNumber uint64
}

// OpenInodeReader returns an [io.ReaderAt] over an inode's data fork.
//
// This is the bridge to anything that reads from an io.ReaderAt — an archive
// reader, a hasher, a format parser — without first copying the file into
// memory the way [Volume.ReadFileData] does.
//
// For a sequential or seekable view, wrap it:
//
//	reader, err := volume.OpenInodeReader(inodeNumber)
//	if err != nil {
//		return err
//	}
//	inode, err := volume.OpenInode(inodeNumber)
//	if err != nil {
//		return err
//	}
//	section := io.NewSectionReader(reader, 0, int64(inode.Size))
//
// The concrete type is [*InodeReader], so a caller that wants the size without
// opening the inode a second time can assert for it.
//
// Holes and unwritten extents read back as zeros, which is what they are; use
// [Volume.DataRuns] to find out which parts of a file are backed by blocks.
func (v *Volume) OpenInodeReader(inodeNumber uint64) (io.ReaderAt, error) {
	if v.IsClosed() {
		return nil, ErrVolumeClosed
	}
	inode, err := v.OpenInode(inodeNumber)
	if err != nil {
		return nil, err
	}
	return &InodeReader{volume: v, inode: inode, inodeNumber: inodeNumber}, nil
}

// OpenInodeReaderByPath resolves a path and opens a reader over it.
func (v *Volume) OpenInodeReaderByPath(path string) (io.ReaderAt, error) {
	inodeNumber, err := v.ResolveInodeByPath(path)
	if err != nil {
		return nil, err
	}
	return v.OpenInodeReader(inodeNumber)
}

// ReadAt implements [io.ReaderAt].
//
// It returns [io.EOF] whenever it reads fewer bytes than were asked for,
// including a read that starts at or past the end of the file, as the interface
// requires. p is not retained.
//
// It returns [ErrVolumeClosed] once the volume is closed. The check is explicit
// rather than left to the first disk access, because a read served entirely
// from a hole or from inline data never reaches the disk and would otherwise
// keep succeeding after the volume it came from was gone.
func (r *InodeReader) ReadAt(p []byte, off int64) (int, error) {
	if r == nil || r.volume == nil || r.inode == nil {
		return 0, wrapParseError(off, "inode_reader", ErrInvalidInode)
	}
	if r.volume.IsClosed() {
		return 0, ErrVolumeClosed
	}
	return r.volume.readInodeData(r.inode, p, off)
}

// Size returns the file's length in bytes, as di_size records it.
func (r *InodeReader) Size() int64 {
	if r == nil || r.inode == nil {
		return 0
	}
	return int64(r.inode.Size)
}

// InodeNumber returns the inode this reader was opened on.
func (r *InodeReader) InodeNumber() uint64 {
	if r == nil {
		return 0
	}
	return r.inodeNumber
}
