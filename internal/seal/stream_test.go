package seal

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
)

func sealStream(t *testing.T, k *Keyring, aad string, plain []byte) []byte {
	t.Helper()
	b, err := io.ReadAll(k.EncryptReader(aad, bytes.NewReader(plain)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func openAll(k *Keyring, aad string, b []byte) ([]byte, error) {
	s, err := k.OpenStream(aad, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	if s.Size() < 0 {
		return nil, errors.New("negative size")
	}
	return io.ReadAll(s)
}

func TestStreamRoundTrip(t *testing.T) {
	k, _ := New(testKey(1))
	for _, n := range []int{0, 1, StreamChunk - 1, StreamChunk, StreamChunk + 1, 3 * StreamChunk, 3*StreamChunk + 17} {
		plain := make([]byte, n)
		rand.Read(plain)
		ct := sealStream(t, k, "lib|u|a", plain)
		if int64(len(ct)) != k.SealedStreamSize(int64(n)) {
			t.Fatalf("n=%d: size %d, predicted %d", n, len(ct), k.SealedStreamSize(int64(n)))
		}
		if n > 16 && bytes.Contains(ct, plain[:16]) {
			t.Fatalf("n=%d: plaintext visible", n)
		}
		got, err := openAll(k, "lib|u|a", ct)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("n=%d: round trip failed: %v", n, err)
		}
		s, _ := k.OpenStream("lib|u|a", bytes.NewReader(ct), int64(len(ct)))
		if s.Size() != int64(n) {
			t.Fatalf("n=%d: Size %d", n, s.Size())
		}
		if n > 10 {
			// Random access across chunk boundaries.
			off := int64(n) - 10
			if _, err := s.Seek(off, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			tail, err := io.ReadAll(s)
			if err != nil || !bytes.Equal(tail, plain[off:]) {
				t.Fatalf("n=%d: seek read: %v", n, err)
			}
			if end, _ := s.Seek(0, io.SeekEnd); end != int64(n) {
				t.Fatalf("seek end %d", end)
			}
		}
	}
}

func TestStreamTamper(t *testing.T) {
	k, _ := New(testKey(1))
	plain := make([]byte, 3*StreamChunk+100)
	rand.Read(plain)
	ct := sealStream(t, k, "lib|u|a", plain)
	readErr := func(b []byte, aad string) error {
		_, err := openAll(k, aad, b)
		return err
	}
	mod := func(f func(b []byte) []byte) []byte { return f(append([]byte{}, ct...)) }

	cases := map[string][]byte{
		"flipped byte in chunk 1": mod(func(b []byte) []byte { b[streamHeader+ctChunk+5] ^= 1; return b }),
		"flipped salt":            mod(func(b []byte) []byte { b[len(streamMagic)+idLen] ^= 1; return b }),
		"truncated at boundary":   ct[:streamHeader+2*ctChunk],
		"last chunk cut short":    ct[:len(ct)-1],
		"header only":             ct[:streamHeader],
		"chunk appended":          append(append([]byte{}, ct...), ct[streamHeader:streamHeader+ctChunk]...),
		"chunks swapped": mod(func(b []byte) []byte {
			c0 := append([]byte{}, b[streamHeader:streamHeader+ctChunk]...)
			copy(b[streamHeader:], b[streamHeader+ctChunk:streamHeader+2*ctChunk])
			copy(b[streamHeader+ctChunk:], c0)
			return b
		}),
	}
	for name, b := range cases {
		if err := readErr(b, "lib|u|a"); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: want ErrCorrupt, got %v", name, err)
		}
	}
	if err := readErr(ct, "lib|other|a"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("other owner's AAD: %v", err)
	}
	other, _ := New(testKey(2))
	if _, err := openAll(other, "lib|u|a", ct); !errors.Is(err, ErrNoKey) {
		t.Errorf("wrong key: %v", err)
	}
	var none *Keyring
	if _, err := openAll(none, "lib|u|a", ct); !errors.Is(err, ErrNoKey) {
		t.Errorf("no keyring: %v", err)
	}
}

func TestStreamRotationAndPlaintext(t *testing.T) {
	k1, _ := New(testKey(1))
	plain := []byte("library file body")
	ct := sealStream(t, k1, "a", plain)
	k2, _ := New(testKey(2), testKey(1))
	if got, err := openAll(k2, "a", ct); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("previous key: %v", err)
	}
	if k2.CurrentStream(bytes.NewReader(ct)) || !k1.CurrentStream(bytes.NewReader(ct)) {
		t.Fatal("CurrentStream")
	}
	// Plaintext passes through, and needs re-encryption only with a key.
	var none *Keyring
	if got, err := openAll(k2, "a", plain); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("plaintext: %v", err)
	}
	if k2.CurrentStream(bytes.NewReader(plain)) || !none.CurrentStream(bytes.NewReader(plain)) {
		t.Fatal("CurrentStream plaintext")
	}
	if r := none.EncryptReader("a", bytes.NewReader(plain)); r == nil {
		t.Fatal("nil keyring reader")
	} else if b, _ := io.ReadAll(r); !bytes.Equal(b, plain) {
		t.Fatal("nil keyring must not change data")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("disk on fire") }

func TestStreamSourceError(t *testing.T) {
	k, _ := New(testKey(1))
	if _, err := io.ReadAll(k.EncryptReader("a", errReader{})); err == nil || err.Error() != "disk on fire" {
		t.Fatalf("source error lost: %v", err)
	}
}
