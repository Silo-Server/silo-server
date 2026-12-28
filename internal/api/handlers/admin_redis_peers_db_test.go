package handlers

import (
	"os"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
)

// Turning Redis off warns only when another server or node reported recently,
// and a Redis outage neither hides a peer PostgreSQL knows nor passes for a
// single server.
func TestRedisPeerCheckDB(t *testing.T) {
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
	exec := func(t *testing.T, sql string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(t, `CREATE TEMP TABLE node_heartbeats (LIKE public.node_heartbeats INCLUDING DEFAULTS)`)
	exec(t, `CREATE TEMP TABLE stream_nodes (LIKE public.stream_nodes INCLUDING DEFAULTS)`)

	const (
		self      = `INSERT INTO node_heartbeats (node_id, node_type, node_url, updated_at) VALUES ('self', 'api', '', now())`
		peer      = `INSERT INTO node_heartbeats (node_id, node_type, node_url, updated_at) VALUES ('peer', 'api', '', now())`
		stalePeer = `INSERT INTO node_heartbeats (node_id, node_type, node_url, updated_at) VALUES ('peer', 'api', '', now() - interval '3 minutes')`
		node      = `INSERT INTO stream_nodes (id, name, type, url, healthy, last_health_check) VALUES (1, 'n', 'transcode', 'http://node.invalid', true, now())`
		staleNode = `INSERT INTO stream_nodes (id, name, type, url, healthy, last_health_check) VALUES (1, 'n', 'transcode', 'http://node.invalid', true, now() - interval '3 minutes')`
		downNode  = `INSERT INTO stream_nodes (id, name, type, url, healthy, last_health_check) VALUES (1, 'n', 'transcode', 'http://node.invalid', false, now())`
	)
	for _, tt := range []struct {
		name      string
		rows      []string
		sameName  bool // another process runs under this server's node name
		redisDown bool
		want      bool
		wantErr   bool
	}{
		{name: "single server", rows: []string{self}},
		{name: "another server", rows: []string{self, peer}, want: true},
		{name: "another server while Redis is down", rows: []string{self, peer}, redisDown: true, want: true},
		{name: "retired server and node", rows: []string{self, stalePeer, staleNode}},
		{name: "healthy stream node", rows: []string{self, node}, want: true},
		{name: "unreachable stream node", rows: []string{self, downNode}},
		{name: "second process with the same name", rows: []string{self}, sameName: true, want: true},
		{name: "no known peer while Redis is down", rows: []string{self}, redisDown: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exec(t, `TRUNCATE pg_temp.node_heartbeats, pg_temp.stream_nodes`)
			for _, row := range tt.rows {
				exec(t, row)
			}
			mr := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
			t.Cleanup(func() { _ = client.Close() })
			if tt.sameName {
				if err := cache.NewAPIReplicaPresence(client, "self").Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if tt.redisDown {
				mr.Close()
			}
			got, err := RedisPeerCheck(pool, "self", cache.NewAPIReplicaPresence(client, "self"), false)(t.Context())
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("peers = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
