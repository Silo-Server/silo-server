// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvChannel } from "@/api/v2/adminTv";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { channelListServer, type ChannelListRead } from "./adminChannelServer.test-support";
import {
  renderTvPage,
  reply,
  TEST_AUTHORITY,
  tvChannel,
  tvCollection,
} from "./adminTv.test-support";
import AdminTvCollectionDetail from "./AdminTvCollectionDetail";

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
// The guard needs a data router; these tests never navigate away.
vi.mock("@/components/UnsavedChangesGuard", () => ({ UnsavedChangesGuard: () => null }));

const CHANNELS = "GET /api/v2/admin/tv/channels";
const IDS = "GET /api/v2/admin/tv/channel-ids";
const PUT = "PUT /api/v2/admin/tv/collections/{collection_id}/contents";
const pad = (n: number) => String(n).padStart(3, "0");

/** 400 made-up channels; every fourth is off. */
const lineup = (): AdminTvChannel[] =>
  Array.from({ length: 400 }, (_, i) =>
    tvChannel({
      id: `ch-${pad(i + 1)}`,
      name: `${i % 7 === 0 ? "Meadow" : "Harbour"} ${pad(i + 1)}`,
      number: String(i + 1),
      enabled: i % 4 !== 0,
      etag: `"c${i + 1}"`,
    }),
  );
/** The collection holds channels 1 to 120, in that order. */
const members = () => Array.from({ length: 120 }, (_, i) => `ch-${pad(i + 1)}`);

let server: ReturnType<typeof channelListServer>;
let puts: string[][] = [];
/** What a test makes of the server: reads it fails, an ids answer it holds back or changes. */
let fails: (query: ChannelListRead) => Error | null = () => null;
let idsGate: Promise<void> | null = null;
let idsAnswer: (answer: { ids: string[]; matching: number }) => {
  ids: string[];
  matching: number;
} = (answer) => answer;
/** How many channels the list says a search finds, when not what it lists. */
let saysMatching: number | null = null;
/** While set, a page of the channels to add is not answered until it settles. */
let pageGate: Promise<void> | null = null;
const queryOf = (options: unknown) =>
  (options as { query?: ChannelListRead } | undefined)?.query ?? {};
const down = () => v2Problem(500, "internal_error", "The server could not answer.");

function serve(channelIds = members(), channels = lineup()) {
  server = channelListServer(channels);
  puts = [];
  fails = () => null;
  idsGate = null;
  idsAnswer = (answer) => answer;
  saysMatching = null;
  pageGate = null;
  let collection = tvCollection({ id: "3", name: "Kids", channel_ids: channelIds });
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === CHANNELS) {
      const failure = fails(queryOf(options));
      if (failure) {
        server.reads.push({ ...queryOf(options) });
        return Promise.reject(failure);
      }
      const said = saysMatching;
      const gate = queryOf(options).ids ? null : pageGate;
      const answer = (
        gate ? gate.then(() => server.answer(options)) : server.answer(options)
      ) as Promise<{ counts: { matching: number } }>;
      return said === null || queryOf(options).ids
        ? answer
        : answer.then((page) => ({ ...page, counts: { ...page.counts, matching: said } }));
    }
    if (op === IDS) {
      const answer = (
        server.answerIds(options) as Promise<{ ids: string[]; matching: number }>
      ).then((given) => idsAnswer(given));
      return idsGate ? idsGate.then(() => answer) : answer;
    }
    if (op === "GET /api/v2/admin/tv/collections/{collection_id}")
      return reply(options, collection, { ETag: collection.etag });
    if (op === "GET /api/v2/admin/tv/collections/{collection_id}/profiles")
      return reply(options, { collection_id: "3", profiles: [] });
    if (op === PUT) {
      const sent = (options as { body: { channel_ids: string[] } }).body.channel_ids;
      puts.push(sent);
      collection = { ...collection, channel_ids: sent, etag: '"k2"' };
      return reply(options, collection, { ETag: '"k2"' });
    }
    if (op.startsWith("GET ")) return reply(options, { items: [], page: { has_more: false } });
    throw new Error(`unexpected ${op}`);
  }) as never);
}

const open = () =>
  renderTvPage(
    <AdminTvCollectionDetail />,
    "/admin/live/collections/:id",
    "/admin/live/collections/3",
  );
