import type { Season } from "@/api/types";
import { t } from "@/i18n";

/** Season titles are editable metadata. Viewers identify a season by its number. */
export function seasonDisplayName(seasonNumber: number): string {
  return seasonNumber === 0
    ? t("web.detail.seasons.specials")
    : t("web.detail.seasons.numbered", { season: seasonNumber });
}

export function getSeasonDisplayTitle(season: Season): string {
  return seasonDisplayName(season.is_specials ? 0 : season.season_number);
}
