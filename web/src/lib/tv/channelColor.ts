import type { TVChannelColor } from "@/api/v2/tv";

/**
 * The channel colors an administrator can pick, in the order the picker shows
 * them. A color is a name, not a value: `app.css` ("TV channel colors") holds
 * what each name looks like on each theme, and nothing else in the app does.
 */
export const CHANNEL_COLORS: readonly TVChannelColor[] = [
  "red",
  "orange",
  "amber",
  "green",
  "teal",
  "cyan",
  "blue",
  "indigo",
  "purple",
  "pink",
  "slate",
];

const KNOWN = new Set<string>(CHANNEL_COLORS);

/** A color this build can draw. The server only ever adds names; an unknown one reads as none. */
export function knownChannelColor(color: string | null | undefined): TVChannelColor | undefined {
  return color && KNOWN.has(color) ? (color as TVChannelColor) : undefined;
}