// The page is behind the dialog channels are added in, hidden from roles and
// their names while it is open: its own list is found by its label.
const held = () => screen.getByLabelText("Channels in this collection");
const picker = () => screen.getByRole("list", { name: "Channels to add" });
const WAIT = { timeout: 4000 };
const heldSection = () => held().closest("section")!;
/** How many channels were added by hand, as its heading counts them. */
const heldCount = () =>
  /[\d,]+$/.exec(screen.getByText(/^Added by you/, { selector: "h3" }).textContent!)?.[0];
const findHeld = () => screen.findByLabelText("Channels in this collection", {}, WAIT);
const openAdd = async () => {
  await findHeld();
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
};
/** Closes the dialog, if it is open, and saves. */
const save = async () => {
  const done = screen.queryByRole("button", { name: "Done" });
  if (done) fireEvent.click(done);
  fireEvent.click(await screen.findByRole("button", { name: "Save" }));
};
const search = (text: string) =>
  fireEvent.change(screen.getByLabelText("Filter channels"), { target: { value: text } });
/** The page, with its own list read. */
async function shown() {
  open();
  await within(await findHeld()).findByText("Harbour 002", {}, WAIT);
}
/** The page with the dialog open on channels to add. */
async function opened() {
  await shown();
  await openAdd();
  await within(await screen.findByRole("list", { name: "Channels to add" }, WAIT)).findByText(
    "Harbour 003",
    {},
    WAIT,
  );
}
/** An ids read that waits to be let go. */
function holdIds() {
  let release = () => {};
  idsGate = new Promise<void>((resolve) => {
    release = resolve;
  });
  return async () => {
    await act(async () => {
      release();
      await idsGate;
    });
  };
}

// Each test drives the whole page, its preview included: on a busy machine the
// longest come near the usual five seconds.
vi.setConfig({ testTimeout: 15_000 });

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

