import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { applyTVFrame } from "@/hooks/queries/tv";
import type { TVOnNowItem } from "@/api/v2/tv";
import {
  card,
  channel,
  cleanupLiveTVHarness,
  inUse,
  lineup,
  renderLiveTV,
  resetLiveTVHarness,
  server,
} from "./LiveTV.test-support";
import { useSidebarImmersionAsked } from "@/lib/sidebarImmersion";
import {
  readGuideFilter,
  readGuideGroup,
  rememberGuideFilter,
  rememberGuideGroup,
  rememberGuideView,
} from "@/lib/tv/guideView";
import LiveTV from "./LiveTV";

vi.mock("sonner", async () => (await import("./LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./LiveTV.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("./LiveTV.test-support")).tvTimeZoneMock(),
);
vi.mock("@/components/tv/CollectionsDialog", async () =>
  (await import("./LiveTV.test-support")).collectionsDialogMock(),
);
vi.mock("@/components/tv/TimeZoneDialog", async () =>
  (await import("./LiveTV.test-support")).timeZoneDialogMock(),
);
vi.mock("@tanstack/react-virtual", async () =>
  (await import("./LiveTV.test-support")).virtualMock(),
);

const renderPage = (entry?: string) => renderLiveTV(<LiveTV />, entry);
/** The page is taken down as on leaving it; what the browser keeps for the profile stays. */
const cleanupLiveTVHarnessKeepingMemory = () => cleanup();
type Asked = { group?: string; collection_id?: string; favorites_only?: boolean; cursor?: string };
const onNowAsked = () => server.onNowQueries as Asked[];
const guideAsked = () => server.guideQueries as (Asked & { channel_id?: string })[];
const chips = () => within(screen.getByRole("group", { name: "Channels shown" }));
const viewButton = (name: string) =>
  within(screen.getByRole("group", { name: "View" })).getByRole("button", { name });

/** The harness's three channels: the first two in "Harbor", the third in "Meadow". */
function grouped(): TVOnNowItem[] {
  return lineup().map((item, index) => ({
    ...item,
    channel: { ...item.channel, group: index < 2 ? "Harbor" : "Meadow" },
  }));
}
const TWO = [
  { name: "Harbor", channel_count: 2 },
  { name: "Meadow", channel_count: 1 },
];
/** The one control for collections and groups, while nothing in it is in use. */
const control = () => screen.getByRole("button", { name: "Collections and groups" });
/** Opens the picker beside the chips row and picks by typing a name. */
async function pick(typed: string) {
  const opener = await waitFor(() => {
    const found = document.querySelector<HTMLElement>("[data-groups-control]");
    if (!found) throw new Error("no control for collections and groups");
    return found;
  });
  fireEvent.click(opener);
  const box = await screen.findByRole("combobox", { name: "Find a collection or group" });
  fireEvent.change(box, { target: { value: typed } });
  fireEvent.keyDown(box, { key: "Enter" });
}

beforeEach(() => {
  resetLiveTVHarness();
  server.onNow = [grouped()];
  server.groups = TWO;
});
afterEach(cleanupLiveTVHarness);

describe("groups on the Live page", () => {
  it("offers no control to a profile whose channels are in no collection and no group", async () => {
    server.groups = [];
    server.collections = [];
    renderPage();
    await card("The Glass Horizon");
    expect(server.groupReads).toBeGreaterThan(0);
    expect(screen.queryByRole("button", { name: /^Collections and groups/ })).toBeNull();
    expect(screen.queryByTestId("group-chip")).toBeNull();
  });

  it("offers the control for collections alone, when the lineup has no group", async () => {
    server.groups = [];
    renderPage();
    await card("The Glass Horizon");
    fireEvent.click(await screen.findByRole("button", { name: "Collections" }));
    const list = await screen.findByRole("listbox", { name: "Collections" });
    expect(
      within(list)
        .getAllByRole("option")
        .map((option) => option.textContent),
    ).toEqual(["All channels", "Movies11 channel"]);
  });

  it("lists the collections, then the groups, with their counts in one picker, and shows the one picked as a chip that can be taken off", async () => {
    renderPage();
    await card("The Glass Horizon");
    // One control for both, beside the strip of chips, not in it, so it is in
    // reach however far the strip is scrolled; no collection has a chip of its own.
    expect(chips().queryByRole("button", { name: /^Movies/ })).toBeNull();
    expect(chips().queryByRole("button", { name: /^Collections and groups/ })).toBeNull();

    fireEvent.click(control());
    const list = await screen.findByRole("listbox", { name: "Collections and groups" });
    expect(
      within(list)
        .getAllByRole("option")
        .map((option) => option.textContent),
      // The figures seen, then the words read out in their place.
    ).toEqual(["All channels", "Movies11 channel", "Harbor22 channels", "Meadow11 channel"]);
    // Each kind under its heading, which is not an option.
    expect(within(list).getByText("Collections")).not.toHaveAttribute("role", "option");
    expect(within(list).getByText("Groups")).not.toHaveAttribute("role", "option");
    expect(within(list).getByRole("option", { name: /All channels/ })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    fireEvent.click(within(list).getByRole("option", { name: /Meadow/ }));

    // The dialog closes; the channels are that group's, read by the server's filter from the first page.
    await waitFor(() =>
      expect(screen.queryByRole("listbox", { name: "Collections and groups" })).toBeNull(),
    );
    await waitFor(() => expect(onNowAsked().at(-1)).toMatchObject({ group: "Meadow" }));
    expect(onNowAsked().at(-1)!.cursor).toBeUndefined();
    const chip = within(await screen.findByTestId("group-chip"));
    expect(chip.getByRole("button", { name: "Meadow" })).toBeInTheDocument();
    await waitFor(() =>
      expect(screen.queryByRole("article", { name: "The Glass Horizon" })).toBeNull(),
    );

    fireEvent.click(chip.getByRole("button", { name: "Stop showing only Meadow" }));
    await waitFor(() => expect(screen.queryByTestId("group-chip")).toBeNull());
    // Every channel again.
    await card("The Glass Horizon");
  });

  it("picks a collection or a group, never the two, and narrows the favorites to the group", async () => {
    renderPage();
    await card("The Glass Horizon");
    // What is shown: "Harbor" holds two channels, the collection one of them.
    const shown = () => screen.queryAllByRole("article").length;
    await pick("harb");
    await waitFor(() => expect(inUse()).toBe("Harbor"));
    await waitFor(() => expect(shown()).toBe(2));
    // The collection takes the group's place.
    await pick("movies");
    await waitFor(() => expect(onNowAsked().at(-1)).toMatchObject({ collection_id: "col-1" }));
    expect(onNowAsked().at(-1)!.group).toBeUndefined();
    expect(inUse()).toBe("Movies");
    await waitFor(() => expect(shown()).toBe(1));
    // And the group the collection's (its channels were read already).
    await pick("harb");
    await waitFor(() => expect(inUse()).toBe("Harbor"));
    await waitFor(() => expect(shown()).toBe(2));
    // Favorites stand beside the control: they narrow to the group.
    fireEvent.click(chips().getByRole("button", { name: /^Favorites/ }));
    await waitFor(() =>
      expect(onNowAsked().at(-1)).toMatchObject({ group: "Harbor", favorites_only: true }),
    );
    expect(inUse()).toBe("Harbor");
  });

  it("takes the collection in use off by its cross", async () => {
    renderPage();
    await card("The Glass Horizon");
    await pick("movies");
    await waitFor(() => expect(inUse()).toBe("Movies"));
    fireEvent.click(
      within(screen.getByTestId("group-chip")).getByRole("button", {
        name: "Stop showing only Movies",
      }),
    );
    await waitFor(() => expect(inUse()).toBeNull());
    // Every channel again.
    await waitFor(() => expect(screen.queryAllByRole("article")).toHaveLength(3));
    expect(chips().getByRole("button", { name: /^All/ })).toHaveAttribute("aria-pressed", "true");
  });

  it("takes the collection in use off by All channels in the picker", async () => {
    renderPage();
    await card("The Glass Horizon");
    await pick("movies");
    await waitFor(() => expect(inUse()).toBe("Movies"));
    fireEvent.click(
      within(screen.getByTestId("group-chip")).getByRole("button", { name: "Movies" }),
    );
    const list = await screen.findByRole("listbox", { name: "Collections and groups" });
    fireEvent.click(within(list).getByRole("option", { name: /All channels/ }));
    await waitFor(() => expect(inUse()).toBeNull());
    await waitFor(() => expect(screen.queryAllByRole("article")).toHaveLength(3));
    expect(chips().getByRole("button", { name: /^All/ })).toHaveAttribute("aria-pressed", "true");
  });

  it("reads an address that names a collection and a group as the group alone", async () => {
    // Before the one control a group narrowed the collection: the group is
    // the narrower of the two, and the chip showed it.
    renderPage("/live?collection=col-1&group=Harbor");
    await waitFor(() => expect(inUse()).toBe("Harbor"));
    await waitFor(() => expect(onNowAsked().at(-1)).toMatchObject({ group: "Harbor" }));
    expect(onNowAsked().some((asked) => asked.collection_id !== undefined)).toBe(false);
    expect(screen.queryByRole("button", { name: "Hide collection" })).toBeNull();
  });

  it("comes back on the group alone when it was left on a collection and a group", async () => {
    rememberGuideFilter("profile-1", { collection: "col-1" });
    rememberGuideGroup("profile-1", "Harbor");
    renderPage();
    await waitFor(() => expect(inUse()).toBe("Harbor"));
    expect(onNowAsked().some((asked) => asked.collection_id !== undefined)).toBe(false);
    // The collection is let go for next time too.
    await waitFor(() => expect(readGuideFilter("profile-1")).toBeNull());
    expect(readGuideGroup("profile-1")).toBe("Harbor");
  });

  it("does not put back a collection whose hiding failed once a group was picked meanwhile", async () => {
    let fail: (error: Error) => void = () => {};
    server.setHidden.mockImplementationOnce(
      () => new Promise((_, reject) => void (fail = reject)) as never,
    );
    renderPage();
    await card("The Glass Horizon");
    await pick("movies");
    await waitFor(() => expect(inUse()).toBe("Movies"));
    fireEvent.click(await screen.findByRole("button", { name: "Hide collection" }));
    await pick("harb");
    await waitFor(() => expect(inUse()).toBe("Harbor"));
    await act(async () => fail(new Error("down")));
    await waitFor(() => expect(server.toastError).toHaveBeenCalled());
    expect(inUse()).toBe("Harbor");
    expect(onNowAsked().at(-1)!.collection_id).toBeUndefined();
    expect(readGuideFilter("profile-1")).toBeNull();
  });

  it("comes back on the group the profile left it on, with no read of every channel first", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    await pick("mead");
    await screen.findByTestId("group-chip");
    first.unmount();

    server.onNowQueries = [];
    renderPage();
    expect(await screen.findByTestId("group-chip")).toHaveTextContent("Meadow");
    await waitFor(() => expect(onNowAsked().length).toBeGreaterThan(0));
    expect(onNowAsked().every((query) => query.group === "Meadow")).toBe(true);
  });

  it("keeps each profile's own group", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    await pick("mead");
    await screen.findByTestId("group-chip");
    first.unmount();

    server.profileId = "profile-2";
    renderPage();
    await card("The Glass Horizon");
    expect(screen.queryByTestId("group-chip")).toBeNull();
  });

  it("takes the group from the address over the one remembered", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    await pick("mead");
    await screen.findByTestId("group-chip");
    first.unmount();

    server.onNowQueries = [];
    renderPage("/live?group=Harbor");
    expect(await screen.findByTestId("group-chip")).toHaveTextContent("Harbor");
    await card("The Glass Horizon");
    expect(onNowAsked().every((query) => query.group === "Harbor")).toBe(true);
  });

  it("says so when the group has no channel left, with the way back to all groups", async () => {
    // The lineup changed since the link was made: no channel is in "Quay" now.
    renderPage("/live?group=Quay");
    expect(await screen.findByText("No channels in this group")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "All groups" }));
    await card("The Glass Horizon");
    expect(screen.queryByTestId("group-chip")).toBeNull();
  });

  it("reads the Full Guide by the group too, and a single channel's rows without it", async () => {
    renderPage("/live?group=Harbor");
    await card("The Glass Horizon");
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(guideAsked().length).toBeGreaterThan(0));
    for (const query of guideAsked()) {
      if (query.channel_id) expect(query.group).toBeUndefined();
      else expect(query.group).toBe("Harbor");
    }
  });

  it("reads the groups again when the lineup changes", async () => {
    renderPage();
    await card("The Glass Horizon");
    await waitFor(() => expect(control()).toBeInTheDocument());
    act(() =>
      applyTVFrame(server.queryClient!, "profile-1", "snapshot", {
        data: { lineup_revision: "rev" },
      }),
    );
    server.groups = [...TWO, { name: "Quay", channel_count: 4 }];
    server.lineupRevision = "rev-2";
    act(() =>
      applyTVFrame(server.queryClient!, "profile-1", "event", {
        event: "tv.guide_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );
    await waitFor(() => expect(server.groupReads).toBeGreaterThan(1));
    fireEvent.click(control());
    const list = await screen.findByRole("listbox", { name: "Collections and groups" });
    expect(await within(list).findByRole("option", { name: /^Quay/ })).toBeInTheDocument();
  });

  /** Leaves the page on a group and comes back to it at /tv, as on a later visit. */
  async function comeBackOn(typed: string) {
    const first = renderPage();
    await card("The Glass Horizon");
    await pick(typed);
    await screen.findByTestId("group-chip");
    first.unmount();
    renderPage();
    return within(await screen.findByTestId("group-chip"));
  }

  it("takes a remembered group off by its cross, and it stays off", async () => {
    const chip = await comeBackOn("mead");
    fireEvent.click(chip.getByRole("button", { name: "Stop showing only Meadow" }));
    await waitFor(() => expect(screen.queryByTestId("group-chip")).toBeNull());
    await card("The Glass Horizon");
    // Not put back a moment later, nor on the next visit.
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByTestId("group-chip")).toBeNull();
    cleanupLiveTVHarnessKeepingMemory();
    renderPage();
    await card("The Glass Horizon");
    expect(screen.queryByTestId("group-chip")).toBeNull();
  });

  it("takes a remembered group off by All channels in the picker, and focus goes to the control", async () => {
    const chip = await comeBackOn("mead");
    fireEvent.click(chip.getByRole("button", { name: "Meadow" }));
    const list = await screen.findByRole("listbox", { name: "Collections and groups" });
    fireEvent.click(within(list).getByRole("option", { name: /All channels/ }));
    await waitFor(() => expect(screen.queryByTestId("group-chip")).toBeNull());
    await card("The Glass Horizon");
    // The chip that opened the dialog is gone: the control in its place has focus.
    await waitFor(() => expect(control()).toHaveFocus());
  });

  it("lets a viewer out of a remembered group that has no channel left", async () => {
    await comeBackOn("mead");
    cleanupLiveTVHarnessKeepingMemory();
    // Since the last visit the lineup changed: nothing is in "Meadow" now.
    server.onNow = [
      grouped().map((item) => ({ ...item, channel: { ...item.channel, group: "Harbor" } })),
    ];
    renderPage();
    expect(await screen.findByText("No channels in this group")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "All groups" }));
    await card("The Glass Horizon");
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByTestId("group-chip")).toBeNull();
    expect(screen.queryByText("No channels in this group")).toBeNull();
  });

  it("shows every channel on All: no collection, no favorites and no group", async () => {
    const chip = await comeBackOn("harb");
    expect(chip.getByRole("button", { name: "Harbor" })).toBeInTheDocument();
    const all = chips().getByRole("button", { name: /^All/ });
    // A group narrows the page, so All is not what is shown.
    expect(all).toHaveAttribute("aria-pressed", "false");
    const favorites = chips().getByRole("button", { name: /^Favorites/ });
    fireEvent.click(favorites);
    await waitFor(() =>
      expect(onNowAsked().at(-1)).toMatchObject({ group: "Harbor", favorites_only: true }),
    );

    fireEvent.click(all);
    await waitFor(() => expect(screen.queryByTestId("group-chip")).toBeNull());
    await waitFor(() => expect(all).toHaveAttribute("aria-pressed", "true"));
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByTestId("group-chip")).toBeNull();
    expect(favorites).toHaveAttribute("aria-pressed", "false");
  });

  it("says no channel is in both when a group that has channels shares none with the favorites", async () => {
    renderPage("/live?group=Harbor&show=favorites");
    // "Harbor" has two channels; none is a favorite.
    expect(await screen.findByText("No channels match")).toBeInTheDocument();
    expect(screen.queryByText("No channels in this group")).toBeNull();
    expect(screen.getByRole("button", { name: "All groups" })).toBeInTheDocument();
  });

  it("opens its dialog with nothing missing for a screen reader", async () => {
    const warned = vi.spyOn(console, "warn").mockImplementation(() => {});
    const errored = vi.spyOn(console, "error").mockImplementation(() => {});
    renderPage();
    await card("The Glass Horizon");
    fireEvent.click(control());
    await screen.findByRole("listbox", { name: "Collections and groups" });
    const said = [...warned.mock.calls, ...errored.mock.calls].flat().join(" ");
    expect(said).not.toMatch(/Description|aria-describedby/);
    warned.mockRestore();
    errored.mockRestore();
  });
});

