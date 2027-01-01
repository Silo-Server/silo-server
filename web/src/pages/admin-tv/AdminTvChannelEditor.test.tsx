// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, Outlet, RouterProvider, useLocation } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { AdminTvChannelOnAir, AdminTvSchedulePreview } from "@/api/v2/adminTv";
import { v2 } from "@/api/v2/request";
import { v2Problem } from "@/api/v2/problems.test-support";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { resolveAdminDocumentTitle } from "@/lib/documentTitle";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { reply, TEST_AUTHORITY, tvChannel, tvCollection } from "./adminTv.test-support";
import AdminTvChannelEditor from "./AdminTvChannelEditor";
import type { NewChannelState } from "./channelPresets";
import { preview, readRule, storedRule } from "./scheduleRule.test-support";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
const zone = vi.hoisted(() => ({ name: "UTC" }));
vi.mock("@/hooks/useTVTimeZone", () => ({ useTVTimeZone: () => ({ timeZone: zone.name }) }));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => videoLibraries,
}));
const videoLibraries = vi.hoisted(() => ({
  data: [{ id: 3, name: "Films", type: "movies" }],
  isError: false,
  refetch: () => Promise.resolve({ isSuccess: true }),
}));
const library = vi.hoisted(() => ({ failed: false, refetch: vi.fn() }));
vi.mock("@/hooks/queries/admin/collections", () => ({
  useAdminCollections: () => ({
    data: library.failed
      ? undefined
      : [
          { id: "lc_1", title: "Staff Picks", collection_type: "manual" },
          { id: "lc_2", title: "Top Rated", collection_type: "mdblist", source_config: {} },
        ],
    isLoading: false,
    isError: library.failed,
    refetch: library.refetch,
  }),
}));
vi.mock("@/components/ui/facet-value-picker", () => ({ FacetValuePicker: () => null }));

const CHANNEL = "GET /api/v2/admin/tv/channels/{channel_id}";
const CHANNELS = "GET /api/v2/admin/tv/channels";
const NUMBERS = "GET /api/v2/admin/tv/channel-numbers";
const MEMBERSHIPS = "PUT /api/v2/admin/tv/channels/{channel_id}/collections";
const TV_COLLECTIONS = "GET /api/v2/admin/tv/collections";
const CREATE = "POST /api/v2/admin/tv/channels";
const PATCH = "PATCH /api/v2/admin/tv/channels/{channel_id}";
const ON_AIR = "GET /api/v2/admin/tv/channels/{channel_id}/on-air";
const RULE = "PUT /api/v2/admin/tv/channels/{channel_id}/schedule-rule";
const LOGO = "PUT /api/v2/admin/tv/channels/{channel_id}/logo";
const REMOVE_LOGO = "DELETE /api/v2/admin/tv/channels/{channel_id}/logo";
const PREVIEW = "POST /api/v2/admin/tv/schedule-rule-preview";
const SEARCH = "POST /api/v2/catalog/query";

interface Served {
  channel?: ReturnType<typeof tvChannel>;
  channels?: ReturnType<typeof tvChannel>[];
  tvCollections?: ReturnType<typeof tvCollection>[];
  /** What the preview answers; a function sees the body. */
  preview?: AdminTvSchedulePreview | ((body: Record<string, unknown>) => unknown);
  refuse?: Record<string, unknown>;
  /** What the channel has on, and how many watch it. */
  onAir?: AdminTvChannelOnAir;
  /** The channel as another admin has left it since: what a later read answers. */
  elsewhere?: () => ReturnType<typeof tvChannel> | undefined;
}

