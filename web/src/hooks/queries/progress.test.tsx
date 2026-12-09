// @vitest-environment jsdom
import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import getCatalogItemOk from "../../../../contracts/api/v2/fixtures/get_catalog_item_ok.json";
import { setAccessToken } from "@/api/client";
import { v2Fixture } from "@/api/v2/testing";
import { applyPlaybackProgressToCache } from "./playbackProgressCache";
import { useContinueWatching, type ContinueWatchingItem, type ProgressList } from "./progress";
import { progressKeys, sectionKeys } from "./keys";

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "Content-Type": status >= 400 ? "application/problem+json" : "application/json",
    },
  });
}

function makeWrapper(client: QueryClient) {
  return ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
}

function makeSectionItems(count: number) {
  return Array.from({ length: count }, (_, i) => ({
    content_id: `episode:show-${i}:s1e1`,
    type: "episode",
    title: `Episode ${i + 1}`,
    series_id: `series:show-${i}`,
    series_title: `Show ${i + 1}`,
    season_number: 1,
    episode_number: i + 1,
    genres: [],
    keywords: [],
    status: "matched",
    position_seconds: 600 + i * 30,
    duration_seconds: 2700,
    progress_updated_at: "2026-12-09T00:00:00.000Z",
    backdrop_url: i === 0 ? "" : `/api/v2/artwork/backdrop-${i}`,
    poster_url: `/api/v2/artwork/poster-${i}`,
    user_state: { played: false, is_favorite: false, in_watchlist: false, not_interested: false },
  }));
}

