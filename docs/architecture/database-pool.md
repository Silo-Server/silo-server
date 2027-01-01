# Database connection pool

Each Silo server talks to PostgreSQL through one pool,
`database.max_connections` wide: 20 by default, or `SILO_DB_MAX_CONNECTIONS` for
one server. `internal/database/postgres.go` holds its other defaults.

A connection costs PostgreSQL 15 to 25 MB of private memory once it has served
requests. About half is PostgreSQL's cache of the tables and indexes the
connection has used, a third the statements prepared on it. Every connection
builds both for itself, so a request on a new connection is slower than one on a
warm connection.

The spare connections of a burst close 30 to 60 seconds after it while other
requests keep coming, and `procmem` resets open pools when the server settles
into a quiet window after a scan or image-cache burst so trigger- and
catalog-cached backend memory is returned promptly. That idle close still needs
a health check no more often than the idle limit: pgxpool hands out the most
recently used connection first, but each check puts the idle ones back in
reverse, so a spare one is used next and its idle time starts over. An operator
who sets `pool_max_conn_idle_time` in `DATABASE_URL` should set
`pool_health_check_period` to at least the same. Bursts more than a minute apart
open their connections again each time.

A narrower pool saves memory while a server is busy. It is slower during a
library scan and whenever the disk stalls, because a request that writes holds
its connection until PostgreSQL has synced each commit and others queue behind
it. It also leaves less room for the locks below.

## The share scans may use

A library scan starts eight match workers (`matcher.workers`) for each folder of
the library, beside the scanner's own eight. The pool lends connections first
come, first served, so with several folders a page would wait behind every one
of them.

Work whose context carries `database.WithBackgroundShare` therefore holds at
most three quarters of the pool: 15 of 20 connections. The rest stay free for
unmarked work (pages, small imports and other background tasks), which may still
use the whole pool while no marked work holds connections. A scan of a whole
library and the scheduled match task carry the mark, and contexts derived from
theirs keep it. A scan of one folder or file does not, so a new file does not
wait behind the workers of a large scan.

- The limit is on connections, not on titles. A match that waits for a provider
  holds no connection, so slow providers still answer many titles at once. One
  limit on titles for all folders slowed a scan of eight folders when a provider
  was slow.
- The share has to stay above half of the pool, because the two locks below used
  during matching can hold that much between them. A pool of fewer than four
  connections is not divided: at three, those locks could fill the share.
- The pool's tracer enforces it (`internal/database/background_share.go`), since
  pgxpool has no other hook that runs before a request joins the queue. A
  connection taken with `Hijack` never reports its release, so marked work must
  close and release a connection it wants to drop. The wait for a place counts
  as acquire time in the pool's metrics.

## Work that holds a connection and needs another

Some work holds a lock on one connection while it queries through others. If
such work ever holds every connection, each holder waits for another to finish
and the whole server stops answering until it is restarted. So:

- Bound how many can hold a connection at once, to at most a quarter of the
  pool and no more than four. `localSidecarLockSlots` in `internal/metadata` is
  the pattern. Local artwork, chapter thumbnail, episode order and webhook item
  locks each do this. Playback's session locks may take half of the pool, eight
  at most, for the length of one request.
- These limits are per kind of lock. Together they can still add up to the whole
  pool, even at the default 20, so add a kind only when nothing else works.
- A task that runs once at a time may hold one through `pglock.TryAcquire`.
- Work that holds a lock for minutes takes a session outside the pool with
  `pglock.TryAcquireSession`, which costs one more connection while it runs.
- The per-user download quota lock (`internal/downloads/quota_lock.go`) is held
  for milliseconds, but many users can start at once and the work under it runs
  through several repositories. It takes a session outside the pool as well,
  with the limit above on how many are open: a server can use up to four
  connections beyond `database.max_connections` for it. Each start pays for a
  new connection, about 2 ms with a local PostgreSQL. Starts beyond the limit
  wait in memory.
- Pass the transaction or connection you already hold to the code you call.
  Asking the pool again from inside a transaction has the same problem.
