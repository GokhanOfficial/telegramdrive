package session

import (
	"crypto/rand"
	"errors"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/GokhanOfficial/telegramdrive/internal/crypto"
)

// sealAAD binds sealed blobs to session storage.
const sealAAD = "tgd-session-v1"

// Seal encrypts a serialized session (gotd JSON) under the master key with
// XChaCha20-Poly1305. The result is nonce || ciphertext, as stored in
// accounts.session_enc.
func Seal(mk crypto.MasterKey, plain []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(mk[:])
	if err != nil {
		return nil, fmt.Errorf("session: seal: %w", err)
	}
	out := make([]byte, aead.NonceSize(), aead.NonceSize()+len(plain)+aead.Overhead())
	if _, err := rand.Read(out); err != nil {
		return nil, fmt.Errorf("session: seal: nonce: %w", err)
	}
	return aead.Seal(out, out, plain, []byte(sealAAD)), nil
}

// Open decrypts a blob produced by Seal. A wrong key or any modification of
// the blob is an error.
func Open(mk crypto.MasterKey, sealed []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(mk[:])
	if err != nil {
		return nil, fmt.Errorf("session: open: %w", err)
	}
	if len(sealed) < aead.NonceSize()+aead.Overhead() {
		return nil, errors.New("session: open: sealed session too short")
	}
	n := aead.NonceSize()
	plain, err := aead.Open(nil, sealed[:n], sealed[n:], []byte(sealAAD))
	if err != nil {
		return nil, errors.New("session: open: sealed session is corrupt or the key is wrong")
	}
	return plain, nil
}
