import type { QueryClient } from "@tanstack/react-query";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { sectionKeys } from "@/hooks/queries/keys";
import {
  type Args,
  patchRow,
  readSections,
  renderAdminHomeRows,
  type Row,
  stored,
  stubResizeObserver,
  type Write,
} from "./adminHomeRows.test-support";

const mocks = vi.hoisted(() => ({
  request: vi.fn(),
}));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() },
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: libraries }),
}));
vi.mock("@/hooks/queries/admin/collections", () => ({
  useAdminCollections: () => ({ data: collections }),
}));
vi.mock("@/hooks/queries/collectionSurfaceRefresh", () => ({
  invalidateAdminCollectionQueries: vi.fn(),
}));
vi.mock("@/hooks/queries/useAllUserCollections", () => ({
  useAllUserCollections: () => ({
    collections: [
      { id: "private", source: "user" },
      { id: "public", source: "library" },
    ],
    isLoading: false,
  }),
}));
vi.mock("@/lib/recipes", () => ({
  fetchRecipeCatalog: async () => ({ categories: {} }),
  previewSection: async () => ({ items: [], total_count: 0 }),
}));
const libraries = [{ id: 7, name: "Movies", type: "movies" }];
const collections = [
  {
    id: "public",
    title: "Public picks",
    library_id: 7,
    library_ids: [7],
    collection_type: "manual",
    visibility: "visible",
    item_count: 3,
  },
  {
    id: "hidden",
    title: "Hidden picks",
    library_id: 7,
    library_ids: [7],
    collection_type: "manual",
    visibility: "hidden",
    item_count: 3,
  },
];
const initial = (id: string) =>
  stored(id, { title: `Original ${id.toUpperCase()}`, position: id === "a" ? 0 : 1 });
let rows: Row[];
let revision: number;
let failID: string | null;
let writes: Write[];
beforeEach(() => {
  vi.clearAllMocks();
  stubResizeObserver();
  rows = [initial("a"), initial("b")];
  revision = 1;
  failID = null;
  writes = [];
  mocks.request.mockImplementation(async (operation: string, args: Args = {}) => {
    args.onResponse?.(new Response(null, { headers: { ETag: `"rev-${revision}"` } }));
    const read = readSections(operation, args, rows, {
      here: rows,
      preview: true,
      resetProfiles: false,
    });
    if (read) return read;
    writes.push({ operation, args });
    if (args.headers?.["If-Match"] !== `"rev-${revision}"` || args.path?.id === failID)
      throw v2Problem(412, "precondition_failed", "Changed on another client");
    if (operation === "PATCH /api/v2/admin/sections/{id}") {
      rows = patchRow(rows, args);
      return rows.find((row) => row.id === args.path?.id);
    }
    if (operation === "DELETE /api/v2/admin/sections/{id}") {
      rows = rows.filter((row) => row.id !== args.path?.id);
      return undefined;
    }
    if (operation === "PUT /api/v2/admin/sections/order")
      return { scope: "home", library_id: null, ordered_ids: args.body?.ordered_ids };
    if (operation === "PUT /api/v2/admin/sections/defaults") return { items: rows };
    throw new Error(`Unexpected ${operation}`);
  });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
async function setup(waitForRows = true, entry = "/admin/sections") {
  const { client } = renderAdminHomeRows(entry);
  if (waitForRows) {
    await screen.findByRole("button", { name: "More for Original A" });
    await waitFor(() => expect(screen.getByRole("button", { name: "Add row" })).toBeEnabled());
  }
  return client;
}
async function chooseRowAction(title: string, action: string) {
  await userEvent.click(screen.getByRole("button", { name: `More for ${title}` }));
  await userEvent.click(await screen.findByRole("menuitem", { name: action }));
}
async function chooseMoreAction(action: string) {
  await userEvent.click(screen.getByRole("button", { name: "More" }));
  await userEvent.click(await screen.findByRole("menuitem", { name: action }));
}
/** Opens Restore defaults on Home, with "Also restore every library page" on if asked. */
async function openRestore(libraryPages = false) {
  await chooseMoreAction("Restore defaults…");
  const dialog = await screen.findByRole("dialog", { name: "Restore Home to the default rows?" });
  if (libraryPages)
    fireEvent.click(
      within(dialog).getByRole("switch", { name: "Also restore every library page" }),
    );
  return dialog;
}
async function refresh(client: QueryClient) {
  await act(async () => {
    await client.invalidateQueries({ queryKey: sectionKeys.all });
  });
}

describe("admin section captured snapshots", () => {
  it("keeps the edit draft and its version through refetch and 412, then reloads explicitly", async () => {
    const client = await setup();
    await chooseRowAction("Original A", "Edit row…");
    const title = await screen.findByDisplayValue("Original A");
    fireEvent.change(title, { target: { value: "My draft" } });
    revision = 2;
    rows = rows.map((row) => ({ ...row, title: "Remote title", item_limit: 40 }));
    await refresh(client);
    expect(screen.getByDisplayValue("My draft")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByText(/This row changed since you opened it/);
    expect(writes[0]!.args.headers?.["If-Match"]).toBe('"rev-1"');
    expect(writes).toHaveLength(1);
    expect(screen.getByDisplayValue("My draft")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Reload row" }));
    // The name the user typed stays; what they left alone takes the new value.
    await screen.findByText("Changed elsewhere: Row name, Number of titles");
    expect(screen.getByDisplayValue("My draft")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(writes[1]!.args.headers?.["If-Match"]).toBe('"rev-2"');
    expect(writes[1]!.args.body).toMatchObject({ title: "My draft", item_limit: 40 });
  });
  it("captures bulk targets before confirmation and retains failed selection", async () => {
    const client = await setup();
    await chooseMoreAction("Select rows");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Original A" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Original B" }));
    fireEvent.click(screen.getByRole("button", { name: "Delete…" }));
    const dialog = await screen.findByRole("dialog", { name: "Delete 2 rows?" });
    rows.push(initial("c"));
    failID = "b";
    await refresh(client);
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete 2 rows" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(writes.map((write) => write.args.path?.id)).toEqual(["a", "b"]);
    expect(screen.getByRole("checkbox", { name: "Select Original B" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "Select Original C" })).not.toBeChecked();
  });
  it("leaves the library pages alone when this page changed since the dialog opened", async () => {
    await setup();
    const dialog = await openRestore(true);
    revision = 2;
    fireEvent.click(within(dialog).getByRole("button", { name: "Restore defaults" }));
    await within(dialog).findByText(/These rows changed since you opened this/);
    expect(writes).toHaveLength(1);
    expect(writes[0]!.args.query?.scope).toBe("home");
  });
});
