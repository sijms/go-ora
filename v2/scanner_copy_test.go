package go_ora_test

import (
	"testing"

	ora "github.com/sijms/go-ora/v2"
)

func TestBlobScanCopiesBytes(t *testing.T) {
	var blob ora.Blob
	buf := []byte("one")
	if err := blob.Scan(buf); err != nil {
		t.Fatal(err)
	}
	copy(buf, "two")
	if string(blob.Data) != "one" {
		t.Fatalf("retained bytes changed: %q", blob.Data)
	}

	if err := blob.Scan([]byte("longer")); err != nil {
		t.Fatal(err)
	}
	saved := blob.Data
	if err := blob.Scan([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if string(saved) != "longer" {
		t.Fatalf("rescan mutated saved bytes: %q", saved)
	}

	if err := blob.Scan(nil); err != nil || blob.Data != nil {
		t.Fatalf("nil scan: err=%v data=%#v", err, blob.Data)
	}
	if err := blob.Scan([]byte{}); err != nil || blob.Data == nil || len(blob.Data) != 0 {
		t.Fatalf("empty scan: err=%v data=%#v", err, blob.Data)
	}
}
