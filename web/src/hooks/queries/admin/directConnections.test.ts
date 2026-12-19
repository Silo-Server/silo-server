import { createElement, type ReactNode } from "react";
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import type { components } from "@/api/v2/schema";
import { queryClient as appQueryClient } from "@/lib/query-client";

import {
  useAdminDirectConnectionsStatus,
  useDirectConnectionPeerList,
  useRefreshDirectConnections,
} from "./directConnections";

const status: components["schemas"]["DirectConnectionsStatus"] = { enabled: true, hosts: [] };

function fixture() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return {
    client,
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children),
  };
}

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("synthetic-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("hides cached diagnostics after a profile authority transition", async () => {
  const fetchMock = vi
    .fn()
    .mockResolvedValueOnce(Response.json(status))
    .mockImplementation(() => new Promise(() => {}));
  vi.stubGlobal("fetch", fetchMock);
  const { wrapper } = fixture();
  const { result, rerender } = renderHook(useAdminDirectConnectionsStatus, { wrapper });
  await waitFor(() => expect(result.current.data).toEqual(status));

  act(() => setProfileToken("pin-b"));
  rerender();

  expect(result.current.data).toBeUndefined();
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
});

it("refuses a refresh result after its initiating authority changes", async () => {
  let finish!: (response: Response) => void;
  const fetchMock = vi.fn(() => new Promise<Response>((resolve) => (finish = resolve)));
  vi.stubGlobal("fetch", fetchMock);
  const { client, wrapper } = fixture();
  const { result } = renderHook(useRefreshDirectConnections, { wrapper });

  act(() => result.current.mutate());
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
  act(() => setProfileToken("pin-b"));
  await act(async () => finish(Response.json(status)));

  await waitFor(() => expect(result.current.isError).toBe(true));
  expect(
    client
      .getQueryCache()
      .getAll()
      .some((query) => query.state.data !== undefined),
  ).toBe(false);
});

function statusAt(checkedAt: string): components["schemas"]["DirectConnectionsStatus"] {
  return {
    enabled: true,
    hosts: [
      {
        host: { id: "api", name: "API", role: "api" },
        checked_at: checkedAt,
        features: [],
        knobs: [],
      },
    ],
  };
}

it("drops a poll that started before a refresh published and answers after it", async () => {
  const first = statusAt("2026-11-01T10:00:00.000Z");
  // Later than the refresh result: only request order, not the server time, drops it.
  const late = statusAt("2026-11-01T10:00:20.000Z");
  const refreshed = statusAt("2026-11-01T10:00:10.000Z");
  let finishRefresh!: (response: Response) => void;
  let finishPoll!: (response: Response) => void;
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url.includes("refresh=true"))
      return new Promise<Response>((resolve) => (finishRefresh = resolve));
    if (fetchMock.mock.calls.length === 1) return Promise.resolve(Response.json(first));
    return new Promise<Response>((resolve) => (finishPoll = resolve));
  });
  vi.stubGlobal("fetch", fetchMock);
  const { client, wrapper } = fixture();
  const poll = renderHook(useAdminDirectConnectionsStatus, { wrapper });
  const refresh = renderHook(useRefreshDirectConnections, { wrapper });
  await waitFor(() => expect(poll.result.current.data).toEqual(first));

  act(() => refresh.result.current.mutate());
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  // A poll that began while the refresh ran answers after the refresh published.
  act(() => void poll.result.current.refetch());
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));

  await act(async () => finishRefresh(Response.json(refreshed)));
  await waitFor(() => expect(poll.result.current.data).toEqual(refreshed));
  await act(async () => finishPoll(Response.json(late)));

  // The observer re-renders only on a change, so wait on the client's fetch count.
  await waitFor(() => expect(client.isFetching()).toBe(0));
  expect(poll.result.current.data).toEqual(refreshed);
});

