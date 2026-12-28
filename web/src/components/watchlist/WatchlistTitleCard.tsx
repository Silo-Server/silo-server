import { useState } from "react";
import type { WatchlistTitle } from "@/api/v2/watchlistTitles";
import MediaCardArtwork, {
  MEDIA_CARD_CAPTION_CLASS,
  MEDIA_CARD_META_CLASS,
  MEDIA_CARD_TITLE_CLASS,
} from "@/components/MediaCardArtwork";
import CardOverlays from "@/components/overlays/CardOverlays";
import { RequestDownloadBar } from "@/components/overlays/RequestDownloadBar";
import { RequestAction, WatchlistAction } from "@/components/RequestPosterCard";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { useMoreToRequest, usePluginTitle } from "@/hooks/queries/useRequestSystem";
import { numberText, useT } from "@/i18n";
import {
  formatMediaType,
  requestDetailHref,
  requestSearchHref,
  tmdbImageURL,
} from "@/lib/mediaRequests";
import {
  overlayDataFromWatchlistTitle,
  requestDownloadBarPercent,
  type CardOverlayPrefs,
} from "@/lib/overlays";
import { isOpenRecord, partPercent, recordText } from "@/lib/requestSystem";
import { cn } from "@/lib/utils";
import type { WatchlistTitleStatus } from "@/lib/watchlistTitles";

/**
 * A watchlist title the library doesn't have yet. The poster carries the
 * viewer's card overlays, with the request status as one of them; the caption
 * always says the full status in words, so the card reads the same with
 * overlays off. It opens the Discover title page and never offers Play.
 */
export default function WatchlistTitleCard({
  title,
  status: titleStatus,
  overlayPrefs,
  onRequest,
  isRequesting = false,
  requestDisabled = false,
  onRemove,
  isRemoving = false,
}: {
  title: WatchlistTitle;
  status: WatchlistTitleStatus;
  /** The viewer's overlay preferences; null while loading or with overlays off. */
  overlayPrefs: CardOverlayPrefs | null;
  /** Requests the title from the hover action; shown only on a requestable card. */
  onRequest?: () => void;
  isRequesting?: boolean;
  /** Another title's request is on its way first. */
  requestDisabled?: boolean;
  /** Removes the title from the watchlist from the hover corner action. */
  onRemove?: () => void;
  isRemoving?: boolean;
}) {
  const t = useT();
  const plugin = usePluginTitle(title, { poll: true });
  // A title with an open request can have more to ask for, which only the
  // plugin can say. The button shows on hover and focus, so it is asked then,
  // not for every card of the list.
  const [approached, setApproached] = useState(false);
  const open = plugin?.record !== undefined && isOpenRecord(plugin.record);
  // The watchlist also knows former TMDB IDs. A closed record for the
  // current ID only supersedes the watchlist if it is the same request.
  const watchlistOnly =
    title.request.reason === "already_requested" &&
    (title.request.request_id
      ? !plugin?.records.some((item) => item.id === title.request.request_id)
      : !open);
  const showPlugin = !titleStatus.attention && !watchlistOnly;
  const moreToRequest = useMoreToRequest(
    title,
    showPlugin && approached && open && plugin.requestable,
  );
  // A request can mix units (episodes, bytes, etc.). Only a single part
  // can describe the whole request with one progress bar.
  const record = showPlugin ? plugin?.record : undefined;
  const part = record?.parts?.length === 1 ? record.parts[0] : undefined;
  const progress =
    record?.phase === "working" && part?.phase === "working" ? partPercent(part) : undefined;
  const badge = record ? recordText(t, record) : titleStatus.badge;
  const status: WatchlistTitleStatus = record
    ? {
        ...titleStatus,
        badge,
        badgeIcon: null,
        caption:
          progress === undefined
            ? badge
            : [badge, t("web.common.format.percent", { percent: progress })].join(" · "),
        downloadPercent: progress,
      }
    : titleStatus;
  const requestable = showPlugin && (open ? moreToRequest : plugin?.requestable);
  const href = requestDetailHref(title.media_type, title.tmdb_id);
  const meta = [formatMediaType(title.media_type), title.year ? numberText(title.year) : null]
    .filter(Boolean)
    .join(" · ");
  const label = t("web.library.watchlist.cardLabel", { title: title.title, details: meta });
  const overlayData = overlayDataFromWatchlistTitle(title, status);
  const downloadPercent = overlayPrefs
    ? requestDownloadBarPercent(overlayData, overlayPrefs)
    : null;

  return (
    <div
      className="media-card group/card w-full"
      data-testid="watchlist-title-card"
      onPointerEnter={() => setApproached(true)}
      onFocus={() => setApproached(true)}
    >
      <div className="group/media relative">
        <ViewTransitionLink
          to={href}
          aria-label={label}
          className="block overflow-hidden rounded-xl"
        >
          <MediaCardArtwork
            src={tmdbImageURL(title.poster_path)}
            alt={title.title}
            mediaType={title.media_type}
            lazy
            dim={status.attention}
          >
            {downloadPercent !== null ? <RequestDownloadBar percent={downloadPercent} /> : null}
            {overlayPrefs ? (
              <CardOverlays
                data={overlayData}
                prefs={overlayPrefs}
                hasProgressBar={downloadPercent !== null}
              />
            ) : null}
          </MediaCardArtwork>
        </ViewTransitionLink>
        {requestable && onRequest ? (
          <RequestAction
            title={label}
            pending={isRequesting}
            disabled={requestDisabled}
            onRequest={onRequest}
          />
        ) : null}
        {onRemove ? (
          // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
          <div className="absolute right-1.5 bottom-1.5 z-20 sm:right-2.5 sm:bottom-2.5">
            <WatchlistAction
              title={title.title}
              inWatchlist
              pending={isRemoving}
              onToggle={onRemove}
            />
          </div>
        ) : null}
      </div>
      <div className={MEDIA_CARD_CAPTION_CLASS}>
        <ViewTransitionLink to={href} dir="auto" className={MEDIA_CARD_TITLE_CLASS}>
          {title.title}
        </ViewTransitionLink>
        <ViewTransitionLink to={href} className={MEDIA_CARD_META_CLASS}>
          {meta}
        </ViewTransitionLink>
        {/* With overlays off, the status is the only place the card says
            where the title stands. */}
        <p
          className={cn(
            "mt-1.5 truncate text-[0.75rem]",
            status.attention ? "text-amber-300" : "text-muted-foreground",
          )}
          data-testid="watchlist-title-caption"
        >
          {status.caption}
          {status.attention ? (
            <>
              {" · "}
              <ViewTransitionLink
                to={requestSearchHref(title.title, title.media_type)}
                className="font-medium underline underline-offset-2 hover:text-amber-200"
              >
                {t("web.library.watchlist.findIt")}
              </ViewTransitionLink>
            </>
          ) : null}
        </p>
      </div>
    </div>
  );
}
