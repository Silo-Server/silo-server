// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvChannel } from "@/api/v2/adminTv";
import type { AdminTvNumberChange } from "@/api/v2/adminTvNumbers";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { renderTvPage, reply, TEST_AUTHORITY, tvChannel } from "./adminTv.test-support";
import { emptyRead } from "./adminChannelServer.test-support";
import AdminTvChannels from "./AdminTvChannels";
import { byNumber } from "./channelList";
import { ChannelNumbersDialog, type NumberingPlace } from "./ChannelNumbersDialog";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() } }));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({}) }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));

const change = (over: Partial<AdminTvNumberChange>): AdminTvNumberChange => ({
  channel_id: "a",
  name: "Alpha",
  from: "3",
  to: "9",
  placed: true,
  followed_source: true,
  follows_source: false,
  ...over,
});
const LIVE: AdminTvChannel["live"] = {
  source: { id: "s1", name: "Made-up list", enabled: true, number_mode: "source" },
  present: true,
  source_number: "41",
  name_overridden: false,
  number_overridden: false,
};
const CHANGES = [
  change({}),
  change({ channel_id: "b", name: "Bravo", from: "9", to: "10", placed: false }),
];

let sent: Record<string, unknown>[] = [];
/** Changes the server answers with, in place of the usual two. */
let many: AdminTvNumberChange[] | null = null;
let listed: Record<string, unknown>[] = [];
const lists = () => listed;
/** The plan the server has now: a write that names another is refused. */
let plan = "p1";
const asks = () => sent.filter((body) => body.place && !body.plan);
const saves = () => sent.filter((body) => body.plan);

beforeEach(() => {
  stubRadixDom();
  sent = [];
  many = null;
  listed = [];
  plan = "p1";
  vi.mocked(toast.success).mockReset();
  vi.mocked(toast.warning).mockReset();
  vi.mocked(v2).mockImplementation(((
    op: string,
    options: { body?: Record<string, unknown>; query?: Record<string, unknown> },
  ) => {
    if (op === "GET /api/v2/admin/tv/channels") {
      listed.push(options.query ?? {});
      if (options.query?.shares_number && options.query.limit === 1)
        return reply(options, {
          items: [],
          page: { has_more: false },
          counts: { matching: 1, total: 5, enabled: 5, available: 5 },
        });
      return reply(options, {
        items: [
          tvChannel({ id: "a", name: "Alpha", number: "3" }),
          tvChannel({ id: "n", name: "No number", number: undefined }),
          tvChannel({ id: "z", name: "Zulu", number: "40" }),
          tvChannel({ id: "o", name: "Off one", number: "3", enabled: false }),
          tvChannel({ id: "l", name: "Live one", number: "41", live: LIVE }),
        ],
        page: { has_more: false },
        counts: { matching: 5, total: 5, enabled: 4, available: 4 },
      });
    }
    if (op.startsWith("GET ")) return emptyRead(op, options);
    if (op.startsWith("PATCH ") || op.endsWith("/bulk")) return reply(options, { items: [] });
    const body = options.body!;
    sent.push(body);
    if (body.restore) return reply(options, { written: true, changes: [] });
    if (body.plan && body.plan !== plan)
      return Promise.reject(
        v2Problem(409, "conflict", "changed", {
          errors: [{ location: "body.plan", code: "numbers_changed", detail: "changed" }],
        }),
      );
    return reply(options, {
      written: Boolean(body.plan),
      changes: many ?? CHANGES,
      ...(body.plan ? {} : { plan }),
    });
  }) as never);
});
afterEach(cleanup);

function open(place: NumberingPlace = { number: 9 }) {
  const onSaved = vi.fn();
  const onSide = vi.fn();
  renderTvPage(
    <ChannelNumbersDialog
      request={{ ids: ["a"], name: "Alpha" }}
      place={place}
      picking
      onSide={onSide}
      onClose={() => {}}
      onSaved={onSaved}
    />,
  );
  return { onSaved, onSide };
}
const save = () => screen.getByRole("button", { name: "Save numbers" });

