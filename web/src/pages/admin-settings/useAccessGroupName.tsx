import type { ReactNode } from "react";

import type { AccessGroup } from "@/api/types";
import { useT } from "@/i18n";

/**
 * Names an access group by id, or the server's default group for null. Returns
 * null when the list doesn't hold it, so the caller says what an unknown group
 * looks like and it never reads as the default.
 */
export function useAccessGroupName(groups: AccessGroup[] | undefined) {
  const t = useT();
  return (id: string | null): ReactNode => {
    const group = groups?.find((candidate) =>
      id === null ? candidate.is_default : String(candidate.id) === id,
    );
    if (!group) return null;
    const name = <bdi>{group.name}</bdi>;
    return id === null ? t("web.admin.settings.invitations.create.defaultGroup", { name }) : name;
  };
}
