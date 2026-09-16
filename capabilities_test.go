package libxfs

// Capability introspection.
//
// The claim worth testing is not that the fields are populated - that is
// trivially true of a hardcoded struct - but that they are read from the volume.
// So the assertions below are comparative: fixtures that differ on disk must
// differ in what they report, along three independent axes.
//
//   - v4 versus v5 separates the format generations: birth times, metadata
//     checksums and the whole v5 feature-word family.
//   - v4 versus v4noftype separates two images of the same generation that
//     differ only in one sb_features2 bit, which no format-version check could
//     tell apart.
//   - sparse versus nosparse separates two v5 images that differ in exactly one
//     bit of sb_features_incompat, and in nothing else at all.
//
// A hardcoded table keyed on the format version passes the first and fails the
// other two, which is the point of having all three.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// openCapabilityFixture opens one committed fixture, or skips.
func openCapabilityFixture(t *testing.T, caseName string) *Volume {
	t.Helper()

	path := filepath.Join(fixtureCorpusDir, caseName, "image.img.gz")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("fixture %s has no committed image", caseName)
	}
	volume, err := Open(bytes.NewReader(decompressFixtureImage(t, path)))
	if err != nil {
		t.Fatalf("opening %s: %v", caseName, err)
	}
	t.Cleanup(func() { _ = volume.Close() })
	return volume
}

// TestCapabilitiesDifferBetweenFormatVersions is the S9 acceptance criterion.
func TestCapabilitiesDifferBetweenFormatVersions(t *testing.T) {
	v4 := openCapabilityFixture(t, "v4").Capabilities()
	v5 := openCapabilityFixture(t, "files").Capabilities()

	if v4.FormatVersion != 4 {
		t.Fatalf("the v4 fixture reports format version %d", v4.FormatVersion)
	}
	if v5.FormatVersion != 5 {
		t.Fatalf("the v5 fixture reports format version %d", v5.FormatVersion)
	}

	// Each of these is a different mechanism: an inode-layout fact, a metadata
	// fact, and three separate bits of sb_features_incompat and
	// sb_features_ro_compat. A value that came out of a constant rather than
	// the superblock would agree on all of them.
	differing := []struct {
		name     string
		v4, v5   bool
		expectV4 bool
		expectV5 bool
	}{
		{"CreationTimes", v4.CreationTimes, v5.CreationTimes, false, true},
		{"MetadataChecksums", v4.MetadataChecksums, v5.MetadataChecksums, false, true},
		{"BigTimestamps", v4.BigTimestamps, v5.BigTimestamps, false, true},
		{"SparseInodes", v4.SparseInodes, v5.SparseInodes, false, true},
		{"Reflink", v4.Reflink, v5.Reflink, false, true},
		{"FreeInodeBtree", v4.FreeInodeBtree, v5.FreeInodeBtree, false, true},
		{"ReverseMapping", v4.ReverseMapping, v5.ReverseMapping, false, true},
	}
	for _, field := range differing {
		if field.v4 != field.expectV4 {
			t.Errorf("v4 %s = %v, want %v", field.name, field.v4, field.expectV4)
		}
		if field.v5 != field.expectV5 {
			t.Errorf("v5 %s = %v, want %v", field.name, field.v5, field.expectV5)
		}
		if field.v4 == field.v5 {
			t.Errorf("%s is the same on v4 and v5, so it is not being read from the volume",
				field.name)
		}
	}

	// DirectoryEntryFileTypes is deliberately NOT in that list. The v4 corpus
	// image has ftype enabled, so it reports true on both generations - which
	// is exactly why the within-generation test below exists to pin it.
	if !v4.DirectoryEntryFileTypes || !v5.DirectoryEntryFileTypes {
		t.Error("both corpus images have ftype enabled and should report it")
	}

	// A v4 superblock has no feature words at all, so every v5-only feature
	// must read false there regardless of what the image otherwise contains.
	v5Only := map[string]bool{
		"SparseInodes":         v4.SparseInodes,
		"BigTimestamps":        v4.BigTimestamps,
		"LargeExtentCounts":    v4.LargeExtentCounts,
		"SeparateMetadataUUID": v4.SeparateMetadataUUID,
		"Reflink":              v4.Reflink,
		"FreeInodeBtree":       v4.FreeInodeBtree,
		"ReverseMapping":       v4.ReverseMapping,
	}
	for name, value := range v5Only {
		if value {
			t.Errorf("v4 %s = true, but a v4 superblock has no feature words", name)
		}
	}

	// The format constants must agree, or they are not constants.
	if v4.CaseSensitive != v5.CaseSensitive ||
		v4.UnicodeNames != v5.UnicodeNames ||
		v4.Compression != v5.Compression ||
		v4.SparseFiles != v5.SparseFiles ||
		v4.ExtendedAttributes != v5.ExtendedAttributes ||
		v4.SubSecondTimestamps != v5.SubSecondTimestamps ||
		v4.TimezoneOffsets != v5.TimezoneOffsets {
		t.Error("a field documented as a format constant differs between v4 and v5")
	}
}

