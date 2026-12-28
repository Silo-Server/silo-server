import { Bookmark, BookmarkCheck, Loader2, Plus } from "lucide-react";
import type { RequestMediaResult } from "@/api/types";
import { cn } from "@/lib/utils";
import {
  formatMediaType,
  formatRequestReason,
  requestDetailHref,
  tmdbImageURL,
} from "@/lib/mediaRequests";
import { carouselCardWidthClasses } from "@/lib/uiCustomization";
import { usePluginTitle } from "@/hooks/queries/useRequestSystem";
import { useUICustomization } from "@/hooks/useUICustomization";
import MediaCardArtwork, {
  MEDIA_CARD_CAPTION_CLASS,
  MEDIA_CARD_CENTER_ACTION_CLASS,
  MEDIA_CARD_META_CLASS,
  MEDIA_CARD_TITLE_CLASS,
} from "@/components/MediaCardArtwork";
import { RequestPhaseBadge } from "@/components/requests/RequestPhaseBadge";
import { Badge } from "@/components/ui/badge";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import {
  mediaItemMenuIconClassName,
  mediaItemMenuTriggerClassName,
} from "@/components/mediaItemMenuTrigger";
import { useT } from "@/i18n";

// The badge takes the top-right corner and truncates when the card is narrow.
const BADGE_CLASS = "ms-auto max-w-full shrink-0";

export interface RequestPosterCardProps {
  item: RequestMediaResult;
  /**
   * Called when the hover watchlist action is clicked; it reads
   * item.in_watchlist. Omit to suppress the action.
   */
  onToggleWatchlist?: () => void;
  /** Disables the hover watchlist action while a change is in flight. */
  isWatchlistPending?: boolean;
  /** When true, fills the parent (use inside grids). Default: the viewer's carousel card width. */
  fluid?: boolean;
}

/** A TMDB title. Open its detail page to see all requests and actions. */
export default function RequestPosterCard({
  item,
  onToggleWatchlist,
  isWatchlistPending,
  fluid,
}: RequestPosterCardProps) {
  const t = useT();
  const plugin = usePluginTitle(item);
  const record = plugin?.record;
  const requestable = plugin?.requestable ?? item.request.requestable;
  const available = item.availability === "available";
  const { title, media_type: mediaType, year, poster_path: posterPath } = item;
  const href = requestDetailHref(mediaType, item.tmdb_id);
  const { cardPresentation } = useUICustomization();
  const meta = [formatMediaType(mediaType), year].filter(Boolean).join(" · ");
  const label = t("web.requests.card.label", { title, meta });

  return (
    <div
      className={cn(
        "media-card group/card",
        fluid ? "w-full" : carouselCardWidthClasses(cardPresentation.poster_size),
      )}
    >
      <div className="group/media relative">
        <ViewTransitionLink
          to={href}
          aria-label={label}
          className="block overflow-hidden rounded-xl"
        >
          <MediaCardArtwork
            src={tmdbImageURL(posterPath)}
            alt={title}
            mediaType={mediaType}
            lazy
            dim={!requestable}
          />
        </ViewTransitionLink>
        {record || available || !requestable ? (
          <div className="pointer-events-none absolute inset-x-2 top-2 z-10 flex items-center">
            {record ? (
              <RequestPhaseBadge record={record} overlay className={BADGE_CLASS} />
            ) : (
              <Badge
                variant={available ? "secondary" : "outline"}
                className={cn(
                  BADGE_CLASS,
                  "shadow-sm backdrop-blur-md",
                  !available && "text-muted-foreground bg-background/85",
                )}
              >
                <span className="truncate">
                  {available
                    ? t("web.requests.status.available")
                    : formatRequestReason(item.request.reason)}
                </span>
              </Badge>
            )}
          </div>
        ) : null}
        {onToggleWatchlist ? (
          // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
          <div className="absolute right-1.5 bottom-1.5 z-20 sm:right-2.5 sm:bottom-2.5">
            <WatchlistAction
              title={title}
              inWatchlist={Boolean(item.in_watchlist)}
              pending={Boolean(isWatchlistPending)}
              onToggle={onToggleWatchlist}
            />
          </div>
        ) : null}
      </div>
      <div className={MEDIA_CARD_CAPTION_CLASS}>
        <ViewTransitionLink to={href} dir="auto" className={MEDIA_CARD_TITLE_CLASS}>
          {title}
        </ViewTransitionLink>
        <ViewTransitionLink to={href} className={MEDIA_CARD_META_CLASS}>
          {meta}
        </ViewTransitionLink>
      </div>
    </div>
  );
}

/** The centred hover Request action on a watchlist title's poster card. */
export function RequestAction({
  title,
  pending,
  disabled = false,
  onRequest,
}: {
  title: string;
  pending: boolean;
  /** Another request is on its way first. */
  disabled?: boolean;
  onRequest: () => void;
}) {
  const t = useT();
  return (
    <button
      type="button"
      disabled={pending || disabled}
      aria-label={
        pending
          ? t("web.requests.card.sendingFor", { title })
          : t("web.requests.card.requestTitle", { title })
      }
      onClick={(event) => {
        event.preventDefault();
        event.stopPropagation();
        onRequest();
      }}
      className={cn(
        MEDIA_CARD_CENTER_ACTION_CLASS,
        "h-9 gap-1.5 px-3.5 text-[0.75rem] font-semibold whitespace-nowrap hover:scale-105",
        // Keep the pending state in view after the pointer leaves the card.
        pending && "pointer-events-auto opacity-100",
      )}
    >
      {pending ? (
        <>
          <Loader2 className="size-3.5 animate-spin" aria-hidden />
          {t("web.requests.card.sending")}
        </>
      ) : (
        <>
          <Plus className="size-3.5 stroke-[2.5]" aria-hidden />
          {t("web.requests.request")}
        </>
      )}
    </button>
  );
}

/** The hover watchlist toggle in a TMDB title's poster corner. */
export function WatchlistAction({
  title,
  inWatchlist,
  pending,
  onToggle,
}: {
  title: string;
  inWatchlist: boolean;
  pending: boolean;
  onToggle: () => void;
}) {
  const t = useT();
  const Icon = inWatchlist ? BookmarkCheck : Bookmark;
  return (
    <button
      type="button"
      disabled={pending}
      aria-pressed={inWatchlist}
      aria-label={
        inWatchlist
          ? t("web.requests.card.removeFromWatchlist", { title })
          : t("web.requests.card.addToWatchlistFor", { title })
      }
      title={
        inWatchlist ? t("web.requests.card.onWatchlist") : t("web.requests.card.addToWatchlist")
      }
      onClick={(event) => {
        event.preventDefault();
        event.stopPropagation();
        onToggle();
      }}
      className={cn(
        mediaItemMenuTriggerClassName("poster"),
        inWatchlist && "text-primary",
        // Keep the pending state in view after the pointer leaves the card.
        pending && "pointer-events-auto opacity-100",
      )}
    >
      <Icon
        className={cn(mediaItemMenuIconClassName("poster"), inWatchlist && "fill-current/20")}
        aria-hidden
      />
    </button>
  );
}
