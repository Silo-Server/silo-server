import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { setProfileId } from "@/api/client";
import type { BrowseItem } from "@/api/types";
import type { V2Body } from "@/api/v2/request";
import {
  installPolicyStorageMocks,
  jsonResponse,
  renderWithPolicyProviders,
} from "@/pages/admin-policy/policyTestUtils";
import Catalog from "./Catalog";

vi.mock("@/playback/watchPlaybackContext", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/playback/watchPlaybackContext")>()),
  useWatchPlaybackController: () => ({ startPlayback: vi.fn() }),
}));
vi.mock("@/components/catalog/CatalogFiltersPanel", () => ({ default: () => null }));
vi.mock("@/components/wrapped/WrappedLauncher", () => ({ WrappedLauncher: () => null }));
// Shows the first title of each page it is given, and scrolls on request.
vi.mock("@/components/ItemGrid", () => ({
  default: ({
    pages,
    pageSize,
    onVisibleRangeChange,
    onToggleSelect,
  }: {
    pages: Map<number, BrowseItem[]>;
    pageSize: number;
    onVisibleRangeChange: (start: number, end: number) => void;
    onToggleSelect: (item: BrowseItem) => void;
  }) => (
    <>
      <button onClick={() => onVisibleRangeChange(4 * pageSize, 5 * pageSize - 1)}>
        Scroll down
      </button>
      {Array.from(pages.values(), ([item]) =>
        item ? (
          <button key={item.content_id} onClick={() => onToggleSelect(item)}>
            {item.title}
          </button>
        ) : null,
      )}
    </>
  ),
}));

const PAGES = 6;

beforeEach(() => {
  installPolicyStorageMocks();
  setProfileId("p-owner");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("removes every selected history title, including ones scrolled out of the loaded pages", async () => {
  const removals: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input, options) => {
      const url = input instanceof Request ? input.url : String(input);
      if (url.includes("/history/remove")) {
        removals.push(JSON.parse(String(options?.body)));
        return new Response(null, { status: 204 });
      }
      if (!url.includes("/catalog/query")) {
        return jsonResponse({ type: "about:blank", status: 503, title: "Unavailable" }, 503);
      }
      const body = JSON.parse(String(options?.body)) as V2Body<"POST /api/v2/catalog/query">;
      const limit = body.limit ?? 60;
      const offset = body.seek ?? 0;
      return jsonResponse({
        window_cursor: "window",
        items: Array.from({ length: limit }, (_, index) => ({
          content_id: `title-${offset + index}`,
          title: `Title ${offset + index}`,
          type: offset === 0 ? "movie" : "series",
          status: "matched",
          genres: [],
        })),
        total: PAGES * limit,
        total_exact: true,
        page: { has_more: offset + limit < PAGES * limit },
      });
    }),
  );
  renderWithPolicyProviders(<Catalog />, ["/catalog?source=history"]);

  fireEvent.click(await screen.findByRole("button", { name: "Select" }));
  fireEvent.click(await screen.findByRole("button", { name: "Title 0" }));
  fireEvent.click(await screen.findByRole("button", { name: "Title 60" }));
  fireEvent.click(screen.getByRole("button", { name: "Scroll down" }));
  await screen.findByRole("button", { name: "Title 240" });
  expect(screen.queryByRole("button", { name: "Title 60" })).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: "Remove Selected" }));
  fireEvent.click(await screen.findByRole("button", { name: "Remove" }));

  await waitFor(() => expect(removals).toHaveLength(1));
  expect(removals[0]).toEqual({
    targets: [
      { content_id: "title-0", scope: "item" },
      { content_id: "title-60", scope: "show" },
    ],
  });
});