function serve({
  channel,
  channels = [],
  tvCollections = [],
  preview: answer = preview(),
  refuse = {},
  onAir = { viewer_count: 0 },
  elsewhere,
}: Served = {}) {
  let version = 1;
  // The channel as the last write left it: each answer carries the writes before it.
  let latest = channel;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    const body = (options as { body?: Record<string, unknown> } | undefined)?.body ?? {};
    if (Object.hasOwn(refuse, op)) return Promise.reject(refuse[op]);
    const etag = `"c${++version}"`;
    if (op === CHANNEL)
      return reply(options, elsewhere?.() ?? channel ?? tvChannel(), { ETag: '"c1"' });
    if (op === ON_AIR) return reply(options, onAir);
    if (op === CHANNELS) return reply(options, { items: channels, page: { has_more: false } });
    if (op === NUMBERS) {
      // As the server answers: one past the highest whole number, and who has the one asked.
      const asked = (options as { query?: { number?: string } }).query?.number;
      const highest = Math.max(0, ...channels.map((other) => Number(other.number) || 0));
      const users = asked ? channels.filter((other) => other.number === asked) : [];
      return reply(options, {
        next_number: String(highest + 1),
        ...(asked ? { number: asked } : {}),
        in_use: users.length > 0,
        used_by: users.map(({ id, name }) => ({ id, name })),
      });
    }
    if (op === TV_COLLECTIONS)
      return reply(options, { items: tvCollections, page: { has_more: false } });
    if (op === MEMBERSHIPS) {
      latest = tvChannel({ ...(latest ?? {}), collection_ids: body.collection_ids as string[] });
      return reply(options, latest);
    }
    if (op === PREVIEW) {
      const value = typeof answer === "function" ? answer(body) : answer;
      if (value instanceof Error) return Promise.reject(value);
      return reply(
        options,
        body.count_only
          ? { ...(value as AdminTvSchedulePreview), count_only: true, slots: [] }
          : value,
      );
    }
    if (op === SEARCH)
      return reply(options, {
        items: [{ content_id: "series:meridian", title: "Cold Meridian", year: 1986 }],
      });
    if (op === CREATE) {
      const rule = body.schedule_rule as Record<string, unknown> | undefined;
      latest = tvChannel({
        id: "9",
        name: String(body.name),
        number: body.number as string,
        etag: '"new"',
        collection_ids: (body.collection_ids as string[]) ?? [],
        ...(rule ? { schedule_rule: readRule(rule) } : {}),
      });
      return reply(options, { ...latest, warnings: [], number_in_use: false, number_used_by: [] });
    }
    if (op === PATCH) {
      latest = tvChannel({ ...(latest ?? {}), ...(body as object), etag });
      return reply(
        options,
        { ...latest, warnings: [], number_in_use: false, number_used_by: [] },
        { ETag: etag },
      );
    }
    if (op === RULE)
      return reply(
        options,
        {
          channel: tvChannel({
            ...(latest ?? { id: "9", name: "Sci-Fi Horizon" }),
            etag,
            schedule_rule: readRule(body),
          }),
          warnings: [],
        },
        { ETag: etag },
      );
    if (op.startsWith("GET ")) return reply(options, { items: [], page: { has_more: false } });
    throw new Error(op);
  }) as never);
}

const bodies = (op: string) =>
  vi
    .mocked(v2)
    .mock.calls.filter(([called]) => called === op)
    .map(([, options]) => (options as { body: Record<string, unknown> }).body);

/** Titles the tab by the address, as the admin shell around every page does. */
function Shell() {
  const { pathname } = useLocation();
  useDocumentTitle(resolveAdminDocumentTitle(pathname));
  return (
    <>
      <p data-testid="address">{pathname}</p>
      <Outlet />
    </>
  );
}

