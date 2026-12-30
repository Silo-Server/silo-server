import { QueryClient, QueryClientProvider, useQuery, useQueryClient } from "@tanstack/react-query";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type ReactNode, useEffect, useState } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, type ProfileRequestContextSnapshot } from "@/api/client";
import type { SectionOverride, SettingsSectionEntry } from "@/api/types";
import { v2Problem } from "@/api/v2/problems.test-support";
import { sectionKeys } from "@/hooks/queries/keys";
import type { ProfileSectionUpdates } from "@/hooks/queries/sections";
import { useSectionRefreshSignal } from "@/pages/homeSurfaceRefresh";
import HomeScreenSettings from "./HomeScreenSettings";

const mocks = vi.hoisted(() => ({
  request: vi.fn(),
  error: vi.fn(),
  success: vi.fn(),
  dismiss: vi.fn(),
}));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("sonner", () => ({
  toast: { success: mocks.success, error: mocks.error, dismiss: mocks.dismiss },
}));
vi.mock("@/hooks/queries/libraries", () => ({
  useUserLibraries: () => ({
    data: [{ id: 1, name: "Movies", type: "movies" }],
    isPending: false,
    isError: false,
  }),
}));
vi.mock("@/hooks/queries/homeRows/useRowCollectionOptions", () => ({
  useProfileRowCollections: () => undefined,
}));

type Args = {
  body?: { overrides?: SectionOverride[]; enabled?: boolean };
  profileContext?: ProfileRequestContextSnapshot;
};

const PENDING: NonNullable<ProfileSectionUpdates["pending"]> = {
  pages: [
    {
      scope: "home",
      name: "",
      new: [pendingRow("Award Winners")],
      changed: [pendingRow("Top Rated"), pendingRow("Quiet", { hidden: true })],
      removed: [],
    },
    {
      scope: "library",
      library_id: "1",
      name: "Movies",
      new: [],
      changed: [],
      removed: [pendingRow("Old Row")],
    },
  ],
};

type PendingRow = NonNullable<ProfileSectionUpdates["pending"]>["pages"][number]["changed"][number];

function pendingRow(title: string, extra: Partial<PendingRow> = {}): PendingRow {
  return { id: title, title, section_type: "random", hidden: false, locked: false, ...extra };
}

/** A small server: it locks a row on any stored difference but the position. */
let supported: boolean;
let serverVersionShown: boolean;
let serverKind: string;
let rows: Array<{ id: string; title: string; featured?: boolean }>;
let saved: SectionOverride[];
let updates: ProfileSectionUpdates;
let calls: Array<{ operation: string; body?: Args["body"]; profile?: string }>;
let fail: Map<string, unknown>;
let gates: Map<string, Promise<void>>;

function settings(): SettingsSectionEntry[] {
  const profilePick = saved.find((o) => o.featured && !o.hidden)?.section_id;
  return rows
    .map((row, index): SettingsSectionEntry => {
      const o = saved.find((entry) => entry.section_id === row.id);
      const locked = Boolean(o?.hidden || o?.title || o?.item_limit || o?.featured !== undefined);
      return {
        id: row.id,
        section_type: "random",
        title: o?.title ?? row.title,
        default_title: row.title,
        featured: profilePick ? profilePick === row.id : row.featured === true && !o?.hidden,
        item_limit: o?.item_limit ?? 20,
        hidden: o?.hidden ?? false,
        is_custom: false,
        customized: Boolean(o),
        position: o?.position ?? index,
        config: {},
        ...(locked && {
          locked,
          server_version: serverVersionShown
            ? {
                title: row.title,
                section_type: serverKind,
                item_limit: 40,
                featured: false,
                config: {},
              }
            : undefined,
        }),
      };
    })
    .sort((a, b) => a.position - b.position);
}

const puts = (operation = "PUT /api/v2/profile/sections") =>
  calls.filter((call) => call.operation === operation);
const UPDATES_PUT = "PUT /api/v2/profile/section-updates";
const UPDATES_GET = "GET /api/v2/profile/section-updates";

function gate(operation: string) {
  let open = () => {};
  gates.set(
    operation,
    new Promise<void>((resolve) => {
      open = () => {
        gates.delete(operation);
        resolve();
      };
    }),
  );
  return () => act(async () => open());
}

