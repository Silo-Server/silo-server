package scanbench

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/migrations"
)

// Two builds with different migrations must not start from databases that were
// migrated separately. PostgreSQL lays out its own tables a little differently
// each time, and Silo has code that follows that layout: silo_rename_content_ids
// visits the columns it updates in no stated order. So both databases are
// copies of one ancestor, which holds the migrations the builds share, and
// each then gets the rest of its own.

const migrationsDir = "sql"

// BuildInfo describes a scanbench binary to the comparison that runs it.
type BuildInfo struct {
	Revision   string            `json:"revision"`
	Harness    string            `json:"harness"`
	Migrations map[string]string `json:"migrations"` // file name to content hash, see goMigration
}

// goMigration names a migration written in Go among the files. A binary tells
// only its version, so that has to do for the content.
const goMigration = "go/"

// ReadBuildInfo describes this binary.
func ReadBuildInfo() (*BuildInfo, error) {
	info := &BuildInfo{Revision: buildRevision, Harness: harnessID, Migrations: make(map[string]string)}
	files := make(map[string]bool) // the versions of the files
	entries, err := fs.ReadDir(migrations.FS, migrationsDir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		data, err := fs.ReadFile(migrations.FS, migrationsDir+"/"+entry.Name())
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		info.Migrations[entry.Name()] = hex.EncodeToString(sum[:8])
		version, _, _ := strings.Cut(entry.Name(), "_")
		files[strings.TrimLeft(version, "0")] = true
	}
	versions, err := database.MigrationVersions(migrations.FS, migrationsDir)
	for _, version := range versions {
		if text := strconv.FormatInt(version, 10); !files[text] {
			info.Migrations[goMigration+text] = "go"
		}
	}
	return info, err
}

// comparedBuilds are the two sides of a comparison, ready to run.
type comparedBuilds struct {
	base, head *BuildInfo
	shared     string // file that lists the migrations both have
}

func (b *comparedBuilds) String() string {
	return fmt.Sprintf("Base `%s`, head `%s`, harness `%s`.", b.base.Revision, b.head.Revision, b.base.Harness)
}

// prepareBuilds checks that both binaries hold the same harness and makes
// their databases from one ancestor. args may name the server with -db.
func prepareBuilds(ctx context.Context, base, head, dir string, args []string) (*comparedBuilds, error) {
	builds := &comparedBuilds{shared: filepath.Join(dir, "shared-migrations.txt")}
	for _, side := range []struct {
		binary string
		info   **BuildInfo
	}{{base, &builds.base}, {head, &builds.head}} {
		out, err := gentleCommand(ctx, side.binary, "version").Output()
		if err != nil {
			return nil, fmt.Errorf("ask %s for its version: %w", side.binary, err)
		}
		if err := json.Unmarshal(out, side.info); err != nil {
			return nil, err
		}
	}
	for _, build := range []*BuildInfo{builds.base, builds.head} {
		if build.Revision == "" || build.Harness == "" {
			return nil, errors.New("a binary doesn't say what it was built from: set buildRevision and harnessID as the README shows")
		}
	}
	if builds.base.Harness != builds.head.Harness {
		return nil, fmt.Errorf("the binaries hold different harnesses (%q and %q): build both with the same one", builds.base.Harness, builds.head.Harness)
	}
	shared := sharedMigrations(builds.base.Migrations, builds.head.Migrations)
	if err := os.WriteFile(builds.shared, []byte(strings.Join(shared, "\n")), 0o600); err != nil {
		return nil, err
	}
	var db []string
	if dsn, ok := forwardedFlag(args, "db"); ok {
		db = []string{"-db", dsn}
	}
	// A binary applies all its Go migrations whatever the list says. The first
	// one makes the database both share, so it must have none the other lacks.
	binaries := []string{base, head}
	if builds.base.ownGoMigrations(shared) {
		if builds.head.ownGoMigrations(shared) {
			return nil, errors.New("each build has a migration in Go that the other lacks: merge one into the other's revision first")
		}
		slices.Reverse(binaries)
	}
	for _, binary := range binaries {
		args := append([]string{"template", "-shared-migrations", builds.shared}, db...)
		if out, err := gentleCommand(ctx, binary, args...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("prepare the database of %s: %w\n%s", binary, err, lastLines(out, 5))
		}
	}
	return builds, nil
}

// ownGoMigrations reports whether the build has Go migrations that aren't shared.
func (b *BuildInfo) ownGoMigrations(shared []string) bool {
	for name := range b.Migrations {
		if strings.HasPrefix(name, goMigration) && !slices.Contains(shared, name) {
			return true
		}
	}
	return false
}

// forwardedFlag finds a flag in the arguments for the runs, in any form package
// flag accepts for one with a value. The last one counts, as it does there.
func forwardedFlag(args []string, name string) (value string, found bool) {
	for i, arg := range args {
		given, inline, hasInline := strings.Cut(arg, "=")
		if given != "-"+name && given != "--"+name {
			continue
		}
		if hasInline {
			value, found = inline, true
		} else if i+1 < len(args) {
			value, found = args[i+1], true
		}
	}
	return value, found
}

// sharedMigrations names what both builds have with the same content.
func sharedMigrations(a, b map[string]string) []string {
	var shared []string
	for name, hash := range a {
		if b[name] == hash {
			shared = append(shared, name)
		}
	}
	slices.Sort(shared)
	return shared
}

