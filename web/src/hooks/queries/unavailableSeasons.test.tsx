import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { useCatalogSeriesUnavailableSeasons } from "./catalogRead";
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
}: {
  capability: Record<string, unknown> | "fail";
  list: "ok" | "fail";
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
        return list === "ok"
          ? json({ items: [season2] })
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
    await waitFor(() => expect(result.current.map((s) => s.content_id)).toEqual(["season-2"]));
    expect(urls.find((url) => url.includes("/unavailable-seasons"))).toContain("today=2027-01-06");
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
    expect(result.current).toEqual([]);
    expect(urls.some((url) => url.includes("/unavailable-seasons"))).toBe(false);
    queryClient.clear();
  });

  it("shows nothing when the capability read or the list fails", async () => {
    stubServer({ capability: "fail", list: "ok" });
    let queryClient = newClient();
    let { result } = setup(queryClient);
    await waitFor(() =>
      expect(queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.status).toBe(
        "error",
      ),
    );
    expect(result.current).toEqual([]);
    queryClient.clear();

    stubServer({ capability: { state: "available", unavailable_seasons: true }, list: "fail" });
    queryClient = newClient();
    ({ result } = setup(queryClient));
    await waitFor(() =>
      expect(
        queryClient.getQueryCache().findAll({ queryKey: ["catalog", "series", "series-1"] })[0]
          ?.state.status,
      ).toBe("error"),
    );
    expect(result.current).toEqual([]);
    queryClient.clear();
  });
});
