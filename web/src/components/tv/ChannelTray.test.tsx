// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import type { TVCollection, TVGroup } from "@/api/v2/tv";
import { applyTVFrame } from "@/hooks/queries/tv";
import { LIST_PAGE, LIST_PAGES_HELD } from "@/hooks/queries/tvListWindow";
import { readListByGroup, rememberListByGroup } from "@/lib/tv/guideView";
import { channelOf, lineupOf, listServer, type ListServer } from "@/lib/tv/listServer.test-support";
import { ChannelTray } from "./ChannelTray";

// The list talks to the server's own stand-in: every request it makes is kept and counted.
const api = vi.hoisted(() => ({
  server: null as unknown,
  collections: [] as unknown[],
  groups: [] as unknown[],
  refresh: null as (() => void) | null,
}));
const server = () => api.server as ListServer;
vi.mock("@/api/v2/tv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/tv")>()),
  readTVOnNowPage: (query: never, signal?: AbortSignal) => server().onNow(query, signal),
  readTVChannels: (query: never, signal?: AbortSignal) => server().channelList(query, signal),
  // Every read answers the lineup the list server is at.
  readTVCollections: async () => ({ items: api.collections, lineup_revision: server().revision }),
  readTVGroups: async () => ({
    items: api.groups,
    page: { has_more: false },
    lineup_revision: server().revision,
  }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));
// The moment the rows drawn go out of date is the test's to call.
vi.mock("@/hooks/useRefreshAt", () => ({
  useRefreshAt: (_due: number | null, refresh: () => void) => void (api.refresh = refresh),
  ON_NOW_IDLE_REFRESH_MS: 0,
}));
const NOW = Date.parse("2026-01-02T18:44:00.000Z");
vi.mock("@/hooks/useServerNow", () => ({ useServerNow: () => NOW }));

