package libxfs

import (
	"bytes"
	"io"
	"sync"
	"testing"
)

// fixtureWithFileContent builds an image holding one file whose blocks are
// actually filled, so a reader can be compared byte for byte against
// ReadFileData.
//
// Layout: one written block, a hole, then another written block.
func fixtureWithFileContent(t *testing.T) (*fixtureImage, []byte) {
	t.Helper()

	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "payload.bin", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})

	const firstBlock = 40
	const thirdBlock = 42
	size := uint64(3 * fixtureBlockSize)

	image.addExtentFile(fixtureFirstInode, size, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: firstBlock, blockCount: 1},
		{logicalBlock: 2, physicalBlock: thirdBlock, blockCount: 1},
	})

	want := make([]byte, size)
	for i := 0; i < fixtureBlockSize; i++ {
		want[i] = byte(i%251) + 1
		want[2*fixtureBlockSize+i] = byte(i%241) + 3
	}
	image.writeAt(firstBlock*fixtureBlockSize, want[:fixtureBlockSize])
	image.writeAt(thirdBlock*fixtureBlockSize, want[2*fixtureBlockSize:])

	return image, want
}

func TestInodeReaderMatchesReadFileData(t *testing.T) {
	image, want := fixtureWithFileContent(t)
	volume := image.open(t)
	defer volume.Close()

	direct, err := volume.ReadFileData(fixtureFirstInode)
	if err != nil {
		t.Fatalf("ReadFileData failed: %v", err)
	}
	if !bytes.Equal(direct, want) {
		t.Fatal("the fixture did not read back what was written, so this test proves nothing")
	}

	reader, err := volume.OpenInodeReader(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInodeReader failed: %v", err)
	}

	section := io.NewSectionReader(reader, 0, int64(len(want)))
	got, err := io.ReadAll(section)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("reader returned %d bytes that differ from ReadFileData", len(got))
	}
}

// TestInodeReaderSatisfiesReaderAtContract checks the parts of io.ReaderAt that
// callers such as io.SectionReader and archive/zip depend on.
func TestInodeReaderSatisfiesReaderAtContract(t *testing.T) {
	image, want := fixtureWithFileContent(t)
	volume := image.open(t)
	defer volume.Close()

	reader, err := volume.OpenInodeReader(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInodeReader failed: %v", err)
	}

	// A full read in the middle of the file succeeds without an error.
	buf := make([]byte, 64)
	n, err := reader.ReadAt(buf, 100)
	if err != nil {
		t.Fatalf("mid-file ReadAt returned %v", err)
	}
	if n != len(buf) {
		t.Fatalf("mid-file ReadAt returned %d bytes, want %d", n, len(buf))
	}
	if !bytes.Equal(buf, want[100:164]) {
		t.Error("mid-file ReadAt returned the wrong bytes")
	}

	// A short read must say why it was short.
	buf = make([]byte, 128)
	n, err = reader.ReadAt(buf, int64(len(want))-32)
	if n != 32 {
		t.Errorf("tail ReadAt returned %d bytes, want 32", n)
	}
	if err != io.EOF {
		t.Errorf("tail ReadAt returned %v, want io.EOF", err)
	}

	// Reading at the end of the file yields nothing and io.EOF.
	if _, err := reader.ReadAt(buf, int64(len(want))); err != io.EOF {
		t.Errorf("ReadAt at EOF returned %v, want io.EOF", err)
	}

	// A negative offset is refused rather than wrapped.
	if _, err := reader.ReadAt(buf, -1); err == nil {
		t.Error("ReadAt accepted a negative offset")
	}

	// Reads do not affect one another: the same offset gives the same bytes
	// after an intervening read elsewhere.
	first := make([]byte, 16)
	if _, err := reader.ReadAt(first, 0); err != nil {
		t.Fatalf("ReadAt failed: %v", err)
	}
	if _, err := reader.ReadAt(make([]byte, 16), 2048); err != nil {
		t.Fatalf("ReadAt failed: %v", err)
	}
	second := make([]byte, 16)
	if _, err := reader.ReadAt(second, 0); err != nil {
		t.Fatalf("ReadAt failed: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Error("ReadAt is affected by an intervening read at another offset")
	}
}

// TestInodeReaderReadsHolesAsZeros checks that an unmapped range reads as what
// it is rather than as whatever is on the medium.
func TestInodeReaderReadsHolesAsZeros(t *testing.T) {
	image, _ := fixtureWithFileContent(t)
	volume := image.open(t)
	defer volume.Close()

	reader, err := volume.OpenInodeReader(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInodeReader failed: %v", err)
	}

	hole := make([]byte, fixtureBlockSize)
	if _, err := reader.ReadAt(hole, fixtureBlockSize); err != nil {
		t.Fatalf("ReadAt over the hole failed: %v", err)
	}
	for i, b := range hole {
		if b != 0 {
			t.Fatalf("hole byte %d = %d, want 0", i, b)
		}
	}
}

func TestInodeReaderExposesSizeAndInodeNumber(t *testing.T) {
	image, want := fixtureWithFileContent(t)
	volume := image.open(t)
	defer volume.Close()

	reader, err := volume.OpenInodeReader(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInodeReader failed: %v", err)
	}

	concrete, ok := reader.(*InodeReader)
	if !ok {
		t.Fatalf("OpenInodeReader returned %T, want *InodeReader", reader)
	}
	if concrete.Size() != int64(len(want)) {
		t.Errorf("Size = %d, want %d", concrete.Size(), len(want))
	}
	if concrete.InodeNumber() != fixtureFirstInode {
		t.Errorf("InodeNumber = %d, want %d", concrete.InodeNumber(), fixtureFirstInode)
	}
}

func TestInodeReaderByPath(t *testing.T) {
	image, want := fixtureWithFileContent(t)
	volume := image.open(t)
	defer volume.Close()

	reader, err := volume.OpenInodeReaderByPath("/payload.bin")
	if err != nil {
		t.Fatalf("OpenInodeReaderByPath failed: %v", err)
	}
	got, err := io.ReadAll(io.NewSectionReader(reader, 0, int64(len(want))))
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Error("the path form read different bytes than were written")
	}
}

