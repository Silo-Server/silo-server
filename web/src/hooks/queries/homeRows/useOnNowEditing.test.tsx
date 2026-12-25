import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { TVHomeRow, TVHomeRowWrite } from "@/api/v2/tvHomeRows";
import type { HomeRow } from "@/lib/homeRows/types";
import type { RowDraft } from "@/lib/homeRows/rowDraft";
import { useOnNowProfileRows } from "./useOnNowEditing";
import type { ProfileHomeRowsAdapter } from "./useProfileHomeRowsAdapter";

const server = vi.hoisted(() => ({
  rows: [] as TVHomeRow[],
  puts: [] as TVHomeRowWrite[][],
  /** The If-Match of each write. */
  matches: [] as string[],
  version: 1,
  resets: 0,
  live: true,
  /** The read fails while set; a write fails while failWrites is set. */
  failRead: false,
  failWrites: false,
  failReset: false,
  /** Another device's change, right after the next write. */
  afterWrite: undefined as (() => void) | undefined,
  /** Whether the sections' save or reset lands. */
  sectionsSave: true,
  livePending: false,
}));

vi.mock("@/api/v2/tvHomeRows", () => ({
  readTVHomeRows: vi.fn(async () => {
    if (server.failRead) throw new Error("the read failed");
    return { items: server.rows, etag: `"v${server.version}"` };
  }),
  replaceTVHomeRows: vi.fn(async (items: TVHomeRowWrite[], etag: string) => {
    server.matches.push(etag);
    if (server.failWrites) throw new Error("the write failed");
    if (etag !== `"v${server.version}"`) throw new Error("the rows changed meanwhile");
    server.puts.push(items);
    server.version++;
    // The server answers the rows as saved, new ones with ids of their own.
    server.rows = items.map((item, index) => ({
      id: item.id ?? `new-${index}`,
      title: item.title ?? server.rows.find((row) => row.id === item.id)?.title ?? "",
      source: (item.source as TVHomeRow["source"]) ?? "favorites",
      item_limit: item.item_limit ?? 20,
      after: item.after,
      own: item.own,
      hidden: item.hidden ?? false,
      available: true,
    }));
    const written = `"v${server.version}"`;
    server.afterWrite?.();
    server.afterWrite = undefined;
    return written;
  }),
  resetTVHomeRows: vi.fn(async () => {
    if (server.failReset) throw new Error("the reset failed");
    server.resets++;
    server.rows = server.rows.filter((row) => !row.own).map((row) => ({ ...row, hidden: false }));
  }),
}));
vi.mock("@/hooks/queries/tv", () => ({
  useLiveTVAvailable: () => ({
    available: server.live,
    homeRows: true,
    isPending: server.livePending,
    isError: false,
  }),
  useTVProfileId: () => "p1",
}));
const toast = vi.hoisted(() => ({ error: vi.fn(), success: vi.fn() }));
vi.mock("sonner", () => ({ toast }));

const section = (id: string): HomeRow => ({
  id,
  title: id,
  sectionType: "recently_added",
  config: {},
  itemLimit: 20,
  hero: false,
  shown: true,
  own: false,
});

const tvRow = (id: string, after: string | null, own = false): TVHomeRow => ({
  id,
  title: id,
  source: "favorites",
  item_limit: 10,
  after,
  own,
  hidden: false,
  available: true,
});

function baseAdapter(page: ProfileHomeRowsAdapter["page"] = { kind: "home" }) {
  return {
    surface: "profile",
    page,
    pages: [],
    setPage: vi.fn(),
    status: "ready",
    error: null,
    canEdit: true,
    rows: [section("a"), section("b")],
    pending: false,
    conflict: null,
    reload: vi.fn(),
    canReorder: true,
    orderToken: undefined,
    reorder: vi.fn(async () => {}),
    setShown: vi.fn(async () => {}),
    setHero: vi.fn(async () => {}),
    capabilities: { draftPreview: false, libraryCopies: false },
    create: vi.fn(async () => ({ newIds: ["section-new"] })),
    openEdit: vi.fn(),
    reloadEdit: vi.fn(),
    save: vi.fn(async () => {}),
    remove: vi.fn(),
    reset: vi.fn((settled?: (saved: boolean) => void) => settled?.(server.sectionsSave)),
    reorderSaved: vi.fn(async () => server.sectionsSave),
    restoreOriginalName: vi.fn(),
    lastWriteAt: vi.fn(() => undefined),
    overridesFailed: false,
    overridesLoading: false,
    catalog: { categories: {} },
    catalogFailed: false,
  } satisfies ProfileHomeRowsAdapter;
}

