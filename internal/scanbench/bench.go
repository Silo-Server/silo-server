package scanbench

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/multitracer"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/imagecache"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	_ "github.com/Silo-Server/silo-server/internal/metadata/nfo" // Registers the built-in NFO provider.
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/migrations"
)

// Defaults of internal/config and internal/database for a server that nobody
// tuned.
const (
	serverMaxConns       = 20
	serverStatementCache = 64
	serverConnIdleTime   = time.Minute
	matchBatchSize       = 500
	fileRemovalGrace     = 24 * time.Hour
	kindMixed            = "mixed"
)

// bench is one Silo server's scanning half: the database, the plugins, and the
// services wired as cmd/silo wires them.
type bench struct {
	cfg        PipelineConfig
	workDir    string
	dbCfg      *pgxpool.Config
	pool       *pgxpool.Pool
	tracer     *benchTracer
	plugins    *stubPlugins
	matcher    *metadata.MatchWorker
	executor   *libraryingest.Executor
	folders    map[string]*models.MediaFolder
	statements bool          // pg_stat_statements is available
	control    *pgxpool.Pool // setup and the ID lease, not measured
	ids        *idgen.Lease
	dropDB     func()
	// started is the database's clock before the first scan.
	started time.Time

	second         *secondServer // nil without one
	secondMatched  int           // files its match task handled in this pass
	secondWarnings map[string]int64
}

// newBench migrates or copies a database, starts the plugins and creates one
// library per kind of roots.
func newBench(ctx context.Context, cfg PipelineConfig, workDir, catalogPath string, roots map[string][]string) (_ *bench, err error) {
	b := &bench{cfg: cfg, workDir: workDir, tracer: newBenchTracer(), folders: make(map[string]*models.MediaFolder)}
	defer func() {
		if err != nil {
			b.close()
		}
	}()
	ffprobe, err := exec.LookPath(cfg.FFprobePath)
	if err != nil {
		return nil, fmt.Errorf("locate ffprobe %q: %w", cfg.FFprobePath, err)
	}
	if b.dbCfg, b.dropDB, err = createBenchDB(ctx, cfg); err != nil {
		return nil, err
	}
	setup, err := openBenchPool(ctx, b.dbCfg)
	if err != nil {
		return nil, err
	}
	b.control = setup
	if err := setup.QueryRow(ctx, "SELECT now()").Scan(&b.started); err != nil {
		return nil, err
	}
	if cfg.FromDatabase != "" && cfg.JoinDatabase == "" {
		if err := holdRetries(ctx, setup); err != nil {
			return nil, err
		}
	}
	// Without a lease Silo logs a warning and saves no credits or trailers.
	if b.ids, err = idgen.Start(ctx, setup, "scanbench"); err != nil {
		return nil, fmt.Errorf("start the ID generator: %w", err)
	}
	_, extErr := setup.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
	if extErr == nil {
		_, extErr = setup.Exec(ctx, "SELECT count(*) FROM pg_stat_statements")
	}
	b.statements = extErr == nil
	if b.plugins, err = startStubPlugins(ctx, setup, workDir, catalogPath, cfg); err != nil {
		return nil, err
	}
	for _, kind := range []string{kindMovies, kindSeries, kindMixed} {
		paths, ok := roots[kind]
		if !ok {
			continue
		}
		if b.folders[kind], err = b.openFolder(ctx, setup, kind, paths); err != nil {
			return nil, err
		}
	}
	if b.pool, err = openServerPool(ctx, cfg.DatabaseURL, b.dbCfg.ConnConfig.Database, b.tracer); err != nil {
		return nil, err
	}
	if b.executor, err = b.wire(ffprobe); err != nil {
		return nil, err
	}
	if cfg.SecondServer != "" && cfg.JoinDatabase == "" {
		b.second, err = startSecondServer(ctx, secondSetup{
			Config: cfg, Database: b.dbCfg.ConnConfig.Database, WorkDir: workDir, CatalogPath: catalogPath, Roots: roots,
		})
	}
	return b, err
}

// ingest scans a library, or one of its folders, and matches what is new.
func (b *bench) ingest(ctx context.Context, kind, scope string) (*libraryingest.Result, error) {
	if scope == "" {
		return b.executor.IngestFolder(ctx, b.folders[kind])
	}
	return b.executor.IngestSubtree(ctx, b.folders[kind], scope)
}

