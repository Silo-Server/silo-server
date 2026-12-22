package metadata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/logredact"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	resolvedURLCacheSafetyMargin = 5 * time.Minute
	maxResolvedURLCacheTTL       = 24 * time.Hour
	// defaultResolvedURLCacheTTL is how long a resolved URL is reused when
	// nothing shortens it: stored artwork URLs, and plugin URLs, which carry
	// no expiry. The plugin protocol has no expiry field, and the first-party
	// resolvers (TMDB, TVDB) build fixed public URLs from the path, so a short
	// reuse only delays a plugin reconfiguration by this long on each node.
	defaultResolvedURLCacheTTL = 5 * time.Minute
	// maxResolvedURLCacheEntries bounds the per-node cache to tens of MB
	// (a few hundred bytes an entry).
	maxResolvedURLCacheEntries = 100_000
	// storedArtworkTimeout bounds the stored artwork lookup in a shared batch,
	// which no longer ends with the caller that started it.
	storedArtworkTimeout = 30 * time.Second
)

// PluginImageResolverSource provides image URL resolution for a single plugin.
// A shared batch calls it on a context with no deadline, so it must bound its
// own calls; the plugin clients give each call pluginhost.DefaultMetadataTimeout.
type PluginImageResolverSource interface {
	ResolveImageURL(ctx context.Context, path string, variant string) (string, error)
	ResolveImageURLs(ctx context.Context, paths []string, variant string) (map[string]string, error)
}

type expiringPluginImageResolverSource interface {
	ResolveImageURLWithExpiry(ctx context.Context, path string, variant string) (catalog.ResolvedImageURL, error)
	ResolveImageURLsWithExpiry(ctx context.Context, paths []string, variant string) (map[string]catalog.ResolvedImageURL, error)
}

type PluginImageResolverSourceKind string

const (
	PluginImageResolverSourceExplicit PluginImageResolverSourceKind = "explicit"
	PluginImageResolverSourceLegacy   PluginImageResolverSourceKind = "legacy"
)

type PluginImageResolverSourceRegistration struct {
	Scheme         string
	Source         PluginImageResolverSource
	Kind           PluginImageResolverSourceKind
	Priority       int
	InstallationID int
	CapabilityID   string
}

type pluginImageResolverSourceEntry struct {
	source         PluginImageResolverSource
	kind           PluginImageResolverSourceKind
	priority       int
	installationID int
	capabilityID   string
}

// PluginImageResolver resolves plugin-prefixed image paths (e.g., "metadb://images/abc/original.jpg")
// by parsing the prefix, routing to the correct plugin, and returning resolved URLs.
// It implements catalog.ImageResolver and the catalog expiry-aware resolver extension.
type PluginImageResolver struct {
	mu                  sync.RWMutex
	generation          uint64
	sources             map[string][]pluginImageResolverSourceEntry
	artworkResolver     artworkurl.Resolver
	urlCache            *cache.TTLCache[catalog.ResolvedImageURL]
	artworkAvailability ArtworkAvailabilityReader
	group               singleflight.Group
}

// NewPluginImageResolver creates a new resolver with no registered sources.
func NewPluginImageResolver() *PluginImageResolver {
	return &PluginImageResolver{
		sources:  make(map[string][]pluginImageResolverSourceEntry),
		urlCache: cache.NewBoundedTTLCache[catalog.ResolvedImageURL](maxResolvedURLCacheEntries),
	}
}

// RegisterSource registers a plugin provider as a source for resolving images
// with the given plugin ID prefix.
func (r *PluginImageResolver) RegisterSource(pluginID string, source PluginImageResolverSource) {
	if source == nil || !ValidImageResolverScheme(pluginID) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sources[pluginID] = append(r.sources[pluginID], pluginImageResolverSourceEntry{
		source: source,
		kind:   PluginImageResolverSourceLegacy,
	})
	sortImageResolverSources(r.sources[pluginID])
	r.generation++
	r.urlCache.InvalidatePrefix("")
}

