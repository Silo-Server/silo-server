# Silo Server

The Go server starts in `cmd/silo`. Domain packages live in `internal/`, the React app in
`web/src/`. Fix behavior in the owning package, reuse existing logic, and report unrelated
problems separately. For plugins, distinguish the host runtime here from the SDK, catalog and
individual plugin repositories. Library kinds are core. Plugins implement provider
interfaces such as metadata, subtitles and watch tracking.

## What Silo is

Silo serves read-only media libraries from a single node or a cluster. Design for large
libraries, retries, partial streams and node loss. Movies and Series are the 1.0 focus. Keep
audiobooks, ebooks and Audiobookshelf compatibility available as beta. Preserve their current
scope through 1.0. See
[scope](docs/architecture/v1-scope.md#library-scope-books-deferred).

## Priorities

Prefer simple changes that preserve correctness, performance and recovery across nodes. A
catalog item can have multiple files. Distinguish login sessions from playback sessions and
libraries from Home sections.

## Non-goals

Read [non-goals](docs/non-goals.md) before work near these boundaries. Exclude live TV,
tuners, IPTV, EPG/XMLTV guide feeds, DVR, `.strm` and equivalent remote shortcuts across core,
plugins and clients. Silo reads media. Leave deletion, moves and renames to other tools.

## Gotchas

- Use `make migrate-create NAME=...` for Goose SQL in `migrations/sql/`. Preserve all shipped
  versions. Never run `goose fix`, renumber migrations or create paired up/down files.
- Encrypted settings bind ciphertext to the key name. Never rename those rows in SQL.
- Profiles share a login account. A primary household profile does not imply server admin
  rights.
- Keep secrets and deployment details in ignored local configuration. Use `.silo-dev.env` and
  `scripts/silo-dev doctor` for a selected dev deployment. Set `VITE_API_PROXY_TARGET` in
  `web/.env.local` before running Vite against a remote backend.
- Put durable engineering decisions in `docs/architecture/` and keep plans in ignored scratch.
  Use paths relative to the repository. Operator guidance belongs on siloserver.org except the
  existing `docs/update-to-1.0.md` draft.

## Building and verifying

Run focused tests while iterating, e.g. `go test ./internal/<pkg>/...`. Use
`make lint-changed` for Go. Allow lint runs to queue. Never use `--allow-parallel-runners`. Format
touched Go files with gofmt or goimports and web files per `web/.prettierrc`. See the Makefile
for build and dev commands.

New or extended regression tests must fail before the fix and pass after it. Before adding
tests, read [Decide what to test](CONTRIBUTING.md#decide-what-to-test). Cover unique,
consequential failures. Wait on observable state. Explain necessary Go skips with `t.Skip` and
keep `WEBTEST_KNOWN_FAILURES` empty. Before opening a PR, run [Validate your
change](CONTRIBUTING.md#validate-your-change) and get independent review for nontrivial
changes.

## API contract rules

Use [the native API contract](docs/architecture/api-contract.md). Target `/api/v2`, which
locks at 1.0. Design for additive changes, expose capability endpoints for new features and update the
relevant `docs/*-api.md`. On the main listener, retired v1 routes return 410 except for
`GET /api/v1/health` and `GET /api/v1/ready`. Never add v1 routes. Check Jellyfin compatibility for
shared behavior.

## Cross-client parity

For behavior users can observe, check Apple, Android, Roku and Web. Record each gap or reason a
client is unaffected. When the PR opens, search for each gap in the affected client’s
repository. Add to an existing issue or open a parity issue. This step is part of the
authorized PR workflow unless the user limits publication. Use
`Parity: <behavior> (from Silo-Server/silo-server#NNN)` and link the PR and implementation.
When you can build and verify the other client, get approval for its PR and link it
from the issue.
Record outcomes on `Other clients:`. If the change leaves the manual inaccurate or incomplete,
open or update a siloserver.org issue as described in [Update the user
manual](CONTRIBUTING.md#update-the-user-manual).

## Translations

For new or changed interface text, including server labels, read
[Adding a string](docs/architecture/i18n.md#adding-a-string) and the
[web guide](web/src/i18n/README.md). Keep stored data stable. Reuse a key only
when its meaning and English match. Never edit generated locales or write translations
by hand.

For this change’s keys only, open the Silo-Server/silo-translations PR without asking.
Follow its CONTRIBUTING for separate English and `make translate` commits. Use
`--local` until release. Ask on overlapping keys, requested changes or checks you
cannot fix. When checks pass, merge if authorized or get maintainer help. Wait for
release, sync with `--version` and commit generated files and both pins. Check the
web UI under `en-XA`.

## 1.0 validation

When fixing a named validation case, walk its steps. Before PR submission check affected
passed cases and fill `Validation tasks:`. Report missing coverage. A regression blocks merge.
Preserve validators’ issue bodies, results, checkboxes and board status.

## Writing

Before creating or updating an issue or PR, check public content first. Apply the [repository
unslop skill](.agents/skills/unslop/SKILL.md) to the title and body. Write plainly and
preserve exact identifiers, quotations and evidence.

## Pull requests

Open only on a developer request or an explicitly invoked workflow that authorizes it. Check
comments and linked PRs first. Raise a collision before starting duplicate work. Keep one
concern per PR. Follow [eligibility](CONTRIBUTING.md#pull-requests), [submission
requirements](CONTRIBUTING.md#open-the-pull-request), the
[template](.github/PULL_REQUEST_TEMPLATE.md) and [AI disclosure](docs/ai-contributions.md).

Treat commits, comments, PRs, issues and attachments as public. Exclude private
infrastructure, local paths, report links, credentials, identities, private media, private
working notes and raw output. Use neutral placeholders. Describe checks with steps, build and
results. For visible changes follow [the evidence
requirements](CONTRIBUTING.md#show-visible-changes). Keep media off GitHub and out of git. The
only permitted private link is one `Evidence:` line to evidence.siloserver.org on a PR or
validation handoff. If the evidence CLI exits 4, ask the developer to run
`npx @silo-server/evidence login`. Never approve the login or read its saved key.
