# Omnibus image

The omnibus image is Silo's Docker image, published as
`ghcr.io/silo-server/silo-server`: Silo plus PostgreSQL, and
optional Redis and Meilisearch, in one container supervised by
[s6-overlay](https://github.com/just-containers/s6-overlay). It serves
installs that want one container instead of the Compose stack: a main server
with its own PostgreSQL, and proxy and transcode nodes that use it (see
[Nodes](#nodes)). Its source is `omnibus/`; `docker-compose.yml` runs a
main server, or a proxy or transcode node when `.env` sets `MODE`,
`SILO_CORE_URL` and `SILO_NODE_KEY`. Hardware transcoding and node access are
commented out in it.
`docker-compose.advanced.yml` is the earlier multi-container file, kept for
installs that stay on that layout; it runs the same image, whose bundled
services stay off because `DATABASE_URL` and `REDIS_URL` name its own.

## Build

The image is the `omnibus` target of the root `Dockerfile`:

```sh
docker build --target omnibus -t silo:omnibus .
```

The default target, `runtime`, is Silo without the bundled services. The slow
layers come first, in `runtime_deps` and `omnibus_deps`: Debian packages, FFmpeg,
GPU runtimes, PostgreSQL, Redis, Meilisearch and s6. The files that change with
each commit come last, so an update downloads little more than the new binary.

On each push to main, `.github/workflows/docker.yml` runs CI and builds the image
at the same time:

1. `frontend`, `binary` and `darwin-node-build` compile outside the image build,
   where Go's build cache survives between runs. `darwin-node` signs and
   notarizes the macOS node.
2. `image` adds those files to the cached layers and pushes each architecture
   without a tag. It passes the date as `DEPS_DATE`, so the first build of each day
   reinstalls the packages and picks up Debian security updates.
3. `publish` waits for CI on the same commit, then tags the image `<full SHA>`,
   `build-N` and `dev`, plus `latest` until the first release. A published
   release adds its version tags and moves `latest`; see
   [release versioning](../release-versioning.md#container-tags).

A push never cancels a running build. When several commits land during one, the
next run builds only the newest.

The registry also holds tags that no longer move. `<full SHA>-base` is a base
image, without PostgreSQL or s6. Builds from before the omnibus layout published
their base image as `<full SHA>`, `build-N` and `latest`, and the omnibus image
under the same tags with `-aio` added, with `aio` in place of `latest`. Rolling
back to such a build means pinning its `build-N-aio`.

The omnibus image is not a drop-in replacement for the base image, which an
install that pulled `latest` before the omnibus layout ran. It runs Silo as
`PUID` (911 unless set) instead of root, so media that only root could read
becomes unreadable; re-owns the bind-mounted Silo, transcode, and download
directories to that account on first start; and starts `/init` rather than
`silo`. `/init` needs root, so a deployment that sets a container `user:` or a
Kubernetes `runAsUser` must also set the entrypoint to `silo` (see
[Starting without root](#starting-without-root)).

Both targets run the same Silo binary against the same libvips, FFmpeg build, GPU
runtimes, and Node.js. Keep it that way: a runtime dependency Silo needs belongs
in the `runtime_deps` stage, and `omnibus_deps` adds only the bundled services
and s6.

Two versions are load-bearing for existing installs:

- `MEILISEARCH_VERSION` pins the bundled Meilisearch. Meilisearch refuses data
  written by another version, so a bump needs `MEILI_UPGRADE_DB=true` for one
  start of each install that enabled it.
- `PG_MAJOR` is the PostgreSQL major version. `init-postgres` refuses to open a
  data directory written by another major version, so a bump makes every
  existing omnibus install dump and restore. Treat it as a breaking change and
  call it out in the release notes and the user manual.

## Start and stop

The s6-rc services under `omnibus/rootfs/etc/s6-overlay/s6-rc.d` start in this
order:

1. `init-envfile` stops a start as any uid but 0 with a pointer to
   [Starting without root](#starting-without-root), since every init script
   needs root. It turns each `FILE__NAME=/path` variable into `NAME`. The path
   must resolve, outside `/config`, to a regular file that group and others
   cannot write and that no service account owns, in directories only root can
   change (sticky directories count); otherwise a service account could point
   it at `SECRET_KEY` and have root export that under another name. The service
   accounts are the four in the table below, with `silo` at the `PUID` that
   `init-adduser` applies next. Docker and Kubernetes secrets, which are
   root's, qualify, and so does a Compose file secret, which keeps its host
   owner, such as uid 1000, unless that uid is `PUID`.
2. `init-adduser` maps the `silo` account onto `PUID` and `PGID` and adds it to
   the groups of any passed-in GPU devices. A device owned by group 0 is
   skipped, so Silo, which never runs as root here, cannot open it. Unprivileged
   LXC containers present passed-through devices that way unless the host gives
   them a group (on Proxmox, `gid=` on the `devN` entry).
3. `init-config` lays out `/config`, decides which bundled services run, and
   exports the connection settings Silo reads for them: `DATABASE_URL`,
   `REDIS_URL`, and the search variables below. An explicit `DATABASE_URL` or
   `REDIS_URL`, or its `_FILE` variant, turns the matching bundled service
   off. A `SILO_MEILISEARCH_API_KEY_FILE`, like `SILO_MEILISEARCH_API_KEY`,
   replaces the key Silo uses to reach Meilisearch, so the init exports none;
   the bundled Meilisearch keeps its own master key. Silo reads a `_FILE`
   variant itself, as the `silo` account at `PUID`, so unlike a `FILE__` path
   the file must be readable by that account; it removes one trailing line
   ending, where `FILE__` removes every trailing newline. Only the container's
   environment counts here: the `.env` in `/config/silo` is read by Silo after
   the init has chosen its services. With the bundled
   PostgreSQL it defaults `POSTGRES_TUNE` to `auto` with a 25% memory budget;
   a deployment's own database keeps Silo's default, tuning off. A proxy or
   transcode `MODE` turns them all off and requires neither URL.
4. `init-postgres` creates the cluster on first start and writes the image's
   settings and `pg_hba.conf` on every start; `svc-postgres` runs it;
   `init-postgres-db` creates the `silo` database and rebuilds
   collation-dependent indexes after a C library change. `svc-redis` and
   `svc-meilisearch` start alongside. A service that is off reports ready and
   sleeps, so the dependency graph stays fixed.
   s6 repeats each service's `data/check` until it passes, pausing after a
   failed check: 100 ms for PostgreSQL, which has the longer chain of steps
   around it (`init-postgres` before, `init-postgres-db` after), and 250 ms for
   Redis and Meilisearch. PostgreSQL logs a `FATAL` line for each connection it
   refuses during crash recovery, so while `postmaster.pid` says `starting` the
   check connects only once in each 10-second window. It never stops asking,
   because PostgreSQL runs on when it cannot update that file: a status stuck at
   `starting` delays Silo by about 10 seconds at most.
5. `svc-silo` runs Silo once the database exists and the enabled services
   are ready. It passes a granted NET_ADMIN to `silo` as an ambient capability
   through `setpriv`, so Silo's startup helper can configure client sockets.
   If `setpriv` fails, including when the ambient raise is refused, `svc-silo`
   starts Silo through `s6-setuidgid` without the grant, so a refusal never
   keeps Silo from starting. Silo then holds only the bounding bit and enables
   `no_new_privs` to contain its child processes.

s6 stops services in reverse order, so Silo drains before PostgreSQL's fast
shutdown. `svc-silo` and `svc-postgres` have no stop timeout of their own; the
container's stop timeout bounds them.

`init-config` empties `/run/silo-omnibus` on every start, so no flag from a
previous start of the same container outlives its setting. The PostgreSQL
server holds a `flock(2)` lock on `/config/.postgres.lock` for its life; the
file is `root:postgres` 0660 in root's `/config`, so the `postgres` account
opens it read-write but cannot replace it. NFS emulates `flock(2)` with a POSIX
lock, and an exclusive one needs a writable descriptor. `postmaster.pid`
only guards servers in one PID namespace, so `svc-postgres` deletes a left-over
pid file only once it holds that lock, and a second container started on the
same `/config` refuses to start PostgreSQL. Bundled Redis keeps an append-only
file (`appendfsync everysec`), forced on the command line even with a
`redis.conf`: a snapshot alone can restore a playback session older than its
revocation. A host crash can still lose about a second of writes.

After a power loss, Redis can reject an incremental file padded with zeros,
as [@enrico1203 reported in #6494](https://github.com/Silo-Server/silo-server/issues/6494).
With the default configuration, `svc-redis` runs the offline checker as
`redis` on a copy of the last incremental segment. It accepts a repair
only if the removed bytes are zeros, optionally preceded by one command or
transaction that stops early, and the full manifest passes validation. Redis
never applies an unfinished transaction. Any other file goes to Redis
unchanged, because an earlier error could otherwise discard later revocations.
If Redis refuses it too, recovery is manual. Removing only the zeros is not
enough: after a cut inside a queued command, Redis would append new writes to
the open transaction, then drop them at the next start.

After s6 starts the readiness monitor, the daemon locks `/config/.redis.lock`
for recovery and the lifetime of Redis, including with a custom configuration.
The monitor never inherits the lock. The foreground server holds the private
lock on its unused standard input so an internal Redis restart preserves it.

With default settings the helper clears stale staging files and syncs the
repaired copy. It keeps one backup in `appendonlydir/.before-repair`, using
a hard link where supported and a copy otherwise. It syncs the directory
with the backup and an empty `.aof-repair-pending` directory before renaming
the replacement. If the pre-rename sync fails, the helper removes only a
marker it created and leaves the live file for Redis to handle. After the
rename, the launcher runs the helper again as `redis` to sync the directory
and remove the marker. A failed post-rename sync blocks startup until the
next successful confirmation.
A retained backup alone never blocks a later start.

Older images ignore the lock and pending marker. Stop the previous writer
and let the repairing image confirm the rename before rolling back or
switching to a custom configuration on the same data. Custom `redis.conf`
deployments manage their own recovery and skip the default layout entirely.

## Starting without root

The init scripts only do container work: map the `silo` account onto `PUID`,
lay out `/config`, hand directories to the service accounts, and run the
bundled services. What Silo needs to behave correctly, including refusing a
configuration it cannot run with, belongs in the `silo` binary. Keep it there,
so that a container started with `silo` as its entrypoint, or an image built
around the binary, behaves the same as this one.

A container started with `silo` as its entrypoint and a non-root uid runs
none of the init, so code in the binary must not rely on what the init does:

- Nothing creates `/config/silo`, maps `PUID`, or re-owns a directory. Silo's
  storage refuses a root reached through the dangling `/var/lib/silo` link
  rather than writing somewhere else.
- No bundled services, `FILE__` loading, GPU group discovery, or supervisor.
  Silo's own `_FILE` variables (`DATABASE_URL_FILE`, `SECRET_KEY_FILE`, and
  the rest) still work, since the binary reads them.
- The working directory is `/`, and Docker sets `HOME` to `/` for a uid with no
  passwd entry. That is why the Jellyfin Web installer keeps npm's cache in its
  own workspace.
- NET_ADMIN added to the container does not reach a non-root process, so Silo
  starts without its helper (see [TCP congestion control](tcp-congestion.md)).

How to deploy this way is in the user manual:
[Run Silo without root](https://siloserver.org/docs/docker#run-silo-without-root).

## Accounts and data

| Service | Account | uid:gid | Data |
| --- | --- | --- | --- |
| Silo | `silo` | `PUID`:`PGID` (911 by default) | `/config/silo`, linked from `/var/lib/silo` |
| PostgreSQL | `postgres` | 999:999 | `/config/postgres` |
| Redis | `redis` | 998:998 | `/config/redis` |
| Meilisearch | `meilisearch` | 997:997 | `/config/meilisearch` |

The service ids are fixed in the `omnibus_deps` stage so the data directories keep
a valid owner across image updates. The init scripts run as root, and a service
account can plant a symlink anywhere in its own directory, so they never write,
chown, or chmod inside one as root: `/config` itself stays root's and holds the
image's markers, and files in a service directory are written as its account
(`write_as` in `lib.sh`), and read as its account too. Readiness checks run as
the service's account, since s6 starts them as root with `HOME` in the service
directory, where a `.curlrc` or similar file could direct a root process. The
`silo` role is the cluster superuser and can run programs as the `postgres`
account, so this matters for `/config/postgres` as much as for `/config/silo`. `init-config` hands `/config/silo` to the
`silo` account with a full walk only when its ids differ from the ones recorded
in `/config/.silo-owner` by the last walk, or when an entry in the top
two levels is owned wrong; local artwork can hold millions of files. Deleting
the marker forces a walk. The `silo` account's home is `/nonexistent`, because
`usermod -u` re-owns everything in the home and a `PUID` change would otherwise
walk `/config/silo` twice; the scripts set `HOME` for each service.

Silo reaches its state through `/var/lib/silo`, a link to `/config/silo`, so
paths stored in the database keep working. Local artwork storage is recorded by
its resolved root, so a catalog that stored artwork under another image's
`/var/lib/silo/artwork` resolves to `/config/silo/artwork` here; Silo
recognizes that as the same directory and keeps the recorded identity (see
[Storage identity](blob-storage.md#storage-identity)). `init-adduser` refuses a `PUID` that
another account holds: the kernel would report that account's name for Silo's
processes, and PostgreSQL's peer authentication maps the process's user name to
the database role.

`svc-postgres` sets `MALLOC_TRIM_THRESHOLD_` and `MALLOC_MMAP_THRESHOLD_` to
4194304 (4 MiB) unless the container sets them. glibc otherwise raises both, up
to 32 and 64 MiB, as a process frees large blocks, and each of Silo's long-lived
connections keeps memory its backend needed once. Lower values slow queries
down: at 128 KiB a backend returned its planning memory after each query and
took it from the kernel again for the next one, and 1 MiB was no faster.

PostgreSQL listens only on `/run/postgresql`. The `silo` role is the cluster's
superuser and authenticates by peer, so no database password exists. Silo needs
the superuser role for `POSTGRES_TUNE`, which uses `ALTER SYSTEM`, and its
migrations create the `vector`, `pg_trgm`, and `citext` extensions.
`00-omnibus.conf` preloads `pg_stat_statements`, as the shipped Compose files
do, and a migration creates that extension only on a server that preloads it,
so an external PostgreSQL without it is left alone. The cluster
uses `en_US.UTF-8`, the locale of the `pgvector/pgvector` image in the earlier
multi-container Compose stack. Each database records the C library collation version it was built
under, and an index on text sorted under another version can miss rows. On
every start `init-postgres-db` compares the recorded version with the running
one, and for each database that differs it rebuilds the indexes whose keys use
a libc collation and every partial or expression index (`pg_index` records no
collation for a predicate or expression), except vector indexes, then runs
`ALTER DATABASE ... REFRESH COLLATION VERSION`. That covers
a data directory from the Compose stack's image, which is Debian 12 (glibc
2.36) where this one has 2.41, and a later move of this image to a newer Debian
release. The rebuild runs before Silo starts, so a large catalog's first start
takes longer. A database that does not accept connections cannot be rebuilt,
so it keeps its recorded version and logs a warning on each start. `init-postgres` rewrites `conf.d/00-omnibus.conf` and
`pg_hba.conf` on every start and makes sure `postgresql.conf` includes
`conf.d`; `POSTGRES_TUNE` writes `postgresql.auto.conf`, which loads after it.
Silo tunes with `ALTER SYSTEM` once it is up, and PostgreSQL applies some of
those settings, such as `shared_buffers`, only at start. So while
`POSTGRES_TUNE` is on, `init-postgres` also writes
`conf.d/02-omnibus-tune.conf` from `silo postgres-tune-conf`, which prints the
restart-only settings Silo sizes from memory and CPUs, read from the same
environment and `/config/silo/.env`. A new cluster then starts with them, and
Silo's later `ALTER SYSTEM` writes the same values, so no restart is pending.
An existing cluster whose `postgresql.auto.conf` holds an older value runs
with that value until the restart after Silo rewrites it. Of the settings in
this file, `shared_buffers` is a quarter of the memory budget, capped by
detected container/host memory (`64MB` up to 4GB, `128MB` up to 16GB, `512MB`
above 16GB), and `max_worker_processes` follows a
detected CPU count of at most 8. The bundled `00-omnibus.conf` also raises
`checkpoint_timeout` to `15min` to cut idle disk wakeups (slightly lengthening
crash recovery if PostgreSQL stops uncleanly), trims `pg_stat_statements.max`
to `1000`, disables idle logical replication workers, and sets
`max_wal_senders = 2` (operators running a standby alongside `pg_basebackup`
can raise it in `10-local.conf`). The tuner caps `autovacuum_work_mem` at 64MB,
and under a detected budget also caps `work_mem` at 16MB,
`maintenance_work_mem` at 256MB, and WAL size at 256MB–2GB.
`POSTGRES_TUNE_MEMORY` and `POSTGRES_TUNE_CPUS` are used as given (explicit
budgets above 2GB also use the 2GB–8GB WAL tier), so an explicit
`POSTGRES_TUNE_MEMORY` is the way to a larger `shared_buffers`: the tuner's
`postgresql.auto.conf` loads after `conf.d`, so a local file cannot raise it.
The ceiling is fixed, not sized from the database, because this file is
written before the database has content and a value that grew with it would
need a restart each time.
`max_connections` and `io_method` stay out: the first is sized from
`database.max_connections`, which lives in the database, and an `io_method`
PostgreSQL rejects would drop the whole file (below). Both apply at the next
restart. With tuning off, or when Silo cannot size the settings, the file is
removed. A value outside a setting's range in a configuration file stops
PostgreSQL from starting, where `ALTER SYSTEM` refuses it, so `init-postgres`
also removes the file, with a warning, when `postgres -C` rejects the
configuration with it in place (for example `POSTGRES_TUNE_MEMORY` below
512kB). The check cannot catch shared memory the host cannot provide, from an
overstated `POSTGRES_TUNE_MEMORY`: the first start fails then, as the restart
after `ALTER SYSTEM` would. On an existing cluster
`postgresql.auto.conf` still decides, and `10-local.conf` overrides the file.
Rewriting `pg_hba.conf` matters for a data directory from the official
PostgreSQL image, whose file trusts every local connection.

## Search settings

Meilisearch search keeps its paging sessions in process for a single-node
deployment without Redis. Redis provides shared paging sessions for multi-node
deployments and keeps them available across Silo restarts. The omnibus image
therefore still starts bundled Redis when `ENABLE_MEILISEARCH=true`, or when a
deployment sets `SILO_SEARCH_PROVIDER=meilisearch`, unless `REDIS_URL` points
elsewhere.

With `ENABLE_MEILISEARCH=true`, `init-config` exports `SILO_SEARCH_PROVIDER`,
`SILO_MEILISEARCH_URL`, and `SILO_MEILISEARCH_API_KEY` for the bundled instance,
leaving any of the three the deployment already sets. Silo validates them,
stores them on every start, with the API key encrypted, and the admin UI shows
them as set by the environment
([admin settings API](../admin-settings-api.md)).

When the image chose the provider, it leaves a marker,
`/config/.silo-search-provider`. While Meilisearch is off and the marker
exists, `init-config` exports `SILO_SEARCH_PROVIDER=postgres` on each start.
`svc-search-marker` deletes the marker once Silo answers `/api/v1/health`,
which it does only after storing that provider, so a start that fails earlier
keeps the marker and the next start tries again. Search returns to PostgreSQL,
and from the start after the marker is gone the administrator can choose a
provider again. Without a marker the stored provider
is left alone, so an external Meilisearch configured in the admin UI keeps
working.

Meilisearch's own default lets indexing take two thirds of the memory it
sees, which in this image it shares with PostgreSQL, Redis, Silo, and ffmpeg;
a full rebuild of a large catalog holds that much for hours. So
`svc-meilisearch` sets `MEILI_MAX_INDEXING_MEMORY` to an eighth of the
container's memory, clamped between 256 MiB and 512 MiB, in bytes. It reads
the memory from `silo memory-limit`, which detects it as
`POSTGRES_TUNE_MEMORY=auto` does: a finite cgroup limit, else
`/host/proc/meminfo`, else `/proc/meminfo`. When that fails, the script logs a
warning and falls back to 512 MiB. `MEILI_MAX_INDEXING_THREADS`
defaults to 2 (1 on a single-CPU host), and `MIMALLOC_ARENA_EAGER_COMMIT=0`
with `MIMALLOC_PURGE_DELAY=10` returns freed indexing memory promptly. When
the container sees more than 4 CPUs and `MEILI_MAX_INDEXING_THREADS` is at most
4 (including the default), the script also caps Meilisearch's affinity to 4 of
the container's online allowed CPUs so its HTTP and scheduler pools do not spawn
dozens of idle threads on many-core hosts. Setting `MEILI_MAX_INDEXING_MEMORY`,
`MEILI_MAX_INDEXING_THREADS`, or `MIMALLOC_*` on the container overrides these
defaults.

## Nodes

The same image runs a proxy or transcode node. With either `MODE`,
`init-config` starts none of the bundled services and ignores `ENABLE_REDIS`,
`ENABLE_MEILISEARCH`, and `ENABLE_NODE_ACCESS` with a warning. `/config` holds
the node's own state.

With `MODE=transcode` or `MODE=proxy`, Silo branches before it loads the
bootstrap: the node needs only `SILO_CORE_URL`, the main server's URL, and
`SILO_NODE_KEY`, the key an administrator issued it (or, for a transcode
node, the one the main server's `SILO_TRANSCODE_NODES` declares for it;
[declared nodes](transcode-nodes.md#declared-nodes)), and Silo refuses to
start without a well-formed key. It opens no database or Redis and holds no
`SECRET_KEY`: it reads its configuration from the main server and ignores
`DATABASE_URL`, `REDIS_URL`, `SECRET_KEY`, `NODE_URL` and `NODE_NAME` with one
warning, so a `.env` copied from the main server keeps working. `init-config`
requires nothing of it. [Transcode nodes](transcode-nodes.md) and
[proxy nodes](proxy-nodes.md#running-a-proxy) describe what each takes from
the main server and what it needs from the network.

A main server can share its bundled PostgreSQL and Redis with a Silo server
on another host that reads them when `.env` sets `ENABLE_NODE_ACCESS=true`
and the two commented port lines in `docker-compose.yml` are uncommented to
publish 5432 and 6379 on `NODE_ACCESS_HOST`. Proxy and transcode nodes need
neither port:

- PostgreSQL also listens on every interface (`conf.d/01-node-access.conf`),
  and `pg_hba.conf` gains `host silo silo all scram-sha-256`.
  `init-postgres-db` sets the `silo` role's password to `POSTGRES_PASSWORD` on
  every start, passing it to `psql` through the environment.
- Redis starts even without `ENABLE_REDIS`. It binds every interface and
  requires `REDIS_PASSWORD`, which `init-config` writes to a file only the
  `redis` account and root read; the readiness check signs in from it. The
  password is limited to characters that need no escaping in a URL, because
  Silo's own `REDIS_URL` carries it.
- Silo on the main server still uses the socket and loopback.

Turning node access off removes the listener and the network rule, clears the
role's password, and puts Redis back on loopback. A remote server signs in as
`silo`, the cluster's superuser, and neither connection is encrypted, so the
ports belong on a trusted network only.

## Moving from the multi-container stack

Before the omnibus image, `docker-compose.yml` ran PostgreSQL
(`pgvector/pgvector:pg18`), Redis, and Meilisearch as services of their own,
with data in `SILO_DATA_ROOT/postgres`, `redis`, and `meilisearch`, and Silo's
state in `plugins`, `artwork`, and `compat`. That file is now
`docker-compose.advanced.yml` (briefly `docker-compose.split.yml`), and an
install of that layout keeps it by selecting it in `COMPOSE_FILE`. A
`COMPOSE_FILE` that still names `docker-compose.split.yml` fails until it names
the new file.

`docker-compose.yml` is an example of a new install and does not look for an
earlier one. Started on its `SILO_DATA_ROOT`, it replaces the earlier `silo`
container and creates a new, empty bundled database, with first-run setup open
on the published ports. The earlier `postgres`, `redis`, and `meilisearch`
containers keep running as orphans of the Compose project, their data
untouched; selecting `docker-compose.advanced.yml` and running
`docker compose up -d` again brings the install back.

Moving an install into the single container is a separate step that an
administrator runs once: `/etc/silo-omnibus/migrate-compose-stack`, with the
earlier stack stopped. With `.env` still holding the earlier stack's
settings, and `COMPOSE_FILE` removed from it once the stack is down:

```sh
docker compose -f docker-compose.advanced.yml down
docker compose run --rm -v <SILO_DATA_ROOT>:/silo-data \
  --entrypoint /etc/silo-omnibus/migrate-compose-stack silo
docker compose up -d
```

`docker compose run` gives the script the `silo` service's `.env` and `PUID`,
and the script works within the one mount so it can hard-link:

- Silo's three directories are hard-linked into `config/silo`, or copied when
  hard links fail across file systems. This happens with an external
  `DATABASE_URL` too. Silo replaces files rather than rewriting them, so the
  earlier stack keeps its own copy of any file Silo changes afterwards;
  ownership is shared between the two, which the root-run earlier image
  ignores.
- The cluster in `postgres/18/docker` is copied to `config/postgres/data`. A
  temporary server on a private socket creates the `silo` superuser role if
  `POSTGRES_USER` named another, and renames `POSTGRES_DB` to `silo`. When that
  was `postgres`, it creates an empty `postgres` database again, which
  `init-postgres-db` connects to.
  `init-postgres` then replaces the copy's `pg_hba.conf`, which trusted every
  local connection, on its first start, and `init-postgres-db` rebuilds the
  collation-dependent indexes, since the copy was built under glibc 2.36.
- Redis and Meilisearch data stay behind. Redis holds nothing a single node
  cannot rebuild, and Silo builds a new index when `ENABLE_MEILISEARCH` is
  turned on. The Compose file still starts the bundled Redis unless `.env`
  sets `ENABLE_REDIS=false`, as the earlier stack always ran one: Silo offers
  the Watch Party room socket only with Redis. The image's own default stays
  off, since a node ignores the setting and warns when it is on. A search
  provider the admin UI pointed at the old `meilisearch` service goes back to
  `postgres` in the copy, unless `ENABLE_MEILISEARCH` is on, in which case
  `init-config` hands Silo the bundled instance.

It reports nothing to move when the install was already moved, or when an
omnibus install has a database of its own and none of the earlier stack is
here. It refuses, before anything is moved into place, when:

- No earlier install is in `SILO_DATA_ROOT`: its data may be in named volumes
  or other paths, which have to move there first.
- A pinned `SILO_IMAGE` (other than `latest` or `aio`) is set
  without `SILO_OMNIBUS_IMAGE`: this file would otherwise follow
  `latest` past the pin.
- The omnibus install has a database of its own, no migration finished, and
  the earlier stack's cluster or Silo directories are here: Silo created that
  database first, most likely when `docker-compose.yml` started before the move.
  Copying over it would drop what it holds, and going on would leave the
  earlier install behind unannounced. The message says to move
  `config/postgres/data` aside and start again if it holds nothing needed, or
  to delete the earlier stack's directories to keep it.
- An earlier install is here and `.env` sets `DATABASE_URL_FILE` or
  `REDIS_URL_FILE`, which hides the URL this step has to check. The variable
  comes out of `.env` while the install moves. When the earlier stack's own
  PostgreSQL or Redis held the data, nothing goes in its place, since the image
  runs PostgreSQL itself, and Redis unless `ENABLE_REDIS=false`; when an
  external service did, its URL goes in
  `DATABASE_URL` or `REDIS_URL`, where this step checks it.
- An earlier install is here and `.env` holds a `DATABASE_URL` or `REDIS_URL`
  naming the old services or `localhost` (the old file overrode them for Silo,
  and this one passes `.env` through), or a `SILO_MEILISEARCH_URL` naming the
  old `meilisearch` service (Silo applies it on every start, and the image keeps
  it even with its own Meilisearch on).
- An earlier install is here, `.env` sets `SILO_SEARCH_PROVIDER=meilisearch`
  without `SILO_MEILISEARCH_URL`, and `ENABLE_MEILISEARCH` is off: the URL
  stored from the admin UI would apply, and it names the old service.
- `plugins`, `artwork`, or `compat` in `SILO_DATA_ROOT` is a symbolic link,
  which the earlier stack's bind mount followed but this mount cannot, or is
  not a directory.
- The earlier install's directories exist without a cluster and `DATABASE_URL`
  is unset, or `.env` sets a `DATABASE_URL` beside the earlier stack's cluster:
  the earlier file set `DATABASE_URL` for Silo itself, so that cluster is the
  database Silo used, and moving on would point Silo at another one.
- The old cluster's `PG_VERSION` is a link or holds no version number, it has
  a `postmaster.pid` (a server may still have it open), was written by another
  PostgreSQL major version, or keeps its WAL or a tablespace outside the data
  directory.
- There is no room for the copy plus 2 GiB, or, once copied, for rebuilding
  its largest collation-dependent index twice over (the index and its WAL) plus
  1 GiB, or for copying a Silo directory that cannot be hard-linked while
  keeping that room for the database's first start.

How it stays safe to repeat and to roll back:

- It never changes the old directories' contents, so the earlier Compose file
  still starts on them. Deleting them is the administrator's job.
- The database copy and Silo's directories are one generation, built under
  staging names that no later run promotes. Moving them into place happens
  under `/config/.compose-migration-pending`; a run that finds it without the
  done marker below sets aside whatever was already moved
  (`.<name>.before-<time>`) and starts over, since the old install may have
  changed since. A run that finds both markers, left by a kill just after the
  done marker was written, only removes the pending record. A data directory
  an unfinished `initdb` left is set aside the same way. A failure removes
  everything staged, and the closing log lists every copy set aside. While the
  pending record exists, `init-postgres` refuses to start, whatever the
  environment and even with an external database: Silo writing to a
  half-moved cluster or Silo directory that the next run sets aside would
  leave those writes behind.
- `cp` does not flush, and PostgreSQL never syncs a cleanly stopped cluster it
  starts on, so the script syncs the file system after staging and writing the
  pending record, after the moves, and after the done marker. Otherwise a power
  loss could keep the renames and lose the files.
- The copy's `pg_hba.conf` is removed and rewritten as `postgres`, never written
  through, and its `PG_VERSION` is read without following a link, since files in
  a cluster from another container can be links.
- The done marker, `/config/.compose-cluster-copied`, is written to a
  temporary name and renamed into place once everything else is, so it is
  whole or absent. It records the source cluster's system identifier and latest
  checkpoint location (`pg_controldata`, read in the C locale; a cluster it
  cannot read stops the script), or `none` when Silo's database is
  elsewhere. Any later start of the old cluster, even a clean start and stop,
  changes the checkpoint, so the script refuses to go on once the earlier
  Compose file has been used since the copy: starting on the copy would drop
  what it wrote. It checks the same before moving a copy into place.
- Going back to `docker-compose.advanced.yml` after a move leaves the copy
  stale. Before using `docker-compose.yml` again, move `config` aside and run
  the move again; a run on the stale copy refuses (the done marker above).
- Silo directories that `init-config` made, empty, before the move are
  removed instead of set aside. A database created beside the old install
  has to be moved aside by hand (above).

A `docker-compose.override.yml` that still changes the old `postgres`,
`redis`, or `meilisearch` services makes Compose reject `docker-compose.yml`,
which no longer has them. Such overrides have to go before the update.

Remove this script once installs of the multi-container stack no longer move
to the single container.
