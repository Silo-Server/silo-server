// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import { v2Problem } from "@/api/v2/problems.test-support";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import {
  cellIn,
  channelRow,
  reply,
  TEST_AUTHORITY,
  tvChannel,
  tvCollection,
} from "./adminTv.test-support";
import AdminTvChannels from "./AdminTvChannels";
import AdminTvCollectionDetail from "./AdminTvCollectionDetail";
import { bulkRows, defaultTicks, genreDraft } from "./channelBulk";
import { channelListServer, emptyRead } from "./adminChannelServer.test-support";
import { playsNothingUntilSaved, usableAsSource } from "./channelRule";
import {
  grantKeys,
  grantsDirty,
  grantsDraft,
  grantsToWrite,
  groupGrants,
  withGrants,
} from "./collectionGrants";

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
// The account list has its own tests; here it is one account to open.
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({
    data: [{ id: 5, username: "user-5", email: "five@example.com" }],
    isError: false,
  }),
}));

const page = (items: unknown[]) => ({ items, page: { has_more: false } });
const bodies = (op: string) =>
  vi
    .mocked(v2)
    .mock.calls.filter(([called]) => called === op)
    .map(([, options]) => (options as { body: Record<string, unknown> }).body);

function serve(
  answers: Record<string, (options: unknown, body: Record<string, unknown>) => unknown>,
) {
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    const answer = answers[op];
    const body = (options as { body?: Record<string, unknown> } | undefined)?.body ?? {};
    if (answer) return answer(options, body);
    if (op.startsWith("GET ")) return emptyRead(op, options);
    throw new Error(`unexpected ${op}`);
  }) as never);
}

function open(entry: string) {
  const router = createMemoryRouter(
    [
      { path: "/admin/live/channels", element: <AdminTvChannels /> },
      { path: "/admin/live/channels/:id", element: <p>The channel builder</p> },
      { path: "/admin/live/collections/:id", element: <AdminTvCollectionDetail /> },
    ],
    { initialEntries: [entry] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

const LINEUP = [
  tvChannel({ id: "1", name: "Alpha", number: "1", collection_ids: ["3"] }),
  tvChannel({ id: "2", name: "Bravo", number: "2", enabled: false }),
  tvChannel({
    id: "3",
    name: "Charlie",
    number: "3",
    schedule_rule: {
      sources: { library_collection_ids: [], series_ids: [], match: "any" },
      filter: { media_scope: "video", library_ids: ["3"], match: "all", groups: [] },
      selector: {},
      ordering: "shuffle",
      seed: 1,
      anchor_at: "2026-12-01T00:00:00.000Z",
    },
  }),
];

it("duplicates a channel from its row and goes to the copy, which is off", async () => {
  const duplicate = "POST /api/v2/admin/tv/channels/{channel_id}/duplicate";
  serve({
    "GET /api/v2/admin/tv/channels": (options) => channelListServer(LINEUP).answer(options),
    "GET /api/v2/admin/tv/channel-numbers": (options) =>
      reply(options, { next_number: "4", in_use: false, used_by: [] }),
    [duplicate]: (options) =>
      reply(options, {
        ...tvChannel({ id: "9", name: "Alpha (copy)", number: "4", enabled: false }),
        warnings: [],
        number_in_use: false,
        number_used_by: [],
      }),
  });
  const router = open("/admin/live/channels");

  // The page says where a new channel would land.
  expect(await screen.findByText(/3 channels · 2 enabled · next number 4/)).toBeVisible();
  // A row says when its channel has nothing to play.
  const alpha = channelRow("Alpha");
  expect(within(alpha).getByText("No schedule")).toBeVisible();

  // Behind a menu: a copy is not made by a slip of the pointer.
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "More actions for Alpha" }));
  await user.click(await screen.findByRole("menuitem", { name: "Duplicate" }));

  await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/channels/9"));
  const sent = vi.mocked(v2).mock.calls.find(([op]) => op === duplicate)![1] as unknown as {
    path: { channel_id: string };
  };
  expect(sent.path).toEqual({ channel_id: "1" });
});

