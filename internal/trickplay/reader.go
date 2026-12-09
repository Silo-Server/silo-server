package trickplay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

type manifestRepository interface {
	Manifests(ctx context.Context, fileIDs []int, storeIdentity string) (map[int]Manifest, error)
	ProtectRevision(ctx context.Context, fileID int, revision int64, until time.Time, storeIdentity string) (bool, error)
}

// Reader answers what players read: which files have servable sheets, a
// file's manifest with a signed URL per sheet, and the sheets themselves.
type Reader struct {
	repo  manifestRepository
	store SheetStore
	urls  artworkurl.Resolver
	// direct resolves URLs on an external read endpoint, used for revisions
	// confirmed fetchable under deliveryScope.
	direct        artworkurl.Resolver
	deliveryScope string
}

// SheetStore is the assets store sheets are read from.
type SheetStore interface {
	Identity() string
	Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error)
}

type sheetStatStore interface {
	Stat(ctx context.Context, key string) (blobstore.ObjectInfo, error)
}

// SheetOpenOptions controls conditional and metadata-only trickplay sheet
// reads.
type SheetOpenOptions struct {
	// IfNoneMatch is the caller's HTTP If-None-Match header. When it matches
	// the revision-derived ETag read from Postgres, OpenSheetConditional
	// reports NotModified without issuing any storage call.
	IfNoneMatch string
	// MetadataOnly returns ETag and Size without opening the object body (for
	// HTTP HEAD), using Stat when the store supports it.
	MetadataOnly bool
}

// OpenedSheet is the outcome of OpenSheetConditional.
type OpenedSheet struct {
	Body        io.ReadCloser
	ETag        string
	Size        int64
	HasSize     bool
	NotModified bool
}

// NewReader returns a reader of the manifests published into store, signing
// sheet URLs with urls. It returns nil without a database, store, or signer.
func NewReader(pool *pgxpool.Pool, store SheetStore, urls artworkurl.Resolver) *Reader {
	if pool == nil || store == nil || urls == nil {
		return nil
	}
	return &Reader{repo: NewRepository(pool), store: store, urls: urls}
}

// SetExternalDelivery signs sheets of a revision confirmed fetchable through
// the external read endpoint named by scope with direct, so clients read
// them from the endpoint instead of through the server. Other revisions keep
// the reader's own URLs. See Service.SetExternalDelivery.
func (r *Reader) SetExternalDelivery(scope string, direct artworkurl.Resolver) {
	if scope == "" || direct == nil {
		return
	}
	r.direct, r.deliveryScope = direct, scope
}

// TrickplayGrids returns the layout of the servable sheets of fileIDs; a
// file without any is absent.
func (r *Reader) TrickplayGrids(ctx context.Context, fileIDs []int) (map[int]catalog.TrickplayGrid, error) {
	manifests, err := r.repo.Manifests(ctx, fileIDs, r.store.Identity())
	if err != nil {
		return nil, err
	}
	grids := make(map[int]catalog.TrickplayGrid, len(manifests))
	for id, m := range manifests {
		grids[id] = catalog.TrickplayGrid{Width: m.Width, Height: m.Height, TileColumns: m.TileColumns, TileRows: m.TileRows,
			ThumbnailCount: m.ThumbnailCount, IntervalMS: m.IntervalMS, Bandwidth: m.Bandwidth}
	}
	return grids, nil
}

// SignedManifest is a manifest whose sheets a client can fetch until
// ExpiresAt.
type SignedManifest struct {
	Manifest
	// SheetURLs holds one URL per sheet, in sheet order.
	SheetURLs []string
	ExpiresAt time.Time
}

// SignedManifest returns fileID's servable manifest with signed sheet URLs,
// or false when the file has none. Either every sheet is signed or none is
// returned: a client cuts thumbnails by index and cannot skip a sheet.
func (r *Reader) SignedManifest(ctx context.Context, fileID int) (SignedManifest, bool, error) {
	manifests, err := r.repo.Manifests(ctx, []int{fileID}, r.store.Identity())
	if err != nil {
		return SignedManifest{}, false, err
	}
	manifest, ok := manifests[fileID]
	if !ok {
		return SignedManifest{}, false, nil
	}
	keys := make([]string, manifest.SheetCount)
	for i := range keys {
		keys[i] = manifest.SheetKey(i)
	}
	urls := r.urls
	if r.direct != nil && manifest.DeliveryScope == r.deliveryScope {
		urls = r.direct
	}
	resolved := urls.ResolveURLs(ctx, keys)
	signed := SignedManifest{Manifest: manifest, SheetURLs: make([]string, len(keys))}
	var latestExpiry time.Time
	for i, key := range keys {
		url, ok := resolved[key]
		if !ok || url.URL == "" {
			slog.WarnContext(ctx, "trickplay sheet could not be signed", "component", "trickplay", "file_id", fileID, "sheet", i)
			return SignedManifest{}, false, nil
		}
		signed.SheetURLs[i] = url.URL
		if url.ExpiresAt != nil && (signed.ExpiresAt.IsZero() || url.ExpiresAt.Before(signed.ExpiresAt)) {
			signed.ExpiresAt = *url.ExpiresAt
		}
		if url.ExpiresAt != nil && url.ExpiresAt.After(latestExpiry) {
			latestExpiry = *url.ExpiresAt
		}
	}
	protected, err := r.repo.ProtectRevision(ctx, fileID, manifest.Revision, latestExpiry, r.store.Identity())
	if err != nil || !protected {
		return SignedManifest{}, false, err
	}
	return signed, true, nil
}

