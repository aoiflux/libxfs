package libxfs

// Schema version and provenance on the report root.
//
// A report is evidence, and evidence is read back by tools that were not built
// alongside it. The version is what lets such a tool decide whether it
// understands the document before it starts interpreting fields, rather than
// discovering a changed shape by misreading one.

import (
	"encoding/json"
	"regexp"
	"testing"
)

// TestReportCarriesSchemaVersion is the S10 acceptance criterion: the version
// survives a round trip and is non-zero.
func TestReportCarriesSchemaVersion(t *testing.T) {
	volume, err := Open(&mockReaderAt{data: buildMinimalReportDisk()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer volume.Close()

	report, err := volume.Report()
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if report.SchemaVersion == 0 {
		t.Fatal("the report carries no schema version")
	}
	if report.SchemaVersion != ReportSchemaVersion {
		t.Fatalf("SchemaVersion = %d, want ReportSchemaVersion (%d)",
			report.SchemaVersion, ReportSchemaVersion)
	}

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}

	var decoded XFSReport
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshalling: %v", err)
	}
	if decoded.SchemaVersion != report.SchemaVersion {
		t.Fatalf("SchemaVersion did not survive the round trip: %d became %d",
			report.SchemaVersion, decoded.SchemaVersion)
	}

	// A consumer reads the raw key, not the Go field, so the key itself has to
	// be there under the name the family agreed on.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("unmarshalling into a map: %v", err)
	}
	if _, ok := raw["schema_version"]; !ok {
		t.Fatalf("the encoded report has no schema_version key; it has %v", keysOf(raw))
	}
}

