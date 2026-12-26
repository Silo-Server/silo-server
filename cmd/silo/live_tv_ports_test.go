package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tcpcongestion"
)

func TestLiveTVReservesConfiguredServicePorts(t *testing.T) {
	cfg := &config.Config{}
	cfg.Server.Listen = ":18101"
	cfg.JellyfinCompat.Listen = ":18102"
	cfg.AudiobookshelfCompat.Listen = ":18103"
	cfg.S3.Public.Endpoint = "http://assets.example:18109"
	cfg.S3.Public.ReadEndpoint = "https://images.example"
	cfg.S3.Private.Endpoint = "http://private.example:18110"
	cfg.Redis.URL = "cache.example:18104"
	t.Setenv(metricsListenEnv, ":18105")
	db := &pgx.ConnConfig{}
	db.Port = 18106
	reserveLiveTVPorts(t.Context(), cfg, db, "http://search.example:18107")
	for _, port := range []string{"18101", "18102", "18103", "18104", "18105", "18106", "18107", "18108", "18109", "18110", "443"} {
		u := &url.URL{Scheme: "http", Host: "source.example:" + port}
		policy := livetv.AddressPolicy{AllowPrivate: true}.ForSource(u)
		if policy.PermitsLocal(u.Hostname(), port) != (port == "18108") {
			t.Errorf("wrong same-host decision for port %s", port)
		}
	}
}

func TestLiveTVReservesBoundListenerPort(t *testing.T) {
	bound := make(chan net.Addr, 1)
	srv := &http.Server{Addr: "localhost:0", ReadHeaderTimeout: time.Second, BaseContext: func(l net.Listener) context.Context {
		bound <- l.Addr()
		return t.Context()
	}}
	defer func() { _ = srv.Close() }()
	errs := make(chan error, 1)
	startCompatServer(t.Context(), srv, tcpcongestion.ListenerJellyfin, tcpcongestion.Options{}, errs)
	select {
	case err := <-errs:
		t.Fatal(err)
	case addr := <-bound:
		assertLocalServiceBlocked(t, addr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("no bound listener")
	}
}

func assertLocalServiceBlocked(t *testing.T, addr string) {
	t.Helper()
	u := &url.URL{Scheme: "http", Host: addr}
	if (livetv.AddressPolicy{AllowPrivate: true}).ForSource(u).PermitsLocal(u.Hostname(), u.Port()) {
		t.Errorf("service port %s still available to a same-host source", u.Port())
	}
}

func TestLiveTVReservesSentinelDataPorts(t *testing.T) {
	sentinel := miniredis.RunT(t)
	first, second := miniredis.RunT(t), miniredis.RunT(t)
	var master atomic.Pointer[miniredis.Miniredis]
	master.Store(first)
	if err := sentinel.Server().Register("SENTINEL", func(peer *server.Peer, _ string, args []string) {
		if len(args) > 0 && strings.EqualFold(args[0], "get-master-addr-by-name") {
			m := master.Load()
			peer.WriteStrings([]string{m.Host(), m.Port()})
		} else {
			peer.WriteLen(0)
		}
	}); err != nil {
		t.Fatal(err)
	}
	sentinel.RequireAuth(t.Name())
	endpoint := url.URL{Scheme: "redis", User: url.UserPassword("", t.Name()), Host: sentinel.Addr(), RawQuery: "master_name=live"}
	cfg := config.RedisConfig{URL: endpoint.String()}
	probe, err := cache.NewDeadlineRedisClientForRole(cfg, "checks")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.CloseRedisClient(probe) }()
	if err := probe.Ping(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	base := &url.URL{Scheme: "http", Host: first.Addr()}
	if !(livetv.AddressPolicy{AllowPrivate: true}).ForSource(base).PermitsLocal(base.Hostname(), base.Port()) {
		t.Error("an unsaved check reserved a service port")
	}
	// A new master must be protected even before this process dials it.
	reserveLiveTVPorts(t.Context(), &config.Config{Redis: cfg}, &pgx.ConnConfig{}, "")
	client, err := cache.NewRedisClientForRole(cfg, "api")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.CloseRedisClient(client) }()
	var local string
	for _, addr := range livetv.OwnAddresses() {
		if addr.IsGlobalUnicast() && (livetv.AddressPolicy{AllowPrivate: true}).Allows(addr, nil) {
			local = addr.String()
			break
		}
	}
	if local == "" {
		t.Skip("requires a non-loopback interface for same-host admission")
	}
	check := func(port string) error {
		endpoint := &url.URL{Scheme: "http", Host: net.JoinHostPort(local, port)}
		return livetv.CheckAddress(t.Context(), livetv.AddressPolicy{AllowPrivate: true}.ForSource(endpoint), endpoint)
	}
	for _, target := range []*miniredis.Miniredis{first, second} {
		master.Store(target)
		if err := check(target.Port()); !errors.Is(err, livetv.ErrBlockedAddress) {
			t.Errorf("master before Redis dial: %v", err)
		}
		if err := check("9191"); err != nil {
			t.Fatalf("unrelated source port: %v", err)
		}
		conn, err := client.Options().Dialer(t.Context(), "tcp", "FailoverClient")
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		if conn.RemoteAddr().String() != target.Addr() {
			t.Fatal("unexpected master")
		}
		assertLocalServiceBlocked(t, target.Addr())
	}
	assertLocalServiceBlocked(t, first.Addr())
	sentinel.Close()
	if err := check("9191"); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("no Sentinel verdict: %v", err)
	}
}
