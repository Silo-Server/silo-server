package backup

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// No secret reaches pg_dump's command line, where ps shows it: the
// password and an sslpassword are taken out, and pgx-only parameters, which
// libpq rejects, are dropped.
func TestLibpqTargetKeepsSecretsOffTheCommandLine(t *testing.T) {
	cases := []struct {
		name, in, dbname string
		conn             string
		secrets          map[string]string
	}{
		{
			name: "url", in: "postgres://silo:s%40cret@db:5432/silo?sslmode=disable&pool_max_conns=4",
			conn: "postgres://silo@db:5432/silo?sslmode=disable", secrets: map[string]string{"password": "s@cret"},
		},
		{
			name: "url query password", in: "postgres://silo@db/silo?password=pw",
			conn: "postgres://silo@db/silo", secrets: map[string]string{"password": "pw"},
		},
		{
			name: "url sslpassword", in: "postgres://silo@db/silo?sslkey=/k.pem&sslpassword=pass",
			conn: "postgres://silo@db/silo?service=silo-backup&sslkey=%2Fk.pem", secrets: map[string]string{"sslpassword": "pass"},
		},
		{
			name: "key value with substituted database", in: "host=db user=silo password=pw dbname=silo pool_max_conns=4", dbname: "silo_restore",
			conn: "host='db' user='silo' dbname='silo_restore'", secrets: map[string]string{"password": "pw"},
		},
		{
			name: "key value spaced and escaped", in: `host = db  user=si\ lo password = 'p w'`,
			conn: "host='db' user='si lo'", secrets: map[string]string{"password": "p w"},
		},
		{
			name: "key value quoted password", in: `password='a \'b\\ c' host=db`,
			conn: "host='db'", secrets: map[string]string{"password": `a 'b\ c`},
		},
		{
			name: "key value sslpassword", in: "host=db sslpassword='x y'",
			conn: "host='db' service='silo-backup'", secrets: map[string]string{"sslpassword": "x y"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, secrets, err := libpqTarget(tc.in, tc.dbname)
			if err != nil {
				t.Fatalf("libpqTarget: %v", err)
			}
			if conn != tc.conn || !maps.Equal(secrets, tc.secrets) {
				t.Errorf("libpqTarget = %q, %v; want %q, %v", conn, secrets, tc.conn, tc.secrets)
			}
		})
	}
	for _, bad := range []string{"host=db password='unterminated", "host", "=db", "host=db sslinline=true sslkey=PEM",
		"postgres://db/silo?sslinline=true"} {
		if _, _, err := libpqTarget(bad, ""); err == nil {
			t.Errorf("libpqTarget(%q) accepted a connection string it cannot pass on safely", bad)
		}
	}
}

// An sslpassword reaches pg_dump through a service file only this user can
// read, removed when the command is done.
func TestLibpqConnPassesTheSSLPasswordInAFile(t *testing.T) {
	conn, err := newLibpqConn("postgres://silo:pw@db/silo?sslpassword=key%20pass")
	if err != nil {
		t.Fatal(err)
	}
	var file string
	for _, kv := range conn.Env {
		if v, ok := strings.CutPrefix(kv, "PGSERVICEFILE="); ok {
			file = v
		}
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 || !slices.Contains(conn.Env, "PGPASSWORD=pw") || strings.Contains(conn.Conn, "pass") {
		t.Fatalf("conn %q env %q, file %v (%v); want the password in PGPASSWORD and the sslpassword in a private file", conn.Conn, conn.Env, info, err)
	}
	if data, _ := os.ReadFile(file); string(data) != "[silo-backup]\nsslpassword=key pass\n" {
		t.Fatalf("service file = %q", data)
	}
	conn.Close()
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("service file left after Close: %v", err)
	}
	if _, err := newLibpqConn("postgres://db/silo?sslpassword=a%0Ab"); err == nil {
		t.Fatal("an sslpassword with a line break was accepted")
	}
}

// TestWithDatabase: a URL derived for another database names only that
// database, however the original named its own, and the name read back is
// the one libpq and pgx connect to. A connection service is refused.
func TestWithDatabase(t *testing.T) {
	cases := []struct {
		name, in, live, out string
	}{
		{name: "path", in: "postgres://silo@db/live?sslmode=disable", live: "live",
			out: "postgres://silo@db/other?sslmode=disable"},
		{name: "query", in: "postgres://silo@db?dbname=live", live: "live", out: "postgres://silo@db/other"},
		{name: "options and literal plus", in: "postgres://silo@db?dbname=live+one&options=-c%20jit%3Don&application_name=a+b", live: "live+one",
			out: "postgres://silo@db/other?application_name=a%2Bb&options=-c%20jit%3Don"},
		{name: "query overrides path", in: "postgres://silo@db/path?dbname=live&host=db2", live: "live",
			out: "postgres://silo@db/other?host=db2"},
		{name: "key value", in: "host=db dbname=first dbname='live one'", live: "live one",
			out: "host='db' dbname='other'"},
		{name: "key value without database", in: "host=db", out: "host='db' dbname='other'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if live, err := databaseName(tc.in); tc.live != "" && (err != nil || live != tc.live) {
				t.Errorf("databaseName = %q, %v; want %q", live, err, tc.live)
			}
			out, err := WithDatabase(tc.in, "other")
			if err != nil || out != tc.out {
				t.Fatalf("WithDatabase = %q, %v; want %q", out, err, tc.out)
			}
			if name, err := databaseName(out); err != nil || name != "other" {
				t.Errorf("databaseName of the result = %q, %v; want other", name, err)
			}
		})
	}
	for _, bad := range []string{"postgres://silo@db/live?service=prod", "postgres:///?servicefile=/etc/pg_service.conf",
		"service=prod dbname=live", "postgres://silo@db/a?dbname=b&dbname=c"} {
		if _, err := databaseName(bad); err == nil {
			t.Errorf("databaseName(%q) accepted it", bad)
		}
	}
	for _, bad := range []string{"postgres://silo@db/live?service=prod", "service=prod dbname=live"} {
		if _, err := WithDatabase(bad, "other"); err == nil || !strings.Contains(err.Error(), "service") {
			t.Errorf("WithDatabase(%q) = %v, want a refusal naming the service", bad, err)
		}
	}
}