it("says nothing of what is on a channel its read of the lineup did not reach", async () => {
  const from: unknown[] = [];
  const rule = LINEUP[2]!.schedule_rule;
  serve({
    "GET /api/v2/admin/tv/channels": (options) =>
      channelListServer([
        tvChannel({ id: "1", name: "Bravo", number: "1", schedule_rule: rule }),
        tvChannel({ id: "2", name: "Alpha", number: "150", schedule_rule: rule }),
      ]).answer(options),
    "GET /api/v2/admin/tv/settings": (options) =>
      reply(options, { enabled: true, live_enabled: true }, { ETag: '"s"' }),
    // Neither channel is among the hundred it answers, and there are more.
    "GET /api/v2/tv/on-now": (options) => {
      from.push((options as { query: { from_number?: string } }).query.from_number);
      return reply(options, {
        items: [],
        page: { has_more: true, next_cursor: "more" },
        server_time: "2026-12-01T00:00:00.000Z",
      });
    },
  });
  open("/admin/live/channels");
  await screen.findByText("Alpha");
  const playing = () => cellIn(channelRow("Alpha"), "Now playing");
  // In lineup order the read starts at the page's own first channel: nothing is on.
  await waitFor(() => expect(playing()).toHaveTextContent("—"));

  fireEvent.click(await screen.findByRole("combobox", { name: "Sort by" }));
  fireEvent.click(await screen.findByRole("option", { name: "Name" }));
  await waitFor(() => expect(from).toEqual(["1", undefined]));
  await waitFor(() => expect(playing()).toBeEmptyDOMElement());
});

it("builds one channel per genre from a dry run: counts, numbers, ticks, then one create", async () => {
  const bulk = "POST /api/v2/admin/tv/channels/bulk-create";
  let scheduledReadFails = true;
  serve({
    "GET /api/v2/admin/tv/channels": (options) => {
      if (
        (options as { query: { kind?: string } }).query.kind === "scheduled" &&
        scheduledReadFails
      )
        return Promise.reject(new Error("Scheduled channels unavailable"));
      return channelListServer(LINEUP).answer(options);
    },
    "GET /api/v2/catalog/filters": (options) =>
      reply(options, { genres: ["Charlie", "Comedy", "Drama", "Western"] }),
    [bulk]: (options, body) => {
      const items = body.items as { name: string }[];
      if (body.dry_run)
        return reply(options, {
          dry_run: true,
          items: items.map((item, index) => ({
            number: String(((body.start_number as number) ?? 4) + index),
            number_in_use: false,
            number_used_by: [],
            warnings: [],
            title_count: item.name === "Western" ? 0 : 9 + index,
            movie_count: item.name === "Western" ? 0 : 7,
            series_count: item.name === "Western" ? 0 : 2 + index,
          })),
        });
      return reply(options, {
        dry_run: false,
        items: items.map((item, index) => ({
          number: String(4 + index),
          number_in_use: false,
          number_used_by: [],
          warnings: ["schedule_not_built"],
          channel: tvChannel({ id: `g${index}`, name: item.name }),
        })),
      });
    },
  });
  open("/admin/live/channels");

  fireEvent.click(await screen.findByRole("button", { name: "Add channels" }));
  fireEvent.click(await screen.findByRole("button", { name: /One channel per genre/ }));
  const dialog = within(await screen.findByRole("dialog", { name: "One channel per genre" }));
  // A dry run alone cannot say whether Charlie already exists.
  expect(await dialog.findByRole("alert")).toHaveTextContent("Scheduled channels unavailable");
  expect(dialog.queryByRole("table")).toBeNull();
  expect(dialog.getByRole("button", { name: "Select all" })).toBeDisabled();
  scheduledReadFails = false;
  fireEvent.click(dialog.getByRole("button", { name: "Retry" }));
  const table = within(await dialog.findByRole("table"));
  const row = (name: string) =>
    within(table.getByRole("rowheader", { name: new RegExp(`^${name}`) }).closest("tr")!);

  // What each would play, and the number it would get; nothing to play starts unticked.
  expect(row("Comedy").getByRole("checkbox")).toBeChecked();
  expect(row("Comedy").getByText("7 movies, 3 shows")).toBeVisible();
  expect(await row("Comedy").findByText("4")).toBeVisible();
  expect(row("Drama").getByText("5")).toBeVisible();
  expect(row("Western").getByRole("checkbox")).not.toBeChecked();
  expect(row("Western").getByText("No matching titles")).toBeVisible();
  // Charlie is in the lineup already: flagged with its channel, and not ticked.
  expect(row("Charlie").getByRole("checkbox")).not.toBeChecked();
  expect(row("Charlie").getByText(/Existing channel: 3 Charlie/)).toBeVisible();
  expect(dialog.getByRole("status")).toHaveTextContent("2 channels will be created");

  // Unticking renumbers the rest, as the server counts on in the order sent.
  fireEvent.click(row("Comedy").getByRole("checkbox"));
  expect(await row("Drama").findByText("4")).toBeVisible();
  fireEvent.click(row("Comedy").getByRole("checkbox"));
  // A first number typed here is where the server counts from.
  fireEvent.change(dialog.getByRole("textbox", { name: "Starting number" }), {
    target: { value: "50" },
  });
  expect(await row("Drama").findByText("51")).toBeVisible();

  fireEvent.click(dialog.getByRole("button", { name: "Create 2 channels" }));

  await waitFor(() => expect(bodies(bulk).filter((body) => !body.dry_run)).toHaveLength(1));
  const created = bodies(bulk).find((body) => !body.dry_run);
  expect(created!.start_number).toBe(50);
  expect((created!.items as { name: string }[]).map((item) => item.name)).toEqual([
    "Comedy",
    "Drama",
  ]);
  expect((created!.items as Record<string, unknown>[])[0]).toMatchObject({
    auto_number: true,
    enabled: true,
    schedule_rule: {
      filter: {
        groups: [{ match: "all", rules: [{ field: "genre", op: "is", value: "Comedy" }] }],
      },
      ordering: "shuffle_shows",
    },
  });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  // What the builds found is said on the page.
  expect(await screen.findByText(/schedule/i, { selector: "li" })).toBeVisible();
});