it("keeps a refresh result that published between a poll's queryFn and its cache write", async () => {
  const first = statusAt("2026-11-01T10:00:00.000Z");
  const late = statusAt("2026-11-01T10:00:20.000Z");
  const refreshed = statusAt("2026-11-01T10:00:10.000Z");
  let finishRefresh!: (response: Response) => void;
  let finishPoll!: (response: Response) => void;
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url.includes("refresh=true"))
      return new Promise<Response>((resolve) => (finishRefresh = resolve));
    if (fetchMock.mock.calls.length === 1) return Promise.resolve(Response.json(first));
    return new Promise<Response>((resolve) => (finishPoll = resolve));
  });
  vi.stubGlobal("fetch", fetchMock);
  const { client, wrapper } = fixture();
  const poll = renderHook(useAdminDirectConnectionsStatus, { wrapper });
  const refresh = renderHook(useRefreshDirectConnections, { wrapper });
  await waitFor(() => expect(poll.result.current.data).toEqual(first));

  // Hold the poll's cache write: React Query awaits the queryFn result before it calls
  // setData, and the held call stands for that gap. A refresh write has manual set.
  const query = client.getQueryCache().getAll()[0]!;
  const setData = query.setData.bind(query);
  let held: (() => void) | undefined;
  vi.spyOn(query, "setData").mockImplementation((data, options) => {
    if (options?.manual) return setData(data, options);
    held = () => void setData(data, options);
    return data;
  });

  act(() => refresh.result.current.mutate());
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  act(() => void poll.result.current.refetch());
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
  // The poll's queryFn returns; its result waits for the cache write.
  await act(async () => finishPoll(Response.json(late)));
  await waitFor(() => expect(held).toBeDefined());
  await act(async () => finishRefresh(Response.json(refreshed)));
  await waitFor(() => expect(poll.result.current.data).toEqual(refreshed));

  act(() => held!());

  expect(client.getQueryData(query.queryKey)).toEqual(refreshed);
});

it("publishes a poll result that started before a refresh when a reset emptied the cache", async () => {
  const first = statusAt("2026-11-01T10:00:00.000Z");
  const late = statusAt("2026-11-01T10:00:20.000Z");
  const refreshed = statusAt("2026-11-01T10:00:10.000Z");
  let finishPoll!: (response: Response) => void;
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url.includes("refresh=true")) return Promise.resolve(Response.json(refreshed));
    if (fetchMock.mock.calls.length === 1) return Promise.resolve(Response.json(first));
    return new Promise<Response>((resolve) => (finishPoll = resolve));
  });
  vi.stubGlobal("fetch", fetchMock);
  const { client, wrapper } = fixture();
  const poll = renderHook(useAdminDirectConnectionsStatus, { wrapper });
  const refresh = renderHook(useRefreshDirectConnections, { wrapper });
  await waitFor(() => expect(poll.result.current.data).toEqual(first));

  // Hold the poll's cache write, as in the test above.
  const query = client.getQueryCache().getAll()[0]!;
  const setData = query.setData.bind(query);
  let held: (() => void) | undefined;
  vi.spyOn(query, "setData").mockImplementation((data, options) => {
    if (options?.manual) return setData(data, options);
    held = () => void setData(data, options);
    return data;
  });
  act(() => void poll.result.current.refetch());
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  await act(async () => finishPoll(Response.json(late)));
  await waitFor(() => expect(held).toBeDefined());
  // A refresh publishes after the poll started, then the cache is emptied.
  act(() => refresh.result.current.mutate());
  await waitFor(() => expect(client.getQueryData(query.queryKey)).toEqual(refreshed));
  act(() => query.reset());
  expect(client.getQueryData(query.queryKey)).toBeUndefined();

  act(() => held!());

  // The poll answers older than the refresh, but there is nothing newer to keep.
  expect(client.getQueryData(query.queryKey)).toEqual(late);
});

it("publishes a poll that started after a refresh even when its checked_at is older", async () => {
  const first = statusAt("2026-11-01T10:00:00.000Z");
  const refreshed = statusAt("2026-11-01T10:00:10.000Z");
  // A replica with a slow clock, or a host clock stepped backward, answers with an older time.
  const skewed = statusAt("2026-11-01T09:59:00.000Z");
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url.includes("refresh=true")) return Promise.resolve(Response.json(refreshed));
    return Promise.resolve(Response.json(fetchMock.mock.calls.length === 1 ? first : skewed));
  });
  vi.stubGlobal("fetch", fetchMock);
  const { wrapper } = fixture();
  const poll = renderHook(useAdminDirectConnectionsStatus, { wrapper });
  const refresh = renderHook(useRefreshDirectConnections, { wrapper });
  await waitFor(() => expect(poll.result.current.data).toEqual(first));

  act(() => refresh.result.current.mutate());
  await waitFor(() => expect(poll.result.current.data).toEqual(refreshed));
  act(() => void poll.result.current.refetch());

  await waitFor(() => expect(poll.result.current.data).toEqual(skewed));
});

