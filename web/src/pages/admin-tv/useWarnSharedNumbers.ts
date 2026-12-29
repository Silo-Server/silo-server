import { useNavigate } from "react-router";
import { toast } from "sonner";

import {
  listAdminTvChannelPage,
  type AdminTvChannelFilter,
  type captureAdminTvAuthority,
} from "@/api/v2/adminTv";
import { useT } from "@/i18n";

import { counted } from "./live/liveText";

/** What the Channels page is opened with to list the channels that share a number. */
export const SHOW_SHARED = { show: "shared" } as const;
export const showsShared = (state: unknown) =>
  typeof state === "object" && state !== null && "show" in state && state.show === SHOW_SHARED.show;

/**
 * Says, after channels were enabled, how many of them share a number with
 * another that is enabled, and shows those when asked. Nothing was refused:
 * a read that fails says nothing.
 */
export function useWarnSharedNumbers() {
  const t = useT();
  const navigate = useNavigate();
  return async (
    of: AdminTvChannelFilter,
    authority: ReturnType<typeof captureAdminTvAuthority>,
  ) => {
    // They are enabled now, whatever the list they were picked from was narrowed to.
    const { enabled: _, available: __, ...rest } = of;
    const found = await listAdminTvChannelPage(
      { ...rest, shares_number: true, limit: 1 },
      authority,
    ).catch(() => null);
    if (!found?.counts.matching) return;
    toast.warning(t("web.admin.tv.channels.shared.warning", counted(found.counts.matching)), {
      duration: 15_000,
      action: {
        label: t("web.admin.tv.channels.shared.show"),
        onClick: () => navigate("/admin/live/channels", { state: SHOW_SHARED }),
      },
    });
  };
}
