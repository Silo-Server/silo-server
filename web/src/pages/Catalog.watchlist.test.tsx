import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { catalogKeys } from "@/hooks/queries/keys";
import Catalog from "./Catalog";

type Args = { body?: { source?: string; type?: string } };

const mocks = vi.hoisted(() => ({
  v2: vi.fn<(operation: string, args?: Args) => Promise<unknown>>(),
}));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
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
// The filter bar and the cards have their own reads; the page's part is what it says about them.
vi.mock("@/components/catalog/CatalogFiltersPanel", () => ({ default: () => null }));
vi.mock("@/components/ItemCard", () => ({
  default: ({ item }: { item: { title: string } }) => <p>{item.title}</p>,
}));

type Answer = () => Promise<unknown>;
const list = (count: number, title = "Saved") => ({
  items: Array.from({ length: count }, (_, i) => ({
    content_id: `${title}-${i}`,
    type: "episode",
    title: `${title} ${i}`,
  })),
  total: count,
  total_exact: true,
  page: { has_more: false },
});
const failed: Answer = () => Promise.reject(new Error("unavailable"));

let titles: Answer;
let episodes: Answer;
// jsdom lays nothing out, so the grid and the row have nothing to observe.
class InertObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}
beforeEach(() => {
  vi.stubGlobal("ResizeObserver", InertObserver);
  vi.stubGlobal("IntersectionObserver", InertObserver);
  vi.stubGlobal("matchMedia", (media: string) => ({
    matches: false,
    media,
    addEventListener: () => {},
    removeEventListener: () => {},
  }));
  mocks.v2.mockImplementation((operation, args) =>
    operation === "POST /api/v2/catalog/query"
      ? args?.body?.type === "episode"
        ? episodes()
        : titles()
      : new Promise(() => undefined),
  );
});
afterEach(() => {
  // The shared setup unmounts after this, so the stubs have to outlive the page.
  cleanup();
  vi.unstubAllGlobals();
  onlineManager.setOnline(true);
  mocks.v2.mockReset();
});

function openWatchlist(retry = 0, filters = "") {
  const client = new QueryClient({ defaultOptions: { queries: { retry, retryDelay: 0 } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[`/catalog?source=watchlist${filters}`]}>
        <Catalog />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return client;
}
const EPISODES_FAILED = "Couldn't load episodes.";
const count = () => screen.getByRole("status").textContent;
const saysEmpty = () => screen.queryByText("No items found.") !== null;

it.each([
  ["", null, null],
  ["&sort=release_date&order=asc", "release_date", "asc"],
  ["&sort=latest_episode_added&order=desc", "title", "asc"],
])("keeps episode filters and ordering in Explore all with %s", async (filters, sort, order) => {
  titles = async () => list(0);
  episodes = async () => ({ ...list(1), total: 20, page: { has_more: true } });
  openWatchlist(0, `&library_id=7&q=Pilot${filters}`);
  const link = await screen.findByRole("link", { name: "Explore all Episodes" });
  const params = new URL((link as HTMLAnchorElement).href).searchParams;
  expect(Object.fromEntries(params)).toMatchObject({
    source: "watchlist",
    type: "episode",
    library_id: "7",
    q: "Pilot",
  });
  expect(params.get("sort")).toBe(sort);
  expect(params.get("order")).toBe(order);
  const row = mocks.v2.mock.calls.find(([, args]) => args?.body?.type === "episode");
  expect(row?.[1]?.body).toMatchObject({
    sort: sort ?? undefined,
    order: order ?? undefined,
    library_id: "7",
    q: "Pilot",
  });
});

it("shows the episodes row while titles are ready and hides it once known empty", async () => {
  let finish!: () => void;
  titles = async () => list(1);
  episodes = () => new Promise((resolve) => (finish = () => resolve(list(0))));
  const client = openWatchlist();
  await waitFor(() => expect(client.isFetching({ queryKey: catalogKeys.all })).toBe(1));
  expect(await screen.findByRole("heading", { name: "Episodes" })).toBeInTheDocument();
  expect(count()).toBe("");

  await act(async () => finish());
  await waitFor(() => expect(count()).toBe("1 result"));
  expect(screen.queryByRole("heading", { name: "Episodes" })).not.toBeInTheDocument();
});

it("says the episodes failed, not that the watchlist is empty, and recovers", async () => {
  titles = async () => list(0);
  episodes = failed;
  openWatchlist();
  await screen.findByText(EPISODES_FAILED);
  expect(saysEmpty()).toBe(false);
  expect(count()).toBe("");

  episodes = async () => list(0);
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  await waitFor(() => expect(saysEmpty()).toBe(true));
  expect(count()).toBe("0 results");
});

it("says the same when the connection drops before the episodes load", async () => {
  titles = async () => list(0);
  // The retry of a read that failed offline waits for the connection.
  episodes = () => {
    onlineManager.setOnline(false);
    return failed();
  };
  openWatchlist(1);
  await screen.findByText(EPISODES_FAILED);
  expect(saysEmpty()).toBe(false);
  expect(count()).toBe("");
});

it("keeps the episodes it has but drops the count when a refresh fails", async () => {
  titles = async () => list(0);
  episodes = async () => list(2, "Pilot");
  const client = openWatchlist();
  await waitFor(() => expect(count()).toBe("2 results"));

  episodes = failed;
  await act(() => client.invalidateQueries({ queryKey: catalogKeys.all }));
  await screen.findByText(EPISODES_FAILED);
  expect(screen.getByText("Pilot 0")).toBeInTheDocument();
  expect(count()).toBe("");
});

it("gives no count of episodes alone when the titles fail", async () => {
  titles = failed;
  episodes = async () => list(2, "Pilot");
  openWatchlist();
  await screen.findByText("Pilot 0");
  await screen.findByRole("alert");
  expect(count()).toBe("");
});
