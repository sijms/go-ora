package network

import (
	"bytes"
	"testing"
)

// BenchmarkGetByte measures the cost of reading a byte that is already buffered.
func BenchmarkGetByte(b *testing.B) {
	session := NewSessionWithInputBufferForDebug(bytes.Repeat([]byte{1}, b.N))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := session.GetByte(); err != nil {
			b.Fatal(err)
		}
	}
}
