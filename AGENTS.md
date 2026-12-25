# Silo Server

The Go server starts in `cmd/silo`. Domain packages live in `internal/`, the React app in
`web/src/`. Fix behavior in the owning package, reuse existing logic, and report unrelated
problems separately. For plugins, distinguish the host runtime here from the SDK, catalog and
individual plugin repositories. Library kinds are core. Plugins implement provider
interfaces such as metadata, subtitles and watch tracking.

## What Silo is

Silo serves read-only media libraries from a single node or a cluster. Design for large
libraries, retries, partial streams and node loss. Movies and Series are the 1.0 focus. Keep
Books libraries (audiobooks and ebooks as editions of one book) and Audiobookshelf
compatibility available as beta, outside 1.0 acceptance and the 1.0 support promise. See
[scope](docs/architecture/v1-scope.md#library-scope).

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

Run focused tests while iterating, e.g. `go test -trimpath -count=1 ./internal/<pkg>/...`.
Pass `-trimpath` to direct `go build`, `go test` and `go vet` calls so worktrees share compiled
packages, and `-count=1` to tests so a pass can't come from another worktree. `make` targets
do both. Use
`make lint-changed` for Go. Allow lint runs to queue. Never use `--allow-parallel-runners`. Format
touched Go files with gofmt or goimports and web files per `web/.prettierrc`. See the Makefile
for build and dev commands.

New or extended regression tests must fail before the fix and pass after it. Before adding
tests, read [Decide what to test](CONTRIBUTING.md#decide-what-to-test). Cover unique,
consequential failures. Wait on observable state. Explain necessary Go skips with `t.Skip` and
keep `WEBTEST_KNOWN_FAILURES` empty. Before a PR, run [validation](CONTRIBUTING.md#validate-your-change)
and get independent review for nontrivial changes.

## API contract rules

Use [the native API contract](docs/architecture/api-contract.md). Target `/api/v2`, which
locks at 1.0. Design for additive changes, expose capability endpoints for new features and update the
relevant `docs/*-api.md`. On the main listener, retired v1 routes return 410 except for
`GET /api/v1/health` and `GET /api/v1/ready`. Never add v1 routes. Check Jellyfin compatibility for
shared behavior.

## Cross-client parity

For behavior users notice, check Apple, Android, Roku and Web. Record gaps
[in the PR](CONTRIBUTING.md#cross-client-parity). If the manual becomes inaccurate,
[describe the correction in the PR](CONTRIBUTING.md#update-the-user-manual).

## Translations

For interface text and server labels, follow [Adding a string](docs/architecture/i18n.md#adding-a-string)
and the [web guide](web/src/i18n/README.md). Follow the
[catalog PR and release process](https://github.com/Silo-Server/silo-translations/blob/main/CONTRIBUTING.md#adding-or-changing-english).
Preserve stored data and reuse a key only if meaning and English match. Never edit
generated locales or handwrite translations. Use `--local` during development, then
sync the released catalog with `--version` and commit generated files and both pins.
Check web text under `en-XA`.

## 1.0 validation

When fixing a named validation case, walk its steps. Before PR submission check affected
passed cases and fill `Validation tasks:`. Report missing coverage. A regression blocks merge.
Preserve validators’ issue bodies, results, checkboxes and board status.

## Writing

Check public content before applying the [repository unslop skill](.agents/skills/unslop/SKILL.md)
to issue and PR titles and bodies, including updates.

## Pull requests

For bug fixes, proceed without asking to open an issue. Link an existing
report when relevant. Apply submission rules to the pull request author.
For a feature, check [eligibility and issue requirements](CONTRIBUTING.md#contributor-eligibility) before
implementation. Check for competing work in issue comments and linked PRs.
Open a PR only at the developer’s request or through an authorized workflow. Follow
[submission](CONTRIBUTING.md#open-the-pull-request) and the
[template](.github/PULL_REQUEST_TEMPLATE.md), including evidence and AI disclosure.

For visible changes, check [evidence requirements](CONTRIBUTING.md#show-visible-changes)
before editing so you can capture the original state. Treat commits, posts and
attachments as public. Exclude secrets, personal data, private infrastructure,
local paths, raw output and private media. Agents keep PR media off GitHub and
out of git. The only private link allowed is one `Evidence:` line to
evidence.siloserver.org in a PR or validation handoff.
