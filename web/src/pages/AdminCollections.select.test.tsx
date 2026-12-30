import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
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
vi.mock("@/components/collections/StarterPacksDialog", () => ({
  StarterPacksDialog: () => null,
}));

installV2Recorder();

type AdminCollection = components["schemas"]["AdminCollection"];

let items: AdminCollection[];

function renderPage() {
  return render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter initialEntries={["/admin/collections"]}>
        <Routes>
          <Route path="/admin/collections" element={<AdminCollections />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const bar = () => screen.getByRole("group", { name: "Selected collections" });

async function enterSelectMode() {
  const user = userEvent.setup();
  await screen.findByText("Studio Ghibli");
  await user.click(screen.getByRole("button", { name: "More" }));
  await user.click(await screen.findByRole("menuitem", { name: "Select collections" }));
  return user;
}

async function pick(user: ReturnType<typeof userEvent.setup>, ...titles: string[]) {
  for (const title of titles)
    await user.click(screen.getByRole("checkbox", { name: `Select ${title}` }));
}

beforeEach(() => {
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      readonly root = null;
      readonly rootMargin = "0px";
      readonly thresholds = [0];
      observe = () => undefined;
      unobserve = () => undefined;
      disconnect = () => undefined;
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
    stored("Christmas Classics", { collection_type: "smart", item_count: 41 }),
    stored("Netflix Originals", {
      collection_type: "tmdb",
      library_ids: ["1", "3"],
      item_count: 182,
    }),
    stored("Staff Picks", { visibility: "hidden", row_count: 2, item_count: 14 }),
    stored("Studio Ghibli", { library_ids: ["1", "2"], item_count: 23 }),
    stored("Trending This Week", { collection_type: "tmdb", item_count: 20, row_count: 2 }),
  ];
  answerAdminCollections(() => items);
});

describe("AdminCollections Select collections", () => {
  it("deletes only what rows currently don't use, and names the ones it keeps", async () => {
    renderPage();
    const user = await enterSelectMode();
    await pick(user, "Best Picture Winners", "Trending This Week", "Studio Ghibli");
    // Another admin removes the last row for Best Picture Winners after the list loads.
    items = items.map((entry) =>
      entry.title === "Best Picture Winners"
        ? { ...entry, row_count: 0, home_row_count: 0 }
        : entry,
    );
    await user.click(within(bar()).getByRole("button", { name: "Delete…" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Delete 2 collections?" });
    expect(dialog).toHaveTextContent(
      "They're removed for everyone. Their titles stay in your libraries.",
    );
    expect(dialog).toHaveTextContent("1 is kept because rows use it: Trending This Week.");
    expect(dialog).toHaveTextContent("This can't be undone.");
    await user.click(within(dialog).getByRole("button", { name: "Delete 2" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());

    const removes = v2Recorder.callsOf("DELETE /api/v2/admin/collections/{id}");
    expect(removes.map((call) => call.path).sort()).toEqual([
      "/api/v2/admin/collections/best-picture-winners",
      "/api/v2/admin/collections/studio-ghibli",
    ]);
    for (const call of removes) expect(call.headers["If-Match"]).toBe(`"${call.path}#1"`);
  });
});
