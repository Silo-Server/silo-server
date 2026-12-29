import { useMemo } from "react";

import type { AdminTvIngest, AdminTvLiveViewer } from "@/api/v2/adminTvLive";
import { useAdminSessions } from "@/hooks/queries/admin/stats";
import { useAdminUsers } from "@/hooks/queries/admin/users";
import { useT } from "@/i18n";
import { useAdminTvStreams } from "@/pages/admin-tv/live/liveQueries";
import { isNotInBuild } from "@/pages/admin-tv/live/liveText";

import { liveActivityMethod } from "./liveActivityText";

export interface LiveEntry {
  viewer: AdminTvLiveViewer;
  playback: AdminTvIngest["playback"];
  channel: string;
  userName: string;
  method: string;
}

/** People watching a live channel now. They are not playback sessions: no library file plays. */
const watching = (viewers: readonly AdminTvLiveViewer[] | undefined) =>
  (viewers ?? []).filter((viewer) => viewer.state !== "ended");

/** How many streams run now, from the library and live, as Activity counts them. */
export function useStreamCount() {
  const { data: sessions = [] } = useAdminSessions();
  const streams = useAdminTvStreams();
  return sessions.length + watching(streams.data?.viewers).length;
}

/** The cards, search results and totals share one snapshot, including during a failed refetch. */
export function useLiveTvEntries() {
  const t = useT();
  const streams = useAdminTvStreams();
  const users = useAdminUsers({ enabled: !!streams.data?.viewers.length });
  const entries = useMemo(() => {
    if (!streams.data) return [];
    const names = new Map(users.data?.map((user) => [String(user.id), user.username]));
    const ingests = new Map(streams.data.ingests.map((ingest) => [ingest.id, ingest]));
    return watching(streams.data.viewers).map((viewer): LiveEntry => {
      // The viewer's own: two viewers of a channel can be given it in different forms.
      const playback =
        viewer.playback ?? (viewer.ingest_id ? ingests.get(viewer.ingest_id)?.playback : undefined);
      return {
        viewer,
        playback,
        method: liveActivityMethod(playback?.method) || "unknown",
        channel: viewer.channel_name
          ? [viewer.channel_number, viewer.channel_name].filter(Boolean).join(" ")
          : t("web.admin.tv.live.streams.unknownChannel"),
        userName: names.get(viewer.user_id) ?? t("web.admin.tv.live.streams.unknownUser"),
      };
    });
  }, [streams.data, users.data, t]);
  return {
    entries,
    pending: streams.isPending,
    failed: !!streams.error && !isNotInBuild(streams.error),
    retry: streams.refetch,
  };
}

/** The channel as its badge is drawn. */
export function liveChannelBadge({ viewer, channel }: LiveEntry) {
  return {
    name: viewer.channel_name ?? channel,
    color: viewer.channel_color,
    logo_url: viewer.channel_logo_url,
  };
}

export function liveClientLabel(viewer: AdminTvLiveViewer): string {
  return [viewer.client_name, viewer.client_version].filter(Boolean).join(" ");
}

/** Live streams have no library routing nodes. */
export function filterLiveEntries(
  entries: LiveEntry[],
  search: string,
  method: string | null,
  type: string | null,
  node: string | null,
) {
  if (node || (type && type !== "live")) return [];
  const query = search.toLowerCase();
  return entries.filter(({ viewer, userName, channel, method: current }) => {
    if (method && method !== current) return false;
    return (
      !query ||
      [
        userName,
        viewer.profile_name,
        channel,
        viewer.program_title,
        [viewer.client_name, viewer.client_version, viewer.device_platform]
          .filter(Boolean)
          .join(" "),
      ].some((value) => value?.toLowerCase().includes(query))
    );
  });
}