/** The real routes under a data router, so creating moves to the channel's own address. */
function open(entry: string, state?: NewChannelState) {
  const router = createMemoryRouter(
    [
      {
        element: <Shell />,
        children: [
          { path: "/admin/live/channels", element: <p>The channel list</p> },
          {
            element: <AdminTvChannelEditor />,
            children: [{ path: "/admin/live/channels/new" }, { path: "/admin/live/channels/:id" }],
          },
        ],
      },
    ],
    { initialEntries: [{ pathname: entry, state }] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}
const saveBar = () => screen.getByRole("region", { name: "Save channel" });
const previewPane = () => screen.getByRole("region", { name: "Preview" });
const SLOW = { timeout: 4_000 };

function clickSourceInWebKit(search: HTMLElement, option: HTMLElement) {
  // WebKit blurs the search on mouse down unless the press is prevented.
  if (fireEvent.mouseDown(option, { button: 0 })) {
    fireEvent.focusOut(search, { relatedTarget: null });
  }
  expect(option).toBeInTheDocument();
  fireEvent.mouseUp(option);
  fireEvent.click(option);
}

beforeEach(() => {
  zone.name = "UTC";
  library.failed = false;
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

it("starts a new channel at the next free number, and says what is missing before it creates", async () => {
  serve({ channels: [tvChannel({ id: "1", number: "4" }), tvChannel({ id: "2", number: "10" })] });
  open("/admin/live/channels/new");

  await waitFor(() => expect(screen.getByLabelText("Channel number")).toHaveValue("11"));
  expect(saveBar()).toHaveTextContent("Not created yet");
  expect(within(previewPane()).getByText("Nothing to play yet")).toBeVisible();

  fireEvent.click(within(saveBar()).getByRole("button", { name: "Create channel" }));

  const name = screen.getByLabelText("Name");
  expect(name).toBeInvalid();
  expect(name).toHaveAccessibleDescription("Enter a channel name.");
  expect(name).toHaveFocus();
  expect(bodies(CREATE)).toEqual([]);
});

it("creates a channel from the series preset with one save, then moves to its address", async () => {
  serve({ tvCollections: [tvCollection()] });
  const router = open("/admin/live/channels/new", { preset: "series" });

  // The preset leaves the series to choose: focus starts in its search.
  const search = await screen.findByLabelText("Add shows or library collections");
  await waitFor(() => expect(search).toHaveFocus());
  fireEvent.change(search, { target: { value: "merid" } });
  clickSourceInWebKit(search, await screen.findByRole("button", { name: /Cold Meridian/ }, SLOW));
  expect(
    within(screen.getByRole("list", { name: "Picked shows and collections" })).getByText(
      "Cold Meridian",
    ),
  ).toBeVisible();
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Sci-Fi Horizon" } });
  fireEvent.click(await screen.findByRole("checkbox", { name: /Kids/ }));

  // The preview follows: the count first, then the schedule.
  expect(await within(previewPane()).findByRole("listbox", {}, SLOW)).toBeVisible();

  fireEvent.click(within(saveBar()).getByRole("button", { name: "Create channel" }));

  await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/channels/9"));
  // One request: the channel, its rule and its collections, stored together or not at all.
  const [created] = bodies(CREATE);
  expect(created).toMatchObject({
    name: "Sci-Fi Horizon",
    number: "1",
    enabled: true,
    guide_min_duration_seconds: 300,
    schedule_rule: {
      sources: { series_ids: ["series:meridian"] },
      filter: { media_scope: "video" },
      ordering: "shuffle_shows",
      rotation: { balance: "equal", episodes_per_turn: 1, start: "first" },
    },
    collection_ids: ["3"],
  });
  expect(bodies(RULE)).toEqual([]);
  // The order previewed is the order saved.
  const rule = created!.schedule_rule as { seed: number };
  expect(rule.seed).toBe(bodies(PREVIEW).find((body) => !body.count_only)!.seed);
  // The page stayed: no second read of the channel, and nothing left to save.
  expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Sci-Fi Horizon");
  // The tab keeps the channel's name through the move.
  await waitFor(() =>
    expect(screen.getByTestId("address")).toHaveTextContent("/admin/live/channels/9"),
  );
  expect(document.title).toBe("Sci-Fi Horizon · Silo");
  expect(screen.queryByRole("region", { name: "Save channel" })).toBeNull();
});

it("shows what a rule would play: the figures, the next 24 hours, and the selected slot", async () => {
  serve({
    channel: tvChannel({ schedule_rule: storedRule }),
    preview: () =>
      preview({
        first_repeat_seconds: 5 * 3600,
        first_repeat_title: "Cold Meridian",
        airtime: [{ share: 0.625 }, { title: "Cold Meridian", share: 0.375 }],
      }),
  });
  open("/admin/live/channels/7");

  const pane = within(await screen.findByRole("region", { name: "Preview" }));
  await waitFor(
    () =>
      expect(pane.getByTestId("preview-facts")).toHaveTextContent(
        "8 titles · 19 movies and episodes · First repeat after 5h 0m: Cold Meridian · 23h 24m of programs",
      ),
    SLOW,
  );
  expect(pane.getByTestId("preview-airtime")).toHaveTextContent(
    "Most airtime: Movies 63%, Cold Meridian 38%",
  );

  // The channel's guide row, a cell a program, a run of short ones as one.
  const lane = within(pane.getByRole("listbox", { name: "Next 24 hours preview" }));
  const cells = lane.getAllByRole("option");
  expect(cells.map((cell) => cell.getAttribute("aria-label"))).toEqual([
    "Night Harbor (1968), on now, 7:00 PM to 8:36 PM",
    "Cold Meridian · S1:E1 · Pilot, 8:36 PM to 9:20 PM",
    "14 short programs, 9:20 PM to 9:50 PM",
  ]);
  // Colored by type, as the guide is.
  expect(cells.map((cell) => cell.dataset.kind)).toEqual(["movie", "series", undefined]);
  expect(pane.queryByTestId("preview-slot")).toBeNull();

  // One tab stop; the arrow keys move along the row.
  expect(cells.filter((cell) => cell.tabIndex === 0)).toHaveLength(1);
  act(() => cells[0]!.focus());
  expect(cells[0]).toHaveAttribute("aria-selected", "true");
  expect(pane.getByTestId("preview-slot")).toHaveTextContent(
    "Night Harbor (1968)7:00 PM – 8:36 PM · 1h 36m · R",
  );
  fireEvent.keyDown(cells[0]!, { key: "ArrowRight" });
  expect(cells[1]).toHaveAttribute("aria-selected", "true");
  expect(cells[1]).toHaveFocus();
  expect(pane.getByTestId("preview-slot")).toHaveTextContent("Cold Meridian · S1:E1 · Pilot");

  // The preview is of this channel's guide: its seed and its minimum guide duration.
  expect(bodies(PREVIEW).find((body) => !body.count_only)).toMatchObject({
    seed: 41,
    guide_min_duration_seconds: 300,
  });
});

it("says when nothing matches, when too much does, and when the preview fails", async () => {
  serve({
    channel: tvChannel({ schedule_rule: storedRule }),
    preview: preview({ title_count: 0, candidate_count: 0, slots: [] }),
  });
  open("/admin/live/channels/7");
  expect(await screen.findByTestId("preview-nothing", {}, SLOW)).toHaveTextContent(
    "Nothing matches",
  );
  cleanup();

  serve({
    channel: tvChannel({ schedule_rule: storedRule }),
    preview: preview({ truncated: true, candidate_count: 50_000, title_count: 4812 }),
  });
  open("/admin/live/channels/7");
  const over = await screen.findByTestId("preview-over-limit", {}, SLOW);
  expect(over).toHaveTextContent("More than 50,000 files match");
  // What plays is still shown under the warning.
  expect(within(previewPane()).getByRole("listbox")).toBeVisible();
  cleanup();

  let fail = true;
  serve({
    channel: tvChannel({ schedule_rule: storedRule }),
    preview: (body) =>
      fail && !body.count_only ? v2Problem(500, "internal_error", "The preview broke.") : preview(),
  });
  open("/admin/live/channels/7");
  const pane = within(await screen.findByRole("region", { name: "Preview" }));
  expect(await pane.findByText("The preview broke.", {}, SLOW)).toBeVisible();
  fail = false;
  fireEvent.click(pane.getByRole("button", { name: "Try again" }));
  expect(await pane.findByRole("listbox", {}, SLOW)).toBeVisible();
});

it("saves identity and what it plays with one Save, details first, each under the next validator", async () => {
  serve({ channel: tvChannel({ schedule_rule: storedRule }) });
  open("/admin/live/channels/7");

  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Late Movies" } });
  fireEvent.click(screen.getByRole("radio", { name: /Recently added first/ }));
  expect(saveBar()).toHaveTextContent("Unsaved: schedule, channel details");

  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  await waitFor(() => expect(bodies(RULE)).toHaveLength(1));
  expect(bodies(PATCH)).toEqual([{ name: "Late Movies" }]);
  expect(bodies(RULE)[0]).toMatchObject({
    sources: { library_collection_ids: ["lc_1"] },
    ordering: "added",
  });
  // A stored rule keeps its seed: none is sent unless it was reshuffled.
  expect(bodies(RULE)[0]).not.toHaveProperty("seed");
  const sent = vi
    .mocked(v2)
    .mock.calls.filter(([op]) => op === PATCH || op === RULE)
    .map(
      ([, options]) =>
        (options as unknown as { headers: Record<string, string> }).headers["If-Match"],
    );
  expect(sent[0]).toBe('"c1"');
  expect(sent[1]).not.toBe('"c1"');
  await waitFor(() => expect(screen.queryByRole("region", { name: "Save channel" })).toBeNull());
});

const refusedOrdering = v2Problem(422, "validation_failed", "Invalid rule.");
refusedOrdering.problem.errors = [
  { location: "body.ordering", code: "invalid", detail: "This order needs one collection." },
];

it("keeps what was saved when a later write is refused, and says the refusal at its part", async () => {
  serve({
    channel: tvChannel({ schedule_rule: storedRule }),
    refuse: {
      [RULE]: refusedOrdering,
    },
  });
  open("/admin/live/channels/7");

  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Late Movies" } });
  fireEvent.click(screen.getByRole("radio", { name: /Recently added first/ }));
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  expect(await screen.findByText("This order needs one collection.")).toBeVisible();
  // The name is saved; only what it plays is still unsaved.
  await waitFor(() => expect(saveBar()).toHaveTextContent("Unsaved: schedule"));
  expect(saveBar()).not.toHaveTextContent("channel details");
  expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Late Movies");
});

it("replaces a deleted library with the one picked, and saves nothing until one is", async () => {
  const rule = {
    ...storedRule,
    sources: { library_collection_ids: [], series_ids: [], match: "any" as const },
    filter: { ...storedRule.filter, library_ids: ["5"] },
  };
  serve({ channel: tvChannel({ schedule_rule: rule }) });
  open("/admin/live/channels/7");
  expect(await screen.findByText(/libraries this channel plays from were deleted/)).toBeVisible();
  // Another change is not saved over a rule that would then name no library, or a deleted one.
  fireEvent.click(screen.getByRole("radio", { name: /Recently added first/ }));
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  expect(saveBar()).toHaveTextContent("choose a library");
  expect(bodies(RULE)).toEqual([]);

  fireEvent.pointerDown(screen.getByRole("button", { name: /Libraries/ }), { button: 0 });
  fireEvent.click(await screen.findByRole("menuitemcheckbox", { name: "Films" }));
  fireEvent.keyDown(document.activeElement!, { key: "Escape" });
  await waitFor(() => expect(screen.queryByText(/were deleted/)).toBeNull());
  fireEvent.click(
    within(screen.getByRole("region", { name: "Save channel", hidden: true })).getByRole("button", {
      name: "Save",
      hidden: true,
    }),
  );
  await waitFor(() => expect(bodies(RULE)).toHaveLength(1));
  expect(bodies(RULE)[0]).toMatchObject({ filter: { library_ids: ["3"] } });
});

it("asks for a library when the last one left beside a deleted one is unticked", async () => {
  const rule = { ...storedRule, filter: { ...storedRule.filter, library_ids: ["5", "3"] } };
  serve({ channel: tvChannel({ schedule_rule: rule }) });
  open("/admin/live/channels/7");
  expect(await screen.findByText(/A library this channel played from was deleted/)).toBeVisible();
  fireEvent.pointerDown(screen.getByRole("button", { name: /Libraries/ }), { button: 0 });
  fireEvent.click(await screen.findByRole("menuitemcheckbox", { name: "Films" }));
  // Not every library, which is what an empty list plays from.
  expect(screen.getByText(/libraries this channel plays from were deleted/)).toBeInTheDocument();
});

it.each([
  ["Let it finish", undefined],
  ["Replace it now", "p1"],
])("asks about the program on air before it saves a schedule: %s", async (choice, replaces) => {
  serve({
    channel: tvChannel({ schedule_rule: storedRule, enabled: true }),
    onAir: {
      viewer_count: 3,
      program: {
        id: "p1",
        title: "Night Harbor",
        start_at: "2026-01-02T19:00:00Z",
        end_at: "2026-01-02T20:00:00Z",
      },
    },
  });
  open("/admin/live/channels/7");
  fireEvent.click(await screen.findByRole("radio", { name: /Recently added first/ }));
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  const dialog = await screen.findByRole("alertdialog");
  expect(dialog).toHaveTextContent("Night Harbor");
  expect(dialog).toHaveTextContent("all 3 current viewers");
  expect(bodies(RULE)).toEqual([]);

  fireEvent.click(within(dialog).getByRole("button", { name: choice }));
  await waitFor(() => expect(bodies(RULE)).toHaveLength(1));
  expect(bodies(RULE)[0]!.replace_program_id).toBe(replaces);
});

it("keeps a warning of the write that landed when the logo after it is refused, and after the retry", async () => {
  const refuse: Record<string, unknown> = {
    [LOGO]: v2Problem(422, "validation_failed", "Unreadable image."),
  };
  serve({ channel: tvChannel({ schedule_rule: storedRule }), refuse });
  const answer = vi.mocked(v2).getMockImplementation()!;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === LOGO && !refuse[LOGO])
      return reply(options, tvChannel({ schedule_rule: storedRule }), { ETag: '"c9"' });
    if (op !== RULE) return answer(op as never, options as never);
    return reply(
      options,
      { channel: tvChannel({ schedule_rule: storedRule }), warnings: ["selector_matches_nothing"] },
      { ETag: '"c2"' },
    );
  }) as never);
  open("/admin/live/channels/7");
  fireEvent.click(await screen.findByRole("radio", { name: /Recently added first/ }));
  fireEvent.change(screen.getByLabelText("Logo image file"), {
    target: { files: [new File(["x"], "logo.png", { type: "image/png" })] },
  });
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  expect(await screen.findByText("Unreadable image.")).toBeVisible();
  const warning = "No library titles match this channel’s rules, so nothing is scheduled.";
  expect(screen.getByText(warning)).toBeVisible();

  delete refuse[LOGO];
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Try again" }));
  await waitFor(() => expect(screen.queryByRole("region", { name: "Save channel" })).toBeNull());
  expect(screen.getByText(warning)).toBeVisible();
});

