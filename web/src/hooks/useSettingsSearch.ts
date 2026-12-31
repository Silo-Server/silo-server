import { useEffect, useMemo } from "react";

import type { SettingsSearchGroup } from "@/components/settings/settingsSearch";
import { useAppLanguage } from "@/i18n";
import {
  createSettingsSearch,
  type SearchableSettingsItem,
  type SettingsSearchResult,
} from "@/lib/settingsSearch/search";

/**
 * The settings and pages that best answer `query`, best first, or null while
 * nothing is typed. `groups` must keep its identity between renders.
 * `expected` says a query is about to be typed, so the index is built just
 * before and the first letter doesn't wait for it.
 */
export function useSettingsSearch<T extends SearchableSettingsItem>(
  groups: readonly SettingsSearchGroup<T>[],
  query: string,
  expected = false,
): SettingsSearchResult<T>[] | null {
  const language = useAppLanguage();
  const search = useMemo(
    () => createSettingsSearch(groups),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- labels are read in the current language
    [groups, language],
  );

  useEffect(() => {
    // Safari has no idle callback; a short wait lets the dialog paint first.
    if (!expected) return;
    const timer = window.setTimeout(() => search(""), 50);
    return () => window.clearTimeout(timer);
  }, [expected, search]);

  return useMemo(() => (query.trim() ? search(query) : null), [search, query]);
}