// TestReportCarriesProvenance checks the other half of the request: a document
// must say which library produced it and when, alongside how.
func TestReportCarriesProvenance(t *testing.T) {
	volume, err := Open(&mockReaderAt{data: buildMinimalReportDisk()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer volume.Close()

	report, err := volume.Report()
	if err != nil {
		t.Fatalf("Report: %v", err)
	}

	if report.Provenance.LibraryVersion == "" {
		t.Error("the report does not say which library version produced it")
	}
	if report.Provenance.LibraryVersion != Version {
		t.Errorf("LibraryVersion = %q, want Version (%q)",
			report.Provenance.LibraryVersion, Version)
	}
	if report.GeneratedAt.IsZero() {
		t.Error("the report does not say when it was generated")
	}

	// The library version and the schema version are different facts, and a
	// consumer must be able to tell them apart. Pinning that they are stored
	// separately is the whole reason for having both.
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	var raw struct {
		SchemaVersion int `json:"schema_version"`
		Provenance    struct {
			LibraryVersion string `json:"library_version"`
		} `json:"provenance"`
	}
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("unmarshalling: %v", err)
	}
	if raw.SchemaVersion == 0 || raw.Provenance.LibraryVersion == "" {
		t.Fatalf("the two versions did not both survive encoding: %+v", raw)
	}
}

// untaggedReportSubtrees are the keys under which a struct carrying no json
// tags at all is serialised into the report.
//
// Two types reachable from the report root have never been tagged, so they
// encode in Go field names: FragmentationReport, under each file's
// "Fragmentation", and DirectoryRecord, in each directory artifact's "Records".
// They come out PascalCase - "PhysicalFragmentRuns", "LogicalOffset" - which
// matches no library in this family, libxfs included.
//
// They are left alone deliberately. Renaming them would change the on-the-wire
// shape of every report libxfs has ever produced, which is a breaking change
// nobody asked for; it belongs in a release that says so and bumps
// [ReportSchemaVersion]. Recording it here means the next person to look finds
// a stated decision rather than an oversight.
var untaggedReportSubtrees = map[string]bool{
	"fragmentation": true,
	"records":       true,
}

// TestReportJSONIsSnakeCase keeps the tagged part of the report tree on the
// family's convention.
func TestReportJSONIsSnakeCase(t *testing.T) {
	tree := marshalMinimalReport(t)

	camel := regexp.MustCompile(`[a-z][A-Z]`)
	var walk func(node any, path string)
	walk = func(node any, path string) {
		switch typed := node.(type) {
		case map[string]any:
			for key, value := range typed {
				// The key itself is always checked. Only the descent into a
				// known-untagged subtree is skipped, so a new untagged struct
				// anywhere else still fails.
				if camel.MatchString(key) || isPascalCase(key) {
					t.Errorf("json key %q at %s is not snake_case", key, path)
				}
				if untaggedReportSubtrees[key] {
					continue
				}
				walk(value, path+"/"+key)
			}
		case []any:
			for _, value := range typed {
				walk(value, path)
			}
		}
	}
	walk(tree, "")
}

// TestUntaggedReportSubtreesAreStillUntagged pins the exception above.
//
// If someone tags those structs, this fails and makes them confront the
// breaking change rather than shipping it by accident. If someone adds a third
// untagged struct to the report, the test above fails instead.
func TestUntaggedReportSubtreesAreStillUntagged(t *testing.T) {
	tree, ok := marshalMinimalReport(t).(map[string]any)
	if !ok {
		t.Fatal("the report did not encode as an object")
	}

	files, ok := tree["files"].([]any)
	if !ok || len(files) == 0 {
		t.Fatal("the report holds no files")
	}
	file, ok := files[0].(map[string]any)
	if !ok {
		t.Fatal("a file report did not encode as an object")
	}
	fragmentation, ok := file["fragmentation"].(map[string]any)
	if !ok {
		t.Fatal("a file report carries no fragmentation object")
	}
	if _, ok := fragmentation["PhysicalFragmentRuns"]; !ok {
		t.Errorf("FragmentationReport no longer encodes in Go field names; if that was "+
			"deliberate it is a breaking change to the report schema and "+
			"ReportSchemaVersion (%d) must move with it", ReportSchemaVersion)
	}
}

// isPascalCase reports whether a key begins with an upper-case letter, which is
// what an untagged Go field encodes as.
func isPascalCase(key string) bool {
	return key != "" && key[0] >= 'A' && key[0] <= 'Z'
}

// marshalMinimalReport builds a report over the synthetic disk and decodes it
// back into a generic tree.
func marshalMinimalReport(t *testing.T) any {
	t.Helper()

	volume, err := Open(&mockReaderAt{data: buildMinimalReportDisk()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer volume.Close()

	report, err := volume.ReportWithOptions(ReportOptions{
		IncludeDirectoryArtifacts: true,
	})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	var tree any
	if err := json.Unmarshal(encoded, &tree); err != nil {
		t.Fatalf("unmarshalling: %v", err)
	}
	return tree
}

// TestByteRangeJSONRoundTrip pins the tag added this round alongside the rest.
func TestByteRangeJSONRoundTrip(t *testing.T) {
	want := ByteRange{
		StartOffset: 4096, EndOffset: 8192, LengthBytes: 4096,
		FileOffset: 12288, LogicalBlockNumber: 3, PhysicalBlockNumber: 1,
		NumberOfBlocks: 1, IsSparse: false, IsUnwritten: true,
	}

	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("unmarshalling into a map: %v", err)
	}
	if _, ok := raw["file_offset"]; !ok {
		t.Fatalf("the encoded range has no file_offset key; it has %v", keysOf(raw))
	}

	var got ByteRange
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("unmarshalling: %v", err)
	}
	if got != want {
		t.Fatalf("the range did not survive the round trip:\n%+v\n%+v", want, got)
	}

	// An InodeFragment is the same type, so it must decode the same bytes into
	// the same value. If the alias were ever replaced by a distinct struct this
	// is where it would show.
	var fragment InodeFragment
	if err := json.Unmarshal(encoded, &fragment); err != nil {
		t.Fatalf("unmarshalling into an InodeFragment: %v", err)
	}
	if fragment != want {
		t.Fatal("InodeFragment and ByteRange no longer decode identically")
	}
}

// keysOf lists a decoded object's keys, for failure messages.
func keysOf(raw map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	return keys
}
