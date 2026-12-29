import type { ReactNode } from "react";

import { LineTitle, TitleLineParts } from "@/components/TitleLine";
import type { Translate } from "@/i18n";

import { episodeCode } from "../format";

interface PlayedTitle {
  media_title?: string;
  series_title?: string;
  season_number?: number | null;
  episode_number?: number | null;
}

/**
 * A play's title as a `ListRow` shows it: the series and its episode code, or
 * the movie's title. A title from metadata takes its own direction, so an
 * English title cut short in Arabic keeps its start; the episode code and the
 * fallback for a missing title are translated and keep the page's.
 */
export function playRowTitle(
  t: Translate,
  play: PlayedTitle,
): { title: ReactNode; titleKind?: "metadata" } {
  const title = play.series_title || play.media_title;
  if (!title) return { title: t("web.admin.users.detail.common.unknownTitle") };
  const code = play.series_title ? episodeCode(play.season_number, play.episode_number) : "";
  if (!code) return { title, titleKind: "metadata" };
  const after = ` · ${code}`;
  return {
    title: (
      // On a phone the row's title wraps rather than being cut off, and the
      // code follows its last line.
      <span className="flex flex-wrap overflow-hidden max-lg:block">
        <LineTitle className="max-lg:inline max-lg:whitespace-normal">{title}</LineTitle>
        <TitleLineParts>{after}</TitleLineParts>
      </span>
    ),
  };
}
