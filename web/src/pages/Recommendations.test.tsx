import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import { recKeys } from "@/hooks/queries/keys";
import Recommendations from "./Recommendations";

vi.mock("embla-carousel-react", () => ({ default: () => [null, undefined] }));

function showRecommendations() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

  render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <Recommendations />
      </QueryClientProvider>
    </MemoryRouter>,
  );

  return client;
}

describe("For You load failures", () => {
  it("keeps loaded recommendations available when a refresh fails", async () => {
    vi.stubGlobal("fetch", vi.fn<typeof fetch>().mockRejectedValue(new TypeError("offline")));
    const client = showRecommendations();
    await screen.findByText("Failed to load recommendations.");
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();

    const key = recKeys.discover();
    client.setQueryData(key, {
      rows: [
        {
          type: "recently_added",
          label: "Recently Added",
          items: [{ content_id: "movie-1", type: "movie", title: "Beacon" }],
        },
      ],
    });
    await client.invalidateQueries({ queryKey: key });

    expect(await screen.findByRole("alert")).toHaveTextContent("Couldn't refresh recommendations.");
    expect(screen.getByText("Beacon")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    client.clear();
  });

  afterEach(() => {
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
