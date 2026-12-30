# Release versioning

Silo uses GitHub Releases as the public record of shipped versions and their
changes. The releases before 1.0 are betas, `v1.0.0-beta.1`, `v1.0.0-beta.2`,
and so on, then release candidates from `v1.0.0-rc.1`, until `v1.0.0`. The
clients name their tester builds the same way. `0.x` releases such as `v0.24.0`
are also accepted.

## Version format

Release tags follow [Semantic Versioning](https://semver.org/) with a leading
`v`. The Release workflow accepts three forms:

- Release: `vMAJOR.MINOR.PATCH`, for example `v0.24.0` or `v1.0.0`
- Beta: `vMAJOR.MINOR.PATCH-beta.N`, for example `v1.0.0-beta.1`
- Release candidate: `vMAJOR.MINOR.PATCH-rc.N`, for example `v1.0.0-rc.1`

Betas and release candidates are published as GitHub prereleases. Within one
`MAJOR.MINOR.PATCH`, every beta sorts before every release candidate, and both
sort before the release. `beta.10` sorts after `beta.9`.

For releases below `v1.0.0`, a minor release may include breaking changes. Every
release note must call out upgrade, configuration, and compatibility impact when
applicable; for a scheduled release, maintainers add it after publishing.

## Backups and rollback

Administrators take a backup before every release upgrade and verify that it can
be restored. This applies to every upgrade, not only to major versions.

Silo also backs up the database itself before it applies migrations at startup,
unless backups are turned off (see [before upgrades](architecture/backups.md#before-upgrades)).
That copy holds the database only, keeps the two newest, and sits at the backup
destination, which by default is this server's own storage. It does not replace
the administrator's verified backup, which should also include the files,
configuration, and `SECRET_KEY`, and be kept off the server.

Silo does not guarantee downgrade or in-place rollback compatibility between
releases. A newer release may write or migrate data that an older release cannot
read, and there is no supported in-place database downgrade. Recovery from a
failed upgrade means stopping the new version, restoring the verified
pre-upgrade backup and its matching configuration, and redeploying the previous
release. That restore discards any change made after the backup was taken.

Release notes are authoritative for version-specific compatibility. They state
the supported upgrade path, required intermediate releases, and any database or
component combination a particular release certifies. Treat a combination the
release notes do not certify as unsupported.

## Source of truth

The Git tag and matching GitHub Release are the authoritative product version.
Other version-like values in the repository describe dependencies, protocols,
or compatibility targets and are not Silo release numbers. The build details in
the admin interface and `server_version` show the release version for a
release image (for example `0.24.0`), and the commit SHA for every other build.

GitHub automatically supplies source archives for each release.

## Container tags

There is one published image, `ghcr.io/silo-server/silo-server`. It bundles
PostgreSQL, Redis, and Meilisearch; see [Omnibus image](architecture/omnibus-image.md).

| Tag | Moves on | Meaning |
| --- | --- | --- |
| `dev` | every successful `main` build | The newest build. Follow it to get every change as it merges. |
| `build-N` | never | One `main` build. A larger number is newer; gaps from unsuccessful runs are expected. |
| Full commit SHA | never | The exact source of one `main` build. |
| `latest` | each release | The newest release: `0.x` releases, the `v1.0.0` betas and release candidates, then `v1.0.0` and later releases. Until a release takes it, it follows every `main` build. |
| `X.Y.Z`, `X.Y.Z-beta.N`, `X.Y.Z-rc.N` | never | One release, for example `0.24.0`, `1.0.0-beta.1` or `1.0.0-rc.1`. |
| `X.Y` | each release in that line | The newest `X.Y.Z` release, for example `0.24`. Betas and release candidates never move it. |
| `X` | each release in that major version, from 1 on | The newest `X.Y.Z` release, for example `1`. There is no `0` tag. |

A release image is the image CI built and tested for that commit, plus one file,
`/usr/share/silo/version`, from which the server reads its version. The file
stays in the image, so a macOS transcode node binary copied out of a release
image reports its revision, not the version. Betas and release candidates other
than `v1.0.0`'s, such as `v0.25.0-rc.1` or `v1.1.0-beta.1`, get only their own tag.

Build numbers are not release versions and do not carry compatibility or
support guarantees. Pin a release tag, `build-N`, commit-SHA tag, or image
digest when a deployment must not move with `latest` or `dev`.

## Release notes

[`scripts/release/release_notes.py`](../scripts/release/release_notes.py) lays
out the notes from GitHub's generated list of merged pull requests:

1. The image tag.
2. **Before you upgrade**, when a pull request title marks a breaking change
   with `!`, such as `feat(proxy)!:`.
3. **What's new**, a few plain bullets, when there is a summary.
4. **All changes**, sorted by the `feat`, `fix` or `perf` that opens each title.
   Labels don't matter.

An `X.Y.0` release's notes start at the last `X.Y.0` release (the newest stable
release when there is none), so a weekly release covers the whole week, patch releases included. Any other release's
notes start at the previous release.

**The summary.** For an `X.Y.0` release, weekly or by hand, Release asks Claude
for it. It sends the titles of the features, fixes, performance changes and
breaking changes with each pull request's Problem section, nothing else. A
description edited after its pull request merged is left out, and so is a pull
request renamed since, though **All changes** still lists it. For other
releases, pass the bullets in **summary**. The daily agent does that.
Update the product names and the features still in testing in
`release_notes.py` when they change.

A summary is published without review, so it can hold only bullets with a bold
label. One with links, web addresses, mentions, issue references, code or HTML
is refused. When Claude's fails or either is refused, the release goes out
without one and the run shows a warning.

**Key and cost.** The repository secret `ANTHROPIC_API_KEY` is optional. Without
it, weekly notes have no summary. Each run's page shows the model, tokens and
cost. The same line is kept in an HTML comment at the end of the release's
notes, because run logs expire.

Maintainers should review the notes and add any important upgrade guidance
before announcing a release.

## Release schedule

Once the first release exists, two schedules make the `0.x` releases until
`v1.0.0`:

- **Weekly:** every Sunday at 15:00 UTC, the Release workflow publishes the next
  minor release, for example `v0.25.0` after `v0.24.3`. It skips the week when
  nothing merged since the previous release or a draft release is waiting.
- **Daily:** on the other days, a maintainer's agent reads what merged since the
  previous release and judges two things: whether it adds enough for users to
  be worth a release, and whether any of it is risky to ship without more
  testing, such as a migration, a playback or sign-in change, or a fix that
  still has open review findings. Only when it's worth releasing and nothing is
  risky does the agent run Release with **bump** `patch`, **publish** on, and
  **commit** set to the commit it judged, which publishes the next patch
  release, for example `v0.25.1`. If `dev` has moved on by then, Release stops
  instead of shipping a build the agent didn't read.

Both release the commit `dev` holds, so neither waits for or fails on a build
still in progress. Neither makes the first release, a beta or release
candidate, or any release from `v1.0.0` on. While a beta or release candidate is
the newest release, both stop until the next release is made by hand.

Scheduled releases are published without review, including their What's new
[summary](#release-notes), and `latest` moves to them straight away. Maintainers add upgrade, configuration, and
compatibility notes to the published release afterwards when a change needs
them. A release that needs those notes before anyone upgrades, such as one with
a breaking change, is better made by hand as a draft.

## Publishing a release

1. Wait until the commit you want to release is the one `dev` holds. Release
   always releases that commit and reuses its image. `dev` moves only after CI
   has passed and the image is published.
2. Open **Actions > Release > Run workflow** from the `main` branch and enter the
   version, for example `1.0.0-beta.1` or `1.0.0-rc.1`, or leave it empty and
   choose a **bump** to take the next patch or minor version. A version with
   `-beta.N` or `-rc.N` is a prerelease.
3. Edit the draft release. Add upgrade, configuration, and compatibility notes.
   The first release has no earlier tag, so its notes are written by hand.
4. Publish the draft. **Release published** then tags the commit's image with the
   version and the tags above, including `latest`. `latest` never moves to an
   older commit: if a `main` build after the release commit already holds it
   (possible only before the first release), it stays there until the next
   release. The release commit must be on `main`. If `main`'s history was
   rewritten and `latest` holds a commit that is no longer on it, `latest`
   follows the new history, so check that the release can run on a database
   the old commit already migrated.

With **publish** on, Release skips the draft: it publishes the release and its
notes unreviewed and tags the image in the same run. A release with no earlier
release to start its notes from, such as the first one, can't be published this
way, since its notes are written by hand.

Release refuses an invalid version, a version that already exists or is older
than the newest release, a run from a branch other than `main`, a run while
another draft release exists, a commit with no new commits since the
previous release, and a run while the previous release still has no image.
Notes for a beta or release candidate start at the previous release of any
kind. A stable release never starts at a beta or release candidate, so `v1.0.0`
covers everything since the last `0.x.0` release, or since the newest stable
release when there is no `0.x.0`. Its notes are written by hand when no stable
release came before it. If
tagging the image fails, run **Release published** again with the release's tag.
A re-run never rebuilds a version that is already published: it points the
tags at the existing version image.

GitHub's manual-workflow permission is the release access boundary: only users
with repository write access can dispatch it. If Silo later requires a second
approval, maintainers should configure a protected release environment with
required reviewers and attach the release job to it before use.
