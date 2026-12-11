// Package crypto seals upstream provider API keys at rest.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
)

// keySize is the AES-256 key length.
const keySize = 32

// ParseMasterKey decodes a 32-byte master key given as hex or base64. A key
// made of one repeated byte (all zeros included) carries almost no entropy
// and is refused: anyone who knows the pattern can open every sealed key.
func ParseMasterKey(s string) ([]byte, error) {
	var key []byte
	if decoded, err := hex.DecodeString(s); err == nil && len(decoded) == keySize {
		key = decoded
	} else if decoded, err := base64.StdEncoding.DecodeString(s); err == nil && len(decoded) == keySize {
		key = decoded
	}
	if key == nil {
		return nil, fmt.Errorf("master key must be %d bytes encoded as hex or base64", keySize)
	}
	repeated := true
	for _, b := range key[1:] {
		if b != key[0] {
			repeated = false
			break
		}
	}
	if repeated {
		return nil, errors.New("master key must not be a single repeated byte")
	}
	return key, nil
}

// Cipher seals and opens upstream API keys with AES-256-GCM.
type Cipher struct {
	aead   cipher.AEAD
	macKey []byte
}

// NewCipher builds a Cipher from a 32-byte key.
func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("key must be %d bytes, got %d", keySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// A separate key for MAC, so deriving a session id never reuses the sealing
	// key and another install with another master key derives another id.
	macKey, err := hkdf.Key(sha256.New, key, nil, "goro session ids", keySize)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead, macKey: macKey}, nil
}

// Seal encrypts plaintext, returning nonce||ciphertext.
func (c *Cipher) Seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return c.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Open decrypts a blob produced by Seal.
func (c *Cipher) Open(sealed []byte) ([]byte, error) {
	n := c.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("ciphertext too short")
	}
	plaintext, err := c.aead.Open(nil, sealed[:n], sealed[n:], nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt: %w", err)
	}
	return plaintext, nil
}

// MAC returns a keyed digest of data, so a value derived from it is specific to
// this install's master key and cannot be reproduced by another.
func (c *Cipher) MAC(data []byte) []byte {
	h := hmac.New(sha256.New, c.macKey)
	h.Write(data)
	return h.Sum(nil)
}
