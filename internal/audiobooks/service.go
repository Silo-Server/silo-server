package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abssocket"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/netguard"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SettingsReader is the minimal slice of the server-settings store that
// the audiobooks service needs. The production implementation is
// internal/serversettings.ServerSettingsRepo (or whatever silo names that helper at
// wiring time); tests pass a fake.
type SettingsReader interface {
	GetString(ctx context.Context, key string) (string, error)
}

// Service owns the Audiobookshelf compatibility adapters. Native audiobook
// libraries are normal catalog media_items and do not depend on this service.
type Service struct {
	settings   SettingsReader
	ABSHandler *abs.Handler
}

// New constructs a Service. The constructor takes the dependencies it
// will actually use; current sub-plan needs only the settings reader.
func New(settings SettingsReader) *Service {
	return &Service{settings: settings}
}

// ABSHandlerDeps bundles the concrete silo dependencies needed to construct
// the ABS-compat abs.Handler. Pool, Items, and Files are required — the ABS
// handler dereferences MediaStore from many request paths and a nil store
// would panic on the first request. BuildABSHandler validates this at startup.
type ABSHandlerDeps struct {
	Pool     *pgxpool.Pool
	Items    *catalog.ItemRepository
	Files    *scanner.FileRepository
	Settings serversettings.SettingsStore // encrypting decorator in production
	// DemoSettings reads demo.enabled for sign-out (the shared
	// demomode.Setting in production); nil reads Settings directly.
	DemoSettings abs.DemoSettingsReader
	// Auth signs ABS clients in and rechecks each token's profile. Nil
	// leaves standalone login unavailable.
	Auth           *SiloCredValidator
	AccessResolver abs.AccessResolver
	// Recs is the recommendations repository used to power the
	// /items/{id}/similar endpoint via embedding nearest-neighbor search.
	// Optional; when nil, ABSRecommender falls back to the shared-genre
	// SQL path. When the full chain is unwired (Recs and Pool both nil),
	// the ABS Recommender field stays nil and similar returns empty.
	Recs *recommendations.Repo
	// Detail resolves audiobook poster S3 paths into fully-qualified URLs
	// that ABS clients can fetch. Optional; when nil, /api/items/{id}/cover
	// 404s rather than redirecting to an unreachable storage path.
	Detail        *catalog.DetailService
	ArtworkStore  blobstore.Store
	ArtworkSigner *artworkurl.Signer
	SessionMgr    *playback.SessionManager
	SessionSyncer abs.PlaybackSessionSyncer
	// APIKeys lets Silo API keys sign in as ABS bearers and backs the ABS
	// API key routes. Optional; nil refuses them.
	APIKeys *auth.APIKeyRepository
	// Users applies the Owner rules to the ABS API key routes. Optional.
	Users *auth.UserRepository
	// Stores reads per-user profiles when userdb is backed by SQLite rather
	// than Postgres. Optional; falls back to querying Pool when nil.
	Stores userstore.UserStoreProvider
	// CompletionObserver hears about finished books. Optional.
	CompletionObserver watchstate.CompletionObserver
	// ShareAttempts and FeedAttempts limit unauthenticated public share and
	// RSS feed slug lookups across the cluster (Redis-backed when configured).
	ShareAttempts *ratelimit.AttemptLimiter
	FeedAttempts  *ratelimit.AttemptLimiter
	// LibraryWatcher reports the live server-wide realtime library
	// monitoring setting. Optional; nil reports it off.
	LibraryWatcher func(ctx context.Context) bool
	// Events carries Socket.IO events between API servers and the native
	// changes ABS sockets hear about. Optional; nil keeps socket events on
	// this server and native changes unheard.
	Events *events.Hub
	// CancelLibraryScan backs the Socket.IO cancel_scan event. Optional.
	CancelLibraryScan func(ctx context.Context, libraryID int) error
	// Audit records the ABS admin routes' writes in the activity log.
	// Optional; its zero value records none.
	Audit abs.AuditLog
	// The catalog-editing routes' dependencies, all optional: without
	// People and Pool the edits answer 500, and each other one only turns
	// off the edits that need it (covers and author photos need Images and
	// Detail, matches Enricher, item scans ScanRuns).
	People      *catalog.PersonRepository
	Images      metadata.ImageByteCacher
	Enricher    *Enricher
	ScanRuns    *scanqueue.Repository
	FFprobePath func() string
	EventBus    cache.EventBus
}

