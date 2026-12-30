package backup

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/secret"
)

func testArchiveKey(t *testing.T, seed string) *ArchiveKey {
	t.Helper()
	key, err := NewArchiveKey(testMasterKey(seed))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// testMasterKey is the SECRET_KEY testArchiveKey and seedManifestKey derive
// from.
func testMasterKey(seed string) []byte { return []byte(seed + strings.Repeat("k", 40)) }

// seedManifestKey is the manifest key of testArchiveKey's server.
func seedManifestKey(t *testing.T, seed string) []byte {
	t.Helper()
	key, err := secret.BackupManifestKey(testMasterKey(seed))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func encryptBytes(t *testing.T, key *ArchiveKey, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := key.Encrypt(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestArchiveEncryptionRoundTrip: what a backup stores decrypts to what it
// was given, the stored digest is of the ciphertext a manifest records, and
// another key, a damaged payload, or a truncated file never yields
// plaintext that passes.
func TestArchiveEncryptionRoundTrip(t *testing.T) {
	key := testArchiveKey(t, "server-a")
	plain := make([]byte, 200_000) // several age chunks
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	stored, err := io.ReadAll(key.encryptingReader(bytes.NewReader(plain)))
	if err != nil {
		t.Fatal(err)
	}
	if !isAgeHeader(stored) || bytes.Contains(stored, plain[:64]) {
		t.Fatal("stored bytes are not an age file of the plaintext")
	}

	r, err := openStored(io.NopCloser(bytes.NewReader(stored)), key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypted %d bytes, %v; want the %d plaintext bytes", len(got), err, len(plain))
	}
	entry, err := r.storedEntry("db.dump.age")
	sum := sha256.Sum256(stored)
	if err != nil || entry.SHA256 != hex.EncodeToString(sum[:]) || entry.Size != int64(len(stored)) {
		t.Fatalf("stored entry = %+v, %v; want the ciphertext's size and SHA-256", entry, err)
	}

	if _, err := openStored(io.NopCloser(bytes.NewReader(stored)), testArchiveKey(t, "server-b")); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("another key = %v, want ErrWrongKey", err)
	}
	damaged := append([]byte(nil), stored...)
	damaged[len(damaged)/2] ^= 1
	truncated := stored[:len(stored)-100]
	for name, data := range map[string][]byte{"damaged": damaged, "truncated": truncated} {
		r, err := openStored(io.NopCloser(bytes.NewReader(data)), key)
		if err == nil {
			_, err = io.ReadAll(r)
		}
		if err == nil {
			t.Fatalf("%s ciphertext decrypted without an error", name)
		}
	}
}
