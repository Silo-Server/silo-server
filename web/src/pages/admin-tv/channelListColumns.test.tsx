// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvChannel } from "@/api/v2/adminTv";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { cellIn, channelRow, channelRows, tvChannel, tvCollection } from "./adminTv.test-support";
import { ChannelRow, ChannelTable } from "./ChannelListRow";

beforeEach(stubRadixDom);
afterEach(cleanup);

const collections = ["Kids", "News", "Film", "Sport", "Music"].map((name, i) =>
  tvCollection({ id: `c${i}`, name }),
);

const scheduled = (over: Partial<AdminTvChannel> = {}) =>
  tvChannel({
    id: "s1",
    name: "Movie Night",
    number: "12",
    schedule_rule: { match: "all" } as never,
    schedule: {
      built_at: "2026-12-11T06:00:00Z",
      candidate_count: 40,
      horizon_at: "2026-12-18T06:00:00Z",
    },
    ...over,
  });
const live = (over: Partial<AdminTvChannel> = {}) =>
  tvChannel({
    id: "l1",
    name: "World News",
    number: "40",
    mode: "live",
    live: {
      source: { id: "src-1", name: "Made-up list", enabled: true, number_mode: "source" },
      present: true,
      source_name: "News",
      source_number: "7",
      name_overridden: false,
      number_overridden: false,
    },
    ...over,
  });

function show(
  channels: AdminTvChannel[],
  {
    busy = false,
    onDuplicate = () => {},
    onNumber = () => {},
    onSelect = (_on: boolean, _range: boolean) => {},
  } = {},
) {
  render(
    <MemoryRouter>
      <ChannelTable busy={busy}>
        {channels.map((channel) => (
          <ChannelRow
            key={channel.id}
            channel={channel}
            collections={collections}
            selected={false}
            selectable
            onSelect={onSelect}
            onDuplicate={onDuplicate}
            onNumber={onNumber}
            busy={busy}
          />
        ))}
      </ChannelTable>
    </MemoryRouter>,
  );
}

const hrefs = (cell: HTMLElement) =>
  within(cell)
    .queryAllByRole("link")
    .map((link) => link.getAttribute("href"));

