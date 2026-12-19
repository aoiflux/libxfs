package libxfs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// collectWalk runs a walk and returns "path inode parent" lines in visit order.
func collectWalk(t *testing.T, volume *Volume, rootInode uint64) []string {
	t.Helper()

	var seen []string
	err := volume.Walk(context.Background(), rootInode,
		func(path string, parentInode uint64, entry DirectoryEntry) error {
			seen = append(seen, fmt.Sprintf("%s %d %d", path, entry.InodeNumber, parentInode))
			return nil
		})
	if err != nil {
		t.Fatalf("Walk failed: %v", err)
	}
	return seen
}

// walkFixtureTreeOrder is what a walk of newWalkFixtureTree visits, as
// "path inode parent": depth first, siblings in name order, the root itself
// not visited, and the twice-named inode reached once under the path the walk
// found first.
var walkFixtureTreeOrder = []string{
	"/alpha.txt 34 32",
	"/empty 36 32",
	"/mid 35 32",
	"/mid/nested 37 35",
	"/mid/nested/again.dat 38 37",
	"/zulu.bin 33 32",
}

func TestWalkVisitsEveryEntryInOrder(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	got := collectWalk(t, volume, fixtureRootInode)
	want := walkFixtureTreeOrder
	if len(got) != len(want) {
		t.Fatalf("walk visited %d entries, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("visit %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestWalkAgreesWithReportDiscovery is the tie between the two callers of the
// shared traversal: whatever a report says a volume holds, a walk must find.
func TestWalkAgreesWithReportDiscovery(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	var walked []uint64
	err := volume.Walk(context.Background(), fixtureRootInode,
		func(path string, parentInode uint64, entry DirectoryEntry) error {
			walked = append(walked, entry.InodeNumber)
			return nil
		})
	if err != nil {
		t.Fatalf("Walk failed: %v", err)
	}
	// The walk skips the root; the report keeps it.
	walked = append(walked, fixtureRootInode)

	report, err := volume.Report()
	if err != nil {
		t.Fatalf("Report failed: %v", err)
	}
	var reported []uint64
	for _, file := range report.Files {
		reported = append(reported, file.InodeNumber)
	}

	sort.Slice(walked, func(i, j int) bool { return walked[i] < walked[j] })
	sort.Slice(reported, func(i, j int) bool { return reported[i] < reported[j] })

	if len(walked) != len(reported) {
		t.Fatalf("walk found %v, report found %v", walked, reported)
	}
	for i := range walked {
		if walked[i] != reported[i] {
			t.Fatalf("walk found %v, report found %v", walked, reported)
		}
	}
}

// TestWalkFillsGeneration is the half of S2 that a directory entry cannot
// supply on its own.
func TestWalkFillsGeneration(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	generations := map[string]uint32{}
	err := volume.Walk(context.Background(), fixtureRootInode,
		func(path string, parentInode uint64, entry DirectoryEntry) error {
			generations[path] = entry.Generation
			return nil
		})
	if err != nil {
		t.Fatalf("Walk failed: %v", err)
	}

	// newWalkFixtureTree stamps di_gen as inode*7 on the three files.
	for path, inode := range map[string]uint64{
		"/zulu.bin":             fixtureFirstInode,
		"/alpha.txt":            fixtureFirstInode + 1,
		"/mid/nested/again.dat": fixtureFirstInode + 5,
	} {
		want := uint32(inode) * 7
		if generations[path] != want {
			t.Errorf("%s generation = %d, want %d", path, generations[path], want)
		}
	}
}

func TestWalkSkipDirectoryPrunesSubtree(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	var seen []string
	err := volume.Walk(context.Background(), fixtureRootInode,
		func(path string, parentInode uint64, entry DirectoryEntry) error {
			seen = append(seen, path)
			if path == "/mid" {
				return ErrSkipDirectory
			}
			return nil
		})
	if err != nil {
		t.Fatalf("Walk failed: %v", err)
	}

	for _, path := range seen {
		if strings.HasPrefix(path, "/mid/") {
			t.Errorf("ErrSkipDirectory did not prune %q", path)
		}
	}
	// Pruning one subtree must not end the walk.
	if !contains(seen, "/zulu.bin") {
		t.Errorf("the walk stopped at the pruned directory: %v", seen)
	}
}

func TestWalkPropagatesCallbackError(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	sentinel := errors.New("stop here")
	visits := 0
	err := volume.Walk(context.Background(), fixtureRootInode,
		func(path string, parentInode uint64, entry DirectoryEntry) error {
			visits++
			return sentinel
		})
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want the callback error", err)
	}
	if visits != 1 {
		t.Errorf("the walk made %d visits after the callback failed, want 1", visits)
	}
}

func TestWalkHonoursContextAndClose(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err := volume.Walk(cancelled, fixtureRootInode,
		func(string, uint64, DirectoryEntry) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	if err := volume.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	err = volume.Walk(context.Background(), fixtureRootInode,
		func(string, uint64, DirectoryEntry) error { return nil })
	if err != ErrVolumeClosed {
		t.Fatalf("err = %v, want ErrVolumeClosed", err)
	}
}

func TestWalkWithOptionsReportsCapAsAnomaly(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	visits := 0
	anomalies, err := volume.WalkWithOptions(context.Background(), fixtureRootInode,
		WalkOptions{MaxEntries: 3},
		func(string, uint64, DirectoryEntry) error {
			visits++
			return nil
		})
	if err != nil {
		t.Fatalf("WalkWithOptions failed: %v", err)
	}
	// The cap counts inodes visited, and the root is one of them even though
	// the callback never sees it.
	if visits != 2 {
		t.Errorf("made %d callbacks under a cap of 3, want 2", visits)
	}

	found := false
	for _, anomaly := range anomalies {
		if anomaly.Code == "MAX_ENTRIES_REACHED" {
			found = true
		}
	}
	if !found {
		t.Fatalf("a capped walk reported no MAX_ENTRIES_REACHED anomaly: %+v", anomalies)
	}
}

// TestWalkRecoversFromUnreadableSubtree checks the default: a directory that
// will not list costs its own subtree and nothing else.
func TestWalkRecoversFromUnreadableSubtree(t *testing.T) {
	image := newWalkFixtureTree(t)

	// Destroy the "mid" directory inode's signature so that opening it fails.
	broken := uint64(fixtureFirstInode + 2)
	base := broken * fixtureInodeSize
	copy(image.data[base:base+2], []byte("XX"))

	volume := image.open(t)
	defer volume.Close()

	var seen []string
	anomalies, err := volume.WalkWithOptions(context.Background(), fixtureRootInode, WalkOptions{},
		func(path string, parentInode uint64, entry DirectoryEntry) error {
			seen = append(seen, path)
			return nil
		})
	if err != nil {
		t.Fatalf("WalkWithOptions failed: %v", err)
	}

	if !contains(seen, "/alpha.txt") || !contains(seen, "/zulu.bin") {
		t.Errorf("a damaged subtree cost unrelated entries: %v", seen)
	}
	if contains(seen, "/mid") {
		t.Errorf("the unreadable directory was reported as visited: %v", seen)
	}

	found := false
	for _, anomaly := range anomalies {
		if anomaly.Code == "INODE_OPEN_FAILED" && anomaly.Path == "/mid" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no anomaly recorded for the unreadable directory: %+v", anomalies)
	}
}

// TestWalkStrictRefusesDamage checks the opposite choice: when a missing
// subtree would read as deletion, the walk fails instead.
func TestWalkStrictRefusesDamage(t *testing.T) {
	image := newWalkFixtureTree(t)
	broken := fixtureFirstInode + 2
	base := broken * fixtureInodeSize
	copy(image.data[base:base+2], []byte("XX"))

	volume := image.open(t)
	defer volume.Close()

	_, err := volume.WalkWithOptions(context.Background(), fixtureRootInode,
		WalkOptions{Strict: true},
		func(string, uint64, DirectoryEntry) error { return nil })
	if err == nil {
		t.Fatal("a strict walk returned no error over a damaged subtree")
	}
	if !strings.Contains(err.Error(), "/mid") {
		t.Errorf("err = %v, want it to name the path that failed", err)
	}
}

func TestWalkRootUsesSuperblockRoot(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	var fromRoot, fromInode []string
	if err := volume.WalkRoot(context.Background(),
		func(path string, _ uint64, _ DirectoryEntry) error {
			fromRoot = append(fromRoot, path)
			return nil
		}); err != nil {
		t.Fatalf("WalkRoot failed: %v", err)
	}
	if err := volume.Walk(context.Background(), fixtureRootInode,
		func(path string, _ uint64, _ DirectoryEntry) error {
			fromInode = append(fromInode, path)
			return nil
		}); err != nil {
		t.Fatalf("Walk failed: %v", err)
	}

	if len(fromRoot) != len(fromInode) {
		t.Fatalf("WalkRoot saw %v, Walk saw %v", fromRoot, fromInode)
	}
	for i := range fromRoot {
		if fromRoot[i] != fromInode[i] {
			t.Fatalf("WalkRoot saw %v, Walk saw %v", fromRoot, fromInode)
		}
	}
}

func TestWalkRejectsNilCallback(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	if _, err := volume.WalkWithOptions(context.Background(), fixtureRootInode,
		WalkOptions{}, nil); err == nil {
		t.Fatal("a nil walk function was accepted")
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
