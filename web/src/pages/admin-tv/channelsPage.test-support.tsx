import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { expect, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";

import {
  channelListServer,
  deleteByFilter,
  lineup,
  SOURCE,
  switchByFilter,
} from "./adminChannelServer.test-support";
import { channelRows, renderTvPage, reply, tvCollection } from "./adminTv.test-support";
import AdminTvChannels from "./AdminTvChannels";

/**
 * What the tests of the Channels page share: a made-up server for the page,
 * and what it is told to do. A test file mocks `v2` and the sign-in itself.
 */
export const CHANNELS = "GET /api/v2/admin/tv/channels";
export const SWITCH = "POST /api/v2/admin/tv/channels/switch";
export const DELETE_ALL = "POST /api/v2/admin/tv/channels/delete";
export const BULK = "PATCH /api/v2/admin/tv/channels/bulk";
export const DELETE = "DELETE /api/v2/admin/tv/channels/{channel_id}";
export const AUDIT = "GET /api/v2/admin/logs/audit";

interface ChannelsPageServer {
  server: ReturnType<typeof channelListServer>;
  writes: { op: string; body: unknown }[];
  /** A count a list with no rows is answered with, as a server behind its own rows would. */
  staleCount: number | null;
  /** The collections the server has now. */
  collectionsNow: ReturnType<typeof tvCollection>[];
  /** The activity log's latest row of a switch by filter, if any. */
  lastSwitch: unknown;
  /** While set, an edit of chosen channels is not answered until it settles. */
  heldWrite: Promise<void> | null;
  /** A read of the list the server fails, by its query. */
  failsRead: (query: Record<string, unknown>) => Error | null;
  /** While set, a read of the list is not answered until it settles. */
  heldRead: Promise<void> | null;
  /** The queries of the reads held back, as they arrived. */
  heldQueries: Record<string, unknown>[];
  /** Channels being watched live now, one viewer each. */
  watchedNow: string[];
  /** What the server refuses every switch by filter with, whatever its count. */
  refusesSwitch: Error | null;
  /** What the next switch by filter leaves undone. */
  deleteFails: number;
  switchFails: { kind: string; source_id?: string; count: number; reason: string }[];
}

/** The server as it is now; `serve` starts it over. */
export const page: ChannelsPageServer = {
  server: channelListServer([]),
  writes: [],
  staleCount: null,
  collectionsNow: [tvCollection({ id: "3", name: "Kids" })],
  lastSwitch: null,
  heldWrite: null,
  failsRead: () => null,
  heldRead: null,
  heldQueries: [],
  watchedNow: [],
  refusesSwitch: null,
  deleteFails: 0,
  switchFails: [],
};

export function serve(channels = lineup()) {
  page.server = channelListServer(channels);
  page.writes = [];
  page.watchedNow = [];
  page.refusesSwitch = null;
  page.switchFails = [];
  page.deleteFails = 0;
  page.heldWrite = null;
  page.lastSwitch = null;
  page.staleCount = null;
  page.failsRead = () => null;
  page.heldRead = null;
  page.heldQueries = [];
  page.collectionsNow = [tvCollection({ id: "3", name: "Kids" })];
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    const body = (options as { body?: unknown } | undefined)?.body;
    if (op === CHANNELS) {
      const query = (options as { query?: Record<string, unknown> } | undefined)?.query ?? {};
      const failure = page.failsRead(query);
      if (failure) {
        page.server.reads.push({ ...query } as (typeof page.server.reads)[number]);
        return Promise.reject(failure) as never;
      }
      const held = page.heldRead;
      if (held) page.heldQueries.push({ ...query });
      const stale = page.staleCount;
      const answer = held
        ? held.then(() => page.server.answer(options))
        : page.server.answer(options);
      if (stale === null) return answer;
      type Page = { items: unknown[]; counts: { matching: number } };
      return (answer as Promise<Page>).then((page) =>
        page.items.length > 0 ? page : { ...page, counts: { ...page.counts, matching: stale } },
      );
    }
    if (op === "GET /api/v2/admin/tv/settings")
      return reply(options, { enabled: true, live_enabled: true }, { ETag: '"settings"' });
    if (op === "GET /api/v2/admin/tv/collections")
      return reply(options, { items: page.collectionsNow, page: { has_more: false } });
    if (op === "GET /api/v2/admin/tv/sources")
      return reply(options, {
        items: [{ ...SOURCE, kind: "playlist" }],
        page: { has_more: false },
      });
    if (op === "GET /api/v2/admin/tv/sources/{source_id}/groups")
      return reply(options, {
        items: [
          { name: "", channels: 1, present: 1, enabled: 0 },
          { name: "News", channels: 120, present: 120, enabled: 60 },
        ],
        page: { has_more: false },
      });
    if (op === "GET /api/v2/admin/tv/streams")
      return reply(options, {
        ingests: [],
        resting: [],
        viewers: page.watchedNow.map((id) => ({
          session_id: `w-${id}`,
          channel_id: id,
          state: "ready",
        })),
      });
    if (op === AUDIT)
      return reply(options, {
        items: page.lastSwitch ? [page.lastSwitch] : [],
        page: { has_more: false },
      });
    if (op === "GET /api/v2/admin/tv/channel-ids") {
      const ids = page.server.lineup.map((channel) => channel.id);
      return reply(options, { ids, matching: ids.length });
    }
    if (op === "GET /api/v2/admin/tv/channel-numbers")
      return reply(options, { next_number: "7", in_use: false, used_by: [] });
    if (op === SWITCH) {
      page.writes.push({ op, body });
      if (page.refusesSwitch) return Promise.reject(page.refusesSwitch) as never;
      return switchByFilter(page.server, body, page.switchFails, options);
    }
    if (op === DELETE_ALL) {
      page.writes.push({ op, body });
      return deleteByFilter(page.server, body, page.deleteFails, options);
    }
    if (op === DELETE) {
      const { path, headers } = options as {
        path: { channel_id: string };
        headers: Record<string, string>;
      };
      const index = page.server.lineup.findIndex((row) => row.id === path.channel_id);
      if (page.server.lineup[index]?.etag !== headers["If-Match"])
        return Promise.reject(v2Problem(412, "precondition_failed", "stale")) as never;
      page.server.lineup.splice(index, 1);
      return reply(options, undefined);
    }
    if (op === BULK) {
      page.writes.push({ op, body });
      const items = (body as { items: { id: string; enabled: boolean }[] }).items;
      const answer = () =>
        reply(options, {
          items: items.map((item) => ({
            ...page.server.lineup.find((channel) => channel.id === item.id)!,
            enabled: item.enabled,
            warnings: [],
            number_in_use: false,
            number_used_by: [],
          })),
        });
      return page.heldWrite ? (page.heldWrite.then(answer) as never) : answer();
    }
    if (op.startsWith("GET ")) return reply(options, { items: [], page: { has_more: false } });
    throw new Error(`unexpected ${op}`);
  }) as never);
}

/** The made-up lineup with every channel a scheduled one. */
export const scheduledOnly = () =>
  lineup().map((channel) => ({ ...channel, mode: "scheduled" as const, live: undefined }));

/** A page of fifty rows takes longer than the default second to draw when the host is busy. */
export const PAGE_WAIT = { timeout: 4000 };
export const rows = () => channelRows();
export const lastRead = () => page.server.reads.at(-1)!;
// Each page has over 100 links. Wait for the row text without computing the
// accessible names of every row action each time the table renders.
export const NAME = { selector: "[data-testid=channel-name]" };
export const findChannel = (name: string) => screen.findByText(name, NAME, PAGE_WAIT);

/** The page as it opens, then showing every channel: what the reads below are counted from. */
export async function openAll() {
  renderTvPage(<AdminTvChannels />);
  const states = await screen.findByRole("group", { name: "Show" }, PAGE_WAIT);
  fireEvent.click(within(states).getByRole("button", { name: "All" }));
  await waitFor(() => expect(lastRead().available).toBeUndefined());
  page.server.reads.splice(0, page.server.reads.length - 1);
}
