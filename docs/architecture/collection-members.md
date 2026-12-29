# Episode and season members of library collections

A library collection holds titles (movies and series). A synced MDBList
collection can also hold episodes and seasons, because an MDBList list can
name them (a list of Christmas episodes, say), and an admin can add one to a
manual collection through the API. This note records how that works; the client
contract is in
[catalog-api.md](../catalog-api.md#episode-and-season-members).

## Storage

- `library_collection_items` has one column per member kind: `media_item_id`
  for a title, `episode_id` for an episode, `season_id` for a season. Exactly
  one is set. A trigger copies it into `member_id` on insert and update,
  including writes by older replicas during the backfill. The primary key and
  the order and continuation indexes use `member_id`. A partial index on
  `collection_id` where `media_item_id IS NULL` finds a collection's episode
  and season members, so readers of a titles-only collection skip them cheaply.
- Each column has its own foreign key. `episode_id` and `season_id` cascade
  updates and deletes, so a content-ID rekey or a delete of the episode or
  season moves or removes the member. `media_item_id` cascades deletes only;
  a title changes ID through the provider-ID merge, which conflicts on
  `(collection_id, member_id)`, or `reattribute`, which moves title and
  episode members by ID. A whole-series rebind also moves selected seasons
  to existing seasons with the same number on the destination series.
  If both are already selected, the destination keeps its position.
- A manual collection has no sync to restore a member. It loses an episode or
  season for good when a whole-series rebind finds no such episode or season
  on the destination series, or when a correction to a different show deletes
  it.
- An episode order change that empties a season keeps the season's row while a
  manual collection holds it, so switching back restores the pick. Season lists
  and the collection leave the empty season out until then. A synced
  collection loses the season and gets it back at its next sync after the
  switch, which needs a sync schedule or a manual sync and, for a list read
  with it, the MDBList key.
- A unique index on `(collection_id, media_item_id)` stays beside the primary
  key for servers of the previous release during a rolling upgrade: their
  title writes use `ON CONFLICT (collection_id, media_item_id)`, which needs
  it. Episode and season rows leave `media_item_id` NULL and never collide
  there. Those servers still cannot read a collection that holds episodes or
  seasons, but only an upgraded server creates one, by a sync, a restore, or
  adding one item to a manual collection (`addAdminCollectionItem`).
  `TestPreviousReleaseCollectionWritesStillWorkDB` runs their writes verbatim.
- Those servers also delete a season that a new episode order empties, even
  when a manual collection holds it, and the pick goes with it. When they
  merge a series into another or merge duplicate episodes, they move only
  title members, so picked episodes and seasons are lost. Don't add episodes
  or seasons to manual collections until every server is upgraded.
- Those servers also replace a collection's members by deleting every row
  whose `media_item_id` their list leaves out, which would empty an episode
  collection they sync. The trigger `library_collection_items_guard_member_delete`
  refuses a direct delete of an episode or season member unless the
  transaction set `silo.collection_member_writes`, so their sync fails and the
  members stay until an upgraded server syncs it. Deletes cascading from an
  episode, season or collection run nested in another trigger and go through.
  Every statement in this release that can directly delete an episode or
  season member (`ReplaceItems`, `RemoveManualItem`, `ReplaceManualItems`,
  `PatchManualItems`, and the episode and season merge dedupe in `reattribute`) calls `AllowCollectionMemberDeletes` first; a new
  one that doesn't fails on those members. `TestPreviousReleaseReplaceKeepsEpisodeAndSeasonMembersDB` runs the
  old replace against them. Once upgrades from title-only servers are no longer supported, a later
  release can remove the guard and the old title order and continuation
  indexes. The trigger that fills `member_id` must stay.
  With two unique indexes on a title, an `ON CONFLICT` that names one still
  fails on the other when a concurrent transaction inserts the same title, so
  the current release's skip-if-present inserts use `ON CONFLICT DO NOTHING`
  with no target. The provider-ID merge is an upsert, needs a target, and takes
  no collection lock, so it keeps that narrow race: a merge that moves a title
  into a collection while a sync or add inserts the same title there can fail
  once, on either side. A failed sync is redone by the next sync; a failed
  merge returns its error to the metadata refresh or repair task that ran it,
  and runs again only when one of those finds the duplicate again.
- In Go a member's kind is `""` (title), `CollectionMemberEpisode`, or
  `CollectionMemberSeason`.
- The migration fills existing title rows in batches of 1,000, validates the
  constraints after the first migration commits, then builds the indexes
  concurrently. It switches primary keys only after the new index is ready.
  Downgrade refuses to restore the title-only key while any episode or
  season members remain. Keep upgraded servers stopped until a downgrade
  completes: an interrupted one can leave no unique index on
  `(collection_id, member_id)`, and their title merges then fail.

## Sync

- MDBList's public `/json` feed leaves episodes and seasons out, so a list of
  them reads empty there. An empty feed answer is read again through the
  MDBList API (`/lists/{id}/items`) with the server's key, which returns
  `episodes` and `seasons`, each with its own TMDB ID (`id`), its show's TMDB
  ID and TMDB's numbers. The API answer comes in MDBList's rank order and
  is cut by rank to the read limit the collection's item limit sets. The
  link's `sort` (such as `sort=usort`, Custom Order), which the feed
  follows, doesn't reach it, so a public list of episodes or seasons comes
  in rank order, as a private list does. Each sync of an empty list spends
  API reads from
  the key's daily quota: one per page of items, plus one to resolve an
  owner-and-slug URL. Without a server key the sync ends in a warning and
  keeps the members it had, since an empty feed says nothing about the list;
  an import still creates the collection. The v2 admin API reports it as
  `last_sync_reason` `mdblist_api_key_required`, and `checkAdminMDBListLink`
  warns before the collection is created (see
  [catalog-api.md](../catalog-api.md#mdblist-lists-that-need-a-key)).
- A list that also holds movies or shows has a non-empty feed, so it syncs
  from the feed and its episodes and seasons are left out.
- An external list (`/lists/{user}/external/{id}`) names no list the API
  reads, so it syncs from its feed alone: an empty feed clears it, and
  `checkAdminMDBListLink` answers false for it, since no key helps.
- A personal collection reads through the profile's watch-provider
  connection, which returns no episodes either, so personal collections hold
  titles only.
- Within the series matched by the show's TMDB ID, an episode matches by its
  TMDB ID first, which holds however the library numbers the series, then by
  its provider numbers (`provider_season_number`, `provider_episode_number`),
  falling back to the shown numbers for a row without provider numbers, the
  same probes as `GetBySeriesAndProviderNumber`. A season matches the same
  way, though seasons rarely carry a TMDB ID, so in practice by number. A
  number probe skips a row whose TMDB ID differs from the entry's, and
  unlisted episodes never match. Episodes from a provider that writes no TMDB
  IDs (the TVDB plugin) match by number only, so a series the library numbers
  differently from TMDB can match the wrong episode.

## Reading members

- A viewer sees an episode or season member when they can see its series:
  library access is checked on the series, and maturity and excluded types
  apply to the series row. An episode also needs an `episode_libraries` row
  in the collection's libraries and one in a library the viewer may open, so
  a series spanning libraries never lists an episode they can't play; a
  season needs an episode on disk, in such a library for a restricted viewer. The
  relations live in `internal/catalog/collection_members.go`, and every
  surface uses them: the card count, the collage, the collection page and
  catalog cursor, home rows, shuffle, and the jellycompat BoxSet.
- A media scope on a collection page treats an episode or season member as
  standing in for its series: a library's Series category, which Roku and
  Android TV pass, keeps them, and its Movies category leaves them out.
- The catalog cursor only switches to the mixed member relation when a
  collection holds an episode or season member, so a titles-only collection
  keeps its plain title query.
- Plays and resume points are stored under the episode. The mixed member
  relation credits them to the episode's season as well as its series, for the
  watched, last watched and in-progress rules, the date viewed, plays and
  progress sorts, and the numbers a sorted card shows. Queries that can't
  return a season leave that lookup out.
- Cards name their series and numbers (`S30E10`, or the season number).
  jellycompat lists an episode member as an `Episode` and a season member as
  a `Season`; Play all plays an episode member as itself and a season member
  as its visible episodes, each episode once. Catalog browse reads titles
  only, so for a collection that holds episodes or seasons a BoxSet request with
  a sort or an item-type filter keeps curated order and lists the members of
  the types asked for, unless the filter leaves out both types. A search,
  catalog or user-state filter still lists its titles only.
- `hide_watched` hides an episode member once a profile has watched it, and a
  season member once that profile has watched every episode of the season that
  is in a library. The filter runs over the mixed member relation, so the
  collection page, card count, shuffle and home rows agree.
- A TV channel that follows a collection plays its titles only and leaves its
  episode and season members out.
- A selective restore finds a collection's members among titles, episodes and
  seasons, and adds the missing ones in any of the three columns.
- The collection page's filter options come from title members only.
