import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import { invalidateAccessDependentState } from "@/components/realtimeCatalogInvalidation";
import { RealtimeConnectionStateContext } from "@/components/realtimeEventsContext";
import { recKeys } from "@/hooks/queries/keys";
import Recommendations from "./Recommendations";

vi.mock("embla-carousel-react", () => ({ default: () => [null, undefined] }));

function showRecommendations(
  live = true,
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
) {
  setAccessToken("test-session");
  setProfileId("family");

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
  async function failedRefresh(live = true, failure = "same") {
    let loaded = false;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const url = input instanceof Request ? input.url : String(input);
        if (url.includes("/recommendations/discover")) {
          if (!loaded) {
            loaded = true;
            return Response.json(
              {
                items: [
                  {
                    type: "recently_added",
                    title: "Recently Added",
                    items: [{ content_id: "movie-1", type: "movie", title: "Beacon" }],
                  },
                ],
              },
              { headers: { "X-Silo-Discover-Scope": "scope-one" } },
            );
          }
          if (failure === "malformed") return new Response("{", { status: 200 });
          if (failure === "denied") {
            failure = "offline";
            return Response.json({ status: 403, title: "Forbidden" }, { status: 403 });
          }
          if (failure !== "offline") {
            const headers = new Headers();
            if (failure !== "missing")
              headers.set("X-Silo-Discover-Scope", failure === "same" ? "scope-one" : "scope-two");
            return Response.json(
              { type: "about:blank", status: 503, title: "Unavailable" },
              { status: 503, headers },
            );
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

  it("refetches after leaving during a retry without flashing the empty state", async () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: 1, retryDelay: 60_000 } },
    });
    let reads = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const url = input instanceof Request ? input.url : String(input);
        if (!url.includes("/recommendations/discover"))
          return Response.json({ top_genres: [], favorite_directors: [] });
        reads++;
        if (reads === 2) return new Response("{", { status: 200 });
        return Response.json({
          items: [
            {
              type: "recently_added",
              title: "Recently Added",
              items: [
                {
                  content_id: "movie-1",
                  type: "movie",
                  title: reads === 1 ? "Beacon" : "Refreshed",
                },
              ],
            },
          ],
        });
      }),
    );
    showRecommendations(true, client);
    await screen.findByText("Beacon");
    void client.invalidateQueries({ queryKey: recKeys.discover() });
    await waitFor(() => expect(screen.queryByText("Beacon")).toBeNull());
    expect(screen.queryByText("Nothing to show yet")).toBeNull();
    cleanup();
    showRecommendations(true, client);
    await screen.findByText("Refreshed");
    client.clear();
  });

  it("does not restore a denied result on a later network error", async () => {
    const client = await failedRefresh(true, "denied");
    await screen.findByRole("button", { name: "Retry" });
    await client.invalidateQueries({ queryKey: recKeys.discover() });
    expect(screen.queryByText("Beacon")).toBeNull();
    expect(client.getQueriesData({ queryKey: recKeys.discover() })[0]?.[1]).toEqual({ rows: [] });
    client.clear();
  });

  it.each(["changed", "missing", "offline", "malformed"])(
    "requires a new read when the refresh cannot confirm the loaded scope (%s)",
    async (failure) => {
      const client = await failedRefresh(true, failure);
      await screen.findByRole("button", { name: "Retry" });
      expect(screen.queryByText("Beacon")).toBeNull();
      const query = client.getQueryCache().find({ queryKey: recKeys.discover(), exact: false });
      expect(query?.isStaleByTime(300_000)).toBe(true);
      client.clear();
    },
  );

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

  it.each(["immediate", "after render"])(
    "hides paused rows through reconnect (%s)",
    async (resume) => {
      const client = await failedRefresh(false);
      expect(await screen.findByRole("alert")).toHaveTextContent(
        "Couldn't refresh recommendations.",
      );
      expect(screen.getByText("Beacon")).toBeTruthy();

      let finish!: (response: Response) => void;
      const resumed = new Promise<Response>((resolve) => {
        finish = resolve;
      });
      const fetch = vi.fn(() => resumed);
      vi.stubGlobal("fetch", fetch);
      onlineManager.setOnline(false);
      void client.invalidateQueries({ queryKey: recKeys.discover() });
      if (resume === "after render") {
        await screen.findByRole("button", { name: "Retry" });
        expect(screen.queryByText("Beacon")).toBeNull();
      }
      await act(async () => onlineManager.setOnline(true));
      await waitFor(() => expect(fetch).toHaveBeenCalled());
      await waitFor(() => expect(screen.queryByRole("button", { name: "Retry" })).toBeNull());
      expect(screen.queryByText("Beacon")).toBeNull();
      finish(Response.json({ status: 403, title: "Denied" }, { status: 403 }));
      await screen.findByRole("button", { name: "Retry" });
      expect(screen.queryByText("Beacon")).toBeNull();
      client.clear();
    },
  );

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
