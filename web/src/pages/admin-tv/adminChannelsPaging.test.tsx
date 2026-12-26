// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { lineup, SOURCE } from "./adminChannelServer.test-support";
import { renderTvPage, TEST_AUTHORITY } from "./adminTv.test-support";
import {
  findChannel,
  lastRead,
  openAll,
  page,
  PAGE_WAIT,
  rows,
  serve,
  NAME,
} from "./channelsPage.test-support";
import AdminTvChannels from "./AdminTvChannels";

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

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
  vi.mocked(toast.success).mockReset();
});
afterEach(cleanup);

describe("admin Channels on a long lineup", () => {
  it("reads one page and nothing more, with the counts the server gives", async () => {
    serve();
    await openAll();

    await findChannel("Harbour 001");
    expect(rows()).toHaveLength(50);
    // One read of the list, of one page, in channel number order.
    expect(page.server.reads).toHaveLength(1);
    expect(page.server.reads[0]).toMatchObject({ limit: 50, sort: "number" });
    expect(page.server.reads[0]!.cursor).toBeUndefined();
    // 130 channels in all, 70 of them on: said by the server, not counted from rows.
    expect(await screen.findByText(/130 channels · 70 enabled · next number 7/)).toBeVisible();
    expect(
      vi.mocked(v2).mock.calls.filter(([op]) => op === "GET /api/v2/admin/tv/channel-numbers"),
    ).toHaveLength(1);
  });

  it("pages by the server's cursor, one read a page, and back without a read", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");

    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await findChannel("Harbour 051");
    expect(screen.queryByText("Harbour 001", NAME)).toBeNull();
    expect(lastRead()).toMatchObject({ limit: 50, sort: "number" });
    expect(lastRead().cursor).toBeTruthy();
    expect(page.server.reads).toHaveLength(2);
    expect(screen.getByText("2 / 3")).toBeVisible();
    // Every page carries the counts.
    expect(screen.getByText(/130 channels · 70 enabled/)).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Previous page" }));
    await findChannel("Harbour 001");
    expect(page.server.reads).toHaveLength(2);
  });

  it("takes every row between two ticks with Shift, and starts over on another page", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    const box = (name: string) => screen.getByLabelText(`Select ${name}`);

    fireEvent.click(box("Harbour 007"));
    fireEvent.click(box("Harbour 003"), { shiftKey: true });
    expect(screen.getByText("5 selected")).toBeVisible();
    expect(box("Harbour 005")).toBeChecked();
    expect(box("Harbour 008")).not.toBeChecked();
    // The first tick stays the range's start; clearing with Shift lets a range go.
    fireEvent.click(box("Harbour 009"), { shiftKey: true });
    expect(screen.getByText("7 selected")).toBeVisible();
    fireEvent.click(box("Harbour 009"));
    fireEvent.click(box("Harbour 006"), { shiftKey: true });
    expect(screen.getByText("3 selected")).toBeVisible();

    // The last tick is not on the next page: Shift takes only the row pressed.
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await findChannel("Harbour 051");
    fireEvent.click(box("Harbour 060"), { shiftKey: true });
    expect(screen.getByText("4 selected")).toBeVisible();
  });

  it("sends the search to the server", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");

    fireEvent.change(screen.getByLabelText("Search channels"), { target: { value: "meadow" } });
    // The search waits for typing to rest before it is sent.
    await findChannel("Meadow 1");
    expect(lastRead()).toMatchObject({ q: "meadow", sort: "number" });
    expect(lastRead().cursor).toBeUndefined();
    expect(rows()).toHaveLength(10);
    expect(screen.getByText("10 channels")).toBeVisible();
  });

  it("opens with what viewers can be shown: on, and of a source that is on, with every filter in sight", async () => {
    const channels = lineup();
    // On itself, of a source that is off.
    channels[1]!.live = { ...channels[1]!.live!, source: { ...SOURCE, enabled: false } };
    serve(channels);
    renderTvPage(<AdminTvChannels />);
    await findChannel("Harbour 004");
    expect(page.server.reads[0]).toMatchObject({ available: true, sort: "number" });
    expect(screen.queryByText("Harbour 002")).toBeNull();
    expect(screen.queryByRole("button", { name: "Filters" })).toBeNull();
    expect(screen.getByRole("combobox", { name: "Source" })).toBeVisible();
    expect(await screen.findByText(/130 channels · 69 enabled/)).toBeVisible();
  });

  it("says that no channel is enabled yet, with a way to see them all", async () => {
    serve(lineup().map((channel) => ({ ...channel, enabled: false })));
    renderTvPage(<AdminTvChannels />);
    expect(await screen.findByText("No channels are enabled yet.")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Show all channels" }));
    await findChannel("Harbour 001");
  });

  it("asks the server for the channels that are on, off, or have nothing to play", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");

    fireEvent.click(screen.getByRole("button", { name: "No schedule" }));
    await waitFor(() => expect(rows()).toHaveLength(4));
    expect(lastRead()).toMatchObject({ has_rule: "false" });
    expect(lastRead().enabled).toBeUndefined();

    fireEvent.click(screen.getByRole("button", { name: "Enabled" }));
    // Read when the page opened, and shown again as it was.
    await waitFor(() => expect(screen.queryByText("Harbour 001", NAME)).toBeNull());
    await findChannel("Harbour 002");
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    await waitFor(() => expect(lastRead()).toMatchObject({ enabled: "false" }));
    expect(lastRead().has_rule).toBeUndefined();
    await screen.findByText("Showing 1-50 of 60");

    fireEvent.click(screen.getByRole("button", { name: "Source disabled" }));
    await waitFor(() => expect(lastRead()).toMatchObject({ source_enabled: "false" }));
    expect(lastRead().enabled).toBeUndefined();
  });

  it("narrows to scheduled channels, live channels, one source and one collection on the server", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");

    const choose = async (label: string, option: string) => {
      fireEvent.click(screen.getByRole("combobox", { name: label }));
      fireEvent.click(await screen.findByRole("option", { name: option }));
    };
    await choose("Source", "Virtual channels");
    await findChannel("Meadow 1");
    expect(lastRead()).toMatchObject({ kind: "scheduled" });
    await choose("Source", "Live channels");
    await waitFor(() => expect(lastRead()).toMatchObject({ kind: "live" }));
    await choose("Source", "Made-up list");
    await waitFor(() => expect(lastRead()).toMatchObject({ source_id: "src-1" }));
    expect(lastRead().kind).toBeUndefined();
    await choose("Source", "All channels");

    await choose("Channel collection", "Kids");
    await waitFor(() => expect(lastRead()).toMatchObject({ collection_id: "3" }));
    await waitFor(() => expect(rows()).toHaveLength(5));
    await choose("Channel collection", "Not in a collection");
    await waitFor(() => expect(lastRead()).toMatchObject({ uncollected: true }));
    expect(lastRead().collection_id).toBeUndefined();

    await choose("Sort by", "Name");
    await waitFor(() => expect(lastRead()).toMatchObject({ sort: "name" }));
    await choose("Sort by", "Newest first");
    await waitFor(() => expect(lastRead()).toMatchObject({ sort: "-created_at" }));
  });

  it("narrows to a group of any source, or of one, and lets go of it with the source", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(await screen.findByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "News" }));
    await waitFor(() => expect(lastRead()).toMatchObject({ source_group: "News" }));
    expect(lastRead().source_id).toBeUndefined();
    fireEvent.click(screen.getByRole("combobox", { name: "Source" }));
    fireEvent.click(await screen.findByRole("option", { name: "Made-up list" }));
    fireEvent.click(await screen.findByRole("combobox", { name: "Source group" }));
    fireEvent.click(await screen.findByRole("option", { name: "News" }));
    await waitFor(() =>
      expect(lastRead()).toMatchObject({ source_id: "src-1", source_group: "News" }),
    );
    fireEvent.click(await screen.findByRole("button", { name: /^Select all \d+$/ }, PAGE_WAIT));
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    fireEvent.click(within(bulk).getByRole("button", { name: "Enable" }));
    await waitFor(() => expect(page.writes).toHaveLength(1));
    expect(page.writes[0]!.body).toMatchObject({
      filter: { source_id: "src-1", source_group: "News" },
    });

    fireEvent.click(screen.getByRole("button", { name: "Live" }));
    await waitFor(() => expect(lastRead()).toMatchObject({ kind: "live" }));
    expect(lastRead().source_group).toBeUndefined();
    // A scheduled channel is in no source's group.
    fireEvent.click(screen.getByRole("button", { name: "Virtual" }));
    await waitFor(() => expect(lastRead()).toMatchObject({ kind: "scheduled" }));
    expect(screen.queryByRole("combobox", { name: "Source group" })).toBeNull();
  });

  it("starts a filter from its first page again when it is come back to", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await findChannel("Harbour 051");

    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    await screen.findByText("Showing 1-50 of 60");
    fireEvent.click(
      within(screen.getByRole("group", { name: "Show" })).getByRole("button", { name: "All" }),
    );
    await screen.findByText("Showing 1-50 of 130");
    expect(screen.getByText("Harbour 001", NAME)).toBeVisible();
    expect(screen.queryByText(/^2 \/ /)).toBeNull();
    expect(lastRead().cursor).toBeUndefined();
  });

  it("goes back to the first page when the page shown has emptied", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    await screen.findByText("Showing 1-50 of 60");
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await screen.findByText(/^2 \/ /);
    await waitFor(() => expect(rows()).toHaveLength(10));
    // Every channel that was off is turned on: the second page has nothing left.
    fireEvent.click(screen.getByRole("button", { name: "Select all 60" }));
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    await screen.findByText("No channels match your search.");
    expect(screen.queryByText(/^2 \/ /)).toBeNull();
    expect(screen.queryByRole("button", { name: "Next page" })).toBeNull();
    expect(screen.getByText("0 channels")).toBeVisible();
  });

  it("keeps the search and the filters on screen when the list cannot be read", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    const search = screen.getByLabelText<HTMLInputElement>("Search channels");
    // The field does not take more than the server reads.
    expect(search.maxLength).toBe(200);
    fireEvent.change(search, { target: { value: "é".repeat(150) } });
    expect(await screen.findByText("Could not load channels.", {}, PAGE_WAIT)).toBeVisible();
    // The search is still there to be shortened, and the list comes back.
    expect(screen.getByLabelText("Search channels")).toHaveValue("é".repeat(150));
    expect(screen.getByRole("button", { name: "Disabled" })).toBeVisible();
    fireEvent.change(screen.getByLabelText("Search channels"), { target: { value: "meadow" } });
    await findChannel("Meadow 1");
    expect(screen.queryByText("Could not load channels.")).toBeNull();
  });

  it("shows every channel again, and says so in the menu, when the collection it was narrowed to is deleted", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("combobox", { name: "Channel collection" }));
    fireEvent.click(await screen.findByRole("option", { name: "Kids" }));
    await waitFor(() => expect(rows()).toHaveLength(5));
    // Someone deletes the collection; a write here makes the page read again.
    page.collectionsNow = [];
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 002" }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    await screen.findByText(/130 channels ·/);
    await waitFor(() =>
      expect(screen.getByRole("combobox", { name: "Channel collection" })).toHaveTextContent(
        "All channel collections",
      ),
    );
    await waitFor(() => expect(rows()).toHaveLength(50));
    expect(lastRead().collection_id).toBeUndefined();
  });

  it("says how many pages there are, and keeps the keyboard on the pager at its ends", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    expect(screen.getByText("1 / 3")).toBeVisible();
    const next = screen.getByRole("button", { name: "Next page" });
    next.focus();
    fireEvent.click(next);
    await screen.findByText("2 / 3");
    // Next is off until the page asked for is the one shown.
    await waitFor(() => expect(screen.getByRole("button", { name: "Next page" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await screen.findByText("3 / 3");
    // The last page: Next can go no further, and focus is not dropped with it.
    await waitFor(() => expect(screen.getByRole("button", { name: "Next page" })).toBeDisabled());
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Previous page" })).toHaveFocus(),
    );
  });

  it("says a server with no channels has none, and an empty search that nothing matches", async () => {
    serve([]);
    renderTvPage(<AdminTvChannels />);
    expect(await screen.findByText("Add your first channel")).toBeVisible();
    expect(screen.queryByLabelText("Search channels")).toBeNull();
    cleanup();

    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.change(screen.getByLabelText("Search channels"), { target: { value: "zzz" } });
    expect(await screen.findByText("No channels match your search.")).toBeVisible();
    // The search stays, to be changed.
    expect(screen.getByLabelText("Search channels")).toHaveValue("zzz");
  });
});

