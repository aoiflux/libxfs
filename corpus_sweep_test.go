package libxfs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Opening a committed fixture means inflating a gzip: the corpus is 7 GiB of
// images, one of them a gibibyte on its own, and that inflate dwarfs every
// assertion made against the volume afterwards. Each corpus-wide check used to
// sweep the corpus itself, so the whole 7 GiB was inflated once per check -
// which took the package past the default 10 minute `go test` timeout under
// -race, on a suite whose checks are individually cheap.
//
// So the sweep happens once and every corpus-wide check rides along on it. A
// check appears here rather than as its own Test function; it keeps its old
// name as a subtest name, so `go test -run` still selects it and a failure
// still says which criterion broke and on which fixture.
//
// Add a check here when it needs every fixture. Write an ordinary Test when it
// needs one named fixture: TestFileOffsetIsGapFreeForRegularFiles opens only
// "files" and belongs where it is.

// corpusWideCheck is one assertion made against every committed fixture.
//
// It is handed an already-open volume that it must not close, and must be
// read-only with respect to it: the same volume is passed to every other check
// for that fixture.
type corpusWideCheck struct {
	name  string
	check func(t *testing.T, caseName string, v *Volume)
}

// TestCorpusWideInvariants runs every corpus-wide check against every fixture,
// inflating each fixture exactly once.
func TestCorpusWideInvariants(t *testing.T) {
	// Two of the checks are only meaningful over the corpus as a whole: one
	// needs a directory whose runs have gaps and another needs some inode with
	// fragments, and neither is promised by any single fixture. They count what
	// they saw here and the totals are judged after the sweep.
	var (
		fragmentsCompared int
		sumDisagreements  int
	)

	checks := []corpusWideCheck{
		{"FileOffsetMatchesLogicalBlock", checkFileOffsetMatchesLogicalBlock},
		{"FileOffsetIsGapFreeEverywhere", checkFileOffsetIsGapFreeEverywhere},
		{"FileOffsetIsAuthoritativeWhereTheSumIsNot", func(t *testing.T, caseName string, v *Volume) {
			sumDisagreements += checkFileOffsetIsAuthoritativeWhereTheSumIsNot(t, caseName, v)
		}},
		{"DataRunsAgreeWithReportFragments", func(t *testing.T, caseName string, v *Volume) {
			fragmentsCompared += checkDataRunsAgreeWithReportFragments(t, caseName, v)
		}},
		{"CapabilitiesMatchSuperblockFeatureWords", checkCapabilitiesMatchSuperblockFeatureWords},
	}

	swept := forEachFixtureVolume(t, func(t *testing.T, caseName string, v *Volume) {
		for _, check := range checks {
			t.Run(check.name, func(t *testing.T) {
				check.check(t, caseName, v)
			})
		}
	})
	if swept == 0 {
		return
	}

	// DataRuns and InodeForensicReport().Fragments are the two paths the
	// InodeFragment alias exists to keep from drifting. A run of this test that
	// compared nothing would report success without having compared them.
	if fragmentsCompared == 0 {
		t.Error("no inode produced a single fragment, so the two extent paths were " +
			"never actually compared")
	} else {
		t.Logf("compared %d ranges across DataRuns and InodeForensicReport", fragmentsCompared)
	}

	if sumDisagreements == 0 {
		t.Log("no committed fixture holds a multi-block directory with gaps, so " +
			"FileOffset was never shown to beat a running sum")
	} else {
		t.Logf("FileOffset disagreed with a running sum on %d directory runs, which "+
			"is the derivation it replaces", sumDisagreements)
	}
}

// forEachFixtureVolume runs fn against every committed corpus image, and
// returns how many it found.
//
// The image is inflated here and the volume opened here, because that cost is
// exactly what the single sweep exists to pay only once.
func forEachFixtureVolume(t *testing.T, fn func(t *testing.T, caseName string, v *Volume)) int {
	t.Helper()

	entries, err := os.ReadDir(fixtureCorpusDir)
	if err != nil {
		t.Skipf("no fixture corpus: %v", err)
	}

	found := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(fixtureCorpusDir, entry.Name(), "image.img.gz")
		if _, err := os.Stat(path); err != nil {
			continue
		}
		found++

		caseName := entry.Name()
		t.Run(caseName, func(t *testing.T) {
			image := decompressFixtureImage(t, path)
			volume, err := Open(bytes.NewReader(image))
			if err != nil {
				t.Fatalf("opening %s: %v", caseName, err)
			}
			defer volume.Close()
			fn(t, caseName, volume)
		})
	}
	if found == 0 {
		t.Skip("no committed fixture images")
	}
	return found
}
