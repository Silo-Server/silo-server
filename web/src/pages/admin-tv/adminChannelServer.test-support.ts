import type { AdminTvChannel } from "@/api/v2/adminTv";
import { v2Problem } from "@/api/v2/problems.test-support";

import { reply, tvChannel } from "./adminTv.test-support";

/** The query one read of the admin channel list was sent with. */
export type ChannelListRead = Record<string, string | number | boolean | undefined>;

/**
 * The admin channel list as the server answers it, over a lineup a test
 * holds: it filters, searches, orders, pages by cursor and counts on every
 * page, so a page under test shows only what it asked for. A cursor belongs
 * to the filters and the sort that made it and is refused with others, as
 * the server refuses it. `reads` is every query it got.
 */
export function channelListServer(lineup: AdminTvChannel[]) {
  const reads: ChannelListRead[] = [];
  const idReads: ChannelListRead[] = [];
  const isShown = (channel: AdminTvChannel) =>
    channel.enabled && channel.live?.source.enabled !== false;
  /** Whether another channel viewers can be shown has the number of this one. */
  const shares = (channel: AdminTvChannel) =>
    Boolean(channel.number) &&
    isShown(channel) &&
    lineup.some((row) => row.id !== channel.id && isShown(row) && row.number === channel.number);
  const keeps = (query: ChannelListRead) =>
    lineup.filter((channel) => {
      const needle = String(query.q ?? "").toLowerCase();
      if (
        needle &&
        ![channel.name, channel.number, channel.callsign].some((text) =>
          text?.toLowerCase().includes(needle),
        )
      )
        return false;
      if (query.enabled !== undefined && String(channel.enabled) !== String(query.enabled))
        return false;
      if (query.kind === "scheduled" && channel.live) return false;
      if (query.kind === "live" && !channel.live) return false;
      if (query.source_id && channel.live?.source.id !== query.source_id) return false;
      if (query.collection_id && !channel.collection_ids.includes(String(query.collection_id)))
        return false;
      if (query.uncollected && channel.collection_ids.length > 0) return false;
      if (Array.isArray(query.ids) && !query.ids.includes(channel.id)) return false;
      if (query.has_rule !== undefined) {
        if (channel.live) return false;
        if (String(Boolean(channel.schedule_rule)) !== String(query.has_rule)) return false;
      }
      if (query.available && (!channel.enabled || channel.live?.source.enabled === false))
        return false;
      if (query.shares_number && !shares(channel)) return false;
      if (query.source_enabled !== undefined) {
        if (!channel.live) return false;
        if (String(channel.live.source.enabled) !== String(query.source_enabled)) return false;
      }
      return true;
    });
  /** A number as the lineup reads it: "5", "5.1" and "5-2" by value, the rest after them. */
  const numberKey = (number: string | null | undefined): [number, number, number] => {
    const parts = /^(\d+)(?:[.-](\d+))?$/.exec(number ?? "");
    return parts ? [0, Number(parts[1]), Number(parts[2] ?? 0)] : [1, 0, 0];
  };
  const ordered = (rows: AdminTvChannel[], sort: unknown) => {
    const out = [...rows];
    const byName = (a: AdminTvChannel, b: AdminTvChannel) =>
      a.name.toLowerCase().localeCompare(b.name.toLowerCase());
    if (sort === "name") out.sort(byName);
    else if (sort === "number")
      out.sort((a, b) => {
        const [ka, kb] = [numberKey(a.number), numberKey(b.number)];
        return (
          ka[0] - kb[0] ||
          ka[1] - kb[1] ||
          ka[2] - kb[2] ||
          (a.number ?? "").localeCompare(b.number ?? "") ||
          byName(a, b)
        );
      });
    else if (sort === "-created_at") out.reverse();
    return out;
  };
  /** What a cursor is bound to: every filter and the sort, never the page size. */
  const scopeOf = (query: ChannelListRead) => {
    const { limit: _limit, cursor: _cursor, ...bound } = query;
    return JSON.stringify(Object.entries(bound).sort(([a], [b]) => a.localeCompare(b)));
  };
  return {
    reads,
    idReads,
    lineup,
    /** The channels a filter keeps, as a switch by filter would find them. */
    keeps,
    /** The ids-only read: the ids the filters keep, in number order, and how many in all. */
    answerIds(options: unknown) {
      const query = (options as { query?: ChannelListRead } | undefined)?.query ?? {};
      idReads.push({ ...query });
      const kept = ordered(keeps(query), "number");
      return reply(options, {
        ids: kept.slice(0, Number(query.limit ?? 10000)).map((channel) => channel.id),
        matching: kept.length,
      });
    },
    answer(options: unknown) {
      const query = (options as { query?: ChannelListRead } | undefined)?.query ?? {};
      reads.push({ ...query });
      if (typeof query.q === "string" && new TextEncoder().encode(query.q).length > 200)
        return Promise.reject(v2Problem(422, "validation_failed", "q is too long")) as never;
      const kept = ordered(keeps(query), query.sort);
      const limit = Number(query.limit ?? 50);
      let from = 0;
      if (query.cursor) {
        const [scope, after] = JSON.parse(atob(String(query.cursor))) as [string, number];
        if (scope !== scopeOf(query))
          return Promise.reject(
            v2Problem(400, "invalid_cursor", "The cursor belongs to another list."),
          ) as never;
        from = after;
      }
      const items = kept.slice(from, from + limit);
      const more = from + limit < kept.length;
      return reply(options, {
        items,
        page: more
          ? { has_more: true, next_cursor: btoa(JSON.stringify([scopeOf(query), from + limit])) }
          : { has_more: false },
        counts: {
          matching: kept.length,
          total: lineup.length,
          enabled: lineup.filter((channel) => channel.enabled).length,
          available: keeps({ available: true }).length,
        },
      });
    },
  };
}

