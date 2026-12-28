import type { ResolvedSection, ResolvedSectionLayout } from "@/api/types";
import { isProgressSectionType } from "@/hooks/queries/homeRowLimit";
import { buildEpisodeCardLabels } from "@/lib/episodeCardLabels";
import { holdsCollections } from "@/lib/sectionTypes";
import { squarePosterSize, type PosterSize } from "@/lib/uiCustomization";

export interface SectionRowShape {
  cardSize: PosterSize | "wide";
  artwork: "poster" | "square" | "wide";
  /** Height of the text under the artwork, in rem so it follows Text Size. */
  captionRem: number;
}

// The padding, margins and line heights of the captions the cards draw:
// SectionItemCard's title and one or two lines, then ContinueWatchingCard's,
// then CollectionPosterCard's title and optional line. A heading or episode
// label long enough to wrap makes its row a line taller than this.
const CAPTION_REM = 3.34375;
const TALL_CAPTION_REM = 4.71875;
const PROGRESS_CAPTION_REM = 2.84375;
const TALL_PROGRESS_CAPTION_REM = 3.84375;
const COLLECTION_CAPTION_REM = 1.84375;
const TALL_COLLECTION_CAPTION_REM = 2.84375;
// The carousel's heading line and the gap under it.
const HEADER_REM = 3;

/** What the server's own rows hold, for the titles that say. */
const ITEM_TYPE_BY_TITLE_KEY: Record<string, string> = {
  "home.section.continueListening": "audiobook",
  "home.section.continueReading": "ebook",
  "home.section.recentlyAddedAudiobooks": "audiobook",
  "home.section.recentlyAddedTv": "episode",
  "home.section.recentlyReleasedAudiobooks": "audiobook",
  "home.section.recentlyReleasedEpisodes": "episode",
  "home.section.recentlyReleasedEpisodesIn": "episode",
};

/**
 * How a row draws its cards. Episode captions have a line more than others.
 * Before a row's items load, the layout alone decides: the server's own titles
 * name some rows' items, and other progress rows are taken to hold episodes.
 */
export function sectionRowShape(
  section: Pick<ResolvedSectionLayout, "section_type" | "title_key"> &
    Partial<Pick<ResolvedSection, "items" | "collections">>,
  posterSize: PosterSize,
): SectionRowShape {
  if (holdsCollections(section.section_type)) {
    const hasTallCaption = section.collections?.some((card) => card.source === "user");
    return {
      cardSize: posterSize,
      artwork: "poster",
      captionRem: hasTallCaption ? TALL_COLLECTION_CAPTION_REM : COLLECTION_CAPTION_REM,
    };
  }

  const items = section.items ?? [];
  const expectedType = ITEM_TYPE_BY_TITLE_KEY[section.title_key ?? ""];
  const holdsOnly = (...types: string[]) =>
    items.length > 0
      ? items.every((item) => types.includes(item.type))
      : expectedType !== undefined && types.includes(expectedType);
  const isProgressRow = isProgressSectionType(section.section_type);
  const progressCaptionRem =
    (items.length === 0 && !holdsOnly("audiobook", "ebook")) ||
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
      ? items.some((item) => {
          if (item.upcoming_event) return true;
          // A season card has a title line but no code under it.
          const labels = buildEpisodeCardLabels(item);
          return Boolean(labels?.episodeTitle && labels.episodeCode);
        })
      : expectedType === "episode";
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
