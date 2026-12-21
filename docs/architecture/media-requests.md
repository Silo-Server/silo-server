# Media requests

A user asks for a missing movie, series, season or version, an admin approves it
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

Each order has its own `media_request_targets` row. Legacy targets are unique
by quality within a request. Planned orders have a stable operation key and
may share the same quality or leave it unspecified. Each target change recomputes the request's status and outcome in the
same transaction (`aggregateStatus`), so after submission the targets own the
request's state.

### Planned orders in v2

The admin route preview can return `jobs`. Each entry names a destination,
an optional route, a public variant and the exact quality when known. Clients
that receive jobs display them in order in place of the older tier summary.
Preview creates no targets. After submission, use target IDs for identity.
`quality` can represent 1080p and 2160p. Other orders return an empty
string here, including orders with an exact height outside those two values.

For a planned target, the optional `dispatch` field reports submission progress
to unscoped administrators. A lost acknowledgement leaves the outcome
uncertain. Reconcile that order before attempting another send. Provider
completion and local verification are separate steps. Neither the operation
key nor the frozen execution settings are part of the v2 response.

When `order_recovery` is available, an unscoped administrator can POST to
`/api/v2/admin/requests/{id}/targets/{target_id}/recheck` for a status lookup.
Once a send has gone two minutes without an acknowledgement, a reconciliation
pass or manual check can mark it uncertain and record `order_unconfirmed`.
Recovery looks up the original order without sending it again.
After checking the original provider, the administrator can POST
to the sibling `confirm-rejection` endpoint with `confirm_not_accepted: true`
and the current `attempt`. Only an uncertain order can be rejected this way.
Both operations are audited. Sending another order requires a separate retry.

An accepted order on a disabled connection or an uninstalled provider can
block removal of the connection. The local `request-plans retire-order`
command requires the original connection ID, request ID, target ID and
attempt number. With `-confirm-stopped` the operator attests that external
work has definitively stopped. An outage alone cannot establish this.
The transaction checks the original destination and accepted attempt,
records an `order_retired` audit event and retains the external reference
and attempt history. It marks that target failed without contacting the
provider. The usual retry checks still prevent switching owners.

The `plan_movies` and `plan_series` flags in `GET /api/v2/admin/request-routing`
indicate which media types support ordered actions. For an enabled type, a
rule can replace its HD and UHD destinations with `actions`. Each action
names a slot and either skips it or chooses a connection, variant, required
flag and optional settings. The first matching action decides each slot.
A missing slot falls through to later rules. A fallback needs at least one
required order. Send the entire list on edits, including enable and disable
operations. Omitting it on a rule with actions is a conflict. An explicit
empty list restores the legacy destinations supplied in the same edit.

### Provider results

A revision 1 request provider can declare `results.v1`. Silo sends the
evidence it can check to that provider. Today the catalog supports an exact
height or a maximum height, plus an audio language. All requested facts must
match one present file. A missing resolution cannot prove a height limit.
An empty requirement accepts any playable copy, including a 2160p file.
The server rejects offers that depend on evidence it cannot verify.

Before approval, Silo saves the plugin, capability, result ID and file
requirements for each required result in `requester_choices`. This also
applies to automatic routing. If discovery fails, the server cannot infer
the missing requirements. The requester can try again when the provider
recovers. The server checks the saved requirements against the current
offer and the jobs returned by the planner. Only variants marked
`requestable` can be chosen independently through the version picker.

Each order keeps the provider's original recovery binding. A direct
submission can report `no_write` when the provider can rule out an
upstream write for the entire operation key. Automatic retries keep that
key. An ambiguous reply requires a status lookup. If an administrator
retries a rejected or failed result, Silo archives its previous operation
and gives the new submission a fresh key. Late replies for the previous
operation cannot change the new one.
The server checks access again before each send. It can still check the
status of accepted work after the requester loses access.

Required copies must be present together. For example, when a scan replaces
a Japanese track with a French track, a request for both stays queued.
Reconciliation checks previously verified copies in the same catalog
snapshot. If an accepted copy disappears, its original reference remains
available for status checks.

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

