import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setProfileId } from "@/api/client";
import { createEmptyQueryDefinition } from "@/api/types";
import type { V2Body } from "@/api/v2/request";
import type { CatalogSearchState } from "@/pages/catalogSearchParams";
import { installPolicyStorageMocks, jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import { createCatalogSearchState, useCatalogWindow } from "./catalog";
import { invalidateMediaSurfaceQueries } from "./mediaSurfaceRefresh";

type CatalogQueryBody = V2Body<"POST /api/v2/catalog/query">;
interface RequestRecord {
  body: CatalogQueryBody;
  signal: AbortSignal | null | undefined;
}

function catalogTransport() {
  const requests: RequestRecord[] = [];
  const generations = new Map<string, number>();
  function reply(body: CatalogQueryBody) {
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
});
