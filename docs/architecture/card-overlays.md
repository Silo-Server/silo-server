# Card overlays

Card overlays are the badges clients paint on poster art (4K, Dolby Vision, a rating) and the
watch-status indicator in a poster's top-right corner. Every client draws them live from data the
server sends; the server never burns badges into artwork, so per-profile choices and per-profile
watch state stay possible. This page covers the stored document, the rules every client's
renderer follows, and the uploaded images badges can use.

## Where the configuration lives

- `ui.card_overlays` is a profile setting holding one document, validated against
  `contracts/settings/v1/schemas/card-overlays.json`. `null` means the profile has not chosen, and
  the server-wide default applies.
- The server-wide default is the `defaults.card_overlays` server setting, returned as `defaults`
  by the overlay-config endpoint. It has the same shape.
- `ui.card_overlays_enabled` turns badges on or off. It does not affect the watch-status corner.
- The web client is the only editor. A client that parses the document must keep ids,
  fields and values it does not render, or a later save from it erases another client's choices.

## The document

- `preset` picks a built-in look: `minimal`, `classic`, `vibrant`, `pill`, `square`, `plate`
  (large plates, ratings with a coloured source chip) or `band` (each edge's badges in one strip
  of marks over a scrim). Clients draw the same visual intent; exact pixels may differ per
  platform. A band strip shows the marks that fit whole, in order, and drops the rest; only a
  first mark too wide on its own truncates.
- `style` overrides parts of the preset: `size` (0.75–2, scales text, padding and icons), `shape`,
  `background` and `borderColor` (`#RRGGBBAA`), `textColor`, `borderWidth` (0–3 at the 185-unit
  reference card width), `fontWeight` (`regular` 400, `semibold` 600 or `extrabold` 800),
  `uppercase`, and `shadow`. An absent field keeps the preset's value. A `shape` replaces any
  theme radius the preset follows: `pill` is fully round, and `rounded` and `square` have corner
  radii of 6 and 2 at the reference width. The weights sit 200 apart because closer steps look
  alike at badge sizes. A per-badge `accentColor` still applies on top: it tints a custom
  background in presets that fill with the accent, and replaces a custom text or border colour in
  presets that paint the accent there.
- A `background` that isn't fully transparent, or a `borderWidth` above 0, gives a badge padding
  of at least 0.6 times the font size across and 0.2 times down. Presets other than `minimal` and
  `band`, which draw bare text, already have about that much. From 50% opacity the fill sits
  behind the text: without a `textColor` the text is black or white, whichever reads better on
  it, and the preset's text shadow is dropped. An accent the preset writes as text keeps that role
  only at a contrast ratio of at least 3 against the fill; below that it tints the fill instead.
  Below 50% opacity the text sits on the artwork: without a `textColor`, presets that fill with
  the accent (`classic`, `vibrant`, `pill`) draw it white, and a preset without its own text
  shadow gains `minimal`'s (0, 1, blur 2, 85% black) unless `shadow` is `false`. A source chip
  keeps no text shadow, since it is its own solid fill.
- `items` holds one entry per badge: `enabled`, `position`, optional `accentColor` and `showIcon`,
  and optional uploaded-image references (see below). `order` ranks badges that share a position;
  an empty list means registry order.
- Two combined badges repeat what standalone badges show. While `resolution_hdr` is enabled,
  clients hide `resolution` and `hdr`; while `resolution_hdr_audio` is enabled, they hide
  `resolution`, `hdr`, `audio` and `resolution_hdr`. The hidden badges keep their stored
  `enabled` value, so turning the combined badge off brings them back.

## Positions and the status corner

A badge sits in one of five places: `top-left`, `bottom-left`, `bottom-right`, or a rail centred on
the `left-edge` or `right-edge`. A corner draws at most three badges and a rail four; the rest are
dropped rather than overlapping. The two bottom corners share the bottom edge row by row, counted
from the bottom: a badge shares its width only with the badge at the same height in the other
corner, so a long badge in one corner never shortens a badge in the other that has room beside it.
A pair too wide for the card wraps, the right badge onto a line of its own, so only a badge wider
than the card on its own is cut short.

The top-right corner belongs to the watch-status indicator, and no badge is drawn there. The
schema still accepts `top-right` because documents stored before settings revision 25 use it: a
client draws such a badge on the `right-edge` rail and writes `right-edge` when it saves. The top
badge row stops short of the corner so a long badge never runs under the indicator.

The indicator shows a check on a watched title and the number of episodes left on a started series
or season, and nothing on anything else. Every poster card draws it, whether or not badges are on,
and wide cards never do. "Started" means the profile has watched at least one episode and has not
finished; the counts come from `user_state.watched_count` and `user_state.unplayed_count`, which the
v2 catalog sends only for a series or season the profile has not finished. By default an untouched
show shows nothing, so a library of new shows is not covered in numbers. A profile that turns on
`ui.card_unstarted_episode_counts` (settings revision 34; only the web reads it so far) also sees
the episode count on a series or season it has not started (`watched_count` 0). Only those posters
read the setting, so it costs the other cards nothing.

## Uploaded images

An administrator can upload images (PNG, JPEG or WebP, up to 4 MiB) to a server-wide library of up
to 256 images. Silo re-encodes each one as WebP fitted within 600 by 300 pixels and stores it under
the `overlay-images/` blob prefix, keyed by the SHA-256 of the stored bytes, so the reference names
the content and `GET /api/v2/overlay-images/{ref}` can be cached forever. The overlay-config
endpoint lists the library, and `supports_overlay_images` on the settings contract capabilities
says whether the server has one. Silo ships no logo artwork of its own: rating and format owners
restrict their marks, and an uploaded image is the administrator's to license.

