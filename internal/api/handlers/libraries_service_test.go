package handlers

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/h2non/bimg"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// The admin page polls the matcher queue and cancels a fetch when it
// refetches, so a fetch the client abandoned must not log a server failure;
// a database that is really down still must.
func TestListMetadataMatchQueues_LogsOnlyRealFailures(t *testing.T) {
	// Nothing listens on port 1: a query either sees the canceled context or
	// fails to connect.
	pool, err := pgxpool.New(t.Context(), "postgres://silo@127.0.0.1:1/silo?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	h := &LibraryHandler{folderRepo: catalog.NewFolderRepository(pool)}
	logs := captureDefaultLog(t)

	abandoned, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.ListMetadataMatchQueues(abandoned); err == nil {
		t.Fatal("abandoned request: want an error")
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("an abandoned request was logged as a failure: %q", logs.String())
	}

	if _, err := h.ListMetadataMatchQueues(t.Context()); err == nil {
		t.Fatal("unreachable database: want an error")
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("an unreachable database was not logged as a failure: %q", logs.String())
	}
}

// Bytes that are not an image the poster accepts are the client's fault.
func TestStoredLibraryPosterRejectsNonImages(t *testing.T) {
	for _, data := range []string{"not an image", `<svg xmlns="http://www.w3.org/2000/svg" width="16" height="9"/>`} {
		_, _, err := storedLibraryPoster(t.Context(), 1, []byte(data))
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusBadRequest {
			t.Errorf("storedLibraryPoster(%.12q) error = %v, want a 400", data, err)
		}
	}
}

// posterTestImage is a width×height gradient with fine detail, so a lossy
// re-encode changes its bytes.
func posterTestImage(width, height int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			i := img.PixOffset(x, y)
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = uint8(x), uint8(y), uint8(x^y), 255
		}
	}
	return img
}

func posterTestJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, posterTestImage(width, height), &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A poster that fits the box is stored as uploaded, under its own format's
// extension, so it does not lose a generation. A larger one is re-encoded to
// a WebP within the box.
func TestStoredLibraryPosterKeepsUploadsThatFit(t *testing.T) {
	var raw bytes.Buffer
	if err := png.Encode(&raw, posterTestImage(320, 180)); err != nil {
		t.Fatal(err)
	}
	// Above the re-encode's quality, so its re-encode would be smaller.
	fittingWebP, err := bimg.NewImage(raw.Bytes()).Process(bimg.Options{Type: bimg.WEBP, Quality: 100})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		data []byte
		ext  string
	}{
		{"fitting JPEG", posterTestJPEG(t, 1920, 1080), ".jpg"},
		{"fitting WebP", fittingWebP, ".webp"},
	} {
		stored, ext, err := storedLibraryPoster(t.Context(), 1, tc.data)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !bytes.Equal(stored, tc.data) || ext != tc.ext {
			t.Errorf("%s: stored %d of %d bytes unchanged = %v, ext %q; want the upload byte for byte as %q",
				tc.name, len(stored), len(tc.data), bytes.Equal(stored, tc.data), ext, tc.ext)
		}
	}

	stored, ext, err := storedLibraryPoster(t.Context(), 1, posterTestJPEG(t, 2400, 1350))
	if err != nil {
		t.Fatalf("oversized JPEG: %v", err)
	}
	size, err := bimg.NewImage(stored).Size()
	if err != nil || ext != ".webp" || bimg.DetermineImageType(stored) != bimg.WEBP || size.Width != 1920 || size.Height != 1080 {
		t.Errorf("oversized JPEG: stored %s %dx%d as %q (%v), want a 1920x1080 WebP as .webp",
			bimg.ImageTypeName(bimg.DetermineImageType(stored)), size.Width, size.Height, ext, err)
	}
}