it("says that a logo changed by another admin would be replaced by the one staged here", async () => {
  let changed = false;
  serve({
    channel: tvChannel({ logo_url: "/logos/first?sig=1" }),
    refuse: { [REMOVE_LOGO]: v2Problem(412, "precondition_failed", "stale") },
    elsewhere: () => (changed ? tvChannel({ logo_url: "/logos/second?sig=2" }) : undefined),
  });
  open("/admin/live/channels/7");
  fireEvent.click(await screen.findByRole("button", { name: "Remove logo" }));
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  changed = true;
  fireEvent.click(await screen.findByRole("button", { name: "Reload latest version" }));

  expect(await screen.findByText(/Another admin also edited logo/)).toBeVisible();
  expect(saveBar()).toHaveTextContent("Unsaved: logo");
});

it("does not offer to discard a channel whose creation is on its way", async () => {
  let create = () => {};
  serve();
  const answer = vi.mocked(v2).getMockImplementation()!;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) =>
    op === CREATE
      ? new Promise((resolve) => {
          create = () => resolve(answer(op as never, options as never));
        })
      : answer(op as never, options as never)) as never);
  const router = open("/admin/live/channels/new");
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Sci-Fi Horizon" } });
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Create channel" }));
  await waitFor(() => expect(bodies(CREATE)).toHaveLength(1));

  fireEvent.click(screen.getByRole("link", { name: "All channels" }));
  await act(async () => {});
  expect(screen.queryByRole("alertdialog")).toBeNull();
  expect(router.state.location.pathname).toBe("/admin/live/channels/new");
  await act(async () => create());
  await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/channels/9"));
});

