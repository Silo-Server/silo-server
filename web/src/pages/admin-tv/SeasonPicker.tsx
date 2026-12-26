import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ChevronDown } from "lucide-react";

import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { fetchCatalogSeriesSeasons } from "@/hooks/queries/catalogRead";
import { numberText, useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { seasonRanges } from "./channelRule";

/** The seasons that play of one picked show: all of them, or those ticked. */
export function SeasonPicker({
  seriesId,
  name,
  value,
  onChange,
  lookup,
}: {
  lookup?: { key: string; load: (id: string, signal: AbortSignal) => Promise<number[]> };
  seriesId: string;
  name: string;
  /** The seasons ticked; empty plays all. */
  value: readonly number[];
  onChange: (seasons: number[]) => void;
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const seasons = useQuery({
    queryKey: lookup
      ? ["tv", lookup.key, "seriesSeasons", seriesId]
      : ["admin", "tv", "seriesSeasons", seriesId],
    queryFn: async ({ signal }) =>
      lookup
        ? lookup.load(seriesId, signal)
        : (await fetchCatalogSeriesSeasons(seriesId, undefined, { signal })).seasons.map(
            (season) => season.season_number,
          ),
    enabled: open,
    staleTime: 5 * 60_000,
  });
  const nameOf = (season: number) =>
    season === 0
      ? t("web.admin.tv.builder.sources.specials")
      : t("web.admin.tv.builder.sources.season", { number: numberText(season) });
  const only = value.length === 1 ? value[0] : undefined;
  const summary =
    value.length === 0
      ? t("web.admin.tv.builder.sources.allSeasons")
      : only !== undefined
        ? nameOf(only)
        : t("web.admin.tv.builder.sources.seasons", { list: seasonRanges(value) });
  // A season chosen and since gone from the library is still listed, to be unticked.
  const listed = [...new Set([...(seasons.data ?? []), ...value])].sort((a, b) => a - b);
  return (
    <DropdownMenu open={open} onOpenChange={setOpen}>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="max-w-full min-w-0 shrink font-normal"
        >
          <span className="sr-only">{t("web.admin.tv.builder.sources.seasonsOf", { name })}</span>
          <span className="truncate">{summary}</span>
          <ChevronDown className="size-3.5" aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className={`max-h-80 overflow-y-auto ${TOUCH_TARGETS}`}>
        <DropdownMenuCheckboxItem
          checked={value.length === 0}
          onSelect={(event) => event.preventDefault()}
          onCheckedChange={() => onChange([])}
        >
          {t("web.admin.tv.builder.sources.allSeasonsNew")}
        </DropdownMenuCheckboxItem>
        <DropdownMenuSeparator />
        {seasons.isLoading ? (
          <DropdownMenuItem disabled>{t("common.loading")}</DropdownMenuItem>
        ) : seasons.isError ? (
          <DropdownMenuItem
            onSelect={(event) => {
              event.preventDefault();
              void seasons.refetch();
            }}
          >
            {t("common.retry")}
          </DropdownMenuItem>
        ) : null}
        {listed.map((season) => (
          <DropdownMenuCheckboxItem
            key={season}
            checked={value.includes(season)}
            onSelect={(event) => event.preventDefault()}
            onCheckedChange={(checked) =>
              onChange(
                (checked ? [...value, season] : value.filter((other) => other !== season)).sort(
                  (a, b) => a - b,
                ),
              )
            }
          >
            {nameOf(season)}
          </DropdownMenuCheckboxItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
