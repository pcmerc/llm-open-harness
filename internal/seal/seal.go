// Package seal encrypts data at rest with AES-256-GCM.
//
// A Keyring holds the current key, used for all new data, and optional
// previous keys, still accepted for reading so keys can be rotated without
// downtime ("harness-server reencrypt" then moves old data to the current
// key). Every sealed value names its key by a short id and is bound to its
// location with additional authenticated data (table, column and row), so a
// ciphertext copied to another row or session fails to open.
//
// A nil *Keyring is valid and means "encryption off": Seal returns the
// input unchanged, and Open passes plaintext through but refuses sealed
// values (they need the key).
package seal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// strPrefix marks a sealed string column value.
	strPrefix = "enc1:"
	idLen     = 4 // bytes of key id
)

// fileMagic marks a sealed file.
var fileMagic = []byte("OLHENC1\x00")

// ErrNoKey means sealed data was found but no matching key is configured.
var ErrNoKey = errors.New("seal: data is encrypted with a key that is not configured")

// ErrCorrupt means a sealed value failed authentication: it was altered,
// moved to another row, or is not a sealed value at all.
var ErrCorrupt = errors.New("seal: encrypted data failed authentication")

type key struct {
	id   [idLen]byte
	aead cipher.AEAD
	raw  []byte // for deriving per-file stream keys
}

// Keyring holds the current key and any previous ones.
type Keyring struct {
	current key
	byID    map[[idLen]byte]cipher.AEAD
	raws    map[[idLen]byte][]byte
}

// ParseKey decodes a 32-byte key given as 64 hex characters or standard /
// URL-safe base64.
func ParseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, errors.New("seal: key must be 32 bytes, as 64 hex characters or base64 (generate one with: openssl rand -hex 32)")
}

func newKey(raw []byte) (key, error) {
	var k key
	if len(raw) != 32 {
		return k, errors.New("seal: key must be 32 bytes")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return k, err
	}
	if k.aead, err = cipher.NewGCM(block); err != nil {
		return k, err
	}
	k.raw = append([]byte(nil), raw...)
	m := hmac.New(sha256.New, raw)
	m.Write([]byte("llm-open-harness key id"))
	copy(k.id[:], m.Sum(nil))
	return k, nil
}

// New returns a keyring that seals with current and opens with current or
// any of previous.
func New(current []byte, previous ...[]byte) (*Keyring, error) {
	cur, err := newKey(current)
	if err != nil {
		return nil, err
	}
	kr := &Keyring{current: cur, byID: map[[idLen]byte]cipher.AEAD{cur.id: cur.aead}, raws: map[[idLen]byte][]byte{cur.id: cur.raw}}
	for _, p := range previous {
		k, err := newKey(p)
		if err != nil {
			return nil, err
		}
		if _, dup := kr.byID[k.id]; !dup {
			kr.byID[k.id] = k.aead
			kr.raws[k.id] = k.raw
		}
	}
	return kr, nil
}

// KeyID returns the current key's id (hex), safe to log.
func (k *Keyring) KeyID() string {
	if k == nil {
		return ""
	}
	return hex.EncodeToString(k.current.id[:])
}

// sealBytes returns id || nonce || ciphertext.
func (k *Keyring) sealBytes(aad, plain []byte) []byte {
	a := k.current.aead
	// Seal appends and grows the buffer itself, so no size is computed
	// from len(plain) here (that sum could overflow for huge inputs).
	out := make([]byte, idLen+a.NonceSize())
	copy(out, k.current.id[:])
	if _, err := rand.Read(out[idLen:]); err != nil {
		panic("seal: crypto/rand failed: " + err.Error())
	}
	return a.Seal(out, out[idLen:], plain, aad)
}

func (k *Keyring) openBytes(aad, data []byte) ([]byte, error) {
	if k == nil {
		return nil, ErrNoKey
	}
	if len(data) < idLen {
		return nil, ErrCorrupt
	}
	var id [idLen]byte
	copy(id[:], data)
	a, ok := k.byID[id]
	if !ok {
		return nil, fmt.Errorf("%w (key id %s)", ErrNoKey, hex.EncodeToString(id[:]))
	}
	data = data[idLen:]
	if len(data) < a.NonceSize()+a.Overhead() {
		return nil, ErrCorrupt
	}
	plain, err := a.Open(nil, data[:a.NonceSize()], data[a.NonceSize():], aad)
	if err != nil {
		return nil, ErrCorrupt
	}
	return plain, nil
}

// SealString seals a column value. With a nil keyring it returns s.
func (k *Keyring) SealString(aad, s string) string {
	if k == nil {
		return s
	}
	return strPrefix + base64.RawStdEncoding.EncodeToString(k.sealBytes([]byte(aad), []byte(s)))
}

// IsSealedString reports whether s is a sealed column value.
func IsSealedString(s string) bool { return strings.HasPrefix(s, strPrefix) }

// OpenString opens a column value. Plaintext (written before encryption
// was turned on) is returned unchanged.
func (k *Keyring) OpenString(aad, s string) (string, error) {
	if !IsSealedString(s) {
		return s, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(s[len(strPrefix):])
	if err != nil {
		return "", ErrCorrupt
	}
	plain, err := k.openBytes([]byte(aad), raw)
	return string(plain), err
}

// SealFile seals file contents. With a nil keyring it returns data.
func (k *Keyring) SealFile(aad string, data []byte) []byte {
	if k == nil {
		return data
	}
	return append(append([]byte{}, fileMagic...), k.sealBytes([]byte(aad), data)...)
}

// IsSealedFile reports whether data is sealed file contents.
func IsSealedFile(data []byte) bool { return bytes.HasPrefix(data, fileMagic) }

// OpenFile opens file contents; plaintext passes through unchanged.
func (k *Keyring) OpenFile(aad string, data []byte) ([]byte, error) {
	if !IsSealedFile(data) {
		return data, nil
	}
	return k.openBytes([]byte(aad), data[len(fileMagic):])
}

// Current reports whether a column value is already sealed with the
// current key (so re-encryption can skip it).
func (k *Keyring) Current(s string) bool {
	if k == nil {
		return !IsSealedString(s)
	}
	if !IsSealedString(s) {
		return false
	}
	raw, err := base64.RawStdEncoding.DecodeString(s[len(strPrefix):])
	return err == nil && len(raw) >= idLen && bytes.Equal(raw[:idLen], k.current.id[:])
}

// CurrentFile is Current for file contents.
func (k *Keyring) CurrentFile(data []byte) bool {
	if k == nil {
		return !IsSealedFile(data)
	}
	rest := data[min(len(data), len(fileMagic)):]
	return IsSealedFile(data) && len(rest) >= idLen && bytes.Equal(rest[:idLen], k.current.id[:])
}

// HasKey reports whether the keyring holds the key with id (hex, as KeyID
// returns it).
func (k *Keyring) HasKey(id string) bool {
	if k == nil {
		return false
	}
	b, err := hex.DecodeString(id)
	if err != nil || len(b) != idLen {
		return false
	}
	var kid [idLen]byte
	copy(kid[:], b)
	_, ok := k.byID[kid]
	return ok
}
