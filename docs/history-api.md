# Silo Wrapped

`GET /api/v2/history/wrapped/capabilities` (`getWrappedCapabilities`) and `GET
/api/v2/history/wrapped` (`getWrapped`) are `ClassProfileScoped` reads using standard
account, profile, and PIN auth with no new API key scopes. External granted-app
sessions may check capabilities, while `getWrapped` refuses them with `403` because
reports include import history. SQLite and stores without catalog SQL state report
`state=unsupported` and return `501` `capability_unsupported` on `getWrapped`.

`getWrapped` requires `year` (`1` to `9999`, current or past in `tz`) and accepts an
optional IANA `tz` (128 characters max, defaults to `UTC`, rejects `Local`),
returning `Cache-Control: no-store`.

Counts cover finalized movie and episode streams on this server in the profile
lifetime that pass library, section, maturity, and episode checks and start after any
history removal cutoff. Imported dates, manual marks, offline progress, and other
media stay excluded. Positive sessions starting in the local year feed
`watch_seconds`, twelve `months`, `active_days`, and `busiest_day` (earliest tie
wins). Distinct `movies` and `episodes` require completion or 30 seconds accumulated
that year. `estimated` is true when any counted session predates measurement or lacks
progress samples.

`first_watched_at` is the earliest visible positive stream across all years.
`imports` lists each provider's earliest completed `plex`, `emby`, or `jellyfin` run
with `history_created > 0` in the profile lifetime. Restores missing playback or
import rows may omit or shift milestones.

The separate admin summary reuses Admin Insights activity and top-profiles queries
over `YYYY-01-01` to `YYYY-12-31`, covering all session types including removed
history while omitting private imports and first-stream dates.
