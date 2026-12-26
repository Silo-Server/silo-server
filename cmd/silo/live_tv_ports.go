package main

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/netguard"
)

// Sentinel can promote a master before any of this node's Redis clients
// redial. Ask the configured Sentinels at local connection admission too.
// Keep every reported port, even while the Sentinels disagree.
func registerSentinelPorts(ctx context.Context, options *redis.FailoverOptions) {
	const timeout = 2 * time.Second
	clients := make([]*redis.SentinelClient, 0, len(options.SentinelAddrs))
	for _, addr := range options.SentinelAddrs {
		clients = append(clients, redis.NewSentinelClient(&redis.Options{
			Addr: addr,
			CredentialsProvider: func() (string, string) {
				return options.SentinelUsername, options.SentinelPassword
			},
			TLSConfig: options.TLSConfig, Protocol: options.Protocol, ClientName: options.ClientName,
			DialTimeout: timeout, ReadTimeout: timeout, WriteTimeout: timeout, ContextTimeoutEnabled: true, MaxRetries: -1,
		}))
	}
	context.AfterFunc(ctx, func() {
		for _, client := range clients {
			_ = client.Close()
		}
	})
	livetv.RegisterLocalPortRefresh(ctx, func(parent context.Context) bool {
		check, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		for _, client := range clients {
			master, err := client.GetMasterAddrByName(check, options.MasterName).Result()
			if err != nil || len(master) != 2 || master[0] == "" {
				return false
			}
			port, err := strconv.ParseUint(master[1], 10, 16)
			if err != nil || port == 0 {
				return false
			}
			netguard.ReserveLocalPort(uint16(port))
		}
		return len(clients) > 0
	})
}