it.each([
  ["is refused", false],
  ["is stored and its answer lost", true],
])("makes each genre channel once when the second request %s", async (_, stored) => {
  const bulk = "POST /api/v2/admin/tv/channels/bulk-create";
  const genres = Array.from(
    { length: 60 },
    (_, index) => `Genre ${String(index).padStart(2, "0")}`,
  );
  const channels = [...LINEUP];
  let failSecond = true;
  serve({
    "GET /api/v2/admin/tv/channels": (options) => channelListServer(channels).answer(options),
    "GET /api/v2/catalog/filters": (options) =>
      reply(options, {
        genres:
          (options as { query?: { type?: string } }).query?.type === "video"
            ? genres
            : ["Audiobook", ...genres],
      }),
    [bulk]: (options, body) => {
      const items = body.items as { name: string }[];
      if (items.length > 50)
        return Promise.reject(v2Problem(422, "validation_failed", "Too many."));
      const start = (body.start_number as number | undefined) ?? 4;
      const fails = !body.dry_run && items[0]!.name === "Genre 50" && failSecond;
      if (fails) failSecond = false;
      const made = items.map((item, index) =>
        tvChannel({ id: item.name, name: item.name, number: String(start + index) }),
      );
      if (!body.dry_run && (!fails || stored)) channels.push(...made);
      if (fails) return Promise.reject(v2Problem(500, "internal_error", "The database went away."));
      return reply(options, {
        dry_run: Boolean(body.dry_run),
        items: made.map((channel) => ({
          number: channel.number,
          number_in_use: false,
          number_used_by: [],
          warnings: body.dry_run ? [] : ["schedule_not_built"],
          title_count: 3,
          movie_count: 3,
          series_count: 0,
        })),
      });
    },
  });
  open("/admin/live/channels");
  fireEvent.click(await screen.findByRole("button", { name: "Add channels" }));
  fireEvent.click(await screen.findByRole("button", { name: /One channel per genre/ }));
  const dialog = within(await screen.findByRole("dialog", { name: "One channel per genre" }));
  const row = (name: string) =>
    within(dialog.getByRole("rowheader", { name: new RegExp(`^${name}`) }).closest("tr")!);
  await dialog.findByRole("table");
  expect(dialog.getAllByRole("checkbox")).toHaveLength(60);
  // The second request counts on from the first.
  expect(await row("Genre 59").findByText("63")).toBeVisible();

  fireEvent.click(dialog.getByRole("button", { name: "Select all" }));
  fireEvent.click(dialog.getByRole("button", { name: "Create 60 channels" }));
  // The channels that are there are not made again; the rest can be tried again.
  expect(await dialog.findByText("The database went away.")).toBeVisible();
  expect(await row("Genre 00").findByText(/Existing channel/)).toBeVisible();
  if (stored) {
    expect(row("Genre 59").getByRole("checkbox")).not.toBeChecked();
    fireEvent.click(dialog.getByRole("button", { name: "Close" }));
  } else fireEvent.click(await dialog.findByRole("button", { name: "Create 10 channels" }));

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(channels.map((channel) => channel.name).filter((name) => genres.includes(name))).toEqual(
    genres,
  );
  // What either request found is said on the page.
  expect(await screen.findByText(/schedule/i, { selector: "li" })).toBeVisible();
});

