# Movie box sets

A library with `box_sets_enabled` gathers the movies TMDB lists in one
collection into a box set, which search, the box set page, and a movie page's
row show. Library browse does not group movies into box sets; each movie keeps
its own card. This note records the invariants; the wire contract is in
[catalog-api.md](../catalog-api.md#movie-box-sets).

## Data

- `media_item_tmdb_collections` holds the result of looking up one movie:
  the `tmdb_id` it was looked up under (`checked_tmdb_id`) and its collection,
  or NULL for none. A row whose `checked_tmdb_id` no longer matches the movie's
  `tmdb_id` is stale: every read ignores it and the sync looks the movie up
  again.
- `tmdb_movie_collections` holds each collection's name, overview, artwork,
  and `member_tmdb_ids` in release order. Artwork columns follow
  `media_items`: `*_source_path` is the TMDB URL and `*_path` is the cached
  copy's original key, or the TMDB URL until the sync caches it. The columns
  are registered in `artworkSweepSurfaces` and carry the artwork revision GC
  triggers, so the storage sweep keeps their objects and a replaced image is
  collected. TMDB returns a collection's
  parts in no reliable order, so the sync sorts them by release date, with
  undated (announced) parts last.
- One row serves every library. It is fetched in the metadata language of
  the first enabled library with box sets on, in library order, that holds
  at least its box set minimum of the collection's movies (failing that, the
  first that holds one), and `language` records which. TMDB leaves the
  overview (and possibly the name) empty where its translation lacks it;
  those come from its answer in `metadata.fallback_language`, as item
  metadata does, and stay empty when that is the original language. When
  that answer fails, the fetch fails and the stored row is left as it was.
  TMDB picks the poster for the language itself.
- The stored name is TMDB's. Reads show it through `catalog.BoxSetTitle`
  ("… Collection" becomes "… Box Set"). Search matches the name without that
  suffix (`boxSetStemSQL`, the same rule in SQL; change the two together),
  and query words "box", "set" and "collection" count as matched by the
  suffix only beside a word the rest of the name matches, so "box" alone does
  not find every box set.

## Sync

The `sync_movie_box_sets` task (`internal/boxsets`) is the only code that calls
TMDB for box sets; the box set reads use stored rows only. It looks up
movies of box set libraries that were never looked up, were rematched, or were
last looked up 30 days ago, then fetches collections that are new, were
fetched 7 days ago, or were fetched in another language than the one they
are now due in (a library changed its metadata language), then caches
collection artwork still served from TMDB through the item image cacher, under the same `metadata.cache_images` switch
as item artwork. It runs at startup, hourly, when a library turns box sets
on, and 20 seconds after the node that matched a movie publishes its catalog
change. A run stops after 25 failed TMDB calls; the next run resumes.

## Which box sets a viewer sees

`CatalogResolver.BoxSetGroups` lists a library's box sets as the viewer sees
them: collections with at least `box_set_min_movies` movies in that library
that pass the viewer's access filter. The box set page and search read it.

## Search

`CatalogResolver.SearchBoxSetCollectionIDs` returns collections with a matching
name and a visible movie in the searched libraries, or at least two visible
movies matching every query word.

Above 20,000 titles in the viewer's searched libraries, `boxSetSearchMatches`
narrows candidates using the partial movie-title trigram index
(`idx_media_items_movie_title_trgm`) when any word outside `commonShortWords`
has three consecutive ASCII `a-z` or `0-9` characters. Narrowing stops above
one-tenth of stored collections, and the final query always checks current
visibility and ranking.

On large scopes without narrowing, first-page queries with no maturity rules or
content ID allowlist run `firstBroadBoxSetPageSQL`. A guard skips misses unless
a collection name contains a query word or two movie titles match all words. It
checks up to `min(12 * limit, 512)` sets in best possible stored-count order,
keeps up to `2 * limit` qualifying sets, and reranks by visible counts. It
returns a full page only when its last actual key cannot be overtaken past the
last checked bound, otherwise falling back via `COALESCE` to full ranking in
the same snapshot.

## Movie page

`CatalogResolver.MovieBoxSet` picks the box set a movie's page shows: the
movie's current collection in the first of its libraries with box sets on,
using the same viewer filter and minimum as `BoxSetGroups`. The movie itself must be
one of the members the viewer sees, so a movie outside the viewer's access
never reveals its box set.
