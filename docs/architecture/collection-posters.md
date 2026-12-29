# Collection posters

A collection's poster is either assigned or generated. This page covers the rules for generated
posters, which differ by viewer, and what code that returns a collection poster must do. Server
collections and personal collections share the machinery (`internal/catalog/collection_collages.go`);
[Personal collections](#personal-collections) lists where they differ.

## Assigned posters

An uploaded poster, or the poster of the template a collection came from, is stored in
`library_collections.poster_url` and shown to every viewer. `poster_url` holds nothing else.
A row with `poster_auto_generated` set is a shared collage stored by a server older than this
design; it is never served.

## Generated posters

A collection without an assigned poster shows a collage of its members'
posters. Each viewer sees the first four members it can access that have a poster, in
collection order. Access uses the same predicates as the collection's member list
(library allow and deny lists, maturity limits, excluded media types, and for server
collections the viewer's playback-quality ceiling: `listedItemAccessConditions`), so the
sources are chosen from titles the viewer's member list shows. A recorded smart collage keeps
its sources until its next refresh. A smart collection lists
its members from its query, so its sources are the first matches the viewer's list of it shows
(see [Smart collections](#smart-collections)). Only `collection_type` makes a collection live: a
query definition on any other type is ignored, and its members are its stored items
(`catalog.ResolveLibraryCollectionMembership`).

Each distinct set of source posters is one stored collage, shared by every viewer that selects
the same posters:

- `library_collection_poster_variants` holds one row per collection and collage key. The key
  (`catalog.CollectionCollageKey`) hashes the source poster paths and a layout version, so a
  change to the members, their order, or their artwork selects a new collage instead of
  serving a stale one. Bump `collectionCollageLayout` when the composition changes.
- Objects live at `collection-images/{collection}/collage/{variant}.{key}.webp`. Every node
  that builds the same collage writes the same keys, so concurrent builds are harmless.
- A read that finds no collage returns no poster (clients show their placeholder) and queues a
  background build. The build is deduplicated per node, bounded, and backs off after a failure.
  A build lost with its node is retried by the next read. A source poster that doesn't resolve or
  download fails the build, so a collage is never stored without one of the posters its key names.
- A sync, template bundle apply, poster removal, or saving a smart collection's rules builds the
  unrestricted viewer's collage up front, so the common case is ready before anyone asks.
- Listing a collection or serving its collage through a Jellyfin image tag touches the
  collage's `last_used_at` at most daily. Building any collage of a collection deletes that
  collection's collages unused for a week. Rows also go with their collection
  (`ON DELETE CASCADE`).
- Collages are never deleted from storage directly. The table's delete trigger queues a deleted
  row's objects in `artwork_revision_gc_candidates` in the same transaction
  (`queue_collection_poster_objects`), and the artwork revision collector deletes them after its
  grace period while no row names the path. Collage paths are deterministic, so a build first
  reserves its path in that queue, past the build, and saving the row releases it in the same
  transaction. A build that fails or dies anywhere in between leaves its objects to the
  collector. A build waits for a later read while a collector worker holds its path. Deleting a
  collection deletes its `collection-images/{collection}/poster/` and `.../backdrop/` images
  right away. Its collage images stay for the collector.
- The artwork reconcile sweeps the table like other artwork surfaces. A cleared row reads as a
  missing collage and is rebuilt on the next read.

## Smart collections

A list read never runs a smart collection's query. A background refresh reads its first
matches, builds their collage, and records it, keyed by collection and a hash of the viewer's
access filter, with a hash of the definition it was made for (no collage when the viewer can see
no match with a poster). A read serves those records with one statement for all of a list's
smart collections. It queues a refresh when the record is missing, names another definition, or
names a collage the artwork reconcile cleared (serving nothing until then), or is older than the refresh interval (15 minutes; serving the
recorded collage meanwhile), so a new match reaches the collage within that time. A record goes
with its collection, and with its collage when that collage is retired as unused. A refresh also
deletes the collection's records nobody refreshed for a week, such as one left behind when a
profile's restrictions changed its access hash, with or without a collage. A viewer that still
reads with that access finds no record on its next read, sees no collage, and queues the refresh
that records it again. Server and personal smart collections share this (`smartCollageSet`):

- Server collections record in `library_collection_smart_collages`. Their members never depend
  on the viewer's account or profile, so the access hash leaves those out and viewers with the
  same restrictions share a record. The definition hash covers the rules, the default sort
  (`sort_config`) and the libraries the collection shows in, since each changes which titles
  the viewer's list shows first.
- Personal collections record in `user_personal_collection_smart_collages`; see
  [Personal collections](#personal-collections).

## Returning a poster

`catalog.LibraryCollectionService.CollectionPosters` is the only way to answer "which poster
does this viewer see". Never build a viewer-facing response from `poster_url` alone:

- The v2 handlers build responses from `withViewerPosters` copies
  (`internal/api/handlers/library_collections.go`). That covers the library Collections tab,
  server collections, and admin responses. `/api/v2` collections and collection cards mark a
  collage with `poster_is_collage`, so a client can tell it from an uploaded poster.
- Jellyfin BoxSets resolve posters for the session's viewer. A collage's image tag carries its
  key and a signature (32 hex digits), so the image route can serve the tagged collage to a
  request without a session. The compat image route keeps no per-node image memo.

Collection list responses differ by viewer. None of them may be cached across profiles.

## Counts and visibility

A server collection's stored count is every member it has; a smart collection's
`item_count_cached` is counted with no access filter. `catalog.SmartCountRefresher` recounts it
when the collection is saved, about 10 seconds after a scan publishes `scan_complete` for a library
its rule draws from (`catalog.SmartCountScheduler`, on the node that ran the scan), and hourly.
Changes that are not scans, such as metadata edits or a date-based rule moving on, can leave it up
to an hour old. The recounts are not ordered against each other: one that started earlier, on
another pass or another node, can finish last and write an older number, which the next recount
corrects. Only a changed count is written, because any write to the row advances the collection's
revision and so ends open catalog cursors and fails editor saves. A viewer whose
access narrows the catalog (library allowlist or disabled libraries, maturity limits, excluded
media types, a playback-quality ceiling) is shown its own count instead: `LibraryCollectionRepository.ViewerCollectionCounts`
counts the members the collection's catalog page lists for it (manga chapters excluded), and
`catalog.CollectionsShownToViewer` applies it. A collection is left out for that viewer when it
has members and the viewer can open none, or when its count could not be read; it never falls back
to the stored count. Whether a smart collection has members is counted live, not taken from its
cache, except for the viewer described next. A collection empty for everyone stays listed. This
covers the library Collections tab, server collections and Jellyfin BoxSets (list, by ID, detail
and session-authorized images). Unrestricted viewers and the admin collection routes keep the stored count.

A viewer whose only limit is a playback-quality ceiling gets its numbers without that extra work,
except on Jellyfin, where every viewer is counted live. The collection list query reads them
directly (`ListLibraryCollectionsOptions.Viewer`): stored members are counted under the ceiling in
the pass that counts them anyway, and smart collections use the counts `SmartCountRefresher` stores
in `library_collection_quality_counts` for each ceiling set on an account, profile or access group.
With the SQLite user store, or when only a custom policy sets the ceiling, there is no such row for
a profile's ceiling. Smart collections for that profile are counted live. A stored count is used
only when its `total` matches `item_count_cached` and its `rule_generation` matches
`smart_rule_generation`. Editing a rule invalidates the old count even if the total stays the
same. The list counts members live until a refresh stores a matching count. A file change that
leaves the same total under the same rule can still take until the next recount to appear.

While any ceiling is in use, scanning a library that can hold movies also updates these counts
for smart collections that hold movies and don't draw from that library. Adding a 1080p copy to
one library can make a movie in another library playable.

## Personal collections

A personal collection's assigned poster is the one its creator uploaded, linked or imported,
stored in `user_personal_collections.poster_url`. That column holds an http(s) image URL, a
root-relative path to a bundled template poster, or a storage key the server built under the
collection's own `user-collection-images/{collection}/` directory. No request may set a key:
an import accepts only a template path or an http(s) URL, and an upload or linked image is
stored under a key the server names. Every read resolves the poster through
`personalCollectionPosterURL` (`internal/api/handlers`), which signs a key only when
`usercollections.OwnsPosterKey` places it in that directory and otherwise returns no poster. A
backup restore applies the same rule. Signing any other stored key would give its reader a link,
valid without a session, to an object the collection does not own.

Without an assigned poster the collection shows a collage, by the rules above with these
differences:

- The viewer's filter is `catalog.PersonalCollectionFilter`: for another profile's shared
  collection, the viewer's access intersected with the owner's, resolved on every read. Sources
  are the first members with a poster in stored order (`position`, then item ID), with the same
  predicates as the collection's item count and pages, manga chapters excluded. A smart
  collection's sources are the first matches of its query, read like its item pages, so a smart
  personal collection has a collage. The display filter is not applied. A hand-picked or
  imported collection keeps a movie above the viewer's playback-quality ceiling, as its pages
  do, so its collage may show that movie; a smart one's sources follow its query and leave it out.
- A smart collection's collage is recorded as [Smart collections](#smart-collections)
  describes, in `user_personal_collection_smart_collages`, with a hash of the query definition
  and an interval of `SmartRefreshInterval`.
- `user_personal_collection_poster_variants` holds the collages, keyed by account, collection
  and collage key, and goes with its collection or account (`ON DELETE CASCADE`). Its delete
  trigger is the same `queue_deleted_collection_collage`.
- Objects live at `user-collection-images/{collection}/collage/{variant}.{key}.webp`, beside
  uploaded posters. Deleting a collection, a profile or an account deletes the
  `user-collection-images/{collection}/poster/` and `.../backdrop/` images of every collection it
  removed once the delete commits, and leaves the collage images to the collector (the delete
  trigger above queues them): the profile delete returns the IDs of the collections it deleted, and the account
  delete reads them from Postgres in its transaction before the `users` cascade removes them,
  so deleting an account on the per-user SQLite store leaves its collections' artwork. A failed
  cleanup only logs, and nothing retries it.
- `catalog.PersonalCollectionCollages.Posters` is the read path. Callers group collections by
  owner, resolve each owner once, and pass only collections without an assigned poster
  (`ownerScopedCollectionReads` in `internal/api/handlers`).
- A create, edit, membership change, poster removal or sync calls `Refresh`, which waits about
  two seconds so a burst of changes to one collection shares one build, then builds the acting
  profile's collage (the owner's filter for a scheduled sync) through the build queue.
- Accounts on the per-user SQLite store keep their collections outside Postgres and have no
  collage.
- Jellyfin clients never see personal collections, so jellycompat has no personal collage path.