Standard pauses saved rules. A single provider can choose its own default
and describe the results a viewer may request. The provider declares the
media types it serves. Its connection settings are private. A setting
named `service_kind` or `is_4k` on an unrelated provider has no effect
on the Standard layout, eligibility or creation of fallback routes.

The compatibility adapter recognizes the original Arr and Seerr plugins
by their installed plugin and capability IDs. Older Arr connections can
still designate a server for each quality tier. The older Standard series
route passes anime numbering while keeping the connection's regular
profile and folder. A provider that negotiates results receives the anime
classification and applies its own defaults. Older Seerr connections
retain their declared support for a second copy. An imported route that
requires an unsupported destination must be corrected before activation.

Standard requires an unambiguous destination for each media type and
legacy tier. Connections that delegate routing must belong to one
installation and capability. Adding a server that would change who owns
a delegated request requires explicit routing first. Switching to Advanced
resumes saved rules, removes invalid legacy tier references and carries
forward applicable defaults into empty fallback destinations. A saved
action list takes precedence over a synthesized fallback. Server writes
and routing mode changes hold the same advisory lock.

Offline activation validates stored identities, capabilities and routes.
It can reject an unavailable required server without contacting a plugin.
Live validation of variants and settings occurs when the administrator
saves a route and again when the server plans a request.

## Explicit versions

An exact selection uses the same quota reservation and approval as a single
title request. Account, group and server grants apply in that order. Playback
limits do not grant or revoke explicit acquisition. The ordinary automatic
plan keeps its previous behavior. Request blocking, rating restrictions and
the account quota apply to both paths.

### Provider choices

A provider can mark a result as independently requestable and supply a
display label. Silo derives an opaque reference from the plugin ID,
capability ID and stable result ID. Aliases on different connections share
a grant. An offer also binds the profile, title, seasons, selected rule,
destination, settings and file requirements. A stale offer needs fresh
confirmation. An approved order stays bound to its original destination.

With a single provider and no active rules, any independently requestable
result with a grant can appear. Under Advanced routing the first matching
action for each slot determines the candidates. An optional action marked
`explicit_only` appears only for explicit requests. Mandatory destinations
are included and disclosed alongside the primary result. A required alias
takes precedence over an optional alias for the same result.

Administrators edit `version_policy.results` at server, group or account
scope. Each required result needs permission. Any required review applies
to the whole request. A specific grant or denial supersedes an equivalent
tier choice. Older editors can update the tier policy without erasing
provider rules. Sending an explicit empty results map clears those rules.

An imported tier route can offer either copy independently. If the server
requires both copies, the picker includes the other copy and checks its
permission and approval rules too. This also applies when one connection
supplies both tiers. Other providers define their own results. Advanced
rules can require additional results through explicit actions.

A title can have separate requests for different outcomes, such as
Japanese and French audio at the same resolution. Admission compares
result identity and season overlap under the title lock. Optional work
also reserves a result while outstanding. Follows transfer on retry only
when the required results, file requirements and seasons still match.
Making an additional selection checks the primary result against the
library and checks each companion again before contacting a provider.

### Legacy version choices

The planner resolves the first matching action for each slot, including
skips. A 4K-only choice replaces the primary Standard action. A required
UHD companion or forced dual policy must be disclosed, permitted and
approved with the rest of the selection. Only optional actions can be
reserved for explicit selection. Destinations with unrelated mandatory
slots do not advertise these choices. The provider plans the complete
selection before the server offers it, so incompatible jobs can be refused
without submitting orders.

Saved intent lives next to the selected settings in `requester_choices`.
An approval, submission or retry cannot silently replace a bound destination
or remove an explicitly selected order. A pause holds these requests until
planning resumes. An explicit Standard selection or the Standard half of
a dual plan requires evidence below UHD when the provider gives no exact
resolution. A 4K file alone cannot prove both copies. Each required season
must independently meet the same file criteria.

### Additional versions of a title

