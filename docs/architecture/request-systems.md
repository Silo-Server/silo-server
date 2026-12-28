# Request systems

Every request runs through a `request_system.v1` plugin. Silo checks access, stores records, and delivers actions and events. The plugin decides what people can request, how to fulfill it, and what status to show. See `docs/request-system.md` in `silo-plugin-sdk` for the contract.

## Manual requests

New servers start with requests enabled. **Manual requests** (`silo.requests.manual`, capability `requests`) runs in the server process and needs no installation. It uses the same host interface, permissions, records and library events as an installed plugin. It accepts movies, series and selected seasons. An approver can approve or decline a pending request, and a requester can cancel an open one. The plugin places no external orders. An administrator obtains the title, and the plugin marks the request delivered once a matching copy is visible to the requesting profile.

Only one plugin is active at a time. In **Settings > Requests**, **Run requests with** lists Manual requests and installed request plugins. Manual requests is the default, existing choices remain, and Silo never switches plugins automatically. Switching requires an explicit selection. An inactive plugin's records stay hidden and paused until that plugin becomes active again. Switching cannot recall an order already sent to an outside service.

## Upgrading existing requests

Migration `20261228144939` replaces the former request queue with plugin records. Manual requests replaces the former built-in system. Servers that already selected a plugin keep it. The migration preserves the server's requests switch.

