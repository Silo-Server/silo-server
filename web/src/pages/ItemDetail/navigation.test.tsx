import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Routes, Route } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import { catalogKeys } from "@/hooks/queries/keys";
import ItemDetail from "./index";
import { makeItemDetail } from "./itemDetail.test-support";

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: null }),
  useOptionalAuth: () => null,
}));
vi.mock("embla-carousel-react", () => ({ default: () => [null, undefined] }));
vi.mock("@/playback/watchPlaybackContext", async (original) => ({
  ...(await original<typeof import("@/playback/watchPlaybackContext")>()),
  useWatchPlaybackController: () => ({}),
}));
vi.mock("@/pages/watchtogether/DetailWatchTogether", () => ({
  useDetailWatchTogether: () => ({}),
  useSeriesDetailWatchTogether: () => ({}),
}));

afterEach(() => vi.unstubAllGlobals());

it("keeps the artwork and episode row mounted while switching selections", async () => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.stubGlobal("fetch", () => new Promise(() => {}));
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  const series = makeItemDetail("series", { title: "Coast", backdrop_url: "/coast.jpg" });
  const episodes = [1, 2].map((n) =>
    makeItemDetail("episode", {
      content_id: "e" + n,
      title: "Journey " + n,
      series_id: series.content_id,
      season_number: 1,
      episode_number: n,
    }),
  );
  client.setQueryData(catalogKeys.itemDetail(series.content_id), series);
  client.setQueryData(catalogKeys.seriesSeasons(series.content_id), {
    seasons: [1, 2].map((n) => ({ content_id: "s" + n, season_number: n, episode_count: 2 })),
  });
  client.setQueryData(catalogKeys.seasonEpisodes(series.content_id, 1), { episodes });
  client.setQueryData(catalogKeys.itemDetail("e1"), episodes[0]);
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/item/e1"]}>
        <Routes>
          <Route path="/item/:id" element={<ItemDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  const first = await screen.findByRole("heading", { name: /Journey 1/ }, { timeout: 4000 });
  const art = document.querySelector('img[src="/coast.jpg"]');
  const next = screen.getByText("Journey 2");
  fireEvent.click(next);
  await waitFor(() => expect(first.closest("[inert]")).not.toBeNull());
  expect(art?.isConnected).toBe(true);
  expect(next.isConnected).toBe(true);
  client.setQueryData(catalogKeys.itemDetail("e2"), episodes[1]);
  const second = await screen.findByRole("heading", { name: /Journey 2/ });
  expect(second.closest("[inert]")).toBeNull();
  expect(art?.isConnected).toBe(true);
  expect(next.isConnected).toBe(true);
  fireEvent.click(screen.getByText("Season 2"));
  await waitFor(() => expect(screen.queryByRole("heading", { name: /Journey 2/ })).toBeNull());
  expect(art?.isConnected).toBe(true);
});
