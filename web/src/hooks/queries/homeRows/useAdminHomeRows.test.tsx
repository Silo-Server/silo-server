import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { useAdminHomeRows } from "./useAdminHomeRows";

const mocks = vi.hoisted(() => ({
  request: vi.fn(),
  error: vi.fn(),
  libraries: vi.fn(),
}));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: mocks.error, warning: vi.fn() } }));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => mocks.libraries(),
}));
vi.mock("@/hooks/queries/collectionSurfaceRefresh", () => ({
  invalidateAdminCollectionQueries: vi.fn(),
}));

type Row = {
  id: string;
  title: string;
  scope: string;
  library_id: string | null;
  position: number;
  section_type: string;
  item_limit: number;
  featured: boolean;
  enabled: boolean;
  config: Record<string, unknown>;
  created_at: string;
  updated_at: string;
};
type Args = {
  query?: { scope?: string; library_id?: string };
  path?: { id: string };
  headers?: Record<string, string>;
  body?: Record<string, unknown>;
  onResponse?: (response: Response) => void;
};

function row(id: string, overrides: Partial<Row> = {}): Row {
  return {
    id,
    title: `Title ${id}`,
    scope: "home",
    library_id: null,
    position: 0,
    section_type: "recently_added",
    item_limit: 20,
    featured: false,
    enabled: true,
    config: {},
    created_at: "2026-09-05T00:00:00Z",
    updated_at: "2026-09-05T00:00:00Z",
    ...overrides,
  };
}

let rows: Row[];
let revision: number;
let calls: Array<{ operation: string; args: Args }>;

