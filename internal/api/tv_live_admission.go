package api

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// The same account can start library playback on any API server and live
// playback on the owner. Each admission locks the account before asking
// other servers for their local counts. It releases after reserving or
// refusing the stream. Peer reads never take the admission lock.
func (c *liveCoordinator) acquireAccount(ctx context.Context, userID int, exclude string) (int, int, func(), error) {
	if c == nil || c.origin == "" {
		return 0, 0, func() {}, nil
	}
	if c.admissions == nil || c.current() == nil {
		return 0, 0, nil, livetv.ErrCoordination
	}
	bounded, cancel := context.WithTimeout(ctx, liveLeaseTimeout)
	defer cancel()
	tx, err := c.admissions.Begin(bounded)
	if err != nil {
		return 0, 0, nil, livetv.ErrCoordination
	}
	release := func() {
		finish, stop := context.WithTimeout(context.WithoutCancel(ctx), liveLeaseTimeout)
		defer stop()
		_ = tx.Rollback(finish)
	}
	counts, err := c.countPeers(bounded, tx, userID, exclude)
	if err != nil || bounded.Err() != nil || c.current() == nil {
		release()
		return 0, 0, nil, livetv.ErrCoordination
	}
	return counts.Streams, counts.Transcodes, release, nil
}

// acquireForLibrary is acquireAccount for library playback. While the lease
// rests no channel plays anywhere, and each server counts its own streams.
func (c *liveCoordinator) acquireForLibrary(ctx context.Context, userID int, exclude string) (int, int, func(), error) {
	if c.atRest() {
		return 0, 0, func() {}, nil
	}
	return c.acquireAccount(ctx, userID, exclude)
}

func (c *liveCoordinator) countPeers(ctx context.Context, tx pgx.Tx, userID int, exclude string) (liveCounts, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('silo.playback.account'), $1::integer)`, userID); err != nil {
		return liveCounts{}, err
	}
	rows, err := tx.Query(ctx, `SELECT owner_id, peer_url FROM tv_live_peers WHERE expires_at > clock_timestamp()`)
	if err != nil {
		return liveCounts{}, err
	}
	peers, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (liveOwner, error) {
		var p liveOwner
		err := r.Scan(&p.id, &p.peer)
		return p, err
	})
	if err != nil {
		return liveCounts{}, err
	}
	local, owner := false, false
	active := c.current()
	if active == nil {
		return liveCounts{}, livetv.ErrCoordination
	}
	requests, counts := errgroup.Group{}, make([]liveCounts, len(peers))
	requests.SetLimit(8)
	for i, p := range peers {
		owner = owner || p.id == active.id
		if p.id == c.local {
			local = true
			continue
		}
		requests.Go(func() error {
			if !livePeerOrigin(p.peer) {
				return livetv.ErrCoordination
			}
			count, err := c.control(ctx, &p, liveControl{UserID: userID, ExcludeSessionID: exclude})
			counts[i] = count
			return err
		})
	}
	if err := requests.Wait(); err != nil {
		return liveCounts{}, err
	}
	if !local || !owner {
		return liveCounts{}, livetv.ErrCoordination
	}
	return c.combineCounts(counts, userID, exclude), nil
}

// The same library session can be reconstructed on several servers. Count
// each of its stream and transcode charges at most once, including what
// local admission will count under the playback manager lock.
func (c *liveCoordinator) combineCounts(counts []liveCounts, userID int, exclude string) liveCounts {
	seen := make(map[string]playback.Reservation)
	if c.part.playback != nil {
		seen = c.part.playback.PlaybackReservations(userID, exclude)
	}
	var sum liveCounts
	for _, n := range counts {
		sum.Streams += n.Streams
		sum.Transcodes += n.Transcodes
		for id, charge := range n.Playback {
			held := seen[id]
			if charge.Stream && !held.Stream {
				sum.Streams++
				held.Stream = true
			}
			if charge.Transcode && !held.Transcode {
				sum.Transcodes++
				held.Transcode = true
			}
			seen[id] = held
		}
	}
	return sum
}

// A lock spans the manager's local admission, which can itself read
// PostgreSQL. Waiting on this separate, bounded pool always leaves the
// application's pool available to resolve settings and account limits.
func (c *liveCoordinator) startAdmissions(ctx context.Context) error {
	cfg := c.part.db.Config()
	cfg.MinConns, cfg.MinIdleConns, cfg.MaxConns = 0, 0, 4
	cfg.MaxConnIdleTime = time.Minute
	cfg.HealthCheckPeriod = max(cfg.HealthCheckPeriod, cfg.MaxConnIdleTime)
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	c.admissions = p
	return nil
}

func (c *liveCoordinator) closeAdmissions(ctx context.Context) error {
	if c.admissions == nil {
		return nil
	}
	closed := make(chan struct{})
	go func() { c.admissions.Close(); close(closed) }()
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Every configured server registers while its lease worker has work, before
// it plays anything live. After a crash an unreachable process remains
// counted until its expiry: until then no live channel starts for an
// account whose streams there cannot be counted.
func (c *liveCoordinator) registerPeer(ctx context.Context) error {
	_, err := c.part.db.Exec(ctx, `WITH expired AS (
			DELETE FROM tv_live_peers WHERE owner_id <> $1 AND expires_at <= clock_timestamp()
		) INSERT INTO tv_live_peers (owner_id, peer_url, expires_at)
		VALUES ($1, $2, clock_timestamp() + $3 * interval '1 second')
		ON CONFLICT (owner_id) DO UPDATE SET peer_url = EXCLUDED.peer_url, expires_at = EXCLUDED.expires_at`,
		c.local, c.origin, liveLeaseTTL.Seconds())
	return err
}