beforeEach(() => {
  vi.clearAllMocks();
  setAccessToken("token");
  setProfileId("parent");
  supported = true;
  serverVersionShown = true;
  serverKind = "random";
  rows = [
    { id: "a", title: "Alpha", featured: true },
    { id: "b", title: "Beta" },
  ];
  saved = [];
  updates = { enabled: true };
  calls = [];
  fail = new Map();
  gates = new Map();
  mocks.request.mockImplementation(async (operation: string, args: Args = {}) => {
    calls.push({ operation, body: args.body, profile: args.profileContext?.profileId });
    await gates.get(operation);
    if (fail.has(operation)) throw fail.get(operation);
    switch (operation) {
      case "GET /api/v2/profile/sections/flags":
        return supported ? { section_updates: true } : {};
      case "GET /api/v2/profile/sections/settings":
        return { items: settings() };
      case "GET /api/v2/profile/sections":
        return { items: saved };
      case "PUT /api/v2/profile/sections":
        saved = args.body!.overrides!;
        return { items: saved };
      case UPDATES_GET:
        return updates;
      case UPDATES_PUT:
        updates = args.body!.enabled ? { enabled: true } : { enabled: false, pending: PENDING };
        return updates;
      default:
        return { items: [], categories: {} };
    }
  });
});

afterEach(() => {
  setProfileId(null);
  setAccessToken(null);
});

function renderPage(path = "/") {
  const user = userEvent.setup();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const app = (page: ReactNode) => (
    <MemoryRouter initialEntries={[path]}>
      <QueryClientProvider client={client}>{page}</QueryClientProvider>
    </MemoryRouter>
  );
  const view = render(app(<HomeScreenSettings />));
  return { user, view, show: (page: ReactNode) => view.rerender(app(page)) };
}

async function open(path?: string) {
  const page = renderPage(path);
  await screen.findByRole("button", { name: "More for Alpha" });
  await waitFor(() => expect(rowSwitch("Alpha")).toBeEnabled());
  return page;
}

const updatesSwitch = () => screen.findByRole("switch", { name: "Get updates from the server" });
const rowSwitch = (title: string) =>
  screen.getByRole("switch", { name: new RegExp(`Show ${title} on`) });
const rowItem = (id: string) => document.querySelector(`[data-row-id="${id}"]`) as HTMLElement;
const toastTexts = () => mocks.success.mock.calls.map(([text]) => text as string);
const lastUndo = () =>
  (mocks.success.mock.calls.at(-1)![1] as { action: { onClick: () => void } }).action.onClick;

it("has no switch, tag or note on a server without the capability", async () => {
  supported = false;
  const { user } = await open();
  await waitFor(() => expect(screen.queryByText("Get updates from the server")).toBeNull());
  expect(calls.some((call) => call.operation === UPDATES_GET)).toBe(false);
  await user.click(screen.getByRole("button", { name: "More for Beta" }));
  await user.click(await screen.findByRole("menuitem", { name: "Edit row…" }));
  await screen.findByRole("dialog");
  expect(screen.queryByText(/locks this row/)).toBeNull();
});

it("turns updates off at once and reads the pages again", async () => {
  const { user } = await open();
  const reads = puts("GET /api/v2/profile/sections/settings").length;
  await user.click(await updatesSwitch());
  await waitFor(() =>
    expect(toastTexts()).toEqual(["Server updates are off. Your rows stay as they are."]),
  );
  expect(puts(UPDATES_PUT).map((call) => call.body)).toEqual([{ enabled: false }]);
  await waitFor(() =>
    expect(puts("GET /api/v2/profile/sections/settings").length).toBeGreaterThan(reads),
  );
  expect(await updatesSwitch()).not.toBeChecked();
});