it("drops a failed save's error once the edit is taken back", async () => {
  serve({
    channel: tvChannel(),
    refuse: { [PATCH]: v2Problem(500, "internal_error", "The save broke.") },
  });
  open("/admin/live/channels/7");
  const name = await screen.findByLabelText("Name");
  fireEvent.change(name, { target: { value: "Late Movies" } });
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  expect(await screen.findByText("The save broke.")).toBeVisible();

  fireEvent.change(name, { target: { value: "Movie Night" } });
  expect(screen.queryByText("The save broke.")).toBeNull();
});

it("warns when another channel has the number, and offers the next free one", async () => {
  serve({
    channel: tvChannel({ id: "7", number: "12" }),
    channels: [
      tvChannel({ id: "7", number: "12" }),
      tvChannel({ id: "8", name: "Noir", number: "5" }),
    ],
  });
  open("/admin/live/channels/7");

  const number = await screen.findByLabelText("Channel number");
  // Its own number is no clash, though the server lists the channel among its users.
  await waitFor(() => expect(bodies(NUMBERS).length).toBeGreaterThan(0), SLOW);
  expect(screen.queryByText(/already uses channel/)).toBeNull();

  fireEvent.change(number, { target: { value: "5" } });
  expect(await screen.findByText(/Noir already uses channel 5/, {}, SLOW)).toBeVisible();
  // A warning, never a blocker: two channels may share a number.
  expect(within(saveBar()).getByRole("button", { name: "Save" })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: "Use 13" }));
  expect(number).toHaveValue("13");
  await waitFor(() => expect(screen.queryByText(/already uses channel/)).toBeNull(), SLOW);
});

