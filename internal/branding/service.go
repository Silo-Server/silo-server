package branding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"path"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// maxCachedAssetBytes is the largest asset the in-memory cache keeps. The
// cache holds one asset for each of the six kinds (two wordmarks, two marks,
// favicon, login background); processed assets are usually tens of KiB.
const maxCachedAssetBytes = 4 << 20

// cachedAssetTTL bounds how long cached bytes answer without a storage read.
// A ref is a content hash, so they never go stale, but an object deleted out
// of band starts answering 404 on every replica within this window.
const cachedAssetTTL = 5 * time.Minute

// SettingsStore is the subset of the server settings repository the branding
// service needs.
type SettingsStore interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key, value string) error
}

// AssetStore stores branding asset bytes in the selected artwork backend.
type AssetStore interface {
	Put(context.Context, string, []byte) error
	Get(context.Context, string) (io.ReadCloser, blobstore.ObjectInfo, error)
	Stat(context.Context, string) (blobstore.ObjectInfo, error)
}

// cachedAsset is one kind's stored bytes at ref, read from storage before
// expires. Every reader shares data, so nothing may modify it.
type cachedAsset struct {
	ref     string
	data    []byte
	expires time.Time
}

// Service is the single source of truth for branding. It assembles a Snapshot
// from settings, processes/stores uploaded assets, and streams them back.
type Service struct {
	settings SettingsStore
	store    AssetStore

	assetCacheMu sync.RWMutex
	assetCache   map[AssetKind]cachedAsset
	now          func() time.Time
}

func NewService(settings SettingsStore, store AssetStore) *Service {
	return &Service{
		settings:   settings,
		store:      store,
		assetCache: make(map[AssetKind]cachedAsset, len(assetSpecs)),
		now:        time.Now,
	}
}

// HasStorage reports whether asset uploads can be served.
func (s *Service) HasStorage() bool { return s != nil && s.store != nil }

// settingsBatchReader is implemented by settings stores that read many keys
// in one query.
type settingsBatchReader interface {
	GetMany(ctx context.Context, keys ...string) (map[string]string, error)
}

// Load reads the current branding configuration. Per-key read errors are
// tolerated and fall back to defaults so the SPA always renders. It runs for
// every page render and outgoing email, so it reads all keys in one query
// when the store supports it.
func (s *Service) Load(ctx context.Context) Snapshot {
	values := s.readSettings(ctx)
	get := func(key string) string { return values[key] }
	snap := Snapshot{
		ServerName:    firstNonEmpty(get(KeyServerName), DefaultServerName),
		LoginSubtitle: firstNonEmpty(get(KeyLoginSubtitle), DefaultLoginSubtitle),
		AccentColor:   get(KeyAccentColor),
		DefaultTheme:  get(KeyDefaultTheme),
		assets:        make(map[AssetKind]string, len(assetSpecs)),
	}
	for kind, spec := range assetSpecs {
		if ref := get(spec.settingKey); ref != "" {
			snap.assets[kind] = ref
		}
	}
	return snap
}

// ServerName resolves the server name as Load does, but reports a failed read
// instead of falling back to the default, for callers that must not mistake
// a database blip for a rename.
func (s *Service) ServerName(ctx context.Context) (string, error) {
	name, err := s.settings.Get(ctx, KeyServerName)
	if err != nil {
		return "", err
	}
	return firstNonEmpty(name, DefaultServerName), nil
}

// readSettings returns every branding setting that has a value.
func (s *Service) readSettings(ctx context.Context) map[string]string {
	keys := []string{KeyServerName, KeyLoginSubtitle, KeyAccentColor, KeyDefaultTheme}
	for _, spec := range assetSpecs {
		keys = append(keys, spec.settingKey)
	}
	if batch, ok := s.settings.(settingsBatchReader); ok {
		if values, err := batch.GetMany(ctx, keys...); err == nil {
			return values
		}
	}
	values := make(map[string]string, len(keys))
	for _, key := range keys {
		if v, err := s.settings.Get(ctx, key); err == nil && v != "" {
			values[key] = v
		}
	}
	return values
}