// Home reads its layout, then loads each row's titles itself and starts over on
// the refresh signal. Both reads can begin before the save and end after it.
it.each([
  ["a row", "PUT /api/v2/profile/sections", async () => rowSwitch("Beta")],
  ["the updates switch", UPDATES_PUT, updatesSwitch],
])("refreshes a Home opened while %s was saving", async (_, operation, control) => {
  const release = gate(operation);
  const { user, show } = await open();
  await user.click(await control());
  await waitFor(() => expect(puts(operation)).toHaveLength(1));
  let server = "old";
  const layouts: Array<() => void> = [];
  const rowReads: Array<() => void> = [];
  const read = (waiting: Array<() => void>) => {
    const answer = server;
    return new Promise<string>((resolve) => waiting.push(() => resolve(answer)));
  };
  function OpenHome() {
    const client = useQueryClient();
    const { data: signal } = useSectionRefreshSignal();
    const [titles, setTitles] = useState("");
    const layout = useQuery({
      queryKey: sectionKeys.homeLayout(),
      queryFn: () => read(layouts),
    });
    useEffect(() => {
      client
        .fetchQuery({
          queryKey: sectionKeys.homeItems("b"),
          queryFn: () => read(rowReads),
          staleTime: Number.POSITIVE_INFINITY,
        })
        .then(setTitles, () => {});
    }, [client, signal]);
    return <p>{`${layout.data} layout, ${titles} titles`}</p>;
  }
  show(<OpenHome />);
  await waitFor(() => expect([layouts.length, rowReads.length]).toEqual([1, 1]));
  server = "new";
  await release();
  await waitFor(() => expect(layouts).toHaveLength(2));
  await act(async () => [layouts[0]!, rowReads[0]!, layouts[1]!].forEach((answer) => answer()));
  await waitFor(() => expect(rowReads).toHaveLength(2));
  await act(async () => rowReads[1]!());
  expect(await screen.findByText("new layout, new titles")).toBeInTheDocument();
});

it("sends one change for a quick double click", async () => {
  const release = gate(UPDATES_PUT);
  const { user } = await open();
  await user.dblClick(await updatesSwitch());
  expect(await updatesSwitch()).toHaveAttribute("aria-disabled", "true");
  await release();
  await waitFor(() => expect(mocks.success).toHaveBeenCalledOnce());
  expect(puts(UPDATES_PUT)).toHaveLength(1);
  expect(await updatesSwitch()).not.toBeChecked();
});

it.each([
  [v2Problem(409, "conflict", "too large"), /too many rows/],
  [new Error("offline"), /Couldn’t change server updates/],
])("switches back and says why when turning off fails", async (error, message) => {
  fail.set(UPDATES_PUT, error);
  const { user } = await open();
  await user.click(await updatesSwitch());
  await waitFor(() => expect(mocks.error).toHaveBeenCalledWith(expect.stringMatching(message)));
  await waitFor(async () => expect(await updatesSwitch()).toBeChecked());
});

it("turns updates off only after the changes before it are saved", async () => {
  const release = gate("PUT /api/v2/profile/sections");
  const { user } = await open();
  await user.click(rowSwitch("Beta"));
  await user.click(await updatesSwitch());
  expect(puts(UPDATES_PUT)).toHaveLength(0);
  await release();
  await waitFor(() => expect(puts(UPDATES_PUT)).toHaveLength(1));
  expect(saved.find((o) => o.section_id === "b")?.hidden).toBe(true);
});

// The rows carry no `changes`, as from a server before that field: only names show.
it("lists what arrives by page before turning updates back on", async () => {
  updates = { enabled: false, pending: PENDING };
  const { user } = await open();
  await user.click(await updatesSwitch());
  const dialog = await screen.findByRole("dialog", { name: "Get server updates again?" });
  expect(within(dialog).getByRole("region", { name: "Home" })).toHaveTextContent(
    "NewAward WinnersChangedTop RatedQuiet (hidden)",
  );
  expect(within(dialog).getByRole("region", { name: "Movies" })).toHaveTextContent(
    "RemovedOld Row",
  );
  await user.click(within(dialog).getByRole("button", { name: "Keep updates off" }));
  expect(puts(UPDATES_PUT)).toHaveLength(0);
  await waitFor(async () => expect(await updatesSwitch()).toHaveFocus());

  await user.click(await updatesSwitch());
  await user.click(await screen.findByRole("button", { name: "Turn on updates" }));
  await waitFor(() =>
    expect(toastTexts()).toEqual([
      "Server updates are on. 1 new row, 2 changed rows, 1 removed row.",
    ]),
  );
});

