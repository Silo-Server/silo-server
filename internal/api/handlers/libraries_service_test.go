package handlers

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/image/webp"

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

func makeLibraryPosterTestImage(width, height int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	// Smooth photographic-like gradients with slight per-pixel grain so PNG
	// cannot dictionary-compress it as a tiny repeating pattern.
	var state uint32 = 0x9e3779b9
	for y := range height {
		for x := range width {
			state = state*1664525 + 1013904223
			grain := int(state>>27) - 16
			clamp := func(v int) uint8 {
				return uint8(min(max(v, 0), 255))
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: clamp(x*255/width + grain),
				G: clamp(y*255/height + grain),
				B: clamp((x+y)*255/(width+height) - grain),
				A: 255,
			})
		}
	}
	return img
}

func injectJPEGComment(t *testing.T, jpg []byte, comment string) []byte {
	t.Helper()
	if len(jpg) < 2 || jpg[0] != 0xff || jpg[1] != 0xd8 {
		t.Fatal("input is not a JPEG")
	}
	// Insert a COM (0xFFFE) metadata segment immediately after SOI.
	var seg bytes.Buffer
	seg.Write([]byte{0xff, 0xfe})
	_ = binary.Write(&seg, binary.BigEndian, uint16(len(comment)+2))
	seg.WriteString(comment)
	out := make([]byte, 0, len(jpg)+seg.Len())
	out = append(out, jpg[:2]...)
	out = append(out, seg.Bytes()...)
	out = append(out, jpg[2:]...)
	return out
}

func TestEncodeLibraryPoster(t *testing.T) {
	t.Run("resizes large 16:9 PNG to WebP within 1000px", func(t *testing.T) {
		var raw bytes.Buffer
		if err := png.Encode(&raw, makeLibraryPosterTestImage(1600, 900)); err != nil {
			t.Fatal(err)
		}
		out, err := encodeLibraryPoster(raw.Bytes())
		if err != nil {
			t.Fatalf("encodeLibraryPoster: %v", err)
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("output is not valid WebP: %v", err)
		}
		if cfg.Width != libraryPosterMaxDimension || cfg.Height > libraryPosterMaxDimension {
			t.Fatalf("encoded size = %dx%d, want width=%d and height<=%d", cfg.Width, cfg.Height, libraryPosterMaxDimension, libraryPosterMaxDimension)
		}
		if len(out) >= raw.Len() {
			t.Fatalf("encoded WebP = %d B, want smaller than input PNG = %d B", len(out), raw.Len())
		}
		// Deterministic bytes keep content-addressed upload keys stable.
		again, err := encodeLibraryPoster(raw.Bytes())
		if err != nil {
			t.Fatalf("repeat encodeLibraryPoster: %v", err)
		}
		if !bytes.Equal(out, again) {
			t.Fatal("encoding identical bytes produced different WebP output")
		}
	})

	t.Run("strips metadata and caps portrait height", func(t *testing.T) {
		var raw bytes.Buffer
		if err := jpeg.Encode(&raw, makeLibraryPosterTestImage(1200, 1800), &jpeg.Options{Quality: 92}); err != nil {
			t.Fatal(err)
		}
		const sentinel = "SILO-PRIVATE-EXIF-SENTINEL"
		withMeta := injectJPEGComment(t, raw.Bytes(), sentinel)
		out, err := encodeLibraryPoster(withMeta)
		if err != nil {
			t.Fatalf("encodeLibraryPoster: %v", err)
		}
		if bytes.Contains(out, []byte(sentinel)) {
			t.Fatal("metadata sentinel survived WebP re-encoding")
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("output is not valid WebP: %v", err)
		}
		if cfg.Height != libraryPosterMaxDimension || cfg.Width > libraryPosterMaxDimension {
			t.Fatalf("encoded portrait size = %dx%d, want height=%d and width<=%d", cfg.Width, cfg.Height, libraryPosterMaxDimension, libraryPosterMaxDimension)
		}
	})

	t.Run("does not upscale smaller image", func(t *testing.T) {
		var raw bytes.Buffer
		if err := png.Encode(&raw, makeLibraryPosterTestImage(400, 225)); err != nil {
			t.Fatal(err)
		}
		out, err := encodeLibraryPoster(raw.Bytes())
		if err != nil {
			t.Fatalf("encodeLibraryPoster: %v", err)
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("output is not valid WebP: %v", err)
		}
		if cfg.Width != 400 || cfg.Height != 225 {
			t.Fatalf("encoded size = %dx%d, want 400x225", cfg.Width, cfg.Height)
		}
	})

	t.Run("rejects invalid and disallowed inputs as 400", func(t *testing.T) {
		for name, bad := range map[string][]byte{
			"non-image bytes": []byte("not an image"),
			"svg markup":      []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16"><rect width="16" height="16"/></svg>`),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := encodeLibraryPoster(bad)
				apiErr, ok := errors.AsType[*APIError](err)
				if !ok || apiErr.Status != http.StatusBadRequest {
					t.Fatalf("err = %v, want 400 APIError", err)
				}
			})
		}
	})
}
