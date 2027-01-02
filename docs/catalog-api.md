# Catalog API

> **API lifecycle:** this documents the stable `/api/v2` native contract, which locks with Silo
> 1.0. See [the native API contract](architecture/api-contract.md).

## Refreshing recommendations

`GET /api/v2/recommendations/discover` may return an opaque
`X-Silo-Discover-Scope` header on a successful read and on a 429 or 5xx problem
after the server resolves the viewer’s access. On a transient failure, the server
checks access again and omits the header if the policy changed during the read
or the second check was inconclusive. Confirmation also requires an active
credential. For profiles with a rating ceiling, the server verifies any allowance
for unrated titles directly against the current setting. The value only supports equality
checks for the current viewer. It grants no access. A client may keep previously
displayed rows after a transient failure only when both responses have the same
nonempty value and the active profile and session are unchanged. If the server
cannot confirm the policy, the client needs a new successful read.

## Recommendation limits

`GET /api/v2/recommendations/because-watched/{item_id}` accepts `limit` from
1 to 50 (default 20). The shared service caps the limit before the engine expands its candidate queries.

## Section browsing

Catalog reads with `source=section` resolve the row on the acting profile's
`home` or `library` page. This includes personal rows and the profile's overrides
to server rows. Paging uses that effective row's configuration. A row hidden or
removed by the profile, a row belonging to another profile, or a row in an
inaccessible library answers `404`, as an unknown section does.

Every section type can be browsed except a row of collections
(`collection_posters`), whose cards are collections rather than titles: it answers an empty
page (`items: []`, `total: 0`), and a client opens each collection's own page instead. See
[Rows of collections](#rows-of-collections). Query-backed rows (genre, custom filter,
collection, recently added or released, random, watchlist, favorites) page their
source. Every other row, such as the recommendation rows, trending, Continue
Watching and Next Up, is built by its section fetcher, so it is
row-backed: the server lists the items the row shows, in its order, then the
rest of a fetch of at most 200 items, and pages that list. `total` is exact
below the cap; a list that reaches 200 items answers `total_exact: false`, since
the row may hold more. Some engines produce fewer items than the cap
(recommendation rows stop at 60). On Home, row-backed lists drop watched items when the profile
hides them, as the row does. Each page request rebuilds the list, so a row
whose source moves (trending over a sliding window) can shift between pages.

A Home or library row is the first page of its section: clients show a few cards
in the row and open the full list here. To download only the cards a row shows,
`listHomeSections` and `listLibrarySections` accept `item_limit` (1 to 100),
which caps every row's item limit for that request. Send it only when
`getHomeCapabilities` reports `section_item_limit_max`; an older server rejects
the parameter. `getHomeSectionItems` and `getHomeLayout` (for the rows it
includes) accept the same `item_limit`; send it only when `getHomeCapabilities`
reports `row_item_limit_max`. A row they answer with `item_limit` carries
`has_more: true` when it holds more cards than it answered. See the home section
of [the native API contract](architecture/api-contract.md) for the details.

This listing is not a continuation of a capped row. Query-backed rows page their
source here, so a Home row that hides watched items lists them here, and a random
row is drawn again. A client that shows a capped row reporting `has_more` and
wants the rest of it in place reads the row again at its own limit
(`getHomeSectionItems` without `item_limit`) and keeps the cards it already shows.

For a signed-in viewer, `GET /api/v2/home/layout` with `include_items > 0` may return an
optional `X-Silo-User-State-Marker` header. The server records this opaque value before
reading Home. It is tied to the server process, account, profile, and viewer access. Compare
it for equality only. When the profile's first `user_state` `subscribed` frame returns the
same nonempty `user_state_marker`, that process saw no `user_state` event for the profile,
no `catalog` event, and no change to the viewer's access (libraries, maturity limits)
between the two reads. Clients, including Web, can then keep their fresh opening layout and
row requests. This additive hint needs no new credentials or parameters. Keep ordinary Home
catch-up when either value is missing or differs.

## Rows of collections

A row of collections (`section_type: collection_posters`, recipe `collection_posters`, preset
`collection_posters_pick`, category `hand_picked`) shows several collections as poster cards;
each card opens that collection. Its config lists them in order, each entry naming exactly one
collection:

```json
{ "collections": [{ "library_collection_id": "01J9…" }, { "user_collection_id": "c-…" }] }
```

The list holds 1 to 30 entries with no collection twice. An administrator row
(`createAdminSection`, `updateAdminSection`, `bulkCreateAdminSections`, and the preview
`previewAdminSection`) lists server collections only and answers `422` for a
`user_collection_id`; a profile's own row may mix its visible personal
collections with server collections. A row of collections can't be the hero banner: saving one
with `featured: true` stores it as not featured.

