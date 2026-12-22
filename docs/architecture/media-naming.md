# Media naming and identity

The scanner and metadata worker turn file paths into movies, series, seasons, and episodes. This
page records the identity rules other code depends on. The user-facing catalog of supported
folder layouts and filename patterns is the manual's
https://siloserver.org/docs/media-folders; the regression tests in `internal/naming` hold the full
set of examples.

## Mixed classification

In a `mixed` library, `ResolvePathContext` (`internal/naming/filename.go`) and
`extractPathEvidence` (`internal/naming/root_inference.go`) classify each file in this order:

1. Season structure (`detectSeasonStructure`) makes it a series. Here a numeric-only folder
   such as `01` counts only when the file name has an episode token; series libraries accept it
   without one.
2. Movie-folder evidence (`detectInferMovieFolderEvidence`) makes it a movie: the parent folder
   carries a TMDB or IMDb tag, or is a trusted title-and-year folder whose title the file name
   matches. A TVDB-only tag isn't evidence by itself, because Sonarr adds the show's TVDB ID to
   series folders. A TVDB-only folder has no movie evidence when the file name has an episode
   token and the folder's own title doesn't look like an episode code; otherwise it gets the
   title-and-year check.
3. An episode token (`S01E02`, `1x02`, ...) makes it a series.
4. Anything else is a movie.

`movies` and `series` libraries skip this and take the library type. Step 2 comes before step 3
on purpose: a tagged movie folder must not become a series because its title looks like an
episode code (`TestResolvePathContext`, "mixed library obvious movie folder beats episode
token"). As a result, episodes in a TMDB- or IMDb-tagged show folder with no season folder
classify as movies, and an air-date name alone never makes a file a series. Metadata providers
run after this decision; an NFO never changes the type (see
[local-nfo-metadata.md](local-nfo-metadata.md)).
`TestEpisodePatternAgreesAcrossClassifiers` keeps the two classifiers' episode detection in step.

## Season folders

Every season-folder check (`deriveSeriesRoot`, `detectSeasonStructure`, episode parsing,
`IsMisplacedSeriesFile`, `parseSeriesFolderIdentity`) goes through `seasonDirectoryNumber` and the
label list in `internal/naming/season.go`, so they agree on what a season folder is. `Series`,
`Serie`, and `Seria` also begin show titles. In a folder directly in a configured library
folder, a bare one names a season only when at most a year, provider tag, or release token
follows the number: `Series 7 Documentary` there is the show. The folder is still a season when
the file name carries a different series title (`Doctor Who S05E03` in a library folder that is
one show). Deeper folders, and names that start with the show title, keep the UK form
`Series 5 Matt Smith` as season 5. A file name that repeats the whole show folder name
(`La Série 2/La Série 2 S01E03.mkv`) keeps the label as part of the title. `TestSeasonDirectoryWordLabelsAtTheLibraryTop`
and `TestWordSeasonLabelsKeepShowContext` hold these cases.

### Extras folders in a series library

The scanner's extras classifier (`internal/scanner/extras.go`) decides whether a folder named
like an extras folder (`other`, `Trailers`, `Featurettes`, `Extras`, ...) holds extras or
content. It is an extras folder only when its owner, the first ancestor not named like one,
holds media directly or belongs to a title: a file up to three levels below the owner
(`Season 01/Disc 1/episode.mkv`), outside the owner's own extras folders, resolves to the owner,
to a show folder above it, or to a folder inside it with the owner's own title and year (a
version folder such as `Alien (1979)/1080p/`, or a wrapper such as `Show/Show/`). A category
folder such as `Kids/` holds shows that resolve to their own folders under other titles, so
`Kids/Shorts/` and `Documentaries/Interviews/` stay content and keep their own series; so does a
franchise folder such as `Doctor Who/` holding `Doctor Who (2005)/`. A folder named like an
extras folder that holds episodes in season folders (`Kids/Shorts/Season 01/Shorts S01E01.mkv`)
is a show of its own wherever it sits. A full scan, a subtree scan of the extras folder, and a
single-file event apply the same test; the last two read the filesystem. A show folder with no
episodes yet owns nothing, so its `trailers/` stays a series of its own until the show has an
episode in the library; a later scan then turns it into an extra.

