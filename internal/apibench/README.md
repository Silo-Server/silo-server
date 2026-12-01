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

`catalog_list`, `catalog_search`, `home_sections`, `playback_start`,
`playback_replan`, `playback_progress`, `progress_write`, and
`jellycompat_browse`, all on `/api/v2` (and the Jellyfin surface for the last).
The example plan under `testdata/plan.example.json` names all of them; copy it
and fill in the `${SILO_BENCH_*}` environment references. Its playback bodies
(`playback-start.json`, `playback-replan.json`, `playback-progress.json`,
`playback-stop.json`) sit next to the plan; `body_file` resolves relative to
the plan file's directory. `TestExamplePlanMatchesContract` validates every
request the example plan makes against `contracts/api/v2/openapi.json`, with
its variables filled in, so a contract change that breaks a body fails the
test.

## Plan fields

Top level: `native_base_url`, `jellycompat_base_url`, `metrics_url`,
`bearer`, `profile_id`, `emby_token`, `identities`, `concurrency`,
`duration`, `warmup`, `cache_state`, `label`, `paths`.

A path is a request (`name`, `surface`, `method`, `url`, `headers`, `body` or
`body_file`) plus:

| Field | Meaning |
| --- | --- |
| `expect` | `{"status": [200, 204], "json": [{"path": "outcome", "equals": "applied"}, {"path": "items", "min_len": 1}]}`. A response whose status is not listed, or that fails a check, counts as failed. Without `status`, any 2xx is ok. A check with neither `equals` nor `min_len` only requires the value to exist. |
| `capture` | `[{"name": "plan_id", "json": "playback_plan.plan_id", "append": false, "when": {"json": "outcome", "equals": "playable"}}]`. Reads a value from an ok response into the worker's `${name}`. The path is dotted, and integer segments index arrays (`MediaSources.0.Id`). `append` builds a list instead (for `teardown_each`). `when` takes the capture only from responses that pass the check; one that fails it leaves the variable as it was. An ok response that lacks the field clears a non-`append` variable, so a later step never acts on an earlier response's value. |
| `capture_session_id` | Shorthand for `{"name": "session_id", "json": "session_id"}`. |
| `setup` | Steps each worker runs once before its warm-up. A step that fails marks the worker failed; its reason is listed in `setup_failures`, and the worker neither measures nor runs `teardown`. |
| `teardown` | Steps each worker runs once after the measured window. |
| `teardown_each` | `{"over": "<list>", "as": "<var>", "step": {...}}` runs the step once per element of the worker's captured list, with the element bound to `${var}`, then empties the list. It runs before `teardown`. |
| `after_each` | A step run after every ok warm-up and measured request of the worker whose non-`append` captures all took a value from that response, so it acts only on what that response opened. Use it to stop each playback session right after its measured start, so a worker holds one live session at a time instead of hitting the account's stream limit. If it fails, the worker stops, rather than opening another session on top. It runs on the teardown grace context, so an interruption still lets it finish. A named `after_each` is timed and reported with phase `after`. The path's allocation and database deltas then cover both, marked `includes_after_each`. |
| `warmup` | Overrides the plan's `warmup` for this path; `0` turns it off, as a stateful path needs. |
| `max_requests` | Stops each worker after this many measured requests, or at the end of `duration`, whichever comes first. |
| `once` | Shorthand for `max_requests: 1` with no warm-up. |
| `identities` | Restricts the path to the named plan identities. |

A step is `{name?, surface?, method, url, headers?, body? | body_file?,
capture?, expect?}` and targets the path's surface unless it names its own.
A step with a `name` is timed: it gets its own report entry under that name,
with phase `setup` or `teardown`, and its own request-log lines. Unnamed steps
are not timed.

Warm-up is per worker: each worker sends `warmup` requests (discarded,
captures still apply) before the measured window. Versions before
`schema_version` 2 sent `warmup` requests in total, from one goroutine.

Teardown also runs when the run is interrupted (SIGINT, SIGTERM, or a
canceled context). It then gets 30 seconds more, after which the remaining
requests are cut off. The partial report is still written, with
`interrupted: true`, and the command exits 130.

