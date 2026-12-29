package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// PGLoader restores dumps with pg_restore and reads databases with pgx.
type PGLoader struct {
	Tools Tools
}

func (l PGLoader) Empty(ctx context.Context, dbURL string) (bool, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var relations int
	err = conn.QueryRow(ctx, `
		SELECT count(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp%'
		  AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')`).Scan(&relations)
	return relations == 0, err
}

// Load restores without owners or grants: the restoring role owns everything,
// which is the role Silo then connects as.
func (l PGLoader) Load(ctx context.Context, dbURL, dumpPath string) error {
	conn, err := newLibpqConn(dbURL)
	if err != nil {
		return err
	}
	defer conn.Close()
	list, err := l.restoreList(ctx, dbURL, dumpPath)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(list) }()
	cmd := exec.CommandContext(ctx, l.Tools.PgRestore, "--exit-on-error", "--no-owner", "--no-privileges", "--no-password", "--use-list="+list, "--dbname="+conn.Conn, dumpPath) //nolint:gosec // G204: the discovered pg_restore with arguments built here, no shell
	cmd.Env = append(os.Environ(), conn.Env...)
	stderr := &limitedBuffer{limit: stderrLimit}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_restore failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// The optional query statistics extension stores no Silo data. As in
// migration 20261031032133, leave its installation to the operator when
// the restoring role cannot create it.
const queryStatsExtension = "pg_stat_statements"

