# Contributing to Silo

> [!IMPORTANT]
> The most helpful way to contribute to Silo right now is a clear, accurate
> issue. Feature ideas go in
> [Discussions → Ideas](https://github.com/Silo-Server/silo-server/discussions/categories/ideas).
> Check [who can submit a pull request](#pull-requests) before starting work.
> Every pull request needs evidence.

## Why we're asking for issues

Pull requests now arrive faster than we can review them carefully. Reviewing a
change properly means reading every line, checking it against work already in
flight, re-running validation, and owning the result after it merges. Writing
the change ourselves from a precise issue takes less time, and it keeps every
change on one workflow with the same tests and the same review.

This is about review capacity, not the quality of anyone's work, and it applies
whether or not you used AI. We'll revisit it as Silo approaches 1.0. Thank you
for taking the time to write things up well.

## Write a useful issue

Use the [GitHub issue forms](https://github.com/Silo-Server/silo-server/issues/new/choose).
Problems that only affect a native client belong in
[`silo-apple`](https://github.com/Silo-Server/silo-apple) or
[`silo-android`](https://github.com/Silo-Server/silo-android). Search first; if
an issue already covers the problem, add what's new there.

Using Claude Code or Codex? The
[Silo troubleshooting skill](https://github.com/Silo-Server/silo-troubleshooting-skill)
helps you collect these details and drafts the issue, then has independent
reviewers check it against your evidence before you post it.

- One problem per issue.
- Describe what you observed before any theory about the cause.
- Give exact steps to reproduce, expected and actual behavior, the Silo version
  or commit, your deployment, and the clients involved.
- Paste raw logs rather than a summary. Redact credentials, tokens, personal
  data, and private media details, mark each redaction, and leave the rest
  untouched.
- If you found the cause or have a fix in mind, put it under Technical notes,
  apart from what you observed. Point to the files involved; a short code
  excerpt is fine. We may implement it differently.
- Disclose AI use, as described in
  [AI-assisted contributions](#ai-assisted-contributions).

Report security vulnerabilities privately with **Report a vulnerability** on
the repository's Security tab, not in a public issue.

## Suggest a feature

Post feature ideas in
[Discussions → Ideas](https://github.com/Silo-Server/silo-server/discussions/categories/ideas),
not as issues. Search first and upvote an existing idea rather than repeating
it. Describe the problem the feature solves and who it affects, and read
[Project non-goals](docs/non-goals.md) first. Maintainers open an issue for an
idea when they plan to build it or want help building it.

## Pull requests

Authors with triage or higher access can go straight to
[preparing the change](#before-you-start). Everyone follows the validation,
evidence and disclosure requirements.

### Contributor eligibility

These rules apply to authors without triage or higher access.

- You need a merged pull request in a Silo repository or a maintainer’s
  invitation. Until you have a merged pull request, the workflow closes new
  submissions automatically. The inviting maintainer can reopen yours.
- For a feature (`feat`), propose the idea in Discussions → Ideas first.
  In the pull request description, link an issue in this repository that
  a maintainer has labeled `accepted`.
- Open the pull request ready for review. The workflow closes drafts,
  including pull requests converted to drafts.
- If the `Evidence` check still needs evidence after 24 hours, the workflow
  closes the pull request. The clock starts when the PR opens. It restarts
  when a maintainer reopens it or someone marks it ready for review.
  Reopening your own PR as a contributor does not reset the clock.

If the workflow closes your pull request, link it from the bug report or
feature idea. Once you meet the requirements, ask a maintainer to reopen it.

## Before you start

> [!IMPORTANT]
> Only [feature submissions from contributors without triage access](#contributor-eligibility)
> require an issue. Describe the problem, who it affects and why the change
> addresses it. Link existing issues that cover the work.

Silo is pre-1.0 and moves quickly. For API or behavior changes, schema
migrations, large refactors, or anything else that changes product scope, opening
an issue first is still the cheapest way to learn that the work is already in
flight or outside scope. That is a judgment call, not a gate; the risk of a
rejected pull request is yours. Read [Project non-goals](docs/non-goals.md)
and the relevant `docs/architecture/` material before proposing a capability.

An open issue is not an unclaimed one. Before implementing someone else's issue,
read its comments and linked pull requests to see whether the author is already
working on it, and say you are picking it up.

Durable architecture and contracts live under `docs/architecture/`.
Implementation plans and working notes belong in the issue or pull request, not
in the repository.

Documentation in this repository is for people and coding agents changing the
code: architecture, invariants, API contracts, and development setup. Guides
for installing, configuring, operating, or troubleshooting Silo belong in the
[user manual](https://siloserver.org/docs), which lives in
[Silo-Server/siloserver.org](https://github.com/Silo-Server/siloserver.org).
This repository does not accept operator or user guides. To ask for a new
guide or a fix to an existing one, open a docs issue in the website repository
(see [Update the user manual](#update-the-user-manual)).

Choose the repository that owns the behavior before implementation begins.
This repository owns the backend, web app, native API, Jellyfin compatibility,
and plugin host. Client-only work belongs in `silo-apple` or `silo-android`;
plugin contracts belong in `silo-plugin-sdk`; provider behavior belongs in the
individual plugin repository. Cross-repository changes should identify all
affected repositories in the issue and pull request.

## Prepare a focused change

1. Read the existing implementation and tests in the area you are changing.
2. One concern per pull request. No unrelated cleanup or refactors.
3. Follow existing patterns; comment only where behavior is not obvious from the
   code.
4. Add or extend a test only where [Decide what to test](#decide-what-to-test)
   calls for one. That test must fail before the change and pass after it.
   Delete tests the change makes redundant.
5. Exercise user-facing behavior in a running application when you can.
6. Review the whole diff for unintended behavior, generated-file drift, local
   paths, credentials, and stray edits.
7. For non-trivial changes, get an independent or adversarial review and
   resolve its findings before submitting.

Tests are evidence, not proof. Think about effects beyond the files you touched,
and be ready to explain the implementation, alternatives, and tradeoffs in
review.

## Decide what to test

Every test costs CI time, and every later change to the code it covers has to
keep it passing. A test is worth that only if it would catch a regression that
matters and that no other test, type check, or lint would catch. Before you add
one, name the bug it would catch. If you can't, or the bug is a change of
wording, don't add the test.

Add or extend a test when a change touches:

- Security and authority: authentication, role and household checks, account
  and profile isolation, tokens and API keys, path and network guards, secret
  redaction.
- Data integrity: migrations that move or delete data, deletes and cascades,
  content IDs, idempotency.
- A public contract: `/api/v2` shapes and problem codes, jellycompat wire
  shapes, the plugin protocol.
- Failure handling: concurrency, retries, cancellation, timeouts, a node lost
  mid-stream.
- Logic with real edge cases: parsers, time and position math, ranking,
  playback decisions.

A bug fix in one of these areas gets a test that drives the path that broke.
Outside these areas, don't add a test. That includes:

- Small changes, UI layout, styling, or copy.
- Code with no logic of its own: constants, defaults, field copies, getters,
  constructors, handlers and adapters that pass values through.
- The retired `/api/v1` namespace beyond its tombstone. Test shared behavior
  through the service or `/api/v2`.
- Migrations that only add a table, column, or index.
- Behavior an existing test already covers, at this layer or another.
- The language, the standard library, or a dependency.

Keep the tests you add cheap:

- Test a behavior once, in the package that owns it, plus at most one wiring
  test at the edge. A web page test covers what the page itself decides; hooks,
  helpers, and shared components have their own tests.
- Write one case per branch. Several bad inputs that reach the same error path
  are one case.
- Add a row to an existing table before writing a new test, and add a test to
  an existing file before creating a file.
- Assert outcomes, not incidental detail such as exact log text, whole SQL
  statements, call order, CSS classes, or DOM structure. When generated SQL is
  the only place a property shows, such as a profile filter on a query
  builder, assert that property rather than the statement.
- Don't read source, CSS, or docs files and match strings. Enforce a rule like
  that with lint or a generator check.
- Don't replace everything around the code with fakes and then assert that a
  fake received the test's own inputs.
- Keep tests fast. Don't wait on the real clock for retries, backoff, or
  timeouts; use `testing/synctest` or an injected clock. Give a Go test that
  takes more than a second, or a web test file that takes more than a few
  seconds, a comment saying why. Use real FFmpeg or real media only for what
  nothing else can show, and only once per behavior.
- A test that needs Postgres runs in CI only when a CI list or job selects it
  (see [Validate your change](#validate-your-change)). Name a new one in
  `scripts/ci/db-contracts.txt`, or `scripts/ci/db-pins.txt` for a query
  budget, in the same change, or don't write it. No CI job has Redis, so don't
  add tests that need a live Redis.

When a change makes a test redundant, delete it in the same change. Reviewers,
human or agent, should ask for a test only when its absence lets a regression
these rules cover go unnoticed.

### Verify affected behavior in the pull request

Use the [PR verification guide](docs/architecture/pr-verification.md) to choose
cases for the behavior your change can affect. Run the relevant automated
checks and exercise the affected cases with disposable data. Record what you
observed in the [pull request evidence](#show-visible-changes).

## Development setup

[DEVELOPMENT.md](DEVELOPMENT.md) covers prerequisites, local services, builds,
migrations, and repository layout, including how to iterate against
`silo-plugin-sdk`.

## Validate your change

While iterating, run the focused tests for what you touched:

```sh
go test ./internal/<package>/...
cd web && pnpm exec vitest run path/to/changed.test.tsx
```

Before opening a pull request, run the full gate. This is the one list; the CI
jobs in [trusted-linux-ci.yml](.github/workflows/trusted-linux-ci.yml) and
[go-checks.mk](.github/actions/ci-tools/go-checks.mk) are authoritative if they
ever disagree. CI always takes both files from `main`, so edits to them in a
pull request take effect only after it merges.

```sh
# Go
make embed-stub
go build ./...
gofmt -l .                      # must print nothing
go mod tidy -diff               # must print nothing
go vet ./...
make lint-changed                   # BASE_REF=origin/<pr-base> when not main
make lint-router-recovery
make test-go

# Web
cd web
pnpm install --frozen-lockfile
pnpm run lint
pnpm run format:check
pnpm run build
pnpm run budget:check           # launch bundle size, vendor chunk, render-blocking resources
cd ..
make test-web

# Generated contracts, fixtures, and docs hygiene
make verify-fork-pins
make verify-settings-bindings-all
make verify-playback-fixtures
make verify-route-inventory
make verify-apiv2-openapi
make verify-apiv2-web-types
make verify-apiv2-contract          # BASE_REF=origin/<pr-base> when not main
make verify-apiv2-fixtures
go test -count=1 -run '^TestCommittedArtifactMatchesRouter$' ./internal/apiv2/
make verify-local-paths
make verify-case-collisions
make verify-actionlint              # actionlint 1.7.12
make verify-shellcheck              # ShellCheck 0.11.0
make verify-size-ratchet            # BASE_REF=origin/<pr-base> when not main
make verify-bidi
make verify-migrations              # BASE_REF=origin/<pr-base> when not main
make verify-prometheus-rules
```

The Web lint gate uses ESLint's bulk suppressions for existing findings.
After fixing a suppressed finding, run `cd web && pnpm run lint:prune` and
include the updated `eslint-suppressions.json` in the change.

PR CI selects Go or Web jobs from a complete diff. Shared contracts, generated
bindings, workflow changes, unknown inputs, and unavailable diffs run both
groups. Markdown in the repository root, in `docs/` outside
`docs/design/schemas/`, or under `.github/`, `scripts/`, or `cmd/` selects
neither group; only the `Repository checks` job, which runs on every pull
request, checks it. Other Markdown is selected by its path like any other file.
Pushes and manual runs keep the full gate. The `CI result` job rejects failed,
canceled, missing, or unexpectedly skipped work; only jobs excluded by the
selection may skip. Selection tools come from the trusted reusable workflow's
main branch.

`Go test` splits the Go suite across six shards (`internal/apiv2` split across
two shards alongside `cmd/silo` and the other `apiv2`-importing packages,
`internal/api/handlers`, `internal/playback`/`internal/transcodenode`/`internal/auth`,
dependency and subprocess checks plus the remaining uncached packages and
`queryattr -race`, and the rest of the repository), which own the spec and
fixture assertions. `Go vet` splits Linux vet across four shards alongside
`Go vet-darwin` and `Go contracts`; `Go lint` shards changed-line and full-tree
linting across five shards alongside `Go router`, which also checks module
tidiness, fork pins, and `gofmt`. Router recovery checks the whole tree. The
contract job checks generated artifacts and API compatibility with
`CONTRACT_GO_TESTS=0` to avoid repeating the suite's assertions. Local verify
targets remain complete by default. Scheduled runs and pushes to `main` also
run `Go govulncheck`. Seven runners share `Web test` on all runs. On pull
requests, scheduled runs and manual runs, web lint and formatting run alongside
the build. On pushes, the same job checks and uploads the frontend so retrying a
failed check also produces a fresh bundle for the image build.

`Go integration` runs its race tests against a PostgreSQL 17 database
for the Watch Party, history import, and marker claim migration tests, and a
migrated pgvector database for the tests that need the full schema. Each
`Go DB pins` shard and `Go DB external auth` start their own pgvector database.

Touching `internal/apiv2` registrations? Run
`make apiv2-openapi apiv2-fixtures apiv2-web-types` and commit what they write;
the gates above fail when the artifact, the fixture tree, or the web types are
stale.

`make test-go` has no database, so every DB-backed test in it skips. The
`Go DB pins` jobs read both [query budgets](scripts/ci/db-pins.txt) and
[database contracts](scripts/ci/db-contracts.txt). Twelve runners share the
work: shard 1 runs the `internal/apiv2`-dependent packages, and shards 2
through 12 balance the remaining packages while only splitting the largest
packages (`backup` and `catalog`). Each package compiles once per shard and
runs its tests against cloned copies of the migrated database.
Run `make test-db-pins` for both lists locally or add `DB_PINS_SHARD=1/12`
through `DB_PINS_SHARD=12/12` to reproduce one shard. A missing, skipped or failing
test in either list fails the job. A test that pins a statement count or query plan
belongs in the budget list, added in the same change. Run this target when you
change database or query code or add a pin. It needs a disposable, migrated
database that nothing else is connected to (`go run ./scripts/ci/dbpins -shared`
runs against it directly instead); with the PostgreSQL service from
[DEVELOPMENT.md](DEVELOPMENT.md#local-development)
running under the Compose defaults:

```sh
docker compose -f dev/compose.yml exec postgres createdb -U silo silo_pins
export SILO_TEST_DATABASE_URL='postgres://silo:silo@localhost:5432/silo_pins?sslmode=disable'
DATABASE_URL="$SILO_TEST_DATABASE_URL" SECRET_KEY="$(openssl rand -base64 48)" \
  go run ./cmd/silo/ --migrate-only
make test-db-pins
```

When retiring a duplicate test, name the surviving test that exercises the
production behavior. Preserve unique assertions there before deleting the
duplicate. If that keeper needs Postgres, it must run in CI: query budgets
belong in `scripts/ci/db-pins.txt`; other database contracts belong in
`scripts/ci/db-contracts.txt`. `make test-db-pins` is the CI entry point for both
lists. To run only the database contracts, use `make test-db-contracts` against
the same disposable, migrated database.

`make lint` runs `golangci-lint` over the whole tree and reports inherited
findings the repository does not pass yet; CI only gates the lines your branch
changed. `make lint-changed` checks exactly those lines, and it usually
analyses only the packages your branch touched, so it takes seconds where a
cold run over `./...` takes minutes of every core. A branch that deletes or
renames a file in a Go package, or touches shared Go inputs such as `go.mod`,
`go.sum`, the `Makefile`, a workflow, or the lint config, gets a full-tree
analysis instead. Do not add to the inherited findings.
Never pass `--allow-parallel-runners`: concurrent runs queue behind one
another on purpose.

Format files as touched with gofmt/goimports. `make verify-size-ratchet` fails
when a Go file crosses 1,000 lines, a Go test file crosses 2,000 lines, or a
TS/TSX file crosses 800 lines compared with the base revision. Generated files
are excluded; files already over their limit at the base do not fail this check.
The changed-line lint gate also checks function length, cyclomatic complexity,
and nesting with funlen, gocyclo, and nestif. Test synchronization waits on
observable state; timing tests explain `//nolint:forbidigo // <reason>` exceptions.

Summarize the relevant commands and results in the pull request. Name required
checks that were skipped or failed, and include short output excerpts only when
they help explain a failure. Describe the test environment without identifying
private infrastructure. Never claim a check passed or ran on a target it did not.

## Update the user manual

The user manual and feature pages on [siloserver.org](https://siloserver.org)
live in a separate repository,
[Silo-Server/siloserver.org](https://github.com/Silo-Server/siloserver.org),
and nothing updates them automatically. To report a guide that is wrong,
missing, or out of date, open a docs issue there instead of a pull request:
select **Suggest a change** at the bottom of the page, or use the
[Suggest a docs change](https://github.com/Silo-Server/siloserver.org/issues/new?template=docs.yml)
form. For a guide that doesn't exist yet, give the closest page under
**Page**, as [Improve these docs](https://siloserver.org/docs/improve-the-docs)
describes. Contributors don't open pull requests in that repository;
maintainers make the change from the issue. When a code change here leaves the
site wrong or incomplete, open a docs issue there as well.

A change needs a docs issue when it:

- adds, renames, or removes a setting, menu item, or screen, or changes a
  default;
- changes what a feature does or supports, or how to set it up, including
  installation, Docker, environment variables, storage, and plugins;
- makes anything else on the site inaccurate, such as a feature description.

Fixes that make Silo behave the way the manual already says, internal
refactors, and changes users cannot see do not need one. If you are unsure,
search the site for the feature.

Open the issue when the pull request is ready for review, or as soon as you
notice that an already merged change needs one. Reference the pull request as
`Silo-Server/silo-server#NNN` so GitHub links the two, and say that the site
update waits for it to merge. In the issue:

- say what changed for users;
- list the pages to update and what each now gets wrong, with labels and
  defaults copied from the app source;
- note what is out of scope, such as apps that need no change.

[#29](https://github.com/Silo-Server/siloserver.org/issues/29) and
[#30](https://github.com/Silo-Server/siloserver.org/issues/30) are examples.
If an open issue already covers the same pages, comment on it instead. Update
the issue when review changes the behavior, and close it if the pull request
closes without merging.

## AI-assisted contributions

AI-assisted work is welcome; most of Silo was written with AI assistance.
Whoever submits the work is responsible for understanding it, testing it, and
explaining it; that applies to maintainers and external contributors alike.

Disclose AI use in every issue and pull request, or state "No AI used" when true.
The [AI-assisted contribution policy](docs/ai-contributions.md) covers contributor
responsibility, evidence, and enforcement. Use the disclosure fields in the PR
template or issue form.

## Open the pull request

Authors without triage access should check [eligibility](#contributor-eligibility)
first. For changes users notice, follow [cross-client parity](#cross-client-parity).

Use a [Conventional Commit](https://www.conventionalcommits.org/) title and fill
in the pull request template. For each issue the change fully resolves, add a
`Closes #NNN` line (`Closes Silo-Server/<repo>#NNN` for another repository) so
GitHub closes the issue when the pull request merges into `main`; the
`Related issue:` line alone does not close anything. Name an epic, scope item,
or partly addressed issue on `Related issue:`, and write `Related issue: N/A`
when none applies. Keep both lines accurate when the pull request's scope
changes. Either way, the Problem section has to stand on its own. Keep the
commit history intentional and the diff limited to the stated problem. Keep the
description proportional to the change; omit session history, full logs, and
private report links other than an `Evidence:` line. Follow the
[public-content and media rules](AGENTS.md#pull-requests), and include
evidence, as [Show visible changes](#show-visible-changes) describes.

Until 1.0 ships, maintainers check each 1.0 feature by hand on the
[Silo v1.0.0 board](https://github.com/orgs/Silo-Server/projects/5). A
`[v1] <Feature>` issue holds the acceptance criteria, and each validation task
under it records a result for its cases `C1…`. Work out which passed cases your
change could reach, and list the affected tasks and cases on the
`Validation tasks:` line, for example
`Validation tasks: unblocks #1144 C3; changes #1200 C1`, or write `none`.
Breaking a passed case unintentionally is a regression and blocks merge. A
deliberate change to validated behavior must say why and still meet the
published criterion; changing the criterion itself needs a maintainer decision.

### Cross-client parity

For behavior users can observe, check Apple, Android, Roku and Web. Explain which
clients already behave correctly, differ by design or fall outside scope.
When opening the pull request, search each affected client’s issues.
Update an existing report or file one for each gap. Use
`Parity: <behavior> (from Silo-Server/silo-server#NNN)` and link the pull request
and implementation. When you can build and verify the change and that
repository permits it, open a linked pull request there too.

For agents, permission to open the original pull request covers parity
issues unless the developer limits publication. Open additional pull
requests only when the developer or an authorized workflow covers them.

Record each issue, pull request or reason for exclusion on `Other clients:`.
Use `Other clients: N/A (no client-visible change)` when appropriate.

### Write the description

Write for a maintainer who knows Silo but has not seen your working session or
the diff. The first paragraph should tell them what is broken and what this
change does; the rest should help them decide how closely to review.

- Open the Problem section with a short plain-language summary: what goes
  wrong, who it affects, and what this change does about it. Identifiers,
  numbers, and mechanism come after that.
- Use the names the codebase already uses, or plain words. Do not carry over
  terms you coined while working. If a new name is unavoidable, define it once
  and keep using it.
- Do not restate the diff. Skip per-test lists, walkthroughs of each function,
  and paraphrases of code comments. Say what the tests cover and what they do
  not.
- Leave out how you got here: earlier designs, dead ends, and how an
  investigation or replay was run. Mention a rejected alternative only when a
  reviewer would otherwise ask about it, in one sentence.
- Let the change set the length. A small fix needs a few lines; a risky or
  subtle change can take more. There is no word limit, so do not count words
  or trim to a target. Long supporting evidence, such as tables or
  measurements, can go in a `<details>` block after the summary.

### Show visible changes

Every pull request needs evidence. For changes with no visible effect, give
the steps, build or commit and a short test or command result. Put the result
in a fenced code block under Evidence or link the private evidence page.

A pull request that changes what a user sees must show the change in its
Evidence section. In this repository that means the web app and web admin, and
every client that renders server data. A change is visible when it alters any of
these:

- layout, styling, copy, navigation, focus, empty and error states;
- which items a screen shows, or in what order: search results, home sections,
  recommendations, library browsing, collections, sorting, or filtering;
- what an item shows: titles, artwork, descriptions, ratings, badges, episode
  grouping, or availability;
- playback behavior a user notices, such as default audio or subtitle tracks,
  markers, controls, or resume position;
- a native API or jellycompat response field that clients render.

Provide evidence that fits the change:

- **Changes to a screen:** before-and-after screenshots of the same screen with
  the same data, one pair per affected surface. Add a short recording when
  motion, timing, focus movement, or a multi-step flow matters.
- **Web app and web admin:** desktop and mobile web are separate surfaces. When
  the change is also visible at a phone-width viewport, include before-and-after
  captures for both desktop and mobile web (or a short recording that covers
  both). Desktop-only screenshots are not enough unless the pull request shows
  the change is desktop-only and mobile layout is unaffected.
- **Server changes no client shows yet:** before-and-after excerpts of the API
  response for the same request, trimmed to the fields that changed, such as the
  ordered list of result titles.
- **Changes nothing shows**, such as internal refactors, CI, or performance
  work: the steps you ran, the build or commit, and trimmed test, benchmark, or
  API results that show the change does what the description says.
- Name the surface and the build or commit each capture came from.

Capture against a test library or public-domain media where you can, and keep
passwords, tokens, and API keys out of every capture. Then put the evidence in
one of two places:

- **On GitHub:** attach the screenshots or recordings, or paste response
  excerpts in a code block, under the pull request's Evidence heading.
  Everything on GitHub is public, so crop or blur hostnames, URLs, account
  names, and personal library contents.
- **On [evidence.siloserver.org](https://evidence.siloserver.org/) (optional):**
  only you and Silo maintainers can open what you publish there, after signing
  in with GitHub, so captures need no cropping or blurring. Captions that start
  with `Before:` and `After:` become a side-by-side comparison, and recordings
  get a player. Upload from the Details link of the pull request's `Evidence`
  check, or with the command line (Node.js 22 or later):
  `npx @silo-server/evidence login` once on each computer, then
  `npx @silo-server/evidence publish <folder> --pr <number>`. The
  [package README](https://www.npmjs.com/package/@silo-server/evidence) describes
  the folder. Then write
  `Evidence: https://evidence.siloserver.org/r/silo-server/pr-<number>/` under
  the Evidence heading. Until a pull request of yours has merged here, a
  maintainer approves you once before your first upload. If that approval
  hasn't come through, attach the evidence on GitHub instead.

If the evidence CLI exits 4, the developer runs `npx @silo-server/evidence login`.
Agents must never approve that login or read the saved key.

The pull request's `Evidence` check asks for evidence on every pull request and
passes once evidence is published or attached. A maintainer can waive it with
the `evidence-not-needed` label, for example for an automated dependency
update. See [contributor eligibility](#contributor-eligibility) for the
deadline. If you could not capture part of the evidence, explain why so the
reviewer can decide whether the pull request can merge without it.

## Review expectations

Maintainers may ask for a smaller change, a different implementation, decline
work that no longer fits, or take the idea and implement it separately. Opening
a pull request does not guarantee a merge. If scope is uncertain, ask before
building.

## Licensing of contributions

Silo Server is licensed under `AGPL-3.0-or-later` with the platform library
additional permission in [PLATFORM-EXCEPTION.md](PLATFORM-EXCEPTION.md).

By submitting a contribution, you agree that it is licensed under those
same terms, the AGPL *including* the additional permission. If you cannot
agree to the additional permission, say so in your pull request before it
is merged.

You retain copyright in your contribution; no assignment is requested.

## Instructions for coding agents

Coding agents must read [AGENTS.md](AGENTS.md) before changing the repository
(`CLAUDE.md` points to the same file). This guide and the
[AI-assisted contribution policy](docs/ai-contributions.md) apply to agent and
human authors equally. Before creating or updating an issue or pull request,
agents must apply the checked-in [unslop skill](.agents/skills/unslop/SKILL.md) to
the title and body, as required by the [Writing policy](AGENTS.md#writing).