The `media_request_titles` row groups selections by media type, provider and
TMDB ID. Each `media_requests` row owns one selection, including its
initiating account and profile, quota charge, approval, events, followers
and targets. Existing request IDs remain valid selection IDs. An
automatic pair or a single explicit choice of both versions uses one quota
slot. An independently requested version uses its own slot and passes
through approval separately.

An existing Standard copy can satisfy playback while a 4K selection is
pending. Only matching library evidence satisfies that selection. A viewer
who wants the same outstanding version can follow it without placing
another order. After a completed copy disappears, fresh library evidence
and the current policy determine whether it can be requested again.

Take the account quota lock before locking the title for an addition.
Compare the requested versions and overlapping season scopes while holding
that lock. An unspecified season scope covers the whole series. Treat
legacy provider work without a plan as a title-wide request. Its
acquisition quality is a routing hint. It retains one availability
notification for the title, even when the provider upgraded the file.
The admin queue can still show evidence for each legacy copy.
Neither a different destination nor a different folder creates a new
desired version.

An automatic request with one required destination reserves its version
while planning is paused. If the route changes before submission, an
administrator can approve the revised automatic plan. The title lock
protects the overlap check against other selections. Approval cannot
change a version the requester explicitly chose.

The migration backfills title rows for existing requests. Its downgrade
rebuilds the old title-wide uniqueness constraint first, so it cannot
discard concurrent live selections. Goose commits each migration separately.
Before a downgrade removes any tables, Silo checks the applied request
migrations above the requested stopping point for incompatible orders,
selections, actions and saved policies. This check runs under the schema
migration lock. Request writers must still be drained because the lock
serializes schema changes only.

Deploy selection-aware workers before
allowing additions. An older worker cannot interpret multiple selections
when reconciling a title.

## Per-request settings

The plugin describes the fields an administrator may delegate in
`requester_fields` and `approver_fields`. The integration's `request_options`
map grants each setting to `requester`, `approver` or `both`. Unlisted fields
are locked. Omitting the map on update preserves the policy. An empty map
removes all grants. Existing integrations start with no grants.

Providers can mark form fields with the `profile` and `folder` roles in
`field_roles`. These identify which setting a profile policy restricts
and which values need a private display label. The original Arr and Seerr providers retain
support for their earlier field names.

A profile restriction is independent of permission to edit a field. Each
media type and variant can have its own list on the integration. A route
action may narrow that list. A fixed route profile takes precedence over
an action default and then the integration default, and must be permitted.
The plugin's live choices limit both lists. A new upstream ID cannot enter
a restricted list automatically. The source binds IDs to the connection,
including the downstream server revision exposed by Seerr.

Approval, automatic submission and replanning apply the same restrictions
as the requester offer. Disabled selectors never grant permission to change
a locked value. If planning is paused, approved requests subject to these
restrictions wait for it to resume. Legacy routes that select only
unrestricted servers can continue. If the destination cannot be resolved
safely, the request waits. Delegated routing with no resolved
destination cannot apply a destination-specific profile policy. Server
and routing mode saves reject a restricted list when the plugin would
choose between multiple servers. An explicit rule or Standard's resolved
Arr destinations avoid that ambiguity.

Resolve the effective destinations and route overrides before asking for
choices. Each connection owns its own option values. Two fields with the same
name and profile ID on different servers remain independent. A setting
changes how an existing action is executed and never adds another order.
The plugin converts its own typed values and checks the chosen profile
and folder against the effective server.

If routing selects both Standard and 4K, identify each copy even if only
one destination has editable settings. This applies to paired HD and UHD
route destinations as well as a pair of Standard and 4K actions. Custom
slots retain their destination labels. Read-only profile labels come from
the saved choice or the plugin's effective requester profile default for the
action (`quality_profile_id` or `profile_id`). A missing or unsafe label falls
back to the server default. These display lookups never grant permission to
submit a setting. Direct Arr connections filter choices using the resolutions
of enabled qualities. Seerr exposes only profile IDs and names. Its plugin
filters conventional tier names such as Ultra-HD from the opposite tier's
choices and leaves mixed or ambiguous names selectable. A name cannot prove
the resolution of a file. Availability still requires library evidence.