func (r *PluginImageResolver) ReplaceSources(registrations []PluginImageResolverSourceRegistration) {
	sources := make(map[string][]pluginImageResolverSourceEntry)
	for _, registration := range registrations {
		scheme := strings.TrimSpace(registration.Scheme)
		if registration.Source == nil || !ValidImageResolverScheme(scheme) {
			continue
		}
		kind := registration.Kind
		if kind == "" {
			kind = PluginImageResolverSourceLegacy
		}
		sources[scheme] = append(sources[scheme], pluginImageResolverSourceEntry{
			source:         registration.Source,
			kind:           kind,
			priority:       registration.Priority,
			installationID: registration.InstallationID,
			capabilityID:   registration.CapabilityID,
		})
	}
	for scheme := range sources {
		sortImageResolverSources(sources[scheme])
	}

	r.mu.Lock()
	r.sources = sources
	r.generation++
	r.mu.Unlock()
	r.urlCache.InvalidatePrefix("")
}

func ValidImageResolverScheme(scheme string) bool {
	return scheme != "" &&
		scheme == strings.TrimSpace(scheme) &&
		scheme == strings.ToLower(scheme) &&
		!strings.Contains(scheme, "://")
}

// SetArtworkResolver supplies delivery URLs for stored artwork keys: signed
// server routes for local storage, presigned or public URLs for S3.
func (r *PluginImageResolver) SetArtworkResolver(resolver artworkurl.Resolver) {
	r.mu.Lock()
	r.artworkResolver = resolver
	r.generation++
	r.mu.Unlock()
	r.urlCache.InvalidatePrefix("")
}

// SetArtworkAvailabilityReader supplies durable publication/delivery metadata.
// Every backend's catalog reads use it to pick a rung the revision actually
// published, which matters after a ladder change; external delivery, where a
// read endpoint can lag behind a storage write, also gets verified keys.
// Without a reader the resolver trusts the key it is given. Catalog reads
// never use the storage client to discover availability.
func (r *PluginImageResolver) SetArtworkAvailabilityReader(reader ArtworkAvailabilityReader) {
	r.mu.Lock()
	r.artworkAvailability = reader
	r.generation++
	r.mu.Unlock()
	r.urlCache.InvalidatePrefix("")
}

// Close stops the resolver cache sweeper.
func (r *PluginImageResolver) Close() {
	if r.urlCache != nil {
		r.urlCache.Close()
	}
}

// ResolveImageURL resolves a single plugin-prefixed image path.
func (r *PluginImageResolver) ResolveImageURL(ctx context.Context, path string, variant string) string {
	return r.ResolveImageURLWithExpiry(ctx, path, variant).URL
}

// ResolveImageURLWithExpiry resolves a single image path and returns validity metadata when known.
func (r *PluginImageResolver) ResolveImageURLWithExpiry(ctx context.Context, path string, variant string) catalog.ResolvedImageURL {
	if path == "" {
		return catalog.ResolvedImageURL{}
	}
	resolved := r.ResolveImageURLsWithExpiry(ctx, []string{path}, variant)
	return resolved[path]
}

// ResolveImageURLs resolves multiple plugin-prefixed image paths.
func (r *PluginImageResolver) ResolveImageURLs(ctx context.Context, paths []string, variant string) map[string]string {
	resolvedWithExpiry := r.ResolveImageURLsWithExpiry(ctx, paths, variant)
	resolved := make(map[string]string, len(resolvedWithExpiry))
	for path, value := range resolvedWithExpiry {
		resolved[path] = value.URL
	}
	return resolved
}

