import type { BrowseItem } from "@/api/types";
import ItemCard from "@/components/ItemCard";
import MediaCarousel from "@/components/MediaCarousel";
import RefreshFailedNotice from "@/components/RefreshFailedNotice";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { useUICustomization } from "@/hooks/useUICustomization";
import { useT } from "@/i18n";
import { carouselCardWidthClasses } from "@/lib/uiCustomization";

/**
 * The episodes saved to the watchlist, above its titles under All Media. The
 * catalog lists titles and episodes separately, so the grid below can't hold
 * them; "Explore all" opens every saved episode when the row is cut short.
 * When the latest read failed, the row says so above the episodes it still has.
 */
export default function WatchlistEpisodesRow({
  items,
  loading,
  hasMore,
  viewAllHref,
  failed,
  error,
  retrying,
  onRetry,
}: {
  items: BrowseItem[];
  loading: boolean;
  hasMore: boolean;
  viewAllHref: string;
  failed: boolean;
  error: unknown;
  retrying: boolean;
  onRetry: () => void;
}) {
  const t = useT();
  const { prefs, quickActionMode } = useOverlayPrefs();
  const { cardPresentation } = useUICustomization();

  return (
    <>
      {failed ? (
        <RefreshFailedNotice
          message={t("detail.error.loadEpisodes")}
          error={error}
          onRetry={onRetry}
          retrying={retrying}
        />
      ) : null}
      {loading || items.length > 0 || hasMore ? (
        <MediaCarousel
          title={t("web.catalog.mediaType.episodes")}
          loading={loading}
          viewAllHref={hasMore ? viewAllHref : undefined}
          edgePadding={false}
        >
          {items.map((item) => (
            <div
              key={item.content_id}
              className={carouselCardWidthClasses(cardPresentation.poster_size)}
            >
              <ItemCard item={item} overlayPrefs={prefs} quickActionMode={quickActionMode} />
            </div>
          ))}
        </MediaCarousel>
      ) : null}
    </>
  );
}
