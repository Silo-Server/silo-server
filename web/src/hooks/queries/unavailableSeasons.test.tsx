import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { useCatalogSeriesUnavailableSeasons } from "./catalogRead";
import { invalidateSeriesEpisodes } from "./items";
import { catalogKeys } from "./keys";

const season2 = {
  content_id: "season-2",
  season_number: 2,
  title: "Season 2",
  state: "missing",
  first_air_date: "2012-03-11",
  last_air_date: "2012-05-20",
  aired_episode_count: 9,
  upcoming_episode_count: 0,
};

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function stubServer({
  capability,
  list,
  items = [season2],
  answers,
}: {
  capability: Record<string, unknown> | "fail";
  list: "ok" | "fail";
  items?: unknown[];
  /** Per list read, in order: answers it once released; later reads answer items. */
  answers?: { items: unknown[]; release: Promise<void> }[];
}) {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input) => {
      const url = String(input instanceof Request ? input.url : input);
      urls.push(url);
      if (url.includes("/capabilities/unavailable-episodes")) {
        return capability === "fail"
          ? json({ type: "about:blank", title: "boom", status: 500 }, 500)
          : json({ allowed: true, revision: "1", ...capability });
      }
      if (url.includes("/unavailable-seasons")) {
        const held = answers?.shift();
        if (held) return held.release.then(() => json({ items: held.items }));
        return list === "ok"
          ? json({ items })
          : json({ type: "about:blank", title: "boom", status: 500 }, 500);
      }
      return json({}, 404);
    }),
  );
  return urls;
}

function setup(queryClient: QueryClient) {
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return renderHook(() => useCatalogSeriesUnavailableSeasons("series-1"), { wrapper });
}

function newClient() {
  return new QueryClient({ defaultOptions: { queries: { retry: false } } });
}

describe("useCatalogSeriesUnavailableSeasons", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date(2027, 0, 6, 23, 30));
  });
  afterEach(() => {
    onlineManager.setOnline(true);
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("lists the series' unavailable seasons, split at the viewer's local date", async () => {
    const urls = stubServer({
      capability: { state: "available", unavailable_seasons: true },
      list: "ok",
    });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(result.current.seasons.map((s) => s.content_id)).toEqual(["season-2"]),
    );
    expect(result.current.pending).toBe(false);
    expect(urls.find((url) => url.includes("/unavailable-seasons"))).toContain("today=2027-01-06");
    queryClient.clear();
  });

  it("reads the list again when a renumber or refresh reloads the series' seasons", async () => {
    const urls = stubServer({
      capability: { state: "available", unavailable_seasons: true },
      list: "ok",
    });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() => expect(result.current.seasons).toHaveLength(1));
    const reads = () => urls.filter((url) => url.includes("/unavailable-seasons")).length;
    expect(reads()).toBe(1);
    await invalidateSeriesEpisodes(queryClient, "series-1");
    expect(reads()).toBe(2);
    queryClient.clear();
  });

  // The first read can still be running when a renumber finishes; it started
  // before the change, so it must not settle the list with the old seasons.
  it("reads the list again when a renumber finishes during its first read", async () => {
    let release!: () => void;
    const stale = { ...season2, content_id: "season-old", season_number: 9 };
    const urls = stubServer({
      capability: { state: "available", unavailable_seasons: true },
      list: "ok",
      answers: [{ items: [stale], release: new Promise<void>((r) => (release = r)) }],
    });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(urls.filter((url) => url.includes("/unavailable-seasons"))).toHaveLength(1),
    );
    const reloading = invalidateSeriesEpisodes(queryClient, "series-1");
    release();
    await reloading;
    await waitFor(() =>
      expect(result.current.seasons.map((s) => s.content_id)).toEqual(["season-2"]),
    );
    queryClient.clear();
  });

  it("drops seasons in a state this client does not know", async () => {
    const season3 = { ...season2, content_id: "season-3", season_number: 3, state: "upcoming" };
    const season4 = { ...season2, content_id: "season-4", season_number: 4, state: "cancelled" };
    stubServer({
      capability: { state: "available", unavailable_seasons: true },
      list: "ok",
      items: [season2, season3, season4],
    });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() => expect(result.current.pending).toBe(false));
    expect(result.current.seasons.map((s) => s.content_id)).toEqual(["season-2", "season-3"]);
    queryClient.clear();
  });

  it("does not call the list on a server whose capability predates seasons", async () => {
    const urls = stubServer({ capability: { state: "available" }, list: "ok" });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.status).toBe(
        "success",
      ),
    );
    expect(result.current).toEqual({ seasons: [], pending: false });
    expect(urls.some((url) => url.includes("/unavailable-seasons"))).toBe(false);
    queryClient.clear();
  });

  it("shows nothing when the list fails", async () => {
    stubServer({ capability: { state: "available", unavailable_seasons: true }, list: "fail" });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(
        queryClient.getQueryCache().findAll({ queryKey: ["catalog", "series", "series-1"] })[0]
          ?.state.status,
      ).toBe("error"),
    );
    expect(result.current).toEqual({ seasons: [], pending: false });
    queryClient.clear();
  });

  it("is pending until a supporting server's list arrives", async () => {
    stubServer({ capability: { state: "available", unavailable_seasons: true }, list: "ok" });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    // The capability read is still out: the list may yet follow.
    expect(result.current.pending).toBe(true);
    await waitFor(() => expect(result.current.seasons).toHaveLength(1));
    expect(result.current.pending).toBe(false);
    queryClient.clear();
  });

  it("is not pending while offline holds the capability read", async () => {
    stubServer({ capability: { state: "available", unavailable_seasons: true }, list: "ok" });
    onlineManager.setOnline(false);
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(
        queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.fetchStatus,
      ).toBe("paused"),
    );
    expect(result.current).toEqual({ seasons: [], pending: false });
    queryClient.clear();
  });

  it("is not pending while offline holds the list read", async () => {
    stubServer({ capability: { state: "available", unavailable_seasons: true }, list: "ok" });
    const queryClient = newClient();
    queryClient.setQueryData(catalogKeys.unavailableEpisodesCapability(), {
      episodes: true,
      seasons: true,
    });
    onlineManager.setOnline(false);
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(
        queryClient.getQueryCache().findAll({ queryKey: ["catalog", "series", "series-1"] })[0]
          ?.state.fetchStatus,
      ).toBe("paused"),
    );
    expect(result.current).toEqual({ seasons: [], pending: false });
    queryClient.clear();
  });

  it("is not pending once the capability read fails", async () => {
    stubServer({ capability: "fail", list: "ok" });
    const queryClient = newClient();
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.status).toBe(
        "error",
      ),
    );
    expect(result.current).toEqual({ seasons: [], pending: false });
    queryClient.clear();
  });
});
