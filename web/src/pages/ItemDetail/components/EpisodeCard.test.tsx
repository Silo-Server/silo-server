import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import type { EpisodeListItem, ItemDetail } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import { makeItemDetail } from "../itemDetail.test-support";
import EpisodeCard from "./EpisodeCard";

const mocks = vi.hoisted(() => ({ v2: vi.fn<(operation: string) => Promise<unknown>>() }));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));
vi.mock("@/api/v2/catalog", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/catalog")>()),
  catalogItemDetailFromV2: (detail: ItemDetail) => detail,
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: null }),
  useOptionalAuth: () => ({ user: null }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: null, hasSelectedProfile: false }),
}));
vi.mock("@/playback/watchPlaybackContext", () => ({
  useWatchPlaybackController: () => ({ startPlayback: vi.fn() }),
}));

const DETAIL = "GET /api/v2/catalog/items/{id}";
const ADD = "PUT /api/v2/watchlist/{item_id}";

const detail = (lists: { is_favorite: boolean; in_watchlist: boolean }) =>
  makeItemDetail("episode", { user_state: { played: false, ...lists } });

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

/** Answers `operation` with `answers` in turn; nothing else is answered. */
function serve(answers: Partial<Record<string, Promise<unknown>[]>>) {
  mocks.v2.mockImplementation(
    (operation) => answers[operation]?.shift() ?? new Promise(() => undefined),
  );
}

function renderCard(seed?: ItemDetail) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 120_000 } },
  });
  if (seed) client.setQueryData(catalogKeys.itemDetail("episode-1"), seed);
  const episode = {
    content_id: "episode-1",
    title: "Pilot",
    season_number: 1,
    episode_number: 1,
    files: [],
  } as unknown as EpisodeListItem;
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <EpisodeCard
          episode={episode}
          playbackEpisode={episode}
          current={false}
          preserveScroll={false}
          seriesId="series-1"
          overlayPrefs={null}
          quickActionMode="none"
          spoilerPrefs={{ hideImages: false, hideOverviews: false }}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

// A lone click, with no hover or focus before it, as a screen reader sends.
const toggleMenu = () => fireEvent.click(screen.getByRole("button", { name: "More actions" }));
const entries = () => screen.getAllByRole("menuitem").map((entry) => entry.textContent);

afterEach(() => {
  mocks.v2.mockReset();
  setAccessToken(null);
  setProfileId(null);
});

it("retries a failed list read in the open menu without moving its entries", async () => {
  const first = deferred<ItemDetail>();
  const second = deferred<ItemDetail>();
  serve({ [DETAIL]: [first.promise, second.promise] });
  renderCard();

  toggleMenu();
  expect(entries()).toEqual(["Mark Watched", "Loading…"]);

  first.reject(new Error("offline"));
  const tryAgain = await screen.findByRole("menuitem", { name: "Try Again" });
  tryAgain.focus();
  fireEvent.click(tryAgain);
  expect(await screen.findByRole("menuitem", { name: "Loading…" })).toBeInTheDocument();

  second.resolve(detail({ is_favorite: true, in_watchlist: true }));
  expect(await screen.findByRole("menuitem", { name: "Remove from Watchlist" })).toHaveFocus();
  expect(entries()).toEqual(["Mark Watched", "Remove from Watchlist"]);

  // Opened with everything known, it also offers to take the favorite off.
  fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("menu")).not.toBeInTheDocument());
  toggleMenu();
  expect(entries()).toEqual(["Mark Watched", "Remove from Favorites", "Remove from Watchlist"]);
});

// The write's rejection must end in the menu: vitest fails on an unhandled one.
it("still offers to add the episode after the write fails", async () => {
  setAccessToken("token");
  setProfileId("profile-a");
  const write = deferred<void>();
  serve({ [ADD]: [write.promise] });
  renderCard(detail({ is_favorite: false, in_watchlist: false }));

  toggleMenu();
  fireEvent.click(await screen.findByRole("menuitem", { name: "Add to Watchlist" }));
  await waitFor(() => expect(mocks.v2).toHaveBeenCalledWith(ADD, expect.anything()));
  write.reject(new Error("offline"));
  await waitFor(() => expect(screen.queryByRole("menu")).not.toBeInTheDocument());

  toggleMenu();
  const add = await screen.findByRole("menuitem", { name: "Add to Watchlist" });
  await waitFor(() => expect(add).not.toHaveAttribute("aria-disabled"));
});
