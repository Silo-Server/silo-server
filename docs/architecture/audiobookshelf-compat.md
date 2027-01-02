# Audiobookshelf compatibility

Silo serves an Audiobookshelf-compatible API on its own listener (`audiobookshelf_compat.listen`,
13378 by default; `cmd/silo/abs_listener.go`) so Audiobookshelf apps can use a Silo server. The
code is `internal/audiobooks/abs/` and `internal/audiobooks/abssocket/`. Audiobooks are a beta
library kind, and this compatibility layer is beta with them.

## Contract

The reference is Audiobookshelf server **2.38.0** (`ServerVersion` in
`internal/audiobooks/abs/types.go`). For every route, socket event and field an Audiobookshelf
client can use against a book library, Silo answers as that release does: the same paths and
methods, JSON keys and types (`null` is not `""`, a number is not a string), status codes, error
bodies, paging, sorting and filtering. Values that differ by nature (IDs, timestamps, server
paths) keep Audiobookshelf's type and format. The Audiobookshelf source is the authority; when a
client and the server disagree, follow the server.

When the reference version moves, bump `ServerVersion` only after the comparison below runs
clean against the new release.

### Where Silo differs on purpose

- **No media file management.** Routes that delete, upload, move, rename or rewrite media files
  (file and hard item delete, upload, the m4b and metadata-embedding tools, removing metadata
  files) answer as Audiobookshelf answers a disallowed action ([non-goals](../non-goals.md)).
  `delete` and `upload` are true only for administrators, as in Audiobookshelf: they delete
  collections and listening sessions and set covers and author photos (stored in Silo's artwork
  storage, never in media folders), while the book, file and author deletes refuse everyone.
  Track reorder or exclusion is refused; chapter edits are stored as catalog overrides.
- **Accounts and profiles.** An Audiobookshelf user is a Silo account acting as one profile.
  `type` is `root` for the Owner, `admin` for an admin account on its primary profile, `user`
  otherwise; admin routes need that acting admin, and the operator's acting-admin policy holds
  as on `/api/v2` (it can take admin powers away, not add them; a socket has no client address
  for it). Progress, bookmarks, playlists and sessions are
  per profile. Collections are library-wide and only administrators change them, as in
  Audiobookshelf. Item-tag restrictions and guest accounts are refused. A series or collection
  RSS feed, whose URLs need no sign-in, is shown (`include=rssfeed`, `rss_feed_open`) only to
  users who may read every book it serves, since a profile's maturity limit or libraries can
  hide some of them.
- **Sign-in.** `user.token` is empty: Silo issues no never-expiring credential. Unscoped Silo
  API keys work as bearer tokens and act as the account's primary profile; scoped keys are
  refused. `/api/me/sessions` lists a user's sign-ins without a client address or user agent,
  which Silo does not record. Each sign-in's tokens last only as long as the Silo login session
  it opened, so ending that session signs the app out. OpenID sign-in from the apps is not offered: the apps redeem the provider's code
  themselves, which would bypass Silo's sign-in checks, so `/status` advertises `local` only.
- **Metadata comes from Silo's scanner and enrichment.** Tags own the fields they fill
  ([audiobook metadata](audiobook-metadata.md)); the folder structure fills only what tags leave
  empty, and audio in extras folders such as `Bonus` is not part of the book
  ([folder layout](audiobook-folder-layout.md)). Audiobookshelf normalizes some names Silo keeps
  verbatim, so the same files can show different titles or author spellings: a data difference,
  not an API one. A book has one series. Subtitle maps onto `tagline`; Silo stores no ISBN, ASIN or
  tags, so edits to those three are accepted and not saved.
- **Values.** Progress, session and media ids are Silo's (a book's media id is its item id);
  `ino` is not a filesystem inode; `coverPath` names Silo's cover route; covers redirect to
  artwork storage and `width`/`format` map onto Silo's sizes. A finished book reads back
  position 0, so Silo's Continue Watching doesn't treat it as a resume point. Listening time is
  stored in whole seconds.