describe("a collection's page on a long lineup", () => {
  it("reads the part of its list it shows and one page to add from, never the lineup", async () => {
    serve();
    open();
    await within(await findHeld()).findByText("Harbour 002");
    await openAdd();
    await waitFor(() => within(picker()).getByText("Harbour 003"), WAIT);
    // Fifty of its 120 channels, by their ids; fifty to add from. Nothing follows a cursor.
    expect(within(held()).getAllByRole("listitem", { hidden: true })).toHaveLength(50);
    expect(within(picker()).getAllByRole("listitem")).toHaveLength(50);
    // The third read is the preview's.
    expect(server.reads).toHaveLength(3);
    for (const read of server.reads) {
      expect(read.cursor).toBeUndefined();
      expect(Number(read.limit)).toBeLessThanOrEqual(200);
    }
    const own = server.reads.find((read) => read.ids && !read.available)!;
    expect(String(own.ids).split(",")).toHaveLength(50);
    expect(heldCount()).toBe("120");
  });

  it("turns the pages of its own list, reading each page's channels by id", async () => {
    serve();
    open();
    await within(await findHeld()).findByText("Harbour 002");
    const section = held().closest("section")!;
    fireEvent.click(within(section).getByLabelText("Next page"));
    await within(held()).findByText("Harbour 052", {}, WAIT);
    expect(within(held()).queryByText("Harbour 002")).toBeNull();
    fireEvent.click(within(section).getByLabelText("Next page"));
    await within(held()).findByText("Harbour 102", {}, WAIT);
    // The last page: twenty channels, and no further one.
    expect(within(held()).getAllByRole("listitem", { hidden: true })).toHaveLength(20);
    expect(within(section).getByLabelText("Next page")).toBeDisabled();
  });

  it("goes on naming the channels it has read while a changed page of them is read again", async () => {
    serve();
    open();
    await within(await findHeld()).findByText("Harbour 002");
    // One taken out of the page shown: the page is now 49 it has read and one
    // it has not. Only that one waits for its name.
    fireEvent.click(within(held()).getByLabelText("Remove Harbour 002"));
    const names = within(held())
      .getAllByRole("listitem", { hidden: true })
      .map((row) => row.textContent ?? "");
    expect(names).toHaveLength(50);
    expect(names.filter((name) => name.includes("Loading channel"))).toHaveLength(1);
    expect(names.filter((name) => /Harbour|Meadow/.test(name))).toHaveLength(49);
    await within(held()).findByText("Harbour 051", {}, WAIT);
    expect(within(held()).queryByText(/Loading channel/)).toBeNull();
  });

  it("searches the server for channels to add, marks the ones it holds, and adds the ticked ones at the end", async () => {
    serve();
    open();
    await openAdd();
    await within(await screen.findByRole("list", { name: "Channels to add" }, WAIT)).findByText(
      "Harbour 003",
      {},
      WAIT,
    );
    fireEvent.change(screen.getByLabelText("Filter channels"), { target: { value: "meadow" } });
    await within(picker()).findByText("Meadow 127", {}, WAIT);
    expect(server.reads.at(-1)).toMatchObject({ q: "meadow", limit: 50 });
    // 58 of the 400 are a Meadow, the collection's own among them: found, not "available".
    expect(screen.getByRole("heading", { name: "Add channels (58 found)" })).toBeVisible();
    // Meadow 001 is in the collection already: it cannot be ticked again.
    const mine = within(picker()).getByRole<HTMLInputElement>("checkbox", { name: /Meadow 001/ });
    expect(mine.disabled).toBe(true);
    fireEvent.click(within(picker()).getByRole("checkbox", { name: /Meadow 127/ }));
    fireEvent.click(within(picker()).getByRole("checkbox", { name: /Meadow 134/ }));
    fireEvent.click(screen.getByRole("button", { name: "Add selected (2)" }));
    expect(heldCount()).toBe("122");

    await save();
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toHaveLength(122);
    expect(puts[0]!.slice(-2)).toEqual(["ch-127", "ch-134"]);
  });

  it("adds every channel a search keeps by asking the server for their ids", async () => {
    serve();
    open();
    await openAdd();
    await within(await screen.findByRole("list", { name: "Channels to add" }, WAIT)).findByText(
      "Harbour 003",
      {},
      WAIT,
    );
    fireEvent.change(screen.getByLabelText("Filter channels"), { target: { value: "meadow" } });
    // 58 channels are called Meadow; 18 of them are in the collection.
    fireEvent.click(await screen.findByText("Add all matching (58)", {}, WAIT));
    await waitFor(() => expect(heldCount()).toBe("160"));
    expect(server.idReads).toEqual([{ q: "meadow", limit: 10000 }]);
    // No page of the lineup was read to find them.
    expect(server.reads.every((read) => Number(read.limit) <= 200 && !read.cursor)).toBe(true);
  });

  it("says which of its channels no longer exist, and saves once they are removed", async () => {
    serve([...members().slice(0, 3), "ch-gone", ...members().slice(3, 10)]);
    open();
    const list = await findHeld();
    await within(list).findByText("Harbour 002", {}, WAIT);
    expect(await within(list).findByText("Deleted channel ch-gone")).toBeVisible();
    expect(screen.getByText(/1 channel was deleted/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Remove deleted channels" }));
    expect(within(held()).queryByText("Deleted channel ch-gone")).toBeNull();
    await save();
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toEqual(members().slice(0, 10));
  });

  it("moves a channel across the edge of a page", async () => {
    serve();
    open();
    const list = await findHeld();
    await within(list).findByText("Meadow 050", {}, WAIT);
    // The fiftieth channel, last on the first page, moves down to the second, and the page follows it.
    fireEvent.click(within(list).getByRole("button", { name: "Move Meadow 050 down" }));
    await within(held()).findByText("Harbour 052", {}, WAIT);
    expect(within(held()).getByText("Meadow 050")).toBeVisible();
    expect(within(held()).queryByText("Harbour 049")).toBeNull();
    await save();
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]!.slice(48, 52)).toEqual(["ch-049", "ch-051", "ch-050", "ch-052"]);
  });
});

