// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvSourceChannel, AdminTvSourceChannelSwitch } from "@/api/v2/adminTvLive";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY, tvCollection } from "../adminTv.test-support";
import {
  calls,
  channel,
  CHANNELS,
  GET_SOURCE,
  open,
  page,
  PATCH_SOURCE,
  serve,
  source,
} from "./liveAdmin.test-support";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: [{ id: 5, username: "sam" }] }),
}));

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
  vi.mocked(toast.success).mockReset();
});
afterEach(cleanup);

type Query = {
  limit?: number;
  cursor?: string;
  group?: string;
  enabled?: string;
  present?: string;
  matched?: string;
  playable?: string;
  match?: string;
  channel_id?: string;
  q?: string;
};
const GROUPS = "GET /api/v2/admin/tv/sources/{source_id}/groups";
const SOURCES = "GET /api/v2/admin/tv/sources";
const STREAMS = "GET /api/v2/admin/tv/streams";
const SWITCH = "POST /api/v2/admin/tv/sources/{source_id}/channels/switch";

/**
 * A server for one source's channels: it filters, searches and pages them
 * as the real one does, counts them on the source and its groups, and
 * switches them.
 */
function serveChannels(
  list: AdminTvSourceChannel[],
  extra: Parameters<typeof serve>[0] = {},
  // The most rows the server gives a page: `limit` is a ceiling, and a server
  // may give fewer. A test about counts and choices, not about the rows of a
  // page, takes a short page: fifty rows are fifty rows to draw at each read.
  pageRows = Number.POSITIVE_INFINITY,
) {
  const counted = () =>
    source({
      channel_count: list.length,
      present_count: list.filter((c) => c.present).length,
      enabled_count: list.filter((c) => c.enabled).length,
      present_enabled_count: list.filter((c) => c.enabled && c.present).length,
      mapped_count: 0,
      unmapped_count: 0,
    });
  // The list's filters, as a query sends them or as a switch does.
  const keeps = (query: { [K in keyof Query]?: Query[K] | boolean }) =>
    list.filter(
      (c) =>
        (!query.channel_id || c.channel_id === query.channel_id) &&
        (query.group === undefined || (c.source_group ?? "") === query.group) &&
        (query.enabled === undefined || String(c.enabled) === String(query.enabled)) &&
        (query.present === undefined || String(c.present) === String(query.present)) &&
        (query.match === undefined || c.guide.match === query.match) &&
        (!query.q || c.name.toLowerCase().includes(String(query.q).toLowerCase())),
    );
  serve({
    [GET_SOURCE]: counted,
    [SOURCES]: () => page([counted()]),
    [CHANNELS]: (options) => {
      const query = (options.query ?? {}) as Query;
      const kept = keeps(query);
      const from = Number(query.cursor ?? 0);
      const to = from + Math.min(query.limit ?? 500, pageRows);
      return {
        items: kept.slice(from, to),
        ...(query.cursor ? {} : { matching: kept.length }),
        page: to < kept.length ? { has_more: true, next_cursor: String(to) } : { has_more: false },
      };
    },
    [GROUPS]: () => {
      const names = [...new Set(list.map((c) => c.source_group ?? ""))].sort();
      return page(
        names.map((name) => {
          const of = list.filter((c) => (c.source_group ?? "") === name);
          return {
            name,
            channel_count: of.length,
            present_count: of.filter((c) => c.present).length,
            enabled_count: of.filter((c) => c.enabled).length,
          };
        }),
      );
    },
    [SWITCH]: (options) => {
      const body = options.body as AdminTvSourceChannelSwitch;
      const ids = new Set(body.channel_ids ?? []);
      const matched = body.filter
        ? keeps(body.filter)
        : list.filter((c) => body.all || ids.has(c.channel_id));
      if (!body.channel_ids && body.expected_matched !== matched.length)
        throw v2Problem(409, "conflict", "The list changed since it was shown.", {
          errors: [{ code: "count_changed", location: "body.expected_matched", detail: "" }],
        });
      const changed = matched.filter((c) => c.enabled !== body.enabled);
      for (const c of changed) c.enabled = body.enabled;
      return { matched: matched.length, changed: changed.length };
    },
    ...extra,
  });
}