// OpenSheet opens sheet index of fileID's servable sheets of width, for a
// caller that proxies them (Jellyfin clients fetch sheets by position, not by
// a signed URL). It returns the sheet with an ETag naming its revision, or
// false when the file has no such sheet.
func (r *Reader) OpenSheet(ctx context.Context, fileID, width, index int) (io.ReadCloser, string, bool, error) {
	sheet, ok, err := r.OpenSheetConditional(ctx, fileID, width, index, SheetOpenOptions{})
	if err != nil || !ok {
		return nil, "", ok, err
	}
	return sheet.Body, sheet.ETag, true, nil
}

// OpenSheetConditional resolves the published manifest from Postgres, validates
// opts.IfNoneMatch against the revision-derived ETag before touching the blob
// store, and opens the sheet body (or metadata via Stat when opts.MetadataOnly
// is set) only when needed.
func (r *Reader) OpenSheetConditional(ctx context.Context, fileID, width, index int, opts SheetOpenOptions) (OpenedSheet, bool, error) {
	manifests, err := r.repo.Manifests(ctx, []int{fileID}, r.store.Identity())
	if err != nil {
		return OpenedSheet{}, false, err
	}
	manifest, ok := manifests[fileID]
	if !ok || manifest.Width != width || index < 0 || index >= manifest.SheetCount {
		return OpenedSheet{}, false, nil
	}
	etag := strconv.Quote(strconv.FormatInt(manifest.Revision, 10) + "-" + strconv.Itoa(index))
	if opts.IfNoneMatch != "" && ETagMatches(opts.IfNoneMatch, etag) {
		return OpenedSheet{ETag: etag, NotModified: true}, true, nil
	}
	key := manifest.SheetKey(index)
	if opts.MetadataOnly {
		if sheet, found, handled, statErr := r.statSheet(ctx, key, etag); handled {
			return sheet, found, statErr
		}
	}
	body, info, err := r.store.Get(ctx, key)
	if err != nil {
		if errors.Is(err, blobstore.ErrNotFound) {
			return OpenedSheet{}, false, nil
		}
		return OpenedSheet{}, false, fmt.Errorf("read trickplay sheet: %w", err)
	}
	if opts.MetadataOnly {
		_ = body.Close()
		return OpenedSheet{ETag: etag, Size: info.Size, HasSize: info.Size > 0}, true, nil
	}
	return OpenedSheet{Body: body, ETag: etag, Size: info.Size, HasSize: info.Size > 0}, true, nil
}

func (r *Reader) statSheet(ctx context.Context, key, etag string) (OpenedSheet, bool, bool, error) {
	statter, canStat := r.store.(sheetStatStore)
	if !canStat {
		return OpenedSheet{}, false, false, nil
	}
	info, err := statter.Stat(ctx, key)
	if err != nil {
		if errors.Is(err, blobstore.ErrNotFound) {
			return OpenedSheet{}, false, true, nil
		}
		return OpenedSheet{}, false, true, fmt.Errorf("stat trickplay sheet: %w", err)
	}
	return OpenedSheet{ETag: etag, Size: info.Size, HasSize: info.Size > 0}, true, true, nil
}

// ETagMatches reports whether an HTTP If-None-Match header matches etag using
// RFC 9110 weak comparison (supporting exact strong tags, weak W/"..." tags,
// comma-separated tag lists, and "*").
func ETagMatches(ifNoneMatch, etag string) bool {
	s := strings.TrimSpace(ifNoneMatch)
	if s == "" || etag == "" {
		return false
	}
	if s == "*" {
		return true
	}
	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			break
		}
		if strings.HasPrefix(s, "*") {
			rest := strings.TrimLeft(s[1:], " \t")
			if rest == "" || rest[0] == ',' {
				return true
			}
			return false
		}
		start := 0
		if strings.HasPrefix(s, "W/") {
			start = 2
		}
		if start >= len(s) || s[start] != '"' {
			return false
		}
		end := strings.IndexByte(s[start+1:], '"')
		if end < 0 {
			return false
		}
		closeIdx := start + 1 + end
		rest := strings.TrimLeft(s[closeIdx+1:], " \t")
		if rest != "" && rest[0] != ',' {
			return false
		}
		if s[start:closeIdx+1] == target {
			return true
		}
		s = rest
	}
	return false
}
