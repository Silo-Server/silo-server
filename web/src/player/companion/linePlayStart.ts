/** Play starts this many seconds before the line, so its first word is heard. */
const JUMP_LEAD_SECONDS = 2;

/**
 * How a play starts for a line an Ask answer cites: in the line's own file, from
 * just before it.
 */
export function linePlayStart(fileId: string, lineSeconds: number) {
  return {
    fileId: Number(fileId),
    // The line is in this file, so Auto must not swap in another version.
    versionPicked: true,
    startSeconds: Math.max(0, Math.round((lineSeconds - JUMP_LEAD_SECONDS) * 1000) / 1000),
    // Names the line itself, so the player leaves the recap or intro that
    // holds it unskipped (the start is earlier, and 0 at the clamp).
    lineSeconds,
  };
}
