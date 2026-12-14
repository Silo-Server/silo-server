import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import { invalidateAccessDependentState } from "@/components/realtimeCatalogInvalidation";
import { RealtimeConnectionStateContext } from "@/components/realtimeEventsContext";
import { recKeys } from "@/hooks/queries/keys";
import Recommendations from "./Recommendations";

vi.mock("embla-carousel-react", () => ({ default: () => [null, undefined] }));

function showRecommendations(live = true) {
  setAccessToken("test-session");
  setProfileId("family");
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

  render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <RealtimeConnectionStateContext.Provider value={live ? "live" : "disconnected"}>
          <Recommendations />
        </RealtimeConnectionStateContext.Provider>
      </QueryClientProvider>
    </MemoryRouter>,
  );

  return client;
}

describe("For You load failures", () => {
  async function failedRefresh(live = true, denied = false) {
    let loaded = false;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const url = input instanceof Request ? input.url : String(input);
        if (url.includes("/recommendations/discover")) {
          if (!loaded) {
            loaded = true;
            return Response.json({
              items: [
                {
                  type: "recently_added",
                  title: "Recently Added",
                  items: [{ content_id: "movie-1", type: "movie", title: "Beacon" }],
                },
              ],
            });
          }
          if (denied) {
            denied = false;
            return Response.json({ status: 403, title: "Forbidden" }, { status: 403 });
          }
        }
        throw new TypeError("offline");
      }),
    );
    const client = showRecommendations(live);
    await screen.findByText("Beacon");
    await client.invalidateQueries({ queryKey: recKeys.discover() });
    return client;
  }

  it("does not restore a denied result on a later network error", async () => {
    const client = await failedRefresh(true, true);
    await screen.findByRole("button", { name: "Retry" });
    await client.invalidateQueries({ queryKey: recKeys.discover() });
    expect(screen.queryByText("Beacon")).toBeNull();
    expect(client.getQueriesData({ queryKey: recKeys.discover() })[0]?.[1]).toEqual({ rows: [] });
    client.clear();
  });

  it("keeps loaded recommendations available when a refresh fails", async () => {
    const client = await failedRefresh();

    expect(await screen.findByRole("alert")).toHaveTextContent("Couldn't refresh recommendations.");
    expect(screen.getByText("Beacon")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    client.clear();
  });

  it("drops previously loaded rows when access changes and the new read fails", async () => {
    const client = await failedRefresh();
    await screen.findByText("Beacon");
    invalidateAccessDependentState(client, { allowDashboardRefetch: false });
    await screen.findByRole("button", { name: "Retry" });
    expect(screen.queryByText("Beacon")).toBeNull();
    client.clear();
  });

  it("requires a fresh read when access updates cannot be confirmed", async () => {
    const client = await failedRefresh(false);
    await screen.findByRole("button", { name: "Retry" });
    expect(screen.queryByText("Beacon")).toBeNull();
    client.clear();
  });

  afterEach(() => {
    setProfileId(null);
    setAccessToken(null);
    cleanup();
    onlineManager.setOnline(true);
    vi.unstubAllGlobals();
  });

  // Offline, the first read is paused rather than failed. It must read as a
  // load that can be retried, never as a library with nothing to recommend.
  it("shows the load error with Retry, not the empty state", async () => {
    const fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal("fetch", fetchMock);
    onlineManager.setOnline(false);
    const client = showRecommendations();

    expect(await screen.findByText("Failed to load recommendations.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    expect(screen.queryByText("Nothing to show yet")).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
    client.clear();
  });
});
