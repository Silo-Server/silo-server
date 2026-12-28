import { v2Problem } from "@/api/v2/problems.test-support";
import type {
  TVChannel,
  TVChannelList,
  TVOnNowItem,
  TVOnNowPage,
  TVOnNowPageQuery,
} from "@/api/v2/tv";

/**
 * A stand-in for the server's channel lists in tests: the same filters,
 * search, opening positions and cursors as `GET /api/v2/tv/on-now` and
 * `GET /api/v2/tv/channels`, over a lineup the test makes up. It keeps every
 * request it was sent, so a test can count them.
 */
export interface ListServer {
  channels: TVChannel[];
  /** A collection's channels, in its own order, by its id. */
  collections: Map<string, string[]>;
  /** What a channel shows now, by its id; a channel without one has nothing scheduled. */
  titles: Map<string, string>;
  revision: string;
  /** The instant the answers are for; programs run from a quarter hour before it. */
  nowMs: number;
  /** Cursors the server no longer takes: every one handed out before this was raised. */
  generation: number;
  onNowQueries: TVOnNowPageQuery[];
  channelQueries: Record<string, unknown>[];
  /** Held back until a test lets them through. */
  gate: Promise<void> | null;
  aborted: number;
  onNow: (query: TVOnNowPageQuery, signal?: AbortSignal) => Promise<TVOnNowPage>;
  channelList: (query?: Record<string, unknown>, signal?: AbortSignal) => Promise<TVChannelList>;
}

const NOW = "2026-01-02T18:44:00.000Z";

export function channelOf(
  id: string,
  name: string,
  number?: string,
  extra: Partial<TVChannel> = {},
): TVChannel {
  return {
    id,
    name,
    ...(number ? { number } : {}),
    mode: "live",
    tags: [],
    favorite: false,
    listed: true,
    ...extra,
  };
}

/** A lineup of `count` made-up channels, numbered from 1 in lineup order. */
export function lineupOf(count: number, extra?: (index: number) => Partial<TVChannel>) {
  return Array.from({ length: count }, (_, i) =>
    channelOf(`ch-${i + 1}`, `Channel ${i + 1}`, String(i + 1), extra?.(i)),
  );
}

interface ListQuery {
  limit?: number;
  cursor?: string;
  collection_id?: string;
  favorites_only?: boolean;
  group?: string;
  q?: string;
  around?: string;
  from_number?: string;
  offset?: number;
}

