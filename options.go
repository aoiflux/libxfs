package libxfs

import (
	"fmt"
	"io"
	"os"
)

// Open-time configuration, and the coordinate system every offset is reported
// in.
//
// # Why a base offset exists
//
// A filesystem rarely sits alone in a file. It is usually one partition of a
// disk image, and a caller reaching it through an [io.SectionReader] scoped to
// that partition gets a reader whose offset 0 is the volume's first byte. That
// works for reading, but it makes every offset this library reports
// partition-relative, while anything describing the same bytes at the image
// level - a changed-range list from a snapshot or checkpoint, a partition
// table, another tool's output - is image-absolute. Intersecting the two
// produces a confident wrong answer rather than an error, which is the failure
// mode [Options.BaseOffset] exists to remove.
//
// # The two coordinate systems
//
// Internally the library works in volume-relative bytes, because that is the
// space the filesystem describes itself in and the space its own bounds are
// expressed in: a block number resolves against sb_agblocks, and the log is
// clamped against sb_dblocks. BaseOffset is applied in exactly two places -
// once on the way down to the backing reader, and once on the way out to a
// caller - so an offset this package hands back is always in the caller's
// coordinate system and an offset it uses internally is always in the
// filesystem's.
//
// One deliberate exception: the offsets inside error messages and inside
// [ParseError] and [IOError] are volume-relative. They are diagnostics about a
// structure's position within the filesystem, not evidence about a position
// within an image.

// Options configures how a volume is opened.
//
// The zero value reproduces the behaviour of [Open] exactly, so passing
// Options{} is never different from not passing options at all.
type Options struct {
	// BaseOffset is the byte offset at which the volume begins inside the
	// reader.
	//
	// Leave it 0 when the reader covers exactly the volume and nothing else: a
	// file holding only the filesystem, or an [io.SectionReader] already scoped
	// to the partition. Reported offsets are then volume-relative, which is
	// what they have always been.
	//
	// Set it to the partition's start when the reader covers a larger image -
	// a whole disk, a decoded virtual disk - and offset 0 in that reader is not
	// the volume's first byte. Every byte offset the library reports then
	// includes it, which is what makes those offsets directly comparable with
	// ranges expressed against the same image.
	//
	// Both arrangements are correct; what matters is that the offsets coming
	// out are in the same space as whatever they will be compared against.
	// Reading BaseOffset bytes into the reader and handing that section a zero
	// BaseOffset reads the same filesystem and reports the other coordinate
	// system.
	//
	// It must not be negative.
	BaseOffset int64
}

// OpenWithOptions parses an XFS volume from a random-access reader, with
// open-time configuration.
//
// It is [Open] plus [Options]; see that type for what the options mean. The
// reader is not closed by [Volume.Close]; the caller retains ownership.
//
// The returned Volume is safe for concurrent use.
func OpenWithOptions(reader io.ReaderAt, options Options) (*Volume, error) {
	if reader == nil {
		return nil, wrapVolumeError("open", ErrNilReader)
	}
	if options.BaseOffset < 0 {
		return nil, wrapVolumeError("open", fmt.Errorf(
			"%w: BaseOffset is %d, but a base offset is a position inside the reader "+
				"and cannot be negative", ErrInvalidOption, options.BaseOffset))
	}

	v := &Volume{
		reader:     reader,
		baseOffset: options.BaseOffset,
		inodeCache: make(map[uint64]*Inode),
	}

	if err := v.parseAllocationGroups(); err != nil {
		return nil, wrapVolumeError("open", err)
	}
	return v, nil
}

// OpenVolumeFromPathWithOptions opens an XFS volume from a filesystem path,
// with open-time configuration.
//
// It is [OpenVolumeFromPath] plus [Options], and is the call to use for a
// filesystem embedded in a larger image on disk: point it at the image and set
// [Options.BaseOffset] to where the partition begins.
//
// The returned volume owns the underlying file handle, and [Volume.Close] will
// close it.
func OpenVolumeFromPathWithOptions(path string, options Options) (*Volume, error) {
	if path == "" {
		return nil, wrapParseError(0, "path", ErrInvalidPath)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, wrapIOError("open", 0, 0, err)
	}

	volume, err := OpenWithOptions(file, options)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	volume.sourceCloser = file
	return volume, nil
}

// BaseOffset returns the offset this volume was opened with.
//
// It is what every byte offset the volume reports has already had added to it,
// so subtracting it converts a reported offset back to a volume-relative one.
func (v *Volume) BaseOffset() int64 {
	if v == nil {
		return 0
	}
	return v.baseOffset
}

// absoluteOffset moves a volume-relative byte offset into the caller's
// coordinate system.
//
// This is the reporting boundary: every byte offset that leaves this package
// passes through it, and nothing internal does. Applying it to an offset that
// is then used for a read would double-count the base, so the two directions
// are kept strictly apart - reads go through [Volume.readAt], which applies the
// base itself.
//
// Call it only where the offset is known to be a real location. Several
// reported offsets use zero to mean "there is no location to report" - a hole
// has none, and neither does a block number that failed to resolve - and those
// must stay zero rather than become a location at the base. Every call site
// here sits inside a branch that has already established the offset is real.
//
// The addition cannot overflow: both operands came from an int64, so their sum
// fits in a uint64 with a bit to spare.
func (v *Volume) absoluteOffset(volumeRelative uint64) uint64 {
	if v == nil || v.baseOffset <= 0 {
		return volumeRelative
	}
	return volumeRelative + uint64(v.baseOffset)
}
