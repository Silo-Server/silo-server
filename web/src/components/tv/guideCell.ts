import { titleWithYear } from "@/lib/tv/onNow";
import type { TVProgram, TVProgramSummary } from "@/api/v2/tv";
import type { Translate } from "@/i18n";
import { guideCellKind, type GuideCell } from "@/lib/tv/guide";
import { SEPARATOR } from "./channelName";
import { clockTimes, episodeParts, programTimes, slotLength } from "./programText";

// Cells narrower than this show no text; a channel of one-minute files would
// otherwise render hundreds of clipped titles.
export const MIN_CELL_TEXT_WIDTH = 44;
/** Below this a program shows its title alone, with no time under it. */
export const MIN_TIME_WIDTH = 108;
// Cells at least this wide have room for the time range after the episode.
export const MIN_EPISODE_AND_TIME_WIDTH = 260;
// Cells at least this wide show their program's picture beside the text; a
// narrower one keeps the room for its title.
export const MIN_THUMBNAIL_WIDTH = 196;

// A one-line cell shows an episode's name only where this many of its
// characters fit, or all of it when it is shorter: "· Re…" after the number
// tells nothing.
const MIN_EPISODE_NAME_CHARS = 8;

/** How many characters of an episode's name must fit for a one-line cell to show it. */
export function episodeNameFloor(name: string): number {
  return Math.min(MIN_EPISODE_NAME_CHARS, Array.from(name).length);
}

/**
 * What one guide cell shows. Every cell's text, label and picture is decided
 * here and nowhere else, so a new kind of cell is one more member of this
 * union and one more branch in `GuideCellBody`.
 */
export type GuideCellContent =
  | {
      kind: "program";
      program: TVProgram;
      summary: TVProgramSummary | undefined;
      title: string;
      /** "S2:E6 · The Lighthouse", or empty for anything but an episode. */
      episode: string;
      /**
       * The same in its two parts, "S2:E6" and "The Lighthouse", either of
       * them empty: a one-line cell keeps the number whole where the name
       * does not fit.
       */
      episodeCode: string;
      episodeName: string;
      /** The program's own start and end, which a cell cut by the window does not share. */
      times: { start: string; end: string };
      /** The cell read aloud. */
      label: string;
    }
  | {
      /** A run of short programs the server shows as one entry. It has no title. */
      kind: "block";
      /** "18 short programs": what stands in for a title. */
      title: string;
      /** The run's own start and end, which a cell cut by the window does not share. */
      times: { start: string; end: string };
      /** How long the run is, to read: "30m". */
      length: string;
      label: string;
    }
  | EmptyCell<"unavailable">
  /** The channel plays, and no guide says what. */
  | EmptyCell<"unlisted">;

/** Time with no program to name: what to say in its place. */
interface EmptyCell<Kind extends string> {
  kind: Kind;
  title: string;
  times: { start: string; end: string };
  label: string;
}

interface DescribeOptions {
  t: Translate;
  summaries: Record<string, TVProgramSummary>;
  /** Whether the cell holds the current time. */
  onNow: boolean;
  /** The zone the guide shows times in. */
  timeZone: string;
}

/** Decides what a cell shows and how it is read aloud. */
export function describeGuideCell(
  cell: GuideCell,
  { t, summaries, onNow, timeZone }: DescribeOptions,
): GuideCellContent {
  const kind = guideCellKind(cell.cell);
  if (kind === "block") {
    const block = cell.cell.block!;
    const times = clockTimes(block.start_at, block.end_at, timeZone);
    const title = t("web.tv.block.count", { count: block.program_count });
    return {
      kind,
      title,
      times,
      length: slotLength(Date.parse(block.start_at), Date.parse(block.end_at)),
      label: t(onNow ? "web.tv.cell.labelNow" : "web.tv.cell.label", { title, ...times }),
    };
  }
  if (kind === "unavailable" || kind === "unlisted") {
    const times = clockTimes(cell.startMs, cell.endMs, timeZone);
    if (kind === "unavailable")
      return {
        kind,
        title: t("web.tv.cell.unavailable"),
        times,
        label: t("web.tv.cell.unavailableLabel", times),
      };
    const title = t("tv.guide.noListings");
    return { kind, title, times, label: t("web.tv.cell.label", { title, ...times }) };
  }
  const program = cell.cell.program!;
  const times = programTimes(program, timeZone);
  // Consecutive episodes of a series share its title; the episode's own
  // number and name tell them apart.
  const { code: episodeCode, name: episodeName } = episodeParts(t, program);
  const episode = [episodeCode, episodeName].filter(Boolean).join(SEPARATOR);
  const summary = program.media_item_id ? summaries[program.media_item_id] : undefined;
  // The movie's year, or the series' own, when the guide was read with summaries.
  const title = titleWithYear(program.title, summary?.year);
  return {
    kind: "program",
    program,
    summary,
    title,
    episode,
    episodeCode,
    episodeName,
    times,
    label: t(onNow ? "web.tv.cell.labelNow" : "web.tv.cell.label", {
      title: episode ? `${title}${SEPARATOR}${episode}` : title,
      ...times,
    }),
  };
}

/**
 * Whether a cell's label is worth a tooltip at this width. In comfortable
 * rows: any program cell too narrow for its whole line, whose text may be cut
 * short. The text is not measured (a row can hold hundreds of cells); a wide
 * cell with a very long title goes without. In compact rows a program or a
 * run of short programs shows no times at all, so its label, which has them,
 * is offered at every width.
 */
export function cellTextIsCut(
  content: GuideCellContent,
  visibleWidth: number,
  compact: boolean,
): boolean {
  if (visibleWidth < MIN_CELL_TEXT_WIDTH) return true;
  if (content.kind === "unavailable" || content.kind === "unlisted") return false;
  return compact || visibleWidth < MIN_EPISODE_AND_TIME_WIDTH;
}