// BuildABSHandler wires all production adapters and returns a ready-to-mount
// *abs.Handler. Callers pass the handler to service.ABSHandler and to the
// HTTP router (via api.Dependencies.ABSHandler).
func (s *Service) BuildABSHandler(deps ABSHandlerDeps) *abs.Handler {
	if deps.Items == nil || deps.Files == nil {
		panic("audiobooks.BuildABSHandler: Items and Files repositories are required")
	}
	mediaStore := &ABSMediaStore{
		Items: deps.Items,
		Files: deps.Files,
		Pool:  deps.Pool,
	}

	var tokenStore abs.TokenStore
	if deps.Pool != nil {
		tokenStore = &ABSSessionStore{Pool: deps.Pool}
	}

	var progressStore abs.ProgressStore
	if deps.Pool != nil {
		progressStore = &ABSProgressStore{Pool: deps.Pool, CompletionObserver: deps.CompletionObserver}
	}

	var playbackSessionStore abs.ABSPlaybackSessionStore
	if deps.Pool != nil {
		playbackSessionStore = &ABSPlaybackSessionStore{Pool: deps.Pool}
	}

	var bookmarkStore abs.BookmarkStore
	if deps.Pool != nil {
		bookmarkStore = &ABSBookmarkStore{Pool: deps.Pool}
	}

	var collectionStore abs.CollectionStore
	if deps.Pool != nil {
		collectionStore = &ABSCollectionStore{Pool: deps.Pool}
	}

	var playlistStore abs.PlaylistStore
	if deps.Pool != nil {
		playlistStore = &ABSPlaylistStore{Pool: deps.Pool}
	}

	var smartCollectionStore abs.SmartCollectionStore
	if deps.Pool != nil {
		smartCollectionStore = &ABSSmartCollectionStore{Pool: deps.Pool}
	}

	var rssFeedStore abs.RSSFeedStore
	var shareStore abs.ShareStore
	var ereaderDeviceStore abs.EreaderDeviceStore
	if deps.Pool != nil {
		rssFeedStore = &ABSRSSFeedStore{Pool: deps.Pool}
		shareStore = &ABSShareStore{Pool: deps.Pool}
		ereaderDeviceStore = &ABSEreaderDeviceStore{Pool: deps.Pool}
	}
	var metadataSearcher abs.MetadataSearcher
	if deps.Enricher != nil {
		metadataSearcher = ABSMetadataSearch{Enricher: deps.Enricher}
	}

	var adminStore abs.AdminStore
	if deps.Pool != nil {
		adminStore = &ABSAccountAdminStore{Pool: deps.Pool, Keys: deps.APIKeys, Users: deps.Users, Stores: deps.Stores}
	}

	var configProvider abs.ConfigProvider
	if deps.Settings != nil {
		configProvider = &ABSConfigProvider{Settings: deps.Settings}
	}

	// The user object only has the token's principal; source the account
	// from the SiloCredValidator (which holds the pgx pool). The same
	// validator signs clients in and rechecks each token's profile PIN
	// revision. Nil interface values, not typed nils, when it is absent.
	var credValidator abs.ProfileCredentialValidator
	var profileVerifier abs.ProfileVerifier
	var accountResolver func(ctx context.Context, userID, profileID string) (abs.Account, error)
	var accountIsAdmin func(ctx context.Context, userID string) (bool, error)
	if deps.Auth != nil {
		credValidator = deps.Auth
		profileVerifier = deps.Auth
		accountResolver = deps.Auth.ResolveAccount
		accountIsAdmin = deps.Auth.IsAdmin
	}
	var apiKeys abs.APIKeyAuthenticator
	if deps.APIKeys != nil && deps.Pool != nil {
		apiKeys = &ABSAPIKeyAuthenticator{
			Keys:     deps.APIKeys,
			Pool:     deps.Pool,
			Stores:   deps.Stores,
			LastUsed: auth.NewAPIKeyLastUsedTracker(deps.APIKeys, nil),
		}
	}
	var demoSettings abs.DemoSettingsReader
	switch {
	case deps.DemoSettings != nil:
		demoSettings = deps.DemoSettings
	case deps.Settings != nil:
		demoSettings = deps.Settings
	}

	var catalogEditor abs.CatalogEditor
	if deps.Pool != nil && deps.People != nil {
		catalogEditor = &ABSCatalogEditor{
			Pool:        deps.Pool,
			Items:       deps.Items,
			People:      deps.People,
			Detail:      deps.Detail,
			Images:      deps.Images,
			Enricher:    deps.Enricher,
			Scans:       deps.ScanRuns,
			FFprobePath: deps.FFprobePath,
			EventBus:    deps.EventBus,
			Events:      deps.Events,
			Works:       bookworks.NewService(deps.Pool),
		}
	}

	// Progress changes made through the ABS API reach Silo's own clients
	// on the same hub as native ones. Nil interface, not a typed nil.
	var userStateEvents abs.UserStateEvents
	if deps.Events != nil {
		userStateEvents = deps.Events
	}

	coverFetcher := buildABSCoverFetcher(deps.ArtworkStore, deps.ArtworkSigner)

	h := abs.New(abs.Dependencies{
		UserStateEvents:      userStateEvents,
		Audit:                deps.Audit,
		MediaStore:           mediaStore,
		TokenStore:           tokenStore,
		CredValidator:        credValidator,
		ProfileVerifier:      profileVerifier,
		AccessResolver:       deps.AccessResolver,
		AccountResolver:      accountResolver,
		APIKeys:              apiKeys,
		LibraryWatcher:       deps.LibraryWatcher,
		Config:               configProvider,
		Recommender:          buildABSRecommender(deps),
		ProgressStore:        progressStore,
		PlaybackSessionStore: playbackSessionStore,
		BookmarkStore:        bookmarkStore,
		CollectionStore:      collectionStore,
		PlaylistStore:        playlistStore,
		SmartCollectionStore: smartCollectionStore,
		RSSFeedStore:         rssFeedStore,
		Admin:                adminStore,
		ShareStore:           shareStore,
		ShareAttempts:        deps.ShareAttempts,
		FeedAttempts:         deps.FeedAttempts,
		EreaderDeviceStore:   ereaderDeviceStore,
		MetadataSearcher:     metadataSearcher,
		NativeSessions:       deps.SessionMgr,
		NativeSessionSyncer:  deps.SessionSyncer,
		DemoSettings:         demoSettings,
		AccountIsAdmin:       accountIsAdmin,
		CatalogEditor:        catalogEditor,
		CoverResolver: func(ctx context.Context, path, variant string) string {
			if deps.Detail == nil {
				return ""
			}
			return deps.Detail.PresignImageURL(ctx, path, "poster", variant)
		},
		CoverFetcher: coverFetcher,
	})
	// The Socket.IO server checks tokens as the HTTP routes do, so it needs
	// the same token store and signing secret.
	if configProvider != nil && tokenStore != nil {
		opts := abssocket.Options{CancelLibraryScan: deps.CancelLibraryScan, Audit: deps.Audit}
		if deps.Events != nil {
			opts.Hub = deps.Events
		}
		h.SetSocketServer(abssocket.New(h, opts))
	}
	// Keep the audiobook author materialized view fresh in the background so the
	// /authors endpoint stays a fast indexed read as scans add authors. The
	// migration populates it initially; this refreshes it on a cadence.
	if deps.Pool != nil && mediaStore != nil {
		go func() {
			ctx := context.Background()
			time.Sleep(30 * time.Second) // let startup settle before the first refresh
			// Each node ticks, but RefreshAuthorCounts skips when any node
			// refreshed within the last interval (less a minute of slack for
			// ticker drift), so the cluster refreshes about once per interval.
			const interval = 15 * time.Minute
			// A refresh that outlives its interval is stuck; give up so the
			// lock and its connection return to the pool.
			refresh := func() error {
				refreshCtx, cancel := context.WithTimeout(ctx, interval)
				defer cancel()
				return mediaStore.RefreshAuthorCounts(refreshCtx, interval-time.Minute)
			}
			if err := refresh(); err != nil {
				slog.Warn("abs: initial author-count refresh failed", "err", err)
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for range ticker.C {
				if err := refresh(); err != nil {
					slog.Warn("abs: author-count refresh failed", "err", err)
				}
			}
		}()
	}

	s.ABSHandler = h
	return h
}

func buildABSCoverFetcher(store blobstore.Store, signer *artworkurl.Signer) func(context.Context, string) ([]byte, error) {
	coverClient := netguard.NewClient(15 * time.Second)
	return func(ctx context.Context, target string) ([]byte, error) {
		if data, handled, err := readSignedArtwork(ctx, store, signer, target); handled {
			return data, err
		}
		if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
			return nil, errors.New("unsupported cover URL")
		}
		req, err := http.NewRequestWithContext(artworkurl.FetchContext(ctx, store, target), http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		resp, err := coverClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("cover fetch status %d", resp.StatusCode)
		}
		return readLimitedCover(resp.Body)
	}
}

