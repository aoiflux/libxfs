package libxfs

// Reconciliation of the directory tree against the allocated inode set.
//
// # The question this answers
//
// A directory walk produces a list of files. On its own that list is an
// assertion with nothing behind it: an examiner cannot tell a complete listing
// from one that stopped early at a directory format the parser mishandled, and
// cannot tell an empty result from a thorough one. Reporting "54 files" is
// worth very little if the honest caveat is "or possibly more".
//
// This file closes that gap without needing another tool, a mount, or the
// kernel. The filesystem already knows how many inodes it has, in three places
// maintained by different code at different times:
//
//	sb_icount − sb_ifree        the superblock's total
//	Σ agi_count − agi_freecount the per-allocation-group headers
//	the inode b-tree records    the underlying structure both summarise
//
// If a walk of the tree, plus everything the walk could not reach, adds up to
// those numbers, the listing is complete — and if it does not, the difference
// is exactly what was missed.
//
// # Why the naive identity is wrong
//
// "Reachable plus orphans equals allocated" does not hold on a real filesystem.
// XFS allocates inodes for the realtime bitmap and summary and for each quota
// type. They are counted in sb_icount, they are entirely legitimate, and no
// directory entry anywhere refers to them. Treating unreachable as synonymous
// with deleted would report them as recoverable deleted files on every
// quota-enabled volume. The partition here is therefore four-way: reachable,
// metadata, unlinked and unreferenced.
//
// # Why the superblock is not the standard
//
// sb_icount and sb_ifree are lazily maintained on any filesystem this parser is
// likely to meet, which means the kernel only writes them out on a clean
// unmount. An image captured from a running or crashed system — that is, most
// evidence — carries stale values. They are reported and compared, but the
// per-allocation-group headers are what a disagreement is judged against, and
// a stale superblock is an observation rather than a failure.

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// InodeClass says why an allocated inode is where it is.
type InodeClass = string

const (
	// InodeClassReachable means some path from the root leads to this inode.
	InodeClassReachable InodeClass = "reachable"
	// InodeClassMetadata means the filesystem allocated this inode for its own
	// use — a realtime bitmap or summary, or a quota file. It is unreachable by
	// design and is not evidence of anything.
	InodeClassMetadata InodeClass = "metadata"
	// InodeClassUnlinked means the inode is on an AGI unlinked chain: it was
	// deleted while a process still held it open. The filesystem itself is
	// recording the deletion, so this is a finding rather than an inference.
	InodeClassUnlinked InodeClass = "unlinked"
	// InodeClassUnreferenced means the inode is allocated, is not filesystem
	// metadata, is not on an unlinked chain, and no directory reachable from
	// the root names it. Something was lost: either the directory entry that
	// referred to it, or the directory that held that entry.
	InodeClassUnreferenced InodeClass = "unreferenced"
)

// RecoverableInode is one allocated inode that the directory walk did not
// reach, described well enough to act on.
type RecoverableInode struct {
	InodeNumber     uint64     `json:"inode_number"`
	Class           InodeClass `json:"class"`
	AllocationGroup uint32     `json:"allocation_group"`

	// Type, FileMode, Size and the rest come from the inode itself and are
	// zero when it could not be opened, in which case Anomalies says why. An
	// inode that cannot be opened is still reported: that it exists is a fact
	// established by the inode b-tree, independent of whether it parses.
	Type          string `json:"type,omitempty"`
	FileMode      uint16 `json:"file_mode,omitempty"`
	Size          uint64 `json:"size,omitempty"`
	OwnerID       uint32 `json:"owner_id,omitempty"`
	GroupID       uint32 `json:"group_id,omitempty"`
	NumberOfLinks uint32 `json:"number_of_links"`
	// Generation is di_gen, which says whether this orphan is still the file it
	// was at an earlier capture or a different one that inherited the slot.
	Generation       uint32    `json:"generation,omitempty"`
	ModificationTime time.Time `json:"modification_time,omitempty"`
	InodeChangeTime  time.Time `json:"inode_change_time,omitempty"`

	// UnlinkedBucket is which agi_unlinked chain this inode is on, or -1 when
	// it is on none.
	UnlinkedBucket int `json:"unlinked_bucket"`

	// ParentInodeNumber is what this inode's ".." points at, for directories.
	// ParentPath is that parent's path when the parent is reachable from the
	// root, which locates an orphaned directory in the tree even though the
	// entry naming it is gone.
	ParentInodeNumber uint64 `json:"parent_inode_number,omitempty"`
	ParentPath        string `json:"parent_path,omitempty"`

	// RecoveredPath is set for an inode found by descending an orphaned
	// directory. It is relative to RecoveredPathRoot, the outermost orphaned
	// directory it was reached from, because there is by definition no path
	// from the filesystem root to it.
	RecoveredPath     string `json:"recovered_path,omitempty"`
	RecoveredPathRoot uint64 `json:"recovered_path_root,omitempty"`

	Anomalies []ReportAnomaly `json:"anomalies,omitempty"`
}

