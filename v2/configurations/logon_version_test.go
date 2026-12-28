package configurations

import "testing"

func TestNormalizeAllowedLogonVersion(t *testing.T) {
	validTests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "version 8", raw: "8", want: "8"},
		{name: "version 9", raw: "9", want: "9"},
		{name: "version 10", raw: "10", want: "10"},
		{name: "version 11", raw: "11", want: "11"},
		{name: "version 12", raw: "12", want: "12"},
		{name: "version 12a", raw: "12a", want: "12a"},
		{name: "uppercase 12A", raw: "12A", want: "12a"},
		{name: "trimmed spaces", raw: "  12a  ", want: "12a"},
		{name: "trimmed tabs and uppercase", raw: "\t12A\n", want: "12a"},
	}
	for _, tc := range validTests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeAllowedLogonVersion(tc.raw)
			if err != nil {
				t.Fatalf("NormalizeAllowedLogonVersion(%q) returned unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("NormalizeAllowedLogonVersion(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}

	invalidTests := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "spaces only", raw: "   "},
		{name: "tabs only", raw: "\t"},
		{name: "version 7", raw: "7"},
		{name: "version 12b", raw: "12b"},
		{name: "version 13", raw: "13"},
		{name: "version 19", raw: "19"},
		{name: "inner space", raw: "12 a"},
		{name: "comma list", raw: "12,12a"},
	}
	for _, tc := range invalidTests {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			got, err := NormalizeAllowedLogonVersion(tc.raw)
			if err == nil {
				t.Fatalf("NormalizeAllowedLogonVersion(%q) = %q, nil; want error", tc.raw, got)
			}
		})
	}
}

func TestParseConfigAllowedLogonVersion(t *testing.T) {
	const baseDSN = "oracle://user:pass@localhost:1521/orcl"

	validTests := []struct {
		name  string
		query string
		want  string
	}{
		{name: "omitted defaults empty", query: "", want: ""},
		{name: "version 8", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=8", want: "8"},
		{name: "version 9", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=9", want: "9"},
		{name: "version 10", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=10", want: "10"},
		{name: "version 11", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=11", want: "11"},
		{name: "version 12", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12", want: "12"},
		{name: "version 12a", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12a", want: "12a"},
		{name: "uppercase 12A", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12A", want: "12a"},
		{name: "trimmed spaces", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=%2012a%20", want: "12a"},
		{name: "lowercase key", query: "?sqlnet.allowed_logon_version_client=12a", want: "12a"},
		{name: "mixed case key", query: "?SqlNet.Allowed_Logon_Version_Client=12A", want: "12a"},
	}
	for _, tc := range validTests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfig(baseDSN + tc.query)
			if err != nil {
				t.Fatalf("ParseConfig(%q) returned unexpected error: %v", baseDSN+tc.query, err)
			}
			if cfg.AllowedLogonVersion != tc.want {
				t.Errorf("ParseConfig(%q).AllowedLogonVersion = %q, want %q", baseDSN+tc.query, cfg.AllowedLogonVersion, tc.want)
			}
		})
	}

	invalidTests := []struct {
		name  string
		query string
	}{
		{name: "unsupported version 13", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=13"},
		{name: "unsupported version 7", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=7"},
		{name: "unsupported version 12b", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12b"},
		{name: "explicit empty value", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT="},
		{name: "bare key without equals", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT"},
		{name: "whitespace-only value", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=%20%20"},
		{name: "repeated same-case different values", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12a&SQLNET.ALLOWED_LOGON_VERSION_CLIENT=8"},
		{name: "repeated same-case identical values", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12a&SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12a"},
		{name: "mixed-case duplicate different values", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12a&sqlnet.allowed_logon_version_client=8"},
		{name: "mixed-case duplicate identical values", query: "?SQLNET.ALLOWED_LOGON_VERSION_CLIENT=12a&sqlnet.allowed_logon_version_client=12a"},
	}
	for _, tc := range invalidTests {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			cfg, err := ParseConfig(baseDSN + tc.query)
			if err == nil {
				t.Fatalf("ParseConfig(%q) succeeded with AllowedLogonVersion=%q; want error", baseDSN+tc.query, cfg.AllowedLogonVersion)
			}
		})
	}
}
