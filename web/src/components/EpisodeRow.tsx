import ViewTransitionLink from "@/components/ViewTransitionLink";
import { Play, Star } from "lucide-react";
import type { EpisodeListItem } from "@/api/types";
import CardOverlays from "@/components/overlays/CardOverlays";
import UnreadableFileBadge, { episodeFilesUnreadable } from "@/components/UnreadableFileBadge";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { overlayDataFromEpisodeListItem } from "@/lib/overlays";
import { useT } from "@/i18n";
import WatchProgressBar from "@/components/WatchProgressBar";
import EpisodeRangeBadge from "@/components/EpisodeRangeBadge";
import { episodeRangeCount, formatEpisodeNumberRange } from "@/lib/episodeRange";

interface EpisodeRowProps {
  episode: EpisodeListItem;
  rating?: number;
  watched?: boolean;
  progress?: number;
}

export default function EpisodeRow({ episode, rating, watched, progress }: EpisodeRowProps) {
  const t = useT();
  const fallbackTitle = t("web.detail.episodes.numbered", {
    episode: episode.episode_number,
  });
  const { prefs: overlayPrefs } = useOverlayPrefs();
  const isRange = episodeRangeCount(episode) > 1;
  const title = episode.title || fallbackTitle;
  const watchedState = watched ?? episode.user_data?.played ?? false;
  const derivedProgress =
    progress ??
    (() => {
      const position = episode.user_data?.position_seconds ?? 0;
      const duration = episode.user_data?.duration_seconds ?? 0;
      // Watched episodes store position 0; a nonzero position on a watched
      // episode is a rewatch in flight and should show its bar.
      if (duration <= 0 || position <= 0) {
        return undefined;
      }
      return Math.max(0, Math.min(100, (position / duration) * 100));
    })();

  const hasProgress = derivedProgress != null && derivedProgress > 0 && derivedProgress < 100;

  return (
    <ViewTransitionLink
      to={`/item/${episode.content_id}`}
      itemType="episode"
      className={`group hover:bg-accent/60 flex items-center gap-4 rounded-lg px-3.5 py-3 transition-colors duration-150 ${
        hasProgress ? "bg-accent/5" : ""
      }`}
    >
      {/* Episode number */}
      <div
        className={`min-w-7 shrink-0 text-center text-sm font-semibold whitespace-nowrap ${
          isRange ? "text-foreground" : "text-muted-foreground/50"
        }`}
      >
        {formatEpisodeNumberRange(episode)}
      </div>

      {/* Thumbnail */}
      <div className="bg-muted/50 relative h-20 w-[140px] shrink-0 overflow-hidden rounded-lg">
        {episode.still_url ? (
          <img
            src={episode.still_url}
            alt={title}
            className="h-full w-full object-cover transition-transform duration-300 group-hover:scale-[1.03]"
            loading="lazy"
            decoding="async"
          />
        ) : (
          <div className="text-muted-foreground/50 flex h-full w-full items-center justify-center">
            <Play className="size-6" />
          </div>
        )}
        <CardOverlays
          data={overlayPrefs ? overlayDataFromEpisodeListItem(episode) : null}
          prefs={overlayPrefs}
          userState={watchedState ? { played: true } : undefined}
          variant="wide"
          hasProgressBar={hasProgress}
        />
        {hasProgress && <WatchProgressBar percent={derivedProgress} />}
      </div>

      {/* Info */}
      <div className="min-w-0 flex-1">
        <div className="mb-0.5 flex items-center gap-2">
          <span className="text-foreground truncate text-sm font-semibold">{title}</span>
          {watchedState && (
            <svg
              className="text-success size-3.5 shrink-0"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="3"
              strokeLinecap="round"
              strokeLinejoin="round"
            >
              <polyline points="20 6 9 17 4 12" />
            </svg>
          )}
        </div>
        <div className="text-muted-foreground flex flex-wrap items-center text-xs">
          <EpisodeRangeBadge episode={episode} className="me-2" />
          {episode.air_date && <span>{episode.air_date}</span>}
          {episode.air_date && episode.runtime > 0 && (
            <span className="mx-1.5">{t("web.detail.separator.dot")}</span>
          )}
          {episode.runtime > 0 && (
            <span>{t("web.detail.episodes.runtimeMinutes", { minutes: episode.runtime })}</span>
          )}
          {episodeFilesUnreadable(episode) && (
            <>
              {(episode.air_date || episode.runtime > 0) && (
                <span className="mx-1.5">{t("web.detail.separator.dot")}</span>
              )}
              <UnreadableFileBadge />
            </>
          )}
        </div>
      </div>

      {/* Rating */}
      {rating != null && (
        <div className="flex shrink-0 items-center gap-1">
          <Star className="text-primary size-3 fill-current" />
          <span className="text-primary text-[0.8125rem] font-semibold">{rating.toFixed(1)}</span>
        </div>
      )}
    </ViewTransitionLink>
  );
}
