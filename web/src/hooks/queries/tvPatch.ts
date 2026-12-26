import type { QueryClient } from "@tanstack/react-query";

import type { TVChannel, TVOnNowItem } from "@/api/v2/tv";
import type { GuideWindow } from "@/lib/tv/guide";
import type { LineupWindow } from "@/lib/tv/lineupWindow";

import { tvKeys, type ProfileId } from "./tvKeys";

/**
 * Changes one channel wherever the cache holds it: the channel
 * itself, the stretches of the lineup around a playing channel, On
 * Now and the guides. A favorite turned on shows at once, before any of them
 * is read again.
 */
export function patchChannel(
  queryClient: QueryClient,
  profileId: ProfileId,
  channelId: string,
  patch: Partial<TVChannel>,
) {
  queryClient.setQueryData<TVChannel>(tvKeys.channel(profileId, channelId), (channel) =>
    channel ? { ...channel, ...patch } : channel,
  );
  queryClient.setQueriesData<LineupWindow | null>(
    { queryKey: tvKeys.lineupWindows(profileId) },
    (held) =>
      held && {
        ...held,
        items: held.items.map((channel) =>
          channel.id === channelId ? { ...channel, ...patch } : channel,
        ),
      },
  );
  // Keep the time each block was read. Only a real read can advance a
  // search's refresh deadline or say which order the guide should draw.
  for (const [key, data] of queryClient.getQueriesData<{ items: TVOnNowItem[] }>({
    queryKey: tvKeys.onNows(profileId),
  })) {
    if (!data?.items.some((item) => item.channel.id === channelId)) continue;
    queryClient.setQueryData(
      key,
      {
        ...data,
        items: data.items.map((item) =>
          item.channel.id === channelId
            ? { ...item, channel: { ...item.channel, ...patch } }
            : item,
        ),
      },
      { updatedAt: queryClient.getQueryState(key)?.dataUpdatedAt },
    );
  }
  for (const [key, data] of queryClient.getQueriesData<GuideWindow>({
    queryKey: tvKeys.guides(profileId),
  })) {
    if (!data?.rows.some((row) => row.channel.id === channelId)) continue;
    queryClient.setQueryData(
      key,
      {
        ...data,
        rows: data.rows.map((row) =>
          row.channel.id === channelId ? { ...row, channel: { ...row.channel, ...patch } } : row,
        ),
      },
      { updatedAt: queryClient.getQueryState(key)?.dataUpdatedAt },
    );
  }
}
