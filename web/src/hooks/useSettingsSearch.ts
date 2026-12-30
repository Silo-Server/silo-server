import { useMemo, useSyncExternalStore } from "react";

import type { SettingsSearchGroup } from "@/components/settings/settingsSearch";
import { useAppLanguage } from "@/i18n";
import {
  settingsSearchData,
  subscribeSettingsSearchData,
  VECTOR_LANGUAGE,
} from "@/lib/settingsSearch/data";
import {
  createSettingsSearch,
  type SearchableSettingsItem,
  type SettingsSearchResult,
} from "@/lib/settingsSearch/search";

/**
 * The settings and pages that best answer `query`, best first, or null while
 * nothing is typed. `groups` must keep its identity between renders. The search
 * box calls `loadSettingsSearchData` when it opens or gets focus.
 */
export function useSettingsSearch<T extends SearchableSettingsItem>(
  groups: readonly SettingsSearchGroup<T>[],
  query: string,
): SettingsSearchResult<T>[] | null {
  const typing = query.trim().length > 0;
  const { phrases, vectors } = useSyncExternalStore(
    subscribeSettingsSearchData,
    settingsSearchData,
  );
  const language = useAppLanguage();
  const usableVectors = language === VECTOR_LANGUAGE ? vectors : undefined;

  const search = useMemo(
    () => (typing ? createSettingsSearch(groups, { phrases, vectors: usableVectors }) : null),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- labels are read in the current language
    [typing, groups, phrases, usableVectors, language],
  );
  return useMemo(() => search?.(query) ?? null, [search, query]);
}
