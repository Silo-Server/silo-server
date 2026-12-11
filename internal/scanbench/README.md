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
   must-reject guardrails), or a custom `-corpus <file.json>`.
2. **Subsystem micro-benchmarks (`go test -bench=. ./internal/scanbench/...`)**
   — measures pure CPU/alloc cost of `naming` parsing, match candidate scoring,
   `imageutil` (`Thumbhash` + WebP Q90 variant ladders via libvips), and real
   `scanner.ProbeFile` (`ffprobe` subprocess overhead on MKV and MP4 clips).
3. **In-process PostgreSQL pipeline (`scanbench pipeline`)** — drives the real
   `scanner.Scanner`, `metadata.MatchWorker`, `metadata.MetadataService` (with a
   deterministic in-memory provider), and `libraryingest.Executor` against an
   isolated temporary PostgreSQL database across four passes per library kind:
   `first`, `noop`, `incremental` (+5% new files), and `subtree`. Records wall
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

Live runs require an explicit admin password, either through
`SILO_BENCH_PASSWORD` or `-pass`. On a fresh server, the benchmark uses that
password to create the administrator.

## Complementary CI regression gate

For exact no-op rescan statement and tuple-write regression budgets in CI, see
`TestScanCostNoopRescanDB` and `BenchmarkScanCost` in
`internal/metadata/scan_cost_db_test.go` and
`internal/metadata/scan_cost_bench_test.go`.