// jsdom lays nothing out: the list is given a height, so it draws only what
// fits. Until it is laid out (a dialog not yet shown) it has none, and a
// browser ignores a scroll then, as here.
const LIST_HEIGHT = 640;
const ROW = 64;
const layout = { ready: true, scrolledTo: [] as number[] };
const resized: (() => void)[] = [];
const saved = new Map<string, PropertyDescriptor | undefined>();
beforeAll(() => {
  for (const name of ["offsetHeight", "clientHeight", "scrollHeight"] as const) {
    saved.set(name, Object.getOwnPropertyDescriptor(HTMLElement.prototype, name));
    Object.defineProperty(HTMLElement.prototype, name, {
      configurable: true,
      get(this: HTMLElement) {
        if (this.dataset.trayScroll === undefined || !layout.ready) return 0;
        // The list's full height, as its rows stack up.
        return name === "scrollHeight" ? 1e9 : LIST_HEIGHT;
      },
    });
  }
  saved.set("scrollTo", Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollTo"));
  HTMLElement.prototype.scrollTo = function (
    this: HTMLElement,
    options?: ScrollToOptions | number,
  ) {
    if (!layout.ready || typeof options !== "object" || options.top === undefined) return;
    layout.scrolledTo.push(options.top);
    this.scrollTop = options.top;
    // Browsers queue scroll events after the current layout pass.
    queueMicrotask(() => {
      if (this.isConnected) this.dispatchEvent(new Event("scroll"));
    });
  } as typeof HTMLElement.prototype.scrollTo;
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(private readonly callback: ResizeObserverCallback) {
        resized.push(() => this.callback([], this as unknown as ResizeObserver));
      }
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
});
afterAll(() => {
  for (const [name, descriptor] of saved)
    if (descriptor) Object.defineProperty(HTMLElement.prototype, name, descriptor);
    else Reflect.deleteProperty(HTMLElement.prototype, name);
  vi.unstubAllGlobals();
});

beforeEach(() => {
  layout.ready = true;
  layout.scrolledTo = [];
  resized.length = 0;
  api.server = listServer();
  api.collections = [];
  api.groups = [];
  api.refresh = null;
  localStorage.clear();
});
afterEach(cleanup);

async function open(currentId: string, initialNumber?: string) {
  const onPick = vi.fn();
  const onClose = vi.fn();
  const queryClient = new QueryClient();
  render(
    <QueryClientProvider client={queryClient}>
      <ChannelTray
        currentId={currentId}
        initialNumber={initialNumber}
        onPick={onPick}
        onShowInGuide={vi.fn()}
        onClose={onClose}
      />
    </QueryClientProvider>,
  );
  const dialog = within(screen.getByRole("dialog", { name: "Channels" }));
  const rows = () => dialog.queryAllByRole("button").filter((button) => button.dataset.channel);
  const ids = () => rows().map((row) => row.dataset.channel);
  const focused = () => (document.activeElement as HTMLElement | null)?.dataset.channel;
  // The first rows are in: the list is read, laid out and focused.
  await waitFor(() =>
    expect(rows().length + dialog.queryAllByRole("status").length).toBeGreaterThan(0),
  );
  return { tray: dialog, rows, ids, focused, onPick, queryClient };
}
const box = () => document.querySelector<HTMLElement>("[data-tray-scroll]")!;
/** Scrolls the list as a wheel or a finger would. */
const scrollTo = (top: number) =>
  act(() => {
    box().scrollTop = top;
    fireEvent.scroll(box());
  });
/** Where the list's scroll puts row `index` of the rows held in the middle of the list. */
const centred = (index: number) => index * ROW - LIST_HEIGHT / 2 + ROW / 2;
const key = (k: string) => fireEvent.keyDown(document.activeElement!, { key: k });
/** What each list request named besides its page size and the logo's width. */
const asked = () =>
  server().onNowQueries.map(({ limit: _limit, logo_width: _logo, ...rest }) => rest);
const listRequests = () => asked().filter((query) => !("channel_id" in query));
const settle = (ms = 400) => act(() => new Promise<void>((resolve) => setTimeout(resolve, ms)));

const twoGroups = (count: number): TVGroup[] => [
  { name: "Harbor", channel_count: Math.ceil(count / 4) },
  { name: "Meadow", channel_count: count - Math.ceil(count / 4) },
];
/** A lineup of made-up channels, every fourth in "Harbor", the rest in "Meadow". */
const grouped = (count: number) =>
  lineupOf(count, (i) => ({ group: i % 4 === 0 ? "Harbor" : "Meadow" }));

describe("the player's channel list", () => {
  it("opens on the playing channel of 200,000 with one request for its rows", async () => {
    api.server = listServer(lineupOf(200_000));
    const { rows, focused, tray } = await open("ch-150000");
    await waitFor(() => expect(focused()).toBe("ch-150000"));
    const current = rows().find((row) => row.dataset.channel === "ch-150000")!;
    expect(current).toHaveAttribute("aria-current", "true");
    // The list is one tab stop, and draws only the rows in view.
    expect(rows().filter((row) => row.tabIndex === 0)).toEqual([current]);
    expect(rows().length).toBeLessThan(40);
    // Its place in the whole list, which the rows are a stretch of.
    const item = current.closest("li")!;
    expect(item).toHaveAttribute("aria-posinset", "150000");
    expect(item).toHaveAttribute("aria-setsize", "200000");
    // One page around the channel; the lineup itself is never read through.
    expect(asked()).toEqual([{ around: "ch-150000" }]);
    expect(server().channelQueries).toEqual([{ limit: 1 }, { limit: 1, favorites_only: true }]);
    await waitFor(() =>
      expect(tray.getByRole("button", { name: /^All\s*200,000$/ })).toBeInTheDocument(),
    );
    expect(layout.scrolledTo.at(-1)).toBe(centred(LIST_PAGE / 2));
  });

  it("puts each number in its own column before the logo and name, and says what is on and how long is left", async () => {
    api.server = listServer([
      channelOf("ch-1", "News One", "7", { favorite: true }),
      channelOf("ch-2", "Film Four", "12.1"),
      channelOf("ch-3", "No Number"),
    ]);
    server().titles.set("ch-1", "Harbor Lights");
    const { rows } = await open("ch-1");
    await waitFor(() => expect(rows()).toHaveLength(3));
    const [one, two, three] = rows();
    expect(one).toHaveTextContent("Harbor Lights");
    expect(one).toHaveTextContent("16m left");
    // Every row comes with its program: one without has nothing scheduled.
    expect(two).toHaveTextContent("Nothing scheduled");
    // The widest number sets the column for all, a channel with none included.
    for (const row of [one, two, three])
      expect(row!.style.getPropertyValue("--tray-number")).toBe("4ch");
    expect(within(one!).getByTestId("channel-number")).toHaveTextContent("7");
    expect(within(three!).queryByTestId("channel-number")).toBeNull();
  });

  it("moves with the arrows and a page at a time, and tunes with a press", async () => {
    api.server = listServer(lineupOf(40));
    const { focused, onPick } = await open("ch-20");
    await waitFor(() => expect(focused()).toBe("ch-20"));
    key("ArrowDown");
    expect(focused()).toBe("ch-21");
    key("ArrowUp");
    key("ArrowUp");
    expect(focused()).toBe("ch-19");
    key("PageDown");
    expect(focused()).toBe("ch-28");
    key("Home");
    expect(focused()).toBe("ch-1");
    key("End");
    expect(focused()).toBe("ch-40");
    fireEvent.click(document.activeElement!);
    expect(onPick).toHaveBeenCalledWith("ch-40");
    // The whole list was held: no key asked the server for anything.
    expect(listRequests()).toHaveLength(1);
  });

  it("goes to either end of a long list with one request each, wherever it is", async () => {
    api.server = listServer(lineupOf(16_000));
    const { focused } = await open("ch-8000");
    await waitFor(() => expect(focused()).toBe("ch-8000"));
    key("End");
    await waitFor(() => expect(focused()).toBe("ch-16000"));
    key("Home");
    await waitFor(() => expect(focused()).toBe("ch-1"));
    expect(listRequests()).toEqual([
      { around: "ch-8000" },
      // The last page by its place, which the list's own count gives; the first by place 0.
      { offset: 16_000 - LIST_PAGE },
      { offset: 0 },
    ]);
  });

  it("goes to the real last channel when channels with no number follow the numbered ones", async () => {
    // Channels with no number sort after every numbered one: no number reaches the last of them.
    api.server = listServer([
      ...lineupOf(4000),
      ...Array.from({ length: 300 }, (_, i) => channelOf(`u-${i + 1}`, `Plain ${i + 1}`)),
    ]);
    const { focused } = await open("ch-2000");
    await waitFor(() => expect(focused()).toBe("ch-2000"));
    key("End");
    await waitFor(() => expect(focused()).toBe("u-300"));
    expect(document.activeElement!.closest("li")).toHaveAttribute("aria-posinset", "4300");
    expect(listRequests().at(-1)).toEqual({ offset: 4300 - LIST_PAGE });
    key("Home");
    await waitFor(() => expect(focused()).toBe("ch-1"));
  });

  it("goes to the ends of the list shown: a search's, a group's, a collection's", async () => {
    api.server = listServer(grouped(4000));
    api.groups = twoGroups(4000);
    server().collections.set(
      "c",
      Array.from({ length: 500 }, (_, i) => `ch-${4000 - i}`),
    );
    api.collections = [
      { id: "c", name: "Movies", channel_ids: [], channel_count: 0, hidden: false },
    ] satisfies TVCollection[];
    rememberListByGroup("profile-1", true);
    // A group: every fourth channel, a thousand of them.
    const { tray, focused, ids } = await open("ch-2001");
    await waitFor(() => expect(focused()).toBe("ch-2001"));
    key("End");
    await waitFor(() => expect(focused()).toBe("ch-3997"));
    expect(listRequests().at(-1)).toEqual({ group: "Harbor", offset: 1000 - LIST_PAGE });
    key("Home");
    await waitFor(() => expect(focused()).toBe("ch-1"));
    expect(listRequests().at(-1)).toEqual({ group: "Harbor", offset: 0 });

    // A collection, in its own order: its last channel is not the lineup's.
    fireEvent.click(await tray.findByRole("button", { name: /^Movies/ }));
    await waitFor(() => expect(ids()[0]).toBe("ch-4000"));
    act(() => document.querySelector<HTMLElement>('[data-channel="ch-4000"]')!.focus());
    key("End");
    await waitFor(() => expect(focused()).toBe("ch-3501"));
    expect(listRequests().at(-1)).toEqual({ collection_id: "c", offset: 500 - LIST_PAGE });

    // A search, in its order of best match.
    const search = tray.getByRole("searchbox", { name: "Find a channel" });
    fireEvent.change(search, { target: { value: "channel 3" } });
    await waitFor(() => expect(ids()[0]).toBe("ch-3"));
    fireEvent.keyDown(search, { key: "ArrowDown" });
    key("End");
    // The last of what the search found, wherever in the lineup that channel is.
    await waitFor(() => {
      const row = document.activeElement!.closest("li")!;
      expect(Number(row.getAttribute("aria-setsize"))).toBeGreaterThan(LIST_PAGE);
      expect(row.getAttribute("aria-posinset")).toBe(row.getAttribute("aria-setsize"));
    });
    expect(listRequests().at(-1)).toMatchObject({ q: "channel 3" });
    expect(listRequests().at(-1)).toHaveProperty("offset");
    key("Home");
    await waitFor(() => expect(focused()).toBe("ch-3"));
  });

  it("reads a page more as a scroll nears the end of the rows held, one request a page, and holds no more than a few pages", async () => {
    api.server = listServer(lineupOf(16_000));
    const { ids } = await open("ch-8000");
    await waitFor(() => expect(ids()).toContain("ch-8000"));
    const first = 8000 - LIST_PAGE / 2;
    // Within the rows held a scroll asks nothing.
    await scrollTo(centred(LIST_PAGE / 2 + 5));
    await settle(50);
    expect(listRequests()).toHaveLength(1);
    // Near their end: the page after, once.
    await scrollTo((LIST_PAGE - 10) * ROW);
    await waitFor(() => expect(listRequests()).toHaveLength(2));
    await settle(50);
    expect(listRequests()).toHaveLength(2);
    expect(Object.keys(listRequests()[1]!)).toEqual(["cursor"]);
    await waitFor(() => expect(ids()).toContain(`ch-${first + LIST_PAGE - 6}`));
    // Near their start: the page before, and the rows in view stay the same ones.
    await scrollTo(2 * ROW);
    const seen = ids();
    await waitFor(() => expect(listRequests()).toHaveLength(3));
    await waitFor(() => expect(layout.scrolledTo.at(-1)).toBe(2 * ROW + LIST_PAGE * ROW));
    expect(ids()).toEqual(expect.arrayContaining(seen.slice(0, 6)));

    // A long way down: a request a page, and never more than the pages held.
    for (let page = 0; page < LIST_PAGES_HELD + 3; page++) {
      const held = Number(box().querySelector("ul")!.style.height.replace("px", "")) / ROW;
      const before = listRequests().length;
      await scrollTo((held - 10) * ROW);
      await waitFor(() => expect(listRequests().length).toBe(before + 1));
      await settle(30);
    }
    const held = Number(box().querySelector("ul")!.style.height.replace("px", "")) / ROW;
    expect(held).toBe(LIST_PAGES_HELD * LIST_PAGE);
  });

  it("keeps loaded rows and waits for a retry in each direction after a page fails", async () => {
    api.server = listServer(lineupOf(400));
    const { tray, ids } = await open("ch-200");
    await waitFor(() => expect(ids()).toContain("ch-200"));
    const read = server().onNow;
    let attempts = 0;
    server().onNow = async () => {
      attempts++;
      throw new TypeError("Network unavailable");
    };
    await scrollTo((LIST_PAGE - 10) * ROW);
    await tray.findByRole("alert", {}, { timeout: 6_000 });
    expect(ids()).toContain("ch-229");
    expect(attempts).toBe(3);
    await scrollTo(0);
    await waitFor(() => expect(tray.getAllByRole("alert")).toHaveLength(2), { timeout: 6_000 });
    await scrollTo((LIST_PAGE - 10) * ROW);
    expect(attempts).toBe(6);
    server().onNow = read;
    const retry = () => tray.getAllByRole("button", { name: "Try again" });
    fireEvent.click(retry()[1]!);
    await waitFor(() => expect(ids()).toContain("ch-230"));
    expect(retry()).toHaveLength(1);
    fireEvent.click(retry()[0]!);
    await waitFor(() => expect(tray.queryByRole("alert")).toBeNull());
    expect(listRequests()).toHaveLength(3);
  }, 15_000);

  it("reads the rows in view again when the server no longer takes its cursor", async () => {
    api.server = listServer(lineupOf(16_000));
    const { ids } = await open("ch-8000");
    await waitFor(() => expect(ids()).toContain("ch-8000"));
    // The lineup changed under the list.
    server().generation += 1;
    await scrollTo((LIST_PAGE - 10) * ROW);
    // The cursor is refused; the list opens again around the row in the middle of the view.
    const middle = `ch-${8000 - LIST_PAGE / 2 + (LIST_PAGE - 10) + 5}`;
    await waitFor(() => expect(listRequests().at(-1)).toEqual({ around: middle }));
    await waitFor(() => expect(ids()).toContain(middle));
    expect(listRequests()).toHaveLength(3);
  });

  it("reads the rows in view again when the lineup changes, though its cursor is still taken", async () => {
    api.server = listServer(lineupOf(16_000));
    const { ids, queryClient } = await open("ch-8000");
    await waitFor(() => expect(ids()).toContain("ch-8000"));
    await settle();
    const before = listRequests().length;

    // An event says the lineup moved (another read could have found it out
    // too): the rows held are of the lineup before.
    server().revision = "rev-2";
    act(() =>
      applyTVFrame(queryClient, "profile-1", "event", {
        event: "tv.collections_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );

    await waitFor(() => expect(listRequests().length).toBe(before + 1));
    expect(listRequests().at(-1)).toHaveProperty("around");
  });

  const lineupMoves = (queryClient: QueryClient) => {
    server().revision = "rev-2";
    act(() =>
      applyTVFrame(queryClient, "profile-1", "event", {
        event: "tv.collections_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );
  };

  it("reads nothing for a lineup change while the tab is hidden, and the rows in view once back", async () => {
    api.server = listServer(lineupOf(16_000));
    const { ids, queryClient } = await open("ch-8000");
    await waitFor(() => expect(ids()).toContain("ch-8000"));
    await settle();
    const before = listRequests().length;

    Object.defineProperty(document, "visibilityState", { value: "hidden", configurable: true });
    try {
      lineupMoves(queryClient);
      await settle();
      expect(listRequests()).toHaveLength(before);
    } finally {
      Reflect.deleteProperty(document, "visibilityState");
    }
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await waitFor(() => expect(listRequests()).toHaveLength(before + 1));
    expect(listRequests().at(-1)).toHaveProperty("around");
  });

  it("keeps a search on its way at its best match when the lineup changes", async () => {
    api.server = listServer([...lineupOf(16_000), channelOf("film", "Film Four", "20001")]);
    const { tray, ids, queryClient } = await open("ch-8000");
    await waitFor(() => expect(ids()).toContain("ch-8000"));
    await settle();
    // The search is on its way; the rows of the list before are still held.
    let answer!: () => void;
    server().gate = new Promise<void>((resolve) => {
      answer = resolve;
    });
    key("f");
    fireEvent.change(tray.getByRole("searchbox", { name: "Find a channel" }), {
      target: { value: "film" },
    });
    await waitFor(() => expect(listRequests().at(-1)).toEqual({ q: "film" }));

    lineupMoves(queryClient);
    server().gate = null;
    act(() => answer());
    await waitFor(() => expect(ids()).toEqual(["film"]));
    // Read again as it was opened: at its best match, never around a row of the list before.
    expect(listRequests().filter((query) => "q" in query && "around" in query)).toEqual([]);
  });

  it("reads a list with no rows again when the lineup changes", async () => {
    api.server = listServer(lineupOf(100));
    const { tray, ids, queryClient } = await open("ch-50");
    await waitFor(() => expect(ids()).toContain("ch-50"));
    // A search that finds nothing: no row to read again around.
    key("z");
    const search = tray.getByRole("searchbox", { name: "Find a channel" });
    fireEvent.change(search, { target: { value: "zzz" } });
    await waitFor(() => expect(listRequests().at(-1)).toEqual({ q: "zzz" }));
    await settle();
    const before = listRequests().length;

    lineupMoves(queryClient);
    await waitFor(() => expect(listRequests()).toHaveLength(before + 1));
    expect(listRequests().at(-1)).toEqual({ q: "zzz" });
  });

  it("reads the rows in view again when the first program among them ends, where they stand", async () => {
    api.server = listServer(lineupOf(16_000));
    const { ids } = await open("ch-8000");
    await waitFor(() => expect(ids()).toContain("ch-8000"));
    await scrollTo(centred(LIST_PAGE / 2 + 8) + 20);
    const top = box().scrollTop;
    act(() => api.refresh!());
    await waitFor(() => expect(listRequests()).toHaveLength(2));
    expect(listRequests()[1]).toEqual({ around: "ch-8008" });
    // The row in the middle is as far down the view as it was: nothing moves under the viewer.
    const wasDown = (LIST_PAGE / 2 + 8) * ROW - top;
    await waitFor(() => expect(layout.scrolledTo.at(-1)).toBe((LIST_PAGE / 2) * ROW - wasDown));
    expect(ids()).toContain("ch-8008");
  });

  it("goes to a number typed, with one request for a number typed in one go", async () => {
    api.server = listServer(lineupOf(16_000));
    const { tray, focused } = await open("ch-8000");
    await waitFor(() => expect(focused()).toBe("ch-8000"));
    key("1");
    key("2");
    key("3");
    expect(tray.getByTestId("tray-number")).toHaveTextContent("123");
    await waitFor(() => expect(focused()).toBe("ch-123"));
    // One request for the three digits. The number is the first row of its
    // page, at the top of the list, so the page before it is read as well:
    // there is nothing above to scroll into otherwise.
    await waitFor(() => expect(listRequests()).toHaveLength(3));
    expect(listRequests().slice(0, 2)).toEqual([{ around: "ch-8000" }, { from_number: "123" }]);
    expect(Object.keys(listRequests()[2]!)).toEqual(["cursor"]);
    await settle();
    expect(listRequests()).toHaveLength(3);

    // A digit taken back is another number; a dot waits for what follows it.
    fireEvent.keyDown(document.activeElement!, { key: "Backspace" });
    await waitFor(() => expect(focused()).toBe("ch-12"));
    await waitFor(() =>
      expect(listRequests().filter((query) => query.from_number)).toHaveLength(2),
    );
    key(".");
    await settle();
    expect(listRequests().filter((query) => query.from_number)).toHaveLength(2);
  });

  it("searches for a name that starts with a digit, and goes to no number", async () => {
    api.server = listServer(lineupOf(40));
    const { tray, focused } = await open("ch-8");
    await waitFor(() => expect(focused()).toBe("ch-8"));
    for (const typed of "3s") key(typed);
    await settle();
    expect(tray.getByRole("searchbox", { name: "Find a channel" })).toHaveValue("3s");
    expect(listRequests().filter((query) => query.from_number)).toEqual([]);
  });

  it("puts the list back on all for a typed number, whichever group was shown", async () => {
    api.server = listServer(grouped(4000));
    api.groups = twoGroups(4000);
    rememberListByGroup("profile-1", true);
    const { tray, focused } = await open("ch-6");
    await waitFor(() => expect(focused()).toBe("ch-6"));
    expect(tray.getByRole("button", { name: /^Meadow/ })).toHaveAttribute("aria-pressed", "true");
    key("9");
    await waitFor(() => expect(focused()).toBe("ch-9"));
    expect(tray.getByRole("button", { name: /^All/ })).toHaveAttribute("aria-pressed", "true");
    expect(listRequests()).toContainEqual({ from_number: "9" });
    // Where the list went by a number is not how the viewer browses.
    expect(readListByGroup("profile-1")).toBe(true);
  });

  it("opens at a number typed while watching, as a remote does", async () => {
    api.server = listServer(lineupOf(16_000));
    const { tray, focused } = await open("ch-8000", "42");
    await waitFor(() => expect(focused()).toBe("ch-42"));
    expect(tray.getByTestId("tray-number")).toHaveTextContent("42");
    expect(listRequests()[0]).toEqual({ from_number: "42" });
  });

  it("searches the whole lineup on the server after a pause, not at each letter, and picks the best match on Enter", async () => {
    api.server = listServer([
      ...lineupOf(16_000),
      channelOf("film", "Film Four", "20001"),
      channelOf("late", "Late Film", "20002"),
    ]);
    const { tray, ids, onPick } = await open("ch-8000");
    await waitFor(() => expect(ids()).toContain("ch-8000"));
    // A letter typed in the list starts the search with it.
    key("f");
    const search = tray.getByRole("searchbox", { name: "Find a channel" });
    expect(search).toHaveFocus();
    expect(search).toHaveValue("f");
    for (const typed of ["fi", "fil", "film"])
      fireEvent.change(search, { target: { value: typed } });
    // The rows of the list before stay, marked busy, until the answer.
    expect(ids()).toContain("ch-8000");
    expect(tray.getByRole("list", { name: "Channels" })).toHaveAttribute("aria-busy", "true");
    // Enter before the answer picks nothing: the rows are not the search's.
    fireEvent.keyDown(search, { key: "Enter" });
    expect(onPick).not.toHaveBeenCalled();

    await waitFor(() => expect(ids()).toEqual(["film", "late"]));
    // Four keystrokes, one request.
    expect(listRequests()).toEqual([{ around: "ch-8000" }, { q: "film" }]);
    // No group is the one shown while the rows are of the whole lineup.
    expect(tray.getByRole("button", { name: /^All/ })).toHaveAttribute("aria-pressed", "false");
    fireEvent.keyDown(search, { key: "Enter" });
    expect(onPick).toHaveBeenCalledWith("film");

    fireEvent.change(search, { target: { value: "zzzz" } });
    expect(await tray.findByText("No channels match your search")).toBeInTheDocument();
  });

  it("searches the whole lineup whichever group is chosen", async () => {
    api.server = listServer(grouped(400));
    api.groups = twoGroups(400);
    rememberListByGroup("profile-1", true);
    const { tray, ids } = await open("ch-1");
    await waitFor(() => expect(ids()).toContain("ch-5"));
    expect(ids()).not.toContain("ch-2");
    fireEvent.change(tray.getByRole("searchbox", { name: "Find a channel" }), {
      target: { value: "channel 2" },
    });
    await waitFor(() => expect(ids()[0]).toBe("ch-2"));
    expect(listRequests().at(-1)).toEqual({ q: "channel 2" });
  });

  it("opens on the playing channel once the list is laid out, though it was not when it opened", async () => {
    api.server = listServer(lineupOf(16_000));
    layout.ready = false;
    const { focused } = await open("ch-9000");
    await waitFor(() => expect(box()).not.toBeNull());
    await settle(50);
    expect(layout.scrolledTo).toEqual([]);
    layout.ready = true;
    // The dialog is shown: the list has a height now.
    act(() => resized.forEach((notify) => notify()));
    await waitFor(() => expect(focused()).toBe("ch-9000"));
    expect(layout.scrolledTo.at(-1)).toBe(centred(LIST_PAGE / 2));
  });

  it("goes back to the same row from the groups, the search or anywhere else in the list", async () => {
    api.server = listServer(lineupOf(40));
    const { tray, focused } = await open("ch-20");
    await waitFor(() => expect(focused()).toBe("ch-20"));
    key("ArrowDown");
    const all = tray.getByRole("button", { name: /^All/ });
    act(() => all.focus());
    fireEvent.keyDown(all, { key: "ArrowDown" });
    expect(focused()).toBe("ch-21");
    const search = tray.getByRole("searchbox", { name: "Find a channel" });
    act(() => search.focus());
    fireEvent.keyDown(search, { key: "ArrowDown" });
    expect(focused()).toBe("ch-21");
  });

  it("narrows to favorites, always offered, and to each collection, by the server's own filters", async () => {
    api.server = listServer([
      channelOf("ch-1", "One", "1"),
      channelOf("ch-2", "Two", "2"),
      channelOf("ch-3", "Three", "3"),
    ]);
    server().collections.set("c", ["ch-3", "ch-1"]);
    api.collections = [
      { id: "c", name: "Movies", channel_ids: ["ch-3", "ch-1"], channel_count: 2, hidden: false },
    ] satisfies TVCollection[];
    const { tray, ids } = await open("ch-2");
    const groups = within(tray.getByRole("group", { name: "Channels shown" }));
    const all = await groups.findByRole("button", { name: /^All\s*3$/ });
    expect(all).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(await groups.findByRole("button", { name: /^Favorites\s*0$/ }));
    expect(await tray.findByText("No favorite channels")).toBeInTheDocument();
    // The playing channel is no favorite: the list was asked around it, then from its start.
    expect(listRequests().slice(1)).toEqual([
      { favorites_only: true, around: "ch-2" },
      { favorites_only: true },
    ]);

    // The groups are one tab stop; an arrow moves to the next one and shows it.
    const favorites = groups.getByRole("button", { name: /^Favorites/ });
    act(() => favorites.focus());
    key("ArrowRight");
    const movies = groups.getByRole("button", { name: /^Movies\s*2$/ });
    expect(movies).toHaveFocus();
    expect(movies).toHaveAttribute("aria-pressed", "true");
    // In the collection's own order.
    await waitFor(() => expect(ids()).toEqual(["ch-3", "ch-1"]));
    expect(listRequests().at(-1)).toMatchObject({ collection_id: "c" });
  });

  it("offers no way to groups when the lineup has none", async () => {
    api.server = listServer(lineupOf(3));
    const { tray, ids } = await open("ch-1");
    await waitFor(() => expect(ids()).toHaveLength(3));
    const groups = within(tray.getByRole("group", { name: "Channels shown" }));
    expect(groups.queryByRole("button", { name: /^Groups/ })).toBeNull();
  });

  it("keeps a source's groups behind one entry, and shows the one picked by the server's own filter", async () => {
    api.server = listServer(grouped(400));
    api.groups = [
      ...twoGroups(400),
      ...Array.from({ length: 128 }, (_, i) => ({ name: `Quay ${i + 1}`, channel_count: 0 })),
    ];
    const { tray, ids } = await open("ch-2");
    await waitFor(() => expect(ids()).toContain("ch-2"));
    const groups = within(tray.getByRole("group", { name: "Channels shown" }));
    // 130 groups are one entry, with how many there are.
    const entry = await groups.findByRole("button", { name: /^Groups\s*130$/ });
    expect(groups.getAllByRole("button")).toHaveLength(3);
    expect(entry).toHaveAttribute("aria-expanded", "false");

    fireEvent.click(entry);
    const picker = tray.getByRole("combobox", { name: "Find a group" });
    expect(picker).toHaveFocus();
    // The picker is in the list's place: the rows under it are out of sight and reach.
    expect(box()).toHaveAttribute("inert");
    fireEvent.change(picker, { target: { value: "harb" } });
    fireEvent.keyDown(picker, { key: "Enter" });

    // The picker gives way to the list, and the group stands as one entry.
    expect(tray.queryByRole("combobox", { name: "Find a group" })).toBeNull();
    const harbor = groups.getByRole("button", { name: /^Harbor\s*100$/ });
    expect(harbor).toHaveAttribute("aria-pressed", "true");
    expect(harbor).toHaveFocus();
    expect(groups.getAllByRole("button")).toHaveLength(4);
    // The playing channel (2) is not in the group: asked around it, then from the group's start.
    await waitFor(() => expect(ids().slice(0, 2)).toEqual(["ch-1", "ch-5"]));
    expect(listRequests().slice(1)).toEqual([
      { group: "Harbor", around: "ch-2" },
      { group: "Harbor" },
    ]);
    expect(layout.scrolledTo.at(-1)).toBeLessThanOrEqual(0);
    expect(readListByGroup("profile-1")).toBe(true);

    // Back to every channel, around the playing one again, and the choice is not kept.
    fireEvent.click(groups.getByRole("button", { name: /^All\s*400$/ }));
    await waitFor(() => expect(ids()).toContain("ch-2"));
    expect(readListByGroup("profile-1")).toBe(false);
  });

  it("leaves the picker for the list on Escape, and reaches it with the arrows", async () => {
    api.server = listServer(grouped(8));
    api.groups = twoGroups(8);
    const { tray, ids, onPick } = await open("ch-2");
    await waitFor(() => expect(ids()).toContain("ch-2"));
    const groups = within(tray.getByRole("group", { name: "Channels shown" }));
    const entry = await groups.findByRole("button", { name: /^Groups/ });
    act(() => groups.getByRole("button", { name: /^Favorites/ }).focus());
    key("ArrowRight");
    expect(entry).toHaveFocus();
    // Moving to it opens nothing.
    expect(entry).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(entry);
    fireEvent.keyDown(tray.getByRole("combobox", { name: "Find a group" }), { key: "Escape" });
    expect(tray.queryByRole("combobox", { name: "Find a group" })).toBeNull();
    expect(onPick).not.toHaveBeenCalled();
    // Focus is back on the entry that opened it.
    expect(entry).toHaveFocus();

    // Escape leaves the picker from anywhere in the list, the groups beside it too.
    fireEvent.click(entry);
    const all = groups.getByRole("button", { name: /^All/ });
    act(() => all.focus());
    const escape = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    act(() => void all.dispatchEvent(escape));
    // Stopped here: the dialog around it does not close on this Escape.
    expect(escape.defaultPrevented).toBe(true);
    expect(tray.queryByRole("combobox", { name: "Find a group" })).toBeNull();
    expect(entry).toHaveFocus();
  });

  it("keeps focus in the search box when typing there closes the picker", async () => {
    api.server = listServer(grouped(8));
    api.groups = twoGroups(8);
    const { tray, ids } = await open("ch-2");
    await waitFor(() => expect(ids()).toContain("ch-2"));
    fireEvent.click(await tray.findByRole("button", { name: /^Groups/ }));
    const search = tray.getByRole("searchbox", { name: "Find a channel" });
    act(() => search.focus());
    fireEvent.change(search, { target: { value: "c" } });
    expect(tray.queryByRole("combobox", { name: "Find a group" })).toBeNull();
    expect(search).toHaveFocus();
  });

  it("opens on the playing channel's group for a viewer who last browsed by group, and on all otherwise", async () => {
    api.server = listServer(grouped(4000));
    api.groups = twoGroups(4000);
    const first = await open("ch-3001");
    await waitFor(() => expect(first.focused()).toBe("ch-3001"));
    expect(first.tray.getByRole("button", { name: /^All/ })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    cleanup();
    server().onNowQueries = [];

    rememberListByGroup("profile-1", true);
    const { tray, ids, focused } = await open("ch-3001");
    await waitFor(() => expect(focused()).toBe("ch-3001"));
    expect(await tray.findByRole("button", { name: /^Harbor\s*1,000$/ })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    // The channel's own read says its group; the list is that group's, around the channel.
    expect(asked()).toEqual([
      expect.objectContaining({ channel_id: "ch-3001" }),
      { group: "Harbor", around: "ch-3001" },
    ]);
    expect(ids()).not.toContain("ch-3002");
    // The 751st of its group, in the middle of the view.
    expect(focused() && document.activeElement!.closest("li")).toHaveAttribute(
      "aria-posinset",
      "751",
    );
    expect(layout.scrolledTo.at(-1)).toBe(centred(LIST_PAGE / 2));
  });

  it("falls back to all when the group the list would open on is no longer one of the lineup's", async () => {
    api.server = listServer(lineupOf(8, () => ({ group: "Gone" })));
    api.groups = twoGroups(8);
    rememberListByGroup("profile-1", true);
    const { tray, ids } = await open("ch-2");
    await waitFor(() => expect(ids()).toHaveLength(8));
    expect(tray.getByRole("button", { name: /^All\s*8$/ })).toHaveAttribute("aria-pressed", "true");
  });
});
