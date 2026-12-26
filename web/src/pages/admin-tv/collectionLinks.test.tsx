// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import {
  renderTvPage,
  reply,
  TEST_AUTHORITY,
  tvChannel,
  tvCollection,
} from "./adminTv.test-support";
import { channelListServer } from "./adminChannelServer.test-support";
import AdminTvCollectionDetail from "./AdminTvCollectionDetail";
import { GroupCollectionDialog } from "./live/GroupCollectionDialog";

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
vi.mock("@/components/UnsavedChangesGuard", () => ({ UnsavedChangesGuard: () => null }));

const page = (items: unknown[]) => ({ items, page: { has_more: false } });
const GET = "GET /api/v2/admin/tv/collections/{collection_id}";
const PUT = "PUT /api/v2/admin/tv/collections/{collection_id}/contents";
const IDS = "GET /api/v2/admin/tv/channel-ids";
const GROUPS = "GET /api/v2/admin/tv/sources/{source_id}/groups";
const SOURCE_CHANNELS = "GET /api/v2/admin/tv/sources/{source_id}/channels";
const EVERY_CHANNEL = "GET /api/v2/admin/tv/channels";
const CREATE = "POST /api/v2/admin/tv/collections";

function serve(answers: Record<string, (options: unknown) => unknown>) {
  const background: Record<string, (options: unknown) => unknown> = {
    "GET /api/v2/admin/tv/collections/{collection_id}/profiles": (options) =>
      reply(options, { collection_id: "3", profiles: [] }),
    "GET /api/v2/admin/users": (options) => reply(options, page([])),
    [EVERY_CHANNEL]: (options) =>
      channelListServer([
        tvChannel({ id: "1", name: "Alpha" }),
        tvChannel({ id: "2", name: "Bravo" }),
        ...["7", "8", "9"].map((id) => tvChannel({ id, name: `Channel ${id}` })),
      ]).answer(options),
    [SOURCE_CHANNELS]: (options) =>
      reply(
        options,
        page([
          { channel_id: "1", name: "Alpha", number: "1" },
          { channel_id: "2", name: "Bravo", number: "2" },
        ]),
      ),
  };
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    const answer = answers[op] ?? background[op];
    if (!answer) throw new Error(`unexpected ${op}`);
    return answer(options);
  }) as never);
}
const sent = (op: string) =>
  vi
    .mocked(v2)
    .mock.calls.filter(([key]) => key === op)
    .map(([, options]) => options as { body?: unknown; headers?: Record<string, string> });

const news = {
  source_id: "src-1",
  group: "News",
  state: "following" as const,
  channel_count: 2,
  left_out_count: 0,
};
const synced = tvCollection({ name: "Newsroom", channel_count: 2, groups: [news] });
const openDetail = () =>
  renderTvPage(
    <AdminTvCollectionDetail />,
    "/admin/live/collections/:id",
    "/admin/live/collections/3",
  );

const save = () => fireEvent.click(screen.getByRole("button", { name: "Save" }));
/** Opens the menu of the synced group and presses an item. */
async function press(item: RegExp) {
  const menu = await screen.findByRole("button", { name: "Kept in sync: options for News" });
  fireEvent.keyDown(menu, { key: "Enter" });
  fireEvent.click(await screen.findByRole("menuitem", { name: item }));
}
/** Answers a write of the contents as the server stores them. */
const stored = (options: unknown) => {
  const body = (
    options as {
      body: { channel_ids: string[]; groups: (typeof news)[]; left_out_channel_ids: string[] };
    }
  ).body;
  return reply(
    options,
    {
      ...synced,
      channel_ids: body.channel_ids,
      left_out_channel_ids: body.left_out_channel_ids,
      groups: body.groups.map((group) => ({ ...news, ...group })),
    },
    { ETag: '"k2"' },
  );
};

beforeEach(() => {
  vi.mocked(v2).mockReset();
  vi.mocked(toast.success).mockReset();
  stubRadixDom();
});
afterEach(cleanup);