describe("useContinueWatching", () => {
  beforeEach(() => {
    setAccessToken("test-token");
  });

  afterEach(() => {
    cleanup();
    setAccessToken(null);
    vi.unstubAllGlobals();
  });

  it("hydrates up to 20 On Deck cards in one section request with zero per-item detail fetches", async () => {
    const fetchMock = vi.fn<typeof fetch>(async () =>
      jsonResponse({
        id: "default-continue-watching",
        section_type: "continue_watching",
        title: "Continue Watching",
        item_limit: 20,
        items: makeSectionItems(20),
      }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    const { result } = renderHook(() => useContinueWatching(undefined, { enabled: true }), {
      wrapper: makeWrapper(client),
    });

    await waitFor(() => expect(result.current.items).toHaveLength(20));
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0]?.[0])).toContain(
      "/api/v2/home/sections/default-continue-watching/items",
    );
    // Empty backdrop_url normalizes to undefined so PlayingNextScreen falls back to poster_url.
    expect(result.current.items[0]?.detail?.backdrop_url).toBeUndefined();
    expect(result.current.items[0]?.detail?.poster_url).toBe("/api/v2/artwork/poster-0");
    expect(result.current.items[0]?.progress.position_seconds).toBe(600);
    expect(result.current.items[1]?.detail?.backdrop_url).toBe("/api/v2/artwork/backdrop-1");
  });

  it("uses the cached Home layout's custom continue_watching section id without extra layout reads", async () => {
    const fetchMock = vi.fn<typeof fetch>(async () =>
      jsonResponse({
        id: "custom-cw",
        section_type: "continue_watching",
        title: "Resume",
        item_limit: 20,
        items: makeSectionItems(2),
      }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData(sectionKeys.homeLayout(), {
      sections: [
        {
          id: "default-continue-listening",
          section_type: "continue_watching",
          title: "Continue Listening",
          title_key: "home.section.continueListening",
        },
        { id: "custom-cw", section_type: "continue_watching", title: "Resume" },
      ],
    });

    const { result } = renderHook(() => useContinueWatching(undefined, { enabled: true }), {
      wrapper: makeWrapper(client),
    });

    await waitFor(() => expect(result.current.items).toHaveLength(2));
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0]?.[0])).toContain("/api/v2/home/sections/custom-cw/items");
  });

  it("resolves a customized section id from /home/layout when default-continue-watching returns 404", async () => {
    const fetchMock = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(
        jsonResponse(
          { type: "https://silo.test/problems/not_found", title: "Not Found", status: 404 },
          404,
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse({
          sections: [{ id: "renamed-cw", section_type: "continue_watching", title: "Resume" }],
          included_sections: [],
        }),
      )
      .mockResolvedValueOnce(
        jsonResponse({
          id: "renamed-cw",
          section_type: "continue_watching",
          title: "Resume",
          item_limit: 20,
          items: makeSectionItems(1),
        }),
      );
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    const { result } = renderHook(() => useContinueWatching(undefined, { enabled: true }), {
      wrapper: makeWrapper(client),
    });

    await waitFor(() => expect(result.current.items).toHaveLength(1));
    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(String(fetchMock.mock.calls[2]?.[0])).toContain(
      "/api/v2/home/sections/renamed-cw/items",
    );
  });

  it("falls back to progress + item detail when continue_watching is hidden from Home", async () => {
    const fetchMock = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(
        jsonResponse({
          items: [
            {
              media_item_id: "movie:hidden-1",
              position_seconds: 900,
              duration_seconds: 5400,
              completed: false,
              updated_at: "2026-12-09T00:00:00.000Z",
            },
          ],
          page: { has_more: false },
        }),
      )
      .mockResolvedValueOnce(
        jsonResponse({
          ...getCatalogItemOk,
          content_id: "movie:hidden-1",
          title: "Hidden CW Movie",
          backdrop_url: "/api/v2/artwork/hidden-backdrop",
          poster_url: "/api/v2/artwork/hidden-poster",
        }),
      );
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData(sectionKeys.homeLayout(), {
      sections: [{ id: "default-recently-added", section_type: "recently_added", title: "New" }],
    });

    const { result } = renderHook(() => useContinueWatching(undefined, { enabled: true }), {
      wrapper: makeWrapper(client),
    });

    await waitFor(() => expect(result.current.items).toHaveLength(1));
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(String(fetchMock.mock.calls[0]?.[0])).toContain("/api/v2/progress");
    expect(String(fetchMock.mock.calls[1]?.[0])).toContain(
      "/api/v2/catalog/items/movie%3Ahidden-1",
    );
    expect(result.current.items[0]?.detail?.title).toBe("Hidden CW Movie");
    expect(result.current.items[0]?.progress.position_seconds).toBe(900);
  });

  it("recovers when a cached continue_watching section id returns 404 after being hidden", async () => {
    const fetchMock = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(
        jsonResponse(
          { type: "https://silo.test/problems/not_found", title: "Not Found", status: 404 },
          404,
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse({
          sections: [
            { id: "default-recently-added", section_type: "recently_added", title: "New" },
          ],
          included_sections: [],
        }),
      )
      .mockResolvedValueOnce(
        jsonResponse({
          items: [
            {
              media_item_id: "movie:stale-1",
              position_seconds: 420,
              duration_seconds: 3600,
              completed: false,
              updated_at: "2026-12-09T00:00:00.000Z",
            },
          ],
          page: { has_more: false },
        }),
      )
      .mockResolvedValueOnce(
        jsonResponse({
          ...getCatalogItemOk,
          content_id: "movie:stale-1",
          title: "Recovered Movie",
          backdrop_url: "/api/v2/artwork/recovered-backdrop",
          poster_url: "/api/v2/artwork/recovered-poster",
        }),
      );
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData(sectionKeys.homeLayout(), {
      sections: [
        { id: "removed-cw", section_type: "continue_watching", title: "Continue Watching" },
      ],
    });

    const { result } = renderHook(() => useContinueWatching(undefined, { enabled: true }), {
      wrapper: makeWrapper(client),
    });

    await waitFor(() => expect(result.current.items).toHaveLength(1));
    expect(result.current.items[0]?.detail?.title).toBe("Recovered Movie");
  });

  it("keeps applyPlaybackProgressToCache safe and synced while On Deck and progress lists are cached", async () => {
    const fetchMock = vi.fn<typeof fetch>(async () =>
      jsonResponse({
        id: "default-continue-watching",
        section_type: "continue_watching",
        title: "Continue Watching",
        item_limit: 20,
        items: makeSectionItems(2),
      }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData<ProgressList>(
      progressKeys.list("in_progress", undefined),
      v2Fixture<"GET /api/v2/progress">({
        items: [
          {
            media_item_id: "episode:show-0:s1e1",
            position_seconds: 600,
            duration_seconds: 2700,
            completed: false,
            updated_at: "2026-12-09T00:00:00.000Z",
          },
        ],
        page: { has_more: false },
      }),
    );

    const { result } = renderHook(() => useContinueWatching(undefined, { enabled: true }), {
      wrapper: makeWrapper(client),
    });
    await waitFor(() => expect(result.current.items).toHaveLength(2));

    expect(() =>
      applyPlaybackProgressToCache(client, {
        contentId: "episode:show-0:s1e1",
        positionSeconds: 1800,
        durationSeconds: 2700,
        updatedAt: "2026-12-09T01:00:00.000Z",
      }),
    ).not.toThrow();

    const cachedOnDeck = client.getQueryData<ContinueWatchingItem[]>(
      progressKeys.onDeck(undefined),
    );
    expect(cachedOnDeck?.[0]?.progress.position_seconds).toBe(1800);
    expect(cachedOnDeck?.[1]?.progress.position_seconds).toBe(630);

    const cachedList = client.getQueryData<ProgressList>(
      progressKeys.list("in_progress", undefined),
    );
    expect(cachedList?.items[0]?.position_seconds).toBe(1800);
  });
});