it("publishes a refresh result over a cached poll result even when its checked_at is older", async () => {
  const first = statusAt("2026-11-01T10:00:00.000Z");
  const polled = statusAt("2026-11-01T10:00:10.000Z");
  const refreshed = statusAt("2026-11-01T10:00:05.000Z");
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url.includes("refresh=true")) return Promise.resolve(Response.json(refreshed));
    return Promise.resolve(Response.json(fetchMock.mock.calls.length === 1 ? first : polled));
  });
  vi.stubGlobal("fetch", fetchMock);
  const { wrapper } = fixture();
  const poll = renderHook(useAdminDirectConnectionsStatus, { wrapper });
  const refresh = renderHook(useRefreshDirectConnections, { wrapper });
  await waitFor(() => expect(poll.result.current.data).toEqual(first));
  act(() => void poll.result.current.refetch());
  await waitFor(() => expect(poll.result.current.data).toEqual(polled));

  act(() => refresh.result.current.mutate());

  await waitFor(() => expect(poll.result.current.data).toEqual(refreshed));
});

it("lets the incoming snapshot win when two checks have the same time", async () => {
  const cached = statusAt("2026-11-01T10:00:00.000Z");
  const incoming = { ...statusAt("2026-11-01T10:00:00.000Z"), enabled: false };
  const fetchMock = vi
    .fn()
    .mockResolvedValueOnce(Response.json(cached))
    .mockResolvedValueOnce(Response.json(incoming));
  vi.stubGlobal("fetch", fetchMock);
  const { wrapper } = fixture();
  const poll = renderHook(useAdminDirectConnectionsStatus, { wrapper });
  await waitFor(() => expect(poll.result.current.data).toEqual(cached));

  act(() => void poll.result.current.refetch());

  await waitFor(() => expect(poll.result.current.data).toEqual(incoming));
});