it("says what changes on each row before turning updates back on", async () => {
  const changed = [
    pendingRow("Top Rated", { changes: ["item_limit"], item_limit: 40 }),
    pendingRow("Short", { changes: ["item_limit"], item_limit: 1 }),
    pendingRow("Drama", { changes: ["options"] }),
    pendingRow("Banner", { changes: ["hero"], featured: true }),
    pendingRow("Old Banner", { changes: ["hero"], featured: false }),
    pendingRow("Mine", { changes: ["position"], locked: true }),
    pendingRow("Best of All", {
      changes: ["title", "item_limit", "position"],
      previous_title: { title: "Favorites" },
      item_limit: 12,
    }),
    pendingRow("Quiet", { changes: ["options"], hidden: true }),
    // Nothing to add to the name: a collection list has no title count, and a
    // newer server may name a change this app does not know.
    pendingRow("Posters", {
      changes: ["item_limit"],
      item_limit: 5,
      section_type: "collection_posters",
    }),
    pendingRow("Future", { changes: ["something_new"] }),
  ];
  updates = {
    enabled: false,
    pending: { pages: [{ scope: "home", name: "", new: [], changed, removed: [] }] },
  };
  const { user } = await open();
  await user.click(await updatesSwitch());
  const dialog = await screen.findByRole("dialog", { name: "Get server updates again?" });
  expect(
    within(dialog)
      .getAllByRole("listitem")
      .map((item) => item.textContent),
  ).toEqual([
    "Top Rated: 40 titles",
    "Short: 1 title",
    "Drama: new options",
    "Banner: now the hero banner",
    "Old Banner: no longer the hero banner",
    "Mine: moved",
    "Best of All: renamed from “Favorites”, 12 titles, moved",
    "Quiet (hidden): new options",
    "Posters",
    "Future",
  ]);
});

it("turns updates on without asking when nothing waits", async () => {
  updates = { enabled: false, pending: { pages: [] } };
  const { user } = await open();
  await user.click(await updatesSwitch());
  await waitFor(() => expect(toastTexts()).toEqual(["Server updates are on."]));
  expect(screen.queryByRole("dialog")).toBeNull();
});

// A server that can't read the kept pages fails every read of them and says
// only that updates are off.
it("turns updates on when the server can't read the pages it kept", async () => {
  updates = { enabled: false };
  fail.set("GET /api/v2/profile/sections/settings", v2Problem(500, "internal", "unreadable"));
  fail.set("GET /api/v2/profile/sections", v2Problem(500, "internal", "unreadable"));
  const { user } = renderPage();
  const control = await updatesSwitch();
  await waitFor(() => expect(control).toHaveAttribute("aria-checked", "false"));
  expect(screen.queryByRole("button", { name: "More for Alpha" })).toBeNull();
  const turnedOn = gate(UPDATES_PUT);
  await user.click(control);
  await waitFor(() =>
    expect(puts(UPDATES_PUT).map((call) => call.body)).toEqual([{ enabled: true }]),
  );
  expect(screen.queryByRole("dialog")).toBeNull();
  fail.clear();
  await turnedOn();
  expect(await screen.findByRole("button", { name: "More for Alpha" })).toBeInTheDocument();
  expect(await updatesSwitch()).toBeChecked();
});

it("stays off when what waits can't be loaded", async () => {
  updates = { enabled: false, pending: PENDING };
  const { user } = await open();
  const control = await updatesSwitch();
  fail.set(UPDATES_GET, new Error("offline"));
  await user.click(control);
  await waitFor(() => expect(mocks.error).toHaveBeenCalledOnce());
  expect(puts(UPDATES_PUT)).toHaveLength(0);
  expect(await updatesSwitch()).not.toBeChecked();
});

