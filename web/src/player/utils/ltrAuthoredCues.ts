import type { ParsedCue } from "./parseVTT";

// Many community Arabic and Hebrew subtitles are written for players that lay
// every line out left to right. To look right there, the author moves each
// line's neutral punctuation to the opposite end: a sentence's closing "..." or
// "!" comes first, a dialog dash comes last. Laid out by the line's own
// direction, that punctuation lands on the wrong side.
//
// The server marks sidecar and downloaded files with the same rule
// (internal/subtitles/ltr_authored.go), and a marked line no longer counts as
// right to left here. This copy covers tracks embedded in the media file, which
// the server extracts a window at a time.
const LEFT_TO_RIGHT_MARK = "\u200e";
const MINIMUM_SIGNALS = 3;
const DOMINANCE_RATIO = 3;

// Letters, direction marks, and the Hebrew and Arabic punctuation that is
// strongly right to left, such as the maqaf, gershayim and Arabic question mark.
const FIRST_STRONG =
  /[\p{L}\u200e\u200f\u05be\u05c0\u05c3\u05c6\u05f3\u05f4\u0608\u060b\u060d\u061b-\u061f\u066d\u06d4]/u;
const RIGHT_TO_LEFT =
  /[\u0590-\u08ff\u200f\ufb1d-\ufdff\ufe70-\ufefe\u{10800}-\u{10fff}\u{1e800}-\u{1efff}]/u;
// The Arabic question mark and full stop are strong right-to-left characters,
// so authors never move them.
const MOVED_PUNCTUATION = /^[.…!?,،][\s.…!?,،]*[^\s.…!?,،]|[^\s-][\s-]*-$/u;
const LOGICAL_PUNCTUATION = /^-\s*\S|[^\s.…!?,،][\s.…!?,،]*[.…!?,،]$/u;

function isRightToLeft(line: string): boolean {
  const first = FIRST_STRONG.exec(line)?.[0];
  return first !== undefined && RIGHT_TO_LEFT.test(first);
}

/** One track's evidence, gathered as its cues arrive. */
export class LtrAuthoredTrack {
  private readonly counted = new Set<string>();
  private moved = 0;
  private logical = 0;

  private get ltrAuthored(): boolean {
    return this.moved >= MINIMUM_SIGNALS && this.moved > DOMINANCE_RATIO * this.logical;
  }

  /**
   * Counts each cue once, so a window fetched twice weighs no more. Returns
   * whether the evidence now points the other way, which changes how cues
   * already on screen should be laid out.
   */
  observe(cues: ParsedCue[], visibleText: (text: string) => string): boolean {
    const before = this.ltrAuthored;
    for (const cue of cues) {
      const key = `${cue.start}|${cue.text}`;
      if (this.counted.has(key)) continue;
      this.counted.add(key);
      for (const line of visibleText(cue.text).split("\n")) {
        if (!isRightToLeft(line)) continue;
        if (MOVED_PUNCTUATION.test(line.trim())) this.moved += 1;
        if (LOGICAL_PUNCTUATION.test(line.trim())) this.logical += 1;
      }
    }
    return this.ltrAuthored !== before;
  }

  /** The text as its author laid it out: unchanged unless the track is LTR-authored. */
  layOut(text: string): string {
    if (!this.ltrAuthored) return text;
    return text
      .split("\n")
      .map((line) => (isRightToLeft(line) ? LEFT_TO_RIGHT_MARK + line : line))
      .join("\n");
  }
}
