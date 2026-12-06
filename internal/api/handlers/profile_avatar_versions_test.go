package handlers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// avatarUpdateFailingStore fails every profile update while fail is set.
type avatarUpdateFailingStore struct {
	userstore.UserStore
	fail bool
}

func (s *avatarUpdateFailingStore) UpdateProfile(ctx context.Context, id string, in userstore.UpdateProfileInput) error {
	if s.fail {
		return errors.New("profile update refused")
	}
	return s.UserStore.UpdateProfile(ctx, id, in)
}

type avatarFixture struct {
	t       *testing.T
	h       *ProfileHandler
	store   userstore.UserStore
	objects *blobstoretest.Memory
}

func newAvatarFixture(t *testing.T, store userstore.UserStore) *avatarFixture {
	t.Helper()
	objects := blobstoretest.New()
	h := NewProfileHandler(testUserStoreProvider{store: store})
	h.AvatarStore = objects
	return &avatarFixture{t: t, h: h, store: store, objects: objects}
}

// upload stores data as profileID's avatar and returns the reference the
// profile then holds.
func (f *avatarFixture) upload(profileID string, data []byte) (string, error) {
	f.t.Helper()
	_, err := f.h.UploadAvatar(f.t.Context(), ProfileAvatarUpload{
		UserID: 1, ProfileID: profileID, ContentType: "image/jpeg", File: bytes.NewReader(data),
	})
	if err != nil {
		return "", err
	}
	return f.ref(profileID), nil
}

func (f *avatarFixture) ref(profileID string) string {
	f.t.Helper()
	profile, err := f.store.GetProfile(f.t.Context(), profileID)
	if err != nil || profile == nil {
		f.t.Fatalf("GetProfile %s: %v", profileID, err)
	}
	return profile.Avatar
}