On every read that answers a `Section` (`listHomeSections`, `getHomeLayout`'s
`included_sections`, `getHomeSectionItems`, `listLibrarySections`, `getLibrarySectionItems`) and
in the administrator preview (`previewAdminSection`), such a section carries `collections`, the
cards the viewer may see, in the row's order. `items` is `[]`, `total_count` is the number of
cards, and `item_limit` does not apply: the row shows every collection it lists. Each
`SectionCollectionCard` has `id`, `source` (`library` for a server collection, `user` for a
personal one), `title`, `poster_url` (presigned, card size; the assigned poster, else the
viewer's collage, else empty), `poster_thumbhash`, `poster_is_collage`, `backdrop_url` and
`backdrop_thumbhash` on a server collection with a backdrop (presigned at the page-width variant
a collection page uses, so a client can draw it as the hero backdrop while the card is focused;
a backdrop set to other artwork, such as the collection's poster, has no wide variant and comes
at card thumbnail size, as on the collection page; absent otherwise, and always absent on a
personal collection), `item_count` (the titles
the viewer sees), `library_id` on a server collection (a library the viewer can open that holds
it, for the collection page link; on a library page, that library), and `creator_profile_id` on
a personal collection.

A card is left out, silently, when its collection:

- is a server collection that no longer exists, is hidden, sits in no enabled library the
  viewer can open (on a library page: is not in that library), or has members the viewer can
  open none of, as the collection lists leave it out;
- is a personal collection that no longer exists or is not visible to the acting profile (its
  own, or shared on the login). Its count and collage follow its owner's access, then the
  viewer's, as `listCollections` does.

A row left with no cards is dropped from the aggregate reads, like any empty row, and
`getHomeSectionItems` answers it with no cards rather than an error. Rows of collections are
not part of the hide-watched filter or the duplicate-title pass.

A client that does not know `collections` sees a row with no `items` and leaves it out, as it
leaves out any empty row. `getHomeCapabilities` reports `collection_rows: true` on a server
that serves these rows; `listSectionRecipes` lists the `collection_posters` recipe there too.

## Section titles

A `Section` and a `SectionLayoutEntry` (Home and library pages), each row of
`getProfileSectionSettings`, each `AdminSection` (`listAdminSections`,
`getAdminSection`, and the responses that answer one), and each `RecommendationRow`
(`getDiscover`, `getForYouMain`, `listForYouRows`, `getRecommendationSection`) carry
`title_key` and `title_args` while their `title` is the server's own text: a built-in row name such as
`home.section.continueWatching`, a generated library row (`home.section.recentlyAddedIn` with `{"library": "Movies"}`),
the synthetic Next Up row, a Because You Watched heading that names its title
(`home.section.becauseYouWatchedTitle` with `title`), the shared row a For You or
taste-match section shows a new profile (`home.section.popularOnServer`,
`home.section.topGenre` with `genre`), and every recommendation row title the server words
(`home.section.forYou`, `home.section.becauseYouEnjoy` with `genres`, the cluster's
comma-separated genre names, `home.section.pickedFromYourHistory`,
`home.section.profilesLikeYouEnjoyed`). A home row that still
holds the older default "Trending on Server" carries `home.section.trendingOnServer`. A seasonal
row's in-season title carries `home.section.seasonal.<theme>.<vibe>` while it is a built-in
vibe's own title; a title an admin set for the theme or a custom holiday has none. The built-in
rows of the Requests Discover page (`row_order` and the rows of `listDiscoverSections`,
`getDiscoverSection` and `getDiscoverRow`, and each row of `getRequestDiscoverLayout`) carry
`title_key` (`home.section.discoverTrendingMovies` and the like) while the row still holds its
default title. The key names a message in the shared translation
catalog, and `title_args` fills its placeholders by name. A client that has the key shows
its translation; otherwise, and whenever the fields are absent, it shows `title`.
`title_args` and `default_title_args` are left out when the message has no placeholders,
so a client must not require them to use a key.

The fields are absent when an administrator or the profile typed the title, and when the
server replaced the stored title with one of an item or season (a seasonal row's custom title,
an editorial subject). That replacement happens when the row's items are read: the
`Section` from that read carries the title to show, while the layout entry and the profile's
section settings keep the stored title and its key, so a client heads a loaded row with the
fetched `Section`'s title fields. For a stored section, the server records the key with the
row it writes, and an update that changes the row's title without changing its key clears it, so whether a row keeps
its key never depends on comparing text. A library rename re-keys the generated rows that
still carry their own key, with the new name in `title_args`; a generated row without a key
is renamed only while its title still reads as the old library name. Upgrading keyed the existing rows whose title is
exactly a built-in name, because stored rows don't record who wrote them, so a typed title
identical to a built-in name shows that name's translation. For a recommendation row, the server derives the key from the row's type and wording when
it builds the response, so a title in other wording, such as one an older build cached, has none. A profile
title override equal to the administrator's title keeps the key. A profile settings row
also carries `default_title_key` and `default_title_args` for its `default_title`, the
administrator's title a renamed row can go back to, under the same rules. An
`AdminSection` describes the stored row, so an editor still edits `title` itself.
`getHomeCapabilities`
reports `section_title_keys: true` on a server that sends them; it is informational, and a
client acts on `title_key` whenever it is present. The Jellyfin surface
does not carry them.

Each preset `listSectionRecipes` answers also carries `display_name_key`,
`description_short_key` and, for a preset with a `description_long`, `description_long_key`:
the shared catalog messages (`home.recipe.<preset>.name`, `.description`, `.details`, or a
`home.section.*` key when the name is also a row title) whose English is `display_name`,
`description_short` and `description_long`. The text fields stay English in every answer, a
client with the key shows its translation.

How clients look up a `title_key` in the shared translation catalog is in
[the client translation architecture](architecture/i18n.md).

## People search

`GET /api/v2/catalog/people` (`listPeople`) accepts a name query in `q` and
`limit` from 1 to 100 (default 20). Matching ignores accents, case, and
punctuation on both sides: `penelope cruz` finds "Penélope Cruz" and
`samuel l jackson` finds "Samuel L. Jackson". A query with no letter or digit,
such as `%`, matches nobody. Every whitespace-separated word of `q` must start
a word of the person's name, in any order. A word starts the name or follows a
character that is not a letter or digit, so `hacks` matches "Lark Hackshaw" but
not "Chad Thackston", and `luc` matches "Jean-Luc". A partial last word still
matches, which keeps typeahead working. A name written without separators, as
many Chinese, Japanese, and Korean names are, matches only from its start. Only
the first eight distinct words count.

Exact name matches come first (names with the query's own accents before the
rest). Next, if `q` has accents or punctuation, names spelled that way come
before other matches. The rest sort by how many credits the person has that the
viewer can see within `media_scope`, most first, then by name, then by person
ID. A query matching more than 1,000 names is not ranked by credits: exact
names come first, then name order. If that query has accents or punctuation,
people spelled that way still come first, ranked by credits when at most 1,000
match. Ranking happens before applying `limit`.

When nobody the viewer can see matches as typed, the server runs a typo pass.
It never adds people to a list that already has someone, because a half-typed
name would pick up strangers. Access rules and `media_scope` apply the same way
as to other matches; people the viewer cannot see do not stop the typo pass, so
its absence reveals nothing. A typo is one letter added, left out, or replaced,
two neighboring letters swapped, or a space missing or added. Every query word
must match its own word of the name in the same order; a word spelled right may
be partial. Queries of more than five words get no typo pass. Otherwise:

- Words of one or two letters, common words such as `the` and `of`, and words
  with a digit take no typo.
- Three or four letters take one typo only if the rest of the query is whole
  words spelled right: `idris eba` finds "Idris Elba", while `eba` alone finds
  nobody.
- Five to seven letters take one typo; eight or more take two.
- A one-word query needs six letters for one typo and twelve for two, and its
  first letter must be right, because clients send title searches here too and
  `alien` would list every Allen.

Typo matches sort by fewest typos, then most visible credits, then name, with
person ID breaking ties. When more than 1,000 people are a typo away, credits
are not counted: they come by fewest typos, then name. Ranking happens before
applying `limit`.

The optional `media_scope` parameter limits results to people credited on items
in that scope. It accepts `video` (movies and series), `video_with_episodes` (movies,
series, and episodes), `movie`, `series`, `episode`, `audiobook`, `ebook`, or `manga`.
Omit it to search credits across all media scopes.
Results require at least one credit visible to the viewer. Library restrictions, disabled libraries, rating
limits, and excluded media types apply before the limit, including when the media
scope is omitted. Every credit role participates, so directors match video searches
and authors and narrators match audiobook searches. A person with several matching
credits appears once.

Episode credits inherit library visibility and rating limits from their parent
series. Media scope and excluded media types still apply to the credited episode.

`GET /api/v2/catalog/search/capabilities` advertises `people_media_scope: true`
when people search supports media scopes and viewer access filtering. Clients
must check this signal before offering people results, including unscoped
searches. Web omits the People row on older servers that do not advertise support.

Web search applies its selected media scope to both titles and people. People
responses remain an `{items}` collection with string IDs.

## Person detail

`GET /api/v2/catalog/people/{id}` (`getPerson`) returns one person. A read counts
as a view: when the person's metadata is incomplete or stale and no provider lookup
ran recently, the server queues a background refresh.

Person detail and `POST /api/v2/catalog/people/{id}/refresh` (`refreshPerson`)
apply the same visibility rule as a people search without `media_scope`: the
viewer must be able to see at least one of the person's credits. Otherwise both
answer `404`, exactly as for an unknown ID, so these routes do not return the
name, biography, or photo of someone who appears only in titles the viewer cannot
see. The Jellyfin-compatible `GET /Items/{id}` for a person follows the same
rule. The admin person routes are not filtered.

Clients that warm a cache speculatively, such as web prefetching the cast of an
open item, pass `prefetch=true`. A prefetch returns the same person but does not
queue a refresh; missing metadata is left to the server's background sweep. Read
the person without `prefetch` when the user actually opens them.

`GET /api/v2/catalog/search/capabilities` advertises `person_prefetch: true` when
the server accepts the parameter. Check it first: `/api/v2` rejects unknown query
parameters, so an older server answers a prefetch read with `422`.

## A person's titles outside the library

`GET /api/v2/catalog/people/{id}/missing-titles` (`listPersonMissingTitles`)
lists the movies and series TMDB credits a person on that no enabled library on
the server has. A person the viewer cannot see answers `404`, as person detail does.

The list exists only where the viewer can use requests. Read
`GET /api/v2/capabilities/person-missing-titles` and hide the list, and anything
that leads to it, unless `state` is `available` and `allowed` is `true`:

| Requests are | Capability | List |
|---|---|---|
| on | `state: available`, `allowed: true` | `200` |
| off for the server | `state: disabled`, `allowed: false` | `409 capability_disabled` |
| off for this viewer | `state: available`, `allowed: false` | `403 permission_denied` |

"Off for this viewer" follows `allowed` in `GET /api/v2/requests/status`: the
account, its access group or limits, or the profile is blocked from requests. If
the list answers that `409` or `403` while it is open, return to the person's
library titles and read the capability again. Neither is an error to show.

Each item is a Discover card (`RequestMediaResult`) with `roles`, the person's
characters and then crew jobs as display text in TMDB's wording. Items are newest
first, undated titles last. `media_type` is `movie`, `series` or `all`.

- **Pages.** A page holds at most 20 titles, whatever `limit` says, and can hold
  fewer while `page.has_more` is true. It can even be empty when a strict rating
  limit hides hundreds of titles in a row. Follow `page.next_cursor` until it is
  absent. TMDB can change the filmography between pages, so drop a `media_type`
  and `tmdb_id` pair already shown. On `400 invalid_cursor`, start again from the
  first page.
- **Credits.** The list keeps cast billed in a movie's top 20, directing, writing
  and production crew, and series creators. It leaves out other series credits
  for fewer than three episodes, appearances as themselves, every cast credit on
  news, reality and talk shows, archive footage and adult titles. For a series
  this only estimates who the library would credit.
- **Library match.** Titles are matched as on Discover, across every enabled
  library. A title held only in a library the viewer cannot open is left out.
  Unlike Discover, reading the list does not save TMDB IDs on library titles.
- **Rating limit.** Titles above the profile's limit are left out, and so are
  titles without a US rating. An advisory-age limit has no effect here because
  TMDB has no advisory ages.
- **TMDB.** `tmdb_linked: false` means the person has no TMDB ID. When TMDB cannot
  be reached the list answers `503 dependency_unavailable` with `Retry-After`.
  Each server process keeps a person's credits for up to two hours.

## Filter values

`GET /api/v2/catalog/filters` (`getCatalogFilters`) lists the facet values of a
scope. The `technical` lists (resolutions, audio languages, and subtitle
languages) come from the scope's files, and building them reads every present
file in the scope. Resolutions are listed highest first (4320p, 2160p, 1080p,
720p, 480p). Labels that share a rank, such as 2160p and 4k, are in text
order, and labels with no rank come last. Each node keeps them for five
minutes, keyed by the scope's full SQL and arguments like the typeahead lists
below, so viewers with different access never share them. A value that only a
newly added or removed file brings or takes away can take up to five minutes to
appear in or leave `technical`. The other lists are read on every request. Pass
`skip_technical=true` when a screen does not show the technical lists. The
audio and subtitle language lists of the Jellyfin-compatible `/Items/Filters2`
share these cached lists.

## Facet typeahead

`GET /api/v2/catalog/filters/search` (`searchCatalogFacet`) searches the values of
one facet in a scope. The scope parameters are the ones `getCatalogFilters` takes:
`source`, `library_id`, `type` (media scope: `movie`, `series`, `episode`, and so
on), and the rest. `library_ids` names several libraries, one `library_ids`
parameter per id, and combines with `library_id`. Requested libraries are
intersected with the viewer's allowed libraries and stripped of disabled ones,
so the parameter can narrow a scope but never widen it; a scope left with no
library answers no values. `library_ids` is refused with `source=section`.
`getCatalogFilters` accepts it too.

The answer carries two lists, each at most `limit` long. `limit` accepts up to
100, but the server caps it at 50: a larger value returns at most 50 values in
each list, and `has_more` and `values_has_more` are measured against 50.

`matches` holds the values that start with `q`, ignoring case, in A to Z order,
and is empty for an empty `q`. `has_more` is true when more values than `limit`
start with `q`. This is the answer `matches` has always given, so a client that
reads only `matches` sees no change.

`values` is the ranked answer, each entry with `count`, the number of titles in
the scope that carry the value. `values_has_more` is true when more values
matched than `limit`. For `genre`, `studio`, `network`, `country`,
`original_language`, and `content_rating`, a value matches when it starts with
`q` or when any word in it does; words are split on any character that is not a
letter or digit, so `bros` finds `Warner Bros. Pictures`. Values that start with
`q` come first, then word matches. Within each group, values with more titles
come first, then A to Z. An empty `q` returns the most common values. For
`author`, `narrator`, and `series`, `values` holds the names in `matches`, and an
empty `q` returns nothing.

Matching ignores case, A to Z compares lowercased code points, and `%` and `_`
in `q` match literally.

The server answers the first six facets from an in-memory list of the scope's
values, built with one query and kept for two minutes. The list is keyed by the
scope's full SQL and arguments, so viewers with different library access,
disabled libraries, or rating limits never share one. Each node keeps its own
lists, so `count` and newly added values can lag catalog changes by up to two
minutes. A node holds at most 500,000 values across all lists and drops the
least recently used list first, and builds at most four lists at once. A scope
with more distinct values than that is searched in SQL on every request, with
the same matching and order.

`GET /api/v2/catalog/search/capabilities` advertises `facet_value_search: true`
when the server accepts `library_ids`, answers `values` and `values_has_more`,
matches word starts in `values`, and returns common values for an empty `q`.

## Saved browse sort

`PUT /api/v2/collections/sort-preference` (`setCollectionSortPreference`) saves the
acting profile's sort for a library collection, user collection, Watchlist, or
Favorites. The profile is identified by the `X-Profile-Id` header. The request body
is a `CollectionSortPreference`:

```json
{
  "collection_kind": "watchlist",
  "field": "added_at",
  "order": "desc"
}
```

A successful save returns `200` with the stored `CollectionSortPreference`.

`collection_kind` accepts `library`, `user`, `watchlist`, or `favorites`.
`collection_id` is a string and is required for collection kinds; it is omitted or
ignored for Watchlist and Favorites. Saved personal-list preferences accept
non-personalized sort fields; `added_at` means the date the item was added to the
list. Personalized sorts (`progress`, `date_viewed`, and `plays`) are rejected for
saved Watchlist and Favorites preferences and for Favorites/Watchlist browse. History accepts
`date_viewed` with an active profile, but rejects mutable `progress` and `plays`
sorts. An empty `field` pins the profile to list source order.

`DELETE /api/v2/collections/sort-preference?collection_kind=watchlist`
(`clearCollectionSortPreference`) removes the saved preference and returns `204`.
Collection kinds also require `collection_id` on DELETE.

When a catalog request has no explicit sort, its saved preference is applied
before the source default, unless the preference sorts by a rating the
administrator hides, which is skipped (see "Ratings on title pages").
`GET /api/v2/catalog` reports an applied saved/default
sort as `effective_sort`; source order omits that field. `effective_sort` is
reported the same way for `group=work` requests, and `sort_metrics` on each item
describes the effective sort rather than the (possibly empty) requested one.

The catalog's `date_viewed` sort dates each title by the profile's latest finished
play: a completed history event or a completed progress row, whichever is newer,
ignoring plays from before the profile hid the item from its history. Plays are
recorded against episodes, so a series takes the latest finished play of any of
its episodes. An ebook counts once its reading progress passes the finished
threshold. A title the profile never finished sorts after the watched ones in
both directions, then by title. `sort_metrics.viewed_at` reports the same date on
each card, and is absent for a title with none. This differs from
[history ordering](#history-ordering), which uses the latest visible event whether
or not it was a finished watch.

The catalog's `progress` sort orders titles by how far the profile is into them,
and `sort_metrics.progress_ratio` reports that share, 0 to 1. A movie, episode, or
audiobook uses its resume point over its runtime, and an ebook its reading
progress. A series uses its watched episodes over its available ones, counted as
for `user_state.watched_count` and `user_state.unplayed_count`: specials count,
episodes without a file do not, and an episode part way through starts the series
without adding to the share, so a series with no episode finished yet is at 0. A
title that is finished or never started has no progress: it sorts last in both
directions and has no `progress_ratio`. A finished movie, episode, or audiobook
that is being played again still sorts by its resume point, but its card has no
`progress_ratio` while its progress is marked finished. An ebook sorts by its reading progress only when `type` is
`ebook`; in a catalog that mixes types it sorts last, though its card still
reports the ratio.

## Feature detection

`GET /api/v2/collections/capabilities` (`getCollectionCapabilities`) returns a
`CollectionCapabilities` document whose `sort_preference_kinds` lists the
`collection_kind` values this server accepts:

```json
{ "sort_preference_kinds": ["library", "user", "watchlist", "favorites"] }
```

Check it before saving a Watchlist or Favorites preference. The
`collection_sort_preferences` boolean reports only that saved preferences exist at
all, so it cannot be used to detect the personal-list kinds. The document supports
`If-None-Match` and returns `304` when the caller's copy is current.

`login_sharing: true` reports that a personal collection is either private to its
creator or shared with every profile on the login, that `listCollections` includes other
profiles' shared collections, and that only the creator changes or orders a collection. Show
**Shared with me** and the single **Show to other profiles** switch only when it is true; see
[the personal collections API](collections-api.md). `groups` is always false.

The document's `import_sources` lists the sources a new imported collection can come
from (`mdblist`, `tmdb`, `tmdb_list`); it is empty when `imports` is false. Check for
`tmdb_list` before calling `importTMDBListCollection` (`POST /api/v2/collections/import/tmdb-list`),
which follows a public TMDB list. The administrator capability document
(`getAdminCollectionCapabilities`) carries the same field for `importAdminTMDBList`.

Both collection capability documents, `getCollectionCapabilities` and
`getAdminCollectionCapabilities`, also report:

- `mdblist_search`: `true` when `searchMDBListLists` and `listTopMDBListLists` return
  lists. It is `false` when the server has no MDBList API key; those operations then answer
  `configured: false` with no lists. Importing a pasted MDBList link does not need the key.
- `schedule_time_zone`: the time zone the answering node runs cron collection schedules in.
  `utc_offset` is the current offset from UTC as `±hh:mm` (for example `-05:00`), daylight
  saving time included. `abbreviation` is the current abbreviation the node's time zone
  database reports (for example `CDT`; some zones report a numeric form such as `-03`).
  `name` is the IANA zone name (for example `America/Chicago`): the zone the node's `TZ`
  environment variable names, or `UTC` when `TZ` is empty or names no known zone. It is
  omitted when the node uses its system default zone or a `TZ` file path. Each node reports its own zone, and the
  offset changes with daylight saving time, so read it with the schedule rather than
  storing it. A cron `sync_schedule` with a `TZ=` or `CRON_TZ=` prefix runs in the zone
  the prefix names instead.

`getCollectionCapabilities` also reports `mdblist_account_lists`; see
[Private MDBList lists](#private-mdblist-lists).

`getCollectionCapabilities` also reports `sync_schedule_editable`, `true` when `updateCollection`
accepts `sync_schedule`; see [Personal sync schedules](#personal-sync-schedules).

`getCollectionCapabilities` also reports `contains_item`, `true` when `listCollections` accepts
`contains_item`; see [Collections that hold a title](#collections-that-hold-a-title).

`getAdminCollectionCapabilities` also reports `mdblist_account_lists`; see
[Private MDBList lists](#private-mdblist-lists).

`getAdminCollectionCapabilities` also reports `section_references`, `true` when
`listAdminCollectionSections` is available and `listAdminCollections` items carry row counts; see
[Rows that show a server collection](#rows-that-show-a-server-collection).

## Private MDBList lists

A server collection can follow a private MDBList list that the server's MDBList API key can
read: one the key's account owns. `mdblist_account_lists` in the
`getAdminCollectionCapabilities` document is `true` when the server has a key.

- **Sync.** A sync reads the list's public feed first, so a public list costs no API quota.
  The feed gets the stored link's query, so a link with `?sort=usort` follows the list owner's
  Custom Order; a link without a `sort` gets the feed's rank order.
  When the feed refuses the list with its error object, as it does for a private list, the
  sync reads the list through the MDBList API with the server's key: it looks up the list's
  IDs from its `/lists/{user}/{slug}` URL (a movie list and a show list sharing one name have
  two), reads each, and keeps MDBList's rank order, even when the link asks for Custom Order.
  A link by numeric ID (`/lists/{id}`) skips the lookup. Other paths, such as an external
  list's, keep the feed's refusal. When this read fails, the stored sync message says why and
  what to change: no key, a key MDBList rejected, a key that can't read the list, or the key's
  daily limit.
- **Picking a list.** `listAdminMDBListLists` (`GET /api/v2/admin/collections/mdblist/lists`)
  returns the lists of the account that owns the key: its own, private ones included, then the
  ones it liked. Each item's `url` is what an import stores; a movie list and a show list that
  share a name are one item with both `media_types`. External lists are left out. Without a
  key it answers `configured: false` with no items. It reads the account's private lists, so
  only administrators can call it.

A personal collection follows a private MDBList list through its owner profile's own
MDBList watch provider connection, never the server's key: a profile can read only the
private lists of the MDBList account it connected. `mdblist_account_lists` in the
`getCollectionCapabilities` document is `true` when the acting profile has that
connection and the installed MDBList plugin reads lists.

- **Sync.** As for a server collection, the public feed answers first. A refused list
  is read with the connection of the collection's creator profile. Without one, the
  stored sync message says to connect MDBList under Watch providers; an MDBList plugin
  too old to read lists says to update it. A rate limit on the read also defers the
  connection's watch sync, which shares the key.
- **Picking a list.** `listMyMDBListLists` (`GET /api/v2/collections/import/mdblist/mine`)
  returns the acting profile's own and liked MDBList lists in the same shape as
  `listAdminMDBListLists`, or `configured: false` with no items.

## Personal collection descriptions

`createCollection` (`POST /api/v2/collections`) accepts an optional `description`, stored
with the new collection and returned as `description` on collection reads. Omitting it stores
an empty description; `null` is a validation failure. Check `create_description` in the
`getCollectionCapabilities` document before sending it: a server without that flag rejects the
member as unknown, and an account whose user store does not keep descriptions (the SQLite
store) reports `false` and answers a non-empty `description` with `501 capability_unsupported`.
`updateCollection` changes the description of an existing collection.

## Personal smart previews

`previewCollection` (`POST /api/v2/collections/preview`) returns the first titles a smart query
matches within the acting profile's access. Each item carries `poster_url`, a card-size poster URL,
when the title has a poster, and omits the member when it has none. A missing `poster_url` alone
does not show whether the server returns posters: check `preview_posters` in the
`getCollectionCapabilities` document. The URL can be signed and expire, like other artwork URLs,
so read a fresh preview rather than storing it.
`previewAdminCollection` items carry the same field.

## Personal collection imports

A personal collection imported with `importMDBListCollection`, `importTMDBCollection`, or
`importTMDBListCollection` holds only titles its owner profile
can access: titles in the owner's allowed libraries that pass its rating limits. Those are
the `max_content_rating` ceiling, with the server's `access.unrated_content` setting for
unrated titles, and the `max_advisory_age` limit, with `require_advisory_age` (see
[Advisory-age limit](#advisory-age-limit)). The owner's hidden-library preference does not count;
it changes what the owner browses, not what the owner may access. Every sync applies this,
whether it runs on import, through `syncCollection`, or on the collection's schedule.

- The item limit fills with titles the owner can access. The sync checks every source entry
  it reads before it applies the limit, so titles outside the owner's access never take a
  slot. With an item limit set, the sync reads at most four times the limit from the source
  (at least 100 entries), so an owner with tight limits can get fewer titles than the limit
  even when the full source list holds enough the owner can access. The limit can be any
  positive number. Without one, an MDBList sync reads up to 10,000 entries, a TMDB list sync
  the whole list, and a TMDB preset its first 20.
- `library_ids` keeps only titles in one of the listed libraries, and each title must still
  be one the owner can access. Omit it to match against everything the owner can access.
- The sync summary counts only titles the owner can access. `items_matched` counts the
  titles kept, and so does the `item_count` the sync stores, which the import response
  returns. An entry the owner cannot access, or one outside `library_ids`, counts in
  `items_unmatched`, like an entry the catalog lacks, so the summary never reveals titles
  outside the owner's access. Collection reads such as `getCollection` and `listCollections`
  report `item_count` as the members the reading profile can see, so the owner's count there
  leaves out titles in libraries the owner hides.
- When the server cannot resolve the owner's access, the sync fails and the collection keeps
  its existing members. The collection records `last_sync_status` `failed` and a
  `last_sync_message` saying it was not updated, so a failed scheduled sync is visible too;
  `syncCollection` answers with an error. An import in this state still creates the
  collection, empty and with a failed first sync the caller can retry.

Each viewer of a shared collection still sees only the titles that viewer can access.

## Personal sync schedules

`updateCollection` (`PATCH /api/v2/collections/{id}`) accepts `sync_schedule` on a synced list
(a collection imported from MDBList or TMDB). The value is a cadence name, `daily`,
`weekly`, or `monthly`, or `""` to stop scheduled syncs; `syncCollection` still syncs on demand.
Cron expressions are a validation failure for every account, administrators included, and so is
`sync_schedule` on a manual or smart collection or `null`. A cadence sets `next_sync_at` to the
schedule's next run; `""` sets `sync_schedule` to `""` and `next_sync_at` to `null`. Only the
collection's creator can change it, as with every other member. Check `sync_schedule_editable`
in the `getCollectionCapabilities` document before sending it: a server without that flag rejects
the member as unknown, and the flag is `false` when `imports` is.

Collection reads carry `sync_cadence`, the cadence `sync_schedule` names: `daily`, `weekly`,
`monthly`, `""` when the collection is not synced, or `custom` for a stored schedule no cadence
name produces. Read it instead of matching cron expressions.

A sync that is running when `sync_schedule` is saved, on any node, records its result but leaves
the `next_sync_at` the save set, even when the save kept the same cadence, and the collection a
sync or import returns shows what was stored. A scheduled sync runs on one node: it first moves
`next_sync_at` past the minimum interval, which is when a failed sync retries; a successful sync
replaces that with the schedule's next run unless the schedule was saved while it ran.

## Server collection names

`createAdminCollection` and `updateAdminCollection` refuse a title that another server
collection already has in one of the collection's libraries (its `library_ids`, or the legacy
`library_id` of a collection without them). Titles compare without case or extra spaces,
and hidden collections count. The refusal is `422 validation_failed` with one error at
`body.title`, whose `detail` names a library both collections show in ("Another collection in
Movies already has this name"). Clients send the whole collection on update, so an update
checks the title only when it changes it (beyond case and spaces), in all the collection's
libraries, or adds libraries, in just the added ones. Both compare with the collection as stored
when the update writes, so an `If-Match: *` update racing another edit is still checked. Collections that already share a title,
such as an import's, still save their other fields. Imports, templates and restores don't apply
the rule.

The `slug` is a URL name the server derives from the title when a create leaves it out. It is
unique only within the collection's `library_id`: `library_id` when the create gives one, else the
first of `library_ids`. A create takes the first free `<slug>-<n>` there instead of failing,
including for a `slug` the request names, and the response carries the slug it got. So titles that
differ only in punctuation ("Sci-Fi" and "Sci Fi"), or that have no Latin letters or digits (which
derive `collection`), save as separate collections. `library_id` stays while that library is
anywhere in `library_ids`. When an update drops it, the collection moves to the first remaining
library and takes a free slug there the same way; a `slug` the update repeats unchanged doesn't
count as a request for it. An update that names a different `slug` another collection of its
`library_id` uses is refused at `body.slug`. An update with an empty `library_ids` is refused at
`body.library_ids`.

## Collections that hold a title

`listCollections` (`GET /api/v2/collections`) accepts an optional `contains_item`, a title's
content id. Each of the acting profile's own manual collections in the response then carries
`contains`: `true` when the collection holds the title, `false` when it does not. No other
collection carries the member: not a smart collection or synced list, and not a collection
another profile shares with the acting profile. Without `contains_item`, no collection carries
it. A title the acting profile cannot access, or one that does not exist, reports `false` on
every collection, even a collection that still stores it. Check `contains_item` in the
`getCollectionCapabilities` document before sending it: a server without that flag rejects the
parameter as unknown.

## Library-scoped version lists

`library_id` on `getCatalogItem`, `listCatalogItemVersions`, `listCatalogItemEpisodes`,
`listSeriesSeasons`, `getSeriesSeason`, and `listSeasonEpisodes` names the library the
viewer opened the item from. When the item is a member of that library, the read is
presented from it: the library's metadata language is the presentation fallback. A
season, and the season and episode lists, are members through their series. When the
item is not a member, the read answers as if no `library_id` were sent rather than
`404`: a server collection can hold titles from several libraries, and a client
browsing it sends the library it opened the collection from. The viewer's library
access still applies, so an item outside the viewer's libraries is `404` under any
`library_id`. On these
native reads an episode is a member when it or its series is in the library: the
series' lists name every episode under any library that holds the series, so an
episode with no file in that library still opens from it. Native v2
`getWatchState` accepts the same series membership. The Jellyfin compatibility surface
keeps the episode's own libraries. The check does not, by default, change which files come back: an item
stored in several libraries lists every version the viewer may access, so a "Movies"
and "Movies 4K" split still shows both files from either library.

The administrator setting `catalog.scope_versions_to_library` (default `false`)
makes those reads answer only the versions stored in the named library, so an
episode with no file there lists no versions. An item that is not a member of the
named library is read as if no `library_id` were sent, so it lists every accessible
version. A read without `library_id` is
unaffected, and so is `getWatchState`, watch-together selection, and the Jellyfin
compatibility surface: an item always plays from its full accessible version list.
No client change is needed: the setting only changes what an existing `library_id`
request returns.

A `Section` whose filter names exactly one library the viewer can open carries
that library as `library_id` (`listHomeSections`, `getHomeLayout`'s `included_sections`,
`getHomeSectionItems`, and the library section reads). A client sends it as
`library_id` when it opens one of the section's cards, so a Home row such as
"Recently Added in Movies 4K" opens its titles in that library, as the library
page does. A section over no library or several, such as Continue Watching or a
Home row over every movie library, carries none, and its cards open without a
library. So does a section whose one library is outside the viewer's access.

The web app keeps the library on links from a series to its seasons and episodes,
but not on Play links. An episode card whose list entry has no file keeps no library,
so with the setting on, an episode the opened library has no file for opens with
every version rather than nothing to play. An entry also has no file when the viewer
may access none of the episode's files, or the episode has none; that episode opens
without the library, and so without its metadata-language fallback.

## Version order

For a movie, episode or extra, `getCatalogItem`, `listCatalogItemVersions` and
`getWatchState` list `versions` in the order each `playback_variants[].parts[].versions`
list uses: higher resolution first (`4320p`, `2160p`, `1080p`, `720p`, `480p`, then
unknown), then HDR before SDR, then the larger file. Files that start playback (a single
file, or a multipart presentation's first part) all come before any later part, which
follows in the same order, so `versions[0]` is a later part only when the list holds
no starting file (for example, when the viewer may access only a later part). `playback_variants`
is ordered by the server for the acting viewer so `playback_variants[0]` is the recommended
default edition: a variant holding an explicitly scoped `file_id` comes first; then the first
available remembered edition from `effective_version_edition_key`, `user_data.last_edition_key`,
or the variant holding `user_data.last_file_id`; then standard/unnamed editions before theatrical
editions before other named cuts; then first-part default version quality (higher resolution,
then HDR); and finally the variant's lowest file ID on ties. Watch Together room defaults reuse
this canonical edition ordering without personal watch history, preferring an opening part over
later-part-only variants. Audiobook and ebook versions keep their part and file order.

For standalone movies and individual episodes, the server can group recognized
spellings of a named edition. Every present file the profile may access in the
family must have a credible catalog duration within five seconds of the others.
The server resolves the group across authorized files before applying the
optional catalog-only library scope. When a group qualifies, its files and
playback variants share the resolved `edition_key`. The `variant_id` uses that
key, and each file still reports its original `edition_raw`. Resume hints are
projected to the same edition key. Untagged files and other cuts keep their
own editions.

Clients open a detail page or direct play on the server's order without re-ranking
editions or versions on the client. An explicit user pick wins; otherwise the client
opens on `playback_variants[0]` (or its remembered edition key) and chooses the first
version in that variant's active part that fits the client's local quality cap, falling
back to the variant's first version when none fits. Clients always send a concrete
`file_id` to `POST /api/v2/playback/start`.

## Device-scoped playback answers

`getCatalogItem` and `listCatalogItemVersions` accept the optional
`X-Silo-Device-Id` header, as `getWatchState` does. The effective playback
fields (`effective_audio_track_index`, `effective_audio_language`, and the item's
`effective_subtitle_*` fields) resolve the acting profile's preferences for that
device, so a device-scoped override wins over the profile value. Without the
header they resolve the profile's preferences alone. Clients that set
device overrides should send the header so the detail page matches what playback
picks.

`effective_subtitle_fallback_language` is the resolved
`playback.subtitle_fallback_language`, on `getCatalogItem` and `getWatchState`. It
is absent when no scope stores one and empty when the stored choice is None. The
server doesn't combine it with `effective_subtitle_language`: the client picks the
track, under the rules in
[Fallback subtitle language](settings-api.md#fallback-subtitle-language).

`effective_audio_track_index` does not know the playing device's capabilities.
A playback start that names no audio track can play another track in the same
language when the plan for this one converts its audio and the plan for that
one does not
(see "Omission is a request" in `docs/architecture/playback-protocol-v3.md`).
The plan's `selected_tracks` names the track that plays.

## File paths and names

`getCatalogItem`, `listCatalogItemVersions` and `getWatchState` say where a
file lives and what it is called only to a viewer who may curate the item's
metadata: an admin acting as administrator, or an account with the metadata
curation permission. Everyone else gets every technical field of each version,
but not its `file_path` or `file_name`, an external subtitle track's
`file_name` or a `title` that is only that file name, or an item's
`folder_paths`. The rule covers the versions nested in
`playback_variants` too. When two such subtitles share a language, format and
flags, the second gets the title `en 2` (then `en 3`, and so on), as the
playback inventory labels it, so a saved choice still tells them apart. A
choice the viewer saved earlier under a sidecar's file name comes back in
`effective_subtitle_track_signature` with that sidecar's new label, or with no
label when that sidecar is gone.

Audiobook and ebook versions keep `file_name` for every viewer, and lose only
`file_path`. Those beta features name and open files by it.

## Episode files

Each episode in `listSeasonEpisodes` and `listCatalogItemEpisodes` lists its
accessible files with their quality facts. `unreadable` is present and `true`
on a file the server could not read: ffprobe rejected it as empty, corrupt, or
truncated, and no successful probe exists. Starting playback of that file
falls back to another version of the episode the viewer may play; when there
is none, it answers the terminal reason `source_unreadable` (see
[Playback API](playback-api.md#start)). The field is cleared once the file is
replaced and a scan or playback attempt probes it successfully. The web client
marks an episode only when every one of its files is unreadable, since any
readable version still plays.

## Multi-episode files

A file that holds several consecutive episodes (named like `S01E04-E05`) links
to its first episode, and every episode in its range plays it. In
`listSeasonEpisodes` and `listCatalogItemEpisodes` that file's first episode
carries `episode_number_end` (the last episode the file plays) and
`spanned_episodes` (the later episodes, each with `content_id`,
`episode_number`, `title`, `overview`, and `machine_translated_fields` when AI
translated its description), and those later episodes are not listed as rows of
their own. Both fields are absent on a single episode, so their presence is
the feature check.

An episode folds into the earlier row only when the two always play the same
video: every present file serving it that the viewer may play is a
multi-episode file linked to that first episode, and every such file of the
first episode spans it. Libraries the viewer can't open and versions above
their quality ceiling don't count, so two viewers can see different rows.
Folding stops at the first episode in the range that keeps its row, for example
one with a file of its own, so `episode_number_end` is always the last entry of
`spanned_episodes`. The folding rule lives in `catalog.FoldSpannedEpisodes`.

Marking the first episode watched or unwatched also marks the episodes folded
into its row, and finishing playback of the file marks them all watched. The
folded episodes keep their own detail pages (`GET /api/v2/catalog/items/{id}`),
which carry no range fields; a client finds the row that plays one by looking
for its `content_id` in a row's `spanned_episodes`. jellycompat lists every
episode separately.

## Episode ratings

Each episode in `listSeasonEpisodes` and `listCatalogItemEpisodes` carries
`ratings`, its IMDb and TMDB ratings in the same `CatalogRating` shape a title
page's `ratings` uses: a 0-100 `score`, the source's own `display`, and the
source's `name`. They are built from the episode's stored rating columns by the
same rules as a title page, so a stored 0 (unrated) or a value off the 0-10
scale is left out, and an episode with no rating omits the field.

## Episodes labeled by air date

Some series number their episodes only so they sort: Sportarr gives a league's
games `S2026E296`. Such a series carries `episode_labels: "air_date"`, and a
client shows the episode's `air_date` (a calendar date, no time zone) where it
would show the season and episode numbers. Sorting, next up and playback still
use the numbers. An undated episode keeps its numbers, and an absent
`episode_labels` means numbers, so a client needs no capability check. Later
releases may add values; a client treats a value it doesn't know as absent and
shows the numbers.

The value comes from the series' metadata provider: a plugin's series
`MetadataItem.metadata` sets `episode_labels` (`air_date` is the only value; any
other is ignored). It is stored on the series. Identify, Reset to Provider and
a Complete Refresh take it from the new answer, so matching a Sportarr league
to a numbered show brings the numbers back. Other refreshes, "Replace all
metadata" included, keep it when the providers send none, as they keep any
other value the providers leave out. A refresh fills only empty episode dates, so
an episode date a provider has since corrected takes "Replace all metadata".

`episode_labels` appears on:

- item detail of the series, and of its seasons and episodes (the series' value)
- series and episode cards of home and library sections, Watch Tonight and
  recommendation rows, catalog browse and search, library and personal
  collections, favorites, the watchlist, watch history, Watch Together pickers
  and the shuffle `next` card; their episode cards also carry `air_date`.
  Season cards don't carry it.
- watch detail (`getWatchState`) of an episode, with its `air_date`

`/api/v1` and the Jellyfin-compatible API are unchanged.

## Upcoming and missing episodes

`GET /api/v2/catalog/items/{id}/unavailable-episodes` (`listCatalogItemUnavailableEpisodes`)
lists the episodes of a season item that no library has a file for, in episode order. It answers
with the same episode list items as `listCatalogItemEpisodes` and takes the same artwork and
library query parameters. Only listed episodes with an `air_date` appear; unlisted and undated
episodes do not. The list holds both episodes still to air and aired ones still missing: a client
compares `air_date` (a calendar date, no time zone) with its own local date, treating today and
later as upcoming. An episode whose `still_is_episode_still` is `false` carries series artwork in
`still_url`, not a still of its own. A season the catalog only knows from its episodes (no season
row) answers an empty list, and 404 when none of its episodes is in a library, as item detail does;
the request state below answers the same 404.

Season pages show these episodes as cards among the ones the library has: upcoming ones faded with
their air date, missing ones marked missing, with more than three missing episodes in a row folded
into one card. A missing card's request asks for the episode's season, since requests name
seasons; it is offered under the same conditions as requesting a missing season on the series
page.

`GET /api/v2/catalog/items/{id}/request-state` (`getCatalogItemRequestState`) answers what a
missing card offers for a season item: `state` is `requestable`, `requested` (the title's active
request covers the season), or `none`, with `season_number`. A `requestable` answer carries
`request`, a `MediaRequestCreate` body naming only that season, which the client posts to
`createRequest` unchanged. A `requested` answer also carries `requested_by_viewer` (the viewing
profile made the active request), `following` (it will be notified when the title arrives, because
it made the request or follows it) and the series' `tmdb_id`. When someone else made the request,
the card offers following it with `followRequestMedia` (`PUT /api/v2/requests/follows/series/{tmdb_id}`)
and stops following with `unfollowRequestMedia`. For both operations send the season's
`catalog_season_id` as a query parameter. If the series match changes or the season no longer
resolves, the server returns 409 without changing the follow. For example, a reorder can move
every episode out of a synthetic season. Refresh the card before trying again. A change to
numbering still permits a follow when the season resolves to the same series. A follow covers the title's
active request. Stopping removes every follow the profile has on the title, including one on an
earlier request still waiting for its episodes. It is read from the database alone: no TMDB call and no watchlist
update, so a season page can read it on every view. `requestable` promises that the series is in
the library, the season is not complete there and no active request covers it, and the profile
may request it now, as the series request page decides it. One exception: the read does not know
TMDB's season list, so a season TMDB does not list (yet, or under another number) can answer
`requestable`. `createRequest` then refuses it with a 4xx when it can read the series from TMDB;
when that TMDB read fails, it skips its season checks (whether TMDB lists the season and whether the library already has it complete) and accepts the named season; its other checks still apply. When several catalog copies share a title, the read counts the copy
selected by the same external ID lookup as `createRequest`, without writing provider IDs. A profile with an age-rating limit
always gets `none`, because checking the title's certification needs TMDB; it requests from the
request page. A series without a TMDB ID answers `none`, and so does a series an admin gave an
episode order that can renumber its seasons (another order than the provider's default, another
layout than the provider's seasons, or TVDB as the provider): its season numbers need not be
TMDB's, so a request could name the wrong season. Choosing a file naming scheme or selecting
TMDB's default order does not by itself suppress a request.
A series with no provider of its own answers `none` too when its library's episode order provider
is TVDB (the first enabled library holding it that sets one, as metadata reads it). The read also checks the episode rows. If metadata recorded a provider other than TMDB or
a season number different from the original, the answer stays `none` even when the configured
order is TMDB. When neither the series nor its libraries select a provider, the server checks
the first remote episode provider in the series' default chain. A TVDB chain suppresses
the offer even when the episode rows have no recorded provider. A chain led by TMDB keeps it.
If that chain also includes TVDB and a row has no recorded numbering, the two providers can
still disagree about which episodes belong to the requested TMDB season.

Send the complete offered body to `createRequest`, including `catalog_season_id`. The server
checks the visible season again and locks the series and season mapping while inserting the
request. It rechecks saved episode order and applied numbering in that transaction. If a
refresh is writing the order or the mapping has changed, refresh the offer after HTTP 409.
Requests made from discovery omit the catalog ID.

The read takes the same
`library_id` parameter and visibility rules as the season itself, so a season the viewer cannot
open answers 404. Clients read it only for a season with a missing card, treat a failure or 404 as
`none`. After posting a request, whatever its outcome, they treat every loaded season of the title as stale
and offer it no Request chip until a new read of that season succeeds. While the reads they start at
once are running, they offer no Request chip for the title at all. When each read runs is up to the
client: the web app reads the seasons on screen at once and the others when they are shown again.

`GET /api/v2/capabilities/unavailable-episodes` (`getUnavailableEpisodesCapability`) reports
`state: available` on servers that offer the list and the request state. A client checks it before
calling either and shows no such cards on servers without it.

The administrator setting `catalog.show_unavailable_episodes` (default `true`) turns the feature
off server-wide. Off, the capability reports `state: disabled`, the list answers an empty `200`
without looking up the item or checking its ID (an unknown or hidden item id also gets one), and
the request state
answers `none`, without a restart. The request state still checks that the viewer can see the
season, so it keeps answering `404` for one they cannot. A client still holding an earlier
`available` answer reads those empty answers, so it shows no new cards either. Query validation
done before the handler still applies while the setting is off: an invalid artwork parameter such
as `image_size` or `still_width` still gets a `422`.

## External IDs on cards

Movie and series cards carry `imdb_id`, `tmdb_id`, and `tvdb_id`, the same IDs
the item's detail document shows, in these listings:

- catalog browse and search (`listCatalogItems`)
- library and personal collection items
- favorites and the watchlist
- watch history

Each member is omitted when the item has no ID from that provider, so a movie
usually has no `tvdb_id`. Home and library section cards, and episode cards in
any listing, leave all three out even when the item has them. A client that
matches titles across servers can read the IDs from a page of cards instead of
fetching each item's detail, but must fall back to the detail document for a
card that omits them.

## Book authors and positions on browse cards

In catalog browse and search results (`listCatalogItems`, `queryCatalogItems`),
an audiobook or ebook card carries `authors`: up to three author names in credit
order, the names the book's detail page lists under its authors. It is absent
for other types, for a book with no author credit, and on every other listing.

The same results, and box set listings, carry `position_seconds` and
`duration_seconds` on a card the profile has started and not finished, the pair a
Continue Watching card carries. A card draws its progress bar and time left from
them. They come from the profile's visible progress, the same position Continue
Watching resumes from, and are absent while `user_state.played` is true, on
series, seasons, and ebooks, and without a profile. Each page adds one author
query when it holds books and one progress read when the profile is set.

## Related books on a book page

The entries of an audiobook or ebook detail's `series`, `related.also_by_author`,
and `related.similar` add `poster_thumbhash`, the profile's state, and, for
audiobooks, `duration_seconds`: the summed duration of the book's files the
viewer can play, as the book's own `total_duration_seconds` is summed.
`played` (present only when true) follows a catalog card's `user_state.played`:
an audiobook's visible completed progress or completed history row, an ebook's
reading progress past the finished threshold. `progress_ratio` (0 to 1) is
present only on a started book that is not played: listening position over the
progress record's duration, or ebook reading progress. One state lookup covers
all three lists; without a profile both stay absent.

Home and library section cards derive `overlay_summary` from the best accessible,
non-missing media file: resolution first, then dynamic range. A series includes
all its eligible episode files even when an episode also appears on the page.
Library restrictions and the playback quality ceiling apply before selecting the
file, so a restricted profile's badge describes a file that profile can access.

Each section response reads current committed file metadata. Badge summaries have
no result cache: a subsequent request sees file updates, removals, and library
moves. Clients must fetch again to update their existing cards.

Movie and series cards, and `getCatalogItem` for a movie or series, carry
`custom_overlays` when a server-defined custom overlay matches the title: each
entry has the overlay `id` (`custom:<slug>`) and, where the overlay supplies
them, a per-title `value` and `rank`. The definitions that say how to draw them
come from `getOverlayConfig` (see [settings-api.md](settings-api.md)).
Episodes, seasons and books never carry the field. It covers only titles the
card list already shows the viewer, and a profile does not get badges from a
collection it cannot open. A failed lookup
leaves the field absent rather than failing the card list, so an absent field
means no custom badges, never an error.

Recently added TV groups a show's new episodes by arrival time. An episode
first seen within 2 hours of the show's previous arrival joins that arrival's
group, so a chain of imports stays one group even when it spans longer than 2
hours. A group with one episode returns an `episode` card; a larger group
returns the `series` card, ordered by its newest arrival. When several groups
produce the same series card, Home and the section catalog keep the newest
group and its playback target before counting and paging. Single episodes
keep their own cards. An `episode` card made by this grouping shows the
series poster in `poster_url`, on Home, in library sections and in the section
catalog. If the series has no poster, it shows the season poster. If neither
exists, it shows the episode's still when there is one, and
`poster_is_episode_still` is true. In the section catalog this is the poster the
series' own card shows there, in the viewer's metadata language when that
language has one. `season_poster_url` still carries the season poster. Grouping
ignores how the files were scanned: one scan per imported episode, as arr
webhooks produce, groups the same way as one library scan. On the home row, the
section's `total_count` is a lower bound: it exceeds `item_limit` when more
cards exist. The catalog view reports the exact count.

Replacing a title's file keeps its added date. A quality upgrade deletes the
old release before importing the new one under a new name, so the title is
briefly absent; if the replacement arrives within the server's file removal
grace (24 hours by default), the title returns with its original added date
and does not reappear at the top of recently added. See
[missing files](architecture/missing-files.md).

Recently-added section membership is shared only within the same library and
access scope. Scan-complete events are coalesced into invalidations at most once
per 30 seconds; invalidation requests a refresh on the next read. While
one background rebuild runs, readers may use the previous membership for at most
30 seconds from the first read after invalidation, capped by its original expiry.
An idle scope retains that original expiry until a reader requests the refresh. Repeated scans and failed refreshes
cannot extend that deadline. Cold or expired membership requires a fresh build;
an older in-flight build cannot replace the current generation. Badge summaries
and per-profile playability are recomputed during this grace period.

## Continue Watching row

When the profile's `ui.next_up_mode` is `combined` (the default), Continue
Watching merges in-progress cards with next-up episodes, keeps one card per
series, orders the cards by most recent activity, and returns at most the row's
`item_limit` cards. A next-up card's activity is when the profile finished the
previous episode; with `ui.next_up_new_releases_first` on, it is when the next
episode was released to the server if that came later. With `separate`, the row holds only in-progress cards and
Next Up is its own row.

The server inserts that Next Up row (`system-next-up`, type `next_up`) after
Continue Watching; it is the only one. The recipe gallery does not list
`next_up`, and creating an admin row of that type, changing a row to it, or
adding it to a profile's page fails validation. A profile can still save a
`next_up` row it already has.

## Personal-list pagination

`GET /api/v2/favorites` and `GET /api/v2/watchlist` use opaque cursors over descending
`added_at`, then descending item ID. The cursor retains the database timestamp's full precision;
clients must send it unchanged rather than construct it from visible timestamps. PostgreSQL orders
by the stored timestamp column so the existing profile/time indexes can serve the page. Visible
`added_at` fields remain UTC timestamps with millisecond precision.

## Finished series on the watchlist

`GET /api/v2/watchlist`, a catalog query with `source=watchlist` and the home
Watchlist row leave out a series once the profile has watched every available
episode of it. The series stays on the watchlist and shows again as soon as an
unwatched episode becomes available. A movie the profile finishes is removed
from the watchlist instead. Both follow the profile's stored
`remove_watched_from_watchlist` setting, which is on by default. It has no field
in `/api/v2`, so a client can't check whether it's on.

A hidden series still takes its place in the listing's pages, so a
`GET /api/v2/watchlist` page can hold fewer cards than its `limit`, or none,
while `page.has_more` is true. Follow `page.next_cursor` until `page.has_more`
is false.

Reads of the stored list still count these series:
`GET /api/v2/watchlist/{item_id}` and its `/membership` read, an item's
`user_state.in_watchlist`, and the `in_watchlist` rule in smart filters and in
catalog queries over the whole catalog (the default `source=query`). With
`source=watchlist` the source still leaves them out, whatever the rules say.
The watchlist listing can therefore hold fewer entries than an
`in_watchlist is true` query over the whole catalog counts, and the difference
is the finished series. A client that syncs the watchlist with another service
should compare against the membership read or that query, not the listing or
`source=watchlist`, or it will keep adding series that are already on the list.
Neither read covers titles the library doesn't have; read those from
`GET /api/v2/watchlist/titles` first, since that read also moves any title
that has since arrived onto the library watchlist (see
[Watchlist titles outside the library](#watchlist-titles-outside-the-library)).

## Not interested

A profile marks a movie or series it does not want recommended with
`PUT /api/v2/not-interested/{item_id}` and clears the mark with `DELETE` on the
same path; both answer `204` and repeat safely. Episodes and seasons answer `422`;
mark the series. `GET /api/v2/not-interested` pages the marks as catalog cards,
newest first, with the same kind of cursor as the favorites list, and
`GET /api/v2/not-interested/{item_id}` answers one mark or `404`. Every card's
`user_state.not_interested` carries the flag. Detect support with
`GET /api/v2/capabilities/not-interested`.

A mark keeps the title out of the profile's recommendation and discovery rows
and ranks similar titles lower there, after a rebuild that starts within
seconds; it leaves library browsing, search, item detail, playback, favorites
and the watchlist alone. A change publishes `user_state.changed` with
`change: "not_interested"` and a `not_interested` boolean, so the profile's other
clients can update. See
[recommendations.md](architecture/recommendations.md#rows).

## Allowed titles

The household's primary profile can let a limited profile watch specific movies
and series above its rating or advisory-age limit. Detect support with
`GET /api/v2/capabilities/title-allowances`; it reports `unsupported` on a
server whose user store is not PostgreSQL, and `server_collections: true` when
visible server collections can be allowed live. Every operation below needs the
acting profile to manage the household (the verified primary profile) and
answers `403` otherwise.

- `GET /api/v2/catalog/items/{id}/title-allowances` lists every other profile
  on the account with its `state` for the movie or series: `within_limits`,
  `allowed`, `allowed_by_collection`, `above_limit` (can be allowed),
  `no_library_access`, or `hidden_by_tag` (the title carries a custom tag the
  profile excludes, which no allowance lifts). An episode or season answers
  `422` with the field code `not_a_title`.
- `PUT` and `DELETE /api/v2/profiles/{id}/allowed-titles/{item_id}` add and
  remove one allowance; both answer `204` and repeat safely. `PUT` refuses with
  `422 validation_failed` and one field error whose `code` names the reason:
  `not_a_title` at `path.item_id` for an episode or season (allow the series),
  `no_maturity_limits` at `path.id` for a profile with no limit, and
  `no_library_access` at `path.item_id` for a title in a library the profile
  cannot see. `GET /api/v2/profiles/{id}/allowed-titles` lists the
  profile's own allowances as catalog cards, newest first, paged with `limit`
  and `cursor`. Cards for titles the acting profile cannot see are left out, so
  a page can hold fewer cards than its limit while `page.has_more` is true.
- `PUT` and `DELETE /api/v2/profiles/{id}/allowed-collections/{collection_id}`
  allow a personal collection as it changes: titles added to it later are
  allowed too. Only a manual collection the acting primary profile created can
  be allowed this way: `PUT` answers `422 validation_failed` with the field code
  `collection_not_live` at `path.collection_id` for any other, and
  `no_maturity_limits` at `path.id` for a profile with no limit, as copying
  below does. `DELETE` runs neither check, so it removes an allowance even
  after the profile's limits are cleared.
  `GET /api/v2/profiles/{id}/allowed-collections` lists them, with `live: false`
  for a collection that no longer qualifies and so allows nothing.
- `PUT` and `DELETE /api/v2/profiles/{id}/allowed-server-collections/{collection_id}`
  allow a visible server collection the account can access as it changes:
  manual edits, synced list updates (MDBList, TMDb), and smart server
  collection refreshes all update what the profile sees (smart memberships
  refresh on allow, rule edit, after library scans, and hourly). `PUT` refuses
  a profile with no limit with `422 validation_failed` (`no_maturity_limits` at
  `path.id`), and answers `404 not_found` for a missing, hidden, or
  out-of-scope server collection. `DELETE` runs neither check, so it removes an
  allowance even after the collection is hidden or the profile's limits are
  cleared. `GET /api/v2/profiles/{id}/allowed-server-collections` lists them
  newest first, with `live: false` while the collection is hidden or outside
  the account's libraries.
- `POST /api/v2/profiles/{id}/allowed-titles/copy-collection` with
  `{"collection_id": ...}` allows the movies and series a personal collection
  holds now, in libraries the profile can reach (for a smart collection, what its query matches for the acting
  profile), as individual allowances, and answers how many were new. One copy
  allows at most 10,000 titles; copying a stored collection again continues
  with titles the profile is not yet allowed. A stored collection's copy
  also reads at most 100,000 entries, so titles the acting profile cannot see
  count toward that bound on every copy. Because a repeated copy continues,
  the operation is not retryable: after an uncertain response, read the
  allowed titles before copying again.

A profile sees at most 10,000 of its allowed titles, from its own allowances
and its live collections together. Past that, which ones it sees is
unspecified and the rest stay hidden.

An allowed title is visible and playable for the profile everywhere content is
reached, Jellyfin clients included. A series allowance covers its seasons and
episodes. Allowances never lift library restrictions, a custom scope policy's
rating override, or a stricter `MaxOfficialRating` a Jellyfin client sends. See
[title-allowances.md](architecture/title-allowances.md).

## Episodes left on a series card

On a series or season card the profile has not finished, `user_state` adds
`watched_count` (episodes the profile watched) and `unplayed_count` (available
episodes it has not). Both are absent on a finished series or season, on movies
and episodes, and when the user store has no episode rollup. "Available" and "watched" follow `played`: an episode counts
while it belongs to a library, and is watched when its visible progress or a
visible completed history row says so. Clients draw the episodes-left mark in a
card's top-right status corner from the pair (see
[card-overlays.md](architecture/card-overlays.md)). One batched rollup per kind
gives both for the series and seasons on the page: a series or season is
`played` when it has available episodes and the profile watched all of them.

## Watchlist batch removals

`PATCH /api/v2/watchlist` commits the profile edit atomically. With SQLite,
the profile edit can commit before the server confirms cleanup of arrival
notices in PostgreSQL. If the request fails, reread the watchlist before
retrying. A removal of an absent item also clears a leftover promotion record
for that profile on SQLite.

## Watchlist titles outside the library

The watchlist can also hold movies and series the library doesn't have, keyed by
TMDB ID. They are not catalog items: `GET /api/v2/watchlist`, `GET /api/v2/catalog`
with `source=watchlist`, smart filters and the home Watchlist row never return them.
Read them with `GET /api/v2/watchlist/titles`, which pages by the same kind of opaque
cursor over descending `added_at`, then descending title ID; add and remove them with
`PUT` and `DELETE /api/v2/watchlist/titles/{media_type}/{tmdb_id}`. Check
`watchlist_titles_supported` on `GET /api/v2/requests/status` first. It is false
while requests are off, when the operations answer `409 capability_disabled`, and
for a profile blocked from requests, when they answer `403`.

When such a title reaches the library, the next watchlist read moves it onto the
library watchlist with its original `added_at`: the watchlist list and entry reads,
a catalog query with `source=watchlist`, the home Watchlist row and an item's
`user_state.in_watchlist`, as well as `GET /api/v2/watchlist/titles` itself. See
[api-contract.md](architecture/api-contract.md#watchlist-titles) and
[External watchlist titles](architecture/external-watchlist.md).

## Catalog query windows

`POST /api/v2/catalog/query` is the structured-body form of `GET /api/v2/catalog`.
It accepts the browse source identifiers, `q`, `name_prefix`, `type`, rule
`groups` and `match`, `sort`/`order`, a page `limit` up to 100 (GET allows 200), and an optional
`query_limit` for the complete result traversal. GET accepts the same rule groups
as a JSON array in `groups` and expresses descending sort as `sort=-field`.
Unknown rule fields and unsupported operators return `422`.

`name_prefix` matches the start of the key title sorting uses: the sort title,
or the title when no sort title is set. "The Hobbit" with sort title
"Hobbit, The" matches `h`, not `t` or `the`. `name_prefix=#` lists the
titles the [letter index](#letter-index) files under `#`: those whose
key starts with anything but a letter A to Z after the index folds accents,
such as a digit, a symbol, or another script.

Recently added TV matches either the series sort key or the episode title.
For example, `name_prefix=#` can return the episode "Alpha" from the series
"1923".

With `q`, the search finds the same titles as without `name_prefix` and keeps
only those that match the prefix. This holds whether PostgreSQL or Meilisearch
serves the search. As in browse, `query_limit` and `group=work` apply after the
prefix, so `group=work` can choose a different edition for a work than in the
unprefixed search, one that matches the prefix.

Jellyfin item and episode browses also treat `NameStartsWith=#` as the
`#` group. An Episode browse matches the episode's own title. Genre,
studio, season, person, and collection (BoxSet name) lists still match
`#` as written.

Both operations return shared catalog cards, `page.next_cursor`, `page.has_more`,
`total`, `total_exact`, and `window_cursor`. Send `next_cursor` unchanged as
`cursor`, without `seek`, for an adjacent page. This reuses the ordering boundary
already returned by the previous page. A virtualized client can retain
`window_cursor` and send it with `seek`, a zero-based result position, to request
a distant window or return to position zero. Use this path when the preceding
page's continuation is unavailable; a distant window loads without fetching
intermediate pages. A seek locates an additional SQL ordering boundary; it can
scan the sorted prefix and does not have constant cost, so seek to the first
page of a window and continue the rest with `next_cursor`. In title order on
`media_items`, the server records the ordering boundary every 256 rows on the
first seek with a given `window_cursor` and keeps them for five minutes on that
node; later seeks with that `window_cursor` walk fewer than 256 rows. Each
title that joins or leaves the result or is retitled in that time, such as one
a scan links into the library or one a watch-state rule stops matching, shifts
later positions by one until the boundaries expire.
The complete browse request has a
10-second deadline and honors client cancellation. Keep only visible and
overscan pages active, and cancel requests when the query changes.

Cursors are bound to the operation, viewer/access policy, filters, page size,
query cap, and requested sort. Changing these inputs starts a new traversal.
`skip_total` may change between windows without invalidating the cursor. The
cursor retains a resolved saved sort so later pages do not reread a changed
preference. A nonexact total is an estimate or lower bound, not a verified final result count.

For an `episode` query sorted by `date_viewed` with only the `watched is true`
rule, cursor pages read plays in order. Counting all matches would read the
profile's entire history. A library filter still allows this shortcut. A
`name_prefix`, another rule, a search or grouping by work keeps the usual
count behavior.

This also applies to a personal smart collection with that query when the
request adds no search, title prefix, rules, library, type, `query_limit` or
sort, and no saved sort, collection default sort or display filter overrides
the query. The See all page of a custom filter or genre row with that query
works the same way. Manual and library collections, a person's titles,
personal lists and See all pages for recently added, recently released and
random rows keep the usual count behavior.

When the client requests a total, a streamed page reports the position after
the page (including any `seek`), plus one if more rows remain. Only a first
page that holds the whole result returns `total_exact: true`. Later pages
report an estimate because a rewatch can move an episode ahead of the cursor.
With `skip_total=true`, streamed pages return `total: 0` and
`total_exact: false`.

SQL query continuation retains the complete typed ordering tuple, including the
unique item identity and explicit null ordering. Page rows and an optional count
share one PostgreSQL snapshot. Later pages read live data: an insertion cutoff
excludes newer catalog arrivals where supported, but does not freeze titles,
ratings, progress, visibility, or other mutable sort/filter values. Clients must
not treat a cursor as a frozen catalog export.

Collection-source cursors additionally retain the selected collection's durable
revision. Authoritative revision reads bracket parent/access resolution and page
construction; a committed definition, membership, or order change invalidates the
result. A changed collection returns `400` `invalid_cursor`; restart the query.
These checks do not invalidate a collection when unrelated catalog data changes.

PostgreSQL-dependent viewer predicates require the selected user-store provider
to expose its authoritative SQL state. Unsupported SQLite query combinations
return `501` `capability_unsupported`, rather than silently reading unrelated
PostgreSQL viewer rows. SQLite manual collection source-order paging remains
supported; arbitrary manual sorting, nonzero manual seeks, and personalized SQL
filters are unsupported during storage consolidation.

Recent-TV continuation compares the final event timestamp, target type, target
identity, and event identity after event grouping. Recently-added, released, and
random sections retain their source ordering; random sections retain a seed in
the cursor. Audiobook author/narrator/series groups compare their normalized group
identity after any count or duration sort. Work grouping chooses the first
accessible ebook/audiobook edition under the complete source order before applying
the group cursor. A query cap limits source editions before grouping.

### Rule fields and operators

Catalog query rule groups, `custom_filter` sections, and Smart collections share
one rule vocabulary (`queryFieldDefs` in `internal/catalog/query_definition.go`).
Each rule is `{field, op, value}`; an operator a field does not list returns `422`,
and so does a value of the wrong shape: a span not like `30d` or reaching back before
PostgreSQL's earliest date (4714 BC), a non-numeric bound,
a decade that is not a year from 10 on (decade 0 would catch every title with no
year), a `title` or `show_title` value that is empty or not a string, or a
`latest_episode_added` or `last_air_date` bound that is not a date (`2024-01-31`)
or an RFC 3339 time, or a `keyword` value that is empty or not a string.

A Smart collection also needs at least one complete rule, since empty rule groups
match every title. A rule is complete when it has a field, an operator and a value
that is not missing, blank, or a range with an empty end (`QueryDefinition.HasCompleteRule`).
`createAdminCollection`, `createCollection`, an `updateAdminCollection` or
`updateCollection` that sends a Smart collection's `query_definition`, and an
`updateAdminCollection` that switches a collection to Smart answer
`422 validation_failed` at `body.query_definition.groups` when there is none. An update that leaves the rules alone still works on a Smart
collection saved before this check, and backup
restore doesn't apply it.

| Operators | Fields | Value |
| --- | --- | --- |
| `contains`, `not_contains`, `is`, `is_not`, `begins_with`, `ends_with` | `title`, `show_title` | string, compared ignoring case; `%` and `_` match literally |
| `is`, `is_not` | `decade` | the decade's first year (`1990` matches 1990 to 1999) |
| `is`, `is_not` | `keyword` | one whole keyword, compared ignoring case and surrounding spaces |
| `gt`, `gte`, `lt`, `lte`, `between` | `runtime` (minutes), `rating_imdb`, `rating_tmdb`, `rating_rt_critic`, `rating_rt_audience` | number, or `[min, max]` for `between` |
| `gt`, `lt`, `between`, `in_last`, `not_in_last` | `added_at`, `release_date`, `latest_episode_added`, `last_air_date` | ISO date, `[from, to]`, or a span such as `30d` (`h`, `d`, `w`, `m` for months, `y`) |

For `added_at`, `latest_episode_added` and `last_watched`, a plain date names a
whole day in the database session's time zone. `between` includes both days,
even when they are the same. `gt` starts at the next midnight and `lt` stops
before the selected day starts. On `last_watched`, `gte` includes the start of
the day and `lte` includes the whole day. An RFC 3339 bound compares at the
given instant, even when the other bound is a plain date.

In the `episode` scope, `title` compares the episode title and `show_title`
compares its parent show's title. Other item types match neither positive nor
negative `show_title` rules. Combine `show_title`, `watched`, and `title` rules
to select watched episodes of a show while excluding particular episode titles.
`GET /api/v2/catalog/search/capabilities` advertises `show_title_rules: true`
when the server accepts the field. Clients should offer it only in episode
rule editors and only while that flag is true.

`keyword` compares a title's `keywords`: what its metadata provider supplied,
or the `<tag>` values of its NFO file, which replace the provider's when both
exist. Sonarr and Radarr write their tags into NFO files as `<tag>`, so a
`custom_filter` row or Smart collection can follow a download client's tag. A
tag added to the NFO after Silo first read it can take a metadata refresh of
that title to reach its keywords, and a locked Tags field keeps the stored
keywords.
`is_not` also matches a title with no keywords. In the `episode` scope an
episode takes its show's keywords. The comparison reads each candidate's
keywords rather than the keywords index, so pair it with a library or type
rule on a large catalog. `GET /api/v2/catalog/search/capabilities` advertises
`keyword_rules: true` when the server accepts the field.

`not_in_last` keeps titles whose date falls before the span; a title without the
date matches neither `in_last` nor `not_in_last`, and a title with no runtime
matches no `runtime` bound. An audiobook's `runtime` uses its longest active
recording copy across libraries: file durations are summed per library and
canonical recording root, then rounded to the nearest minute (at least one).
File changes and removals maintain this value; metadata enrichment and refresh
preserve it. An admin runtime lock preserves the edited value instead; removing
the lock restores the file-derived value immediately. Books
without positive file durations retain their stored runtime. The `runtime` rule,
sort and item field therefore use the same value. Audiobook group totals and
Audiobookshelf responses retain their library-scoped duration calculations.
`latest_episode_added` and `last_air_date` describe a
show's newest episode with a file in a library, so movies never match them. An
episode the metadata provider lists but no library has a file for does not count,
even after its air date. The `last_air_date` sort follows the same rule. A show's
`last_air_date` response field still reports its newest aired episode, with or
without a file, and skips specials (season 0) unless no regular episode has aired,
so a special that aired after the finale does not extend the show's run. The rule and sort still count a special with
a file, so the field can differ from the date they use. An episode row never matches
`latest_episode_added`, and in the `episode` scope `last_air_date` is the
episode's own air date. Rules on `rating_rt_critic` and `rating_rt_audience`
still apply when an administrator hides that rating source, so a saved collection
keeps its members; the web editor only stops offering those fields.

The personalized `last_watched` field also takes `not_in_last`. It counts only
finished plays: a title the profile never finished counts as finished long ago,
and a show's last watched date is its most recently finished episode.

`GET /api/v2/catalog/search/capabilities` advertises `extended_query_rules: true`
when the server accepts `title`, `decade`, `runtime`, the TMDB and Rotten
Tomatoes ratings, `latest_episode_added`, `last_air_date`, the partial title
operators, and `not_in_last`. Older servers answer those rules with `422`, so the
web rule editor offers them only while the flag is true.

### Search continuation

Text searches with a nonempty `q` and the default `query` source accept explicit
`relevance` sorting, including structured requests with rule groups. Other
sources and saved collection definitions reject `relevance`; it describes a
text query's ranking rather than a persistent collection order.

### Search media scopes

The `type` parameter of `GET /api/v2/catalog` and `POST /api/v2/catalog/query`
names one media scope: `movie`, `series`, `episode`, `audiobook`, `ebook`,
`manga`, or `video` (movies and series). `video` means the same thing in
search, browse, filters, and smart collections.

`video_with_episodes` is a search scope for clients that want everything
watchable without books. With a nonempty `q` on the `query` source, it returns
movies, series, and episodes, ranked together; audiobooks, ebooks, and manga are
excluded. Without `q`, and on `getCatalogFilters` and `searchCatalogFacet`, it
covers the same rows as `video`, because a browse lists catalog items and never
mixes in episode rows (an unscoped browse has no episodes either). Other
sources refuse it with `422` at `query.type` (`body.type` on the structured
form), and saved collection definitions do not accept it. People search accepts
the same value as `media_scope`, so a client can send one scope to both.

`GET /api/v2/catalog/search/capabilities` advertises
`video_with_episodes_scope: true` when the server accepts the scope. Older
servers ignore an unrecognized `type`, which searches every media type, and
reject it as a people `media_scope`. A client that hides books must check the
flag and send `video` when it is absent.

`GET /api/v2/catalog/search/capabilities` reports the provider selected by the
responding server's current ranking-availability checks and, for
Meilisearch, `result_window_limit`, `session_ttl_seconds`, and
`max_sessions_per_account`. While Meilisearch is configured but its index is
unbuilt, missing from Meilisearch, unreachable, or on an incompatible schema,
searches fall back to
PostgreSQL and the read reports `provider: postgres` without the Meilisearch
limits. These provider and limit fields are an explicit exception to the usual
configuration-only capability contract: changes in availability affect the
document's `revision` and `ETag`, and replicas can return different answers.
This is a snapshot, not a dependency-health guarantee; a failed PostgreSQL
index-state read can also select fallback even though searches cannot succeed.
Clients use each search response's `search_diagnostics` for its actual provider,
applicable window limit, and fixed session expiry. A later search can choose a
different provider. Catalog query bodies default to 50 results per page.

PostgreSQL search retains the complete relevance tuple or requested SQL sort
rather than a numeric page. It selects the FTS or bounded fuzzy retrieval family
on the first page and retains that choice. The existing fuzzy candidate cap and
reranking remain in force. A fuzzy-family query that becomes a richer FTS query
returns `invalid_cursor` so the client can restart, as does a cursor issued by a
server whose PostgreSQL ranking differed. PostgreSQL search retains its
three-second deadline inside the overall browse deadline.

Meilisearch captures the configured ranked result window in one provider response,
then stores its filtered, ordered candidate IDs for 15 minutes. Redis shares
sessions across replicas. Without Redis, sessions stay in process, so a cursor
returns `invalid_cursor` after a restart or when another replica handles it.
The configured window must be between 1 and 1,000 candidates; a larger runtime
index setting returns `capability_unsupported` before serving a partial ranking.
This is the provider's reachable window, not an exact global match count.
Keyword matches in it stop at the first one that matches the search worse than
its best keyword match, so a search can return far fewer candidates than the
window holds.
At most 16 ranking sessions are retained per account; starting another discards
the oldest retained session. Session requests do not extend expiry.

The retained ranking binds the query, provider configuration, account/profile,
and access scope. Pages reauthorize each candidate and advance past deleted or
inaccessible IDs. Explicit window seeks count visible rows within this bounded
ranking. Metadata and access remain live; the retained IDs and their order are
immutable. Fallback may select PostgreSQL before the first page, but a continuation
never switches providers. Expiry or eviction returns `invalid_cursor`; a
configured Redis failure returns `dependency_unavailable`. Restarting performs a
new search.

### Letter index

`POST /api/v2/catalog/letters` (`queryCatalogLetters`) backs an alphabetical jump
bar over a query-source browse in title order. It takes the browse's
`library_id`, `type`, `match`, and rule `groups`, as `queryCatalogItems` does,
and an `order` of `asc` (default) or `desc`. It answers the letters that have
titles, in list order, and the runs of consecutive titles under one letter:

```json
{
  "total": 1240,
  "letters": [
    { "letter": "#", "count": 14, "position": 0 },
    { "letter": "A", "count": 96, "position": 14 }
  ],
  "runs": [
    { "letter": "#", "position": 0 },
    { "letter": "A", "position": 14 }
  ]
}
```

A title files under the first character of its title sort key, the same key
`name_prefix` matches: the sort title, or the title when no sort title is set.
"The Hobbit" with sort title "Hobbit, The" files under H. Accented Latin
initials fold to their base letter ("Élite" under E). Digits, symbols, and
other scripts file under `#`. A letter missing from the list has no titles.
`name_prefix=#` lists exactly the titles under `#`. The folding is
otherwise the index's own: a letter `name_prefix` still matches the characters
as written, so `name_prefix=e` leaves out "Élite".

`position` is the zero-based index of the letter's first title in
`queryCatalogItems` with the same scope and rules, `sort: "title"`, the same
`order`, and no `query_limit`. Send it as `seek` to load that window. The index
counts the catalog as it was when it was built; each server node keeps an index
for up to two minutes. It takes no `cursor`, so it is not fenced to a window
cursor's snapshot. Titles added between the two reads,
such as during a scan, shift later positions and `total` by that many, and both
reads agree again once a refresh of the index is no longer served from the cache. Positions number the rows of the
same ordering the pager uses, so they hold under any database collation; when
the collation interleaves a letter's titles with another's (an accented or
punctuated title sorted among plain ones), `count` still covers every title
under the letter and `position` is the first one. `total` is the exact count of
the result at that moment, so a client can size a virtualized list without
`skip_total=false`.

`runs` covers the whole result in list order: each run starts at its
`position` and ends where the next starts, or at `total`. Use it, not
`letters`, to tell which letter a list position is under, such as to mark the
current letter while the viewer scrolls. A letter has more than one run when
the collation sorts some of its titles apart: under `C`, accented initials sort
after Z, and most collations put non-Latin scripts, which file under `#`, after
the Latin letters. The number of runs grows with that interleaving, not with
the result.

The letter index sorts the whole result to number it, so its cost grows with
the result like an exact count; it has the same 10-second deadline as a window
seek. It covers the query source only and takes no search text or
`name_prefix`. `getCatalogSearchCapabilities` reports `letter_index: true` when
the operation is available.

## Movie box sets

A movie or mixed library can gather the movies TMDB lists in one collection (a
franchise such as Harry Potter) into one box set. An administrator turns it on
with the library's `box_sets_enabled`; `box_set_min_movies` (2 to 10, default
2) is the fewest of a collection's movies the library must hold, and
`box_sets_in_search` (default true) lists the library's box sets in search.
`getCatalogSearchCapabilities` reports `box_sets: true` to viewers when the
server supports them (`getLibraryCapabilities` reports the same to
administrators), and `listUserLibraries` reports each viewer library's
`box_sets_enabled`.

Box sets appear in search, on their own page, and as a row on a movie's page.
Library browse never groups them: `listCatalogItems`, `queryCatalogItems`, and
`queryCatalogLetters` list each movie on its own. A collection's artwork is
cached like item artwork when the server caches metadata images; until then
its URLs point at TMDB.

`GET /api/v2/catalog/box-sets/{id}?library_id=` (`getCatalogBoxSet`) answers a
box set with its movies in that library that the viewer can see, in collection
(release) order; it is `404` when the library has box sets off or the viewer
can see too few of its movies. `GET /api/v2/catalog/box-sets?q=`
(`searchCatalogBoxSets`) answers the box sets of libraries with
`box_sets_in_search` whose name contains every word of `q`, or that have two
or more movies in those libraries the viewer can see whose titles do, best
match first. Movies the viewer cannot see never count toward a title match.
`library_id` limits the search to one library. Search results keep listing the
movies themselves; clients show matching box sets ahead of them.

`GET /api/v2/catalog/items/{id}/box-set?library_id=` (`getCatalogItemBoxSet`)
answers the box set a movie's page shows, as `getCatalogBoxSet` would answer
it: from `library_id`, or else the first of the movie's libraries with box sets
on, when the viewer can see the movie and at least `box_set_min_movies` of the
collection's movies there. `box_set` is absent when there is none, including
for a title that is not a movie (a series or an audiobook); like the
membership reads (see personal-lists in the API contract), that ordinary
answer is a `200`. `404` is kept for an ID that is missing, hidden from the
viewer, or not a catalog title (an episode or season ID). Clients show it as a
row of the box set's movies on the movie page, marking the movie being viewed.

A box set's `title` is its TMDB collection name with a trailing "Collection"
shown as "Box Set" ("Harry Potter Collection" is "Harry Potter Box Set"), so it
does not read as one of Silo's own collections; other names are unchanged.
Search finds it by either form ("harry potter box set" or "harry potter
collection"), but "box", "set" or "collection" alone matches only names that
contain the word themselves.

## Collections on a title's page

`GET /api/v2/catalog/items/{id}/collections?library_id=` (`listCatalogItemCollections`) answers
the collections a movie or series page lists under "Also in": the collections that store the
title and that the viewer may see. `items` holds the same `SectionCollectionCard` a row of
collections carries (see "Rows of collections"), server collections first and then personal
ones, each group by title. It is empty, never null, when no collection the viewer sees holds the
title. `getCatalogSearchCapabilities` reports `item_collections: true` on a server that answers it.

- A server collection is listed when it is visible, stores the title, sits in an enabled library
  the viewer can open, and has members the viewer can see, as on a row of collections. A hidden
  collection is never listed.
- A personal collection is listed when it stores the title and the acting profile can see it:
  its own, or another profile's shared on the same login when that profile may see the title too,
  since the collection's page lists only what its owner can see.
- Smart collections are not listed, server or personal, including a server collection made smart
  that still holds the rows it stored as a manual one.
- A server collection synced from a TMDB collection (`source_config.mode` `tmdb_collection`) is
  left out when it is the TMDB collection of the box set `getCatalogItemBoxSet` answers for the
  same `library_id`, so the page does not show the same franchise twice.

When `items` holds exactly one collection, `preview_items` carries up to 6 of that collection's
other titles as `CatalogItem` cards: the first page `listCatalogItems` answers for the collection,
so the same order, Show only filter and access rules apply (for another profile's collection, only
titles its owner can see too, and for a server collection, only titles in the library its card's
`library_id` names). The title itself is never among them. A failure reading them leaves
`preview_items` empty and still returns `items`. A page shows these titles under the
collection's name, with a link to the collection, in place of the "Also in" row. It falls back to
the row when `preview_items` is empty, as for a collection that holds only this title. With
several collections `preview_items` is empty and the page shows every card. `preview_items` is
empty, never null.

`library_id` is the library the page was opened from; it only picks the box set, as on
`getCatalogItemBoxSet`. A title that is missing or that the viewer cannot see answers `404`, whatever collections hold it, and so does an
episode or season ID. The Jellyfin surface's `GET /Items/{id}/Collections` lists server
collections only (see the Jellyfin compatibility notes).

## History ordering

History defaults to chronological watch-event order. Explicit `date_viewed`
sorting uses each displayed item's latest visible history event, including
episode events collapsed into their parent series; it does not require a
completed watch. `order=asc` puts the oldest latest watch first, and `desc`
puts the newest first. Library/media-scope/search overlays retain this order
before pagination. History does not currently support saved sort preferences.

Unlisted movies and series without file rows now require the unrestricted
viewer's own visible History entry. By-ID, batch, collection, and credit reads
check account and profile, and episodes follow their series.

## Series and season completion

A catalog item and a season can carry `availability`, with `have` and
`total`. On a series, `have` is released seasons whose known episodes are all
playable for this viewer, and `total` is released seasons: those with an aired
episode, and those with no air dates at all once an episode is in the library.
On a season, `have` is episodes with a playable file and `total` is known
episodes. A file counts when it is present in an enabled library the viewer
can access and within the playback-quality ceiling; on a library-scoped read
with `catalog.scope_versions_to_library` on, only files in that library count.
A multi-episode file covers each episode it spans; it is linked only to the
first. The field is absent for other item types, for specials, for a season
with nothing aired and nothing in the library, and when the episode list is
incomplete: episode metadata still owes a refresh, or a season that has aired,
or that precedes a season with episodes, lists none. A trailing season with no
air date or a future one and no episodes yet, as a provider lists a renewal,
does not count as incomplete.

Home and library section cards, catalog listings and search, box sets, and the
season list and season detail carry the field. Item detail, favorites,
watchlist, collections, history, and Watch Tonight cards do not.

The server counts seasons and episodes, and sends the field, only while the
acting profile draws the Availability card overlay: poster badges are on
(`ui.card_overlays_enabled`, or the server-wide default from
`GET /api/v2/settings/overlay-config` when the profile has not chosen) and the
profile's `ui.card_overlays` document, or the server-wide default document
when the profile has none, enables `availability`. The badge is off by
default, so most reads skip the count and carry no `availability`. A client
that turns the badge on reads its cards again after saving the setting; the
next read carries the field. The count's cost follows the episodes of the
series on the page, not the size of the library.

The web client draws these counts as the Availability card overlay. Apple and
Android clients can ignore the field until they draw it.

## Season order

`GET /api/v2/catalog/series/{id}/seasons` returns seasons by ascending
`season_number`. Specials are season `0` (`is_specials` is `true`), so they come
first, ahead of season 1. Clients list seasons in this order and label season `0`
"Specials". The Jellyfin compatibility surface lists a series' seasons the same way.

List order is not selection order. A client that opens a series on a season picks
it from `play_season_number` (see [Play target season](#play-target-season)) or the
viewer's progress, and otherwise the first numbered season: a series with specials
does not open on them just because they are listed first. Play targets, Next Up and
Continue Watching apply their own rules for specials and do not follow list order.

## Season-list artwork

`GET /api/v2/images/capabilities` advertises
`"season_list_artwork_param": "include_artwork"`. On
`GET /api/v2/catalog/series/{id}/seasons`, this optional boolean defaults to
`true`: omitted and `true` retain the usual artwork. `false` skips poster
preparation and omits `poster_url` and `poster_thumbhash` from each season,
while preserving metadata, viewer rollups, play targets and the `items` envelope.
Invalid booleans return `422 validation_failed`. The parameter does not apply
to single-season or episode operations. Clients can use the capability to
select text-only season lists; callers that omit it keep their existing behavior.

## Extended item artwork

Movie and series detail can carry `banner_url`, `banner_thumbhash`, `thumb_url`,
`thumb_thumbhash`, `clearart_url`, `disc_url` and `backdrop_urls` (every backdrop,
`backdrop_url` first). `GET /api/v2/images/capabilities` reports
`"extended_item_artwork": true` when the server returns them. Cards, seasons and
episodes do not carry them. See [extended item artwork](images-api.md#extended-item-artwork)
for each image and its widths.

## Play target season

An item detail whose `play_content_id` names an episode also carries
`play_season_number`, that episode's season (`0` for specials). A client that
opens a series or season on its play target can request that season's episode
list without fetching the episode first. The season comes from the same query
that chose the target. The field is absent when there is no play target or the
target is not an episode; a client that finds it absent fetches the episode as
before. Cards do not carry it.
## Episode spoiler protection

Two profile settings in the settings contract let a viewer hide episode details
until they start an episode: `catalog.hide_unwatched_episode_images` blurs the
episode still, and `catalog.hide_unwatched_episode_overviews` hides the episode
description. Both default to off and roam with the profile.

The server does not change catalog responses for these settings: every episode
payload keeps its image and overview, so cached catalog data stays shared across
profiles. Clients apply the settings. An episode counts as unwatched while its
`user_data` is missing, or `played` is false and it is not in progress
(`is_in_progress` absent or false and no positive `position_seconds`). Series and season
artwork and overviews are not affected. Detect support from the settings contract
capabilities (`manifest_revision` 17 or later).

The API reports image provenance after artwork fallback selection:
`poster_is_episode_still` and `backdrop_is_episode_still` on catalog cards and
details, and `still_is_episode_still` on episode rows. `true` identifies an episode
still; `false` identifies other artwork (or no image). An absent field means the
source is unknown, including responses from older servers. Protect unknown images
conservatively when spoiler protection is enabled; older responses cannot guarantee
that fallback series artwork remains visible. Select the provenance belonging to
the URL actually displayed, including when falling back from a backdrop to a poster.

`GET /api/v2/images/capabilities` advertises `episode_still_provenance: true`.
Provenance does not depend on the viewer's spoiler preferences.

## Batch catalog card fetch

`POST /api/v2/catalog/items/batch` (`getCatalogItemsBatch`) fetches up to 100
unique catalog item cards in request order, supporting movies, series, seasons,
episodes, audiobooks, ebooks, and manga. A `library_id` selects the presentation
for titles in that library. Other accessible titles use their default presentation.
Before reading `in_watchlist`, the server moves a pending watchlist title to
the library watchlist if it matches exactly one visible movie or series and
that item is in the batch. The entry keeps its original date.
Series and season cards include `play_content_id` when the viewer can play an
episode. The server uses the viewer's progress, library access and playback
quality limit to select it. If the playback lookup fails, the server omits
the target. A failure to read the card's watch state still fails the request.
Episode cards include stored IMDb and TMDB ratings when available.
The episode still appears in `poster_url`, so `poster_width` sets its target
width, just as it does for an individual episode. Cards carry viewer `user_state`
(`played`, `is_favorite`, `in_watchlist`, `not_interested`, and `watched_count`
/ `unplayed_count` on series and seasons) plus custom overlays. Any requested
ID that does not exist or that the viewer cannot access is returned in
`missing_ids` without distinguishing hidden from absent titles. Admitted to
`catalog:read` API keys and advertised by `items_batch` on
`GET /api/v2/catalog/search/capabilities`.

## Collection membership titles

`GET /api/v2/collections/{id}/items` and
`GET /api/v2/admin/collections/{id}/items` include an optional `title` on each
membership row when its catalog title is available. Editors can display that
title while retaining `media_item_id` for mutations and ordering. Clients should
fall back to the ID when the title is absent. Personal membership pages hydrate
titles through the existing viewer access filter; admin pages require acting
administrator access. Membership identity, ordering and cursor revision checks
are unchanged.

## Bulk manual admin collection membership

Manual administrator collections support bulk membership updates alongside the
single-item `PUT` and `DELETE /api/v2/admin/collections/{id}/items/{item_id}`
operations. Check `items_batch`, `max_items_per_replace` (5,000), and
`max_items_per_patch` (1,000) in `GET /api/v2/admin/collections/capabilities`.

- `PUT /api/v2/admin/collections/{id}/items` (`replaceAdminCollectionItems`)
  replaces a manual collection's complete membership in requested order using
  diff-only SQL under a 4 MiB body cap. It is guarded by `If-Match` against the
  `items-order` validator from `GET /api/v2/admin/collections/{id}/items/order`
  (or `If-Match: *` for intentional automation overwrites). The `items` array is
  required and non-null; pass `[]` explicitly to clear the collection. Each
  entry identifies one title by `content_id`, `imdb_id`, `tvdb_id`, or `tmdb_id`
  plus `type` (`movie` or `series`). The server resolves references inside the
  transaction using the collection's current libraries. Even with `If-Match: *`,
  an ambiguous reference, a duplicate target or a nonempty list that matches
  nothing returns `422` and preserves the existing members. The response reports
  missing references in `unmatched` and `unmatched_sample`. A successful
  replacement returns the ETag of its own commit. If a later edit changes the
  order or membership, using that ETag for the next replacement returns `412`.
- `PATCH /api/v2/admin/collections/{id}/items` (`patchAdminCollectionItems`)
  incrementally adds and removes up to 1,000 combined `add` and `remove`
  references in one unguarded, idempotent transaction. Overlapping resolved
  targets between `add` and `remove`, duplicate resolved entries, and ambiguous
  references answer `422`. A direct `content_id` can remove a stored member
  after the title leaves the collection's libraries. External references still
  resolve within those libraries. Removing an absent member has no effect.

## Server smart collection libraries

A server smart collection keeps two library lists. Its `library_ids` are where it shows: the
library Collections tabs that list it, and the libraries through which a viewer can open it. Its
`query_definition.library_ids` are where its titles come from, and an empty list means every
library. The two are independent, so a collection can draw from every library and show only on the
Movies tab. Every read of its titles (`/api/v2` collection items, home and library
rows, the catalog `library_collection` source, Jellyfin BoxSet children and `item_count`) runs the
rules over their own libraries and then applies the viewer's access: allowed libraries, hidden
libraries and rating limits. A viewer who can reach none of the collection's own `library_ids` gets
none of its titles from any of these reads, as its page refuses them. A row on one library's page
still lists only that library's titles.
`previewAdminCollection` previews the same rules with no viewer limits.

Servers before #3711 narrowed the rules to the collection's `library_ids`, and rules naming no
library took them. A migration wrote that effective list into each existing collection's rules, so
none of them changed titles. Restoring a restore set of format version 4 or older, the versions
those servers wrote, does the same for the collections it creates. Rules that named only libraries
outside the collection's own matched nothing on those servers; they now draw from the libraries
they name, as the admin preview always showed.

## Server collections that hide watched titles

A server collection with `hide_watched` (`createAdminCollection`, `updateAdminCollection`) keeps
one set of members for everyone, and each profile reads it without the members that profile has
watched. That applies to every viewer read: the catalog `library_collection` source,
`getLibraryCollectionItems`, play and shuffle of the collection, its Home and library rows, and the
`item_count` user surfaces show (Collections tabs, rows of collections, `listServerCollections`).
A series counts as watched once every episode is. A smart collection with a `limit` picks its
members first and then hides, so a viewer can see fewer titles than the limit. Its row is read per
profile and never shared through the row cache. Admin reads (`getAdminCollection`,
`previewAdminCollection`, the editor's counts), posters, and Jellyfin BoxSets (children and
counts) show every member. A `getLibraryCollectionItems` page of a manual or synced collection
reads past members the viewer has watched the way it reads past members outside the viewer's
access, and continues from the last title it lists. A page can list fewer titles than its limit
or none at all, so keep paging until `next` is absent.
A read without a profile, or through a user store whose watch state PostgreSQL cannot read, also
shows every member. `getAdminCollectionCapabilities` reports `hide_watched: true` when the field
is accepted. `/api/v1` neither takes nor answers it.

## Admin template list

`listAdminCollectionTemplates` (`GET /api/v2/admin/collections/templates`) lists only the
templates with an `mdblist`, `tmdb` or `tmdb_list` source, the set a single collection can be
created from and the same set the personal template list (`listCollectionTemplates`) offers. `tmdb_discover` and
`tmdb_collection` templates are left out because only a template bundle can apply them; read
their summaries from the bundle list below. A category left with no templates is dropped; the
rest keep their order. The response schema is unchanged.

The route requires acting administrator access.

## Template bundle summaries

`listAdminCollectionTemplateBundles` (`GET /api/v2/admin/collections/template-bundles`) returns
each bundle with `templates`, a summary of every template in `template_ids` order: `id`, `title`,
`source`, `media_kind`, `featured`, `poster_path` (omitted when the template has no poster) and
`needs_setup`. The list covers every source a bundle uses, including `tmdb_discover` and
`tmdb_collection` templates, so a client can describe a bundle without the template catalog.
Check `template_summaries` in the `getAdminCollectionCapabilities` document before relying on
`templates`; a server without it returns bundles without summaries.

`featured` is the pinned-first flag a collection created from the template starts with.
`needs_setup` is true for a template whose collection is created empty and cannot sync until an
administrator sets its source: the `tmdb_franchise_placeholder` template, which has
no TMDB collection ID. Applying the bundle still creates that collection.

The route requires acting administrator access.

## Rows that show a server collection

`listAdminCollectionSections` (`GET /api/v2/admin/collections/{id}/sections`) lists the rows on
the administrator Home and library pages that show a server collection. Each item carries the
row's `id`, `scope` (`home` or `library`), `library_id` (the library whose page holds the row;
`null` for Home), `section_type`, `title`, `featured` (the row is its page's hero banner),
`enabled`, `position`, and `page_row_count`, the number of rows on that page. A row of
collections that lists the collection is listed too, with `collection_count`, the number of
collections it lists (this one included); the field is absent on every other row. Home rows come
first, then library pages by library, each in page order. Rows a template bundle generated as a
hero are listed like any other row. An unknown collection answers `404`; a collection no row
shows answers an empty `items` list.

Each `listAdminCollections` item carries `home_row_count`, the number of turned-on Home rows that
show the collection, and `row_count`, the number of Home and library page rows that show it,
turned-off rows included. One count covers the whole list. Both are absent from
`getAdminCollection` and every other response that returns one collection.

The rows list includes turned-off rows. Both routes read the administrator page layouts only: rows a
profile added to its own Home are not listed or counted. A collection that `row_count` reports as
used cannot be deleted (`409`) until those rows stop showing it. A row of collections counts as
showing every server collection it lists: to free one, take it out of the row's `collections`
(`updateAdminSection`), or delete the row when it is the only one the row lists.

Both routes require acting administrator access.

## Calendar movie dates

`GET /api/v2/calendar` lists each movie once, on its first home release: the
earlier of its digital (streaming or purchase) and physical (disc) release
dates, each the earliest in any country. A theatrical release never reaches a
media server, so the calendar does not use `release_date` for movies, and a
movie with no home release date yet is not listed. The event carries a
`digital` or `physical` badge naming the release it is listed on; when both
fall on the same day, it is `digital`.

The home release dates pick only the calendar day. The upcoming titles in the
For You discover row follow the same day, and their `upcoming_event.badges`
carry the same `digital` or `physical` badge. Item detail, sorting, filters and the year
still use `release_date`, and no item response carries the home release dates.

Metadata providers supply them as `digital_release_date` and
`physical_release_date` (`YYYY-MM-DD`) in the `metadata` Struct of a movie's
`GetMetadata` response. The host ignores the keys on other item types and drops
a value that is not a calendar date. The TMDB plugin derives them from TMDB's
type 4 (digital) and type 5 (physical) release dates. Every refresh, scheduled
ones included, replaces a stored date with the one the provider sends now,
because providers revise them. A date the provider stops sending is kept,
except when Identify, or an NFO on a manual refresh, corrects the item's match:
the new movie's dates replace the stored ones even when it has none. A bulk
enrichment pass is not a refresh and only fills dates that are empty.
Locking release dates on an item also locks them.

## Advisory age

Movies and series may carry `advisory_age`, a recommended minimum viewer age from
an advisory service such as Common Sense Media, and `advisory_source`, which names
who recommended it (`commonsense` or `mdblist`). Both are optional and appear
only together; an item with no advisory omits both.

The advisory is not a certification. `content_rating` remains the certification a
rating body issued, and it alone drives the content-rating ceiling
(`max_content_rating`). Do not present the advisory as a rating a viewer has to
satisfy.

Coverage is partial by design. The providers that supply advisory ages are rate
limited per day, so on a large library some titles carry one and others do not,
and the set grows over time. Absence means "not fetched yet", never "suitable
for everyone".

Whether to show the badge is a per-profile choice, `catalog.show_advisory_age`
in the settings contract, default off. The field is served regardless; the
setting decides whether a client renders it and never changes what a profile may
watch. Detect support by reading the setting from the settings contract
capabilities rather than sniffing versions.

### Advisory-age limit

A household manager can also limit a profile by advisory age with the profile's
`max_advisory_age` (an integer from 1 to 21, or `null` for no limit) on the v2
profile operations. The server hides every title whose `advisory_age` is above
the limit, everywhere the content-rating ceiling applies: browse, search, detail,
episodes, sections, progress, recommendations and the Jellyfin-compatible API.
Episodes use their series' advisory age. Other item types, including the beta
book libraries, never carry an advisory age, so the limit never hides them.

- The limit only ever tightens. It is ANDed with `max_content_rating`, and a
  title must pass both.
- By default a title with no advisory age is **not** hidden by the limit; the
  content-rating ceiling alone decides it. `access.unrated_content` does not
  apply to the advisory limit.
- A profile can instead require an advisory age with `require_advisory_age`
  (boolean, default `false`). With it set, a title with no advisory age is
  hidden too, so the profile sees only titles an advisory service rated at or
  under the limit. It has no effect without `max_advisory_age`. On a large
  library that has not been looked up yet, such a profile starts nearly empty
  and fills in as ages arrive: the opposite of the default, where titles
  disappear as ages arrive.
- Because coverage grows as the provider enriches the library, the set of titles
  a limited profile sees can shrink over time, for example when a title a child
  could see gains an advisory age above the limit. `advisory_titles` on
  `getAdminDashboardStats` reports how many movies and series carry an advisory
  age, next to `total_movies` and `total_shows`.
- Media-request discovery cannot apply the limit, because titles outside the
  library carry no advisory age.
- Only a household manager (the account's primary profile, with its PIN verified
  when it has one; on an admin account too) can set or clear either field; a restricted profile cannot change its own limit.
  Changing either bumps the account's access policy revision, the same as
  changing `max_content_rating`.
- Detect support with `max_advisory_age_supported` and
  `require_advisory_age_supported` on the `listProfiles` response. They are
  separate because `require_advisory_age` arrived later, so a server can report
  the first without the second. The profile operations reject unknown members,
  so do not send either field to a server that does not report it.

Because media-request discovery is reached only partly by these limits, a
household manager can also keep a profile out of requests and request
discovery with `requests_allowed` (boolean, default `true`); see
[media requests](architecture/media-requests.md#who-can-request). Detect it with
`requests_allowed_supported` on the `listProfiles` response.

### Custom tags

Custom tags are free-text labels an admin puts on a movie or series. No
metadata provider writes them, so a refresh, Reset to Provider, and a rematch
to another provider id keep them; merging two items keeps the tags of both.

- Write them with `custom_tags` on `updateAdminItemMetadata` (an array; an empty
  array clears them). Each tag is stored trimmed, with inner whitespace
  collapsed, case-folded (Unicode full case folding, so lowercase) and in NFC,
  and once, so `Gore` and ` GORE ` are the tag `gore`. Only the server's form
  counts: a client may lowercase a tag as a preview, and the fold gives the
  same tag either way, but it shows what the server returns once saved.
  At most 50 tags of at most 64 characters each. Seasons, episodes and other item types
  have none. `getAdminCatalogCapabilities` reports `custom_tags` when the server
  accepts the member.
- The item detail of a movie or series carries `custom_tags` only for a viewer
  who curates metadata, as it does other curator-only fields, and then always,
  as an empty array when the item has none. A client offers the tags for
  editing only when the member is present, so a save never replaces tags it
  could not read.
- `listCatalogCustomTags` (`GET /api/v2/catalog/custom-tags`) returns the tags
  on the movies and series the active profile can see, each with
  `title_count`, most used first, and at most the 1,000 most used. It feeds the
  suggestions in the metadata editor and in the profile editor's tag field,
  which also takes a typed tag no visible title carries.

A household manager can hide every title carrying any of a profile's
`excluded_tags` (an array on the v2 profile operations, with the same bounds).
They are stored like a title's tags, so they match without regard to case,
and the database's locale plays no part. A series' tags hide its seasons and
episodes. The limit applies everywhere the content-rating ceiling does, through
`catalog.ApplyMaturityLimits`, and a title allowance never lifts it: an
allowance lifts only the rating and advisory-age limits. Only a household
manager can set or clear the field, and changing it bumps the account's access
policy revision. Media-request discovery and the TMDB watchlist cannot apply
it, because their titles come from TMDB and carry no tags; opening the library
item they link to answers `404` for a hidden title. Detect support with
`excluded_tags_supported` on the `listProfiles` response, and do not send the
member to a server that does not report it.

## Ratings on title pages

Every client shows a title's external ratings the same way: the item detail
carries `ratings`, the list to render, already chosen and formatted by the
server. It is present on every item detail, as an empty array when there is
nothing to show. Each entry has:

- `source`: `imdb`, `tmdb`, or a name a metadata plugin declared (see "Rating
  sources" below).
- `name`: the source's plain-text mark: `IMDb`, `TMDB`, or the name the plugin
  declared, such as `RT`.
- `score`: the rating on a 0-100 scale.
- `display`: the score on the source's own scale, formatted: `8.5`, `93%`,
  `4.2`.

Clients render each entry as its mark followed by `display`, in list order.
The list holds at most three entries, the first in display order, so every
client shows the same three ratings on one line.
Marks are plain text, never a source's logo artwork, with one exception: TMDB's
approved logo may stand in for the `TMDB` mark, as TMDB's terms allow. Clients
do not recompute the list from the `rating_*` members.

IMDb and TMDB are always in the list when the title has them. Every other
source is one an enabled metadata plugin declares, and appears only after an
administrator turns it on in the `catalog.extra_rating_sources` server
setting, a comma-separated list of source names that is empty by default,
because the owners of those scores restrict how others may display them.
IMDb, TMDB and Rotten Tomatoes come from the `rating_*` members, the same
numbers poster badges and browse sorting use; the other sources come from
`rating_sources`.

Cards follow the same choice: every card leaves out `rating_rt_critic` and
`rating_rt_audience` unless a plugin declares that source and the
administrator turned it on, so poster
badges show a Rotten Tomatoes score only where title pages do. Item detail
does the same, and its `rating_sources` lists only the sources clients show.
The exception is a viewer who may curate the item's metadata (an admin, or an
account with the metadata curation permission): their item detail, and the
detail `updateAdminItemMetadata` returns, keep every stored value for the
metadata editor.

Browse follows the choice too. A catalog browse sorted by
`rating_rt_critic` or `rating_rt_audience` while that source is hidden orders
as if no sort was given: the saved or default order, reported as
`effective_sort`.

A hidden rating never orders a list that is not a browse request either. A
collection skips a saved sort, or a creator default, that is by a hidden
rating and lists by the next choice. Where no earlier choice applies, a smart
collection whose own query sorts by a hidden rating lists the members that
query selects by date added, newest first, and reports that order as
`effective_sort`; a stored collection keeps its stored order. A watchlist or
favorites list skips a saved sort by a hidden rating and keeps its list order.
A custom filter or genre row, its See all page, and a smart collection row on
the home screen list by date added, newest first, when their own sort is by a
hidden rating. A query's own limit still picks the same titles; only their
order changes. The sorts return when the administrator shows the source.

`GET /api/v2/capabilities/ratings` (`getRatingsCapability`) is the feature
check. It answers `state: available` on a server whose item detail carries
`ratings`, and `sources` lists the sources title pages and cards show, in
display order, each with its `source` and `name`. Clients use it to decide
whether to render `ratings` and which rating sorts and badges to offer. A
server without the operation predates `ratings`.

A card-sized summary such as a home hero shows one rating, IMDb or, without an
IMDb score, TMDB, as its mark and score. Cards carry raw `rating_*` numbers,
so a client that formats one itself rounds halves away from zero, as the
server's `display` does: a stored IMDb 7.35 reads `7.4`.

## Rating sources

The item detail of a movie or series may carry `rating_sources`, a list of
per-source ratings metadata providers reported, limited to the sources title
pages show. Each entry has:

- `source`: `imdb`, `tmdb`, or a name a metadata plugin declared (below).
  Ignore a name you do not recognize.
- `score`: the rating on a 0-100 scale, whatever scale the source uses itself.
- `votes`: how many votes produced the score, omitted when the source does not
  report it.

Entries follow the order of `ratings`, at most one per source. A stored score
of a source no enabled plugin declares, or one the administrator has not
turned on, is left out, so a score a plugin reported before it stopped
declaring its source is never served; a viewer who curates the item's
metadata still gets every stored source (see "Ratings on title pages"). The
member is absent when no entry is left. It is detail-only: list and section
cards do not carry it. A title page renders `ratings`, not this list.

The four `rating_imdb`, `rating_tmdb`, `rating_rt_critic` and
`rating_rt_audience` members are unchanged, keep their own scales, and remain
the only ratings browse can sort or filter by.

Rating sources follow the lock rules of those four members, but not their
scheduled-refresh rule. A manual or scheduled refresh overwrites the sources
the providers report, so scores and vote counts stay current; the chain's
provider order picks one entry per source. The bulk enrichment pass only adds
sources the item lacks. Locking the rating field freezes all of them. A
refresh never removes a source a provider stopped reporting. Identify is the
exception: it matches the item to a different title, so the sources the new
match reports replace the stored set, and a source it does not report is
removed. An administrator who clears `rating_imdb`, `rating_tmdb`,
`rating_rt_critic` or `rating_rt_audience` in a metadata edit also removes the
item's `imdb`, `tmdb`, `rt_critic` or `rt_audience` source, so the title page
doesn't show the cleared rating from a plugin's score.

Plugins send them under `ratings.sources` in a metadata item, as
`{"<source>": {"score": 0-100, "votes": n}}`. The server keeps `imdb`, `tmdb`
and the sources the sending plugin declared, and drops any other name, a score
outside 0-100, and a vote count that is not a whole, non-negative number while
keeping its score.

Silo itself names only IMDb and TMDB. Every other rating comes from a metadata
provider that declares it. The built-in NFO provider declares the named ratings
it reads from local `.nfo` files: `rt_critic` and `rt_audience` (percentages),
`metacritic` (scale 100), `trakt` (a percentage), `tvdb` (scale 10), and
`letterboxd` (scale 5). It reports no `imdb` or `tmdb` source rows; its IMDb
and TMDB scores fill the rating columns. A plugin declares its ratings in its capability's manifest metadata, at the top
level or inside the SDK's `metadata` envelope:

```json
"rating_sources": [
  {"id": "rt_critic", "name": "RT", "label": "Rotten Tomatoes critics", "scale": 100, "percent": true},
  {"id": "kinopoisk", "name": "Kinopoisk", "scale": 10}
]
```

- `id`: the source name, matching `^[a-z][a-z0-9_]{0,31}$`, other than `imdb`
  and `tmdb`. `rt_critic` and `rt_audience` name the Rotten Tomatoes scores the
  plugin sends as the flat `rt_critic` and `rt_audience` ratings, which fill the
  `rating_rt_*` members. The server keeps those flat scores only from a plugin
  that declares them, and declaring them lets title pages and poster badges
  show them. They are always percentages: `scale` and `percent` are ignored.
- `name`: the plain-text mark clients show next to the score, at most 24
  characters.
- `label`: optional; the source's full name in the administrator's list. `name`
  stands in when it is absent or longer than 60 characters.
- `scale`: the top of the source's own scale, above 0 and at most 100. The
  plugin still sends a 0-100 `score`; a `scale` of 10 shows 72 as `7.2`.
- `percent`: optional; `true` shows the 0-100 score as a percentage, and the
  scale is 100 whatever `scale` says, so `scale` may be left out.

An entry that breaks a rule is dropped on its own, a repeated `id` keeps the
first, and a capability keeps at most eight. When two enabled plugins declare
the same `id`, the first by installation order names and scales it. A declared
source is stored like the others and is shown only after an administrator adds
its `id` to `catalog.extra_rating_sources`; title pages list it after Silo's
own sources. `GET /api/v2/admin/rating-sources` lists every source an
administrator can show, with the plugin that declared it;
`GET /api/v2/admin/rating-sources/capabilities` reports
`plugin_declared_sources: true` on a server that has that list.

## Local theme songs

Movies, series, and seasons can own local theme audio. Place `theme.mp3`
(or `.m4a`, `.m4b`, `.flac`, `.ogg`, `.opus`, `.wav`, `.aac`) in the item's directory,
or put audio files in its `theme-music/` directory. Scans honor the library's
ignore rules. Theme audio is separate from media files, extras, metadata
matching, and watch progress. Files must contain audio without video tracks.
Symlinked audio files and symlinked `theme-music` directories are excluded.

Ownership follows current video-file associations. A movie can use its
canonical directory or the directory containing its video. A series uses its
canonical root; flat episode files can use their containing directory when every
video there belongs to that series. A season uses directories below that root whose
videos belong to that season alone, including season directories above disc subdirectories.
Ambiguous directories do not grant a theme to multiple movies, series, or seasons.
Metadata rematching changes ownership without copying theme rows.
Theme-file update events reconcile the owner's audio without importing the library
again. Failed audio probes preserve only that file's cached record, and deleted
videos retain their themes until the scanner removes the missing video rows.

The V2 item detail document includes `themes` with `owner_id` and an ordered
`items` array. Each theme has `id`, `title`, `duration_seconds`, and `container`.
Paths are never exposed. A season without themes inherits its series' set;
an episode uses its season's set, then its series' set. Resolution selects one
owner's set and applies the viewer's library, rating, and quality restrictions.
An empty set retains the requested item's ID and an empty array.
Seasons derived from episode groups use the same ownership and inheritance rules.
If the optional theme lookup fails, item detail still succeeds and omits `themes`.

| Method and path | Result |
| --- | --- |
| `GET /api/v2/catalog/themes/capabilities` | Shared capability document with `delivery: routed`, `transcode`, `cluster_routing`, and `grant_lifetime_seconds` |
| `POST /api/v2/catalog/items/{id}/themes/{theme_id}/playback` | `url`, `expires_at`, `delivery`, and `content_type` for an authenticated login session and verified profile |
| `GET\|HEAD /api/v2/catalog/items/{id}/themes/{theme_id}/audio?token=...` | Theme audio this API node serves, authorized by the playback grant |

The optional playback request body lists what the client decodes as
`accepted_formats`, pairs of `container` and `audio_codec` (for example
`{"container": "ogg", "audio_codec": "vorbis"}`; an empty codec accepts any
codec in the container). The server sends the original when it matches.
Otherwise it sends a conversion to AAC in progressive audio-only MP4
(`delivery: converted`, `content_type: audio/mp4`) when an `mp4` or `m4a`
entry accepts `aac`. A client that decodes neither gets `406 not_acceptable`.
A request without a body receives the original, as before conversion existed.
`transcode` reports whether any conversion route exists on this deployment.

Themes follow the playback routing policy, like video. Original audio follows
`playback.routing.direct_play_egress`: with the default `prefer_proxy`, a proxy
node serves it and the API serves it only when no proxy can. A conversion
follows `playback.routing.remux_execution` and `playback.routing.remux_egress`:
by default a transcode node converts it and a proxy relays it, falling back to
a proxy, then to the API, as far as the policy allows. `proxy_only` and
`worker_only` are never crossed; when no route satisfies the policy, the
playback request answers `503 dependency_unavailable`. Only workers that
advertise `theme_audio_egress_v1` (proxies) or `theme_audio_execution_v1`
(transcode nodes) are chosen, so a mixed-version cluster never hands a theme to
a worker that cannot serve it.

`url` is either this server's audio route or an absolute URL on a proxy's
origin. Both expire after at most five minutes, bounded by the login token's
remaining lifetime. The API grant binds the account, profile, login session,
policy revision, owner, theme file ID, size, and modification time, and each
audio request rechecks the current account, login session, profile,
permissions, ownership, and file. A proxy URL is checked against the same
authority when it is issued and is then authorized by its signed token alone
for its lifetime, as video stream tokens are; it names the theme file, its
size and modification time, the serving proxy, and, for a conversion, the
transcode node. Grants use a separate signing key derived from the server
secret and cannot be used as an account or ordinary playback token. Clients
must not log or persist signed URLs. Grant responses and audio use
`Cache-Control: no-store`.

Original audio supports byte ranges, HEAD, ETags, and HTTP read preconditions.
Authorization happens before a conditional response. A converted stream has no
length and no byte ranges; replay it with a new grant. The node serving a
theme must read the theme directory at the path the scanner recorded, as it
must for library media. Missing local files or changed bytes require a rescan.

The web preferences `ui.theme_music_enabled` and `ui.theme_music_loop` default
to `false` and support profile and profile-device scope on the web platform.
The web player fades theme audio, preserves its position across details with
the same owner, suspends while a navigation destination is unresolved, and
stops on normal playback, logout, or profile change. It handles browser autoplay
rejection and retries a failed audio URL once with a fresh grant. Playback
progress resets that retry budget for a later expiry.

The web player reports its formats with `canPlayType`. It loops original audio
with the element's `loop`, and replays a converted theme with a fresh grant when
it ends.

Apple and Android do not advertise this feature initially, as specified in
issue #937. They need V2 discovery and fixtures, settings, playback, and lifecycle
support before enabling it. Provider downloads, theme videos, uploads, remote
URLs, and HLS theme transcoding are outside this local-file capability. No V1
route or V1 item-detail shape changes.

## Localized titles and descriptions

A movie or series refresh stores the title, overview and tagline supplied by
metadata providers in the languages listed in `metadata.saved_languages`
(default empty, for none). A profile whose metadata language differs from the
library's then gets the item in its own language. These values are returned in
the standard `title`, `overview` and `tagline` fields wherever those fields are
localized. Text already stored stays visible, and stored titles stay searchable,
after a language is removed from the setting.

- A regional language a profile can pick, such as `pt-BR` or `fr-CA`, uses its
  own text and falls back to the base language when none is stored. Traditional
  Chinese (`zh-Hant`) never falls back to Simplified. In
  `metadata.saved_languages`, each region is listed separately: `pt` does not
  include `pt-BR`.
- Titles are never translated by AI. The original title is used for the item's
  original language when no provider supplies a localized one.
- Provider descriptions come before AI translation. They replace a stored AI
  translation on the next refresh, and AI translates only what providers do not
  supply. Manually entered text is never replaced.
- A title or description locked by an administrator shows in every language,
  except where an AI or manual translation of the description exists.
- An item gets text for a newly listed language on its next refresh. A scheduled
  refresh fills in missing text and replaces stored AI translations. A manual
  refresh also replaces stored provider text, except in a language used by
  another library holding the item: that library's own refresh sets it there.
  Text the providers no longer send is kept.
- When no provider text is stored for a profile's language (for example, because
  the language is not listed in the setting), the profile gets the item's own
  text, or an AI translation of its description.

Seasons and episodes have provider text only in the languages of their
libraries.

## Description translation

Silo can translate descriptions with an AI model into a profile's metadata
language (`metadata_ai` settings). Localized text reaches clients through the
ordinary localized fields; these members describe it:

- `machine_translated_fields` on the item detail, season rows and episode rows
  lists the localized fields whose text an AI translation wrote: `overview`
  and, on items, `tagline`. It is absent when no shown field was
  machine-translated, and it is never set for provider or manually entered
  text. Clients label exactly the fields it names; an AI `tagline` alone says
  nothing about the overview.
- `pending_translation_language` on the item detail is this profile's
  metadata language when the item's description is not available in it yet.
  That includes a title in the profile's language whose description a refresh
  took from `metadata.fallback_language` or the original language.
  It is absent when that language is not a registered
  `language[-script][-region]` tag (a private-use, extension or variant form),
  since such a tag can't be a translation target. Otherwise it is the stored
  language tag unchanged, the same key later detail reads use.
  `POST /api/v2/catalog/items/{id}/translate-description` with that value as
  `target_language` queues the translation, and a later detail read carries
  the translated text. Reading the detail queues nothing. `on_view` from
  `GET /api/v2/capabilities/metadata-ai` says when a client sends that
  request: as soon as it shows such an item (`auto`), when the viewer asks
  for it (`button`), or never (`off`).
- On-view translation covers what the page shows: a movie or series its own
  overview and tagline, a season its overview and its episodes' overviews, an
  episode itself. A season's `pending_translation_language` is therefore also
  set while any of its episodes lacks the language, and episode rows carry
  their own `pending_translation_language`, so a client that lists episodes
  inline (a single-season series) can translate that season. Children whose
  source text is already in the target language are skipped.
- Home and library section cards carry the profile's localized title and
  overview (an episode card its episode's), with the same
  `pending_translation_language` and `machine_translated_fields` members as
  the detail document. A library's rows resolve the language as a detail
  page opened in that library does, so a profile without a metadata language
  sees the library's. Cards keep the source poster, backdrop, and logo, and an
  episode card's `series_title` stays the source title. Shuffle and Watch
  Together picker cards come from the item detail and carry them too. Other
  card lists, such as recommendations and Watch Tonight, are not localized
  and never carry these members. The web Featured hero uses them to translate the
  slide on screen; other cards only display them.
