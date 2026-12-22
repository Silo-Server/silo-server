import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, within, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import { catalogKeys } from "@/hooks/queries/keys";
import ItemDetail from "./index";
import { makeFileVersion, makeItemDetail } from "./itemDetail.test-support";

const permissions = vi.hoisted(() => [] as string[]);
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: permissions.length ? { permissions } : null }),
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

afterEach(() => {
  permissions.length = 0;
  vi.unstubAllGlobals();
});

async function openSeries(count = 2, previousEpisode?: string) {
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
  const series = makeItemDetail("series", {
    title: "Coast",
    play_content_id: "e2",
    backdrop_url: "/coast.jpg",
  });
  const episodes = Array.from({ length: count }, (_, i) => i + 1).map((n) =>
    makeItemDetail("episode", {
      content_id: "e" + n,
      title: "Journey " + n,
      series_id: series.content_id,
      season_number: 1,
      episode_number: n,
      versions: permissions.length
        ? [makeFileVersion({ file_path: "Journey.mkv", audio_tracks: [{ language: "eng" }] })]
        : [],
    }),
  );
  client.setQueryData(catalogKeys.itemDetail(series.content_id), series);
  client.setQueryData(catalogKeys.seriesSeasons(series.content_id), {
    seasons: [1, 2].map((n) => ({ content_id: "s" + n, season_number: n, episode_count: count })),
  });
  client.setQueryData(catalogKeys.seasonEpisodes(series.content_id, 1), { episodes });
  client.setQueryData(catalogKeys.itemDetail("e1"), episodes[0]);
  const router = createMemoryRouter([{ path: "/item/:id", element: <ItemDetail /> }], {
    initialEntries: [
      ...(previousEpisode
        ? [
            {
              pathname: "/item/" + previousEpisode,
              state: { episodeSeriesId: series.content_id, episodeSeasonNumber: 1 },
            },
          ]
        : []),
      "/item/e1",
    ],
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  const first = await screen.findByRole("heading", { name: /Journey 1/ }, { timeout: 4000 });
  return { first, episodes, client, router };
}

it("keeps the artwork and episode row mounted while switching selections", async () => {
  const { first, episodes, client } = await openSeries();
  const art = document.querySelector('img[src="/coast.jpg"]');
  const next = screen.getByText("Journey 2");
  const status = screen.getByRole("status");
  fireEvent.click(next);
  await waitFor(() => expect(first.closest("[inert]")).not.toBeNull());
  expect(next.closest("a")?.getAttribute("aria-current")).toBe("true");
  expect(status.textContent).toBe("Loading item details");
  expect(status.closest("[inert]")).toBeNull();
  expect(art?.isConnected).toBe(true);
  expect(next.isConnected).toBe(true);
  client.setQueryData(catalogKeys.itemDetail("e2"), episodes[1]);
  const second = await screen.findByRole("heading", { name: /Journey 2/ });
  expect(second.closest("[inert]")).toBeNull();
  expect(status.textContent).toBe("");
  expect(art?.isConnected).toBe(true);
  expect(next.isConnected).toBe(true);
  fireEvent.click(screen.getByText("Season 2"));
  await waitFor(() => expect(screen.queryByRole("heading", { name: /Journey 2/ })).toBeNull());
  expect(art?.isConnected).toBe(true);
});

it("returns to the selected episode after browsing a different page", async () => {
  const { client, episodes } = await openSeries(51);
  client.setQueryData(catalogKeys.itemDetail("e2"), episodes[1]);
  fireEvent.click(screen.getByText("51"));
  expect(screen.getByText("Journey 51")).toBeTruthy();
  fireEvent.click(screen.getByText("S01E02"));
  await screen.findByRole("heading", { name: /Journey 2/ });
  expect(screen.queryByText("Journey 51")).toBeNull();
  expect(screen.getByText("Journey 2").closest("a")?.getAttribute("aria-current")).toBe("true");
});

it("keeps the active season pill in place when leaving an episode in that season", async () => {
  const { first } = await openSeries();
  const pill = screen.getByText("Season 1").closest("a")!;
  const scrollBy = vi.fn();
  vi.stubGlobal("scrollBy", scrollBy);
  vi.spyOn(pill, "getBoundingClientRect").mockImplementation(
    () => new DOMRect(0, first.isConnected ? 200 : 260, 80, 40),
  );
  fireEvent.click(pill);
  await waitFor(() => expect(scrollBy).toHaveBeenCalledWith({ top: 60, behavior: "instant" }));
});

it("lets media info finish closing before the episode changes", async () => {
  permissions.push("metadata_curation");
  await openSeries();
  fireEvent.click(screen.getByRole("button", { name: /View media info for/ }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  expect(dialog.dataset.state).toBe("closed");
});

it("returns to the cached season from the episode header", async () => {
  const { first } = await openSeries();
  const pill = screen.getByText("Season 1");
  fireEvent.click(screen.getByText(/Back to Coast/));
  await waitFor(() => expect(first.isConnected).toBe(false));
  expect(pill.isConnected).toBe(true);
});

it("keeps the series visible when opening a combined episode from its part", async () => {
  const { client, episodes, first } = await openSeries();
  client.setQueryData(catalogKeys.seasonEpisodes("series-1", 1), {
    episodes: [
      {
        ...episodes[0],
        content_id: "combined",
        title: "Both",
        episode_number: 0,
        episode_number_end: 1,
        spanned_episodes: [{ content_id: "e1", episode_number: 1, title: "Journey 1" }],
      },
    ],
  });
  fireEvent.click(await screen.findByText(/Part of /));
  await waitFor(() => expect(first.closest("[inert]")).not.toBeNull());
  expect(first.isConnected).toBe(true);
});

it("suspends the previous media dialog while the next episode loads", async () => {
  permissions.push("metadata_curation");
  const { first } = await openSeries();
  const next = screen.getByText("Journey 2");
  fireEvent.click(screen.getByRole("button", { name: /View media info for/ }));
  await screen.findByRole("dialog");
  fireEvent.click(next);
  await waitFor(() => expect(first.closest("[inert]")).not.toBeNull());
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("does not restore season focus after an episode supersedes the pending scroll", async () => {
  const { client, episodes, first } = await openSeries();
  client.setQueryData(catalogKeys.itemDetail("e2"), episodes[1]);
  const pill = screen.getByText("Season 1").closest("a")!;
  vi.stubGlobal(
    "requestAnimationFrame",
    vi.fn(() => 42),
  );
  fireEvent.click(pill);
  await waitFor(() => expect(first.isConnected).toBe(false));
  const next = screen.getByText("Journey 2").closest("a")!;
  next.focus();
  fireEvent.click(next);
  await screen.findByRole("heading", { name: /Journey 2/ });
  expect(document.activeElement === next).toBe(true);
});

it("waits for the next episode before letting curators start an order edit", async () => {
  permissions.push("metadata_curation");
  const { client, first, episodes, router } = await openSeries(3, "e3");
  client.setQueryData(["episode-order", "series-1", "choice"], {
    library_provider: "tvdb",
    choice: { provider: "tvdb", layout: "seasons", order_id: "", file_order: "" },
  });
  fireEvent.click(screen.getByText("Journey 2"));
  await waitFor(() => expect(first.closest("[inert]")).not.toBeNull());
  const change = await screen.findByRole("button", { name: "Change" });
  expect(change.hasAttribute("disabled")).toBe(true);
  client.setQueryData(catalogKeys.itemDetail("e2"), episodes[1]);
  await screen.findByRole("heading", { name: /Journey 2/ });
  fireEvent.click(change);
  await screen.findByRole("dialog", { name: /Episode Order/i });

  await act(() => router.navigate(-1));
  await waitFor(() => expect(change.hasAttribute("disabled")).toBe(true));
  expect(screen.queryByRole("dialog", { name: /Episode Order/i })).toBeNull();
  client.setQueryData(catalogKeys.itemDetail("e3"), episodes[2]);
  await screen.findByRole("dialog", { name: /Episode Order/i });
  expect(change.hasAttribute("disabled")).toBe(false);
});

it.each([
  { trigger: /^More actions$/, role: "menu" },
  { trigger: /^Subs/, role: "dialog" },
  { trigger: /^Audio/, role: "dialog" },
])("suspends the previous episode's $trigger portal while switching", async ({ trigger, role }) => {
  permissions.push("metadata_curation");
  const { first } = await openSeries();
  const next = screen.getByText("Journey 2");
  const button = within(first.closest("section")!).getByRole("button", { name: trigger });
  fireEvent.click(button);
  if (role === "menu") fireEvent.click(screen.getByText("Manage"));
  expect(screen.getAllByRole(role)).toHaveLength(role === "menu" ? 2 : 1);
  fireEvent.click(next);
  await waitFor(() => expect(first.closest("[inert]")).not.toBeNull());
  expect(screen.queryAllByRole(role)).toHaveLength(0);
  expect(button.getAttribute("aria-expanded")).toBe("false");
  const previous = screen.getByText("Journey 1").closest("a")!;
  previous.focus();
  fireEvent.click(previous);
  await waitFor(() => expect(first.closest("[inert]")).toBeNull());
  expect(screen.queryAllByRole(role)).toHaveLength(0);
  expect(document.activeElement === previous).toBe(true);
});

it("discards the season focus request if an episode wins before the pill commits", async () => {
  const { client, episodes } = await openSeries();
  client.setQueryData(catalogKeys.itemDetail("e2"), episodes[1]);
  const pill = screen.getByText("Season 1").closest("a")!;
  const next = screen.getByText("Journey 2").closest("a")!;
  act(() => {
    fireEvent.click(pill);
    next.focus();
    fireEvent.click(next);
  });
  await screen.findByRole("heading", { name: /Journey 2/ });
  expect(document.activeElement === next).toBe(true);
});