func (f *avatarFixture) read(key string) []byte {
	f.t.Helper()
	body, _, err := f.objects.Get(f.t.Context(), key)
	if err != nil {
		f.t.Fatalf("read %s: %v", key, err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

func (f *avatarFixture) objectCount(prefix string) int {
	f.t.Helper()
	items, _, err := f.objects.List(f.t.Context(), prefix, "", 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(items)
}

// canceledCleanupStore refuses a prefix delete whose context is canceled, as
// the S3 client and the filesystem store do. blobstoretest.Memory ignores the
// context, so without this a canceled request could not show the difference.
type canceledCleanupStore struct{ *blobstoretest.Memory }

func (s canceledCleanupStore) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return s.Memory.DeletePrefix(ctx, prefix)
}

// cancelAfterAvatarClearStore cancels the request once the profile update that
// clears the avatar has committed, as a client that disconnects at that moment.
type cancelAfterAvatarClearStore struct {
	userstore.UserStore
	cancel context.CancelFunc
}

func (s *cancelAfterAvatarClearStore) UpdateProfile(ctx context.Context, id string, in userstore.UpdateProfileInput) error {
	if err := s.UserStore.UpdateProfile(ctx, id, in); err != nil {
		return err
	}
	if in.Avatar != nil && *in.Avatar == "" {
		s.cancel()
	}
	return nil
}

// An avatar's two stored objects name the revision of their bytes, so a new
// upload never overwrites the avatar a client may still be loading, and
// uploading the same image again lands on the same keys.
func TestAvatarUploadsKeepEachVersion(t *testing.T) {
	f := newAvatarFixture(t, newProfileTestStore(t))
	a, b := testCollectionPosterJPEG(t), testCollectionSolidJPEG(t)

	refA, err := f.upload("profile-1", a)
	if err != nil {
		t.Fatal(err)
	}
	refB, err := f.upload("profile-1", b)
	if err != nil {
		t.Fatal(err)
	}
	refAAgain, err := f.upload("profile-1", a)
	if err != nil {
		t.Fatal(err)
	}

	if refAAgain != refA || refB == refA {
		t.Fatalf("refs A %q, B %q, A again %q: want A twice the same and B different", refA, refB, refAAgain)
	}
	if !strings.HasPrefix(refA, "upload:profile-avatars/1/profile-1/original.") {
		t.Fatalf("ref %q does not name a versioned original", refA)
	}
	for _, ref := range []string{refA, refB} {
		original := strings.TrimPrefix(ref, "upload:")
		for _, key := range []string{original, artworkkey.Variant(original, "w256")} {
			if _, err := f.objects.Stat(t.Context(), key); err != nil {
				t.Errorf("object %s is gone: %v", key, err)
			}
			if got := artworkkey.CacheControl(key); got != artworkkey.CacheWeek {
				t.Errorf("CacheControl(%s) = %q, want %q", key, got, artworkkey.CacheWeek)
			}
		}
	}
}

// A profile update that fails after the objects are written leaves the profile
// on the avatar it had, and that avatar's objects as they were.
func TestAvatarFailedProfileUpdateKeepsServedAvatar(t *testing.T) {
	store := &avatarUpdateFailingStore{UserStore: newProfileTestStore(t)}
	f := newAvatarFixture(t, store)

	refA, err := f.upload("profile-1", testCollectionPosterJPEG(t))
	if err != nil {
		t.Fatal(err)
	}
	original := strings.TrimPrefix(refA, "upload:")
	before := f.read(original)

	store.fail = true
	_, err = f.upload("profile-1", testCollectionSolidJPEG(t))
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("err = %v, want a 500 APIError", err)
	}
	store.fail = false

	if got := f.ref("profile-1"); got != refA {
		t.Fatalf("avatar ref = %q, want the unchanged %q", got, refA)
	}
	if after := f.read(original); !bytes.Equal(after, before) {
		t.Fatal("the failed upload changed the bytes of the avatar the profile still shows")
	}
	if _, err := f.objects.Stat(t.Context(), artworkkey.Variant(original, "w256")); err != nil {
		t.Fatalf("the served avatar's display variant is gone: %v", err)
	}
}

// Deleting a profile removes every avatar version it stored, whatever its
// last reference is: an uploaded avatar, or a preset chosen after uploads.
func TestProfileDeleteRemovesAvatarPrefix(t *testing.T) {
	f := newAvatarFixture(t, newProfileTestStore(t))
	ctx := t.Context()
	for _, id := range []string{"profile-2", "profile-3"} {
		if err := f.store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
		for _, data := range [][]byte{testCollectionPosterJPEG(t), testCollectionSolidJPEG(t)} {
			if _, err := f.upload(id, data); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The second profile switched to a preset after its uploads, leaving them.
	preset := "preset:avatar-1"
	if err := f.store.UpdateProfile(ctx, "profile-3", userstore.UpdateProfileInput{Avatar: &preset}); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"profile-2", "profile-3"} {
		prefix := "profile-avatars/1/" + id + "/"
		if f.objectCount(prefix) == 0 {
			t.Fatalf("%s holds no avatar objects before the delete", prefix)
		}
		if err := f.h.DeleteProfile(profileServiceContext("profile-1"), ProfileDeleteCommand{
			UserID: 1, ProfileID: id, ActiveProfileID: "profile-1", VerifyProfile: noProfileVerification,
		}); err != nil {
			t.Fatalf("DeleteProfile %s: %v", id, err)
		}
		if left := f.objectCount(prefix); left != 0 {
			t.Errorf("%d avatar objects of %s survive the profile delete", left, id)
		}
	}
}

// Clearing an avatar removes every stored version even when the client
// disconnects once the clear has committed: the profile no longer names an
// uploaded avatar, so a repeated clear would find nothing to remove.
func TestAvatarClearRemovesVersionsAfterRequestCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &cancelAfterAvatarClearStore{UserStore: newProfileTestStore(t), cancel: cancel}
	f := newAvatarFixture(t, store)
	f.h.AvatarStore = canceledCleanupStore{Memory: f.objects}
	for _, data := range [][]byte{testCollectionPosterJPEG(t), testCollectionSolidJPEG(t)} {
		if _, err := f.upload("profile-1", data); err != nil {
			t.Fatal(err)
		}
	}
	const prefix = "profile-avatars/1/profile-1/"
	if f.objectCount(prefix) == 0 {
		t.Fatalf("%s holds no avatar objects before the clear", prefix)
	}

	// The response may fail once the request is canceled; the cleanup must not.
	_, _ = f.h.DeleteAvatar(ctx, 1, "profile-1")

	if got := f.ref("profile-1"); got != "" {
		t.Fatalf("avatar ref = %q after the clear, want it empty", got)
	}
	if left := f.objectCount(prefix); left != 0 {
		t.Errorf("%d avatar objects survive a clear whose request was canceled", left)
	}
}
