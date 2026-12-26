// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { lineup } from "./adminChannelServer.test-support";
import { TEST_AUTHORITY, tvChannel } from "./adminTv.test-support";
import {
  BULK,
  findChannel,
  lastRead,
  openAll,
  page,
  PAGE_WAIT,
  scheduledOnly,
  serve,
  SWITCH,
} from "./channelsPage.test-support";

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

describe("what is chosen on admin Channels", () => {
  it("turns every channel a filter keeps on by that filter, sending no ids", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    await screen.findByText("Showing 1-50 of 60");

    fireEvent.click(screen.getByRole("button", { name: "Select all 60" }));
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    expect(within(bulk).getByText("60 selected")).toBeVisible();
    // Channels their source still lists would be back at its next refresh.
    expect(within(bulk).queryByRole("button", { name: "Delete" })).toBeNull();
    fireEvent.click(within(bulk).getByRole("button", { name: "Enable" }));

    await waitFor(() => expect(page.writes).toHaveLength(1));
    // The filter the count came from, and the count itself: the server
    // refuses if the list is no longer that long.
    expect(page.writes[0]).toEqual({
      op: SWITCH,
      body: { enabled: true, filter: { enabled: false }, expected_matched: 60 },
    });
    // The list is read again: nothing is off now.
    await screen.findByText("No channels match your search.");
  });

  it("offers to delete a live channel only once its source no longer lists it", async () => {
    const channels = lineup();
    channels[0]!.live!.present = false;
    serve(channels);
    await openAll();
    await findChannel("Harbour 001");
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    const remove = () => within(bulk).queryByRole("button", { name: "Delete" });
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 001" }));
    expect(remove()).toBeVisible();
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 002" }));
    expect(remove()).toBeNull();
    expect(within(bulk).getByRole("button", { name: "Disable" })).toBeVisible();
  });

  it("deletes every channel a filter keeps by that filter, only at the count it was asked about", async () => {
    serve(scheduledOnly());
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    fireEvent.click(screen.getByRole("combobox", { name: "Source" }));
    fireEvent.click(await screen.findByRole("option", { name: "Virtual channels" }));
    await waitFor(() => expect(lastRead()).toMatchObject({ kind: "scheduled", enabled: "false" }));
    await screen.findByText("Showing 1-50 of 60");
    fireEvent.click(screen.getByRole("button", { name: "Select all 60" }));
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    fireEvent.click(within(bulk).getByRole("button", { name: "Delete" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Delete 60 channels?");
    expect(page.writes).toHaveLength(0);

    // One went meanwhile: nothing is deleted, and the question has the new count.
    page.server.lineup.splice(
      page.server.lineup.findIndex((channel) => !channel.enabled),
      1,
    );
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(dialog).toHaveTextContent(/nothing was updated/));
    expect(dialog).toHaveTextContent("Delete 59 channels?");
    expect(page.server.lineup).toHaveLength(129);

    page.deleteFails = 9;
    await waitFor(() =>
      expect(within(dialog).getByRole("button", { name: "Delete" })).toBeEnabled(),
    );
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
    expect(
      await screen.findByText(/Deleted 50 of 59 channels before stopping/, undefined, PAGE_WAIT),
    ).toBeVisible();
    expect(toast.success).not.toHaveBeenCalled();
    expect(page.writes.map((write) => write.body)).toEqual([
      { filter: { enabled: false, kind: "scheduled" }, expected_matched: 60 },
      { filter: { enabled: false, kind: "scheduled" }, expected_matched: 59 },
    ]);
    // What is left is still chosen, to be sent again.
    expect(await within(bulk).findByText("9 selected", undefined, PAGE_WAIT)).toBeVisible();
  });

  it("keeps channels chosen on one page while another is shown, and edits them by id", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 002");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 002" }));
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await findChannel("Harbour 052");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 052" }));

    const bulk = screen.getByRole("group", { name: "Selected channels" });
    expect(within(bulk).getByText("2 selected")).toBeVisible();
    expect(within(bulk).getByText("1 on another page")).toBeVisible();
    fireEvent.click(within(bulk).getByRole("button", { name: "Disable" }));

    await waitFor(() => expect(page.writes).toHaveLength(1));
    expect(page.writes[0]).toEqual({
      op: BULK,
      body: {
        items: [
          { id: "live-2", etag: '"l2"', enabled: false },
          { id: "live-52", etag: '"l52"', enabled: false },
        ],
      },
    });
  });

  it("says what a switch of a whole filter did not do, and does not call it done", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    await screen.findByText("Showing 1-50 of 60");
    fireEvent.click(screen.getByRole("button", { name: "Select all 60" }));
    page.switchFails = [
      { kind: "live", source_id: "src-1", count: 25, reason: "source_gone" },
      { kind: "scheduled", count: 2, reason: "changed_meanwhile" },
    ];
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    fireEvent.click(within(bulk).getByRole("button", { name: "Enable" }));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Enabled 33 channels");
    expect(alert).toHaveTextContent(
      "25 channels in Made-up list could not be updated. The source no longer exists.",
    );
    expect(alert).toHaveTextContent(
      "2 channels could not be updated. Modified by another edit. Try again.",
    );
    // No success is announced, and what is left stays selected for another try.
    expect(vi.mocked(toast.success)).not.toHaveBeenCalled();
    await waitFor(() => expect(within(bulk).getByText("27 selected")).toBeVisible());
  });

  it("edits a channel chosen on another page with the validator it has now, not the one it was listed with", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 002");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 002" }));
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await findChannel("Harbour 052");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 052" }));
    // Someone renames the first one meanwhile: it has another validator, and is still on.
    page.server.lineup[1] = { ...page.server.lineup[1]!, name: "New name", etag: '"l2-renamed"' };

    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    await waitFor(() => expect(page.writes).toHaveLength(1));
    // Only the row that is not on this page is read again.
    expect(page.server.reads.filter((read) => read.ids).map((read) => read.ids)).toEqual([
      ["live-2"],
    ]);
    expect(page.writes[0]!.body).toEqual({
      items: [
        { id: "live-2", etag: '"l2-renamed"', enabled: false },
        { id: "live-52", etag: '"l52"', enabled: false },
      ],
    });
  });

  it("offers Select all only for the list on screen: not while a search is still being typed", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Select all 130" }));
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    expect(within(bulk).getByText("130 selected")).toBeVisible();

    // A search is typed and Turn off pressed before the list has followed it:
    // the whole lineup was chosen, the screen says "meadow".
    fireEvent.change(screen.getByLabelText("Search channels"), { target: { value: "meadow" } });
    expect(within(bulk).queryByRole("button", { name: "Disable" })).toBeNull();
    expect(within(bulk).queryByRole("button", { name: /^Select all/ })).toBeNull();
    // When the list has followed, nothing is chosen any more, and all of the search can be.
    await findChannel("Meadow 1");
    expect(within(bulk).queryByText(/selected/)).toBeNull();
    expect(page.writes).toHaveLength(0);
  });

  it("offers Select all of a search with its own count, and sends that count", async () => {
    // More matches than a page: the count offered is the search's, and the switch carries it.
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.change(screen.getByLabelText("Search channels"), { target: { value: "harbour" } });
    // One of the search's channels is watched, and one the search does not hold.
    page.watchedNow = ["live-3", "sched-1"];
    fireEvent.click(await screen.findByRole("button", { name: "Select all 120" }, PAGE_WAIT));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    // Asked first: how many that is, and who of them is cut off.
    const confirm = await screen.findByRole("alertdialog", { name: "Disable 120 channels?" });
    await within(confirm).findByText(/1 active viewer will be disconnected/);
    expect(page.writes).toHaveLength(0);
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));
    await waitFor(() => expect(page.writes).toHaveLength(1));
    expect(page.writes[0]!.body).toEqual({
      enabled: false,
      filter: { q: "harbour" },
      expected_matched: 120,
    });
  });

  it("moves nothing when the channels chosen whole are gone meanwhile", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Select all 130" }));
    page.server.lineup.splice(0);
    fireEvent.click(screen.getByRole("button", { name: /^Move 130 channels/ }));
    expect(await screen.findByText("No channels remaining to update.")).toBeVisible();
    expect(screen.queryByRole("group", { name: /^Moving/ })).toBeNull();
  });

  it("asks before every channel of a short lineup is turned off, however it was selected", async () => {
    // One page: there is no "Select all 13" to choose, only the box above the rows.
    serve(lineup().filter((_, index) => index < 8 || index >= 125));
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all shown" }));
    fireEvent.click(await screen.findByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Disable 13 channels?" });
    expect(page.writes).toHaveLength(0);
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));
    await waitFor(() => expect(page.writes).toHaveLength(1));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("asks before a picked channel someone is watching is turned off, and not for one nobody is", async () => {
    serve();
    page.watchedNow = ["live-2"];
    await openAll();
    await findChannel("Harbour 002");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 002" }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Disable 1 channel?" });
    await within(confirm).findByText(/1 active viewer will be disconnected/);
    expect(page.writes).toHaveLength(0);
    fireEvent.click(within(confirm).getByRole("button", { name: "Cancel" }));
    fireEvent.click(screen.getByRole("button", { name: "Clear" }));

    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 004" }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    await waitFor(() => expect(page.writes).toHaveLength(1));
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("says that another switch is running, not that the list changed", async () => {
    serve();
    page.refusesSwitch = v2Problem(409, "conflict", "Another switch is running.", {
      errors: [{ code: "switch_running", location: "body", detail: "" }],
    });
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(await screen.findByRole("button", { name: "Select all 130" }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Disable 130 channels?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));
    expect(await within(confirm).findByRole("alert")).toHaveTextContent(
      /Another bulk update is already in progress/,
    );
  });

  it("asks again with the new count when the list is no longer the one shown", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Select all 130" }));
    // Meanwhile a channel is added: the lineup is 131 long, the page says 130.
    page.server.lineup.push(tvChannel({ id: "late", name: "Late arrival", number: "999" }));
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: "Disable" }));

    await waitFor(() => expect(page.writes).toHaveLength(1));
    expect(page.writes[0]!.body).toEqual({ enabled: false, all: true, expected_matched: 130 });
    expect(await within(confirm).findByRole("alert")).toHaveTextContent(/The channel list changed/);
    expect(vi.mocked(toast.success)).not.toHaveBeenCalled();
    // The count is read again and shown; nothing more is sent until that is confirmed.
    await within(confirm).findByText("Disable 131 channels?");
    expect(page.writes).toHaveLength(1);
    const again = within(confirm).getByRole("button", { name: "Disable" });
    await waitFor(() => expect(again).toBeEnabled());
    fireEvent.click(again);
    await waitFor(() => expect(page.writes).toHaveLength(2));
    expect(page.writes[1]!.body).toEqual({ enabled: false, all: true, expected_matched: 131 });
  });

  it("marks what cannot be chosen as such, and a page chosen in part as that", async () => {
    // One channel more than one edit carries.
    serve([
      ...lineup(),
      ...Array.from({ length: 71 }, (_, i) =>
        tvChannel({ id: `extra-${i}`, name: `Quarry ${i}`, number: String(2000 + i) }),
      ),
    ]);
    await openAll();
    await findChannel("Harbour 001");
    const bulk = within(screen.getByRole("group", { name: "Selected channels" }));
    const pager = within(screen.getByRole("navigation", { name: "Pagination" }));
    const all = () => bulk.getByRole<HTMLInputElement>("checkbox", { name: "Select all shown" });
    expect(all().indeterminate).toBe(false);
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 001" }));
    // Some of the page, not all: the box is mixed, not ticked.
    expect(all().indeterminate).toBe(true);
    expect(all().checked).toBe(false);
    // Four pages are chosen whole: 200 channels, all that one edit carries.
    for (let page = 1; page <= 4; page++) {
      fireEvent.click(all());
      fireEvent.click(pager.getByRole("button", { name: "Next page" }));
      await pager.findByText(new RegExp(`^${page + 1} / `), {}, PAGE_WAIT);
      expect(screen.getByRole("table")).toHaveAttribute("aria-busy", "false");
    }
    expect(screen.getByText("200 selected")).toBeVisible();
    expect(screen.getByText("You can update up to 200 channels at once.")).toBeVisible();
    // On the fifth page nothing more can be ticked, and each box says so itself.
    const box = screen.getByRole<HTMLInputElement>("checkbox", { name: "Select Quarry 70" });
    expect(box.disabled).toBe(true);
    fireEvent.click(box);
    expect(screen.getByText("200 selected")).toBeVisible();
  });

  it("does not bring a whole selection back when its filter is come back to", async () => {
    serve();
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    await screen.findByText("Showing 1-50 of 60");
    fireEvent.click(screen.getByRole("button", { name: "Select all 60" }));
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    expect(within(bulk).getByText("60 selected")).toBeVisible();
    // Away to another filter: the selection is gone, as it looks.
    fireEvent.click(screen.getByRole("button", { name: "Enabled" }));
    await waitFor(() => expect(within(bulk).queryByText("60 selected")).toBeNull());
    // And back: it has not returned behind the admin's back.
    fireEvent.click(screen.getByRole("button", { name: "Disabled" }));
    await screen.findByText("Showing 1-50 of 60");
    expect(within(bulk).queryByText(/selected/)).toBeNull();
    expect(within(bulk).queryByRole("button", { name: "Enable" })).toBeNull();
  });

  it("keeps the selected version when deleting a channel from another page", async () => {
    serve(scheduledOnly());
    await openAll();
    await findChannel("Harbour 001");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 001" }));
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await findChannel("Harbour 052");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 052" }));
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    expect(within(bulk).getByText("2 selected")).toBeVisible();
    // A change since selection must stop deletion, even after we page away.
    page.server.lineup[0] = { ...page.server.lineup[0]!, name: "Other channel", etag: '"changed"' };
    fireEvent.click(within(bulk).getByRole("button", { name: "Delete" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Delete 2 channels");
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
    // Refused, and the channel named and let go: pressing Delete again would be refused again.
    await waitFor(() =>
      expect(dialog).toHaveTextContent(
        /No channels were deleted.*Harbour 001 was modified elsewhere/,
      ),
    );
    expect(page.server.lineup).toHaveLength(130);
    expect(dialog).toHaveTextContent("Delete 1 channel?");
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(page.server.lineup).toHaveLength(129));
    expect(page.server.lineup[0]!.id).toBe("live-1");
  });

  it("offers no Select all above a list with nothing in it", async () => {
    serve();
    // A count the rows contradict: the server says sixty, and lists none.
    page.staleCount = 60;
    await openAll();
    fireEvent.click(await screen.findByRole("button", { name: "Disabled" }));
    fireEvent.change(screen.getByLabelText("Search channels"), { target: { value: "zzz" } });
    await screen.findByText("No channels match your search.", {}, PAGE_WAIT);
    expect(screen.getByText("60 channels")).toBeVisible();
    expect(screen.queryByRole("button", { name: /^Select all/ })).toBeNull();
  });

  it("lets nothing be chosen or unchosen while an edit of what is chosen is on its way", async () => {
    serve();
    let release = () => {};
    page.heldWrite = new Promise<void>((done) => {
      release = done;
    });
    await openAll();
    await findChannel("Harbour 002");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Harbour 002" }));
    const bulk = screen.getByRole("group", { name: "Selected channels" });
    const controls = () => [
      within(bulk).getByRole("checkbox", { name: "Select all shown" }),
      within(bulk).getByRole("button", { name: "Select all 130" }),
      screen.getByRole("checkbox", { name: "Select Harbour 002" }),
      screen.getByRole("checkbox", { name: "Select Harbour 003" }),
    ];
    for (const control of controls()) expect(control).toBeEnabled();
    fireEvent.click(within(bulk).getByRole("button", { name: "Disable" }));
    await waitFor(() => expect(page.writes).toHaveLength(1));
    // The edit is of the two things chosen when it was sent: neither the
    // selection nor "all 130" can change under it.
    for (const control of controls()) expect(control).toBeDisabled();
    await act(async () => {
      release();
      await page.heldWrite;
    });
    await waitFor(() =>
      expect(screen.getByRole("checkbox", { name: "Select Harbour 003" })).toBeEnabled(),
    );
    expect(within(bulk).getByRole("checkbox", { name: "Select all shown" })).toBeEnabled();
  });

  it("shows what the last switch of a whole list did, from the activity log", async () => {
    serve();
    page.lastSwitch = {
      id: "9",
      action: "tv_channel.switched",
      target_type: "tv_channel",
      target_id: "filter",
      timestamp: "2026-12-09T20:15:00Z",
      changes: [
        { field: "enabled", after: "true" },
        { field: "matched", after: "60" },
        { field: "changed", after: "33" },
        { field: "failed", after: "27" },
        { field: "unbuilt", after: "0" },
      ],
    };
    await openAll();
    await findChannel("Harbour 001");
    expect(
      await screen.findByText(/Last bulk enable \(.*\): 33 enabled, 27 failed\./),
    ).toBeVisible();
  });
});