beforeEach(() => {
  vi.clearAllMocks();
  rows = [row("a"), row("b")];
  revision = 1;
  calls = [];
  mocks.libraries.mockReturnValue({ data: [{ id: 7, name: "Movies", type: "movies" }] });
  mocks.request.mockImplementation(async (operation: string, args: Args = {}) => {
    calls.push({ operation, args });
    args.onResponse?.(new Response(null, { headers: { ETag: `"rev-${revision}"` } }));
    if (operation === "GET /api/v2/admin/sections/capabilities")
      return { available: true, reset_profiles: false, preview: true };
    if (operation === "GET /api/v2/admin/sections/order")
      return { scope: "home", library_id: null, ordered_ids: rows.map((entry) => entry.id) };
    if (operation === "GET /api/v2/admin/sections")
      return { items: rows.map((entry) => ({ ...entry })) };
    if (operation === "GET /api/v2/admin/sections/{id}")
      return { ...rows.find((entry) => entry.id === args.path?.id)! };
    if (args.headers?.["If-Match"] !== `"rev-${revision}"`)
      throw v2Problem(412, "precondition_failed", "Changed on another client");
    if (operation === "PATCH /api/v2/admin/sections/{id}") {
      revision++;
      const changes = Object.fromEntries(
        Object.entries(args.body ?? {}).filter(([, value]) => value !== undefined),
      );
      rows = rows.map((entry) => (entry.id === args.path?.id ? { ...entry, ...changes } : entry));
      return rows.find((entry) => entry.id === args.path?.id);
    }
    if (operation === "PUT /api/v2/admin/sections/order") {
      revision++;
      const ids = args.body?.ordered_ids as string[];
      rows = ids.map((id) => rows.find((entry) => entry.id === id)!);
      return { scope: "home", library_id: null, ordered_ids: ids };
    }
    throw new Error(`Unexpected ${operation}`);
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function setup() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <MemoryRouter initialEntries={["/admin/sections"]}>
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    </MemoryRouter>
  );
  const hook = renderHook(() => ({ adapter: useAdminHomeRows() }), { wrapper });
  return hook;
}

async function ready(result: ReturnType<typeof setup>["result"]) {
  await waitFor(() => expect(result.current.adapter.status).toBe("ready"));
  await waitFor(() => expect(result.current.adapter.canEdit).toBe(true));
}

const writes = () =>
  calls.filter(
    (call) => !call.operation.startsWith("GET ") && call.operation !== "POST /api/v2/sections",
  );

describe("useAdminHomeRows", () => {
  it("refuses a quick action when the row changed since the page loaded", async () => {
    const { result } = setup();
    await ready(result);
    rows = rows.map((entry) =>
      entry.id === "a" ? { ...entry, title: "Renamed elsewhere" } : entry,
    );
    revision = 2;
    await act(async () => result.current.adapter.setHero("a", true));
    expect(writes()).toEqual([]);
    expect(result.current.adapter.conflict).toEqual({ scope: "row", rowId: "a" });
    expect(result.current.adapter.rows[0]!.hero).toBe(false);
  });

  it("runs writes one at a time, each against the version after the last", async () => {
    const { result } = setup();
    await ready(result);
    let first!: Promise<void>;
    let second!: Promise<void>;
    act(() => {
      first = result.current.adapter.setShown("a", false);
      second = result.current.adapter.setHero("b", true);
    });
    await act(async () => Promise.all([first, second]));
    expect(writes().map((call) => [call.args.path?.id, call.args.headers?.["If-Match"]])).toEqual([
      ["a", '"rev-1"'],
      ["b", '"rev-2"'],
    ]);
    expect(result.current.adapter.conflict).toBeNull();
    expect(result.current.adapter.rows.map((entry) => [entry.shown, entry.hero])).toEqual([
      [false, false],
      [true, true],
    ]);
  });

  it("keeps the attempted order after a 412 and drops it on reload", async () => {
    const { result } = setup();
    await ready(result);
    const token = result.current.adapter.orderToken;
    revision = 2;
    await act(async () => result.current.adapter.reorder(["b", "a"], token));
    expect(writes()[0]!.args.headers?.["If-Match"]).toBe('"rev-1"');
    expect(result.current.adapter.conflict).toEqual({ scope: "page" });
    expect(result.current.adapter.rows.map((entry) => entry.id)).toEqual(["b", "a"]);
    expect(result.current.adapter.canReorder).toBe(false);
    await act(async () => result.current.adapter.reload());
    expect(result.current.adapter.conflict).toBeNull();
    expect(result.current.adapter.rows.map((entry) => entry.id)).toEqual(["a", "b"]);
  });

  describe("turning several rows on or off", () => {
    /** Row versions like the server's: each row has its own. */
    function perRowVersions() {
      const implementation = mocks.request.getMockImplementation()!;
      const versions = new Map<string, number>();
      let inFlight = 0;
      const stats = { maxInFlight: 0 };
      mocks.request.mockImplementation(async (operation: string, args: Args = {}) => {
        const id = args.path?.id;
        if (operation === "GET /api/v2/admin/sections/{id}" || operation.startsWith("PATCH ")) {
          calls.push({ operation, args });
          inFlight++;
          stats.maxInFlight = Math.max(stats.maxInFlight, inFlight);
          await new Promise((resolve) => setTimeout(resolve, 5));
          inFlight--;
          const version = `"row-${id}-${versions.get(id!) ?? 1}"`;
          if (operation.startsWith("GET ")) {
            args.onResponse?.(new Response(null, { headers: { ETag: version } }));
            return { ...rows.find((entry) => entry.id === id)! };
          }
          if (args.headers?.["If-Match"] !== version)
            throw v2Problem(412, "precondition_failed", "Changed on another client");
          versions.set(id!, (versions.get(id!) ?? 1) + 1);
          rows = rows.map((entry) => (entry.id === id ? { ...entry, ...args.body } : entry));
          return rows.find((entry) => entry.id === id);
        }
        return implementation(operation, args);
      });
      return stats;
    }

    it("writes up to four rows at a time, reports the row that changed, and refetches once", async () => {
      rows = ["a", "b", "c", "d", "e", "f"].map((id, index) => row(id, { position: index }));
      const { result } = setup();
      await ready(result);
      const stats = perRowVersions();
      rows = rows.map((entry) =>
        entry.id === "b" ? { ...entry, title: "Renamed elsewhere" } : entry,
      );
      calls = [];
      let outcome!: Awaited<ReturnType<typeof result.current.adapter.setShownMany>>;
      await act(async () => {
        outcome = await result.current.adapter.setShownMany(["a", "b", "c", "d", "e", "f"], false);
      });
      expect(outcome.changedIds.sort()).toEqual(["a", "c", "d", "e", "f"]);
      expect(outcome.failures).toEqual([
        expect.objectContaining({ id: "b", title: "Title b", reason: "changed" }),
      ]);
      const patched = writes().map((call) => [call.args.path?.id, call.args.body]);
      expect(patched).toHaveLength(5);
      expect(patched).not.toContainEqual(["b", expect.anything()]);
      expect(patched).toContainEqual(["a", { enabled: false }]);
      expect(stats.maxInFlight).toBe(4);
      // One refetch fence for the whole batch, not one per row.
      expect(calls.filter((call) => call.operation === "GET /api/v2/admin/sections")).toHaveLength(
        1,
      );
      expect(result.current.adapter.pending).toBe(false);
      expect(result.current.adapter.rows.find((entry) => entry.id === "b")).toMatchObject({
        title: "Renamed elsewhere",
        shown: true,
      });
    });
  });
});
