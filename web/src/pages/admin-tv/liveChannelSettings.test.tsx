// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvChannel } from "@/api/v2/adminTv";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import {
  cellIn,
  channelRow,
  reply,
  TEST_AUTHORITY,
  tvChannel,
  tvCollection,
} from "./adminTv.test-support";
import { channelListServer } from "./adminChannelServer.test-support";
import { channel as station, guideSource, page } from "./live/liveAdmin.test-support";
import AdminTvChannelEditor from "./AdminTvChannelEditor";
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
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: [], isError: false }),
}));
vi.mock("@/hooks/queries/admin/collections", () => ({
  useAdminCollections: () => ({ data: [], isLoading: false }),
}));

const CHANNEL = "GET /api/v2/admin/tv/channels/{channel_id}";
const CHANNELS = "GET /api/v2/admin/tv/channels";
const PATCH = "PATCH /api/v2/admin/tv/channels/{channel_id}";
const DELETE_LOGO = "DELETE /api/v2/admin/tv/channels/{channel_id}/logo";

/** A live channel of a made-up source, as the admin read answers it. */
const live = (
  over: Partial<AdminTvChannel> = {},
  origin: Partial<NonNullable<AdminTvChannel["live"]>> = {},
) =>
  tvChannel({
    id: "live-1",
    name: "World News",
    number: "40",
    mode: "live",
    live: {
      source: { id: "src-1", name: "Made-up list", enabled: true, number_mode: "source" },
      present: true,
      source_name: "News",
      source_number: "7",
      name_overridden: true,
      number_overridden: true,
      ...origin,
    },
    ...over,
  });

let patches: unknown[] = [];
let logoDeletes = 0;
/** The channel cannot be read once its logo is gone. */
let readFailsAfterLogo = false;

function serve(channel: AdminTvChannel, channels: AdminTvChannel[] = [channel]) {
  patches = [];
  logoDeletes = 0;
  readFailsAfterLogo = false;
  let current = channel;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    const body = (options as { body?: Record<string, unknown> } | undefined)?.body;
    if (op === CHANNEL) {
      if (readFailsAfterLogo && logoDeletes > 0) return Promise.reject(new Error("offline"));
      return reply(options, current, { ETag: current.etag });
    }
    if (op === CHANNELS) return channelListServer(channels).answer(options);
    if (op === PATCH) {
      patches.push(body);
      current = { ...current, ...(body as object), etag: '"c2"' } as AdminTvChannel;
      return reply(
        options,
        { ...current, warnings: [], number_in_use: false, number_used_by: [] },
        { ETag: current.etag },
      );
    }
    if (op === DELETE_LOGO) {
      logoDeletes++;
      current = { ...current, logo_url: undefined, etag: '"c3"' };
      return reply(options, undefined);
    }
    if (op.startsWith("GET ")) return reply(options, { items: [], page: { has_more: false } });
    throw new Error(`unexpected ${op}`);
  }) as never);
}

function open(entry: string) {
  const router = createMemoryRouter(
    [
      { path: "/admin/live/channels", element: <AdminTvChannels /> },
      { path: "/admin/live/channels/:id", element: <AdminTvChannelEditor /> },
    ],
    { initialEntries: [entry] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

const SETTINGS = "GET /api/v2/admin/tv/settings";
const STREAMS = "GET /api/v2/admin/tv/streams";
/** Live channels are on, and `viewers` watch live-1. */
function watching(viewers: number) {
  const answer = vi.mocked(v2).getMockImplementation()!;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === SETTINGS)
      return reply(options, { enabled: true, live_enabled: true }, { ETag: '"s"' });
    if (op === STREAMS)
      return reply(options, {
        ingests: [],
        resting: [],
        viewers: Array.from({ length: viewers }, () => ({
          state: "ready",
          channel_id: "live-1",
        })),
      });
    return answer(op as never, options as never);
  }) as never);
}

