// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  calls,
  GET_SOURCE,
  open,
  page,
  PATCH_SOURCE,
  serve,
  source,
} from "./liveAdmin.test-support";

const tvInvalidated = vi.hoisted(() => vi.fn());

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
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: [{ id: 5, username: "sam" }] }),
}));
vi.mock("@/hooks/queries/admin/tv", async (original) => {
  const real = await original<typeof import("@/hooks/queries/admin/tv")>();
  return {
    ...real,
    useInvalidateAdminTv: () => {
      const invalidate = real.useInvalidateAdminTv();
      return () => {
        tvInvalidated();
        return invalidate();
      };
    },
  };
});

const GROUPS = "GET /api/v2/admin/tv/sources/{source_id}/groups";
const LOOKUP = "POST /api/v2/admin/tv/sources/{source_id}/groups/lookup";

const group = (name: string, channels: number, on: number) => ({
  name,
  channel_count: channels,
  present_count: channels,
  enabled_count: on,
});

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
  vi.mocked(toast.success).mockReset();
  tvInvalidated.mockReset();
});
afterEach(cleanup);

const choose = async (option: string) => {
  fireEvent.click(await screen.findByRole("combobox", { name: "New channels" }));
  fireEvent.click(await screen.findByRole("option", { name: option }));
};