// UploadAsset validates, processes, and stores an uploaded branding image,
// recording its content ref in settings. It returns the new ref ("<hash><ext>").
func (s *Service) UploadAsset(ctx context.Context, kind AssetKind, data []byte, declaredType string) (string, error) {
	spec, ok := assetSpecs[kind]
	if !ok {
		return "", ErrInvalidKind
	}
	if s == nil || s.store == nil {
		return "", ErrStorageUnavailable
	}
	out, _, ext, err := spec.process(data, declaredType)
	if err != nil {
		return "", err
	}

	// Content-address by the hash of the *stored* bytes: the ref then truly
	// identifies what is served, so the ?v=<ref> cache-buster changes exactly
	// when the served content changes (and identical outputs dedupe).
	sum := sha256.Sum256(out)
	ref := hex.EncodeToString(sum[:])[:16] + ext
	key := spec.s3Prefix + "/" + ref

	if err := s.store.Put(ctx, key, out); err != nil {
		return "", err
	}
	if err := s.settings.Set(ctx, spec.settingKey, ref); err != nil {
		return "", err
	}
	s.putCachedAsset(kind, ref, out)
	return ref, nil
}

// DeleteAsset clears the custom asset of the given kind. The stored object is left
// in place (orphaned objects are cheap and avoid concurrent-reader races); the
// empty settings value is what deactivates it.
func (s *Service) DeleteAsset(ctx context.Context, kind AssetKind) error {
	spec, ok := assetSpecs[kind]
	if !ok {
		return ErrInvalidKind
	}
	if err := s.settings.Set(ctx, spec.settingKey, ""); err != nil {
		return err
	}
	s.evictCachedAsset(kind)
	return nil
}

// AssetRef returns the configured content ref and media type for kind from
// settings without reading object storage. Callers can validate ?v= and HTTP
// preconditions (If-Match / If-None-Match) before touching S3.
func (s *Service) AssetRef(ctx context.Context, kind AssetKind) (ref, contentType string, err error) {
	spec, ok := assetSpecs[kind]
	if !ok {
		return "", "", ErrInvalidKind
	}
	if s == nil || s.settings == nil {
		return "", "", ErrStorageUnavailable
	}
	ref, _ = s.settings.Get(ctx, spec.settingKey)
	if ref == "" {
		s.evictCachedAsset(kind)
		return "", "", ErrAssetNotConfigured
	}
	if s.store == nil {
		return "", "", ErrStorageUnavailable
	}
	return ref, contentTypeForExt(path.Ext(ref)), nil
}

// AssetSize returns the stored length of kind's asset at ref, a ref AssetRef
// returned, without reading its body. Returns ErrAssetNotConfigured when the
// object is missing.
func (s *Service) AssetSize(ctx context.Context, kind AssetKind, ref string) (int64, error) {
	key, err := s.assetKey(kind, ref)
	if err != nil {
		return 0, err
	}
	if entry, ok := s.getCachedAsset(kind, ref); ok {
		return int64(len(entry.data)), nil
	}
	info, err := s.store.Stat(ctx, key)
	if err != nil {
		return 0, s.readError(kind, err)
	}
	return info.Size, nil
}

// AssetData returns the bytes of kind's asset at ref, a ref AssetRef returned.
// Refs are content hashes, so the bytes cached for a ref never go stale; an
// upload on another replica changes the ref in settings instead. Cached bytes
// expire after cachedAssetTTL, so a deleted object is noticed. The returned
// slice is shared with the cache and must not be modified. Returns
// ErrAssetNotConfigured when the object is missing.
func (s *Service) AssetData(ctx context.Context, kind AssetKind, ref string) ([]byte, error) {
	key, err := s.assetKey(kind, ref)
	if err != nil {
		return nil, err
	}
	if entry, ok := s.getCachedAsset(kind, ref); ok {
		return entry.data, nil
	}
	reader, _, err := s.store.Get(ctx, key)
	var data []byte
	if err == nil {
		data, err = io.ReadAll(reader)
		_ = reader.Close()
	}
	if err != nil {
		return nil, s.readError(kind, err)
	}
	s.putCachedAsset(kind, ref, data)
	return data, nil
}