// ResolveImageURLsWithExpiry resolves multiple image paths and coalesces
// concurrent identical batch misses. It caches each resolved URL until shortly
// before its expiry, or for defaultResolvedURLCacheTTL when it has none.
// Failed and empty resolutions are not cached, nor are URLs found after a
// source failed.
func (r *PluginImageResolver) ResolveImageURLsWithExpiry(ctx context.Context, paths []string, variant string) map[string]catalog.ResolvedImageURL {
	if len(paths) == 0 {
		return map[string]catalog.ResolvedImageURL{}
	}

	result := make(map[string]catalog.ResolvedImageURL, len(paths))
	grouped := make(map[string]map[string]resolveEntry)
	for _, path := range paths {
		if path == "" {
			continue
		}
		if value, ok := r.urlCache.Get(resolvedImageCacheKey(variant, path)); ok {
			result[path] = value
			continue
		}
		pluginID, barePath := parsePluginPrefix(path)
		if pluginID == "" {
			barePath = path
		}
		if grouped[pluginID] == nil {
			grouped[pluginID] = make(map[string]resolveEntry)
		}
		grouped[pluginID][path] = resolveEntry{
			barePath:     barePath,
			originalPath: path,
		}
	}
	if len(grouped) == 0 {
		return result
	}

	r.mu.RLock()
	generation := r.generation
	artworkResolver := r.artworkResolver
	sourcesSnapshot := make(map[string][]pluginImageResolverSourceEntry, len(grouped))
	for pluginID := range grouped {
		if pluginID == "" {
			continue
		}
		if sources, ok := r.sources[pluginID]; ok {
			sourcesSnapshot[pluginID] = append([]pluginImageResolverSourceEntry(nil), sources...)
		}
	}
	r.mu.RUnlock()

	for pluginID, groupedEntries := range grouped {
		if ctx.Err() != nil {
			return result
		}
		entries := sortedResolveEntries(groupedEntries)
		flightKey := fmt.Sprintf("%d|%s", generation, resolvedImageBatchFlightKey(pluginID, variant, entries))
		// Callers asking for this batch in the same generation share a flight
		// detached from the caller that started it: that caller leaving must
		// not empty the batch for the rest. Each caller still stops waiting
		// when its own context ends. Results are cached inside the flight only
		// if its generation is still current, even when every caller has gone.
		flight := r.group.DoChan(flightKey, func() (value any, err error) {
			defer func() {
				// The flight runs on its own goroutine, out of reach of the
				// request's panic recovery.
				if rec := recover(); rec != nil {
					slog.ErrorContext(ctx, "image batch resolution panicked", "component", "metadata", "plugin_id", pluginID,
						"panic", logredact.SanitizeText(fmt.Sprint(rec)), "stack", string(debug.Stack()))
					value, err = map[string]catalog.ResolvedImageURL{}, nil
				}
			}()
			resolved, uncached := r.resolveBatch(context.WithoutCancel(ctx), pluginID, entries, variant, artworkResolver, sourcesSnapshot[pluginID])
			r.mu.RLock()
			defer r.mu.RUnlock()
			if r.generation == generation {
				now := time.Now()
				for path, resolvedURL := range resolved {
					if _, skip := uncached[path]; skip {
						continue
					}
					if ttl := cacheTTLForResolvedURL(resolvedURL, now); ttl > 0 {
						r.urlCache.Set(resolvedImageCacheKey(variant, path), resolvedURL, ttl)
					}
				}
			}
			return resolved, nil
		})
		var outcome singleflight.Result
		select {
		case <-ctx.Done():
			return result
		case outcome = <-flight:
		}
		if outcome.Err != nil {
			slog.ErrorContext(ctx, "image batch resolution failed", "component", "metadata", "plugin_id", pluginID, "error", outcome.Err)
			continue
		}

		resolvedBatch, ok := outcome.Val.(map[string]catalog.ResolvedImageURL)
		if !ok {
			continue
		}
		for path, resolvedURL := range resolvedBatch {
			result[path] = resolvedURL
		}
	}

	return result
}