describe("a collection's page while an answer is on its way", () => {
  it("adds a late answer of ids to the list as it is then, and keeps the ticks made since", async () => {
    // The collection holds channels 1 to 20; the first page to add from shows the next ones too.
    serve(members().slice(0, 20));
    await opened();
    // Ticked before the search, and still wanted after it.
    fireEvent.click(within(picker()).getByRole("checkbox", { name: /Harbour 023/ }));
    search("meadow");
    const letGo = holdIds();
    fireEvent.click(await screen.findByText("Add all matching (58)", {}, WAIT));
    // While the ids are read: the first channel is taken out, and one the search keeps is ticked.
    fireEvent.click(within(held()).getByLabelText("Remove Meadow 001"));
    expect(heldCount()).toBe("19");
    fireEvent.click(within(picker()).getByRole("checkbox", { name: /Meadow 022/ }));
    await letGo();
    // 58 are a Meadow; with the first one out, two are held: 56 join the 19.
    await waitFor(() => expect(heldCount()).toBe("75"));
    // The tick the answer added is spent; the one it did not is kept.
    expect(screen.getByText("Add selected (1)")).toBeVisible();
    // The removal stands: the list begins with the second channel, and the
    // first, which the search keeps, joins at the end with the others, each once.
    await within(held()).findByText("Meadow 022", {}, WAIT);
    const names = Array.from(held().children, (row) => row.textContent ?? "");
    expect(names[0]).toContain("Harbour 002");
    expect(names[19]).toContain("Meadow 001");
    expect(names[20]).toContain("Meadow 022");
    expect(names.filter((name) => name.includes("Meadow 022"))).toHaveLength(1);
  });

  it("drops an answer of ids once another search is being typed", async () => {
    serve();
    await opened();
    search("meadow");
    const letGo = holdIds();
    fireEvent.click(await screen.findByText("Add all matching (58)", {}, WAIT));
    // The answer arrives before the typing has rested and the new search is sent.
    search("harbour 12");
    await letGo();
    expect(heldCount()).toBe("120");
  });

  it("takes back what it said of a press once the search, or the list, is another", async () => {
    serve();
    await opened();
    search("meadow");
    idsAnswer = () => {
      throw down();
    };
    fireEvent.click(await screen.findByText("Add all matching (58)", {}, WAIT));
    const section = screen.getByRole("heading", { name: /^Add channels/ }).closest("section")!;
    expect(await within(section).findByRole("alert")).toHaveTextContent(
      "The server could not answer.",
    );
    // Channels are added: the failed press is no longer what the list is about.
    fireEvent.click(within(picker()).getByRole("checkbox", { name: /Meadow 127/ }));
    fireEvent.click(screen.getByText("Add selected (1)"));
    expect(within(section).queryByRole("alert")).toBeNull();
    // Said again, and taken back by another search.
    fireEvent.click(screen.getByText("Add all matching (58)"));
    await within(section).findByRole("alert");
    search("harbour 12");
    await within(picker()).findByText("Harbour 121", {}, WAIT);
    expect(within(section).queryByRole("alert")).toBeNull();
  });

  it("adds nothing, and says so, when the server could not give every id of the search", async () => {
    serve();
    await opened();
    search("meadow");
    // The lineup grew past what one read of ids carries after the list was shown.
    idsAnswer = (answer) => ({ ids: answer.ids.slice(0, 10), matching: 10_495 });
    fireEvent.click(await screen.findByText("Add all matching (58)", {}, WAIT));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Found 10,495 channels, which exceeds the 10,000-channel bulk limit. Narrow your filter and try again.",
    );
    expect(heldCount()).toBe("120");
  });

  it("checks the union of new and held channels when a delayed search arrives", async () => {
    // The collection has room for two channels. The search returns two new
    // ones plus a channel already held. Add a third while it is in flight.
    const current = [
      ...members().slice(0, 2),
      ...members().slice(5),
      ...Array.from({ length: 9881 }, (_, i) => `other-${i}`),
    ];
    serve(current);
    await opened();
    idsAnswer = () => ({ ids: ["ch-001", "ch-004", "ch-005"], matching: 3 });
    const release = holdIds();
    fireEvent.click(screen.getByText("Add all matching (400)"));
    fireEvent.click(within(picker()).getByRole("checkbox", { name: /Harbour 003/ }));
    fireEvent.click(screen.getByText("Add selected (1)"));
    await release();
    expect(await screen.findByText(/up to 10,000 channels/)).toBeVisible();
    expect(heldCount()).toBe("9,999");
  });

  it("says why every channel of a search too large cannot be added at once", async () => {
    serve();
    saysMatching = 10_495;
    await opened();
    const all = screen.getByRole("button", { name: "Add all matching (10,495)" });
    expect(all).toBeDisabled();
    expect(all).toHaveAccessibleDescription(
      "Found 10,495 channels, which exceeds the 10,000-channel bulk limit. Narrow your filter and try again.",
    );
  });
});