// PrepareTemplate migrates the databases the runs will copy.
func PrepareTemplate(ctx context.Context, baseDSN, sharedPath string) error {
	base, admin, err := openMaintenance(ctx, baseDSN)
	if err != nil {
		return err
	}
	defer admin.Close()
	_, err = ensureTemplate(ctx, admin, base, sharedPath)
	return err
}

// ensureTemplate returns the migrated database a run copies, and makes it
// first when it is missing. Migrating takes most of ten seconds.
func ensureTemplate(ctx context.Context, admin *pgxpool.Pool, base *pgxpool.Config, sharedPath string) (string, error) {
	info, err := ReadBuildInfo()
	if err != nil {
		return "", err
	}
	own := slices.Sorted(maps.Keys(info.Migrations))
	shared := own
	if sharedPath != "" {
		data, err := os.ReadFile(sharedPath) //nolint:gosec // Path given by the operator.
		if err != nil {
			return "", fmt.Errorf("read shared migrations: %w", err)
		}
		shared = strings.Fields(string(data))
	}
	name := func(files []string) string {
		hash := sha256.New()
		for _, file := range files {
			_, _ = fmt.Fprintln(hash, file, info.Migrations[file])
		}
		return hex.EncodeToString(hash.Sum(nil))[:12]
	}
	ancestor := benchDBPrefix + "template_" + name(shared)
	files, remove, err := migrationFiles(shared)
	if err != nil {
		return "", err
	}
	defer remove()
	if err := buildTemplate(ctx, admin, base, ancestor, "", files); err != nil {
		return "", err
	}
	if len(shared) == len(own) {
		return ancestor, nil
	}
	full := ancestor + "_" + name(own)
	return full, buildTemplate(ctx, admin, base, full, ancestor, migrations.FS)
}

// migrationFiles copies the named files into a directory of their own.
func migrationFiles(names []string) (files fs.FS, remove func(), err error) {
	dir, err := os.MkdirTemp("", "silo-scanbench-migrations-*")
	if err != nil {
		return nil, nil, err
	}
	remove = func() { _ = os.RemoveAll(dir) }
	err = os.Mkdir(filepath.Join(dir, migrationsDir), 0o750)
	for _, name := range names {
		if err != nil {
			break
		}
		if strings.HasPrefix(name, goMigration) {
			continue
		}
		var data []byte
		if data, err = fs.ReadFile(migrations.FS, migrationsDir+"/"+name); err == nil {
			err = os.WriteFile(filepath.Join(dir, migrationsDir, filepath.Base(name)), data, 0o600) //nolint:gosec // A file name of the embedded migrations.
		}
	}
	if err != nil {
		remove()
		return nil, nil, err
	}
	return os.DirFS(dir), remove, nil
}

// buildTemplate creates name unless it exists: from ancestor when that is set,
// then migrated with files.
func buildTemplate(ctx context.Context, admin *pgxpool.Pool, base *pgxpool.Config, name, ancestor string, files fs.FS) error {
	conn, err := admin.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	// Runs started together must not migrate the same template twice.
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", name); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock(hashtext($1))", name) }()
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil || exists {
		return err
	}
	building := name + "_new"
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{building}.Sanitize()+" WITH (FORCE)"); err != nil {
		return err
	}
	if ancestor == "" {
		_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{building}.Sanitize())
	} else {
		err = copyDatabase(ctx, admin, building, ancestor)
	}
	if err != nil {
		return err
	}
	cfg := base.Copy()
	cfg.ConnConfig.Database = building
	if err := migrateBenchDB(ctx, cfg, files); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{building}.Sanitize()+" RENAME TO "+pgx.Identifier{name}.Sanitize())
	return err
}

func copyDatabase(ctx context.Context, admin *pgxpool.Pool, name, template string) error {
	// Copying files instead of logging every page keeps a large catalog's
	// copy cheap, and instant where the file system can share blocks.
	_, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+" TEMPLATE "+pgx.Identifier{template}.Sanitize()+" STRATEGY FILE_COPY")
	if err != nil {
		return fmt.Errorf("copy database %s: %w", template, err)
	}
	return nil
}

func migrateBenchDB(ctx context.Context, cfg *pgxpool.Config, files fs.FS) error {
	pool, err := openBenchPool(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := database.MigrateOnly(ctx, pool, files, migrationsDir); err != nil {
		return fmt.Errorf("migrate %s: %w", cfg.ConnConfig.Database, err)
	}
	return nil
}

// renameKeepsRemovals reports what silo_rename_content_ids does to a removal
// that is waiting in the change queue under the old ID. Depending on how
// PostgreSQL laid out its own tables, the function renames the queue before it
// renames the title, and the removal keeps the old ID, or after it, and the
// removal then names the new ID of a title that is still there.
func renameKeepsRemovals(ctx context.Context, conn *pgx.Conn) (kept bool, err error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, tx.Rollback(context.WithoutCancel(ctx))) }()
	for _, sql := range []string{
		`INSERT INTO media_folders (id, type, name) OVERRIDING SYSTEM VALUE VALUES (2147480000, 'movies', 'scanbench probe')`,
		`INSERT INTO media_items (content_id, type, title, status) VALUES ('scanbench-old', 'movie', 'scanbench probe', 'matched')`,
		`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ('scanbench-old', 2147480000)`,
		`SELECT silo_rename_content_ids(ARRAY['scanbench-old'], ARRAY['scanbench-new'])`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return false, fmt.Errorf("probe the rename function: %w", err)
		}
	}
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_item_change_events
		WHERE library_id = 2147480000 AND change = 'removed' AND content_id = 'scanbench-old')`).Scan(&kept)
	return kept, err
}