it("saves the TV collections a channel is in from the channel's own page", async () => {
  serve({
    channel: tvChannel({ collection_ids: ["3"] }),
    tvCollections: [tvCollection(), tvCollection({ id: "4", name: "Late Night" })],
  });
  open("/admin/live/channels/7");

  expect(await screen.findByRole("checkbox", { name: /Kids/ })).toBeChecked();
  fireEvent.click(screen.getByRole("checkbox", { name: /Late Night/ }));
  fireEvent.click(screen.getByRole("checkbox", { name: /Kids/ }));
  expect(saveBar()).toHaveTextContent("Unsaved: channel collections");

  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  await waitFor(() => expect(bodies(MEMBERSHIPS)).toEqual([{ collection_ids: ["4"] }]));
  // Nothing else changed: no other write.
  expect(bodies(PATCH)).toEqual([]);
  await waitFor(() => expect(screen.queryByRole("region", { name: "Save channel" })).toBeNull());
});

it("offers the collection's own order only for one manual or list-synced collection", async () => {
  serve({ channel: tvChannel({ schedule_rule: storedRule }) });
  open("/admin/live/channels/7");

  // One manual collection is the only source.
  const own = await screen.findByRole("radio", { name: /Collection order/ });
  fireEvent.click(own);
  expect(own).toBeChecked();

  // A series joins it: the order stays chosen, says why it cannot be, and is not saved.
  fireEvent.change(screen.getByLabelText("Add shows or library collections"), {
    target: { value: "merid" },
  });
  fireEvent.click(await screen.findByRole("button", { name: /Cold Meridian/ }, SLOW));
  expect(screen.getByRole("radio", { name: /Collection order/ })).toBeChecked();
  expect(screen.getAllByText(/needs one manual or synced collection/)[0]).toBeVisible();
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  expect(bodies(RULE)).toEqual([]);

  // Without it the order is possible again.
  fireEvent.click(screen.getByRole("button", { name: "Remove Cold Meridian" }));
  expect(screen.queryByText(/needs one manual or synced collection/)).toBeNull();
});

