package handlers

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

func TestProfileAvatarStoreAllowsOnlyLocalWithoutPrivateS3(t *testing.T) {
	localStores, backend, err := blobstore.Open(context.Background(), blobstore.Options{Backend: blobstore.BackendLocal, LocalPath: t.TempDir(), Settings: avatarStorageSettings{}})
	if err != nil {
		t.Fatal(err)
	}
	if backend != blobstore.BackendLocal {
		t.Fatal(backend)
	}
	local := localStores.Assets
	store := NewProfileAvatarStore(localStores)
	if store != local {
		t.Fatal("local storage not selected")
	}
	if _, ok := store.(blobstore.DirectURLer); ok {
		t.Fatal("local storage advertises direct URLs")
	}
	signer := artworkurl.NewSigner("test-secret", time.Minute)
	avatars := profileavatar.New(profileavatar.Config{Store: store, Resolver: artworkurl.NewServerResolver(signer), LegacyTTL: time.Minute})
	_, rawURL := avatars.URL(context.Background(), "upload:profile-avatars/1/main/original.webp")
	signed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := strconv.ParseInt(signed.Query().Get("exp"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := signer.Verify(strings.TrimPrefix(signed.Path, "/api/v2/artwork/"), exp, signed.Query().Get("sig"), time.Now()); err != nil {
		t.Fatal(err)
	}
	// An S3 deployment with no private bucket has nowhere to put avatars. The
	// public artwork bucket is never a substitute.
	public := blobstore.NewS3(&s3client.Client{})
	if NewProfileAvatarStore(blobstore.Stores{Assets: public}) != nil {
		t.Fatal("public S3 accepted for avatars")
	}
	if NewProfileAvatarStore(blobstore.Stores{}) != nil {
		t.Fatal("missing storage accepted")
	}
}

type avatarStorageSettings struct{}

func (avatarStorageSettings) Get(context.Context, string) (string, error) { return "", nil }
func (avatarStorageSettings) Set(context.Context, string, string) error   { return nil }
func (avatarStorageSettings) SetIfAbsent(context.Context, string, string) (bool, error) {
	return true, nil
}

func (avatarStorageSettings) UpdateAtomic(_ context.Context, update func(map[string]string) (map[string]string, error)) error {
	_, err := update(nil)
	return err
}