// GetAsset returns the current custom asset of kind: AssetRef, then AssetData.
// The returned slice must not be modified.
func (s *Service) GetAsset(ctx context.Context, kind AssetKind) (data []byte, contentType, ref string, err error) {
	ref, contentType, err = s.AssetRef(ctx, kind)
	if err != nil {
		return nil, "", "", err
	}
	if data, err = s.AssetData(ctx, kind, ref); err != nil {
		return nil, "", "", err
	}
	return data, contentType, ref, nil
}

func (s *Service) assetKey(kind AssetKind, ref string) (string, error) {
	spec, ok := assetSpecs[kind]
	if !ok {
		return "", ErrInvalidKind
	}
	if s == nil || s.store == nil {
		return "", ErrStorageUnavailable
	}
	return spec.s3Prefix + "/" + ref, nil
}

// readError reports a missing object as ErrAssetNotConfigured and drops the
// kind's cached bytes.
func (s *Service) readError(kind AssetKind, err error) error {
	if errors.Is(err, blobstore.ErrNotFound) {
		s.evictCachedAsset(kind)
		return ErrAssetNotConfigured
	}
	return err
}

func (s *Service) getCachedAsset(kind AssetKind, ref string) (cachedAsset, bool) {
	s.assetCacheMu.RLock()
	entry, ok := s.assetCache[kind]
	s.assetCacheMu.RUnlock()
	if !ok || entry.ref != ref || !s.now().Before(entry.expires) {
		return cachedAsset{}, false
	}
	return entry, true
}

// putCachedAsset keeps data, which the caller must not modify afterwards.
func (s *Service) putCachedAsset(kind AssetKind, ref string, data []byte) {
	if len(data) > maxCachedAssetBytes {
		return
	}
	s.assetCacheMu.Lock()
	if s.assetCache == nil {
		s.assetCache = make(map[AssetKind]cachedAsset, len(assetSpecs))
	}
	s.assetCache[kind] = cachedAsset{ref: ref, data: data, expires: s.now().Add(cachedAssetTTL)}
	s.assetCacheMu.Unlock()
}

func (s *Service) evictCachedAsset(kind AssetKind) {
	s.assetCacheMu.Lock()
	delete(s.assetCache, kind)
	s.assetCacheMu.Unlock()
}

// ReconcileMissingAssets clears the ref of every configured branding asset
// whose stored object no longer exists (e.g. after the public S3 provider
// changed without migrating data), so the UI falls back to the built-in
// defaults instead of serving broken images. Returns how many configured
// assets were checked and how many of those were cleared.
func (s *Service) ReconcileMissingAssets(ctx context.Context) (checked, cleared int, err error) {
	if s == nil {
		return 0, 0, nil
	}
	if s.store == nil {
		return 0, 0, nil
	}
	for kind, spec := range assetSpecs {
		ref, _ := s.settings.Get(ctx, spec.settingKey)
		if ref == "" {
			continue
		}
		checked++
		key := spec.s3Prefix + "/" + ref
		_, getErr := s.store.Stat(ctx, key)
		switch {
		case getErr == nil:
		case errors.Is(getErr, blobstore.ErrNotFound):
			if setErr := s.settings.Set(ctx, spec.settingKey, ""); setErr != nil {
				return checked, cleared, setErr
			}
			s.evictCachedAsset(kind)
			cleared++
			slog.Warn("branding: cleared asset whose stored object is missing", "kind", kind, "key", key)
		default:
			return checked, cleared, getErr
		}
	}
	return checked, cleared, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
