package configurations

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustMarshalDER(t *testing.T, v any) []byte {
	t.Helper()
	b, err := asn1.Marshal(v)
	if err != nil {
		t.Fatalf("asn1.Marshal(%T): %v", v, err)
	}
	return b
}

func tag0(b []byte) asn1.RawValue {
	return asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: b}
}

func buildCredentialDER(t *testing.T, id, value string) []byte {
	t.Helper()
	type bag struct {
		ID   asn1.ObjectIdentifier
		Data asn1.RawValue
	}
	cred := mustMarshalDER(t, struct{ ID, Value string }{id, value})
	inner := mustMarshalDER(t, bag{asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 16, 12, 12}, tag0(cred)})
	return mustMarshalDER(t, []bag{{asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 5}, tag0(inner)}})
}

const testWalletPass = "0123456789abcdef"

func buildPBES2P12(t *testing.T, plaintext []byte) []byte {
	t.Helper()
	type algID struct {
		Algorithm  asn1.ObjectIdentifier
		Parameters asn1.RawValue `asn1:"optional"`
	}
	type contentInfo struct {
		ContentType asn1.ObjectIdentifier
		Content     asn1.RawValue `asn1:"tag:0,explicit,optional"`
	}
	salt, iv := []byte("12345678"), []byte("fedcba9876543210")
	algo := &pbkdf2{
		defaultAlgorithm: defaultAlgorithm{password: []byte(testWalletPass), salt: salt, iv: iv, iteration: 2},
		hash:             sha256.New,
		keyLen:           16,
	}
	if err := algo.create(); err != nil {
		t.Fatalf("pbkdf2.create: %v", err)
	}
	padLen := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := append(append([]byte(nil), plaintext...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(algo.blk, iv).CryptBlocks(ct, padded)

	kdf := mustMarshalDER(t, struct {
		Salt       asn1.RawValue
		Iterations int
		Prf        algID `asn1:"optional"`
	}{asn1.RawValue{Tag: asn1.TagOctetString, Bytes: salt}, 2, algID{Algorithm: oidHmacWithSHA256}})
	pbes2 := mustMarshalDER(t, struct{ Kdf, Enc algID }{
		algID{oidPBKDF2, asn1.RawValue{FullBytes: kdf}},
		algID{oidAES128CBC, asn1.RawValue{FullBytes: mustMarshalDER(t, iv)}},
	})
	ed := mustMarshalDER(t, struct {
		Version int
		ECI     struct {
			CT  asn1.ObjectIdentifier
			Alg algID
			Enc []byte `asn1:"tag:0,optional"`
		}
	}{0, struct {
		CT  asn1.ObjectIdentifier
		Alg algID
		Enc []byte `asn1:"tag:0,optional"`
	}{oidDataContentType, algID{oidPBES2, asn1.RawValue{FullBytes: pbes2}}, ct}})
	authSafe := mustMarshalDER(t, []contentInfo{{oidEncryptedDataContentType, tag0(ed)}})
	return mustMarshalDER(t, struct {
		Version  int
		AuthSafe contentInfo
	}{3, contentInfo{oidDataContentType, tag0(mustMarshalDER(t, authSafe))}})
}

func makeCWalletHeader(ver byte, size uint32, num3 byte, tail []byte) []byte {
	var b bytes.Buffer
	b.Write([]byte{161, 248, 78, ver})
	_ = binary.Write(&b, binary.BigEndian, uint32(6))
	_ = binary.Write(&b, binary.BigEndian, size)
	b.WriteByte(num3)
	b.Write(tail)
	return b.Bytes()
}

func wrapCWalletSSO(p12 []byte) []byte {
	rgbKey := []byte(testWalletPass)
	blk, _ := aes.NewCipher(rgbKey)
	encPass := make([]byte, len(testWalletPass))
	cipher.NewCBCEncrypter(blk, []byte{192, 52, 216, 49, 28, 2, 206, 248, 81, 240, 20, 75, 129, 237, 75, 242}).CryptBlocks(encPass, []byte(testWalletPass))
	tail := append(append(append([]byte(nil), rgbKey...), encPass...), p12...)
	return makeCWalletHeader(54, uint32(17+len(encPass)), 6, tail)
}

func TestWalletBoundsAndValidPBES2RoundTrip(t *testing.T) {
	writeTmp := func(t *testing.T, data []byte) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "cwallet.sso")
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if w, err := NewWallet(filepath.Join(t.TempDir(), "missing.sso")); err == nil || w != nil {
		t.Fatalf("NewWallet(missing) = (%v, %v), want (nil, err)", w, err)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"OversizedFile", make([]byte, maxWalletFileSize+1)},
		{"ShortHeader4Bytes", []byte{161, 248, 78, 54}},
		{"ShortHeader12BytesMissingNum3", []byte{161, 248, 78, 54, 0, 0, 0, 6, 0, 0, 0, 33}},
		{"Num3_6_TruncatedAESKey", makeCWalletHeader(54, 33, 6, make([]byte, 8))},
		{"Num3_6_SizeTooSmall", makeCWalletHeader(54, 16, 6, make([]byte, 32))},
		{"Num3_6_OversizedSize", makeCWalletHeader(54, 1024, 6, make([]byte, 32))},
		{"Num3_6_NonBlockAESLen", makeCWalletHeader(54, 17+10, 6, make([]byte, 32))},
		{"Num3_0x35_TruncatedDES", makeCWalletHeader(54, 0, 0x35, make([]byte, 20))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w, err := NewWallet(writeTmp(t, tc.data)); err == nil || w != nil {
				t.Errorf("NewWallet(%s) = (%v, %v), want (nil, err)", tc.name, w, err)
			}
			if w, err := NewWalletFromReader(bytes.NewReader(tc.data)); err == nil || w != nil {
				t.Errorf("NewWalletFromReader(%s) = (%v, %v), want (nil, err)", tc.name, w, err)
			}
		})
	}
	t.Run("NewWalletFromReader_NilAndExactCap", func(t *testing.T) {
		if w, err := NewWalletFromReader(nil); err == nil || w != nil {
			t.Errorf("NewWalletFromReader(nil) = (%v, %v), want (nil, err)", w, err)
		}
		r := bytes.NewReader(make([]byte, 100))
		if data, err := readBoundedReader(r, 10); err == nil || data != nil {
			t.Errorf("readBoundedReader(oversized) = (%d bytes, %v), want (nil, err)", len(data), err)
		}
		if gotRead := 100 - r.Len(); gotRead != 11 {
			t.Errorf("readBoundedReader(10) read %d bytes, want 11 (maxSize+1)", gotRead)
		}
	})
	t.Run("ParseConfig_OversizedEwalletP12", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "ewallet.p12"), make([]byte, maxWalletFileSize+1), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := ParseConfig("oracle://user:pass@127.0.0.1:1521/svc?WALLET=" + dir + "&WALLET%20PASSWORD=secret")
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Errorf("ParseConfig(oversized ewallet.p12) err = %v, want exceeds maximum size error", err)
		}
	})
	t.Run("ReadPKCS12_SizeBounds", func(t *testing.T) {
		w := &Wallet{}
		if err := w.readPKCS12(nil); err == nil {
			t.Error("readPKCS12(nil) succeeded, want error")
		}
		if err := w.readPKCS12(make([]byte, maxWalletFileSize+1)); err == nil {
			t.Error("readPKCS12(oversized) succeeded, want error")
		}
	})
	t.Run("ValidPBES2RoundTrip_MultiDigitIndex", func(t *testing.T) {
		raw := wrapCWalletSSO(buildPBES2P12(t, buildCredentialDER(t, "oracle.security.client.username12", "johndoe")))
		w, err := NewWallet(writeTmp(t, raw))
		if err != nil {
			t.Fatalf("NewWallet(valid PBES2) failed: %v", err)
		}
		if len(w.credentials) != 12 || w.credentials[11].username != "johndoe" {
			t.Errorf("credentials = %+v, want len 12 with credentials[11].username=johndoe", w.credentials)
		}
		w2, err := NewWalletFromReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("NewWalletFromReader(valid PBES2) failed: %v", err)
		}
		if len(w2.credentials) != 12 || w2.credentials[11].username != "johndoe" {
			t.Errorf("reader credentials = %+v, want len 12 with credentials[11].username=johndoe", w2.credentials)
		}
	})
}