// TestCheckSeparateTargets: a separate restore writes only into a new or
// empty directory that is not the live server's storage, and never into
// the live database, however its URL is written.
func TestCheckSeparateTargets(t *testing.T) {
	empty, full, live := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "kept.webp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(live, link); err != nil {
		t.Fatal(err)
	}
	const liveURL = "postgres://silo@db:5432/silo"
	cases := []struct {
		name string
		opts SeparateOptions
		want string
	}{
		{name: "new directory", opts: SeparateOptions{Into: "postgres://silo@db/copy", BlobsInto: filepath.Join(empty, "new")}},
		{name: "empty directory", opts: SeparateOptions{Into: "postgres://silo@db/copy", BlobsInto: empty, LiveURL: liveURL}},
		{name: "directory with files", opts: SeparateOptions{Into: "postgres://silo@db/copy", BlobsInto: full}, want: "not empty"},
		{name: "live storage through a link", opts: SeparateOptions{Into: "postgres://silo@db/copy", BlobsInto: link, LiveBlobRoots: []string{live}},
			want: "own file storage"},
		{name: "live database", opts: SeparateOptions{Into: "host=db port=5432 user=silo dbname=silo", DatabaseOnly: true, LiveURL: liveURL},
			want: "own database"},
		{name: "live database by query", opts: SeparateOptions{Into: "postgres://silo@db/other?dbname=silo", DatabaseOnly: true, LiveURL: liveURL},
			want: "own database"},
		{name: "database only skips files", opts: SeparateOptions{Into: "postgres://silo@db/copy", BlobsInto: full, DatabaseOnly: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSeparateTargets(t.Context(), tc.opts)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("checkSeparateTargets = %v, want %q", err, tc.want)
			}
		})
	}
}

// Each server gets its own major's programs, or the oldest newer ones: a
// newer pg_dump's archive may not restore into an older server.
func TestFindToolsSuitsTheServer(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	libDirs := t.TempDir()
	for _, major := range []string{"18", "19"} {
		bin := filepath.Join(libDirs, major, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, program := range []string{"pg_dump", "pg_restore"} {
			script := "#!/bin/sh\necho '" + program + " (PostgreSQL) " + major + ".0'\n"
			if err := os.WriteFile(filepath.Join(bin, program), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	for server, want := range map[int]int{0: 19, 17: 18, 18: 18, 19: 19, 20: 19} {
		tools, err := findToolsIn(t.Context(), libDirs, server)
		if err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(libDirs, strconv.Itoa(want), "bin")
		if tools.Major != want || tools.PgDump != filepath.Join(bin, "pg_dump") || tools.PgRestore != filepath.Join(bin, "pg_restore") {
			t.Errorf("server %d got %+v, want major %d", server, tools, want)
		}
	}
}

func TestRestoreToolsMajor(t *testing.T) {
	for _, c := range []struct {
		dumped         string
		target, choose int
	}{
		{"pg_dump (PostgreSQL) 18.7", 18, 18},
		{"pg_dump (PostgreSQL) 18.7", 19, 19},
		{"pg_dump (PostgreSQL) 19.0", 18, 19},
		{"pg_dump (PostgreSQL) 18.7", 0, 18},
		{"", 18, 18},
	} {
		if got := RestoreToolsMajor(&Manifest{PgDumpVersion: c.dumped}, c.target); got != c.choose {
			t.Errorf("dump by %q into server %d: looks for %d, want %d", c.dumped, c.target, got, c.choose)
		}
	}
}

// An interrupted discovery can find only programs too old for the server; the
// next backup must look again rather than fail until a restart.
func TestServiceFindToolsLooksAgainAfterOldPrograms(t *testing.T) {
	found := 18
	svc := &Service{opts: Options{FindTools: func(context.Context, int) (Tools, error) {
		return Tools{PgDump: "pg_dump", Major: found}, nil
	}}}
	if tools, err := svc.findTools(t.Context(), 19); err != nil || tools.Major != 18 {
		t.Fatalf("first discovery got %d, %v", tools.Major, err)
	}
	found = 19
	if tools, err := svc.findTools(t.Context(), 19); err != nil || tools.Major != 19 {
		t.Fatalf("second discovery got %d, %v; want 19", tools.Major, err)
	}
}

// A database server upgraded while Silo runs gets the programs for its new
// major, not the ones cached for the old.
func TestServiceFindToolsFollowsTheServer(t *testing.T) {
	svc := &Service{opts: Options{FindTools: func(_ context.Context, major int) (Tools, error) {
		return Tools{PgDump: "pg_dump", Major: major}, nil
	}}}
	for _, major := range []int{18, 19, 18} {
		if tools, err := svc.findTools(t.Context(), major); err != nil || tools.Major != major {
			t.Fatalf("server %d got %d, %v", major, tools.Major, err)
		}
	}
}
