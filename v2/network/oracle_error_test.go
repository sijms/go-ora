package network

import "testing"

func TestOracleErrorTranslate28040(t *testing.T) {
	err := NewOracleError(28040)
	const want = "ORA-28040: No matching authentication protocol"
	if got := err.Error(); got != want {
		t.Errorf("NewOracleError(28040).Error() = %q, want %q", got, want)
	}
	if err.ErrCode != 28040 {
		t.Errorf("NewOracleError(28040).ErrCode = %d, want 28040", err.ErrCode)
	}
}
