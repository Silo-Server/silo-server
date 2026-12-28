import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, type ProfileRequestContextSnapshot } from "@/api/client";
import type { SectionOverride, SettingsSectionEntry } from "@/api/types";
import { v2Problem } from "@/api/v2/problems.test-support";
import { useProfileHomeRows } from "./useProfileHomeRows";

const mocks = vi.hoisted(() => ({ request: vi.fn(), error: vi.fn(), success: vi.fn() }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("sonner", () => ({ toast: { success: mocks.success, error: mocks.error } }));

type Args = {
  profileContext?: ProfileRequestContextSnapshot;
  query?: { scope?: string; library_id?: string };
  body?: { overrides: SectionOverride[]; listed_ids?: string[] };
};

function entry(id: string, overrides: Partial<SettingsSectionEntry> = {}): SettingsSectionEntry {
  return {
    id,
    section_type: "recently_added",
    title: `Title ${id}`,
    featured: false,
    item_limit: 20,
    hidden: false,
    is_custom: false,
    customized: false,
    position: 0,
    config: {},
    ...overrides,
  };
}

/** The server rows of each page and the overrides the profile saved for it. */
let pages: Record<string, { rows: SettingsSectionEntry[]; saved: SectionOverride[] }>;
let puts: Array<{
  page: string;
  overrides: SectionOverride[];
  listed_ids?: string[];
  profileId?: string;
}>;
let calls: string[];
/** Operations a test holds open; each call parks until the test settles it. */
let held: Map<string, Array<{ resolve: () => void; reject: (error: unknown) => void }>>;

function pageKey(args: Args) {
  return args.query?.scope === "library" ? `library:${args.query.library_id}` : "home";
}

/** The page as the settings route resolves it: server rows with the saved overrides applied. */
function resolve(key: string): SettingsSectionEntry[] {
  const { rows, saved } = pages[key]!;
  const byRow = new Map(saved.filter((o) => o.section_id).map((o) => [o.section_id!, o]));
  const resolved: SettingsSectionEntry[] = [];
  rows.forEach((row, index) => {
    const override = byRow.get(row.id);
    if (override?.removed) return;
    resolved.push({
      ...row,
      position: override?.position ?? index,
      hidden: override?.hidden ?? row.hidden,
      title: override?.title || row.title,
      customized: Boolean(override),
    });
  });
  for (const own of saved.filter((o) => !o.section_id)) {
    resolved.push(
      entry(own.id!, {
        section_type: own.section_type!,
        title: own.title!,
        hidden: Boolean(own.hidden),
        position: own.position ?? 0,
        is_custom: true,
        customized: true,
        config: own.config,
      }),
    );
  }
  return resolved.sort((a, b) => a.position - b.position);
}

function hold(operation: string) {
  held.set(operation, []);
}

async function settle(operation: string, error?: unknown) {
  await waitFor(() => expect(held.get(operation)?.length).toBeGreaterThan(0));
  const call = held.get(operation)!.shift()!;
  await act(async () => (error ? call.reject(error) : call.resolve()));
}

beforeEach(() => {
  vi.clearAllMocks();
  setAccessToken("token");
  setProfileId("parent");
  pages = {
    home: {
      rows: [entry("a"), entry("b", { position: 1 }), entry("c", { position: 2 })],
      saved: [],
    },
    "library:7": { rows: [entry("lib")], saved: [] },
  };
  puts = [];
  calls = [];
  held = new Map();
  mocks.request.mockImplementation(async (operation: string, args: Args = {}) => {
    calls.push(operation);
    const queue = held.get(operation);
    if (queue) {
      await new Promise<void>((resolve, reject) => queue.push({ resolve, reject }));
    }
    const key = pageKey(args);
    if (operation === "GET /api/v2/profile/sections/settings") return { items: resolve(key) };
    if (operation === "GET /api/v2/profile/sections") return { items: pages[key]!.saved };
    if (operation === "PUT /api/v2/profile/sections") {
      puts.push({
        page: key,
        overrides: args.body!.overrides,
        listed_ids: args.body!.listed_ids,
        profileId: args.profileContext?.profileId,
      });
      pages[key]!.saved = args.body!.overrides;
      return { items: args.body!.overrides };
    }
    if (operation === "DELETE /api/v2/profile/sections") {
      pages[key]!.saved = [];
      return undefined;
    }
    throw new Error(`Unexpected ${operation}`);
  });
});

afterEach(() => {
  setProfileId(null);
  setAccessToken(null);
});

function setup() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return renderHook(() => useProfileHomeRows(), { wrapper });
}

async function ready() {
  const view = setup();
  await waitFor(() => expect(view.result.current.canEdit).toBe(true));
  return view;
}

const hiddenIds = (overrides: SectionOverride[]) =>
  overrides.filter((o) => o.hidden).map((o) => o.section_id ?? o.id);
const shownTitles = (sections: SettingsSectionEntry[]) =>
  sections.filter((s) => !s.hidden).map((s) => s.id);

describe("useProfileHomeRows", () => {
  it("merges changes made while a save is in flight into one next save", async () => {
    const { result } = await ready();
    hold("PUT /api/v2/profile/sections");

    act(() => result.current.setHidden("a", true));
    act(() => result.current.setHidden("b", true));
    act(() => result.current.move("c", ["c", "a", "b"]));

    await settle("PUT /api/v2/profile/sections");
    await settle("PUT /api/v2/profile/sections");
    await waitFor(() => expect(result.current.pending).toBe(false));

    expect(puts).toHaveLength(2);
    expect(puts[1]!.overrides.map((o) => [o.section_id, o.position, o.hidden])).toEqual([
      ["c", 0, false],
      ["a", 1, true],
      ["b", 2, true],
    ]);
    expect(result.current.sections.map((s) => s.id)).toEqual(["c", "a", "b"]);
  });

  it("lists the baseline and every row the draft touched, and replays no marker outside them", async () => {
    // A removal the page no longer shows: the settings read omits row `gone`.
    pages.home!.saved = [{ id: "ov-gone", section_id: "gone", removed: true }];
    const { result } = await ready();
    hold("PUT /api/v2/profile/sections");

    // The save that creates row x is in flight when x is deleted again.
    act(() => result.current.saveSection(entry("x", { is_custom: true, title: "X", position: 3 })));
    act(() => result.current.remove("x"));
    await settle("PUT /api/v2/profile/sections");
    await settle("PUT /api/v2/profile/sections");
    await waitFor(() => expect(result.current.pending).toBe(false));

    expect(puts).toHaveLength(2);
    // Soft, so a save without `listed_ids` fails both predicates as assertions
    // instead of stopping at the first.
    expect.soft(puts[1]!.listed_ids).toBeDefined();
    expect.soft([...(puts[1]!.listed_ids ?? [])].sort()).toEqual(["a", "b", "c", "x"]);
    expect.soft(puts[1]!.overrides.some((o) => o.section_id === "gone")).toBe(false);
    expect(puts[1]!.overrides.some((o) => o.id === "x")).toBe(false);
  });

  it("does not pin an admin edit that lands between two saves of one burst", async () => {
    const { result } = await ready();
    hold("PUT /api/v2/profile/sections");

    act(() => result.current.setHidden("a", true));
    // An admin changes row b's size and moves row c above it while the first
    // save is in flight, so the refetch after it reads the admin's new rows.
    pages.home!.rows = [
      entry("a"),
      entry("c", { position: 1 }),
      entry("b", { position: 2, item_limit: 30 }),
    ];
    act(() => result.current.setHidden("c", true));

    await settle("PUT /api/v2/profile/sections");
    await settle("PUT /api/v2/profile/sections");
    await waitFor(() => expect(result.current.pending).toBe(false));

    // The second save stores only the rows the profile hid, with no positions
    // and nothing for row b, which keeps following the admin.
    expect(puts[1]!.overrides.map((o) => o.section_id)).toEqual(["a", "c"]);
    expect(puts[1]!.overrides.every((o) => o.position === undefined)).toBe(true);
    expect(puts[1]!.overrides.every((o) => o.item_limit === undefined)).toBe(true);
  });

  it("keeps an older edit when its save fails and a newer save is queued", async () => {
    pages.home!.rows = [entry("a"), entry("r", { position: 1 }), entry("b", { position: 2 })];
    const { result } = await ready();
    hold("PUT /api/v2/profile/sections");

    // Row r's edit is in flight when the next change is made.
    act(() => result.current.saveSection({ ...result.current.sections[1]!, title: "Renamed" }));
    act(() => result.current.setHidden("b", true));
    await settle("PUT /api/v2/profile/sections", v2Problem(500, "internal", "boom"));
    await settle("PUT /api/v2/profile/sections");
    await waitFor(() => expect(result.current.pending).toBe(false));

    expect(puts.at(-1)!.overrides).toContainEqual(
      expect.objectContaining({ section_id: "r", title: "Renamed" }),
    );
    expect(hiddenIds(puts.at(-1)!.overrides)).toEqual(["b"]);
  });

  it("leaves the last profile's queued rows out of the next profile's save", async () => {
    pages.home!.rows = [entry("a"), entry("r", { position: 1 }), entry("b", { position: 2 })];
    const { result } = await ready();
    hold("PUT /api/v2/profile/sections");

    act(() => result.current.setHidden("a", true));
    await waitFor(() => expect(held.get("PUT /api/v2/profile/sections")).toHaveLength(1));
    // Queued behind the save in flight, then dropped by the profile switch.
    act(() => result.current.saveSection({ ...result.current.sections[1]!, title: "Renamed" }));
    setProfileId("child");
    act(() => result.current.move("b", ["b", "a", "r"]));
    await settle("PUT /api/v2/profile/sections");
    await settle("PUT /api/v2/profile/sections");
    await waitFor(() => expect(result.current.pending).toBe(false));

    expect(puts.map((put) => put.profileId)).toEqual(["parent", "child"]);
    // The parent's queued rename never reaches the child's save.
    expect(puts[1]!.overrides).not.toContainEqual(expect.objectContaining({ title: "Renamed" }));
  });

  it("writes nothing until the saved overrides load", async () => {
    hold("GET /api/v2/profile/sections");
    const { result } = setup();
    await waitFor(() => expect(result.current.sections).toHaveLength(3));

    expect(result.current.ready).toBe(false);
    expect(result.current.canEdit).toBe(false);
    act(() => result.current.setHidden("a", true));
    act(() => result.current.move("c", ["c", "a", "b"]));
    act(() => result.current.reset());
    expect(calls).not.toContain("PUT /api/v2/profile/sections");
    expect(calls).not.toContain("DELETE /api/v2/profile/sections");
    expect(shownTitles(result.current.sections)).toEqual(["a", "b", "c"]);

    await settle("GET /api/v2/profile/sections");
    await waitFor(() => expect(result.current.canEdit).toBe(true));
  });
});