it("works out a bulk creation's drafts, ticks and numbers", () => {
  const rows = bulkRows(
    ["A", "B", "C"],
    [
      {
        title_count: 2,
        movie_count: 2,
        series_count: 0,
        number_in_use: false,
        number_used_by: [],
        warnings: [],
      },
      { title_count: 0, number_in_use: false, number_used_by: [], warnings: [] },
      {
        title_count: 5,
        movie_count: 1,
        series_count: 4,
        number_in_use: false,
        number_used_by: [],
        warnings: [],
      },
    ],
    [],
  );
  expect([...defaultTicks(rows)]).toEqual(["A", "C"]);
  // A genre that already has a channel of its name is flagged and starts unticked.
  const again = bulkRows(["A", "B", "C"], undefined, [
    tvChannel({ id: "9", name: " a ", number: "12" }),
  ]).map((row, index) => ({ ...row, titles: rows[index]!.titles }));
  expect(again[0]!.existing).toMatchObject({ id: "9", number: "12" });
  expect([...defaultTicks(again)]).toEqual(["C"]);
  expect(genreDraft("Noir", "shuffle", 7)).toMatchObject({
    name: "Noir",
    auto_number: true,
    schedule_rule: { ordering: "shuffle", seed: 7 },
  });
});

it("does not offer a Smart collection the server would refuse as a source", () => {
  const smart = (query: object) => ({ collection_type: "smart", query_definition: query });
  expect(usableAsSource({ collection_type: "manual" })).toBe(true);
  expect(usableAsSource({ collection_type: "mdblist" })).toBe(true);
  expect(
    usableAsSource(smart({ media_scope: "movie", groups: [], sort: { field: "title" } })),
  ).toBe(true);
  expect(usableAsSource(smart({ media_scope: "episode", groups: [] }))).toBe(false);
  expect(usableAsSource(smart({ media_scope: "audiobook", groups: [] }))).toBe(false);
  expect(usableAsSource(smart({ media_scope: "video", groups: [] }))).toBe(true);
  expect(
    usableAsSource(smart({ groups: [{ rules: [{ field: "genre" }, { field: "watched" }] }] })),
  ).toBe(false);
  expect(usableAsSource(smart({ groups: [], sort: { field: "date_viewed" } }))).toBe(false);
});

it("offers the save for a rule in the earlier shape that names a Smart collection", () => {
  const rule = (selector: object) =>
    ({ ...LINEUP[2]!.schedule_rule!, selector }) as NonNullable<
      (typeof LINEUP)[2]["schedule_rule"]
    >;
  const collections = [
    { id: "s", type: "smart" },
    { id: "m", type: "manual" },
  ];
  // It plays nothing: the earlier shape reads stored members, and a Smart
  // collection stores none.
  expect(playsNothingUntilSaved(rule({ library_collection_id: "s" }), collections)).toBe(true);
  expect(playsNothingUntilSaved(rule({ library_collection_id: "m" }), collections)).toBe(false);
  expect(playsNothingUntilSaved(rule({ genres: ["Drama"] }), collections)).toBe(false);
  expect(playsNothingUntilSaved(rule({}), collections)).toBe(false);
  // Not until the collections are known.
  expect(playsNothingUntilSaved(rule({ library_collection_id: "s" }), undefined)).toBe(false);
});

