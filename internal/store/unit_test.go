package store

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"slices"
	"testing"
)

func TestUnitBlobRoundTrip(t *testing.T) {
	want := UnitBlob{
		Facts:  []byte("facts-bytes"),
		Export: []byte("export-bytes-longer-than-facts"),
		Files: []FileStat{
			{Path: "a.go", Size: 10, ModTimeNanos: 111},
			{Path: "sub/b.go", Size: 20, ModTimeNanos: 222},
		},
		Index: PackageIndexEntries{
			Names: []NameEntry{
				{Name: "Foo", IDHash: 1},
				{Name: "Bar", IDHash: 2},
			},
			Methods: []MethodSymbolEntry{
				{Name: "String", Entry: MethodEntry{PkgHash: 10, TypeSymbolIDHash: 20, MethodPkgHash: 30, MethodIDHash: 40, Fingerprint: 50}},
			},
			SymStrs: []SymStrEntry{
				{IDHash: 1, SymbolID: "pkg#Foo"},
				{IDHash: 2, SymbolID: "pkg#Bar"},
			},
			Postings: []PostingEntry{
				{TargetPkgHash: 100, TargetIDHash: 200, File: "a.go", Line: 5, Col: 1, EndCol: 4},
			},
		},
		Report:  []byte("report-bytes"),
		APIHash: 7,
	}

	encoded := EncodeUnitBlob(&want)
	got, err := DecodeUnitBlob(encoded)
	if err != nil {
		t.Fatalf("DecodeUnitBlob() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DecodeUnitBlob() = %+v, want %+v", got, want)
	}

	off, ln, err := UnitFactsRange(encoded)
	if err != nil || !bytes.Equal(encoded[off:off+ln], want.Facts) {
		t.Errorf("UnitFactsRange() = %d, %d, %v, want the range of %q", off, ln, err, want.Facts)
	}
	facts, export, err := UnitFactsAndExport(encoded)
	if err != nil || !bytes.Equal(facts, want.Facts) || !bytes.Equal(export, want.Export) {
		t.Errorf("UnitFactsAndExport() = %q, %q, %v, want %q, %q", facts, export, err, want.Facts, want.Export)
	}
	if _, _, err := UnitFactsAndExport(encoded[:unitHeaderSize+len(want.Facts)]); err == nil {
		t.Error("UnitFactsAndExport() of a blob cut before its export data succeeded")
	}
}

func TestUnitBlobEmpty(t *testing.T) {
	encoded := EncodeUnitBlob(&UnitBlob{})
	got, err := DecodeUnitBlob(encoded)
	if err != nil {
		t.Fatalf("DecodeUnitBlob() error = %v", err)
	}
	if len(got.Facts) != 0 || len(got.Export) != 0 || len(got.Files) != 0 {
		t.Errorf("DecodeUnitBlob(empty) = %+v, want all empty", got)
	}
}

// A blob of the previous version has a narrower per-method record, which would
// be misread rather than fail on its own.
func TestUnitBlob_RejectsUnreadableBlobs(t *testing.T) {
	encoded := EncodeUnitBlob(&UnitBlob{Facts: []byte("hello"), Files: []FileStat{{Path: "a.go", Size: 1, ModTimeNanos: 2}}})
	old := slices.Clone(encoded)
	binary.LittleEndian.PutUint16(old[4:6], unitVersion-1)

	for name, blob := range map[string][]byte{"shorter than the header": []byte("short"), "older version": old} {
		if _, _, err := UnitFactsRange(blob); err == nil {
			t.Errorf("UnitFactsRange(%s) = nil error, want an error", name)
		}
		if _, err := DecodeUnitBlob(blob); err == nil {
			t.Errorf("DecodeUnitBlob(%s) = nil error, want an error", name)
		}
	}
	if _, err := DecodeUnitBlob(encoded[:len(encoded)-2]); err == nil {
		t.Error("DecodeUnitBlob(truncated) = nil error, want an error")
	}
}
