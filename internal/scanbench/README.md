# scanbench — scanning, probing, matching, and artwork benchmark harness

Measures Silo's scanning, probing, matching, and artwork-caching accuracy and
efficiency across four layers, writing versioned JSON reports that can be diffed
with `scanbench compare`.

Commands assume the repository root is the cwd.

## Layers

1. **Offline accuracy & parsing (`scanbench match`)** — runs in milliseconds
   with zero external dependencies. Evaluates production `internal/naming`
   extraction and `internal/metadata` candidate normalization and automatic
   selection against an embedded curated corpus (clean titles, same-title/year
   TMDB ties, remakes, year drift, no-year folders, diacritics/CJK, messy
   release names, editions, provider ID tags, TV numbering schemes, and
   must-reject guardrails), or a custom `-corpus <file.json>`. For movie ties
   with `duration_seconds`, the harness supplies the recorded provider
   runtimes to the production validator. Builds without that validator
   report how many cases used initial selection alone.
2. **Subsystem micro-benchmarks (`go test -bench=. ./internal/scanbench/...`)**
   — measures pure CPU/alloc cost of `naming` parsing, match candidate scoring,
   `imageutil` (`Thumbhash` + WebP variant ladders via libvips), and real
   `scanner.ProbeFile` (`ffprobe` subprocess overhead on MKV and MP4 clips).