const granted = (user: string, profile: string, child = false) => ({
  user_id: user,
  user_name: `user-${user}`,
  profile_id: profile,
  profile_name: `Profile ${profile}`,
  is_child: child,
});

it("groups grants by account and adds or takes away several at once", () => {
  const start = [granted("2", "b"), granted("1", "a"), granted("2", "a", true)];
  expect(groupGrants(start).map((group) => [group.userName, group.profiles.length])).toEqual([
    ["user-1", 1],
    ["user-2", 2],
  ]);
  const more = withGrants(start, [granted("3", "x"), granted("1", "a")], true);
  expect(more).toHaveLength(4);
  expect(withGrants(more, [granted("2", "a"), granted("2", "b")], false)).toHaveLength(2);
  expect(grantKeys(start)).toBe(grantKeys([...start].reverse()));
});

it("adds several channels to a collection at once and grants it to several profiles, with one Save", async () => {
  const collection = tvCollection({ channel_ids: ["1"] });
  const channelsPut = "PUT /api/v2/admin/tv/collections/{collection_id}/contents";
  const profiles = "/api/v2/admin/tv/collections/{collection_id}/profiles";
  let held = [granted("5", "kid", true)];
  serve({
    "GET /api/v2/admin/tv/collections/{collection_id}": (options) =>
      reply(options, collection, { ETag: '"k1"' }),
    "GET /api/v2/admin/tv/channels": (options) => channelListServer(LINEUP).answer(options),
    "GET /api/v2/admin/tv/channel-ids": (options) => channelListServer(LINEUP).answerIds(options),
    [`GET ${profiles}`]: (options) => reply(options, { collection_id: "3", profiles: held }),
    "GET /api/v2/admin/users/{id}/profiles": (options) =>
      reply(
        options,
        page([
          { id: "kid", name: "Profile kid", is_child: true },
          { id: "mum", name: "Profile mum", is_child: false },
          { id: "dad", name: "Profile dad", is_child: false },
        ]),
      ),
    [channelsPut]: (options, body) =>
      reply(options, { ...collection, channel_ids: body.channel_ids }, { ETag: '"k2"' }),
    [`PUT ${profiles}`]: (options, body) => {
      held = (body.profiles as { user_id: string; profile_id: string }[]).map((ref) =>
        granted(ref.user_id, ref.profile_id, ref.profile_id === "kid"),
      );
      return reply(options, { collection_id: "3", profiles: held });
    },
  });
  open("/admin/live/collections/3");

  // Every channel the search keeps, added at once, at the end: three match,
  // and the one the collection holds already is not added twice.
  fireEvent.click(await screen.findByRole("button", { name: "Add" }));
  fireEvent.click(await screen.findByRole("button", { name: "Add all matching (3)" }));
  expect(await screen.findByText("2 channels added")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  expect(await screen.findByRole("heading", { name: "Added by you 3" })).toBeVisible();

  // The child profile already holds it; open the account and grant the rest.
  fireEvent.click(await screen.findByText("Profile permissions"));
  const panel = within(screen.getByRole("region", { name: /Granted to/ }));
  expect(await panel.findByText("Child")).toBeVisible();
  fireEvent.click(await panel.findByRole("button", { name: /^user-5/ }));
  fireEvent.click(await panel.findByRole("button", { name: "Grant to all" }));

  const bar = within(screen.getByRole("region", { name: "Save collection" }));
  fireEvent.click(bar.getByRole("button", { name: "Save" }));

  await waitFor(() => expect(bodies(`PUT ${profiles}`)).toHaveLength(1));
  expect(bodies(channelsPut)).toEqual([
    { channel_ids: ["1", "2", "3"], groups: [], left_out_channel_ids: [] },
  ]);
  expect(bodies(`PUT ${profiles}`)[0]!.profiles).toEqual(
    expect.arrayContaining([
      { user_id: "5", profile_id: "kid" },
      { user_id: "5", profile_id: "mum" },
      { user_id: "5", profile_id: "dad" },
    ]),
  );
  await waitFor(() => expect(screen.queryByRole("region", { name: "Save collection" })).toBeNull());
});

it("keeps a grant made elsewhere while the collection page was open, and revokes only what was unticked", async () => {
  const profiles = "/api/v2/admin/tv/collections/{collection_id}/profiles";
  // Granted to the kid when the page opens; meanwhile a teen is granted from the profile's own screen.
  let held = [granted("5", "kid", true)];
  serve({
    "GET /api/v2/admin/tv/collections/{collection_id}": (options) =>
      reply(options, tvCollection(), { ETag: '"k1"' }),
    "PATCH /api/v2/admin/tv/collections/{collection_id}": (options) => {
      held = [...held, granted("6", "teen")];
      return reply(options, tvCollection({ name: "Renamed" }), { ETag: '"k2"' });
    },
    "GET /api/v2/admin/tv/channels": (options) => channelListServer(LINEUP).answer(options),
    [`GET ${profiles}`]: (options) => reply(options, { collection_id: "3", profiles: held }),
    "GET /api/v2/admin/users/{id}/profiles": (options) =>
      reply(
        options,
        page([
          { id: "kid", name: "Profile kid", is_child: true },
          { id: "mum", name: "Profile mum", is_child: false },
        ]),
      ),
    [`PUT ${profiles}`]: (options, body) => {
      held = (body.profiles as { user_id: string; profile_id: string }[]).map((ref) =>
        granted(ref.user_id, ref.profile_id),
      );
      return reply(options, { collection_id: "3", profiles: held });
    },
  });
  open("/admin/live/collections/3");
  fireEvent.click(await screen.findByText("Profile permissions"));
  const panel = within(await screen.findByRole("region", { name: /Granted to/ }));
  await panel.findByText("Child");
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Renamed" } });

  // This admin grants mum and revokes the kid.
  fireEvent.click(await panel.findByRole("button", { name: /^user-5/ }));
  fireEvent.click(await panel.findByRole("checkbox", { name: /Profile mum/ }));
  fireEvent.click(panel.getByRole("button", { name: "Remove from all user-5 profiles" }));
  fireEvent.click(await panel.findByRole("checkbox", { name: /Profile mum/ }));
  fireEvent.click(
    within(screen.getByRole("region", { name: "Save collection" })).getByRole("button", {
      name: "Save",
    }),
  );

  await waitFor(() => expect(bodies(`PUT ${profiles}`)).toHaveLength(1));
  const sent = (bodies(`PUT ${profiles}`)[0]!.profiles as { user_id: string; profile_id: string }[])
    .map((ref) => `${ref.user_id}:${ref.profile_id}`)
    .sort();
  // The teen's grant, made elsewhere, is still there; the kid's is gone; mum's is new.
  expect(sent).toEqual(["5:mum", "6:teen"]);
});

it("checks the merged profile count before writing collection details", async () => {
  const collection = "/api/v2/admin/tv/collections/{collection_id}";
  const profiles = collection + "/profiles";
  let held = [granted("5", "kid", true)];
  serve({
    [`GET ${collection}`]: (options) => reply(options, tvCollection(), { ETag: '"k1"' }),
    [`GET ${profiles}`]: (options) => reply(options, { collection_id: "3", profiles: held }),
    "GET /api/v2/admin/users/{id}/profiles": (options) =>
      reply(options, page([{ id: "mum", name: "Profile mum", is_child: false }])),
    [`PATCH ${collection}`]: (options, body) =>
      reply(options, tvCollection({ name: String(body.name) }), { ETag: '"k2"' }),
    [`PUT ${profiles}`]: (options) => reply(options, { collection_id: "3", profiles: held }),
  });
  open("/admin/live/collections/3");
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "New name" } });
  fireEvent.click(await screen.findByText("Profile permissions"));
  const panel = within(await screen.findByRole("region", { name: /Granted to/ }));
  await panel.findByText("Child");
  fireEvent.click(panel.getByRole("button", { name: /^user-5/ }));
  fireEvent.click(await panel.findByRole("checkbox", { name: /Profile mum/ }));
  // Other accounts received the collection after this page opened.
  held = [...held, ...Array.from({ length: 499 }, (_, i) => granted("6", String(i)))];
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByText(/Up to 500 profiles/)).toBeVisible();
  const bar = within(screen.getByRole("region", { name: "Save collection" }));
  expect(bar.getByRole("button", { name: "Save" })).toBeDisabled();
  expect(bodies(`PATCH ${collection}`)).toEqual([]);
  expect(bodies(`PUT ${profiles}`)).toEqual([]);

  // Remove one to make room. Someone else already made these changes and
  // added a further profile. Only the name needs writing now.
  fireEvent.click(panel.getByLabelText(/Profile kid/));
  held = [...held.slice(1), granted("5", "mum"), granted("7", "teen")];
  fireEvent.click(bar.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(bodies(`PATCH ${collection}`)).toEqual([{ name: "New name" }]));
  expect(bodies(`PUT ${profiles}`)).toEqual([]);
});

