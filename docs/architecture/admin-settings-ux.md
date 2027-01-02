# Admin settings UX

Admin settings are organized by admin intent ("I want subtitles to download
automatically"), not by subsystem, and they live in the admin sidebar beside
the tools they configure. There is no separate settings area: the sidebar is
one tree of sections and topics (`ADMIN_NAV_SECTIONS`,
`web/src/lib/adminNavigation.ts`), and every admin page, tool or settings,
appears in it exactly once.

- **Monitor**: Dashboard, Activity, Logs (Server Log, Client Diagnostics,
  Settings)
- **Manage**: Libraries (Libraries, Collections, Home Sections, Subtitle
  Files, Settings), Autoscan (Activity, Sources, Settings), Requests (Queue,
  Discover Page, Settings), Users (Users, Access Groups, Devices, History Import), Playback
  (History, Skip Markers, Nodes, Settings), Downloads (Prepared Files,
  Settings)
- **Configure**: Server (General, Appearance, Storage, Search, Network
  Access, Scheduled Tasks, Maintenance), Sign-in & Security (Sign-in,
  Security, API Keys, Policy), Integrations (Plugins, Providers, Email,
  Notifications, AI Services, Recommendations, Compatibility)

A topic that holds both tools and settings lists its own settings page last,
as plain "Settings"; the topic already says whose. A topic's heading only
opens and closes it (`SideNavTopic`); the topic holding the current page opens
by itself. The admin can open others beside it, but arriving in a different
topic, or on another page outside every topic, folds the rest away. The
desktop sidebar and the phone drawer share these choices for the life of the
admin shell, and nothing persists across reloads or visits
(`useAdminNavTopics`).

Settings pages keep their own routes, `/admin/settings/:page`, and
`ADMIN_SETTINGS_NAV` (`web/src/lib/adminSettingsSearch.ts`) remains their
registry: id, label, description, and search index. The bare
`/admin/settings` opens the first page. Old `?tab=` URLs and retired page ids
from earlier layouts redirect to the page that absorbed them rather than
404ing (`LEGACY_ADMIN_SETTINGS_PAGE_ALIASES`). `⌘K`
(`AdminSectionCommandDialog`) is mounted in `AdminLayout`, and the search
field at the top of the desktop admin sidebar opens it. Empty, it lists the
sidebar's pages with each topic as its own group, so "Settings" always reads
under its topic; see [Settings search](#settings-search) for what a query finds.

A setting lives on the page whose name covers it. Public signups and
self-service password reset only work with Silo passwords, so they sit with
password sign-in on Sign-in. Logging holds every log setting, the server log
and the activity log retention alike. General holds what the whole server runs
on: its name and address, the trusted proxies beside the public URL, the database pool, and Redis. Storage holds where
files go, including whether provider artwork is copied there. Its bucket
sections show for S3 and Automatic. Local disk keeps avatars, diagnostics, and
catalog artifacts in the local path, so it hides both, keeping private storage
only while a private bucket is saved, since that bucket then holds them.
Picking S3 stages the backend so the buckets can be filled in, and Save opens
any transition review the move needs. Search has its own page
because the engine serves every library and client, not one library's
metadata. Skip markers are a playback feature, so their detection settings
are on Playback › Settings and the marker history is Playback › Skip Markers;
subtitle sync stays on Libraries › Settings. Autoscan's polling defaults and
saved server connections are its own Settings page; they are not `server_settings` rows, so that page keeps its
own draft but saves through the same `SaveBar` and unsaved-changes prompt,
while the switch that turns Autoscan on and Run now stay on Sources beside the
sources they act on. The mail server has its own Email page, because invitations and
password resets need it as much as notifications do. Node routing (which
machine runs a remux or transcode and which serves the stream) is a section of
the Nodes page with its own save bar, because it only means anything once
nodes exist; its presets are the visible control and the five routes are the
Advanced tier.

What needs the admin (storage nobody configured, a restart a saved setting is
waiting on, mail that cannot send) is derived by `useSettingsAttention`
(`web/src/hooks/admin/useSettingsHealth.ts`) and listed once, as a "Needs
attention" notice on the Dashboard, each item linking to the page that fixes
it. The sidebar adds a dot only for what is broken (`warn`), on the page and on
its topic while that is closed; setup the admin has not done yet stays on the
Dashboard, so a server that deliberately runs without mail does not carry a
dot forever. A healthy item is never shown. Hovering or focusing a settings
page in the sidebar prefetches its code and values, so a click lands on a
filled form rather than a skeleton.

## First-run setup

Setup (`web/src/pages/setup/`, `/setup`) has six screens (Account, Media,
Playback, Choices, Backups, and AI) and a last page at `/setup/ready`. It is not
a tour of the settings. A setting belongs in setup only when one of these holds,
however useful it is:

1. Silo cannot be used without it: the admin account and a library.
2. It sends data out by default, so the admin gets a say first: online marker
   lookups and the mobile push relay. Both are switches that start on, with
   what is sent explained beside them, and nothing is saved until setup ends.
3. It is costly to change after the first scan: metadata language (per-library
   language, server-wide fallback language, and additional saved languages) and
   artwork storage.
4. Most admins change it or decide on it once for everyone: the server name,
   the public and local network addresses, whether Jellyfin apps may connect,
   whether people may download, and automatic backups (including confirming
   `SECRET_KEY` when backups are encrypted in S3).
5. Nobody finds it otherwise, and it does nothing until connected: the AI
   features. This is the one step that can be skipped untouched.
6. The right answer depends on this server's hardware, and a wrong one shows up
   only when playback stalls: the graphics card and converting 4K video.

Everything else has a working default and a page in the admin area. Common next
steps (watch history, invitations, notification channels, subtitles) appear as
links on the last page. The backup key link appears when S3 backups wait on
`SECRET_KEY` confirmation, the graphics card link when no card works, and the
public address link only when it was left blank.

Setup's library editor has every setting the admin editor has, from the same
parts (`useLibrarySettings`, `LibraryFormSections`), so a new library setting
shows up in both. They stay shut in two groups under the name and folders, except
"Watch for changes": whether real-time monitoring works depends on the folders,
so setup checks them as they are chosen (`checkRealtimeMonitoringFolder`). A drive
can accept a watch and still never report a change made elsewhere, so the check
only says Silo may watch; "Test watching" waits for a change someone makes in the
folder, and that proves it. When a folder can't be watched, setup points to Autoscan
and the last page links to it.

Playback reports what the server's own hardware check found instead of asking
which card to use. The shipped Compose file hands no card to the container, so
"none found" on its own would often be wrong: the check also lists the machine's
cards from PCI (`host_gpus`), and setup names one Silo cannot reach along with
the lines that share it. The page checks again every few seconds while no card
is within reach, so it picks up the fix after the container is recreated. 4K
conversion is allowed by default, but setup only fills in that answer once a
card passes its test; without a working card, the admin has to choose. Turning
on downloads also turns on converted copies, because without them a device can
only save files it already plays.

Setup's text is 14px or larger and its explanations keep at least 10:1 contrast.
It keeps the same size on every screen: text that grew with the window was tried
and looked oversized on large monitors. Settings inside an opened group sit on a
panel of their own. A setting's switch points to its explanation, and moving a
provider keeps the focus and is announced.

Setup never sends the admin out to a settings page to finish a step. Artwork
storage is one line on Media until the admin asks for S3; its form opens in
place, tests the bucket, saves, and waits for the restart there. By default it
asks for one bucket and gives artwork and private files a folder each, because
the server refuses overlapping locations (a second bucket for private files is
optional under More options). The form tells the admin to keep public access
off: Silo always signs artwork links here, and a public bucket would expose the
private files. Server-wide metadata fallback and saved languages sit in a closed
group on Media and save before a library is added or before moving on, so the
first scan uses them. Setting up a dedicated S3 backup bucket or confirming
`SECRET_KEY` on Backups uses the same dialogs as the Backups admin page, and
connecting an AI provider uses the same dialog as the AI settings page.

Admins create each library themselves: its type, name, and any number of
folders. Setup never suggests or preselects folders or libraries; the folder
browser only opens where media is usually mounted.

Setup progress comes from the server, never from browser storage: whether an
account exists and whether `setup.completed` is set. Until that is saved, a
banner on every admin page leads back (`SetupBanner`). Setup runs as the
account's main profile, the only one with admin powers. Adding a library starts
its scan right away, so metadata language and artwork storage sit on the Media
screen.

Playback, Choices, Backups, and AI share one form that saves when setup ends, so
a reload on a later screen starts again at Playback. Setup writes over the
server's latest settings rather than the copy the page loaded, so settings the
server saved during startup never surface as a conflict. After saving, the
server reports whether a restart is due. If so, setup restarts the server and
writes `setup.completed` on the new process; if the restart is refused or does
not happen, setup offers "Restart Silo" and "Finish without waiting", and both
save any edits made in the meantime.

The last page shows the first titles found, by name until each poster is ready.
It asks for the oldest titles, not the newest: artwork is fetched in the order
titles were added, so on a large library the newest titles get posters last.

## User settings

Personal settings (`/settings`) keep their own sidebar, because the app
sidebar is for browsing. On desktop, opening settings swaps the app sidebar
for the settings sidebar (`SettingsSidebar`, `web/src/components/settings/`)
at the same width, so there is never a second navigation column. It holds a
back link to the last page the app showed outside settings
(`useSettingsReturnPath`), the current profile, search, and every page in its
groups. The root redirects to the first page on desktop; on a phone it is the
grouped list (`SettingsIndexList`). Crossing in or out is the one navigation
that changes what the column holds, so its contents slide in from the side the
reader is heading toward (`useSidebarSwap`), and the profile menu loads the
settings code when it opens.

## Settings search

People search for a problem ("cpu is at 100 percent"), not for what Silo calls
the setting. `⌘K` in the admin area and the search field in personal settings
both rank every page and every named setting against a plain question, best
first; picking a setting opens its page, scrolls to it, and marks it. The admin
palette also finds the admin's own personal settings, ranked slightly lower.

Search runs locally in the browser (`web/src/lib/settingsSearch/`). It uses no
model or AI provider, and typing never sends queries to the server. Opening the
search surface can fetch personal page availability so the list matches what the
signed-in profile can open. The first search builds the index once, and later
queries reuse it while comparing words against the inputs below.

- **Phrases** (`phrases.ts`): for every page and setting, short everyday ways to ask
  for it. This is what makes plain questions work, far more than the scoring.
- **Synonyms** (`synonyms.ts`): words for the same thing, such as movie and film, so
  a phrase need not repeat them.
- **Scoring** (`rank.ts`): rare words count for more, and word starts, endings and
  one-letter typos still match. Not every word has to match, so the filler in a
  question does no harm. A phrase that covers the whole question beats one that
  shares a word with it.

Phrases and synonyms are English. In another interface language the translated
labels and descriptions match as well, by the same rules.

The index comes from the page registries in `web/src/lib/`: `adminSettingsSearch.ts`
(`ADMIN_SETTINGS_NAV`), `adminNavigation.ts`, and `userSettingsNav.ts`. When a
setting is added, renamed, or moved:

- List it under its page in page order, by the message id of the label *the
  page shows*. Search finds the row by that text (`settingReveal.ts` in
  `web/src/lib/`); a separate copy can drift or translate differently, so
  jumping to the row stops working.
- Update or move any entry for it in `phrases.ts`, which keys phrases by page
  path and label message id (checked by `search.test.ts`). Give a new setting 4 to
  8 phrases a newcomer would type: a problem, a goal, or another product's name
  for it. A phrase should fit this setting better than any other.

When a picked setting is hidden behind another setting, `settingReveal.ts`
scrolls to the closest visible setting listed above it in the registry without
marking it, and leaves the page at its top only if none of those is visible
either. A closed `AdvancedSection` opens for the row it holds without changing
the open state saved in `localStorage`.

An AI provider was considered for matching and for written answers. Most servers
have none, and it would send each search outside the server and add seconds of
latency and cost. A small table of word vectors in the browser was tried and
removed: on unseen questions, phrases for every setting put the right page in
the top three for 93%, against 80% for vectors with phrases for only some
settings.

## Visual system

One page is on screen at a time, and each thing on screen carries one signal.

Every admin page and every settings page, user or admin, opens with the
shared `PageHeader` (`web/src/components/page/`): one title size at one
position, a one-sentence subtitle, and page actions at the right. An admin
settings page's subtitle is its description from the settings index, which
`AdminSettingsLayout` provides to `SettingsPageHeader`. No breadcrumb and no
status strip. Every admin page and every user settings page sits in one
frame, `PageFrame`, which centers once the window is wider than it; pages
carry no `page-shell` box of their own, so the title sits at the same place
on every page. There are two widths inside the frame: settings pages cap their `PageColumn` at a
reading width from its left edge, while tables and dashboards fill it. A section's title and
description move into a left column only on a desktop-width window with room
beside the sidebar, so resizing switches each section once. Below the header, settings are
hairline-ruled rows inside `FieldGroup`s — thin wrappers over the shared
`SettingsGroup` section the user settings pages use — one section per group,
never per field. Sections are not cards: they sit on the page, divided by a
hairline, and once the column is wide enough a section's title and
description move into a left column beside its rows. Lists inside a section
(providers, delivery channels) are rows too, not tiles. The Advanced tier
stays inline as one disclosure row per group. Rows do not show their
`server_settings` keys; the label and search identify a setting. A violet
dot marks unsaved edits on the row and on the group heading (`dirty`,
driven from `form.isDirty`). A
description under a field label is the exception, not the rule: one short
sentence, and only when the label alone is ambiguous. Units live beside the
control (`SettingField`'s `unit`), not in the label. When every field in a
group needs a restart, the group says so once (`FieldGroup restartAll`) and
the fields inside drop their chips. Provider credentials are `ProviderTile` rows
that expand in place to Test before saving; the state is a dot plus a word
beside the provider's button. Provider setup lives on
the Providers page, not on the page that owns the
feature: Playback decides *whether* Silo looks for intro and
credits markers, while *which provider answers, in what order, and on what
terms* is a row beside the subtitle and list providers, with a cross-link
each way. Watch providers (Simkl, MDBList) open the Providers page, since each
profile connects its own account to them. A provider only reads "Connected" when the provider could actually serve
a request — its configuration saved and the provider switched on — so an
installed plugin whose API key was never entered reads "Needs setup". Request
servers (Sonarr, Radarr) are the exception to the provider-page rule: they are
destinations that request routing chooses between, not interchangeable
providers, so the Requests page holds the servers, the routing rules that pick
one, and the request limits together. Routing starts on Standard, which needs
no setup (each request goes to the server for its type) and shows only a line
per media type; the rules appear under Advanced, which a second server of a
kind turns on. The Standard/Advanced switch, each routing rule and each media
type's Everything else carry their own validators and save as the admin goes;
the save pill covers only the general request settings. Staged edits raise
one floating save pill (`SaveBar`) and arm the shell's unsaved-changes prompt;
the restart prompt is a single `RestartBanner` (`web/src/components/admin/`)
rendered by the admin shell (`AdminLayout`), never per page. A restart is owed
by the server, not by the page that asked for it, so the banner sits in the
flow at the top of the content column on *every* admin page — dashboard,
users, tasks, settings — and follows the admin around until they restart or
dismiss it.

## Three tiers, and how to pick one for a new setting

Every admin setting is one of:

- **Essential** — shown by default, no disclosure needed. Target at most ~8
  essential controls per page above the fold. Placement on transcode nodes
  ("Generate … on", "Where to analyze audio") is Essential only while a
  transcode node exists; otherwise it is Advanced, and a disclosure opens by
  itself when a node-only choice has no node to run on, so its warning is
  never folded away. A setting is Essential only if a
  household admin on a single-node install would plausibly need it without
  being told to look for it (on/off toggles for a whole feature, the handful
  of values that make the feature usable at all).
- **Advanced** — correct but not essential; collapsed by default behind one
  `AdvancedSection` disclosure per page (or per `FieldGroup` on a dense page).
  Open state persists in `localStorage` and auto-expands when a dirty or
  invalid field lives inside it. Tuning knobs, alternate backends,
  and anything whose default is good enough that most admins never touch it
  belong here.
- **Hidden** — no UI at all, on any page. The setting is still a normal
  `server_settings` row: readable and writable through the admin settings API
  and environment configuration exactly as before this reorganization. Use
  Hidden for legacy key families kept for compatibility, settings that only
  make sense with expert knowledge of the codebase, or values better derived
  automatically (e.g. from node pool capacity) than hand-set.

The tier is a UI-only decision. It must never change a key's validation,
default resolution, or API visibility — moving a setting to Hidden is
reversible by adding UI back, not by a data migration.

## Shared primitives

Reuse these instead of adding a bespoke variant per page:

- `SettingField` / `FieldGroup` (`web/src/pages/admin-settings/`), `SaveBar` (`web/src/components/`)
  and `useSettingsForm` (`web/src/hooks/`) — the one save model. Every page
  batches edits and commits them through one `SaveBar` with Discard; provider
  credentials are the only exception, and only because they need
  Test-before-commit, which is `ProviderTile` rather than a bespoke row per
  provider.
- `UnsavedChangesGuard` (`web/src/components/`) plus `useReportUnsavedChanges`
  (`web/src/hooks/useUnsavedChanges.ts`) — the one unsaved-edits prompt. A form
  only reports that it is dirty; the settings layout mounts the guard once and
  blocks router navigation (the admin sidebar, browser back) with a
  confirmation. `useSettingsForm` keeps a `beforeunload` listener for tab
  close and reload, which the router never sees. Blocking is `useBlocker`,
  which is why `App.tsx` mounts a data router (`createBrowserRouter` +
  `RouterProvider`) — a page must never grow its own prompt, its own blocker,
  or its own draft store.
- `PageHeader`, `PageFrame`, and `PageColumn` (`web/src/components/page/`) —
  the one page title, the one centered frame, and the one content column for
  admin and settings pages;
  `SettingsPageHeader` is the admin settings pages' way into it. Server health belongs in the Dashboard's attention
  notice, not repeated as a strip on every page.
- `SideNavSection`/`SideNavItem`/`SideNavTopic`/`SideNavSubItem`
  (`web/src/components/SideNav.tsx`) — the admin sidebar's building blocks.
  Pages never render their own nav; a new settings page is an entry in
  `ADMIN_SETTINGS_NAV`, its component in `AdminSettingsLayout`, and its place
  in `ADMIN_NAV_SECTIONS`.
- `SettingsGroup` (`web/src/components/settings/`) — the one settings section,
  shared with the user settings pages; admin pages reach it through the
  `FieldGroup` wrapper, which layers on the restart-all line, the
  unsaved-edits dot, and the restart context.
- `AdvancedSection` — the one collapsible-disclosure primitive for the
  Advanced tier. Do not add another `<details>`, another bespoke collapsible
  component, or a per-page expand/collapse toggle.
- `SecretField` — the one credential control: an always-editable password
  input whose masked placeholder stands in for the saved value. Typing stages
  a replacement; emptying the input keeps the saved secret, so no ordinary save
  erases one by accident. Clearing is always a deliberate act, and every
  surface has exactly one way to do it: either a page-level action (Disconnect,
  Clear credentials) or, where the page has none, the field's own opt-in
  `onClear`/`cleared` affordance, which stages the empty write for the save bar
  and can be taken back with "Keep saved value" or Discard.
- `LimitField` — the one "Unlimited" checkbox pattern, replacing "0 = unlimited"
  hint text conventions.
- A restart badge on `SettingField` itself, sourced from
  `config.RestartRequired` (`internal/config/restart_keys.go`), not hand-copied
  into hint text or inferred by a page-local heuristic. `RestartRequired` is
  the single source of truth for which keys need a process restart to take
  effect; a new field's badge must read that function (directly, or via a
  manifest/meta endpoint built on top of it) rather than duplicating its
  judgment.

## Deferred out of this reorganization

These were identified during the review but deliberately left for later work,
not folded into this pass:

- Key renames (e.g. un-namespaced `allow_4k_transcode`,
  `enable_transcode_throttle`, `transcode_throttle_seconds` moving under
  `playback.*`).
- Deriving `jellyfin_compat.public_url` and friends from `server.public_url`,
  which already exists.
- Deleting the legacy `s3.operational_*` rows that a past migration copied and
  never removed.

Each still applies via its existing key and behavior; only the UI
reorganization and tiering in this document shipped now.