// InodeCompletenessOptions controls the reconciliation.
type InodeCompletenessOptions struct {
	// RootPath is where the directory walk starts. Defaults to "/". Starting
	// anywhere else makes the balance meaningless, since inodes outside that
	// subtree are unreachable by construction; the report says so.
	RootPath string
	// Enumeration is passed through to [Volume.WalkInodeChunks].
	Enumeration InodeEnumerationOptions
	// MaxWalkEntries caps the directory walk. A capped walk cannot support any
	// conclusion about completeness, so the report is marked unbalanced.
	MaxWalkEntries int
	// MaxOrphans caps how many unreachable inodes are described in detail.
	// Counts are unaffected. Zero means unlimited.
	MaxOrphans int
	// SkipOrphanDetails counts unreachable inodes without opening them. It
	// turns the report into a cheap consistency check on a volume with a very
	// large number of them.
	SkipOrphanDetails bool
	// SkipOrphanedDirectoryDescent stops the report walking into orphaned
	// directories to name what they contain.
	SkipOrphanedDirectoryDescent bool
}

// InodeCompletenessReport reconciles a directory walk against everything the
// filesystem says it holds.
type InodeCompletenessReport struct {
	GeneratedAt time.Time            `json:"generated_at"`
	RootPath    string               `json:"root_path"`
	Source      AllocatedInodeSource `json:"source"`

	// The superblock's own accounting, and whether it is the lazily maintained
	// kind that a crash leaves stale.
	SuperblockIcount    uint64 `json:"superblock_icount"`
	SuperblockIfree     uint64 `json:"superblock_ifree"`
	SuperblockAllocated uint64 `json:"superblock_allocated"`
	SuperblockLazy      bool   `json:"superblock_counters_lazy"`

	// The sum of the per-allocation-group headers, which is the standard the
	// walk is judged against.
	AllocationGroupCount     uint64 `json:"allocation_group_count"`
	AllocationGroupFree      uint64 `json:"allocation_group_free"`
	AllocationGroupAllocated uint64 `json:"allocation_group_allocated"`

	// EnumeratedAllocated is what walking the inode b-trees actually found.
	EnumeratedAllocated uint64 `json:"enumerated_allocated"`

	// The four-way partition. Together they must account for every enumerated
	// inode.
	ReachableInodes    uint64 `json:"reachable_inodes"`
	MetadataInodes     uint64 `json:"metadata_inodes"`
	UnlinkedInodes     uint64 `json:"unlinked_inodes"`
	UnreferencedInodes uint64 `json:"unreferenced_inodes"`
	ClassifiedInodes   uint64 `json:"classified_inodes"`

	// Orphans describes the unlinked and unreferenced inodes: everything that
	// exists and holds data but that no directory walk would ever produce.
	Orphans          []RecoverableInode `json:"orphans,omitempty"`
	OrphansTruncated bool               `json:"orphans_truncated"`

	PerAllocationGroup []AllocationGroupInodeCounts `json:"per_allocation_group,omitempty"`

	// Balanced is the conclusion. When it is true, every inode the filesystem
	// says it has was accounted for, from three independently maintained
	// sources, and the file listing is complete. When it is false, Anomalies
	// says what did not add up, and no completeness claim should be made.
	Balanced  bool            `json:"balanced"`
	Anomalies []ReportAnomaly `json:"anomalies,omitempty"`
}

