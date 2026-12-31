package jellycompat

import (
	"bytes"
	"image/png"
	"testing"
	"testing/synctest"
	"time"
)

func TestGeneratedCollectionPosterRendersPNG(t *testing.T) {
	data, err := generatedCollectionPoster("Sci-Fi Favorites")
	if err != nil {
		t.Fatalf("generatedCollectionPoster: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode rendered PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != generatedPosterWidth || b.Dy() != generatedPosterHeight {
		t.Fatalf("poster bounds = %dx%d, want %dx%d", b.Dx(), b.Dy(), generatedPosterWidth, generatedPosterHeight)
	}
}

func TestPosterCacheIdleExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newPosterCache(4, 25*time.Millisecond)
		c.put("alpha", []byte("png-a"))
		if got, ok := c.get("alpha"); !ok || string(got) != "png-a" {
			t.Fatalf("get alpha = %q, %v", got, ok)
		}

		time.Sleep(30 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		synctest.Wait()
		c.mu.Lock()
		empty := len(c.entries) == 0 && c.expiry == nil
		c.mu.Unlock()
		if !empty {
			t.Fatal("posterCache did not expire entries after idle timeout")
		}
	})
}