- **Conditional requests.** Item, library, library item page, series, author, narrator, stats
  and items-in-progress JSON carries a weak `ETag` over its body with
  `Cache-Control: private, no-cache`, and a matching `If-None-Match` is answered `304` after the
  request's access checks. A body over 512 KiB streams out untagged, and so does the streamed
  `limit=0` item list. Filter data, the personalized shelves and item or series pages with
  `sort=random` carry no `ETag`: filter data stamps `loadedAt` from each node's five-minute cache,
  and the Discover shelf and random sorts change on every request, so none of them would match
  often enough to pay for hashing the body.
- **Transcoding.** HLS runs on Silo's transcode nodes when they exist; a segment request past
  what the transcode has written waits for it instead of Audiobookshelf's 404-and-restart.
- **Server administration.** Server settings accept only what Silo can honor (the library
  watcher); notifications (Apprise) are not available; backups are Silo's, restored through
  Silo; the server version is the reference release and `Source` is `silo`.
- **Socket events** follow [ABS socket events](abs-socket-events.md), which lists the few events
  Silo has no source for.
- **Silo-only aliases and routes** (`/abs/api/*`, `/abs/*`, the path form of collection add,
  `/api/items/:id/similar`, `GET /api/me/ereader-devices`, smart collections,
  `PATCH /api/session/:id`) stay for older clients; Audiobookshelf clients never call them, and
  `/api/me/progress/:id` routes also accept a library item id where Audiobookshelf takes only a
  progress id.

The comparison allowlist (`scripts/abscompat/allow.json`) names every accepted difference with
its reason. Anything not on it is a bug.

## Silo's own clients and the audit log

