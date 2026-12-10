package veto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Codec turns file bytes into a content identity and (optionally) an
// encrypted object body. In plain mode the identity is SHA-256. In encrypted
// mode the identity is HMAC-SHA256(key, "id"|plaintext), so object names and
// meta hashes never reveal a plaintext hash.
//
// Encryption is AES-256-CTR with encrypt-then-MAC:
//
//	encKey = HMAC(key, "enc|"+oid)
//	macKey = HMAC(key, "mac|"+oid)
//	iv     = HMAC(key, "iv|"+oid)[:16]
//	body   = CTR(encKey, iv, plaintext) || HMAC-SHA256(macKey, ciphertext)
//
// Deterministic keys and IV keep CAS dedup working; identical files therefore
// produce identical ciphertext. That equality leak is the accepted trade-off.
type Codec struct {
	key       []byte
	encrypted bool
}

// NewCodec builds a codec. key must be 32 bytes when encrypted.
func NewCodec(key []byte, encrypted bool) (*Codec, error) {
	if !encrypted {
		return &Codec{}, nil
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("encryption key must be 32 bytes, got %d", len(key))
	}
	k := make([]byte, 32)
	copy(k, key)
	return &Codec{key: k, encrypted: true}, nil
}

// PlainCodec returns the unencrypted codec.
func PlainCodec() *Codec { return &Codec{} }

// Encrypted reports whether this codec encrypts objects.
func (c *Codec) Encrypted() bool { return c != nil && c.encrypted }

func (c *Codec) sub(label, oid string) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write([]byte(label))
	m.Write([]byte("|"))
	m.Write([]byte(oid))
	return m.Sum(nil)
}

func (c *Codec) iv(oid string) []byte { return c.sub("iv", oid)[:aes.BlockSize] }

// IdentityReader consumes r and returns the content identity and byte count.
func (c *Codec) IdentityReader(r io.Reader) (string, int64, error) {
	var h io.Writer
	var sum func([]byte) []byte
	if c.Encrypted() {
		m := hmac.New(sha256.New, c.key)
		h = m
		sum = m.Sum
		m.Write([]byte("id|"))
	} else {
		s := sha256.New()
		h = s
		sum = s.Sum
	}
	n, err := io.Copy(h, r)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(sum(nil)), n, nil
}

// IdentityFile hashes a file's plaintext.
func (c *Codec) IdentityFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	return c.IdentityReader(f)
}

// EncodedSize is the stored body size for a plaintext size.
func (c *Codec) EncodedSize(plain int64) int64 {
	if c.Encrypted() {
		return plain + sha256.Size
	}
	return plain
}

// EncodeTo writes the encoded body for oid from plaintext r to w.
func (c *Codec) EncodeTo(w io.Writer, r io.Reader, oid string) (int64, error) {
	if !c.Encrypted() {
		return io.Copy(w, r)
	}
	block, err := aes.NewCipher(c.sub("enc", oid))
	if err != nil {
		return 0, fmt.Errorf("cipher for %s: %w", oid, err)
	}
	stream := cipher.NewCTR(block, c.iv(oid))
	mac := hmac.New(sha256.New, c.sub("mac", oid))
	mw := io.MultiWriter(w, mac)
	buf := make([]byte, 32<<10)
	var written int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			stream.XORKeyStream(buf[:n], buf[:n])
			if _, werr := mw.Write(buf[:n]); werr != nil {
				return written, werr
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return written, rerr
		}
	}
	if _, err := w.Write(mac.Sum(nil)); err != nil {
		return written, err
	}
	return written, nil
}

// DecodeTo authenticates the body and writes the plaintext to w.
func (c *Codec) DecodeTo(w io.Writer, r io.ReadSeeker, oid string, plainSize int64) (int64, error) {
	if !c.Encrypted() {
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		return io.Copy(w, r)
	}
	if err := c.authenticate(r, oid, plainSize); err != nil {
		return 0, err
	}
	return c.decryptRange(w, r, oid, plainSize, 0, plainSize)
}

// IdentityOfObject recomputes the identity of a stored object body.
func (c *Codec) IdentityOfObject(path, oid string, plainSize int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	if !c.Encrypted() {
		id, _, err := c.IdentityReader(f)
		return id, err
	}
	if err := c.authenticate(f, oid, plainSize); err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, c.key)
	h.Write([]byte("id|"))
	if _, err := c.decryptRange(h, f, oid, plainSize, 0, plainSize); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DecryptRange authenticates then writes plaintext[start:end).
