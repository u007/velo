package velo

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func testCodec(t *testing.T) *Codec {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	c, err := NewCodec(key, true)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCodecRoundTrip(t *testing.T) {
	c := testCodec(t)
	plain := []byte("the quick brown fox jumps over the lazy dog")
	oid, size, err := c.IdentityReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(plain)) {
		t.Fatalf("size = %d, want %d", size, len(plain))
	}
	var body bytes.Buffer
	if _, err := c.EncodeTo(&body, bytes.NewReader(plain), oid); err != nil {
		t.Fatal(err)
	}
	if body.Len() != len(plain)+32 {
		t.Fatalf("body length = %d, want plain+32", body.Len())
	}
	if bytes.Contains(body.Bytes(), []byte("quick brown fox")) {
		t.Fatal("ciphertext leaks plaintext")
	}
	var out bytes.Buffer
	n, err := c.DecodeTo(&out, bytes.NewReader(body.Bytes()), oid, size)
	if err != nil {
		t.Fatal(err)
	}
	if n != size || !bytes.Equal(out.Bytes(), plain) {
		t.Fatalf("round trip mismatch: n=%d out=%q", n, out.String())
	}
}

func TestCodecDeterministicForDedup(t *testing.T) {
	c := testCodec(t)
	plain := []byte("identical content")
	oid, _, err := c.IdentityReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	var a, b bytes.Buffer
	if _, err := c.EncodeTo(&a, bytes.NewReader(plain), oid); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EncodeTo(&b, bytes.NewReader(plain), oid); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("encryption must be deterministic to keep CAS dedup")
	}
}

func TestCodecTamperDetected(t *testing.T) {
	c := testCodec(t)
	plain := []byte("authenticated content")
	oid, size, _ := c.IdentityReader(bytes.NewReader(plain))
	var body bytes.Buffer
	c.EncodeTo(&body, bytes.NewReader(plain), oid)
	b := body.Bytes()
	b[2] ^= 0xff
	var out bytes.Buffer
	if _, err := c.DecodeTo(&out, bytes.NewReader(b), oid, size); err == nil {
		t.Fatal("tampered body must fail authentication")
	}
}

func TestCodecRange(t *testing.T) {
	c := testCodec(t)
	plain := []byte("0123456789abcdefghij")
	oid, size, _ := c.IdentityReader(bytes.NewReader(plain))
	var body bytes.Buffer
	c.EncodeTo(&body, bytes.NewReader(plain), oid)
	var out bytes.Buffer
	if _, err := c.DecryptRange(&out, bytes.NewReader(body.Bytes()), oid, size, 5, 15); err != nil {
		t.Fatal(err)
	}
	if out.String() != "56789abcde" {
		t.Fatalf("range = %q", out.String())
	}
	// A range that starts mid-block still lines up.
	var out2 bytes.Buffer
	if _, err := c.DecryptRange(&out2, bytes.NewReader(body.Bytes()), oid, size, 3, 7); err != nil {
		t.Fatal(err)
	}
	if out2.String() != "3456" {
		t.Fatalf("mid-block range = %q", out2.String())
	}
}

func TestCodecIdentityDiffersByContent(t *testing.T) {
	c := testCodec(t)
	a, _, _ := c.IdentityReader(bytes.NewReader([]byte("a")))
	b, _, _ := c.IdentityReader(bytes.NewReader([]byte("b")))
	if a == b {
		t.Fatal("different content must have different identities")
	}
	if len(a) != 64 {
		t.Fatalf("identity should be a 32-byte hex digest, got %d chars", len(a))
	}
}

func TestPlainCodecIdentityIsSHA256(t *testing.T) {
	c := PlainCodec()
	plain := []byte("abc")
	oid, size, err := c.IdentityReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	if oid != checksumBytes(plain) {
		t.Fatalf("plain identity = %s, want sha256", oid)
	}
	if size != 3 {
		t.Fatalf("size = %d", size)
	}
	var body bytes.Buffer
	c.EncodeTo(&body, bytes.NewReader(plain), oid)
	if body.String() != "abc" {
		t.Fatalf("plain codec must not transform: %q", body.String())
	}
}