function render(base = baseAdapter()) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return { base, ...renderHook(() => useOnNowProfileRows(base), { wrapper }) };
}

const listed = (rows: HomeRow[]) => rows.map((row) => row.id);

beforeEach(() => {
  server.rows = [tvRow("theirs", "a"), tvRow("mine", "b", true)];
  server.puts = [];
  server.matches = [];
  server.version = 1;
  server.resets = 0;
  server.live = true;
  server.failRead = false;
  server.failWrites = false;
  server.failReset = false;
  server.afterWrite = undefined;
  server.sectionsSave = true;
  server.livePending = false;
  toast.error.mockClear();
});

describe("Settings > Home Screen with On Now rows", () => {
  it("lists them among Home's sections and offers the kind", async () => {
    const { result } = render();
    await waitFor(() =>
      expect(listed(result.current.adapter.rows)).toEqual([
        "a",
        "on-now:theirs",
        "b",
        "on-now:mine",
      ]),
    );
    expect(result.current.adapter.catalog?.categories.hand_picked?.[0]?.type).toBe("tv_on_now");
    // A profile edits its own row, never the administrator's.
    expect(result.current.onNow.editable("on-now:mine")).toBe(true);
    expect(result.current.onNow.editable("on-now:theirs")).toBe(false);
  });

  it("neither lists nor offers them on a library page or while live TV is off", async () => {
    const library = render(baseAdapter({ kind: "library", libraryId: 4 }));
    server.live = false;
    const off = render();
    await new Promise((resolve) => setTimeout(resolve, 20));
    for (const { result } of [library, off]) {
      expect(listed(result.current.adapter.rows)).toEqual(["a", "b"]);
      expect(result.current.adapter.catalog?.categories.hand_picked).toBeUndefined();
    }
  });

  it("moves an On Now row through its own route and leaves the sections alone", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    await act(() =>
      result.current.adapter.reorder(
        ["on-now:theirs", "a", "b", "on-now:mine"],
        undefined,
        "on-now:theirs",
      ),
    );
    expect(base.reorder).not.toHaveBeenCalled();
    expect(server.puts).toEqual([
      [
        { id: "theirs", own: false, after: null, hidden: false },
        expect.objectContaining({ id: "mine", own: true, after: "b" }),
      ],
    ]);
    await waitFor(() =>
      expect(listed(result.current.adapter.rows)).toEqual([
        "on-now:theirs",
        "a",
        "b",
        "on-now:mine",
      ]),
    );
  });

  it("moves a section through the section adapter, without the On Now rows", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    await act(() =>
      result.current.adapter.reorder(["b", "on-now:mine", "a", "on-now:theirs"], "token", "b"),
    );
    expect(base.reorderSaved).toHaveBeenCalledWith(["b", "a"], "b");
    expect(server.puts).toEqual([]);
  });

  it("adds an On Now row at the bottom and hands back its id; other kinds go to sections", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    const draft: RowDraft = {
      sectionType: "tv_on_now",
      title: " Sports ",
      titleFollowsVariant: false,
      config: { source: "group", group: "Sports" },
      itemLimit: 12,
      hero: false,
    };
    let added: { newIds: string[] } | undefined;
    await act(async () => {
      added = await result.current.adapter.create(draft);
    });
    expect(server.puts.at(-1)?.at(-1)).toEqual({
      own: true,
      title: "Sports",
      source: "group",
      group: "Sports",
      item_limit: 12,
      after: "b",
      hidden: false,
    });
    expect(added).toEqual({ newIds: ["on-now:new-2"] });
    expect(base.create).not.toHaveBeenCalled();
    await act(() => result.current.adapter.create({ ...draft, sectionType: "recently_added" }));
    expect(base.create).toHaveBeenCalledTimes(1);
  });

  it("hides the administrator's row and deletes its own on Remove", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    act(() => result.current.adapter.remove(["on-now:theirs", "on-now:mine", "a"]));
    expect(base.remove).toHaveBeenCalledWith(["a"]);
    await waitFor(() =>
      expect(server.puts).toEqual([[{ id: "theirs", own: false, after: "a", hidden: true }]]),
    );
  });

  it("resets the On Now rows with the sections", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    act(() => result.current.adapter.reset());
    await waitFor(() => expect(base.reset).toHaveBeenCalled());
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(3));
    expect(server.resets).toBe(1);
  });

  it("changes nothing until the rows are read, and says when they could not be", async () => {
    server.failRead = true;
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.overridesFailed).toBe(true));
    expect(result.current.adapter.canEdit).toBe(false);
    expect(result.current.adapter.canReorder).toBe(false);
    await expect(
      result.current.adapter.create({
        sectionType: "tv_on_now",
        title: "New",
        titleFollowsVariant: false,
        config: { source: "favorites" },
        itemLimit: 10,
        hero: false,
      }),
    ).rejects.toThrow();
    // Nothing went out that would replace the rows the page never read.
    expect(server.puts).toEqual([]);
    expect(base.create).not.toHaveBeenCalled();
    // Reload reads them again, and the page can change once they are in.
    server.failRead = false;
    await act(() => result.current.adapter.reload());
    await waitFor(() => expect(result.current.adapter.canEdit).toBe(true));
    expect(result.current.adapter.overridesFailed).toBe(false);
  });

  it("sends each write over the rows it read", async () => {
    const { result } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    await act(() => result.current.adapter.setShown("on-now:theirs", false));
    await act(() => result.current.adapter.setShown("on-now:theirs", true));
    expect(server.matches).toEqual(['"v1"', '"v2"']);
  });

  it("sends no change that was built on a write another device's change refused", async () => {
    const { result } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.rows = [...server.rows, tvRow("added elsewhere", "b", true)];
    server.version++;
    // The second is made while the first is still on its way.
    await act(async () => {
      await Promise.all([
        result.current.adapter.setShown("on-now:theirs", false),
        result.current.adapter.setShown("on-now:mine", false),
      ]);
    });
    expect(server.puts).toEqual([]);
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(5));
    expect(result.current.adapter.rows.every((row) => row.shown)).toBe(true);
    // The next change is made over what the other device saved.
    await act(() => result.current.adapter.setShown("on-now:theirs", false));
    expect(server.puts).toHaveLength(1);
    expect(server.rows.map((row) => row.id)).toEqual(["theirs", "mine", "added elsewhere"]);
  });

  it("refuses a queued change when another device saved between it and the write before", async () => {
    const { result } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.afterWrite = () => {
      server.rows = [...server.rows, tvRow("added elsewhere", "b", true)];
      server.version++;
    };
    await act(async () => {
      await Promise.all([
        result.current.adapter.setShown("on-now:theirs", false),
        result.current.adapter.setShown("on-now:mine", false),
      ]);
    });
    expect(server.puts).toHaveLength(1);
    expect(server.rows.map((row) => row.id)).toContain("added elsewhere");
  });

  it("moves the sections only once the On Now rows are placed", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    // b dropped at the top: the row after b now stands after a, and fails to save.
    const order = ["b", "a", "on-now:mine", "on-now:theirs"];
    server.failWrites = true;
    await act(() => result.current.adapter.reorder(order, "t", "b"));
    expect(base.reorderSaved).not.toHaveBeenCalled();
    server.failWrites = false;
    await act(() => result.current.adapter.reorder(order, "t", "b"));
    expect(server.puts).toHaveLength(1);
    expect(base.reorderSaved).toHaveBeenCalledWith(["b", "a"], "b");
  });

  it("resets the On Now rows only once the sections are reset", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.sectionsSave = false;
    act(() => result.current.adapter.reset());
    await waitFor(() => expect(base.reset).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve, 20));
    // The sections did not reset: the On Now rows are left as they were.
    expect(server.resets).toBe(0);
    expect(result.current.adapter.pending).toBe(false);
  });

  it("says when the sections reset but the On Now rows did not, and reads both again", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.failReset = true;
    act(() => result.current.adapter.reset());
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith(
        "Your other rows were reset, but your On Now rows were not. Try Reset again.",
      ),
    );
    expect(base.reload).toHaveBeenCalled();
    await waitFor(() => expect(result.current.adapter.pending).toBe(false));
  });

  it("says when a move saved the On Now rows but not the sections, and reads both again", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.sectionsSave = false;
    await act(() =>
      result.current.adapter.reorder(["b", "a", "on-now:mine", "on-now:theirs"], "t", "b"),
    );
    expect(server.puts).toHaveLength(1);
    expect(base.reorderSaved).toHaveBeenCalledWith(["b", "a"], "b");
    expect(toast.error).toHaveBeenCalledWith(
      "Your On Now rows moved, but your other rows did not. The list shows what was saved.",
    );
    expect(base.reload).toHaveBeenCalled();
  });

  it("changes nothing while it is not yet known whether live TV is on", async () => {
    server.livePending = true;
    const { result } = render();
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(result.current.adapter.canEdit).toBe(false);
  });
});
