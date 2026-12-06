# Issues API

People report issues with a movie, series, season or episode in the library:
bad video, audio out of sync, wrong subtitles, wrong details or artwork, the
wrong version or edition. Administrators work through the reports in a queue,
and the reporters hear back. An administrator can also mirror issues to an
outside issue tracker through an `issue_tracker.v1` plugin. How it works:
[architecture/media-issues.md](architecture/media-issues.md).

Every operation follows [the native API contract](architecture/api-contract.md):
issue details, cursor paging, `ETag` and `If-Match` on guarded writes. Ids are
strings.

## Capability

`GET /api/v2/issues/status` (profile-scoped) is the feature switch clients read
before showing "Report an issue":

| Field | Meaning |
|---|---|
| `state` | `available`, or `disabled` when an administrator turned reporting off |
| `allowed` | the viewer may report |
| `categories` | categories in display order: `video`, `audio`, `subtitles`, `metadata`, `version`, `other`. Render one you don't know as `other` |
| `comments_supported` | `POST /issues/{id}/comments` exists |
| `shared_with_tracker` | new issues also go to an outside issue tracker, with the reporter's words and profile name. Say so where people report |
| `tracker_categories` | when `shared_with_tracker` is true, the categories that go to the tracker; empty means every category |
| `comments_shared_with_tracker` | comments on new issues, and the words of a report that joins an issue already filed, also go to the tracker. Say so where people write them |

While reporting is turned off, every operation below answers `409
capability_disabled`, reads included: hide the whole feature, not just "Report
an issue".

## Reporting

A report belongs to the profile that made it. Reports of the same issue (the
same title, version and category) by different people share one issue, but
nobody sees anyone else's words, and the answers never say whether someone else
reported it first.

### Create

`POST /api/v2/issues`

```json
{
  "submission_id": "7c0f2b4e-0f83-4a36-a4c1-9d1b1b8f6c10",
  "target": { "kind": "episode", "content_id": "8712349871234" },
  "category": "audio",
  "description": "Out of sync after the opening credits.",
  "media_file_id": "4411",
  "position_ms": 754000,
  "playback_session_id": "0d1c…",
  "client_observations": { "subtitle_delay_ms": -250 }
}
```

- `submission_id` is the client's id for this report. Repeating a create with it
  answers with the report it made; using it again for a different report
  answers `409`.
- `target.kind` is `movie`, `series`, `season` or `episode`. A title the viewer
  can't open answers `404`.
- `description` is required for `other`, at most 2000 characters.
- `media_file_id` names the version, for a movie or episode. Leave it out for
  all versions. A title with one version records it either way, and a report
  from the player uses the playing version.
- `playback_session_id`, from the player, attaches what the server knows about
  the session (play method, client, adaptation reasons, tracks, output) for
  administrators. A session that isn't the viewer's answers `422`. One whose
  file no longer serves the target is left out and the report goes on.
- `client_observations` are facts only the client knows, each bounded.

Answers `201` with the report. An account can create or reopen reports up to
20 open ones; more answers `429`. Another reporter reopening an issue both
reported can take it past that (reporters never learn of each other), and it
then opens no more until some resolve. It also answers `429`, with `Retry-After`, once 100 of the
account's writes from the last 24 hours are still on the server: issues its
reports opened, comments, and "fixed for me" or reopen changes. Joining an
issue that is already open doesn't count unless the report's words go to the
outside tracker, and writes a withdrawn report takes with it stop counting,
except words already queued for the outside tracker. Reporting turned off answers `409 capability_disabled`.

### The report

```json
{
  "id": "…", "issue_id": "…", "status": "open", "category": "audio",
  "receipt": false,
  "target": { "kind": "episode", "content_id": "…", "series_id": "…", "season_number": 1,
              "episode_number": 3, "title": "Severance", "episode_title": "In Perpetuity", "year": 2022 },
  "version": { "file_id": "4411", "label": "2160p HDR · HEVC", "resolution": "2160p", "hdr": true },
  "description": "Out of sync after the opening credits.",
  "position_ms": 754000, "resolution_note": "", "playback_attached": true,
  "created_at": "…", "updated_at": "…", "resolved_at": null,
  "activity": [ { "id": "…", "kind": "comment", "author": "admin", "author_name": "Sam",
                  "body": "Replaced the file, try again.", "created_at": "…" } ]
}
```

- `status` is the issue's: `open`, `resolved` or `dismissed`.
- `comments_shared_with_tracker` is true when comments on this report also go
  to the server's outside issue tracker. Say so where the viewer writes one,
  and send `tracker_disclosure_shown` with the comment.
- `receipt` is true when the viewer can no longer open the title, or it left the
  library. Target, version, description, note and activity are then left out.
- `activity` (on single-report answers) is the timeline addressed to the viewer:
  administrators' replies to every reporter or to this report, status changes,
  and the viewer's own comments. `author` is `you`, `admin` (an administrator,
  or the outside tracker, including its messages written for reporters when
  the connection shows them) or `system`.

### Reading and acting