// holdRetries makes every title that waits for another match attempt wait a day
// from now. A prepared catalog ages, and what is waiting in it falls due within
// the hour. One run would then match those titles again and the next would not.
func holdRetries(ctx context.Context, pool *pgxpool.Pool) error {
	for _, queue := range []string{"movie_match_queue", "series_root_match_queue"} {
		if _, err := pool.Exec(ctx, "UPDATE "+queue+" SET available_at = now() + interval '1 day' WHERE state = 'pending' AND attempt_count > 0"); err != nil {
			return fmt.Errorf("hold retries in %s: %w", queue, err)
		}
	}
	return nil
}

func (b *bench) close() {
	if err := b.second.stop(); err != nil {
		slog.Error("scanbench: stop the second server", "error", err)
	}
	if b.pool != nil {
		b.pool.Close()
	}
	if b.plugins != nil {
		b.plugins.stop()
	}
	if b.ids != nil {
		b.ids.Stop()
	}
	if b.control != nil {
		b.control.Close()
	}
	if b.dropDB != nil {
		b.dropDB()
	}
}

// openFolder creates the library with the provider chains a new library gets,
// or finds it in a copied catalog.
func (b *bench) openFolder(ctx context.Context, pool *pgxpool.Pool, kind string, paths []string) (*models.MediaFolder, error) {
	folders := catalog.NewFolderRepository(pool)
	existing, err := folders.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, folder := range existing {
		if slices.Equal(folder.Paths, paths) {
			return folder, b.setChains(ctx, pool, folder)
		}
	}
	if b.cfg.FromDatabase != "" {
		return nil, fmt.Errorf("catalog %s has no library at %s", b.cfg.FromDatabase, strings.Join(paths, ", "))
	}
	folder, err := folders.Create(ctx, catalog.CreateFolderInput{Name: "ScanBench " + kind, Type: kind, Paths: paths})
	if err != nil {
		return nil, fmt.Errorf("create %s library: %w", kind, err)
	}
	return folder, b.setChains(ctx, pool, folder)
}

func (b *bench) setChains(ctx context.Context, pool *pgxpool.Pool, folder *models.MediaFolder) error {
	var nfo int
	if err := pool.QueryRow(ctx, `SELECT id FROM plugin_installations WHERE kind = 'builtin' AND plugin_id = 'silo.builtin'`).Scan(&nfo); err != nil {
		return fmt.Errorf("find the built-in providers: %w", err)
	}
	var entries []metadata.ChainEntry
	add := func(level string, installation int, capability string, priority int) {
		entries = append(entries, metadata.ChainEntry{PluginInstallationID: installation, CapabilityID: capability,
			ContentLevel: level, Priority: priority, Enabled: true})
	}
	for _, level := range metadata.ContentLevelsForLibraryType(folder.Type) {
		switch level {
		case kindMovie:
			add(level, nfo, "nfo", 1)
			add(level, b.plugins.installations[providerTMDB], providerTMDB, 2)
		case kindSeries, "season", "episode":
			add(level, nfo, "nfo", 1)
			add(level, b.plugins.installations[providerTVDB], providerTVDB, 2)
			add(level, b.plugins.installations[providerTMDB], providerTMDB, 3)
		}
	}
	return metadata.NewChainRepository(pool).SetChain(ctx, folder.ID, entries)
}