// Summary renders the reconciliation as a short human-readable block.
func (r *InodeCompletenessReport) Summary() string {
	if r == nil {
		return ""
	}

	verdict := "NOT BALANCED - the file listing cannot be called complete"
	if r.Balanced {
		verdict = "balanced - every allocated inode is accounted for"
	}

	return fmt.Sprintf(""+
		"=== XFS Inode Completeness ===\n"+
		"Generated:            %s\n"+
		"Root path:            %s\n"+
		"Inode source:         %s\n"+
		"Superblock:           %d allocated (icount %d - ifree %d)%s\n"+
		"Allocation groups:    %d allocated (count %d - free %d)\n"+
		"Inode b-tree walk:    %d allocated\n"+
		"  reachable:          %d\n"+
		"  filesystem metadata:%d\n"+
		"  unlinked (open):    %d\n"+
		"  unreferenced:       %d\n"+
		"  total classified:   %d\n"+
		"Anomalies:            %d\n"+
		"Verdict:              %s\n",
		r.GeneratedAt.Format(time.RFC3339),
		r.RootPath,
		r.Source,
		r.SuperblockAllocated, r.SuperblockIcount, r.SuperblockIfree,
		lazyCounterNote(r.SuperblockLazy),
		r.AllocationGroupAllocated, r.AllocationGroupCount, r.AllocationGroupFree,
		r.EnumeratedAllocated,
		r.ReachableInodes,
		r.MetadataInodes,
		r.UnlinkedInodes,
		r.UnreferencedInodes,
		r.ClassifiedInodes,
		len(r.Anomalies),
		verdict,
	)
}

func lazyCounterNote(lazy bool) string {
	if lazy {
		return " [lazy: only accurate after a clean unmount]"
	}
	return ""
}

// InodeCompletenessReport reconciles the directory tree against every inode the
// filesystem has allocated, and reports what the walk could not reach.
//
// This is the self-check that makes a file listing defensible. It needs no
// mount, no kernel support and no second tool: the evidence is already on the
// volume, in three places that are maintained separately and therefore
// corroborate each other.
//
// Memory is bounded by the number of reachable inodes plus the number of
// orphans, not by the total inode count, because the allocated set is streamed
// rather than materialised.
func (v *Volume) InodeCompletenessReport(ctx context.Context,
	options InodeCompletenessOptions) (InodeCompletenessReport, error) {

	if v.IsClosed() {
		return InodeCompletenessReport{}, ErrVolumeClosed
	}
	if v.sb == nil {
		return InodeCompletenessReport{}, ErrInvalidSuperblock
	}
	if err := ctx.Err(); err != nil {
		return InodeCompletenessReport{}, err
	}

	rootPath := options.RootPath
	if rootPath == "" {
		rootPath = "/"
	}

	superblock := v.Superblock()
	report := InodeCompletenessReport{
		GeneratedAt:         time.Now().UTC(),
		RootPath:            rootPath,
		SuperblockIcount:    superblock.Icount,
		SuperblockIfree:     superblock.Ifree,
		SuperblockAllocated: superblock.AllocatedInodes(),
		SuperblockLazy:      superblock.LazySuperblockCounters(),
	}

	for index := range v.agInode {
		agi := v.agInode[index]
		report.AllocationGroupCount += uint64(agi.Count)
		report.AllocationGroupFree += uint64(agi.FreeCount)
		report.AllocationGroupAllocated += uint64(agi.AllocatedInodes())
	}

	walk, err := v.reachableInodes(ctx, rootPath, options.MaxWalkEntries)
	if err != nil {
		return report, err
	}
	reachable := walk.reachable
	report.Anomalies = append(report.Anomalies, walk.anomalies...)

	unlinked, unlinkedAnomalies, err := v.UnlinkedInodes(ctx)
	if err != nil {
		return report, err
	}
	report.Anomalies = append(report.Anomalies, unlinkedAnomalies...)

	unlinkedBuckets := make(map[uint64]int, len(unlinked))
	for _, entry := range unlinked {
		unlinkedBuckets[entry.InodeNumber] = entry.Bucket
	}

	metadata := make(map[uint64]bool)
	for _, inodeNumber := range superblock.MetadataInodeNumbers() {
		metadata[inodeNumber] = true
	}

	classifier := &inodeClassifier{
		volume:          v,
		reachable:       reachable,
		metadata:        metadata,
		unlinkedBuckets: unlinkedBuckets,
		maxOrphans:      options.MaxOrphans,
	}

	enumeration, err := v.WalkInodeChunks(ctx, options.Enumeration, classifier.classifyChunk)
	report.Anomalies = append(report.Anomalies, enumeration.Anomalies...)
	if err != nil {
		return report, err
	}

	report.Source = enumeration.Source
	report.EnumeratedAllocated = enumeration.AllocatedCount
	report.PerAllocationGroup = enumeration.PerAllocationGroup
	report.ReachableInodes = classifier.reachableSeen
	report.MetadataInodes = classifier.metadataSeen
	report.UnlinkedInodes = classifier.unlinkedSeen
	report.UnreferencedInodes = classifier.unreferencedSeen
	report.ClassifiedInodes = classifier.reachableSeen + classifier.metadataSeen +
		classifier.unlinkedSeen + classifier.unreferencedSeen
	report.Orphans = classifier.orphans
	report.OrphansTruncated = classifier.truncated
	report.Anomalies = append(report.Anomalies, classifier.anomalies...)

	if !options.SkipOrphanDetails {
		report.Anomalies = append(report.Anomalies,
			v.describeOrphans(ctx, report.Orphans, reachable, options)...)
	}
	sort.Slice(report.Orphans, func(i, j int) bool {
		return report.Orphans[i].InodeNumber < report.Orphans[j].InodeNumber
	})

	report.Anomalies = append(report.Anomalies, v.reconcile(&report, enumeration, walk, rootPath)...)

	return report, nil
}

