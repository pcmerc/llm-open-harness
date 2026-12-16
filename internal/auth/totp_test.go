package auth

import (
	"strings"
	"testing"
	"time"
)

func TestTOTP(t *testing.T) {
	// RFC 6238 appendix B, SHA-1, last 6 digits.
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	for _, c := range []struct {
		at   int64
		want string
	}{{59, "287082"}, {1111111109, "081804"}, {1234567890, "005924"}, {2000000000, "279037"}} {
		if got := TOTPCode(secret, time.Unix(c.at, 0)); got != c.want {
			t.Errorf("TOTP at %d: %s, want %s", c.at, got, c.want)
		}
	}
	now := time.Unix(1_800_000_000, 0)
	code := TOTPCode(secret, now)
	step, ok := CheckTOTP(secret, code, 0, now)
	if !ok || step != now.Unix()/30 {
		t.Fatalf("current code refused: %v %d", ok, step)
	}
	if _, ok := CheckTOTP(secret, code, step, now); ok {
		t.Fatal("a used code was accepted again")
	}
	if _, ok := CheckTOTP(secret, code, 0, now.Add(30*time.Second)); !ok {
		t.Fatal("the previous step's code is refused (clock skew)")
	}
	if _, ok := CheckTOTP(secret, code, 0, now.Add(61*time.Second)); ok {
		t.Fatal("a code two steps old was accepted")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef", strings.Repeat("9", 6)} {
		if bad == code {
			continue
		}
		if _, ok := CheckTOTP(secret, bad, 0, now); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, ok := CheckTOTP("not base32!", code, 0, now); ok {
		t.Fatal("a broken secret checks")
	}
	s := NewTOTPSecret()
	if len(s) != 32 || s == NewTOTPSecret() {
		t.Fatalf("secret %q", s)
	}
	u := TOTPURI("LLM Open Harness", "a@example.com", s)
	if !strings.HasPrefix(u, "otpauth://totp/LLM%20Open%20Harness:a@example.com?") || !strings.Contains(u, "secret="+s) {
		t.Fatalf("uri %s", u)
	}
}

func TestRecoveryCodes(t *testing.T) {
	cs := NewRecoveryCodes(RecoveryCodes)
	seen := map[string]bool{}
	for _, c := range cs {
		if len(c) != 11 || c[5] != '-' || seen[c] {
			t.Fatalf("code %q", c)
		}
		seen[c] = true
	}
	tok, _ := NewTokens(nil, time.Hour, []byte(strings.Repeat("p", 32)))
	if tok.HashRecovery("u1", cs[0]) != tok.HashRecovery("u1", " "+strings.ToUpper(strings.ReplaceAll(cs[0], "-", ""))) {
		t.Fatal("codes should match loosely typed")
	}
	if tok.HashRecovery("u1", cs[0]) == tok.HashRecovery("u2", cs[0]) {
		t.Fatal("the same code of two people hashes alike")
	}
}