func (b *bench) wire(ffprobe string) (*libraryingest.Executor, error) {
	pool := b.pool
	files := scanner.NewFileRepository(pool)
	folders := catalog.NewFolderRepository(pool)
	skipped := metadata.NewSkippedRootRepository(pool)
	// A server knows its search provider from the start. Without it, every
	// title that changes asks the settings which one it is.
	catalog.SetActiveSearchIndexProvider(catalog.SearchProviderPostgres)
	items := catalog.NewItemRepository(pool).WithActiveSearchProvider(catalog.SearchProviderPostgres)
	episodes := catalog.NewEpisodeRepository(pool)
	seasons := catalog.NewSeasonRepository(pool)
	people := catalog.NewPersonRepository(pool)
	service := metadata.NewMetadataService(
		metadata.NewChainRepository(pool), metadata.NewPluginResolverAdapter(b.plugins), alwaysEnabled{},
		items, catalog.NewProviderIDRepository(pool), episodes, seasons, catalog.NewLibraryItemRepository(pool), folders,
		people, files, skipped, metadata.NewStaleMediaIDRepository(pool), catalog.NewRootClaimRepository(pool),
	)
	service.SetLibraryRootResolver(folders)
	service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(pool))
	resolver := metadata.NewPluginImageResolver()
	service.SetImageResolver(resolver)

	store, err := blobstore.NewFilesystem(filepath.Join(b.workDir, "artwork"))
	if err != nil {
		return nil, err
	}
	cacher := imagecache.New(store)
	cacher.SetArtworkRevisionTracker(catalog.NewArtworkRevisionTracker(pool))
	service.SetImageCacher(cacher)
	jobs := metadata.NewImageCacheJobRepository(pool)
	service.SetImageCacheJobEnqueuer(jobs)
	copier := metadata.NewImageCacheProcessorWithTargets(jobs, cacher, resolver, metadata.ImageCacheProcessorTargets{
		Items: items, ItemBackdrops: catalog.NewItemBackdropRepository(pool), Seasons: seasons, Episodes: episodes,
		ItemLocalizations:   catalog.NewMediaItemLocalizationRepository(pool),
		SeasonLocalizations: catalog.NewSeasonLocalizationRepository(pool), People: people,
	})
	copier.SetLibraryRootResolver(folders)
	service.SetLocalArtworkCopier(copier)
	service.SetAutoCacheImages(true)

	movieQueue := metadata.NewMovieMatchQueueRepository(pool, files)
	seriesQueue := metadata.NewSeriesRootMatchQueueRepository(pool)
	matcher := metadata.NewMatchWorker(service, files, b.cfg.MatchWorkers, matchBatchSize, 30*time.Second)
	matcher.SetMovieFileClaimer(movieQueue)
	matcher.SetSeriesRootClaimer(seriesQueue, true)
	b.matcher = matcher

	scan := scanner.NewScanner(files, ffprobe, store, b.cfg.Workers, true, fileRemovalGrace)
	scan.SetImageCacher(cacher)
	scan.SetSearchIndexProvider(catalog.SearchProviderPostgres)
	scan.SetMetadataQueueProducer(metadata.NewMatchQueueCoordinator(movieQueue, seriesQueue))
	scan.SetMovieQueueSyncer(movieQueue)
	movieQueue.SetExtraAttacher(matcher.MovieExtraAttacher(scan.AttachMovieExtras))
	scan.SetSeriesQueueSyncer(seriesQueue)

	executor := libraryingest.NewExecutor(&phaseScanner{Scanner: scan}, &phaseMatcher{MatchWorker: matcher}, folders, skipped, nil, nil)
	executor.SetLocalSidecarChecker(service)
	executor.SetAvailabilityDetector(notifications.NewAvailabilityDetector(notifications.NewReleaseRepository(pool)))
	return executor, nil
}

// alwaysEnabled answers from memory, as the plugin service's cache does.
type alwaysEnabled struct{}

func (alwaysEnabled) IsInstallationEnabled(context.Context, int) (bool, error) { return true, nil }

// quietAfter is how long nothing may use the database before Silo counts as
// quiet, and quietLooks how often in a row that must be seen: on a starved
// machine the time alone can pass before work that was just started gets its
// turn. copiesStuckAfter is how long local artwork may wait while none is
// being copied before the wait gives up on it: a large first scan finds more
// images than Silo's backlog holds and leaves the rest to a scheduled task.
const (
	quietAfter       = 300 * time.Millisecond
	quietLooks       = 10
	copiesStuckAfter = 5 * time.Second
)

