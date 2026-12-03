package secrets

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSealOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "secrets.key")
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != keySize {
		t.Fatalf("key file: %v %v", fi, err)
	}
	sealed, err := b.Seal([]byte("s3cret-chap-secret"), "ig-1/chap")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("s3cret")) {
		t.Fatal("sealed value holds the plain text")
	}
	got, err := b.Open(sealed, "ig-1/chap")
	if err != nil || string(got) != "s3cret-chap-secret" {
		t.Fatalf("open: %q %v", got, err)
	}

	// The same key file opens it again (a restart).
	b2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b2.Open(sealed, "ig-1/chap"); err != nil || string(got) != "s3cret-chap-secret" {
		t.Fatalf("reopen: %q %v", got, err)
	}

	// Another field or object, another key, damage: all refused.
	other, _ := Open(filepath.Join(t.TempDir(), "other.key"))
	damaged := bytes.Clone(sealed)
	damaged[len(damaged)-1] ^= 1
	for name, try := range map[string]func() ([]byte, error){
		"context": func() ([]byte, error) { return b.Open(sealed, "ig-2/chap") },
		"key":     func() ([]byte, error) { return other.Open(sealed, "ig-1/chap") },
		"damaged": func() ([]byte, error) { return b.Open(damaged, "ig-1/chap") },
		"short":   func() ([]byte, error) { return b.Open(sealed[:5], "ig-1/chap") },
	} {
		if _, err := try(); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: %v, want ErrUnreadable", name, err)
		}
	}
}

func TestOpenRejectsBadKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("a 5-byte key was accepted")
	}
}
