import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, renderHook, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { ItemDetail } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import { useToggleWatchlist } from "@/hooks/queries/watchlist";
import ItemPage from "./index";
import { makeItemDetail } from "./itemDetail.test-support";

// Exercise the route's loading, error and content decisions without mounting
// the player or the rest of the title's sections.
vi.mock("@/pages/itemDetailRoute", () => {
  const load = async () => ({ default: ({ item }: { item: ItemDetail }) => <h1>{item.title}</h1> });
  return { ITEM_CONTENT_IMPORTS: { movie: load, series: load } };
});
vi.mock("./useThemeMusic", () => ({ useThemeMusic: () => {} }));
vi.mock("@/hooks/useShowAdvisoryAge", () => ({ useShowAdvisoryAge: () => false }));
vi.mock("@/hooks/queries/libraries", () => ({
  useAvailableUserLibraries: () => ({}),
  useUserLibraries: () => ({}),
}));

beforeEach(() => {
  setAccessToken("token");
  setProfileId("profile-a");
});

afterEach(() => {
  setProfileId(null);
  setAccessToken(null);
  vi.unstubAllGlobals();
});

function setup(id: string) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  const { result } = renderHook(
    () => ({ toggle: useToggleWatchlist(id), other: useToggleWatchlist("movie-2") }),
    {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  const open = (itemId: string) =>
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[`/item/${itemId}`]}>
          <Routes>
            <Route path="/item/:id" element={<ItemPage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );
  return { client, result, open };
}

it("restarts the first detail read on failure while another title's write is pending", async () => {
  const { result, open } = setup("movie-1");
  let fail!: () => void;
  let finishOther!: () => void;
  const reads = vi
    .fn(async () => Response.json(makeItemDetail("movie", { title: "Pilot" })))
    .mockReturnValueOnce(new Promise(() => undefined));
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/watchlist/movie-1")) {
      return new Promise((resolve) => (fail = () => resolve(new Response(null, { status: 503 }))));
    }
    if (url.endsWith("/watchlist/movie-2")) {
      return new Promise(
        (resolve) => (finishOther = () => resolve(new Response(null, { status: 204 }))),
      );
    }
    return reads();
  });
  await act(async () => {
    result.current.toggle.mutate(false);
    result.current.other.mutate(false);
  });
  open("movie-1");
  await waitFor(() => expect(reads).toHaveBeenCalledOnce());
  await act(async () => fail());
  expect(await screen.findByRole("heading", { name: "Pilot" })).toBeInTheDocument();
  expect(result.current.other.isPending).toBe(true);
  await act(async () => finishOther());
  await waitFor(() => expect(reads).toHaveBeenCalledTimes(3));
});

it("keeps a direct season page on a failed series refresh until a 404 removes it", async () => {
  const { client, result, open } = setup("series-1");
  const parent = catalogKeys.itemDetail("series-1");
  client.setQueryData(parent, makeItemDetail("series", { title: "The Series" }));
  client.setQueryData(
    catalogKeys.itemDetail("season-1"),
    makeItemDetail("season", { series_id: "series-1" }),
  );
  vi.stubGlobal("fetch", async () => new Response(null, { status: 503 }));
  open("season-1");
  const title = await screen.findByRole("heading", { name: "The Series" });
  await act(async () => result.current.toggle.mutate(false));
  await waitFor(() => expect(client.getQueryState(parent)?.status).toBe("error"));
  expect(title).toBeInTheDocument();

  vi.stubGlobal("fetch", async () =>
    Response.json({ status: 404, title: "Not found", type: "about:blank" }, { status: 404 }),
  );
  await act(() => client.invalidateQueries({ queryKey: parent }));
  await screen.findByRole("heading", { name: "This item isn't available" });
  expect(title).not.toBeInTheDocument();
});
