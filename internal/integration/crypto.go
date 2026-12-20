// Package integration implements encrypted credential storage, SSRF-safe HTTP
// delivery, webhook/chat/Jira providers, and the durable outbox dispatcher.
package integration

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
)

const (
	keystoreKeySize   = 32
	keystoreNonceSize = 12
)

var (
	// ErrInvalidKey reports a missing or malformed AES-256 key.
	ErrInvalidKey = errors.New("integration: invalid encryption key")
	// ErrDecryptFailed reports authentication, length, or AAD verification failure.
	ErrDecryptFailed = errors.New("integration: decryption failed")
)

// Keystore encrypts and decrypts integration secrets and queued payloads with AES-256-GCM.
type Keystore struct {
	aead cipher.AEAD
}

// NewKeystore constructs a Keystore from a 32-byte AES-256 key.
func NewKeystore(key []byte) (*Keystore, error) {
	if len(key) != keystoreKeySize {
		return nil, ErrInvalidKey
	}
	dup := make([]byte, keystoreKeySize)
	copy(dup, key)
	block, err := aes.NewCipher(dup)
	if err != nil {
		return nil, ErrInvalidKey
	}
	aead, err := cipher.NewGCMWithNonceSize(block, keystoreNonceSize)
	if err != nil {
		return nil, ErrInvalidKey
	}
	return &Keystore{aead: aead}, nil
}

// Encrypt seals plaintext with a fresh random 12-byte nonce prepended to the output.
func (k *Keystore) Encrypt(plaintext, aad []byte) ([]byte, error) {
	if k == nil || k.aead == nil {
		return nil, ErrInvalidKey
	}
	nonce := make([]byte, keystoreNonceSize, keystoreNonceSize+len(plaintext)+k.aead.Overhead())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, errors.New("integration: failed to generate nonce")
	}
	return k.aead.Seal(nonce, nonce, plaintext, aad), nil
}

// Decrypt verifies the nonce, tag, and AAD and returns the decrypted plaintext.
func (k *Keystore) Decrypt(ciphertext, aad []byte) ([]byte, error) {
	if k == nil || k.aead == nil {
		return nil, ErrInvalidKey
	}
	minLen := keystoreNonceSize + k.aead.Overhead()
	if len(ciphertext) < minLen {
		return nil, ErrDecryptFailed
	}
	nonce := ciphertext[:keystoreNonceSize]
	sealed := ciphertext[keystoreNonceSize:]
	pt, err := k.aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	return pt, nil
}

// ConnAAD returns the null-delimited AAD bound to a connection's secrets.
func ConnAAD(userID, connID, provider, origin string) []byte {
	return []byte("conn\x00" + userID + "\x00" + connID + "\x00" + provider + "\x00" + origin)
}

// DeliveryAAD returns the null-delimited AAD bound to a delivery's outbox payload.
func DeliveryAAD(userID, deliveryID string) []byte {
	return []byte("del\x00" + userID + "\x00" + deliveryID)
}