### Variables

`${NAME}` references are resolved in two passes:

- When the run starts, references to environment variables are replaced in
  URLs, headers, and bodies. Reserved names, capture names, identity var
  names, `teardown_each` names, and names the environment does not define are
  left alone, so a stray `seq` in the environment cannot replace `${seq}`.
- Credentials (`bearer`, `profile_id`, `emby_token`, top-level or per
  identity) expand from the environment only, at load, and never from request
  variables, so a token written as `${run}` is not replaced with the run ID.
  A credential still naming an unset variable fails the request instead of
  being sent.
- For every request (setup, warm-up, measured, teardown), the rest are
  resolved from the list below. A name that is still unresolved fails that
  request (counted in `requests`, `errors`, and `failed`, never sent blank)
  and stops the worker's measured loop.

| Variable | Value |
| --- | --- |
| `${seq}` | The worker's request number in this path, from 1, increasing across setup, warm-up, measurement, and teardown |
| `${uuid}` | A fresh UUIDv4 per request |
| `${worker}` | The worker's index in this path, across all identities |
| `${run}` | One id for the whole run, reported as `run_id` |
| `${identity}` | The worker's identity name (empty without identities) |
| `${<capture>}` | The worker's last captured value; captures persist across paths for the same identity and worker index |
| `${<identity var>}` | From the identity's `vars` |

### Identities

```json
"identities": [
  { "name": "heavy", "bearer": "${SILO_BENCH_HEAVY_BEARER}", "profile_id": "${SILO_BENCH_HEAVY_PROFILE}",
    "emby_token": "${SILO_BENCH_HEAVY_EMBY}", "headers": { "User-Agent": "bench-heavy" },
    "vars": { "series_id": "...", "jf_user_id": "..." } },
  { "name": "light", "bearer": "${SILO_BENCH_LIGHT_BEARER}", "profile_id": "${SILO_BENCH_LIGHT_PROFILE}" }
]
```

With identities, each path runs `concurrency` workers per participating
identity at the same time, over one measured window. A worker keeps its
identity for setup, measurement, teardown, and captures, and sends only that
identity's credentials. Identity headers apply after the surface's auth
headers and the path's own headers, so an identity can set its own
`User-Agent` or `X-Emby-Authorization` device id. Without `identities`, the
top-level `bearer`, `profile_id`, and `emby_token` form one unnamed identity
and the run behaves as before.

### Example: a playback lifecycle

`playback_start` reads the server's installation ID in setup, measures up to
five starts per worker, and stops each session right after its start, so a
worker holds one live session and the account's stream limit never answers.
The stops are timed as `playback_stop`. Each start names a fresh attempt
(`"playback_attempt_id": "bench-attempt-${run}-${worker}-${uuid}"` in
`playback-start.json`):

```json
{
  "name": "playback_start", "surface": "native", "method": "POST", "url": "/api/v2/playback/start",
  "body_file": "playback-start.json", "warmup": 0, "max_requests": 5,
  "expect": { "status": [201], "json": [{ "path": "outcome", "equals": "playable" }] },
  "setup": [{ "method": "GET", "url": "/api/v2/playback/capabilities",
              "capture": [{ "name": "installation_id", "json": "installation_id" }] }],
  "capture": [{ "name": "session_id", "json": "session_id" }],
  "after_each": { "name": "playback_stop", "method": "DELETE", "url": "/api/v2/playback/${session_id}",
                  "body_file": "playback-stop.json",
                  "expect": { "status": [200], "json": [{ "path": "outcome", "equals": "stopped" }] } }
}
```

`playback_progress` starts one session per worker in setup, measures progress
writes with an increasing `sequence` (`"sequence": ${seq}` in
`playback-progress.json`), and requires `outcome: applied`. A
`stale_sample` or `replayed` answer is a 200 but counts as failed:

