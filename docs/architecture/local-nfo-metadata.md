# Local NFO metadata and sidecar artwork

Implements #216: Kodi/Jellyfin-style `.nfo` files and sidecar images
(`poster.jpg`, `fanart.jpg`, …) next to movies and shows are read by a builtin
metadata provider, so curated local libraries work with partial or zero
TMDB/TVDB coverage. Admin-facing usage lives in the user manual at
https://siloserver.org/docs/local-metadata; this page records the architecture
for maintainers.

## Registration: a builtin provider in the plugin chain

Provider chains are keyed on `plugin_installations` rows, so builtins are
registered **as data**: a reserved installation (`plugin_id='silo.builtin'`,
`kind='builtin'`, sentinel `install_path`, `update_policy='manual'`) plus a
`metadata_provider.v1` capability `nfo` with `default_priority` 1 for
movie/series/season/episode
(`migrations/sql/20260712100125_builtin_host_providers.sql`,
`...124741_nfo_capability_season_episode_levels.sql`). It shipped with
`default_enabled=false`; `...20261011201709_local_metadata_default_on.sql`
turned it on by default, enabled every existing `nfo` chain row and moved the
builtin rows to the front of each chain.

- `internal/metadata/builtin.go` is the in-process registry; providers
  self-register (`internal/metadata/nfo/register.go`) and `buildProviders`
  (`internal/metadata/chain.go`) returns the in-process provider for
  `kind='builtin'` rows instead of constructing a gRPC plugin.
- Guard rails keep the reserved row out of every plugin surface (user plugin
  settings, installations list, image resolvers, preload, auto-update, store
  delete, mutation handlers); `silo.builtin` is a reserved manifest id. Generic
  installation reads must **not** filter builtins — the chain enabled-check
  depends on them.
- On startup, `SyncBuiltinProviderChains` (`internal/metadata/builtin_sync.go`)
  first materializes legacy `content_level=''` chains per level, then appends
  builtin capabilities to all existing chains (enabled, since `nfo` is
  `default_enabled`) and moves builtin rows to the front. New libraries pick
  the capability up enabled and first through normal chain seeding, and the
  chain-less fallback includes it, except at a level where the library's
  local row is switched off. A save that omits the local row gets it back,
  enabled, at the next startup; turning local metadata off means saving the
  row disabled.
- Without `.nfo` files or sidecar art the provider returns nothing, so a
  library without local files behaves as before. Each refresh still looks for
  the candidate sidecar files.

## Precedence: locks, then local, then remote

Highest first: fields an admin locked while editing an item, then local
metadata (NFO text and sidecar artwork), then remote providers (TMDB, TVDB,
...), then filename parsing.

- **The local tier runs first.** Builtin installations are the local tier
  (`internal/metadata/local_tier.go`). `buildProviders` returns builtin
  providers ahead of plugin providers, which covers saved chains, the
  chain-less fallback and person refresh, whatever priority a row stores.
  `SetChain`, chain seeding and the startup sync store builtin rows first, so
  the API and the chain editor show the order that runs.
- **A refresh that names no library uses the item's libraries' chains.** The
  scheduled refresh, the on-demand stale refresh, trailer recovery and the
  `RefreshItem` that an admin merge, split or stale-ID rematch runs all pass
  folder 0, which has no chain rows. `withItemChainScope`
  (`internal/metadata/chain_scope.go`) scopes them to the libraries that hold
  the item (the series, for a season or episode), leaving out a disabled
  library while an enabled one also holds it. For folder 0, `resolveChainCached` then hands those libraries to
  `resolveLibrariesChain`, which merges their chains in library ID order with
  the local tier first. An item no library holds keeps the all-providers
  fallback, as does a library with no chain rows of its own, just as on that
  library's own refresh.
- **Fields the NFO sets win.** Phase 2 folds provider results fill-empty in
  chain order, so the NFO wins every scalar it supplies.
- **Lists the NFO supplies are the whole list.** Genres, studios, networks,
  countries, keywords, cast and crew (cast and crew count separately, like
  their locks) are not extended by remote results; remote providers fill only
  the lists the NFO left empty. Remote cast and crew enrich the NFO's credits
  of the same person (IDs, photos, roles) and never add people
  (`internal/metadata/local_precedence.go`). A credit is the same person when it
  shares a provider ID, or when each side names exactly one person of that name
  and role, and in both cases only if their IDs do not conflict. A pair of TMDB
  IDs decides that first, then a pair of IMDb IDs; with neither pair, the TVDB
  IDs and the Plex GUIDs must not differ (`internal/metadata/merge.go`).
  Re-applying an NFO takes the stored credits' details by the same rule. Credits match only
  within their role, so a remote director credit fills an empty crew rather
  than folding into the same person's NFO actor credit. Lists from two remote
  providers still accumulate, joined by the same rule. In fill-empty writes (scheduled refresh,
  initial match of a stored item) an NFO list, credits included, fills an
  empty stored list but is not added to or swapped for a stored one; a manual
  refresh replaces it. The bulk
  enrichment pass has no record of which stored lists came from the NFO, so
  an enrichment-only provider can still add to them.
- **Locks win in every mode.** The persist merge applies the item's locked
  fields in initial match, scheduled and manual refresh, and Identify. Cast and
  Crew are separate locks; with only one set, the stored credits are read so
  the locked group survives the wholesale credit write, while the other group
  is replaced by the incoming one as it would be without a lock, or kept when
  the providers send none (`internal/metadata/people_locks.go`). An initial
  match of a skeleton item keeps a locked title and year.
- **One switch per library.** The chain editor shows the local entry as a
  pinned "Local metadata (NFO + artwork)" switch that sets every level's row at
  once and cannot be reordered. v2 marks the entry with
  `ProviderChainEntry.local`. Text and
  artwork come from the same provider, so the switch turns both on or off.

## Reading NFO files

`internal/metadata/nfo/lookup.go` finds sidecars and `nfo.go`/`decode.go`/`ids.go`
parse them. The reader accepts what Kodi and Jellyfin accept, because a file
it rejects silently counts as "no NFO".

- **Names** match case-insensitively (`Movie.NFO`, `TVSHOW.nfo`, `Season.NFO`,
  `<basename>.NFO`) against a directory listing, exact spelling first. The
  provider caches listings by directory modification and change time (a copy
  tool can restore the first, not the second), so a flat folder of
  thousands of movies is listed once per change, not once per item and phase.
  A listing is cached only once its directory has gone a timestamp tick
  unchanged, since a file added in the same tick leaves the time as it was:
  a few seconds on a filesystem with coarse timestamps (a whole-millisecond
  modification time), 20 ms otherwise. A cached listing also carries an index
  of its stacked parts, built on first use, so a flat folder of many
  multi-part movies is swept once per change.
  A folder the server may traverse but not list falls back to the exact
  names; a miss there counts as unreadable, since a differently cased name
  can't be ruled out.
- **Order** follows Kodi: `<basename>.nfo` beside each media file, then the
  name a stacked movie's parts share (`Movie-cd1.mkv` and `Movie-cd2.mkv` →
  `Movie.nfo`, and `CD1.Feature.mkv` and `CD2.Feature.mkv` → `Feature.nfo`;
  the part tokens are the scanner's, only video files (never directories)
  count as parts, though they may differ in container or separators
  (`Film-part1-1080p.mkv`, `Film part2 1080p.mp4`), and a lone
  `Movie Part 2.mkv` never reads `Movie.nfo`), then `movie.nfo`/`tvshow.nfo`.
  Directory-level names are read only in the request's
  `PrimarySidecarSearchPaths`, which upstream restricts to single-content
  observed roots (`canUseObservedRootForDirectorySidecars`, the
  same guard sidecar artwork uses), so a stray `movie.nfo` in a flat
  multi-movie folder applies to none of its movies. A show's NFO is only ever
  `tvshow.nfo`, so episode files are not probed for it.
- **Several versions of a movie:** an NFO or image beside any version describes
  the movie. When several versions bring one of the same kind, the version whose
  path sorts first supplies it. The order of names above comes before that: a
  file named after any version wins over a `movie.nfo` beside another. A match
  reads the files of its own version only, so the check after the scan settles
  this (see "First sight records").
