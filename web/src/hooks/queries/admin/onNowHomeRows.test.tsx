import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Guarded } from "@/api/v2/adminTv";
import type { AdminTVHomeRow } from "@/api/v2/tvHomeRows";
import type { AdminHomeRows } from "@/hooks/queries/homeRows/useAdminHomeRows";
import { invalidateOnNowRows } from "@/hooks/queries/onNowRowsRefresh";
import type { HomeRow } from "@/lib/homeRows/types";
import { useDeleteCollectionRows } from "./collectionRows";
import { useOnNowAdminRows } from "./onNowHomeRows";

const server = vi.hoisted(() => ({
  rows: [] as AdminTVHomeRow[],
  etag: 1,
  puts: [] as Array<{ etag: string; items: AdminTVHomeRow[] }>,
  reads: [] as string[],
  failWrites: false,
  profile: "admin-a",
}));
const toast = vi.hoisted(() => ({ error: vi.fn(), success: vi.fn() }));

vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({
    serverOrigin: "s",
    authContextVersion: 1,
    profileId: server.profile,
  }),
}));
vi.mock("@/api/v2/tvHomeRows", () => ({
  readAdminTVHomeRows: vi.fn(async (context: { profileId: string }) => {
    server.reads.push(context.profileId);
    return { value: server.rows, etag: `"${server.etag}"` };
  }),
  replaceAdminTVHomeRows: vi.fn(
    async (read: Guarded<AdminTVHomeRow[]>, items: AdminTVHomeRow[]) => {
      if (server.failWrites) throw new Error("the write failed");
      if (read.etag !== `"${server.etag}"`) throw new Error("the rows changed meanwhile");
      server.puts.push({ etag: read.etag, items });
      server.rows = items.map((item, index) => ({ ...item, id: item.id ?? `new-${index}` }));
      server.etag++;
      return { value: server.rows, etag: `"${server.etag}"` };
    },
  ),
}));
vi.mock("@/api/adminCollectionRows", () => ({
  // The server moves the On Now row after the deleted section "a".
  deleteAdminCollectionRows: vi.fn(async () => {
    server.rows = [adminRow("first", null), adminRow("second", null, false)];
    server.etag++;
    return { remaining: [] };
  }),
}));
vi.mock("@/hooks/queries/admin/tv", () => ({
  adminTvKeys: { all: (scope: string) => ["admin", "tv", scope] },
  useAdminTvSettings: () => ({ data: { value: { enabled: true } } }),
}));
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

const adminRow = (id: string, after: string | null, enabled = true): AdminTVHomeRow => ({
  id,
  title: id,
  source: "favorites",
  item_limit: 10,
  after,
  enabled,
});

function baseAdapter() {
  return {
    surface: "admin",
    page: { kind: "home" },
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
    capabilities: { draftPreview: true, libraryCopies: false },
    create: vi.fn(async () => ({ newIds: [] })),
    openEdit: vi.fn(),
    reloadEdit: vi.fn(),
    save: vi.fn(async () => {}),
    scope: "home",
    libraryId: undefined,
    sections: [],
    serverCapabilities: undefined,
    setShownMany: vi.fn(async (ids: string[]) => ({ changedIds: ids, failures: [] })),
    copyToLibraries: vi.fn(async () => {}),
  } satisfies AdminHomeRows;
}

function render() {
  const base = baseAdapter();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return { base, client, ...renderHook(() => useOnNowAdminRows(base), { wrapper }) };
}

beforeEach(() => {
  server.rows = [adminRow("first", "a"), adminRow("second", null, false)];
  server.etag = 1;
  server.puts = [];
  server.reads = [];
  server.failWrites = false;
  server.profile = "admin-a";
  toast.error.mockClear();
});

describe("admin Home rows with On Now rows", () => {
  it("turns sections on through the sections and On Now rows through their own route, over the version read", async () => {
    const { result, base } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    let outcome: Awaited<ReturnType<AdminHomeRows["setShownMany"]>> | undefined;
    await act(async () => {
      outcome = await result.current.adapter.setShownMany(
        ["a", "on-now:first", "on-now:second"],
        true,
      );
    });
    expect(base.setShownMany).toHaveBeenCalledWith(["a"], true);
    expect(server.puts).toEqual([
      {
        etag: '"1"',
        items: [
          expect.objectContaining({ id: "first", enabled: true }),
          expect.objectContaining({ id: "second", enabled: true, after: null }),
        ],
      },
    ]);
    // The one already on is not counted as changed.
    expect(outcome?.changedIds).toEqual(["a", "on-now:second"]);
  });

  it("deletes an On Now row over the version the last save answered", async () => {
    const { result } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    await act(() => result.current.adapter.setShown("on-now:second", true));
    await act(() => result.current.deleteOnNow(["on-now:first"]));
    expect(server.puts.map((put) => put.etag)).toEqual(['"1"', '"2"']);
    expect(server.puts[1]?.items.map((item) => item.id)).toEqual(["second"]);
    await waitFor(() =>
      expect(result.current.adapter.rows.map((row) => row.id)).toEqual(["on-now:second", "a", "b"]),
    );
  });

  it("saves over the rows as the server moved them when a section was deleted", async () => {
    const { result, client } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.rows = [adminRow("first", "b"), adminRow("second", null, false)];
    server.etag++;
    await act(() => invalidateOnNowRows(client));
    await waitFor(() => expect(result.current.adapter.rows.at(-1)?.id).toBe("on-now:first"));
    await act(() => result.current.adapter.setShown("on-now:second", true));
    expect(server.puts).toEqual([
      { etag: '"2"', items: [expect.objectContaining({ after: "b" }), expect.anything()] },
    ]);
  });

  it("reads the rows again when Collections deleted the section one stood after", async () => {
    const { result, client } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    const collections = renderHook(() => useDeleteCollectionRows(), {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    });
    await act(() =>
      collections.result.current.mutateAsync({ collectionId: "c", rows: [], etag: '"1"' }),
    );
    await waitFor(() => expect(result.current.adapter.rows[0]?.id).toBe("on-now:first"));
  });

  it("reports an On Now row it could not turn on with the batch, not in a toast of its own", async () => {
    const { result } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.failWrites = true;
    let outcome: Awaited<ReturnType<AdminHomeRows["setShownMany"]>> | undefined;
    await act(async () => {
      outcome = await result.current.adapter.setShownMany(["a", "on-now:second"], true);
    });
    expect(outcome?.changedIds).toEqual(["a"]);
    expect(outcome?.failures).toEqual([
      expect.objectContaining({ id: "on-now:second", title: "second", reason: "failed" }),
    ]);
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("sends no change that was built on a write another administrator's change refused", async () => {
    const { result } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.rows = [...server.rows, adminRow("added elsewhere", "b")];
    server.etag++;
    await act(async () => {
      await Promise.all([
        result.current.adapter.setShown("on-now:first", false),
        result.current.adapter.setShown("on-now:second", true),
      ]);
    });
    expect(server.puts).toEqual([]);
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(5));
  });

  it("reads the rows again for another acting profile, under a key of its own", async () => {
    const { result, rerender } = render();
    await waitFor(() => expect(result.current.adapter.rows).toHaveLength(4));
    server.profile = "admin-b";
    rerender();
    await waitFor(() => expect(server.reads).toEqual(["admin-a", "admin-b"]));
  });
});