const queries = () => calls(CHANNELS).map((call) => (call as { query?: Query }).query ?? {});

describe("a source's channels", () => {
  const many = () =>
    Array.from({ length: 631 }, (_, index) =>
      channel(index + 1, { source_group: index % 2 ? "News" : "Sports" }),
    );
  /** A page of the 631 short enough to draw quickly; the counts are of all of them. */
  const SHORT_PAGE = 6;

  it("reads only the page shown, and pages on the server", async () => {
    serveChannels(many());
    open("/admin/live/sources/s1");

    expect(await screen.findByText("Channel 1")).toBeVisible();
    expect(screen.getAllByRole("switch", { name: /^Enable Channel/ })).toHaveLength(50);
    expect(screen.getByText("Showing 1-50 of 631")).toBeVisible();
    expect(queries()).toEqual([{ limit: 50 }]);
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    expect(await screen.findByText("Channel 51")).toBeVisible();
    expect(queries().at(-1)).toEqual({ limit: 50, cursor: "50" });
    fireEvent.click(screen.getByRole("button", { name: "Previous page" }));
    expect(await screen.findByText("Channel 1")).toBeVisible();
  });

  it("goes back to the first page when the last one has emptied", async () => {
    serveChannels(
      [1, 2, 3].map((index) => channel(index)),
      {},
      2,
    );
    open("/admin/live/sources/s1");
    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "Disabled" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Next page" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    // Turned on, the only channel of the last page is not one of those that are off.
    fireEvent.click(await screen.findByRole("switch", { name: "Enable Channel 3" }));

    expect(await screen.findByText("Channel 1")).toBeVisible();
    expect(screen.queryByText("No matching channels.")).toBeNull();
  });

  it("searches on the server once typing pauses, and keeps what is chosen", async () => {
    serveChannels(many(), {}, SHORT_PAGE);
    open("/admin/live/sources/s1");

    expect(await screen.findByText("Channel 1")).toBeVisible();
    fireEvent.change(screen.getByRole("searchbox", { name: "Search channels" }), {
      target: { value: "channel 631" },
    });
    expect(await screen.findByText("Channel 631")).toBeVisible();
    expect(queries().at(-1)).toEqual({ limit: 50, q: "channel 631" });
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Channel 631" }));
    fireEvent.change(screen.getByRole("searchbox", { name: "Search channels" }), {
      target: { value: "" },
    });
    expect(await screen.findByText("1 selected")).toBeVisible();
    // Typing asked once, when it paused; nothing is read again on a timer.
    expect(queries().filter((query) => query.q)).toHaveLength(1);
  });

  it("offers no next page while the page shown is of other filters", async () => {
    const list = many();
    let hold: ((value: unknown) => void) | null = null;
    serveChannels(list, {}, SHORT_PAGE);
    const answer = vi.mocked(v2).getMockImplementation()!;
    vi.mocked(v2).mockImplementation(((op: string, options: { query?: Query }) => {
      if (op === CHANNELS && options.query?.enabled === "true")
        return new Promise((resolve) => (hold = resolve));
      return answer(op as never, options as never);
    }) as never);
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    expect(screen.getByRole("button", { name: "Next page" })).toBeEnabled();
    fireEvent.click(screen.getByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "Enabled" }));
    await waitFor(() => expect(hold).not.toBeNull());
    expect(screen.getByRole("button", { name: "Next page" })).toBeDisabled();
    // Nor acts on the rows of the page shown, which are not the filter's.
    expect(screen.getByRole("checkbox", { name: "Select all shown" })).toBeDisabled();
    expect(screen.getByRole("checkbox", { name: "Select Channel 1" })).toBeDisabled();
    expect(screen.getByRole("switch", { name: "Enable Channel 1" })).toBeDisabled();
  });

  it("forgets a whole choice when what the list shows changes, and says what it covers", async () => {
    serveChannels(many(), {}, SHORT_PAGE);
    open("/admin/live/sources/s1");
    const bar = () => screen.getByRole("group", { name: "Selected channels" });

    fireEvent.click(await screen.findByRole("button", { name: "Select all 631" }));
    expect(within(bar()).getByText("631 selected")).toBeVisible();
    expect(within(bar()).getByText("All source groups")).toBeVisible();
    fireEvent.click(screen.getByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "Disabled" }));
    await waitFor(() => expect(within(bar()).queryByText("631 selected")).toBeNull());
    expect(within(bar()).queryByRole("button", { name: "Disable" })).toBeNull();

    fireEvent.click(screen.getByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
    fireEvent.click(screen.getByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "Sports" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select all 316" }));
    expect(within(bar()).getByText("Sports")).toBeVisible();
    fireEvent.click(screen.getByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "News" }));
    await waitFor(() => expect(within(bar()).queryByText("316 selected")).toBeNull());

    fireEvent.click(await screen.findByRole("button", { name: "Select all 315" }));
    fireEvent.change(screen.getByRole("searchbox", { name: "Search channels" }), {
      target: { value: "channel 2" },
    });
    expect(within(bar()).queryByText("315 selected")).toBeNull();
    // The server still has the previous, empty search while the user is typing.
    expect(within(bar()).queryByRole("button", { name: /^Select all/ })).toBeNull();
    expect(screen.getByRole("checkbox", { name: "Select all shown" })).toBeDisabled();
  });

  it("asks before turning the source on with the count of channels switched on the page", async () => {
    serveChannels([channel(1), channel(2), channel(3)], {
      [PATCH_SOURCE]: () => source({ enabled: true, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Channel 1" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Channel 2" }));
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Enable Channel 2" })).toBeChecked(),
    );
    fireEvent.click(screen.getByRole("switch", { name: "Enabled" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(
      await within(confirm).findByText(
        /2 enabled channels will appear in the guide for permitted viewers/,
      ),
    ).toBeVisible();
  });

  it("keeps a whole choice made while an earlier switch ran", async () => {
    let finish: (value: unknown) => void = () => {};
    serveChannels(
      many(),
      { [SWITCH]: () => new Promise((resolve) => (finish = resolve)) },
      SHORT_PAGE,
    );
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "Sports" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select all 316" }));
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    fireEvent.click(screen.getByRole("button", { name: "Clear" }));
    fireEvent.click(screen.getByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "News" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select all 315" }));
    finish({ matched: 316, changed: 316 });
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(1));
    await waitFor(() => expect(screen.getByText("315 selected")).toBeVisible());
  });

  it("asks the server for a state and a group", async () => {
    serveChannels(many(), {}, SHORT_PAGE);
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "Without guide" }));
    await waitFor(() => expect(queries().at(-1)).toEqual({ limit: 50, matched: "false" }));
    fireEvent.click(screen.getByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "News" }));
    await waitFor(() =>
      expect(queries().at(-1)).toEqual({ limit: 50, matched: "false", group: "News" }),
    );
  });

  it("turns a whole source on in one switch", async () => {
    serveChannels(many(), {}, SHORT_PAGE);
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Select all 631" }));
    expect(await screen.findByText("631 selected")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Add to collection" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(1));
    expect(calls(SWITCH)[0]!.body).toEqual({ enabled: true, all: true, expected_matched: 631 });
    // Read again: the counts and the page show it, and nothing stays chosen.
    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Enable Channel 1" })).toBeChecked(),
    );
    expect(screen.getByText("Showing 1-6 of 631")).toBeVisible();
  });

  it("asks before a whole group is turned off, with who is watching a channel of it", async () => {
    const watched = (id: string) => ({ session_id: `w-${id}`, channel_id: id, state: "ready" });
    serveChannels(
      many(),
      // One viewer on a sports channel, one on a news channel.
      {
        [STREAMS]: () => ({
          ingests: [],
          resting: [],
          viewers: [watched("ch-2"), watched("ch-1")],
        }),
      },
      SHORT_PAGE,
    );
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "Sports" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select all 316" }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Disable 316 channels?" });
    await within(confirm).findByText(/1 active viewer will be disconnected/);
    expect(calls(SWITCH)).toHaveLength(0);
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(1));
    expect(calls(SWITCH)[0]!.body).toEqual({
      enabled: false,
      filter: { group: "Sports" },
      expected_matched: 316,
    });
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("switches off no more of a source than the question said", async () => {
    const list = many().map((c) => ({ ...c, enabled: true }));
    serveChannels(list, {}, SHORT_PAGE);
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByRole("button", { name: "Select all 631" }));
    // A refresh adds channels the page has not read.
    for (let i = 0; i < 80; i++) list.push(channel(700 + i, { enabled: true }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Disable 631 channels?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));
    await within(confirm).findByText("Disable 711 channels?");
    expect(calls(SWITCH)[0]!.body).toEqual({ enabled: false, all: true, expected_matched: 631 });
    expect(list.every((c) => c.enabled)).toBe(true);
  });

  it("asks before all of a short source is turned off, and before one channel someone watches is", async () => {
    const list = [1, 2, 3].map((n) => channel(n, { enabled: true }));
    const viewers = [{ session_id: "w", channel_id: "ch-2", state: "ready" }];
    serveChannels(list, { [STREAMS]: () => ({ ingests: [], resting: [], viewers }) });
    open("/admin/live/sources/s1");
    const whole = await screen.findByRole("checkbox", { name: "Select all shown" });
    await waitFor(() => expect(whole).toBeEnabled());
    fireEvent.click(whole);
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const all = await screen.findByRole("alertdialog", { name: "Disable 3 channels?" });
    fireEvent.click(within(all).getByRole("button", { name: "Cancel" }));
    fireEvent.click(screen.getByRole("button", { name: "Clear" }));

    // Its own switch ends the stream just as well.
    fireEvent.click(screen.getByRole("switch", { name: "Enable Channel 2" }));
    const one = await screen.findByRole("alertdialog", { name: "Disable 1 channel?" });
    await within(one).findByText(/1 active viewer will be disconnected/);
    expect(calls(SWITCH)).toHaveLength(0);
    fireEvent.click(within(one).getByRole("button", { name: "Cancel" }));
    fireEvent.click(screen.getByRole("switch", { name: "Enable Channel 1" }));
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(1));
    expect(calls(SWITCH)[0]!.body).toEqual({ enabled: false, channel_ids: ["ch-1"] });
  });

  it("says when nothing is left to turn off, and asks nothing by itself afterwards", async () => {
    const list = many().map((c) => ({ ...c, enabled: true }));
    serveChannels(list, {}, SHORT_PAGE);
    open("/admin/live/sources/s1");
    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "Enabled" }));
    await waitFor(() => expect(queries().at(-1)).toMatchObject({ enabled: "true" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select all 631" }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog");
    // Another administrator turns them off first.
    for (const c of list) c.enabled = false;
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));
    await waitFor(() =>
      expect(vi.mocked(toast.success)).toHaveBeenCalledWith("No channels remaining to update."),
    );
    expect(screen.queryByRole("alertdialog")).toBeNull();
    fireEvent.click(screen.getByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select all 631" }));
    expect(await screen.findByText("631 selected")).toBeVisible();
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("switches all of a search and a state, and asks again when they keep another number", async () => {
    const list = many().map((c) => ({ ...c, enabled: true }));
    serveChannels(list, {}, 2);
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.change(screen.getByRole("searchbox", { name: "Search channels" }), {
      target: { value: "channel 63" },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Select all 3" }));
    // Meanwhile a refresh adds one the search finds too.
    list.push(channel(639, { source_group: "News", enabled: true }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Disable 3 channels?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));
    // Refused, and nothing was switched: the new number is shown and waits for a second yes.
    await within(confirm).findByText("Disable 4 channels?");
    expect(within(confirm).getByRole("alert")).toHaveTextContent(/The channel list changed/);
    expect(list.every((c) => c.enabled)).toBe(true);
    const again = within(confirm).getByRole("button", { name: "Disable" });
    await waitFor(() => expect(again).toBeEnabled());
    fireEvent.click(again);
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(2));
    expect(calls(SWITCH)[1]!.body).toEqual({
      enabled: false,
      filter: { q: "channel 63" },
      expected_matched: 4,
    });
    await waitFor(() => expect(list.filter((c) => !c.enabled)).toHaveLength(4));
  });

  it("turns a whole group on as that group", async () => {
    serveChannels(many(), {}, SHORT_PAGE);
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "Sports" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select all 316" }));
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(1));
    expect(calls(SWITCH)[0]!.body).toEqual({
      enabled: true,
      filter: { group: "Sports" },
      expected_matched: 316,
    });
  });

  it("turns chosen channels on by id, and one channel by its switch", async () => {
    serveChannels([channel(1), channel(2), channel(3)]);
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Channel 1" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Channel 3" }));
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(1));
    expect(calls(SWITCH)[0]!.body).toEqual({ enabled: true, channel_ids: ["ch-1", "ch-3"] });
    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Enable Channel 1" })).toBeChecked(),
    );
    fireEvent.click(screen.getByRole("switch", { name: "Enable Channel 2" }));
    await waitFor(() => expect(calls(SWITCH)).toHaveLength(2));
    expect(calls(SWITCH)[1]!.body).toEqual({ enabled: true, channel_ids: ["ch-2"] });
  });

  it("says when a switch failed, and reads the list again", async () => {
    const { toast } = await import("sonner");
    serveChannels([channel(1), channel(2)], {
      [SWITCH]: () => {
        throw v2Problem(503, "unavailable", "Try again.");
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Channel 1" }));
    const reads = queries().length;
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalled());
    await waitFor(() => expect(queries().length).toBeGreaterThan(reads));
    expect(screen.getByText("1 selected")).toBeVisible();
  });

  it("keeps a channel chosen while a switch was running", async () => {
    let finish: (value: unknown) => void = () => {};
    serveChannels([channel(1), channel(2)], {
      [SWITCH]: () => new Promise((resolve) => (finish = resolve)),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Channel 1" }));
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Channel 2" }));
    const reads = queries().length;
    finish({ matched: 1, changed: 1 });
    await waitFor(() => expect(queries().length).toBeGreaterThan(reads));
    expect(await screen.findByText("1 selected")).toBeVisible();
    expect(screen.getByRole("checkbox", { name: "Select Channel 2" })).toBeChecked();
  });

  it("shows every channel again when the group it was narrowed to is gone", async () => {
    const list = [channel(1, { source_group: "News" }), channel(2, { source_group: "Sports" })];
    serveChannels(list);
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "News" }));
    await waitFor(() => expect(screen.queryByText("Channel 2")).toBeNull());
    // A refresh put every channel in no group.
    for (const c of list) c.source_group = undefined;
    fireEvent.click(screen.getByRole("switch", { name: "Enable Channel 1" }));
    expect(await screen.findByText("Channel 2")).toBeVisible();
  });

  it("offers a retry when the TV collections cannot be read", async () => {
    let fail = true;
    serveChannels([channel(1)], {
      "GET /api/v2/admin/tv/collections": () => {
        if (fail) throw v2Problem(503, "unavailable", "Try again.");
        return page([tvCollection()]);
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Channel 1" }));
    fireEvent.click(await screen.findByRole("button", { name: "Add to collection" }));
    const dialog = await screen.findByRole("dialog");
    fail = false;
    fireEvent.click(await within(dialog).findByRole("button", { name: "Retry" }));
    expect(await within(dialog).findByRole("combobox")).toBeVisible();
  });

  it("adds the chosen channels to a TV collection as it stands now", async () => {
    const put = "PUT /api/v2/admin/tv/collections/{collection_id}/channels";
    serveChannels([channel(1), channel(2), channel(3)], {
      "GET /api/v2/admin/tv/collections": () => page([tvCollection({ channel_ids: ["x"] })]),
      // Someone added ch-2 and "y" since the list was read.
      "GET /api/v2/admin/tv/collections/{collection_id}": () =>
        tvCollection({ channel_ids: ["x", "ch-2", "y"], etag: '"k2"' }),
      [put]: (options) =>
        tvCollection({ channel_ids: (options.body as { channel_ids: string[] }).channel_ids }),
    });
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all shown" }));
    fireEvent.click(await screen.findByRole("button", { name: "Add to collection" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("combobox"));
    fireEvent.click(await screen.findByRole("option", { name: "Kids" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(calls(put)).toHaveLength(1));
    expect(calls(put)[0]!.body).toEqual({ channel_ids: ["x", "ch-2", "y", "ch-1", "ch-3"] });
  });

  it("checks the union against the collection limit again after a conflicting write", async () => {
    const put = "PUT /api/v2/admin/tv/collections/{collection_id}/channels";
    const ids = Array.from({ length: 9999 }, (_, index) => String(index));
    let reads = 0;
    serveChannels([channel(1)], {
      "GET /api/v2/admin/tv/collections": () => page([tvCollection()]),
      "GET /api/v2/admin/tv/collections/{collection_id}": () =>
        tvCollection({ channel_ids: reads++ === 0 ? ids : [...ids, "other"] }),
      [put]: () => {
        throw v2Problem(412, "precondition_failed", "changed");
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Channel 1" }));
    fireEvent.click(screen.getByRole("button", { name: "Add to collection" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("combobox"));
    fireEvent.click(await screen.findByRole("option", { name: "Kids" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await within(dialog).findByRole("alert")).toBeVisible();
    expect(calls(put)).toHaveLength(1);
    expect(reads).toBe(2);
  });

  it("makes a collection where the chosen channels are added, and only once when adding fails", async () => {
    const post = "POST /api/v2/admin/tv/collections";
    const put = "PUT /api/v2/admin/tv/collections/{collection_id}/channels";
    const made = tvCollection({ id: "9", name: "Weekend", channel_ids: [], etag: '"n1"' });
    let fail = true;
    serveChannels([channel(1), channel(2)], {
      "GET /api/v2/admin/tv/collections": () => page([tvCollection()]),
      "GET /api/v2/admin/tv/collections/{collection_id}": () => made,
      [post]: () => made,
      [put]: (options) => {
        if (fail) throw v2Problem(500, "internal_error", "Not now.");
        return { ...made, channel_ids: (options.body as { channel_ids: string[] }).channel_ids };
      },
    });
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all shown" }));
    fireEvent.click(await screen.findByRole("button", { name: "Add to collection" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(await within(dialog).findByRole("button", { name: "New collection" }));
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: " Weekend " } });
    fireEvent.click(within(dialog).getByRole("radio", { name: "Granted profiles only" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Create collection" }));

    // Made, but still empty: it is chosen, and Add tries again with the same channels.
    expect(await within(dialog).findByRole("alert")).toBeVisible();
    expect(within(dialog).getByRole("combobox")).toHaveTextContent("Weekend");
    fail = false;
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(calls(post).map((call) => call.body)).toEqual([
      { name: "Weekend", default_visible: false },
    ]);
    expect(calls(put).at(-1)).toMatchObject({
      path: { collection_id: "9" },
      body: { channel_ids: ["ch-1", "ch-2"] },
    });
  });

  it("adds to a collection that keeps a group in sync, beside the group", async () => {
    serveChannels([channel(1)], {
      "GET /api/v2/admin/tv/collections": () =>
        page([
          tvCollection({
            name: "Newsroom",
            groups: [
              {
                source_id: "s1",
                group: "News",
                state: "following",
                channel_count: 4,
                left_out_count: 0,
              },
            ],
          }),
        ]),
    });
    open("/admin/live/sources/s1");

    await screen.findByText("Channel 1");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all shown" }));
    fireEvent.click(await screen.findByRole("button", { name: "Add to collection" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(await within(dialog).findByRole("combobox"));
    expect(await screen.findByRole("option", { name: "Newsroom" })).toBeVisible();
  });
});
