import { useNavigate } from "react-router";
import type { Season } from "@/api/types";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { usePrefetchCatalogSeason } from "@/hooks/queries/catalogRead";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useT } from "@/i18n";
import { buildItemHref } from "@/lib/mediaNavigation";
import { cn } from "@/lib/utils";
import { getSeasonDisplayTitle } from "../itemDetailLayout";

export default function SeasonPicker({
  seriesId,
  seasons,
  current,
  libraryId,
  compact,
}: {
  seriesId: string;
  seasons: Season[];
  current: Season;
  libraryId?: number;
  compact: boolean;
}) {
  const t = useT();
  const navigate = useNavigate();
  const wide = useMediaQuery("(min-width: 64rem)");
  const prefetch = usePrefetchCatalogSeason(seriesId, libraryId);
  if (seasons.length < 2) return null;
  const href = (contentId: string) => buildItemHref({ contentId, libraryId });
  if (
    seasons.length > (wide ? 4 : 2) ||
    compact ||
    seasons.some((s) => getSeasonDisplayTitle(s).length > 16)
  ) {
    return (
      <Select
        value={current.content_id}
        onValueChange={(id) => navigate(href(id), { replace: true })}
      >
        <SelectTrigger
          className="bg-secondary border-border max-w-44 rounded-full"
          aria-label={t("web.detail.seasons.heading")}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent position="popper">
          {seasons.map((season) => (
            <SelectItem key={season.content_id} value={season.content_id}>
              {getSeasonDisplayTitle(season)}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    );
  }
  return (
    <nav className="flex flex-wrap items-center gap-1" aria-label={t("web.detail.seasons.heading")}>
      {seasons.map((season) => (
        <ViewTransitionLink
          key={season.content_id}
          to={href(season.content_id)}
          itemType="season"
          replace
          prefetchOn="intent"
          onPrefetch={() => prefetch(season)}
          aria-current={current === season ? "true" : undefined}
          className={cn(
            "inline-flex min-h-9 items-center rounded-full px-3 text-sm font-semibold",
            current === season
              ? "bg-foreground/10 text-foreground ring-foreground/10 ring-1"
              : "text-muted-foreground hover:bg-secondary hover:text-foreground",
          )}
        >
          {getSeasonDisplayTitle(season)}
        </ViewTransitionLink>
      ))}
    </nav>
  );
}
