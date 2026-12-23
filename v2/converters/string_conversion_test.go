package converters

import (
	"bytes"
	"testing"
)

func TestJA16EUCReplacement(t *testing.T) {
	// Oracle JDBC 19.3 CharacterSet.convertWithReplacement uses 0x3F for
	// these unsupported BMP characters in each of the JA16EUC variants.
	for _, charset := range []struct {
		name string
		id   int
	}{
		{"JA16EUC", 830},
		{"JA16EUCYEN", 831},
		{"JA16EUCTILDE", 837},
	} {
		t.Run(charset.name, func(t *testing.T) {
			conv := NewStringConverter(charset.id)
			for _, tc := range []struct {
				input string
				want  []byte
			}{
				{"Ⅰ", []byte{0x3f}},
				{"Ⅱ", []byte{0x3f}},
				{"ⅠⅡ", []byte{0x3f, 0x3f}},
				{"AⅡB", []byte{'A', '?', 'B'}},
				{"あⅠいⅡ", []byte{0xa4, 0xa2, 0x3f, 0xa4, 0xa4, 0x3f}},
				{"あい", []byte{0xa4, 0xa2, 0xa4, 0xa4}},
				{"ABC?", []byte("ABC?")},
				{"", nil},
			} {
				for _, encoder := range []IStringConverter{conv, conv.Clone()} {
					if got := encoder.Encode(tc.input); !bytes.Equal(got, tc.want) {
						t.Errorf("Encode(%q) = % X; want % X", tc.input, got, tc.want)
					}
				}
			}
		})
	}
}

func TestRomanNumeralSupportedCharsets(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   int
		want []byte
	}{
		{"JA16SJIS", 832, []byte{0x87, 0x55}},
		{"JA16SJISYEN", 834, []byte{0xfa, 0x4b}},
		{"JA16SJISTILDE", 838, []byte{0x87, 0x55}},
		{"AL32UTF8", 873, []byte{0xe2, 0x85, 0xa1}},
		{"AL16UTF16", 2000, []byte{0x21, 0x61}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conv := NewStringConverter(tc.id)
			got := conv.Encode("Ⅱ")
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("Encode = % X; want % X", got, tc.want)
			}
			if back := conv.Decode(got); back != "Ⅱ" {
				t.Errorf("Decode = %q; want Ⅱ", back)
			}
		})
	}
}

func TestUnrepresentableCharacterReplacement(t *testing.T) {
	tests := []struct {
		name string
		id   int
		want []byte
	}{
		{"US7ASCII", 1, []byte{0x3f}},
		{"WE8MSWIN1252", 178, []byte{0xbf}},
		{"JA16EUC", 830, []byte{0xa1, 0xa9}},
		{"JA16SJIS", 832, []byte{0x81, 0x48}},
		{"JA16DBCS", 833, []byte{0x0e, 0x42, 0x6f, 0x0f}},
		{"KO16KSC5601", 840, []byte{0xa3, 0xbf}},
		{"KO16KSCCS", 845, []byte{0xd9, 0x39}},
		{"KO16MSWIN949", 846, []byte{0xa3, 0xbf}},
		{"ZHS16GBK", 852, []byte{0xa3, 0xbf}},
		{"ZHT16BIG5", 865, []byte{0xa1, 0x48}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conv := NewStringConverter(tt.id)
			for _, input := range []string{"☃", "😀"} {
				if got := conv.Encode(input); !bytes.Equal(got, tt.want) {
					t.Errorf("Encode(%q) = %x, want %x", input, got, tt.want)
				}
			}
		})
	}
}

func TestKO16KSC5601ReplacementPreservesAdjacentCharacters(t *testing.T) {
	conv := NewStringConverter(840)
	got := conv.Encode("가나다힣₩😀")
	want := []byte{0xb0, 0xa1, 0xb3, 0xaa, 0xb4, 0xd9, 0xa3, 0xbf, 0xa3, 0xbf, 0xa3, 0xbf}
	if !bytes.Equal(got, want) {
		t.Fatalf("Encode() = %x, want %x", got, want)
	}
	if decoded := conv.Decode(got); decoded != "가나다？？？" {
		t.Fatalf("Decode() = %q, want %q", decoded, "가나다？？？")
	}
}
