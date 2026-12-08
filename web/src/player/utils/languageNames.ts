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
  "sr",
  "bs",
  "mk",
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

let cachedOptions: { language: string; options: LanguageOption[] } | null = null;

/**
 * Sorted common-language list, named and sorted in the language names come out
 * in. Built per names language, so a language change, or that language's name
 * data arriving, relabels it.
 */
export function languageOptions(): LanguageOption[] {
  // Names follow the name data; the "Language (Region)" wording follows the messages.
  const language = `${namesLanguage()}|${appIntl().locale}`;
  if (cachedOptions?.language !== language) {
    const options = COMMON_LANGUAGE_CODES.map((code) => ({
      code,
      label: getLanguageName(code),
    })).sort((a, b) => a.label.localeCompare(b.label));
    cachedOptions = { language, options };
  }
  return cachedOptions.options;
}

/**
 * The listed language code that matches a preference such as the profile's
 * subtitle language: the exact tag, else its base language, else English.
 */
export function preferredLanguageOption(preferred: string | null | undefined): string {
  const codes = new Set(languageOptions().map((option) => option.code));
  const exact = canonicalLanguageTag(preferred ?? "");
  if (exact && codes.has(exact)) return exact;
  const base = normalizeLanguageCode(preferred);
  return codes.has(base) ? base : "en";
}