describe("the admin channel list's columns", () => {
  it("names every column in a header, and gives every row one cell a column", () => {
    show([scheduled(), live()]);
    expect(screen.getByRole("table", { name: "Channels" })).toHaveAttribute("aria-busy", "false");
    expect(screen.getAllByRole("columnheader").map((header) => header.textContent)).toEqual([
      "Select",
      "No.Number",
      "Channel",
      "Type",
      "Collections",
      "Now playing",
      "Status",
      "Actions",
    ]);
    // "No." is shown; screen readers hear the word.
    expect(screen.getByRole("columnheader", { name: "Number" })).toBeVisible();
    expect(channelRows()).toHaveLength(2);
    for (const row of channelRows()) expect(within(row).getAllByRole("cell")).toHaveLength(8);
    // The logo is in the Channel cell, not a column of its own.
    expect(cellIn(channelRow("Movie Night"), "Channel")).toHaveTextContent(/^MN/);
    expect(cellIn(channelRow("Movie Night"), "Number")).toHaveTextContent("12");
    expect(screen.getByRole("checkbox", { name: "Select World News" })).toBeVisible();
  });

  it("says each channel's type in words: live with its source, scheduled by how far it reaches", () => {
    show([scheduled(), live()]);
    const liveType = cellIn(channelRow("World News"), "Type");
    expect(liveType).toHaveTextContent("Live · Made-up list");
    // The group the source puts it in is under it; without one there is no empty line.
    expect(liveType.children).toHaveLength(1);
    // The source name is isolated; the separator is outside it, so its direction cannot move it.
    expect(liveType.querySelector("bdi")).toHaveTextContent(/^Made-up list$/);
    const scheduledType = cellIn(channelRow("Movie Night"), "Type");
    expect(scheduledType.textContent).toMatch(/^Scheduled until [^·]*$/);
    expect(scheduledType).toHaveAttribute(
      "title",
      expect.stringMatching(/^Virtual · 40 files matched/),
    );
  });

  it("names the group of a live channel under its source", () => {
    const channel = live();
    show([{ ...channel, live: { ...channel.live!, source_group: "US | News" } }]);
    const type = cellIn(channelRow("World News"), "Type");
    expect(type.lastElementChild).toHaveTextContent(/^US \| News$/);
    expect(type).toHaveAttribute("title", "Live · Made-up list · US | News");
  });

  it("says a channel with no rule has nothing chosen, and one not built has no schedule yet", () => {
    show([
      scheduled({ id: "a", name: "Alpha", schedule_rule: undefined, schedule: {} }),
      scheduled({ id: "b", name: "Bravo", schedule: {} }),
    ]);
    expect(cellIn(channelRow("Alpha"), "Type")).toHaveTextContent(
      "Virtual · No schedule configured",
    );
    expect(cellIn(channelRow("Bravo"), "Type")).toHaveTextContent(
      "Virtual · Schedule not built yet",
    );
  });

  it("shows a dash for a channel with no number, and the whole of a long one on hover", () => {
    show([live({ number: undefined }), scheduled({ number: "1234567890.12345" })]);
    const none = cellIn(channelRow("World News"), "Number");
    expect(none).toHaveTextContent("—");
    expect(none).not.toHaveAttribute("title");
    expect(cellIn(channelRow("Movie Night"), "Number")).toHaveAttribute(
      "title",
      "1234567890.12345",
    );
  });

  it("marks a channel in no collection with a quiet dash, said in words", () => {
    show([live()]);
    const cell = cellIn(channelRow("World News"), "Collections");
    expect(within(cell).getByText("No collections")).toHaveClass("sr-only");
    expect(hrefs(cell)).toEqual([]);
  });

  it("names up to three collections as links, with no count when there are three", () => {
    show([scheduled({ collection_ids: ["c0", "c1", "c9"] })]);
    const cell = cellIn(channelRow("Movie Night"), "Collections");
    expect(
      within(cell)
        .getAllByRole("link")
        .map((link) => link.textContent),
    ).toEqual([
      "Kids",
      "News",
      // A collection this page does not know is named by its id.
      "Collection c9",
    ]);
    expect(hrefs(cell)).toEqual([
      "/admin/live/collections/c0",
      "/admin/live/collections/c1",
      "/admin/live/collections/c9",
    ]);
    expect(within(cell).queryByRole("button")).toBeNull();
  });

  it("counts the fourth collection on, and lists it as a link that opens and closes", async () => {
    show([scheduled({ collection_ids: ["c0", "c1", "c2", "c3"] })]);
    const cell = cellIn(channelRow("Movie Night"), "Collections");
    expect(within(cell).getAllByRole("link")).toHaveLength(3);
    const more = within(cell).getByRole("button", { name: "1 more collection" });
    expect(more).toHaveTextContent("+1");
    fireEvent.click(more);
    const list = await screen.findByRole("dialog", { name: "1 more collection" });
    expect(within(list).getByRole("link", { name: "Sport" })).toHaveAttribute(
      "href",
      "/admin/live/collections/c3",
    );
    fireEvent.keyDown(list, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("counts the rest in the plural", () => {
    show([scheduled({ collection_ids: ["c0", "c1", "c2", "c3", "c4"] })]);
    const cell = cellIn(channelRow("Movie Night"), "Collections");
    expect(within(cell).getByRole("button", { name: "2 more collections" })).toHaveTextContent(
      "+2",
    );
  });

  it("keeps Edit last in its column, after the menu that duplicates or on its own", async () => {
    const onDuplicate = vi.fn();
    const onNumber = vi.fn();
    show([scheduled(), live()], { onDuplicate, onNumber });
    const built = cellIn(channelRow("Movie Night"), "Actions");
    const fromSource = cellIn(channelRow("World News"), "Actions");
    expect(built.lastElementChild).toHaveAccessibleName("Edit Movie Night");
    expect(built.lastElementChild).toHaveAttribute("href", "/admin/live/channels/s1");
    const user = userEvent.setup();
    await user.click(within(built).getByRole("button", { name: "More actions for Movie Night" }));
    expect(screen.getByRole("menuitem", { name: "Channel settings" })).toHaveAttribute(
      "href",
      "/admin/live/channels/s1",
    );
    await user.click(await screen.findByRole("menuitem", { name: "Duplicate" }));
    expect(onDuplicate).toHaveBeenCalledTimes(1);
    // A live channel plays its source: it is renumbered, never copied.
    await user.click(
      within(fromSource).getByRole("button", { name: "More actions for World News" }),
    );
    expect(await screen.findByRole("menuitem", { name: "Move…" })).toBeVisible();
    expect(screen.queryByRole("menuitem", { name: "Duplicate" })).toBeNull();
    await user.click(screen.getByRole("menuitem", { name: "Move…" }));
    expect(onNumber).toHaveBeenCalledTimes(1);
    expect(fromSource.lastElementChild).toHaveAccessibleName("Edit World News");
  });

  it("ticks a channel by a press anywhere on its row, but on what does something of its own", async () => {
    const onSelect = vi.fn();
    show([scheduled({ collection_ids: ["c0"] })], { onSelect });
    const row = channelRow("Movie Night");
    fireEvent.click(within(row).getByText("Movie Night"));
    fireEvent.click(cellIn(row, "Type"), { shiftKey: true });
    // Shift takes the rows from the last one ticked, as on the box itself.
    expect(onSelect.mock.calls).toEqual([
      [true, false],
      [true, true],
    ]);
    // Its collection, its end and the menu there.
    fireEvent.click(within(row).getByRole("link", { name: "Kids" }));
    fireEvent.click(cellIn(row, "Actions"));
    const user = userEvent.setup();
    await user.click(within(row).getByRole("button", { name: "More actions for Movie Night" }));
    await user.click(await screen.findByRole("menuitem", { name: "Duplicate" }));
    expect(onSelect).toHaveBeenCalledTimes(2);
    // The box is ticked once by a press on it, not again by its row.
    fireEvent.click(within(row).getByRole("checkbox"));
    expect(onSelect).toHaveBeenCalledTimes(3);
  });

  it("says when the rows are not yet the ones asked for, and starts no duplicate then", () => {
    show([scheduled()], { busy: true });
    expect(screen.getByRole("table", { name: "Channels" })).toHaveAttribute("aria-busy", "true");
    expect(screen.getByRole("button", { name: "More actions for Movie Night" })).toBeDisabled();
  });
});