it("leaves a channel of a synced group out, and saves the group and the exception", async () => {
  serve({ [GET]: (options) => reply(options, synced, { ETag: '"k1"' }), [PUT]: stored });
  openDetail();
  await press(/Show channels/);
  fireEvent.click(await screen.findByRole("button", { name: "Leave out Alpha" }));
  // The group's own list is the source's: its switched-on channels, a page at a time.
  expect(sent(SOURCE_CHANNELS)[0]).toMatchObject({
    path: { source_id: "src-1" },
    query: { group: "News", enabled: "true", present: "true" },
  });
  expect(screen.getByRole("heading", { name: "Left out 1" })).toBeVisible();
  expect(screen.getByText(/1 channel · 1 left out/)).toBeVisible();
  save();
  await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Collection saved"));
  expect(sent(PUT)).toEqual([
    expect.objectContaining({
      headers: { "If-Match": '"k1"' },
      body: {
        channel_ids: [],
        groups: [{ source_id: "src-1", group: "News" }],
        left_out_channel_ids: ["1"],
      },
    }),
  ]);
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
});

it("stops syncing a group by keeping today's channels, but for the ones left out", async () => {
  serve({
    [GET]: (options) =>
      reply(
        options,
        {
          ...synced,
          channel_ids: ["9"],
          left_out_channel_ids: ["1"],
          groups: [{ ...news, channel_count: 1, left_out_count: 1 }],
        },
        { ETag: '"k1"' },
      ),
    [IDS]: (options) => reply(options, { ids: ["1", "2"], matching: 2 }),
    [PUT]: stored,
  });
  openDetail();
  await press(/Stop syncing/);
  await waitFor(() => expect(screen.queryByRole("heading", { name: /^Synced/ })).toBeNull());
  expect(sent(IDS)[0]).toMatchObject({
    query: { source_id: "src-1", source_group: "News", enabled: "true" },
  });
  expect(screen.queryByRole("heading", { name: /^Left out/ })).toBeNull();
  save();
  await waitFor(() => expect(sent(PUT)).toHaveLength(1));
  expect(sent(PUT)[0]!.body).toEqual({
    channel_ids: ["9", "2"],
    groups: [],
    left_out_channel_ids: [],
  });
});