// reconcile compares the three sources of truth and decides whether the walk
// can be called complete.
func (v *Volume) reconcile(report *InodeCompletenessReport, enumeration InodeEnumeration,
	walk directoryWalkResult, rootPath string) []ReportAnomaly {

	var anomalies []ReportAnomaly
	report.Balanced = true

	fail := func(anomaly ReportAnomaly) {
		report.Balanced = false
		anomalies = append(anomalies, anomaly)
	}

	// Every reachable inode must be one the inode b-tree also names. A
	// directory entry pointing at an inode the filesystem considers free means
	// one of the two is wrong, and either way the listing is not trustworthy.
	var unallocatedReachable []uint64
	for inodeNumber, entry := range walk.reachable {
		if !entry.seen {
			unallocatedReachable = append(unallocatedReachable, inodeNumber)
		}
	}
	if len(unallocatedReachable) > 0 {
		sort.Slice(unallocatedReachable, func(i, j int) bool {
			return unallocatedReachable[i] < unallocatedReachable[j]
		})
		fail(ReportAnomaly{
			Code:     "REACHABLE_INODE_NOT_ALLOCATED",
			Severity: SeverityHigh,
			Message: fmt.Sprintf("%d inodes are reachable from %s but the inode b-tree does not list them as "+
				"allocated, starting with %d; the directory tree and the inode b-tree disagree",
				len(unallocatedReachable), rootPath, unallocatedReachable[0]),
			Inode: unallocatedReachable[0],
		})
	}

	if report.ClassifiedInodes != report.EnumeratedAllocated {
		fail(ReportAnomaly{
			Code:     "INODE_PARTITION_INCOMPLETE",
			Severity: SeverityError,
			Message: fmt.Sprintf("%d allocated inodes were enumerated but %d were classified",
				report.EnumeratedAllocated, report.ClassifiedInodes),
		})
	}

	if report.EnumeratedAllocated != report.AllocationGroupAllocated {
		fail(ReportAnomaly{
			Code:     "AGI_TOTAL_MISMATCH",
			Severity: SeverityHigh,
			Message: fmt.Sprintf("the inode b-trees hold %d allocated inodes but the allocation group headers "+
				"total %d", report.EnumeratedAllocated, report.AllocationGroupAllocated),
		})
	}

	// A superblock disagreement is only a failure when the counters are the
	// kind that are supposed to be exact. Lazily maintained ones are expected
	// to be stale on any image not taken after a clean unmount, which is most
	// evidence, so it is recorded without invalidating the reconciliation.
	if report.EnumeratedAllocated != report.SuperblockAllocated {
		anomaly := ReportAnomaly{
			Code:     "SUPERBLOCK_COUNTER_MISMATCH",
			Severity: SeverityHigh,
			Message: fmt.Sprintf("the inode b-trees hold %d allocated inodes but the superblock records %d "+
				"(icount %d - ifree %d)", report.EnumeratedAllocated, report.SuperblockAllocated,
				report.SuperblockIcount, report.SuperblockIfree),
		}
		if report.SuperblockLazy {
			anomaly.Code = "SUPERBLOCK_COUNTERS_STALE"
			anomaly.Severity = SeverityInfo
			anomaly.Message = fmt.Sprintf("the superblock records %d allocated inodes against the %d the inode "+
				"b-trees hold; its counters are lazily maintained and are only written on a clean unmount, so a "+
				"difference is expected on an image captured from a running system",
				report.SuperblockAllocated, report.EnumeratedAllocated)
			anomalies = append(anomalies, anomaly)
		} else {
			fail(anomaly)
		}
	}

	if enumeration.Source != InodeSourceInodeBtree {
		fail(ReportAnomaly{
			Code:     "INODE_SET_NOT_AUTHORITATIVE",
			Severity: SeverityHigh,
			Message: fmt.Sprintf("the allocated inode set came from %q rather than the inode b-tree, so it is "+
				"evidence rather than proof", enumeration.Source),
		})
	}

	if walk.truncated {
		fail(ReportAnomaly{
			Code:     "WALK_TRUNCATED",
			Severity: SeverityHigh,
			Message:  "the directory walk stopped at a configured cap, so unreached inodes cannot be interpreted",
		})
	}

	// An inode the walk could not open, or a directory it could not list, means
	// a subtree may have been missed. Everything under it would then be counted
	// as unreachable, which would read as a set of orphans that are nothing of
	// the kind.
	if walk.incomplete {
		fail(ReportAnomaly{
			Code:     "WALK_INCOMPLETE",
			Severity: SeverityHigh,
			Message: "the directory walk could not open an inode or list a directory, so inodes it did not " +
				"reach cannot be interpreted as unreachable",
		})
	}

	if rootPath != "/" {
		fail(ReportAnomaly{
			Code:     "PARTIAL_ROOT",
			Severity: SeverityWarning,
			Message: fmt.Sprintf("the walk started at %s rather than the filesystem root, so inodes outside that "+
				"subtree are unreachable by construction and cannot be read as orphaned", rootPath),
		})
	}

	return anomalies
}