// TestInodeReaderIsConcurrencySafe is meaningful under -race, which CI runs.
func TestInodeReaderIsConcurrencySafe(t *testing.T) {
	image, want := fixtureWithFileContent(t)
	volume := image.open(t)
	defer volume.Close()

	reader, err := volume.OpenInodeReader(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInodeReader failed: %v", err)
	}

	const readers = 8
	var group sync.WaitGroup
	errs := make([]error, readers)
	mismatches := make([]bool, readers)

	for worker := 0; worker < readers; worker++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			offset := int64(index * 128)
			buf := make([]byte, 256)
			for round := 0; round < 50; round++ {
				if _, err := reader.ReadAt(buf, offset); err != nil {
					errs[index] = err
					return
				}
				if !bytes.Equal(buf, want[offset:offset+256]) {
					mismatches[index] = true
					return
				}
			}
		}(worker)
	}
	group.Wait()

	for i := range errs {
		if errs[i] != nil {
			t.Errorf("reader %d failed: %v", i, errs[i])
		}
		if mismatches[i] {
			t.Errorf("reader %d saw bytes from another reader's range", i)
		}
	}
}

func TestOpenInodeReaderOnClosedVolume(t *testing.T) {
	image, _ := fixtureWithFileContent(t)
	volume := image.open(t)

	reader, err := volume.OpenInodeReader(fixtureFirstInode)
	if err != nil {
		t.Fatalf("OpenInodeReader failed: %v", err)
	}
	if err := volume.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// A reader outlives its volume as a value but not as a source of data.
	if _, err := reader.ReadAt(make([]byte, 16), 0); err != ErrVolumeClosed {
		t.Errorf("ReadAt after Close returned %v, want ErrVolumeClosed", err)
	}
	if _, err := volume.OpenInodeReader(fixtureFirstInode); err != ErrVolumeClosed {
		t.Errorf("OpenInodeReader after Close returned %v, want ErrVolumeClosed", err)
	}
}
