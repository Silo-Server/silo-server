import {
  onlineManager,
  QueryClient,
  QueryClientProvider,
  QueryObserver,
} from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import getCatalogFiltersOk from "../../../../contracts/api/v2/fixtures/get_catalog_filters_ok.json";
import { setProfileId } from "@/api/client";
import { createEmptyQueryDefinition } from "@/api/types";
import type { V2Body } from "@/api/v2/request";
import type { CatalogSearchState } from "@/pages/catalogSearchParams";
import { installPolicyStorageMocks, jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import { createCatalogSearchState, useCatalogFilters, useCatalogWindow } from "./catalog";
import { invalidateMediaSurfaceQueries } from "./mediaSurfaceRefresh";

type CatalogQueryBody = V2Body<"POST /api/v2/catalog/query">;
interface RequestRecord {
  body: CatalogQueryBody;
  signal: AbortSignal | null | undefined;
}

function catalogTransport() {
  const requests: RequestRecord[] = [];
  const generations = new Map<string, number>();
  function reply(body: CatalogQueryBody, sectionPaging?: string) {
    const scope = JSON.stringify([
      body.q,
      body.library_id,
      body.type,
      body.groups,
      body.sort,
      body.order,
    ]);
    const generation = (generations.get(scope) ?? 0) + 1;
    if (!body.cursor) generations.set(scope, generation);
    const root = body.cursor?.replace(/^next:\d+:/, "") ?? `root:${scope}:${generation}`;
    const offset = body.seek ?? Number(body.cursor?.match(/^next:(\d+):/)?.[1] ?? 0);
    const limit = body.limit ?? 2;
    return jsonResponse({
      window_cursor: root,
      section_paging: sectionPaging,
      items: Array.from({ length: limit }, (_, index) => ({
        content_id: `item-${offset + index}`,
        title: `${body.q ?? "Item"} ${offset + index}`,
        type: "movie",
        status: "matched",
        genres: [],
      })),
      total: 0,
      total_exact: false,
      page: { has_more: true, next_cursor: `next:${offset + limit}:${root}` },
    });
  }
  const fetchMock = vi.fn<typeof fetch>(async (_url, options) => {
    const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
    requests.push({ body, signal: options?.signal });
    return reply(body);
  });
  vi.stubGlobal("fetch", fetchMock);
  return { requests, fetchMock, reply };
}

function titleOrderedLibrary(): CatalogSearchState {
  return createCatalogSearchState("query", {
    library_id: 7,
    query_definition: { ...createEmptyQueryDefinition(), sort: { field: "title", order: "asc" } },
  });
}

describe("catalog window cursor paging", () => {
  const clients: QueryClient[] = [];
  function makeClient() {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(queryClient);
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    return { queryClient, wrapper };
  }

  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => {
    cleanup();
    clients.splice(0).forEach((client) => client.clear());
    vi.unstubAllGlobals();
  });

  it("reports a first page paused offline, then loads it on reconnect", async () => {
    const { requests } = catalogTransport();
    const { wrapper } = makeClient();
    onlineManager.setOnline(false);
    try {
      const state = createCatalogSearchState("query", { q: "star" });
      const { result } = renderHook(
        () => useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange: [0, 1] }),
        { wrapper },
      );
      await waitFor(() => expect(result.current.isPaused).toBe(true));
      expect(result.current.isLoading).toBe(false);
      expect(result.current.isError).toBe(false);
      expect(requests).toHaveLength(0);

      act(() => onlineManager.setOnline(true));
      await waitFor(() => expect(result.current.data.pages.get(0)).toHaveLength(2));
      expect(result.current.isPaused).toBe(false);
    } finally {
      onlineManager.setOnline(true);
    }
  });

  // In title order a later page waits for the page before it. When that page
  // pauses offline mid-retry, nothing is loading until reconnect, so a retry
  // must not look busy.
  it("doesn't report a page waiting on a paused page as fetching", async () => {
    const { fetchMock, reply } = catalogTransport();
    let failHeldPage: (() => void) | undefined;
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      if (body.cursor?.startsWith("next:2:") && !failHeldPage) {
        await new Promise<void>((resolve) => (failHeldPage = resolve));
        throw new TypeError("disconnected");
      }
      return reply(body);
    });
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: 1, retryDelay: 0 } },
    });
    clients.push(queryClient);
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(
      () =>
        useCatalogWindow(titleOrderedLibrary(), {
          limit: 2,
          includeTotal: false,
          visibleRange: [2, 3],
        }),
      { wrapper },
    );
    await waitFor(() => expect(failHeldPage).toBeDefined());
    onlineManager.setOnline(false);
    try {
      act(() => failHeldPage?.());
      await waitFor(() => expect(result.current.isPagePaused).toBe(true));
      expect(result.current.isFetching).toBe(false);
    } finally {
      onlineManager.setOnline(true);
    }
  });

  it("keeps loaded titles while the visible next page waits for reconnect", async () => {
    const { requests } = catalogTransport();
    const { wrapper } = makeClient();
    const state = createCatalogSearchState("query", { q: "star" });
    const { result, rerender } = renderHook(
      ({ start }) =>
        useCatalogWindow(state, {
          limit: 2,
          includeTotal: false,
          visibleRange: [start, start + 1],
        }),
      { wrapper, initialProps: { start: 0 } },
    );
    await waitFor(() => expect(result.current.data.pages.get(0)).toHaveLength(2));
    onlineManager.setOnline(false);
    try {
      rerender({ start: 2 });
      await waitFor(() => expect(result.current.isPagePaused).toBe(true));
      expect(result.current.data.pages.get(0)).toHaveLength(2);
      expect(requests).toHaveLength(1);
      act(() => onlineManager.setOnline(true));
      await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));
      expect(result.current.isPagePaused).toBe(false);
    } finally {
      onlineManager.setOnline(true);
    }
  });

  it("uses adjacent cached cursors and returns consecutive unique results", async () => {
    const { requests } = catalogTransport();
    const { wrapper } = makeClient();
    const state = createCatalogSearchState("query", { q: "star" });
    const { result, rerender } = renderHook(
      ({ visibleRange }) =>
        useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange }),
      { wrapper, initialProps: { visibleRange: [0, 1] as [number, number] } },
    );
    await waitFor(() => expect(result.current.data.pages.get(0)).toHaveLength(2));
    const ids = result.current.data.pages.get(0)!.map((item) => item.content_id);
    rerender({ visibleRange: [2, 3] });
    await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));
    ids.push(...result.current.data.pages.get(1)!.map((item) => item.content_id));
    rerender({ visibleRange: [4, 5] });
    await waitFor(() => expect(result.current.data.pages.get(2)).toHaveLength(2));
    ids.push(...result.current.data.pages.get(2)!.map((item) => item.content_id));

    expect(requests).toHaveLength(3);
    expect(requests[1]?.body.cursor).toMatch(/^next:2:/);
    expect(requests[2]?.body.cursor).toMatch(/^next:4:/);
    expect(requests.every(({ body }) => body.seek === undefined)).toBe(true);
    expect(ids).toEqual(Array.from({ length: 6 }, (_, index) => `item-${index}`));
    expect(new Set(ids).size).toBe(ids.length);
  });

  it("starts uncached distant windows in parallel and continues from the final loaded page", async () => {
    const { requests, fetchMock, reply } = catalogTransport();
    const pending: (() => void)[] = [];
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      requests.push({ body, signal: options?.signal });
      if (!body.seek) return reply(body);
      return new Promise((resolve) => pending.push(() => resolve(reply(body))));
    });
    const { wrapper } = makeClient();
    const state = createCatalogSearchState("query", { q: "star" });
    const { result, rerender } = renderHook(
      ({ visibleRange }) =>
        useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange }),
      { wrapper, initialProps: { visibleRange: [100, 105] as [number, number] } },
    );
    await waitFor(() => expect(pending).toHaveLength(3));
    expect(requests.slice(1).map(({ body }) => body.seek)).toEqual([100, 102, 104]);
    expect(requests.slice(1).every(({ body }) => body.cursor?.startsWith("root:"))).toBe(true);
    await act(async () => pending.forEach((finish) => finish()));
    await waitFor(() => expect(result.current.data.pages.get(52)).toHaveLength(2));
    expect(
      [50, 51, 52].flatMap((page) =>
        result.current.data.pages.get(page)!.map((item) => item.content_id),
      ),
    ).toEqual(["item-100", "item-101", "item-102", "item-103", "item-104", "item-105"]);

    rerender({ visibleRange: [106, 107] });
    await waitFor(() => expect(result.current.data.pages.get(53)).toHaveLength(2));
    expect(requests).toHaveLength(5);
    expect(requests[4]?.body.cursor).toMatch(/^next:106:/);
    expect(requests[4]?.body.seek).toBeUndefined();
  });

  it("seeks once for a distant title-ordered window and continues its later pages from cursors", async () => {
    const { requests, fetchMock, reply } = catalogTransport();
    const pending: (() => void)[] = [];
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      requests.push({ body, signal: options?.signal });
      if (!body.seek) return reply(body);
      return new Promise((resolve) => pending.push(() => resolve(reply(body))));
    });
    const { wrapper } = makeClient();
    const state = titleOrderedLibrary();
    const { result, rerender } = renderHook(
      ({ visibleRange }) =>
        useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange }),
      { wrapper, initialProps: { visibleRange: [100, 105] as [number, number] } },
    );
    await waitFor(() => expect(pending).toHaveLength(1));
    expect(requests.slice(1).map(({ body }) => body.seek)).toEqual([100]);
    expect(requests[1]?.body.cursor).toMatch(/^root:/);
    await act(async () => pending.shift()!());
    await waitFor(() => expect(result.current.data.pages.get(53)).toHaveLength(2));
    // Pages 51-53 continue from cursors; only the page above seeks.
    expect(
      requests
        .slice(2)
        .filter(({ body }) => body.seek === undefined)
        .map(({ body }) => body.cursor?.split(":")[1]),
    ).toEqual(["102", "104", "106"]);
    expect(
      requests
        .slice(2)
        .map(({ body }) => body.seek)
        .filter(Boolean),
    ).toEqual([98]);
    expect(
      [50, 51, 52].flatMap((page) =>
        result.current.data.pages.get(page)!.map((item) => item.content_id),
      ),
    ).toEqual(["item-100", "item-101", "item-102", "item-103", "item-104", "item-105"]);

    rerender({ visibleRange: [106, 107] });
    await waitFor(() => expect(result.current.data.pages.get(54)).toHaveLength(2));
    expect(requests.at(-1)?.body.cursor).toMatch(/^next:108:/);
    expect(requests.at(-1)?.body.seek).toBeUndefined();
  });

  it("loads the page above a jump after the first visible page", async () => {
    const { requests, fetchMock, reply } = catalogTransport();
    const pending: (() => void)[] = [];
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      requests.push({ body, signal: options?.signal });
      if (!body.seek) return reply(body);
      return new Promise((resolve) => pending.push(() => resolve(reply(body))));
    });
    const { wrapper } = makeClient();
    // A library browse keeps a buffer page on each side of the window.
    const state = titleOrderedLibrary();
    const { result } = renderHook(
      ({ visibleRange }) =>
        useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange }),
      { wrapper, initialProps: { visibleRange: [100, 101] as [number, number] } },
    );
    await waitFor(() => expect(pending).toHaveLength(1));
    expect(requests.slice(1).map(({ body }) => body.seek)).toEqual([100]);
    await act(async () => pending.shift()!());
    await waitFor(() => expect(pending).toHaveLength(1));
    expect(requests.slice(2).map(({ body }) => body.seek ?? body.cursor?.split(":")[1])).toEqual(
      expect.arrayContaining(["102", 98]),
    );
    await act(async () => pending.shift()!());
    await waitFor(() => expect(result.current.data.pages.get(49)).toHaveLength(2));
    expect(result.current.data.pages.get(51)?.map((item) => item.content_id)).toEqual([
      "item-102",
      "item-103",
    ]);
    expect(requests.filter(({ body }) => body.seek !== undefined)).toHaveLength(2);
  });

  it("seeks when the page before it fails", async () => {
    const { requests, fetchMock, reply } = catalogTransport();
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      requests.push({ body, signal: options?.signal });
      if (body.seek === 100) return jsonResponse({ title: "boom", status: 500 }, 500);
      return reply(body);
    });
    const { wrapper } = makeClient();
    const state = titleOrderedLibrary();
    const { result } = renderHook(
      ({ visibleRange }) =>
        useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange }),
      { wrapper, initialProps: { visibleRange: [100, 103] as [number, number] } },
    );
    await waitFor(() => expect(result.current.data.pages.get(51)).toHaveLength(2));
    expect(requests.find(({ body }) => body.seek === 102)).toBeDefined();
    expect(result.current.data.pages.get(50)).toBeUndefined();
  });

  it("seeks when the adjacent cached page has been invalidated", async () => {
    const { requests } = catalogTransport();
    const { wrapper, queryClient } = makeClient();
    const state = createCatalogSearchState("query", { q: "star" });
    const { result, rerender } = renderHook(
      ({ visibleRange }) =>
        useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange }),
      { wrapper, initialProps: { visibleRange: [2, 3] as [number, number] } },
    );
    await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));
    await queryClient.invalidateQueries({
      predicate: (query) => (query.queryKey[2] as { offset?: number })?.offset === 2,
      refetchType: "none",
    });
    rerender({ visibleRange: [4, 5] });
    await waitFor(() => expect(result.current.data.pages.get(2)).toHaveLength(2));
    expect(requests.at(-1)?.body).toMatchObject({ seek: 4 });
    expect(requests.at(-1)?.body.cursor).toMatch(/^root:/);
  });

  it("discards cached page boundaries after refreshing the root traversal", async () => {
    const { requests } = catalogTransport();
    const { wrapper } = makeClient();
    const state = createCatalogSearchState("query", { q: "star" });
    const { result, rerender } = renderHook(
      ({ visibleRange }) =>
        useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange }),
      { wrapper, initialProps: { visibleRange: [2, 3] as [number, number] } },
    );
    await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));
    const oldCursor = requests[1]!.body.cursor;
    await act(async () => result.current.refetch());
    await waitFor(() => expect(requests).toHaveLength(4));
    rerender({ visibleRange: [4, 5] });
    await waitFor(() => expect(result.current.data.pages.get(2)).toHaveLength(2));
    expect(requests[4]?.body.cursor).toMatch(/^next:4:/);
    expect(requests[4]?.body.cursor).not.toContain(oldCursor!.replace(/^next:\d+:/, ""));
    expect(requests[4]?.body.seek).toBeUndefined();
  });

  it("drops old section pages when retrying a rejected cursor", async () => {
    const { fetchMock, reply } = catalogTransport();
    const { wrapper, queryClient } = makeClient();
    const state = createCatalogSearchState("section", { scope: "home", section_id: "recent" });
    const { result, rerender } = renderHook(
      ({ end }) => useCatalogWindow(state, { limit: 2, visibleRange: [0, end] }),
      { wrapper, initialProps: { end: 1 } },
    );
    // Page 1 was buffered before the server changed its grouping rule.
    await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));
    let release!: () => void;
    const replacement = new Promise<void>((resolve) => {
      release = resolve;
    });
    let rejected = 0;
    let resumeRoot!: () => void;
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      if (!body.cursor) await new Promise<void>((resolve) => (resumeRoot = resolve));
      if (body.cursor?.endsWith(":1")) {
        rejected++;
        return jsonResponse(
          {
            type: "https://siloserver.org/docs/api/v2/problems/invalid_cursor",
            title: "Invalid cursor",
            status: 400,
          },
          400,
        );
      }
      if (body.cursor) await replacement;
      return reply(body);
    });
    rerender({ end: 4 });
    await waitFor(() => expect(result.current.isError).toBe(true));
    await waitFor(() => expect(queryClient.isFetching()).toBe(0));
    const oldRequests = rejected;
    let retry!: Promise<void>;
    act(() => {
      retry = result.current.refetch();
    });
    await waitFor(() => expect(resumeRoot).toBeDefined());
    rerender({ end: 4 });
    await act(async () => {
      resumeRoot();
      await retry;
    });
    await waitFor(() => expect(result.current.isError).toBe(false));
    expect(result.current.data.pages.has(1)).toBe(false);
    expect(rejected).toBe(oldRequests);
    release();
    await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));
  });

  it.each([
    { source: "history", before: undefined, after: undefined, keep: true },
    { source: "section", before: "2", after: "2", keep: true },
    { source: "section", before: undefined, after: "2", keep: false },
    { source: "section", before: "2", after: undefined, keep: false },
  ] as const)(
    "refreshes $source from $before to $after with placeholder=$keep",
    async ({ source, before, after, keep }) => {
      let paging = before;
      const { fetchMock, reply } = catalogTransport();
      let releaseHeld: (() => void) | undefined;
      fetchMock.mockImplementation(async (_url, options) => {
        const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
        // Hold page 1 only once it is read under page 0's second snapshot.
        const offset = body.seek ?? Number(body.cursor?.match(/^next:(\d+):/)?.[1] ?? 0);
        if (offset === 2 && body.cursor?.endsWith(":2")) {
          await new Promise<void>((resolve) => (releaseHeld = resolve));
        }
        return reply(body, body.cursor?.endsWith(":1") ? before : paging);
      });
      const { wrapper, queryClient } = makeClient();
      const state = createCatalogSearchState(
        source,
        source === "section" ? { scope: "home", section_id: "recent" } : {},
      );
      const { result } = renderHook(
        () => useCatalogWindow(state, { limit: 2, includeTotal: false, visibleRange: [2, 3] }),
        { wrapper },
      );
      await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));

      // A realtime event invalidates the list. Page 0 comes back under a new
      // snapshot, which re-keys page 1.
      paging = after;
      await act(async () => {
        await queryClient.invalidateQueries({ queryKey: ["catalog"] });
      });
      await waitFor(() => expect(releaseHeld).toBeDefined());
      expect(result.current.data.pages.get(1)?.map((item) => item.content_id)).toEqual(
        keep ? ["item-2", "item-3"] : undefined,
      );

      act(() => releaseHeld!());
      await waitFor(() => expect(queryClient.isFetching()).toBe(0));
      expect(result.current.data.pages.get(1)).toHaveLength(2);
    },
  );

  it("lands a jump while a scan's sweeps keep arriving, then sweeps the window", async () => {
    const { requests, fetchMock, reply } = catalogTransport();
    const heldSeeks: (() => void)[] = [];
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      const signal = options?.signal;
      requests.push({ body, signal });
      // Each reply arrives as its own task, as a browser's network replies do.
      if (body.seek === undefined) {
        await new Promise((resolve) => setTimeout(resolve, 5));
        return reply(body);
      }
      return new Promise((resolve, reject) => {
        heldSeeks.push(() => resolve(reply(body)));
        signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")), {
          once: true,
        });
      });
    });
    const { wrapper, queryClient } = makeClient();
    const { result } = renderHook(
      () =>
        useCatalogWindow(titleOrderedLibrary(), {
          limit: 2,
          includeTotal: false,
          visibleRange: [100, 105],
        }),
      { wrapper },
    );
    await waitFor(() => expect(heldSeeks).toHaveLength(1));
    const seek = requests.at(-1)!;
    expect(seek.body.seek).toBe(100);

    // A seek deep into a large library outlasts a scan's sweep window. A
    // sweep that cancelled it, or re-keyed it under page 0's next snapshot,
    // would start it over on every sweep, and it would never land.
    for (let sweep = 0; sweep < 3; sweep++) {
      await act(async () => {
        await invalidateMediaSurfaceQueries(queryClient, { libraryId: 7, itemMayBeNew: true });
      });
    }
    expect(seek.signal?.aborted).toBe(false);
    expect(requests.filter(({ body }) => !body.cursor)).toHaveLength(1);

    await act(async () => heldSeeks.shift()!());
    await waitFor(() => expect(result.current.data.pages.get(50)).toHaveLength(2));
    // The page above the jump seeks once the first visible page is in; it is
    // a first read too.
    await waitFor(() => expect(requests.some(({ body }) => body.seek === 98)).toBe(true));
    await act(async () => heldSeeks.splice(0).forEach((finish) => finish()));

    // Once the window's first reads are in, the held sweep reloads it under a
    // new snapshot, showing what it loaded until the reloads land.
    await waitFor(() => expect(requests.filter(({ body }) => !body.cursor)).toHaveLength(2));
    expect(result.current.data.pages.get(50)?.map((item) => item.content_id)).toEqual([
      "item-100",
      "item-101",
    ]);
    heldSeeks.splice(0).forEach((finish) => finish());
  });

  it.each([
    ["search text", { q: "moon" }],
    ["library", { library_id: 7 }],
    ["explicit default sort", { explicit_sort: true }],
  ] satisfies [string, Partial<CatalogSearchState>][])(
    "keeps old cursors out of a new %s scope",
    async (_name, patch) => {
      const { requests } = catalogTransport();
      const { wrapper } = makeClient();
      const state = createCatalogSearchState("query", { q: "star" });
      const { result, rerender } = renderHook(
        ({ current, visibleRange }) =>
          useCatalogWindow(current, { limit: 2, includeTotal: false, visibleRange }),
        {
          wrapper,
          initialProps: { current: state, visibleRange: [2, 3] as [number, number] },
        },
      );
      await waitFor(() => expect(result.current.data.pages.get(1)).toHaveLength(2));
      const oldRoot = requests[1]!.body.cursor!.replace(/^next:\d+:/, "");
      rerender({ current: { ...state, ...patch }, visibleRange: [4, 5] });
      await waitFor(() => expect(result.current.data.pages.get(2)).toHaveLength(2));
      expect(requests).toHaveLength(4);
      expect(requests[2]?.body.cursor).toBeUndefined();
      expect(requests[3]?.body).toMatchObject({ seek: 4 });
      expect(requests[3]?.body.cursor).toMatch(/^root:/);
      expect(requests[3]?.body.cursor).not.toBe(oldRoot);
      if ("explicit_sort" in patch && patch.explicit_sort) {
        expect(requests[3]?.body.sort).toBe("added_at");
      }
    },
  );

  it("gives a first read that starts late in a hold its own read time", async () => {
    vi.useFakeTimers();
    try {
      const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      const listKey = (offset: number) => ["catalog", "list", { library_id: 7, offset }];
      // A page already on screen, which the held sweep refreshes once it runs.
      queryClient.setQueryData(listKey(0), { items: [] });
      const refreshShown = vi.fn(async () => ({ items: [] }));
      const shown = new QueryObserver(queryClient, {
        queryKey: listKey(0),
        queryFn: refreshShown,
        staleTime: Infinity,
      });
      // A first read that never lands, and one that starts 29 seconds later.
      const early = new QueryObserver(queryClient, {
        queryKey: listKey(100),
        queryFn: () => new Promise<never>(() => undefined),
      });
      let finishLate: (page: { items: never[] }) => void = () => undefined;
      const late = new QueryObserver(queryClient, {
        queryKey: listKey(200),
        queryFn: () => new Promise<{ items: never[] }>((resolve) => (finishLate = resolve)),
      });
      const unsubscribe = [shown.subscribe(() => undefined), early.subscribe(() => undefined)];

      await invalidateMediaSurfaceQueries(queryClient, { libraryId: 7, itemMayBeNew: true });
      await vi.advanceTimersByTimeAsync(29_000);
      unsubscribe.push(late.subscribe(() => undefined));

      // The early read's 30 seconds are up; the late one's are not.
      await vi.advanceTimersByTimeAsync(2_000);
      expect(refreshShown).not.toHaveBeenCalled();

      finishLate({ items: [] });
      await vi.advanceTimersByTimeAsync(0);
      expect(refreshShown).toHaveBeenCalledOnce();
      unsubscribe.forEach((stop) => stop());
      queryClient.clear();
    } finally {
      vi.useRealTimers();
    }
  });

  it("cancels an adjacent request when its search scope changes", async () => {
    const { requests, fetchMock, reply } = catalogTransport();
    fetchMock.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as CatalogQueryBody;
      const signal = options?.signal;
      requests.push({ body, signal });
      if (!body.cursor) return reply(body);
      return new Promise((_resolve, reject) => {
        signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")), {
          once: true,
        });
      });
    });
    const { wrapper } = makeClient();
    const { rerender, unmount } = renderHook(
      ({ q }) =>
        useCatalogWindow(createCatalogSearchState("query", { q }), {
          limit: 2,
          includeTotal: false,
          visibleRange: [2, 3],
        }),
      { wrapper, initialProps: { q: "star" } },
    );
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[1]?.body.cursor).toMatch(/^next:2:/);
    expect(requests[1]?.signal?.aborted).toBe(false);
    rerender({ q: "moon" });
    await waitFor(() => expect(requests).toHaveLength(4));
    expect(requests[1]?.signal?.aborted).toBe(true);
    expect(requests[3]?.signal?.aborted).toBe(false);
    unmount();
    expect(requests[3]?.signal?.aborted).toBe(true);
  });

  it("reuses facet documents across ignored overlays but separates library and media scopes", async () => {
    const fetchMock = vi.fn<typeof fetch>(async () => jsonResponse(getCatalogFiltersOk));
    vi.stubGlobal("fetch", fetchMock);
    const { wrapper } = makeClient();
    const state = createCatalogSearchState("query", { q: "star" });
    const { result, rerender } = renderHook(({ current }) => useCatalogFilters(current), {
      wrapper,
      initialProps: { current: state },
    });
    await waitFor(() => expect(result.current.isSuccess).toBe(true));
    rerender({
      current: {
        ...state,
        q: "moon",
        title: "Movies",
        explicit_sort: true,
        query_definition: {
          ...state.query_definition,
          groups: [{ match: "all", rules: [{ field: "year", op: "gte", value: 2000 }] }],
          sort: { field: "title", order: "asc" },
        },
      },
    });
    expect(result.current.isSuccess).toBe(true);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    rerender({
      current: { ...state, query_definition: { ...state.query_definition, library_ids: [7] } },
    });
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(result.current.isSuccess).toBe(true));
    expect(String(fetchMock.mock.calls[1]?.[0])).toContain("library_id=7");
    rerender({
      current: { ...state, query_definition: { ...state.query_definition, media_scope: "movie" } },
    });
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
    expect(String(fetchMock.mock.calls[2]?.[0])).toContain("type=movie");
  });
});