func (c *Codec) DecryptRange(w io.Writer, r io.ReadSeeker, oid string, plainSize, start, end int64) (int64, error) {
	if start < 0 || end < start || end > plainSize {
		return 0, fmt.Errorf("invalid range %d:%d for %s (size %d)", start, end, oid, plainSize)
	}
	if !c.Encrypted() {
		if _, err := r.Seek(start, io.SeekStart); err != nil {
			return 0, err
		}
		return io.CopyN(w, r, end-start)
	}
	if err := c.authenticate(r, oid, plainSize); err != nil {
		return 0, err
	}
	return c.decryptRange(w, r, oid, plainSize, start, end)
}

func (c *Codec) authenticate(r io.ReadSeeker, oid string, plainSize int64) error {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return err
	}
	mac := hmac.New(sha256.New, c.sub("mac", oid))
	if _, err := io.CopyN(mac, r, plainSize); err != nil {
		return fmt.Errorf("read ciphertext %s: %w", oid, err)
	}
	stored := make([]byte, sha256.Size)
	if _, err := io.ReadFull(r, stored); err != nil {
		return fmt.Errorf("read tag %s: %w", oid, err)
	}
	if !hmac.Equal(stored, mac.Sum(nil)) {
		return fmt.Errorf("authenticity check failed for object %s", oid)
	}
	return nil
}

func (c *Codec) decryptRange(w io.Writer, r io.ReadSeeker, oid string, plainSize, start, end int64) (int64, error) {
	block, err := aes.NewCipher(c.sub("enc", oid))
	if err != nil {
		return 0, fmt.Errorf("cipher for %s: %w", oid, err)
	}
	blockOff := start / int64(aes.BlockSize)
	skip := int(start % int64(aes.BlockSize))
	ctr := make([]byte, aes.BlockSize)
	copy(ctr, c.iv(oid))
	addCounter(ctr, uint64(blockOff))
	stream := cipher.NewCTR(block, ctr)
	// Position the underlying reader at the AES block boundary, then consume
	// the skipped ciphertext bytes so the keystream lines up with start.
	if _, err := r.Seek(blockOff*int64(aes.BlockSize), io.SeekStart); err != nil {
		return 0, err
	}
	if skip > 0 {
		dummy := make([]byte, skip)
		if _, err := io.ReadFull(r, dummy); err != nil {
			return 0, fmt.Errorf("skip into %s: %w", oid, err)
		}
		stream.XORKeyStream(dummy, dummy)
	}
	return copyStreamRange(w, r, stream, end-start)
}

func copyStreamRange(w io.Writer, r io.Reader, stream cipher.Stream, remaining int64) (int64, error) {
	buf := make([]byte, 32<<10)
	var written int64
	for remaining > 0 {
		n := int64(len(buf))
		if n > remaining {
			n = remaining
		}
		rn, err := io.ReadFull(r, buf[:n])
		if rn > 0 {
			stream.XORKeyStream(buf[:rn], buf[:rn])
			if _, werr := w.Write(buf[:rn]); werr != nil {
				return written, werr
			}
			written += int64(rn)
			remaining -= int64(rn)
		}
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// addCounter adds n to a big-endian CTR counter block.
func addCounter(ctr []byte, n uint64) {
	carry := n
	for i := len(ctr) - 1; i >= 0 && carry > 0; i-- {
		sum := uint64(ctr[i]) + (carry & 0xff)
		ctr[i] = byte(sum)
		carry = (carry >> 8) + (sum >> 8)
	}
}

// LoadOrCreateKey reads a hex-encoded 32-byte key, creating it (0600) when
// absent. The key must live outside the store.
func LoadOrCreateKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		key, decErr := hex.DecodeString(strings.TrimSpace(string(data)))
		if decErr != nil {
			return nil, fmt.Errorf("key %s is not valid hex: %w", path, decErr)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("key %s must be 32 bytes (64 hex chars), got %d", path, len(key))
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read key %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create key dir for %s: %w", path, err)
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("write key %s: %w", path, err)
	}
	return key, nil
}
