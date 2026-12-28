package handlers

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// beforeFirstPut is a store that runs hook once, before the first object is
// written to it.
type beforeFirstPut struct {
	blobstore.Store
	once sync.Once
	hook func()
}

func (s *beforeFirstPut) Put(ctx context.Context, key string, data []byte) error {
	s.once.Do(s.hook)
	return s.Store.Put(ctx, key, data)
}

// TestTVChannelLogoUploadLosingToAChannelDeleteStoresNothingDB pins the
// upload that loses to a delete of its channel. The delete commits and
// empties the channel's directory after the upload judged its revision and
// before the upload writes its objects, so the delete cannot remove them,
// and the upload then finds no channel to name them. The upload answers not
// found and removes what it stored: nothing else would, since a channel id
// is never used again.
func TestTVChannelLogoUploadLosingToAChannelDeleteStoresNothingDB(t *testing.T) {
	f, ctx := newTVLogoFixture(t)
	racing := &beforeFirstPut{Store: f.store}
	racing.hook = func() {
		if err := f.h.DeleteAdminTVChannel(ctx, f.channel.ID, f.channel.Revision); err != nil {
			t.Errorf("delete channel: %v", err)
		}
	}
	f.h.SetArtwork(racing, f.h.logoURLs)
	if _, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, f.channel.Revision, tvTestLogo(t, color.NRGBA{R: 200, A: 255})); !errors.Is(err, tv.ErrNotFound) {
		t.Errorf("an upload whose channel was deleted meanwhile: %v, want ErrNotFound", err)
	}
	if keys := f.stored(ctx); len(keys) != 0 {
		t.Errorf("the deleted channel's directory holds %v; want nothing", keys)
	}
}

// failingPut is a store whose n-th write fails.
type failingPut struct {
	blobstore.Store
	n, calls int
}

func (s *failingPut) Put(ctx context.Context, key string, data []byte) error {
	if s.calls++; s.calls == s.n {
		return errors.New("the store refused the object")
	}
	return s.Store.Put(ctx, key, data)
}

// TestTVChannelLogoUploadThatFailsPartwayStoresNothingDB pins the upload
// whose second object the store refuses after it took the first. The
// channel keeps the logo it had, and the first object is removed: no row
// would ever name it. An upload of the bytes the channel's logo already has
// that fails the same way leaves that logo's objects alone.
func TestTVChannelLogoUploadThatFailsPartwayStoresNothingDB(t *testing.T) {
	f, ctx := newTVLogoFixture(t)
	red, blue := tvTestLogo(t, color.NRGBA{R: 200, A: 255}), tvTestLogo(t, color.NRGBA{B: 200, A: 255})
	resolver := f.h.logoURLs
	f.h.SetArtwork(&failingPut{Store: f.store, n: 2}, resolver)
	if _, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, f.channel.Revision, red); err == nil || errors.Is(err, tv.ErrNotFound) {
		t.Errorf("an upload the store refused partway: %v, want a failure", err)
	}
	if keys := f.stored(ctx); len(keys) != 0 {
		t.Errorf("a failed upload left %v in the artwork store", keys)
	}

	f.h.SetArtwork(f.store, resolver)
	kept := f.upload(ctx, f.channel.Revision, color.NRGBA{B: 200, A: 255})
	keys := f.stored(ctx)
	for _, c := range []struct {
		name string
		data []byte
	}{{"another image", red}, {"the image the channel has", blue}} {
		f.h.SetArtwork(&failingPut{Store: f.store, n: 2}, resolver)
		if _, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, kept.Revision, c.data); err == nil {
			t.Errorf("%s, refused partway: no failure", c.name)
		}
		if after := f.stored(ctx); !slices.Equal(after, keys) {
			t.Errorf("%s, refused partway: the store holds %v; want the channel's logo %v and nothing else", c.name, after, keys)
		}
	}
	f.h.SetArtwork(f.store, resolver)
	if current, err := f.h.GetAdminTVChannel(ctx, f.channel.ID); err != nil || current.ArtworkRef != kept.ArtworkRef || current.Revision != kept.Revision {
		t.Errorf("after the failed uploads the channel names %q at revision %d, %v; want the logo it had", current.ArtworkRef, current.Revision, err)
	}
}

// TestTVChannelLogoIsJPEGPNGOrWebPDB pins the formats a logo may be, by its
// bytes: a JPEG and a WebP are stored as a PNG is, and a GIF, which the
// image library also reads and a sender can declare as anything, is refused
// as the request's image being wrong and stores nothing.
func TestTVChannelLogoIsJPEGPNGOrWebPDB(t *testing.T) {
	f, ctx := newTVLogoFixture(t)
	picture := image.NewNRGBA(image.Rect(0, 0, 320, 160))
	for i := range picture.Pix {
		picture.Pix[i] = 0xc0
	}
	var animation, photo bytes.Buffer
	frame := image.NewPaletted(image.Rect(0, 0, 64, 64), color.Palette{color.Black, color.White})
	if err := gif.Encode(&animation, frame, nil); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&photo, picture, nil); err != nil {
		t.Fatal(err)
	}
	webp, err := imageutil.EncodeWebPWidth(tvTestLogo(t, color.NRGBA{G: 200, A: 255}), 300)
	if err != nil {
		t.Fatalf("encode a WebP: %v", err)
	}
	var apiErr *APIError
	if _, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, f.channel.Revision, animation.Bytes()); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Errorf("a GIF: %v, want a 400", err)
	}
	if keys := f.stored(ctx); len(keys) != 0 {
		t.Errorf("a refused GIF stored %v", keys)
	}
	revision := f.channel.Revision
	for name, data := range map[string][]byte{"a JPEG": photo.Bytes(), "a WebP": webp} {
		channel, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, revision, data)
		if err != nil || !strings.HasSuffix(channel.ArtworkRef, ".webp") || channel.LogoURL == "" || len(f.stored(ctx)) != 2 {
			t.Fatalf("%s: ref %q, url %q, %v, objects %v; want it stored as a WebP logo", name, channel.ArtworkRef, channel.LogoURL, err, f.stored(ctx))
		}
		revision = channel.Revision
	}
}