export function listServer(channels: TVChannel[] = []): ListServer {
  const server: ListServer = {
    channels,
    collections: new Map(),
    titles: new Map(),
    revision: "rev",
    nowMs: Date.parse(NOW),
    generation: 0,
    onNowQueries: [],
    channelQueries: [],
    gate: null,
    aborted: 0,
    onNow: async (query, signal) => {
      server.onNowQueries.push(query);
      signal?.addEventListener("abort", () => (server.aborted += 1));
      await server.gate;
      signal?.throwIfAborted();
      const at = new Date(server.nowMs).toISOString();
      const base = {
        lineup_revision: server.revision,
        server_time: at,
        timezone: "UTC",
        utc_offsets: [{ from: at, utc_offset_seconds: 0 }],
      };
      if (query.channel_id) {
        const channel = server.channels.find((candidate) => candidate.id === query.channel_id);
        if (!channel) throw v2Problem(404, "tv_channel_not_found", "No such channel.");
        return {
          ...base,
          items: [itemOf(channel)],
          page: { has_more: false },
          position: { offset: 0, total: 1 },
        };
      }
      const page = pageOf(query);
      return { ...base, ...page, items: page.items.map(itemOf) };
    },
    channelList: async (query = {}, signal) => {
      server.channelQueries.push(query);
      await server.gate;
      signal?.throwIfAborted();
      return { lineup_revision: server.revision, ...pageOf(query as ListQuery) };
    },
  };

  function itemOf(channel: TVChannel): TVOnNowItem {
    const title = server.titles.get(channel.id);
    if (!title) return { channel, reason: "no_program" };
    return {
      channel,
      now: {
        program: {
          id: `p-${channel.id}`,
          channel_id: channel.id,
          title,
          start_at: new Date(server.nowMs - 14 * 60_000).toISOString(),
          end_at: new Date(server.nowMs + 16 * 60_000).toISOString(),
          categories: [],
          is_live: false,
          is_new: false,
        },
      },
    };
  }

  /** The list a query names, in its order: a collection's own, a search's ranking, else the lineup's. */
  function listed(query: ListQuery): TVChannel[] {
    let list = server.channels;
    if (query.collection_id) {
      const ids = server.collections.get(query.collection_id);
      if (!ids) throw v2Problem(404, "tv_collection_not_found", "No such collection.");
      const byId = new Map(list.map((channel) => [channel.id, channel]));
      list = ids.flatMap((id) => byId.get(id) ?? []);
    }
    if (query.favorites_only) list = list.filter((channel) => channel.favorite);
    if (query.group) {
      // A group is its name to the letter: "News" and "news" are two groups.
      list = list.filter((channel) => channel.group === query.group);
    }
    const words = (query.q ?? "").toLowerCase().split(/\s+/).filter(Boolean);
    if (words.length === 0) return list;
    // Every word in the name, or at the start of the number; accents are kept, as on the server.
    const found = list.filter((channel) =>
      words.every(
        (word) =>
          channel.name.toLowerCase().includes(word) || (channel.number ?? "").startsWith(word),
      ),
    );
    const rank = (channel: TVChannel) =>
      words.length === 1 && channel.number === words[0]
        ? 0
        : channel.name.toLowerCase().startsWith(words.join(" "))
          ? 1
          : 2;
    return found
      .map((channel, index) => ({ channel, index }))
      .sort((a, b) => rank(a.channel) - rank(b.channel) || a.index - b.index)
      .map(({ channel }) => channel);
  }

  function pageOf(query: ListQuery) {
    const list = listed(query);
    const limit = query.limit ?? 50;
    const cursor = (at: number, back: boolean) => `${server.generation}:${back ? "b" : "f"}:${at}`;
    let from = 0;
    let to = limit;
    if (query.cursor) {
      if (query.around || query.from_number || query.offset !== undefined)
        throw v2Problem(422, "validation_failed", "A cursor is sent alone.");
      const [generation, way, at] = query.cursor.split(":");
      if (Number(generation) !== server.generation)
        throw v2Problem(400, "invalid_cursor", "The channel list changed.");
      // Back: the page that ends where the one it came from starts.
      if (way === "b") [from, to] = [Math.max(0, Number(at) - limit), Number(at)];
      else [from, to] = [Number(at), Number(at) + limit];
    } else if (query.around) {
      const index = list.findIndex((channel) => channel.id === query.around);
      if (index < 0) throw v2Problem(404, "tv_channel_not_found", "The list does not hold it.");
      from = Math.max(0, Math.min(index - Math.floor(limit / 2), list.length - limit));
      to = from + limit;
    } else if (query.from_number) {
      if (!/^\d+(?:[.-]\d+)?$/.test(query.from_number) || query.collection_id || query.q)
        throw v2Problem(422, "validation_failed", "Not a channel number here.");
      const wanted = Number.parseFloat(query.from_number.replace("-", "."));
      // A channel with no number, or one that is not a number, sorts after
      // every numbered one and is "at or after" any number: no number passes it.
      const index = list.findIndex((channel) => {
        const number = channel.number ?? "";
        if (!/^\d+(?:[.-]\d+)?$/.test(number)) return true;
        return Number.parseFloat(number.replace("-", ".")) >= wanted;
      });
      // Past the last channel: the list's last page.
      from = index < 0 ? Math.max(0, list.length - limit) : index;
      to = from + limit;
    } else if (query.offset !== undefined) {
      // At or past the end: no channel, the place as sent, and the way back to the last page.
      from = query.offset;
      to = from + limit;
    }
    to = Math.min(to, list.length);
    return {
      items: from >= list.length ? [] : list.slice(from, to),
      page:
        to < list.length ? { has_more: true, next_cursor: cursor(to, false) } : { has_more: false },
      position: {
        offset: from,
        total: list.length,
        ...(from > 0 ? { previous_cursor: cursor(Math.min(from, list.length), true) } : {}),
      },
    };
  }

  return server;
}