describe("the list of channels to add", () => {
  it("turns its pages by the server's cursor, under a name of its own", async () => {
    serve();
    await opened();
    const pager = screen.getByRole("navigation", { name: "Available channels pagination" });
    expect(screen.getByLabelText("Collection channels pagination")).not.toBe(pager);
    fireEvent.click(within(pager).getByLabelText("Next page"));
    await within(picker()).findByText("Harbour 052", {}, WAIT);
    expect(within(picker()).queryByText("Harbour 003")).toBeNull();
    expect(server.reads.at(-1)).toMatchObject({ sort: "number", limit: 50 });
    expect(server.reads.at(-1)!.cursor).toBeTruthy();
    expect(within(pager).getByText("2 / 8")).toBeVisible();
    fireEvent.click(within(pager).getByLabelText("Previous page"));
    await within(picker()).findByText("Harbour 003", {}, WAIT);
  });

  it("narrows to the channels that are off on the server, from its first page", async () => {
    serve();
    await opened();
    const pager = screen.getByRole("navigation", { name: "Available channels pagination" });
    fireEvent.click(within(pager).getByLabelText("Next page"));
    await within(picker()).findByText("Harbour 052", {}, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Filters" }));
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    // Every fourth channel is off: 100 of the 400.
    expect(
      await screen.findByRole("heading", { name: "Add channels (100 found)" }, WAIT),
    ).toBeVisible();
    expect(server.reads.at(-1)).toMatchObject({ enabled: "false", limit: 50 });
    expect(server.reads.at(-1)!.cursor).toBeUndefined();
    expect(within(picker()).getByText("Meadow 001")).toBeVisible();
    expect(within(picker()).queryByText("Harbour 002")).toBeNull();
  });

  it("narrows to one kind of channel and to channels in no collection, and adds what that keeps", async () => {
    serve();
    await opened();
    fireEvent.click(screen.getByRole("button", { name: "Virtual" }));
    await waitFor(() => expect(server.reads.at(-1)).toMatchObject({ kind: "scheduled" }), WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Filters" }));
    // The list has one order, the channel numbers', so it offers no other.
    expect(screen.queryByRole("combobox", { name: "Sort by" })).toBeNull();
    fireEvent.click(screen.getByRole("combobox", { name: "Channel collection" }));
    fireEvent.click(await screen.findByRole("option", { name: "Not in a collection" }));
    await waitFor(
      () => expect(server.reads.at(-1)).toMatchObject({ kind: "scheduled", uncollected: true }),
      WAIT,
    );
    fireEvent.click(await screen.findByRole("button", { name: /^Add all matching/ }, WAIT));
    await waitFor(
      () => expect(server.idReads.at(-1)).toMatchObject({ kind: "scheduled", uncollected: true }),
      WAIT,
    );
  });

  it("shows a failed read as failed, offers nothing of it, and reads again on Retry", async () => {
    serve();
    await opened();
    // The page is read again after a save, and that read fails.
    fails = (query) => (query.ids ? null : down());
    fireEvent.click(within(held()).getByLabelText("Remove Meadow 001"));
    await save();
    await waitFor(() => expect(puts).toHaveLength(1));
    await openAdd();
    const section = screen.getByRole("heading", { name: /^Add channels/ }).closest("section")!;
    const alert = await within(section).findByRole("alert", {}, WAIT);
    expect(alert).toHaveTextContent("The server could not answer.");
    expect(screen.queryByRole("list", { name: "Channels to add" })).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Available channels pagination" })).toBeNull();
    expect(within(section).getByRole("button", { name: /^Add all matching/ })).toBeDisabled();
    fails = () => null;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await within(await screen.findByRole("list", { name: "Channels to add" }, WAIT)).findByText(
      "Harbour 003",
      {},
      WAIT,
    );
    expect(screen.getByRole("button", { name: "Add all matching (400)" })).toBeEnabled();
  });

  it("reads the search again from its first page on Retry, not the page it holds", async () => {
    serve();
    await opened();
    const section = screen.getByRole("heading", { name: /^Add channels/ }).closest("section")!;
    // The cursor the first page gave is one the server no longer takes.
    fails = (query) =>
      query.cursor ? v2Problem(400, "invalid_cursor", "The cursor cannot be used.") : null;
    fireEvent.click(
      within(screen.getByRole("navigation", { name: "Available channels pagination" })).getByRole(
        "button",
        { name: "Next page" },
      ),
    );
    const alert = await within(section).findByRole("alert", {}, WAIT);
    const dead = server.reads.at(-1)!.cursor;
    const before = server.reads.length;
    fails = () => null;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    // A read of the first page went to the server: what it held is not shown as the answer.
    await waitFor(() => expect(server.reads.length).toBe(before + 1));
    expect(server.reads.at(-1)!.cursor).toBeUndefined();
    await within(await screen.findByRole("list", { name: "Channels to add" }, WAIT)).findByText(
      "Harbour 003",
      {},
      WAIT,
    );
    fireEvent.click(
      within(screen.getByRole("navigation", { name: "Available channels pagination" })).getByRole(
        "button",
        { name: "Next page" },
      ),
    );
    await within(picker()).findByText("Harbour 052", {}, WAIT);
    expect(dead).toBeTruthy();
  });

  it("offers no next page while the first page is read again after a Retry", async () => {
    serve();
    await opened();
    const pager = () => screen.getByRole("navigation", { name: "Available channels pagination" });
    const section = screen.getByRole("heading", { name: /^Add channels/ }).closest("section")!;
    fails = (query) =>
      query.cursor ? v2Problem(400, "invalid_cursor", "The cursor cannot be used.") : null;
    fireEvent.click(within(pager()).getByRole("button", { name: "Next page" }));
    const alert = await within(section).findByRole("alert", {}, WAIT);
    fails = () => null;
    let answer = () => {};
    pageGate = new Promise<void>((resolve) => {
      answer = resolve;
    });
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    // The first page held from before is shown meanwhile; its next page is
    // the cursor that failed, and cannot be asked for.
    await within(await screen.findByRole("list", { name: "Channels to add" }, WAIT)).findByText(
      "Harbour 003",
      {},
      WAIT,
    );
    expect(within(pager()).getByRole("button", { name: "Next page" })).toBeDisabled();
    await act(async () => {
      answer();
      await pageGate;
    });
    pageGate = null;
    await waitFor(() =>
      expect(within(pager()).getByRole("button", { name: "Next page" })).toBeEnabled(),
    );
  });

  it("puts the keyboard on its heading when a Retry it was on brings the list back", async () => {
    serve();
    await opened();
    const heading = screen.getByRole("heading", { name: /^Add channels/ });
    const section = heading.closest("section")!;
    fails = (query) => (query.q ? down() : null);
    search("meadow");
    const retry = within(await within(section).findByRole("alert", {}, WAIT)).getByRole("button", {
      name: "Retry",
    });
    fails = () => null;
    retry.focus();
    fireEvent.click(retry);
    await within(await screen.findByRole("list", { name: "Channels to add" }, WAIT)).findByText(
      "Meadow 127",
      {},
      WAIT,
    );
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole("heading", { name: /^Add channels/ })),
    );
  });

  it("says what the server says of a search it refuses", async () => {
    serve();
    await opened();
    fails = (query) =>
      query.q ? v2Problem(422, "validation_failed", "q has at most 8 words") : null;
    search("one two three four five six seven eight nine");
    const section = screen.getByRole("heading", { name: /^Add channels/ }).closest("section")!;
    expect(await within(section).findByRole("alert", {}, WAIT)).toHaveTextContent(
      "q has at most 8 words",
    );
  });
});

