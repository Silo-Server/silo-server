# Episode ordering

How a series' seasons and episode numbers are chosen, how stored episodes
follow a change of order, and how files find their episodes. The code is the
source of truth; the main pieces are `internal/metadata/series_structure.go`,
`episode_order.go`, `episode_order_custom.go`, `episode_renumber.go` and
`default_order_listing.go`.

## Who numbers a series

A series without an explicit order merges every provider's seasons and
episodes by number, in chain order (`mergeSeriesByNumber`), and is never
renumbered. A series has an explicit order (`seriesShowsOtherNumberingFor`)
when an admin chose one, when its library follows a provider other than the
first remote provider of its Episodes chain, or while a listed episode still
records numbers an earlier order gave it (file or provider numbers, or another
provider's numbering); a series returned to the default order keeps it for the
one refresh that clears those numbers.

Providers can number one series differently in their default orders: an anime
season TVDB splits in two can stay one long season on TMDB, so TVDB's S2E10 is
TMDB's S1E35, and merging by number stores both. Such a series still lists
only the numbering of the provider that numbers it: the first remote episode
provider of its Episodes chain, a plugin included, taken from the combined
chain of its enabled libraries (`seriesDefaultStructureChain`). A plugin that
answered a full refresh with nothing but artwork (no seasons or episodes, or
only numbers with posters and stills) numbers nothing, so the canonical write
follows the next provider (`fallbackProvider`). A scoped refresh or a
localization write never makes that switch. After a
canonical write, `reconcileDefaultOrderListing` marks the rows that provider
doesn't list `unlisted`, in each season it returned episodes for and, when its
seasons call answered, in each season it doesn't have; a season refresh marks
its own season (`listScoped`); a localization write, full or scoped, leaves
the other rows alone and unlists only the ones it created that the provider
doesn't list (`unlistCreatedEpisodes`). A row with an `episode_libraries` link
is always listed. Unlisted rows keep their text and IDs. The calendar,
upcoming lists and series air dates skip an unlisted row unless a library
holds its file (`episodeShownSQL`); a season's finale follows its listed rows.
Nothing is marked when that provider failed, has no episodes, or isn't the
series' provider because the refreshing library's chain lacks it, and nothing
is unlisted while its own seasons are unknown (`defaultOrderMarking`): a full
refresh needs its seasons call to have answered, and a season refresh needs it
in the Seasons chain, since episodes are fetched only for the seasons the
Seasons chain and the files name. A full refresh then still lists the rows at
its numbers. When a scan finds a file named for an unlisted row's numbers, it
lists the row again so the file links to it (`relistDefaultOrderEpisodeSlot`).

A match or scheduled refresh of a whole series otherwise only fills empty
fields, but it can move an unlocked stored air date to the one from the
numbering provider or a local NFO. When libraries use different installations
of the same provider, only the first installation in the series' combined
Episodes chain can move a date, saved orders included. A failure in a later
installation leaves the first installation's answer usable. A write that moves
a date checks the chain again; if the selection changed during the refresh,
existing dates stay until the next refresh. Refreshes that replace metadata,
such as a manual refresh, store the merged date instead.

A provider switched off for every library of the series leaves its rows behind,
and the link pass reads only unlinked files, so files would stay on them. A
full refresh that knows the numbering provider's seasons therefore moves
by-date files from a row whose only TVDB and TMDB IDs come from switched-off
providers to the numbering provider's row with the same date and title
(`moveFilesOffDisabledProviders`). The row's provider IDs, availability,
admin-written and AI-translated text, and the user state
`reattribute.MovePairs` covers move along. Nothing moves them back, so it moves
only what is certain: the provider must have an entry that is off in each
library, since an uninstalled one has none, and the title must match the file's
or, when its name has none, the old row's. A row moves whole or not at all, to
a row that no other row picks and that has neither files nor a switched-off
provider's ID. It stays stored, unlisted, so a client that still holds its ID
finds an episode without a file. Files named by number keep their row.

One provider numbers a series with an explicit order: its **structure
provider**. A metadata refresh fetches every remote provider's seasons and
episodes and keeps them apart until the structure is chosen
(`mergeSeriesStructure`):

1. The preferred provider is the series' own choice
   (`series_episode_orders.provider`), else its library's
   `media_folders.episode_order_provider`, else the first remote provider of
   the library's Episodes chain. Every library holding the series shares its
   episode rows, so the library setting is read from the first of its enabled
   libraries, in library order, that sets one.
2. If the preferred provider has no episodes for the series, the next remote
   provider in chain order that has some numbers it. A provider that failed
   (not a 404) stops the search: falling past it would renumber the show for as
   long as it is down, so the refresh keeps the stored episodes and fails, since
   it did not apply the order. When no remote provider numbers the series (a
   404, or none has its episodes), the refresh keeps the stored episodes too.
3. Other providers only fill empty fields of the structure's episodes, through
   the **bridge** (`bridgeEpisodes`): a shared provider ID, then equal-size
   runs of consecutive same-day episodes, then the same numbers on the same
   day, then the gaps between matched neighbours, and last the same numbers on
   air dates a day apart. Every pass after the first reads a structure
   episode's numbers and order as its place in its provider's default order,
   which the other provider numbers by, since a chosen order can swap
   episodes. A response with no default numbers at all is read by its own
   numbers. In one that has them, an episode without them has no such place,
   and a place two episodes share names neither; those pair only by ID or as a
   date's only episode, and while any episode lacks a place of its own, the
   gap and day-apart passes don't run, since they count positions it would
   hold. The last pass pairs only in a regular season where both providers
   list the same episode numbers, each once, and no stronger match pairs
   different numbers. A bridged episode keeps the structure provider's season
   and number.
4. Local NFO data describes the library's files, so it is numbered in the
   series' file order. It merges into the episode whose file numbers match
   (`mergeLocalEpisodes`, after `assignFileNumbers`), in chain order, and the
   episode keeps the structure provider's numbers and IDs. An NFO episode with
   no match adds an episode only while file names read as the shown numbers;
   otherwise it is dropped and fallback synthesis covers its file. NFO seasons
   fill only seasons the structure has. Without a structure, NFO episodes are
   not written: they are numbered like the files and the stored rows like the
   order, so merging them by number would put one episode's text and IDs on
   another's row.

The structure provider can serve one of its **episode orders**: TVDB season
types (aired, DVD, absolute, alternate) or TMDB episode groups, listed by the
plugin's `EpisodeOrders.ListEpisodeOrders` and requested with the `ordering`
field of `GetSeasons`/`GetEpisodes` (silo-plugin-sdk, capability metadata key
`episode_orders`). The order's numbers are then laid out:

- `seasons` keeps them;
- `absolute` numbers every regular episode 1…N in one season, specials apart;
- `custom` places each episode where an admin put it
  (`series_custom_seasons`, `series_custom_episode_slots`), keyed by
  `<provider>:<provider episode id>` so the arrangement survives renumbering.
  An episode the arrangement does not place goes after the last custom
  season's episodes. A custom season takes the title, description, artwork
  and air date of the order's season with the same number unless the admin
  wrote its own title, description or uploaded poster, which move with it.
  Uploads are recorded per series (`series_custom_season_uploads`), and a save
  can only name those.

## Stored episodes follow the order

A refresh writes episode rows by `(series_id, season_number, episode_number)`
and deletes only the duplicates and placeholders it merges, so a change of
order would leave the old numbering behind. Before the writes,
`renumberSeriesEpisodes` makes the stored rows match the new numbering in one
transaction, under the series row lock:

1. Each target claims the row with its structure provider's episode ID, else a
   row sharing another provider ID. A scanner placeholder belongs to the target
   whose file numbers are its file numbers (the numbers it was made at): that
   target claims it, or, when the
   target already claimed a row, the placeholder merges into that row. A
   target still unclaimed then claims the unclaimed row at its numbers, unless
   that row is a placeholder.
2. A row nobody claims that shares a provider ID with a target duplicates that
   target's row (an earlier numbering left it): its watch state, files, and the
   localizations an admin wrote or AI translated merge into the claimed row and
   it is deleted.
3. Claimed rows whose numbers differ move. Only the numbers change: rows pass
   through temporary negative numbers, so swaps cannot collide, and keep their
   content IDs, so watch state and every other reference stay on the episode.
   Their `episode_availability` rows take the new numbers and keys too.
4. Any other unclaimed row on a target slot, placeholders included, is parked
   after its season's last episode. A parked placeholder records the numbers
   it was made at as its file numbers, so a later refresh still places it by
   its file, not by the numbers it was parked at.
5. Season rows the new order empties and does not list are deleted, unless an
   admin customized them (locked fields, an uploaded poster, their own
   description).

An episode's content ID is composed from the numbers it had when its row was
created (`episode-<anchor>-<s>-<e>`) and stays when the episode is renumbered,
so a composed ID still names its series
([deterministic-content-id.md](deterministic-content-id.md)) and Jellyfin item
IDs stay stable. The ID's numbers can therefore differ from the ones the series
shows: never parse them for the episode's place. A new episode whose composed
ID another row already holds takes a generated ID, which names no series;
readers fall back to `episodes.series_id`, as for any unanchored episode.

A known limit: a content ID that a duplicate merge frees (step 2) can be
composed again for a different episode created later at those numbers, and
clients still holding the merged ID, such as Jellyfin clients and offline
downloads, then reach that episode. It needs a duplicate an earlier numbering
left behind, so it is rare.

## Files find their episodes by their names

A file name such as `S02E05` is season 2, episode 5 of the order the files are
named in, `file_order`: one provider's default order (empty for the structure
provider's, or `tvdb`/`tmdb`), or `order`, the order the series chose itself
(its `order_id`) before any layout renumbers it. Without an `order_id`, `order`
reads as, and is stored as, empty. Each episode records the numbers its file
would carry in `episodes.file_season_number`/`file_episode_number` (NULL when
they are its own numbers, -1 when the file order lacks the episode): the
provider's default numbers when the series shows another of its orders, the
order's own numbers under `order`, or the bridged episode's numbers in the
other provider's order. Linking matches files on those numbers.

Numbers alone often fit several file orders, since most orders differ only in
where some episodes sit. The custom-seasons read therefore
also compares the title a file name carries after its numbers with the title
of the episode it would land on (`titled_files`, `title_matches`), for every
file order it lists in `file_order_fits`.

A renumber moves rows with their file links, which is right for files linked
by air date or title and wrong for number-named files. After the moves,
`relinkSeriesFiles` re-reads every number-named file's path and points it at
the episode its numbers name; a file whose numbers no episode has is unlinked,
unless it sits on a scanner placeholder or on an episode the file order lacks
(file numbers -1), which no link pass could find for it again. A placeholder
whose files all moved to one real episode merges into it. When the refresh
then creates episode rows, it relinks once more after giving them their file
numbers, under the same series lock, so a file whose episode is new moves in
that refresh rather than the next. An episode the order
no longer lists (`unlisted`) keeps the file numbers an earlier order gave it,
so neither the relink nor the link passes match files on them: it keeps a file
only while no listed episode's numbers name it. Scanner placeholders are
exempt, since their file is what they stand in for.

A link never rewrites a file's `season_number`/`episode_number`: they stay the
numbers its name gives.

A multi-episode file (`S01E01-E02`) spans episodes by the same numbers: the
episodes whose file numbers fall in its range, up to `catalog.MaxEpisodeSpan`
past the one it links to, wherever the series shows them
(`catalog.EpisodeFileSeasonSQL`/`EpisodeFileEpisodeSQL` in the span SQL).
Splitting files onto another series links them by file numbers too
(`catalog.EpisodeNamedByFileSQL`, shared with the scanner's link pass).

A bare number (`Show - 045`) is the 45th regular episode of the provider's
default order once an admin chose the series' order; otherwise it is read only
within season 1, where per-season and absolute numbering agree.

An episode refresh writes only its own episode. When the provider that numbers
the series lists an episode of that season with no row, it also queues a refresh
of the season, which stores the whole list. A Reset to Provider never does. A
recent, upcoming or undated episode a provider lists before its file arrives is stored
with the metadata source `provider_awaiting_file`. Its file queues the season
once more, so the list is read again while the show runs
(`season_list_refresh.go`).

A season or episode refresh of a series shown in another order than its
providers' default refreshes the whole series: the per-target fetch asks
providers for the shown numbers in their default order and would write another
episode's data. Reset to Provider of one season or episode of such a series
fails instead: it would clear that target's locks from an answer it cannot
fetch on its own. The request checks this before queueing the job
(`MetadataService.CheckChildReset`, the item refresh resolver's reset guard)
and answers `422` `reordered_series`; the job keeps its own check for a series
reordered in between.

## Services that address episodes by number

Watch sync scrobbles and intro marker lookups send season and episode numbers
next to provider IDs. A series shown in another order keeps each episode's
place in its provider's default order in `episodes.provider_season_number`,
`provider_episode_number` and `provider_numbering`, and those are sent. Watch
history that comes back by number (history import and reconciliation) is
looked up by the same numbers (`GetBySeriesAndProviderNumber`), never by the
shown ones.

## Applying a change

Saving a series' order (`PUT /api/v2/admin/items/{id}/episode-order` or
`/custom-seasons`, guarded by the order's ETag) stores it and queues the
series' metadata refresh, which applies it as above; a library change queues a full library
refresh. The save commits before the refresh is queued: if queueing fails, the
order stays saved and the web offers a refresh, and any later full refresh
applies it. A refresh is idempotent: it computes the target numbering and
converges, so a node that dies mid-refresh is fixed by the next one.

A refresh that read an older order must not apply it over a newer one, nor
write by its numbers onto rows a newer order moves. Every full series refresh,
one in the default order included, carries the order it fetched with. Before
it writes any season or episode, persisting takes a per-series advisory lock
(`lockEpisodeOrderWrites`) and checks that the order row's revision, and for a
series that follows its libraries their provider, are still those
(`checkEpisodeOrderCurrent`). It holds that lock until its season and episode
writes are done, and a save takes the same lock before the series row lock
(`storeSeriesOrder`), so a save waits for those writes instead of landing
among them. The renumber checks again under the series row lock. If the order
moved on, the refresh leaves the seasons and episodes alone and the refresh
the save queued applies the newer order. A library change takes neither lock;
the refresh it leads to converges the series. Only the canonical-language pass renumbers: a localization pass
writes only rows that already hold its order's episode. A renumber that fails
for any other reason leaves the episodes as stored and fails the refresh, so
the job reports it.
