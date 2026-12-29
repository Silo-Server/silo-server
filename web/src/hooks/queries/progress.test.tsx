import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";

import detail from "../../../../contracts/api/v2/fixtures/get_catalog_item_ok.json";
import capabilities from "../../../../contracts/api/v2/fixtures/get_catalog_search_capabilities_ok.json";
import progress from "../../../../contracts/api/v2/fixtures/list_progress_ok.json";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks, jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import { catalogKeys, personKeys, progressKeys } from "./keys";
import { useContinueWatching } from "./progress";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function mountDeck(client: QueryClient) {
  installPolicyStorageMocks();
  setProfileId("viewer");
  return renderHook((enabled) => useContinueWatching(undefined, { enabled }), {
    wrapper: ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
    initialProps: false,
  });
}

it.each(["batch", "older server", "search unavailable"] as const)(
  "keeps On Deck in progress order when a title disappeared (%s)",
  async (mode) => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    // A previous post-roll can leave stale progress and a fresh capability.
    if (mode === "batch") {
      client.setQueryData(progressKeys.list("in_progress"), progress);
      client.setQueryData(personKeys.searchCapabilities(), capabilities);
    }
    const ids = ["episode", "gone", ...Array.from({ length: 18 }, (_, i) => `movie-${i}`)];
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
    const movies = ids.slice(2).map((id) => ({ content_id: id, type: "movie", title: id }));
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
        return jsonResponse({ ...capabilities, items_batch: mode !== "older server" || undefined });
      }
      if (path === "/api/v2/catalog/items/batch") {
        reads.push(JSON.parse(String(init?.body)).ids);
        return jsonResponse({ items: [episode, ...movies], missing_ids: ["gone"] });
      }
      const id = path.split("/").at(-1)!;
      reads.push([id]);
      if (id === "gone") return jsonResponse({ status: 404, type: "about:blank" }, 404);
      return jsonResponse({
        ...detail,
        ...(id === "episode" ? { ...episode, backdrop_url: "/series" } : { content_id: id }),
      });
    });
    const { result, rerender } = mountDeck(client);
    rerender(true);
    await waitFor(() => expect(result.current.items.at(-1)?.detail?.content_id).toBe("movie-17"));
    expect(result.current.items[0]?.detail).toMatchObject({
      series_id: "series",
      air_date: "2026-01-01",
      episode_labels: "air_date",
      backdrop_url: "/series",
    });
    expect(result.current.items[1]?.detail).toBeUndefined();
    expect(result.current.items[2]?.progress.position_seconds).toBe(2);
    if (mode === "batch") expect(reads).toEqual([ids]);
    else expect(reads.filter((read) => read.length === 1)).toHaveLength(ids.length);
    client.clear();
  },
);

it("retries a previously unsupported batch without also starting individual reads", async () => {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  client.setQueryData(progressKeys.list("in_progress"), progress);
  client.setQueryData(personKeys.searchCapabilities(), capabilities);
  let retry: AbortSignal | null | undefined;
  const fetch = vi.fn<typeof globalThis.fetch>(async (url, init) => {
    if (String(url).endsWith("/batch")) {
      retry = init?.signal;
      return new Promise<Response>((_, reject) => {
        retry?.addEventListener("abort", () => reject(retry?.reason), { once: true });
      });
    }
    return jsonResponse({ ...detail, content_id: progress.items[0]!.media_item_id });
  });
  fetch.mockResolvedValueOnce(new Response(null, { status: 405 }));
  vi.stubGlobal("fetch", fetch);
  const { result, rerender } = mountDeck(client);
  rerender(true);
  await waitFor(() => expect(result.current.items[0]?.detail).toBeDefined());
  rerender(false);
  await client.invalidateQueries({ queryKey: catalogKeys.all });
  fetch.mockClear();
  rerender(true);
  await waitFor(() => expect(retry).toBeDefined());
  expect(fetch).toHaveBeenCalledTimes(1);
  rerender(false);
  expect(retry?.aborted).toBe(true);
  client.clear();
});

it("does not fan out to title details when refreshing a capability is throttled", async () => {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  client.setQueryData(progressKeys.list("in_progress"), progress);
  client.setQueryData(
    personKeys.searchCapabilities(),
    { ...capabilities, items_batch: undefined },
    { updatedAt: 1 },
  );
  const fetch = vi.fn(async () =>
    jsonResponse({ status: 429, title: "Busy", type: "about:blank" }, 429),
  );
  vi.stubGlobal("fetch", fetch);
  const { result, rerender } = mountDeck(client);
  rerender(true);
  await waitFor(() =>
    expect(client.getQueryState(personKeys.searchCapabilities())?.status).toBe("error"),
  );
  await waitFor(() => expect(result.current.items[0]?.isLoading).toBe(false));
  expect(fetch).toHaveBeenCalledTimes(1);
  client.clear();
});
