import type { ResolvedSection, ResolvedSectionLayout } from "@/api/types";
import { isProgressSectionType } from "@/hooks/queries/homeRowLimit";
import { buildEpisodeCardLabels } from "@/lib/episodeCardLabels";
import { squarePosterSize, type PosterSize } from "@/lib/uiCustomization";

export interface SectionRowShape {
  cardSize: PosterSize | "wide";
  artwork: "poster" | "square" | "wide";
  /** Height of the text under the artwork, in rem so it follows Text Size. */
  captionRem: number;
}

// The padding, margins and line heights of the captions the cards draw:
// SectionItemCard's title and one or two lines, then ContinueWatchingCard's.
const CAPTION_REM = 3.34375;
const TALL_CAPTION_REM = 4.71875;
const PROGRESS_CAPTION_REM = 2.84375;
const TALL_PROGRESS_CAPTION_REM = 3.84375;
// The carousel's heading line and the gap under it.
const HEADER_REM = 3;

/**
 * How a row draws its cards. Episode captions have a line more than others.
 * Before a row's items load, the layout alone decides: progress rows and the
 * default Recently Added TV row are taken to hold episodes.
 */
export function sectionRowShape(
  section: Pick<ResolvedSectionLayout, "section_type" | "title_key"> &
    Partial<Pick<ResolvedSection, "items">>,
  posterSize: PosterSize,
): SectionRowShape {
  const items = section.items ?? [];
  const holdsOnly = (...types: string[]) =>
    items.length > 0 && items.every((item) => types.includes(item.type));
  const isProgressRow = isProgressSectionType(section.section_type);
  const progressCaptionRem =
    items.length === 0 ||
    items.some((item) => item.episode_number != null || (item.type === "ebook" && item.series_id))
      ? TALL_PROGRESS_CAPTION_REM
      : PROGRESS_CAPTION_REM;

  // Progress rows stay wide (16:9) whenever they hold any video, matching the
  // native apps, so Continue Watching keeps its shape as movies and episodes
  // come and go. Only a Continue Watching row made up entirely of books uses
  // posters, where audiobook covers render square and ebook covers upright 2:3.
  if (
    isProgressRow &&
    !(section.section_type === "continue_watching" && holdsOnly("audiobook", "ebook"))
  ) {
    return { cardSize: "wide", artwork: "wide", captionRem: progressCaptionRem };
  }

  const hasTallCaption =
    items.length > 0
      ? items.some((item) => item.upcoming_event || buildEpisodeCardLabels(item)?.episodeTitle)
      : section.title_key === "home.section.recentlyAddedTv";
  const captionRem = isProgressRow
    ? progressCaptionRem
    : hasTallCaption
      ? TALL_CAPTION_REM
      : CAPTION_REM;
  // A row of audiobooks draws its square covers a size down (squarePosterSize).
  return holdsOnly("audiobook")
    ? { cardSize: squarePosterSize(posterSize), artwork: "square", captionRem }
    : { cardSize: posterSize, artwork: "poster", captionRem };
}

const ARTWORK_HEIGHT_RATIO = { poster: "3 / 2", square: "1", wide: "9 / 16" };

/** The CSS height a row takes once its cards are drawn. */
export function sectionRowHeight({ cardSize, artwork, captionRem }: SectionRowShape): string {
  return `calc(var(--carousel-card-w-${cardSize}) * ${ARTWORK_HEIGHT_RATIO[artwork]} + ${HEADER_REM + captionRem}rem)`;
}
