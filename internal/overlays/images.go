package overlays

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/imageutil"
)

// Image library limits. Badges draw an image a few dozen pixels tall, so a
// stored image never needs more than 600x300; the upload cap leaves room for
// an uncompressed source that re-encodes far smaller.
const (
	MaxImageUploadBytes = 4 << 20
	MaxImages           = 256
	MaxImageNameLength  = 64

	maxImageWidth  = 600
	maxImageHeight = 300

	imageKeyPrefix = "overlay-images/"
	mediaTypePNG   = "image/png"
)

// ImageKeyPrefix is where uploaded overlay images live in the assets store:
// ImageKeyPrefix + ref. A backup carries what is under it.
const ImageKeyPrefix = imageKeyPrefix

var (
	ErrImageNotFound           = errors.New("overlays: image not found")
	ErrUnsupportedImage        = errors.New("overlays: unsupported image")
	ErrImageTooLarge           = errors.New("overlays: image exceeds the upload limit")
	ErrInvalidImageName        = errors.New("overlays: invalid image name")
	ErrImageLibraryFull        = errors.New("overlays: image library is full")
	ErrImageStorageUnavailable = errors.New("overlays: image storage is not configured")
)

var (
	uploadTypes = map[string]bool{
		mediaTypePNG:               true,
		"image/jpeg":               true,
		"image/webp":               true,
		"application/octet-stream": true,
		"":                         true,
	}
	sniffedImageTypes = map[string]bool{
		mediaTypePNG: true,
		"image/jpeg": true,
		"image/webp": true,
	}
	imageRefPattern = regexp.MustCompile(`^[0-9a-f]{64}\.webp$`)
)

// IsImageRef reports whether ref has the shape of an uploaded image's ref.
func IsImageRef(ref string) bool { return imageRefPattern.MatchString(ref) }

// checkUploadType validates declared MIME type, size bounds, and sniffed magic bytes.
func checkUploadType(declaredType string, data []byte) error {
	if !uploadTypes[declaredType] || len(data) == 0 {
		return ErrUnsupportedImage
	}
	if len(data) > MaxImageUploadBytes {
		return ErrImageTooLarge
	}
	if !sniffedImageTypes[http.DetectContentType(data)] {
		return ErrUnsupportedImage
	}
	return nil
}

// Image is one uploaded badge image.
type Image struct {
	Ref       string
	Name      string
	Width     int
	Height    int
	Bytes     int
	CreatedAt time.Time
}

// ImageDB is the slice of *pgxpool.Pool the image library uses.
type ImageDB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ImageStore keeps image bytes in the assets blob store.
type ImageStore interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error)
	Delete(ctx context.Context, keys []string) (int, error)
}

// ImageLibrary stores the images administrators upload for overlay badges.
// Images are content-addressed: the ref is the hash of the stored bytes, so a
// URL that names a ref always serves the same image and clients cache it for
// good. A row in overlay_images is what makes a ref current.
type ImageLibrary struct {
	db    ImageDB
	store ImageStore
}

// NewImageLibrary returns the library. A nil store leaves uploads and serving
// unavailable while listing still works.
func NewImageLibrary(db ImageDB, store ImageStore) *ImageLibrary {
	return &ImageLibrary{db: db, store: store}
}

// HasStorage reports whether images can be uploaded and served.
func (l *ImageLibrary) HasStorage() bool { return l != nil && l.store != nil }

func imageKey(ref string) string { return imageKeyPrefix + ref }

