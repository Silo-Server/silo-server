import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { PERSONAL_SCOPE } from "@/lib/collections/scope";
import { ManualContentsPanel } from "./ManualContentsPanel";

const mocks = vi.hoisted(() => ({
  page: vi.fn(),
  mutateAsync: vi.fn((_variables: { orderedIds: string[]; etag: string }) => Promise.resolve()),
  capabilities: vi.fn(),
  search: vi.fn(),
  v2: vi.fn(),
  orderedIds: ["first"],
}));
vi.mock("@/hooks/useDebounce", () => ({ useDebounce: (v: string) => v }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.v2,
}));
vi.mock("@/hooks/queries/catalog", async () => ({
  ...(await vi.importActual<typeof import("@/hooks/queries/catalog")>("@/hooks/queries/catalog")),
  fetchCatalogPage: mocks.search,
}));
vi.mock("@/hooks/queries/collections", () => ({
  useCollectionItems: mocks.page,
  useCollectionCapabilities: mocks.capabilities,
  useCollectionItemOrderSnapshot: () => ({
    data: { ordered_ids: mocks.orderedIds, has_more: false, etag: '"order-one"' },
  }),
  useReorderCollectionItems: () => ({ mutateAsync: mocks.mutateAsync }),
}));
const item = (id: string, position = 0) => ({
  collection_id: "c",
  media_item_id: id,
  position,
  added_at: "2026-09-05T00:00:00Z",
});
function show(staged: string[] = []) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ManualContentsPanel
        scope={PERSONAL_SCOPE}
        collectionId="c"
        searchLibraries={[]}
        staged={staged}
        onStagedChange={vi.fn()}
        onItemsChanged={vi.fn()}
      />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  mocks.capabilities.mockReturnValue({ data: { item_reorder: true } });
});

it("sends each of two quick adds its own position, in the order they were picked", async () => {
  mocks.page.mockReturnValue({
    data: { items: [item("first")], page: { has_more: false } },
    isLoading: false,
  });
  const hit = (id: string, title: string) => ({ content_id: id, title, type: "movie" });
  mocks.search.mockResolvedValue({ items: [hit("alien", "Alien"), hit("heat", "Heat")] });
  // The first add is still on its way when the second is picked.
  let release!: () => void;
  mocks.v2.mockImplementationOnce(() => new Promise<void>((resolve) => (release = resolve)));
  mocks.v2.mockResolvedValue(undefined);
  show();
  fireEvent.change(screen.getByRole("combobox", { name: "Add a title" }), {
    target: { value: "a" },
  });
  fireEvent.click(await screen.findByRole("option", { name: /^Alien/ }));
  fireEvent.click(screen.getByRole("option", { name: /^Heat/ }));
  await act(async () => release());
  const adds = mocks.v2.mock.calls.filter(([operation]) => String(operation).startsWith("PUT"));
  expect(adds.map(([, options]) => [options.path.item_id, options.body.position])).toEqual([
    ["alien", 1],
    ["heat", 2],
  ]);
});

it("reorders only the saved titles when some couldn't be added", async () => {
  mocks.capabilities.mockReturnValue({ data: { item_reorder: true } });
  mocks.orderedIds = ["first", "second"];
  mocks.page.mockReturnValue({
    data: { items: [item("first", 0), item("second", 1)], page: { has_more: false } },
    isLoading: false,
  });
  const rects = vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (
    this: Element,
  ) {
    const row = this.closest("li[data-title-id]");
    const top = row ? Array.from(row.parentElement!.children).indexOf(row) * 60 : 0;
    const height = row ? 60 : 0;
    return { x: 0, y: top, top, left: 0, right: 800, bottom: top + height, width: 800, height };
  } as () => DOMRect);
  show(["failed"]);
  expect(screen.getByText("Couldn't add")).toBeTruthy();
  const grip = screen.getByRole("button", { name: "Move second" });
  grip.focus();
  fireEvent.keyDown(grip, { code: "Space", key: " " });
  await screen.findByText(/Picked up .*, position 2 of 3/);
  fireEvent.keyDown(grip, { code: "ArrowUp", key: "ArrowUp" });
  await screen.findByText(/is now at position 1 of 3/);
  fireEvent.keyDown(grip, { code: "Space", key: " " });
  await vi.waitFor(() => expect(mocks.mutateAsync).toHaveBeenCalled());
  expect(mocks.mutateAsync.mock.calls[0]![0]).toEqual({
    orderedIds: ["second", "first"],
    etag: '"order-one"',
  });
  rects.mockRestore();
});
