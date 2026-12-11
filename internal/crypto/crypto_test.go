package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	return key
}

func TestRoundTrip(t *testing.T) {
	c, err := NewCipher(testKey(t))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	plaintext := []byte("sk-upstream-secret")
	sealed, err := c.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(sealed, plaintext) {
		t.Fatal("ciphertext contains plaintext")
	}

	got, err := c.Open(sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("Open = %q, want %q", got, plaintext)
	}

	again, err := c.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal twice: %v", err)
	}
	if bytes.Equal(sealed, again) {
		t.Fatal("two Seals of the same plaintext are identical; nonce is not random")
	}
}

func TestParseMasterKey(t *testing.T) {
	key := testKey(t)

	valid := map[string]string{
		"hex":    hex.EncodeToString(key),
		"base64": base64.StdEncoding.EncodeToString(key),
	}
	for name, s := range valid {
		got, err := ParseMasterKey(s)
		if err != nil {
			t.Fatalf("%s: ParseMasterKey: %v", name, err)
		}
		if !bytes.Equal(got, key) {
			t.Fatalf("%s: key mismatch", name)
		}
	}

	invalid := map[string]string{
		"empty":         "",
		"short":         "short",
		"16 bytes":      hex.EncodeToString(key[:16]),
		"whitespace":    "  ",
		"repeated byte": strings.Repeat("ab", 32),
		"all zero":      hex.EncodeToString(make([]byte, 32)),
	}
	for name, s := range invalid {
		if _, err := ParseMasterKey(s); err == nil {
			t.Fatalf("%s: ParseMasterKey accepted an invalid key", name)
		}
	}
}

func TestOpenTampered(t *testing.T) {
	c, err := NewCipher(testKey(t))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	sealed, err := c.Seal([]byte("secret"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	sealed[len(sealed)-1] ^= 0xff
	if _, err := c.Open(sealed); err == nil {
		t.Fatal("Open accepted tampered ciphertext")
	}
	if _, err := c.Open([]byte("tiny")); err == nil {
		t.Fatal("Open accepted a too-short blob")
	}
	_ = strings.TrimSpace("")
}
