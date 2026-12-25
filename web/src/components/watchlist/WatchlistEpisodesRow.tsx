import type { BrowseItem } from "@/api/types";
import ItemCard from "@/components/ItemCard";
import MediaCarousel from "@/components/MediaCarousel";
import { Button } from "@/components/ui/button";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { useUICustomization } from "@/hooks/useUICustomization";
import { useT } from "@/i18n";
import { carouselCardWidthClasses } from "@/lib/uiCustomization";

/**
 * The episodes saved to the watchlist, above its titles under All Media. The
 * catalog lists titles and episodes separately, so the grid below can't hold
 * them; "Explore all" opens every saved episode when the row is cut short.
 */
export default function WatchlistEpisodesRow({
  items,
  total,
  viewAllHref,
  isError,
  onRetry,
}: {
  items: BrowseItem[];
  total: number;
  viewAllHref: string;
  isError: boolean;
  onRetry: () => void;
}) {
  const t = useT();
  const { prefs, quickActionMode } = useOverlayPrefs();
  const { cardPresentation } = useUICustomization();

  if (isError) {
    return (
      <div className="flex flex-wrap items-center gap-3 text-sm">
        <p role="alert">{t("detail.error.loadEpisodes")}</p>
        <Button variant="outline" size="sm" onClick={onRetry}>
          {t("common.tryAgain")}
        </Button>
      </div>
    );
  }
  if (items.length === 0) return null;

  return (
    <MediaCarousel
      title={t("web.catalog.mediaType.episodes")}
      viewAllHref={total > items.length ? viewAllHref : undefined}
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
  );
}