it("adds every match but the channels a synced group already gives", async () => {
  serve({
    [GET]: (options) => reply(options, synced, { ETag: '"k1"' }),
    [IDS]: (options) =>
      (options as { query: { source_group?: string } }).query.source_group
        ? reply(options, { ids: ["1", "2"], matching: 2 })
        : reply(options, { ids: ["1", "2", "7"], matching: 3 }),
    [PUT]: stored,
  });
  openDetail();
  fireEvent.click(await screen.findByRole("button", { name: "Add" }));
  fireEvent.click(await screen.findByRole("button", { name: "Add all matching (5)" }));
  expect(await screen.findByText("1 channel added")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  fireEvent.click(await screen.findByRole("button", { name: "Save" }));
  await waitFor(() => expect(sent(PUT)).toHaveLength(1));
  expect(sent(PUT)[0]!.body).toMatchObject({ channel_ids: ["7"] });
});

it("takes a child's access away before the collection holds anything new", async () => {
  const PROFILES = "/api/v2/admin/tv/collections/{collection_id}/profiles";
  let profiles = [
    { user_id: "5", user_name: "u", profile_id: "p", profile_name: "Kid", is_child: true },
  ];
  const writes: string[] = [];
  serve({
    [GET]: (options) => reply(options, synced, { ETag: '"k1"' }),
    [`GET ${PROFILES}`]: (options) => reply(options, { collection_id: "3", profiles }),
    [`PUT ${PROFILES}`]: (options) => {
      writes.push("profiles");
      profiles = [];
      return reply(options, { collection_id: "3", profiles });
    },
    [PUT]: () => {
      writes.push("contents");
      return Promise.reject(v2Problem(500, "internal_error", "The save broke."));
    },
  });
  openDetail();
  await press(/Show channels/);
  fireEvent.click(await screen.findByRole("button", { name: "Leave out Alpha" }));
  fireEvent.click(await screen.findByRole("checkbox", { name: /Kid/, hidden: true }));
  save();
  expect(await screen.findByText("The save broke.")).toBeVisible();
  expect(writes).toEqual(["profiles", "contents"]);
});

it("drops a group's channels that arrive after the edits were discarded", async () => {
  let answer = () => {};
  serve({
    [GET]: (options) => reply(options, synced, { ETag: '"k1"' }),
    [IDS]: (options) =>
      new Promise<void>((resolve) => {
        answer = resolve;
      }).then(() => reply(options, { ids: ["1", "2"], matching: 2 })),
  });
  openDetail();
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Desk" } });
  await press(/Stop syncing/);
  await waitFor(() => expect(sent(IDS)).toHaveLength(1));
  fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  await act(async () => answer());
  expect(screen.getByRole("heading", { name: /^Synced/ })).toBeVisible();
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
});

it("keeps a group in sync when a refresh changed how many channels it has", async () => {
  const PATCH = "PATCH /api/v2/admin/tv/collections/{collection_id}";
  serve({
    [GET]: (options) => reply(options, synced, { ETag: '"k1"' }),
    [PATCH]: (options) =>
      reply(
        options,
        { ...synced, name: "Desk", channel_count: 1, groups: [{ ...news, channel_count: 1 }] },
        { ETag: '"k2"' },
      ),
  });
  openDetail();
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Desk" } });
  save();
  await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Collection saved"));
  // The count is the source's, not an edit: nothing is left to save.
  expect(sent(PUT)).toHaveLength(0);
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
});

it("says a group is gone from its source, and takes it out without reading it", async () => {
  serve({
    [GET]: (options) =>
      reply(
        options,
        {
          ...synced,
          channel_count: 0,
          groups: [{ ...news, state: "group_missing", channel_count: 0 }],
        },
        { ETag: '"k1"' },
      ),
    [PUT]: stored,
  });
  openDetail();
  expect(await screen.findByText(/The source no longer lists this group/)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Remove group News" }));
  save();
  await waitFor(() => expect(sent(PUT)).toHaveLength(1));
  expect(sent(PUT)[0]!.body).toMatchObject({ groups: [] });
  expect(sent(IDS)).toHaveLength(0);
});

it("previews a group whose first channels are left out from the ones after them", async () => {
  const lineup = Array.from({ length: 70 }, (_, index) =>
    tvChannel({ id: `c${index}`, name: `Channel ${index}`, number: String(index + 1) }),
  );
  const list = channelListServer(lineup);
  serve({
    [GET]: (options) =>
      reply(
        options,
        tvCollection({
          name: "Newsroom",
          channel_count: 10,
          groups: [{ ...news, channel_count: 10, left_out_count: 60 }],
          left_out_channel_ids: lineup.slice(0, 60).map((channel) => channel.id),
        }),
        { ETag: '"k1"' },
      ),
    [EVERY_CHANNEL]: (options) => {
      // The stand-in knows no groups: every channel here is in the one group.
      const {
        source_id: _source,
        source_group: _group,
        collection_id: _held,
        ...query
      } = (options as { query: Record<string, string> }).query;
      return list.answer({ ...(options as object), query });
    },
  });
  openDetail();
  fireEvent.click(await screen.findByRole("button", { name: "Put back Channel 0" }));
  const preview = await screen.findByRole("region", { name: "Preview" });
  expect(await within(preview).findByText("Channel 60")).toBeVisible();
});

it("refuses to stop syncing or add once past what the collection holds, and says so", async () => {
  const ids = Array.from({ length: 10_000 }, (_, index) => `n${index}`);
  serve({
    [GET]: (options) =>
      reply(options, { ...synced, channel_ids: ["1"], channel_count: 3 }, { ETag: '"k1"' }),
    [IDS]: (options) => reply(options, { ids, matching: ids.length }),
    "GET /api/v2/admin/tv/sources": (options) =>
      reply(options, page([{ id: "src-1", name: "Playlist A" }])),
    [GROUPS]: (options) =>
      reply(
        options,
        page([
          { name: "Films", channel_count: 10_000, present_count: 10_000, enabled_count: 10_000 },
        ]),
      ),
  });
  openDetail();
  await press(/Stop syncing/);
  expect(await screen.findByText(/more than you can add yourself/)).toBeVisible();
  expect(screen.queryByText(/no longer syncs/)).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  const dialog = within(await screen.findByRole("dialog"));
  fireEvent.mouseDown(dialog.getByRole("tab", { name: "Source groups" }), { button: 0 });
  fireEvent.click(await dialog.findByRole("checkbox", { name: /Films/ }));
  fireEvent.click(dialog.getByRole("radio", { name: /Add once/ }));
  fireEvent.click(dialog.getByRole("button", { name: "Add 1 group" }));
  expect(await dialog.findByRole("alert")).toHaveTextContent("10,000");
  expect(dialog.getByRole("checkbox", { name: /Films/ })).toBeChecked();
});

it("forgets what was left out once the last group, gone from its source, is removed", async () => {
  const gone = { ...news, state: "group_missing" as const, channel_count: 0 };
  serve({
    [GET]: (options) =>
      reply(options, { ...synced, groups: [gone], left_out_channel_ids: ["1"] }, { ETag: '"k1"' }),
    [PUT]: stored,
  });
  openDetail();
  fireEvent.click(await screen.findByRole("button", { name: "Remove group News" }));
  save();
  await waitFor(() => expect(sent(PUT)).toHaveLength(1));
  expect(sent(PUT)[0]!.body).toEqual({ channel_ids: [], groups: [], left_out_channel_ids: [] });
});

it("says the profiles could not be read when a group is synced into a granted collection", async () => {
  serve({
    [GET]: (options) =>
      reply(options, tvCollection({ name: "Kids", granted_profile_count: 1 }), { ETag: '"k1"' }),
    "GET /api/v2/admin/tv/collections/{collection_id}/profiles": () =>
      Promise.reject(v2Problem(500, "internal_error", "The database went away.")),
    "GET /api/v2/admin/tv/sources": (options) =>
      reply(options, page([{ id: "src-1", name: "Playlist A" }])),
    [GROUPS]: (options) => reply(options, page([])),
  });
  openDetail();
  fireEvent.click(await screen.findByRole("button", { name: "Add channels or groups" }));
  const dialog = within(await screen.findByRole("dialog"));
  fireEvent.mouseDown(dialog.getByRole("tab", { name: "Source groups" }), { button: 0 });
  expect(await dialog.findByText("Could not load profile permissions.")).toBeVisible();
});

it("adds a source group in sync by default, with a warning where a child sees it, or once", async () => {
  serve({
    [GET]: (options) => reply(options, tvCollection({ name: "Kids" }), { ETag: '"k1"' }),
    "GET /api/v2/admin/tv/collections/{collection_id}/profiles": (options) =>
      reply(options, {
        collection_id: "3",
        profiles: [
          { user_id: "5", user_name: "u", profile_id: "p", profile_name: "Kid", is_child: true },
        ],
      }),
    "GET /api/v2/admin/tv/sources": (options) =>
      reply(options, page([{ id: "src-1", name: "Playlist A" }])),
    [GROUPS]: (options) =>
      reply(
        options,
        page([
          { name: "Cartoons", channel_count: 3, present_count: 3, enabled_count: 2 },
          { name: "News", channel_count: 9, present_count: 9, enabled_count: 9 },
        ]),
      ),
    [IDS]: (options) => reply(options, { ids: ["7", "8"], matching: 2 }),
    [PUT]: stored,
  });
  openDetail();
  fireEvent.click(await screen.findByRole("button", { name: "Add channels or groups" }));
  const dialog = within(await screen.findByRole("dialog"));
  fireEvent.mouseDown(dialog.getByRole("tab", { name: "Source groups" }), { button: 0 });
  fireEvent.click(await dialog.findByRole("checkbox", { name: /Cartoons/ }));
  expect(dialog.getByRole("radio", { name: /Keep in sync/ })).toBeChecked();
  expect(dialog.getByText(/1 child profile can see this collection/)).toBeVisible();
  fireEvent.click(dialog.getByRole("button", { name: "Add 1 group" }));
  expect(await dialog.findByText("1 group added")).toBeVisible();
  expect(dialog.getByRole("checkbox", { name: /Cartoons.*Already synced/ })).toBeDisabled();

  fireEvent.click(dialog.getByRole("checkbox", { name: /News/ }));
  fireEvent.click(dialog.getByRole("radio", { name: /Add once/ }));
  expect(dialog.queryByText(/child profile can see/)).toBeNull();
  fireEvent.click(dialog.getByRole("button", { name: "Add 1 group" }));
  expect(await dialog.findByText("2 channels added")).toBeVisible();
  fireEvent.click(dialog.getByRole("button", { name: "Done" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  save();
  await waitFor(() => expect(sent(PUT)).toHaveLength(1));
  expect(sent(PUT)[0]!.body).toEqual({
    channel_ids: ["7", "8"],
    groups: [{ source_id: "src-1", group: "Cartoons" }],
    left_out_channel_ids: [],
  });
});

it("makes a collection of a source's group, kept in sync by default or added once", async () => {
  serve({ [CREATE]: (options) => reply(options, tvCollection({ name: "News" })) });
  const onMade = vi.fn();
  const view = render(
    <GroupCollectionDialog sourceId="src-1" group="News" onClose={() => {}} onMade={onMade} />,
  );
  expect(screen.getByRole("textbox", { name: "Name" })).toHaveValue("News");
  expect(screen.getByRole("radio", { name: /Keep in sync/ })).toBeChecked();
  fireEvent.click(screen.getByRole("button", { name: "Create collection" }));
  await waitFor(() => expect(onMade).toHaveBeenCalledOnce());
  expect(sent(CREATE)[0]!.body).toEqual({
    name: "News",
    channel_order: "manual",
    follows: { source_id: "src-1", group: "News" },
  });
  view.unmount();

  render(
    <GroupCollectionDialog sourceId="src-1" group="News" onClose={() => {}} onMade={onMade} />,
  );
  fireEvent.change(screen.getByRole("textbox", { name: "Name" }), {
    target: { value: "News copy" },
  });
  fireEvent.click(screen.getByRole("radio", { name: /Add once/ }));
  fireEvent.click(screen.getByRole("button", { name: "Create collection" }));
  await waitFor(() => expect(onMade).toHaveBeenCalledTimes(2));
  expect(sent(CREATE)[1]!.body).toEqual({
    name: "News copy",
    channel_order: "number",
    from_group: { source_id: "src-1", group: "News" },
  });
});

it("hands focus back to what opened the group's dialog when it closes", async () => {
  // Mounted while open, as the source's channel panel mounts it.
  function Opener() {
    const [open, setOpen] = useState(false);
    return (
      <>
        <button type="button" onClick={() => setOpen(true)}>
          Make
        </button>
        {open ? (
          <GroupCollectionDialog
            sourceId="src-1"
            group="News"
            onClose={() => setOpen(false)}
            onMade={() => setOpen(false)}
          />
        ) : null}
      </>
    );
  }
  render(<Opener />);
  const opener = screen.getByRole("button", { name: "Make" });
  opener.focus();
  fireEvent.click(opener);
  fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(opener).toHaveFocus());
});