// reachableInode is one inode the directory walk found.
type reachableInode struct {
	path        string
	isDirectory bool
	// seen records that the inode b-tree also named this inode.
	seen bool
}

// directoryWalkResult is what the tree walk established, and how much of it can
// be relied on.
type directoryWalkResult struct {
	// reachable is keyed by inode number, so a hardlinked file counts once.
	reachable map[uint64]*reachableInode
	// truncated records that a configured cap stopped the walk.
	truncated bool
	// incomplete records that the walk hit something it could not read, so an
	// unvisited subtree may exist.
	incomplete bool
	anomalies  []ReportAnomaly
}

// reachableInodes walks the directory tree from rootPath.
//
// Inodes that a directory entry names but that could not be opened are kept in
// the result rather than dropped. They are referenced, which is what the
// reconciliation needs to know: an entry pointing at an inode the inode b-tree
// does not allocate is a disagreement between two structures, and losing the
// number here would hide it.
func (v *Volume) reachableInodes(ctx context.Context, rootPath string, maxEntries int) (
	directoryWalkResult, error) {

	rootInode, err := v.ResolveInodeByPath(rootPath)
	if err != nil {
		return directoryWalkResult{}, err
	}

	discovered, anomalies := v.discoverReportInodes(ctx, rootInode, rootPath, ReportOptions{
		RootPath:   rootPath,
		MaxEntries: maxEntries,
	})
	if err := ctx.Err(); err != nil {
		return directoryWalkResult{anomalies: anomalies}, err
	}

	result := directoryWalkResult{
		reachable: make(map[uint64]*reachableInode, len(discovered)),
		anomalies: anomalies,
	}
	for _, item := range discovered {
		if _, present := result.reachable[item.inode]; present {
			continue
		}
		result.reachable[item.inode] = &reachableInode{path: item.path, isDirectory: item.isDirectory}
	}

	for _, anomaly := range anomalies {
		switch anomaly.Code {
		case "MAX_ENTRIES_REACHED":
			result.truncated = true
		case "INODE_OPEN_FAILED":
			result.incomplete = true
			if anomaly.Inode != 0 {
				if _, present := result.reachable[anomaly.Inode]; !present {
					result.reachable[anomaly.Inode] = &reachableInode{path: anomaly.Path}
				}
			}
		case "DIRECTORY_LIST_FAILED":
			result.incomplete = true
		}
	}
	return result, nil
}

