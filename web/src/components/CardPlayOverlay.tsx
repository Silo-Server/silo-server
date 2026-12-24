import { useCallback } from "react";
import { BookOpen, Play } from "lucide-react";
import { useLocation } from "react-router";

import { MEDIA_CARD_CENTER_ACTION_CLASS } from "@/components/MediaCardArtwork";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { buildMediaPlayHref, isVideoWatchHref } from "@/lib/mediaNavigation";
import { parseWatchHref } from "@/pages/watchRouteHelpers";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";
import { cn } from "@/lib/utils";
import { useT } from "@/i18n";

interface CardPlayOverlayProps {
  contentId: string;
  title: string;
  type?: "movie" | "episode" | "audiobook" | "ebook";
  /** The book that an audiobook or ebook is an edition of. */
  workId?: string;
  libraryId?: number;
  size?: "standard" | "compact";
  onPlaybackStart?: () => void;
}

export default function CardPlayOverlay({
  contentId,
  title,
  type: mediaType = "episode",
  workId,
  libraryId,
  size = "standard",
  onPlaybackStart,
}: CardPlayOverlayProps) {
  const t = useT();
  const location = useLocation();
  const playbackController = useWatchPlaybackController();
  const reads = mediaType === "ebook";
  const watchHref = buildMediaPlayHref({ contentId, type: mediaType, libraryId, workId });

  const handleClick = useCallback(
    (event: React.MouseEvent<HTMLAnchorElement>) => {
      event.stopPropagation();
      if (
        event.defaultPrevented ||
        event.button !== 0 ||
        event.metaKey ||
        event.altKey ||
        event.ctrlKey ||
        event.shiftKey
      ) {
        return;
      }

      onPlaybackStart?.();
      // An audiobook plays on the page of its book, and an ebook opens in the reader.
      const parsed = isVideoWatchHref(watchHref) ? parseWatchHref(watchHref) : null;
      if (!parsed) return;

      event.preventDefault();
      playbackController.startPlayback(
        {
          contentId: parsed.contentId,
          fileId: parsed.fileId,
          libraryId: parsed.libraryId,
          restart: parsed.restart,
          returnHref: `${location.pathname}${location.search}`,
        },
        "viewer",
      );
    },
    [location.pathname, location.search, onPlaybackStart, playbackController, watchHref],
  );

  return (
    <ViewTransitionLink
      to={watchHref}
      onClick={handleClick}
      aria-label={t(reads ? "web.home.continueWatching.readTitle" : "web.item.card.play", {
        title,
      })}
      className={cn(MEDIA_CARD_CENTER_ACTION_CLASS, size === "compact" ? "h-6 w-6" : "h-9 w-9")}
    >
      {reads ? (
        <BookOpen className={size === "compact" ? "h-2.5 w-2.5" : "h-[15px] w-[15px]"} />
      ) : (
        <Play
          // eslint-disable-next-line silo/no-physical-direction -- centres the play triangle, which doesn't mirror
          className={cn("ml-px", size === "compact" ? "h-2.5 w-2.5" : "h-[15px] w-[15px]")}
          fill="currentColor"
        />
      )}
    </ViewTransitionLink>
  );
}
