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
3. **In-process PostgreSQL pipeline (`scanbench pipeline`)** — drives the real
   `scanner.Scanner`, `metadata.MatchWorker`, `metadata.MetadataService` (with a
   deterministic in-memory provider), and `libraryingest.Executor` against an
   isolated temporary PostgreSQL database. After `first`, `noop`, `incremental`
   and `subtree`, TV also runs `new_season` on an unseen show's season folder.
   Every pass checks the whole library against generated paths, provider IDs,
   seasons and episode numbers. Multi-episode files link to the first episode.
   Records wall
   time, per-phase SQL statements, top queries, `pg_stat_user_tables` tuple
   writes, `ffprobe` call counts, provider RPC counts, Go heap/alloc deltas, and
   match accuracy. Supports `-real-probe`, `-cpuprofile`, and `-memprofile`.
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

# 3. In-process Postgres pipeline benchmark (fake ffprobe, fast)
SILO_BENCH_DATABASE_URL="postgres://..." \
  go run ./cmd/scanbench pipeline -movies 100 -series 20 -episodes-per-series 10 \
    -label baseline -out scratch/baseline-pipeline.json

#    With real ffprobe on generated MKV clips and Go CPU/heap profiles:
SILO_BENCH_DATABASE_URL="postgres://..." \
  go run ./cmd/scanbench pipeline -movies 50 -series 10 -episodes-per-series 10 \
    -real-probe -cpuprofile scratch/pipe-cpu.pb.gz -memprofile scratch/pipe-heap.pb.gz \
    -label baseline-realprobe -out scratch/baseline-pipeline-realprobe.json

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
`TestScanCostNoopRescanDB` and `BenchmarkScanCost` in
`internal/metadata/scan_cost_db_test.go` and
`internal/metadata/scan_cost_bench_test.go`.