- **Limits:** files over 4 MiB, symlinked leaves, and non-regular files are
  skipped with a warning, as for sidecar artwork. A file replaced between the
  check and the read (an editor's atomic save) is read if it is still a
  regular file; a symlink or FIFO swapped in is reported unreadable (the open
  does not follow symlinks). A file that changes while it is read is read
  once more, then reported unreadable; a recently written file with a coarse
  timestamp is read twice and compared, since a same-size rewrite within the
  tick leaves its size and time unchanged.
- **Decoding:** one lenient decoder (`newNFODecoder`): valid UTF-8 is read
  as UTF-8 even under a stale legacy declaration, a declared legacy charset is
  decoded, other non-UTF-8 bytes are read as Windows-1252, UTF-16 with a BOM
  is converted, HTML entities (`&eacute;`) resolve, an HTML `<br>` closes
  itself, and neither a bare `&` nor a control character XML forbids rejects
  the file. Numeric elements (year, season, episode,
  actor order) are read leniently (`2.0`, a leading number followed by text);
  a value that is not a whole number drops only that field.
- **Link forms:** a URL-only file (just a provider link) yields identity hints
  and no fields; a hybrid file (XML followed by a link) adds the link's ids to
  the XML's. Links read: IMDb `tt…`, `themoviedb.org/movie|tv/<id>`, and TVDB
  series URLs that carry a numeric id. A TMDB movie link only names a movie
  and a TV or TVDB link only a show.
- **Unreadable is not absent.** A sidecar that exists but cannot be read (an
  I/O error, a permission problem), or a media file whose path no longer
  holds a file (the provider follows symlinks, as the scanner does) or a
  folder that is gone (an unmounted share often leaves an empty
  mountpoint; the provider only sees files the catalog lists as present, so
  it checks each one it relies on, and treats a series root or season folder
  that holds none of the show's or season's episode files the same way),
  makes the provider return
  `metadata.ErrLocalMetadataUnavailable`; a folder that has lost its media
  is not searched, so a stale `movie.nfo` or `tvshow.nfo` on the mountpoint
  is never applied; each lookup re-checks the media afterwards, so a share
  that drops mid-lookup is not read through. A missing NFO file is still
  "no NFO", and a readable
  candidate (another version's folder) still wins. A cataloged file deleted
  from a folder that still holds the item's other files is just gone (the
  share is mounted), so it is skipped rather than reported. Season and
  episode requests carry every cataloged file of the show for this check
  (`ShowFilePaths`), since a targeted refresh reads one season or episode
  and seasons can share a folder. When one
  path fails for permission and another because its share is gone, the
  lookup reports the share: the order of paths must not decide whether a
  match waits.
  - Passes that replace stored values stop: manual refresh, and the series
    season/episode target refresh in every mode (it replaces unlocked fields
    even when scheduled), which reads only the targeted season or episode.
  - An initial match waits: the outcome is `provider_transient`
    (`hasTransientMatchError` checks the sentinel) with a queue message that
    names the NFO, so the match queue retries instead of committing an
    identity the NFO may contradict. A permission problem does not clear by
    itself, so then the match goes ahead without the NFO, as it does when
    there is none (`localSidecarDenied`: not a provider error either).
  - Fill-empty passes (scheduled refresh, and a series' seasons and episodes
    at initial match) carry on. `GetSeasons`/`GetEpisodes` skip only the
    unreadable entry and return the rest with the error.
- The provider caches parses by file content, so the identity, search, and
  metadata phases of one pass parse a file once, and a rewrite is seen even
  when it keeps the file's size and modification time.

### Fields read

`nfo.go` maps every field Silo has a slot for:

- Titles and text: `<title>`, `<originaltitle>`, `<sorttitle>`, `<tagline>`,
  `<plot>` (then `<outline>`), `<mpaa>` (then `<certification>`, whose
  country-tagged list such as `US:PG-13 / GB:12A` gives its first rating), and
  `<originallanguage>` when it is a language code. `<language>` is not read:
  Jellyfin and Emby write the library's metadata language there.
- Dates and numbers: `<year>`, `<premiered>`/`<releasedate>`/`<aired>`, and
  `<runtime>` as minutes, also in the "117 min" and "1h 57m" spellings.
- Lists: `<genre>`, `<studio>`, `<country>`, `<director>`, `<credits>` and
  `<writer>` (both writers, one credit per name), split on Kodi's ` / `
  separator. A show's `<studio>` also fills its networks; Kodi has no network
  element. `<tag>` is not split.
- Shows: `<status>` through `showstatus.Normalize`.
- Trailers: `<trailer>` as a YouTube or Vimeo video, from the YouTube add-on
  link Kodi's scrapers write (`plugin://plugin.video.youtube/...`) or a web
  link. A link to any other site is dropped: videos are stored as a site and a
  key, and clients play only the sites they know.
- Ratings (`ratings.go`): each named `<rating>` fills its source once, on its
  headline scale (IMDb and TMDB out of 10, Rotten Tomatoes out of 100), and the
  sources beyond IMDb and TMDB also fill `RatingSources` with their `<votes>`.
  The provider declares those sources (Rotten Tomatoes, Metacritic, Trakt,
  TVDB, Letterboxd); a name that maps to none is dropped. IMDb and TMDB stay
  out of `RatingSources`: their rows hold the vote counts discovery ranks by,
  which an NFO's frozen or missing `<votes>` must not replace. The legacy bare
  `<rating>` (with its `<votes>`) fills the IMDb slot only in an NFO without a
  `<ratings>` block: a writer that emits both, such as Radarr, copies its
  default source there, which is TMDB until IMDb has a score. Jellyfin's
  `<criticrating>` is the Rotten Tomatoes critics score.
- People: `<actor>` with `<order>` (or Jellyfin's `<sortorder>`), `<type>`
  (GuestStar, Director, ...), and the `<tmdbid>`/`<imdbid>`/`<tvdbid>`
  tinyMediaManager writes; its `<thumb>` is described below. Merging credits
  matches a provider ID, else a name, within one role group (the cast, actors
  and guest stars together, or one crew kind), so a person credited as both
  actor and director keeps both credits.
- Episodes: `<uniqueid>`s become the episode's provider ids, unless the file
  describes several episodes, serves several (one NFO beside a
  multi-episode video), or declares numbers other than the filename's. The
  air date falls back from `<aired>` to `<premiered>` and `<releasedate>`. Episodes have
  no Rotten Tomatoes columns, so those ratings are read but not stored.
- Seasons: a tvshow `<namedseason number="N">` titles season N when its
  `season.nfo` gives no title; `season.nfo` reads `<title>` (or
  `<seasonname>`) and `<premiered>`/`<aired>` as the season's air date.

## Identity: hint-first, never candidate-first

NFO ids are **trusted identity hints** seeded before remote search
(`IdentityHintProvider`, applied in `internal/metadata/service.go`),
unlocking full remote enrichment even when search-by-title fails. The forms
read, strongest first: typed `<uniqueid>` (type spellings such as `TMDB`,
`themoviedb`, `tmdb_id`, `TheTVDB` are normalized; `default="true"` wins
within a type), an untyped or `unknown` `<uniqueid>` holding an IMDb id,
`<imdbid>`/`<imdb_id>`/`<tmdbid>`/`<tvdbid>`, the legacy `<id>` (its
TMDB/TVDB/IMDB attributes, or a `tt…` value; a bare number names no provider),
a tvshow `<episodeguide>` (Kodi 20 JSON or the older TVDB/TMDB API URLs), and
a hybrid file's trailing link. Values are checked with the pipeline's own
rules (`internal/providerid`), so a malformed value (`N/A`, letters in a TMDB
id, a `0` or `tt0000000` placeholder) claims nothing and a weaker valid form
still supplies the id. Conflict policy
by mode:

- initial match: NFO ids replace folder- and filename-tag ids **as a set**
  (`dropIDsNotRestatedByHints`): a tag id the NFO does not restate is dropped
  rather than left as a trusted hint that would make the NFO's own title fail
  selection. Once an NFO id that a remote provider returned survives the
  lookups (or, in a chain with no remote search provider, the NFO's ids
  alone), the replaced tag ids are rejected for the run, so
  they are not persisted from the scanner's tag-anchored skeleton, and the
  skeleton moves to the NFO's anchor (as a correcting Identify does) so the
  tag's own title cannot later merge into it. A dead NFO identity leaves the
  tag ids alone: when a provider rejects every id the NFO named, the search
  runs again with the tag ids (less any the providers rejected), and an NFO
  id recorded stale on an earlier attempt is not used as a hint, and the tag
  id it replaced comes back even if the NFO names another provider. When a
  transient failure keeps every remote provider from returning one of the
  NFO's ids, the match waits rather than re-anchor on an id nothing checked;
  a failure after one did (an enrichment quota) does not hold it. When a
  provider confirms an NFO id in search and then rejects it (a 404 on its
  details), the match also waits; the retry, with that id recorded stale,
  searches with the tag ids. Stored
  durable IDs beat NFO hints;
- scheduled refresh: stored durable IDs beat NFO hints (no background identity
  flips);
- manual refresh: NFO hints beat stored IDs — the recovery path for a corrected
  NFO. The item's `content_id` re-anchors too (not just its stored provider
  IDs): a provider-anchored item whose fixed `<uniqueid>` now derives a
  different anchor is renamed to it, or merged onto the existing item already
  holding that id;
- manual Identify: the user's choice wins; the NFO provider is skipped for the
  whole operation. The choice is sticky: every Identify (including the one a
  split runs for its target) sets `media_items.identity_chosen_at` in the
  transaction that writes the identity it chose, and also in a merge that
  commits before that write onto the item already holding the chosen IDs (the
  row at the choice's anchor, or the owner of its provider IDs). The mark
  always commits with the chosen IDs: a re-anchor rename keeps the old IDs
  until the identity write, so it leaves the mark to that write. Renames and
  merges carry the mark along, and a later refresh whose NFO names a different
  identity keeps the chosen one. Running Identify again is how an admin
  changes it.

A manual refresh or Identify that corrects the match (the chosen IDs contradict
the stored ones) also empties the stored fields, credits, localized text and
provider artwork it may rewrite, so a value or image the new match lacks does not
outlive the previous title. Locks and manual translations hold, the title stays,
and so does artwork from the item's folder, an upload or the video. Only a write
in the item's own language picks the base row's artwork, so a correction written
in another language (an Identify from a library in another language, or a
corrected NFO in a library whose language isn't adopted) leaves the base row's
artwork as stored; it still rebuilds that language's localized artwork. A
refresh or Identify that keeps the match never clears a stored field, credit or
localized text the providers leave empty.

Whenever a run keeps an identity the NFO's IDs contradict, it logs the
conflict and leaves the NFO provider out of every phase of that run (series,
season and episode), since its text, lists and art describe the other title
(`internal/metadata/identify_sticky.go`). Runs that keep the stored identity
(scheduled refresh, initial match of a stored item, and a refresh of one
season or episode, judged by the series' own files) treat a declared ID that
differs from the stored one for the same provider as a conflict; an ID for a
provider the item lacks only adds to it. After Identify, every run, manual
refresh included, treats any declared IDs that don't confirm the chosen
identity as a conflict. A stored ID already recorded as dead (a 404 in
`stale_media_ids`) doesn't count as identity, so an NFO naming its replacement
applies. A title-only NFO declares no identity and always applies.

The NFO search candidate exists only for the title-only case and is defanged:
ID-less candidates lose provider-priority tie-breaks to ID-bearing group
members, `nfo` never counts as corroboration, and Phase-2 NFO results cannot
inject provider-id keys. A title-only NFO yields a `matched` item under a
path-deterministic `local-` content id; adding a `<uniqueid>` later promotes it
to that provider anchor on the next refresh (this promotion from an unanchored
id runs on scheduled refresh too — only an *already-anchored* identity is held
stable in the background). The scheduled refresh stays fill-empty; NFO field
edits reach a matched item through [change detection](#change-detection) or a
manual refresh.

## Sidecar artwork: copy into the S3 image cache

Sidecar images are discovered by the provider's `GetImages`
(`internal/metadata/nfo/images.go`) and its season and episode lookups
(`internal/metadata/nfo/series_depth.go`). Clients — including jellycompat —
always receive the normal presigned `poster_url`/`backdrop_url`/`logo_url`
(and, on `/api/v2` movie and series detail, `banner_url`, `thumb_url`,
`clearart_url`, `disc_url` and `backdrop_urls`); library files are never served
directly. The admin image picker (below) is the only API path that reads
sidecar files.

Discovery lists each folder once per request and matches names ignoring case,
so `Poster.JPG` and `Folder.jpg` count on case-sensitive filesystems; an entry
spelled exactly as listed below wins over other spellings. A folder that can
be searched but not listed (execute-only permission) still serves names looked
up exactly. Listings of folders with 256 or more entries (a flat folder of many
movies) are shared across requests for up to a minute while the folder's mtime
is unchanged, and only once that mtime is a few seconds old (coarse filesystem
timestamps), so such a folder is not listed again for every movie in it. Names
in
precedence order, each tried with `.jpg`, `.jpeg`, `.png`, `.webp`, `.tbn`,
`.gif` (the formats libvips decodes; `.tbn` is a JPEG):

| Slot | Names |
| --- | --- |
| Movie poster | `<basename>-poster`, then `poster`, `folder`, `cover`, `default`, `movie` |
| Series poster | `poster`, `folder`, `cover`, `default`, `show` |
| Backdrops | movie `<basename>-fanart`, then `fanart`, `backdrop`, `background`, `art`, then the numbered names and `extrafanart/` (below) |
| Logo | movie `<basename>-logo`, `<basename>-clearlogo`, then `logo`, `clearlogo` |
| Banner | movie `<basename>-banner`, then `banner` |
| Thumb (landscape) | movie `<basename>-landscape`, `<basename>-thumb`, then `landscape`, `thumb` |
| Clear art | movie `<basename>-clearart`, then `clearart` (`art` is a backdrop) |
| Disc art (movies only) | `<basename>-disc`, `<basename>-cdart`, `<basename>-discart`, then `disc`, `cdart`, `discart` |
| Season poster | `poster`, `folder`, `cover` in the season folder, then `seasonNN-poster` (`season-specials-poster` for season 0) in the series root |
| Episode still | `<basename>-thumb`, then `<basename>` |
| Local extra still | `<basename>-thumb`, then `<basename>`, beside the extra's own file (below) |

- A local extra (a trailer or featurette file, `media_extras`) has no metadata
  refresh, so the scanner reads its image instead
  (`internal/scanner/extra_stills.go`): every scan that walks the extra checks
  the folder listing the walk already read (a single-file scan reads the
  folder), copies a new or changed sidecar into the image cache as a 16:9
  still, and clears the image when the sidecar is gone. A folder that cannot
  be read leaves the stored image alone. `media_extras.still_source` records
  the sidecar's path, size and mtime, so an unchanged image is not read again,
  and an image that cannot be decoded is recorded without a still until it
  changes. When the scanner or a library delete removes an extra's last file
  row, the extra's image is cleared for the artwork revision GC. Adding or replacing the image starts a
  subtree scan of its folder, like any sidecar change. API v2 detail returns it
  as `extras[].still_url`, and Jellyfin clients get it as the extra's Primary
  image.
- An extra without a sidecar gets a frame of its video instead
  (`internal/extrastills`, the hidden `generate_extra_stills` task, at startup
  and every 15 minutes, in every library): a tenth of the way in, between 5
  seconds and a minute, taken through the chapter-thumbnail extractor and its
  local or transcode-node routing. The frame is keyed to the file's size and
  mtime, so a replaced file gets a new one. A file ffmpeg cannot decode is
  skipped until it changes; other failures are tried again after six hours, and
  a run stops early when no transcode node can be reserved. Extras in disabled
  libraries, and files not yet probed, wait. A sidecar always wins: a scan
  replaces a frame with it, and the task never overwrites one. An extra whose
  sidecar cannot be decoded gets no frame either; it shows no image until the
  sidecar is fixed or removed.
- After the extras, the same task run gives each movie with no poster a frame
  of its own video (`internal/extrastills/posters.go`): an item of type movie,
  not pending its first match, with unlocked images, an empty `poster_path`,
  and a `poster_source_path` that is empty or a lost frame's. A sidecar or
  provider poster waiting for its copy has a source of its own, so it is never
  raced. A movie with live main files in more than one library gets no frame,
  since the poster is shared by every library the item is in and a frame from
  one library's file would show viewers of another a file they may not see.
  The save checks this again, and each run first removes the frame of a movie
  that has since gained a file in another library, and any frame whose file
  is no longer a live main file of the movie (missing, deleted, or moved), so
  the frame goes within one task interval and the movie takes a new one from
  a file it has now; this outranks the artwork locks, since a frame was never
  anyone's choice. The removal finds frame posters through the partial index
  `idx_media_items_frame_poster` on `poster_source_path LIKE 'frame:%'`.
  The frame is taken from the lowest-id live file with a known duration
  and no blocking failure record, at the extras position, cropped to a
  centered 2:3 portrait at its own scale (`imageutil.CropToPoster`), and stored
  under the item's `local/` poster keys with the usual poster variants.
  `poster_source_path` then holds `frame:` and the file's frame key. The save
  is a compare-and-set on the empty slot and the source read
  (`ItemRepository.SetFramePosterIfSource`); a frame that loses is left to the
  artwork revision GC. Failures are per-file media analysis artifacts
  (`internal/mediaartifact`, kind `frame_poster`, all recorded under one
  recorder name): a file ffmpeg cannot decode is skipped until it changes,
  other failures back off the same on every server, growing with each failure,
  and the poster pass stops after three failures in a row (an offline share)
  or when no transcode node can be reserved. Like the extras' stills, a frame
  poster is stored whatever `metadata.cache_images` is set to, so with caching
  off, where sidecar files are not read, a movie with a poster file beside it
  shows a frame. Any other image replaces a frame: a sidecar or admin pick as
  usual, and in a fill-empty refresh (initial match, scheduled refresh) the
  merge treats an unlocked frame poster as empty, so even an unrated provider
  poster wins; with no image offered the frame stays. A frame's stored path
  only ever goes with its `frame:` source: when another image replaces it, the
  slot serves that image's remote path, or nothing while a local copy is
  pending, never the frame as a stand-in. A localized provider
  poster also replaces a frame for viewers in its language, although the frame
  sits under the `local/` keys that otherwise mark library artwork. Known limits: only the
  poster slot is filled, so a detail screen that shows only a backdrop still
  shows none; a frame saved between a refresh's read and its write can be
  overwritten by that write and is taken again on the next run; with
  `metadata.cache_images` off, the stored-artwork releaser queues a matched
  movie showing a frame for a refresh at most weekly; after an admin picks
  another image there is no way back to the frame; and a replaced file keeps
  its old frame while the poster slot is filled.
- Basename names attach to one of the item's own media files and beat generic
  names, as in Kodi. A series has no media file of its own (its request lists
  every episode file), so a series uses generic names only and
  `S01E01-poster.jpg` never becomes series art. Every other slot takes the
  first match.
- An item keeps up to 20 backdrops (`metadata.MaxItemBackdrops`), the first
  match being the primary (`media_items.backdrop_*`) and the rest stored in
  order in `media_item_backdrops`. After the named backdrops come the numbered
  families, in Jellyfin's order: `fanart-N` (or Kodi's `fanartN`),
  `background-N`, `art-N`, `backdropN`, each from 1 to 20 and stopping after
  three missing numbers in a row (Jellyfin stops after three misses in total,
  so Silo finds a superset). Then every image in an `extrafanart` folder,
  sorted by name. Jellyfin's `backdrops` folder holds theme videos and is not
  read.
- Generic names attach only in folders that hold a single content group; a
  shared `folder.jpg` in a flat multi-movie folder applies to none. A season
  folder that is the series root itself (a flat series) is not searched for
  season names, so the series' own `poster.jpg` is not reused as every
  season's poster.
- A library or subtree scan saves rows in `observed_media_locations` for folders
  with new files before processing any file, from the full walk list. Match
  workers run during the scan as soon as a file is stored. Without a row showing
  the observed root holds one content group, a match skips sidecar generic names
  (`poster.jpg`) and `movie.nfo`/`tvshow.nfo`. It takes provider images, and the
  post-scan check replaces them. A match must never treat a title as alone
  beside files the walk did not count. First the scan drops pre-walk rows with
  no present file (as from an interrupted scan); rows written during this walk
  stay. It saves multi-group rows even with unreadable paths, and one-group rows
  only for fully read folders with no row. Post-scan reconcile settles the rest.
- Files must be regular (symlinked leaves are rejected), non-empty, and at most
  25 MiB (`metadata.MaxArtworkSourceBytes`, which also caps provider
  downloads in `internal/imagecache`). Skips an admin can fix (symlink, oversize, unreadable) log at
  warn level; the rest at debug.

Caching and refresh:

- Sources are recorded as `file://<absolute-logical-path>?v=<size>-<mtime>`
  (mtime in whole seconds, so mounts reporting different sub-second precision
  agree) in `*_source_path` columns. The fingerprint exists only to change the source
  path when a file is replaced under the same name: the changed source
  re-queues the image-cache job (`EnqueueBatch` requeues on a different
  `source_path`), and the processor strips the fingerprint before confining
  and reading the file. Other consumers treat `file://` as a scheme prefix
  only. The first refresh after this fingerprint was introduced re-queues
  every local slot once.
- The metadata image-cache processor caches the file under
  `local/{contentType}/{contentID}/{hash8}/{imageType}/...` (`hash8` = content
  hash; the discriminator sits before the imageType segment because variant
  clamping reads the parent directory). A replaced image rotates the key. The
  catalog update that points at the new copy displaces the old one to the
  artwork revision GC, which deletes it only once nothing references it: an
  admin pick of the same bytes shares the key. Item deletion trims local
  paths to the content prefix.
- The process that discovered the sidecar copies it
  (`internal/metadata/local_artwork_copy.go`). Only `api` and `integrated`
  processes run refreshes and the image cache, and a refresh can only discover
  a file it can read, so that process sees the library mount. The refresh hands
  the local slots whose files it sees (item, season, episode; the copier takes any target type, and
  a person photo carries the owning item's content ID as `series_id` for root
  confinement) to `ImageCacheProcessor.CopyLocalArtwork`, which queues the jobs
  behind a 10-minute discovery hold that other drains respect and copies them
  on two background workers per process, claiming each job by slot. That claim
  ignores the hold and a missing-storage deferral, but not the backoff of an
  attempt that failed. The copies
  share one per-process budget with the queue drain and manual refreshes,
  sized from `metadata.image_workers` and its memory cap. Freed slots go to
  waiting callers in arrival order, a manual refresh ahead of background work;
  a claimed job that cannot start in time to finish inside its lease goes back
  to the queue.
  Refreshes never wait for a copy, and a manual refresh claims its own held
  discoveries without making them due for other servers, handing back any it
  cannot start still held. A slot that does not fit the in-memory backlog
  waits out the hold, after which any drain copies it.
- The queue keeps local jobs for retries, and any server may claim one. The
  processor confines each read to the owning library's `media_folders` roots:
  a lexical check on the logical path, then a symlink-resolving re-check (both
  path and roots are resolved, so a legitimately symlinked root stays valid
  while an intermediate directory symlink escaping a root is rejected). Each
  library root is opened as an `os.Root` before the path is resolved, and the
  file is opened through the handle that is the same directory as the resolved
  root, so a root or folder swapped for a symlink after that point cannot lead
  the open out of the library. A path whose folders lead out of every root
  through a symlink, as a per-title folder linked into another tree does, is
  read only when a folder it physically sits in, below the library root, also
  holds a present `media_files` row of the same title (the series, for season
  and episode images): the scanner reached that file through the same link.
  That folder is opened as an `os.Root`, that file must be the same file
  reached through it, and the image is read through it. Every cataloged
  file under the folder is tried before it is refused. Anything else stays
  the outside-roots failure, except that a storage error while checking, a
  failed listing, or a cataloged file that differs from its cataloged self
  only by identity (the next bullet) is a read failure retried as usual. The
  admin image picker reads sidecars the same way. When
  the re-check or the read fails, the processor probes, through
  `internal/rootcheck`, the nearest folder that exists at or above the file's
  folder, searching no higher than the library root: unless it lists entries
  or exists but denies listing (or is reached through a symlink out of the
  library, so the path escapes it), the storage is not mounted on this server (an
  empty or missing mount point, also for a share nested inside a present
  root, or a folder that fails to read or does not answer in time). A folder
  removed under mounted storage is therefore a stable failure, not a deferral. A
  deferred job goes back to the queue without counting an attempt, for a
  server that has the mount: after 10 minutes, or an hour when it was last
  deferred for the same reason, so storage no server mounts any more stays
  cheap. A local source that a refresh on a server without the mount keeps
  (see retention below) is queued the usual way, not handed to that server's
  copier, so its hold or deferral stays as it was; and a copy that claims a
  deferred job early leaves it its remaining wait (at least 10 minutes). A
  manual refresh makes such a job due again and starts its deferral
  over, and reports its artwork as still pending while a job of its target
  waits this way. Otherwise missing/unreadable/out-of-root and
  structurally-unusable (non-regular, over-cap) paths are stable failures with
  a long retry deferral; recovery is refresh-driven — the provider-artwork
  backfill sweep deliberately skips `file://` sources.
- The read of the image file never compares inode numbers: a network file
  system can renumber a file between two calls while nothing changed. The leaf
  is read when it is a regular file whose size and modification time equal
  what `Lstat` saw just before. A leaf that is not a regular file when `Lstat`
  runs (a pipe, a device) fails with `local image is not a regular file`, a
  stable failure. A leaf that is a different file when opened (a link to a
  file of another size, a pipe, a file of another size or time) fails with
  `local image read failed: file changed while it was opened`, which is not a
  stable failure, so the job retries on its backoff instead of parking. A leaf
  removed after the `Lstat` fails as a missing file.
  The open does not block, so a pipe swapped in cannot hold a worker. Two
  residuals stay inside the library root, which `os.Root` still confines: a
  regular file of the same size and time swapped in during that window is read,
  and so is a leaf symlink to a file of equal size and time, because `os.Root`
  follows links that stay inside the root. The two folder checks keep
  their identity proofs, the library root as the directory that was opened and
  the cataloged file as the file reached through the opened folder, and
  treat a mismatch that is only identity (a directory that is the same path, or
  two regular files of equal size and time) as transient:
  `local image read failed: library root changed while it was opened` and
  `local image read failed: cataloged file changed while it was checked`. A
  later file that vouches for the folder still wins, and a path that really
  leaves the roots keeps the stable outside-roots failure.
- Theme song discovery never compares inode numbers either. A theme file
  whose probe succeeds is listed only when an `Lstat` after the probe shows a
  regular file with the size and modification time the directory listing gave.
  A file that became a link, or has another size or time, makes the scan keep
  that directory's saved themes as they were.
- An admin's item Refresh, Reset or Complete Refresh rereads local artwork
  (sidecar files and images an NFO names by URL): the jobs it enqueues for the
  item, its extra backdrops, its seasons and its episodes run again even when
  an earlier job for the same source succeeded. A copy that is already running
  may have read the file before the request, so the enqueue sets
  `rerun_requested` on its row; when that copy finishes, succeeded or failed,
  `MarkSucceeded` or `MarkFailed` returns the row to the queue with a fresh
  attempt budget and clears the flag, and a worker claims the successor only
  after that, so its bytes publish last. Scans, the scheduled refresh and the
  library refresh job set neither. A worker running older code ignores the
  flag and finishes the row; the admin can ask again.
- Local jobs refused under the earlier inode check
  (`local image is not a regular file`, `local image path outside library
  roots`) are requeued once, by the first image-cache drain that finds no live
  node still running code from before the replay. A node's heartbeat names its
  build (`node_heartbeats.build_revision`; `unknown` when the binary carries no
  revision), and an empty value in a heartbeat from the last fifteen minutes
  holds the replay back, so a worker running older code cannot park a
  requeued job again. It is a heartbeat check, not proof that every older
  worker has stopped: one whose beats failed for longer than that can still
  park a requeued job. The replay runs in one transaction with the one-row
  `local_artwork_replay_state`, so two nodes cannot both run it, and it moves
  jobs in `queued`, `failed` and `running` status (a running row's lease is
  cleared, so its worker's late mark matches nothing) to `queued` with a fresh
  attempt budget. Remote, succeeded and other-error jobs are not touched. A
  job that fails for a real reason, a file that is not regular or a path that
  leaves the roots, spends that budget and parks again.
- Until the copy lands, a slot keeps serving the copy it already has. With
  nothing cached, it serves the best remote image the refresh found: for items
  the best remote candidate by the `applyBestImages` rules, for seasons and
  episodes the first remote poster or still that the local one displaced while
  provider results merged, or, when the refresh kept a local source it could
  not see, the remote one it chose. When the refresh offers no remote image for
  an item slot, which is always so for a local re-apply because it asks no
  remote provider, the remote image the slot was serving stays as the stand-in,
  as a cached copy would, so a copy that keeps failing never leaves the slot
  blank; clear art stored as the logo is the exception and never stands in. The
  slot's source stays the local file, so the
  copy replaces the stand-in through the source-matched update, and a refresh
  that offers no artwork at all leaves the slot, local source included, as it
  is. Locked artwork gets no stand-in, and neither does an image URL an NFO
  names: its slot stays empty until the image cache has downloaded it.
- With `metadata.cache_images` off, clients load artwork straight from the
  providers, so no local artwork is used (`localArtworkUsable`): refreshes,
  targeted season and episode refreshes, scan re-applies, and person photos
  drop local candidates, items keep no extra backdrops, and the image cache
  claims, copies, and downloads nothing. NFO text still applies. A refresh
  also stops keeping stored copies: `preserveCachedArtwork` lets a provider
  path replace one unless the artwork is locked, and an unlocked item's stored
  poster, backdrop, and logo count as empty for `applyBestImages`, so even a
  fill-empty refresh takes an unrated provider image. Artwork stored before the
  setting went off is released by `StoredArtworkReleaser` (see
  [settings-api.md](../settings-api.md)).

Precedence: local artwork beats remote providers wherever the NFO provider
sits in the chain.

- Items: `applyBestImages` always applies a local candidate, so rating-0 local
  art fills already-matched items.
- Seasons and episodes: `accumulateSeasonResults`/`accumulateEpisodeResults`
  merge first-provider-wins, except that a local poster or still replaces a
  remote one from an earlier provider (`internal/metadata/local_artwork_precedence.go`).
  The remote poster a local one displaced stays on the merged result, and a
  write that touches only a season's localization row (a refresh in a
  language other than the item's canonical one) stores that provider poster,
  as item localization rows skip local candidates.
- A refresh that does not rediscover a slot's local art (a `file://` source,
  served from its cached `local/` copy or, while that copy is pending, from
  what the slot served before or a remote stand-in) keeps it, so a server
  without the mount cannot hand the slot and its queued job to a provider,
  unless the sidecar's own folder answers
  and lists entries: then the file is either missing or still on disk but no
  longer offered (renamed out of the naming rules, replaced by a better match,
  or local metadata disabled), and the slot takes the provider's art. A folder
  that is missing, empty, unreadable or slow to answer is what an unmounted
  share or a vanished nested mount looks like, so the local copy stays. When
  an item's media moves, the old art therefore stays only while its former
  folder is gone; a former folder that still lists entries proves the library
  is mounted, so the slot takes the new folder's local art or, without any,
  the provider's. The folder is probed through `internal/rootcheck` with its
  timeout, once per folder, before the sidecar itself is looked up. This
  applies only at a level (item, season, episode) where the local provider
  answered a request for artwork in this refresh (`withLocalArtworkSearched`):
  with local metadata off for that level, during an Identify, in a run that
  leaves local metadata out because the NFO names another title (see
  Identity above), or when the local provider's call failed, cached local art
  is stored artwork like any other and no library folder is probed. A slot
  such a refresh, or one with locked artwork, leaves on its remote stand-in
  keeps its local source, as a slot left on its cached copy does.
- Banner, thumb, clear art, disc art and the backdrops after the primary come
  only from sidecars, so the rule above has no provider art to fall back
  to. When a refresh searched the item level and did not return a slot's
  sidecar, the slot is cleared once the sidecar's folder answers (the file is
  missing or no longer qualifies) and kept while it does not. A refresh that
  did not search the item level leaves the slots alone. Their cache jobs and
  storage follow the poster's; an extra backdrop's job targets its
  `media_item_backdrops` row (`item_backdrop`), and its local key carries a
  hash of the sidecar's path beside the content hash. Two sidecars with the
  same bytes get different keys, so re-caching one backdrop never deletes
  another's prefix, and a backdrop that moves to another row keeps its key. A
  stored backdrop the refresh did not find again stays unless its sidecar is
  gone; a removed `extrafanart` folder counts as gone once the folder holding
  it answers.
- Localization: local art is language-neutral. Localization rows skip local
  candidates, and the read-side overlay (`internal/catalog/localize.go`) keeps
  base art served from a `local/` key (`artworkkey.IsLocal`), so a viewer in
  another language sees the same local art. A slot whose local copy is not
  cached yet still serves its earlier art or remote stand-in, which a
  localized image may replace.

### Artwork and photos an NFO names

An NFO's `<thumb aspect="...">` (no aspect is a poster, tried after the
thumbs that name an aspect, and never a TVDB banner path), `<fanart><thumb>`, a
tvshow's `<thumb season="N">`, and an episode's `<thumb>` fill the poster,
logo, backdrop, season poster, and episode still slots (`nfo/art.go`). A
reference is a path relative to the NFO or an http(s) URL:

- A local path must stay inside the folders holding the item's media files or
  directory-level sidecars, also with symlinks resolved, and pass the sidecar
  checks. It becomes a fingerprinted `file://` source, like a sidecar's.
- A URL loses credentials and literal non-public addresses up front and
  becomes an `nfo+http(s)://` source (`metadata.LocalMetadataURLSource`). The
  NFO's author is not a trusted provider, so such a URL is handled like a
  sidecar file: `isLocalImageSourcePath` counts it, it waits in
  `*_source_path` until the image cache downloads it through its
  public-address guard, it is never served to clients or fetched by
  jellycompat's image proxy, and, like all local artwork, it is not used while
  `metadata.cache_images` is off. Like a sidecar, it is copied again by an
  admin's refresh, the ladder backfill, and the repair of a missing stored
  image. A scan, scheduled refresh, or library refresh does not copy it again
  while its stored copy and URL are unchanged; the provider-artwork sweeps
  never do. Its copy is attributed to the `nfo` provider and keyed like a
  provider's (`nfo/{contentType}/{contentID}/{imageType}/...`); only `file://`
  copies use the content-hashed `local/` keys. `artworkkey.IsLocal` counts
  both as library artwork, so a viewer's localized provider art does not
  replace either. A refresh keeps the copy until it reads the NFO and the NFO
  no longer names the URL: a fill-empty refresh that could not read the NFO
  (`withLocalMetadataUnreadable`) keeps it, as it keeps a sidecar copy on a
  share that does not answer.

Banner, clear art, disc, key art, and landscape references are parsed with no
slot to fill: `nfoArtImageTypes` is where a new slot connects.

Precedence: a sidecar file wins its slot, so the provider offers NFO-named art
only for slots discovery left empty; being local, NFO-named art then outranks
every remote provider in `applyBestImages`, and an NFO-named season poster
or episode still replaces a remote one in the season and episode merges.

An actor's `<thumb>` resolves the same way into the credit's
`LocalPhotoSource`. People are shared across titles, so after the credits are
stored `applyLocalPersonPhotos` gives a person the photo only when they have
none (nothing, or `-`), or when their photo came from the same NFO (the same
source, or a local file in the same folder). A provider's photo, even one
still waiting for its copy, stays. It queues a person image-cache job whose `series_id` is the
title, so the processor confines a local read to that title's library roots;
a title's interactive artwork refresh leaves those person jobs out of its
scope. A person refresh keeps a cached NFO photo over a provider's. Like other
local artwork, NFO photos are used only while `metadata.cache_images` is on;
photos already copied stay (the stored-artwork release leaves people alone).

### Multi-library precedence

A title held by several libraries has one slot per artwork kind, and each
library offers its own local files. Each library's writes record what it saw
in `local_artwork_observations`, one row per target (item, season or episode)
and library: for each slot the library read cleanly, the candidates it offered
(source, name tier and the file that supplied it), or none. A slot the library
could not read cleanly is absent from its row. A write in a library
(`artworkFence.plan` for items, `childArtworkPlan` for seasons and episodes)
folds the fresh view of its own library and the stored rows of the others into
one action per slot (`selectLocalArtwork`):

1. A locked slot is kept.
2. A slot whose current source belongs to a library that has no view of it is
   kept, since that library may still offer it. A source belongs to the
   libraries whose row lists it; else, for a sidecar file, to the library whose
   root holds it; else, for an image URL an NFO names that no row lists, to
   every library.
3. Otherwise the best candidate across the known views wins: the lowest name
   tier (a basename suffix such as `-poster` ranks first, then a generic name,
   then art an NFO names), then the origin file's path bytes, then the source.
   The tier is the name alone: a library with more versions or deeper folders
   does not rank lower, and the order the libraries write in never matters.
4. With no candidate, a provider image decides; else the poster, backdrop,
   season poster and episode still keep their art, and a banner, logo, thumb,
   clear art or disc slot holding a local source clears.

A write that corrects the match (a manual refresh with a corrected NFO; see
the rules for a corrected match above), written in the item's own language,
starts the selector from the stored art without the previous match's provider
artwork, so rule 4's keep restores none of it. A slot whose art was only that
provider artwork takes the winning local candidate or the new match's image,
and ends empty when there is neither. Locked slots and slots holding a
library's local source, an upload or a video frame follow the rules above as
for any other write. An Identify reads no local files, since the admin's choice
outranks them, so it takes no fence, runs no selector and stores no
observation: it writes the item's art as a write of a title held by one library
does.

A title held by one library with no stored row takes none of this and writes as
it did before. When a title falls back to one library, every row of the title
is removed, that library's too, since a title held by one library needs none. Seasons and episodes select per exact child: a season's libraries
are the libraries holding any of its episodes, a write replaces the rows only of
the children and slots it read cleanly, and it stores them after the child rows
and their cache jobs were written. When a library's files that held a child's art
are removed, the child goes through the same selection, so the next library that
offers art takes the slot. A localized season row takes no local art,
because a local source goes to the base season's source column, so it has no
slot to select.

A library whose writes did not run since the title joined it, a library that
left it, and a write that failed before storing its rows leave art decided
without that library's view. The scan check of a library (`CheckLocalSidecars`)
closes that gap after its fingerprint loop (`reconcileLocalArtwork`): for the
items, seasons and episodes with a file of the library in scope that either have
no row of the library while two or more libraries hold them, or still have the
row of a library that no longer holds them, it writes the art alone (no text,
identity, credits, videos or refresh bookkeeping), through the same selector,
lock and commit. For a season or episode that means the artwork columns of its
stored row alone: no other column changes except `updated_at`, which moves with
a changed slot, no row is created, and the series' state is not synced. A bounded number of targets run per check, in an order that
changes every call (a hash of the content ID and a per-call seed), so a target
that keeps failing does not hold the first places. A target whose files the
node cannot reach is skipped and stays out of date, so convergence starts with
the first scan of the library that runs on a node mounting it (with the default
schedule, the daily scan at 02:00) and takes one scan per 500 targets. Until
then viewers see the art decided earlier, and a deleted library's art stays on its surviving shared titles until
a surviving library's next scan on a mounting node.

### Admin image picker

`GET /api/v2/admin/items/{id}/images` also offers a movie's or series' local
sidecar artwork. The built-in sidecar discovery runs with the item's media files
and sidecar directories, so it finds the same files a refresh would, and it runs
whether or not the library's metadata chain uses the NFO provider: choosing an
image is an explicit admin action. Local choices come only from that discovery;
a `file://` URL returned by any provider in the chain is dropped, so a provider
cannot get another library file offered as this item's artwork. Only sidecar
files (including files an NFO names by relative path) for the slots an admin can
apply (poster, backdrop, logo) are offered: an image URL an NFO names has no file
to read here, and banner, thumb, clear art and disc art cannot be applied. Each
local choice has the provider ID `local`, keeps its fingerprinted `file://`
source as `original_url`, and shows a 300-pixel-wide WebP preview as an inline
`data:` URI (the web client authenticates with a bearer token, so an `<img>`
cannot fetch an authenticated preview route). Local choices lead the list, ahead
of every provider's, in discovery order, so each slot's first local choice is
the sidecar file a refresh uses when it takes local artwork. The preview is read under the same
root confinement, symlink and size checks as the processor; a file that fails
them is left out of the list, and the list's `provider_errors` reports it under
`local`. Only the movie and series list does this: any other list treats a
provider's `file://` URL as an ordinary provider choice and never reads it.

`POST .../images/apply` with a `file://` `original_url` caches the file only
when the item's sidecar discovery offers that exact source for that image type,
so a file replaced since the list (a new fingerprint) must be picked again. It
reads the file under the same checks, stores it under the same `local/...` key
the processor would use, and publishes the fingerprinted source with the images
lock like any other choice. Seasons and episodes keep provider-only
choices. The server answering the admin API reads the file, so it needs the
library mounted, like a server that copies local artwork; on a server without
the mount discovery finds nothing and local choices are not offered.

An admin can also upload a poster, backdrop or logo for a movie or series, or
a season's poster (`POST .../images/upload`). Silo does not write into library
folders, which are usually mounted read-only, so the upload is stored only in
artwork storage: under the same `local/...` keys as cached sidecar art, with
the image's digest as the key discriminator. It is published with the images
lock, and its source is `upload://sha256:<hex>`, one of the non-provider
schemes image caching, artwork reconcile and the ladder backfill never try to
download. A storage reconcile that resets cached artwork in bulk still checks
each upload's object and clears the row only when the object is gone. The list offers the upload as a local choice only while the item
shows it; applying another image replaces it, and revision GC reclaims it
after the grace period like any displaced revision. Its only record is the
item's artwork columns, so there is no upload table to keep in step with
content ID moves or GC references.

The reads open each library root as an `os.Root`, which needs read (list)
permission on the root directory, not only search permission. The scanner lists
the roots, so a server that scans a library already has it.

## Series depth and mixed libraries

`SeasonsRequest`/`EpisodesRequest` carry local path context; `season.nfo`
(and the show's `tvshow.nfo`) supply season name/plot/air date, `<basename>.nfo`
and the episode still (see above) supply episode metadata/thumbs
(`internal/metadata/nfo/series_depth.go`). **Naming
supplies structure; NFOs supply metadata**: NFO season/episode numbers are
advisory — directory/filename-derived numbers win with a warning. Episode NFOs
work without a `season.nfo`; `SynthesizeFallbackEpisodes` still covers
NFO-less episodes.

In `mixed` libraries, movie-vs-series is decided per file by naming before any
provider runs (`internal/naming/filename.go`); the NFO provider is seeded into
all levels and behaves as in dedicated libraries. The provider's root-element
type guard means a `tvshow.nfo` next to a movie-classified file is ignored,
never applied; the per-root Type override is the correction path. This is the
contract for sports/mixed libraries (events as movies, weekly shows as series).

## Change detection

A matched item picks up an edited NFO or sidecar image without a manual
refresh (`internal/metadata/local_sidecar.go`, `local_reapply.go`).

The checks below skip unmatched items. A pending, unmatched or ambiguous item
that no provider gives metadata still takes the sidecar poster, backdrop and
logo beside it on each metadata run (`saveProvisionalLocalArtwork`,
`internal/metadata/local_artwork_discovery.go`). An item whose title waits in
a match queue gets a run from a library scan only when something changed (its
files, NFO or sidecar images, its group override or the library's provider
chain), or when a provider was unavailable at the last attempt and the next one
is more than five minutes away. Otherwise the run comes with the queue's next
attempt, or with a scan once the title has been parked for a week
(`internal/metadata/match_queue_waiting.go`). An unmatched item not waiting in
a match queue still gets a run from every library scan.
The write touches only those artwork columns, and only while the row is still
provisional and holds the sources and artwork locks of the slots it writes as the run read
(`ItemRepository.UpdateProvisionalArtwork`), so a match, Identify or admin
artwork choice or lock made meanwhile wins. A slot taking a new sidecar drops
the cached copy of its previous one, so a replaced file shows no image until
its new copy lands. A slot on its sidecar is queued again on each run until it
holds a cached copy, which can then only be that sidecar's. Remote images are
not applied, nor are the
other item slots, season posters or episode stills. A removed sidecar goes
unnoticed, so its stored copy keeps serving. An item an admin marked to stay
unmatched (`match_ignored_at`) is not processed and takes none.

- **Fingerprints.** `local_sidecar_fingerprints` stores, per library and per
  item, season and episode, a SHA-256 of the path, size and modification time
  of the sidecar files the local provider applied. The provider reports those
  files itself (`LocalSidecarProvider`, `internal/metadata/nfo/sidecars.go`)
  with the same lookups as `GetMetadata`/`GetImages`/`GetSeasons`/`GetEpisodes`,
  so lookup rules live in one place. A season's files include the show's
  `tvshow.nfo` where it names the season or its poster, and an item's include
  every image slot and backdrop `GetImages` fills. Item rows also
  store a digest of every sidecar-type file in the item's folders (its files'
  directories and observed root) and the provider IDs the NFO declared. Rows
  follow a content ID rename and go with their library.
- **Equality, not timestamps.** A change is any difference in the applied
  set, a size, or a modification time: an edit, a new higher-precedence file,
  or a removed one. Silo never compares a file's time with when it last saved
  the item.
- **Scans** (library, subtree and file). The video walk keeps the names of the
  sidecar files in every directory it reads (`scanner.SidecarListing`) at no
  extra filesystem cost. After matching, `libraryingest` calls
  `CheckLocalSidecars` for the scanned scope. In libraries that take local
  metadata, each listed directory's sidecars are stat'ed once; an item whose
  folder digest is unchanged costs nothing more. Otherwise the provider
  lookups run, and only a changed fingerprint re-applies. A scan narrower than
  the item (one season's folder) checks only the seasons and episodes it read
  and keeps the stored folder digest, so the next full scan still sees changes
  in the folders it skipped. A changed item gets a `catalog.item.changed`
  event (at most 100 per scan).
- **Events.** For file changes from the library monitor and autoscan,
  `scantrigger` resolves an `.nfo` or sidecar image in a video library to a
  subtree scan of its folder (`Request.SidecarFolder`; the scan API still
  rejects non-media paths). One directly under the library root is not
  routed, so one edit in a flat library never becomes a full library scan;
  the next library scan picks it up (see Known limitations). The
  Jellyfin-compatible autoscan endpoint already scans a rejected file's
  parent folder. The monitor's quiet window and the scan queue's coalescing
  debounce bursts.
- **Scheduled refresh.** `refresh_metadata` checks each item target it visits
  with `CheckLocalSidecarTarget`, from the item's applied files alone, before
  its own refresh, which can move a local item to a new content ID. When the
  check re-anchored the item (a changed identity), the scheduled refresh runs
  under the item's new content ID. A re-anchored item's record is stored, and
  its change published, under the content ID its media file names after the
  refresh.
- **Re-apply.** Local files only, no remote provider call. The item's NFO
  values merge with `MergeReplaceUnlocked` through `mergeAndPersist`
  (`localReapply`), so field locks win and lists the NFO supplies replace the
  stored ones; credits keep the provider IDs and photos the stored cast
  already has. Local artwork applies as on any refresh, so an image replaced
  under the same name gets a new `?v=` source and is cached again; identity,
  videos and refresh bookkeeping are left alone. Seasons and episodes merge their local
  results with `MergeReplaceUnlocked` through `persistSeasonAndEpisodeRows`.
- **Chain order.** A level's local provider always runs ahead of its remote
  ones (see Precedence), so wherever a level has one, its NFO text, artwork
  and identity are tracked and re-applied. A series match records which
  child levels were off in the same transaction that marks the series
  matched. The `no-season:` and `no-episode:` prefixes in `folder_digest`
  survive a missing child batch, a partial scan or a failed check. When a
  level gains a local provider, the next full scan checks the series even
  if its files have not changed. The first check of an unrecorded child
  at that level records the files without applying them. Subsequent edits
  apply as usual. If a level becomes active during a match, a scan can
  see the series before its child rows exist. After writing the rows, the
  match checks the saved chain for levels that were off. If one became
  active, it reads the stored child IDs after fallback synthesis and records
  their files, including those of episodes the scanner supplied. The match
  keeps any record a scan already stored. If a lookup or write fails, the
  match clears the folder hash for a retry while retaining the disabled
  levels, provided the item fingerprint still matches. An older scanner
  ignores these markers and can apply untouched files on activation. See the
  [cluster cutover policy](api-contract.md#cluster-cutover-policy) for the
  supported recovery procedure.
- **Symbolic links.** The folder digest records whether each sidecar name is a
  link, and the size and time of what it names: an edit to a linked NFO is
  seen, and so is replacing a linked image (which discovery skips) with a copy.
- **Identity.** The NFO's IDs are compared with the item's identity as a
  refresh compares them (see Identity): IDs recorded as dead count on neither
  side. When the NFO now declares an ID it did not declare last time
  (removing one never counts), and that ID contradicts the item's or gives a
  locally matched item its first provider ID, the change runs a manual
  refresh, which re-anchors the item as described under Identity. An admin's
  Identify choice (`media_items.identity_chosen_at`) outranks any declared IDs
  that don't confirm it: the item keeps its identity, nothing local is
  applied, and the conflict is logged. The same holds when the NFO's IDs did
  not change but contradict the item's. A series whose NFO names another
  title by these rules applies none of its season or episode files either.
- **First sight records.** A match that moves an item to matched records the
  sidecar files it read, in the transaction that marks the item matched, and
  records the seasons and episodes it created once their write succeeded.
  A film that was already matched (such as one whose library was removed and
  added again) gets a marked record when it has none in that library, because
  the match may have run before the scan saved the film's folder and so missed
  its files, and the next check applies files only when there is a record to
  compare against. A check that finds the mark applies the folder's files but
  keeps the film's identity whatever ID the NFO declares (an NFO that names
  another film applies nothing), and when another library also holds the film
  or an admin chose it with Identify, the NFO fills only empty fields while
  local artwork still applies; after that check the mark is gone and a later
  edit counts as an edit again. A film found by its folder's ID tag instead of a
  match gets the same marked record, unless the library's metadata language is
  another than the film's. An already matched series gets none, since a
  show record without records for its seasons and episodes would make the
  check apply their files as well. If
  the initial file check or the lookup of declared IDs fails, the match
  stores no record, even if only one episode was unreadable. The next scan
  establishes a baseline and can miss an edit made before that scan.
  After a successful first check, the match checks again after its last
  provider read. For an item with a local provider, a failed second check,
  different stamps or an unreadable item file leaves the item `unsettled`
  for retry. With no local item provider the fingerprint stays empty,
  even when a child check fails. A season or episode whose stamps differ
  gets no record. The same applies when its level could not be read or
  the child write failed. A later scan treats an unrecorded child as new if
  its level was already enabled. A narrow scan, offline mount or busy lock can
  delay that check. The scheduled refresh also checks the item itself.
  A scan's retry, or another refresh within one library, that matches a movie
  records its files too. A retry or scheduled refresh fills only what the movie
  lacks, which can leave the title from the file name, so the next check applies
  the files. When another version joins a movie that is already matched, its
  record in that library is marked for the next check. If the version's match
  also wrote to the movie, that check applies the local files again even if they
  are the same ones: the match did not read the other versions' files, and can
  have added the providers' lists to those of an NFO or replaced local artwork.
  For a movie an admin identified, or one that another library has local files
  for, only changed files apply. That check asks for this when it uses the mark,
  so text chosen since the match stays, and local artwork still applies. An ID that an NFO declares doesn't
  change the movie in such a check, because a file that came into view with a
  version is no edit. A correction made in the same scan that adds a version
  therefore needs a manual refresh or Identify. In a library whose
  metadata language is another than the movie's, such a check applies artwork
  only. No check uses a mark before
  scans have saved all of the movie's folders, because an NFO in an unsaved
  folder is out of view until then and would look like an edit later.
  The mark is part of the stored fingerprint, so
  a check that read the record before the version joined does not write over it.
  A scan of an item without a record, including one matched before upgrade,
  records the files without applying them. It covers all seasons and
  episodes even when the scan targets one season folder. An item whose
  media file cannot be read (an offline mount) is skipped, so its sidecars
  never read as removed. An item whose files cannot be loaded from the
  database records nothing. Nor does one whose NFO
  lookup fails (no NFO applies and one cannot be read, or its share is not
  there), as `GetMetadata` would fail; or a series seen for the first
  time whose seasons and episodes could not be checked: it stays in
  first-sight mode until they are. A re-applied series stores its folder
  digest only after its seasons and episodes were checked, so a scan stopped
  in between leaves them to the next one. A scan also stores it only while
  every season and episode the series' files name has a row: a match marks a
  series matched before it writes its children, and a scan that lists it in
  between stores a marker instead, so the next scan looks the series up again.
  A second scan with the same count stores the digest. A file that never
  gets a row costs just one extra lookup. When a newly active
  level still needs a baseline, the digest keeps those flags after a `|`.
  Scans compare the part before `|` to skip unchanged folders. A later
  check still recognizes first sight if the match stopped before recording
  the child files. One window remains: two full scans inside
  one match's gap between the item commit and the child writes, with no child
  written between them, count the same number, so the second stores the digest.
  An episode edit made in that gap then waits for the next change to the
  folders or a refresh. A first-sight record never replaces
  one another check stored meanwhile. A fingerprint advances only after its
  re-apply succeeds, including its credits and queueing its artwork, and only
  when every lookup it needs (provider chain, observed roots, library
  language, Identify choice) succeeded, so a failure is retried by the next
  check. A season or episode row that fails to upsert is the exception
  listed under Known limitations.
- Everything runs inside existing queued work (`scan_runs`, the
  `refresh_metadata` task) on API/integrated nodes. A re-apply and its stored
  fingerprints happen under a Postgres advisory lock per title (the item, or the
  series for its seasons and episodes), shared by every library that holds it,
  after the record and files are read again, so two checks on any nodes apply
  one change once and never store a fingerprint newer than the item shows. A
  write that selects artwork between libraries reuses the lock its caller holds
  and otherwise takes it once, with the same wait; when it cannot, it fails busy
  and stores nothing. A write that conflict recovery moved onto another row
  first is the exception: the move has committed, so the busy result reports
  the row the item moved to, with none of the write's artwork stored there.
  The rest of a scan's records are written in batches outside the lock: a
  first record only where none exists, any other only while the stored
  record still holds the fingerprint the scan read, so a batch never
  overwrites what another check stored meanwhile. A
  check that finds the lock held waits up to 30 seconds, so an edit saved
  during another check's re-apply is applied right after it; past that it
  stores nothing and the next check looks again. PostgreSQL enforces the wait
  (`pglock.Acquire`), so a check that gives up leaves no session queued on the
  lock. A process holds or waits for at most a quarter of its pool's
  connections' worth of these locks, and never more than four, since each pins
  a pooled connection while its re-apply runs. The wait covers getting that
  connection too. With a pool of two connections or fewer the lock takes a
  connection of its own, one per process, so the re-apply keeps the pool's.

## Known limitations

- The admin image picker offers local art for movies and series only, not
  for seasons or episodes.
- Seasons have no banner, thumb or extra backdrops (`seasonNN-fanart`,
  `seasonNN-banner`, `seasonNN-landscape` and their season-folder forms are not
  read).
- In movie and series NFOs, `<thumb aspect="banner|landscape|thumb|clearart|discart|disc|keyart">`
  references are parsed but fill no item-art slot (`nfoArtImageTypes`). Episode
  NFOs are the exception: every non-empty episode `<thumb>` is read as the
  episode's still, whatever its aspect (`episodeArtRefs`). A provider that
  offers banners, thumbs, clear art or disc art
  returns `RemoteImage` entries of type `ImageBanner`, `ImageThumb`,
  `ImageClearArt` or `ImageDisc` (plugin image kinds `banner`, `thumb`,
  `clearart`, `disc`), and `applyBestImages` fills the slot when no sidecar
  does.
- A value removed from an NFO keeps its stored value: Silo records no
  per-field provenance, so re-applying cannot tell an NFO-supplied value from
  a remote one. Removing a sidecar image likewise keeps the cached copy until
  a manual refresh.
- A sidecar directly under a library root (a flat movie folder) is not routed
  by file events; the next library scan picks it up. In a flat folder every
  item shares the folder digest, so one change there runs the provider lookups
  for each item in it.
- Changed season and episode rows are written by the shared
  `persistSeasonAndEpisodeRows`, which logs a row that fails to upsert, and a
  failure to queue the artwork of children held by one library, instead of
  returning the error. The child re-apply and a direct season or episode
  refresh return the errors the write does return (an unreadable episode order,
  a busy series lock, and, for children two libraries hold, a failed write of
  their rows, a failed queue or a failed commit of their observations), so the
  fingerprints stay and the next check applies them again, and an admin's
  refresh reports the failure. A row of children held by one library that
  failed to upsert still advances its fingerprint and keeps its old values or
  artwork until its sidecar changes again or the series is refreshed.
- A series held by several libraries that has an explicit episode order decides
  its seasons' and episodes' art from the stored views of the libraries only,
  on a scan, a re-apply and a reconcile alike: a write cannot match the files'
  numbers to the renumbered rows, so it reads no fresh view of the files, the
  art stays as stored, and no observation records what the files hold.
- An item whose files span several roots is checked only while every root is
  reachable, since a sidecar on an offline root reads as removed.
- Two checks recording an item for the first time at once may take an edit
  saved between their reads as the baseline, when the later read is stored
  first.
- Images in a subfolder of an item's folder (`extrafanart/`, or one an NFO
  names) are part of its fingerprint and apply with every re-apply, but scans
  and file events watch only the item's own folders, so a change there alone
  waits for the scheduled refresh's check or the next sidecar change beside
  the item.
- An actor photo an NFO names (an `.actors` image) is not fingerprinted:
  replacing it under the same name takes effect at the item's next re-apply
  or refresh.
- Multi-part movies: in a folder holding multiple content groups, only
  `<basename>.nfo` and the stack base name are read; a differently named NFO
  there is not found.
- No NFO writing, no music/audiobook/ebook NFO (those ecosystems use
  OPF/metadata.json — future builtin providers via the same registry).
- Feature detection: an entry with `local: true` in
  `GET /api/v2/libraries/provider-defaults`.
- `<set>` (movie collections) is not mapped: `MetadataResult` has no
  collection field, so `nfoCommon` (`internal/metadata/nfo/nfo.go`) does not
  decode it.
- `<userrating>` is parsed into `UserRating` but never emitted; Silo has no
  per-user rating slot in `MetadataResult`. `TestParseNFOData_TableCases`
  covers a document with only `<userrating>` producing no ratings.
- Multi-episode NFOs (several `<episodedetails>` roots in one file) are not
  supported. The parser keeps the first block and sets `MultiEpisode`, and
  `internal/metadata/nfo/series_depth.go` logs a warning with the file path
  (`TestParseEpisodeNFO_MultiEpisodeDocumentTakesFirst`).
