# Audiobookshelf Socket.IO events

Audiobookshelf (ABS) clients open a Socket.IO connection at `/socket.io` (or
`/abs/socket.io`) on the ABS listener and expect the events Audiobookshelf
2.38's `SocketAuthority` sends. The server is `internal/audiobooks/abssocket`;
the events and their payloads are built in `internal/audiobooks/abs`
(`socket_events.go`).

## Connection

- A socket opens unauthenticated and must authenticate within the unauthenticated
  auth deadline before it is disconnected. Its `auth` event carries the client's
  token, checked as the HTTP routes check a bearer: an ABS access JWT (with
  its persisted row and profile check) or a Silo API key.
- A refused token answers `auth_failed` with ABS's message (`Invalid token`,
  `Token expired`, `Invalid API key`) and leaves the socket open, as ABS
  does. A check that cannot run (database down) drops the transport instead,
  so the client reconnects and authenticates again.
- A good token answers `init` with `userId` and `username`, plus `usersOnline`
  for an acting administrator. The socket keeps the user it authenticated as
  (account, profile, admin flag, audiobook libraries, access filter), as ABS
  keeps `client.user`.
- Unlike ABS, the server checks each signed-in socket again every 30 seconds
  (`RecheckSocket`): a token or key revoked since (sign-out everywhere, its
  login session ended, a disabled account) or a profile whose PIN changed answers `auth_failed` and
  drops the socket, and a role or library change replaces the kept user, so a
  demoted administrator stops receiving administrators' events (which name
  playback sessions) and loses `cancel_scan` and `message_all_users`. An access
  token's expiry is not checked again: ABS checks it only at sign-in, and
  clients keep the socket across token refreshes.
- `ping` answers `pong`; an administrator's `cancel_scan` cancels the
  library's scans and `message_all_users` sends `admin_message` to everyone.

## Recipients

ABS addresses a user by account. Silo signs each profile in as its own ABS
user, so an event for a user goes to one profile's sockets only: a household
member never receives another profile's progress, bookmarks or playlists.
Administrator events (`user_online`, `user_offline`, `user_stream_update`)
go to acting administrators. Library-wide events go to the users whose
audiobook libraries include the library, and item events only to users whose
access filter shows the book.

## Delivery across API servers

Every event crosses servers on the events hub
([Redis event bus](redis-event-bus.md)), on the hub channel `audiobookshelf`,
which no websocket client may subscribe to and plugins never see (`V2Only`).
Each server delivers it to the sockets it holds.

- An event with a fixed payload (`user_item_progress_updated`,
  `playlist_*`, `rss_feed_*`, `library_*`, `ereader-devices-updated`,
  `batch_quickmatch_complete`, `user_session_closed`) is built once, where the
  change happened. `collection_*` broadcasts to the library audience and filters
  each recipient's `books` list by that recipient's access filter.
- An event whose payload depends on the recipient (`user_updated`,
  `item_updated`, `items_added`) crosses as a signal, and the server holding
  each recipient's sockets builds the payload for it. A burst of
  `user_updated` signals for one user builds one user object.
- Changes made outside the ABS API reach ABS sockets the same way: each server
  turns the native hub events it receives into ABS events for its own
  sockets. A profile's `user_state.changed` progress or watched change of a
  book it sees becomes `user_updated`, a book's `catalog.item.changed`
  metadata change becomes `item_updated`, and a `scan.completed` that added
  items to an audiobook library becomes `items_added`.
- Changes made through the ABS API also reach Silo's own clients and the
  Jellyfin-compatible sockets as `user_state.changed`
  ([Audiobookshelf compatibility](audiobookshelf-compat.md#silos-own-clients-and-the-audit-log)).
  Those envelopes carry the origin `audiobookshelf`, and the ABS socket
  server does not translate them: the ABS handler already sent the events
  above, so an ABS client gets each one once.

The only state a server keeps is its own sockets and a cache of the users
online on the others. Each server publishes the users online on it when that
changes and every 30 seconds; the others forget a server's list after three
missed intervals, so a server that dies drops out of `usersOnline` within 90
seconds.

## Not sent

Silo emits no ABS event for state it does not have or that no supported
client reads: author and series changes (`author_*`, `series_*`), items a scan
removed or updated in place (`item_removed`, `items_updated`), tasks, backups,
log streaming, cover search, podcast downloads, and metadata embedding.