3. **In-process PostgreSQL pipeline (`scanbench pipeline`)** — generates a
   movie library and a TV library, then scans both into one temporary database.
   It uses the real scanner, match workers, local metadata, local artwork
   copying, and availability tracking, wired as in `cmd/silo`. Two stub
   metadata plugins run as separate processes behind the plugin host and behave
   like the TMDB and TVDB plugins, with similar reply sizes and upstream
   requests. The generated clips are playable MKV, MP4, AVI, and TS files, so
   the scanner runs FFprobe on files that need it. Every pass checks the
   catalog against what the generator wrote. See [Pipeline](#pipeline).
4. **Live server end-to-end (`scanbench live`)** — drives a running Silo server
   (AIO container or sandbox) with real TMDB/TVDB plugins, `ffprobe`,
   `cache_metadata_images`, and `PersonRefreshWorker`. Polls PostgreSQL directly
   for zero-lag phase separation (`scan_and_match`, `artwork_cache`,
   `people_enrichment`, `noop_rescan`), optionally samples container cgroup
   CPU/RSS/working-set/network, scrapes Prometheus `/metrics`, captures Go
   `pprof` CPU/heap profiles, and scores matches against a ground-truth
   `titles.json` manifest.

## Quick start

```bash
# Shortcuts via Makefile:
make scanbench-match
make scanbench-micro
SILO_BENCH_DATABASE_URL="postgres://..." make scanbench-pipeline

# 1. Offline parsing & matching accuracy + speed
go run ./cmd/scanbench match -label baseline -out scratch/baseline-match.json

# 2. Subsystem micro-benchmarks (naming, match scoring, libvips, real ffprobe)
go test -bench=. -benchmem -benchtime=1s ./internal/scanbench/...

# 3. In-process Postgres pipeline benchmark (needs ffmpeg and ffprobe)
SILO_BENCH_DATABASE_URL="postgres://..." \
  go run ./cmd/scanbench pipeline -workload tiny \
    -label baseline -out scratch/baseline-pipeline.json

# 4. Live Silo AIO container benchmark (set SILO_BENCH_PASSWORD first)
go run ./cmd/scanbench live \
  -url http://127.0.0.1:8080 \
  -container silo-bench \
  -metrics http://127.0.0.1:9090/metrics \
  -debug-url http://127.0.0.1:6060 -pprof-dir scratch/pprof \
  -movies-dir /media/s/movies -tv-dir /media/s/tv \
  -manifest /path/to/titles.json \
  -label baseline -out scratch/baseline-live.json

# 5. Compare any two reports of the same kind
go run ./cmd/scanbench compare scratch/baseline-pipeline.json scratch/candidate-pipeline.json
go run ./cmd/scanbench compare -markdown scratch/baseline-match.json scratch/candidate-match.json
```

Use HTTPS for the live API. HTTP is allowed only for explicit loopback URLs.
Live runs require an explicit admin password, either through
`SILO_BENCH_PASSWORD` or `-pass`. On a fresh server, the benchmark uses that
password to create the administrator.

## Pipeline

| Workload | Movies | Episodes | For |
|---|---|---|---|
| `tiny` | 60 | 120 | trying a change, about 15 seconds |
| `small` | 500 | 500 | a home server |
| `medium` | 24,000 | 100,000 | costs that grow with library size |
| `full` | 200,000 | 1,000,000 | rescans of a prepared catalog (`-from-db`) |

| Pass | What it scans |
|---|---|
| `first` | the full library into an empty catalog |
| `noop` | everything, unchanged, for the first time after `first` (or after an update with `-from-db`) |
| `noop_again` | the same again; reported separately because later scans can skip work the first settled |
| `subtree` | one unchanged title folder |
| `upgrade` | one title folder where a better file with a new name replaced the old one, as Radarr and Sonarr do |
| `new_file` | one new movie, or one new episode of a known show |
| `new_season` | the next season of a known show (TV only) |

Short passes repeat, and printed summaries report figures per operation, except
peaks, percentages, and page times. Counting and CPU measurement continue until
Silo is idle again, so they include local artwork copies and availability
updates that finish after the scan returns.

- Use the FFprobe that Silo ships (`-ffprobe`). Another version makes the
  scanner run it more often.
- Use PostgreSQL 18 with an `en_US.UTF-8` database, matching Silo's image.
  A `C` collation hides sorting costs. The report records both version and
  collation.
- `-provider-delay 150ms` sets the median provider delay, with varied waits per
  request. The same request always waits the same time across runs.
  `-provider-rate 40` sets TMDB's requests per second and gives TVDB a quarter
  of that, matching both real plugins (40 for TMDB, 10 for TVDB).
  Like the real TMDB and TVDB plugins, the stub plugins cache title details and
  episode lists for five minutes up to a size limit, but never searches,
  lookups by another provider's ID, or season artwork. Every scan starts with an
  empty cache, because on a real server the next scan usually comes hours later.
- `-library-dir` keeps the generated files for reuse. Runs that add no files
  (`-passes` without `upgrade`, `new_file`, and `new_season`) can share it.
  `-prepare` generates the files in `-library-dir` and migrates the template
  database without running a benchmark. The clips are copied by the kernel, so a
  file system that can share blocks between files, such as XFS or Btrfs, stores
  the `full` workload's 1.2 million clips in about 15 GB. Creating that many
  files is heavy: do it on a machine that nobody else needs. A third of the
  titles have NFO files and artwork next to them, but only 1% in `full`.
- `-from-db` copies a catalog that an earlier run made with
  `-passes first -keep-db`, instead of scanning everything first. Titles in it
  that wait for another match attempt are held back for a day, so that every run
  does the same work.
- `-settled` runs `VACUUM ANALYZE` between passes. Without it, passes see the
  statistics a server has right after a large import.
- `-pg-cpu-stat` takes PostgreSQL's cgroup `cpu.stat` file and adds PostgreSQL
  CPU time, plus peak memory from the `memory.stat` file beside it (process
  memory plus shared memory counted once, without the kernel's file cache).
  `-storage-counters` adds storage call counts; see [storage.bt](storage.bt).
- `-pass-profiles` writes a Go CPU profile of each pass into a folder (under a
  `-label` subfolder when `-label` is set).
- The JSON report lists what PostgreSQL spent on each statement when
  `pg_stat_statements` is loaded. Set `pg_stat_statements.track_planning = on`
  on a throwaway server to include planning time, which can exceed execution
  time.
- `-folders 4` spreads each library across four root folders, which Silo
  matches in parallel during the scan.
- `-browse` reads library pages during every pass through both Silo's
  connection pool and a separate pool, and reports how long pages took on each.
  How often Silo's pool was full is always reported, even without `-browse`.
- `-second-server match` starts a second server on the same database to run the
  match task during every scan (once a second in `pipeline` instead of every 30
  seconds; every 50 ms in `random`). `-second-server scan` scans the TV library
  on the second server while the first scans movies; it requires both libraries
  and `-passes` without `new_season`. Both servers' work is added up, except that
  peak memory is the larger of the two, and wall time runs until both finish.
  `scanbench random` accepts `match`, and `scanbench parity` forwards
  `-second-server match` after `--`.
- `-library-view` scans through another path, such as a network mount of
  `-library-dir`. The harness still generates files in `-library-dir` and never
  reads through the mount. `-idle 65s` waits before each scan so cached mount
  attributes expire.
- `-turn-file` lets an external script hand the machine to other runs while
  this run waits. See `turn.go`.
- Warnings and errors that Silo logs are counted in the report. Check them
  first when a figure is surprising.
- The first run on a PostgreSQL server creates and migrates a
  `scanbench_template_*` database and keeps it. Drop it when you are done.

The harness does not drain queued provider artwork or look up people, and it
runs without a file watcher, scan queue, realtime events, or playback traffic.

## Comparing two revisions

`scanbench ab` alternates two binaries over one workload and prints each
metric's median and range. It also compares their catalogs after each pass, or
once after the last pass with `-from-db`. Each table of each head run should
match that table in some base run, and the tables that link files to titles must
match the same base run. If only some head runs do, the report says how many and
shows the rows that differ: the change is wrong now and then, or both builds
have a rare race.

Both binaries must be built with the same harness: copy `internal/scanbench` and
`cmd/scanbench` over the older revision before building it. The comparison
checks this, so pass the revision and harness ID when building each binary:

```bash
pkg=github.com/Silo-Server/silo-server/internal/scanbench
harness=$(cat internal/scanbench/*.go cmd/scanbench/*.go | sha256sum | cut -c1-10)
go build -trimpath -o scanbench-main \
  -ldflags "-X $pkg.buildRevision=<revision> -X $pkg.harnessID=$harness" ./cmd/scanbench

scanbench ab -base ./scanbench-main -head ./scanbench-change -rounds 5 \
  -out-dir scratch/ab -- -workload small -library-dir scratch/small
```

Read the counts first. Statements, rows written, storage calls, and provider
requests barely change between runs of the same build, while times depend on
other activity on the machine. The report shows machine load and warns when it
is too high. `-counts-only` omits times and every other figure that needs a
quiet machine (CPU, write-ahead log, and load). To run rounds in parallel,
start one process per round with `-rounds 1`, its own `-library-dir`, and its
own `-first-round`: odd rounds start with `-base` and even rounds start with
`-head`, so both builds face the same machine load. Run with `-report-only`
afterward to combine all rounds into one report.

If the two builds have different migrations, `scanbench ab` and
`scanbench parity` create a shared template database with the migrations both
builds have in common, copy it for each build, and apply each build's remaining
migrations on top.

`scanbench parity` compares the catalogs that two binaries build from random
libraries containing odd names, split films, multiple versions, symbolic links,
damaged files, and changes between scans. It compares every database table;
the rules for what may differ are listed in `dump.go`. Tables and columns that
only one build has are listed, not compared. `-films-in-shows` also puts films
into shows' folders in the mixed library, before the first scan and between
later scans. Silo then links the episodes to either the film or the show by
chance, so this flag is off by default.

```bash
scanbench parity -base ./scanbench-main -head ./scanbench-change -seeds 8 \
  -dir scratch/parity
```

Silo's workers race, so one build can catalog an odd library in more than one
way. A few kinds of rows depend only on which worker was first (see
`dumpRacingRows` in `dump.go`). One build may lack such a row. The output counts
them for both builds over all seeds: if one build has more on most seeds, the
change caused it.

When a seed differs, `scanbench parity` reruns both builds up to `-tries` times
in total (default 3) and passes the seed if each table of one head run matches
that table in some base run. For each round, the tables that link files to
titles must match the same base run. If no runs match, but the base differs from
itself in the same tables, it marks the seed inconclusive. The output names
every retried or inconclusive seed. Compare the base with itself to see how
often that happens without a change.

## Comparing offline matches

Use the same named, versioned corpus and runtime validation coverage for both
runs. The report hashes the parsed cases, including candidate order and
expectations. JSON formatting, report labels and timing iterations can differ.
Run `scanbench match` again to replace reports that lack `corpus_sha256`.

## Comparing live workloads

Use the same libraries, media and benchmark phases for both runs, even when
you omit the manifest. After timing, the benchmark fingerprints each scanned
library's relative file paths, kinds and sizes. Copies count separately.
Library IDs and mount prefixes can differ. The comparison also checks scan
mode and people sampling settings. Regenerate older reports without a workload
fingerprint using `scanbench live`.

The scan summary counts files and episodes across the entire server. Only
the selected libraries contribute to the workload fingerprint. The summary
includes the number of failed scans and omits their error messages.

Direct the live run to one server process. Task state is local to that process.
The benchmark waits for the artwork task to finish backfill before checking
the queue. Runs selecting more than 128 libraries need permission to create
temporary PostgreSQL tables. The selection stays on the connection for one
query and is dropped at commit.

Artwork outcomes count each job for an item in the selected libraries once,
including its season, episode and localized images. The window runs from the
scan baseline until those libraries have no queued or running artwork jobs.
This includes work completed during scanning and excludes older outcomes.
Person jobs and the artwork directory size still cover the entire server.
Regenerate live artwork reports that lack `non_person_scope` before comparing.

## Live accuracy

Pass the same manifest file to both runs. Include only the libraries and titles
under test. Each entry identifies a title folder directly under a configured library root and its TMDB ID. To check for
missing or extra files, include every primary video in a `files` object keyed by
its path relative to that folder. For series, include the season number and first
episode number for each file.

```json
{
  "movies": [{"folder": "Film (2020)", "id": 1, "files": {"Film.mkv": {}}}],
  "series": [{"folder": "Show", "id": 2, "files": {
    "Season 01/Show.S01E01.mkv": {"season": 1, "episode": 1}
  }}]
}
```

A folder counts as correct only when every file agrees. Without a file list the
report flags limited coverage and checks title IDs on observed files only. A
missing folder or file stays in the totals. Unexpected files and matches appear
separately. `scanbench compare` rejects reports with inconsistent manifest
coverage or different manifest hashes.

## Complementary CI regression gate

For exact no-op rescan statement and tuple-write regression budgets in CI, see
`TestScanCostNoopRescanDB` in `internal/metadata/scan_cost_db_test.go`.
