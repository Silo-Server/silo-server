import { useHomeLayout } from "@/hooks/queries/sections";
import { tasteSeedItemsKey } from "@/hooks/queries/tasteSeed";
import { useToggleWatchlist } from "@/hooks/queries/watchlist";
import type { ItemDetail } from "@/api/types";
import { adminImportScope } from "@/api/v2/adminHistoryImports";
import { adminSessionsKey } from "@/api/v2/adminSessionsCache";
import { adminStatsKey } from "@/hooks/queries/admin/stats";
import {
  captureProfileRequestContext,
  setAccessToken,
  setProfileId,
  setProfileToken,
} from "@/api/client";
import type { ReactNode } from "react";
import { useRealtimeEvents } from "./realtimeEventsContext";
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  adminKeys,
  catalogKeys,
  collectionKeys,
  historyImportKeys,
  itemKeys,
  libraryKeys,
  mediaSurfaceKeys,
  requestKeys,
  sectionKeys,
  watchCompanionKeys,
} from "@/hooks/queries/keys";
import {
  ADMIN_STATS_REFRESH_GAP_MS,
  EVENTS_ACCESS_CHANGED_CLOSE_CODE,
  EVENTS_AUTHORITY_UNAVAILABLE_CLOSE_CODE,
  EVENTS_CREDENTIAL_INVALID_CLOSE_CODE,
  HIDDEN_EVENTS_SOCKET_GRACE_MS,
  RealtimeEventsProvider,
} from "./RealtimeEventsProvider";

const mockState = vi.hoisted(() => ({
  user: {
    id: 1,
    username: "admin",
    email: "admin@example.com",
    role: "admin",
    permissions: [],
    download_allowed: true,
  },
  pageActivity: {
    isVisible: true,
    isFocused: true,
    isFrozen: false,
    canPollDashboard: true,
    canApplyRealtimeUpdates: true,
  },
  profile: null as { id: string; has_pin: boolean } | null,
  pathname: "/",
  refreshAccount: vi.fn(async () => {}),
}));

vi.mock("@/hooks/useAuth", () => {
  const useAuth = () => ({
    user: mockState.user,
    profile: mockState.profile,
    refreshAccount: mockState.refreshAccount,
  });
  return { useAuth, useOptionalAuth: useAuth };
});

vi.mock("@/hooks/usePageActivity", () => ({
  usePageActivity: () => mockState.pageActivity,
}));

vi.mock("react-router", () => ({
  useLocation: () => ({ pathname: mockState.pathname }),
}));

class FakeWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 3;
  static instances: FakeWebSocket[] = [];

  onopen: (() => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((event: CloseEvent) => void) | null = null;
  readyState = FakeWebSocket.CONNECTING;

  constructor(
    public url: string,
    public protocols?: string[],
  ) {
    FakeWebSocket.instances.push(this);
  }

  send() {}

  close() {
    this.readyState = FakeWebSocket.CLOSED;
  }

  emitClose(code = 1006) {
    this.readyState = FakeWebSocket.CLOSED;
    this.onclose?.({ code } as CloseEvent);
  }

  emitMessage(message: unknown) {
    this.onmessage?.({ data: JSON.stringify(message) } as MessageEvent);
  }
}

// Renders the provider and lets its first socket open; `rerender` re-renders the same tree.
async function renderProvider(queryClient: QueryClient, children: ReactNode = <div />) {
  const tree = () => (
    <QueryClientProvider client={queryClient}>
      <RealtimeEventsProvider>{children}</RealtimeEventsProvider>
    </QueryClientProvider>
  );
  const view = render(tree());
  await act(async () => {});
  return { view, rerender: () => view.rerender(tree()) };
}

function Observe({
  queryKey,
  queryFn,
  staleTime = Infinity,
}: {
  queryKey: readonly unknown[];
  queryFn: () => Promise<unknown>;
  staleTime?: number;
}) {
  useQuery<unknown>({ queryKey, queryFn, staleTime });
  return null;
}