describe("searching the Live page", () => {
  const searchBox = () => screen.getByRole("searchbox");
  const searches = () => onNowAsked().filter((query) => "q" in query) as (Asked & { q: string })[];
  /** A channel of the lineup past the first block On Now reads: only the server's search reaches it at once. */
  const far = (): TVOnNowItem => ({
    ...lineup()[1]!,
    channel: { ...lineup()[1]!.channel, id: "ch-900", name: "Far Lighthouse", number: "900" },
  });
  /** Sixty channels with nothing on, between the lineup's first ones and the far one. */
  const between = (): TVOnNowItem[] =>
    Array.from({ length: 60 }, (_, index) => ({
      channel: channel(`ch-${500 + index}`, `Quiet ${index}`, String(500 + index)),
      reason: "no_program" as const,
    }));

  it("asks the server for channels after a pause in typing, once for a word typed in one go", async () => {
    renderPage();
    await card("The Glass Horizon");
    for (const typed of ["p", "pr", "pre", "prestige"])
      fireEvent.change(searchBox(), { target: { value: typed } });
    await waitFor(() => expect(searches()).toHaveLength(1));
    expect(searches()[0]).toMatchObject({ q: "prestige" });
    expect(await card("Harbor of Salt")).toBeInTheDocument();
    expect(screen.queryByRole("article", { name: "The Glass Horizon" })).toBeNull();
  });

  it("finds a channel by name wherever in a long lineup it is", async () => {
    server.beyond = [...between(), far()];
    renderPage();
    await card("The Glass Horizon");
    // The channel is past what the page lists: not in the rows held.
    fireEvent.change(searchBox(), { target: { value: "far light" } });
    const found = await screen.findByText("Far Lighthouse");
    expect(found).toBeInTheDocument();
    // The search names the list's own filters too.
    expect(searches().at(-1)).toMatchObject({ q: "far light" });
  });
});