describe("numbering channels", () => {
  it("shows every change before it saves exactly that, and undoes it from the toast", async () => {
    const { onSaved } = open();
    expect(save()).toBeDisabled();
    const list = await screen.findByRole("list", { name: "New numbers" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(2);
    expect(within(list).getByText("Also moves")).toBeVisible();
    expect(screen.getByText("1 other channel also gets a new number.")).toBeVisible();
    expect(asks()).toEqual([{ channel_ids: ["a"], place: { number: 9 } }]);
    expect(saves()).toHaveLength(0);

    fireEvent.click(save());
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
    expect(saves()).toEqual([{ channel_ids: ["a"], place: { number: 9 }, plan: "p1" }]);
    const options = vi.mocked(toast.success).mock.calls[0]![1] as unknown as {
      action: { onClick: () => void };
    };
    options.action.onClick();
    await waitFor(() => expect(toast.success).toHaveBeenLastCalledWith("Channel numbers put back"));
    // Each goes back to the number, and to following its source, it had.
    expect(sent).toContainEqual({
      restore: [
        { channel_id: "a", number: "3", from: "9", follows_source: true },
        { channel_id: "b", number: "9", from: "10", follows_source: true },
      ],
    });
  });

  it("saves nothing when the numbers changed meanwhile, and shows them again", async () => {
    const { onSaved } = open({ side: "after", anchor: { id: "z", name: "Zulu" } });
    await screen.findByRole("list", { name: "New numbers" });
    plan = "p2";
    fireEvent.click(save());
    expect(await screen.findByRole("alert")).toHaveTextContent(/Nothing was saved/);
    expect(onSaved).not.toHaveBeenCalled();
    await waitFor(() => expect(save()).toBeEnabled());
    fireEvent.click(save());
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
    expect(saves().map((body) => body.plan)).toEqual(["p1", "p2"]);
    expect(saves()[1]).toMatchObject({ place: { after: "z" } });
  });

  it("asks for no second save when the numbers that changed left nothing to save", async () => {
    open();
    await screen.findByRole("list", { name: "New numbers" });
    plan = "p2";
    many = [];
    fireEvent.click(save());
    expect(await screen.findByText(/already have these numbers/)).toBeVisible();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(save()).toBeDisabled();
  });

  it("shows them beside the channel picked, which they can go to the other side of", async () => {
    const { onSide } = open({ side: "after", anchor: { id: "z", name: "Zulu", number: "8" } });
    const list = await screen.findByRole("list", { name: "New numbers" });
    expect(
      within(list)
        .getAllByRole("listitem")
        .map((row) => row.textContent),
    ).toEqual(["Zulu8", "Alpha39", "BravoAlso moves910"]);
    fireEvent.click(screen.getByRole("button", { name: "Before Zulu" }));
    expect(onSide).toHaveBeenCalledWith("before");
  });

  it("shows the start and the end of a long run, and the rest when asked", async () => {
    many = Array.from({ length: 200 }, (_, index) =>
      change({ channel_id: `c${index}`, name: `Channel ${index}`, to: String(index + 9) }),
    );
    open();
    const list = await screen.findByRole("list", { name: "New numbers" });
    expect(within(list).getByText("Channel 3")).toBeVisible();
    expect(within(list).getByText("Channel 199")).toBeVisible();
    expect(within(list).queryByText("Channel 100")).toBeNull();
    fireEvent.click(within(list).getByRole("button", { name: "Show 194 more" }));
    expect(within(list).getByText("Channel 100")).toBeVisible();
  });
});

describe("moving channels on the list", () => {
  const user = () => userEvent.setup({ pointerEventsCheck: 0 });
  async function start() {
    renderTvPage(<AdminTvChannels />);
    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Alpha" }));
    fireEvent.click(screen.getByRole("button", { name: "Move 1 channel…" }));
    return screen.findByRole("group", { name: "Moving Alpha" });
  }

  it("puts what is ticked after the row picked, from the whole lineup, and goes back to the list as it was", async () => {
    renderTvPage(<AdminTvChannels />);
    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Alpha" }));
    fireEvent.change(screen.getByRole("searchbox", { name: "Search channels" }), {
      target: { value: "alp" },
    });
    await waitFor(() => expect(lists().at(-1)).toMatchObject({ q: "alp" }));
    fireEvent.click(await screen.findByRole("button", { name: "Move 1 channel…" }));
    await screen.findByRole("group", { name: "Moving Alpha" });
    // The search is out of the way while a place is picked.
    expect(screen.getByRole("searchbox", { name: "Search channels" })).toHaveValue("");
    // Not after itself, nor after one with no number to go by.
    expect(await screen.findByRole("button", { name: "After Zulu" })).toBeVisible();
    expect(screen.queryByRole("button", { name: /^After (Alpha|No number)/ })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: "Select Zulu" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "After Zulu" }));
    await screen.findByRole("list", { name: "New numbers" });
    expect(asks()).toEqual([{ channel_ids: ["a"], place: { after: "z" } }]);
    await waitFor(() => expect(save()).toBeEnabled());
    fireEvent.click(save());
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.queryByRole("group", { name: "Moving Alpha" })).toBeNull();
    expect(screen.getByRole("searchbox", { name: "Search channels" })).toHaveValue("alp");
  });

  it("puts them at a number typed, and keeps them ticked when it is called off", async () => {
    const bar = await start();
    fireEvent.change(within(bar).getByRole("spinbutton", { name: "At number" }), {
      target: { value: "2001" },
    });
    fireEvent.click(within(bar).getByRole("button", { name: "Preview" }));
    await screen.findByRole("list", { name: "New numbers" });
    expect(asks()).toEqual([{ channel_ids: ["a"], place: { number: 2001 } }]);
    // Back to picking, then out of it.
    fireEvent.click(screen.getByRole("button", { name: "Pick another place" }));
    fireEvent.keyDown(screen.getByRole("group", { name: "Moving Alpha" }), { key: "Escape" });
    expect(await screen.findByRole("checkbox", { name: "Select Alpha" })).toBeChecked();
  });

  it("says how many of the channels just enabled share a number, and lists them", async () => {
    renderTvPage(<AdminTvChannels />, "/admin/live/channels", "/admin/live/channels");
    const off = await screen.findByRole("checkbox", { name: "Select Off one" });
    fireEvent.click(off);
    fireEvent.click(screen.getByRole("button", { name: "Enable" }));
    await waitFor(() => expect(toast.warning).toHaveBeenCalledTimes(1));
    expect(lists()).toContainEqual({ ids: ["o"], shares_number: true, limit: 1 });
    const [said, options] = vi.mocked(toast.warning).mock.calls[0] as unknown as [
      string,
      { action: { onClick: () => void } },
    ];
    expect(said).toMatch(/^1 channel now shares/);
    options.action.onClick();
    await waitFor(() => expect(lists().at(-1)).toMatchObject({ shares_number: true, limit: 50 }));
    expect(await screen.findByRole("button", { name: "Shared number" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    // A place is picked among every channel turned on, not only those.
    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Alpha" }));
    fireEvent.click(await screen.findByRole("button", { name: "Move 1 channel…" }));
    await screen.findByRole("group", { name: "Moving Alpha" });
    const shown = within(screen.getByRole("group", { name: "Show" }));
    expect(shown.getByRole("button", { pressed: true })).toHaveTextContent(/^Enabled/);
  });

  it("offers the source's own numbers only where a live channel is chosen", async () => {
    renderTvPage(<AdminTvChannels />);
    fireEvent.click(await screen.findByRole("checkbox", { name: "Select Alpha" }));
    expect(
      screen.queryByRole("button", { name: "More actions for the selected channels" }),
    ).toBeNull();
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Live one" }));
    await user().click(
      screen.getByRole("button", { name: "More actions for the selected channels" }),
    );
    await user().click(screen.getByRole("menuitem", { name: "Back to the source's numbers" }));
    await waitFor(() => expect(asks()).toHaveLength(1));
    expect(asks()[0]).toMatchObject({ place: { source: true } });
  });
});

describe("the order of the lineup", () => {
  it("takes chosen channels in the lineup's order", () => {
    const numbers = ["10", undefined, "5.10", "5.2", "9"];
    const sorted = numbers.map((number) => tvChannel({ number })).sort(byNumber);
    expect(sorted.map((row) => row.number)).toEqual(["5.2", "5.10", "9", "10", undefined]);
  });
});