// restoreList writes the dump's table of contents, less the comments on
// extensions, to a new file for pg_restore --use-list, and returns its
// path. Only an extension's owner may comment on it, so a role that is not
// a superuser loads a dump into a database where a superuser created the
// extensions only without them; nothing reads them.
func (l PGLoader) restoreList(ctx context.Context, dbURL, dumpPath string) (string, error) {
	toc, err := l.toc(ctx, dumpPath)
	if err != nil {
		return "", err
	}
	skipStats := false
	if strings.Contains(toc, " EXTENSION - "+queryStatsExtension) {
		super, err := l.Superuser(ctx, dbURL)
		if err != nil {
			return "", err
		}
		skipStats = !super
	}
	f, err := os.CreateTemp("", "silo-restore-list-*")
	if err != nil {
		return "", err
	}
	var kept strings.Builder
	for line := range strings.Lines(toc) {
		if strings.Contains(line, " COMMENT - EXTENSION ") || (skipStats && extensionName(line) == queryStatsExtension) {
			continue
		}
		kept.WriteString(line)
	}
	_, err = f.WriteString(kept.String())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// toc is the dump's table of contents (pg_restore --list).
func (l PGLoader) toc(ctx context.Context, dumpPath string) (string, error) {
	cmd := exec.CommandContext(ctx, l.Tools.PgRestore, "--list", dumpPath) //nolint:gosec // G204: the discovered pg_restore with arguments built here, no shell
	stderr := &limitedBuffer{limit: stderrLimit}
	cmd.Stderr = stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("pg_restore --list failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// extensionName reads an EXTENSION entry from pg_restore --list.
func extensionName(line string) string {
	fields := strings.Fields(line)
	if len(fields) >= 6 && fields[3] == "EXTENSION" && fields[4] == "-" && strings.HasSuffix(fields[0], ";") {
		return fields[5]
	}
	return ""
}

// Extensions lists the extensions the dump creates: its "EXTENSION - <name>"
// entries.
func (l PGLoader) Extensions(ctx context.Context, dumpPath string) ([]string, error) {
	toc, err := l.toc(ctx, dumpPath)
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.Lines(toc) {
		if name := extensionName(line); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// ErrExtensionNeedsSuperuser refuses a swap whose role cannot create an
// extension the backup needs in the new database.
var ErrExtensionNeedsSuperuser = errors.New("the database role cannot create an extension the backup needs")

func (c *PGControl) CheckExtensions(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	var super bool
	if err := c.Conn.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		return err
	}
	rows, err := c.Conn.Query(ctx, `
		SELECT n.name, a.name IS NOT NULL, coalesce(v.trusted, false)
		FROM unnest($1::text[]) AS n(name)
		LEFT JOIN pg_available_extensions a ON a.name = n.name
		LEFT JOIN pg_available_extension_versions v ON v.name = a.name AND v.version = a.default_version
		ORDER BY n.name`, names)
	if err != nil {
		return err
	}
	type extension struct {
		name             string
		available, trust bool
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (extension, error) {
		var e extension
		return e, row.Scan(&e.name, &e.available, &e.trust)
	})
	if err != nil {
		return err
	}
	var missing, untrusted []string
	for _, e := range found {
		switch {
		case !super && e.name == queryStatsExtension:
			continue
		case !e.available:
			missing = append(missing, e.name)
		case !e.trust && !super:
			untrusted = append(untrusted, e.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the backup needs the PostgreSQL extensions %s, which this PostgreSQL server does not have; install them first", strings.Join(missing, ", "))
	}
	if len(untrusted) > 0 {
		return fmt.Errorf("%w: the restored database is new, and only a superuser can create %s in it. "+
			"Run the restore with a DATABASE_URL role that is a superuser, or use separate mode (--into) into a database where a superuser created them",
			ErrExtensionNeedsSuperuser, strings.Join(untrusted, ", "))
	}
	return nil
}

func (l PGLoader) Superuser(ctx context.Context, dbURL string) (bool, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var super bool
	err = conn.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super)
	return super, err
}

func (l PGLoader) ServerID(ctx context.Context, dbURL string) (string, error) {
	rows, err := readSettingsAt(ctx, dbURL, []string{serveridentity.Key})
	if err != nil {
		return "", err
	}
	return rows[serveridentity.Key], nil
}

func (l PGLoader) HasAccounts(ctx context.Context, dbURL string) (bool, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var table bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.users') IS NOT NULL`).Scan(&table); err != nil || !table {
		return false, err
	}
	var has bool
	err = conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.users)`).Scan(&has)
	return has, err
}

func (l PGLoader) Inspect(ctx context.Context, dbURL string) (Inspection, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return Inspection{}, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var in Inspection
	if in.GooseVersion, in.Applied, err = appliedMigrations(ctx, conn); err != nil {
		return Inspection{}, err
	}
	in.Tables, err = tableInventory(ctx, conn)
	return in, err
}

// backupBucketSettingPrefix names the dedicated backup bucket's settings.
const backupBucketSettingPrefix = "backup.s3."

func (l PGLoader) UnbindStorage(ctx context.Context, dbURL string) error {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	_, err = conn.Exec(ctx, `DELETE FROM server_settings WHERE key = ANY($1) OR starts_with(key, $2)`,
		[]string{blobstore.IdentitySettingKey, blobstore.OperationalIdentitySettingKey, config.BackupDestinationSettingKey}, backupBucketSettingPrefix)
	return err
}

func (l PGLoader) ClearUnreadableSettings(ctx context.Context, dbURL string, cipher *secret.Cipher) ([]string, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	rows, err := conn.Query(ctx, `SELECT key, value FROM server_settings ORDER BY key`)
	if err != nil {
		return nil, err
	}
	var unreadable []string
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			rows.Close()
			return nil, err
		}
		if !secret.IsEncrypted(value) {
			continue
		}
		if cipher != nil {
			if _, err := cipher.Decrypt(value, secret.SettingsAAD(key)); err == nil {
				continue
			}
		}
		unreadable = append(unreadable, key)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(unreadable) == 0 {
		return nil, err
	}
	if _, err := conn.Exec(ctx, `DELETE FROM server_settings WHERE key = ANY($1)`, unreadable); err != nil {
		return nil, err
	}
	return unreadable, nil
}

func (l PGLoader) DropSubtitles(ctx context.Context, dbURL string, exists func(context.Context, string) (bool, error)) (int, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	rows, err := conn.Query(ctx, `SELECT id, s3_key FROM downloaded_subtitles WHERE provider <> $1`, subtitles.ProviderUpload)
	if err != nil {
		return 0, err
	}
	type row struct {
		id  int
		key string
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var out row
		return out, r.Scan(&out.id, &out.key)
	})
	if err != nil {
		return 0, err
	}
	var gone []int
	for _, r := range all {
		if exists != nil {
			present, err := exists(ctx, r.key)
			if err != nil {
				return 0, fmt.Errorf("checking %s: %w", r.key, err)
			}
			if present {
				continue
			}
		}
		gone = append(gone, r.id)
	}
	if len(gone) == 0 {
		return 0, nil
	}
	tag, err := conn.Exec(ctx, `DELETE FROM downloaded_subtitles WHERE id = ANY($1)`, gone)
	return int(tag.RowsAffected()), err
}

// PGControl is the swap's control connection to the maintenance database.
type PGControl struct {
	Conn *pgx.Conn
	// Like is the database whose encoding and locale a created
	// database copies, so the restored catalog sorts as the live one did.
	Like string
	// own is the application name of the restore's own connections, which
	// OtherConnections does not count.
	own string
}

// maintenanceDatabases are the databases the control connection may use,
// in order: never the live one, which the swap renames and closes.
var maintenanceDatabases = []string{maintenancePostgres, "template1"}

// maintenancePostgres is the default maintenance database.
const maintenancePostgres = "postgres"

// ConnectControl opens the control connection to a maintenance database of
// the server databaseURL points at: the first of maintenanceDatabases that
// is not the live database and that the role can connect to. A swap renames
// the live database, which PostgreSQL refuses while this session is on it.
func ConnectControl(ctx context.Context, databaseURL string) (*PGControl, error) {
	live, err := databaseName(databaseURL)
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, name := range maintenanceDatabases {
		if name == live {
			continue
		}
		maintenance, err := WithDatabase(databaseURL, name)
		if err != nil {
			return nil, err
		}
		conn, err := pgx.Connect(ctx, maintenance)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
			continue
		}
		var on string
		if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&on); err != nil || on == live {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("the control connection reached %q, the live database: %w", on, err)
		}
		own, err := ownApplicationName()
		if err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, err
		}
		return &PGControl{Conn: conn, Like: live, own: own}, nil
	}
	return nil, fmt.Errorf("a replace needs a maintenance database other than the live one (%s) that the role can connect to; "+
		"grant it CONNECT on one, or use separate mode (--into): %w", strings.Join(maintenanceDatabases, " or "), errors.Join(failures...))
}

// ownApplicationName names one restore's connections. The random part keeps
// another command's connections, a second restore's included, counted.
func ownApplicationName() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("naming the restore's connections: %w", err)
	}
	return "silo-restore-" + hex.EncodeToString(b[:]), nil
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

func (c *PGControl) OID(ctx context.Context, name string) (uint32, bool, error) {
	var oid uint32
	err := c.Conn.QueryRow(ctx, `SELECT oid FROM pg_database WHERE datname = $1`, name).Scan(&oid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return oid, err == nil, err
}

func (c *PGControl) NameOf(ctx context.Context, oid uint32) (string, bool, error) {
	var name string
	err := c.Conn.QueryRow(ctx, `SELECT datname FROM pg_database WHERE oid = $1`, oid).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return name, err == nil, err
}

// OtherConnections counts the sessions on name that are neither this
// command's control session, nor a connection the restore opened itself, nor
// an autovacuum worker.
//
// The restore reads and writes the live database over short connections of
// its own, and the server lists a closed connection's backend in
// pg_stat_activity until that backend has exited. Counted, one of those
// refused a restore of a database nothing else was using. They carry the
// restore's application name (OwnApplicationName), as do the parallel
// workers of their queries, so they are left out by name, without waiting
// for them to go: every other session is counted the moment it is seen.
//
// Every other backend on the database can write to it, or belongs to a
// client that can: a client, a parallel worker, a logical replication
// worker, an extension's background worker, a walsender in database mode.
// An autovacuum worker connects on its own and writes only what vacuuming
// and analyzing keep, which the restored database rebuilds.
//
// A role without pg_read_all_stats sees another role's session with its
// backend type NULL, and a restore may run as such a role (CheckPrivileges
// asks only for CREATEDB and ownership), so a NULL type is counted. Postgres
// 18 shows such a role the application name; the query still treats a NULL
// name as another client's.
func (c *PGControl) OtherConnections(ctx context.Context, name string) (int, error) {
	var n int
	err := c.Conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = $1 AND pid <> pg_backend_pid()
			AND backend_type IS DISTINCT FROM 'autovacuum worker'
			AND ($2 = '' OR application_name IS DISTINCT FROM $2)`, name, c.own).Scan(&n)
	return n, err
}

// OwnApplicationName is the application name the restore gives its own
// connections to the live database, unique to this control connection.
func (c *PGControl) OwnApplicationName() string { return c.own }

// CheckPrivileges: renaming needs CREATEDB and ownership, and ALLOW_CONNECTIONS
// needs ownership; a superuser has both.
func (c *PGControl) CheckPrivileges(ctx context.Context, live string) error {
	var super, createdb, owner bool
	err := c.Conn.QueryRow(ctx, `
		SELECT r.rolsuper, r.rolcreatedb, pg_has_role(current_user, d.datdba, 'USAGE')
		FROM pg_roles r, pg_database d
		WHERE r.rolname = current_user AND d.datname = $1`, live).Scan(&super, &createdb, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("database %s does not exist", live)
	}
	if err != nil {
		return err
	}
	if super || (createdb && owner) {
		return nil
	}
	return fmt.Errorf("the database role needs CREATEDB and ownership of %s to swap it", live)
}

func (c *PGControl) Create(ctx context.Context, name string) error {
	want, err := c.locale(ctx, c.Like)
	if err != nil {
		return fmt.Errorf("reading %s's locale: %w", c.Like, err)
	}
	sql := "CREATE DATABASE " + ident(name) + " TEMPLATE template0 ENCODING " + quoteLiteral(want.encoding) +
		" LC_COLLATE " + quoteLiteral(want.collate) + " LC_CTYPE " + quoteLiteral(want.ctype)
	switch want.provider {
	case "c":
		sql += " LOCALE_PROVIDER libc"
	case "i":
		sql += " LOCALE_PROVIDER icu ICU_LOCALE " + quoteLiteral(want.locale)
		if want.icuRules != "" {
			sql += " ICU_RULES " + quoteLiteral(want.icuRules)
		}
	case "b":
		sql += " LOCALE_PROVIDER builtin BUILTIN_LOCALE " + quoteLiteral(want.locale)
	default:
		return fmt.Errorf("%s uses locale provider %q, which a restore cannot copy", c.Like, want.provider)
	}
	if _, err := c.Conn.Exec(ctx, sql); err != nil {
		return err
	}
	// Sorting and case rules (citext logins, names) must match the live
	// database's, or the swap would change them.
	got, err := c.locale(ctx, name)
	if err != nil {
		return fmt.Errorf("reading %s's locale: %w", name, err)
	}
	if got != want {
		return fmt.Errorf("%s was created with locale %+v, not %s's %+v", name, got, c.Like, want)
	}
	return nil
}

// dbLocale is what decides a database's text sorting and case rules.
type dbLocale struct {
	encoding, collate, ctype, provider, locale, icuRules string
}

// locale reads a database's locale. The ICU or builtin locale column is
// datlocale from PostgreSQL 17 and daticulocale before, read by name.
func (c *PGControl) locale(ctx context.Context, name string) (dbLocale, error) {
	var l dbLocale
	err := c.Conn.QueryRow(ctx, `SELECT pg_encoding_to_char(d.encoding), d.datcollate, d.datctype, d.datlocprovider::text,
			COALESCE(to_jsonb(d)->>'datlocale', to_jsonb(d)->>'daticulocale', ''), COALESCE(to_jsonb(d)->>'daticurules', '')
		FROM pg_database d WHERE d.datname = $1`, name).Scan(&l.encoding, &l.collate, &l.ctype, &l.provider, &l.locale, &l.icuRules)
	return l, err
}

func (c *PGControl) Drop(ctx context.Context, name string) error {
	_, err := c.Conn.Exec(ctx, "DROP DATABASE IF EXISTS "+ident(name)+" WITH (FORCE)")
	return err
}

func (c *PGControl) Rename(ctx context.Context, from, to string) error {
	_, err := c.Conn.Exec(ctx, "ALTER DATABASE "+ident(from)+" RENAME TO "+ident(to))
	return err
}

func (c *PGControl) AllowConnections(ctx context.Context, name string, allow bool) error {
	_, err := c.Conn.Exec(ctx, "ALTER DATABASE "+ident(name)+" WITH ALLOW_CONNECTIONS "+strconv.FormatBool(allow))
	return err
}

func (c *PGControl) Terminate(ctx context.Context, name string) error {
	_, err := c.Conn.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
	return err
}

// restoreLockClass is the first key of the full-restore lock, "SRST": a
// two-key advisory lock never collides with the subsystem's one-key lock
// (SubsystemLockKey). The second key is the live database's name, hashed.
const restoreLockClass = 0x53525354

// LockRestore takes a session advisory lock on the control connection, held
// until unlock or until the connection closes, so a restore that dies
// releases it. Both restores reach the same maintenance database, which
// scopes advisory locks.
func (c *PGControl) LockRestore(ctx context.Context, live string) (func(context.Context), error) {
	var acquired bool
	if err := c.Conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, hashtext($2))`, int32(restoreLockClass), live).Scan(&acquired); err != nil {
		return nil, fmt.Errorf("taking the restore lock: %w", err)
	}
	if !acquired {
		var holder string
		_ = c.Conn.QueryRow(ctx, `
			SELECT format('process %s, %s, since %s', a.pid, coalesce(nullif(a.application_name, ''), 'no application name'), a.backend_start)
			FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 2 AND l.classid = $1::int4::oid AND l.objid = hashtext($2)::oid
			LIMIT 1`, int32(restoreLockClass), live).Scan(&holder)
		if holder == "" {
			holder = "holder unknown"
		}
		return nil, fmt.Errorf("%w (%s): wait for it to finish, or for the other command to exit, and run this again", ErrRestoreRunning, holder)
	}
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = c.Conn.Exec(ctx, `SELECT pg_advisory_unlock($1, hashtext($2))`, int32(restoreLockClass), live)
	}, nil
}

func (c *PGControl) Close(ctx context.Context) error { return c.Conn.Close(ctx) }

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
