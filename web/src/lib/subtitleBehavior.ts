/** Whether Always on has no language to choose subtitles by, so it shows none. */
export function alwaysOnNeedsLanguage(mode: unknown, language: unknown): boolean {
  return mode === "always" && !language;
}