it("keeps its grants baseline when the grants are read again under unsaved edits", () => {
  // The page read [kid]; the admin ticked mum; meanwhile a teen was granted elsewhere and a
  // refresh brought that in. The save still adds only mum.
  const read = [granted("5", "kid", true)];
  const draft = grantsDraft(read, withGrants(read, [granted("5", "mum")], true));
  const refreshed = [...read, granted("6", "teen")];
  expect(
    grantsToWrite(draft, refreshed)
      .map((p) => `${p.user_id}:${p.profile_id}`)
      .sort(),
  ).toEqual(["5:kid", "5:mum", "6:teen"]);
  // And a grant revoked elsewhere stays revoked.
  expect(grantsToWrite(draft, []).map((p) => p.profile_id)).toEqual(["mum"]);
  expect(grantsDirty(draft)).toBe(true);
  expect(grantsDirty(grantsDraft(read, [...read]))).toBe(false);
});

it("lets genres be picked when the server has less room than there are genres", async () => {
  const bulk = "POST /api/v2/admin/tv/channels/bulk-create";
  serve({
    "GET /api/v2/admin/tv/channels": (options) => channelListServer(LINEUP).answer(options),
    "GET /api/v2/catalog/filters": (options) => reply(options, { genres: ["Comedy", "Drama"] }),
    "GET /api/v2/admin/tv/channel-numbers": (options) =>
      reply(options, { next_number: "4", in_use: false, used_by: [] }),
    // Two channels are past the server's channel limit, tried or made.
    [bulk]: (options, body) =>
      (body.items as unknown[]).length > 1
        ? Promise.reject(v2Problem(409, "conflict", "The server holds at most 500 channels."))
        : reply(options, {
            dry_run: Boolean(body.dry_run),
            items: (body.items as { name: string }[]).map((item) => ({
              number: "4",
              number_in_use: false,
              number_used_by: [],
              warnings: [],
              channel: tvChannel({ id: "g", name: item.name }),
            })),
          }),
  });
  open("/admin/live/channels");

  fireEvent.click(await screen.findByRole("button", { name: "Add channels" }));
  fireEvent.click(await screen.findByRole("button", { name: "One channel per genre" }));
  const dialog = within(await screen.findByRole("dialog"));
  // The table is there without counts, nothing ticked, and says why.
  const table = within(await dialog.findByRole("table"));
  expect(dialog.getByText(/more genres than remaining channel slots/)).toBeVisible();
  expect(table.getAllByRole("checkbox").every((box) => !(box as HTMLInputElement).checked)).toBe(
    true,
  );

  // Both are still too many: refused as a whole, they stay picked, to let one go.
  fireEvent.click(table.getByRole("checkbox", { name: "Create Comedy" }));
  fireEvent.click(table.getByRole("checkbox", { name: "Create Drama" }));
  fireEvent.click(dialog.getByRole("button", { name: "Create 2 channels" }));
  await waitFor(() => expect(dialog.getByRole("alert")).toHaveTextContent(/500 channels|limit/i));
  fireEvent.click(await dialog.findByRole("checkbox", { name: "Create Comedy" }));
  fireEvent.click(await dialog.findByRole("button", { name: "Create 1 channel" }));

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  const created = bodies(bulk).filter((body) => !body.dry_run);
  expect((created.at(-1)!.items as { name: string }[]).map((item) => item.name)).toEqual(["Drama"]);
});