// inodeClassifier assigns every allocated inode to exactly one class as the
// enumeration streams past.
type inodeClassifier struct {
	volume          *Volume
	reachable       map[uint64]*reachableInode
	metadata        map[uint64]bool
	unlinkedBuckets map[uint64]int
	maxOrphans      int

	reachableSeen    uint64
	metadataSeen     uint64
	unlinkedSeen     uint64
	unreferencedSeen uint64

	orphans   []RecoverableInode
	truncated bool
	anomalies []ReportAnomaly
}

func (c *inodeClassifier) classifyChunk(chunk InodeChunk) error {
	for slot := 0; slot < inobtInodesPerChunk; slot++ {
		if !chunk.IsAllocated(slot) {
			continue
		}
		c.classify(chunk.InodeNumber(slot), chunk.AllocationGroup)
	}
	return nil
}

// classify places one allocated inode.
//
// The order below is deliberate. Filesystem metadata is recognised first
// because it is unreachable by design and must never be read as a deleted
// file. An unlinked chain is next, because the filesystem's own statement that
// an inode was deleted outranks any inference. Only then does reachability
// decide, and what remains is unreferenced.
func (c *inodeClassifier) classify(inodeNumber uint64, allocationGroup uint32) {
	entry, isReachable := c.reachable[inodeNumber]
	if isReachable {
		entry.seen = true
	}
	bucket, isUnlinked := c.unlinkedBuckets[inodeNumber]
	isMetadata := c.metadata[inodeNumber]

	if countTrue(isReachable, isUnlinked, isMetadata) > 1 {
		c.anomalies = append(c.anomalies, ReportAnomaly{
			Code:     "INODE_CLASSIFICATION_AMBIGUOUS",
			Severity: SeverityHigh,
			Message: fmt.Sprintf("inode %d is more than one of reachable (%t), unlinked (%t) and filesystem "+
				"metadata (%t)", inodeNumber, isReachable, isUnlinked, isMetadata),
			Inode: inodeNumber,
		})
	}

	switch {
	case isMetadata:
		c.metadataSeen++
		return
	case isUnlinked:
		c.unlinkedSeen++
		c.addOrphan(inodeNumber, allocationGroup, InodeClassUnlinked, bucket)
		return
	case isReachable:
		c.reachableSeen++
		return
	default:
		c.unreferencedSeen++
		c.addOrphan(inodeNumber, allocationGroup, InodeClassUnreferenced, -1)
	}
}

func (c *inodeClassifier) addOrphan(inodeNumber uint64, allocationGroup uint32, class InodeClass, bucket int) {
	if c.maxOrphans > 0 && len(c.orphans) >= c.maxOrphans {
		if !c.truncated {
			c.truncated = true
			c.anomalies = append(c.anomalies, ReportAnomaly{
				Code:     "ORPHAN_LIST_TRUNCATED",
				Severity: SeverityLow,
				Message: fmt.Sprintf("stopped describing unreachable inodes after %d; the counts remain complete",
					c.maxOrphans),
			})
		}
		return
	}

	c.orphans = append(c.orphans, RecoverableInode{
		InodeNumber:     inodeNumber,
		Class:           class,
		AllocationGroup: allocationGroup,
		UnlinkedBucket:  bucket,
	})
}

