package seal

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func testKey(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestSealString(t *testing.T) {
	k, err := New(testKey(1))
	if err != nil {
		t.Fatal(err)
	}
	s := k.SealString("messages|s1|1", `{"text":"secret tool output"}`)
	if !IsSealedString(s) || strings.Contains(s, "secret") {
		t.Fatalf("not sealed: %q", s)
	}
	if s2 := k.SealString("messages|s1|1", `{"text":"secret tool output"}`); s2 == s {
		t.Fatal("nonces must differ")
	}
	got, err := k.OpenString("messages|s1|1", s)
	if err != nil || got != `{"text":"secret tool output"}` {
		t.Fatalf("open: %q %v", got, err)
	}
	// Bound to its row: moving it elsewhere fails.
	if _, err := k.OpenString("messages|s2|1", s); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("moved ciphertext: %v", err)
	}
	// Tampering fails.
	// Flip a character in the middle: the last base64 characters can carry
	// unused bits, so changing them does not always change the ciphertext.
	i := len(s) / 2
	c := byte('A')
	if s[i] == 'A' {
		c = 'B'
	}
	tampered := s[:i] + string(c) + s[i+1:]
	if _, err := k.OpenString("messages|s1|1", tampered); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered: %v", err)
	}
	// Plaintext from before encryption passes through.
	if got, err := k.OpenString("x", "plain"); err != nil || got != "plain" {
		t.Fatal("plaintext passthrough")
	}
	// Without the key: plaintext passes, sealed data is refused.
	var none *Keyring
	if none.SealString("a", "b") != "b" {
		t.Fatal("nil keyring must not seal")
	}
	if _, err := none.OpenString("messages|s1|1", s); !errors.Is(err, ErrNoKey) {
		t.Fatalf("no key: %v", err)
	}
	other, _ := New(testKey(2))
	if _, err := other.OpenString("messages|s1|1", s); !errors.Is(err, ErrNoKey) {
		t.Fatalf("wrong key: %v", err)
	}
}

func TestRotation(t *testing.T) {
	old, _ := New(testKey(1))
	s := old.SealString("a", "v")
	f := old.SealFile("f", []byte("file"))
	rotated, err := New(testKey(2), testKey(1))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rotated.OpenString("a", s); err != nil || got != "v" {
		t.Fatalf("previous key must still open: %v", err)
	}
	if rotated.Current(s) || !rotated.Current(rotated.SealString("a", "v")) || rotated.Current("plain") {
		t.Fatal("Current is wrong")
	}
	if got, err := rotated.OpenFile("f", f); err != nil || string(got) != "file" {
		t.Fatalf("file with previous key: %v", err)
	}
	if rotated.CurrentFile(f) || !rotated.CurrentFile(rotated.SealFile("f", []byte("x"))) || rotated.CurrentFile([]byte("plain")) {
		t.Fatal("CurrentFile is wrong")
	}
	if old.KeyID() == rotated.KeyID() || len(old.KeyID()) != 8 {
		t.Fatal("key ids")
	}
}

func TestSealFile(t *testing.T) {
	k, _ := New(testKey(3))
	data := []byte("baseline contents")
	sealed := k.SealFile("baseline|s|a.txt", data)
	if !IsSealedFile(sealed) || bytes.Contains(sealed, data) {
		t.Fatal("not sealed")
	}
	if got, err := k.OpenFile("baseline|s|a.txt", sealed); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("open: %v", err)
	}
	if _, err := k.OpenFile("baseline|s|b.txt", sealed); !errors.Is(err, ErrCorrupt) {
		t.Fatal("file moved to another path must fail")
	}
	if got, _ := k.OpenFile("x", []byte("plain")); string(got) != "plain" {
		t.Fatal("plaintext file passthrough")
	}
	if _, err := k.OpenFile("x", fileMagic); !errors.Is(err, ErrCorrupt) {
		t.Fatal("truncated sealed file")
	}
}

func TestParseKey(t *testing.T) {
	hexKey := strings.Repeat("ab", 32)
	if k, err := ParseKey(hexKey); err != nil || len(k) != 32 {
		t.Fatal(err)
	}
	if _, err := ParseKey("q83vq83vq83vq83vq83vq83vq83vq83vq83vq83vq80="); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "short", strings.Repeat("ab", 16), strings.Repeat("zz", 32)} {
		if _, err := ParseKey(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