describe("what the Full Guide is tinted by", () => {
  const workspace = () => screen.getByTestId("guide-workspace");

  it("is the viewer's choice from the menu, on the guide at once and on the next visit", async () => {
    const first = renderPage("/live?view=grid");
    await screen.findByTestId("guide-workspace");
    // By type, until the viewer chooses.
    expect(workspace()).toHaveAttribute("data-guide-color", "type");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Color by" }));
    await user.click(await screen.findByRole("menuitemradio", { name: "None" }));
    expect(workspace()).toHaveAttribute("data-guide-color", "none");
    first.unmount();

    renderPage("/live?view=grid");
    await screen.findByTestId("guide-workspace");
    expect(workspace()).toHaveAttribute("data-guide-color", "none");
  });
});

describe("the app sidebar on the Live page", () => {
  function Shell() {
    return <p data-testid="sidebar-room">{String(useSidebarImmersionAsked())}</p>;
  }
  const room = () => screen.getByTestId("sidebar-room").textContent;
  const open = (entry?: string) =>
    renderLiveTV(
      <>
        <Shell />
        <LiveTV />
      </>,
      entry,
    );

  it("keeps the sidebar on On Now, and asks for its room in the Full Guide", async () => {
    const view = open();
    await card("The Glass Horizon");
    expect(room()).toBe("false");
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(room()).toBe("true"));
    // Back on On Now the sidebar is back.
    fireEvent.click(viewButton("On Now"));
    await waitFor(() => expect(room()).toBe("false"));
    // And on leaving the page from the guide.
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(room()).toBe("true"));
    view.rerender(<Shell />);
    expect(room()).toBe("false");
  });

  it("asks as soon as the page opens in the Full Guide, by the address or by what was remembered", async () => {
    const first = open("/live?view=grid");
    await waitFor(() => expect(room()).toBe("true"));
    first.unmount();
    // The profile left the page in the guide: it comes back there, with the room.
    rememberGuideView("profile-1", "grid");
    open();
    await waitFor(() => expect(room()).toBe("true"));
  });
});
