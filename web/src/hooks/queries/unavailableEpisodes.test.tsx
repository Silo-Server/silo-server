import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { useCatalogItemUnavailableEpisodes } from "./catalogRead";
import { catalogKeys } from "./keys";

const listed = {
  content_id: "episode-5",
  season_number: 1,
  episode_number: 5,
  title: "Five",
  air_date: "2005-04-01",
};

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function stubServer({ capability, list }: { capability: string | "fail"; list: "ok" | "fail" }) {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input) => {
      const url = String(input instanceof Request ? input.url : input);
      urls.push(url);
      if (url.includes("/capabilities/unavailable-episodes")) {
        if (capability === "fail") {
          return json({ type: "about:blank", title: "boom", status: 500 }, 500);
        }
        return json({ state: capability, allowed: true, revision: "1" });
      }
      if (url.includes("/unavailable-episodes")) {
        return list === "ok"
          ? json({ items: [listed] })
          : json({ type: "about:blank", title: "boom", status: 500 }, 500);
      }
      return json({}, 404);
    }),
  );
  return urls;
}

function setup(queryClient: QueryClient, id = "season-1", libraryId?: number) {
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return renderHook(() => useCatalogItemUnavailableEpisodes(id, libraryId), {
    wrapper,
  });
}

describe("useCatalogItemUnavailableEpisodes", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => vi.unstubAllGlobals());

  it("lists the season's unavailable episodes when the server offers them", async () => {
    stubServer({ capability: "available", list: "ok" });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { result } = setup(queryClient);
    await waitFor(() => expect(result.current.map((e) => e.content_id)).toEqual(["episode-5"]));
    queryClient.clear();
  });

  it("does not call the list when the capability is not available", async () => {
    const urls = stubServer({ capability: "unsupported", list: "ok" });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.status).toBe(
        "success",
      ),
    );
    expect(urls.filter((u) => u.includes("/catalog/items/"))).toEqual([]);
    expect(result.current).toEqual([]);
    queryClient.clear();
  });

  it("shows nothing once a capability refresh fails, even with a cached yes", async () => {
    stubServer({ capability: "fail", list: "ok" });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    queryClient.setQueryData(catalogKeys.unavailableEpisodesCapability(), {
      episodes: true,
      seasons: true,
    });
    queryClient.setQueryData(catalogKeys.itemUnavailableEpisodes("season-1"), {
      episodes: [listed],
    });
    await queryClient.invalidateQueries({ queryKey: catalogKeys.unavailableEpisodesCapability() });
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.status).toBe(
        "error",
      ),
    );
    expect(result.current).toEqual([]);
    queryClient.clear();
  });

  it("lists the season as the library it is viewed in presents it", async () => {
    const urls = stubServer({ capability: "available", list: "ok" });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { result } = setup(queryClient, "season-1", 7);
    await waitFor(() => expect(result.current).toHaveLength(1));
    expect(urls.find((u) => u.includes("/unavailable-episodes?"))).toContain("library_id=7");
    expect(
      queryClient.getQueryData(catalogKeys.itemUnavailableEpisodes("season-1", 7)),
    ).toBeTruthy();
    queryClient.clear();
  });

  it("asks the server nothing without a season id", async () => {
    const urls = stubServer({ capability: "available", list: "ok" });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { result } = setup(queryClient, "");
    expect(
      queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.fetchStatus,
    ).not.toBe("fetching");
    expect(urls).toEqual([]);
    expect(result.current).toEqual([]);
    queryClient.clear();
  });

  it("shows nothing once a refetch fails, even with cached episodes", async () => {
    stubServer({ capability: "available", list: "fail" });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    queryClient.setQueryData(catalogKeys.itemUnavailableEpisodes("season-1"), {
      episodes: [listed],
    });
    const { result } = setup(queryClient);
    await waitFor(() =>
      expect(
        queryClient.getQueryState(catalogKeys.itemUnavailableEpisodes("season-1"))?.status,
      ).toBe("error"),
    );
    expect(result.current).toEqual([]);
    queryClient.clear();
  });
});
