import { Link } from "react-router";

import { useT } from "@/i18n";
import { revealSettingState } from "@/lib/settingReveal";
import type { SettingsSearchResult } from "@/lib/settingsSearch/search";
import type { UserSettingsNavItem } from "@/lib/userSettingsNav";

export type UserSettingsSearchResult = SettingsSearchResult<UserSettingsNavItem>;

/** Personal settings and pages that answer a search, best first. */
export function SettingsSearchResults({
  results,
  onPick,
}: {
  results: readonly UserSettingsSearchResult[];
  onPick?: () => void;
}) {
  const t = useT();
  if (results.length === 0) {
    return (
      <p className="text-muted-foreground px-2 text-sm">{t("web.settings.search.noMatches")}</p>
    );
  }
  return (
    <ul className="space-y-0.5">
      {results.map(({ group, item, setting }) => {
        const Icon = item.icon;
        return (
          <li key={`${item.href} ${setting?.id ?? ""}`}>
            <Link
              to={item.href}
              state={revealSettingState(item, setting)}
              onClick={onPick}
              className="hover:bg-accent/70 focus-visible:ring-ring/60 flex min-h-11 items-start gap-2.5 rounded-xl px-3 py-2 transition-colors focus-visible:ring-[3px] focus-visible:outline-none"
            >
              <Icon
                className="text-muted-foreground mt-0.5 size-[18px] shrink-0"
                aria-hidden="true"
              />
              <span className="min-w-0">
                <span className="block text-[0.8125rem] font-medium break-words">
                  {setting?.label ?? item.label}
                </span>
                <span className="text-muted-foreground block text-xs">
                  {setting ? item.label : group.label}
                </span>
              </span>
            </Link>
          </li>
        );
      })}
    </ul>
  );
}
