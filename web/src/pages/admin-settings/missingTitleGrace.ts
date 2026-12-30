import { t } from "@/i18n";

// No zero: it deletes a title during every file upgrade or rename, in the scan
// between the old file going and the new one arriving.
const PRESET_DAYS = [1, 3, 7, 14, 30, 90];

/** Whole days in a stored duration ("24h", "7d", "0"), or null for any other. */
function wholeDays(value: string): number | null {
  // The server treats a negative limit as none.
  if (/^(-.+|0[a-z]*)$/.test(value)) return 0;
  const match = /^(\d+)(d|h)$/.exec(value);
  if (!match) return null;
  const days = match[2] === "d" ? Number(match[1]) : Number(match[1]) / 24;
  return Number.isInteger(days) ? days : null;
}

/**
 * The choices for how long a title with missing files is kept. The saved value
 * keeps its own spelling ("24h" is the 1-day choice) and is listed even when it
 * is not a preset, so the page always shows the limit the server uses.
 */
export function missingTitleGraceOptions(saved: string) {
  const label = (days: number) =>
    days === 0
      ? t("web.admin.settings.libraryMetadata.scanning.missingTitles.none")
      : t("web.admin.downloads.history.keptValue", { count: days });
  const savedDays = wholeDays(saved);
  const options = PRESET_DAYS.map((days) => ({
    value: days === savedDays ? saved : `${days}d`,
    label: label(days),
  }));
  if (saved && (savedDays === null || !PRESET_DAYS.includes(savedDays))) {
    options.push({ value: saved, label: savedDays === null ? saved : label(savedDays) });
  }
  return options;
}
