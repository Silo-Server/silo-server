package nodeconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// BootstrapOverrides holds values from env/CLI that must survive config
// reloads. These are set once at startup and re-applied after every
// LoadFromDB call.
type BootstrapOverrides struct {
	Listen      string // from PORT env
	Mode        string // from MODE env
	DatabaseURL string // from DATABASE_URL env
	JFListen    string // from JF_PORT env
	ABSListen   string // from ABS_PORT env
	RedisURL    string // from REDIS_URL env
	// Settings are this process's own setting values from the environment
	// (config.EnvScopeProcess), overlaid on server_settings before every
	// load. They are never stored, so replicas can differ.
	Settings map[string]string
}

// ErrNoJWTSecret reports a settings snapshot without auth.jwt_secret. The
// watcher never publishes such a config.
var ErrNoJWTSecret = errors.New("auth.jwt_secret is empty; refusing a config without a signing secret")

// Watcher watches for configuration changes in the database and
// automatically reloads the Config when changes are detected. It is an API
// server's configuration: a proxy or transcode node reads its own from the
// core (Remote).
type Watcher struct {
	mu        sync.RWMutex
	cfg       *config.Config
	pool      *pgxpool.Pool
	cipher    *secret.Cipher
	eventBus  cache.EventBus
	bootstrap BootstrapOverrides
	onChange  []func(old, updated *config.Config)
	// normalizers run on every config the watcher constructs, after bootstrap
	// overrides and before the config becomes visible, so derived repairs
	// (e.g. resolving the seeded ffmpeg path) survive hot reloads.
	normalizers []func(*config.Config)
	reloadCh    chan struct{} // buffered(1), event bus writes here

	// reloadMu makes one reload atomic from the read of server_settings through
	// the config swap and its callbacks; see reload.
	reloadMu sync.Mutex
	// fetchSettings, when set, replaces the read of server_settings. Only a
	// test sets it — nothing in production needs to read settings from
	// anywhere but the database.
	fetchSettingsFn func(context.Context) (map[string]string, error)
}

// NewWatcher creates a new config watcher. Call Start to begin watching. The
// cipher decrypts sensitive server_settings values (read here via raw SQL)
// before they reach config.LoadFromDB, so a hot reload never feeds ciphertext
// into the live config (which would, e.g., break JWT validation).
func NewWatcher(pool *pgxpool.Pool, cipher *secret.Cipher, eventBus cache.EventBus, bootstrap BootstrapOverrides) *Watcher {
	w := &Watcher{
		pool:      pool,
		cipher:    cipher,
		eventBus:  eventBus,
		bootstrap: bootstrap,
		reloadCh:  make(chan struct{}, 1),
	}
	return w
}

// OnLoad registers a normalization applied to every config this watcher
// constructs (initial load and every reload). Register before Start.
func (w *Watcher) OnLoad(fn func(*config.Config)) {
	w.normalizers = append(w.normalizers, fn)
}

// Config returns the current config. Safe for concurrent use.
// Returns nil if Start has not been called.
func (w *Watcher) Config() *config.Config {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cfg
}

// OnChange registers a callback invoked after a config swap whose new value
// differs from the old one. The callback receives the old and new config.
// Safe to call before or after Start; callbacks registered after Start only
// see reloads that happen after registration.
func (w *Watcher) OnChange(fn func(old, updated *config.Config)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onChange = append(w.onChange, fn)
}

// Start performs the initial config load from the database, subscribes to
// EventSettingsChanged on the admin channel, and starts the background
// poll goroutine. Returns an error if the initial load fails.
func (w *Watcher) Start(ctx context.Context) error {
	if err := w.reload(ctx); err != nil {
		return fmt.Errorf("initial config load: %w", err)
	}

	// Subscribe to settings change events for immediate reload.
	if err := w.eventBus.Subscribe(ctx, cache.ChannelAdmin, func(event cache.Event) {
		if event.Type == cache.EventSettingsChanged {
			select {
			case w.reloadCh <- struct{}{}:
			default:
				// Already pending — coalesce.
			}
		}
	}); err != nil {
		slog.WarnContext(ctx, "config watcher: subscribe to admin channel failed, using poll-only mode", "component", "nodeconfig", "error", err)
	}

	go w.poll(ctx)
	return nil
}

// ForceReload triggers an immediate config reload from the database.
func (w *Watcher) ForceReload(ctx context.Context) error {
	if w == nil || (w.pool == nil && w.fetchSettingsFn == nil) {
		// A watcher with no database is one a test constructed, or a mode that
		// runs entirely off bootstrap overrides. Either way there is nothing to
		// re-read, and an error is a far better answer than the nil dereference
		// this used to be for a route that an operator can reach.
		return errors.New("no database pool")
	}
	return w.reload(ctx)
}

// RequestReload asks the poll goroutine to reload soon. Non-blocking and
// coalescing — safe to call from request handlers. Unlike ForceReload it does
// not wait for the reload, and does not report whether it succeeded.
func (w *Watcher) RequestReload() {
	select {
	case w.reloadCh <- struct{}{}:
	default:
		// Already pending — coalesce.
	}
}

