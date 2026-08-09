package libxfs

// Loading of externally produced ground truth for the corpus images built by
// tools/corpus/mkcorpus.sh and described by tools/corpus/mkoracle.sh.
//
// Nothing in this file may use libxfs to derive a fact. Every value here comes
// either from the kernel (Oracle A, via a read-only mount) or from xfs_db
// (Oracle B, reading the image directly). Deriving ground truth with the
// library under test would make the whole exercise circular.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// corpusEnvVar points at the directory mkcorpus.sh wrote, one subdirectory per
// case. Tests skip when it is unset so the default `go test` run stays
// self-contained and platform independent.
const corpusEnvVar = "LIBXFS_CORPUS"

// oracleRecord is one filesystem object as the Linux kernel reported it.
// Fields mirror tools/corpus/oracle/main_linux.go.
type oracleRecord struct {
	Path    string `json:"path"`
	Ino     uint64 `json:"ino"`
	Kind    string `json:"kind"`
	Size    uint64 `json:"size"`
	Nlink   uint64 `json:"nlink"`
	Mode    uint32 `json:"mode"`
	MtimeNs int64  `json:"mtime_ns"`
	Target  string `json:"target,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
}

// Directory index formats, as determined from the on-disk block map rather
// than from anything libxfs reports.
const (
	oracleIndexShortForm = "short_form"
	oracleIndexBlock     = "block"
	oracleIndexLeaf      = "leaf"
	oracleIndexNode      = "node"
)

// oracleDirectory is the true on-disk shape of one directory.
//
// Mapping format (how the data fork's extents are stored) and index format
// (how directory entries are indexed) are independent axes, and a corpus that
// does not cover both is not covering the format space.
type oracleDirectory struct {
	Ino           uint64
	Path          string
	MappingFormat string // local, extents, btree
	IndexFormat   string // short_form, block, leaf, node
	Size          uint64
	NumExtents    uint64
	DataBlocks    int
	LeafBlocks    int
	FreeBlocks    int
}

// corpusCase is one image plus everything known to be true about it.
type corpusCase struct {
	Name      string
	Dir       string
	ImagePath string

	RootInode uint64
	BlockSize uint64
	// DirectoryBlockSize is sb_blocksize << sb_dirblklog. mkfs.xfs raises it
	// above the filesystem block size on small-block filesystems, so directory
	// geometry cannot be derived from BlockSize alone.
	DirectoryBlockSize uint64

	// MountOracle is keyed by absolute path. Empty when the image could not be
	// mounted (v4 images on kernels that refuse them), in which case only
	// Oracle B is available.
	MountOracle map[string]oracleRecord
	// NcheckPaths is Oracle B's path set, keyed by absolute path.
	NcheckPaths map[string]uint64
	// NcheckComplete records whether that path set covers the whole image.
	//
	// xfs_db's blockget stops part way through a filesystem it considers
	// damaged, and an inode that no directory references counts as damage, so
	// on an image holding files deleted while still open it names only the few
	// inodes it reached before giving up. Anything that needs the whole set has
	// to use the kernel's walk instead, and anything comparing the two oracles
	// has to know that only one of them saw everything.
	NcheckComplete bool
	// Directories is keyed by inode number.
	Directories map[uint64]oracleDirectory

	// DamagedImagePath and DamagedDirectory describe a deliberately corrupted
	// copy of this case's image, when one exists. The oracle always describes
	// the intact original, because a damaged image has no ground truth.
	DamagedImagePath  string
	DamagedDirectory  uint64
	DamagedBlockIndex uint64

	// DeletedNames lists entries that were removed from this image while it
	// was mounted. The oracle describes the image after the deletions, so
	// these names are exactly what should no longer be reported as present,
	// and are the only names a carver could legitimately recover.
	DeletedNames []string

	// InodeNumberShift is sb_agblklog + sb_inopblog: how far an allocation
	// group index is shifted to compose an absolute inode number. Taken from
	// xfs_db so that a test can convert a relative inode number without asking
	// the library under test how.
	InodeNumberShift uint

	// Inode accounting, from xfs_db. Icount and Ifree are the superblock's own
	// figures; LazyCounters says whether they are only written on a clean
	// unmount and are therefore a hint rather than a fact.
	Icount       uint64
	Ifree        uint64
	LazyCounters bool

	// MetadataInodes are the inodes the filesystem reserves for itself. They
	// are allocated but no directory names them, so they are the standing
	// exception to "unreachable means deleted".
	MetadataInodes []uint64

	// AllocationGroups is every allocation group's inode header, indexed by
	// group number. Their counts are what a walk of the inode b-trees must
	// reproduce.
	AllocationGroups []oracleAllocationGroup

	// BulkstatInodes is the set of in-use inodes as the kernel enumerated them,
	// independent of the directory tree. Nil when bulkstat was unavailable.
	BulkstatInodes map[uint64]bool

	// DeletedWhileOpen names the inodes the corpus builder deliberately
	// unlinked while holding them open, keyed by the name they had before. It
	// is the strongest ground truth in the corpus for this feature: not a
	// derived count, but a record of exactly which files were deleted.
	DeletedWhileOpen map[uint64]string
}

// oracleAllocationGroup is one xfs_agi as xfs_db reported it.
type oracleAllocationGroup struct {
	Count     uint64
	FreeCount uint64
	Root      uint64
	Level     uint64
	Length    uint64
	// UnlinkedHeads holds the non-null agi_unlinked bucket heads, as relative
	// inode numbers.
	UnlinkedHeads map[int]uint64
}

// allocatedInodes returns how many inodes this group holds.
func (g oracleAllocationGroup) allocatedInodes() uint64 {
	if g.FreeCount > g.Count {
		return 0
	}
	return g.Count - g.FreeCount
}

// totalAllocatedInodes sums what the allocation group headers say the whole
// filesystem holds. This is the number the library has to reproduce.
func (c corpusCase) totalAllocatedInodes() uint64 {
	var total uint64
	for _, group := range c.AllocationGroups {
		total += group.allocatedInodes()
	}
	return total
}

// absoluteInodeNumber composes an allocation group index and a relative inode
// number the way XFS does, using the shift xfs_db reported rather than anything
// the library derived.
func (c corpusCase) absoluteInodeNumber(allocationGroup int, relativeInode uint64) uint64 {
	return uint64(allocationGroup)<<c.InodeNumberShift | relativeInode
}

// unlinkedChainHeads returns every non-empty agi_unlinked bucket head as an
// absolute inode number.
func (c corpusCase) unlinkedChainHeads() []uint64 {
	var heads []uint64
	for index, group := range c.AllocationGroups {
		for _, relativeInode := range group.UnlinkedHeads {
			heads = append(heads, c.absoluteInodeNumber(index, relativeInode))
		}
	}
	sort.Slice(heads, func(i, j int) bool { return heads[i] < heads[j] })
	return heads
}

// distinctNamedInodes counts the inodes xfs_db can reach from the directory
// tree, each once however many names it has.
//
// A hardlinked file is one inode under several paths, so counting paths would
// overstate the reachable set and make any reconciliation built on it wrong by
// the number of extra links.
// It reads from expectedPaths rather than from ncheck directly, because that
// prefers the kernel's walk and so stays correct on an image whose xfs_db name
// table is truncated.
func (c corpusCase) distinctNamedInodes() int {
	expected := c.expectedPaths()
	distinct := make(map[uint64]bool, len(expected))
	for _, record := range expected {
		distinct[record.Ino] = true
	}
	return len(distinct)
}

// hasUnlinkedInodes reports whether any allocation group has a non-empty
// unlinked chain, meaning the image holds files deleted while still open.
func (c corpusCase) hasUnlinkedInodes() bool {
	for _, group := range c.AllocationGroups {
		if len(group.UnlinkedHeads) > 0 {
			return true
		}
	}
	return false
}

func (c corpusCase) hasDamagedImage() bool { return c.DamagedImagePath != "" }

func (c corpusCase) hasMountOracle() bool { return len(c.MountOracle) > 0 }

// expectedPaths is the set of paths the image is known to contain.
//
// It prefers the kernel's view, which carries full attributes. When the image
// cannot be mounted -- a v4 filesystem on a kernel built without
// CONFIG_XFS_SUPPORT_V4, which is the format a forensic library is most likely
// to be handed -- it falls back to xfs_db's name table. That yields paths and
// inode numbers but no sizes or kinds, so those assertions are skipped rather
// than silently compared against zero.
func (c corpusCase) expectedPaths() map[string]oracleRecord {
	if c.hasMountOracle() {
		return c.MountOracle
	}
	expected := make(map[string]oracleRecord, len(c.NcheckPaths))
	for path, inode := range c.NcheckPaths {
		expected[path] = oracleRecord{Path: path, Ino: inode}
	}
	return expected
}

// attributesKnown reports whether expectedPaths carries kinds and sizes.
func (c corpusCase) attributesKnown() bool { return c.hasMountOracle() }

// directoryFormatOf reports the true index format of the directory holding the
// given path, which is what allows a missing entry to be attributed to a
// specific directory format.
func (c corpusCase) directoryFormatOf(dirInode uint64) string {
	if directory, ok := c.Directories[dirInode]; ok {
		return directory.IndexFormat
	}
	return "unknown"
}

// loadCorpus discovers every case under LIBXFS_CORPUS.
func loadCorpus(t *testing.T) []corpusCase {
	t.Helper()

	root := os.Getenv(corpusEnvVar)
	if root == "" {
		t.Skipf("%s not set; skipping corpus tests (build one with tools/corpus/mkcorpus.sh)", corpusEnvVar)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("reading corpus root %s: %v", root, err)
	}

	var cases []corpusCase
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if _, err := os.Stat(filepath.Join(dir, "image.img")); err != nil {
			continue
		}
		// A case with no sb.txt has an image but no ground truth yet, which
		// happens while a corpus is still being built. Judging libxfs against
		// a half-written oracle would be worse than not judging it at all.
		if _, err := os.Stat(filepath.Join(dir, "sb.txt")); err != nil {
			t.Logf("case %s has no oracle yet; run tools/corpus/mkoracle.sh %s", entry.Name(), entry.Name())
			continue
		}
		loaded, err := loadCorpusCase(entry.Name(), dir)
		if err != nil {
			t.Fatalf("loading case %s: %v", entry.Name(), err)
		}
		cases = append(cases, loaded)
	}
	if len(cases) == 0 {
		t.Fatalf("no corpus cases found under %s", root)
	}
	sort.Slice(cases, func(i, j int) bool { return cases[i].Name < cases[j].Name })
	return cases
}

func loadCorpusCase(name, dir string) (corpusCase, error) {
	loaded := corpusCase{
		Name:      name,
		Dir:       dir,
		ImagePath: filepath.Join(dir, "image.img"),
	}

	superblock, err := parseOracleSuperblock(filepath.Join(dir, "sb.txt"))
	if err != nil {
		return loaded, err
	}
	loaded.RootInode = superblock["rootino"]
	loaded.BlockSize = superblock["blocksize"]
	if loaded.RootInode == 0 || loaded.BlockSize == 0 {
		return loaded, fmt.Errorf("sb.txt did not yield rootino and blocksize")
	}
	loaded.DirectoryBlockSize = loaded.BlockSize << superblock["dirblklog"]
	loaded.InodeNumberShift = uint(superblock["agblklog"] + superblock["inopblog"])
	loaded.Icount = superblock["icount"]
	loaded.Ifree = superblock["ifree"]

	// XFS_SB_VERSION2_LAZYSBCOUNTBIT.
	loaded.LazyCounters = superblock["features2"]&0x00000008 != 0

	// A reserved inode field holds NULLFSINO, printed by xfs_db as "null" and
	// therefore absent from the parsed map, when the filesystem has no such
	// inode. Only the ones that are present are real.
	for _, field := range []string{"rbmino", "rsumino", "uquotino", "gquotino", "pquotino"} {
		if inodeNumber, present := superblock[field]; present && inodeNumber != 0 {
			loaded.MetadataInodes = append(loaded.MetadataInodes, inodeNumber)
		}
	}

	if loaded.AllocationGroups, err = parseOracleAllocationGroups(filepath.Join(dir, "agi.txt")); err != nil {
		return loaded, err
	}
	if loaded.BulkstatInodes, err = parseBulkstat(filepath.Join(dir, "bulkstat.txt")); err != nil {
		return loaded, err
	}

	if loaded.MountOracle, err = parseMountOracle(filepath.Join(dir, "oracle-mount.ndjson")); err != nil {
		return loaded, err
	}
	loaded.NcheckComplete = true
	if _, err := os.Stat(filepath.Join(dir, "ncheck.partial")); err == nil {
		loaded.NcheckComplete = false
	}
	if loaded.NcheckPaths, err = parseNcheck(filepath.Join(dir, "ncheck.txt"), loaded.RootInode); err != nil {
		return loaded, err
	}
	if loaded.Directories, err = parseDirInfo(filepath.Join(dir, "dirinfo.txt"),
		loaded.BlockSize, loaded.DirectoryBlockSize); err != nil {
		return loaded, err
	}

	damagedImage := filepath.Join(dir, "image.damaged.img")
	if _, err := os.Stat(damagedImage); err == nil {
		description, err := parseOracleSuperblock(filepath.Join(dir, "damaged.txt"))
		if err != nil {
			return loaded, err
		}
		loaded.DamagedImagePath = damagedImage
		loaded.DamagedDirectory = description["inode"]
		loaded.DamagedBlockIndex = description["logical_directory_block"]
	}

	// "<inode> <original name>" per line, written by the corpus builder at the
	// moment it unlinked each file.
	if lines, err := os.ReadFile(filepath.Join(dir, "unlinked-inodes.txt")); err == nil {
		loaded.DeletedWhileOpen = map[uint64]string{}
		for _, line := range strings.Split(string(lines), "\n") {
			number, name, found := strings.Cut(strings.TrimSpace(line), " ")
			if !found {
				continue
			}
			if inodeNumber, err := strconv.ParseUint(number, 10, 64); err == nil {
				loaded.DeletedWhileOpen[inodeNumber] = strings.TrimSpace(name)
			}
		}
	}

	if names, err := os.ReadFile(filepath.Join(dir, "deleted-names.txt")); err == nil {
		for _, name := range strings.Split(string(names), "\n") {
			if name = strings.TrimSpace(name); name != "" {
				loaded.DeletedNames = append(loaded.DeletedNames, name)
			}
		}
	}
	return loaded, nil
}

// parseOracleSuperblock reads the "name = value" lines xfs_db prints for the
// superblock. Values may be decimal or 0x-prefixed.
func parseOracleSuperblock(path string) (map[string]uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	values := map[string]uint64{}
	for _, line := range strings.Split(string(data), "\n") {
		key, raw, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		raw = strings.TrimSpace(raw)
		if strings.HasPrefix(raw, "0x") {
			if parsed, err := strconv.ParseUint(raw[2:], 16, 64); err == nil {
				values[key] = parsed
			}
			continue
		}
		if parsed, err := strconv.ParseUint(raw, 10, 64); err == nil {
			values[key] = parsed
		}
	}
	return values, nil
}

// parseOracleAllocationGroups reads the per-allocation-group inode headers that
// mkoracle.sh dumped, split by "## ag <n>" markers.
//
// The unlinked array is printed by xfs_db as "unlinked[0-63] = 0:null 1:12345
// ...". Only the buckets that name an inode are recorded; the rest are the
// terminator and carry no information.
func parseOracleAllocationGroups(path string) ([]oracleAllocationGroup, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		// A corpus built before the inode accounting was added. The tests that
		// need it skip rather than fail.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var groups []oracleAllocationGroup
	var current *oracleAllocationGroup

	// xfs_db prints agi_unlinked as a 64 entry array, and does not promise to
	// keep it on one line. Continuation lines carry bucket:inode pairs with no
	// "key =" of their own, so they are consumed until the next field begins;
	// dropping them would silently lose unlinked chains, which is the one thing
	// this file exists to record.
	inUnlinkedArray := false

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "## ag ") {
			groups = append(groups, oracleAllocationGroup{UnlinkedHeads: map[int]uint64{}})
			current = &groups[len(groups)-1]
			inUnlinkedArray = false
			continue
		}
		if current == nil {
			continue
		}

		key, raw, found := strings.Cut(line, "=")
		if !found {
			if inUnlinkedArray {
				parseOracleUnlinkedBuckets(line, current.UnlinkedHeads)
			}
			continue
		}
		key = strings.TrimSpace(key)
		raw = strings.TrimSpace(raw)

		if strings.HasPrefix(key, "unlinked") {
			inUnlinkedArray = true
			parseOracleUnlinkedBuckets(raw, current.UnlinkedHeads)
			continue
		}
		inUnlinkedArray = false

		value, err := strconv.ParseUint(strings.TrimPrefix(raw, "0x"), 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "count":
			current.Count = value
		case "freecount":
			current.FreeCount = value
		case "root":
			current.Root = value
		case "level":
			current.Level = value
		case "length":
			current.Length = value
		}
	}
	return groups, scanner.Err()
}

// parseOracleUnlinkedBuckets pulls "<bucket>:<inode>" pairs out of one
// unlinked-array line, ignoring the null terminators.
func parseOracleUnlinkedBuckets(raw string, into map[int]uint64) {
	for _, field := range strings.Fields(raw) {
		bucketText, inodeText, found := strings.Cut(field, ":")
		if !found || inodeText == "null" {
			continue
		}
		bucket, err := strconv.Atoi(bucketText)
		if err != nil {
			continue
		}
		inodeNumber, err := strconv.ParseUint(inodeText, 10, 64)
		if err != nil || inodeNumber == 0 {
			continue
		}
		into[bucket] = inodeNumber
	}
}

// parseBulkstat extracts the inode numbers the kernel enumerated.
//
// xfs_io's output format has changed across xfsprogs releases, so rather than
// pin one layout this pulls inode numbers from whichever spelling is present
// and leaves the caller to decide whether the result is usable. Getting this
// wrong in the lenient direction is safe: a set that is missing inodes makes
// the test that consumes it skip, not pass wrongly.
func parseBulkstat(path string) (map[uint64]bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	inodes := map[uint64]bool{}
	for _, match := range bulkstatInodePattern.FindAllStringSubmatch(string(data), -1) {
		if inodeNumber, err := strconv.ParseUint(match[1], 10, 64); err == nil && inodeNumber != 0 {
			inodes[inodeNumber] = true
		}
	}
	if len(inodes) == 0 {
		return nil, nil
	}
	return inodes, nil
}

// bulkstatInodePattern matches "ino = 128", "bs_ino = 128" and "ino 128".
var bulkstatInodePattern = regexp.MustCompile(`(?m)^\s*(?:bs_)?ino\s*=?\s*(\d+)`)

func parseMountOracle(path string) (map[string]oracleRecord, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		// The image could not be mounted; Oracle B still applies.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	records := map[string]oracleRecord{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var record oracleRecord
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		records[record.Path] = record
	}
	return records, scanner.Err()
}

// parseNcheck reads xfs_db's inode-to-name table.
//
// Lines are "<inode> <path>", where the path is relative to the root and a
// directory is named with a trailing "/.". Paths may contain spaces and tabs,
// so everything after the leading number is taken verbatim. The root itself is
// never listed, because it has no parent entry naming it.
func parseNcheck(path string, rootInode uint64) (map[string]uint64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	paths := map[string]uint64{"/": rootInode}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimLeft(scanner.Text(), " \t")
		if line == "" {
			continue
		}
		number, rest, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		inode, err := strconv.ParseUint(number, 10, 64)
		if err != nil {
			continue
		}
		relative := strings.TrimLeft(rest, " \t")
		relative = strings.TrimSuffix(relative, "/.")
		paths["/"+relative] = inode
	}
	return paths, scanner.Err()
}

// parseDirInfo reads the per-directory dump mkoracle.sh produced: a "## ino N
// path P" marker, xfs_db's inode core fields, then the logical block map.
//
// The index format is derived from where the directory's blocks live. XFS
// divides a directory's logical space into 32 GiB regions: data blocks in the
// first, leaf and node index blocks in the second, free-space bitmaps in the
// third. A directory with no blocks in the index region is in block format;
// one with a single index block is in leaf format; anything more needs a
// da-node above the leaves.
func parseDirInfo(path string, blockSize, directoryBlockSize uint64) (map[uint64]oracleDirectory, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if blockSize == 0 || directoryBlockSize == 0 {
		return nil, fmt.Errorf("%s: block geometry is unknown", path)
	}

	const directorySpaceSize = uint64(1) << 35
	leafRegionStart := directorySpaceSize / blockSize
	freeRegionStart := 2 * directorySpaceSize / blockSize

	directories := map[uint64]oracleDirectory{}
	var current *oracleDirectory

	// The index occupies whole directory blocks, which on a small-block
	// filesystem span several filesystem blocks. Counting in filesystem blocks
	// would call a single-leaf-block directory node format.
	blocksPerDirectoryBlock := directoryBlockSize / blockSize

	flush := func() {
		if current == nil {
			return
		}
		current.IndexFormat = classifyOracleIndexFormat(*current, blocksPerDirectoryBlock)
		directories[current.Ino] = *current
		current = nil
	}

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")

		if strings.HasPrefix(line, "## ino ") {
			flush()
			rest := strings.TrimPrefix(line, "## ino ")
			number, directoryPath, _ := strings.Cut(rest, " path ")
			inode, err := strconv.ParseUint(strings.TrimSpace(number), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s: bad marker %q", path, line)
			}
			current = &oracleDirectory{Ino: inode, Path: directoryPath}
			continue
		}
		if current == nil {
			continue
		}

		if key, raw, found := strings.Cut(line, "="); found {
			value := strings.TrimSpace(raw)
			switch strings.TrimSpace(key) {
			case "core.format":
				// Printed as "2 (extents)"; the word is the useful part.
				if open := strings.Index(value, "("); open >= 0 {
					current.MappingFormat = strings.Trim(value[open:], "()")
				}
			case "core.size":
				current.Size, _ = strconv.ParseUint(value, 10, 64)
			case "core.nextents":
				current.NumExtents, _ = strconv.ParseUint(value, 10, 64)
			}
			continue
		}

		// "data offset 0 startblock 15 (0/15) count 1 flag 0"
		if strings.HasPrefix(line, "data offset ") {
			offset, count, ok := parseBmapLine(line)
			if !ok {
				return nil, fmt.Errorf("%s: unparsable block map line %q", path, line)
			}
			switch {
			case offset >= freeRegionStart:
				current.FreeBlocks += count
			case offset >= leafRegionStart:
				current.LeafBlocks += count
			default:
				current.DataBlocks += count
			}
		}
	}
	flush()
	return directories, nil
}

func classifyOracleIndexFormat(directory oracleDirectory, blocksPerDirectoryBlock uint64) string {
	if blocksPerDirectoryBlock == 0 {
		blocksPerDirectoryBlock = 1
	}
	leafDirectoryBlocks := uint64(directory.LeafBlocks) / blocksPerDirectoryBlock

	switch {
	case directory.MappingFormat == "local":
		return oracleIndexShortForm
	case directory.LeafBlocks == 0 && directory.FreeBlocks == 0:
		return oracleIndexBlock
	case leafDirectoryBlocks == 1 && directory.FreeBlocks == 0:
		return oracleIndexLeaf
	default:
		return oracleIndexNode
	}
}

// parseBmapLine extracts the logical offset and block count from an xfs_db
// "bmap -d" line, keyed by field name so that a change in xfs_db's spacing or
// extra columns does not silently shift the values.
func parseBmapLine(line string) (offset uint64, count int, ok bool) {
	fields := strings.Fields(line)
	var haveOffset, haveCount bool
	for i := 0; i+1 < len(fields); i++ {
		switch fields[i] {
		case "offset":
			if parsed, err := strconv.ParseUint(fields[i+1], 10, 64); err == nil {
				offset, haveOffset = parsed, true
			}
		case "count":
			if parsed, err := strconv.Atoi(fields[i+1]); err == nil {
				count, haveCount = parsed, true
			}
		}
	}
	return offset, count, haveOffset && haveCount
}