/**
 * What a test answers a read it is not about: the channel list and the ids
 * read as a server with no channels answers them, anything else as an empty
 * page.
 */
export function emptyRead(op: string, options: unknown) {
  if (op === "GET /api/v2/admin/tv/channels") return channelListServer([]).answer(options);
  if (op === "GET /api/v2/admin/tv/channel-ids") return channelListServer([]).answerIds(options);
  return liveAccessRead(op, options) ?? reply(options, { items: [], page: { has_more: false } });
}

/** A read of live access on a server where nobody was given anything, or undefined for another read. */
export function liveAccessRead(op: string, options: unknown) {
  if (!op.startsWith("GET /api/v2/admin/tv/live-access/")) return undefined;
  if (op.endsWith("/upgrade")) return reply(options, {});
  return reply(options, {
    items: [],
    page: { has_more: false },
    channels: 0,
    has: 0,
    none: 0,
    channel_details: [],
    waiting: { count: 0, channel_ids: [] },
  });
}

/** The two reads of a lineup a test holds, as handlers by operation. */
export function lineupReads(lineup: () => AdminTvChannel[]) {
  return {
    "GET /api/v2/admin/tv/channels": (options: unknown) =>
      channelListServer(lineup()).answer(options),
    "GET /api/v2/admin/tv/channel-ids": (options: unknown) =>
      channelListServer(lineup()).answerIds(options),
  };
}

/** The source of the made-up lineup's live channels. */
export const SOURCE = {
  id: "src-1",
  name: "Made-up list",
  enabled: true,
  number_mode: "source",
} as const;

/**
 * A made-up lineup: 120 live channels of one source, every other one off,
 * then 10 scheduled channels, the last four with nothing to play.
 */
export function lineup(): AdminTvChannel[] {
  const live = Array.from({ length: 120 }, (_, i) =>
    tvChannel({
      id: `live-${i + 1}`,
      name: `Harbour ${String(i + 1).padStart(3, "0")}`,
      number: String(i + 1),
      mode: "live",
      enabled: i % 2 === 1,
      etag: `"l${i + 1}"`,
      collection_ids: i < 5 ? ["3"] : [],
      live: {
        source: SOURCE,
        present: true,
        source_name: `H${i + 1}`,
        source_number: String(i + 1),
        name_overridden: false,
        number_overridden: false,
      },
    }),
  );
  const scheduled = Array.from({ length: 10 }, (_, i) =>
    tvChannel({
      id: `sched-${i + 1}`,
      name: `Meadow ${i + 1}`,
      number: String(900 + i),
      etag: `"s${i + 1}"`,
      ...(i < 6
        ? { schedule_rule: { ordering: "shuffle" } as AdminTvChannel["schedule_rule"] }
        : {}),
    }),
  );
  return [...live, ...scheduled];
}

/** The server's answer to a delete by filter; `failed` of the channels stay. */
export function deleteByFilter(
  server: ReturnType<typeof channelListServer>,
  body: unknown,
  failed: number,
  options: unknown,
) {
  const sent = body as { filter?: Record<string, never>; expected_matched: number };
  const kept = server.keeps(sent.filter ?? {});
  if (sent.expected_matched !== kept.length)
    return Promise.reject(
      v2Problem(409, "conflict", "The list changed since it was shown. Nothing was changed.", {
        errors: [{ code: "count_changed", location: "body.expected_matched", detail: "" }],
      }),
    ) as never;
  const gone = kept.slice(0, kept.length - failed);
  for (const channel of gone) server.lineup.splice(server.lineup.indexOf(channel), 1);
  return reply(options, { matched: kept.length, deleted: gone.length, failed });
}

/** The server's answer to a switch by filter; `failures` is what it leaves undone. */
export function switchByFilter(
  server: ReturnType<typeof channelListServer>,
  body: unknown,
  failures: { kind: string; source_id?: string; count: number; reason: string }[],
  options: unknown,
) {
  const sent = body as {
    enabled: boolean;
    filter?: Record<string, never>;
    all?: boolean;
    expected_matched?: number;
  };
  const kept = server.keeps(sent.filter ?? {});
  if (sent.expected_matched !== undefined && sent.expected_matched !== kept.length)
    return Promise.reject(
      v2Problem(409, "conflict", "The list changed since it was shown. Nothing was switched.", {
        errors: [{ code: "count_changed", location: "body.expected_matched", detail: "" }],
      }),
    ) as never;
  // What the test says the server could not switch stays as it was.
  const todo = kept.filter((channel) => channel.enabled !== sent.enabled);
  const failed = failures.reduce((sum, failure) => sum + failure.count, 0);
  const changed = todo.slice(0, todo.length - failed);
  for (const channel of changed) channel.enabled = sent.enabled;
  return reply(options, {
    matched: kept.length,
    changed: changed.length,
    failed,
    failures,
    warnings: [],
  });
}
