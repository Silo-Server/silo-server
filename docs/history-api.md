# Silo Wrapped

`GET /api/v2/history/wrapped/capabilities` (`getWrappedCapabilities`) and `GET /api/v2/history/wrapped` (`getWrapped`) are `ClassProfileScoped` reads using standard account, profile, and PIN auth with no new API key scopes. External granted-app sessions may check capabilities, and `getWrapped` refuses them with `403` because reports include import history. SQLite and stores without catalog SQL state report `state=unsupported` and return `501` `capability_unsupported` on `getWrapped`.

`getWrapped` requires `year` (`1` to `9999`, current or past in `tz`) and accepts an optional IANA `tz` (128 characters max, defaults to `UTC`, rejects `Local`), returning `Cache-Control: no-store`.

## Seasonal invitations

`POST /api/v2/history/wrapped/invitation` (`updateWrappedInvitation`) and `POST /api/v2/admin/insights/wrapped/invitation` (`updateAdminWrappedInvitation`) manage annual one-time prompts for personal Silo Wrapped and Server Wrapped. Existing capability reads (`getWrappedCapabilities` and `getAdminInsightsCapabilities`) include an optional `invitations` boolean, and clients skip calling either `POST` route when `invitations` is omitted or false. Both routes require an interactive own login session with an active profile, refusing API keys, impersonation sessions, and granted-app sessions. `updateAdminWrappedInvitation` requires an acting administrator’s verified primary profile in `X-Profile-Id` and tracks a separate annual server invitation.

Each `POST` accepts JSON with `year` (`1` to `9999`), required IANA `tz` (1 to 128 characters, rejecting `Local`), and `action` (`claim` or `dismiss`). Both operations are non-retryable, return `Cache-Control: no-store`, and answer with `state` (`prompt` or `hidden`). The first eligible `claim` returns `prompt` once per profile, year, and edition across devices; all later `claim` calls and concurrent `claim` losers return `hidden`. An ineligible `claim` returns `hidden` without consuming the prompt. `dismiss` returns `hidden` and, if sent first, prevents the prompt from showing.

Invitations are active from December 17 through January 16 inclusive in `tz`, matching the current year in December and the preceding year in January, and returning `hidden` outside that window. Personal eligibility requires at least one visible movie or episode in that year with positive watch time and completion or at least 30 seconds accumulated. Server eligibility requires positive recorded server watch time in that year. Opening personal Silo Wrapped or Admin Server Wrapped manually remains available year-round.

## Totals and milestones

Counts cover finalized movie and episode streams on this server in the profile lifetime. Included streams pass library, section, maturity, and episode checks and have `history_removed = false`. They must also start after that profile’s item and per-file removal cutoffs. During History removal, matching rows in that snapshot are marked `history_removed = true` by stable session ID. History removal also stores that profile’s cutoff in `user_history_removed_files` for each file mapped to the item at removal.

An in-progress play on a requested file mapped at removal stays hidden in Wrapped and will not trigger an invitation. That cutoff still applies if the file moves to another title. Before splits, merges, or provider-ID remaps change item IDs, `MovePlaybackHistory` marks affected removed plays `history_removed = true`. Before recording a finished play, the server rechecks the current movie or episode under a shared lock, using the streamed file if the requested version is gone. That keeps the play under current ownership after a catalog move, and the originally requested file ID stays saved for removal checks.

History removal targets a content ID and snapshots the files and sessions that item owns during the removal write. A file already split off before that snapshot belongs to the destination. In keep mode, History listings can stay at the source, and removing the old title leaves the moved play intact. After a merge, Wrapped compares playback start time against the surviving title’s removal cutoff, and History compares `watched_at`. A play that started before that cutoff and finished later can appear in History and remain excluded from Wrapped.

After a series split attaches a file to the destination series, a play can finish before metadata links its episode. At read time, a series-only row counts once its requested file directly links to an episode of that same series. Both personal recaps and invitations use that resolved episode, and a recorded episode always takes precedence. Normal episode permissions and removal rules apply. Removing a whole series also covers files on that series still awaiting episode links, including plays that finish after removal. Wrapped never infers episodes by file name, counts multiple episodes from one file, or changes admin history.

Server watch totals stay unchanged. Sessions remapped before migration `20261226191807` cannot recover lost cutoffs, and pre-upgrade file mappings are not backfilled.

Imported dates, manual marks, offline progress, and other media stay excluded. Positive sessions starting in the local year feed `watch_seconds`, twelve `months` (January through December, including zeroes and positive months without a qualifying winner), `active_days`, `busiest_day`, and `busiest_day_seconds`. Distinct `movies` and `episodes` require completion or 30 seconds accumulated that year. `estimated` is true when any counted session predates measurement or lacks progress samples.

`first_watched_at` is the earliest visible positive stream across all years. `imports` lists each provider’s earliest completed `plex`, `emby`, or `jellyfin` run with `history_created > 0` in the profile lifetime. Restores missing playback or import rows may omit or shift milestones.

Duration fields (`watch_seconds`, `busiest_day_seconds`, `weekday_seconds`, `months`, and title `watch_seconds`) are in seconds. Local calendar dates (`busiest_day`, `streak_start`, and title `day`) use `YYYY-MM-DD` in `tz`, and `first_watched_at` and `imports[].completed_at` are UTC instants.

