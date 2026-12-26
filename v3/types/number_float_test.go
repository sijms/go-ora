package types

import (
	"bytes"
	"math"
	"reflect"
	"testing"
)

// TestBinaryFloatEncodeZeroAndNaN checks the BINARY_FLOAT and BINARY_DOUBLE
// images of values that are not greater than zero but have the sign bit clear.
// Oracle stores +0 as 80 00 00 00 and NaN as FF C0 00 00, like other positive
// values.
func TestBinaryFloatEncodeZeroAndNaN(t *testing.T) {
	if got, want := NewBinaryFloat(0).Bytes(), []byte{0x80, 0, 0, 0}; !bytes.Equal(got, want) {
		t.Errorf("BINARY_FLOAT 0 = % X, want % X", got, want)
	}
	if got, want := NewBinaryDouble(0).Bytes(), []byte{0x80, 0, 0, 0, 0, 0, 0, 0}; !bytes.Equal(got, want) {
		t.Errorf("BINARY_DOUBLE 0 = % X, want % X", got, want)
	}
	if got, want := NewBinaryFloat(float32(math.NaN())).Bytes(), []byte{0xFF, 0xC0, 0, 0}; !bytes.Equal(got, want) {
		t.Errorf("BINARY_FLOAT NaN = % X, want % X", got, want)
	}
}

func TestBinaryFloatRoundTrip(t *testing.T) {
	negZero := math.Copysign(0, -1)
	for _, f := range []float64{0, negZero, 1.5, -1.5, math.Inf(1), math.Inf(-1), math.NaN()} {
		double, err := NewBinaryDouble(f).Value()
		if err != nil {
			t.Fatal(err)
		}
		d := double.(float64)
		if math.Float64bits(d) != math.Float64bits(f) && !(math.IsNaN(f) && math.IsNaN(d)) {
			t.Errorf("BINARY_DOUBLE %v: got %v", f, d)
		}
		single, err := NewBinaryFloat(float32(f)).Value()
		if err != nil {
			t.Fatal(err)
		}
		s := single.(float32)
		if math.Float32bits(s) != math.Float32bits(float32(f)) && !(math.IsNaN(f) && math.IsNaN(float64(s))) {
			t.Errorf("BINARY_FLOAT %v: got %v", f, s)
		}
	}
}

func TestVectorFloatZeroRoundTrip(t *testing.T) {
	for _, input := range []interface{}{[]float32{0, 1, 0}, []float64{0, -2, 0}} {
		vector := &Vector{}
		if err := vector.SetValue(input); err != nil {
			t.Fatal(err)
		}
		got, err := vector.Value()
		if err != nil || !reflect.DeepEqual(got, input) {
			t.Errorf("%#v: got %#v, %v", input, got, err)
		}
	}
}