func (r *PluginImageResolver) resolveBatch(
	ctx context.Context,
	pluginID string,
	entries []resolveEntry,
	variant string,
	artworkResolver artworkurl.Resolver,
	sources []pluginImageResolverSourceEntry,
) (resolved map[string]catalog.ResolvedImageURL, uncached map[string]struct{}) {
	if pluginID == "" {
		if artworkResolver == nil {
			return map[string]catalog.ResolvedImageURL{}, nil
		}
		storedCtx, cancel := context.WithTimeout(ctx, storedArtworkTimeout)
		defer cancel()
		return r.resolveStoredBatch(storedCtx, artworkResolver, entries), nil
	}
	if len(sources) == 0 {
		slog.WarnContext(ctx, "no image resolver registered for scheme", "component", "metadata", "scheme", pluginID)
		return map[string]catalog.ResolvedImageURL{}, nil
	}
	return r.resolvePluginBatchWithFallback(ctx, pluginID, sources, entries, variant)
}

func (r *PluginImageResolver) resolvePluginBatchWithFallback(
	ctx context.Context,
	pluginID string,
	sources []pluginImageResolverSourceEntry,
	entries []resolveEntry,
	variant string,
) (resolved map[string]catalog.ResolvedImageURL, uncached map[string]struct{}) {
	resolved = make(map[string]catalog.ResolvedImageURL, len(entries))
	remaining := append([]resolveEntry(nil), entries...)
	// A URL found after a source failed is returned but not cached: it would
	// otherwise stay in use after the failed, higher-priority source recovers.
	// URLs found before the failure came from the preferred source that
	// answered, so they are cached as usual.
	failed := false

	for _, source := range sources {
		if len(remaining) == 0 {
			break
		}
		// No deadline here on purpose. The batch's context has none, so the
		// plugin client gives each call its own default once the plugin is
		// running, and a hung source still leaves the next one its full time.
		// A deadline here would also cover the plugin's launch and replace
		// that default, cutting a slow cold start's call short.
		resolvedBatch, err := r.resolvePluginBatch(ctx, source.source, remaining, variant)
		if err != nil {
			if status.Code(err) == codes.Unimplemented {
				slog.DebugContext(ctx, "plugin image resolver source does not implement image resolution", "component", "metadata",
					"scheme", pluginID,
					"source_kind", source.kind,
					"installation_id", source.installationID,
					"capability_id", source.capabilityID)
				continue
			}
			failed = true
			slog.ErrorContext(ctx, "plugin batch image resolution failed", "component", "metadata",
				"scheme", pluginID,
				"source_kind", source.kind,
				"installation_id", source.installationID,
				"capability_id", source.capabilityID,
				"error", err)
			continue
		}

		nextRemaining := remaining[:0]
		for _, entry := range remaining {
			if value, ok := resolvedBatch[entry.originalPath]; ok && value.URL != "" {
				resolved[entry.originalPath] = value
				if failed {
					if uncached == nil {
						uncached = make(map[string]struct{})
					}
					uncached[entry.originalPath] = struct{}{}
				}
				continue
			}
			nextRemaining = append(nextRemaining, entry)
		}
		remaining = nextRemaining
	}

	return resolved, uncached
}

func (r *PluginImageResolver) resolveStoredBatch(ctx context.Context, resolver artworkurl.Resolver, entries []resolveEntry) map[string]catalog.ResolvedImageURL {
	r.mu.RLock()
	availability := r.artworkAvailability
	r.mu.RUnlock()
	ladder := resolvePublishedLadderKeys(ctx, availability, entries)
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if key := ladder[entry.originalPath]; key != "" {
			keys = append(keys, key)
		}
	}
	resolved := resolver.ResolveURLs(ctx, keys)
	out := make(map[string]catalog.ResolvedImageURL, len(entries))
	for _, entry := range entries {
		if key := ladder[entry.originalPath]; key != "" {
			if value, ok := resolved[key]; ok {
				expiry := time.Now().Add(defaultResolvedURLCacheTTL + resolvedURLCacheSafetyMargin)
				if value.ExpiresAt != nil {
					expiry = minURLExpiry(expiry, *value.ExpiresAt)
				}
				// The cache bound goes on ExpiresAt only; the issuer's own
				// LinkExpiresAt stays as given. The result names the key it
				// served, and is exact only when that is the requested rung.
				value.ExpiresAt = &expiry
				value.Key = key
				value.Exact = key == entry.originalPath
				out[entry.originalPath] = value
			}
		}
	}
	return out
}