// TestCapabilitiesDifferWithinOneFormatVersion is the second axis: two v4
// images differing only in the ftype feature bit.
//
// This is the assertion a format-version lookup table cannot pass. It also
// pins the one capability XFS records in sb_features2 rather than in the v5
// feature words.
func TestCapabilitiesDifferWithinOneFormatVersion(t *testing.T) {
	withFtype := openCapabilityFixture(t, "v4").Capabilities()
	withoutFtype := openCapabilityFixture(t, "v4noftype").Capabilities()

	if withFtype.FormatVersion != withoutFtype.FormatVersion {
		t.Fatalf("the two fixtures are not the same format version: %d and %d",
			withFtype.FormatVersion, withoutFtype.FormatVersion)
	}
	if withFtype.DirectoryEntryFileTypes == withoutFtype.DirectoryEntryFileTypes {
		t.Fatalf("both v4 fixtures report DirectoryEntryFileTypes = %v, so the value "+
			"is not being read from sb_features2", withFtype.DirectoryEntryFileTypes)
	}
	if !withFtype.DirectoryEntryFileTypes {
		t.Error("the ftype fixture reports no directory entry file types")
	}
	if withoutFtype.DirectoryEntryFileTypes {
		t.Error("the noftype fixture reports directory entry file types")
	}
}

// TestCapabilitiesDifferOnASingleFeatureBit is the sharpest axis of the three.
//
// The sparse and nosparse fixtures are both v5, made by the same mkfs, and
// differ in exactly one bit of sb_features_incompat. Nothing keyed on the
// format version can tell them apart, so a capability set that reports them
// identically is not reading the feature words at all.
func TestCapabilitiesDifferOnASingleFeatureBit(t *testing.T) {
	sparse := openCapabilityFixture(t, "sparse").Capabilities()
	nosparse := openCapabilityFixture(t, "nosparse").Capabilities()

	if sparse.FormatVersion != nosparse.FormatVersion {
		t.Fatalf("the two fixtures are not the same format version: %d and %d",
			sparse.FormatVersion, nosparse.FormatVersion)
	}
	if !sparse.SparseInodes {
		t.Error("the sparse fixture reports no sparse inodes")
	}
	if nosparse.SparseInodes {
		t.Error("the nosparse fixture reports sparse inodes")
	}

	// Everything else about the two must agree, or the difference proved
	// nothing about this bit in particular.
	sparse.SparseInodes, nosparse.SparseInodes = false, false
	if sparse != nosparse {
		t.Errorf("the two fixtures differ in more than the sparse-inode bit; "+
			"sparse reports %+v and nosparse reports %+v", sparse, nosparse)
	}
}

// TestCapabilitiesMatchSuperblockFeatureWords checks, across every committed
// fixture, that each volume-state field agrees with the superblock predicate it
// claims to come from. It is what stops a field drifting away from its own
// documentation.
func TestCapabilitiesMatchSuperblockFeatureWords(t *testing.T) {
	forEachFixtureVolume(t, func(t *testing.T, caseName string, v *Volume) {
		capabilities := v.Capabilities()
		superblock := v.Superblock()

		checks := []struct {
			name       string
			got, want  bool
			sourceNote string
		}{
			{"CreationTimes", capabilities.CreationTimes, superblock.FormatVersion == 5, "v5 only"},
			{"MetadataChecksums", capabilities.MetadataChecksums, superblock.FormatVersion == 5, "v5 only"},
			{"Journaled", capabilities.Journaled, superblock.HasInternalLog(), "sb_logstart"},
			{"BigTimestamps", capabilities.BigTimestamps, superblock.HasBigTimestamps(), "sb_features_incompat"},
			{"LargeExtentCounts", capabilities.LargeExtentCounts, superblock.HasLargeExtentCounts(), "sb_features_incompat"},
			{"SparseInodes", capabilities.SparseInodes, superblock.HasSparseInodes(), "sb_features_incompat"},
			{"SeparateMetadataUUID", capabilities.SeparateMetadataUUID, superblock.HasMetaUUID(), "sb_features_incompat"},
			{"Reflink", capabilities.Reflink, superblock.HasReflink(), "sb_features_ro_compat"},
			{"FreeInodeBtree", capabilities.FreeInodeBtree, superblock.HasFreeInodeBtree(), "sb_features_ro_compat"},
			{"ReverseMapping", capabilities.ReverseMapping, superblock.HasReverseMapping(), "sb_features_ro_compat"},
			{"NeedsRepair", capabilities.NeedsRepair, superblock.NeedsRepair(), "sb_features_incompat"},
		}
		for _, check := range checks {
			if check.got != check.want {
				t.Errorf("%s: %s = %v, but %s says %v",
					caseName, check.name, check.got, check.sourceNote, check.want)
			}
		}

		if capabilities.FormatVersion != superblock.FormatVersion {
			t.Errorf("%s: reported format version %d, superblock says %d",
				caseName, capabilities.FormatVersion, superblock.FormatVersion)
		}
	})
}

// TestCapabilitiesAreSnakeCaseJSON keeps the family's tag convention.
func TestCapabilitiesAreSnakeCaseJSON(t *testing.T) {
	encoded, err := json.Marshal(Capabilities{})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshalling: %v", err)
	}
	if len(decoded) == 0 {
		t.Fatal("Capabilities marshalled to nothing")
	}

	camel := regexp.MustCompile(`[a-z][A-Z]`)
	for key := range decoded {
		if camel.MatchString(key) {
			t.Errorf("json key %q is camelCase; this family tags in snake_case", key)
		}
	}
}

// TestCapabilitiesOnUnparsedVolume checks the documented fallback: the format
// constants survive, and nothing volume-dependent is invented.
func TestCapabilitiesOnUnparsedVolume(t *testing.T) {
	var volume *Volume
	capabilities := volume.Capabilities()

	if !capabilities.CaseSensitive || !capabilities.SparseFiles || !capabilities.HardLinks {
		t.Error("the format constants were not reported")
	}
	if capabilities.FormatVersion != 0 || capabilities.CreationTimes ||
		capabilities.MetadataChecksums || capabilities.Journaled {
		t.Error("a volume-dependent capability was reported without a superblock")
	}
}
