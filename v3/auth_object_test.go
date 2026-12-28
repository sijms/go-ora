package go_ora

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/sijms/go-ora/v3/configurations"
	"github.com/sijms/go-ora/v3/network"
	"github.com/sijms/go-ora/v3/trace"
)

const (
	testAuthUser    = "SCOTT"
	testAuthPass    = "TIGER_PASS_123"
	testAuthSaltHex = "00112233445566778899AABBCCDDEEFF"
	testCSKSaltHex  = "0123456789ABCDEF0123456789ABCDEF"
)

type authKV struct {
	key string
	val string
	num int
}

func buildPhase1AuthBuffer(kvs []authKV) []byte {
	s := network.NewSessionWithInputBufferForDebug(nil)
	s.PutBytes(8) // TTC message code 8: return parameters
	s.PutUint(len(kvs), 4, true, true)
	for _, kv := range kvs {
		s.PutDlc([]byte(kv.key))
		s.PutDlc([]byte(kv.val))
		s.PutInt(kv.num, 4, true, true)
	}
	s.PutBytes(4) // TTC message code 4: summary (RetCode=0)
	// NewSummary reads 26 zero bytes when TTCVersion==0 and HasEOSCapability==false.
	s.PutBytes(make([]byte, 26)...)
	return append([]byte(nil), s.GetWriteBuffer()...)
}

// build48ByteSessKey returns a 96-hex-char AUTH_SESSKEY encrypted from
// deterministic 48-byte plaintext ending in 0x42 (>= 0x10) so decryptSessionKey
// never strips >= 9 PKCS#5 bytes and len(ServerSessKey) stays >= 40 for 6949
// when cap&2 == 0 and cap&32 == 0.
func build48ByteSessKey(t *testing.T, verifier int, saltHex string) string {
	t.Helper()
	if verifier != 6949 {
		return strings.Repeat("AB", 48)
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		t.Fatalf("hex.DecodeString(%q): %v", saltHex, err)
	}
	sum := sha1.Sum(append([]byte(testAuthPass), salt...))
	key := append(sum[:], 0, 0, 0, 0)
	plaintext := bytes.Repeat([]byte{0x42}, 48)
	enc, err := encryptSessionKey(false, key, plaintext)
	if err != nil {
		t.Fatalf("encryptSessionKey(6949): %v", err)
	}
	return enc
}

func newTestAuthConn(buf []byte, allowedLogonVersion string, includeConnOption bool) *Connection {
	conn := &Connection{
		session: network.NewSessionWithInputBufferForDebug(buf),
		tracer:  trace.NilTracer(),
	}
	if includeConnOption {
		conn.connOption = &configurations.ConnectionConfig{
			DatabaseInfo: configurations.DatabaseInfo{
				UserID:   testAuthUser,
				Password: testAuthPass,
			},
			SessionInfo: configurations.SessionInfo{
				AllowedLogonVersion: allowedLogonVersion,
			},
		}
	}
	return conn
}

func readTestAuthObject(tcpNego *TCPNego, conn *Connection) (*AuthObject, error) {
	authObj := &AuthObject{
		conn:       conn,
		tcpNego:    tcpNego,
		usePadding: false,
	}
	if err := authObj.read(); err != nil {
		return nil, err
	}
	return authObj, nil
}

func assertOracleErrCode(t *testing.T, err error, wantCode int) {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want ORA-%05d", wantCode)
	}
	var oraErr *network.OracleError
	if !errors.As(err, &oraErr) {
		t.Fatalf("got error %T (%v), want *network.OracleError(ORA-%05d)", err, err, wantCode)
	}
	if oraErr.ErrCode != wantCode {
		t.Errorf("got ORA-%05d (%v), want ORA-%05d", oraErr.ErrCode, oraErr, wantCode)
	}
}

