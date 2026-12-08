import { appIntl } from "@/i18n";
import {
  canonicalLanguageTag,
  getLanguageName,
  namesLanguage,
  normalizeLanguageCode,
} from "@/lib/languageNames";

export { canonicalLanguageTag, getLanguageName, normalizeLanguageCode } from "@/lib/languageNames";

const COMMON_LANGUAGE_CODES = [
  "en",
  "es",
  "fr",
  "de",
  "it",
  "pt",
  "pt-BR",
  "pt-PT",
  "nl",
  "pl",
  "ru",
  "zh",
  "ja",
  "ko",
  "ar",
  "tr",
  "sv",
  "da",
  "no",
  "fi",
  "hu",
  "cs",
  "ro",
  "he",
  "th",
  "vi",
  "el",
  "bg",
  "hr",
  "sk",
  "sl",
  "uk",
  "id",
  "ms",
  "hi",
  "ta",
  "te",
  "bn",
  "fa",
] as const;

/** Language option for dropdowns (search modal, etc). */
export interface LanguageOption {
  code: string;
  label: string;
}

/**
 * Subtitle languages: the common list plus languages subtitle providers serve
 * that the other pickers (library metadata language among them) don't accept.
 */
const SUBTITLE_LANGUAGE_CODES = [...COMMON_LANGUAGE_CODES, "sr", "bs", "mk"] as const;

/**
 * A sorted option list, named and sorted in the language names come out in.
 * Built per names language, so a language change, or that language's name
 * data arriving, relabels it.
 */
function namedOptions(codes: readonly string[]): () => LanguageOption[] {
  let cached: { language: string; options: LanguageOption[] } | null = null;
  return () => {
    // Names follow the name data; the "Language (Region)" wording follows the messages.
    const language = `${namesLanguage()}|${appIntl().locale}`;
    if (cached?.language !== language) {
      const options = codes
        .map((code) => ({ code, label: getLanguageName(code) }))
        .sort((a, b) => a.label.localeCompare(b.label));
      cached = { language, options };
    }
    return cached.options;
  };
}

/** The common-language list. */
export const languageOptions = namedOptions(COMMON_LANGUAGE_CODES);

/** Languages a subtitle can be searched for, uploaded in or labelled with. */
export const subtitleLanguageOptions = namedOptions(SUBTITLE_LANGUAGE_CODES);

/**
 * The code in `options` that matches a preference such as the profile's
 * subtitle language: the exact tag, else its base language, else English.
 */
export function preferredLanguageOption(
  preferred: string | null | undefined,
  options: readonly LanguageOption[],
): string {
  const codes = new Set(options.map((option) => option.code));
  const exact = canonicalLanguageTag(preferred ?? "");
  if (exact && codes.has(exact)) return exact;
  const base = normalizeLanguageCode(preferred);
  return codes.has(base) ? base : "en";
}
