import type { CSSProperties } from "react";

/** Lays out the lines of a subtitle block, in the player and in previews. */
export const SUBTITLE_BLOCK = "flex flex-col items-center gap-1";

export function SubtitleLines({
  lines,
  cueStyle,
}: {
  lines: readonly string[];
  cueStyle: CSSProperties;
}) {
  return lines.map((line, i) => (
    <span
      key={i}
      className="inline-block max-w-full rounded px-3 py-1 text-center leading-snug break-words"
      // Each line takes its direction from its own text, so a Hebrew or
      // Arabic line keeps its full stop at its left end.
      style={{ ...cueStyle, whiteSpace: "pre-line", unicodeBidi: "plaintext" }}
    >
      {line}
    </span>
  ));
}