The server validates the offer against the current viewer, role, title,
season selection, destination bindings and settings. The stored
`requester_choices` contain private values and the original selector. Request
responses expose safe labels, who selected the setting, and the optional
`version` and `quality_profile` fields that identify the copy and type of setting.
Automatic callers use configured defaults or require review when
a required setting has no valid default. They never select the first value
merely because it appears first.

An approval offer includes the saved selections read with that request
revision. Even a read-only review echoes its offer so that a concurrent
owner edit invalidates approval. A field that was locked or removed after
selection loses its saved override only on explicit administrator
confirmation of the current settings. If a replacement belongs to the
requester, the original account and profile must refresh that choice on the
pending request. Editing the request leaves it pending. The requester sees
folder aliases while the approver can see the configured folder paths on
editable fields.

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
failed one (waiting for the library, or backing off after a failed send).
Cancel also accepts a queued plan when every order is still prepared with
zero attempts and no external ID. Cancellation and dispatch lock the same
request. If cancellation wins, it removes the unsent orders and keeps the
request and its history. A prepared retry is already past this point.

An unscoped administrator can close accepted work locally. The close takes
the title lock and then the request lock, checks the selected target and
attempt, records the actor and time, and retains the external references.
It never calls the provider or removes files. A whole close includes prepared
siblings and waits for sending or uncertain orders to be reconciled first.
Cancelling the outstanding request keeps its quota charge. Already verified
targets remain verified.

Closing one copy releases its version when no other order reserves it. This
also narrows a legacy pair to the remaining quality. A closed target has
terminal status `failed` for older readers and a final `closed` entry in its
attempt history. It cannot be retried and no longer counts towards delivery.
If the last required order is closed, surviving optional orders determine
completion. That role changes only in the host metadata. The frozen provider
job stays intact. A completed sibling can therefore satisfy the remaining
request without a second order.

For planned requests, Retry resets only rejected required orders. An admin can
do this even while an optional copy is in progress. Live and delivered orders
keep their state. The request status is recomputed from all orders.
For legacy requests, Retry reopens a `failed` request to `approved` + `active` in one guarded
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
library, is requested whole unless the requester names seasons. For these
automatic requests, specials and future episodes alone do not count as
delivery. A regular episode with no known air dates still counts.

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
progress. Overlapping work for the same version stays reserved. A
completed request can still wait on its seasons for its notification; the
fulfilled-notification pass stamps each request it checks without notifying,
so such requests rotate behind newer ones rather than starve them.

The series detail lists each regular season with its availability (`missing`,
`partial`, `available`) and whether an open request covers it. An explicit
selection also considers the version requested for those seasons.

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
of them. A selection follow or unfollow uses its stable ID. A title-level
operation must not guess when more than one selection could match. A follow
survives a failure so a replacement for the same selection can take over
its followers. Declining or cancelling a selection clears its follows and
leaves sibling selections untouched. The requesting profile automatically
receives its fulfillment notification if notifications are enabled. When a request's fulfilled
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
reason "Removed from the watchlist". It clears the profile's follow only
when there is at most one active selection and a single follow to remove.
If several follows remain, including ones waiting for a scan or retry,
removal succeeds and keeps those subscriptions. Direct requests and
orders already sent to a download server stay in place.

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

