package handlers

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Changing Redis asks for confirmation only while another server or a proxy
// runs, never on a single server or for one that was retired.
func TestRedisPeersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Temporary tables on one connection hide rows other tests left behind.
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TEMP TABLE node_heartbeats (LIKE public.node_heartbeats INCLUDING DEFAULTS)`)
	exec(`CREATE TEMP TABLE stream_nodes (LIKE public.stream_nodes INCLUDING DEFAULTS)`)

	const (
		heartbeat = `INSERT INTO node_heartbeats (node_id, node_type, node_url, updated_at) VALUES `
		node      = `INSERT INTO stream_nodes (id, name, type, url, healthy, last_health_check) VALUES `
	)
	for _, tt := range []struct {
		name, row        string
		servers, proxies bool
	}{
		{name: "single server"},
		{name: "another server", row: heartbeat + `('peer', 'api', '', now())`, servers: true},
		{name: "retired server", row: heartbeat + `('peer', 'api', '', now() - interval '3 minutes')`},
		{name: "proxy", row: node + `(1, 'n', 'proxy', '', true, now())`, proxies: true},
		{name: "unreachable proxy", row: node + `(1, 'n', 'proxy', '', false, now())`},
		{name: "retired proxy", row: node + `(1, 'n', 'proxy', '', true, now() - interval '3 minutes')`},
		{name: "transcode node", row: node + `(1, 'n', 'transcode', '', true, now())`},
	} {
		exec(`TRUNCATE pg_temp.node_heartbeats, pg_temp.stream_nodes`)
		exec(heartbeat + `('self', 'api', '', now())`)
		if tt.row != "" {
			exec(tt.row)
		}
		servers, proxies, err := RedisPeers(t.Context(), pool, "self")
		if err != nil || servers != tt.servers || proxies != tt.proxies {
			t.Errorf("%s: servers = %v, proxies = %v, %v; want %v, %v", tt.name, servers, proxies, err, tt.servers, tt.proxies)
		}
	}
}