- **Realtime.** A progress or finished-state change made through the ABS API publishes the
  same per-profile `user_state.changed` event `/api/v2` does
  (`internal/audiobooks/abs/user_state_events.go`), so the web app, the Silo apps and the
  Jellyfin-compatible sockets update live. The cadence follows native playback: a progress
  write, a finish or un-finish, a reset and a late offline sync announce the book (at most 25
  books a request); a play's syncs and live `/session/local` reports announce nothing, and its
  close announces the stopped play. Hiding a book or series from Continue Listening changes
  state only ABS clients show, so it publishes nothing. These events carry the origin
  `audiobookshelf` ([socket events](abs-socket-events.md#delivery-across-api-servers)).
- **Audit.** Writes on the ABS admin routes (accounts, API keys, sessions, libraries, collections,
  tags, genres and narrators, catalog edits, settings, backups, notifications and email, feeds and
  shares) are recorded in the activity log as `/api/v2` admin requests are
  (`internal/audiobooks/abs/admin_audit.go`): a row with the caller's account, method, path
  and status. Account, password and API key changes run through the `/api/v2` services, which
  record their actions (`user.created`, `api_key.deleted`, ...) with target and changes; such a
  request then adds no row of its own.

## How to test

Changes under `internal/audiobooks/abs/`, `internal/audiobooks/abssocket/`, the audiobook
scanner or the audiobook stores need the comparison below. Commands assume the repository root
is the cwd and `python3 -I`.

### 1. Library

Build the fixture library on the machine that will host both servers:

```sh
python3 -I scripts/abscompat/fixture_library.py <dir> --librivox
```

It generates edge-case books with ffmpeg (chaptered M4B with embedded art, a two-disc book whose
discs hold same-named files, FLAC with a folder cover and a `Bonus` folder, Opus, WAV, raw ADTS
AAC, M4A with chapters, a loose file in the library root, a truncated part, untagged books) and
downloads five public-domain LibriVox books (a two-book series in `Author/Series/N - Title`
folders, multi-file MP3 books, M4B books with chapters).

### 2. Servers

- **Reference:** run `ghcr.io/advplyr/audiobookshelf:<version>` with the library mounted
  read-only at `/audiobooks`. Create the root user (`POST /init`), a book library named
  `Audiobooks` on `/audiobooks`, and a non-admin user with download permission. Rescan after the
  library is complete.
- **Silo:** a Silo build of the change with the same directory mounted read-only at the same
  path (`/audiobooks`), an `audiobooks` library named `Audiobooks` on it, downloads enabled
  (`download.enabled`), and a non-admin account with the same username and password as the
  reference user. Scan the library, then run Refresh Metadata in `full` mode so the folder
  fallback and file details are current.
- Keep other audiobook libraries out of the test account's view: the comparison matches books by
  their path in the `Audiobooks` library.
- Put the credentials in an env file kept off the repository: `TEST_USER`/`TEST_PASS` for the
  shared account, `ABS_ROOT_USER`/`ABS_ROOT_PASS` for the reference admin,
  `SILO_ADMIN_USER`/`SILO_ADMIN_PASS` for the Silo admin.

### 3. API comparison

`scripts/abscompat/absdiff.py` signs in to both servers, finds each book on both by its folder,
replaces server IDs with stable tokens, and diffs each response by JSON path. The specs in
`scripts/abscompat/specs/` are the request sets:

| Spec | What it covers |
|---|---|
| `clients.json` | Requests exactly as AudioBooth and the Audiobookshelf app send them |
| `read.json` | Every read route, sorts, filters, paging, covers, files, admin routes as a user |
| `flows.json` | Play, sync, close, progress, bookmarks, playlists, local sessions |
| `progress.json` | Progress ids, hide from Continue Listening, listening sessions, search limits |
| `transcode.json` | Direct play vs HLS for formats the client can't play |
| `collections-admin.json` | Collection writes (run with the admin accounts) |

```sh
python3 -I scripts/abscompat/absdiff.py --real <ref-url> --silo <silo-abs-url> \
  --creds <env-file> --spec scripts/abscompat/specs/clients.json --out <dir> \
  --allow scripts/abscompat/allow.json --fail-on-diff
# admin specs: --real-account ABS_ROOT --silo-account SILO_ADMIN
```

`<dir>/report.md` lists each call with status codes and its open differences: missing and extra
keys, type differences, value differences, list length and order, headers. `<dir>/<call>.json`
holds the normalized pair for a closer look, and `summary.json` the machine-readable result.
Differences that match `allow.json` are shown as accepted with their reason; `--fail-on-diff`
exits 1 while any other remains. Add an allowlist entry only for a difference this document
explains, scoped as narrowly as the entry format allows (`within` names the one book or shelf it
belongs to).

Write specs change state on both servers, and state that diverges (a progress row one server
deleted and the other kept) shows up in every later call. Run each comparison on a new account
created on both servers, in this order: `read`, `clients`, `progress`, `transcode`, `flows`;
run `collections-admin` with the admin accounts.

`scripts/abscompat/probes.py auth` compares sign-in, token refresh and rotation, and logout;
`probes.py socket` compares the Socket.IO events a client receives after a progress change and a
bookmark.

### 4. Clients

Run each flow on the reference first, then on Silo, and record what differs with the requests
from each server's log:

| Client | Platform | How |
|---|---|---|
| AudioBooth | iOS simulator | build from source |
| Audiobookshelf app | Android emulator (release APK), iOS simulator (build from source) | |
| Lissen | Android emulator | release APK |
| Absorb | Android emulator | release APK |

Flows: add server and sign in (password and API key), relaunch with a saved session, sign out;
home shelves; library browse with each sort and filter, collapsed series, paging; series,
authors, narrators, collections and playlists; item detail; search; play a multi-file MP3 book
and an M4B with chapters (seek, chapter skip, crossing a file boundary, speed, sleep timer) and a
format the platform can't play directly (Opus on iOS) to exercise HLS; progress sync and resume
on a second device; mark finished and not finished; reset progress; remove from Continue
Listening; bookmarks; download and offline playback, then offline progress upload; stats.

Covers, author images and the socket need the Silo server's artwork storage and listener to be
reachable from the device. When the artwork storage is only reachable from the server's host, an
HTTP proxy on that host (set as the Android emulator's global proxy) makes covers load there; an
iOS simulator follows its Mac's network settings instead.

Use a separate account per client run so one app's progress doesn't appear in another's.
Record each finding with the flow, what the reference did, what Silo did, the requests involved
and their status codes.