// waitQuiet waits for the work a scan leaves running: availability and the
// copies of local artwork. It returns when the last statement ended.
func (b *bench) waitQuiet(ctx context.Context) (time.Time, error) {
	looks := 0
	for {
		if err := ctx.Err(); err != nil {
			return time.Time{}, err
		}
		last := b.tracer.lastActivity()
		idle := time.Since(last)
		if looks++; b.pool.Stat().AcquiredConns() > 0 || idle < 10*time.Millisecond {
			looks = 0
		}
		if looks < quietLooks || idle < quietAfter {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		// What a prepared catalog left in the queue is nobody's work here. The
		// conditions fit Silo's indexes, because this check counts as part of the
		// pass: whatever a run queues is due after the run started.
		var copying, waiting bool
		if err := b.control.QueryRow(ctx, `SELECT `+ownStatement+`
				EXISTS (SELECT 1 FROM metadata_image_cache_jobs WHERE status = 'running' AND locked_at >= $1 AND source_path LIKE 'file://%'),
				EXISTS (SELECT 1 FROM metadata_image_cache_jobs WHERE status = 'queued' AND next_attempt_at >= $1 AND attempt_count = 0
					AND updated_at >= $1 AND source_path LIKE 'file://%')`,
			pgx.QueryExecModeExec, b.started).Scan(&copying, &waiting); err != nil {
			return time.Time{}, err
		}
		if !copying && (!waiting || idle >= copiesStuckAfter) {
			return last, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stubPlugins are the stub provider processes under the real plugin host.
type stubPlugins struct {
	host          *pluginhost.Host
	installations map[string]int
	asked         atomic.Int64 // calls of the harness itself, see ask
}

var stubProviders = []string{providerTMDB, providerTVDB}

func startStubPlugins(ctx context.Context, pool *pgxpool.Pool, workDir, catalogPath string, cfg PipelineConfig) (*stubPlugins, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// The plugin framework of the child process logs to its standard error.
	quiet := hclog.New(&hclog.LoggerOptions{Level: hclog.Error})
	p := &stubPlugins{host: pluginhost.NewHost(pluginhost.Config{Logger: quiet}), installations: make(map[string]int)}
	for _, slug := range stubProviders {
		manifest, err := loadStubManifest(slug)
		if err != nil {
			return nil, err
		}
		if p.installations[slug], err = installStub(ctx, pool, slug, manifest); err != nil {
			return nil, err
		}
		binary := filepath.Join(workDir, stubPluginPrefix+slug)
		if err := os.Symlink(self, binary); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		data, err := json.Marshal(stubConfig{Slug: slug, Catalog: catalogPath, Seed: cfg.Seed, Timing: cfg.Provider})
		if err != nil {
			return nil, err
		}
		value := new(structpb.Struct)
		if err := value.UnmarshalJSON(data); err != nil {
			return nil, err
		}
		if _, err := p.host.Start(ctx, pluginhost.StartRequest{
			InstallationID: p.installations[slug], BinaryPath: binary, Manifest: manifest,
			Config: []*pluginv1.ConfigEntry{{Key: stubConfigKey, Value: value}},
		}); err != nil {
			p.stop()
			return nil, fmt.Errorf("start the %s stub: %w", slug, err)
		}
	}
	return p, nil
}

func installStub(ctx context.Context, pool *pgxpool.Pool, slug string, manifest *pluginv1.PluginManifest) (id int, err error) {
	err = pool.QueryRow(ctx, `SELECT id FROM plugin_installations WHERE plugin_id = $1`, manifest.GetPluginId()).Scan(&id)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	err = pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path) VALUES ($1, $2, '/nonexistent') RETURNING id`,
		manifest.GetPluginId(), manifest.GetVersion()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("record the %s stub: %w", slug, err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
		VALUES ($1, 'metadata_provider.v1', $2, jsonb_build_object('display_name', $2::text))`, id, slug)
	return id, err
}

// MetadataProviderClient hands the metadata service the running plugin.
func (p *stubPlugins) MetadataProviderClient(_ context.Context, installationID int, capabilityID string) (*pluginhost.MetadataProviderClient, error) {
	client, err := p.host.Client(installationID)
	if err != nil {
		return nil, err
	}
	return client.MetadataProvider(capabilityID)
}

func (p *stubPlugins) stats(ctx context.Context) (stubStats, error) { return p.ask(ctx, "") }

// reload makes the plugins read a changed catalog.
func (p *stubPlugins) reload(ctx context.Context) error {
	_, err := p.ask(ctx, stubReload)
	return err
}

// forget empties the plugins' caches, as the hours between two scans do.
func (p *stubPlugins) forget(ctx context.Context) error {
	_, err := p.ask(ctx, stubForget)
	return err
}

func (p *stubPlugins) ask(ctx context.Context, what string) (stubStats, error) {
	var total stubStats
	for slug, id := range p.installations {
		client, err := p.MetadataProviderClient(ctx, id, slug)
		if err != nil {
			return total, err
		}
		p.asked.Add(1)
		answer, err := client.Search(ctx, &pluginv1.SearchMetadataRequest{ItemType: stubStatsType, Query: what})
		if err != nil {
			return total, fmt.Errorf("ask the %s stub: %w", slug, err)
		}
		var one stubStats
		if err := json.Unmarshal([]byte(answer.GetResults()[0].GetOverview()), &one); err != nil {
			return total, err
		}
		named := make(map[string]int64, len(one.Upstream))
		for kind, n := range one.Upstream {
			named[slug+" "+kind] = n
		}
		total.add(stubStats{Upstream: named, CPUMS: one.CPUMS})
	}
	return total, nil
}

func (p *stubPlugins) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = p.host.Shutdown(ctx)
}

// openServerPool opens the pool a server opens, with the harness's tracer beside
// the server's, which can also decide who gets a connection.
func openServerPool(ctx context.Context, dsn, name string, tracer *benchTracer) (*pgxpool.Pool, error) {
	server, err := database.NewPool(ctx, config.DatabaseConfig{URL: withDatabase(dsn, name), MaxConnections: serverMaxConns})
	if err != nil {
		return nil, err
	}
	defer server.Close()
	cfg := server.Config()
	// The server's comes last: it expects its own context back when a wait for a
	// connection ends.
	cfg.ConnConfig.Tracer = multitracer.New(tracer, cfg.ConnConfig.Tracer)
	return pgxpool.NewWithConfig(ctx, cfg)
}

// withDatabase points a connection string at another database.
func withDatabase(dsn, name string) string {
	if u, err := url.Parse(dsn); err == nil && u.Scheme != "" {
		u.Path = "/" + name
		// A name among the parameters would win over the path.
		params := u.Query()
		params.Del("dbname")
		params.Del("database")
		u.RawQuery = params.Encode()
		return u.String()
	}
	return dsn + " dbname=" + name
}

// openBenchPool opens a pool for the harness itself.
func openBenchPool(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error) {
	cfg = cfg.Copy()
	cfg.ConnConfig.RuntimeParams["jit"] = "off"
	cfg.ConnConfig.Tracer = nil
	cfg.ConnConfig.StatementCacheCapacity = serverStatementCache
	cfg.MaxConns = serverMaxConns
	cfg.MaxConnIdleTime = serverConnIdleTime
	cfg.HealthCheckPeriod = serverConnIdleTime
	return pgxpool.NewWithConfig(ctx, cfg)
}

const benchDBPrefix = "scanbench_"

// openMaintenance connects to the server's maintenance database, where
// databases are created and dropped. It also returns the parsed baseDSN.
func openMaintenance(ctx context.Context, baseDSN string) (*pgxpool.Config, *pgxpool.Pool, error) {
	if strings.TrimSpace(baseDSN) == "" {
		return nil, nil, errors.New("database URL is required (-db or SILO_BENCH_DATABASE_URL / SILO_TEST_DATABASE_URL)")
	}
	base, err := pgxpool.ParseConfig(baseDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("parse database URL: %w", err)
	}
	cfg := base.Copy()
	cfg.ConnConfig.Database = pgMaintenanceDB
	admin, err := openBenchPool(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("connect maintenance database: %w", err)
	}
	return base, admin, nil
}

// createBenchDB makes a database for one run, a copy of the migrated template
// or of the prepared catalog. A second server gets the first one's.
func createBenchDB(ctx context.Context, bench PipelineConfig) (_ *pgxpool.Config, drop func(), err error) {
	base, admin, err := openMaintenance(ctx, bench.DatabaseURL)
	if err != nil {
		return nil, nil, err
	}
	defer admin.Close()
	if bench.JoinDatabase != "" {
		cfg := base.Copy()
		cfg.ConnConfig.Database = bench.JoinDatabase
		return cfg, func() {}, nil
	}
	template := bench.FromDatabase
	if template == "" {
		if template, err = ensureTemplate(ctx, admin, base, bench.SharedMigrations); err != nil {
			return nil, nil, err
		}
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return nil, nil, err
	}
	name := benchDBPrefix + hex.EncodeToString(suffix)
	if err := copyDatabase(ctx, admin, name, template); err != nil {
		return nil, nil, err
	}
	drop = func() {
		if bench.KeepDB {
			fmt.Fprintf(os.Stderr, "kept database %s\n", name)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, admin, err := openMaintenance(ctx, bench.DatabaseURL)
		if err != nil {
			return
		}
		defer admin.Close()
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	}
	cfg := base.Copy()
	cfg.ConnConfig.Database = name
	if bench.FromDatabase != "" {
		// The prepared catalog may predate the code under test.
		if err := migrateBenchDB(ctx, cfg, migrations.FS); err != nil {
			drop()
			return nil, nil, err
		}
	}
	return cfg, drop, nil
}
