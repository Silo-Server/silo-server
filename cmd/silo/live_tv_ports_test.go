package main

import (
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

func TestLiveTVReservesConfiguredServicePorts(t *testing.T) {
	cfg := &config.Config{}
	cfg.Server.Listen = ":18101"
	cfg.JellyfinCompat.Listen = ":18102"
	cfg.AudiobookshelfCompat.Listen = ":18103"
	cfg.Redis.URL = "cache.example:18104"
	t.Setenv(metricsListenEnv, ":18105")
	db := &pgx.ConnConfig{}
	db.Port = 18106
	reserveLiveTVPorts(t.Context(), cfg, db, "http://search.example:18107")
	for _, port := range []string{"18101", "18102", "18103", "18104", "18105", "18106", "18107", "18108"} {
		u := &url.URL{Scheme: "http", Host: "source.example:" + port}
		policy := livetv.AddressPolicy{AllowPrivate: true}.ForSource(u)
		if policy.PermitsLocal(u.Hostname(), port) != (port == "18108") {
			t.Errorf("wrong same-host decision for port %s", port)
		}
	}
}