describe("a collection's own list", () => {
  it("shows a page it could not read as failed, not as loading, and reads it on Retry", async () => {
    serve();
    await shown();
    fails = (query) => (query.ids ? down() : null);
    const pager = screen.getByLabelText("Collection channels pagination");
    fireEvent.click(within(pager).getByLabelText("Next page"));
    const section = pager.closest("section")!;
    const alert = await within(section).findByRole("alert", {}, WAIT);
    expect(alert).toHaveTextContent("The server could not answer.");
    expect(within(section).queryByText(/Loading channel/)).toBeNull();
    expect(section.querySelector('[aria-busy="true"]')).toBeNull();
    // The pager is of the page asked for, and goes on working.
    expect(within(pager).getByText("2 / 3")).toBeVisible();
    expect(within(pager).getByLabelText("Previous page")).toBeEnabled();
    fails = () => null;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await within(await findHeld()).findByText("Harbour 052", {}, WAIT);
    expect(within(section).queryByRole("alert")).toBeNull();
  });

  it("puts the keyboard on the list when a Retry it was on brings the page back, and only then", async () => {
    serve();
    await shown();
    fails = (query) => (query.ids ? down() : null);
    const pager = screen.getByLabelText("Collection channels pagination");
    const section = pager.closest("section")!;
    fireEvent.click(within(pager).getByLabelText("Next page"));
    let retry = within(await within(section).findByRole("alert", {}, WAIT)).getByRole("button", {
      name: "Retry",
    });
    fails = () => null;
    retry.focus();
    fireEvent.click(retry);
    await within(await findHeld()).findByText("Harbour 052", {}, WAIT);
    await waitFor(() => expect(document.activeElement).toBe(held()));

    // Pressed, and the keyboard taken elsewhere before the page came back: it stays there.
    fails = (query) => (query.ids ? down() : null);
    fireEvent.click(within(pager).getByLabelText("Next page"));
    retry = within(await within(section).findByRole("alert", {}, WAIT)).getByRole("button", {
      name: "Retry",
    });
    fails = () => null;
    retry.focus();
    fireEvent.click(retry);
    const elsewhere = screen.getByLabelText("Name");
    elsewhere.focus();
    await within(await findHeld()).findByText("Harbour 102", {}, WAIT);
    expect(document.activeElement).toBe(elsewhere);
  });

  it("finds a deleted channel when its page is read, not before", async () => {
    serve([...members().slice(0, 55), "ch-gone", ...members().slice(55, 60)]);
    await shown();
    // The first page's fifty ids were read, and none of the lineup beyond them.
    expect(server.reads.filter((read) => read.ids && !read.available)).toHaveLength(1);
    expect(screen.queryByText(/was deleted/)).toBeNull();
    fireEvent.click(within(heldSection()).getByLabelText("Next page"));
    expect(await within(held()).findByText("Deleted channel ch-gone", {}, WAIT)).toBeVisible();
    expect(screen.getByText(/1 channel was deleted/)).toBeVisible();
  });

  it("reads nothing again when a channel moves within the page shown", async () => {
    serve();
    await shown();
    // But for the preview, whose order is another.
    const reads = () => server.reads.filter((read) => !read.available).length;
    const before = reads();
    fireEvent.click(within(held()).getByLabelText("Move Harbour 002 up"));
    expect(held()).toHaveAttribute("aria-busy", "false");
    expect(within(held()).queryByText(/Loading channel/)).toBeNull();
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    expect(reads()).toBe(before);
    expect(
      within(held())
        .getAllByRole("listitem", { hidden: true })
        .slice(0, 2)
        .map((row) => /Harbour 002|Meadow 001/.exec(row.textContent ?? "")?.[0]),
    ).toEqual(["Harbour 002", "Meadow 001"]);
  });

  it("stays on the page shown when the list shrinks under a later page and grows again", async () => {
    serve(members().slice(0, 101));
    await opened();
    const pager = screen.getByLabelText("Collection channels pagination");
    fireEvent.click(within(pager).getByLabelText("Next page"));
    await within(held()).findByText("Harbour 052", {}, WAIT);
    fireEvent.click(within(pager).getByLabelText("Next page"));
    // The third page holds one channel; taken out, the second is the last.
    await within(held()).findByText("Harbour 101", {}, WAIT);
    fireEvent.click(within(held()).getByLabelText("Remove Harbour 101"));
    await within(held()).findByText("Harbour 052", {}, WAIT);
    expect(within(pager).getByText("2 / 2")).toBeVisible();
    search("Harbour 121");
    await within(picker()).findByText("Harbour 121", {}, WAIT);
    fireEvent.click(within(picker()).getByRole("checkbox", { name: /Harbour 121/ }));
    fireEvent.click(screen.getByText("Add selected (1)"));
    // A third page exists again; the page shown is still the second.
    expect(within(pager).getByText("2 / 3")).toBeVisible();
    expect(within(held()).getByText("Harbour 052")).toBeVisible();
  });
});