## Optional highlight fields

Additional highlight fields on `WrappedReport` are additive and omitted when no qualifying activity exists, so clients reading an older server response should skip missing scenes. Visible episodes group under their parent series (`kind="series"`), and movies report `kind="movie"`. Qualification (completion or at least 30 seconds accumulated on a movie or episode) is evaluated separately per year, per local month, and per local day. Once a series qualifies in a period, all of its visible watch time in that period counts toward its period `watch_seconds`, including short episode starts that do not qualify on their own for distinct episode counts or `first_title` and `latest_title` dates.

- `first_title` and `latest_title` hold the earliest and most recent qualifying movie or series in the selected year, with `day` set to that local date.
- `top_movies` and `top_series` return up to three qualifying titles each, ordered by yearly `watch_seconds` descending.
- `monthly_winners` returns up to twelve leading titles in calendar order, with `month` numbered `1` through `12` and `watch_seconds` holding that title’s watch time in that month.
- `episode_run` reports the series with the most distinct qualifying episodes in a single local `day`, starting at `3`.
- `rewatch` reports the movie with the most verified separate viewings (`watches` starting at `2`, including the initial watch). Each counted viewing must be a measured, completed, non-replaced session (`ended_at > started_at`) starting within the first 10% of duration and playing at least 90% on a known single-part delivered file still attached to that movie (`presentation_kind` outside `multipart_movie` and `split_episode`, `presentation_part_total <= 1`). Multipart, overlapping, replaced, missing, and rematched files are excluded.
- `origin_title` holds the movie or series from the earliest visible positive stream at `first_watched_at`.
- `actor`, `actor_titles`, `actor_photo_url`, and `actor_works` report the actor with a non-empty trimmed name appearing across the most distinct qualifying titles of the year, starting at `2`, counting multiple roles in one title once. `actor_works` returns up to four watched titles featuring that actor, ordered by yearly `watch_seconds` descending.
- `genre` and `genre_title` credit each distinct trimmed genre on a qualifying title with that title’s yearly watch time, pick the highest total, and return the most watched title in that genre.
- `decade` and `decade_title` round qualifying release years (`1000` to `9999`) down to the first year of the decade, pick the highest yearly watch time, and return the most watched title from that decade.
- `longest_streak`, `streak_start`, and `streak_title` report the longest consecutive run of local viewing days with positive watch time and the most watched title during that run.
- `premiere_episodes` and `premiere_title` count episodes whose first qualifying local day in the year is their `air_date`, excluding episodes that already qualified in an earlier year. `premiere_title` returns the series with the most such episodes, with `episodes` set to that count.
- `season_title`, `season_number`, and `season_days` (`1` to `7`) report the longest season of at least `6` episodes completed for the first time within `7` local calendar dates. Every known episode of the season must be completed, except those only in libraries the profile cannot access. `season_title.episodes` holds the completed count.
- `series` and `series_sampled` report the count of distinct series with a qualifying episode in the year and how many of those had exactly one.
- `weekday` (`1` for Monday through `7` for Sunday) and `weekday_seconds` report the ISO weekday with the most watch time across the year.
- `usual_hour` (`0` to `23`) reports the local hour with the most positive session starts by session count.

## Ties, localization, and artwork

Ties on `busiest_day`, `longest_streak`, `weekday`, and `usual_hour` pick the earliest date, ISO weekday, or hour. Ties on `origin_title` and `premiere_title` break by lowest internal ID. Ties on `season_title` pick the most episodes, fewest `season_days`, earliest first date, and then lowest internal ID. Ties on `rewatch` break by earliest verified watch and then lowest internal ID. Ties on `first_title`, `latest_title`, `top_movies`, `top_series`, `monthly_winners`, `episode_run`, `actor`, `actor_works`, `genre_title`, `decade_title`, and `streak_title` break by earliest qualifying watch (within the streak for `streak_title`) and then lowest internal ID. Ties on `genre` and `decade` break by earliest qualifying watch and then alphabetical genre name or earliest decade.

Selected titles are localized in the active profile’s metadata language after the read-only database snapshot closes. Title `poster_url` and `backdrop_url` fields and `actor_photo_url` resolve the same way library cards do, returning a signed local URL when cached on the server or a provider image URL when uncached, and omitting the field when no artwork path exists.

## Admin Server Wrapped

The separate admin summary reuses Admin Insights `activity`, `people`, and (when `capabilities.titles` is true) `titles` (`sort=watch_time`, `limit=3`) queries over `YYYY-01-01` to `YYYY-12-31` in the selected `tz`. It covers all recorded server sessions, including items removed from personal History, omitting private imports and first-stream dates.

Its scenes cover server watch time, monthly activity, active and top profiles (up to five, linking to Insights People), total movie and episode plays (including repeats with resumed playback grouped), top catalog movies and series (up to three each when the `titles` capability is supported), peak sampled simultaneous streams, and the busiest local weekday and hour from the Insights heatmap (breaking ties by earliest weekday and hour). Peak concurrent stream samples roll up by UTC date, so the scene shows the UTC timestamp and sample-day count and notes that sampling can miss short peaks.
