import { useMemo } from "react";

import { useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { useAdminTvGuideSources, useAdminTvSources } from "@/pages/admin-tv/live/liveQueries";
import {
  counted,
  guideHeld,
  guideSourceHref,
  heldText,
  sourceHeld,
  sourceHref,
  SOURCES_HREF,
} from "@/pages/admin-tv/live/liveText";
import {
  failureReason,
  lostListings,
  sourceAttention,
  sourceDate,
  type AnySource,
} from "@/pages/admin-tv/live/sourceHealth";

import type { SettingsHealthItem } from "./useSettingsHealth";

/** The admin shell shows this on every page: it asks less often than the Sources page does. */
const EVERY_MS = 60_000;

/**
 * The live channel sources and guide sources that need the admin, for the
 * Dashboard's notice and the sidebar's mark. Empty, and nothing is read,
 * while live channels are turned off.
 */
export function useLiveTvAttention(): SettingsHealthItem[] {
  const t = useT();
  const settings = useAdminTvSettings().data?.value;
  const on = { enabled: !!settings?.enabled && settings.live_enabled, everyMs: EVERY_MS };
  const sources = useAdminTvSources(on).data;
  const guides = useAdminTvGuideSources(on).data;
  const importDir = settings?.import_dir;
  return useMemo(() => {
    const itemOf = (source: AnySource, href: string, held: string): SettingsHealthItem[] => {
      const why = sourceAttention(source);
      if (!why) return [];
      const said = {
        failing: {
          stateText: source.failing_since
            ? t("web.admin.tv.live.failing.since", { when: sourceDate(source.failing_since) })
            : t("web.admin.tv.live.status.failed"),
          detail: failureReason(t, source, importDir) ?? "",
        },
        held: { stateText: t("web.admin.tv.live.attention.held"), detail: held },
        lost: {
          stateText: t("web.admin.tv.live.attention.lost"),
          detail: t("web.admin.tv.live.guide.lost", counted(lostListings(source))),
        },
      }[why];
      return [
        {
          id: `live-tv-${href}`,
          label: source.name,
          state: "warn",
          ...said,
          action: { label: t("web.admin.settings.health.action.fix"), href, menu: SOURCES_HREF },
        },
      ];
    };
    return [
      ...(sources ?? []).flatMap((source) => {
        const held = sourceHeld(source);
        return itemOf(source, sourceHref(source.id), held ? heldText(t, held, false) : "");
      }),
      ...(guides ?? []).flatMap((guide) => {
        const held = guideHeld(guide);
        return itemOf(guide, guideSourceHref(guide.id), held ? heldText(t, held, true) : "");
      }),
    ];
  }, [sources, guides, importDir, t]);
}
