import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import detail from "../../../../contracts/api/v2/fixtures/get_catalog_item_ok.json";
import capabilities from "../../../../contracts/api/v2/fixtures/get_catalog_search_capabilities_ok.json";
import progress from "../../../../contracts/api/v2/fixtures/list_progress_ok.json";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks, jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import { catalogKeys, personKeys, progressKeys } from "./keys";
import { useApplyItemMatch } from "./items";
import { invalidateMediaSurfaceQueries } from "./mediaSurfaceRefresh";
import { useContinueWatching } from "./progress";

let client: QueryClient;

beforeEach(() => {
  installPolicyStorageMocks();
  setProfileId("viewer");
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 120_000 } } });
});

afterEach(() => {
  cleanup();
  client.clear();
  vi.unstubAllGlobals();
});

function Wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={client}>{children}</QueryClientProvider>;
}

function mountDeck() {
  return renderHook((enabled) => useContinueWatching(undefined, { enabled }), {
    wrapper: Wrapper,
    initialProps: false,
  });
}

it.each([
  "same ID",
  "existing destination",
  "split that keeps both IDs",
  "existing destination on an older server",
] as const)("discards a pending On Deck read when a match updates the title (%s)", async (mode) => {
  const legacy = mode.endsWith("older server");
  const available = legacy ? { ...capabilities, items_batch: undefined } : capabilities;
  const deck = mode.startsWith("split")
    ? {
        ...progress,
        items: [progress.items[0]!, { ...progress.items[0]!, media_item_id: "old-id" }],
      }
    : progress;
  client.setQueryData(progressKeys.list("in_progress"), deck);
  client.setQueryData(personKeys.searchCapabilities(), available);
  const item = { content_id: progress.items[0]!.media_item_id, type: "movie" };
  const response = (title: string) =>
    legacy
      ? jsonResponse({ ...detail, ...item, title })
      : jsonResponse({ items: [{ ...item, title }], missing_ids: [] });
  let finishFirst!: (response: Response) => void;
  const first = new Promise<Response>((resolve) => (finishFirst = resolve));
  const fetch = vi.fn<typeof globalThis.fetch>(async (url) => {
    const path = new URL(String(url), "https://silo.test").pathname;
    if (path.endsWith("/match/apply")) return jsonResponse(item);
    if (path.endsWith("/progress")) return jsonResponse(deck);
    if (path.endsWith("/capabilities")) return jsonResponse(available);
    return response("New title");
  });
  fetch.mockReturnValueOnce(first);
  vi.stubGlobal("fetch", fetch);
  const { result } = renderHook(
    () => ({ deck: useContinueWatching(), match: useApplyItemMatch() }),
    { wrapper: Wrapper },
  );
  let saved!: Promise<unknown>;
  await act(async () => {
    saved = result.current.match.mutateAsync({
      item: mode === "same ID" ? item : { ...item, content_id: "old-id" },
      providerIds: { tmdb: "42" },
    });
  });
  await act(async () => {
    finishFirst(response("Old title"));
    await saved;
  });
  await waitFor(() => expect(result.current.deck.items[0]?.detail?.title).toBe("New title"));
});

it.each(["batch", "older server", "search unavailable"] as const)(
  "keeps On Deck in progress order when a title disappeared (%s)",
  async (mode) => {
    // A previous post-roll can leave stale progress and a fresh capability.
    if (mode === "batch") {
      client.setQueryData(progressKeys.list("in_progress"), progress, { updatedAt: 1 });
      client.setQueryData(personKeys.searchCapabilities(), capabilities);
    }
    const ids = ["episode", "gone", detail.content_id];
    const episode = {
      content_id: "episode",
      type: "episode",
      title: "Opener",
      series_id: "series",
      series_title: "The League",
      episode_labels: "air_date",
      air_date: "2026-01-01",
      season_number: 2026,
      episode_number: 1,
      poster_url: "/still",
      series_backdrop_url: "/series",
    };
    const reads: string[][] = [];
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(String(input), "https://silo.test").pathname;
      if (path === "/api/v2/progress") {
        return jsonResponse({
          items: ids.map((id, i) => ({
            ...progress.items[0],
            media_item_id: id,
            position_seconds: i,
          })),
        });
      }
      if (path === "/api/v2/catalog/search/capabilities") {
        if (mode === "search unavailable") {
          return jsonResponse(
            {
              status: 503,
              title: "Search unavailable",
              type: "https://siloserver.org/docs/api/v2/problems/dependency_unavailable",
            },
            503,
          );
        }
        return jsonResponse({ ...capabilities, items_batch: undefined });
      }
      if (path === "/api/v2/catalog/items/batch") {
        reads.push(JSON.parse(String(init?.body)).ids);
        return jsonResponse({ items: [episode, detail], missing_ids: ["gone"] });
      }
      const id = path.split("/").at(-1)!;
      reads.push([id]);
      if (id === "gone") return jsonResponse({ status: 404, type: "about:blank" }, 404);
      return jsonResponse({
        ...detail,
        ...(id === "episode" && { ...episode, backdrop_url: "/series" }),
      });
    });
    const { result, rerender } = mountDeck();
    rerender(true);
    await waitFor(() =>
      expect(result.current.items[2]?.detail?.content_id).toBe(detail.content_id),
    );
    expect(result.current.items[0]?.detail).toMatchObject({
      series_id: "series",
      air_date: "2026-01-01",
      episode_labels: "air_date",
      backdrop_url: "/series",
    });
    expect(result.current.items[1]?.detail).toBeUndefined();
    expect(result.current.items[2]?.progress.position_seconds).toBe(2);
    if (mode === "batch") expect(reads).toEqual([ids]);
    else expect(reads).toHaveLength(ids.length);
  },
);