it("tags a hidden row Locked and unlocks it again from the message's Undo", async () => {
  const { user } = await open();
  await user.click(rowSwitch("Beta"));
  await waitFor(() =>
    expect(toastTexts()).toEqual(["“Beta” is locked. Server updates won’t change it."]),
  );
  expect(within(rowItem("b")).getByText("Locked")).toBeInTheDocument();
  await act(async () => lastUndo()());
  await waitFor(() =>
    expect(toastTexts().at(-1)).toBe("“Beta” is unlocked and gets server updates again."),
  );
  // A shared id would lose this message: Undo is still closing the one that had it.
  expect(mocks.success.mock.calls.at(-1)![1]).toBeUndefined();
  expect(saved.some((o) => o.section_id === "b")).toBe(false);
  expect(within(rowItem("b")).queryByText("Locked")).toBeNull();
});

it("gives the banner back to the row that had it when a new hero is undone", async () => {
  saved = [{ id: "ob", section_id: "b", featured: true }];
  rows.push({ id: "c", title: "Gamma" });
  const { user } = await open();
  await user.click(screen.getByRole("button", { name: "More for Gamma" }));
  await user.click(await screen.findByRole("menuitem", { name: "Use as hero banner" }));
  await waitFor(() => expect(saved.find((o) => o.section_id === "c")?.featured).toBe(true));
  // Beta only lost the banner: no hero choice is stored for it.
  expect(saved.find((o) => o.section_id === "b")?.featured).toBeUndefined();
  await waitFor(() => expect(toastTexts()).toContainEqual(expect.stringContaining("Gamma")));
  const gamma = mocks.success.mock.calls.find(([text]) => (text as string).includes("Gamma"))!;
  await act(async () => (gamma[1] as { action: { onClick: () => void } }).action.onClick());
  await waitFor(() => expect(saved.find((o) => o.section_id === "b")?.featured).toBe(true));
  expect(saved.some((o) => o.section_id === "c")).toBe(false);
});

it("undoes nothing after a newer change, for another profile or once the page is gone", async () => {
  const { user, view } = await open();
  await user.click(rowSwitch("Beta"));
  await waitFor(() => expect(mocks.success).toHaveBeenCalledOnce());
  const undoHide = lastUndo();
  await user.click(rowSwitch("Beta"));
  expect(mocks.dismiss).toHaveBeenCalledWith("row-lock:b");
  await waitFor(() => expect(mocks.success).toHaveBeenCalledTimes(2));
  let count = puts().length;
  await act(async () => undoHide());
  expect(puts()).toHaveLength(count);

  await user.click(rowSwitch("Beta"));
  await waitFor(() => expect(mocks.success).toHaveBeenCalledTimes(3));
  count = puts().length;
  setProfileId("child");
  await act(async () => lastUndo()());
  expect(puts()).toHaveLength(count);

  setProfileId("parent");
  await user.click(rowSwitch("Alpha"));
  await waitFor(() => expect(mocks.success).toHaveBeenCalledTimes(4));
  count = puts().length;
  view.unmount();
  await act(async () => lastUndo()());
  expect(puts()).toHaveLength(count);
});

it("offers no Undo for a row that locked after the page was left", async () => {
  const { user, view } = await open();
  const reads = puts("GET /api/v2/profile/sections/settings").length;
  const release = gate("GET /api/v2/profile/sections/settings");
  await user.click(rowSwitch("Beta"));
  await waitFor(() =>
    expect(puts("GET /api/v2/profile/sections/settings").length).toBeGreaterThan(reads),
  );
  view.unmount();
  await release();
  await waitFor(() =>
    expect(toastTexts()).toEqual(["“Beta” is locked. Server updates won’t change it."]),
  );
  expect(mocks.success.mock.calls[0]![1]).toBeUndefined();
});

it("drops the switch and says nothing for a profile left mid-save", async () => {
  const release = gate("PUT /api/v2/profile/sections");
  const { user } = await open();
  await user.click(rowSwitch("Beta"));
  await user.click(await updatesSwitch());
  setProfileId("child");
  await release();
  await waitFor(() => expect(rowSwitch("Alpha")).toBeEnabled());
  expect(puts(UPDATES_PUT)).toHaveLength(0);
  expect(mocks.success).not.toHaveBeenCalled();
});

it("reads what waits again only after a save that failed", async () => {
  updates = { enabled: false, pending: PENDING };
  const { user } = await open();
  await updatesSwitch();
  await user.click(rowSwitch("Beta"));
  await waitFor(() => expect(mocks.success).toHaveBeenCalledOnce());
  expect(puts(UPDATES_GET)).toHaveLength(1);
  fail.set("PUT /api/v2/profile/sections", new Error("offline"));
  await user.click(rowSwitch("Alpha"));
  await waitFor(() => expect(puts(UPDATES_GET)).toHaveLength(2));
});

