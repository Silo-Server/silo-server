# Images API

> **API lifecycle:** this documents the stable `/api/v2` native contract, which locks with Silo
> 1.0. See [the native API contract](architecture/api-contract.md).

Silo caches artwork at a fixed ladder of widths and returns a URL for one of them.
The URL is either a direct object-storage URL or a signed server route. By default the server picks the width from context — card rows get
narrow images, hero areas get wide ones. A client that knows better can ask for a
specific size instead.

A page on another origin can read the signed server route, item posters and overlay
images, refusals included, and so draw them to a canvas or WebGL texture
(`crossorigin="anonymous"`): every native answer carries `Access-Control-Allow-Origin: *`
([api-contract](architecture/api-contract.md#browser-origins)). A direct object-storage URL
follows the bucket's own CORS policy. Silo sets `*` on the buckets it configures, except
those whose provider manages CORS itself, such as Cloudflare R2 with token authentication.

Commands and paths in this document are relative to the repository root.

## The parameter

Add `image_size` to a request. It applies to the whole response: every artwork
URL in the body is resolved at that size, so a screen never mixes resolutions.

```http
GET /api/v2/catalog?image_size=large
GET /api/v2/catalog/items/{id}?image_size=small
GET /api/v2/home/sections?image_size=medium
```

Accepted values are `small`, `medium`, `large`, and `original`. The enum is part of
the contract, so anything else is rejected by request validation as
`422 validation_failed` — a typo is a client bug, and quietly serving a default
would hide it behind artwork that is merely the wrong resolution.

Omitting the parameter keeps the server's per-context defaults, described
below.

The parameter is accepted on:

- catalog browse and query
- item detail and watch detail
- seasons, a single season, and episodes
- home and library sections, including single-section items and the home
  layout's included sections (`getHomeLayout` with `include_items`)
- the personal lists: `/api/v2/favorites`, `/api/v2/watchlist`, and `/api/v2/history`
- shuffles, the not-interested list, and notification series
- the recommendation reads: discover, For You, a recommendation section,
  because-watched, popular, recently added, similar, similar users, the taste
  seed grid, Watch Tonight and Watch Tonight cards

The item versions list and the beta manga-file and audiobook-group lists accept
it as well. Other JSON `/api/v2` operations reject it as an unknown query
parameter with `422 validation_failed`.

Within item detail this covers cast and crew headshots too: they follow the
`profile` ladder, which has no wide rung, so `large` and `medium` land on the
same 500px image. Without the parameter they are that 500px image as well.

Without the parameter, an episode still standing in for a backdrop in a section
hero or Continue Watching uses the widest still rung that fits, 1280px. A
Continue Watching or Next Up episode card shows a still only when its season
and series have no backdrop (see below).

The `/api/v2/catalog/people` operations do **not** take the parameter — their headshots are
always the 500px variant. Browsing a person's filmography does honor it, because
that is `GET /api/v2/catalog?source=person` rather than a person operation.

On the personal lists the per-slot defaults are asymmetric — a 500px poster
beside a 300px backdrop — so an explicit size changes both, not just the one that
looks wrong.

Watch Tonight cards carry each cast member's `photo_url` on the profile ladder:
500px without a size, like item detail.

## Per-slot widths

One size for a whole response cannot serve a screen that draws one image of an
item large and another small: a TV home row shows each item's poster as a card
and its backdrop full-screen behind the row when the card has focus. Wherever
`image_size` is accepted, a client can instead give the width in device pixels
it draws each slot at:

| Parameter | Slot |
| --- | --- |
| `poster_width` | every `poster_url` |
| `backdrop_width` | every `backdrop_url` and `backdrop_urls` entry |
| `logo_width` | every `logo_url` |
| `still_width` | an episode row's or a local extra's `still_url` |
| `photo_width` | a cast or crew `photo_url` |

```http
GET /api/v2/home/sections?image_size=medium&backdrop_width=2688&logo_width=1760
```

The server returns the narrowest cached size at least that wide on the image's
own ladder, including sizes `image_size` cannot name (a 1000px backdrop slot gets
the 1280px rung), and the original when every size is narrower. A slot is named
for the field, not the image in it: an episode's `backdrop_url` often holds its
still, and `backdrop_width` resolves it on the still ladder. A slot width
overrides `image_size` for that slot; slots without one keep `image_size`, or the
per-context default when it is absent too. Widths run from 1 to 7680; anything
else is `422 validation_failed`. Artwork a metadata plugin hosts has no fixed
widths and gets a semantic hint instead; a headshot keeps the `large` hint cast
lists already use unless its width needs the original. Where a listing's continuation cursor
is bound to `image_size`, it is bound to the widths too.

## Widths

| Image type | `small` | `medium` | `large` | `original` |
| --- | --- | --- | --- | --- |
| poster | 300 | 500 | 1000 | up to 3840 |
| still | 300 | 500 | 1280 | up to 3840 |
| backdrop | 300 | 1920 | 2560 | up to 3840 |
| logo | 500 | 500 | 1280 | up to 3840 |
| profile | 300 | 500 | 500 | up to 3840 |
| banner | 500 | 500 | 1000 | up to 3840 |
| thumb | 300 | 500 | 1280 | up to 3840 |
| clearart | 500 | 500 | 1000 | up to 3840 |
| disc | 300 | 500 | 1000 | up to 3840 |

The last four rows are the [extended item artwork](#extended-item-artwork); only
`/api/v2` lists them.

`medium` is the width the server chose before this parameter existed, which is
why it is not always the middle rung. `large` is the widest cached size, except
for logos, which also have a 1920px size that only `logo_width` reaches: a width
from 1281 to 1920 gets it, enough for a title logo on a 4K TV. An image narrower
than a size is stored at its own width and never enlarged. `original` is the
cached original at the source's full resolution, re-encoded as WebP and capped on
ingest at 3840px on its longest edge — it is not the provider's untouched file. An SVG source, such
as a TMDB logo, has no resolution of its own and is drawn at 3840px on its
longest edge.

Artwork hosted by a metadata plugin rather than cached in the bucket has no
fixed width. For those the size is forwarded to the plugin as a semantic variant
hint — `card`, `featured`, `large`, or `original`, out of the SDK's open
`card`/`featured`/`large`/`full`/`original` vocabulary — and the plugin picks the
closest image it has, so the widths above are indicative rather than exact.

Do not hardcode this table. Read it from the capability endpoint: the ladder is
allowed to change, and the endpoint is generated from it.

The capability response also includes `storage_backend` (`local` or `s3`) and
`delivery` (`server` or `direct`). Local artwork URLs are root-relative signed
routes such as `/api/v2/artwork/{key}`. They return `404` for an invalid or
expired signature, `503` for a storage failure, support `HEAD`, `Range`, and
`ETag`, and enqueue repair for a missing revisioned cache object.

Clients can cache image bytes by URL. A revisioned artwork URL, whose filename
carries a content revision such as `w500.<revision>.webp`, or a versioned avatar
URL, whose directory carries one (`profile-avatars/<user>/<profile>/<revision>/w256.webp`), stays the same for a
72-hour window on every server and works for the artwork lifetime past the
window, which is 4 hours at the default of `s3.metadata_presign_expiry` and
never more than 4 hours for a link held for the window. A freshly signed link
therefore works for between 4 hours and 3 days 4 hours after it is handed out. Just after
a window boundary a server that remembers a link for a few minutes can hand out
the previous window's link for up to about 5 minutes, and that link has up to 5
minutes less than 4 hours left. A copied link works for at most 3 days 4 hours.
S3 presigned URLs follow the same rule. Cloudflare token URLs change every
quarter of the token lifetime, or every token lifetime minus 4 hours when that
is larger, up to the 72-hour window; a token lifetime under 5 hours 20 minutes
leaves a link with less than 4 hours. The path identifies the bytes and the query only
authorizes, so a client may key its cache of revisioned artwork by path to keep
entries across the window change.

Other artwork URLs change every 15 minutes or sooner at the default lifetime: a catalog
file without a revision, and a legacy chapter thumbnail. A library
poster uploaded before posters were versioned is replaced in place at one key, so
on S3 and token links each read at least one second after the last gets a new URL,
and a local link changes every 15 minutes and revalidates with its `ETag`. A link
requested for less than the default lifetime, such as a legacy profile avatar (15 minutes)
or a chapter thumbnail pushed in a playback event, takes no window: a local link
works for that lifetime plus up to one 15-minute
bucket, an S3 link for exactly that lifetime, and a token link for the token
lifetime. A profile avatar is never a token link. How a replaced or removed
avatar is kept and deleted is in [blob storage](architecture/blob-storage.md#delivery).

A link's `exp` limits cold reads at the origin. It does not recall bytes a
client or a shared cache already holds, so each response carries its own
`Cache-Control`:

- `public, max-age=2592000, immutable` for catalog artwork, new admin
  collection uploads, versioned library posters, chapter and marker thumbnails
  named by a digest, and seek-preview sheets, which a shared cache may keep for 30
  days;
- `private, max-age=604800, immutable` for new personal collection uploads and
  versioned avatars, which only the requesting client keeps, for 7 days;
- no long lifetime for any other key. The local route answers
  `private, max-age=<remaining>, immutable` for a key with a revision and
  `private, no-cache` otherwise (a key under `profile-avatars/` that is not a
  versioned avatar always answers `private, no-cache`); an S3 object answers
  with the header it was stored with and has none if it was stored without one.

S3 objects carry the header from the upload that stores them; objects stored
before the header was added keep none, and a header-less object limits only how
long a URL is reused. Offline-download artwork answers the private 7-day value,
and branding and overlay images the public 30-day value.

## Profile avatars

`GET /api/v2/profiles` returns `farm_avatars_supported: true` when the client
can offer these presets. Hide the picker when the flag is absent. The upload
capability, `avatar_upload_enabled`, is independent.

Before or after profile selection, a signed-in client can discover the picker
with `GET /api/v2/profiles/avatar-catalog?locale=fr-CA`. The optional BCP 47
tag selects localized labels, with English as the default and fallback.
For example, the first preset in a French response looks like this (abridged):

```json
{
  "categories": [
    {
      "id": "animals",
      "label": "Animaux",
      "presets": [
        {
          "id": "farm-cow",
          "label": "Vache",
          "url": "/profile-avatars/farm-cow.png",
          "image_url": "/api/v2/profile-avatars/farm-cow.<revision>.png?exp=…&sig=…"
        }
      ]
    }
  ]
}
```

Display categories and presets in response order. Treat IDs as stable across
languages and releases. Load `image_url`, resolved against the configured
server, including its base path. Each PNG is 256 by 256 pixels. A server that advertises
farm avatars but returns 404 for the catalog supports the original 40 presets.
Use that bundled list as a fallback. Preserve saved avatars outside that list.

`image_url` and a preset's `avatar_url` are signed links to
`GET /api/v2/profile-avatars/{id}.{revision}.png`. Only a signed-in caller is
given one. The image request itself takes no credentials, because browsers and
native image loaders send none, so anyone holding a link can open it until it
expires. A link stays the same for up to 72 hours and its picture never changes,
so cache the image under the path without its query. An invalid or expired link,
or a picture this server's build does not hold, is `404` with
`Cache-Control: no-store`; read the profile or the catalog again for a new link.
A server without `image_url` has only the public path below.

`url` and the public `/profile-avatars/{id}.png` files are deprecated. They need
no sign-in, answer with a `Deprecation` header, and stay for released apps that
build that path themselves. Jellyfin clients read avatars through the
[Jellyfin user image route](jellycompat-api.md), which stays public as those
clients require.

Send `avatar` as `preset:<id>` on profile creation or update. Profile and
admin responses return the same reference (for example, `preset:farm-cow`),
`avatar_source` set to `preset`, and a signed, server-relative `avatar_url`.

The server maps old numbered and DiceBear presets to an animal by profile ID
on reads and writes. Renaming a profile keeps its animal. A user can replace
it with any preset or upload. Omit `avatar` on unrelated edits, send
`null` to clear it, and use the avatar upload operation for custom images.
An empty profile picture leaves clients free to show initials.

## Capability endpoint

```http
GET /api/v2/images/capabilities
```

`getImageCapabilities` returns an `ImageCapabilities` document. It supports
`If-None-Match` and answers `304` when the caller's copy is current.

```json
{
  "revision": "opaque-capability-revision",
  "state": "available",
  "allowed": true,
  "param": "image_size",
  "slot_width_params": {
    "poster": "poster_width",
    "backdrop": "backdrop_width",
    "logo": "logo_width",
    "still": "still_width",
    "photo": "photo_width"
  },
  "season_list_artwork_param": "include_artwork",
  "episode_still_provenance": true,
  "episode_parent_artwork": true,
  "extended_item_artwork": true,
  "sizes": ["small", "medium", "large", "original"],
  "widths": {
    "poster": { "small": 300, "medium": 500, "large": 1000 },
    "backdrop": { "small": 300, "medium": 1920, "large": 2560 },
    "still": { "small": 300, "medium": 500, "large": 1280 },
    "logo": { "small": 500, "medium": 500, "large": 1280 },
    "profile": { "small": 300, "medium": 500, "large": 500 },
    "banner": { "small": 500, "medium": 500, "large": 1000 },
    "thumb": { "small": 300, "medium": 500, "large": 1280 },
    "clearart": { "small": 500, "medium": 500, "large": 1000 },
    "disc": { "small": 300, "medium": 500, "large": 1000 }
  },
  "original_max_width_px": 3840,
  "storage_backend": "s3",
  "delivery": "direct"
}
```

Read `state` before sending `image_size`: anything other than `available` means the
server will not honor the parameter, so keep using its per-context defaults.

## Publication and fallback

Catalog reads select cached artwork from durable publication records. They
never issue storage HEAD requests or fetch artwork delivery URLs. The publisher
records the exact variant keys after every upload succeeds; a rung a ladder
change added is advertised only once a publication includes it. The revision remains part of each key, so an old
manifest cannot establish availability for new artwork. Silo is the only writer
to the assets store and deletes a revision only after retiring it, so a
published key is served as stored on every backend.

On every storage backend, a size the artwork's revision did not publish, such as
a rung a ladder change added that the ladder backfill has not generated yet,
resolves to a smaller size it did publish. Legacy artwork without a
publication manifest uses an established smaller size until the ladder backfill
regenerates it. The 1920px logo is the exception: a logo without it resolves to the
original, so a `logo_width` request keeps its sharpness while the backfill runs. A
logo the backfill cannot fetch again, such as an uploaded one, keeps serving the
original. If none remain, the URL is empty and the client should display
its placeholder. Images can still fail at a particular client or CDN edge; this
must not prevent rendering titles, episode counts, progress, or navigation.

`image_size=large` expresses the preferred size; the response may contain a
smaller variant. The server caches resolved artwork URLs for at most five minutes
so regenerated artwork becomes visible without waiting for signature expiry.
Cold resolver caches read the same durable records and never rediscover image
availability through network probes.

## Artwork that is not cached yet

A metadata provider's artwork URL stays on an item until its image-cache job
stores a copy, and stays for good when caching fails or `metadata.cache_images`
is off. Until then the regular catalog reads (`/api/v2/catalog/...`, home
sections, collections, `GET /api/v2/watch/{id}`) return that URL as stored, for
example an `https://image.tmdb.org/...` address, or the URL a metadata plugin
resolves its path to. The width ladder above does not apply to it: the server
passes the URL through and the client loads it from the provider's host. A
client that cannot reach a provider shows its placeholder until the art is
cached.

### Admin poster URLs

The admin reads a monitoring tool uses follow a stricter rule: `poster_url` on
`GET /api/v2/admin/sessions` rows, on the rows embedded in
`session.started`, `session.paused` and `session.resumed` events, and on
`GET /api/v2/admin/catalog/items` items is always a path on this server, and
absent only when the title has no poster. `GET /api/v2/profiles/household/sessions`
reads the same session rows, so a household manager's session list follows the
rule too. An episode carries its series'
poster. `GET /api/v2/admin/catalog/capabilities` reports `item_posters: true`
when the server applies this rule.

- Cached art resolves to the signed `/api/v2/artwork/...` route of its
  card-size stored object on every storage backend. With S3-compatible storage
  that route reads the object through this server, even though catalog reads
  hand out the store's direct URL.
- Art that is not cached yet resolves to a signed link to
  `GET /api/v2/item-posters/{content_id}` (`getItemPoster`). The link signs the
  item's content ID and an expiry, never a URL. Each request looks up the
  item's current poster: cached art is read from the artwork store and served
  as `/api/v2/artwork/...` serves it, answering `200` with its bytes, `304` to a
  matching `If-None-Match`, and `206` or `416` to a `Range`; art that is
  still remote is downloaded through the server and answered `200` with its
  bytes, and the item's image-cache job is queued.

URLs may be root-relative; resolve them against the server's base URL. The link
needs no credentials. A link to cached art follows the artwork rules above
for its key: for a revisioned poster it changes every 72 hours and works for up
to 3 days 4 hours, and for an unversioned poster it changes every 15 minutes
and works for 4 hours to 4 hours 15 minutes (`s3.metadata_presign_expiry` at
its default of 4 hours). A `getItemPoster`
link expires with the artwork lifetime (`s3.metadata_presign_expiry`, 4 hours
by default) and changes every 15 minutes, so it works for 4 hours to 4 hours
15 minutes. Read a fresh one from a later page or session row. A
`getItemPoster` link keeps working after the art is cached, answering with the
stored bytes from then on.

`getItemPoster` has its own budget per client address. The default allows
600 requests per minute with a burst of 400 so a dashboard can load a page of
posters. Admins can adjust `auth_endpoints.item_poster` in the rate limit
configuration. Requests over the poster or server-wide budget receive
`429 rate_limited` with `Retry-After`. Busy downloads or plugin lookups return
`503` with `Retry-After`.

An invalid or expired link, a missing item or poster, and a refused or failed
download all return `404`. Every download and redirect hop must reach a public
address, including URLs under the artwork store's direct URL prefix. The
server serves an image of up to 4 MiB from a link and checks the bytes for
JPEG, PNG, WebP or GIF; a larger original is refused, and that answer is kept
for five minutes, until the image-cache job stores resized copies. Stored art
is the server's own resized copy and skips those checks. See the [outbound address guard](architecture/outbound-address-guard.md#serving-catalog-artwork).

Concurrent requests for one item share one download, and a
server runs at most four at once. A server remembers a finished download for
five minutes and a failed one for 30 seconds, so repeating a link does not
repeat the request to the provider. An image over 4 MiB is not served from a
link and answers `404` until the image cache has stored it. From
`getItemPoster`, proxied and stored bytes carry
`Cache-Control: private, max-age=300`, since the link names whatever the
item's poster is now, and stored bytes also carry the object's `ETag`. The
signed `/api/v2/artwork/...` path keeps its own policy: a revisioned key is
`immutable` until the link expires. A redirect to a plugin's same-server path
is `no-store`.

### Admin request posters

A media request's title is usually not in the library, so its poster has no
catalog item to cache it. Admin request reads (`GET /api/v2/admin/requests`
and the admin approve, decline, cancel and retry responses) return
`poster_url` on each request with a TMDB poster: the path
`/api/v2/admin/requests/{id}/poster` (`getAdminRequestPoster`).
`GET /api/v2/admin/requests/capabilities` reports `request_posters: true` when
the server returns it.

This URL follows a different rule from the catalog and session posters above:

- It needs the credentials that read the row: an admin session, an admin API
  key, or a key with the `admin:monitor:read` scope. Do not send those
  credentials to the catalog and session poster URLs, which are signed links
  that authorize themselves.
- It never expires, so a tool can store it with the request.

The route downloads the request's TMDB poster (`w500`) through the server and
answers `200` with its bytes, with the limits above: the shared download slots
and five-minute memory, the 4 MiB cap, the image check, and the
`auth_endpoints.item_poster` budget per client address. Each request also
counts against the caller's account budget, as any authenticated request does.
A missing request, a request without a TMDB poster and a failed download answer
`404`; busy downloads answer
`503` with `Retry-After`. The route reads the stored request only, so it keeps
answering while requests are turned off. Silo's own request pages still load
TMDB images directly.

## Season selectors without artwork

`GET /api/v2/catalog/series/{id}/seasons?include_artwork=false` (`listSeriesSeasons`)
skips poster URL preparation and omits `poster_url` and `poster_thumbhash` from each
season. Season metadata, counts, and user data are unchanged. The default is `true`.
Invalid boolean values return `422 validation_failed`.

The images capability response advertises this option as
`"season_list_artwork_param": "include_artwork"`. tvOS uses it for text-only
season selectors; clients that render season posters should keep the default. See
the [season-list contract](catalog-api.md#season-list-artwork) for the full
response semantics.

## Extended item artwork

`"extended_item_artwork": true` means movie and series detail
(`getCatalogItem`) can carry artwork beyond the poster, backdrop and logo:

| Field | Image |
| --- | --- |
| `banner_url`, `banner_thumbhash` | A wide banner strip (Kodi `banner.jpg`, about 1000x185) |
| `thumb_url`, `thumb_thumbhash` | A 16:9 landscape thumb, which usually carries the title (Kodi `landscape.jpg`) |
| `clearart_url` | Transparent cut-out art with the title (Kodi `clearart.png`) |
| `disc_url` | Transparent disc art (Kodi `disc.png`); movies only |
| `backdrop_urls` | Every backdrop in display order, `backdrop_url` first |

Each field is absent when the item has no such image. `backdrop_urls` lists only
`backdrop_url` when the item has one backdrop, and is absent when it has none.
Season and episode details carry none of these fields, and neither do catalog
cards. The URLs follow `image_size` like the other artwork on the detail; with no
size they resolve at `medium`.

Today the images come from local sidecar files next to the media (see
[local NFO metadata](architecture/local-nfo-metadata.md#sidecar-artwork-copy-into-the-s3-image-cache)). No
metadata plugin supplies them, so a library without such files has none.

## Episode still provenance

`"episode_still_provenance": true` means the server can say whether an episode
image is the episode's own still: `poster_is_episode_still` and
`backdrop_is_episode_still` on catalog cards and details, and
`still_is_episode_still` on episode rows. Responses carry these fields only where
the server knows the image's source; an absent field means unknown, even when the
capability is true. Clients that hide unwatched episode stills use them to keep
series and season artwork visible. See
[episode spoiler protection](catalog-api.md#episode-spoiler-protection).

## Episode parent artwork

`"episode_parent_artwork": true` means episode cards can carry their series'
and season's artwork next to their own: `series_poster_url`,
`series_backdrop_url` and `season_poster_url`, each with a matching
`*_thumbhash`. A client can draw an episode's hero from `series_backdrop_url`
without fetching the episode's detail, since an episode card's `backdrop_url`
is usually the episode still. In Continue Watching and Next Up rows,
episode cards instead carry the season backdrop as `backdrop_url`, or
the series backdrop when the season has none, and keep the still only when
neither exists. The poster fields follow
`poster_width` and the backdrop field follows `backdrop_width`, like
`poster_url` and `backdrop_url` on the same card.

A season backdrop comes from a metadata provider that has one, or from an
admin's pick, which locks the series' images. While they are unlocked,
refreshing or identifying the series replaces the season backdrop with the
provider's, or removes it when no provider has one. A pass that only fills
missing metadata leaves a stored season backdrop alone.

They appear on episode cards in Home and library sections (Continue Watching
and Next Up included), catalog browse and search, Watch Tonight, and on episode
detail (`getCatalogItem`). Each field is absent when the series or season has
no such image. There is no season backdrop field; Continue Watching and Next Up
rows show it as `backdrop_url`.

## Jellyfin compatibility

The Jellyfin-protocol surface maps its own `MaxWidth`/`MaxHeight`/`FillWidth`/
`FillHeight` parameters onto the same ladder. It serves the narrowest of `small`,
`medium` and `large` that is at least four fifths of the requested width on the
ladder of the image that serves the request (`Primary` is a poster, an episode
still or a headshot, and an item without the requested type can fall back to
another), and `original` when even `large` is narrower. A height counts as the
width it implies at that image's usual aspect ratio: 2:3 for posters and
headshots, 16:9 for stills, `Backdrop` and `Thumb`. `MaxWidth` and `MaxHeight`
bound the image, so with both the smaller width wins; `FillWidth` and
`FillHeight` describe a box the image covers, so the larger wins. With no
parameters, `Backdrop` is `medium` and every other type is `small`.

Movies and series advertise their banner, thumb, clear art and disc art under the
Jellyfin image types `Banner`, `Thumb`, `Art` and `Disc` in `ImageTags`, and every
backdrop in `BackdropImageTags`. `/Items/{id}/Images/Backdrop/{index}` serves the
backdrop at that position; see the
[Jellyfin compatibility API](jellycompat-api.md#extended-artwork).

A request whose tag names the image it is served gets the long cache header
that image's key earns, and the server streams stored images on a local store
and on S3 installs with token delivery; see
[Image delivery](jellycompat-api.md#image-delivery). When the server streams
a BoxSet's uploaded or collage image, it takes the same four-fifths rule over
its own renditions (`w500` and `w300` for a poster, `w1280` and `w300` for a
backdrop) and falls back to the original when that rendition is missing. A
request the server redirects gets the original.

The shared cached-artwork resolver applies the same persisted availability
selection to Jellyfin image URL resolution. Its protocol parameters and image
response shapes are unchanged; image fetching remains independent of catalog
metadata responses.

### Marker thumbnail lifecycle

Marker preview state is stored separately from embedded chapters. Served keys
share the protected chapter-image namespace, using
`chapter-images/{file_id}/marker-{occurrence_sha256}-{image_sha256}/w{width}.webp`.
The occurrence digest includes the file identity, path and exact kind/start/end;
the image digest makes uploads immutable even after worker lock loss.

The chapter-image URL resolver and collector also recognize marker references.
A database trigger clears stale marker metadata on file/range changes and queues
displaced images atomically, with at least 48 hours of grace and any later issued
URL deadline preserved. File deletion retains the existing namespace cleanup.
Width replacement keeps the previous image usable until the new image commits.
