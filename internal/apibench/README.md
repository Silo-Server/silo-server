# apibench — hot-path performance harness

Drives the named API hot paths against a running Silo server and writes a JSON
report. It measures; it does not judge. Budgets and material-regression
thresholds are maintainer execution input (plan input 6) and are applied by
whoever compares two reports.

Commands assume the repository root is the cwd.

## What it records

Per path: request count, error count, status counts, elapsed window,
throughput (req/s), latency p50/p95/p99/max/mean (ms), and response bytes
(total/mean/max). With `-metrics` it also records the server's Go allocation
deltas over the window (`go_memstats_mallocs_total`,
`go_memstats_alloc_bytes_total`, and per-request averages). With `-db` it
records database activity deltas from `pg_stat_database` (`xact_commit`,
`tup_returned`, `tup_fetched`) and, when `pg_stat_statements` is installed,
total statement calls per request. Both are scoped to the DSN's database and
the statement count leaves the sampler's own queries out (they carry an
`apibench_sampler` alias, which survives `pg_stat_statements` normalization
where a comment would not); other clients of the same database inside the
window still count. A source that is not configured is absent from the
report rather than reported as zero.

## Named hot paths

`catalog_list`, `catalog_recent`, `catalog_search`, `watch_history`,
`home_sections`, `series_episodes`, `playback_start`, `playback_replan`,
`progress_write`, `jellycompat_browse`. The example plan under
`testdata/plan.example.json` names all ten; copy it and fill in the `${...}`
environment references, which expand in URLs and bodies:
`SILO_BENCH_BEARER`, `SILO_BENCH_PROFILE_ID`, `SILO_BENCH_EMBY_TOKEN`,
`SILO_BENCH_SEARCH_TERM`, `SILO_BENCH_SERIES_ID`, and
`SILO_BENCH_MEDIA_ITEM_ID`. An unset reference stays in the request as
written. The two playback paths read their bodies from `playback-start.json`
and `playback-replan.json` next to the plan (`body_file` resolves relative to
the plan file's directory). Those bodies predate the current v3 start
contract, which takes a string `file_id` and per-delivery capabilities, so the
server rejects them with 422 until they are updated from a current client
request. Playback start captures `session_id` from its first response so
replan can target it. Mutating paths use `"once": true` so they run one
request per worker instead of the full window.

## Running

Not part of CI. It needs a reachable server with rate limiting off
(`ratelimit.enabled` false, then a restart): otherwise most requests come back
429 and the report measures the limiter. For query counts it also needs a read-only
DSN for that server's database in `SILO_BENCH_DATABASE_URL` (or `-db`). The
harness only reads `pg_stat_*` views; it never migrates or truncates, which is
why it does not share the executor's `SILO_SCENARIO_DATABASE_URL`. The DSN is
read after flag parsing and is never a flag default, so `-h` and usage errors
do not print it.

```
SILO_BENCH_BEARER=... SILO_BENCH_PROFILE_ID=... SILO_BENCH_DATABASE_URL=... \
go run ./cmd/apibench -plan internal/apibench/testdata/plan.example.json \
    -out /tmp/baseline.json -metrics http://127.0.0.1:8080/metrics \
    -concurrency 8 -duration 30s -label baseline
```

Run the same plan against the candidate with `-label candidate` in the same
environment, cache state, and dataset, then compare the two reports.
Streaming byte delivery is measured separately; it bypasses the JSON API.

## Library size

A query that is fast on a small library can be slow on a large one. Measure
a change that touches catalog, home, history, or search queries at more than
one size. `go run ./cmd/catalogsynth -tier <small|medium|large|xlarge>` writes
a synthetic catalog of up to 200,000 movies and 1,000,000 episodes; import it
into a disposable deployment, as its package comment describes, and run the
baseline and candidate against the same import.

## Report shape

`schema_version`, `label`, `started_at`, `finished_at`, `cache_state`,
`concurrency`, `duration`, `target` (base URLs plus which samplers were live),
and `paths[]` with the fields above. Credentials never appear in the report.