it("keeps the other cards on screen while a changed list loads", async () => {
  const entry = (id: string) => ({ ...progress.items[0]!, media_item_id: id });
  client.setQueryData(progressKeys.list("in_progress"), { items: [entry("ended"), entry("kept")] });
  client.setQueryData(personKeys.searchCapabilities(), capabilities);
  const card = (id: string) => ({ ...detail, content_id: id });
  let finishSecond!: (response: Response) => void;
  const batches: string[][] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    if (!String(input).includes("/catalog/items/batch")) {
      return jsonResponse({ items: [entry("kept"), entry("next")] });
    }
    batches.push(JSON.parse(String(init?.body)).ids);
    if (batches.length > 1) return new Promise<Response>((resolve) => (finishSecond = resolve));
    return jsonResponse({ items: [card("ended"), card("kept")], missing_ids: [] });
  });
  const { result, rerender } = mountDeck();
  const shown = () => result.current.items.flatMap(({ detail }) => detail?.content_id ?? []);
  rerender(true);
  await waitFor(() => expect(shown()).toEqual(["ended", "kept"]));
  // The end of playback refreshes the list, and the finished title leaves it.
  await act(() => client.invalidateQueries({ queryKey: progressKeys.all }));
  await waitFor(() =>
    expect(batches).toEqual([
      ["ended", "kept"],
      ["kept", "next"],
    ]),
  );
  expect(shown()).toEqual(["kept"]);
  await act(async () => {
    finishSecond(jsonResponse({ items: [card("kept"), card("next")], missing_ids: [] }));
  });
  await waitFor(() => expect(shown()).toEqual(["kept", "next"]));
});

it("stays on individual reads until the next post-roll after an older replica rejects a batch", async () => {
  client.setQueryData(progressKeys.list("in_progress"), progress);
  client.setQueryData(personKeys.searchCapabilities(), capabilities);
  let upgraded = false;
  let retry: AbortSignal | null | undefined;
  const fetch = vi.fn<typeof globalThis.fetch>(async (url, init) => {
    if (String(url).endsWith("/batch")) {
      if (!upgraded) return new Response(null, { status: 405 });
      retry = init?.signal;
      return new Promise<Response>((_, reject) => {
        retry?.addEventListener("abort", () => reject(retry?.reason), { once: true });
      });
    }
    return jsonResponse({ ...detail, content_id: progress.items[0]!.media_item_id });
  });
  vi.stubGlobal("fetch", fetch);
  const { result, rerender } = mountDeck();
  rerender(true);
  await waitFor(() => expect(result.current.items[0]?.detail).toBeDefined());
  // The refusal is not remembered into the next post-roll. The title's detail
  // is, so asking for the batch again is the only request.
  rerender(false);
  fetch.mockClear();
  rerender(true);
  await waitFor(() => expect(fetch).toHaveBeenCalledTimes(1));
  expect(String(fetch.mock.calls[0]![0])).toContain("/catalog/items/batch");
  await waitFor(() => expect(result.current.items[0]?.detail).toBeDefined());
  fetch.mockClear();
  await act(() => client.invalidateQueries({ queryKey: catalogKeys.all }));
  expect(fetch).toHaveBeenCalledTimes(1);
  rerender(false);
  upgraded = true;
  await client.invalidateQueries({ queryKey: catalogKeys.all });
  fetch.mockClear();
  rerender(true);
  await waitFor(() => expect(retry).toBeDefined());
  expect(fetch).toHaveBeenCalledTimes(1);
  rerender(false);
  expect(retry?.aborted).toBe(true);
});

it.each([
  { status: 429, wait: "2", calls: 2 },
  { status: 429, wait: "60", calls: 1 },
  { status: 403, wait: "2", calls: 1 },
])(
  "asks $calls time(s), without title details, when discovery answers $status for $wait s",
  async ({ status, wait, calls }) => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      client.setQueryData(progressKeys.list("in_progress"), progress);
      client.setQueryData(
        personKeys.searchCapabilities(),
        { ...capabilities, items_batch: undefined },
        { updatedAt: 1 },
      );
      const fetch = vi.fn<typeof globalThis.fetch>(async () => {
        const response = jsonResponse({ status, title: "Busy", type: "about:blank" }, status);
        response.headers.set("Retry-After", wait);
        return response;
      });
      vi.stubGlobal("fetch", fetch);
      const { result, rerender } = mountDeck();
      rerender(true);
      await act(() => vi.advanceTimersByTimeAsync(1900));
      expect(fetch).toHaveBeenCalledTimes(1);
      await act(() => vi.advanceTimersByTimeAsync(5000));
      expect(client.getQueryState(personKeys.searchCapabilities())?.status).toBe("error");
      expect(result.current.items[0]?.isLoading).toBe(false);
      expect(fetch).toHaveBeenCalledTimes(calls);
      // A change to some title says nothing about what the server supports.
      await act(() => invalidateMediaSurfaceQueries(client, { itemId: "another-title" }));
      const discoveries = fetch.mock.calls.filter(([url]) => String(url).endsWith("/capabilities"));
      expect(discoveries).toHaveLength(calls);
    } finally {
      vi.useRealTimers();
    }
  },
);
