/** The sort menu's Default choice on a collection page: it drops the viewer's saved sort. */
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { render, renderHook, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { MemoryRouter, useLocation } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { captureProfileRequestContext, setAccessToken, setProfileId } from "@/api/client";
import { useClearCollectionSortPreference } from "@/hooks/queries/collections";
import { catalogKeys } from "@/hooks/queries/keys";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";
import getLibraryCollectionsOk from "../../../contracts/api/v2/fixtures/get_library_collections_ok.json";
import Catalog from "./Catalog";
import { buildLibraryCollectionCatalogHref } from "./catalogSearchParams";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("sonner", () => ({ toast: { error: vi.fn() } }));
vi.mock("@/hooks/queries/catalog", () => ({
  useCatalogWindow: () => ({ data: { title: "Oscar Winners", totalItems: 0, pages: new Map() } }),
}));
vi.mock("@/hooks/queries/shuffles", () => ({ useStartShuffle: () => ({}) }));
vi.mock("@/hooks/queries/history", () => ({ useRemoveHistory: () => ({}) }));
vi.mock("@/hooks/queries/useRequests", () => ({ useRequestFeatureStatus: () => ({}) }));
vi.mock("@/hooks/queries/watchlistTitles", () => ({ useWatchlistTitles: () => ({}) }));
vi.mock("@/hooks/useCollectionPageAccess", () => ({
  useCollectionPageAccess: () => ({ kind: "none" }),
}));
vi.mock("@/components/ItemGrid", () => ({ default: () => null }));

installV2Recorder();

const CLEAR = "DELETE /api/v2/collections/sort-preference";
const SAVE = "PUT /api/v2/collections/sort-preference";
const COLLECTION = buildLibraryCollectionCatalogHref("c1", undefined, 1);
const NAMED_DEFAULT = "Default (Release Date)";

beforeEach(() => {
  // jsdom has neither, and Radix's select calls both.
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.scrollIntoView ??= () => {};
  vi.mocked(toast.error).mockClear();
  setAccessToken("token");
  setProfileId("p-owner");
  const [collection] = getLibraryCollectionsOk.collections;
  v2Recorder.answer("GET /api/v2/library/{id}/collections", {
    ...getLibraryCollectionsOk,
    collections: [{ ...collection, sort_config: { field: "release_date", order: "desc" } }],
  });
  v2Recorder.answer("GET /api/v2/settings/values/effective", { items: [] });
  v2Recorder.answer(CLEAR, undefined);
  v2Recorder.answer(SAVE, {});
});

afterEach(() => {
  setAccessToken(null);
  setProfileId(null);
});

function Search() {
  return <output data-testid="search">{useLocation().search}</output>;
}

function open(path: string) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter initialEntries={[path]}>
        <Catalog />
        <Search />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const urlSort = () =>
  new URLSearchParams(screen.getByTestId("search").textContent ?? "").get("sort");

async function openSortMenu(showing: string) {
  await userEvent.click(
    screen.getAllByRole("combobox").find((menu) => menu.textContent === showing)!,
  );
}

async function pick(showing: string, option: string) {
  await openSortMenu(showing);
  await userEvent.click(await screen.findByRole("option", { name: option }));
}

it("clears the saved sort and drops the sort in the URL", async () => {
  open(`${COLLECTION}&sort=title&order=asc`);

  await pick("Title", NAMED_DEFAULT);

  await waitFor(() => expect(urlSort()).toBeNull());
  expect(v2Recorder.writes()).toEqual([
    expect.objectContaining({
      operation: CLEAR,
      query: { collection_kind: "library", collection_id: "c1" },
    }),
  ]);
});

it("keeps the current sort and says so when the reset fails", async () => {
  v2Recorder.answer(CLEAR, () => {
    throw new Error("offline");
  });
  open(`${COLLECTION}&sort=title&order=asc`);

  await pick("Title", NAMED_DEFAULT);

  await waitFor(() => expect(toast.error).toHaveBeenCalledOnce());
  expect(urlSort()).toBe("title");
});

it("keeps a sort picked while the reset is still being sent", async () => {
  let finishClear = () => {};
  v2Recorder.answer(CLEAR, () => new Promise<void>((resolve) => (finishClear = resolve)));
  open(`${COLLECTION}&sort=title&order=asc`);

  await pick("Title", NAMED_DEFAULT);
  await waitFor(() => expect(v2Recorder.callsOf(CLEAR)).toHaveLength(1));
  await pick("Title", "Year");
  finishClear();

  await waitFor(() => expect(v2Recorder.callsOf(SAVE)).toHaveLength(1));
  expect(v2Recorder.writes().map((call) => call.operation)).toEqual([CLEAR, SAVE]);
  expect(urlSort()).toBe("year");
});

it("offers no Default on the watchlist, whose list order is its default", async () => {
  open("/catalog?source=watchlist");

  await openSortMenu("List Order");

  expect(await screen.findByRole("option", { name: "Title" })).toBeVisible();
  expect(screen.queryByRole("option", { name: /^Default/ })).not.toBeInTheDocument();
});

it("reads the list again when the reset lands during its first load", async () => {
  const collection = { source: "library_collection", collection_id: "c1", limit: 60 };
  const lists = [new Promise<string>(() => {}), Promise.resolve("default order")];
  const read = vi.fn(() => lists[read.mock.calls.length - 1]);
  const unaffected = vi.fn(() => new Promise<string>(() => {}));
  const client = new QueryClient();
  const { result } = renderHook(
    () => ({
      list: useQuery({
        queryKey: catalogKeys.list({ ...collection, uses_source_order: true }),
        queryFn: read,
      }),
      sorted: useQuery({
        queryKey: catalogKeys.list({ ...collection, uses_source_order: false }),
        queryFn: unaffected,
      }),
      item: useQuery({ queryKey: catalogKeys.itemDetail("i1"), queryFn: unaffected }),
      clear: useClearCollectionSortPreference(),
    }),
    {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );

  await result.current.clear({
    collection_kind: "library",
    collection_id: "c1",
    profileAuth: captureProfileRequestContext()!,
  });

  await waitFor(() => expect(result.current.list.data).toBe("default order"));
  expect(unaffected).toHaveBeenCalledTimes(2);
});