Creating a replacement for the same scope removes the requester's matching
failed requests in the insert transaction. Other versions keep their history.
The insert checks quota under the requester's advisory lock. Failed requests
do not count against it (see [Who can request](#who-can-request)). Other
accounts' failed requests are left alone as those users' history. Retrying one
of them while the same selection is active answers `ErrAlreadyRequested`.

## Reusing an existing provider entry

A successful submission can reuse an existing provider ID. The planned
protocol signals this with `ALREADY_PRESENT`, the legacy router with
`external_status=existing`. Silo records one `order_reused` history event
per reused target in the transaction that accepts the response. A status
check or replay cannot add another event. The copy still needs library
verification before it becomes available.

The event message uses the configured connection name. A planned diagnostic
code of `search_unconfirmed` or a legacy status of
`existing_search_unconfirmed` adds a warning that Silo cannot confirm a
search. The order remains accepted. Silo does not copy plugin diagnostic
text into history or resubmit the order to repeat the search.

## What a requester sees

The v2 request operations a profile calls (`createRequest`, `listMyRequests`,
`getRequest` and `cancelRequest`) give a viewer who is not an admin the request
without its download server details: the request's `integration_kind`,
`external_id`, `external_status` and `last_error`, and each target's
`integration_id`, `integration_kind`, `instance_name`, `external_id`,
`external_status`, `route_name`, `dispatch` and `last_error`. These name the admin's
download servers and routing rules and carry the servers' raw statuses and
errors, none of which a requester can act on. The request's `last_error` is
written for the admin who fixes the submission: it can name a server or a
routing rule, or pass on a plugin's own error text. A requester still sees the
request's state and `outcome_reason`, and each target's public variant label, quality, status and
`download`. An admin sees every field, on those operations and on the
`/api/v2/admin/requests` operations, except that an API key with scopes (the
`admin:monitor:read` monitoring scope) reads the admin request list without
any `last_error`, target `instance_name`, `dispatch` or `route_name`, and the
request events without their `message`.

On these profile routes, "admin" means the acting admin
(`apimw.ActingAdmin`, see [api-contract.md](api-contract.md)): an admin account
acting through its primary profile, an admin API key, or an admin login session
with no profile while no profile on the account has a PIN or an access limit, the
same decision the admin request queue's gate makes. Only the acting admin
can read or remove another account's request or manage requests while
requests are turned off. Other profiles can read and remove failed entries
within the scope of their request history. A selection ID in a title offer permits a
profile to follow that selection. It grants no access to the requester's
private details. Only the initiating account and profile can withdraw a
selection. The legacy cancellation route enforces this too when the
request records its initiating profile. Admins use the separate admin
queue action to cancel another profile's request.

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

The admin queue has two delivery views. Queued requires an accepted order
for a required copy. Available requires library confirmation of the required
copies. A planned request completes only after those copies are verified.
Optional copies keep their own state without delaying the title. All includes
requests outside either delivery view, including work awaiting approval.

A legacy provider's external ID identifies a submitted order. Its completion
report can precede a library scan. The delivery views check legacy candidates
against the same catalog and season data used by the request detail page.
For multiple legacy copies the admin queue checks each target's resolution
against playable files in enabled libraries, including all requested seasons.
The title can appear in the catalog before both copies arrive. The queue
uses per-copy evidence for this case and leaves provider status untouched.
The server continues through candidate pages until it has enough matches for
the requested page or reaches the end. Only counts with `fulfillment=true`
run the additional batched catalog checks.

The original moderation views still use status and outcome alone. They cover needs approval
(pending), in progress (approved, queued or downloading), failed, and done
(completed, or closed by a decline or cancellation). An admin can retry a
failed request or close it, which moves it to done. In progress also offers
cancellation for untouched plans and retry for failed required copies while
an optional copy is live. A closed request stays closed: a target that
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
step, as it does for a child profile. Only the household manager can change
this setting. Changing it bumps the account's access policy revision.

Unrestricted profiles share the account's request history. A profile blocked
from requests or subject to a content rating or advisory age limit sees only
its own requests, including those it made before the restriction. Requested
titles can lack maturity metadata, so this rule covers every sibling request
even when the title would pass discovery. `listMyRequests` filters by profile
before paging. Outside administrative access, reading, cancelling or removing
a sibling entry by ID returns 403 for these profiles. A maturity limit alone
leaves discovery and new requests subject to their usual rules.

The quota counts the requests an account made in the window, except those
declined or failed: those give their slot back. A cancelled request keeps
counting, or requesting and cancelling could repeat without limit. The one
exception is a failed request an admin closes from the queue: it keeps its
submission error and the slot its failure returned. Every other cancel clears
`last_error`, so withdrawing a request that is backing off after a failed
attempt still counts. The store
checks the quota under the requester's advisory lock, so concurrent creates
cannot both take the last slot.
