package themesongs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/golang-jwt/jwt/v5"
)

type fixedStore struct{ files []File }

func (s *fixedStore) Resolve(_ context.Context, id string, _ bool, _ catalog.AccessFilter) (string, []File, error) {
	return id, s.files, nil
}

func testFile(t *testing.T) File {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "theme.mp3")
	if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return File{Song: Song{ID: "1", Title: "Theme", Container: "mp3"}, OwnerPath: dir, Path: path, Size: info.Size(), Modified: info.ModTime().Truncate(time.Microsecond)}
}

func TestGrantBindsIdentityOwnerAndFile(t *testing.T) {
	file := testFile(t)
	svc := NewService(&fixedStore{[]File{file}}, "secret")
	identity := Identity{UserID: 7, ProfileID: "profile", SessionID: "session", PolicyRevision: 3}
	token, expiry, err := svc.Mint(identity, "movie", file, DeliveryOriginal, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(expiry) > time.Minute {
		t.Fatal("grant exceeds login lifetime")
	}
	grant, err := svc.Validate(token, "movie", "1")
	if err != nil || grant.Identity != identity || grant.Size != file.Size || grant.Modified != file.Modified.UnixNano() || grant.Delivery != DeliveryOriginal {
		t.Fatalf("grant=%+v err=%v", grant, err)
	}
	for _, pair := range [][2]string{{"other", "1"}, {"movie", "2"}} {
		if _, err := svc.Validate(token, pair[0], pair[1]); !errors.Is(err, ErrGrant) {
			t.Fatal("cross-resource grant accepted")
		}
	}
	if _, err := NewService(&fixedStore{}, "other secret").Validate(token, "movie", "1"); !errors.Is(err, ErrGrant) {
		t.Fatal("wrong key accepted")
	}
	if _, _, err := svc.Mint(identity, "movie", file, DeliveryOriginal, time.Now().Add(-time.Second)); !errors.Is(err, ErrGrant) {
		t.Fatal("expired identity accepted")
	}
	converted, _, err := svc.Mint(identity, "movie", file, DeliveryConverted, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if grant, err := svc.Validate(converted, "movie", "1"); err != nil || grant.Delivery != DeliveryConverted {
		t.Fatalf("converted grant=%+v err=%v", grant, err)
	}
	// An API that predates conversion validates only the original audience, so
	// it must refuse a converted grant rather than serve the original bytes.
	if _, err := jwt.ParseWithClaims(converted, &Grant{}, func(*jwt.Token) (any, error) { return svc.key, nil }, jwt.WithAudience(grantAudienceOriginal)); err == nil {
		t.Fatal("converted grant carries the original audience")
	}
}

func TestOpenRefusesEscapingSymlink(t *testing.T) {
	file := testFile(t)
	outside := filepath.Join(t.TempDir(), "secret.mp3")
	if err := os.Rename(file.Path, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, file.Path); err != nil {
		t.Fatal(err)
	}
	if f, err := Open(file); !errors.Is(err, ErrUnavailable) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatal("escaping symlink accepted", err)
	}
}