An episode code makes a file in an extras folder an episode only under the show's own `Extras/`
folder (`Show/Extras/Show S00E01.mkv` is a special). Anywhere else (`other/`,
`Trailers/1080p/`, `Season 01/Extras/`, `Extras/Behind The Scenes/`) it is part of an extra's
name, so a deleted scene numbered `S01E05` never becomes a second version of the real episode.
An extra binds to its owner's item and never founds a series; while the owner has no item yet
(a show's first scan), the scan defers it to the next one.

`deriveSeriesRoot` puts a `Specials/` or `Extras/` folder inside a season folder (`Season 01`,
`S01`, or a bare `Season` folder) with that season's show. A bare number or a
`Specials`/`Extras` label above it (`Drama/1883/Specials/`, `Extras/Specials/`) is the show's
title, not a season, and so is a folder the file's own title names (`Drama/Season 2/Specials/Season
2 S00E01.mkv`) or a season word with more title after it (`Series 7 Documentary/`).
`TestSeriesExtrasFoldersBelongToTheirShow`, `TestMixedLibraryVersionFolderOwnsExtras`, and
`TestSpecialsInsideASeasonFolderJoinTheShow` hold these cases.

## Episode numbers

- `parseEpisodeNumber` (`internal/naming/episode.go`) returns 0 for a digit run longer than
  `maxEpisodeNumberDigits` (5). A longer run is not an episode number and is never truncated into
  one; catalog episode columns are 32-bit. `TestEpisodeNamingRangeNumberBounds` and
  `TestEpisodePatternAgreesAcrossClassifiers` cover it.
- A season folder that disagrees with a three-digit compact code wins, and the whole number
  becomes the episode: `Season 21/301.mkv` is S21E301. A folder that agrees keeps the compact
  reading: `Season 3/301.mkv` is S3E1. A season in the file name beats the folder.
  `TestEpisodeNamingCompactCodeRespectsContainingSeason` holds these cases.

## Linking files that have no season

`linkSeriesFilesToEpisodesWithOptions` (`internal/metadata/service.go`) resolves a file with an
episode number but no known season through `unseasonedEpisodeIndex`
(`internal/metadata/unseasoned_episode.go`):

- The index leaves out season 0, episode 0, and rows whose `MetadataSource` is
  `scanner_fallback` or empty without a provider match. Fallback episodes can never establish
  a season.
- A distinctive title (`isDistinctiveSingleEpisodeTitle`: not generic, at least 10 characters
  and two words) links the file when exactly one indexed episode has that title. If some episode
  carries the file's number, the matched episode must have that number too.
- Otherwise the number must match exactly one indexed episode, in season 1, where absolute and
  per-season numbering read the same. A non-generic title in the file name must match that
  episode's title. Requiring season 1 also defers the link until season 1 metadata is stored.
- Nothing derives a cumulative absolute order from season lengths, because stored seasons may be
  incomplete, unless an admin chose the series' episode order
  ([episode-ordering.md](episode-ordering.md)). Then the number counts through the regular
  episodes of the provider's default order (`absoluteEpisodePositions`): `Show - 045` is its
  45th episode. A file that fails these rules stays unlinked; it is not moved to season 0.
- A file named by season and episode (`S02E05`) links by the numbers its name gives in the order
  the series' files are named in, which episodes record in `file_season_number` and
  `file_episode_number` when they differ from the numbers the series shows.

`TestUnseasonedEpisodeResolution`, `TestUnseasonedEpisodeLinksUseProviderEvidence`,
`TestUnseasonedEpisodeRetriesWhenProviderMetadataArrives` and `TestUnseasonedAbsoluteNumbers`
cover these rules.

Air-date names link through `selectAirDateEpisodeCandidate` in the same file: one candidate
links; several are narrowed by the series' TVDB, then TMDB, then IMDb ID; a date that stays
ambiguous is skipped with a warning.

A by-date file has no episode number, so it never gets a `scanner_fallback` placeholder. Instead,
the series completeness sweep (`refreshSeriesEpisodeMetadataState`) checks for an unlinked by-date
file in a matched series that aired after the newest episode the series has in a library and
matches no stored episode. Such a file shows the stored episode list is behind, so the sweep
marks the series episode-incomplete and queues episode-incomplete debt on the series item. An
unknown date inside that range does not count, and neither does a date after tomorrow (UTC),
which has not aired anywhere yet. Existing episode-incomplete debt keeps its backoff. Debt that
has used up its attempts, on the episode reason or any other, restarts with no attempts only for a
file that aired on or after the day of the debt's last attempt. The restart updates the row in
place, so its other reasons stay queued and restart their backoff with it, and it skips a row that
is due or leased. A rejected reset still records the episode reason without changing the
schedule, attempts or lease, so settling a core-metadata refresh keeps the episode retry.
`TestEnsureSeriesEpisodeLinks_QueuesRefreshForFilesPastStoredEpisodes`,
`TestRestartTerminalEpisodeDebtDB` and `TestByDateEpisodeDebtSurvivesCoreRefreshDB` cover these rules.

## Interrupted episode links

A worker can stop after saving the series ID on a file, before it creates a placeholder
or links the episode. For a matched series, a numbered file still needs work
if the current order names a linkable episode, the scanner can fill an empty slot,
or a secondary provider’s episode can be listed again in the default order.
Before the linker writes season zero, the naming parser can identify a special
from the filename or its directory (for example, `Season 00/E02.mkv`). A missing
season alone is insufficient.

For dates and bare numbers, queue sync checks the linker's candidates before scheduling
work. A date can identify a provider episode without a file. A bare number requires an
episode already available in a library. Ambiguous names create no jobs. The worker
resolves the name again when it claims the root. If discovery cannot read the
candidates, it queues the affected files for a worker retry so unrelated matches
can proceed. A link write checks the file's current path, series and missing
episode link under a row lock. Queue jobs only link files in the library and root
whose grouping they checked. Within one server, jobs for different roots of the same series serialize
their writes, but each root gets its own pass. Full refreshes and completeness
checks still cover the whole series. If versions link out of order, the earliest
file sets both the episode’s arrival time and the associated scan ID.

An unchanged scan skips the quiet-window flush. A root needing only link repairs is due
immediately, subject to existing leases and backoff. A new arrival restarts the
quiet window. If the root is leased, the rerun waits until the window measured
from the last sync has elapsed. A scoped scan checks for ordinary
matching work in sibling seasons before skipping the wait. After a manual split the worker
checks the current identities of eligible files under the root, including when a new
file arrived before the repair. If a sibling's identity match is parked, queue sync
keeps its `parked_at` and failure history while the row is pending for link repair.
The worker skips provider matching for that job and restores the parked state on
success. If the link repair fails, the worker logs the error and schedules
a retry without cancelling other roots in the batch. A failed queue write
still stops the batch. If a repair ends without an error but a file that
queue sync finds linkable is still unlinked, the root records the attempt and backs off
(`DeferRepair`), so unchanged scans don't run it again at once. This happens when the
grouping check rejects a parked root or the linker declines the file. A parked root stays
parked during that wait. New files, and files that need an identity match, don't wait
for it. The row goes once nothing is left to repair. A changed input fingerprint or manual retry clears the parked timestamp
and allows matching again. See
`TestSeriesRootRescanRetriesInterruptedEpisodeLinkDB`, `TestSeriesRootRescanRetriesFilenameLinksDB` and
`TestSeriesRootUnlinkableRepairBacksOffDB`.

## A changed root waits for a rescan

Before matching a queued series root, `MatchWorker.processSeriesRoot`
(`internal/metadata/worker.go`) calls `seriesRootNeedsIdentityRescan`. If the root is file-rooted
and its files now parse to different series titles, or an anonymous sibling such as `E02.mkv`
sits beside a file-rooted show, the worker records a `candidate_rejected` failure ("filenames
identify different series within the queued root; rescan the library to update file grouping")
and does not relink anything. A repair of an already parked root preserves the
original failure instead of recording a new rejection. The one exception is `seriesRootHasManualGroupIdentity`: every
queued file shares one content group key and version, and that group carries an operator
override typed as a series (or untyped). Tests: `TestStaleFlatSeriesQueueDoesNotRelinkDifferentShows`,
`TestStaleFlatSeriesQueueWithAnonymousSiblingRequiresRescan`, and
`TestConsistentSeriesQueueDoesNotRequireRescan` (`internal/metadata/flat_series_queue_test.go`).

## Ambiguous roots and overrides

- `InferRootAssignments` (`internal/naming/root_inference.go`) marks a root `ambiguous` when its
  type votes conflict with both episode and movie evidence, when it has no provider tag and
  either low type confidence or an inferred series type with no title, or when a single-file
  root contradicts its folder. `InferGroupIdentity` also marks a group ambiguous when folder and
  file titles disagree and no provider ID settles them. `createOrFindSkeleton`
  (`internal/metadata/service.go`) gives an ambiguous group's item `ItemStatus` `ambiguous`; a
  movie can leave that state when `resolveMovieTitleAmbiguity` confirms its provider IDs.
  Tests: `TestCollectScannedRoots_ContradictorySingleMovieFileBecomesAmbiguous`,
  `TestInferGroupIdentity_TitleConflictWithoutIDsStaysAmbiguous`.
- A folder and a file name can carry different IDs from one provider. The folder's ID wins, and
  the file name fills only providers the folder leaves out. The scanner stores a group's IDs this
  way (`naming.GroupProviderIDs`), and the matcher reads path IDs in the same order
  (`trustedStructuredIDsForSkeleton`). Its "filename identity changed since the last scan"
  check compares the stored group with what a rescan would store (`rescannedGroupIDs`), so a
  disagreement a rescan can't change never asks for one. A bare IMDb ID ending the folder name
  beats an IMDb tag in the file name but adds no trusted ID on its own. A forced IMDb ID from a
  group override beats it. A rerun of a matched item keeps the item's stored IDs. Tests:
  `TestQueuedMovieIdentityAcceptsScannerGroupWhenFolderAndFileTagsDiffer`,
  `TestQueuedMovieRerunKeepsMatchedItemProviderIDs`,
  `TestCreateOrFindSkeletonForcedIDBeatsHeuristicFolderID`.
- Manual overrides win over inference:
  - A root override makes the deepest overridden ancestor the file's root
    (`deepestOverrideAncestor`) and replaces the inferred type, title, year, and provider IDs.
    The root becomes `resolved` with override source `manual`.
  - A group override, which the admin **Override** action on an ambiguous root writes
    (`LibraryHandler.SetRootOverride`), is keyed by the root's content group and does not record
    the root. The scanner applies it to the scanned group and location snapshots
    (`applyGroupOverrides`, `internal/scanner/group_inference.go`) with high type confidence, and
    leaves the files' stored group keys alone. The matcher applies its forced type, title, year,
    and provider IDs (`applyGroupOverride`, `internal/metadata/service.go`) in two places:
    - When it first links a file (`createOrFindSkeleton`), for every file in the group, whichever
      root the file is in.
    - When it matches files again that already link to a pending, unmatched, or ambiguous item
      (`MatchWorker.applyQueuedGroupOverride`, `internal/metadata/worker.go`).

    In both places a structured provider tag in the path beats a forced ID for the same provider,
    and a forced ID beats a heuristic folder ID (a bare trailing IMDb ID). When the worker
    matches a linked item again:
    - When a matched item already owns a forced provider ID, the match moves the provisional
      item's files to it and removes the provisional item (`rebindItemToExistingItem`).
    - An ambiguous item is stored as `pending`, so the match replaces its scanned title.
    - A matched item keeps its identity, even when its queue row runs again, and so does an
      item that a split pinned as unmatched or that an admin ignored, while it stays pinned or
      ignored. An ignored item's files also leave the matcher queues, so its override applies
      only after the item is restored, when it is matched like any other unmatched item,
      re-anchoring included ([unmatched items](../libraries-api.md#unmatched-items)).
    - Roots that are different titles can share a group key (two bare `Season` folders, or one
      title with no year), each on its own item. A movie or series item gets the override only
      when its present files and the group's present files are the same
      (`itemOwnsContentGroup`). Otherwise the worker logs a warning and treats the item as if it
      had no override, so an ambiguous item stays unmatched.
    - The worker stores an ambiguous item's `pending` status only while the item is still
      unmatched. When another writer matched or removed the item first, the queue row records
      an error and the retry reads the item as it now is.
  - A file identity override beats a root override.
  - A location that identity overrides split across groups is not flagged ambiguous
    (`aggregateLocationState`).
- Saving an override does not start a scan; the scanner applies it on the next one, and later
  scans keep it. Both match-queue fingerprints include a group override's forced values
  (`matchQueueGroupOverrideHashSQL`, `internal/metadata/match_queue_policy.go`), so the queue sync at
  the end of that scan wakes a match that was parked or backed off without the override.
  Tests: `TestApplyGroupOverrides_ForcesResolvedIdentity` and
  `TestInferGroupAssignments_FileOverrideBeatsRootOverride` (`internal/scanner/group_inference_test.go`);
  `TestQueuedIdentityAppliesGroupOverrideToLinkedProvisionalItem`
  (`internal/metadata/queued_identity_parity_test.go`),
  `TestSeriesQueuePassesGroupOverrideForLinkedProvisionalRoot`
  (`internal/metadata/series_queue_override_test.go`),
  `TestSeriesQueueGroupOverrideRelinksLinkedProvisionalRoot`
  (`internal/metadata/group_override_rebind_db_test.go`), and
  `TestMatchQueueGroupOverrideWakesBackedOffRows` (`internal/metadata/match_queue_state_db_test.go`).