describe("what a source does with new channels", () => {
  it("turns every new channel on", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [PATCH_SOURCE]: () => source({ new_channels: "on", etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    await choose("Add enabled");
    expect(screen.queryByRole("group", { name: "Followed groups" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({ new_channels: "on" });
  });

  it("follows groups, says what saving turns on, and reads the channels again", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [GROUPS]: () => page([group("", 1, 0), group("News", 4, 1), group("Sports", 3, 0)]),
      [LOOKUP]: () => ({ groups: [group("Sports", 3, 0)] }),
      [PATCH_SOURCE]: () =>
        source({ new_channels: "groups", followed_groups: ["Sports"], etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    await choose("Enable in followed groups");
    const list = await screen.findByRole("group", { name: "Followed groups" });
    expect(within(list).getByText("4 channels, 1 enabled")).toBeVisible();
    // The channels in no group are one to follow too, named as such.
    expect(within(list).getAllByRole("checkbox")).toHaveLength(3);
    fireEvent.click(within(list).getByRole("checkbox", { name: "Sports" }));
    expect(await screen.findByText("Saving will enable 3 channels.")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({
      new_channels: "groups",
      followed_groups: ["Sports"],
    });
    await waitFor(() => expect(tvInvalidated).toHaveBeenCalled());
  });

  it("checks only newly followed groups when counting the channels a save will turn on", async () => {
    let sports = 3;
    serve({
      [GET_SOURCE]: () => source(),
      [GROUPS]: ({ query }) => {
        const { cursor, q } = query as { cursor?: string; q?: string };
        if (cursor === "more") return page([group("Sports", sports, 0)]);
        if (q === "news") return page([group("News", 4, 1)]);
        return { items: [group("News", 4, 1)], page: { has_more: true, next_cursor: "more" } };
      },
      [LOOKUP]: () => ({ groups: [group("Sports", sports, 0)] }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    await choose("Enable in followed groups");
    const list = await screen.findByRole("group", { name: "Followed groups" });
    expect(await within(list).findByText("4 channels, 1 enabled")).toBeVisible();
    expect(calls(GROUPS)).toHaveLength(1);
    const pager = screen.getByRole("navigation", { name: "Followed groups" });
    fireEvent.click(within(pager).getByRole("button", { name: "Next page" }));
    expect(await within(list).findByText("3 channels, 0 enabled")).toBeVisible();
    const reads = calls(GROUPS).length;
    // A refresh lists more of the group after the groups were read.
    sports = 2003;
    fireEvent.click(within(list).getByRole("checkbox", { name: "Sports" }));
    await waitFor(() => expect(calls(LOOKUP)[0]?.body).toEqual({ groups: ["Sports"] }));
    expect(calls(GROUPS)).toHaveLength(reads);
    expect(await screen.findByText(/^Saving will enable 2,?003 channels\.$/)).toBeVisible();
    fireEvent.change(screen.getByLabelText("Search groups"), { target: { value: "news" } });
    expect(await within(list).findByText("4 channels, 1 enabled")).toBeVisible();
    expect(calls(GROUPS).at(-1)?.query).toEqual({ limit: 50, q: "news" });
    expect(screen.getByText(/^Saving will enable 2,?003 channels\.$/)).toBeVisible();
  });

  it("says when the groups could not be read, and reads them again", async () => {
    let fail = true;
    serve({
      [GET_SOURCE]: () => source({ new_channels: "groups", followed_groups: ["News"] }),
      [GROUPS]: () => {
        if (fail) throw new Error("groups unavailable");
        return page([group("News", 4, 4)]);
      },
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    const list = await screen.findByRole("group", { name: "Followed groups" });
    expect(await within(list).findByText("Could not load groups.")).toBeVisible();
    expect(within(list).queryByText(/No groups yet/)).toBeNull();
    fail = false;
    fireEvent.click(within(list).getByRole("button", { name: "Retry" }));
    expect(await within(list).findByText("4 channels, 4 enabled")).toBeVisible();
  });

  it("keeps the search while it narrows the list, even when unfollowing leaves fewer groups", async () => {
    serve({
      [GET_SOURCE]: () => source({ new_channels: "groups", followed_groups: ["Events"] }),
      [GROUPS]: () =>
        page(
          ["Kids", "Films", "Music", "Weather", "Local", "Radio", "Travel", "News"].map((name) =>
            group(name, 2, 0),
          ),
        ),
    });
    open("/admin/live/sources/s1");

    const list = await screen.findByRole("group", { name: "Followed groups" });
    await within(list).findByText("Unlisted");
    fireEvent.change(screen.getByLabelText("Search groups"), { target: { value: "eve" } });
    fireEvent.click(within(list).getByRole("checkbox", { name: "Events" }));
    expect(screen.getByLabelText("Search groups")).toHaveValue("eve");
    fireEvent.change(screen.getByLabelText("Search groups"), { target: { value: "" } });
    expect(within(list).getAllByRole("checkbox")).toHaveLength(8);
  });

  it("says a followed group is not listed now when every channel of it has gone at a refresh", async () => {
    serve({
      [GET_SOURCE]: () => source({ new_channels: "groups", followed_groups: ["Events", "News"] }),
      // A refresh marks a group's channels absent; the groups read still counts them.
      [GROUPS]: () => page([{ ...group("Events", 3, 3), present_count: 0 }, group("News", 4, 4)]),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    const list = await screen.findByRole("group", { name: "Followed groups" });
    expect(await within(list).findByText("4 channels, 4 enabled")).toBeVisible();
    const events = within(list).getByRole("checkbox", { name: "Events" }).closest("li")!;
    expect(within(events).getByText("Unlisted")).toBeVisible();
  });

  it("finds a group by name, and keeps a followed group the source no longer lists until it is unfollowed", async () => {
    serve({
      [GET_SOURCE]: () => source({ new_channels: "groups", followed_groups: ["Events", "News"] }),
      [GROUPS]: () =>
        page([
          group("News", 4, 4),
          group("Sports", 3, 0),
          ...["Kids", "Films", "Music", "Weather", "Local", "Radio", "Travel"].map((name) =>
            group(name, 2, 0),
          ),
        ]),
      [PATCH_SOURCE]: () =>
        source({ new_channels: "groups", followed_groups: ["News"], etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    const list = await screen.findByRole("group", { name: "Followed groups" });
    expect(await within(list).findByText("4 channels, 4 enabled")).toBeVisible();
    expect(within(list).getByRole("checkbox", { name: "News" })).toBeChecked();
    const gone = within(list).getByRole("checkbox", { name: "Events" });
    expect(gone).toBeChecked();
    expect(within(list).getByText("Unlisted")).toBeVisible();

    fireEvent.change(screen.getByLabelText("Search groups"), { target: { value: "spo" } });
    expect(
      within(list)
        .getAllByRole("checkbox")
        .map((box) => box.getAttribute("aria-label")),
    ).toEqual(["Sports"]);
    fireEvent.change(screen.getByLabelText("Search groups"), { target: { value: "" } });

    fireEvent.click(within(list).getByRole("checkbox", { name: "Events" }));
    // Unfollowing turns nothing off, so nothing is said about channels.
    expect(screen.queryByText(/Saving will enable/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({ followed_groups: ["News"] });
  });

  it("names the channels in no group, counts them, and follows them as the empty group", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [GROUPS]: () => page([group("", 2, 0), group("News", 4, 1)]),
      [LOOKUP]: () => ({ groups: [group("", 2, 0)] }),
      [PATCH_SOURCE]: () => source({ new_channels: "groups", followed_groups: [""], etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    await choose("Enable in followed groups");
    const list = await screen.findByRole("group", { name: "Followed groups" });
    fireEvent.click(within(list).getByRole("checkbox", { name: "Ungrouped channels" }));
    expect(await screen.findByText("Saving will enable 2 channels.")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({ new_channels: "groups", followed_groups: [""] });
  });

  it("says after the save how many channels it turned on, as the server counted them", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [GROUPS]: () => page([group("Sports", 3, 0)]),
      [LOOKUP]: () => ({ groups: [group("Sports", 3, 0)] }),
      [PATCH_SOURCE]: () =>
        source({ new_channels: "groups", followed_groups: ["Sports"], etag: '"s2"', turned_on: 5 }),
    });
    open("/admin/live/sources/s1");

    await choose("Enable in followed groups");
    const list = await screen.findByRole("group", { name: "Followed groups" });
    fireEvent.click(within(list).getByRole("checkbox", { name: "Sports" }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(toast.success).toHaveBeenCalledWith("Source saved. Enabled 5 channels."),
    );
  });

  it("does not save group choices hidden by leaving the groups setting", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [GROUPS]: () => page([group("Sports", 3, 0)]),
      [LOOKUP]: () => ({ groups: [group("Sports", 3, 0)] }),
      [PATCH_SOURCE]: () => source({ etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    await choose("Enable in followed groups");
    const list = await screen.findByRole("group", { name: "Followed groups" });
    fireEvent.click(within(list).getByRole("checkbox", { name: "Sports" }));
    await choose("Add disabled");
    // Back to what is stored: nothing to save, so no save is offered.
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    await choose("Enable in followed groups");
    const again = await screen.findByRole("group", { name: "Followed groups" });
    expect(within(again).getByRole("checkbox", { name: "Sports" })).not.toBeChecked();
  });

  it("follows at most 500 groups, and says so", async () => {
    const names = Array.from({ length: 501 }, (_, i) => `G${String(i).padStart(3, "0")}`);
    serve({
      [GET_SOURCE]: () => source({ new_channels: "groups", followed_groups: names.slice(0, 500) }),
      [GROUPS]: () => page([group("G000", 1, 1), group("G500", 1, 0)]),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    const list = await screen.findByRole("group", { name: "Followed groups" });
    const last = await within(list).findByRole("checkbox", { name: "G500" });
    expect(last).toBeDisabled();
    expect(
      screen.getByText("You can follow up to 500 groups. Unfollow one to add another."),
    ).toBeVisible();
    fireEvent.click(within(list).getByRole("checkbox", { name: "G000" }));
    expect(within(list).getByRole("checkbox", { name: "G500" })).toBeEnabled();
  });
});