describe("admin Channels after a later page fails", () => {
  it("reads the list again from its first page on Retry, and offers no next page until it has", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    // The cursor the first page gave is one the server no longer takes.
    page.failsRead = (query) =>
      query.cursor ? v2Problem(400, "invalid_cursor", "The cursor cannot be used.") : null;
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    const alert = await screen.findByRole("alert", {}, PAGE_WAIT);
    const before = page.server.reads.length;
    page.failsRead = () => null;
    let answer = () => {};
    page.heldRead = new Promise<void>((resolve) => {
      answer = resolve;
    });
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    // A read of the first page went to the server, with no cursor, and
    // the page that failed was not asked for again.
    await waitFor(() => expect(page.heldQueries).toHaveLength(1));
    expect(page.heldQueries[0]!.cursor).toBeUndefined();
    // Until it answers, the first page held from before may be shown, but
    // its next page is the cursor that failed: it cannot be asked for.
    await findChannel("Harbour 001");
    expect(screen.getByRole("button", { name: "Next page" })).toBeDisabled();
    await act(async () => {
      answer();
      await page.heldRead;
    });
    page.heldRead = null;
    await waitFor(() => expect(screen.getByRole("button", { name: "Next page" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await findChannel("Harbour 051");
    expect(page.server.reads).toHaveLength(before + 2);
  });
});
