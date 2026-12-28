/**
 * Closed captions of a live channel, as the page draws them itself.
 *
 * The captions travel inside the picture (CEA-608/708) and the player's HLS
 * library decodes them into cues: one cue for each row of the caption
 * screen that has text, all with the same times, each with its row
 * (`line`, 1 to 15 from the top) and how far in from the left it starts
 * (`position`, 10 to 90 in steps of 10, four columns a step). Drawn by the
 * browser they take the browser's own look; drawn here they take the
 * profile's subtitle appearance, as a library title's subtitles do.
 */

/** What is read of a cue: a browser's `VTTCue` has all of it. */
export interface CaptionCue {
  text: string;
  line?: number | "auto";
  position?: number | "auto";
}

export interface CaptionRow {
  /** Its row and text: the same line on the next change keeps its place in the page. */
  key: string;
  text: string;
  /** Columns it starts in from the leftmost row shown. */
  indent: number;
}

export interface CaptionScreen {
  rows: CaptionRow[];
  /**
   * Where the caption screen put them: rows all near the top of the picture
   * (a speaker caption over a lower third, say) stay at the top; anything
   * else goes where the profile puts subtitles.
   */
  anchor: "top" | "bottom";
}

export const NO_CAPTIONS: CaptionScreen = { rows: [], anchor: "bottom" };

/** The caption screen has fifteen rows; the first five are "near the top". */
const TOP_ROWS = 5;
/** One step of a cue's position is four columns of the caption screen. */
const COLUMNS_A_STEP = 4;

/** Markup a cue's text may carry (`<i>`, `<c.yellow>`) is not shown as text. */
const plain = (text: string) => text.replace(/<[^>]*>/g, "");

/**
 * The rows to draw for the cues on screen now, top to bottom. Roll-up
 * captions are two to four rows that move up as a new one comes in at the
 * foot: their order on the caption screen is the order they are read in, so
 * it is kept whatever order the cues are listed in.
 */
export function captionScreen(cues: Iterable<CaptionCue> | null | undefined): CaptionScreen {
  const placed: { line: number; position: number; text: string; order: number }[] = [];
  let order = 0;
  for (const cue of cues ?? []) {
    const line = typeof cue.line === "number" ? cue.line : Number.POSITIVE_INFINITY;
    const position = typeof cue.position === "number" ? cue.position : 10;
    // A cue of several lines is several rows, one under the other.
    for (const text of plain(cue.text ?? "").split("\n")) {
      if (text.trim()) placed.push({ line, position, text: text.trimEnd(), order: order++ });
    }
  }
  if (placed.length === 0) return NO_CAPTIONS;
  placed.sort((a, b) => a.line - b.line || a.order - b.order);
  const leftmost = Math.min(...placed.map((row) => row.position));
  return {
    rows: placed.map((row) => ({
      key: `${row.line}:${row.text}`,
      text: row.text,
      indent: Math.round(((row.position - leftmost) / 10) * COLUMNS_A_STEP),
    })),
    anchor: placed.every((row) => row.line <= TOP_ROWS) ? "top" : "bottom",
  };
}
