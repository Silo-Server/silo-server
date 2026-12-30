import type {
  SettingsSearchEntry,
  SettingsSearchGroup,
  SettingsSearchItem,
} from "@/components/settings/settingsSearch";
import { SETTINGS_SEARCH_PHRASES } from "./phrases";
import { buildSearchIndex, scoreDocuments, type SearchDocument } from "./rank";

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

export type SettingsSearch<T extends SearchableSettingsItem> = (
  query: string,
) => SettingsSearchResult<T>[];

const MAX_RESULTS = 8;
const MAX_RESULTS_PER_PAGE = 3;
/** Below this, nothing here is about what was typed. */
const MIN_SCORE = 0.08;
/** Results far behind the best one are noise under a good answer. */
const MIN_SHARE_OF_BEST = 0.45;
const SECONDARY_SHARE = 0.75;

function indexGroups<T extends SearchableSettingsItem>(groups: readonly SettingsSearchGroup<T>[]) {
  const results: SettingsSearchResult<T>[] = [];
  const documents: SearchDocument[] = [];

  // "Password" or "API key" alone could be any of several settings.
  const labelUses = new Map<string, number>();
  for (const { settings } of groups.flatMap(({ items }) => items)) {
    for (const { label } of settings ?? []) labelUses.set(label, (labelUses.get(label) ?? 0) + 1);
  }

  for (const group of groups) {
    for (const item of group.items) {
      const pagePhrases = SETTINGS_SEARCH_PHRASES[item.href];
      results.push({ group, item });
      documents.push({
        title: item.label,
        context: [group.label, ...(group.keywords ?? [])].join(" "),
        description: item.description,
        keywords: item.keywords,
        phrases: pagePhrases?.page ?? [],
      });
      for (const setting of item.settings ?? []) {
        results.push({ group, item, setting });
        documents.push({
          title: setting.label,
          englishTitle: setting.englishLabel,
          sharedTitle: labelUses.get(setting.label)! > 1,
          context: `${group.label} ${item.label}`,
          phrases: (setting.id && pagePhrases?.settings?.[setting.id]) || [],
        });
      }
    }
  }
  return { results, index: buildSearchIndex(documents) };
}

/**
 * Search over `groups`, in the interface language and in English. The first
 * search builds the index, which an empty query can do ahead of time. Labels
 * are read then, so create it again after a language change.
 */
export function createSettingsSearch<T extends SearchableSettingsItem>(
  groups: readonly SettingsSearchGroup<T>[],
): SettingsSearch<T> {
  let indexed: ReturnType<typeof indexGroups<T>> | undefined;

  return (query) => {
    indexed ??= indexGroups(groups);
    const { results, index } = indexed;
    const ranked = Array.from(scoreDocuments(index, query), (score, i) => {
      const result = results[i]!;
      return { result, score: result.group.secondary ? score * SECONDARY_SHARE : score };
    }).sort((a, b) => b.score - a.score);
    const cutoff = Math.max(MIN_SCORE, (ranked[0]?.score ?? 0) * MIN_SHARE_OF_BEST);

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
