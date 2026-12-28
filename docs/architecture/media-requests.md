# Media requests

Silo provides discovery, title metadata, access checks and library facts. A
[request plugin](request-systems.md) handles every request, including manual
fulfillment. The [Discover layout](request-discover-rows.md) belongs to the
server and survives plugin changes. The `refresh_request_discover_lists` task
updates its list rows under snapshot leases.

## Who can request

The server's requests switch, the account's access policy and the profile's
own block all apply. Household managers can block an individual profile.
A blocked profile loses access to discovery and to watchlist entries outside
the library. This keeps TMDB browsing out of profiles whose library
restrictions cannot be applied to external titles. The profile can still
read its own earlier requests.

Silo resolves limits and auto-approval at the account, group and server
levels. The [permission store](request-systems.md#permissions) applies
per-media-type overrides and records usage for the active plugin.
Concurrent creates share the account lock, so only one can take the last
slot. Declining a request returns its slot. Withdrawing a request keeps
the slot until the window expires.

## Rules

The server resolves a movie or series from TMDB and stores a snapshot in
`request_system_records.title_facts`. Rules can match genre, keyword,
network and company IDs, original language, origin countries, year, rating,
anime, series status and requester. Every condition on a rule must hold.
An inclusion list accepts a match on any listed value and an exclusion list
rejects it. Silo sends matching enabled rules in order. The
[plugin decides what to do with them](request-systems.md#rules).

Anime means Japanese animation (`internal/requests/anime.go`). TMDB's anime
keyword alone misses about one anime series in eight and one film in three, so
a title also counts when TMDB files it as Animation in Japanese or from Japan,
or when an AniDB-based list names it (a series also needs to be in Japanese or
from Japan, since the list includes some Western series and the anime flag can
drive downstream routing and series handling). The list is Kometa's Anime-IDs, matched
on the TVDB series ID (series) or IMDb ID TMDB reports; the "Refresh Anime
List" task (`internal/animeids`) downloads it daily into `anime_ids`, one
server at a time under a lease, keeping the stored copy when a download fails
or looks truncated. The request path only reads the table, and a failed
lookup counts as not listed. AniDB also lists Chinese and Korean animation,
which counts only when TMDB itself tags it anime; an admin routes it with a
genre and language rule instead.

The rating is the US one when the title has one. A title never rated in the
US falls back to its own country's (the first origin country TMDB rated it
in, strictest where it rated it more than once), stored with the country as a
prefix ("JP:PG12") so `access.Normalize` reads its age on that country's
scale; so does a title rated only "NR" in the US. The parental-control path
keeps to the US rating.

## Season requests

A catalog card offers a season only when the active plugin accepts individual
seasons. A plugin that sets `whole_series_only` can still take a whole series
from discovery. A season action carries the catalog season ID for
[validation against the current mapping](../catalog-api.md#upcoming-and-missing-episodes).
The manual plugin lets people select seasons or leave the selection empty for
all regular seasons. The plugin checks completion against the files the
requesting profile can see.

## Following a title

A profile can follow an open movie or series request to hear when the title
is available. Silo stores the link between the request record and the
follower's account and profile in `request_system_follows`. The plugin never
receives the subscriber list. A follow creates no order and uses no request
quota.

The [follow operations](api-contract.md#personal-requests) target the active
plugin. If several open records match the title, Silo prefers the viewer's
own request, then a request they already follow, then the newest one.
A season card limits this choice to requests covering that season. The
requester already receives updates. Other profiles can subscribe to the
[availability notice](notifications.md#request-notifications).

## Watchlist requests

[External watchlist titles](external-watchlist.md#watchlist-requests) can
trigger requests when the server and profile both allow them. The watchlist
entry is saved first. Silo submits a noninteractive create action with
`origin=watchlist` and keeps the entry even if the plugin refuses. The plugin
chooses its defaults. Provider sync skips titles that the profile already
requested from any plugin.

Removing a title queues a watchlist removal event for each plugin with a
matching open request. The plugin decides whether it can withdraw the
request. The manual plugin cancels an open request created through its own
watchlist action for that profile. A direct request stays open.

## Cast on the title detail

The title detail's `cast` holds at most 24 people. A movie's is TMDB's cast in
billing order. A series' is built from TMDB's aggregate credits, which cover
every season: TMDB's plain series credits list only the latest season, which
is empty or nearly so for a long-running series. The people in the most
episodes come first, with billing order breaking ties, and each carries the
character they played for the most episodes. Episode count is used because an
aggregate entry's billing order comes from single seasons, so a guest billed
first in one season would outrank a regular of many years. The cost is that a
lead who misses episodes ranks below a regular who misses none. `order` is the
position in the list, so a client that sorts by it keeps the sequence. A
series whose aggregate credits are empty falls back to the plain credits.

Aggregate credits are a TMDB request of their own
(`/tv/{id}/aggregate_credits`), made only by the title detail and cached like
other TMDB responses. They are not appended to the detail request: a series
with thousands of credits would push that response past the client's 1 MB cap
and fail the whole detail, and the other readers of a TMDB detail (request
creation, rule facts, watchlist titles, the admin rule preview) never show
a cast. Silo finishes checking recommendations first. When the request has
five seconds or less left, Silo uses cached cast or plain credits. The
aggregate request has a 16 MiB cap and times out after five seconds.
If it fails or times out, the server uses plain credits for a minute so
subsequent reads avoid repeating the failed lookup. If all callers cancel, the
next caller can try again immediately.

## Home rows

`requested_by_you` reads the current profile's delivered requests and
`recently_requested` reads delivered requests across accounts. Both use the
active plugin's newest 200 delivered records, resolve movie and series IDs
against the library, and list each title once. The section fetcher applies
the viewer's library access, rating ceiling and row limit. Neither row names
the requester. Both rows are empty while requests are off.
