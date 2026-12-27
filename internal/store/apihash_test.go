package store

import (
	"bytes"
	"testing"
)

func TestEncodeUnitBlob_APIHash_RoundTripsAndEndsTheBlob(t *testing.T) {
	plain := UnitBlob{Facts: []byte("facts"), Export: []byte("export"), Report: []byte("report")}
	keyed := plain
	keyed.APIHash = 42

	without, with := EncodeUnitBlob(&plain), EncodeUnitBlob(&keyed)
	// A blob without the hash is a prefix of one with it, so that either reads
	// as the other's version would.
	if len(with) != len(without)+8 || !bytes.Equal(with[:len(without)], without) {
		t.Fatalf("blob with the hash is %d bytes, without %d, want the same followed by 8", len(with), len(without))
	}
	for name, encoded := range map[string][]byte{"without": without, "with": with} {
		u, err := DecodeUnitBlob(encoded)
		if err != nil {
			t.Fatalf("%s: DecodeUnitBlob: %v", name, err)
		}
		want := uint64(0)
		if name == "with" {
			want = 42
		}
		if u.APIHash != want || string(u.Report) != "report" || string(u.Export) != "export" {
			t.Errorf("%s: APIHash %d, export %q, report %q, want %d, export, report", name, u.APIHash, u.Export, u.Report, want)
		}
	}
}