describe("the peers list", () => {
  type Peer = components["schemas"]["DirectConnectionPeer"];

  /** One device; the numbers order devices as the server does (one account, device ID ascending). */
  function peerRow(n: number): Peer {
    return {
      address_family: "ipv4",
      class: "direct",
      connected_at: "2026-11-01T10:00:00.000Z",
      device_id: `dev-${String(n).padStart(3, "0")}`,
      host: { id: "api", name: "API", role: "api" },
      local_port: 8094,
      peer_endpoint: "203.0.113.7:4000",
      user_id: "1",
      username: "alice",
    };
  }

  function peerPage(rows: number[], total: number, next?: string) {
    return Response.json({
      items: rows.map(peerRow),
      page: next === undefined ? { has_more: false } : { has_more: true, next_cursor: next },
      total,
      engine_running: true,
    });
  }

  /** What a replica that does not run the engine answers to any peers read. */
  function noEnginePage() {
    return Response.json({
      items: [],
      page: { has_more: false },
      total: 0,
      engine_running: false,
    });
  }

  function unavailable() {
    return new Response(
      JSON.stringify({ type: "about:blank", title: "Service Unavailable", status: 503 }),
      { status: 503, headers: { "Content-Type": "application/problem+json" } },
    );
  }

  const calls: URL[] = [];
  const reads = (match: (url: URL) => boolean) => calls.filter(match).length;
  const searchReads = (q: string) => reads((url) => url.searchParams.get("q") === q);
  const cursorReads = () => reads((url) => url.searchParams.has("cursor"));

  function stubPeers(handler: (url: URL) => Response | Promise<Response>) {
    calls.length = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL) => {
        const url = new URL(
          input instanceof Request ? input.url : String(input),
          "http://localhost",
        );
        calls.push(url);
        return Promise.resolve(handler(url));
      }),
    );
  }

  /** The client of the list rendered last, for a poll the test starts itself. */
  let listClient: QueryClient;

  /** The app's own query defaults (retry rule, reconnect refetch), as the screen runs with them. */
  function renderList() {
    const client = new QueryClient({ defaultOptions: appQueryClient.getDefaultOptions() });
    listClient = client;
    return renderHook(({ q }: { q: string }) => useDirectConnectionPeerList(q), {
      wrapper: ({ children }: { children: ReactNode }) =>
        createElement(QueryClientProvider, { client }, children),
      initialProps: { q: "" },
    });
  }
  type ListView = ReturnType<typeof renderList>;
  const ids = (view: ListView) => view.result.current.rows.map((peer) => peer.device_id);

  /** Lets pending promises and timers run, then moves the fake clock on. */
  async function settle(ms = 0) {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(ms);
    });
  }

  /** Moves the fake clock on in short steps, so a retry's delayed read and its result both land. */
  async function settleInSteps(ms: number) {
    for (let elapsed = 0; elapsed < ms; elapsed += 100) await settle(100);
  }

  /**
   * Reads the live first page again, as each interval poll does, and waits for the result. React
   * Query tells the hook about a new result with a zero-delay timer, so the fake clock moves on
   * once the read is done.
   */
  async function pollLive() {
    await act(async () => {
      await listClient.refetchQueries({
        predicate: (query) => query.queryKey[2] === "peers" && query.queryKey.at(-1) === "",
      });
    });
    await settle();
  }

  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    act(() => onlineManager.setOnline(true));
  });

  describe("while devices connect and disconnect between reads", () => {
    /** Device IDs `dev-<from>` to `dev-<to>`, in the server's order. */
    function devices(from: number, to: number) {
      return Array.from({ length: to - from + 1 }, (_, i) => peerRow(from + i).device_id);
    }

    /**
     * Answers each read from the devices connected at that moment, as the server pages them: 50
     * rows in order, each continuation starting after the device its cursor names.
     */
    function stubServer(connected: () => string[]) {
      stubPeers((url) => {
        const all = connected();
        const after = url.searchParams.get("cursor");
        const from = after === null ? 0 : all.filter((id) => id <= after).length;
        const rows = all.slice(from, from + 50);
        const more = from + 50 < all.length;
        return Response.json({
          items: rows.map((id) => ({ ...peerRow(0), device_id: id })),
          page: more ? { has_more: true, next_cursor: rows.at(-1) } : { has_more: false },
          total: all.length,
          engine_running: true,
        });
      });
    }

    it("shows a device that connected inside the loaded rows at the next poll", async () => {
      let connected = devices(1, 120);
      stubServer(() => connected);
      const view = renderList();
      await settle();
      act(() => view.result.current.loadMore());
      await settle();

      connected = [...connected.slice(0, 60), "dev-060x", ...connected.slice(60)];
      await pollLive();

      expect(ids(view), "rows after the poll").toEqual(connected.slice(0, 100));
    });

    it("drops a device that disconnected from the loaded rows at the next poll", async () => {
      let connected = devices(1, 60);
      stubServer(() => connected);
      const view = renderList();
      await settle();
      act(() => view.result.current.loadMore());
      await settle();

      connected = connected.filter((id) => id !== "dev-055");
      await pollLive();

      expect(ids(view), "rows after the poll").toEqual(connected);
      expect(view.result.current.hasMore, "Load more after the poll").toBe(false);
    });

    it("keeps every loaded row when a device connects after the whole list was loaded", async () => {
      let connected = devices(1, 160);
      stubServer(() => connected);
      const view = renderList();
      await settle();
      for (let page = 2; page <= 4; page += 1) {
        act(() => view.result.current.loadMore());
        await settle();
      }
      expect(ids(view), "rows before the device connects").toEqual(connected);

      connected = devices(1, 161);
      await pollLive();

      expect(ids(view), "rows after the poll").toEqual(connected);
      expect(view.result.current.hasMore, "Load more after the poll").toBe(false);
    });
  });

  describe("when a replica without the engine answers", () => {
    it("keeps the loaded pages when it answers a poll", async () => {
      let engine = true;
      stubPeers((url) => {
        if (!engine) return noEnginePage();
        return url.searchParams.get("cursor") === "c1"
          ? peerPage([3, 4], 4)
          : peerPage([1, 2], 4, "c1");
      });
      const view = renderList();
      await settle();
      act(() => view.result.current.loadMore());
      await settle();

      engine = false;
      await pollLive();
      expect(ids(view), "rows after the poll it answered").toEqual([
        "dev-001",
        "dev-002",
        "dev-003",
        "dev-004",
      ]);

      engine = true;
      await pollLive();
      expect(cursorReads(), "continuation reads in all, after the next poll").toBe(2);
    });

    it("asks a search again when it answers the search's first page", async () => {
      let searchReadsLeft = 1;
      stubPeers((url) => {
        if (url.searchParams.get("q") !== "al") return peerPage([1, 2], 60, "c1");
        if (searchReadsLeft > 0) {
          searchReadsLeft -= 1;
          return noEnginePage();
        }
        return peerPage([1], 1);
      });
      const view = renderList();
      await settle();
      view.rerender({ q: "al" });
      await settleInSteps(3_000);

      expect(searchReads("al"), "search reads in all").toBe(2);
      expect(ids(view), "search rows").toEqual(["dev-001"]);
      expect(view.result.current.error, "search error").toBeNull();
    });

    it("shows an error, not an empty search, when it answers every search read", async () => {
      stubPeers((url) =>
        url.searchParams.get("q") === "al" ? noEnginePage() : peerPage([1, 2], 60, "c1"),
      );
      const view = renderList();
      await settle();
      view.rerender({ q: "al" });
      await settleInSteps(10_000);

      expect(searchReads("al"), "search reads in all").toBe(3);
      expect(view.result.current.error?.message, "search error").toBe(
        "Something went wrong while loading it. Try again in a moment.",
      );
    });

    it("adds no page when it answers Load more", async () => {
      let engine = false;
      stubPeers((url) => {
        if (url.searchParams.get("cursor") === "c1")
          return engine ? peerPage([3], 3) : noEnginePage();
        return peerPage([1, 2], 3, "c1");
      });
      const view = renderList();
      await settle();
      act(() => view.result.current.loadMore());
      await settle();
      act(() => view.result.current.loadMore());
      await settle();
      expect(view.result.current.hasMore, "Load more after it answered").toBe(true);

      await pollLive();
      expect(cursorReads(), "continuation reads in all, after the poll").toBe(2);
      engine = true;
      act(() => view.result.current.loadMore());
      await settle();
      expect(ids(view), "rows after Load more reached the engine").toEqual([
        "dev-001",
        "dev-002",
        "dev-003",
      ]);
    });
  });

  it("drops a page that finished after its search was left and entered again", async () => {
    let visits = 0;
    let finish!: (response: Response) => void;
    const late = new Promise<Response>((resolve) => (finish = resolve));
    stubPeers((url) => {
      const q = url.searchParams.get("q");
      if (q === "al" && url.searchParams.get("cursor") === "al-1") return late;
      if (q === "al") {
        visits += 1;
        return visits === 1 ? peerPage([10, 11], 60, "al-1") : peerPage([10, 15], 60, "al-2");
      }
      if (q === "bo") return peerPage([20, 21], 70, "bo-1");
      return peerPage([1, 2], 60, "c1");
    });
    const view = renderList();
    await settle();
    view.rerender({ q: "al" });
    await settle();
    act(() => view.result.current.loadMore());
    await settle();
    view.rerender({ q: "bo" });
    await settle();
    view.rerender({ q: "al" });
    await settle();

    await act(async () => finish(peerPage([12, 13], 60)));
    await settle();

    const latePageRows = ids(view).filter((id) => id === "dev-012" || id === "dev-013");
    expect(latePageRows, "rows of the second visit only").toEqual([]);
  });

  it("lets Load more run while a page of another search is still loading", async () => {
    stubPeers((url) => {
      const q = url.searchParams.get("q");
      if (q === "al" && url.searchParams.get("cursor") === "al-1")
        return new Promise<Response>(() => {});
      if (q === "al") return peerPage([10, 11], 60, "al-1");
      if (q === "bo") return peerPage([20, 21], 70, "bo-1");
      return peerPage([1, 2], 60, "c1");
    });
    const view = renderList();
    await settle();
    view.rerender({ q: "al" });
    await settle();
    act(() => view.result.current.loadMore());
    await settle();
    view.rerender({ q: "bo" });
    await settle();
    expect(view.result.current.isLoadingMore, "Load more is held by the other search").toBe(false);

    act(() => view.result.current.loadMore());
    await settle();

    const nextPageReads = reads((url) => url.searchParams.get("cursor") === "bo-1");
    expect(nextPageReads, "reads of the next page of the search shown").toBe(1);
  });

  it("keeps Load more when a continuation returns no rows and the first page has more", async () => {
    let empty = true;
    stubPeers((url) => {
      if (url.searchParams.get("cursor") === "c1")
        return empty ? noEnginePage() : peerPage([3, 4], 4);
      return peerPage([1, 2], 4, "c1");
    });
    const view = renderList();
    await settle();
    act(() => view.result.current.loadMore());
    await settle();
    expect(view.result.current.hasMore, "Load more after an empty continuation").toBe(true);
    expect(ids(view), "rows after an empty continuation").toEqual(["dev-001", "dev-002"]);

    await settle(15_000);
    expect(view.result.current.hasMore, "Load more after the next poll").toBe(true);

    empty = false;
    act(() => view.result.current.loadMore());
    await settle();
    expect(ids(view), "rows after the retried Load more").toEqual([
      "dev-001",
      "dev-002",
      "dev-003",
      "dev-004",
    ]);
    expect(view.result.current.hasMore, "Load more after the last page").toBe(false);
  });

  it("ends a search's list when its continuation comes back empty from a replica that runs the engine", async () => {
    stubPeers((url) => {
      if (url.searchParams.get("cursor") === "s1") return peerPage([], 0);
      if (url.searchParams.get("q") === "al") return peerPage([1, 2], 6, "s1");
      return peerPage([1, 2], 60, "c1");
    });
    const view = renderList();
    await settle();
    view.rerender({ q: "al" });
    await settle();

    act(() => view.result.current.loadMore());
    await settle();

    expect(view.result.current.hasMore, "Load more after the matches are gone").toBe(false);
    expect(ids(view), "search rows after the matches are gone").toEqual(["dev-001", "dev-002"]);
    expect(cursorReads(), "continuation reads in all").toBe(1);
  });

  it("ends the live list when a continuation comes back empty from a replica that runs the engine", async () => {
    stubPeers((url) =>
      url.searchParams.get("cursor") === "c1" ? peerPage([], 0) : peerPage([1, 2], 4, "c1"),
    );
    const view = renderList();
    await settle();

    act(() => view.result.current.loadMore());
    await settle();

    expect(view.result.current.hasMore, "Load more after the devices are gone").toBe(false);
    expect(ids(view), "rows after the devices are gone").toEqual(["dev-001", "dev-002"]);
    expect(cursorReads(), "continuation reads in all").toBe(1);
  });

  it("reads a search's next page again when its continuation came from a replica without the engine", async () => {
    let engine = false;
    stubPeers((url) => {
      if (url.searchParams.get("cursor") === "s1") {
        return engine ? peerPage([3, 4], 4) : noEnginePage();
      }
      if (url.searchParams.get("q") === "al") return peerPage([1, 2], 4, "s1");
      return peerPage([1, 2], 60, "c1");
    });
    const view = renderList();
    await settle();
    view.rerender({ q: "al" });
    await settle();

    act(() => view.result.current.loadMore());
    await settle();
    expect(view.result.current.hasMore, "Load more after a replica without the engine").toBe(true);
    expect(ids(view), "search rows after a replica without the engine").toEqual([
      "dev-001",
      "dev-002",
    ]);

    engine = true;
    act(() => view.result.current.loadMore());
    await settle();

    expect(cursorReads(), "continuation reads in all").toBe(2);
    expect(ids(view), "search rows after the next Load more").toEqual([
      "dev-001",
      "dev-002",
      "dev-003",
      "dev-004",
    ]);
  });

  it("reads a search that failed once, with no retry of its own", async () => {
    stubPeers((url) =>
      url.searchParams.get("q") === "al" ? unavailable() : peerPage([1, 2], 60, "c1"),
    );
    const view = renderList();
    await settle();

    view.rerender({ q: "al" });
    await settle(5_000);

    expect(searchReads("al"), "reads of one failed search").toBe(1);
    expect(view.result.current.error !== null, "the failed search shows its error").toBe(true);
  });

  describe("offline", () => {
    function stubOffline() {
      stubPeers((url) => {
        if (!onlineManager.isOnline()) return Promise.reject(new TypeError("Failed to fetch"));
        if (url.searchParams.get("cursor") === "c1") return peerPage([3], 60);
        return peerPage([1, 2], 60, "c1");
      });
    }

    it("fails a Load more pressed offline at once and does not send it later", async () => {
      stubOffline();
      const view = renderList();
      await settle();

      act(() => onlineManager.setOnline(false));
      act(() => view.result.current.loadMore());
      await settle();
      expect(view.result.current.loadMoreError?.message, "Load more error while offline").toBe(
        "Something went wrong while loading it. Try again in a moment.",
      );

      act(() => onlineManager.setOnline(true));
      await settle();
      expect(cursorReads(), "Load more reads in all, after the connection returned").toBe(0);
      expect(ids(view), "rows after the connection returned").toEqual(["dev-001", "dev-002"]);
    });

    it("fails a search started offline at once and does not replay it", async () => {
      stubOffline();
      const view = renderList();
      await settle();

      act(() => onlineManager.setOnline(false));
      view.rerender({ q: "al" });
      await settle();
      expect(searchReads("al"), "search reads while offline").toBe(1);

      act(() => onlineManager.setOnline(true));
      await settle();
      expect(searchReads("al"), "search reads in all, after the connection returned").toBe(1);
    });
  });
});
