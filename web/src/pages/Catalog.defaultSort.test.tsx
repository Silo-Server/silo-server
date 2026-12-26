/** The sort menu's Default choice on a collection page: it removes the viewer's saved sort. */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";
import getLibraryCollectionsOk from "../../../contracts/api/v2/fixtures/get_library_collections_ok.json";
import queryCatalogItemsOk from "../../../contracts/api/v2/fixtures/query_catalog_items_ok.json";
import Catalog from "./Catalog";
import { buildLibraryCollectionCatalogHref } from "./catalogSearchParams";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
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
const QUERY = "POST /api/v2/catalog/query";
const SAVE = "PUT /api/v2/collections/sort-preference";
const COLLECTION = buildLibraryCollectionCatalogHref("c1", undefined, 1);
const NAMED_DEFAULT = "Default (Release Date)";

beforeEach(() => {
  // jsdom has neither, and Radix's select calls both.
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.scrollIntoView ??= () => {};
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

it("reads the list again once the reset is stored, not the one that started before it", async () => {
  let finishClear = () => {};
  v2Recorder.answer(CLEAR, () => new Promise<void>((resolve) => (finishClear = resolve)));
  // Answers the sorted list, then leaves the first unsorted read hanging.
  const unsorted = () =>
    v2Recorder.callsOf(QUERY).filter((call) => !(call.body as { sort?: string }).sort);
  v2Recorder.answer(QUERY, () =>
    unsorted().length === 1 ? new Promise(() => {}) : queryCatalogItemsOk,
  );
  open(`${COLLECTION}&sort=title&order=asc`);

  await pick("Title", NAMED_DEFAULT);

  await waitFor(() => expect(unsorted()).toHaveLength(1));
  expect(urlSort()).toBeNull();
  finishClear();
  await waitFor(() => expect(unsorted()).toHaveLength(2));
  expect(v2Recorder.writes()).toEqual([
    expect.objectContaining({
      operation: CLEAR,
      query: { collection_kind: "library", collection_id: "c1" },
    }),
  ]);
});

it("saves a sort picked during a reset after it", async () => {
  let finishClear = () => {};
  v2Recorder.answer(CLEAR, () => new Promise<void>((resolve) => (finishClear = resolve)));
  v2Recorder.answer(QUERY, { ...queryCatalogItemsOk, effective_sort: undefined });
  open(`${COLLECTION}&sort=title&order=asc`);

  await pick("Title", NAMED_DEFAULT);
  await waitFor(() => expect(v2Recorder.callsOf(CLEAR)).toHaveLength(1));
  await pick("Collection Order", "Year");
  expect(v2Recorder.callsOf(SAVE)).toHaveLength(0);
  finishClear();

  await waitFor(() => expect(v2Recorder.callsOf(SAVE)).toHaveLength(1));
  expect(urlSort()).toBe("year");
});
