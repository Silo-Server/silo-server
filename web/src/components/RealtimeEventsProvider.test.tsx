import { useCreateHistoryImportRun, useHistoryImportRun } from "@/hooks/queries/history-import";
import { tasteSeedItemsKey } from "@/hooks/queries/tasteSeed";
import { useAdminHistoryImportRuns } from "@/hooks/queries/admin/history-import-admin";
import { adminImportScope } from "@/api/v2/adminHistoryImports";
import { adminSessionsKey } from "@/api/v2/adminSessionsCache";
import { adminStatsKey } from "@/hooks/queries/admin/stats";
import { adminDownloadPreparationsKey } from "@/api/v2/adminDownloadPreparations";
import { makePreparation, makePreparationList } from "@/test/downloadPreparations";
import {
  captureProfileRequestContext,
  setAccessToken,
  setProfileId,
  setProfileToken,
} from "@/api/client";
import type { ReactNode } from "react";
import {
  useRealtimeEvents,
  useRealtimeEventsActions,
  type RealtimeEventsActionsContextValue,
} from "./realtimeEventsContext";
import { QueryClient, QueryClientProvider, QueryObserver, useQuery } from "@tanstack/react-query";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import {
  adminKeys,
  catalogKeys,
  collectionKeys,
  historyImportKeys,
  itemKeys,
  libraryKeys,
  mediaSurfaceKeys,
  recKeys,
  requestKeys,
  sectionKeys,
} from "@/hooks/queries/keys";
import type { ItemDetail, TaskInfo } from "@/api/types";
import { invalidateCatalogState } from "./realtimeCatalogInvalidation";
import {
  ADMIN_STATS_REFRESH_GAP_MS,
  buildEventsUrl,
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

function invalidationCounter(queryClient: QueryClient) {
  const invalidate = vi.spyOn(queryClient, "invalidateQueries");
  return (key: readonly unknown[]) =>
    invalidate.mock.calls.filter(
      ([filters]) => JSON.stringify(filters?.queryKey) === JSON.stringify(key),
    ).length;
}

describe("buildEventsUrl", () => {
  it("uses the websocket scheme without URL credentials", () => {
    expect(
      buildEventsUrl({
        protocol: "https:",
        host: "example.com",
      }),
    ).toBe("wss://example.com/api/v2/events/ws");
  });
});

describe("invalidateCatalogState", () => {
  it("invalidates library lists for a scoped library change", async () => {
    const queryClient = new QueryClient();
    const otherCatalogKey = catalogKeys.list({
      source: "section",
      scope: "library",
      section_id: "all",
      library_id: 1,
      limit: 60,
      offset: 0,
    });
    const changedCatalogKey = catalogKeys.list({
      source: "section",
      scope: "library",
      section_id: "all",
      library_id: 3,
      limit: 60,
      offset: 0,
    });
    const otherSectionKey = sectionKeys.libraryItems(1, "recently-added");
    const changedSectionKey = sectionKeys.libraryItems(3, "recently-added");
    const userLibrariesKey = libraryKeys.user("profile-1");

    queryClient.setQueryData(adminKeys.libraries(), []);
    queryClient.setQueryData(adminKeys.libraryMatchQueueStatuses(), []);
    queryClient.setQueryData(userLibrariesKey, []);
    queryClient.setQueryData(otherCatalogKey, { items: [] });
    queryClient.setQueryData(changedCatalogKey, { items: [] });
    queryClient.setQueryData(otherSectionKey, { section: { id: "recently-added", items: [] } });
    queryClient.setQueryData(changedSectionKey, { section: { id: "recently-added", items: [] } });

    invalidateCatalogState(queryClient, { libraryId: 3, allowDashboardRefetch: false });
    await Promise.resolve();

    expect(queryClient.getQueryState(adminKeys.libraries())?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(adminKeys.libraryMatchQueueStatuses())?.isInvalidated).toBe(
      true,
    );
    expect(queryClient.getQueryState(userLibrariesKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(otherCatalogKey)?.isInvalidated).toBe(false);
    expect(queryClient.getQueryState(changedCatalogKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(otherSectionKey)?.isInvalidated).toBe(false);
    expect(queryClient.getQueryState(changedSectionKey)?.isInvalidated).toBe(true);
  });

  it("can skip library lists for item-scoped catalog changes", async () => {
    const queryClient = new QueryClient();
    const changedCatalogKey = catalogKeys.list({
      source: "section",
      scope: "library",
      section_id: "all",
      library_id: 3,
      limit: 60,
      offset: 0,
    });

    queryClient.setQueryData(adminKeys.libraries(), []);
    queryClient.setQueryData(adminKeys.libraryMatchQueueStatuses(), []);
    queryClient.setQueryData(libraryKeys.all, []);
    queryClient.setQueryData(changedCatalogKey, { items: [] });

    invalidateCatalogState(queryClient, {
      itemId: "item-1",
      libraryId: 3,
      allowDashboardRefetch: false,
      includeLibraryLists: false,
    });
    await Promise.resolve();

    expect(queryClient.getQueryState(adminKeys.libraries())?.isInvalidated).toBe(false);
    expect(queryClient.getQueryState(adminKeys.libraryMatchQueueStatuses())?.isInvalidated).toBe(
      false,
    );
    expect(queryClient.getQueryState(libraryKeys.all)?.isInvalidated).toBe(false);
    expect(queryClient.getQueryState(changedCatalogKey)?.isInvalidated).toBe(true);
  });
});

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

  it("skips paginated job query state when looking for a cached terminal event", async () => {
    const client = new QueryClient();
    client.setQueryData([...adminKeys.jobs("__all"), "pages", 20], {
      pages: [{ items: [] }],
      pageParams: [undefined],
    });
    client.setQueryData(adminKeys.jobs("__all"), [{ id: "done", status: "completed" }]);
    const { result } = renderHook(() => useRealtimeEvents(), {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={client}>
          <RealtimeEventsProvider>{children}</RealtimeEventsProvider>
        </QueryClientProvider>
      ),
    });
    await expect(result.current.awaitAdminJob("done")).resolves.toMatchObject({
      id: "done",
      status: "completed",
    });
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

    it("keeps waiting on a job when the events socket rebinds", async () => {
      setProfileId("profile-1");
      mockState.profile = { id: "profile-1", has_pin: false, is_primary: true } as never;
      serveJob("job-2", ["succeeded"]);
      const { result, rerender } = await renderJobWaiter();
      const socket = FakeWebSocket.instances[0]!;
      await act(async () => {
        socket.readyState = FakeWebSocket.OPEN;
        socket.onopen?.();
      });
      expect(result.current.connectionState).toBe("live");

      const settled = settle(result.current.awaitAdminJob("job-2"));
      // A replacement PIN proof rebinds the socket while the job is running.
      await act(async () => {
        setProfileToken("replacement-pin-proof");
        rerender();
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5_000);
      });

      await expect(settled).resolves.toMatchObject({ job: { id: "job-2", status: "completed" } });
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

    it("spreads retries with jitter of up to half the step", async () => {
      vi.spyOn(Math, "random").mockReturnValue(0.999_999);
      const mints = failMints(() => true, badGateway);
      await renderProvider(new QueryClient());

      await advance(499);
      expect(mints()).toBe(1);
      await advance(2);
      expect(mints()).toBe(2);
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

    it("starts again from a short wait once a socket connects", async () => {
      vi.spyOn(Math, "random").mockReturnValue(0);
      let failing = true;
      const mints = failMints(() => failing, badGateway);
      await renderProvider(new QueryClient());
      // Failures at 0, 1 and 3 seconds; the next try is due 4 seconds later.
      await advance(3_000);
      expect(mints()).toBe(3);

      failing = false;
      await advance(4_000);
      expect(mints()).toBe(4);
      const socket = FakeWebSocket.instances[0]!;
      await act(async () => {
        socket.readyState = FakeWebSocket.OPEN;
        socket.onopen?.();
        socket.emitMessage({ type: "hello" });
      });

      // The server restarts again: the first retry comes a second after the drop.
      failing = true;
      await act(async () => {
        socket.emitClose(1006);
      });
      await advance(1_000);
      expect(mints()).toBe(5);
      await advance(2_000);
      expect(mints()).toBe(6);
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

  it.each(["snapshot", "event"])(
    "keeps the complete 205-row cache while a capped 200-row %s triggers scoped refetch",
    async (type) => {
      setProfileId("primary");
      mockState.profile = { id: "primary", has_pin: false };
      const authority = captureProfileRequestContext()!;
      const currentKey = adminSessionsKey(authority);
      const otherKey = adminSessionsKey({ ...authority, profileId: "other" });
      const queryClient = new QueryClient();
      const complete = Array.from({ length: 205 }, (_, i) => ({ id: String(i) }));
      for (const key of [currentKey, otherKey, adminKeys.sessions()]) {
        queryClient.setQueryData(key, complete);
      }
      let finish!: (rows: typeof complete) => void;
      const load = vi.fn(
        () =>
          new Promise<typeof complete>((resolve) => {
            finish = resolve;
          }),
      );
      const publishedLengths: number[] = [];
      const unsubscribe = queryClient.getQueryCache().subscribe(() => {
        publishedLengths.push(queryClient.getQueryData<typeof complete>(currentKey)!.length);
      });
      await renderProvider(queryClient, <Observe queryKey={currentKey} queryFn={load} />);
      expect(load).not.toHaveBeenCalled();
      const socket = FakeWebSocket.instances[0]!;
      await act(async () => {
        socket.emitMessage({
          type,
          channel: "sessions",
          event: "sessions.replaced",
          data: complete.slice(0, 200),
        });
      });
      expect(load).toHaveBeenCalledTimes(1);
      expect(queryClient.getQueryData(currentKey)).toEqual(complete);
      expect(queryClient.getQueryState(otherKey)?.isInvalidated).toBe(false);
      expect(queryClient.getQueryState(adminKeys.sessions())?.isInvalidated).toBe(false);
      const refreshed = complete.map((row) => ({ id: `fresh-${row.id}` }));
      await act(async () => {
        finish(refreshed);
      });
      expect(queryClient.getQueryData(currentKey)).toEqual(refreshed);
      expect(queryClient.getQueryData(otherKey)).toEqual(complete);
      expect(queryClient.getQueryData(adminKeys.sessions())).toEqual(complete);
      expect(publishedLengths.every((length) => length === 205)).toBe(true);
      setProfileToken("replacement-proof");
      await act(async () => {
        socket.emitMessage({ type, channel: "sessions", event: "sessions.replaced", data: [] });
      });
      expect(load).toHaveBeenCalledTimes(1);
      expect(queryClient.getQueryState(currentKey)?.isInvalidated).toBe(false);
      expect(queryClient.getQueryData(currentKey)).toEqual(refreshed);
      unsubscribe();
    },
  );

  it("defers session refresh only for the captured scoped query on an inactive dashboard", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    mockState.pathname = "/admin";
    mockState.pageActivity.canPollDashboard = false;
    const authority = captureProfileRequestContext()!;
    const currentKey = adminSessionsKey(authority);
    const otherKey = adminSessionsKey({ ...authority, profileId: "other" });
    const queryClient = new QueryClient();
    for (const key of [currentKey, otherKey, adminKeys.sessions()])
      queryClient.setQueryData(key, []);
    await renderProvider(queryClient);
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "snapshot",
        channel: "sessions",
        data: [{ id: "running" }],
      });
    });
    expect(queryClient.getQueryData(currentKey)).toEqual([]);
    expect(queryClient.getQueryState(currentKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(otherKey)?.isInvalidated).toBe(false);
    expect(queryClient.getQueryState(adminKeys.sessions())?.isInvalidated).toBe(false);
  });

  it("coalesces session events on a movie page and stops refreshing when events stop", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    mockState.pathname = "/item/movie-1";
    const queryClient = new QueryClient();
    const key = adminSessionsKey(captureProfileRequestContext());
    const load = vi.fn(async () => []);
    queryClient.setQueryData(key, []);
    const { view } = await renderProvider(queryClient, <Observe queryKey={key} queryFn={load} />);
    const emit = () =>
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "sessions",
        event: "sessions.replaced",
        data: [],
      });
    for (let i = 0; i < 3; i++)
      await act(async () => {
        emit();
      });
    expect(load).toHaveBeenCalledTimes(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(load).toHaveBeenCalledTimes(2);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(load).toHaveBeenCalledTimes(2);

    await act(async () => {
      emit();
    });
    await act(async () => {
      emit();
    });
    expect(load).toHaveBeenCalledTimes(3);
    view.unmount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(load).toHaveBeenCalledTimes(3);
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

  it("patches preparation progress in place and re-reads the list on other changes", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    mockState.pathname = "/admin/downloads";
    const queryClient = new QueryClient();
    const key = adminDownloadPreparationsKey(captureProfileRequestContext());
    const initial = makePreparationList([makePreparation()]);
    const load = vi.fn(async () => initial);
    queryClient.setQueryData(key, initial);
    await renderProvider(queryClient, <Observe queryKey={key} queryFn={load} />);
    const socket = FakeWebSocket.instances[0]!;
    const progress = {
      encoded_seconds: 3000,
      duration_seconds: 6000,
      speed: 3,
      updated_at: "2026-01-01T12:20:00.000Z",
    };

    await act(async () => {
      socket.emitMessage({
        type: "event",
        channel: "download_preparations",
        event: "download_preparation.progress",
        data: { id: "art-1", progress },
      });
    });
    expect(load).not.toHaveBeenCalled();
    expect(queryClient.getQueryData<typeof initial>(key)?.items[0]?.progress).toEqual(progress);

    // A job the list does not show yet, and a state change, both re-read it.
    await act(async () => {
      socket.emitMessage({
        type: "event",
        channel: "download_preparations",
        event: "download_preparation.progress",
        data: { id: "art-new", progress },
      });
    });
    expect(load).toHaveBeenCalledTimes(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    await act(async () => {
      socket.emitMessage({
        type: "event",
        channel: "download_preparations",
        event: "download_preparation.changed",
        data: { id: "art-1" },
      });
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(load).toHaveBeenCalledTimes(2);

    // A (re)subscription snapshot carries no body and also re-reads.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    await act(async () => {
      socket.emitMessage({ type: "snapshot", channel: "download_preparations", data: null });
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(load).toHaveBeenCalledTimes(3);
  });

  it.each(["cancelling"])("keeps HTTP task state when a remote node reports %s", async (state) => {
    const task = {
      key: "refresh_metadata",
      state: "idle",
      progress: 0,
      execution_scope: "process",
    };
    const client = new QueryClient();
    const load = vi.fn(async () => [task]);
    client.setQueryData(adminKeys.tasks(), [task]);
    await renderProvider(client, <Observe queryKey={adminKeys.tasks()} queryFn={load} />);
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "tasks",
        event: "task.updated",
        data: { key: task.key, state, progress: 40, triggers: [] },
      });
    });
    expect(client.getQueryData(adminKeys.tasks())).toEqual([task]);
    expect(load).toHaveBeenCalledTimes(1);
  });

  it("coalesces task reads and refreshes history only on completion or reconnect", async () => {
    const task: TaskInfo = {
      key: "refresh_metadata",
      name: "Refresh metadata",
      description: "",
      category: "metadata",
      state: "idle",
      progress: 0,
      manual_only: false,
      triggers: [],
      execution_scope: "process",
    };
    let serverTask = task;
    const client = new QueryClient();
    const list = vi.fn(async () => [serverTask]);
    const detail = vi.fn(async () => serverTask);
    const history = vi.fn(async () => []);
    const metrics = vi.fn(async () => ({}));
    const other = vi.fn(async () => ({ ...task, key: "other" }));
    const queries = [
      { queryKey: adminKeys.tasks(), queryFn: list, data: [task] },
      { queryKey: adminKeys.task(task.key), queryFn: detail, data: task },
      { queryKey: [...adminKeys.taskHistory(task.key), "pages"], queryFn: history, data: [] },
      { queryKey: adminKeys.taskMetrics(task.key), queryFn: metrics, data: {} },
      { queryKey: adminKeys.task("other"), queryFn: other, data: { ...task, key: "other" } },
    ];
    for (const query of queries) client.setQueryData(query.queryKey, query.data);
    await renderProvider(
      client,
      queries.map(({ queryKey, queryFn }, index) => (
        <Observe key={index} queryKey={queryKey} queryFn={queryFn} />
      )),
    );
    const emit = (state: string) =>
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "tasks",
        event: "task.updated",
        data: { key: task.key, state, progress: 99, triggers: [] },
      });
    for (let i = 0; i < 3; i++)
      await act(async () => {
        emit("running");
      });
    expect(list).toHaveBeenCalledTimes(1);
    expect(detail).toHaveBeenCalledTimes(1);
    expect(history).not.toHaveBeenCalled();
    expect(metrics).not.toHaveBeenCalled();
    expect(other).not.toHaveBeenCalled();
    expect(client.getQueryData(adminKeys.tasks())).toEqual([task]);
    serverTask = {
      ...task,
      state: "running",
      progress: 20,
      triggers: [{ type: "interval", interval_ms: 60_000 }],
      next_run_at: "2026-01-02T03:04:05Z",
    };
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(list).toHaveBeenCalledTimes(2);
    expect(detail).toHaveBeenCalledTimes(2);
    expect(client.getQueryData(adminKeys.tasks())).toEqual([serverTask]);
    expect(client.getQueryData(adminKeys.task(task.key))).toEqual(serverTask);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(list).toHaveBeenCalledTimes(2);
    serverTask = task;
    await act(async () => {
      emit("idle");
    });
    expect(list).toHaveBeenCalledTimes(3);
    expect(detail).toHaveBeenCalledTimes(3);
    expect(history).toHaveBeenCalledTimes(1);
    expect(metrics).toHaveBeenCalledTimes(1);
    expect(other).not.toHaveBeenCalled();
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({ type: "snapshot", channel: "tasks", data: [] });
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(list).toHaveBeenCalledTimes(4);
    expect(detail).toHaveBeenCalledTimes(4);
    expect(history).toHaveBeenCalledTimes(2);
    expect(metrics).toHaveBeenCalledTimes(2);
    expect(other).toHaveBeenCalledTimes(1);
  });

  it.each([false, true])(
    "catches up a slow task read after reconnect (cached: %s)",
    async (cached) => {
      const client = new QueryClient();
      const oldTask = { key: "refresh_metadata", state: "running", progress: 10 };
      const finishedTask = { ...oldTask, state: "idle", progress: 0 };
      if (cached) client.setQueryData(adminKeys.tasks(), [oldTask]);
      let finishOld!: (rows: (typeof oldTask)[]) => void;
      const load = vi
        .fn()
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              finishOld = resolve;
            }),
        )
        .mockResolvedValue([finishedTask]);
      await renderProvider(
        client,
        <Observe queryKey={adminKeys.tasks()} queryFn={load} staleTime={0} />,
      );
      expect(load).toHaveBeenCalledTimes(1);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitMessage({
          type: "snapshot",
          channel: "tasks",
          data: [finishedTask],
        });
        for (let i = 0; i < 3; i++)
          FakeWebSocket.instances[0]!.emitMessage({
            type: "event",
            channel: "tasks",
            event: "task.updated",
            data: oldTask,
          });
        await vi.advanceTimersByTimeAsync(20_000);
      });
      expect(load).toHaveBeenCalledTimes(1);
      await act(async () => {
        finishOld([oldTask]);
        await vi.advanceTimersByTimeAsync(5_000);
      });
      expect(load).toHaveBeenCalledTimes(2);
      expect(client.getQueryData(adminKeys.tasks())).toEqual([finishedTask]);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(30_000);
      });
      expect(load).toHaveBeenCalledTimes(2);
    },
  );

  it("refreshes task completion while the visible dashboard is unfocused", async () => {
    mockState.pathname = "/admin";
    mockState.pageActivity.isFocused = false;
    mockState.pageActivity.canPollDashboard = false;
    const client = new QueryClient({
      defaultOptions: { queries: { refetchOnWindowFocus: false } },
    });
    const task = { key: "refresh_metadata", state: "running", progress: 10 };
    const finishedTask = { ...task, state: "idle", progress: 0 };
    const load = vi.fn(async () => [finishedTask]);
    client.setQueryData(adminKeys.tasks(), [task]);
    await renderProvider(client, <Observe queryKey={adminKeys.tasks()} queryFn={load} />);
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "tasks",
        event: "task.updated",
        data: finishedTask,
      });
    });
    expect(load).toHaveBeenCalledTimes(1);
    expect(client.getQueryData(adminKeys.tasks())).toEqual([finishedTask]);
  });

  it("defers broad catch-up refetches until foreground playback exits", async () => {
    const queryClient = new QueryClient({
      defaultOptions: {
        queries: { retry: false },
        mutations: { retry: false },
      },
    });
    const refetchQueries = vi.spyOn(queryClient, "refetchQueries").mockResolvedValue(undefined);
    mockState.pathname = "/watch/movie-1";
    const { rerender } = await renderProvider(queryClient);
    expect(FakeWebSocket.instances).toHaveLength(1);
    const firstSocket = FakeWebSocket.instances[0]!;

    await act(async () => {
      mockState.pageActivity = {
        ...mockState.pageActivity,
        isVisible: false,
        canApplyRealtimeUpdates: false,
      };
      rerender();
    });
    await act(async () => {
      vi.advanceTimersByTime(HIDDEN_EVENTS_SOCKET_GRACE_MS);
    });

    expect(firstSocket.readyState).toBe(FakeWebSocket.CLOSED);
    await act(async () => {
      mockState.pageActivity = {
        ...mockState.pageActivity,
        isVisible: true,
        canApplyRealtimeUpdates: true,
      };
      rerender();
    });

    expect(FakeWebSocket.instances).toHaveLength(2);
    expect(refetchQueries).not.toHaveBeenCalled();
    expect(mockState.refreshAccount).not.toHaveBeenCalled();

    await act(async () => {
      mockState.pathname = "/item/movie-1";
      rerender();
    });

    // An access change made while the socket was down sends no
    // access_changed, so the catch-up re-reads the account too.
    expect(mockState.refreshAccount).toHaveBeenCalledTimes(1);
    expect(refetchQueries).toHaveBeenCalledTimes(1);
    expect(refetchQueries).toHaveBeenCalledWith({
      type: "active",
      predicate: expect.any(Function),
    });
  });

  it("preserves cached watched state when a favorite-only event arrives", async () => {
    const queryClient = new QueryClient();
    const detailKey = catalogKeys.itemDetail("movie-1");
    queryClient.setQueryData<ItemDetail>(detailKey, {
      content_id: "movie-1",
      type: "movie",
      user_data: { played: true },
    } as ItemDetail);

    await renderProvider(queryClient);
    await act(async () => {
      FakeWebSocket.instances[0]?.emitMessage({
        type: "event",
        channel: "user_state",
        event: "favorite.updated",
        data: {
          profile_id: "profile-1",
          content_id: "movie-1",
          change: "favorite",
          is_favorite: true,
        },
      });
    });

    expect(queryClient.getQueryData<ItemDetail>(detailKey)).toMatchObject({
      user_data: { played: true },
      user_state: { played: true, is_favorite: true },
    });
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

  it("refreshes the series a progress event names for an uncached episode", async () => {
    setProfileId("profile-1");
    mockState.profile = { id: "profile-1", has_pin: false };
    const queryClient = new QueryClient();
    const homeRow = sectionKeys.homeItems("next-up");
    queryClient.setQueryData(homeRow, { items: [] });
    let rowSignal: AbortSignal | undefined;
    const preEventRead = queryClient
      .fetchQuery({
        queryKey: homeRow,
        queryFn: ({ signal }) => {
          rowSignal = signal;
          return new Promise(() => {});
        },
      })
      .catch(() => {});
    const seriesKey = catalogKeys.itemDetail("series-1");
    const otherSeriesKey = catalogKeys.itemDetail("series-9");
    queryClient.setQueryData(seriesKey, { content_id: "series-1", type: "series" });
    queryClient.setQueryData(otherSeriesKey, { content_id: "series-9", type: "series" });

    render(
      <QueryClientProvider client={queryClient}>
        <RealtimeEventsProvider>
          <div />
        </RealtimeEventsProvider>
      </QueryClientProvider>,
    );

    await act(async () => {});
    await act(async () => {
      FakeWebSocket.instances[0]?.emitMessage({
        type: "event",
        channel: "user_state",
        event: "user_state.changed",
        data: {
          profile_id: "profile-1",
          content_id: "episode-elsewhere",
          series_id: "series-1",
          change: "progress",
          playback_stopped: true,
        },
      });
    });
    // Surface refreshes coalesce for 600ms.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(700);
    });

    expect(rowSignal?.aborted).toBe(true);
    await preEventRead;
    expect(queryClient.getQueryState(homeRow)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(seriesKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(otherSeriesKey)?.isInvalidated).toBe(false);
    expect(queryClient.getQueryData(mediaSurfaceKeys.refreshSignal())).toBe(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(queryClient.getQueryData(mediaSurfaceKeys.refreshSignal())).toBe(1);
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

  it.each([
    ["personal", "completed"],
    ["admin", "completed"],
    ["admin", "running"],
  ])("keeps the first %s detail read in sync with a %s event", async (view, status) => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    const run = {
      id: "run",
      user_id: 1,
      profile_id: "primary",
      status: "running",
      fetched: 25,
      terminal: false,
      cancelable: view === "admin",
    };
    const scope = adminImportScope();
    const wire = { ...run, user_id: "1" };
    if (view === "personal") client.setQueryData([...historyImportKeys.runs(), scope], [run]);
    await renderProvider(client);
    const ticket = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (input, init) => {
      if (String(input).endsWith("/runs/run")) {
        FakeWebSocket.instances[0]!.emitMessage({
          type: "event",
          channel: "history_import",
          event: status === "completed" ? "history_import.completed" : "history_import.updated",
          data: { ...run, status, fetched: 50 },
        });
        return Response.json(wire, { headers: { "Retry-After": "2" } });
      }
      if (String(input).includes("/history-imports/runs")) return Response.json({ items: [wire] });
      return ticket(input, init);
    });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(
      view === "personal"
        ? () => useHistoryImportRun("run").data
        : () => useAdminHistoryImportRuns().data?.[0],
      { wrapper },
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(result.current).toMatchObject({
      status,
      terminal: status === "completed",
      cancelable: status === "running",
      fetched: 50,
      retryAfterMs: 2000,
    });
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

  it("keeps completion before the start response identifies a new run", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    await renderProvider(client);
    const { result } = renderHook(() => useCreateHistoryImportRun(), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    });
    const key = [...historyImportKeys.run("new"), adminImportScope()];
    const run = { id: "new", user_id: 1, profile_id: "primary" };
    const location = "/api/v2/history-imports/runs/new";
    vi.mocked(fetch).mockImplementationOnce(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "history_import",
        event: "history_import.completed",
        data: { ...run, status: "completed", fetched: 50 },
      });
      expect(client.getQueryData(key)).toBeUndefined();
      return Response.json(
        { ...run, user_id: "1", status: "queued", fetched: 0, terminal: false },
        { status: 202, headers: { Location: location } },
      );
    });
    await act(async () => {
      await result.current.mutateAsync({ profile_id: "primary", source: "plex" });
    });
    expect(client.getQueryData(key)).toMatchObject({
      status: "completed",
      terminal: true,
      fetched: 50,
      location,
    });
  });

  it("still polls the personal monitor while stale progress keeps arriving", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient({ defaultOptions: { queries: { staleTime: 120000 } } });
    const run = {
      id: "run",
      user_id: 1,
      profile_id: "primary",
      status: "running",
      fetched: 50,
      terminal: false,
      retryAfterMs: 2000,
    };
    const key = [...historyImportKeys.run("run"), adminImportScope()];
    client.setQueryData(key, run);
    await renderProvider(client);
    const ticket = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (input, init) =>
      String(input).endsWith("/runs/run")
        ? Response.json({ ...run, user_id: "1", status: "completed", terminal: true })
        : ticket(input, init),
    );
    renderHook(() => useHistoryImportRun("run"), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    });
    await act(async () => {
      for (const fetched of [20, 30, 40]) {
        await vi.advanceTimersByTimeAsync(600);
        FakeWebSocket.instances[0]!.emitMessage({
          type: "event",
          channel: "history_import",
          event: "history_import.updated",
          data: { ...run, fetched },
        });
      }
      await vi.advanceTimersByTimeAsync(201);
    });
    expect(client.getQueryData(key)).toMatchObject({ status: "completed" });
  });

  it("polls a sibling import even while progress events keep arriving", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    const scope = adminImportScope();
    const run = {
      id: "run",
      user_id: 2,
      profile_id: "child",
      status: "running",
      terminal: false,
      fetched: 25,
      retryAfterMs: 2000,
    };
    const sibling = { ...run, id: "sibling" };
    client.setQueryData([...adminKeys.historyImportAdminRun(run.id), scope], run);
    client.setQueryData([...adminKeys.historyImportAdminRuns({}), scope], {
      pages: [{ items: [run, sibling] }],
      pageParams: [undefined],
    });
    function Runs() {
      const { data } = useAdminHistoryImportRuns();
      return (
        <div>
          {data?.[0]?.fetched} {data?.[1]?.status}
        </div>
      );
    }
    const { view } = await renderProvider(client, <Runs />);
    const ticket = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (input, init) =>
      String(input).includes("/admin/history-imports/runs")
        ? Response.json({
            items: [
              { ...run, fetched: 28, terminal: true, status: "completed" },
              { ...sibling, terminal: true, status: "cancelled" },
            ],
          })
        : ticket(input, init),
    );
    for (const fetched of [26, 27, 28]) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(800);
        FakeWebSocket.instances[0]!.emitMessage({
          type: "event",
          channel: "history_import",
          event: "history_import.updated",
          data: { ...run, fetched },
        });
        await vi.advanceTimersByTimeAsync(1);
      });
      expect(view.container.textContent).toBe(fetched + " running");
    }
    await act(async () => {
      await vi.advanceTimersByTimeAsync(500);
    });
    expect(view.container.textContent).toBe("28 cancelled");
  });

  it("updates matching admin import rows and detail without losing monitor metadata", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    const scope = adminImportScope();
    const detail = [...adminKeys.historyImportAdminRun("run"), scope];
    const list = adminKeys.historyImportAdminRuns({ source_id: 1 });
    const run = {
      id: "run",
      user_id: 2,
      profile_id: "child",
      status: "running",
      fetched: 25,
      terminal: false,
      cancelable: true,
      played_since: "2026-01-01",
      retryAfterMs: 2000,
    };
    const pages = { pages: [{ items: [] }, { items: [run] }], pageParams: [undefined, "next"] };
    client.setQueryData(detail, run);
    client.setQueryData([...list, scope], pages);
    client.setQueryData([...list, "other"], pages);
    const { result } = renderHook(() => useAdminHistoryImportRuns(1), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    });
    await renderProvider(client);
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "history_import",
        event: "history_import.cancelled",
        data: {
          id: "run",
          user_id: 2,
          profile_id: "child",
          status: "cancelled",
          fetched: 50,
          error_message: "cancelled",
        },
      });
    });
    const updated = {
      ...run,
      status: "cancelled",
      fetched: 50,
      terminal: true,
      cancelable: false,
      warnings: [],
      unmatched_samples: [],
    };
    expect(client.getQueryData(detail)).toEqual(updated);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(result.current.data).toEqual([updated]);
    expect(client.getQueryData([...list, "other"])).toEqual(pages);
  });

  it("preserves an admin requeue and cancellation capability on late running events", async () => {
    setProfileId("primary");
    mockState.profile = { id: "primary", has_pin: false };
    const client = new QueryClient();
    const key = [...adminKeys.historyImportAdminRun("run"), adminImportScope()];
    const run = {
      id: "run",
      user_id: 2,
      profile_id: "child",
      started_at: "2026-01-01T00:00:00Z",
      fetched: 25,
      terminal: false,
      cancelable: true,
    };
    await renderProvider(client);
    for (const status of ["queued", "canceling"]) {
      client.setQueryData(key, { ...run, status });
      await act(async () => {
        FakeWebSocket.instances[0]!.emitMessage({
          type: "event",
          channel: "history_import",
          event: "history_import.updated",
          data: { ...run, status: "running" },
        });
      });
      expect.soft(client.getQueryData(key)).toMatchObject({ status, cancelable: true });
    }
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

  // A bulk import sends an event per run change. The admin page's runs list
  // reads each active run, so a burst costs one read now and one catch-up.
  // A list already polling its active runs is left to that poll, and the
  // mappings list, which holds no run state, isn't read again (#5261).
  it("coalesces history import run events and leaves polling and mappings lists alone", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const runs = vi.fn(async () => ({ pages: [], pageParams: [] }));
    const userRuns = vi.fn(async () => []);
    const pollingRuns = vi.fn(async () => ({
      pages: [{ items: [{ id: "run-9", terminal: false }] }],
      pageParams: [undefined],
    }));
    const mappings = vi.fn(async () => []);
    mockState.profile = { id: "profile-1", has_pin: false };

    await renderProvider(
      queryClient,
      <>
        <Observe
          queryKey={[...adminKeys.historyImportAdminRuns({ source_id: 1 }), "scope"]}
          queryFn={runs}
        />
        <Observe
          queryKey={[...adminKeys.historyImportAdminRuns({ source_id: 2 }), "scope"]}
          queryFn={pollingRuns}
        />
        <Observe queryKey={[...historyImportKeys.runs(), "scope"]} queryFn={userRuns} />
        <Observe queryKey={[...adminKeys.historyImportMappings(1), "scope"]} queryFn={mappings} />
      </>,
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(runs).toHaveBeenCalledTimes(1);
    expect(userRuns).toHaveBeenCalledTimes(1);
    expect(pollingRuns).toHaveBeenCalledTimes(1);
    expect(mappings).toHaveBeenCalledTimes(1);

    await act(async () => {
      for (let index = 0; index < 50; index++) {
        FakeWebSocket.instances[0]?.emitMessage({
          type: "event",
          channel: "history_import",
          event: "history_import.updated",
          data: { id: `run-${index % 5}`, status: "running" },
        });
      }
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6_000);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6_000);
    });

    // The first load, one read for the burst and one catch-up.
    expect(runs).toHaveBeenCalledTimes(3);
    expect(userRuns).toHaveBeenCalledTimes(3);
    expect(pollingRuns).toHaveBeenCalledTimes(1);
    expect(mappings).toHaveBeenCalledTimes(1);
  });

  // An event that lands while a polling runs list is mid-read is caught up
  // after that read, so a run that finished still shows if the read fails
  // and the list stops polling.
  it("catches up a polling history import runs list whose read fails during an event", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const pollingKey = [...adminKeys.historyImportAdminRuns({ source_id: 2 }), "scope"];
    let failRead: (error: Error) => void = () => {};
    const pollingRuns = vi
      .fn()
      .mockResolvedValueOnce({
        pages: [{ items: [{ id: "run-9", terminal: false }] }],
        pageParams: [undefined],
      })
      .mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            failRead = reject;
          }),
      )
      .mockResolvedValue({
        pages: [{ items: [{ id: "run-9", terminal: true }] }],
        pageParams: [undefined],
      });
    mockState.profile = { id: "profile-1", has_pin: false };

    await renderProvider(queryClient, <Observe queryKey={pollingKey} queryFn={pollingRuns} />);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(pollingRuns).toHaveBeenCalledTimes(1);

    await act(async () => {
      void queryClient.refetchQueries({ queryKey: pollingKey });
      await vi.advanceTimersByTimeAsync(0);
      FakeWebSocket.instances[0]?.emitMessage({
        type: "event",
        channel: "history_import",
        event: "history_import.completed",
        data: { id: "run-9", status: "completed" },
      });
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(pollingRuns).toHaveBeenCalledTimes(2);

    await act(async () => {
      failRead(new Error("refused"));
      await vi.advanceTimersByTimeAsync(6_000);
    });
    expect(pollingRuns).toHaveBeenCalledTimes(3);
  });

  it("refetches request state once per burst of request notifications, for any profile", async () => {
    const queryClient = new QueryClient();
    const refreshed = [
      requestKeys.mine({ status: "all", outcome: "all", limit: 100, offset: 0 }),
      requestKeys.detail("movie", 1),
      requestKeys.discovery(),
      requestKeys.discoverySection("trending_movies"),
      requestKeys.discoverBrowse("genre", "drama", "movie", "popularity"),
      requestKeys.search("all", "dune", 1, "profile-1"),
      requestKeys.seasonState("series-1", "season-2"),
    ];
    const untouched = [requestKeys.status(), requestKeys.discoverStudios()];
    for (const key of [...refreshed, ...untouched]) queryClient.setQueryData(key, {});
    const invalidations = invalidationCounter(queryClient);
    mockState.profile = { id: "profile-1", has_pin: false };

    await renderProvider(queryClient);
    const emit = (type: string, profileID: string, index = 0) =>
      FakeWebSocket.instances[0]?.emitMessage({
        type: "event",
        channel: "notifications",
        event: "notification.created",
        data: { id: `${type}-${index}`, type, profile_id: profileID, created_at: "" },
      });

    await act(async () => {
      emit("episode.available", "profile-1");
    });
    for (const key of refreshed) expect(invalidations(key)).toBe(0);

    // A burst includes approved and fulfilled requests for both profiles.
    await act(async () => {
      for (let index = 0; index < 4; index++) {
        emit(
          index % 3 === 0 ? "request.approved" : "request.fulfilled",
          index % 2 ? "profile-2" : "profile-1",
          index,
        );
      }
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6_000);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6_000);
    });

    // One refetch right away and one catch-up for the rest of the burst.
    for (const key of refreshed) {
      expect(invalidations(key)).toBeGreaterThanOrEqual(1);
      expect(invalidations(key)).toBeLessThanOrEqual(2);
    }
    for (const key of untouched) expect(invalidations(key)).toBe(0);
    expect(invalidations(requestKeys.all)).toBe(0);
  });

  it("refetches request state when a reconnect snapshot holds request notifications", async () => {
    const queryClient = new QueryClient();
    const mine = requestKeys.mine({ status: "all", outcome: "all", limit: 100, offset: 0 });
    const search = requestKeys.search("all", "dune", 1, "profile-1");
    const season = requestKeys.seasonState("series-1", "season-2");
    for (const key of [mine, search, season]) queryClient.setQueryData(key, {});
    const invalidations = invalidationCounter(queryClient);
    mockState.profile = { id: "profile-1", has_pin: false };

    await renderProvider(queryClient);
    const snapshot = (types: string[]) =>
      FakeWebSocket.instances[0]?.emitMessage({
        type: "snapshot",
        channel: "notifications",
        data: types.map((type, index) => ({
          id: `${type}-${index}`,
          type,
          profile_id: "profile-1",
          created_at: "",
        })),
      });

    await act(async () => {
      snapshot(["episode.available"]);
    });
    expect(invalidations(mine)).toBe(0);
    expect(invalidations(search)).toBe(0);

    await act(async () => {
      snapshot(["episode.available", "request.approved"]);
    });
    expect(invalidations(mine)).toBe(1);
    expect(invalidations(search)).toBe(1);
    expect(invalidations(season)).toBe(1);
  });

  it("invalidates a cached season request body when a catalog import completes", async () => {
    const queryClient = new QueryClient();
    await renderProvider(queryClient);
    const key = requestKeys.seasonState("series-1", "season-2");
    queryClient.setQueryData(key, { state: "requestable", request: { tmdb_id: 42 } });
    await act(async () => {
      FakeWebSocket.instances[0]!.emitMessage({
        type: "event",
        channel: "jobs",
        event: "job.completed",
        data: {
          id: "import",
          job_type: "catalog_import",
          status: "completed",
          requested_at: "2026-11-15T00:00:00Z",
        },
      });
    });
    expect(queryClient.getQueryState(key)?.isInvalidated).toBe(true);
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

    function ticketMints() {
      return vi
        .mocked(fetch)
        .mock.calls.filter(([url]) => String(url).endsWith("/api/v2/events/ws-ticket")).length;
    }

    it("keeps the socket and skips the catch-up across a short tab switch", async () => {
      const { refetchQueries, show } = await mount();
      const socket = FakeWebSocket.instances[0]!;

      await show(false);
      await act(async () => {
        vi.advanceTimersByTime(HIDDEN_EVENTS_SOCKET_GRACE_MS - 1);
      });
      expect(socket.readyState).not.toBe(FakeWebSocket.CLOSED);

      await show(true);
      expect(FakeWebSocket.instances).toHaveLength(1);
      expect(ticketMints()).toBe(1);
      expect(refetchQueries).not.toHaveBeenCalled();
      expect(mockState.refreshAccount).not.toHaveBeenCalled();
    });

    it("applies frames and subscribes while the tab is briefly hidden", async () => {
      const queryClient = new QueryClient();
      const detailKey = catalogKeys.itemDetail("movie-1");
      queryClient.setQueryData(detailKey, { content_id: "movie-1", type: "movie" });
      const { show } = await mount(queryClient);
      const socket = FakeWebSocket.instances[0]!;
      socket.readyState = FakeWebSocket.OPEN;
      const send = vi.spyOn(socket, "send");

      await show(false);
      await act(async () => {
        socket.emitMessage({ type: "hello" });
        socket.emitMessage({
          type: "event",
          channel: "user_state",
          event: "favorite.updated",
          data: { content_id: "movie-1", change: "favorite", is_favorite: true },
        });
      });

      expect(send).toHaveBeenCalledWith(expect.stringContaining('"type":"subscribe"'));
      expect(queryClient.getQueryData(detailKey)).toMatchObject({
        user_state: { is_favorite: true },
      });
    });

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

    it.each([
      ["the hide closed the socket", "grace"],
      ["a suspended page replaces the socket", "suspended"],
      ["the socket dropped and waits to reconnect", "dropped"],
    ])(
      "drops a person's missing lists on return and again at the reconnect when %s",
      async (_, gap) => {
        // An access change missed meanwhile can change a person's missing list.
        // The return drops it even if the socket never comes back; until one is
        // up, a change can still go unannounced, so the reconnect's hello drops
        // it again.
        const queryClient = new QueryClient();
        const missingKey = requestKeys.personMissing("7", "movie");
        queryClient.setQueryData(missingKey, { pages: [], pageParams: [] });
        const { show } = await mount(queryClient);
        await act(async () => {
          FakeWebSocket.instances[0]!.emitMessage({ type: "hello" });
        });

        await show(false);
        if (gap === "suspended") {
          vi.setSystemTime(Date.now() + HIDDEN_EVENTS_SOCKET_GRACE_MS);
        } else if (gap === "grace") {
          await act(async () => {
            vi.advanceTimersByTime(HIDDEN_EVENTS_SOCKET_GRACE_MS);
          });
        } else {
          await act(async () => {
            FakeWebSocket.instances[0]!.emitClose();
          });
        }
        await show(true);
        await vi.waitFor(() => expect(queryClient.getQueryData(missingKey)).toBeUndefined());

        queryClient.setQueryData(missingKey, { pages: [], pageParams: [] });
        await act(async () => {
          vi.advanceTimersByTime(10_000);
        });
        await act(async () => {
          FakeWebSocket.instances.at(-1)!.emitMessage({ type: "hello" });
        });
        await vi.waitFor(() => expect(queryClient.getQueryData(missingKey)).toBeUndefined());
      },
    );

    it("drops a person's missing lists only once when the socket came back during a short hide", async () => {
      const queryClient = new QueryClient();
      const missingKey = requestKeys.personMissing("7", "movie");
      queryClient.setQueryData(missingKey, { pages: [], pageParams: [] });
      const { show } = await mount(queryClient);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitMessage({ type: "hello" });
      });
      await show(false);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
        vi.advanceTimersByTime(1_000);
      });
      await act(async () => {
        FakeWebSocket.instances[1]!.emitMessage({ type: "hello" });
      });
      await vi.waitFor(() => expect(queryClient.getQueryData(missingKey)).toBeUndefined());

      queryClient.setQueryData(missingKey, { pages: [], pageParams: [] });
      await show(true);
      await act(async () => {
        for (let i = 0; i < 10; i++) await Promise.resolve();
      });
      expect(queryClient.getQueryData(missingKey)).toBeDefined();
    });

    it("drops a person's missing lists on a short return while the ticket mint fails", async () => {
      // No socket came up, so an access change made meanwhile sent no event.
      const ticket = vi.mocked(fetch).getMockImplementation()!;
      vi.mocked(fetch).mockImplementation(async (input, init) =>
        String(input).endsWith("/api/v2/events/ws-ticket")
          ? new Response("bad gateway", { status: 502 })
          : ticket(input, init),
      );
      const queryClient = new QueryClient();
      const missingKey = requestKeys.personMissing("7", "movie");
      queryClient.setQueryData(missingKey, { pages: [], pageParams: [] });
      const { show } = await mount(queryClient);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(queryClient.getQueryData(missingKey)).toBeDefined();

      await show(false);
      await show(true);
      await vi.waitFor(() => expect(queryClient.getQueryData(missingKey)).toBeUndefined());
    });

    it("drops a person's missing lists when a socket that lived through a hide drops later", async () => {
      // A resumed phone browser can report the dead socket only after the
      // page is visible again; no socket comes back to announce a change.
      const queryClient = new QueryClient();
      const missingKey = requestKeys.personMissing("7", "movie");
      queryClient.setQueryData(missingKey, { pages: [], pageParams: [] });
      const { show } = await mount(queryClient);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitMessage({ type: "hello" });
      });
      await show(false);
      await show(true);
      expect(queryClient.getQueryData(missingKey)).toBeDefined();

      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
      });
      await vi.waitFor(() => expect(queryClient.getQueryData(missingKey)).toBeUndefined());
    });

    it("catches up after a long suspension even when the grace timer never ran", async () => {
      const { refetchQueries, show } = await mount();

      await show(false);
      // A suspended page's clock moves on while its timers do not.
      vi.setSystemTime(Date.now() + 2 * HIDDEN_EVENTS_SOCKET_GRACE_MS);
      await show(true);

      // The old socket may have died without a close event, so it is replaced.
      expect(FakeWebSocket.instances).toHaveLength(2);
      expect(FakeWebSocket.instances[0]!.readyState).toBe(FakeWebSocket.CLOSED);
      expect(ticketMints()).toBe(2);
      expect(refetchQueries).toHaveBeenCalledTimes(1);
      expect(refetchQueries).toHaveBeenCalledWith(catchUp);
      expect(mockState.refreshAccount).toHaveBeenCalledTimes(1);
    });

    it("closes the socket at once when the page is frozen and catches up on resume", async () => {
      const { refetchQueries, show } = await mount();
      const socket = FakeWebSocket.instances[0]!;

      await show(false, true);
      expect(socket.readyState).toBe(FakeWebSocket.CLOSED);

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

    it("catches up at once when a socket that lived through a hide drops later", async () => {
      const { refetchQueries, show } = await mount();

      await show(false);
      await show(true);
      expect(refetchQueries).not.toHaveBeenCalled();

      // A resumed phone browser can learn only now that its socket died.
      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
      });
      expect(refetchQueries).toHaveBeenCalledTimes(1);
      expect(refetchQueries).toHaveBeenCalledWith(catchUp);
      expect(mockState.refreshAccount).toHaveBeenCalledTimes(1);
    });

    it("catches up on the next return after the socket dropped while visible", async () => {
      const { refetchQueries, rerender, show } = await mount();

      // A visible page reconnects without a catch-up, as before.
      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
      });
      expect(refetchQueries).not.toHaveBeenCalled();

      // A quick switch before the reconnect lands catches up what it lost.
      await show(false);
      await show(true);
      expect(refetchQueries).toHaveBeenCalledTimes(1);
      expect(refetchQueries).toHaveBeenCalledWith(catchUp);

      // Once caught up, the next quick switch costs nothing.
      await act(async () => {
        vi.advanceTimersByTime(1_000);
        setPage({ visible: false });
        rerender();
      });
      await show(true);
      expect(refetchQueries).toHaveBeenCalledTimes(1);
    });

    it("drops a person's missing lists once a dropped socket reconnects while visible", async () => {
      // An access change made during the drop sends no event; the missing
      // lists answer for the profile's rating limit, so they load afresh.
      const client = new QueryClient();
      const missingKey = requestKeys.personMissing("7", undefined);
      client.setQueryData(missingKey, { pages: [], pageParams: [] });
      // Whether the profile may use the list (its request block) is shown
      // too, and is read again.
      const capability = vi.fn(async () => ({ allowed: false }));
      const capabilityObserver = new QueryObserver(client, {
        queryKey: requestKeys.personMissingCapability(),
        queryFn: capability,
        staleTime: Infinity,
      });
      const unsubscribe = capabilityObserver.subscribe(() => undefined);
      onTestFinished(unsubscribe);
      // So is whether requests are on, which decides what its cards offer.
      const status = vi.fn(async () => ({ requests_enabled: true }));
      const statusObserver = new QueryObserver(client, {
        queryKey: requestKeys.status(),
        queryFn: status,
        staleTime: Infinity,
      });
      onTestFinished(statusObserver.subscribe(() => undefined));
      const { refetchQueries } = await mount(client);
      refetchQueries.mockRestore();
      await vi.waitFor(() => expect(capability).toHaveBeenCalledTimes(1));
      await act(async () => {
        FakeWebSocket.instances[0]!.emitMessage({ type: "hello" });
      });
      expect(client.getQueryData(missingKey)).toBeDefined();
      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
        vi.advanceTimersByTime(1_000);
      });
      expect(client.getQueryData(missingKey)).toBeDefined();

      await act(async () => {
        FakeWebSocket.instances[1]!.emitMessage({ type: "hello" });
      });
      await vi.waitFor(() => expect(client.getQueryData(missingKey)).toBeUndefined());
      expect(capability).toHaveBeenCalledTimes(2);
      expect(status).toHaveBeenCalledTimes(2);
    });

    const hello = (index: number) => () =>
      FakeWebSocket.instances[index]!.emitMessage({ type: "hello" });
    const drop = (index: number) => () => {
      FakeWebSocket.instances[index]!.emitClose();
      vi.advanceTimersByTime(10_000);
    };
    const accessChange = (index: number) => () => {
      FakeWebSocket.instances[index]!.emitClose(EVENTS_ACCESS_CHANGED_CLOSE_CODE);
      vi.advanceTimersByTime(0);
    };
    it.each([
      ["the first connection failed", [drop(0)], 1, true],
      ["an access change's reconnect failed", [hello(0), accessChange(0), drop(1)], 2, true],
      // A second change before the reconnect sends no event either.
      ["an access change's reconnect succeeds", [hello(0), accessChange(0)], 1, true],
    ])(
      "reads a person page's request-block check again at the hello after %s",
      async (_, steps, last, rereads) => {
        // An access change made while no socket was up sends no event.
        const client = new QueryClient();
        const capability = vi.fn(async () => ({ allowed: true }));
        const observer = new QueryObserver(client, {
          queryKey: requestKeys.personMissingCapability(),
          queryFn: capability,
          staleTime: Infinity,
        });
        onTestFinished(observer.subscribe(() => undefined));
        const { refetchQueries } = await mount(client);
        refetchQueries.mockRestore();
        await vi.waitFor(() => expect(capability).toHaveBeenCalledTimes(1));
        const settle = () =>
          act(async () => {
            for (let i = 0; i < 10; i++) await Promise.resolve();
          });
        for (const step of steps) {
          await act(async () => step());
          await settle();
        }
        const before = capability.mock.calls.length;

        await act(async () => hello(last)());
        await settle();
        expect(capability.mock.calls.length - before).toBe(rereads ? 1 : 0);
      },
    );

    it("refreshes cached Home rows once after resubscribing while visible", async () => {
      setProfileId("profile-1");
      mockState.profile = { id: "profile-1", has_pin: false };
      const client = new QueryClient();
      const row = sectionKeys.homeItems("continue-watching");
      client.setQueryData(row, { items: [] });
      const { refetchQueries, show } = await mount(client);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
        vi.advanceTimersByTime(1_000);
      });
      expect(FakeWebSocket.instances).toHaveLength(2);
      const reconnect = FakeWebSocket.instances[1]!;
      await act(async () => {
        reconnect.emitMessage({ type: "subscribed", channels: ["catalog"] });
      });
      expect(client.getQueryState(row)?.isInvalidated).toBe(false);
      await act(async () => {
        reconnect.emitMessage({ type: "subscribed", channels: ["user_state"] });
        reconnect.emitMessage({ type: "subscribed", channels: ["user_state", "catalog"] });
      });
      expect(client.getQueryState(row)?.isInvalidated).toBe(true);
      expect(client.getQueryData(mediaSurfaceKeys.refreshSignal())).toBe(1);
      expect(refetchQueries).not.toHaveBeenCalledWith(catchUp);
      await show(false);
      await show(true);
      expect(refetchQueries).toHaveBeenCalledWith(catchUp);
    });

    it("revalidates Home on return even when the socket is still disconnected", async () => {
      setProfileId("profile-1");
      mockState.profile = { id: "profile-1", has_pin: false };
      const client = new QueryClient();
      const { show } = await mount(client);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitMessage({ type: "subscribed", channels: ["user_state"] });
      });
      expect(client.getQueryData(mediaSurfaceKeys.refreshSignal())).toBeUndefined();

      const row = sectionKeys.homeItems("next-up");
      client.setQueryData(row, { items: [] });
      await show(false);
      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
      });
      await show(true);
      expect(client.getQueryState(row)?.isInvalidated).toBe(true);
      expect(client.getQueryData(mediaSurfaceKeys.refreshSignal())).toBe(1);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(1_000);
      });
      await act(async () => {
        FakeWebSocket.instances[1]!.emitMessage({ type: "subscribed", channels: ["user_state"] });
      });
      // The return read could not see any stop after it while disconnected.
      expect(client.getQueryData(mediaSurfaceKeys.refreshSignal())).toBe(2);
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

    it("replaces mounted For You rows when the access stream opens", async () => {
      const client = new QueryClient();
      const key = [...recKeys.discover(), "family"];
      client.setQueryData(key, "old");
      const load = vi.fn(async () => "new");
      await renderProvider(client, <Observe queryKey={key} queryFn={load} />);
      await act(async () => FakeWebSocket.instances[0]!.onopen?.());
      expect(client.getQueryData(key)).toBe("new");
    });

    it("shares the pending For You refresh with the immediate access reconnect", async () => {
      const client = new QueryClient();
      const key = [...recKeys.discover(), "family"];
      client.setQueryData(key, "old");
      const load = vi.fn(() => new Promise<never>(() => undefined));
      await renderProvider(client, <Observe queryKey={key} queryFn={load} />);
      const socket = FakeWebSocket.instances[0]!;
      await act(async () => {
        socket.emitMessage({ type: "access_changed" });
        socket.emitClose(EVENTS_ACCESS_CHANGED_CLOSE_CODE);
      });
      expect(client.getQueryData(key)).toBeUndefined();
      expect(load).toHaveBeenCalledTimes(1);
      await act(async () => {
        vi.advanceTimersByTime(0);
      });
      await act(async () => FakeWebSocket.instances[1]!.onopen?.());
      expect(load).toHaveBeenCalledTimes(1);
      client.clear();
    });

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

    it("drops offscreen picker cards across a socket gap and keeps the usual backoff", async () => {
      // No jitter taken off: the first reconnect waits the whole second.
      const random = vi.spyOn(Math, "random").mockReturnValue(0);
      onTestFinished(() => random.mockRestore());
      const queryClient = await renderWithAccessData();
      const picker = tasteSeedItemsKey(captureProfileRequestContext());
      queryClient.setQueryData(picker, { pages: ["before the drop"] });

      await act(async () => {
        FakeWebSocket.instances[0]!.emitClose();
      });
      expect(queryClient.getQueryData(picker)).toBeUndefined();
      expect(invalidated(queryClient)).toEqual([false, false, false, false]);
      expect(mockState.refreshAccount).not.toHaveBeenCalled();

      await act(async () => {
        vi.advanceTimersByTime(999);
      });
      expect(FakeWebSocket.instances).toHaveLength(1);
      await act(async () => {
        vi.advanceTimersByTime(1);
      });
      expect(FakeWebSocket.instances).toHaveLength(2);
      queryClient.setQueryData(picker, { pages: ["during the gap"] });
      await act(async () => FakeWebSocket.instances[1]!.onopen?.());
      expect(queryClient.getQueryData(picker)).toBeUndefined();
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

  describe("context split", () => {
    it("observes current connectionState in awaitAdminJob without changing its identity", async () => {
      setProfileId("profile-1");
      mockState.profile = { id: "profile-1", has_pin: false, is_primary: true } as never;

      const ticket = vi.mocked(fetch).getMockImplementation()!;
      const polledJobIds: string[] = [];
      vi.mocked(fetch).mockImplementation(async (input, init) => {
        const match = String(input).match(/\/api\/v2\/admin\/jobs\/([^/?]+)$/);
        if (!match) return ticket(input, init);
        polledJobIds.push(match[1]!);
        return new Response(
          JSON.stringify({
            id: match[1]!,
            kind: "item_refresh",
            state: "succeeded",
            created_at: "2026-11-15T00:00:00Z",
          }),
          { headers: { "Content-Type": "application/json" } },
        );
      });

      const queryClient = new QueryClient();
      const onActionsRender = vi.fn<(actions: RealtimeEventsActionsContextValue) => void>();

      function ActionsConsumer({
        onRender,
      }: {
        onRender: (actions: RealtimeEventsActionsContextValue) => void;
      }) {
        onRender(useRealtimeEventsActions());
        return null;
      }

      await renderProvider(queryClient, <ActionsConsumer onRender={onActionsRender} />);
      expect(onActionsRender).toHaveBeenCalledTimes(1);
      const stableAwaitAdminJob = onActionsRender.mock.calls[0]![0].awaitAdminJob;

      // Transition to live: awaitAdminJob waits for the WebSocket event instead of polling.
      const socket = FakeWebSocket.instances[0]!;
      await act(async () => {
        socket.readyState = FakeWebSocket.OPEN;
        socket.onopen?.();
      });
      expect(onActionsRender).toHaveBeenCalledTimes(1);

      const liveJobPromise = stableAwaitAdminJob("job-live");
      await act(async () => {
        socket.emitMessage({
          type: "event",
          channel: "jobs",
          event: "job.completed",
          data: {
            id: "job-live",
            job_type: "item_refresh",
            status: "completed",
            requested_at: "2026-11-15T00:00:00Z",
          },
        });
      });
      await expect(liveJobPromise).resolves.toMatchObject({
        id: "job-live",
        status: "completed",
      });
      expect(polledJobIds).toEqual([]);

      // Transition to disconnected: the same awaitAdminJob reference falls back to polling.
      await act(async () => {
        socket.emitClose();
      });
      expect(onActionsRender).toHaveBeenCalledTimes(1);

      const offlineJobPromise = stableAwaitAdminJob("job-offline");
      await act(async () => {
        await vi.advanceTimersByTimeAsync(100);
      });
      await expect(offlineJobPromise).resolves.toMatchObject({
        id: "job-offline",
        status: "completed",
      });
      expect(polledJobIds).toEqual(["job-offline"]);
    });
  });
});
