import { useState } from "react";
import { useLocation, useNavigate } from "react-router";

import { CurrentProfileLink } from "@/components/settings/CurrentProfileLink";
import { SettingsSidebar } from "@/components/settings/SettingsSidebar";
import { useSidebarEntrance, type SidebarSwap } from "@/hooks/useSidebarSwap";
import { useSettingsSearch } from "@/hooks/useSettingsSearch";
import { useT } from "@/i18n";
import { useUserSettingsGroups } from "@/hooks/useUserSettingsGroups";
import { revealSettingState } from "@/lib/settingReveal";

/**
 * The app sidebar while a personal settings page is open. `Layout` mounts it
 * in place of `AppSidebar`, at the same 260px width.
 */
export default function UserSettingsSidebar({
  backTo,
  swap,
}: {
  backTo: string;
  swap?: SidebarSwap | null;
}) {
  const t = useT();
  const location = useLocation();
  const navigate = useNavigate();
  const entrance = useSidebarEntrance(swap);
  const groups = useUserSettingsGroups();
  const [search, setSearch] = useState("");
  const results = useSettingsSearch(groups, search);
  const best = results?.[0];
  // The root redirects to the first page; marking it now saves a frame with
  // nothing selected.
  const activeId = location.pathname.split("/")[2] || groups[0]?.items[0]?.path || null;

  return (
    <SettingsSidebar
      title={t("web.settings.sidebar.title")}
      backTo={backTo}
      backLabel={t("web.settings.sidebar.backToApp")}
      groups={groups.map((group) => ({
        label: group.label,
        items: group.items.map((item) => ({
          id: item.path,
          label: item.label,
          icon: item.icon,
          href: item.href,
        })),
      }))}
      activeId={activeId}
      search={search}
      onSearchChange={setSearch}
      results={results}
      onSearchSubmit={() => {
        if (best) navigate(best.item.href, { state: revealSettingState(best.item, best.setting) });
      }}
      idPrefix="settings-nav"
      scope={<CurrentProfileLink />}
      entrance={entrance}
      className="w-[260px]"
    />
  );
}