func TestAuthObjectAllowedLogonVersionMatrix(t *testing.T) {
	type capCase struct {
		name    string
		tcpNego *TCPNego
		hasCap2 bool
		has12c  bool
	}
	caps := []capCase{
		{name: "nil_tcpNego", tcpNego: nil},
		{name: "short_caps", tcpNego: &TCPNego{ServerCompileTimeCaps: []byte{0, 0}}},
		{name: "cap_0", tcpNego: &TCPNego{ServerCompileTimeCaps: []byte{0, 0, 0, 0, 0}}},
		{name: "cap_2", tcpNego: &TCPNego{ServerCompileTimeCaps: []byte{0, 0, 0, 0, 2}}, hasCap2: true},
		{name: "cap_32", tcpNego: &TCPNego{ServerCompileTimeCaps: []byte{0, 0, 0, 0, 32}}, has12c: true},
		{name: "cap_34", tcpNego: &TCPNego{ServerCompileTimeCaps: []byte{0, 0, 0, 0, 34}}, hasCap2: true, has12c: true},
	}

	versions := []string{"", "8", "9", "10", "11", "12", "12a", "12A", "13", "   "}
	verifiers := []int{2361, 6949, 18453, 9999}

	type outcome int
	const (
		outcomeSuccess outcome = iota
		outcomeORA28040
		outcomeORA28041
		outcomeUnsupportedVerifier
	)

	expectedOutcome := func(version string, verifier int, cap capCase) outcome {
		switch version {
		case "", "8", "9", "10":
			switch verifier {
			case 2361, 6949:
				return outcomeSuccess
			case 18453:
				if cap.has12c {
					return outcomeSuccess
				}
				return outcomeORA28041
			default:
				return outcomeUnsupportedVerifier
			}
		case "11":
			if verifier == 6949 || (verifier == 18453 && cap.has12c) {
				return outcomeSuccess
			}
			return outcomeORA28040
		case "12":
			if (verifier == 6949 && cap.hasCap2) || (verifier == 18453 && cap.has12c) {
				return outcomeSuccess
			}
			return outcomeORA28040
		case "12a", "12A":
			if verifier == 18453 && cap.has12c {
				return outcomeSuccess
			}
			return outcomeORA28040
		default:
			return outcomeORA28040
		}
	}

	for _, version := range versions {
		for _, verifier := range verifiers {
			sessKey := build48ByteSessKey(t, verifier, testAuthSaltHex)
			for _, cap := range caps {
				name := fmt.Sprintf("ver=%q/vfr=%d/%s", version, verifier, cap.name)
				t.Run(name, func(t *testing.T) {
					kvs := []authKV{
						{key: "AUTH_SESSKEY", val: sessKey},
						{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: verifier},
					}
					if (cap.has12c && verifier != 9999) || verifier == 18453 {
						kvs = append(kvs,
							authKV{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
							authKV{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
						)
					}
					if verifier == 18453 {
						kvs = append(kvs, authKV{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"})
					}

					conn := newTestAuthConn(buildPhase1AuthBuffer(kvs), version, true)
					authObj, err := readTestAuthObject(cap.tcpNego, conn)

					switch want := expectedOutcome(version, verifier, cap); want {
					case outcomeSuccess:
						if err != nil {
							t.Fatalf("authObj.read() returned unexpected error: %v", err)
						}
						if authObj == nil || authObj.EPassword == "" {
							t.Fatalf("authObj.read() returned empty auth object: %+v", authObj)
						}
						if verifier == 18453 && authObj.ESpeedyKey == "" {
							t.Errorf("authObj.read() returned empty ESpeedyKey for verifier 18453")
						}
					case outcomeORA28040:
						assertOracleErrCode(t, err, 28040)
					case outcomeORA28041:
						assertOracleErrCode(t, err, 28041)
					case outcomeUnsupportedVerifier:
						if err == nil || !strings.Contains(err.Error(), "unsupported verifier type") {
							t.Fatalf("authObj.read() error = %v, want error containing %q", err, "unsupported verifier type")
						}
					}
				})
			}
		}
	}
}

func TestAuthObjectNilConnOptionAndShortCapsSafety(t *testing.T) {
	if hasServerCompileTimeCap(nil, 4, 32) {
		t.Errorf("hasServerCompileTimeCap(nil, 4, 32) = true, want false")
	}
	if hasServerCompileTimeCap(&TCPNego{ServerCompileTimeCaps: []byte{1, 2}}, 4, 32) {
		t.Errorf("hasServerCompileTimeCap(short, 4, 32) = true, want false")
	}

	for _, verifier := range []int{2361, 6949} {
		t.Run(fmt.Sprintf("nil_connOption_vfr=%d", verifier), func(t *testing.T) {
			sessKey := strings.Repeat("AB", 48)
			if verifier == 6949 {
				salt, err := hex.DecodeString(testAuthSaltHex)
				if err != nil {
					t.Fatalf("hex.DecodeString: %v", err)
				}
				sum := sha1.Sum(salt)
				key := append(sum[:], 0, 0, 0, 0)
				sessKey, err = encryptSessionKey(false, key, bytes.Repeat([]byte{0x42}, 48))
				if err != nil {
					t.Fatalf("encryptSessionKey: %v", err)
				}
			}
			kvs := []authKV{
				{key: "AUTH_SESSKEY", val: sessKey},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: verifier},
			}
			conn := newTestAuthConn(buildPhase1AuthBuffer(kvs), "", false)
			authObj, err := readTestAuthObject(nil, conn)
			if err != nil {
				t.Fatalf("authObj.read() with nil connOption/tcpNego returned error: %v", err)
			}
			if authObj == nil || authObj.EPassword == "" {
				t.Fatalf("authObj.read() returned empty authObj: %+v", authObj)
			}
		})
	}
}

func TestAuthObjectPBKDF2ValidationAndBounds(t *testing.T) {
	cap12c := &TCPNego{ServerCompileTimeCaps: []byte{0, 0, 0, 0, 32}}
	capNone := &TCPNego{ServerCompileTimeCaps: []byte{0, 0, 0, 0, 0}}

	t.Run("at_cap_1000000_fast_non_pbkdf2_path", func(t *testing.T) {
		kvs := []authKV{
			{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 2361, testAuthSaltHex)},
			{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 2361},
			{key: "AUTH_PBKDF2_VGEN_COUNT", val: "1000000"},
			{key: "AUTH_PBKDF2_SDER_COUNT", val: "1000000"},
		}
		conn := newTestAuthConn(buildPhase1AuthBuffer(kvs), "", true)
		authObj, err := readTestAuthObject(capNone, conn)
		if err != nil {
			t.Fatalf("authObj.read() returned unexpected error: %v", err)
		}
		if authObj.pbkdf2VgenCount != 1000000 {
			t.Errorf("pbkdf2VgenCount = %d, want 1000000", authObj.pbkdf2VgenCount)
		}
		if authObj.pbkdf2SderCount != 1000000 {
			t.Errorf("pbkdf2SderCount = %d, want 1000000", authObj.pbkdf2SderCount)
		}
	})

	t.Run("duplicate_counts_first_wins", func(t *testing.T) {
		kvs := []authKV{
			{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
			{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
			{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
			{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4097"},
			{key: "AUTH_PBKDF2_VGEN_COUNT", val: "1000001"},
			{key: "AUTH_PBKDF2_SDER_COUNT", val: "4"},
			{key: "AUTH_PBKDF2_SDER_COUNT", val: "1000001"},
		}
		conn := newTestAuthConn(buildPhase1AuthBuffer(kvs), "", true)
		authObj, err := readTestAuthObject(cap12c, conn)
		if err != nil {
			t.Fatalf("authObj.read() returned unexpected error: %v", err)
		}
		if authObj.pbkdf2VgenCount != 4097 {
			t.Errorf("pbkdf2VgenCount = %d, want 4097", authObj.pbkdf2VgenCount)
		}
		if authObj.pbkdf2SderCount != 4 {
			t.Errorf("pbkdf2SderCount = %d, want 4", authObj.pbkdf2SderCount)
		}
	})

	clampingTests := []struct {
		name     string
		verifier int
		tcpNego  *TCPNego
		vgenRaw  string
		sderRaw  string
		wantVgen int
		wantSder int
	}{
		{
			name:     "18453_valid_small_counts",
			verifier: 18453,
			tcpNego:  cap12c,
			vgenRaw:  "4097",
			sderRaw:  "4",
			wantVgen: 4097,
			wantSder: 4,
		},
		{
			name:     "18453_floor_values",
			verifier: 18453,
			tcpNego:  cap12c,
			vgenRaw:  "4096",
			sderRaw:  "3",
			wantVgen: 4096,
			wantSder: 3,
		},
		{
			name:     "18453_below_floor_clamped",
			verifier: 18453,
			tcpNego:  cap12c,
			vgenRaw:  "100",
			sderRaw:  "1",
			wantVgen: 4096,
			wantSder: 3,
		},
		{
			name:     "18453_negative_and_zero_clamped",
			verifier: 18453,
			tcpNego:  cap12c,
			vgenRaw:  "-5",
			sderRaw:  "0",
			wantVgen: 4096,
			wantSder: 3,
		},
		{
			name:     "18453_omitted_counts_defaulted",
			verifier: 18453,
			tcpNego:  cap12c,
			wantVgen: 4096,
			wantSder: 3,
		},
		{
			name:     "customHash_6949_omitted_sder_defaulted",
			verifier: 6949,
			tcpNego:  cap12c,
			wantVgen: 0,
			wantSder: 3,
		},
		{
			name:     "customHash_6949_sder_negative_clamped",
			verifier: 6949,
			tcpNego:  cap12c,
			sderRaw:  "-10",
			wantVgen: 0,
			wantSder: 3,
		},
	}
	for _, tc := range clampingTests {
		t.Run(tc.name, func(t *testing.T) {
			kvs := []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, tc.verifier, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: tc.verifier},
				{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
			}
			if tc.vgenRaw != "" {
				kvs = append(kvs, authKV{key: "AUTH_PBKDF2_VGEN_COUNT", val: tc.vgenRaw})
			}
			if tc.sderRaw != "" {
				kvs = append(kvs, authKV{key: "AUTH_PBKDF2_SDER_COUNT", val: tc.sderRaw})
			}
			conn := newTestAuthConn(buildPhase1AuthBuffer(kvs), "", true)
			authObj, err := readTestAuthObject(tc.tcpNego, conn)
			if err != nil {
				t.Fatalf("authObj.read() returned unexpected error: %v", err)
			}
			if authObj.pbkdf2VgenCount != tc.wantVgen {
				t.Errorf("pbkdf2VgenCount = %d, want %d", authObj.pbkdf2VgenCount, tc.wantVgen)
			}
			if authObj.pbkdf2SderCount != tc.wantSder {
				t.Errorf("pbkdf2SderCount = %d, want %d", authObj.pbkdf2SderCount, tc.wantSder)
			}
		})
	}

	rejectTests := []struct {
		name    string
		tcpNego *TCPNego
		kvs     []authKV
	}{
		{
			name:    "vgen_above_cap",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "1000001"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
		{
			name:    "vgen_non_integer",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "abc"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
		{
			name:    "sder_above_cap",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "1000001"},
			},
		},
		{
			name:    "sder_non_integer",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "notanint"},
			},
		},
		{
			name:    "18453_missing_csk_salt",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
		{
			name:    "customHash_6949_missing_csk_salt",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 6949, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 6949},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
		{
			name:    "32_char_non_hex_csk_salt",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: strings.Repeat("Z", 32)},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
		{
			name:    "short_csk_salt",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: testAuthSaltHex, num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: "0123456789ABCDEF"},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
		{
			name:    "18453_empty_salt",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: "", num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
		{
			name:    "18453_non_hex_salt",
			tcpNego: cap12c,
			kvs: []authKV{
				{key: "AUTH_SESSKEY", val: build48ByteSessKey(t, 18453, testAuthSaltHex)},
				{key: "AUTH_VFR_DATA", val: "NOT-VALID-HEX!!", num: 18453},
				{key: "AUTH_PBKDF2_CSK_SALT", val: testCSKSaltHex},
				{key: "AUTH_PBKDF2_VGEN_COUNT", val: "4096"},
				{key: "AUTH_PBKDF2_SDER_COUNT", val: "3"},
			},
		},
	}
	for _, tc := range rejectTests {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			conn := newTestAuthConn(buildPhase1AuthBuffer(tc.kvs), "", true)
			_, err := readTestAuthObject(tc.tcpNego, conn)
			assertOracleErrCode(t, err, 28041)
		})
	}
}

func TestNewConnectionProgrammaticAllowedLogonVersion(t *testing.T) {
	validTests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty_default", input: "", want: ""},
		{name: "uppercase_12A", input: "12A", want: "12a"},
		{name: "trimmed_12a", input: " 12a ", want: "12a"},
	}
	for _, tc := range validTests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &configurations.ConnectionConfig{
				SessionInfo: configurations.SessionInfo{
					AllowedLogonVersion: tc.input,
				},
			}
			conn, err := NewConnection("", cfg)
			if err != nil {
				t.Fatalf("NewConnection(\"\", cfg) returned unexpected error: %v", err)
			}
			if conn.connOption.AllowedLogonVersion != tc.want {
				t.Errorf("conn.connOption.AllowedLogonVersion = %q, want %q", conn.connOption.AllowedLogonVersion, tc.want)
			}
			if cfg.AllowedLogonVersion != tc.input {
				t.Errorf("NewConnection mutated caller cfg.AllowedLogonVersion to %q, want %q", cfg.AllowedLogonVersion, tc.input)
			}
		})
	}

	for _, invalid := range []string{"   ", "13"} {
		t.Run(fmt.Sprintf("invalid_%q", invalid), func(t *testing.T) {
			cfg := &configurations.ConnectionConfig{
				SessionInfo: configurations.SessionInfo{
					AllowedLogonVersion: invalid,
				},
			}
			if _, err := NewConnection("", cfg); err == nil {
				t.Fatalf("NewConnection(\"\", AllowedLogonVersion=%q) succeeded; want error", invalid)
			}
		})
	}
}

