# Issues

People report issues with a movie, series, season or episode in the library;
administrators work through them, and the reporters hear back. Silo keeps every
report itself and works with no setup. An administrator can also mirror issues
to an outside issue tracker, such as Seerr, through an `issue_tracker.v1`
plugin. The code lives in `internal/issues`; the API is in
[issues-api.md](../issues-api.md), and the plugin contract in the SDK's
`docs/issue-tracker.md`.

## Silo is the system of record

A tracker mirrors issues; it never replaces Silo's store. A tracker outage
loses nothing, clients behave the same whatever the backend, a tracker that
can't take a title (Seerr without a media row for it) leaves the issue in
Silo, and the playback context only Silo knows stays with the issue. This is
the split media requests use ([media-requests.md](media-requests.md)): Silo owns
the state, a plugin mirrors it to an outside service.

## Issues and reports

- An **issue** (`media_issues`) is admin-facing and the unit a tracker
  mirrors: a target, a version or all versions, a category, a status.
- A **report** (`media_issue_reports`) is one person's submission about it,
  private to that person and administrators. When the issue goes to a
  tracker, the tracker gets its first reporter's words and profile name too,
  so the capability's `shared_with_tracker` tells clients to say so where
  people report.

Turning reporting off takes the reporter side away entirely: every reporter
operation answers `409 capability_disabled`, reads included, while the
administrators' queue keeps working.