func countTrue(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

// describeOrphans fills in what each unreachable inode actually is, and gives
// the ones inside orphaned directories a path relative to the directory they
// were found in.
func (v *Volume) describeOrphans(ctx context.Context, orphans []RecoverableInode,
	reachable map[uint64]*reachableInode, options InodeCompletenessOptions) []ReportAnomaly {

	var anomalies []ReportAnomaly
	index := make(map[uint64]int, len(orphans))
	for position := range orphans {
		index[orphans[position].InodeNumber] = position
	}

	for position := range orphans {
		if err := ctx.Err(); err != nil {
			return anomalies
		}
		v.describeOrphan(&orphans[position], reachable)
	}

	if options.SkipOrphanedDirectoryDescent {
		return anomalies
	}
	return append(anomalies, v.descendOrphanedDirectories(ctx, orphans, index)...)
}

// describeOrphan opens one unreachable inode and records what it is.
func (v *Volume) describeOrphan(orphan *RecoverableInode, reachable map[uint64]*reachableInode) {
	inode, err := v.OpenInode(orphan.InodeNumber)
	if err != nil {
		orphan.Anomalies = append(orphan.Anomalies, ReportAnomaly{
			Code:     "ORPHAN_INODE_UNREADABLE",
			Severity: SeverityMedium,
			Message: fmt.Sprintf("inode %d is allocated but could not be opened: %v",
				orphan.InodeNumber, err),
			Inode: orphan.InodeNumber,
		})
		return
	}

	orphan.Type = fileTypeName(inode.FileMode)
	orphan.FileMode = inode.FileMode
	orphan.Size = inode.Size
	orphan.OwnerID = inode.OwnerID
	orphan.GroupID = inode.GroupID
	orphan.NumberOfLinks = inode.NumberOfLinks
	orphan.Generation = inode.Generation
	orphan.ModificationTime = inode.ModificationTime()
	orphan.InodeChangeTime = inode.InodeChangeTime()

	if !inode.IsDirectory() {
		return
	}

	parent, err := v.DirectoryParentInode(orphan.InodeNumber)
	if err != nil {
		orphan.Anomalies = append(orphan.Anomalies, ReportAnomaly{
			Code:     "ORPHAN_PARENT_UNREADABLE",
			Severity: SeverityLow,
			Message: fmt.Sprintf("the parent link of orphaned directory %d could not be read: %v",
				orphan.InodeNumber, err),
			Inode: orphan.InodeNumber,
		})
		return
	}

	orphan.ParentInodeNumber = parent
	if entry, present := reachable[parent]; present {
		orphan.ParentPath = entry.path
	}
}

// descendOrphanedDirectories names what an orphaned directory contains.
//
// Without this, every file inside a lost directory is reported as an
// independent unreferenced inode with no context. With it, the subtree keeps
// its shape: the names and the structure survive in the directory itself, even
// though nothing points at the directory any more.
func (v *Volume) descendOrphanedDirectories(ctx context.Context, orphans []RecoverableInode,
	index map[uint64]int) []ReportAnomaly {

	var anomalies []ReportAnomaly

	type pending struct {
		inodeNumber uint64
		root        uint64
		path        string
	}

	// Only directories that are not themselves inside another orphaned
	// directory start a descent, so each subtree is rooted once.
	claimed := make(map[uint64]bool, len(orphans))
	var queue []pending
	for position := range orphans {
		orphan := &orphans[position]
		if orphan.Type != InodeTypeDirectory {
			continue
		}
		if _, parentIsOrphan := index[orphan.ParentInodeNumber]; parentIsOrphan {
			continue
		}
		queue = append(queue, pending{inodeNumber: orphan.InodeNumber, root: orphan.InodeNumber})
	}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return anomalies
		}
		current := queue[len(queue)-1]
		queue = queue[:len(queue)-1]

		if claimed[current.inodeNumber] {
			continue
		}
		claimed[current.inodeNumber] = true

		entries, err := v.ListDirectoryEntries(current.inodeNumber)
		if err != nil {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "ORPHAN_DIRECTORY_UNREADABLE",
				Severity: SeverityMedium,
				Message: fmt.Sprintf("orphaned directory %d could not be listed, so what it holds stays unnamed: %v",
					current.inodeNumber, err),
				Inode: current.inodeNumber,
			})
			continue
		}

		for _, entry := range entries {
			if entry.Name == "." || entry.Name == ".." {
				continue
			}
			position, isOrphan := index[entry.InodeNumber]
			if !isOrphan {
				continue
			}

			child := &orphans[position]
			childPath := joinPath(current.path, entry.Name)
			if child.RecoveredPath == "" {
				child.RecoveredPath = childPath
				child.RecoveredPathRoot = current.root
			}
			if child.Type == InodeTypeDirectory && !claimed[child.InodeNumber] {
				queue = append(queue, pending{
					inodeNumber: child.InodeNumber,
					root:        current.root,
					path:        childPath,
				})
			}
		}
	}
	return anomalies
}