// withLibraryLock serializes overlay_images mutations and blob writes across
// replicas under one transaction-scoped advisory lock.
func (l *ImageLibrary) withLibraryLock(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := l.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('overlay-images', 0))`); err != nil {
		return fmt.Errorf("locking overlay image library: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Upload re-encodes an uploaded image to WebP, stores it, and records it
// under name. Uploading bytes that re-encode to an image already in the
// library keeps that one row and renames it.
func (l *ImageLibrary) Upload(ctx context.Context, name, declaredType string, data []byte) (Image, error) {
	if !l.HasStorage() {
		return Image{}, ErrImageStorageUnavailable
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxImageNameLength {
		return Image{}, ErrInvalidImageName
	}
	if err := checkUploadType(declaredType, data); err != nil {
		return Image{}, err
	}
	out, width, height, err := imageutil.EncodeWebPWithin(data, maxImageWidth, maxImageHeight)
	if err != nil {
		if imageutil.SourceUnusable(err, data) {
			return Image{}, ErrUnsupportedImage
		}
		return Image{}, fmt.Errorf("encoding overlay image: %w", err)
	}
	sum := sha256.Sum256(out)
	ref := hex.EncodeToString(sum[:]) + ".webp"

	const blobCleanupTimeout = 15 * time.Second
	var img Image
	var putNewBlob bool
	err = l.withLibraryLock(ctx, func(tx pgx.Tx) error {
		var exists bool
		var count int
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM overlay_images WHERE ref = $1), (SELECT count(*) FROM overlay_images)`, ref).Scan(&exists, &count); err != nil {
			return fmt.Errorf("checking overlay image library: %w", err)
		}
		if !exists && count >= MaxImages {
			return ErrImageLibraryFull
		}
		// Set before Put: a store can write the object and still return an
		// error, and the cleanup rechecks under the lock that no row uses it.
		putNewBlob = !exists
		if err := l.store.Put(ctx, imageKey(ref), out); err != nil {
			return fmt.Errorf("storing overlay image: %w", err)
		}
		img = Image{Ref: ref, Name: name, Width: width, Height: height, Bytes: len(out)}
		if err := tx.QueryRow(ctx, `
			INSERT INTO overlay_images (ref, name, width, height, bytes)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (ref) DO UPDATE SET name = EXCLUDED.name
			RETURNING created_at`, ref, name, width, height, len(out)).Scan(&img.CreatedAt); err != nil {
			return fmt.Errorf("recording overlay image: %w", err)
		}
		return nil
	})
	if err != nil {
		if putNewBlob {
			l.deleteBlobIfAbsent(ctx, ref, blobCleanupTimeout)
		}
		return Image{}, err
	}
	return img, nil
}

// List returns every image in upload order.
func (l *ImageLibrary) List(ctx context.Context) ([]Image, error) {
	rows, err := l.db.Query(ctx, `SELECT ref, name, width, height, bytes, created_at FROM overlay_images ORDER BY created_at, ref`)
	if err != nil {
		return nil, fmt.Errorf("listing overlay images: %w", err)
	}
	defer rows.Close()
	images := []Image{}
	for rows.Next() {
		var img Image
		if err := rows.Scan(&img.Ref, &img.Name, &img.Width, &img.Height, &img.Bytes, &img.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning overlay image: %w", err)
		}
		images = append(images, img)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing overlay images: %w", err)
	}
	return images, nil
}

// Delete commits the row removal first, then removes the stored blob under the
// same advisory lock only if no concurrent upload has re-recorded the ref.
func (l *ImageLibrary) Delete(ctx context.Context, ref string) error {
	if !IsImageRef(ref) {
		return ErrImageNotFound
	}
	if err := l.withLibraryLock(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM overlay_images WHERE ref = $1`, ref)
		if err != nil {
			return fmt.Errorf("deleting overlay image: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrImageNotFound
		}
		return nil
	}); err != nil {
		return err
	}
	if l.store == nil {
		return nil
	}
	// Row deletion is durable; remove bytes only if the ref is still absent.
	l.deleteBlobIfAbsent(ctx, ref, 15*time.Second)
	return nil
}

// deleteBlobIfAbsent reacquires the library lock under a bounded, detached
// context and deletes the blob only if no overlay_images row references ref.
func (l *ImageLibrary) deleteBlobIfAbsent(ctx context.Context, ref string, timeout time.Duration) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := l.withLibraryLock(cleanCtx, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(cleanCtx, `SELECT EXISTS (SELECT 1 FROM overlay_images WHERE ref = $1)`, ref).Scan(&exists); err != nil || exists {
			return err
		}
		_, err := l.store.Delete(cleanCtx, []string{imageKey(ref)})
		return err
	}); err != nil {
		slog.WarnContext(cleanCtx, "deleting overlay image bytes failed", "component", "overlays", "ref", ref, "error", err)
	}
}

// Get returns the stored bytes of a current image.
func (l *ImageLibrary) Get(ctx context.Context, ref string) ([]byte, error) {
	if !IsImageRef(ref) {
		return nil, ErrImageNotFound
	}
	if !l.HasStorage() {
		return nil, ErrImageStorageUnavailable
	}
	var exists bool
	if err := l.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM overlay_images WHERE ref = $1)`, ref).Scan(&exists); err != nil {
		return nil, fmt.Errorf("reading overlay image: %w", err)
	}
	if !exists {
		return nil, ErrImageNotFound
	}
	reader, _, err := l.store.Get(ctx, imageKey(ref))
	if err != nil {
		if errors.Is(err, blobstore.ErrNotFound) {
			return nil, ErrImageNotFound
		}
		return nil, fmt.Errorf("reading overlay image bytes: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(reader, MaxImageUploadBytes+1))
	_ = reader.Close()
	if err != nil {
		return nil, fmt.Errorf("reading overlay image bytes: %w", err)
	}
	return data, nil
}