func (r *PluginImageResolver) resolvePluginBatch(
	ctx context.Context,
	source PluginImageResolverSource,
	entries []resolveEntry,
	variant string,
) (map[string]catalog.ResolvedImageURL, error) {
	barePaths := make([]string, len(entries))
	for i, entry := range entries {
		barePaths[i] = entry.barePath
	}

	var (
		resolvedByBare map[string]catalog.ResolvedImageURL
		err            error
	)
	if expiringSource, ok := source.(expiringPluginImageResolverSource); ok {
		resolvedByBare, err = expiringSource.ResolveImageURLsWithExpiry(ctx, barePaths, variant)
	} else {
		legacyURLs, legacyErr := source.ResolveImageURLs(ctx, barePaths, variant)
		err = legacyErr
		resolvedByBare = make(map[string]catalog.ResolvedImageURL, len(legacyURLs))
		for barePath, url := range legacyURLs {
			resolvedByBare[barePath] = catalog.ResolvedImageURL{URL: url}
		}
	}
	if err != nil {
		return nil, err
	}

	resolved := make(map[string]catalog.ResolvedImageURL, len(entries))
	for _, entry := range entries {
		if value, ok := resolvedByBare[entry.barePath]; ok {
			resolved[entry.originalPath] = value
		}
	}
	return resolved, nil
}

type resolveEntry struct {
	barePath     string
	originalPath string
}

func sortedResolveEntries(entriesByOriginal map[string]resolveEntry) []resolveEntry {
	entries := make([]resolveEntry, 0, len(entriesByOriginal))
	for _, entry := range entriesByOriginal {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].originalPath < entries[j].originalPath
	})
	return entries
}

func sortImageResolverSources(sources []pluginImageResolverSourceEntry) {
	sort.SliceStable(sources, func(i, j int) bool {
		if sourceKindRank(sources[i].kind) != sourceKindRank(sources[j].kind) {
			return sourceKindRank(sources[i].kind) < sourceKindRank(sources[j].kind)
		}
		if sources[i].priority != sources[j].priority {
			return sources[i].priority > sources[j].priority
		}
		if sources[i].installationID != sources[j].installationID {
			return sources[i].installationID < sources[j].installationID
		}
		return sources[i].capabilityID < sources[j].capabilityID
	})
}

func sourceKindRank(kind PluginImageResolverSourceKind) int {
	if kind == PluginImageResolverSourceExplicit {
		return 0
	}
	return 1
}

func resolvedImageCacheKey(variant, path string) string {
	return variant + "\x00" + path
}

func resolvedImageBatchFlightKey(pluginID, variant string, entries []resolveEntry) string {
	paths := make([]string, len(entries))
	for i, entry := range entries {
		paths[i] = entry.barePath
	}
	sort.Strings(paths)
	sum := sha256.Sum256([]byte(strings.Join(paths, "\x00")))
	return pluginID + "|" + variant + "|" + hex.EncodeToString(sum[:])
}

// cacheTTLForResolvedURL returns how long to reuse value, or 0 to not cache
// it. A URL without an expiry is reused for defaultResolvedURLCacheTTL; one
// with an expiry is reused until resolvedURLCacheSafetyMargin before it.
func cacheTTLForResolvedURL(value catalog.ResolvedImageURL, now time.Time) time.Duration {
	if value.URL == "" {
		return 0
	}
	if value.ExpiresAt == nil {
		return defaultResolvedURLCacheTTL
	}
	ttl := value.ExpiresAt.Sub(now) - resolvedURLCacheSafetyMargin
	if ttl <= 0 {
		return 0
	}
	if ttl > maxResolvedURLCacheTTL {
		return maxResolvedURLCacheTTL
	}
	return ttl
}