```json
{
  "name": "playback_progress", "surface": "native", "method": "POST",
  "url": "/api/v2/playback/${session_id}/progress", "body_file": "playback-progress.json", "warmup": 0,
  "expect": { "status": [200], "json": [{ "path": "outcome", "equals": "applied" }] },
  "setup": [{ "method": "GET", "url": "/api/v2/playback/capabilities",
              "capture": [{ "name": "installation_id", "json": "installation_id" }] },
            { "method": "POST", "url": "/api/v2/playback/start", "body_file": "playback-start.json",
              "expect": { "status": [201], "json": [{ "path": "outcome", "equals": "playable" }] },
              "capture": [{ "name": "session_id", "json": "session_id" }] }],
  "teardown": [{ "method": "DELETE", "url": "/api/v2/playback/${session_id}", "body_file": "playback-stop.json" }]
}
```

## Running

Not part of CI. It needs a reachable server and, for query counts, a read-only
DSN for that server's database in `SILO_BENCH_DATABASE_URL` (or `-db`). The
harness only reads `pg_stat_*` views; it never migrates or truncates, which is
why it does not share the executor's `SILO_SCENARIO_DATABASE_URL`. The DSN is
read after flag parsing and is never a flag default, so `-h` and usage errors
do not print it.

```
SILO_BENCH_BEARER=... SILO_BENCH_PROFILE_ID=... SILO_BENCH_DATABASE_URL=... \
go run ./cmd/apibench -plan internal/apibench/testdata/plan.example.json \
    -out /tmp/v2-baseline.json -metrics http://127.0.0.1:8080/metrics \
    -concurrency 8 -duration 30s -label v2-baseline \
    -request-log /tmp/v2-baseline.requests.ndjson
```

Run the same plan against the candidate with another `-label` in the same
environment, cache state, and dataset, then compare the two reports.
Streaming byte delivery is measured separately; it bypasses the JSON API.

### Request log

`-request-log FILE` writes one NDJSON line per timed request (measured
requests and named setup/teardown steps; not warm-up or unnamed steps):

```json
{"path":"playback_progress","phase":"measure","identity":"heavy","worker":3,"seq":17,"request_id":"…","status":200,"ms":4.2,"ok":true,"started_at":"…"}
```

`request_id` is the response's `X-Request-ID` header, which the `/api/v2`
listener sets, so a slow or failed sample can be found in the server's
request log. Jellyfin-surface responses may not carry it; it is then empty.

## Report shape

`schema_version` (2), `run_id`, `label`, `started_at`, `finished_at`,
`cache_state`, `concurrency`, `duration`, `target` (base URLs, which samplers
were live, and the identity names), `interrupted`, `notes`, and `paths[]`.
Credentials never appear in the report.

Each `paths[]` entry covers one name, phase, and identity:

- `name`, `phase` (`measure`, or `setup`/`teardown` for named steps),
  `surface`, `method`, `url`.
- `identity`: the identity's name, or `*` for the aggregate of all
  identities. Absent when the plan lists no identities. With identities, each
  path reports one entry per identity, then the aggregate.
- `started_at`, `finished_at`: the measured window (after warm-up), shared by
  every identity of the path. For a setup or teardown step they are its first
  and last sample.
- `requests`, `errors`, `status_counts`, `elapsed`, `throughput_rps`,
  `response_bytes`: as in schema 1. `errors` still counts transport failures
  and statuses of 400 and above; it now also counts requests not sent because
  a variable was unresolved.
- `ok`, `failed`: `requests` split by the path's `expect` rules.
- `latency`: percentiles over ok samples only. Schema 1 included failed
  responses.
- `failure_samples`: up to five failed requests, each with its status, the
  first 200 bytes of its body, and the transport error or failed check.
- `allocations`, `database_queries`: as in schema 1, on the measured entry
  (the aggregate when identities are used); the server cannot split them by
  identity.
- `setup_failures`: one line per worker whose setup failed.
- `skipped`, `skip_reason`: why the path did not run (both carry the same
  text): no jellycompat URL, no `session_id` captured by an earlier path, or
  setup failed for every worker.
