package go_ora_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/sijms/go-ora/v3/types"
)

func TestScannerCopiesBytes(t *testing.T) {
	for _, dest := range []any{new(types.Raw), new(types.Blob)} {
		t.Run(fmt.Sprintf("%T", dest), func(t *testing.T) {
			scan := func(src any) {
				t.Helper()
				if err := dest.(interface{ Scan(any) error }).Scan(src); err != nil {
					t.Fatal(err)
				}
			}
			bytesOf := func() []byte {
				return dest.(interface{ Bytes() []byte }).Bytes()
			}

			buf := []byte("one")
			scan(buf)
			copy(buf, "two")
			if string(bytesOf()) != "one" {
				t.Fatalf("retained bytes changed: %q", bytesOf())
			}
			scan([]byte("longer"))
			saved := bytesOf()
			scan([]byte("x"))
			if string(saved) != "longer" {
				t.Fatalf("rescan mutated saved bytes: %q", saved)
			}
			scan("text")
			if string(bytesOf()) != "text" {
				t.Fatalf("string scan: %q", bytesOf())
			}
			scan(nil)
			if bytesOf() != nil {
				t.Fatalf("nil scan: %#v", bytesOf())
			}
			scan([]byte{})
			if got := bytesOf(); got == nil || len(got) != 0 {
				t.Fatalf("empty scan: %#v", got)
			}
		})
	}
}

type streamer struct {
	types.LobStreamer
	locator types.Locator
	writes  [][]byte
}

func (s *streamer) StartContext(context.Context) chan struct{} {
	return make(chan struct{})
}
func (s *streamer) EndContext(done chan struct{}) { close(done) }
func (s *streamer) GetLocator() types.Locator     { return s.locator }
func (s *streamer) CreateTemporaryLocator(int, int) (types.Locator, error) {
	s.locator = types.NewQuasiLocator(0)
	return s.locator, nil
}
func (s *streamer) Write(data []byte) error {
	s.writes = append(s.writes, data)
	return nil
}

func TestBlobScanUploadsCopiedBytes(t *testing.T) {
	stream := &streamer{}
	var blob types.Blob
	blob.SetStreamer(stream)
	src := []byte("one")
	if err := blob.Scan(src); err != nil {
		t.Fatal(err)
	}
	src[0] = 'X'
	if len(stream.writes) != 1 || string(stream.writes[0]) != "one" || string(blob.Bytes()) != "one" {
		t.Fatalf("upload/stored bytes changed: writes=%q stored=%q", stream.writes, blob.Bytes())
	}
}