// PluginMetadataClient is the public interface for image resolution RPC calls.
type PluginMetadataClient interface {
	ResolveImageURL(ctx context.Context, req *pluginv1.ResolveImageURLRequest) (*pluginv1.ResolveImageURLResponse, error)
	ResolveImageURLs(ctx context.Context, req *pluginv1.ResolveImageURLsRequest) (*pluginv1.ResolveImageURLsResponse, error)
}

// PluginMetadataClientFactory creates a PluginMetadataClient for a given plugin installation.
type PluginMetadataClientFactory func(ctx context.Context, installationID int, capabilityID string) (PluginMetadataClient, error)

// pluginClientSource wraps a PluginMetadataClientFactory to satisfy PluginImageResolverSource.
type pluginClientSource struct {
	installationID int
	capabilityID   string
	clientFactory  PluginMetadataClientFactory
}

// NewPluginClientSource creates a PluginImageResolverSource from a plugin metadata client factory.
func NewPluginClientSource(installationID int, capabilityID string, factory PluginMetadataClientFactory) PluginImageResolverSource {
	return &pluginClientSource{
		installationID: installationID,
		capabilityID:   capabilityID,
		clientFactory:  factory,
	}
}

func (s *pluginClientSource) ResolveImageURL(ctx context.Context, path string, variant string) (string, error) {
	resolved, err := s.ResolveImageURLWithExpiry(ctx, path, variant)
	if err != nil {
		return "", err
	}
	return resolved.URL, nil
}

func (s *pluginClientSource) ResolveImageURLWithExpiry(ctx context.Context, path string, variant string) (catalog.ResolvedImageURL, error) {
	client, err := s.clientFactory(ctx, s.installationID, s.capabilityID)
	if err != nil {
		return catalog.ResolvedImageURL{}, err
	}

	resp, err := client.ResolveImageURL(ctx, &pluginv1.ResolveImageURLRequest{Path: path, Variant: variant})
	if err != nil {
		return catalog.ResolvedImageURL{}, err
	}
	return catalog.ResolvedImageURL{URL: resp.GetUrl()}, nil
}

func (s *pluginClientSource) ResolveImageURLs(ctx context.Context, paths []string, variant string) (map[string]string, error) {
	resolvedWithExpiry, err := s.ResolveImageURLsWithExpiry(ctx, paths, variant)
	if err != nil {
		return nil, err
	}
	resolved := make(map[string]string, len(resolvedWithExpiry))
	for path, value := range resolvedWithExpiry {
		resolved[path] = value.URL
	}
	return resolved, nil
}

func (s *pluginClientSource) ResolveImageURLsWithExpiry(ctx context.Context, paths []string, variant string) (map[string]catalog.ResolvedImageURL, error) {
	client, err := s.clientFactory(ctx, s.installationID, s.capabilityID)
	if err != nil {
		return nil, err
	}

	resp, err := client.ResolveImageURLs(ctx, &pluginv1.ResolveImageURLsRequest{Paths: paths, Variant: variant})
	if err != nil {
		return nil, err
	}

	resolved := make(map[string]catalog.ResolvedImageURL, len(paths))
	for path, url := range resp.GetUrls() {
		resolved[path] = catalog.ResolvedImageURL{URL: url}
	}
	return resolved, nil
}

// parsePluginPrefix extracts the plugin ID and bare path from a prefixed path.
// Input: "metadb://images/abc/original.jpg"
// Returns: ("metadb", "images/abc/original.jpg")
func parsePluginPrefix(path string) (pluginID, barePath string) {
	idx := strings.Index(path, "://")
	if idx <= 0 {
		return "", ""
	}
	return path[:idx], path[idx+3:]
}