func readSignedArtwork(ctx context.Context, store blobstore.Store, signer *artworkurl.Signer, target string) ([]byte, bool, error) {
	if store == nil || signer == nil {
		return nil, false, nil
	}
	key, ok := signer.SignedKey(target, time.Now())
	if !ok {
		return nil, false, nil
	}
	body, _, err := store.Get(ctx, key)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = body.Close() }()
	data, err := readLimitedCover(body)
	return data, true, err
}

func readLimitedCover(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, abs.MaxCoverBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > abs.MaxCoverBytes {
		return nil, errors.New("cover exceeds size limit")
	}
	return data, nil
}

// buildABSRecommender returns the abs.Recommender adapter when at least one
// of its data sources is available. Nil result means /items/{id}/similar
// keeps returning an empty list (the route's documented degradation path).
func buildABSRecommender(deps ABSHandlerDeps) abs.Recommender {
	if deps.Pool == nil && deps.Recs == nil {
		return nil
	}
	return &ABSRecommender{Pool: deps.Pool, Recs: deps.Recs}
}

// ABSCompatEnabled reports whether the Audiobookshelf compatibility listener
// should be started. Native audiobook libraries intentionally do not read this
// setting.
func (s *Service) ABSCompatEnabled(ctx context.Context) (bool, error) {
	if s == nil || s.settings == nil {
		return false, nil
	}
	value, err := s.settings.GetString(ctx, "audiobookshelf_compat.enabled")
	if err != nil {
		return false, fmt.Errorf("read audiobookshelf_compat.enabled: %w", err)
	}
	return value == "true", nil
}
