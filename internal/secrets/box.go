// Package secrets keeps the secrets velod must be able to read back (iSCSI CHAP secrets, NVMe
// DH-HMAC-CHAP keys: the targets need them in the clear) encrypted in its database.
//
// The key is a file of its own beside the database, never in it: a configuration backup (a copy
// of the database) then holds no secret in a usable form, and restoring one on another appliance
// asks for the secrets again instead of carrying them along.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrUnreadable is returned for a sealed value this appliance's key can't open: sealed with
// another key (a database restored from another appliance, or a lost key file), or damaged.
var ErrUnreadable = errors.New("secret can't be read with this appliance's key (restored from another appliance?); set it again")

const (
	keySize = 32
	version = 1
)

// Box seals and opens secrets with the appliance's key.
type Box struct {
	aead cipher.AEAD
}

// Open loads the key at path, creating it (random, mode 0600) on first use.
func Open(path string) (*Box, error) {
	key, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		key, err = create(path)
	}
	if err != nil {
		return nil, fmt.Errorf("secret key %s: %w", path, err)
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("secret key %s: %d bytes, want %d", path, len(key), keySize)
	}
	return New(key)
}

// create writes a new random key; O_EXCL, so two starts can't each write their own.
func create(path string) ([]byte, error) {
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return key, f.Close()
}

// New makes a box from a 32-byte key (tests; Open for the appliance's).
func New(key []byte) (*Box, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal encrypts plain. context names what the secret belongs to (say, an initiator group's ID
// and the field): a sealed value only opens with the same context, so one can't be moved to
// another object or field in the database.
func (b *Box) Seal(plain []byte, context string) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{version}, nonce...)
	return b.aead.Seal(out, nonce, plain, []byte(context)), nil
}

// Open decrypts a value Seal made with the same context.
func (b *Box) Open(sealed []byte, context string) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(sealed) < 1+n+b.aead.Overhead() || sealed[0] != version {
		return nil, ErrUnreadable
	}
	plain, err := b.aead.Open(nil, sealed[1:1+n], sealed[1+n:], []byte(context))
	if err != nil {
		return nil, ErrUnreadable
	}
	return plain, nil
}
