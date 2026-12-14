package seal

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// Streams seal large files (library files) without holding them in memory.
//
// Format: magic(8) | key id(4) | salt(16) | chunk 0 | chunk 1 | ...
//
// Each file gets its own AES-256-GCM key, HMAC-SHA256(master, label|salt),
// so nonces only need to be unique within the file: a nonce is the chunk
// index and a final-chunk flag (the STREAM construction). Every chunk but
// the last holds StreamChunk bytes; the last holds 0..StreamChunk. Chunks
// can't be reordered, dropped or appended, and a truncated file fails
// because its last chunk isn't sealed as final. The caller's AAD binds the
// file to its owner and name.

// StreamChunk is the plaintext size of a full chunk.
const StreamChunk = 64 << 10

const (
	saltLen      = 16
	tagLen       = 16
	streamHeader = 8 + idLen + saltLen
	ctChunk      = StreamChunk + tagLen
)

var streamMagic = []byte("OLHSTR1\x00")

func streamAEAD(raw, salt []byte) cipher.AEAD {
	m := hmac.New(sha256.New, raw)
	m.Write([]byte("llm-open-harness stream v1"))
	m.Write(salt)
	block, _ := aes.NewCipher(m.Sum(nil)) // 32-byte key: cannot fail
	a, _ := cipher.NewGCM(block)
	return a
}

func streamNonce(idx uint64, final bool) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[3:11], idx)
	if final {
		n[11] = 1
	}
	return n
}

// SealedStreamSize is the stored size of plain bytes sealed as a stream.
func (k *Keyring) SealedStreamSize(plain int64) int64 {
	if k == nil {
		return plain
	}
	chunks := max(1, (plain+StreamChunk-1)/StreamChunk)
	return streamHeader + plain + chunks*tagLen
}

// EncryptReader returns a reader of r's bytes sealed as a stream. With a
// nil keyring it returns r unchanged.
func (k *Keyring) EncryptReader(aad string, r io.Reader) io.Reader {
	if k == nil {
		return r
	}
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		panic("seal: crypto/rand failed: " + err.Error())
	}
	hdr := append(append(append([]byte{}, streamMagic...), k.current.id[:]...), salt...)
	return &encReader{src: bufio.NewReaderSize(r, StreamChunk+1), aead: streamAEAD(k.current.raw, salt), aad: []byte(aad), out: hdr}
}

type encReader struct {
	src  *bufio.Reader
	aead cipher.AEAD
	aad  []byte
	out  []byte // sealed bytes not yet returned
	idx  uint64
	done bool
	err  error
}

func (e *encReader) Read(p []byte) (int, error) {
	for len(e.out) == 0 {
		if e.err != nil {
			return 0, e.err
		}
		if e.done {
			return 0, io.EOF
		}
		// Look one byte past a full chunk to know whether this one is last.
		peek, err := e.src.Peek(StreamChunk + 1)
		if err != nil && err != io.EOF {
			e.err = err
			return 0, err
		}
		final := len(peek) <= StreamChunk
		n := min(len(peek), StreamChunk)
		e.out = e.aead.Seal(e.out[:0], streamNonce(e.idx, final), peek[:n], e.aad)
		_, _ = e.src.Discard(n)
		e.idx++
		e.done = final
	}
	n := copy(p, e.out)
	e.out = e.out[n:]
	return n, nil
}

// Stream is a readable, seekable view of a stored file's plaintext.
type Stream interface {
	io.ReadSeeker
	Size() int64
}

// IsSealedStream reports whether a file starts with the stream header.
func IsSealedStream(f io.ReaderAt) bool {
	m := make([]byte, len(streamMagic))
	n, _ := f.ReadAt(m, 0)
	return n == len(m) && string(m) == string(streamMagic)
}

// CurrentStream reports whether f needs no re-encryption: sealed with the
// current key, or plaintext while encryption is off.
func (k *Keyring) CurrentStream(f io.ReaderAt) bool {
	if !IsSealedStream(f) {
		return k == nil
	}
	if k == nil {
		return false
	}
	id := make([]byte, idLen)
	n, _ := f.ReadAt(id, int64(len(streamMagic)))
	return n == idLen && string(id) == string(k.current.id[:])
}

// OpenStream opens size bytes of f for reading. Plaintext files pass
// through; sealed ones are decrypted chunk by chunk as they are read. The
// last chunk is checked here, so a truncated or tampered tail fails before
// any byte is returned.
func (k *Keyring) OpenStream(aad string, f io.ReaderAt, size int64) (Stream, error) {
	if !IsSealedStream(f) {
		return io.NewSectionReader(f, 0, size), nil
	}
	if k == nil {
		return nil, ErrNoKey
	}
	if size < streamHeader+tagLen {
		return nil, ErrCorrupt
	}
	hdr := make([]byte, streamHeader)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		return nil, err
	}
	var id [idLen]byte
	copy(id[:], hdr[len(streamMagic):])
	raw, ok := k.raws[id]
	if !ok {
		return nil, fmt.Errorf("%w (key id %s)", ErrNoKey, hex.EncodeToString(id[:]))
	}
	body := size - streamHeader
	chunks := (body + ctChunk - 1) / ctChunk
	lastCt := body - (chunks-1)*ctChunk
	if lastCt < tagLen {
		return nil, ErrCorrupt
	}
	s := &decStream{f: f, aead: streamAEAD(raw, hdr[len(streamMagic)+idLen:]), aad: []byte(aad),
		last: chunks - 1, lastCt: lastCt, size: (chunks-1)*StreamChunk + lastCt - tagLen, cached: -1}
	if err := s.load(s.last); err != nil {
		return nil, err
	}
	return s, nil
}

type decStream struct {
	f      io.ReaderAt
	aead   cipher.AEAD
	aad    []byte
	last   int64 // index of the final chunk
	lastCt int64 // its sealed length
	size   int64 // plaintext size
	pos    int64
	cached int64
	buf    []byte
	plain  []byte
}

func (d *decStream) Size() int64 { return d.size }

func (d *decStream) load(idx int64) error {
	if d.cached == idx {
		return nil
	}
	n := int64(ctChunk)
	if idx == d.last {
		n = d.lastCt
	}
	if int64(cap(d.buf)) < n {
		d.buf = make([]byte, ctChunk)
	}
	ct := d.buf[:n]
	if _, err := d.f.ReadAt(ct, streamHeader+idx*ctChunk); err != nil {
		if errors.Is(err, io.EOF) {
			return ErrCorrupt
		}
		return err
	}
	plain, err := d.aead.Open(d.plain[:0], streamNonce(uint64(idx), idx == d.last), ct, d.aad)
	if err != nil {
		d.cached = -1
		return ErrCorrupt
	}
	d.plain, d.cached = plain, idx
	return nil
}

func (d *decStream) Read(p []byte) (int, error) {
	if d.pos >= d.size {
		return 0, io.EOF
	}
	idx := d.pos / StreamChunk
	if err := d.load(idx); err != nil {
		return 0, err
	}
	n := copy(p, d.plain[d.pos-idx*StreamChunk:])
	d.pos += int64(n)
	return n, nil
}

func (d *decStream) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		off += d.pos
	case io.SeekEnd:
		off += d.size
	default:
		return 0, errors.New("seal: invalid whence")
	}
	if off < 0 {
		return 0, errors.New("seal: negative position")
	}
	d.pos = off
	return off, nil
}