func TestWalletReadCredentialsBounds(t *testing.T) {
	if err := (&Wallet{}).readCredentials([]byte{0x30}); err == nil {
		t.Error("readCredentials(1 byte) succeeded, want ASN.1 error")
	}
	for _, id := range []string{
		"oracle.security.client.username0",
		"oracle.security.client.username4097",
		"oracle.security.client.username100000000",
		"oracle.security.client.username99999999999999999999",
	} {
		if err := (&Wallet{}).readCredentials(buildCredentialDER(t, id, "v")); err == nil {
			t.Errorf("readCredentials(%s) succeeded, want bounds error", id)
		}
	}
	w := &Wallet{}
	if err := w.readCredentials(buildCredentialDER(t, "oracle.security.client.username4096", "maxuser")); err != nil {
		t.Fatalf("readCredentials(4096) failed: %v", err)
	}
	if len(w.credentials) != 4096 || w.credentials[4095].username != "maxuser" {
		t.Errorf("credentials len=%d last=%q, want 4096 and maxuser", len(w.credentials), w.credentials[len(w.credentials)-1].username)
	}
}

func TestWalletKDFAndCryptoHelpers(t *testing.T) {
	validIV := bytes.Repeat([]byte{1}, aes.BlockSize)
	for _, tc := range []struct {
		name string
		algo *pbkdf2
	}{
		{"NilHash", &pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: validIV, iteration: 1}, keyLen: 16}},
		{"ZeroKeyLen", &pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: validIV, iteration: 1}, hash: sha256.New, keyLen: 0}},
		{"HugeKeyLen", &pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: validIV, iteration: 1}, hash: sha256.New, keyLen: 128}},
		{"ZeroIter", &pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: validIV, iteration: 0}, hash: sha256.New, keyLen: 16}},
		{"NegativeIter", &pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: validIV, iteration: -5}, hash: sha256.New, keyLen: 16}},
		{"ExcessiveIter", &pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: validIV, iteration: maxWalletKdfIterations + 1}, hash: sha256.New, keyLen: 16}},
		{"BadIV", &pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: []byte{1, 2}, iteration: 1}, hash: sha256.New, keyLen: 16}},
	} {
		t.Run("PBKDF2_"+tc.name, func(t *testing.T) {
			if err := tc.algo.create(); err == nil {
				t.Errorf("pbkdf2.create(%s) succeeded, want error", tc.name)
			}
		})
	}

	for _, tc := range []struct {
		name string
		algo *shaWithTripleDESCBC
	}{
		{"ZeroIter", &shaWithTripleDESCBC{defaultAlgorithm{password: []byte("pw"), salt: []byte("salt"), iteration: 0}}},
		{"NegativeIter", &shaWithTripleDESCBC{defaultAlgorithm{password: []byte("pw"), salt: []byte("salt"), iteration: -1}}},
		{"ExcessiveIter", &shaWithTripleDESCBC{defaultAlgorithm{password: []byte("pw"), salt: []byte("salt"), iteration: maxWalletKdfIterations + 1}}},
		{"EmptySalt", &shaWithTripleDESCBC{defaultAlgorithm{password: []byte("pw"), salt: nil, iteration: 1}}},
	} {
		t.Run("3DES_"+tc.name, func(t *testing.T) {
			if err := tc.algo.create(); err == nil {
				t.Errorf("shaWithTripleDESCBC.create(%s) succeeded, want error", tc.name)
			}
		})
	}
	ok3DES := &shaWithTripleDESCBC{defaultAlgorithm{password: []byte("pw"), salt: []byte("12345678"), iteration: 2}}
	if err := ok3DES.create(); err != nil {
		t.Fatalf("valid shaWithTripleDESCBC.create() failed: %v", err)
	}

	if got := fillWithRepeats(nil, 64); got != nil {
		t.Errorf("fillWithRepeats(nil, 64) = %v, want nil", got)
	}
	if got := fillWithRepeats([]byte("a"), 0); got != nil {
		t.Errorf("fillWithRepeats(a, 0) = %v, want nil", got)
	}
	exact := bytes.Repeat([]byte{7}, 64)
	if got := fillWithRepeats(exact, 64); !bytes.Equal(got, exact) {
		t.Errorf("fillWithRepeats(exact 64, 64) len = %d, want 64", len(got))
	}
	if got := produceHash([]byte("a"), []byte("b"), []byte("c"), 0); len(got) != 20 {
		t.Errorf("produceHash(iter=0) len = %d, want 20", len(got))
	}

	blk, _ := aes.NewCipher(validIV)
	if _, err := decrypt(nil, validIV); err == nil {
		t.Error("decrypt(nil) succeeded, want error")
	}
	if _, err := decrypt(&pbkdf2{defaultAlgorithm: defaultAlgorithm{iv: validIV}}, validIV); err == nil {
		t.Error("decrypt(nil blk) succeeded, want error")
	}
	if _, err := decrypt(&pbkdf2{defaultAlgorithm: defaultAlgorithm{blk: blk, iv: []byte{1}}}, validIV); err == nil {
		t.Error("decrypt(bad iv) succeeded, want error")
	}
	if _, err := decrypt(&pbkdf2{defaultAlgorithm: defaultAlgorithm{blk: blk, iv: validIV}}, nil); err == nil {
		t.Error("decrypt(empty) succeeded, want error")
	}
	if _, err := decrypt(&pbkdf2{defaultAlgorithm: defaultAlgorithm{blk: blk, iv: validIV}}, []byte("short")); err == nil {
		t.Error("decrypt(unaligned) succeeded, want error")
	}
	zeroBlock := make([]byte, aes.BlockSize)
	ct := make([]byte, aes.BlockSize)
	cipher.NewCBCEncrypter(blk, validIV).CryptBlocks(ct, zeroBlock)
	got, err := decrypt(&pbkdf2{defaultAlgorithm: defaultAlgorithm{blk: blk, iv: validIV}}, ct)
	if err != nil || !bytes.Equal(got, zeroBlock) {
		t.Errorf("decrypt(zero pad) = (%x, %v), want %x", got, err, zeroBlock)
	}
}