// reload fetches all settings from the database, builds a new Config,
// applies bootstrap overrides, and atomically swaps the config pointer.
//
// Read and swap are one critical section. Reloads arrive from three places —
// the 60s poll, the settings-changed event, and ForceReload on a request
// goroutine — and only the first two share a goroutine. Letting them overlap
// would make the winner the one that finished last rather than the one that
// read last: a poll that sampled server_settings before an operator's edit can
// return after ForceReload has already applied the edit, and put its pre-edit
// snapshot back. The node would then answer 204 to the endpoint, the API would
// reload its pool believing the node adopted the new backend and device, and
// the node would go on transcoding with the old ones until something reloaded
// it again.
//
// Serializing the whole operation, rather than just the swap, is what fixes
// that: a reload's fetch cannot begin until the previous reload's swap is
// done, so a later swap is always built on a later read. The callbacks run
// inside the section too, so an older reload can't announce its config as the
// current one after a newer swap.
func (w *Watcher) reload(ctx context.Context) error {
	w.reloadMu.Lock()
	defer w.reloadMu.Unlock()

	fetch := w.fetchSettings
	if w.fetchSettingsFn != nil {
		fetch = w.fetchSettingsFn
	}
	m, err := fetch(ctx)
	if err != nil {
		return err
	}
	return w.applySettings(m)
}

// notConfigSetting reports whether a server_settings row is left out of the
// settings a Config is built from, undecrypted.
//
// The staged storage transition belongs to storage recovery; an unreadable
// receipt is kept for that owner to report as blocked recovery. The stream
// signing keys belong to the API servers' token service, and a proxy, which
// runs this watcher too, only ever needs their public halves: the private
// ones stay encrypted in the row.
func notConfigSetting(key string) bool {
	return key == config.StorageTransitionTargetKey || key == config.StreamSigningKeysSettingKey
}

// fetchSettings reads all server_settings rows and decrypts sensitive values.
func (w *Watcher) fetchSettings(ctx context.Context) (map[string]string, error) {
	rows, err := w.pool.Query(ctx, "SELECT key, value FROM server_settings")
	if err != nil {
		return nil, fmt.Errorf("query server_settings: %w", err)
	}
	defer rows.Close()

	m := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("scan server_settings row: %w", err)
		}
		if notConfigSetting(k) {
			continue
		}
		// Decrypt sensitive keys (read-path contract: legacy plaintext passes
		// through, enc:v1: values decrypt, corrupt ciphertext errors) so
		// LoadFromDB always sees plaintext.
		decrypted, derr := w.cipher.DecryptIfEncrypted(v, secret.SettingsAAD(k))
		if derr != nil {
			return nil, fmt.Errorf("decrypt server_settings %q: %w", k, derr)
		}
		m[k] = decrypted
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate server_settings: %w", err)
	}
	return m, nil
}

// applySettings builds a Config from a plaintext settings map, re-applies
// bootstrap overrides, swaps the config pointer, and notifies OnChange
// callbacks when the config actually changed.
func (w *Watcher) applySettings(m map[string]string) error {
	if len(w.bootstrap.Settings) > 0 {
		merged := make(map[string]string, len(m)+len(w.bootstrap.Settings))
		maps.Copy(merged, m)
		maps.Copy(merged, w.bootstrap.Settings)
		m = merged
	}
	newCfg, err := config.LoadFromDB(m)
	if err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	// auth.jwt_secret keys every token a node verifies. Publishing an empty
	// one would let anyone sign a stream token for any path, so refuse it:
	// the first load fails and the process does not start, and a reload
	// keeps serving the last config that had a secret.
	if strings.TrimSpace(newCfg.Auth.JWTSecret) == "" {
		return ErrNoJWTSecret
	}

	// Re-apply bootstrap overrides — these are immutable for the process lifetime.
	if w.bootstrap.Listen != "" {
		newCfg.Server.Listen = w.bootstrap.Listen
	}
	if w.bootstrap.Mode != "" {
		newCfg.Server.Mode = w.bootstrap.Mode
	}
	if w.bootstrap.DatabaseURL != "" {
		newCfg.Database.URL = w.bootstrap.DatabaseURL
	}
	if w.bootstrap.JFListen != "" {
		newCfg.JellyfinCompat.Listen = w.bootstrap.JFListen
	}
	newCfg.AudiobookshelfCompat = newCfg.AudiobookshelfCompat.WithBootstrapListen(w.bootstrap.ABSListen)
	newCfg.Redis = newCfg.Redis.WithBootstrapURL(w.bootstrap.RedisURL)

	for _, normalize := range w.normalizers {
		normalize(newCfg)
	}

	w.mu.Lock()
	old := w.cfg
	w.cfg = newCfg
	callbacks := make([]func(old, updated *config.Config), len(w.onChange))
	copy(callbacks, w.onChange)
	w.mu.Unlock()

	// The poll path reloads every 60s regardless of whether anything changed;
	// don't fire callbacks (which may rebuild clients or log) on no-op swaps.
	if old != nil && reflect.DeepEqual(*old, *newCfg) {
		return nil
	}

	for _, fn := range callbacks {
		fn(old, newCfg)
	}

	return nil
}

// reloadFailureLevel is the level a failed background reload logs at. A
// missing signing secret is an error, not a hiccup: no setting change applies
// until an operator puts auth.jwt_secret back.
func reloadFailureLevel(err error) slog.Level {
	if errors.Is(err, ErrNoJWTSecret) {
		return slog.LevelError
	}
	return slog.LevelWarn
}

// poll runs the background loop that reloads config on timer or event.
func (w *Watcher) poll(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.reload(ctx); err != nil {
				slog.Log(ctx, reloadFailureLevel(err), "config poll reload failed", "component", "nodeconfig", "error", err)
			}
		case <-w.reloadCh:
			if err := w.reload(ctx); err != nil {
				slog.Log(ctx, reloadFailureLevel(err), "config event reload failed", "component", "nodeconfig", "error", err)
			}
		}
	}
}
