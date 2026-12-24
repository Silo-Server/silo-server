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

  it("drops previously loaded rows when access changes and the new read fails", async () => {
    const client = await failedRefresh();
    await screen.findByText("Beacon");
    invalidateAccessDependentState(client, { allowDashboardRefetch: false });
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
});
