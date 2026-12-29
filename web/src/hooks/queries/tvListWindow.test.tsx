// @vitest-environment jsdom
import {
  defaultScheduler,
  notifyManager,
  QueryClient,
  QueryClientProvider,
} from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import { lineupOf, listServer, type ListServer } from "@/lib/tv/listServer.test-support";
import {
  LIST_PAGE,
  LIST_PAGES_HELD,
  useTVListWindow,
  type ListOpening,
  type ListWindowRequest,
} from "./tvListWindow";

const api = vi.hoisted(() => ({ server: null as unknown }));
const server = () => api.server as ListServer;
vi.mock("@/api/v2/tv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/tv")>()),
  readTVOnNowPage: (query: never, signal?: AbortSignal) => server().onNow(query, signal),
  readTVChannels: (query: never, signal?: AbortSignal) => server().channelList(query, signal),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>;
}
function open(request: ListWindowRequest, opening: ListOpening) {
  const hook = renderHook(
    (props: { request: ListWindowRequest; opening: ListOpening }) =>
      useTVListWindow(props.request, props.opening),
    { wrapper, initialProps: { request, opening } },
  );
  return hook;
}
const ids = (items: { channel: { id: string } }[] | undefined) =>
  items?.map((item) => item.channel.id);
/** What a request named besides its page size and the logo's width. */
const asked = () =>
  server().onNowQueries.map(({ limit: _limit, logo_width: _logo, ...rest }) => rest);

// TanStack Query tells the hook of a new page on a timer (setTimeout 0), and
// `await act(...)` waits only one macrotask (a setImmediate) after its callback
// before it returns. When that timer lost the race, the render with the page
// came after act, and `result.current` was a page behind the cache. Told in a
// microtask, the render happens inside the act that read the page.
beforeAll(() => notifyManager.setScheduler(queueMicrotask));
afterAll(() => notifyManager.setScheduler(defaultScheduler));

beforeEach(() => {
  api.server = listServer(lineupOf(200_000));
});

describe("a stretch of a channel list", () => {
  it("opens around a channel far down a lineup of 200,000 with one request", async () => {
    const { result } = open({}, { around: "ch-150000", seq: 0 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    expect(asked()).toEqual([{ around: "ch-150000" }]);
    expect(server().onNowQueries[0]!.limit).toBe(LIST_PAGE);
    expect(result.current.items).toHaveLength(LIST_PAGE);
    expect(ids(result.current.items)).toContain("ch-150000");
    // Where the stretch is in the list, and how long the list is, by the server's count.
    expect(result.current.offset).toBe(150_000 - 1 - LIST_PAGE / 2);
    expect(result.current.total).toBe(200_000);
    expect(result.current.hasNext && result.current.hasPrevious).toBe(true);
    // No channel list was read to find the place.
    expect(server().channelQueries).toEqual([]);
  });

  it("opens at its start when the list does not hold the channel", async () => {
    server().channels[9]!.favorite = true;
    const { result } = open({ favoritesOnly: true }, { around: "ch-500", seq: 0 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    expect(asked()).toEqual([{ favorites_only: true, around: "ch-500" }, { favorites_only: true }]);
    expect(ids(result.current.items)).toEqual(["ch-10"]);
    expect(result.current.isError).toBe(false);
  });

  it("reads a page more either way with the cursor alone, and the list's own filters", async () => {
    for (const channel of server().channels) channel.group = "Harbor";
    const { result } = open({ group: "Harbor" }, { around: "ch-1000", seq: 0 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    await act(async () => void (await result.current.more("next")));
    await act(async () => void (await result.current.more("previous")));
    expect(result.current.items).toHaveLength(3 * LIST_PAGE);
    expect(result.current.offset).toBe(1000 - 1 - LIST_PAGE / 2 - LIST_PAGE);
    const [, next, previous] = asked();
    // A cursor is a place in the list already: the channel is not named again.
    expect(Object.keys(next!).sort()).toEqual(["cursor", "group"]);
    expect(Object.keys(previous!).sort()).toEqual(["cursor", "group"]);
    // The rows are one run, in the list's order.
    const numbers = result.current.items!.map((item) => Number(item.channel.number));
    expect(numbers).toEqual(numbers.map((_, i) => numbers[0]! + i));
  });

  it("lets go of the pages furthest behind, so a long scroll holds no more", async () => {
    const { result } = open({}, { seq: 0 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    for (let page = 0; page < LIST_PAGES_HELD + 4; page++)
      await act(async () => void (await result.current.more("next")));
    expect(result.current.items).toHaveLength(LIST_PAGES_HELD * LIST_PAGE);
    expect(result.current.offset).toBe(5 * LIST_PAGE);
    // And what was let go is read again on the way back.
    await act(async () => void (await result.current.more("previous")));
    expect(result.current.offset).toBe(4 * LIST_PAGE);
  });

  it("says when a cursor is no longer good, and keeps the rows it has", async () => {
    const { result } = open({}, { around: "ch-5000", seq: 0 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    server().generation += 1;
    let refused = false;
    await act(async () => void (refused = await result.current.more("next")));
    expect(refused).toBe(true);
    expect(result.current.items).toHaveLength(LIST_PAGE);
    expect(result.current.isError).toBe(false);
  });

  it("searches on the server, and opens at a number, each with one request", async () => {
    const { result, rerender } = open({ q: "channel 1999" }, { seq: 0 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    expect(asked()).toEqual([{ q: "channel 1999" }]);
    // Every channel whose name holds both words, best match first: of 200,000, with one request.
    expect(result.current.total).toBe(140);
    expect(ids(result.current.items)![0]).toBe("ch-1999");

    rerender({ request: {}, opening: { fromNumber: "105", seq: 1 } });
    await waitFor(() => expect(result.current.stale).toBe(false));
    expect(asked().at(-1)).toEqual({ from_number: "105" });
    expect(ids(result.current.items)![0]).toBe("ch-105");
    expect(result.current.offset).toBe(104);
  });

  it("keeps the rows of the list before while the next one is read", async () => {
    const { result, rerender } = open({}, { seq: 0 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    let let_through = () => {};
    server().gate = new Promise<void>((resolve) => (let_through = resolve));
    rerender({ request: { q: "channel 77" }, opening: { seq: 0 } });
    expect(result.current.stale).toBe(true);
    expect(ids(result.current.items)![0]).toBe("ch-1");
    let_through();
    await waitFor(() => expect(result.current.stale).toBe(false));
    expect(ids(result.current.items)![0]).toBe("ch-77");
  });

  it("opens at a place in the list, and at its last page when the place is past the end", async () => {
    const { result, rerender } = open({}, { offset: 200_000 - LIST_PAGE, seq: 1 });
    await waitFor(() => expect(result.current.items).toBeDefined());
    expect(asked()).toEqual([{ offset: 200_000 - LIST_PAGE }]);
    expect(ids(result.current.items)!.at(-1)).toBe("ch-200000");
    expect(result.current.hasNext).toBe(false);

    // The list was counted at 200,000 and has 150,000 by the time its end is asked for.
    server().channels.length = 150_000;
    rerender({ request: {}, opening: { offset: 200_000 - LIST_PAGE, seq: 2 } });
    await waitFor(() => expect(result.current.stale).toBe(false));
    expect(ids(result.current.items)!.at(-1)).toBe("ch-150000");
    expect(Object.keys(asked().at(-1)!)).toEqual(["cursor"]);
  });
});
