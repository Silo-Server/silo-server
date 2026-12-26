# Non-goals

Silo is pre-1.0, and most of its scope is open. This document is the short list that is
permanently closed — features that will not be accepted, in core, in a plugin, or in a client,
regardless of implementation quality.

These are product-direction decisions, not "not yet" or "needs a better design." A well-written
proposal or a working PR does not change the answer. Please read this before opening an issue or
writing code in these areas, so nobody's time is wasted.

## TV channels: what is in scope, and what stays closed

Silo has a channel guide. Three kinds of channel are in scope, and
[TV channels](architecture/tv-channels.md) is the design:

- **Scheduled library channels**: the server schedules files already in the
  library on a timeline. Nothing outside the library is played.
- **Tuners with guide data the operator supplies**: a network tuner on the
  operator's own network (the HDHomeRun HTTP interface), and an XMLTV document
  the operator provides for the guide.
- **Playlist sources an administrator configures**: added in the web admin
  only. A source has no bound on how many channels it lists; the document
  it reads is bounded in size.

The list below is permanently closed. Working code for any of it does not
change the answer.

- **Recordings.** No DVR: no scheduled recordings, series rules, or saving a
  live stream to a library. The rolling timeshift buffer of a channel someone
  is watching is scratch data the server deletes; it is not a recording.
- **Offline downloads of a live channel.**
- **Provider portal protocols**: Xtream-style APIs, portal and
  MAC-address logins, and anything else that signs in to a provider on the
  viewer's behalf. A playlist source is a document of channels and nothing
  more.
- **`.strm` files and any equivalent shortcut** whose contents are a remote
  media URL for the server to fetch, proxy, redirect to, or transcode. Libraries
  hold files on disk.
- **Channel or tuner sources from a plugin.** The plugin SDK gets no hook for
  them.
- **Source setup in a client.** The Apple, Android, and Roku apps show the
  guide and play channels. They have no screen for adding a tuner, a playlist,
  or guide data, and no field that takes a stream address.
- **Bundled playlists, provider directories, or channel lists.** Silo ships
  with no channels and recommends no source.
- **Guide data or logos fetched through a Silo-operated service.** Each server
  fetches what its operator supplied, directly.
- **Live TV on the Jellyfin-compatible API.** That surface keeps reporting that
  it has none.

### Why

**Recordings would make Silo write to libraries.** Silo only reads media. The
shipped Compose file mounts libraries read-only, and
[Deleting or managing media files](#deleting-or-managing-media-files) explains
why that holds: a server that can write to a library can also destroy it. A
recording is a new media file, so a DVR needs a writable library, a recording
lifecycle, and cleanup rules, all of which that non-goal rules out. An
operator who wants recordings runs a DVR beside Silo and points a library at
its output folder; Silo's scanner picks the files up like any others.

**A server must not become a general remote-stream player.** Each permitted
source is something the operator set up deliberately, in one place: a tuner
they own, or a list an administrator entered, read within a size limit. Portal
protocols, `.strm` shortcuts, plugin sources, and client-side setup each take
that decision away from the operator. They turn "the channels this administrator configured"
into "any stream address anyone supplies". `.strm` is worth naming because its
diff is small: it is the capability without the label.

**The clients stay viewers.** Silo's first-party apps are distributed through
the Apple, Google, and Roku stores. An app that plays what its server's
administrator configured is a media client. An app with a field for a stream
address is a different product, and Silo does not ship it.

### Not available as a plugin either

The plugin runtime is not a way around this list. A plugin that supplied
channels, recorded them, or resolved remote URLs would bring back the same
capability under another name. Not in core, not in a plugin, not in a client.

### What to do instead

Run a DVR, or another media server, beside Silo for recordings and for sources
Silo does not take. Silo does not assume it is the only media software on the
machine.

## Deleting or managing media files

**Out of scope permanently.** Silo is a media server, not a media manager. It reads the files in
a library; it does not delete, move, rename, or reorganize them. This covers, at minimum:

- Deleting a media file or item from disk, through any API, admin option, or client action.
- Moving, renaming, or sorting files into a folder layout.
- Automatic cleanup, such as removing an episode once it has been watched.

### Why

**The library belongs to the operator.** Silo only needs read access to media; the shipped Compose file mounts libraries read-only. A server that can
delete files needs write access to every library, and then one bug, compromised account, or
mistaken tap can destroy media that may not be backed up. Keeping Silo read-only removes that
whole class of failure.

**Other tools already do this well.** Library managers such as Sonarr and Radarr, and the
operator's own file manager or shell, own file layout and cleanup. When they change files, Silo's
scanner picks up the result.

### Not available as a plugin either

A plugin that deletes or moves library files brings back the same write access and the same risk.
Not in core, not in a plugin, not in a client. The Jellyfin compatibility layer reports items as
not deletable for the same reason.

### What to do instead

Manage files with the tools built for it: a library manager, a file manager, or the shell. Silo
reflects the change on its next scan.