it("keeps the choice of any or all while shows alone are set to all, which plays nothing", async () => {
  const sources = { library_collection_ids: [], series_ids: ["series:a", "series:b"] };
  serve({
    channel: tvChannel({
      schedule_rule: { ...storedRule, sources: { ...sources, match: "all" as const } },
    }),
  });
  open("/admin/live/channels/7");
  expect(await screen.findByRole("combobox", { name: "Include titles in" })).toHaveTextContent(
    "all of these",
  );
});

it("reads the preview again after a save, which changes what the channel goes on from", async () => {
  serve({ channel: tvChannel({ schedule_rule: storedRule }) });
  open("/admin/live/channels/7");
  const previews = () => bodies(PREVIEW).filter((body) => !body.count_only).length;
  await waitFor(() => expect(previews()).toBe(1), SLOW);
  fireEvent.click(screen.getByRole("switch", { name: "Enabled" }));
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  await waitFor(() => expect(bodies(PATCH)).toEqual([{ enabled: false }]));
  await waitFor(() => expect(previews()).toBeGreaterThan(1), SLOW);
});

it("saves a new name while the order's library collection is gone", async () => {
  const gone = { library_collection_ids: ["lc_gone"], series_ids: [], match: "any" as const };
  serve({
    channel: tvChannel({
      schedule_rule: { ...storedRule, ordering: "collection_order", sources: gone },
    }),
  });
  open("/admin/live/channels/7");
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Renamed" } });
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  await waitFor(() => expect(bodies(PATCH)).toEqual([{ name: "Renamed" }]));
  expect(bodies(RULE)).toEqual([]);
});

it("does not call a collection's own order unavailable when the collections could not be read", async () => {
  library.failed = true;
  serve({ channel: tvChannel({ schedule_rule: { ...storedRule, ordering: "collection_order" } }) });
  open("/admin/live/channels/7");

  expect(await screen.findByRole("radio", { name: /Collection order/ })).toBeChecked();
  expect(screen.queryByText(/needs one manual or synced collection/)).toBeNull();
  const failure = screen.getByText("Could not load collections.");
  fireEvent.click(within(failure).getByRole("button", { name: "Retry" }));
  expect(library.refetch).toHaveBeenCalled();
});

it("puts the lane's hour marks on the viewer's own hours, also in a half-hour zone", async () => {
  zone.name = "Asia/Kolkata";
  serve({ channel: tvChannel({ schedule_rule: storedRule }) });
  open("/admin/live/channels/7");

  const pane = within(await screen.findByRole("region", { name: "Preview" }));
  await pane.findByRole("listbox", {}, SLOW);
  const marks = pane.getAllByTestId("preview-hour").map((mark) => mark.textContent ?? "");
  expect(marks.length).toBeGreaterThan(20);
  // 19:00 UTC is 12:30 AM there: the first mark is 1:00 AM, never 1:30.
  expect(marks[0]).toBe("1:00 AM");
  // Every mark is on the hour; midnight is said as the day it starts.
  expect(marks.filter((mark) => /:\d\d/.test(mark) && !/:00/.test(mark))).toEqual([]);
  expect(marks.filter((mark) => !/:\d\d/.test(mark))).toHaveLength(1);
});

it("starts the synced-list picker with lists first, and still offers every kind of collection", async () => {
  serve();
  open("/admin/live/channels/new", { preset: "list" });

  const search = await screen.findByLabelText("Add shows or library collections");
  await waitFor(() => expect(search).toHaveFocus());
  const offered = () => screen.getAllByRole("button").map((button) => button.textContent ?? "");
  await waitFor(() => expect(offered().some((text) => text.includes("Top Rated"))).toBe(true));
  expect(offered().findIndex((text) => text.includes("Top Rated"))).toBeLessThan(
    offered().findIndex((text) => text.includes("Staff Picks")),
  );
  expect(offered().some((text) => text.includes("Staff Picks"))).toBe(true);

  clickSourceInWebKit(search, screen.getByRole("button", { name: /Top Rated/ }));
  expect(screen.getByRole("button", { name: "Remove Top Rated" })).toBeVisible();
  clickSourceInWebKit(search, screen.getByRole("link", { name: /Create synced collection/ }));
});

