import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { components } from "@/api/v2/schema";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";

import {
  answerAdminCollections,
  storedAdminCollection as stored,
} from "./adminCollections.test-support";

import AdminCollections from "./AdminCollections";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({
    data: [
      { id: 1, name: "Movies" },
      { id: 2, name: "Kids" },
      { id: 3, name: "TV Shows" },
    ],
  }),
}));
vi.mock("@/hooks/queries/admin/taskJobs", () => ({
  useAdminTaskJobs: () => ({ data: [] }),
}));
vi.mock("@/components/realtimeEventsContext", () => ({ useEventChannel: vi.fn() }));

installV2Recorder();

type AdminCollection = components["schemas"]["AdminCollection"];

let items: AdminCollection[];

// Peeks load only once their row is near the screen. This stand-in records
// what each observer watches; `reveal` reports chosen rows as on screen.
let observers: Array<{ callback: IntersectionObserverCallback; targets: Set<Element> }>;

function rowOf(title: string): HTMLElement {
  const row = screen.getByText(title, { exact: true }).closest("li");
  if (!row) throw new Error(`No row titled ${title}`);
  return row;
}

function Where() {
  const location = useLocation();
  return <output aria-label="Location">{`${location.pathname}${location.search}`}</output>;
}

function renderPage(path = "/admin/collections", client = new QueryClient()) {
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path]}>
        <Routes>
          <Route
            path="/admin/collections"
            element={
              <>
                <AdminCollections />
                <Where />
              </>
            }
          />
          <Route path="/catalog" element={<Where />} />
          <Route path="/admin/sections" element={<Where />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

async function openMenu(title: string) {
  const user = userEvent.setup();
  await user.click(within(rowOf(title)).getByRole("button", { name: `More for ${title}` }));
  return { user, menu: await screen.findByRole("menu") };
}

/** Opens the page and Delete… on `title`'s row. */
async function openDelete(title: string) {
  renderPage();
  await screen.findByText(title);
  const { user, menu } = await openMenu(title);
  await user.click(within(menu).getByRole("menuitem", { name: "Delete…" }));
  return { user, dialog: await screen.findByRole("alertdialog", { name: `Delete ${title}?` }) };
}

beforeEach(() => {
  observers = [];
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      readonly root = null;
      readonly rootMargin = "0px";
      readonly thresholds = [0];
      private readonly record: (typeof observers)[number];
      constructor(callback: IntersectionObserverCallback) {
        this.record = { callback, targets: new Set() };
        observers.push(this.record);
      }
      observe = (target: Element) => this.record.targets.add(target);
      unobserve = (target: Element) => this.record.targets.delete(target);
      disconnect = () => this.record.targets.clear();
      takeRecords = () => [];
    },
  );
  items = [
    stored("Best Picture Winners", {
      collection_type: "mdblist",
      library_ids: ["1", "2"],
      item_count: 96,
      home_row_count: 1,
      row_count: 1,
    }),
    stored("Studio Ghibli", { library_ids: ["1", "2"], item_count: 23 }),
    stored("Christmas Classics", { collection_type: "smart", item_count: 41 }),
    stored("IMDb Top 250 Shows", {
      collection_type: "tmdb",
      library_id: "3",
      library_ids: ["3"],
      item_count: 212,
      last_sync_status: "failed",
      last_sync_message: "TMDB answered 401",
      last_sync_at: new Date(Date.now() - 6 * 3600_000).toISOString(),
    }),
    stored("Staff Picks", {
      visibility: "hidden",
      home_row_count: 1,
      row_count: 2,
      item_count: 14,
    }),
  ];
  answerAdminCollections(() => items);
});

describe("AdminCollections List: rows that show a collection", () => {
  const homeRow = {
    id: "s-home",
    scope: "home",
    library_id: null,
    section_type: "collection",
    title: "Best Picture",
    featured: false,
    enabled: true,
    position: 5,
    page_row_count: 9,
  };
  let sections: Array<typeof homeRow>;

  beforeEach(() => {
    sections = [homeRow];
    v2Recorder.answer("GET /api/v2/admin/collections/{id}/sections", () => ({ items: sections }));
    v2Recorder.answer("GET /api/v2/admin/sections/order", {
      ordered_ids: ["h0", "h1", "h2", "h3", "h4", "s-home", "h6", "h7", "h8"],
    });
    v2Recorder.answer("GET /api/v2/admin/sections/{id}", () => ({
      ...homeRow,
      config: { library_collection_id: "best-picture-winners" },
    }));
    v2Recorder.answer("DELETE /api/v2/admin/sections/{id}", () => {
      sections = [];
    });
  });

  it("deletes no row when the collection changed under the dialog", async () => {
    const { user, dialog } = await openDelete("Best Picture Winners");
    const confirm = await within(dialog).findByRole("button", { name: "Delete it and its 1 row" });
    v2Recorder.bump("/api/v2/admin/collections/best-picture-winners");
    await user.click(confirm);
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "It changed since you opened this. Check it, then delete again.",
    );
    expect(v2Recorder.writes()).toHaveLength(0);
    // It was read again: the next Delete sends the new token.
    const changed = v2Recorder.etag("/api/v2/admin/collections/best-picture-winners");
    await user.click(within(dialog).getByRole("button", { name: "Delete it and its 1 row" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    const [remove] = v2Recorder.callsOf("DELETE /api/v2/admin/collections/{id}");
    expect(remove!.headers["If-Match"]).toBe(changed);
  });

  it("keeps the collection when a row can't be deleted, and names the row", async () => {
    v2Recorder.answer("DELETE /api/v2/admin/sections/{id}", () => {
      throw new Error("Server error");
    });
    const { user, dialog } = await openDelete("Best Picture Winners");
    await user.click(
      await within(dialog).findByRole("button", { name: "Delete it and its 1 row" }),
    );
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "Couldn't delete every row, so the collection was kept. Still showing it: Best Picture (Home).",
    );
    expect(v2Recorder.callsOf("DELETE /api/v2/admin/collections/{id}")).toHaveLength(0);
  });
});