A partial unique index allows one open issue per target, version and
category: `(target_kind, target_content_id, COALESCE(media_file_id, 0),
category) WHERE status = 'open'`. Creating a report runs in one transaction
under the account's advisory lock: it returns the report an earlier create with
the same `submission_id` made (before any quota check, so a retry after the
first create filled the quota still finds it; the service also looks before
resolving the target, so a retry matches after a version was added or the
session ended; it compares what the client sent, so a retry that drops
`media_file_id` still gets the first report, and one naming another playback
session doesn't: the report keeps the session id it was sent even when its
context isn't kept), checks the quota, then
`INSERT … ON CONFLICT … DO UPDATE` the issue, whose conflict path locks the
open row: a concurrent resolve either commits first, and a new issue opens,
or waits for the report. Servers creating at once therefore converge on one
issue.

What an account's reporting leaves in a day is bounded too: at most 100 issues
its reports opened (`opened_by_user_id`), comments and status changes in the
last 24 hours. Each such write takes the account's lock and counts after it
writes, in the same transaction, so a refusal leaves nothing. A withdrawn
report takes its comments along, and its issue unless a tracker holds a copy;
what stays counts, so a loop of report, "fixed for me" and withdraw can't
file tracker tickets without end. A report withdrawn with everything it wrote
frees its share: what it bounds is what an account leaves, not how often it
writes, which the request rate limits cover.

Reporters never see each other's words. Timeline entries
(`media_issue_activity`) carry an audience: `reporters` (everyone on the
issue: status changes, an administrator's reply to all), `report` (one
reporter and administrators: that reporter's comments, a reply to one report),
or `admins`. No answer says whether someone else reported the issue first, and
a reporter's "fixed for me" resolves the issue only while they are its sole
reporter; otherwise it leaves the administrators a note, and a retry leaves no
second one. Resolve and reopen answer the current view when the issue is
already in that state, so a retry is harmless.

An issue records snapshots (title, year, provider ids, season and episode
numbers with the library's numbering, the version's edition and quality) so it
stays readable and forwardable after the title leaves the library. A target is
not a foreign key. Numbering is the provider whose season order the library
follows (`catalog.EpisodeNumberingSQL`, which markers share).

## Versions

The version is part of the issue: a report names a file or all versions and
joins the open issue for that version. On a movie or episode with one version
the viewer may play the server records it without asking; from the player the
version is the session's file. A version counts only while it serves the
target (`catalog.ServedEpisodeFilesSQL` for episodes, so a multi-episode file
counts as the version picker does) and passes the viewer's file access
(`catalog.MediaFileAccessSQL`: library access and quality ceiling). Series and
seasons have no versions (a check constraint).

## Access

The viewer must be able to open the target: the movie or series, or a season's
or episode's series (the catalog access check knows items, and episodes through
their series, not seasons). Otherwise every viewer operation answers 404. A
report on a title the viewer can no longer open, or one that left the library,
reads as a receipt: category, status and dates, nothing else. The `content_id`
list filter matches only titles the viewer can open.

## Playback context

The client sends only a playback session id. It must belong to the reporter's
account and profile. Its context is kept when the session's file still serves
the target and the viewer may play it; otherwise the report goes on without it,
since the problem reported may be that file. The server copies an allowlist of what the playback stores persist, live (through
`LiveSessionWithOrigin`, which also finds a session only in its lifecycle start
facts) or ended (`admin_playback_history`): play method, client, adaptation
reasons, audio track and subtitle, output targets, plan id, decisions and end
reason. Never the
client address, device id or node URLs. It is copied, not referenced, because
those rows age out.

## Lifecycle

Statuses are `open`, `resolved`, `dismissed`. Every change locks the row,
checks the allowed starting states and, for administrators, the `If-Match`
revision, and writes a status entry in the same transaction. The revision also
moves when a report is added or withdrawn, so an administrator never acts on
reports they did not see. Reopening an issue whose key another open issue
holds answers a conflict.

Deleting the last report of an issue removes the issue too, unless a tracker
may hold a copy: it has an `external_id`, or a create went out whose answer
was never recorded (`tracker_create_attempted`). A trigger on
`media_issue_reports` does it for every path: a withdrawal, a profile deletion
(the profile handler's `IssueReportsPurger`), and the cascade of an account
deletion. It locks the issue first, so two last reports deleted in parallel
cannot both leave it behind. A report's private entries go with it.
Every path that deletes reports locks their issues first, in id order: a
profile purge in code, and an account deletion through a trigger on `users`
that runs before the cascade. Writers that lock an issue and then one of its
reports therefore wait instead of deadlocking.

## Notices

Status entries by an administrator or the tracker that resolve or dismiss, and
administrators' replies, are written with `notify_state = pending` in the same
transaction. The `issue_work` task, run after each such commit and every
minute, claims one entry at a time by moving its `notify_after` two minutes on
(a lease, taken with `SKIP LOCKED`), dispatches `issue.resolved`,
`issue.dismissed` or `issue.reply` to each reporter the entry is addressed to
(not the person who acted) with no transaction held, and marks the entry done.
Deliveries are deduped on account, profile and entry, so an entry sent again
after a lost lease or a failure tells nobody twice. Reporters are told in
(user, profile) order, and the entry records the last one told under its
lease (`notify_done_user_id`, `notify_done_profile_id`), so a notice to more
reporters than one pass has time for goes on where it stopped; running out of
time is not a failure. A reporter who can't be told doesn't hold back the
reporters after them: the pass tells the rest, the recorded progress stays
before the first failure, and the entry counts one failed attempt. A failed
entry retries from there after 1, 2, 4, 8 and 16 minutes, then is marked
`failed`; it never holds back the entries behind it. A reporter who
can open the title gets a titled notice that links it; one who can't gets an
untitled one. Webhooks and plugin destinations carry them under the requests
switch, as watchlist arrivals.

## Trackers

At most one connection is active (`issue_settings.active_tracker_connection_id`);
new issues go to it and are `pending` from their create's transaction. The
create answer never waits on the tracker. A connection names its plugin by
plugin id and capability id, stores an encrypted key (or borrows a request
server's URL and key from the same plugin, while that server is on), and counts in `generation` every
save that changes where it points. Its plugin settings are encrypted too, with
the record of which were saved as secret (`internal/pluginsettings`, shared with
notification destinations): secret ones are never returned, a blank one on an
edit keeps its value, and text the plugin writes (test results, refusals,
errors, also in logs) has the connection's secrets and API key masked before
it is stored or shown; only an http or https tracker link that carries none is kept, and an issue id that carries one is refused (it can't be masked, since it goes back to the plugin). Secrets go
only where they were saved for, as with request servers and plugin settings: a
new base URL needs the API key entered again, and a change of address or of
any other setting (a setting can name where the plugin connects) needs every
stored secret setting entered again. `secrets_url` records the address they
were saved for, so when a borrowed request server moves they stop being sent
until entered again. Turning a connection off pauses it, and needs nothing
from its plugin: the worker skips it, its issues keep their place, and new
issues still queue for it while it is the active one, so turning it back on
resumes. Claims check that the connection is still on at the generation the
pass bound, so no new call starts once it is off; a result of a call already
in flight can still land, and it came from the same address. Deleting it clears it from the settings.

The `issue_work` task runs the tracker worker every minute and after each
commit that leaves tracker work due. The task manager runs one pass at a time
on a server; a run asked for while one is going is dropped, and the next
minute picks its work up. Filing and pushes get two thirds of a pass, and a
sync batch claimed in it keeps its whole call deadline and a ten-second
budget to record the answers, so a pass can run past its minute rather than
starve a slow tracker's sync.

- **Claims.** All tracker work on an issue runs under a lease (`tracker_lease_until`,
  `tracker_lease_token`) twice the 30-second plugin call deadline, so two
  servers never work on one issue at once. Every result write is fenced on the
  token and on the connection still being enabled at the generation the pass
  bound.
- **Filing.** `CreateIssue` carries the issue id, and plugins must return an
  existing issue filed for it. The worker records `tracker_create_attempted`
  under the lease before the call and clears it once the answer is recorded,
  so a lost answer is never mistaken for no copy. A failure backs off from 5
  minutes to an hour, then fails for an administrator's Retry; an issue closed
  meanwhile never fails while a create may have landed, and keeps looking
  hourly instead, since Retry takes only open issues. A title the
  tracker can't take is `unsupported`: retried daily for seven days, or sent
  again by hand. A status change in Silo queues the new status
  (`desired_status_gen`) on any issue a tracker may hold or be about to hold,
  so a create that lands after a close is followed by the close. An issue
  closed with no create out and no worker on it never goes; one closed while a
  create's answer is unknown (pending or failed) is settled at once with
  `FindIssue`, which never files, and closed in the tracker if found; if it
  was reopened during the lookup, it is filed instead of forgotten. An issue whose last
  report went while a create was out is dropped once the tracker answers that
  it holds no copy.
- **Status is edge-triggered.** `remote_status_seen` is the tracker status Silo
  last saw or set. A Silo change increments `desired_status_gen`; the push
  records the status and generation it sends before the call, and on success
  acknowledges only that generation, so a change made during the call is sent
  next. A push counts only when the plugin answers `done`. A failed push
  retries, at most hourly, until it lands, and its error stays visible
  meanwhile. A pulled status equal to the one last seen, or to the attempted
  push (an answer lost), is no change, so a stale read never undoes a Silo
  change and a tracker "resolved" leaves a Silo dismissal alone. A push that
  was never confirmed can still land after a newer one replaced it, so for
  ten minutes after that (`push_unsettled_status`, `push_unsettled_until`) a
  pulled status equal to it is taken as that late landing and Silo sends its
  own status again; a real change to that status in the tracker within those
  minutes is sent back the same way. Any other
  status is a change in the tracker: it applies through the guarded write, with
  the Silo status read under the issue's lock, and notifies, and wins over a
  Silo change still waiting to be sent. A tracker reopen that would collide
  with another open issue can't apply: the issue stays closed and Silo sends
  its status back.
- **Sync** checks mirrored issues by id in rotation, the longest unchecked
  first, at most 100 a call, each at most every five minutes; an id the plugin
  leaves out records an error, as the SDK defines it. A closed issue is checked
  for 30 days after it closed (`resolved_at`), so a reopen in the tracker after
  that goes unseen; a reopen in Silo makes it open, and checked, again. There is no change feed:
  Seerr's issue list pages by offset and can skip rows while it changes.
- **Missing.** A plugin answers `missing` only on positive evidence; two in a
  row detach the issue (it stays in Silo, no more calls). Each pass also asks
  the plugin to validate the connection (no network) for its namespace; an
  issue filed under another namespace detaches without a call, so an old id
  never reaches a different tracker. One never filed (pending, or refused as
  unsupported by the old tracker, with no create left unanswered) follows the
  connection to the new namespace as a new pending issue. An edit that moves
  the connection queues each of them at once, one past its retries too; a move
  only the plugin reports reaches one when it is next tried or sent again. Deleting a connection detaches its issues.

Only status is mirrored. Comments stay in Silo.