it("opens an older channel as it is, and says what a change does to its order", async () => {
  serve({ channel: tvChannel({ schedule_rule: storedRule }) });
  open("/admin/live/channels/7");

  expect(await screen.findByLabelText("How often shows play")).toHaveTextContent(
    "More episodes, more often",
  );
  expect(screen.getByText(/This channel repeats one order/)).toBeVisible();
  expect(screen.queryByRole("region", { name: "Save channel" })).toBeNull();
  await waitFor(() => expect(bodies(PREVIEW).some((body) => !body.count_only)).toBe(true), SLOW);
  expect(bodies(PREVIEW).every((body) => body.rotation === undefined || body.count_only)).toBe(
    true,
  );
});

it("sends focus to the logo's own control when the chosen image is too large", async () => {
  serve({ channel: tvChannel() });
  open("/admin/live/channels/7");

  const file = new File([new Uint8Array(1)], "big.png", { type: "image/png" });
  Object.defineProperty(file, "size", { value: 11 * 1024 * 1024 });
  const input = (await screen.findByLabelText("Logo image file")) as HTMLInputElement;
  fireEvent.change(input, { target: { files: [file] } });
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  expect(screen.getByRole("button", { name: "Choose image" })).toHaveFocus();
  expect(saveBar()).toHaveTextContent(/too large|10 MB/i);
});

it("keeps a membership another admin added while the page was open, and adds only its own", async () => {
  // Opened in no collection; meanwhile someone adds the channel to Kids from the collection's side.
  // What the other admin leaves the channel in, once they have acted.
  const other: { ids?: string[] } = {};
  const mine = tvChannel({ collection_ids: [] });
  serve({
    channel: mine,
    tvCollections: [tvCollection(), tvCollection({ id: "4", name: "Late Night" })],
    elsewhere: () => (other.ids ? tvChannel({ collection_ids: other.ids }) : undefined),
  });
  open("/admin/live/channels/7");
  const lateNight = await screen.findByRole("checkbox", { name: /Late Night/ });
  other.ids = ["3"];

  fireEvent.click(lateNight);
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  // The set is read again just before it is written: theirs stays, this admin's is added.
  await waitFor(() => expect(bodies(MEMBERSHIPS)).toHaveLength(1));
  expect((bodies(MEMBERSHIPS)[0]!.collection_ids as string[]).sort()).toEqual(["3", "4"]);
  // And the page then shows both.
  await waitFor(() => expect(screen.getByRole("checkbox", { name: /Kids/ })).toBeChecked());
});

it("takes the channel out of only the collections this admin unticked", async () => {
  // What the other admin leaves the channel in, once they have acted.
  const other: { ids?: string[] } = {};
  serve({
    channel: tvChannel({ collection_ids: ["3"] }),
    tvCollections: [tvCollection(), tvCollection({ id: "4", name: "Late Night" })],
    elsewhere: () => (other.ids ? tvChannel({ collection_ids: other.ids }) : undefined),
  });
  open("/admin/live/channels/7");
  const kids = await screen.findByRole("checkbox", { name: /Kids/ });
  other.ids = ["3", "4"];

  fireEvent.click(kids);
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  await waitFor(() => expect(bodies(MEMBERSHIPS)).toEqual([{ collection_ids: ["4"] }]));
});

it("does not take a membership change made elsewhere for its own after saving something else", async () => {
  // Another admin adds the channel to Kids; this page then saves only a new name.
  serve({
    channel: tvChannel({ collection_ids: [] }),
    tvCollections: [tvCollection(), tvCollection({ id: "4", name: "Late Night" })],
  });
  open("/admin/live/channels/7");
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Late Movies" } });
  // The save's answer carries the channel's collections as they now are.
  const answer = vi.mocked(v2).getMockImplementation()!;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op !== PATCH) return answer(op as never, options as never);
    return reply(
      options,
      {
        ...tvChannel({ name: "Late Movies", collection_ids: ["3"], etag: '"c9"' }),
        warnings: [],
        number_in_use: false,
        number_used_by: [],
      },
      { ETag: '"c9"' },
    );
  }) as never);

  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  // Nothing of this admin's is unsaved: the page shows the other admin's tick and no save bar.
  await waitFor(() => expect(screen.getByRole("checkbox", { name: /Kids/ })).toBeChecked());
  expect(screen.queryByRole("region", { name: "Save channel" })).toBeNull();
  expect(bodies(MEMBERSHIPS)).toEqual([]);
});
