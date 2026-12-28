import { useQuery } from "@tanstack/react-query";
import {
  adminTvScope,
  type AdminTvChannel,
  type AdminTvChannelSwitchFilter,
  type AdminTvSettings,
} from "@/api/v2/adminTv";
import { type AdminAuthority } from "@/api/v2/adminAuthority";
import { v2 } from "@/api/v2/request";
import { adminTvKeys } from "@/hooks/queries/admin/tv";
import { playingAt, programHeading, progressThrough } from "@/lib/tv/onNow";

import type { ChannelSort } from "./channelList";

export type Airing = { title: string; progress: number };
/** What is on a channel now: null for nothing, undefined where that is not known. */
export type AiringOf = (channelId: string) => Airing | null | undefined;

const NOT_KNOWN: AiringOf = () => undefined;

// One viewer read per lineup page, regardless of the number of rows. The admin
// list includes disabled and inaccessible stations, so join only by channel id.
// The read is a window of the lineup, in the lineup's order: a page that is
// filtered or sorted another way can hold channels outside it, and nothing is
// said of those.
export function useLineupPrograms(
  rows: readonly AdminTvChannel[],
  settings: AdminTvSettings | undefined,
  authority: AdminAuthority,
  filter: AdminTvChannelSwitchFilter,
  sort: ChannelSort,
): AiringOf {
  const first = rows.find(
    (c) =>
      c.enabled && (!c.live || (settings?.live_enabled && c.live.present && c.live.source.enabled)),
  );
  // The window starts at the page's first channel, where the page is in lineup order.
  const number = sort === "number" ? first?.number : undefined;
  const from = number && /^[0-9]{1,6}([.-][0-9]{1,4})?$/.test(number) ? number : undefined;
  // Viewer searches accept fewer terms than the administrator's filter.
  const q = filter.q && filter.q.split(/\s+/).length <= 8 ? filter.q : undefined;
  const query = filter.collection_id
    ? { collection_id: filter.collection_id }
    : q
      ? { q }
      : { from_number: from };
  const enabled = Boolean(settings?.enabled && first);
  const programs = useQuery({
    queryKey: [...adminTvKeys.all(adminTvScope(authority)), "playing", query],
    enabled,
    queryFn: async ({ signal }) => {
      const page = await v2("GET /api/v2/tv/on-now", {
        query: { limit: 100, ...query },
        profileContext: authority,
        signal,
      });
      const at = Date.parse(page.server_time);
      const airings = new Map<string, Airing>();
      for (const item of page.items) {
        const { now } = playingAt(item, at);
        if (!now) continue;
        const { program, summary } = now;
        airings.set(item.channel.id, {
          title: programHeading(program, summary),
          progress: progressThrough(Date.parse(program.start_at), Date.parse(program.end_at), at),
        });
      }
      return { airings, more: page.page?.has_more ?? false };
    },
    staleTime: 15000,
    refetchInterval: 30000,
    retry: false,
  });
  if (!enabled || programs.isError || !programs.data) return NOT_KNOWN;
  const { airings, more } = programs.data;
  // Whether the window holds every channel of the page. A viewer's search does
  // not find all that the administrator's does.
  // The channels no switch keeps out are the lineup itself, so that filter leaves its order.
  const { available: _, ...narrowed } = filter;
  const inOrder = from !== undefined && Object.keys(narrowed).length === 0;
  const complete = !filter.q && (inOrder || !more);
  return (id) => airings.get(id) ?? (complete ? null : undefined);
}