describe("RealtimeEventsProvider", () => {
  beforeEach(() => {
    setAccessToken("session-access");
    setProfileId(null);
    setProfileToken(null);
    mockState.profile = null;
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation(
        async () =>
          new Response(
            JSON.stringify({
              ticket: "a".repeat(43),
              protocol: "silo.events.v2",
              expires_in: 30,
              max_connection_seconds: 300,
            }),
            { headers: { "Content-Type": "application/json" } },
          ),
      ),
    );
    FakeWebSocket.instances = [];
    mockState.refreshAccount.mockClear();
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeWebSocket);
    mockState.pageActivity = {
      isVisible: true,
      isFocused: true,
      isFrozen: false,
      canPollDashboard: true,
      canApplyRealtimeUpdates: true,
    };
    mockState.pathname = "/";
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it.each([
    ["unchanged", "start", "start", false],
    ["change before subscription", "start", "changed", true],
    ["older socket", "start", undefined, true],
  ] as const)(
    "handles the first user state subscription with %s",
    async (_, marker, subscribed, refresh) => {
      setProfileId("profile-1");
      mockState.profile = { id: "profile-1", has_pin: false };
      const client = new QueryClient();
      const ticket = vi.mocked(fetch).getMockImplementation()!;
      const read = vi.fn(() =>
        Response.json(
          { sections: [], included_sections: [] },
          { headers: { "X-Silo-User-State-Marker": marker } },
        ),
      );
      vi.mocked(fetch).mockImplementation(async (input, init) =>
        String(input).includes("/api/v2/home/layout") ? read() : ticket(input, init),
      );
      function Layout() {
        useHomeLayout();
        return null;
      }
      await renderProvider(client, <Layout />);
      const aborted = vi.fn();
      const row = client
        .fetchQuery({
          queryKey: sectionKeys.homeItems("continue-watching"),
          queryFn: ({ signal }) =>
            new Promise<void>((resolve) => {
              signal.addEventListener("abort", () => {
                aborted();
                resolve();
              });
            }),
        })
        .catch(() => {});
      const socket = FakeWebSocket.instances[0]!;
      const ack = { type: "subscribed", channels: ["user_state"], user_state_marker: subscribed };
      await act(async () => {
        socket.emitMessage(ack);
        socket.emitMessage(ack);
      });
      expect(read).toHaveBeenCalledTimes(refresh ? 2 : 1);
      expect(aborted).toHaveBeenCalledTimes(refresh ? 1 : 0);
      expect(client.getQueryData(mediaSurfaceKeys.refreshSignal()) ?? 0).toBe(refresh ? 1 : 0);
      await client.cancelQueries();
      await row;
    },
  );

  it("catches a stop during the first Home read even if access replaces the socket before the read finishes", async () => {
    setProfileId("profile-1");
    mockState.profile = { id: "profile-1", has_pin: false };
    const client = new QueryClient();
    let finish!: () => void;
    const first = new Promise<void>((resolve) => {
      finish = resolve;
    });
    const read = vi.fn(async () => {
      await first;
      return { sections: [], userStateMarker: "before" };
    });
    await renderProvider(client, <Observe queryKey={sectionKeys.homeLayout()} queryFn={read} />);
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "subscribed",
        channels: ["user_state"],
        user_state_marker: "after",
      });
    });
    await act(async () => {
      FakeWebSocket.instances[0]!.emitClose(EVENTS_ACCESS_CHANGED_CLOSE_CODE);
      await vi.advanceTimersByTimeAsync(0);
      FakeWebSocket.instances[1]!.emitMessage({
        type: "subscribed",
        channels: ["user_state"],
        user_state_marker: "after",
      });
    });
    expect(read).toHaveBeenCalledOnce();
    await act(async () => finish());
    expect(read).toHaveBeenCalledTimes(2);
  });

  describe("waiting on an admin job", () => {
    // Serves the job read from `states`, one per poll, repeating the last;
    // `null` answers 503. Every other request gets the socket ticket.
    function serveJob(id: string, states: (string | null)[]) {
      const ticket = vi.mocked(fetch).getMockImplementation()!;
      let reads = 0;
      vi.mocked(fetch).mockImplementation(async (input, init) => {
        if (!String(input).endsWith(`/api/v2/admin/jobs/${id}`)) return ticket(input, init);
        const state = states[Math.min(reads++, states.length - 1)];
        if (state === null) {
          return new Response(
            JSON.stringify({ type: "about:blank", title: "Service Unavailable", status: 503 }),
            { status: 503, headers: { "Content-Type": "application/problem+json" } },
          );
        }
        return new Response(
          JSON.stringify({ id, kind: "item_refresh", state, created_at: "2026-11-15T00:00:00Z" }),
          { headers: { "Content-Type": "application/json" } },
        );
      });
      return () => reads;
    }

    async function renderJobWaiter() {
      const queryClient = new QueryClient();
      const view = renderHook(() => useRealtimeEvents(), {
        wrapper: ({ children }: { children: ReactNode }) => (
          <QueryClientProvider client={queryClient}>
            <RealtimeEventsProvider>{children}</RealtimeEventsProvider>
          </QueryClientProvider>
        ),
      });
      await act(async () => {});
      return view;
    }

    // Resolves with the job, or with the error the wait rejected with.
    function settle(wait: Promise<unknown>) {
      return wait.then(
        (job) => ({ job }),
        (error: unknown) => ({ error }),
      );
    }

    it("keeps polling through a failed read until the job finishes", async () => {
      const reads = serveJob("job-1", ["running", null, "running", "succeeded"]);
      const { result } = await renderJobWaiter();

      const settled = settle(result.current.awaitAdminJob("job-1"));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000);
      });

      await expect(settled).resolves.toMatchObject({ job: { id: "job-1", status: "completed" } });
      expect(reads()).toBe(4);
    });

    it("stops waiting once another account signs in", async () => {
      const reads = serveJob("job-3", ["running", "running", "succeeded"]);
      const { result } = await renderJobWaiter();

      const settled = settle(result.current.awaitAdminJob("job-3"));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1_500);
      });
      setAccessToken("other-account");
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000);
      });

      await expect(settled).resolves.toMatchObject({
        error: expect.objectContaining({ name: "StaleApiRequestContextError" }),
      });
      expect(reads()).toBe(2);
    });
  });

  describe("when the ticket mint keeps failing", () => {
    // Answers the ticket mint with `failure` while `failing()` holds; every
    // other request gets the usual ticket.
    function failMints(failing: () => boolean, failure: () => Response) {
      const ticket = vi.mocked(fetch).getMockImplementation()!;
      vi.mocked(fetch).mockImplementation(async (input, init) =>
        failing() && String(input).endsWith("/api/v2/events/ws-ticket")
          ? failure()
          : ticket(input, init),
      );
      return () =>
        vi
          .mocked(fetch)
          .mock.calls.filter(([url]) => String(url).endsWith("/api/v2/events/ws-ticket")).length;
    }
    afterEach(() => {
      vi.mocked(Math.random).mockRestore();
    });

    const badGateway = () =>
      new Response("<html><body>502 Bad Gateway</body></html>", {
        status: 502,
        headers: { "Content-Type": "text/html" },
      });

    async function advance(ms: number) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(ms);
      });
    }

    it("waits longer after each failure, up to 30 seconds", async () => {
      // No jitter taken off: each wait is the whole backoff step.
      vi.spyOn(Math, "random").mockReturnValue(0);
      const mints = failMints(() => true, badGateway);
      await renderProvider(new QueryClient());
      expect(mints()).toBe(1);

      // Retries 1, 2, 4, 8 and 16 seconds apart, then every 30 seconds.
      for (const [wait, total] of [
        [999, 1],
        [1, 2],
        [2_000, 3],
        [4_000, 4],
        [8_000, 5],
        [16_000, 6],
        [29_999, 6],
        [1, 7],
        [30_000, 8],
      ] as const) {
        await advance(wait);
        expect(mints()).toBe(total);
      }
      expect(FakeWebSocket.instances).toHaveLength(0);
    });

    it("never retries sooner than the server's Retry-After", async () => {
      vi.spyOn(Math, "random").mockReturnValue(0);
      const mints = failMints(
        () => true,
        () =>
          new Response(
            JSON.stringify({ type: "about:blank", title: "Service Unavailable", status: 503 }),
            {
              status: 503,
              headers: { "Content-Type": "application/problem+json", "Retry-After": "20" },
            },
          ),
      );
      await renderProvider(new QueryClient());

      await advance(19_999);
      expect(mints()).toBe(1);
      await advance(1);
      expect(mints()).toBe(2);
    });
  });

  it("reconnects on same-profile PIN replacement and rejects old socket frames", async () => {
    setProfileId("profile-1");
    mockState.profile = { id: "profile-1", has_pin: false };
    const queryClient = new QueryClient();
    const detailKey = catalogKeys.itemDetail("movie-1");
    queryClient.setQueryData(detailKey, { content_id: "movie-1", type: "movie" });
    const { view, rerender } = await renderProvider(queryClient);
    expect(FakeWebSocket.instances).toHaveLength(1);
    const oldSocket = FakeWebSocket.instances[0]!;
    expect(oldSocket.protocols).toEqual(["silo.events.v2", `silo.ticket.${"a".repeat(43)}`]);
    // Preserve a queued callback even after cleanup removes the socket handler.
    const oldMessage = oldSocket.onmessage!;
    await act(async () => {
      setProfileToken("replacement-pin-proof");
      mockState.profile = { id: "profile-1", has_pin: true };
      rerender();
    });
    expect(oldSocket.readyState).toBe(FakeWebSocket.CLOSED);
    expect(FakeWebSocket.instances).toHaveLength(2);
    const mintCalls = vi
      .mocked(fetch)
      .mock.calls.filter(([url]) => String(url).endsWith("/api/v2/events/ws-ticket"));
    expect(mintCalls).toHaveLength(2);
    expect(new Headers(mintCalls[1]![1]?.headers).get("X-Profile-Token")).toBe(
      "replacement-pin-proof",
    );
    const event = {
      type: "event",
      channel: "user_state",
      event: "favorite.updated",
      data: {
        profile_id: "profile-1",
        content_id: "movie-1",
        change: "favorite",
        is_favorite: true,
      },
    };
    await act(async () => {
      oldMessage({ data: JSON.stringify(event) } as MessageEvent);
      oldSocket.emitClose();
      vi.advanceTimersByTime(1_000);
    });
    expect(queryClient.getQueryData(detailKey)).not.toHaveProperty("user_state");
    expect(FakeWebSocket.instances).toHaveLength(2);
    await act(async () => {
      FakeWebSocket.instances[1]!.emitMessage(event);
    });
    expect(queryClient.getQueryData(detailKey)).toMatchObject({
      user_state: { is_favorite: true },
    });
    view.unmount();
    setProfileId(null);
    setProfileToken(null);
  });

  // Reading the stats recounts the whole library, which takes seconds on a
  // large one, and both events repeat for as long as something plays.
  it("does not re-read the admin stats on playback events, only on a sessions snapshot", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    mockState.pathname = "/admin";
    const queryClient = new QueryClient();
    const authority = captureProfileRequestContext()!;
    const sessionsKey = adminSessionsKey(authority);
    const statsKey = adminStatsKey(authority);
    const loadSessions = vi.fn(async () => []);
    const loadStats = vi.fn(async () => ({ total_files: 2 }));
    queryClient.setQueryData(sessionsKey, []);
    queryClient.setQueryData(statsKey, { total_files: 1 });
    await renderProvider(
      queryClient,
      <>
        <Observe queryKey={sessionsKey} queryFn={loadSessions} />
        <Observe queryKey={statsKey} queryFn={loadStats} />
      </>,
    );
    const socket = FakeWebSocket.instances[0]!;

    await act(async () => {
      socket.emitMessage({
        type: "event",
        channel: "sessions",
        event: "sessions.replaced",
        data: null,
      });
    });
    await act(async () => {
      socket.emitMessage({
        type: "event",
        channel: "user_state",
        event: "user_state.changed",
        data: { profile_id: "primary", content_id: "movie-1", change: "progress" },
      });
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(loadSessions).toHaveBeenCalledTimes(1);
    expect(loadStats).not.toHaveBeenCalled();

    // A (re)subscription may follow missed catalog events.
    await act(async () => {
      socket.emitMessage({ type: "snapshot", channel: "sessions", data: null });
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(loadSessions).toHaveBeenCalledTimes(2);
    expect(loadStats).toHaveBeenCalledTimes(1);
  });

  // A scan or metadata refresh sends catalog events for as long as it runs. A
  // read per sweep would start recounts faster than a large library answers.
  it("spaces the admin stats reads of a catalog event stream, but not a library deletion's", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    mockState.pathname = "/admin";
    const queryClient = new QueryClient();
    const statsKey = adminStatsKey(captureProfileRequestContext()!);
    const reads: number[] = [];
    const loadStats = async () => {
      reads.push(Date.now());
      await new Promise((resolve) => setTimeout(resolve, 5_000));
      return { total_files: reads.length };
    };
    queryClient.setQueryData(statsKey, { total_files: 0 });
    await renderProvider(queryClient, <Observe queryKey={statsKey} queryFn={loadStats} />);
    const advance = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));
    const emit = (channel: string, event: string, data: unknown) =>
      act(async () =>
        FakeWebSocket.instances[0]!.emitMessage({ type: "event", channel, event, data }),
      );
    const catalogEvent = () =>
      emit("catalog", "catalog.item.changed", { library_id: 3, content_id: "movie-1" });

    let lastEventAt = 0;
    for (let sent = 0; sent < 20; sent += 1) {
      lastEventAt = Date.now();
      await catalogEvent();
      await advance(2_000);
    }
    await advance(40_000);
    // At once, once more while the events continue, and after the last one.
    expect(reads).toHaveLength(3);
    expect(reads[1]! - reads[0]!).toBeGreaterThanOrEqual(ADMIN_STATS_REFRESH_GAP_MS);
    expect(reads[2]!).toBeGreaterThan(lastEventAt);

    await catalogEvent();
    expect(reads).toHaveLength(3);
    await emit("jobs", "job.completed", {
      id: "delete-1",
      job_type: "delete_library",
      status: "completed",
      requested_at: "2026-01-01T00:00:00Z",
    });
    expect(reads).toHaveLength(4);
  });

  // A scan can finish during the first read of the unlinked files list. That
  // answer predates the scan and must not become the count on the page.
  it.each(["before", "after"])(
    "reads the unlinked files again when a scan finishes %s the first answer",
    async (order) => {
      const queryClient = new QueryClient();
      const queryKey = [...adminKeys.unlinkedEpisodeFiles(), ""];
      let finishFirstRead!: (total: number) => void;
      const firstRead = new Promise<number>((resolve) => (finishFirstRead = resolve));
      const read = vi.fn(async () => 1).mockImplementationOnce(() => firstRead);
      await renderProvider(queryClient, <Observe queryKey={queryKey} queryFn={read} />);
      const steps = [
        () =>
          FakeWebSocket.instances[0]!.emitMessage({
            type: "event",
            channel: "scans",
            event: "scan.completed",
            data: { id: "scan-1", status: "completed" },
          }),
        () => finishFirstRead(0),
      ];
      if (order === "after") steps.reverse();
      for (const step of steps) {
        await act(async () => {
          step();
          await vi.advanceTimersByTimeAsync(0);
        });
      }

      expect(queryClient.getQueryData(queryKey)).toBe(1);
      expect(read).toHaveBeenCalledTimes(2);
    },
  );

  it("keeps the newest watchlist choice when an earlier write's event beats its response", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    const key = catalogKeys.itemDetail("episode-1");
    const other = catalogKeys.itemDetail("episode-2");
    const saved = () => client.getQueryData<ItemDetail>(key)!.user_state!.in_watchlist;
    const seed = (in_watchlist: boolean) =>
      client.setQueryData(key, { user_state: { in_watchlist } });
    seed(false);
    client.setQueryData(other, { user_state: { in_watchlist: false } });
    const { rerender } = await renderProvider(client);
    const { result } = renderHook(() => useToggleWatchlist("episode-1"), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    });
    const click = () => act(async () => result.current.mutate(saved()));
    const event = (profile_id: string, content_id: string, in_watchlist: boolean) =>
      act(async () => {
        FakeWebSocket.instances.at(-1)!.emitMessage({
          type: "event",
          channel: "user_state",
          event: "user_state.changed",
          data: { profile_id, content_id, change: "watchlist", in_watchlist, is_favorite: true },
        });
      });
    const ticket = vi.mocked(fetch).getMockImplementation()!;
    const methods: string[] = [];
    let finish!: () => void;
    vi.mocked(fetch).mockImplementation(async (input, init) => {
      if (!String(input).endsWith("/api/v2/watchlist/episode-1")) return ticket(input, init);
      methods.push(init!.method!);
      if (methods.length === 1) await new Promise<void>((resolve) => (finish = resolve));
      return new Response(null, { status: 204 });
    });

    await click();
    await click();
    expect(saved()).toBe(false);
    await event("primary", "episode-1", true);
    expect.soft(saved()).toBe(false);
    expect(client.getQueryData(key)).toMatchObject({ user_state: { is_favorite: true } });
    await event("primary", "episode-2", true);
    expect(client.getQueryData(other)).toMatchObject({ user_state: { in_watchlist: true } });
    await click();
    expect(methods).toEqual(["PUT"]);

    // Another profile's socket still owns its copy of this same episode.
    const switchProfile = async (id: string) => {
      setProfileId(id);
      mockState.profile = { id, has_pin: false };
      client.clear();
      seed(true);
      await act(async () => rerender());
    };
    await switchProfile("secondary");
    await event("primary", "episode-1", false);
    expect(saved()).toBe(true);
    await event("secondary", "episode-1", false);
    expect(saved()).toBe(false);

    await switchProfile("primary");
    await act(async () => finish());
    expect(methods).toEqual(["PUT", "DELETE", "PUT"]);
    expect(saved()).toBe(true);
    await event("primary", "episode-1", false);
    expect(saved()).toBe(false);
  });

  it("drops a closed player's cached watch detail when progress changes elsewhere", async () => {
    const queryClient = new QueryClient();
    const watchKey = itemKeys.watchDetail("movie-1");
    const otherKey = itemKeys.watchDetail("movie-2");
    queryClient.setQueryData(watchKey, {
      content_id: "movie-1",
      user_data: { position_seconds: 600 },
    });
    queryClient.setQueryData(otherKey, {
      content_id: "movie-2",
      user_data: { position_seconds: 60 },
    });

    await renderProvider(queryClient);
    await act(async () => {
      FakeWebSocket.instances[0]?.emitMessage({
        type: "event",
        channel: "user_state",
        event: "user_state.changed",
        data: { profile_id: "profile-1", content_id: "movie-1", change: "progress" },
      });
    });

    // Dropped at once: a play started now would use its resume position.
    expect(queryClient.getQueryData(watchKey)).toBeUndefined();
    expect(queryClient.getQueryData(otherKey)).toBeDefined();
  });

  it("coalesces ordinary progress events for several titles into one Home refresh", async () => {
    setProfileId("profile-1");
    mockState.profile = { id: "profile-1", has_pin: false };
    const queryClient = new QueryClient();
    const homeRow = sectionKeys.homeItems("continue-watching");
    const refreshSignal = mediaSurfaceKeys.refreshSignal();
    queryClient.setQueryData(homeRow, { items: [] });
    const picker = tasteSeedItemsKey(captureProfileRequestContext());
    queryClient.setQueryData(picker, { pages: [] });
    render(
      <QueryClientProvider client={queryClient}>
        <RealtimeEventsProvider>
          <div />
        </RealtimeEventsProvider>
      </QueryClientProvider>,
    );
    await act(async () => {});

    await act(async () => {
      for (const contentId of ["movie-1", "movie-2", "movie-3"]) {
        FakeWebSocket.instances[0]?.emitMessage({
          type: "event",
          channel: "user_state",
          event: "user_state.changed",
          data: { profile_id: "profile-1", content_id: contentId, change: "progress" },
        });
      }
      await vi.advanceTimersByTimeAsync(29_000);
    });
    expect(queryClient.getQueryData(refreshSignal)).toBeUndefined();
    expect(queryClient.getQueryState(homeRow)?.isInvalidated).toBe(false);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000);
    });
    expect(queryClient.getQueryData(refreshSignal)).toBe(1);
    expect(queryClient.getQueryState(homeRow)?.isInvalidated).toBe(true);
    // A playback tick must not restart every page of the favorites picker.
    expect(queryClient.getQueryState(picker)?.isInvalidated).toBe(false);
  });

  it("applies import progress only to the current authority's known run", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    const key = historyImportKeys.run("run");
    const current = [...key, adminImportScope()];
    const other = [...key, "another-session"];
    const run = {
      id: "run",
      user_id: 1,
      profile_id: "primary",
      status: "running",
      fetched: 25,
      terminal: false,
      cancelable: false,
      retryAfterMs: 2000,
      location: "/api/v2/history-imports/runs/run",
    };
    client.setQueryData(current, run);
    const history = [...historyImportKeys.runs(), adminImportScope()];
    client.setQueryData(history, [run]);
    client.setQueryData(other, run);
    await renderProvider(client);
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "history_import",
        event: "history_import.completed",
        data: {
          id: "run",
          user_id: 1,
          profile_id: "primary",
          status: "completed",
          fetched: 50,
          warnings: null,
          unmatched_samples: null,
        },
      });
    });
    expect(client.getQueryData(current)).toEqual({
      ...run,
      status: "completed",
      fetched: 50,
      terminal: true,
      warnings: [],
      unmatched_samples: [],
    });
    expect(client.getQueryData(other)).toEqual(run);
    expect(client.getQueryData(history)).toEqual([client.getQueryData(current)]);
    expect(client.getQueryData(key)).toBeUndefined();
    expect(
      client.getQueryData([...adminKeys.historyImportAdminRun("run"), adminImportScope()]),
    ).toBeUndefined();
  });

  it("does not roll back import progress, cancellation or a terminal result on late events", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    const key = [...historyImportKeys.run("run"), adminImportScope()];
    const run = {
      id: "run",
      user_id: 1,
      profile_id: "primary",
      status: "running",
      fetched: 25,
      terminal: false,
      cancelable: false,
    };
    client.setQueryData(key, run);
    await renderProvider(client);
    const emit = async (status: string, fetched: number) =>
      act(async () => {
        FakeWebSocket.instances[0]!.emitMessage({
          type: "event",
          channel: "history_import",
          event: "history_import.updated",
          data: { ...run, status, fetched },
        });
      });
    await emit("running", 50);
    await emit("running", 25);
    expect(client.getQueryData(key)).toMatchObject({ status: "running", fetched: 50 });
    client.setQueryData(key, { ...run, status: "canceling" });
    await emit("running", 50);
    expect(client.getQueryData(key)).toMatchObject({
      status: "canceling",
      fetched: 50,
      cancelable: false,
    });
    await emit("completed", 75);
    await emit("running", 75);
    expect(client.getQueryData(key)).toMatchObject({
      status: "completed",
      terminal: true,
      fetched: 75,
    });
  });

  describe("hidden page", () => {
    const catchUp = { type: "active", predicate: expect.any(Function) };

    function setPage({ visible, frozen = false }: { visible: boolean; frozen?: boolean }) {
      mockState.pageActivity = {
        ...mockState.pageActivity,
        isVisible: visible,
        isFrozen: frozen,
        canPollDashboard: visible && !frozen && mockState.pageActivity.isFocused,
        canApplyRealtimeUpdates: visible && !frozen,
      };
    }

    // Mounts the provider; `show` flips page visibility and re-renders.
    async function mount(queryClient = new QueryClient()) {
      const refetchQueries = vi.spyOn(queryClient, "refetchQueries").mockResolvedValue(undefined);
      const { rerender } = await renderProvider(queryClient);
      const show = (visible: boolean, frozen = false) =>
        act(async () => {
          setPage({ visible, frozen });
          rerender();
        });
      return { refetchQueries, rerender, show };
    }

    it("closes the socket after the grace period and catches up once on return", async () => {
      const { refetchQueries, show } = await mount();
      const socket = FakeWebSocket.instances[0]!;
      const hiddenAt = Date.now();

      await show(false);
      await act(async () => {
        vi.advanceTimersByTime(HIDDEN_EVENTS_SOCKET_GRACE_MS);
      });
      expect(socket.readyState).toBe(FakeWebSocket.CLOSED);
      // Leave the clock behind so only the closed socket can ask for the catch-up.
      vi.setSystemTime(hiddenAt);

      await show(true);
      expect(FakeWebSocket.instances).toHaveLength(2);
      expect(refetchQueries).toHaveBeenCalledTimes(1);
      expect(refetchQueries).toHaveBeenCalledWith(catchUp);
      expect(mockState.refreshAccount).toHaveBeenCalledTimes(1);
    });

    it("catches up on return when the socket drops while the tab is hidden", async () => {
      const { refetchQueries, show } = await mount();

      await show(false);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
        vi.advanceTimersByTime(1_000);
      });
      // The usual reconnect still runs during the grace period.
      expect(FakeWebSocket.instances).toHaveLength(2);
      expect(refetchQueries).not.toHaveBeenCalled();

      await show(true);
      expect(refetchQueries).toHaveBeenCalledTimes(1);
      expect(refetchQueries).toHaveBeenCalledWith(catchUp);
      expect(FakeWebSocket.instances).toHaveLength(2);
    });

    it("drops a pending catch-up when the account signs out while hidden", async () => {
      const signedInUser = mockState.user;
      const { refetchQueries, rerender, show } = await mount();
      try {
        await show(false);
        await act(async () => {
          vi.advanceTimersByTime(HIDDEN_EVENTS_SOCKET_GRACE_MS);
        });
        await act(async () => {
          (mockState as { user: unknown }).user = null;
          rerender();
        });
        await show(true);
        await act(async () => {
          mockState.user = signedInUser;
          rerender();
        });
        expect(refetchQueries).not.toHaveBeenCalled();
        expect(mockState.refreshAccount).not.toHaveBeenCalled();
      } finally {
        mockState.user = signedInUser;
      }
    });
  });

  describe("access changes", () => {
    const libraries = libraryKeys.user("none");
    const detail = catalogKeys.itemDetail("movie-1");
    const collections = collectionKeys.list();
    const requests = requestKeys.status();

    async function renderWithAccessData() {
      const queryClient = new QueryClient();
      for (const key of [libraries, detail, collections, requests]) {
        queryClient.setQueryData(key, {});
      }
      await renderProvider(queryClient);
      return queryClient;
    }

    function invalidated(queryClient: QueryClient) {
      return [libraries, detail, collections, requests].map(
        (key) => queryClient.getQueryState(key)?.isInvalidated,
      );
    }

    it.each([
      ["the access_changed frame and close code", true],
      ["the close code alone", false],
    ])("refetches access-dependent data and reconnects at once on %s", async (_, frame) => {
      const queryClient = await renderWithAccessData();
      const socket = FakeWebSocket.instances[0]!;

      await act(async () => {
        if (frame) socket.emitMessage({ type: "access_changed" });
        socket.emitClose(EVENTS_ACCESS_CHANGED_CLOSE_CODE);
      });
      expect(invalidated(queryClient)).toEqual([true, true, true, true]);
      expect(mockState.refreshAccount).toHaveBeenCalledTimes(1);

      // A fresh ticket carries the new access; no backoff before minting it.
      await act(async () => {
        vi.advanceTimersByTime(0);
      });
      expect(FakeWebSocket.instances).toHaveLength(2);
    });

    // Recaps and subtitle lines quote episodes. An access change made during a gap is never
    // sent again, so the reconnect drops the loaded text too; the capability stays, and with it
    // an open panel.
    it("drops the Watch Companion's loaded text on an access change and after a gap", async () => {
      const client = new QueryClient();
      const reads = [
        [...watchCompanionKeys.reads(), "episode-2"],
        [...watchCompanionKeys.earlier(), "episode-2", 7],
        [...watchCompanionKeys.justSaid(), "episode-2", 7],
      ];
      const capability = [...watchCompanionKeys.all, "capability"];
      const load = () => reads.forEach((key) => client.setQueryData(key, "text"));
      const texts = () => reads.map((key) => client.getQueryData(key));
      const kept = ["text", "text", "text"];
      const dropped = [undefined, undefined, undefined];
      const reconnect = async (socket: number) => {
        await act(async () => {
          vi.advanceTimersByTime(1_000);
        });
        await act(async () => FakeWebSocket.instances[socket]!.onopen?.());
      };
      client.setQueryData(capability, "available");
      load();
      await renderProvider(client);

      await act(async () => FakeWebSocket.instances[0]!.onopen?.());
      expect(texts(), "after the first connect").toEqual(kept);

      await act(async () => FakeWebSocket.instances[0]!.emitClose());
      await reconnect(1);
      expect(texts(), "after a gap").toEqual(dropped);

      load();
      await act(async () => {
        FakeWebSocket.instances[1]!.emitMessage({ type: "hello" });
        FakeWebSocket.instances[1]!.emitMessage({ type: "access_changed" });
        FakeWebSocket.instances[1]!.emitClose(EVENTS_ACCESS_CHANGED_CLOSE_CODE);
      });
      expect(texts(), "after an access change").toEqual(dropped);

      load();
      await reconnect(2);
      expect(texts(), "after the access change's own reconnect").toEqual(kept);
      expect(client.getQueryData(capability), "the capability").toBe("available");
    });

    it.each([
      ["credential_invalid", EVENTS_CREDENTIAL_INVALID_CLOSE_CODE, 30_000, 1],
      ["authority_unavailable", EVENTS_AUTHORITY_UNAVAILABLE_CLOSE_CODE, 5_000, 0],
    ])("waits before reconnecting after %s", async (_, code, delay, refreshes) => {
      await renderWithAccessData();

      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose(code);
      });
      expect(mockState.refreshAccount).toHaveBeenCalledTimes(refreshes);

      await act(async () => {
        vi.advanceTimersByTime(delay - 1);
      });
      expect(FakeWebSocket.instances).toHaveLength(1);
      await act(async () => {
        vi.advanceTimersByTime(1);
      });
      expect(FakeWebSocket.instances).toHaveLength(2);
    });
  });
});