// The server leaves its version out when the profile can't open what it shows.
it("warns that a row may go away instead of promising it stays", async () => {
  saved = [{ id: "ob", section_id: "b", position: 1, title: "Mine" }];
  serverVersionShown = false;
  const { user } = await open();
  await user.click(screen.getByRole("button", { name: "More for Mine" }));
  await user.click(await screen.findByRole("menuitem", { name: /Unlock and use/ }));
  const dialog = await screen.findByRole("dialog", { name: "Unlock “Mine”?" });
  expect(dialog).toHaveTextContent(/the row may disappear from the page/);
  expect(dialog).not.toHaveTextContent(/stays where you put it/);
});

it("says when the server's row is another kind now", async () => {
  saved = [{ id: "ob", section_id: "b", position: 1, title: "Mine" }];
  serverKind = "watchlist";
  const { user } = await open();
  await user.click(screen.getByRole("button", { name: "More for Mine" }));
  await user.click(await screen.findByRole("menuitem", { name: /Unlock and use/ }));
  const dialog = await screen.findByRole("dialog", { name: "Unlock “Mine”?" });
  expect(dialog).toHaveTextContent(/Shows.*becomes Watchlist/);
});

it("says nothing about locks when the save fails", async () => {
  fail.set("PUT /api/v2/profile/sections", new Error("offline"));
  const { user } = await open();
  await user.click(rowSwitch("Beta"));
  await waitFor(() => expect(mocks.error).toHaveBeenCalledOnce());
  expect(mocks.success).not.toHaveBeenCalled();
  await waitFor(() => expect(rowSwitch("Beta")).toBeChecked());
});

it("lists what unlocking changes and keeps the row's place", async () => {
  saved = [
    { id: "ob", section_id: "b", position: 0, title: "Mine" },
    { id: "oa", section_id: "a", position: 1 },
  ];
  const { user } = await open();
  await user.click(screen.getByRole("button", { name: "More for Alpha" }));
  expect(screen.queryByRole("menuitem", { name: /Unlock/ })).toBeNull();
  await user.keyboard("{Escape}");

  await user.click(screen.getByRole("button", { name: "More for Mine" }));
  expect(screen.queryByRole("menuitem", { name: "Use the original name" })).toBeNull();
  await user.click(await screen.findByRole("menuitem", { name: /Unlock and use/ }));
  const dialog = await screen.findByRole("dialog", { name: "Unlock “Mine”?" });
  expect(within(dialog).getByText("Mine becomes Beta")).toBeInTheDocument();
  expect(within(dialog).getByText("20 becomes 40")).toBeInTheDocument();
  await user.click(within(dialog).getByRole("button", { name: "Unlock row" }));
  await waitFor(() =>
    expect(toastTexts()).toEqual(["“Beta” is unlocked and uses the server’s settings."]),
  );
  expect(puts().at(-1)!.body!.overrides).toContainEqual({
    id: "ob",
    section_id: "b",
    position: 0,
  });
  await waitFor(() => expect(screen.getByRole("button", { name: "More for Beta" })).toHaveFocus());
});

it.each([
  [false, "home", /^Your Home goes back to the server’s rows from when you turned updates off\.$/],
  [
    false,
    "1",
    /^Your Movies page goes back to the server’s rows from when you turned updates off\./,
  ],
  [true, "home", /^Your Home goes back to the rows the server shows everyone\.$/],
])(
  "says which rows a reset brings back with updates on: %s, page %s",
  async (enabled, page, text) => {
    updates = { enabled };
    const { user } = await open(`/?page=${page}`);
    await waitFor(async () =>
      expect((await updatesSwitch()).getAttribute("aria-checked")).toBe(String(enabled)),
    );
    await user.click(screen.getByRole("button", { name: "More" }));
    await user.click(await screen.findByRole("menuitem", { name: /^Reset / }));
    expect(await screen.findByText(text)).toBeInTheDocument();
  },
);
