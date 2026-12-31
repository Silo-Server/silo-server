import { useNavigate } from "react-router";

import { revealSettingState } from "@/lib/settingReveal";
import type { SearchableSettingsItem, SettingsSearchResult } from "@/lib/settingsSearch/search";

/** Opens the first of `results`, for Enter in a settings search field. */
export function useOpenBestSetting<T extends SearchableSettingsItem>(
  results: readonly SettingsSearchResult<T>[] | null,
) {
  const navigate = useNavigate();
  return () => {
    const best = results?.[0];
    if (best) navigate(best.item.href, { state: revealSettingState(best.item, best.setting) });
  };
}
