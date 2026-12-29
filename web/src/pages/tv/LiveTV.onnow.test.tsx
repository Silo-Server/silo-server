import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVOnNowItem, TVOnNowPageQuery } from "@/api/v2/tv";
import {
  channel,
  cleanupLiveTVHarness,
  MINUTE,
  renderLiveTV,
  resetLiveTVHarness,
  server,
  slot,
} from "./LiveTV.test-support";
import { FakeObserver, StickyObserver } from "./onNowObservers.test-support";
import LiveTV from "./LiveTV";
import { applyTVFrame, tvKeys } from "@/hooks/queries/tv";
import { v2Problem } from "@/api/v2/problems.test-support";
import { rememberOnNowLayout } from "@/lib/tv/guideView";

vi.mock("sonner", async () => (await import("./LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./LiveTV.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("./LiveTV.test-support")).tvTimeZoneMock(),
);
vi.mock("@/components/tv/CollectionsDialog", async () =>
  (await import("./LiveTV.test-support")).collectionsDialogMock(),
);
vi.mock("@/components/tv/TimeZoneDialog", async () =>
  (await import("./LiveTV.test-support")).timeZoneDialogMock(),
);
vi.mock("@tanstack/react-virtual", async () =>
  (await import("./LiveTV.test-support")).virtualMock(),
);

const LINEUP = 16_000;

/** Channel `n` of the lineup, airing show `n` now, until `endMs`. */
function item(n: number, at: number, favorite: boolean, endMs = at + 50 * MINUTE): TVOnNowItem {
  return {
    channel: channel(`ch-${n}`, `Channel ${n}`, String(n + 1), { favorite }),
    now: slot(`Show ${n}`, at - 10 * MINUTE, endMs),
  };
}

/**
 * A lineup of `count` channels (16,000), served by offset (and by cursor, for
 * the old reader); with `favorites`, its first two are favorites. `endsAt`
 * says when a channel's show ends, when not in 50 minutes.
 */
function bigLineup({
  favorites = false,
  count = LINEUP,
  endsAt,
}: { favorites?: boolean; count?: number; endsAt?: (n: number, at: number) => number } = {}) {
  const at = Date.now();
  const all = Array.from({ length: count }, (_, n) =>
    item(n, at, favorites && n < 2, endsAt?.(n, at)),
  );
  server.onNow = [all.slice(0, 100)];
  server.beyond = all.slice(100);
  server.channelTotal = count;
}

/** The lineup's On Now reads, not one channel's own. */
const reads = () => server.onNowQueries as (TVOnNowPageQuery & { offset?: number })[];

beforeEach(resetLiveTVHarness);
afterEach(() => {
  vi.unstubAllGlobals();
  FakeObserver.all = [];
  cleanupLiveTVHarness();
});

/**
 * The card named `title`, by its heading's text: naming every card the way
 * a role query does takes seconds over a few screenfuls.
 */
function card(title: string): HTMLElement | undefined {
  return [...document.querySelectorAll<HTMLElement>("article[aria-labelledby]")].find(
    (article) =>
      document.getElementById(article.getAttribute("aria-labelledby")!)?.textContent === title,
  );
}

describe("On Now of a lineup of 16,000 channels", () => {
  it("opens with one read of fifty channels, and reads the next fifty by their place when asked for", async () => {
    bigLineup();
    server.collections = [];
    renderLiveTV(<LiveTV />);

    await waitFor(() => expect(card("Show 0")).toBeDefined());
    // One read to the first screen: fifty channels from the list's start, no walk.
    expect(reads()).toHaveLength(1);
    expect(reads()[0]).toMatchObject({ limit: 50 });
    expect(reads()[0]!.cursor).toBeUndefined();
    expect(reads()[0]!.offset ?? 0).toBe(0);
    expect(card("Show 60")).toBeUndefined();

    // Two screenfuls on (24 cards each), the third needs channels 50 and on.
    const more = () => fireEvent.click(screen.getByText("Show more channels"));
    more();
    more();
    await waitFor(() => expect(card("Show 60")).toBeDefined());
    expect(reads()).toHaveLength(2);
    expect(reads()[1]).toMatchObject({ limit: 50, offset: 50 });
    expect(reads()[1]!.cursor).toBeUndefined();
  });

  it("keeps a long list scrollable and refreshes only the rows near the viewer", async () => {
    bigLineup();
    server.collections = [];
    rememberOnNowLayout(server.profileId, "list");
    vi.stubGlobal("scrollTo", vi.fn());
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    const list = card("Show 0")!.closest("ul")!;
    vi.spyOn(list, "getBoundingClientRect").mockImplementation(
      () => new DOMRect(0, -window.scrollY, 800, 1),
    );
    const end = () => fireEvent.click(screen.getByText("Show more channels"));
    for (let step = 1; step < 10; step++) {
      end();
      await waitFor(() => expect(server.queryClient?.isFetching()).toBe(0));
    }
    const scroll = (y: number) => {
      vi.stubGlobal("scrollY", y);
      fireEvent.scroll(window);
    };
    scroll(320 * 64);
    await waitFor(() => expect(card("Show 320")).toBeDefined());
    expect(card("Show 0")).toBeUndefined();
    await waitFor(() => expect(server.queryClient?.isFetching()).toBe(0));
    const before = reads().length;
    act(() =>
      applyTVFrame(server.queryClient!, server.profileId, "event", {
        event: "tv.guide_changed",
        data: { lineup_revision: server.lineupRevision },
      }),
    );
    await waitFor(() => expect(reads().length).toBeGreaterThan(before));
    await waitFor(() => expect(server.queryClient?.isFetching()).toBe(0));
    const refresh = offsets(reads().slice(before));
    expect(refresh).toContain(300);
    expect(refresh.length).toBeLessThanOrEqual(3);

    // The initial pages have left the cache. Scrolling back into a failed
    // page must put its retry before the rows below it, within reach.
    server.queryClient!.removeQueries({
      queryKey: tvKeys.onNowBlocks(server.profileId),
      type: "inactive",
    });
    server.onNowFail = ({ offset }) =>
      offset === 50 ? v2Problem(404, "not_found", "Unavailable.") : null;
    scroll(80 * 64);
    const retry = await screen.findByRole("button", { name: "Try again" });
    await waitFor(() => expect(card("Show 105")).toBeDefined());
    expect(
      retry.compareDocumentPosition(card("Show 105")!) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    server.onNowFail = null;
    fireEvent.click(retry);
    await waitFor(() => expect(card("Show 80")).toBeDefined());
    expect(screen.queryByRole("alert")).toBeNull();
    scroll(0);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    expect(card("Show 320")).toBeUndefined();
  }, 15_000);

  it("reads the first block once on a first visit, though the layout is known only once the lineup is counted", async () => {
    bigLineup();
    server.collections = [];
    let open!: () => void;
    server.onNowGate = new Promise<void>((resolve) => {
      open = resolve;
    });
    renderLiveTV(<LiveTV />);
    // The layout for a long lineup is known once it is counted; the first block is on its way.
    await waitFor(() => expect(reads()).toHaveLength(1));
    await waitFor(() =>
      expect(server.listQueries.some((query) => !("around" in query))).toBe(true),
    );
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    open();
    server.onNowGate = null;

    await waitFor(() => expect(card("Show 0")).toBeDefined());
    expect(reads()).toHaveLength(1);
  });

  it("gives each shelf its first cards by a read of its own when it comes near, and counts the rest by the server", async () => {
    vi.stubGlobal("IntersectionObserver", FakeObserver);
    bigLineup({ favorites: true });
    server.collections = [
      { id: "col-a", name: "Sports", channel_ids: ["ch-10", "ch-11", "ch-12"], hidden: false },
      { id: "col-b", name: "News", channel_ids: ["ch-20", "ch-21"], hidden: false },
    ];
    renderLiveTV(<LiveTV />);

    const sports = await screen.findByRole("region", { name: "Sports" });
    const news = screen.getByRole("region", { name: "News" });
    // The channels in no collection: the lineup's length less those in one, by the server's count.
    const others = screen.getByRole("region", { name: "Other channels" });
    expect(within(others).getByText("15,995")).toBeInTheDocument();
    // Read when it comes near, as every shelf is.
    expect(listReads()).toHaveLength(0);
    act(() => FakeObserver.bringNear(within(others).getByRole("list")));
    await within(others).findByRole("article", { name: "Show 0" });
    // No shelf read its cards before it came near, the favorites' neither.
    const shelfReads = () => reads().filter((query) => query.collection_id);
    expect(shelfReads()).toHaveLength(0);
    expect(reads().filter((query) => query.favorites_only)).toHaveLength(0);

    act(() =>
      FakeObserver.bringNear(within(sports).getByRole("group", { name: "Sports carousel" })),
    );
    await within(sports).findByRole("article", { name: "Show 10" });
    expect(shelfReads()).toEqual([expect.objectContaining({ collection_id: "col-a", limit: 8 })]);

    act(() => FakeObserver.bringNear(within(news).getByRole("group", { name: "News carousel" })));
    await within(news).findByRole("article", { name: "Show 20" });
    expect(shelfReads()).toHaveLength(2);
    // The list itself: one block, never walked.
    expect(reads().filter((query) => !query.collection_id && !query.favorites_only)).toHaveLength(
      1,
    );
  });

  it("searches channels on the server a block at a time", async () => {
    bigLineup();
    server.collections = [];
    renderLiveTV(<LiveTV />);
    await screen.findByRole("article", { name: "Show 0" });

    // Channel 7777 is far past the channels read; only the server can find it.
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "channel 7777" } });

    await screen.findByRole("article", { name: "Show 7777" });
    const searched = reads().filter((query) => query.q);
    expect(searched).toEqual([expect.objectContaining({ q: "channel 7777", limit: 50 })]);
    expect(searched[0]!.cursor).toBeUndefined();
  });
});