describe("a live channel in admin Channels", () => {
  it("says where it comes from and its state in the list, not that it has nothing to play", async () => {
    serve(live({}, { present: false }), [
      live({}, { present: false }),
      live(
        { id: "live-2", name: "Sports" },
        { source: { id: "src-1", name: "Made-up list", enabled: false, number_mode: "source" } },
      ),
      tvChannel({ id: "s-1", name: "Movie Night" }),
    ]);
    open("/admin/live/channels");

    await screen.findByText("World News", { selector: "[data-testid=channel-name]" });
    const row = channelRow("World News");
    // Its type says it is live, and from which source.
    expect(cellIn(row, "Type")).toHaveTextContent("Live · Made-up list");
    expect(within(row).getByText("Unlisted by source")).toBeVisible();
    expect(within(row).queryByText("No schedule")).toBeNull();
    // Kept out of what the page opens with, by its source's switch.
    const name = { selector: "[data-testid=channel-name]" };
    expect(screen.queryByText("Sports", name)).toBeNull();
    fireEvent.click(
      within(screen.getByRole("group", { name: "Show" })).getByRole("button", { name: "All" }),
    );
    await screen.findByText("Sports", name);
    const off = channelRow("Sports");
    expect(within(off).getByText("Source disabled")).toBeVisible();
    const scheduled = channelRow("Movie Night");
    expect(within(scheduled).getByText("No schedule")).toBeVisible();
  });

  it("leaves live channels out of the channels with nothing to play", async () => {
    serve(live(), [live(), tvChannel({ id: "s-1", name: "Movie Night" })]);
    open("/admin/live/channels");

    await screen.findByText("World News", { selector: "[data-testid=channel-name]" });
    fireEvent.click(screen.getByRole("button", { name: "No schedule" }));
    // The server keeps only the scheduled channel with no rule.
    await waitFor(() =>
      expect(
        screen.queryByText("World News", { selector: "[data-testid=channel-name]" }),
      ).toBeNull(),
    );
    expect(
      screen.getByText("Movie Night", { selector: "[data-testid=channel-name]" }),
    ).toBeVisible();
  });

  it("offers live channel branding without a schedule", async () => {
    serve(live());
    open("/admin/live/channels/live-1");

    expect(await screen.findByLabelText("Name")).toHaveValue("World News");
    expect(screen.getByLabelText("Channel number")).toHaveValue("40");
    expect(screen.getByRole("combobox", { name: "Program type" })).toBeVisible();
    expect(screen.getByLabelText("Call sign")).not.toBeVisible();
    fireEvent.click(screen.getByText("Appearance"));
    expect(screen.getByLabelText("Call sign")).toBeVisible();
    expect(screen.getByRole("group", { name: "Color" })).toBeVisible();
    expect(screen.getByText("Logo")).toBeVisible();
    expect(screen.getByRole("link", { name: "Made-up list" })).toHaveAttribute(
      "href",
      "/admin/live/sources/src-1",
    );
    expect(screen.queryByText("Identity and guide")).toBeNull();
    expect(screen.queryByText("No schedule")).toBeNull();
    expect(screen.queryByText(/Content rating/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Duplicate/ })).toBeNull();
  });

  it("saves a live switch and keeps a concurrent collection addition when saving the picks", async () => {
    const item = live();
    const writes: unknown[] = [];
    let current = item;
    vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
      const body = (options as { body?: unknown }).body;
      if (op === CHANNEL) return reply(options, current, { ETag: current.etag });
      if (op === "GET /api/v2/admin/tv/collections")
        return reply(options, {
          items: [tvCollection({ name: "Weekend", id: "c1" })],
          page: { has_more: false },
        });
      if (op === PATCH) {
        writes.push(body);
        current = { ...item, enabled: false, etag: '"c2"', collection_ids: ["concurrent"] };
        return reply(
          options,
          { ...current, warnings: [], number_in_use: false, number_used_by: [] },
          { ETag: current.etag },
        );
      }
      if (op === "PUT /api/v2/admin/tv/channels/{channel_id}/collections") {
        writes.push(body);
        return reply(options, { ...current, collection_ids: ["concurrent", "c1"] });
      }
      if (op.startsWith("GET ")) return reply(options, { items: [], page: { has_more: false } });
      throw new Error(op);
    }) as never);
    watching(0);
    open("/admin/live/channels/live-1");
    fireEvent.click(await screen.findByRole("switch", { name: "Enabled" }));
    fireEvent.click(await screen.findByRole("checkbox", { name: /Weekend/ }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(writes).toEqual([{ enabled: false }, { collection_ids: ["concurrent", "c1"] }]),
    );
    await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
  });

  it("asks before it turns off a channel someone is watching", async () => {
    serve(live());
    watching(2);
    open("/admin/live/channels/live-1");

    fireEvent.click(await screen.findByRole("switch", { name: "Enabled" }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const question = within(await screen.findByRole("alertdialog"));
    expect(await question.findByText(/2 active viewers will be disconnected/)).toBeVisible();
    fireEvent.click(question.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(patches).toEqual([]);

    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    fireEvent.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Disable" }),
    );
    await waitFor(() => expect(patches).toEqual([{ enabled: false }]));
  });

  it("gives the name and number back to the source", async () => {
    serve(live());
    open("/admin/live/channels/live-1");

    expect(await screen.findByText("Source name: News")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Use source name" }));
    expect(screen.getByText("Source number: 7")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Use source number" }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0]).toEqual({ name: "News", number: "7" });
  });

  it("gives a number back to list order by clearing it", async () => {
    serve(
      live(
        {},
        { source: { id: "src-1", name: "Made-up list", enabled: true, number_mode: "list_order" } },
      ),
    );
    open("/admin/live/channels/live-1");

    fireEvent.click(await screen.findByRole("button", { name: "Reset to list order" }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0]).toEqual({ number: null });
  });

  it("sets one program type for the channel, and hands it back to automatic", async () => {
    serve(live());
    open("/admin/live/channels/live-1");
    const choose = async (name: string) => {
      fireEvent.click(await screen.findByRole("combobox", { name: "Program type" }));
      fireEvent.click(await screen.findByRole("option", { name }));
      fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    };
    await choose("Sports");
    await waitFor(() => expect(patches).toEqual([{ program_kind: "sports" }]));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
    await choose("Automatic");
    await waitFor(() =>
      expect(patches).toEqual([{ program_kind: "sports" }, { program_kind: null }]),
    );
  });

  it("clears a call sign and a color the source does not give, and goes back to the source's logo", async () => {
    serve(
      live(
        { callsign: "WN", color: "teal", logo_url: "/uploaded.png" },
        { name_overridden: false, number_overridden: false, source_logo_url: "/source.png" },
      ),
    );
    open("/admin/live/channels/live-1");

    fireEvent.click(await screen.findByText("Appearance"));
    expect(screen.getByText("Using custom uploaded logo.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Use source name" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Clear call sign" }));
    fireEvent.click(screen.getByRole("button", { name: "Clear color" }));
    fireEvent.click(screen.getByRole("button", { name: "Use source logo" }));
    expect(screen.getByText("Will revert to the source logo on save.")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(logoDeletes).toBe(1));
    expect(patches[0]).toEqual({ callsign: null, color: null });
  });
  it("keeps the name and pending logo change across a conflict while taking the latest number", async () => {
    const original = live({ logo_url: "/uploaded.png" }, { source_logo_url: "/source.png" });
    serve(original);
    open("/admin/live/channels/live-1");

    fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Local News" } });
    fireEvent.click(screen.getByRole("button", { name: "Use source logo" }));
    vi.mocked(v2).mockRejectedValueOnce(v2Problem(412, "precondition_failed", "changed"));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const reload = await screen.findByRole("button", { name: "Reload latest version" });
    vi.mocked(v2).mockRejectedValueOnce(new Error("offline"));
    fireEvent.click(reload);
    expect(await screen.findByText("offline")).toBeVisible();
    expect(screen.getByLabelText("Name")).toHaveValue("Local News");
    serve({ ...original, number: "41", logo_url: "/replacement.png", etag: '"changed"' });
    fireEvent.click(reload);
    await waitFor(() => expect(screen.getByLabelText("Channel number")).toHaveValue("41"));
    expect(screen.getByText(/Another admin also edited logo/)).toBeVisible();
    expect(screen.getByLabelText("Name")).toHaveValue("Local News");
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(logoDeletes).toBe(1));
    expect(patches).toEqual([{ name: "Local News" }]);
  });

  it("drops a failed save's error once the edit is taken back, and keeps a failed reload's", async () => {
    serve(live());
    open("/admin/live/channels/live-1");
    const name = await screen.findByLabelText("Name");
    const failedSave = async (failure: Error) => {
      fireEvent.change(name, { target: { value: "Local News" } });
      vi.mocked(v2).mockRejectedValueOnce(failure);
      fireEvent.click(screen.getByRole("button", { name: /^(Save|Try again)$/ }));
      await waitFor(() => expect(name).toBeEnabled());
    };
    await failedSave(v2Problem(500, "internal_error", "The save broke."));
    expect(await screen.findByText("The save broke.")).toBeVisible();
    fireEvent.change(name, { target: { value: "World News" } });
    expect(screen.queryByText("The save broke.")).toBeNull();

    // What a reload failed with is not about the edit.
    await failedSave(v2Problem(412, "precondition_failed", "changed"));
    const reload = await screen.findByRole("button", { name: "Reload latest version" });
    fireEvent.change(name, { target: { value: "World News" } });
    vi.mocked(v2).mockRejectedValueOnce(new Error("offline"));
    fireEvent.click(reload);
    expect(await screen.findByText("offline")).toBeVisible();
  });

  it("keeps what is typed while a guide pick is on its way, and says what it would replace", async () => {
    let current = live();
    serve(current);
    const answer = vi.mocked(v2).getMockImplementation()!;
    let land = () => {};
    vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
      if (op === CHANNEL) return reply(options, current, { ETag: current.etag });
      if (op === "GET /api/v2/admin/tv/sources/{source_id}/channels")
        return reply(options, page([station(1, { channel_id: "live-1", name: "World News" })]));
      if (op === "GET /api/v2/admin/tv/guide-sources") return reply(options, page([guideSource()]));
      if (op === "GET /api/v2/admin/tv/channels/{channel_id}/guide-suggestions")
        return reply(options, {
          items: [
            {
              guide_source_id: "g1",
              channel_key: "news.example",
              display_names: ["News Guide"],
              reason: "similar",
            },
          ],
          partial: false,
        });
      if (op === "PUT /api/v2/admin/tv/channels/{channel_id}/guide")
        return new Promise((resolve) => (land = () => resolve(station(1))));
      return answer(op as never, options as never);
    }) as never);
    open("/admin/live/channels/live-1");

    fireEvent.click(await screen.findByRole("button", { name: /Select guide for World News$/ }));
    fireEvent.click(await screen.findByRole("button", { name: /News Guide/ }));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Local News" } });
    // The pick moves the validator, and another admin has renamed the channel.
    current = live({ name: "Evening News", etag: '"c2"' });
    land();

    expect(await screen.findByRole("heading", { name: "Evening News" })).toBeVisible();
    expect(screen.getByLabelText("Name")).toHaveValue("Local News");
    expect(screen.getByText(/Another admin also edited Name/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(patches).toEqual([{ name: "Local News" }]));
  });

  it("asks for a reload when the logo is gone but the channel cannot be read again", async () => {
    serve(live({ logo_url: "/uploaded.png" }, { source_logo_url: "/source.png" }));
    readFailsAfterLogo = true;
    open("/admin/live/channels/live-1");

    fireEvent.click(await screen.findByRole("button", { name: "Use source logo" }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(
      await screen.findByText(
        "Logo removed, but the channel couldn’t be reloaded. Reload to continue editing.",
      ),
    ).toBeVisible();
    expect(logoDeletes).toBe(1);
    // The removal landed: nothing is left to save again.
    expect(screen.queryByText("Will revert to the source logo on save.")).toBeNull();
    expect(screen.queryByRole("button", { name: /Save|Try again/ })).toBeNull();
  });
});
