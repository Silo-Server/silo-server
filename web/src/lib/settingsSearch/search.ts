import type {
  SettingsSearchEntry,
  SettingsSearchGroup,
  SettingsSearchItem,
} from "@/components/settings/settingsSearch";
import type { SettingsSearchPhrases } from "./phrases";
import { buildSearchIndex, scoreDocuments, type SearchDocument } from "./rank";
import type { WordVectors } from "./wordVectors";

/** A page search can open. `href` is also how the everyday phrases name it. */
export interface SearchableSettingsItem extends SettingsSearchItem {
  href: string;
}

/** A page, or one setting on it. */
export interface SettingsSearchResult<T extends SearchableSettingsItem> {
  group: SettingsSearchGroup<T>;
  item: T;
  setting?: SettingsSearchEntry;
}

/** What search loads when it first opens; it works without either. */
export interface SettingsSearchData {
  phrases?: SettingsSearchPhrases;
  vectors?: WordVectors;
}

export type SettingsSearch<T extends SearchableSettingsItem> = (
  query: string,
) => SettingsSearchResult<T>[];

const MAX_RESULTS = 8;
const MAX_RESULTS_PER_PAGE = 3;
/** Below this, nothing here is about what was typed. Vectors raise every score. */
const MIN_WORD_SCORE = 0.08;
const MIN_SCORE = 0.3;
/** Results far behind the best one are noise under a good answer. */
const MIN_SHARE_OF_BEST = 0.45;
const SECONDARY_SHARE = 0.85;

/**
 * Prepares search over `groups`, in the interface language and in English.
 * The labels are read once: build it again after a language change.
 */
export function createSettingsSearch<T extends SearchableSettingsItem>(
  groups: readonly SettingsSearchGroup<T>[],
  { phrases, vectors }: SettingsSearchData = {},
): SettingsSearch<T> {
  const results: SettingsSearchResult<T>[] = [];
  const documents: SearchDocument[] = [];

  for (const group of groups) {
    for (const item of group.items) {
      const pagePhrases = phrases?.[item.href];
      results.push({ group, item });
      documents.push({
        title: item.label,
        context: [group.label, ...(group.keywords ?? [])].join(" "),
        description: item.description,
        phrases: [...(item.keywords ?? []), ...(pagePhrases?.page ?? [])],
      });
      for (const setting of item.settings ?? []) {
        results.push({ group, item, setting });
        documents.push({
          title: setting.label,
          englishTitle: setting.englishLabel,
          context: `${group.label} ${item.label}`,
          phrases: (setting.id && pagePhrases?.settings?.[setting.id]) || [],
        });
      }
    }
  }

  const index = buildSearchIndex(documents, vectors);
  const minScore = vectors ? MIN_SCORE : MIN_WORD_SCORE;

  return (query) => {
    const ranked = scoreDocuments(index, query)
      .map((score, i) => {
        const result = results[i]!;
        return { result, score: result.group.secondary ? score * SECONDARY_SHARE : score };
      })
      .sort((a, b) => b.score - a.score);
    const cutoff = Math.max(minScore, (ranked[0]?.score ?? 0) * MIN_SHARE_OF_BEST);

    const perPage = new Map<string, number>();
    const shown: SettingsSearchResult<T>[] = [];
    for (const { result, score } of ranked) {
      if (score < cutoff || shown.length === MAX_RESULTS) break;
      const fromPage = perPage.get(result.item.href) ?? 0;
      if (fromPage === MAX_RESULTS_PER_PAGE) continue;
      perPage.set(result.item.href, fromPage + 1);
      shown.push(result);
    }
    return shown;
  };
}