- The manual plugin takes over requests with a matching profile. They keep their IDs, owners, titles, seasons and timestamps. A request with no profile ID uses the account's main profile. A request tied to a deleted profile stays in the archive and is never assigned to someone else. A deleted profile's prior request usage still counts toward the account limit until the original quota window expires.
- Pending requests still need a decision. Approved and in-progress requests wait until a matching copy is visible to the requesting profile. The migration never resubmits orders. Migrated pending or approved unsent requests that came from a watchlist still withdraw when the title is removed from the watchlist. Requests that were already submitted before the upgrade stay open. Completed requests keep their delivery state and closed requests stay closed.
- Active [follows](media-requests.md#following-a-title) move with their open requests when the follower profile still exists.
- `request_system_archive` keeps the original rows, targets, events and follows for history. The server removes the four old queue tables. Restoring the pre-upgrade backup is the only way back to the old queue. See the [upgrade checklist](../update-to-1.0.md#request-plugins).

## Who decides what

| Silo | The active plugin |
| --- | --- |
| Identity: account, profile, and access groups | What can be requested and which options appear |
| Permissions, limits, approval requirements, and approvers | When and where to place orders |
| Blocked profiles and content-rating limits | Request display: phase, label, and progress |
| Record storage, backups, and listings | When a request finishes, needs attention, or ends |
| Library contents | What to notify users about, and when |
| Which administrator rules a request matches | What a rule can set, and what follows from it |

A plugin can apply stricter rules than Silo, never looser ones. Because plugins run as trusted code ([plugin trust](plugin-trust.md)), these host checks guard against bugs rather than hostile plugins.

## Packages

| Package | Responsibility |
| --- | --- |
| `internal/requestsystem` | Records, atomic commits, actions, and due work |
| `internal/requestsystem/permissions` | Permission catalog and effective grant resolution |
| `internal/requestsystem/rules` | The administrator's rules for a plugin |
| `internal/requestsystem/manual` | Manual fulfillment and library completion |
| `internal/requests/conditions` | Rule conditions and matching |
| `internal/requestsystem/portal` | Pre-call access checks, read APIs, active system state, and background runner |
| `internal/requestsystem/library` | Library facts and change detection |
| `internal/requestsystem/events` | Durable outbox for plugin events |
| `internal/requestsystem/notices` | Notification dispatch for plugin records |
| `internal/requestsystem/bridge` | Adapts `/requests` operations for older clients |
| `internal/requestsystem/assembly` | Startup wiring across plugin host, notifications, and API |

## How an action runs

After confirming the active plugin is ready, Silo checks whether the client's `submission_id` already has a saved result (retained for 24 hours, up to the latest 100 per profile) and returns it before running permission checks or calling the plugin. Otherwise:

1. For a new request, the portal verifies that requests are enabled, the account and profile have access, and the title fits the profile's rating limit. For movies and series, clients identify the title by TMDB ID and the portal resolves the metadata. A [catalog season request](../catalog-api.md#upcoming-and-missing-episodes) also carries the season item ID so the server can recheck the mapping before calling the plugin. For other media types (`internal/requestsystem/portal/titles.go`), clients send `external_ids` and the portal resolves the title through the plugin's `FindTitles` instead of trusting the client, storing the title the plugin returns. For actions on an existing record, it verifies the user can view the record and take that offered action, checking the rating limit again if the requester retries or triggers an `OTHER` action.
2. The portal resolves the user's effective permissions, removes disallowed actions and form options, and validates submitted form values against the form shown to that user.
3. Silo records the action with a random one-time token (storing only its SHA-256 hash) and invokes the plugin. Only that token identifies the actor, and it expires when the call ends.
4. The plugin commits records using the token. Inside one database transaction, Silo checks permissions, counts limits, enforces approval rules, and claims unique keys for open records.
5. Silo stores the result under the client's `submission_id`. Once started, the call runs to completion even if the client disconnects.

Any record using a permission that requires approval starts as pending. Only an `APPROVE` action from an eligible approver, against the record's latest decisive revision, can grant approval. A database check constraint also rejects any record in `working`, `done`, or `removed` while approval is pending or declined, regardless of which code writes it.

A waiting request can also finish without approval. If the title reaches the library another way, the plugin can mark a record as `done` when it uses only `request`. Silo confirms the title is in the library and lifts the approval requirement, because nothing is left to order. A record that uses any other permission still needs approval, because Silo cannot tell whether the library has the requested version.

### Titles of other types

A plugin can declare `movie`, `series`, or any other lowercase media type in `Describe`, with a heading in `media_type_names` for every type other than `movie` and `series`. `seasons`, `title_seasons`, and `title_facts` apply only to movies and series.

`internal/requestsystem/portal/titles.go` handles titles of other types. Clients find them through `GET /request-system/search` (which calls `FindTitles` with a query and filters out titles above the viewer's rating limit) and name them by `external_ids`. `FindTitles` accepts either a search query or a title's external IDs, must not write, and returns up to 50 matches with title fields (`external_ids`, `name`, optional `year` and `creator`), optional `description`, https `image_url` (clients load it directly from there), and `content_rating`. A title without a rating is hidden from profiles with a rating limit.

## Permissions

Plugins declare their permissions in `Describe`, specifying a key, name, and covered media types. Silo stores assignments and enforces them on every commit. A plugin can suggest default levels, but declaring a permission never grants it.

Administrators assign a level (off, needs approval, or allowed) and an optional count limit over a day window, separately per media type. Settings layer from server to access group to account, with `inherit` deferring upward. Unset permissions default to off.

A household's main profile can narrow permissions for other profiles in the household under the same authority used to block a profile from requests. Narrowing never widens access: the stricter level wins, and a profile limit is enforced alongside the account limit.

To restrict a user to 1080p requests, leave `request.4k` off for them. Silo then refuses any record naming `request.4k`, regardless of which form or action produced it.

Three keys are owned by Silo:

| Key | Behavior |
| --- | --- |
| `request` | Follows the existing [request settings and limits](media-requests.md#who-can-request), counted across media types for the active plugin. Auto-approval maps to allowed. Otherwise requests need approval. A setting for one media type overrides the general policy. The nearer scope wins (account, then group, then server), and within a scope the type's setting wins over the general limits. A type with its own limit is not counted in the shared one. For an administrator's main profile, only a setting on their own account counts. It cannot be narrowed per profile. |
| `request.approve` | Always available, set to off or allowed. |
| `request.4k` | Available whenever the active plugin declares it, using Silo's own label and description. Settings are stored without a plugin ID so they persist across plugin switches. |

`request.approve` applies only to an account's main profile so secondary household profiles cannot approve their own requests. A second adult who needs approval rights must use their own account. An approver with a content-rating limit sees and decides only on requests for titles within it, and one whose rating is unknown counts as above it. Administrators see every request, so each one always has someone who can decide on it.

Through their main profile, a server administrator can always approve requests and holds every declared permission unless explicitly restricted on that account. Approval rights cannot be removed from an administrator, and no account limit caps them.

Accounts or profiles blocked from requests hold no permissions, and nobody holds request permissions while requests are turned off globally. Administrators can still approve in both cases. A disabled account holds nothing, so its waiting requests cannot be approved or started.

Silo re-evaluates permissions on every commit, so policy changes affect waiting records too. Approving a request fails if the requester has since lost a required permission, and an allowed record moves back to pending if a permission it uses now requires approval.

### When a plugin changes

- Permissions added later start off. At initial setup, an administrator can apply the plugin's suggested levels to server settings once; later suggestions are displayed without being applied.
- If a plugin stops declaring a permission or media type, it becomes unusable, while its stored settings stay intact in case it returns.
- Renaming a permission preserves its settings because storage is keyed by permission key.
- Settings are keyed by plugin ID rather than installation ID, so they survive uninstall and reinstall.

## Rules

Administrators can create rules such as "send anime to its own server" for any plugin whose `request_system` descriptor sets `supports_rules`. Silo owns the rule list, its per-media-type order, the conditions, and the matching, so plugins do not have to build their own. A plugin only defines what a rule can set (`RuleForm`) and describes what its rules do (`DescribeRules`). Silo knows nothing about servers, versions, or folders: it stores each rule's values under the plugin's field IDs and passes them back.

Rules match [title facts and the requester](media-requests.md#rules) through `internal/requests/conditions`. Silo looks up movies and series itself. For any other media type, Silo knows only the year, the content rating, and the requester, so rules for other types accept only those conditions.

Each `Act` call that can lead to an order carries every matching enabled rule in order, and the plugin decides how they combine. A plugin explains how it combines matching rules through its form help text and the rule preview outcomes. For a new request, the requester is the person acting. For an action on an existing record, the requester is the person who originally made the request regardless of who acts, evaluated against the current rules, so approvals and retries use the latest rules. Canceling and declining place no orders, so those calls carry no rules.

When a request is created, Silo stores the title facts used for rule matching (genres, language, year, rating, and so on) in `title_facts`. Approvals and retries match against that copy, even if TMDB has changed or dropped the title since. For a movie or series request without a stored copy, Silo looks the title up when an enabled rule exists for its media type. If that lookup fails, the action fails with a temporary error, because skipping a rule could send the title to the wrong server. A repeated `submission_id` still returns its original answer even if rules have changed since.

Before storing a rule, Silo asks the plugin for its form with `before_save` set; any value the form does not declare, does not offer, or rejects is reported on that field, and nothing is stored. An update that leaves the values as saved skips this, so a rule can be renamed or turned off while a server it names is down. If the plugin does not answer within five seconds, the rule list still loads without plugin descriptions. If the plugin stops declaring a media type (for example, because its last server was removed), the rules for that type stay in the list with `requestable` set to false. They can still be turned on or off, reordered, and deleted, and they apply again once the plugin declares that type.

Like records, rules are keyed by plugin and capability ID, so they survive uninstall and are included in full backups. The plugin's own settings do not survive it, so rules that name something kept there, such as an extra server, have to be pointed at it again after a reinstall. On restore, a rule stays turned off if either side has it disabled.

## Reads never wait for the plugin

Title badges and request lists are served from stored records. If the plugin goes down, existing requests remain readable and new actions return an error saying the request system is unavailable. Plugins can also page through their own stored records with `ListRecords` (up to 100 per page, newest first, including private `data`); it never returns another plugin's records.

A plugin can leave the label empty for a standard phase or action. Clients then show their own translated text, so common states and actions appear in the viewer's language.

A title's `requestable` flag means Silo allows another request, not that any choice remains; only the plugin knows whether anything is left to ask for. When a title already has a request or is in the library, the client sends `create` with `preview` and offers another request only if the plugin returns a form.

## Plugin settings

The plugin declares its settings as `global_config_schema` entries. Silo renders them on **Settings > Requests** and on the plugin's page, loads live choices through the plugin's connection check, stores the secrets, and saves an entry only after the plugin checks it. A request plugin does not need its own page.

An entry declared `repeatable`, such as one per extra server, can be added up to 50 times. Each instance is stored as its own entry under `<key>/<id>`, using a permanent ID generated by Silo, so checks, secrets, destination fields, and environment-managed fields work the same way as on any other entry. Editing an entry that was already removed fails instead of recreating it. If the entry uses `check_before_save`, Silo also asks the plugin before removing it.

## Importing saved settings

A plugin that used to provide a router can name its former capability ID in `import_from_router` and implement `RequestImport.PlanImport`. This field identifies saved connections. The host no longer runs `request_router.v1` or the scheduled tasks for reconciliation and download updates.

**Import existing settings** is an opt-in choice when switching to the updated plugin. Silo requires enabled connections with the same installation ID, plugin ID and former capability ID. The plugin must have no saved settings, provisioned fields or rules. Importing settings never moves request records.

`internal/requestsystem/portal/import.go` sends the matching saved connections and, when the saved routing mode was Advanced, their routes to `PlanImport`. The planner receives neither addresses nor API keys. Silo binds each entry to its original address and key, checks the staged settings and readiness, and validates each rule in a temporary plugin process. Routes that reference disabled connections or another plugin prevent import. Compatible rules retain their names, order, conditions and enabled state. Silo rechecks the source before saving the settings, rules and plugin selection in one transaction. A failure leaves the selection and settings unchanged.

When **Import existing settings** succeeds, Silo moves API keys into plugin settings for enabled imported connections only and clears their old stored copies. Disabled and unimported credentials stay independent in storage. Existing Autoscan and issue tracker links read that exact imported plugin configuration entry when it keeps the same original URL. They follow key rotation on that entry. Disabling the plugin blocks those links. Switching the active system to Manual with the plugin still enabled keeps those links working. If the entry is missing, removed and recreated, or changed to another URL, reconnect or relink them, or configure their own credentials.

Requester email sharing requires separate consent. Silo includes `requester_email` on a due event only for a plugin declaring `uses_requester_email` and checks consent again at delivery.

## Multiple servers

Each Silo server runs its own copy of the plugin. Administrator settings are stored once in the database, and every server pushes updated settings to its local plugin copy when they change. Because `Describe` reports readiness, Silo re-describes the plugin after delivering new settings.

## Outside orders

Plugins place external orders outside `Act`, when Silo delivers a due record through `Handle`. The plugin commits its intent first and checks the external service before retrying, preventing lost or duplicate orders after a crash on either side. One server claims each due record at a time under a lease that expires if the server stops. If a claimed record is not finished before its lease expires, Silo retries it alone after all other due records, so a record that crashes the plugin does not block the rest.

Events for the plugin (library changes, removed users, and watchlist removals) wait in an outbox until the plugin acknowledges them. After a failed call, Silo backs off and delivers events one at a time, deferring any event the plugin fails to handle. When another system becomes active, Silo drops the waiting library changes, and compares the library afresh if the plugin becomes active again. Removals of users and watchlist entries stay in the outbox until then, including those that happen while the plugin is not in use. A batch claimed just as an administrator switches still goes to the plugin that was active; it holds only that plugin's own requests.

## Deletions

Silo sets `episode_metadata_incomplete` on `LibraryTitleFacts` when a series has a known episode list gap or an aired regular season with no episode rows. Whole-series completion waits when that flag is true. Explicit season requests are evaluated independently. When a series has aired episodes across libraries, it is incomplete for a profile that lacks metadata for any of those episodes. Hidden episodes are never exposed. Air-date, episode-listing, and metadata-gap changes trigger `library_changed` so plugins re-evaluate the title even when no files change.

Once a minute, a single server sweeps requested titles against the library. Silo finds `movie`, `series`, `audiobook`, and `ebook` titles by external ID; a book's removal is reported only after Silo has seen it in the library. For any other media type, `LibraryFacts` sets `untracked`: `present` says nothing, no `library_changed` event is queued, and the plugin decides by its own service when the request is done. Additions are queued for the plugin immediately. Missing titles, seasons, or files must stay absent for an hour before reporting a removal, avoiding false removals during upgrades that delete the old file before importing the new one. An unreachable library or disabled folder does not count as a deletion. While a copy is missing and its removal is not yet confirmed, library facts mark the title as settling so the plugin leaves delivered requests unchanged. Silo notifies the plugin once the title settles, even if nothing was lost. When a copy belongs to a disabled library, all versions of that title can stay settling, so other losses for that title may only be reported after the library is re-enabled.

When a delivered title is removed from the library, the plugin moves the record to `removed`. That releases its unique keys so users can request it again. Watchlist sync skips any title a profile has requested before, so deleted titles are never re-requested automatically.

## Uninstall, reinstall, and backup

Records are keyed by plugin ID and capability ID rather than installation ID, so uninstalling keeps them, reinstalling reconnects to them, and full backups include them. Private plugin `data` is encrypted with the server key. Restoring onto a server with a different key makes `data` unreadable; Silo returns an error rather than handing the plugin an empty blob, preventing duplicate re-orders.

## Older clients

Clients that use the `/requests` endpoints can browse, request, list and cancel movies and series through the active plugin. The bridge submits their requests using the plugin's defaults and maps plugin records onto the legacy states:

| Record | State shown to older clients |
| --- | --- |
| Waiting, approval pending | Pending |
| Waiting otherwise | Approved |
| Working or attention | Processing |
| Done | Available once the title is in the library |
| Ended | Declined, canceled or failed |
| Removed | Hidden; the title can be requested again |

The older `/requests` API preserves watchlist source and failure status from `request_system_archive` for migrated records, and uses the record's `origin` and `failed` markers for future records. Silo also keeps minimal profile-scoped remembered keys when records are deleted so watchlist sync skips titles that profile already requested.

The compatibility filter `GET /requests/mine?system=built_in` lists manual requests only while Manual requests is active. Older clients see only movies and series with a TMDB ID. Clients that need a plugin's forms, progress or approval queue use [the request system API](api-contract.md#request-administration).

## Not covered

- Transferring a request from one plugin to another.
- Requesting on someone else's behalf.
- A search screen for other media types in any client.
- Finding media types other than movies, series, audiobooks, and ebooks in the library.
