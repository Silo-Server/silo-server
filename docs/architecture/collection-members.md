# Episode and season members of library collections

A library collection holds titles (movies and series). A synced MDBList
collection can also hold episodes and seasons, because an MDBList list can
name them (a list of Christmas episodes, say). This note records how that
works; the collection contract is in [collections-api.md](../collections-api.md).

## Storage

- `library_collection_items` has one column per member kind: `media_item_id`
  for a title, `episode_id` for an episode, `season_id` for a season. Exactly
  one is set, and the generated `member_id` is that one. The primary key and
  the order and continuation indexes use `member_id`. A partial index on
  `collection_id` where `media_item_id IS NULL` finds a collection's episode
  and season members, so readers of a titles-only collection skip them cheaply.
- Each column has its own foreign key with `ON UPDATE CASCADE ON DELETE
  CASCADE`, so a content-ID rekey or a delete of the episode, season, or title
  moves or removes the member. The provider-ID merge conflicts on
  `(collection_id, member_id)`; `reattribute` moves title and episode members
  per column (`media_item_id`, `episode_id`).
- In Go a member's kind is `""` (title), `CollectionMemberEpisode`, or
  `CollectionMemberSeason`.

## Sync

- MDBList's public `/json` feed leaves episodes and seasons out, so a list of
  them reads empty there. An empty feed answer is read again through the
  MDBList API (`/lists/{id}/items`), which returns `episodes` and `seasons`
  with the show's TMDB ID and TMDB's season and episode numbers. Without a
  server MDBList key the list stays empty. A personal collection reads
  through the profile's watch-provider connection, which returns no episodes
  either, so personal collections hold titles only.
- An episode matches by its series' TMDB ID and its provider numbers
  (`provider_season_number`, `provider_episode_number`), falling back to the
  shown numbers for a row without provider numbers, the same probes as
  `GetBySeriesAndProviderNumber`. A season matches by series and number.
  Unlisted episodes never match.

## Reading members

- A viewer sees an episode or season member when they can see its series:
  library access is checked on the series, and maturity and excluded types
  apply to the series row. An episode also needs an `episode_libraries` row
  in the collection's libraries; a season needs an episode on disk. The
  relations live in `internal/catalog/collection_members.go`, and every
  surface uses them: the card count, the collage, the collection page and
  catalog cursor, home rows, shuffle, and the jellycompat BoxSet.
- The catalog cursor only switches to the mixed member relation when a
  collection holds an episode or season member, so a titles-only collection
  keeps its plain title query.
- Cards name their series and numbers (`S30E10`, or the season number).
  jellycompat lists an episode member as an `Episode` and a season member as
  a `Season`; Play all plays an episode member as itself and a season member
  as its visible episodes, each episode once.
- The collection page's filter options come from title members only.