A badge uses images two ways:

- `image` draws the image in the icon's place, beside the label. On a rating badge the image
  stands for the source, so the label drops the mark and shows only the score.
- `valueImages` maps a value key to an image that replaces the whole badge while the badge shows
  that value. The image is drawn about 1.6 times the height of the text badge it replaces.

An image that no longer loads (the administrator deleted it) falls back to what the badge draws
without it.

### Value keys

Keys are the values the API sends, not the labels a client formats from them, so every client
matches the same keys:

| Badge | Key |
|---|---|
| `resolution` | `overlay_summary.resolution`, such as `2160p` or `1080p` |
| `hdr` | `overlay_summary.hdr`, such as `DV`, `DV HDR10`, `HDR10`, `HLG` |
| `resolution_hdr` | the resolution and HDR keys joined by a space (`2160p DV HDR10`), or the resolution alone |
| `resolution_hdr_audio` | the resolution, HDR and audio keys the file has, joined by a space (`2160p DV HDR10 Atmos`, `1080p TrueHD`) |
| `audio`, `audio_channels`, `video_codec`, `container`, `aspect_ratio`, `release_type`, `edition` | the `overlay_summary` field of the same name |
| `content_rating`, `original_language`, `studio`, `network` | the item field of the same name |
| `show_status` | the normalized status: `Returning`, `Ended`, `Cancelled` or `Upcoming` |

Ratings, runtime, year, advisory age, the multi-audio and subtitle flags, and request status take
no value images: their values are continuous or carry a single meaning.

## Compatibility

Settings revision 25 added the edge positions, the `plate` and `band` presets, `style`, and the
image references. A server below revision 25 rejects a document that uses any of
them, so a client writes them only when the server advertises revision 25 or later; the web client
otherwise maps the edge rails back to the corner on the same side and drops the rest.

Settings revision 26 added the `resolution_hdr_audio` badge. A server below revision 26 rejects a
document that contains it, so a client offers that badge only when the server advertises revision
26 or later.

Settings revision 29 added the `availability` badge. A server below revision 29 rejects a document
that contains it, so a client offers that badge only when the server advertises revision 29 or
later.

Settings revision 38 added `ui.custom_card_overlays` (`contracts/settings/v1/schemas/custom-card-overlays.json`,
marked `server_local: true`), a separate sparse profile override map for server-defined custom overlays
(`custom:<slug>`). Keeping custom overrides out of `ui.card_overlays` guarantees that older clients cannot
strip or overwrite custom overlay preferences when they save built-in badge settings.

## Custom overlays

Administrators and external integrations (such as Kometa) can define up to 32 server-wide custom card
overlays via `/api/v2/admin/overlays` (with at most 8 rule-backed overlays). The Admin Appearance page lists
defined overlays so administrators can toggle defaults, adjust positions, trigger rule refreshes, or remove
overlays; authoring rules and syncing item lists happens through the v2 API. Each custom overlay separates
**membership** (`source`) from **presentation** (`label_mode`):

- `source`:
  - `items`: explicit title list synced via `PUT`/`PATCH /api/v2/admin/overlays/{slug}/items` (up to 20,000 items),
    accepting `content_id`, `imdb_id`, `tvdb_id`, or `{tmdb_id, type}` (reporting missing and ambiguous matches).
    Writes are diff-only so unchanged syncs produce zero tuple churn.
  - `collection`: live read against a visible stored manual or list-synced library collection (`library_collection_items`)
    with no duplicate membership rows. Smart collections are rejected in favor of `rule`.
  - `rule`: non-personalized catalog `QueryDefinition` (filters + sort + optional Top-N limit, up to 50,000 rows
    or 10,000 when ranked) materialized asynchronously into `custom_overlay_items` by `overlays.RuleRefresher`
    using PostgreSQL transaction-scoped advisory slot locks (max 2 cluster-wide concurrent refreshes, generation
    fencing, temp-table diff-only publication, and isolated `custom_overlay_refresh_state` so background refreshes
    never bump editor ETags).
  - `all`: client-evaluated over every movie/series card (optionally scoped by `media_scope`) with zero DB rows —
    paired with `label_mode: "field"` to turn any of the 24 allowlisted `CatalogItem`/`OverlaySummary` fields
    (`genre`, `studio`, `network`, `release_date`, `type`, `video_codec`, `edition`, etc.) into a
    custom badge or `value_images` logo mapping.
- `label_mode`: `static`, `rank`, or `field`.
- **Viewer access isolation**: card reads resolve custom badges in one batched composite-index query per response.
  Rule overlays store `published_query_definition` and `published_label_mode` atomically alongside the published
  rows; narrowed viewers authorize against the published definition and pin `published_generation` in SQL so an
  unpublished or cap-failed rule edit never exposes stale Top-N or file-filtered rows. A rule that ranks, sets a
  limit, filters on files, or names `library_ids` reaches a viewer with a library allow-list only when every
  library it covers is one that viewer may open (including allowed libraries the profile hid itself), so no badge
  reveals that a visible title also sits in a withheld library. `collection` overlays
  follow catalog visibility and placement library access rules. `GET /api/v2/settings/overlay-config` omits
  broken collection overlays and deleted image references so clients fall back to text badges without requesting
  missing image URLs.
- **Zero idle overhead**: servers with no `items`/`collection`/`rule` overlays skip the badge query completely.
