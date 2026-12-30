# Media requests

A user asks for a movie or series the server does not have, an admin approves it
(or the user's policy approves it automatically), a request-router plugin sends it
to a downstream service such as Sonarr or Radarr, and the request completes when
the media is in the library. The code lives in `internal/requests`; the reconcile
pass is the `reconcile_requests` task in `internal/taskmanager/tasks`, and the
download refresh pass is `refresh_request_downloads` beside it. The Discover
page people request from follows an admin-defined layout; see
[Request Discover rows](request-discover-rows.md), whose list rows the
`refresh_request_discover_lists` task keeps (under snapshot leases, not the
reconcile locks).

## State

A request row carries two fields:

- `status`: `pending → approved → queued → downloading → completed`.
- `outcome`: `active`, or the terminal `declined`, `cancelled`, `failed`.

It also records its `source`: `direct` when someone requested the title, or
`watchlist` when a watchlist add made the request (see
[Watchlist requests](#watchlist-requests)). The source never changes.

Once a request is submitted, it fans out into one `media_request_targets` row per
quality. Each target change recomputes the request's status and outcome in the
same transaction (`aggregateStatus`), so after submission the targets own the
request's state.

## Routing facts

Creating a request reads the title's TMDB detail once, after the cheap refusals
(a movie already in the library, a title already requested). The server's copy of the title and
year replaces the client's, and a snapshot of what routing can match on is
stored with the request as `routing_facts`: TMDB genre, keyword, network and
company IDs, original language, origin countries, year, rating, whether it is
anime, and a series' status. IDs rather than names, because names follow the configured TMDB
language.

Anime means Japanese animation (`internal/requests/anime.go`). TMDB's anime
keyword alone misses about one anime series in eight and one film in three, so
a title also counts when TMDB files it as Animation in Japanese or from Japan,
or when an AniDB-based list names it (a series also needs to be in Japanese or
from Japan, since the list names some Western series and a series' anime flag
can set Sonarr's series type). The list is Kometa's Anime-IDs, matched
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

When TMDB cannot answer, the request is still created from the client's copy,
and the facts stay uncaptured until routing fetches them.

## Routing

Silo, not the router plugin, decides which server each quality tier of a request
goes to (`internal/requests/routing.go`). Routes (`request_routes`) belong to a
media type and hold conditions and a destination per tier: a server plus
overrides for its plugin config (root folder, quality profile, tags, series type,
minimum availability, ...). Conditions match on the request's routing facts and
requester: anime, genre, keyword, original language, origin country, year range,
network, studio, requesting account, content rating ("at most PG"), and, for
series, status. Every
set condition must hold; a list matches any of its values, and each list has an
exclude form that matches when the title has none of them ("original language
is not English"). A title with no rating (US or its own country's) never
matches a rating condition, as a parental ceiling treats it. Ratings compare by
their own minimum ages ("TV-Y7 or lower" does not take TV-PG), and a title TMDB
had not rated yet is asked about again a day later. The rating is captured with
the other facts from the detail TMDB already returns; a request captured before
the rating was gets it at submission, only when a route checks ratings.
A series' status is stored in the catalog's terms (`internal/metadata/showstatus`:
returning, in_production, upcoming, ended, cancelled; TMDB's Pilot is
in_production and Planned is upcoming), never as a continuing/ended pair, so
regrouping the editor's presets cannot change a saved rule. It is read once,
with the request: a show that ends later keeps its route, and a series TMDB
gives no status matches no status list but passes an exclude one. A request
captured before status was gets it at submission, only when a route checks
status, without moving the capture time the rating's recheck runs on; a
series TMDB no longer lists has none. A caller can read facts before taking
the submission claim (a season request's deliverability check), so the
capture and the status keep the first value any API server stored, and the
rating's recheck writes only the rating and its capture time.

Each tier is decided on its own: the first enabled route, in position order,
whose conditions match and that has a destination for the tier wins, and the
media type's fallback route (no conditions) comes last. A route with no
destination for a tier lets that tier fall through; `skip_uhd` stops a matching
title from getting a 4K copy at all, even with `force_dual_quality`, and so
does Everything else with no 4K server: "no 4K copy" means the same on a rule
and on the fallback. Everything else with no HD server makes no HD copy when
the title's 4K copy goes to a server, so a media type whose servers are all
marked 4K gets its 4K versions without a failed HD tier; when the 4K copy goes
nowhere too (a requester without 4K), HD stays undecided and fails, so a
request is never sent nowhere. The admin preview explains a decision route by route: the
conditions each failed and what it did per tier (sent, skipped, passed on, did
not match, came after the tier was decided).

A routed submission calls the plugin once per tier with only the chosen server.
Its config carries the route's overrides and marks it the tier's default in the
Sonarr/Radarr plugin's terms, with the plugin's own anime overlay off, so the
existing plugin follows the route without knowing about routing. Each target
records the route that sent it. A server a route sends to cannot be deleted
until the route stops using it, so deleting a server never silently reroutes
titles. An enabled server with queued or downloading targets cannot be deleted
either, since it can still finish them. A disabled server is never asked about
its targets again, and no plugin reports on a server whose installation is gone
(after [rebinding](#without-a-router), which a delete runs first), so deleting
either one fails its queued and downloading targets and settles their requests
from what is left, leaving them retryable. A server also
cannot be switched to the type the route's media type cannot use
(Sonarr for movies, Radarr for series) or stop taking that media type. A chosen
server that is disabled, not set up (no installation, or no key when its plugin
needs one; see [Without a router](#without-a-router)), of the wrong type
or not taking the media type anyway is an admin-fixable
problem: when nothing has been
sent yet, the submission retries with backoff; a later tier that fails that way
becomes a failed target. Status checks go through the plugin installation that
owns each target's server, and one plugin failing does not discard the statuses
another reported. A media type with no routes keeps the plugin's own routing:
every usable connection is handed over and the plugin picks. Without
`force_dual_quality`, the request asks such a plugin for 4K only when one of
those connections says it takes 4K (a Sonarr/Radarr `is_default_4k`, or the
Seerr plugin's `supports_4k` switch), so a Seerr without 4K does not leave a
failed 4K target beside a finished HD copy. A plugin whose connections carry
none of these keys is still asked for 4K and decides itself.

Admins manage routes through `/api/v2/admin/request-routes` (in the web admin,
Settings › Requests, which also hides the server switches routing now owns).
Each media type
always has its fallback ("Everything else"); until it is saved it has no servers
and routing leaves the media type to the plugin. Saving it requires an HD server,
since a saved fallback moves the media type to Silo's routing. A rule cannot be added before
the fallback has an HD server, because the first rule switches the media type to
Silo's routing and titles no rule matches would otherwise have nowhere to go.
The first Radarr (Sonarr) server added becomes Everything else for movies
(series) in the same transaction, unless another enabled server already takes
that media type (another of the kind, or a Seerr connection) or the new one is
flagged 4K; a migration did the same for installs with exactly one usable
server of a kind, so a single-server setup needs no routing. Deleting the last server of a kind removes that Everything else with
it when no rule routes the media type; otherwise the delete is refused.
Rules must narrow (at least one condition) and must do something (a destination,
or skip 4K), and cannot override the config keys routing sets itself.
Routing facts hold networks for series and studios for movies, so a network
condition on a movie rule or a studio condition on a series rule is refused, as
a status condition on a movie rule is. A saved rule that already has such a
network or studio condition keeps it, and can still be switched, reordered and
edited as long as that condition is unchanged or removed.
A Radarr or Sonarr takes one version only: 4K versions go only to a server
marked 4K (the plugin's `is_4k` switch, or its older `is_default_4k`), HD
versions only to one that is not. Saving a route that breaks this is refused,
and so, under Advanced, is changing a server's 4K switch while a route sends it
the other version. A server of another plugin (Seerr) takes either version.
Changing a server's type or media types while a route sends it a media type it
would no longer take is refused too. A route save and a server save each check
the other again with the server row locked, so two admins saving at once
cannot leave a route pointing at a server that no longer fits.

The migration that introduced routes carried the Sonarr/Radarr plugin's routing
over unchanged: each media type's first usable default and default-4K servers
(by name) became its fallback route, and a default server's anime settings
became an Anime route. Once a media type has routes, the connections' own
default and anime switches no longer decide anything.

A request created before facts were captured, or while TMDB was unreachable, has
them fetched when it is first routed; if TMDB still cannot answer, the
submission retries rather than route on missing facts, unless no enabled route
of its media type has a condition (Everything else alone decides), when it
goes without them. Standard needs only the anime fact, so without TMDB it
routes on the anime flag stored with the request.

### Standard and Advanced

`request_routing` holds the routing mode (`internal/requests/routing_mode.go`).
Advanced routes with the rules above. Standard pauses the rules (they stay
stored and apply again under Advanced) and sends each media type to its one
enabled server that is not marked 4K, and its 4K copies to its one enabled
server marked 4K (the Sonarr/Radarr plugin's `is_4k` switch), with each
server's own settings: Everything else's overrides do not apply. Anime series
(see "Routing facts") go to the same servers with Sonarr's anime series type,
as Seerr sends them. With no server
marked 4K there is no 4K copy, even with `force_dual_quality`; with only a
server marked 4K there is no HD copy, and a requester without 4K gets a failed
HD tier, as under Advanced. A media type
whose server is another plugin (Seerr) keeps that plugin's own routing. Targets
record the route as "Standard".

Standard needs at most one normal and one 4K enabled server per media type,
counting other plugins that take it. When one of them is a plugin that picks
its own server (Seerr), both must be connections of that one plugin: Standard
hands such a plugin the whole request, so a 4K Radarr beside it would never be
used. Switching to Standard is refused
otherwise, and adding or enabling a server that breaks the rule turns Advanced
on in the same transaction, with Everything else given the servers Standard was
using where it has none, so requests keep going where they went. Only Radarr
and Sonarr servers that still take the media type after the save are carried
over; a media type another plugin routed stays with it. When that media type
has no rule and another plugin installation would now also take it, the save
is refused: with no rule, the first connection by name would get its requests.
The admin switches to Advanced and sets Everything else first. Switching to
Advanced by hand carries servers over the same way. Standard lets a server's
4K switch change even while a paused route sends it the other version, since
those routes cannot be edited there; turning Advanced on, either way, first
clears every route destination whose server no longer fits its version, so that
version falls through to Everything else and its carried-over server. Nothing switches back to Standard on its own. Every
server write and mode switch takes one advisory lock first, so a server added
while Standard is being turned on cannot leave Standard on with two servers of
a kind; Standard read with two servers anyway routes with the rules. Under
Standard, Everything else does not keep a server from being deleted (the
reference is cleared); a paused rule still does. The migration put installs on
Advanced when Standard would send a request elsewhere (an enabled rule, two
servers of a kind, or an Everything else with overrides, a 4K server, an HD
server other than the media type's one Radarr or Sonarr, or no 4K server while
one marked 4K exists) and everyone else on Standard.

## Transitions are guarded

Every status or outcome write made by an admin, a user, or the reconcile pass
names the states it may start from (`StateGuard`), and the store applies it with
a single `UPDATE … WHERE status = ANY(…) AND outcome = ANY(…)`. A write whose row
has already moved fails with `ErrInvalidState`. Two admins approving at once, or
an approval racing a decline, therefore apply exactly one transition. Services
never check the state in Go and then write it unconditionally. The exception is
the target aggregate: a target change always recomputes the request's status from
its targets, because after submission the targets are the source of truth.

Decline and cancel apply to requests nothing has been sent for: `pending` ones,
and `approved` ones with no live submission lease and no target other than a
failed one (waiting for the library, or backing off after a failed send). Once a
submission is in flight or any other target exists, the request stays in the
pipeline until it completes or fails,
because withdrawing it could leave the downstream service's state diverged from
Silo's. Retry reopens a `failed` request to `approved` + `active` in one guarded
write. When the request had delivered one quality, it keeps that target and
resends only the failed tiers. The library never completes such a retry: the
title is present because of the delivered copy, which says nothing about the
tiers being resent. Only the resend or its final failure ends the retry.

Remove (`removeFailedRequest`, `DELETE /api/v2/requests/{id}`) deletes a
`failed` request for its owner or an admin, with its targets, events and
follows. It is the only way a requester clears a failure that a retry cannot
fix, such as a title TMDB removed. The guard is on the `DELETE` itself: the row
must still be `failed` and must have no `completed` target. A request that
delivered one quality before failing keeps its failure for an admin to retry,
as it does for library completion. A retry or library completion that commits
first makes the delete answer 409.
Nothing is sent downstream, because a failed request has nothing in flight.
Removing gives up two things a kept failure would get: library completion of
recent failures (see [Reconcile](#reconcile)) and handing its follows to the
title's next request. Followers lose their follow, as they do on decline or
cancel. It answers 204 with no body. Clients detect it with
`remove_failed_supported` on `getRequestStatus`.

## Submission is claimed

Approval commits before anything is sent. The submission itself runs only for
the caller that claims it: `ClaimSubmission` sets `submit_lease_until` and counts
the attempt, and succeeds only while the request is `approved` and `active`, no
lease is live, and its `next_submit_at` backoff has passed. Admin approval, auto-approval and the
reconcile pass on every server all go through the claim, so a request is never
submitted twice at once. The claim is a lease: if the claiming server dies
mid-call, the reconcile pass picks the request up after the lease.

A failed attempt keeps the approval. It records `last_error`, releases the lease,
schedules the next attempt in `next_submit_at` (5 minutes, doubling to an hour),
and answers the caller with
the approved request rather than an error. Only the attempt holding the current
lease can do this: one that outlived its lease while another server claimed the
request leaves the newer claim alone. After `maxSubmitAttempts` the request
is marked `failed` for an admin to retry, under the same lease check.

A successful attempt records its targets under that check too, in one
transaction with the status they imply. An attempt that outlived its lease while
the request was withdrawn, completed from the library, or claimed again drops
its result and leaves the request as it finds it. The router call itself carries
no idempotency key, so a service the stale call reached may still hold the title.

A submission converges the request's targets to the qualities it currently
wants. A failed target for a quality it no longer wants is deleted, but only
when that quality set was resolved without error. A failed entitlement lookup
or a connection skipped for a missing key makes the set look smaller than it
is, so in either case every failed target is kept for an admin to see. A
failed target for a quality being resent stays until the attempt records its
result, which replaces it in the same transaction, so a resend that errors
keeps the failure through the backoff. If nothing is left to send, the
remaining targets decide the status.

## Season requests

A series request names the seasons it wants (`seasons`). Season numbers start
at 1: a request naming season 0 (specials) or a negative number is refused with
`validation_failed`, never read as naming none. When the requester names none, the server asks for every aired regular season (TMDB's seasons that
have started airing, specials excluded) that is not complete in the library.
Requests from before season requests, including every request made through
the retired `/api/v1` routes, have no seasons:
they mean the whole series and keep the old rule that any episode in the
library fulfills them. A series with no aired season yet, and not in the
library, is requested whole unless the requester names seasons.

The request sent to a router plugin names the same seasons
(`RequestDescriptor.seasons`, empty for the whole series). A plugin whose
manifest declares `request_router.supports_seasons` acquires only those
seasons: it adds them to a series its download server already tracks and
leaves the other seasons alone, and a repeated request converges. Any other
plugin, including every one built before the flag existed, ignores the seasons
and takes the whole series. The host reads the flag from the capability
metadata stored at install, so checking it never launches the plugin.

Season numbers are TMDB's, and download services number some series
differently (often anime: one 24-episode TMDB season can be two 12-episode
seasons on Sonarr). So the request also carries each requested season's TMDB
first air date and episode count (`RequestDescriptor.season_details`), stored
with the request when it is made (`media_requests.season_details`). A plugin
matches the season as the first `episode_count` regular episodes, in airing
order, that its service lists as airing on or after `first_air_date`. When
fewer match, it uses the ones it finds; it falls back to the season number
when the detail has no date or count, or when no episode matches. A season
TMDB lists without an air date yet goes with neither. A request without
routing facts (made while TMDB was unreachable, or before the facts were
kept) gets its details when a routed submission reads TMDB for the facts.
Other requests made before the details were kept carry none and are matched
by number.

A series in the library can be requested for the seasons it lacks (aired and
incomplete, or not aired yet) when no download server takes series, in which
case the library fulfills the request, or when every enabled download server
that takes series is bound to a plugin that declares `supports_seasons`. A
server on any other plugin would add the whole series again: refused by a
server that has it, every season downloaded by one that does not. So with such
a server, a series in the library stays `already_available`, as before season
requests. `missing_seasons_requestable` on the feature status reports the same
answer. Only the series detail applies this: search, discover and
recommendation cards report any series in the library as available.

Submission applies the rule per request. A season request for a series outside
the library goes to its server as usual. One for a series in the library goes
only where the servers chosen for it take seasons: without routing rules every
series server, with rules the servers the rules choose for the title, or every
server a series rule sends to while TMDB cannot supply its routing facts.
Otherwise it waits for the library, as when it was made before a server that
cannot take seasons was set up. One whose seasons are already complete in the
library when it is approved is not sent; the reconcile pass completes it. If routing facts read after the submission
claim choose a server that cannot, that tier is not sent and the attempt fails
with a message naming the server.

A Retry of a season request that delivered one quality skips both checks. The
library holds the delivered copy, so its seasons say nothing about the tier
that failed. The request is claimed and resends only its failed tiers, and only
the servers those tiers go to must take seasons.

A season is complete when every aired episode of it has a file in an enabled
library, judged by the library's own provider metadata, so no external service
is involved. An episode has a file when one is linked to it
(`episode_libraries`) or when a multi-episode file of its season spans it (the
file links to its first episode only). Only aired episodes count toward an aired
one, so an episode present ahead of its air date cannot stand in for a missing
one. A season whose episodes have no air dates yet counts as complete once any
episode of it is present.

A season request is fulfilled, completed by the reconcile pass and notified,
when every requested season is complete; while only some are, its state is
`partially_available`. A router plugin's report that a target is done does not
complete a season request by itself: a plugin may answer for the whole series
(Seerr's AVAILABLE does), so the target keeps its status, with the plugin's raw
status recorded, until every requested season is complete. A series the
library does not have, or a library that cannot report seasons, keeps it open.
Once a request is completed, a season also counts when any episode of it is
present: an episode the server cannot find would otherwise hold its
notification open for good. A season with no episode in the library never
counts, since it may not have aired yet. A library whose metadata provider
numbers seasons differently from TMDB (absolute or TVDB order), or an aired
episode the download server never finds, therefore keeps a season request in
progress, and no other request for the title can be made while it is open. A
completed request can still wait on its seasons for its notification; the
fulfilled-notification pass stamps each request it checks without notifying,
so such requests rotate behind newer ones rather than starve them.

The series detail lists each regular season with its availability (`missing`,
`partial`, `available`) and whether the active request covers it. A title still
has at most one open request: a second profile that wants the same series while
a request is open follows it.

## Requester options

A router plugin can let the requester, or the admin who approves, choose some
of a download server's settings for one request, such as a quality profile or
a root folder (`internal/requests/requester_options.go`). The plugin lists the
config fields in its manifest (`request_router.requester_options`): each names
a select field of its admin form, optionally a media type, a label, and a
second select in the same form in which an admin says per server who chooses:
`admin` (nobody; the saved value applies), `requester`, or `approver`. Because
it is a select, a routing rule can override it. The host reads the list from the
capability metadata stored at install, without launching the plugin. Whether a
server offers an option is the host's decision from that list and the server's
saved config; the plugin's RPCs are unchanged.

`listRequestOptions` (`GET /api/v2/requests/options/{media_type}/{tmdb_id}`)
answers what the viewer may choose for a title. The host names the one server
the title would go to: the single usable connection when the media type has no
routes, otherwise the server routing sends the title's HD copy to (its 4K copy
when it gets no HD one), with that route's overrides applied. It then asks the
plugin's `ListConfigOptions` for that server and returns the offered fields
with their choices. It returns no options when no single server can be named
(several connections without routes, or rules that need TMDB facts it could not
read), when the server offers none, and when the plugin call fails, since a
title can always be requested without a pick. The call reaches the download
server, so clients make it when the requester opens the request control, never
per card.

`createRequest` takes the picks as `options` (option key to value). The host
lists the offer again and refuses the request with `validation_failed` on
`options` unless every key is offered and every value is one of its choices; it
also refuses when the choices cannot be read. This check is the authority: a
pick reaches the download server as a setting, so only a value the plugin
listed for that server passes, and a plugin cannot offer a config key routing
sets itself. The picks are stored on the request (`requester_choices`) with the
labels they were offered under and the server they were offered on.

Each list comes with an `offer`: a digest of the server and of every option's
key, label and choices. A client sends it back as `options_offer` with the
picks. When it is missing, or is not the offer the title has now, the picks
are refused the same way. Routing can move a title to another server, and a
server can change its lists, while a dialog is open; the same value can then
name another choice, and checking the value alone would let it through.
`listAdminRequestOptions` and `adminApproveRequest` use the same pair.

An option's `default` is the value a form preselects. It is the server's own
setting when that is one of the choices, and the first choice otherwise (a
saved profile that was since deleted, say). A client therefore sends the
selected value of every option it showed, the default included, so what the
requester saw is what applies. A pick that is the server's own setting is not
stored: that setting applies anyway, and it keeps following the server.
Listing the options runs the same access check as creating a request, so an
account that may not request cannot read the choices.

At submission the picks are set in that server's config, over the server's own
values and the route's overrides, and the plugin reads its config as always.
They apply only to the server they were offered on, and only while that server
still offers the option: picks for another server (routing changed since), or
for an option the server no longer leaves to whoever picked, are left out and the server's own
settings apply. A value is an id or a path of one server and may name
something else on another. The plugin checks the value again when it submits.

A request shows its picks as `options`, to the requester and to admins. They
are the plugin's own words (a profile name, a folder path), which the
requester already saw when choosing. `GET /requests/status` advertises
`request_options_supported`. v1 does not carry options. Requests made from the
watchlist, from a result card, or by a client that does not know options carry
none.

An admin approving a pending request chooses the options the server leaves to
the approver, and may change those it leaves to requesters.
`GET /admin/requests/{id}/options` (`listAdminRequestOptions`) lists both for
the server the request would go to, each defaulting to the requester's pick
when there is one. `adminApproveRequest` takes the admin's picks as `options`
and checks them the same way; a pick replaces the requester's for that option
and is stored as the admin's, also when it is the requester's own value, so
a confirmed pick still applies after the server moves that option from
requesters to the approver. The picks are stored in the same guarded update that approves
the request, so when two admins approve at once the one whose approval wins is
the one whose picks apply. A request that is approved automatically, or
with several others at once, gets no approver pick, so an option left to the
approver keeps the server's saved value there.

## Following a title

A profile that finds a title someone else already requested can follow it
instead of requesting it again (`PUT`/`DELETE
/api/v2/requests/follows/{media_type}/{tmdb_id}`). Following needs the same
access as requesting: requests enabled, the account allowed to request and not
blocked by its request limit, the profile not blocked from requests, and the
title within the profile's rating ceiling. It is refused for a title with no open request (request it instead);
the insert itself checks for the open request and holds a share lock on its
row until the follow commits, so a follow cannot land just after the request
was declined, cancelled or completed, and miss that transition's follow
cleanup.

A follow belongs to a profile and the request that was open when it was made
(`media_request_follows`, keyed by account, profile id and request, since
profile ids repeat across accounts). A series can have completed requests still
waiting for the library beside a newer open request for other seasons; each
request's notification goes to its own follows, and a profile can follow each
of them. Unfollowing a title removes the profile's follows on all of them. A follow
survives its request failing: the title's next request takes over the follows
of a failed request, or one its requester replaced. Declining or cancelling a
request clears its follows: the title is no longer on its way, and the follower
can request it themselves. The requesting profile never needs a follow: the
fulfilled notification always reaches it. When a request's fulfilled
notification goes out, it is also sent to the request's followers, marked
`follower` so its wording does not say "your request", and those follows are
then cleared. A dispatch failure leaves the follows for the retry; each
recipient's delivery is deduplicated, so a retry tells only those not yet told.
The server-channel announcement has no such guard, so it goes out once, after
the request is stamped as notified, from the pass whose stamp took.

Request state carries `following` (the viewer requested or follows the title)
and `requested_by_viewer` (the viewing profile made the request, so there is
nothing to follow); `GET /requests/status` advertises `follow_supported`.

## Watchlist requests

Adding a movie or series the library doesn't have to a watchlist
([External watchlist titles](external-watchlist.md)) can also request it, so the
fulfilled notification tells the profile when it arrives (without a request,
the watchlist arrival notice does; see
[Notifications](notifications.md#watchlist-arrivals)). This happens only
when requests are on, the server's `request_settings.watchlist_requests` is on
(default on), the profile's `requests.watchlist_auto_request` setting is on
(default on), and the account may request (`RequestCapabilityAllowed`). A
profile setting that cannot be read counts as off. `WatchlistRequestsEnabled`
answers that question, and `GET /requests/status` reports it as
`watchlist_requests`.

`RequestFromWatchlist` runs after the watchlist entry is saved:

- No open request for the title: it creates one as the viewer, with
  `source = 'watchlist'`, through the normal `CreateRequest`, so limits,
  auto-approve, routing and the default seasons of a series all apply.
- Another profile's open request: it follows that request. An
  `ErrAlreadyRequested` race re-reads the open request and follows it.
- The viewer's own open request: nothing.

A refused request (request limit, blocked account, requests off for the
account, title already available) is logged, and the returned state reports it
with `requestable: false` and the reason. The call never fails because of it,
so the entry stays on the watchlist. Repeating the add is a no-op once the
request or follow exists.

Removing the title from the watchlist calls `WithdrawWatchlistRequest`. It
cancels the viewer's open request only when that request's source is
`watchlist` and nothing has been sent for it yet (`guardWithdrawable`, pending,
or approved with no target sent, checked under the row lock), with the outcome
reason "Removed from the watchlist". It then removes the profile's follows on
the title. A request someone made directly, or one already sent to a download
server, is left alone.

`WatchlistRequestStates` gives the watchlist page each title's request state
from the stored IDs, without a TMDB call, and the download progress of the
page's titles from one read of their targets.

## Without a router

Requests do not need Sonarr, Radarr or any other router plugin. When no
enabled router connection serves the request's media type, approval (by an
admin or by the requester's auto-approve policy) leaves the request `approved`,
and the reconcile pass completes it once the title is in the library. A
connection that exists but cannot be used (no API key, not bound to a plugin
installation) is a setup problem instead: the submission retries with backoff
and records the reason in `last_error`, so fixing the connection lets the
request through.
A connection records the plugin it belongs to in `plugin_id`, which a database
trigger sets from the installation the row names whenever that changes.
Uninstalling a plugin and installing it again gives it a new installation id,
so a retryable plugin lifecycle hook, also run at startup, moves each
connection whose installation is gone to the current installation of its own
plugin. It never moves a connection, or its API key, to another plugin that
offers the same capability. A connection with no recorded plugin stays unbound
until an admin deletes it.
A Retry of a request that delivered one quality is handled the same way, since
the library cannot complete it. With no router to resend the failed tier, it
backs off with the reason and then fails again.

A connection needs an API key unless its plugin declares
`request_router.api_key_optional` in its manifest. The host reads the
declaration from the capability metadata stored when the plugin was installed
or updated, without launching the plugin, and only for a connection without a
key. Such a connection is routed, status-checked and probed like any other,
with an empty key. A connection whose declaration cannot be read is skipped
like one without a key; when no other connection can take the request, the
submission retries with the read error. The v2 plugin installation view
carries the same stored declaration, with `request_router.base_url_optional`,
so the admin form saves a server without a key or URL only when routing will
use it; the host itself never requires a URL. A saved key still has to be
typed again when the server's URL changes to another address; a server saved
without a key has none to protect, so its URL can change without one. The save
checks this again under the row lock, so a key saved, or an address changed,
by another admin in the meantime is never paired with a different address. A
connection test of a saved server that leaves the URL out tests its saved
address. A blank URL in a test stands for the saved address too, unless the
plugin declares `base_url_optional`; then it is tested blank, so an admin can
clear it. A save validates and stores the URL it is given, blank included.
Clearing it counts as changing the address: a saved key has to be typed again,
and the test goes without it.

The library also completes requests that never reached a router: a `pending`
request whose title appears needs no approval any more, and a `failed` request
whose title appears is complete, unless it failed after delivering one quality,
in which case the failure stays for an admin to retry. Both go through the same
guarded write as any other completion, and the requester is notified.

## Reconcile

Every five minutes the reconcile pass submits approved requests, asks the router
for target status, and completes open and failed requests whose media is present
in the library.
Completing from the library skips an approved request while its submission lease
is live, so it cannot race a router call that is creating targets. It also
skips an approved request with a `completed` target, which is a Retry
resending its failed tiers, and the pass submits that request instead.
Every API process runs the task manager, so an advisory lock lets one server run
each pass. A pass has two rotations. In-flight requests (`approved`, `queued`,
`downloading`) get router calls. Requests only the library can complete
(`pending`, and `failed` in the last 30 days) get a presence check and nothing
else, so a backlog of them cannot slow the router polling. Each rotation takes
candidates in `last_reconciled_at` order, stamps each one when checked, even if
it errors, and looks presence up in one batch per media type. The 30-day bound
keeps an upgrade from completing, and notifying, a backlog of old failures.

Before it checks a `queued` or `downloading` request, the pass deletes failed
targets for qualities the request no longer wants, such as a failed 4K target
after 4K was turned off. The wanted set comes from the same code as a
submission's, with the same rule that an uncertain set keeps every failed target
(see [Submission is claimed](#submission-is-claimed)). Otherwise the request
would fail once its other targets completed. The settings, servers and routes are
read again just before a delete, so a pass that started before 4K was turned back
on keeps the target, and only targets the pass read are deleted, never one a Retry
recorded meanwhile. Unlike a submission, the pass also keeps a failed target
while a server for its quality is only disabled or has no installation, unless
Advanced routes decide, and it always keeps one that failed because its server
was deleted, so both can still be retried. A request that has already failed is
left for a Retry. Turning 4K back on does not restore a deleted target.

An in-flight request whose media is in the library still completes through its
targets, so a download under way is not orphaned. The stalled-target backstop
covers a router that never reports completion: once presence confirms the
media, it completes a target with `external_status` `presence_confirmed` when
the target has gone without a status change for 24 hours while `queued`, or
72 hours while `downloading`. Seerr, for one, can leave a movie in PROCESSING
for good after the file is imported. Because presence matches the title only,
a `downloading` target is kept while it has download progress on record (only a
plugin that reports progress keeps any, and an unanswered check clears it), on a
whole-series request, and on a request that also has a target at another
quality, unless that target failed or was itself completed by presence. As
everywhere else, a season request counts as present only once every requested
season is complete.

A second task, `refresh_request_downloads`, runs every minute between reconcile
passes (see [Download progress](#download-progress)). It asks only about
targets in `downloading` that already have download progress and whose plugin
declares `reports_download_progress`, and applies what the plugin answers
through the same code as reconcile: status transitions and download progress.
It submits nothing, checks no library presence and sends no notification; those
stay with the reconcile pass. `queued` targets stay on the five-minute cadence
on purpose: a requested but unreleased movie can sit `queued` for months, and
polling it every minute would multiply calls to the download server for
nothing. A scheduled run is skipped, without a task history entry, while no
downloading target has progress.

Two advisory locks keep the passes apart. The reconcile lock lets one server
run each reconcile pass; the others skip. The request target write lock keeps
the two passes from writing the same target at once. A reconcile pass takes it
after its own lock, on the same database session so the pass keeps the rest of
the connection pool for its own work, and waits up to two minutes for a
refresh pass that holds it, so a refresh never makes a reconcile pass skip; a
wait that runs out fails the pass. A refresh pass only tries the write lock, so it runs on one server at
a time and skips while a reconcile pass runs anywhere in the cluster. A refresh
pass also stops after 90 seconds, cutting the plugin call in flight and leaving
the requests it has not reached for the next pass, so it always ends inside the
reconcile pass's wait, even while a download server stops answering and every
call to it runs to the router's 60-second deadline.

## Download progress

While a target downloads, its router plugin can report how far along it is in
`CheckStatus` (`TargetStatus.progress`): a phase, the size and bytes left summed
over the target's distinct downloads (a season pack counts once), the latest
estimated completion, and the number of downloads. A plugin declares that it
does with `request_router.reports_download_progress` in its manifest, which the
host reads from the stored capability metadata without launching the plugin.
The host keeps progress only from a declaring plugin; any other plugin has none
and keeps the five-minute cadence.

The phase is `queued`, `downloading`, `paused`, `stalled`, `importing` or
`import_blocked`. The host reads an unknown or empty phase as `downloading`,
and a report with neither a phase nor a size as none. The set is open: clients
must render an unknown phase like `downloading`, without a percentage. When
several downloads or targets are combined, the phase follows
`import_blocked` > `stalled` > `downloading` > `importing` > `paused` >
`queued`, so a download that needs attention shows, and otherwise
`downloading` wins while anything still downloads.

Progress lives on the target row (`download_*` columns on
`media_request_targets`), so any node serves the latest value and a node dying
loses nothing. `download_updated_at` records when the server last heard from
the plugin. A progress write touches only those columns, and only while the
target is `queued` or `downloading`, so a late report cannot give a finished
target progress again. It does not move the target's `updated_at`, which dates
status changes for the stalled-target backstop, recompute the request's status,
or add to its history. When the server's own state moves without changing the
target's status (an import that stalls), the pass records the new raw
`external_status` the same way, so the raw status and the progress shown
beside it agree. Progress is cleared when a target completes or fails,
and when the plugin stops reporting any for a live target (the download left
the queue). A pass writes nothing for a target that has no progress and
reports none. A target with progress that a pass asks about without getting
its status back (the plugin skipped a server that errored or no longer has the
title, or the call failed) keeps its progress, since one missed answer is
usually a blip, until the last report is 15 minutes old; the next unanswered
pass then clears it, so a frozen figure stops showing and clients stop polling
for it.

The reconcile pass records a download's first progress, so progress appears
within one reconcile pass of a download starting. From then on the refresh
task refreshes it every minute, taking requests by their downloading target
with progress asked about longest ago (`download_checked_at`), at most 200 a
minute. A target counts as asked about whether or not its server answered, so
one that stops answering takes its turn and moves to the back instead of
heading every batch. A target leaves the refresh task as soon as its progress
clears. A downloading target without progress stays with the reconcile pass
however long it waits: a plugin can report a title downloading with nothing in
its download queue for it (Seerr keeps media at Processing until a release
arrives), and such targets must not crowd out the ones that are downloading.
The refresh task also clears, without a call, the progress of a target whose
server is gone, disabled or unusable, or whose plugin no longer declares
progress, since nothing will refresh it.

The v2 API carries `download` on each request target, on the request itself,
and on the title detail's request state. The request's figure combines its live
targets (1080p and 4K together): bytes and downloads summed, the phase by the
order above, the latest estimate, and the oldest report's time, so a client
that hides figures older than about ten minutes hides a partly stale one too.
Its size is unknown while any live target's is, including a live target that
has reported no progress yet. `percent` is
`floor((total - left) * 100 / total)`, and the byte counts and percent are
absent while the size is unknown. Only the title detail
(`GET /api/v2/requests/detail/{media_type}/{tmdb_id}`) fills the request
state's `download`, with one targets query for an active request that is queued
or downloading; search and discovery do not load targets per result. It
carries no requester identity, so anyone who can see the title's request state
sees it. `GET /api/v2/requests/status` advertises
`download_progress_supported`. Release names,
indexers, download clients, paths and queue messages never reach a client.
Clients poll every 30 seconds while anything they show has `download`, and stop
polling otherwise. The TMDB client keeps a title's detail for two minutes, so
title pages polling a download share one TMDB fetch per server however many are
open.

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
creation, routing facts, watchlist titles, the admin route preview) never show
a cast. Silo finishes checking recommendations first. When the request has
five seconds or less left, Silo uses cached cast or plain credits. The
aggregate request has a 16 MiB cap and times out after five seconds.
If it fails or times out, the server uses plain credits for a minute so
download polls avoid repeating the failed lookup. If all callers cancel, the
next caller can try again immediately.

## Re-requesting a failed title

Creating a request deletes the requester's own failed requests for the same
title inside the insert transaction, so the re-request replaces them. The quota
is checked only there, under the requester's advisory lock, and no failed
request counts against it (see [Who can request](#who-can-request)). Other
accounts' failed requests are left alone as those users' history. Retrying one
of them after someone else has requested the title answers
`ErrAlreadyRequested`, since only one active request per title may exist.

## What a requester sees

The v2 request operations a profile calls (`createRequest`, `listMyRequests`,
`getRequest` and `cancelRequest`) give a viewer who is not an admin the request
without its download server details: the request's `integration_kind`,
`external_id`, `external_status` and `last_error`, and each target's
`integration_id`, `integration_kind`, `instance_name`, `external_id`,
`external_status`, `route_name` and `last_error`. These name the admin's
download servers and routing rules and carry the servers' raw statuses and
errors, none of which a requester can act on. The request's `last_error` is
written for the admin who fixes the submission: it can name a server or a
routing rule, or pass on a plugin's own error text. A requester still sees the
request's state and `outcome_reason`, and each target's quality, status and
`download`. An admin sees every field, on those operations and on the
`/api/v2/admin/requests` operations, except that an API key with scopes (the
`admin:monitor:read` monitoring scope) reads the admin request list without
any `last_error`, target `instance_name` or target `route_name`, and the
request events without their `message`.

On these profile routes, "admin" means the acting admin
(`apimw.ActingAdmin`, see [api-contract.md](api-contract.md)): an admin account
acting through its primary profile, an admin API key, or an admin login session
with no profile while no profile on the account has a PIN or an access limit, the
same decision the admin request queue's gate makes. Only the acting admin reads, cancels or removes another
account's request, gets another account's `request_id` in request state, or
cancels or removes while requests are turned off. Any other profile on an admin's account,
such as a child profile, is a requester like any other: it reads, cancels and
removes its own account's requests, including ones its household's other profiles made.

## Home rows

Two Home row kinds list requested titles that are in the library:
`requested_by_you` (the viewing profile's own requests, account and profile
both matching) and `recently_requested` (every account's). Both read the newest
200 active requests that can be available (completed ones, and season requests
past pending, so a backlog of pending requests can't push titles out), newest
first, keep those whose state is `available` (the
same `Request.State` the request pages show, so a season request counts once
its seasons are in), and list each title once
(`Service.AvailableRequestedContentIDs`). The section fetcher then applies the
viewer's library access, rating ceiling and the row's limit, so a title the
viewer cannot open never shows, and the row never names who asked. Neither row
uses the shared section cache. The read never writes: a match by TVDB or IMDb
ID leaves the TMDB ID backfill to the request pages and the reconcile pass.
While requests are off, both rows are empty and the Add row gallery leaves
them out.

## Admin queue

The admin queue groups requests by what an admin does next, from status and
outcome alone so the database can filter and count them: needs approval
(pending), in progress (approved, queued or downloading), failed, and done
(completed, or closed by a decline or cancellation). An admin can retry a
failed request or close it, which moves it to done. A closed request stays closed: a target that
reports later updates only itself. A request's
history is its `media_request_events` rows. Target updates record the
request's status or outcome only when it changes, so neither a reconcile pass
nor a second target repeats an entry. The queue shows a request with source
`watchlist` as "via watchlist".

A request keeps `poster_path` and `backdrop_path` only as TMDB image paths
(one file name under the root, such as `/abc.jpg`). Create drops a value in any
other shape, and the TMDB detail read fills it. Admin request reads add
`poster_url`, a stable path to `getAdminRequestPoster`, which serves the TMDB
poster through the server so a monitoring tool never loads TMDB itself. It reads
the stored row only, so it answers while requests are turned off. See
[admin request posters](../images-api.md#admin-request-posters).

## Who can request

Whether an account may request, whether its requests need approval, and how
many it may make resolve in layers: the account's own settings, then its
access group's (`request_group_limits`), then the server-wide request
settings. A layer set to inherit defers to the next. Admin accounts skip
their group and are never capped by a quota from any layer, so their usage is
not counted; approval and blocking still apply to them. An account is blocked
in one of two places only: requests turned off server-wide, or the requests
switch on the account or its access group (`requests_allowed`). The older
`blocked` limit and approval modes on an account are still honored when an API
client writes them, but the migration that added group limits moved existing
ones onto the account's switch and no editor offers them.

A household manager can also block one profile from requests while the account
and its other profiles keep them (`requests_allowed` on the v2 profile, stored
as `user_profiles.requests_blocked` so existing profiles stay allowed). The
block layers on the account's switch: a request is allowed only when both
allow it. It also closes request discovery (search, the discover rails, title
detail, and the studio, network and genre browse), because discovery browses
TMDB and the library's parental controls reach it only as a US certification
filter, and the advisory-age limit not at all. An account denied requests keeps
discovery, as before; clients hide the feature on the capability's `allowed`.
For a blocked profile `getRequestStatus` reports `allowed: false` and
`watchlist_titles_supported: false`: the watchlist's titles outside the library
come from TMDB, so their operations answer 403 like discovery, and its
watchlist adds request nothing. The onboarding tour leaves out its requests
step, as it does for a child profile. It can still list, read and cancel the
requests it made before the block, and only those: `listMyRequests` leaves
out the account's other profiles' requests before paging, and `getRequest`
and cancel answer 403 for them, because their titles come from TMDB too. Like the other profile
access fields, only the household manager can change it, and changing it bumps
the account's access policy revision.

The quota counts the requests an account made in the window, except those
declined or failed: those give their slot back. A cancelled request keeps
counting, or requesting and cancelling could repeat without limit. The one
exception is a failed request an admin closes from the queue: it keeps its
submission error and the slot its failure returned. Every other cancel clears
`last_error`, so withdrawing a request that is backing off after a failed
attempt still counts. The store
checks the quota under the requester's advisory lock, so concurrent creates
cannot both take the last slot.
