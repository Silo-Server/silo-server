import type { LiveAccessTarget } from "@/api/v2/adminTvLiveAccess";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";

/** Names a target, and a short list of them, in the interface language. */
export function useTargetNames() {
  const t = useT();
  const nameOf = (target: LiveAccessTarget): string => {
    if (target.kind === "virtual") return t("web.admin.tv.liveAccess.names.allVirtual");
    const name = target.name || t("web.admin.tv.liveAccess.names.gone");
    return target.kind === "source_group"
      ? t("web.admin.tv.liveAccess.names.groupIn", { group: target.group ?? "", source: name })
      : name;
  };
  const shortList = (targets: readonly LiveAccessTarget[]): string => {
    const first = joinList(targets.slice(0, 3).map(nameOf));
    return targets.length > 3
      ? t("web.admin.tv.liveAccess.names.more", {
          names: first,
          count_text: numberText(targets.length - 3),
        })
      : first;
  };
  return { nameOf, shortList };
}