func TestBuildUrlAndBuildJDBCAllowedLogonVersionRoundTrip(t *testing.T) {
	t.Run("BuildUrl", func(t *testing.T) {
		dsn := BuildUrl("localhost", 1521, "orcl", testAuthUser, testAuthPass, map[string]string{
			"SQLNET.ALLOWED_LOGON_VERSION_CLIENT": "12a",
		})
		cfg, err := ParseConfig(dsn)
		if err != nil {
			t.Fatalf("ParseConfig(BuildUrl(...)) returned error: %v", err)
		}
		if cfg.AllowedLogonVersion != "12a" {
			t.Errorf("AllowedLogonVersion = %q, want %q", cfg.AllowedLogonVersion, "12a")
		}
	})

	t.Run("BuildJDBC", func(t *testing.T) {
		tns := "(DESCRIPTION=(ADDRESS=(PROTOCOL=tcp)(HOST=localhost)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=orcl)))"
		dsn := BuildJDBC(testAuthUser, testAuthPass, tns, map[string]string{
			"SQLNET.ALLOWED_LOGON_VERSION_CLIENT": "12a",
		})
		cfg, err := ParseConfig(dsn)
		if err != nil {
			t.Fatalf("ParseConfig(BuildJDBC(...)) returned error: %v", err)
		}
		if cfg.AllowedLogonVersion != "12a" {
			t.Errorf("AllowedLogonVersion = %q, want %q", cfg.AllowedLogonVersion, "12a")
		}
	})
}