| Operation | |
|---|---|
| `GET /api/v2/issues?status=&content_id=&limit=&cursor=` | the viewer's reports, newest first. `content_id` matches a title, and a series' seasons and episodes too, and only titles the viewer can open |
| `GET /api/v2/issues/{id}` | one report with its timeline (the newest 500 entries) |
| `POST /api/v2/issues/{id}/comments` `{"body", "tracker_disclosure_shown"}` | a comment for the administrators; at most 100 per report, and within the daily limit (`429` after either). It also goes to the outside tracker only when the report's `comments_shared_with_tracker` is true and the client sends `tracker_disclosure_shown`, meaning it told the viewer so where they wrote it; otherwise it stays on the server |
| `POST /api/v2/issues/{id}/resolve` | "fixed for me": resolves the issue when nobody else reported it, and otherwise leaves the administrators a note (a retry leaves no second one); `429` at the daily limit. An issue already closed answers its current view |
| `POST /api/v2/issues/{id}/reopen` | reopens a resolved or dismissed issue; `409` when another open issue covers the same title, version and category, and `429` when the account already has 20 open reports or reached the daily limit. An issue already open answers its current view |
| `DELETE /api/v2/issues/{id}` | withdraws the report |

## Administration

Acting-admin operations. Only the counts join the `admin:monitor:read` API key
scope: the queue carries reporters' words and tracker errors.

| Operation | |
|---|---|
| `GET /api/v2/admin/issues?status=&category=&content_id=&user_id=&tracker_state=&q=&limit=&cursor=` | the queue, newest first, including each issue's `poster_url` (when present in the library) and `latest_description` preview |
| `GET /api/v2/admin/issues/counts` | open, resolved and dismissed counts, and whether reporting is on |
| `GET /api/v2/admin/issues/{id}` | an issue with its snapshotted `provider_ids` / `episode_provider_ids`, on-disk `files` (for a reported version, or up to 50 current files of a movie or episode reported for all versions) or `folder_paths` (up to 20 distinct paths for a series or season), every report (description, version, playback context, client observations) and its timeline (the newest 500 entries) |
| `PATCH /api/v2/admin/issues/{id}` `{"status", "note"}` | resolve, dismiss or reopen. Guarded: `If-Match` required (`428` without it). The `ETag` changes when a report is added or removed too (withdrawn, or its profile or account deleted) |
| `POST /api/v2/admin/issues/{id}/replies` `{"body", "report_id"}` | reply to every reporter, or to one report |
| `DELETE /api/v2/admin/issues/{id}` | delete an issue with its reports; guarded. A copy in the tracker stays there |
| `POST /api/v2/admin/issues/{id}/forward` | send a `failed` or `unsupported` issue to its tracker again |
| `GET`/`PATCH /api/v2/admin/issue-settings` | `enabled`, and `active_tracker_connection_id` (the connection new issues go to; empty keeps them in Silo). Guarded |

An admin issue carries `tracker`: `state` (`none`, `pending`, `sent`,
`unsupported`, `failed`, `detached`), `external_id`, `external_url`,
`last_error` and `synced_at`. A status change waiting to reach the tracker
keeps retrying and shows its error in `last_error` meanwhile. A comment or a
joining report shared with the tracker carries `relay_state`: `pending`,
`sent`, `failed` (the tracker refused it or Silo couldn't confirm it) or
`canceled` (sharing stopped first). The tracker's messages and notes are
timeline entries by the tracker, with the connection's name in `author_name`.

### Tracker connections

| Operation | |
|---|---|
| `GET /api/v2/admin/issue-trackers/available` | trackers enabled plugins provide, each with its flags (`relays_messages` among them), the categories it takes, and its connection form (`connection_schema`, rendered like other plugin forms) |
| `GET /api/v2/admin/issue-trackers` | connections |
| `POST /api/v2/admin/issue-trackers` | add one: `plugin_id`, `capability_id`, `name`, `base_url`, `api_key`, `config`, `request_integration_id`, `match_by_email`, `relay_comments`, `show_tracker_messages`. The plugin checks the settings first; its field errors come back at `body.config.<field>` and a form error at `body` |
| `GET`/`PATCH`/`DELETE /api/v2/admin/issue-trackers/{id}` | guarded. Turning a connection off (`enabled: false`) pauses mirroring its issues until it is turned back on; it stays the active one. Deleting it stops mirroring its issues and clears it as the active one. Changing `base_url` needs `api_key` again; changing the address or any other setting needs every stored secret setting again |
| `POST /api/v2/admin/issue-trackers/{id}/test` | runs the plugin's connection test |

The API key is write-only (`api_key_set` says whether one is stored). So are
the settings the connection form marks secret: `config` returns only the
others, and `secret_config_set` names the secret ones that hold a value. A
write's `config` merges over the stored settings: a setting left out is
unchanged, a non-secret one sent as `null` is removed, and a secret one sent
blank keeps its value; `clear_secrets` removes secret ones. A setting the form
doesn't declare is refused at `body.config.<field>`. A connection can borrow a
request server's URL and key with `request_integration_id`, when that server
belongs to the same plugin.

`relay_comments` shares comments with the tracker: reporters' comments written
knowing it, the words of later reports that join an issue, and replies to
every reporter. `show_tracker_messages` shows reporters the tracker's messages
written for them; administrators always see every message. Both are off by
default and need a tracker whose plugin relays messages (`relays_messages`);
turning `relay_comments` off cancels what is still queued.

## Notifications

Reporters get `issue.resolved`, `issue.dismissed` and `issue.reply` deliveries
(see [notifications-api.md](notifications-api.md)), under the profile's requests
switch for webhooks and plugin destinations. A tracker message shown to
reporters is an `issue.reply`. `reason_flags` carries
`activity_id`, `issue_id`, `report_id`, `category`, and, while the reporter can
open the title, `title`, `season_number`, `episode_number`, `episode_title` and
the administrator's `note`.