const offsets = (queries: (TVOnNowPageQuery & { offset?: number })[]) =>
  queries.map((query) => query.offset ?? 0);
/** The lineup's own reads: not a collection's, the favorites' or a search's. */
const listReads = () =>
  reads().filter((query) => !query.collection_id && !query.favorites_only && !query.q);
const never = new Promise<void>(() => {});
const pause = (ms: number) => act(() => new Promise((resolve) => setTimeout(resolve, ms)));
/** Time passing in short steps, each drawn: as a page renders between what it is told. */
const steps = async (ms: number) => {
  for (let spent = 0; spent < ms; spent += 25) await pause(25);
};
/** Shows more channels until `title`'s card is drawn: a click while a block is on its way waits for it. */
const showMoreUntil = async (title: string) => {
  for (let tries = 0; !card(title) && tries < 40; tries++) {
    fireEvent.click(screen.getByText("Show more channels"));
    await pause(20);
  }
  expect(card(title)).toBeDefined();
};

describe("On Now read a block at a time, whatever the blocks do", () => {
  it.each(["empty", "reordered"])("reopens a search after an %s page", async (change) => {
    if (change === "reordered") server.searchRevision = "before";
    bigLineup({ count: 51 });
    server.collections = [];
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "channel" } });
    const searchOffsets = () => offsets(reads().filter((query) => query.q));
    await waitFor(() => expect(searchOffsets()).toEqual([0]));
    // A program ended elsewhere, removing its channel from the search.
    server.onNow[0]!.shift();
    if (change === "reordered") {
      // Another match leaves the total unchanged. The server signals a different order.
      server.searchRevision = "after";
      server.onNow[0]!.push(item(51, Date.now(), false));
    }
    await showMoreUntil("Show 49");
    await waitFor(() => expect(searchOffsets()).toEqual([0, 50, 0]));
    await waitFor(() => expect(card("Show 50")).toBeDefined());
    if (change === "reordered") await showMoreUntil("Show 51");
    await waitFor(() => expect(screen.queryByText("Show more channels")).toBeNull());
    expect(card("Show 0")).toBeUndefined();
  });

  it("waits for manual retry if a later search page keeps changing order", async () => {
    bigLineup({ count: 110 });
    server.collections = [];
    server.onNowHold = (query) => {
      server.searchRevision = query.offset === 100 ? "moved" : "opening";
      return null;
    };
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "channel" } });
    const searchOffsets = () => offsets(reads().filter((query) => query.q));
    await waitFor(() => expect(searchOffsets()).toEqual([0]));
    const more = () => fireEvent.click(screen.getByText("Show more channels"));
    more();
    more();
    await waitFor(() => expect(card("Show 60")).toBeDefined());
    more();
    more();
    await waitFor(() => expect(searchOffsets()).toEqual([0, 50, 100, 0]));
    await waitFor(() => expect(card("Show 60")).toBeUndefined());
    more();
    await waitFor(() => expect(card("Show 60")).toBeDefined());
    more();
    more();
    const alert = await screen.findByRole("alert");
    expect(searchOffsets()).toEqual([0, 50, 100, 0, 50, 100]);
    server.onNowHold = null;
    server.searchRevision = "opening";
    fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(searchOffsets().at(-1)).toBe(0));
    await showMoreUntil("Show 109");
  }, 20_000);

  it("checks program titles while a search has only channel matches", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      bigLineup({ count: 2 });
      server.collections = [];
      server.searchPartial = true;
      renderLiveTV(<LiveTV />);
      await waitFor(() => expect(card("Show 0")).toBeDefined());
      fireEvent.change(screen.getByRole("searchbox"), { target: { value: "channel" } });
      await screen.findByText("Checking program titles…");
      server.searchPartial = false;
      await act(() => vi.advanceTimersByTimeAsync(10_000));
      await waitFor(() => expect(screen.queryByText("Checking program titles…")).toBeNull());
      expect(reads().filter((query) => query.q)).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("asks for a block once while it is on its way, however often the end of the list is near", async () => {
    vi.stubGlobal("IntersectionObserver", StickyObserver);
    bigLineup();
    server.collections = [];
    server.onNowHold = (query) => ((query.offset ?? 0) >= 50 ? never : null);
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());

    await steps(500);
    expect(offsets(listReads())).toEqual([0, 50]);
  });

  it("says a block failed, asks for nothing after it, and asks for it again only when told", async () => {
    vi.stubGlobal("IntersectionObserver", StickyObserver);
    bigLineup();
    server.collections = [];
    server.onNowFail = (query) => ((query.offset ?? 0) === 50 ? new TypeError("offline") : null);
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());

    const alert = await screen.findByRole("alert", {}, { timeout: 8_000 });
    // Its own tries (three, with a pause between), then nothing more.
    const tried = listReads().filter((query) => query.offset === 50).length;
    expect(tried).toBe(3);
    await steps(500);
    expect(offsets(listReads()).filter((offset) => offset > 50)).toEqual([]);
    expect(listReads().filter((query) => query.offset === 50)).toHaveLength(tried);

    server.onNowFail = null;
    fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(card("Show 60")).toBeDefined());
    expect(listReads().filter((query) => query.offset === 50)).toHaveLength(tried + 1);
  }, 15_000);

  it("reads again only the blocks on screen when a program on them ends", async () => {
    vi.stubGlobal("IntersectionObserver", FakeObserver);
    // Channels 100 to 149 end their show in a moment; the rest in 50 minutes.
    bigLineup({ endsAt: (n, at) => (n >= 100 && n < 150 ? at + 1_000 : at + 50 * MINUTE) });
    server.collections = [];
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    // Five screenfuls on: the third block is drawn.
    await showMoreUntil("Show 120");
    const before = listReads().length;
    expect(offsets(listReads())).toEqual([0, 50, 100]);

    // Only the third block's cards are on screen.
    act(() => {
      for (let n = 100; n < 112; n++) FakeObserver.bringNear(card(`Show ${n}`)!);
    });
    await waitFor(() => expect(listReads().length).toBeGreaterThan(before), { timeout: 5_000 });
    await pause(300);
    expect(offsets(listReads().slice(before))).toEqual([100]);
  }, 10_000);

  it("reads a shelf again only while it is on screen, and when it comes back", async () => {
    vi.stubGlobal("IntersectionObserver", FakeObserver);
    bigLineup({ endsAt: (n, at) => (n >= 10 && n < 13 ? at + 1_000 : at + 50 * MINUTE) });
    server.collections = [
      { id: "col-a", name: "Sports", channel_ids: ["ch-10", "ch-11", "ch-12"], hidden: false },
    ];
    renderLiveTV(<LiveTV />);
    const sports = await screen.findByRole("region", { name: "Sports" });
    const list = within(sports).getByRole("group", { name: "Sports carousel" });
    act(() => FakeObserver.bringNear(list));
    await within(sports).findByRole("article", { name: "Show 10" });
    const shelfReads = () => reads().filter((query) => query.collection_id === "col-a");
    expect(shelfReads()).toHaveLength(1);

    // Scrolled past it; its programs end meanwhile.
    act(() => FakeObserver.takeAway(list));
    await pause(2_500);
    expect(shelfReads()).toHaveLength(1);

    // Back on screen: its programs have ended, it is read again, once.
    act(() => FakeObserver.bringNear(list));
    await waitFor(() => expect(shelfReads()).toHaveLength(2));
    await pause(300);
    expect(shelfReads()).toHaveLength(2);
  }, 10_000);

  it("says a shelf failed, and reads it again when told", async () => {
    vi.stubGlobal("IntersectionObserver", FakeObserver);
    bigLineup();
    server.collections = [
      { id: "col-a", name: "Sports", channel_ids: ["ch-10", "ch-11", "ch-12"], hidden: false },
    ];
    server.onNowFail = (query) => (query.collection_id ? new TypeError("offline") : null);
    renderLiveTV(<LiveTV />);
    const sports = await screen.findByRole("region", { name: "Sports" });
    act(() =>
      FakeObserver.bringNear(within(sports).getByRole("group", { name: "Sports carousel" })),
    );

    const alert = await within(sports).findByRole("alert", {}, { timeout: 8_000 });
    server.onNowFail = null;
    fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
    await within(sports).findByRole("article", { name: "Show 10" });
  }, 15_000);

  it("opens a card's details at once, though the channel is past the first block, and keeps them when its own read fails", async () => {
    bigLineup();
    server.collections = [];
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "channel 7777" } });
    await waitFor(() => expect(card("Show 7777")).toBeDefined());

    // The channel's own read is on its way, and fails.
    let fail!: () => void;
    server.channelGate = new Promise<void>((resolve) => {
      fail = resolve;
    });
    server.channelError = new TypeError("offline");
    fireEvent.click(screen.getByRole("button", { name: "Details of Show 7777" }));
    const sheet = await screen.findByRole("dialog");
    expect(within(sheet).getAllByText("Show 7777").length).toBeGreaterThan(0);
    act(() => fail());
    await pause(100);
    expect(screen.getByRole("dialog")).toBeInTheDocument();
  });

  it("starts a search at its first block however far the list was drawn, and goes back without reading", async () => {
    bigLineup();
    server.collections = [];
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    await showMoreUntil("Show 120");

    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "channel" } });
    await waitFor(() => expect(reads().filter((query) => query.q)).toHaveLength(1));
    await pause(300);
    expect(offsets(reads().filter((query) => query.q))).toEqual([0]);

    const listed = listReads().length;
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "" } });
    await waitFor(() => expect(card("Show 120")).toBeDefined());
    expect(listReads()).toHaveLength(listed);
  });

  it("reads no block for the channels in no collection when every channel is in one", async () => {
    vi.stubGlobal("IntersectionObserver", FakeObserver);
    bigLineup({ count: 60 });
    server.collections = [
      {
        id: "col-a",
        name: "Sports",
        channel_ids: Array.from({ length: 60 }, (_, n) => `ch-${n}`),
        hidden: false,
      },
    ];
    renderLiveTV(<LiveTV />);
    await screen.findByRole("region", { name: "Sports" });
    await pause(300);
    expect(screen.queryByRole("region", { name: "Other channels" })).toBeNull();
    expect(listReads()).toHaveLength(0);
  });

  it("reads the channels in no collection, by the server's filter, only when their shelf comes near", async () => {
    vi.stubGlobal("IntersectionObserver", FakeObserver);
    bigLineup();
    // The first sixty channels are in a collection, which follows a source's
    // group: the list of collections names none of its channels, only how many.
    server.collections = [
      {
        id: "col-a",
        name: "Sports",
        channel_ids: Array.from({ length: 60 }, (_, n) => `ch-${n}`),
        hidden: false,
        linked: true,
      },
    ];
    let answer!: () => void;
    server.onNowHold = (query) =>
      query.uncollected
        ? new Promise<void>((resolve) => {
            answer = resolve;
          })
        : null;
    renderLiveTV(<LiveTV />);
    const sports = await screen.findByRole("region", { name: "Sports" });
    const others = await screen.findByRole("region", { name: "Other channels" });
    // Each shelf says its count: the collection's from channel_count, the
    // rest's from uncollected_count.
    expect(within(sports).getByText("60")).toBeInTheDocument();
    expect(within(others).getByText("15,940")).toBeInTheDocument();
    await pause(200);
    expect(reads().filter((query) => query.uncollected)).toHaveLength(0);

    act(() => FakeObserver.bringNear(within(others).getByRole("list")));
    await waitFor(() => expect(reads().filter((query) => query.uncollected)).toHaveLength(1));
    // One read of the shelf's own list, from its start: nothing scanned on the client.
    expect(offsets(reads().filter((query) => query.uncollected))).toEqual([0]);
    expect(listReads().filter((query) => !query.uncollected)).toHaveLength(0);
    // Places while it is on its way, not an empty shelf.
    expect(within(others).queryAllByRole("article")).toHaveLength(0);
    expect(others.querySelectorAll('li[aria-hidden="true"]').length).toBeGreaterThan(0);

    await act(async () => answer());
    await waitFor(() => expect(within(others).queryAllByRole("article").length).toBeGreaterThan(0));
    expect(card("Show 60")).toBeDefined();
    expect(card("Show 0")).toBeUndefined();
  });

  it("says no channel matches only once the server has answered, and a failed search with Try again", async () => {
    bigLineup();
    server.collections = [];
    renderLiveTV(<LiveTV />);
    await waitFor(() => expect(card("Show 0")).toBeDefined());
    let answer!: () => void;
    server.onNowHold = (query) =>
      query.q
        ? new Promise<void>((resolve) => {
            answer = resolve;
          })
        : null;

    // Nothing read so far matches; the server is asked.
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "channel 7777" } });
    await waitFor(() => expect(reads().some((query) => query.q)).toBe(true));
    expect(screen.queryByText("No channels match your search")).toBeNull();
    expect(screen.getByRole("status", { name: "Loading what’s on…" })).toBeInTheDocument();

    // It fails, every try.
    server.onNowFail = (query) => (query.q ? new TypeError("offline") : null);
    server.onNowHold = null;
    act(() => answer());
    const alert = await screen.findByRole("alert", {}, { timeout: 8_000 });
    expect(screen.queryByText("No channels match your search")).toBeNull();

    server.onNowFail = null;
    fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(card("Show 7777")).toBeDefined());
  }, 15_000);

  it("reads again the search's cards on screen when their program ends, though the list failed", async () => {
    // Channel 7777's show ends in a moment.
    bigLineup({ endsAt: (n, at) => (n === 7777 ? at + 1_000 : at + 50 * MINUTE) });
    server.collections = [];
    // The list's own read fails; the search's answers.
    server.onNowFail = (query) => (query.q ? null : new TypeError("offline"));
    renderLiveTV(<LiveTV />);
    fireEvent.change(await screen.findByRole("searchbox"), { target: { value: "channel 7777" } });
    await waitFor(() => expect(card("Show 7777")).toBeDefined());
    const searched = () => reads().filter((query) => query.q === "channel 7777").length;
    const before = searched();

    await waitFor(() => expect(searched()).toBeGreaterThan(before), { timeout: 5_000 });
  }, 10_000);

  it("opens the details from the card when the list holds an older row of its channel with nothing on", async () => {
    vi.stubGlobal("IntersectionObserver", FakeObserver);
    bigLineup();
    const first = server.onNow[0] as TVOnNowItem[];
    const channel3 = first[3]!.channel;
    // The list's row of channel 3, read first, has nothing on.
    first[3] = { channel: channel3, reason: "no_program" };
    server.collections = [{ id: "col-a", name: "Sports", channel_ids: ["ch-3"], hidden: false }];
    renderLiveTV(<LiveTV />);
    const others = await screen.findByRole("region", { name: "Other channels" });
    act(() => FakeObserver.bringNear(within(others).getByRole("list")));
    await waitFor(() => expect(listReads()).toHaveLength(1));

    // The shelf, read later, names a show; the channel's own read does not answer.
    first[3] = {
      channel: channel3,
      now: slot("Shelf Show", Date.now() - 10 * MINUTE, Date.now() + 50 * MINUTE),
    };
    server.channelGate = never;
    const sports = screen.getByRole("region", { name: "Sports" });
    act(() =>
      FakeObserver.bringNear(within(sports).getByRole("group", { name: "Sports carousel" })),
    );
    await within(sports).findByRole("article", { name: "Shelf Show" });
    fireEvent.click(within(sports).getByRole("button", { name: "Details of Shelf Show" }));
    await screen.findByRole("dialog");
  });

  it("matches shows only among the channels of the list chosen, not every list read", async () => {
    bigLineup({ favorites: true });
    server.collections = [];
    renderLiveTV(<LiveTV />);
    // The whole list's first block is read: it holds show 5, on a channel no favorite.
    await waitFor(() => expect(card("Show 5")).toBeDefined());
    const chips = within(screen.getByRole("group", { name: "Channels shown" }));
    fireEvent.click(chips.getByRole("button", { name: /^Favorites/ }));
    await waitFor(() => expect(card("Show 5")).toBeUndefined());

    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "show 5" } });
    await screen.findByText("No channels match your search");
    expect(card("Show 5")).toBeUndefined();
  });

  it("reads a search again after a while when none of its cards is on screen", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      vi.stubGlobal("IntersectionObserver", FakeObserver);
      bigLineup();
      server.collections = [];
      renderLiveTV(<LiveTV />);
      await waitFor(() => expect(card("Show 0")).toBeDefined());
      fireEvent.change(screen.getByRole("searchbox"), { target: { value: "nowhere at all" } });
      await screen.findByText("No channels match your search");
      const searched = () => reads().filter((query) => query.q === "nowhere at all").length;
      const before = searched();

      // A show that matches may start on a channel read: the search is read again, by the idle refresh.
      await act(() => vi.advanceTimersByTimeAsync(5 * 60 * 1000 + 5_000));
      await waitFor(() => expect(searched()).toBeGreaterThan(before));
    } finally {
      vi.useRealTimers();
    }
  });
});
