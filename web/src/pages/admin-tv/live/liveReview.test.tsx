// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2, V2ProblemError } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  BULK,
  calls,
  channel,
  CHANNELS,
  GET_SOURCE,
  guideSource,
  job,
  open,
  page,
  PATCH_SOURCE,
  REFRESH,
  serve,
  source,
} from "./liveAdmin.test-support";

vi.mock("sonner", () => ({
  toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() },
}));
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

const SOURCES = "GET /api/v2/admin/tv/sources";
const SETTINGS = "GET /api/v2/admin/tv/settings";
const STREAMS = "GET /api/v2/admin/tv/streams";
const settings = (over: object = {}) => ({
  enabled: true,
  live_enabled: true,
  etag: '"t"',
  ...over,
});
const watching = (viewers: number) => ({
  ingests: [
    {
      id: "i1",
      channel_id: "ch-1",
      source_id: "s1",
      owner_id: "a",
      state: "ready",
      started_at: "2026-01-02T09:00:00.000Z",
      transcoding: false,
      interlaced: false,
    },
  ],
  viewers: Array.from({ length: viewers }, (_, index) => ({
    session_id: `v${index}`,
    channel_id: "ch-1",
    ingest_id: "i1",
    user_id: "5",
    profile_id: "p",
    state: "ready",
    paused: false,
    started_at: "2026-01-02T09:00:00.000Z",
    timeshift_window_seconds: 0,
  })),
  scratch_bytes: 0,
  scratch_budget_bytes: 0,
});
/** A refusal that names one member of the body. */
const refusal = (location: string, detail: string) =>
  new V2ProblemError(
    "test",
    {
      type: "https://siloserver.org/docs/api/v2/problems/validation_failed",
      title: "Validation failed",
      status: 422,
      detail: "The request is not valid.",
      instance: "urn:silo:request:test",
      errors: [{ location, detail, code: "invalid" }],
    } as never,
    null,
  );

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

describe("turning a source on or off", () => {
  it("asks first, saying how many of its channels are on and will join the lineup", async () => {
    serve({
      // The count comes with the source: no channel is read to count them.
      [SOURCES]: () =>
        page([source({ enabled_count: 3, present_count: 2, present_enabled_count: 2 })]),
      [PATCH_SOURCE]: () => source({ enabled: true, etag: '"s2"' }),
    });
    open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("switch", { name: "Enable Example provider" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText("Enable Example provider?")).toBeVisible();
    expect(
      await within(confirm).findByText(/2 enabled channels will appear in the guide/),
    ).toBeVisible();
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
    expect(calls(CHANNELS)).toHaveLength(0);
    fireEvent.click(within(confirm).getByRole("button", { name: "Enable" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]).toMatchObject({
      body: { enabled: true },
      headers: { "If-Match": '"s1"' },
    });
  });

  it("warns that turning it off ends its streams, with how many are watching", async () => {
    serve({
      [GET_SOURCE]: () => source({ enabled: true }),
      [STREAMS]: () => watching(2),
      [PATCH_SOURCE]: () => source({ enabled: false, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("switch", { name: "Enabled" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(
      await within(confirm).findByText(
        /stops active streams immediately\. 2 viewers will be disconnected/,
      ),
    ).toBeVisible();
    fireEvent.click(within(confirm).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
  });

  it("warns before interrupting viewers when the stream read is pending or fails", async () => {
    let fail!: (error: Error) => void;
    serve({
      [GET_SOURCE]: () => source({ enabled: true }),
      [STREAMS]: () => new Promise((_, reject) => (fail = reject)),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("switch", { name: "Enabled" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(confirm).not.toHaveTextContent("No one is currently watching");
    fail(new Error("offline"));
    await waitFor(() => expect(confirm).toHaveTextContent(/Could not check active viewers/));
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
  });

  it("treats an active viewer without a matching stream as unknown", async () => {
    serve({
      [GET_SOURCE]: () => source({ enabled: true }),
      [STREAMS]: () => ({ ...watching(1), ingests: [] }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByRole("switch", { name: "Enabled" }));
    const confirm = await screen.findByRole("alertdialog");
    await waitFor(() => expect(confirm).toHaveTextContent(/Could not check active viewers/));
  });

  it("says what a deleted source takes with it", async () => {
    serve({ [GET_SOURCE]: () => source({ channel_count: 620 }) });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Delete" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(
      within(confirm).getByText(
        /Deletes its 620 channels along with favorites and collection memberships/,
      ),
    ).toBeVisible();
  });
});

describe("the add dialog", () => {
  const discover = "POST /api/v2/admin/tv/sources/tuner/discover";

  it("shows the refusal of a found tuner that has gone away, where the tuner was picked", async () => {
    serve({
      [discover]: () => page([{ device_id: "20EF34AB", model: "Example Tuner 2", tuner_count: 2 }]),
      "POST /api/v2/admin/tv/sources": () => {
        throw refusal("body.tuner.device_id", "no tuner with this id answered discovery");
      },
    });
    open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("button", { name: "Add source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(await within(dialog).findByRole("radio", { name: /Example Tuner 2/ }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(
      await within(dialog).findByText("no tuner with this id answered discovery"),
    ).toBeVisible();
  });

  it("searches the network once, not again when a tuner is added", async () => {
    let answer = () => {};
    serve({
      [discover]: () => page([{ device_id: "20EF34AB", model: "Example Tuner 2", tuner_count: 2 }]),
      "POST /api/v2/admin/tv/sources": () => source({ id: "s9", kind: "tuner" }),
      [GET_SOURCE]: () => new Promise((resolve) => (answer = () => resolve(source({ id: "s9" })))),
    });
    const router = open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("button", { name: "Add source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^Tuner/ }));
    fireEvent.click(await within(dialog).findByRole("radio", { name: /Example Tuner 2/ }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    fireEvent.click(await within(dialog).findByRole("button", { name: "Skip for now" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/sources/s9"));
    expect(calls(discover)).toHaveLength(1);
    answer();
  });

  it("starts with focus on the kind that is selected", async () => {
    serve({});
    open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("button", { name: "Add source" }));
    const dialog = await screen.findByRole("dialog");
    await waitFor(() =>
      expect(within(dialog).getByRole("radio", { name: /^Tuner/ })).toHaveFocus(),
    );
  });

  it("takes a stream limit up to 16 and says so", async () => {
    serve({});
    open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("button", { name: "Add source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "List" } });
    fireEvent.change(within(dialog).getByLabelText("Source URL"), {
      target: { value: "https://example.test/list" },
    });
    fireEvent.change(within(dialog).getByLabelText("Concurrent streams"), {
      target: { value: "17" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await within(dialog).findByText("Enter a whole number from 1 to 16.")).toBeVisible();
    expect(calls("POST /api/v2/admin/tv/sources")).toHaveLength(0);
  });
});

describe("when live channels cannot be seen", () => {
  it("says live channels are off and links to the setting", async () => {
    serve({
      [SETTINGS]: () => settings({ live_enabled: false }),
      [SOURCES]: () => page([source()]),
    });
    open("/admin/live/sources");

    const link = await screen.findByRole("link", { name: "Enable them in settings" });
    expect(link.getAttribute("href")).toContain("live-tv");
    expect(link.closest("[role=status]")).toHaveTextContent("Live sources are disabled");
  });

  it("says so, with no retry, when the live part is not in this build", async () => {
    serve({
      [SOURCES]: () => {
        throw v2Problem(501, "not_implemented", "Not available.");
      },
      "GET /api/v2/admin/tv/guide-sources": () => {
        throw v2Problem(501, "not_implemented", "Not available.");
      },
      [STREAMS]: () => {
        throw v2Problem(501, "not_implemented", "Not available.");
      },
    });
    open("/admin/live/sources");

    expect(
      await screen.findByText(/Live channels aren’t included in this server build/),
    ).toBeVisible();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add source" })).toBeNull();
  });
});

describe("the type of a channel's programs", () => {
  it("is set for all of them, and goes back to automatic", async () => {
    let kind: "kids" | undefined;
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () => page([channel(1, { program_kind: kind })]),
      [BULK]: ({ body }) => {
        const [item] = (body as { items: { program_kind: "kids" | null }[] }).items;
        kind = item!.program_kind ?? undefined;
        return page([{ id: "ch-1", etag: '"e1b"', warnings: [] }]);
      },
    });
    open("/admin/live/sources/s1");
    const pick = async (from: string, to: string) => {
      fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
      const dialog = within(await screen.findByRole("dialog"));
      const menu = dialog.getByRole("combobox", { name: "Program type" });
      await waitFor(() => expect(menu).toHaveTextContent(from));
      fireEvent.click(menu);
      fireEvent.click(await screen.findByRole("option", { name: to }));
      fireEvent.click(dialog.getByRole("button", { name: "Save" }));
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    };
    await pick("Automatic", "Kids");
    await screen.findByRole("button", { name: "Edit Channel 1" });
    await waitFor(() => expect(calls(CHANNELS).length).toBeGreaterThan(1));
    await pick("Kids", "Automatic");
    const items = calls(BULK).map((call) => (call.body as { items: unknown[] }).items[0]);
    expect(items).toEqual([
      { id: "ch-1", etag: '"e1"', program_kind: "kids" },
      { id: "ch-1", etag: '"e1"', program_kind: null },
    ]);
  });
});

describe("editing a channel that changed meanwhile", () => {
  it("keeps the dialog and what was typed, says what changed, and saves under the new validator", async () => {
    let reads = 0;
    let edits = 0;
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () =>
        page([reads++ === 0 ? channel(1) : channel(1, { enabled: true, etag: '"e1b"' })]),
      [BULK]: () => {
        if (edits++ === 0) throw v2Problem(412, "precondition_failed", "changed");
        return page([{ id: "ch-1", etag: '"e1c"', warnings: [] }]);
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Typed name" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    expect(
      await within(dialog).findByText(/This channel was modified while you were editing/),
    ).toBeVisible();
    expect(within(dialog).getByText("Updated elsewhere: Enabled.")).toBeVisible();
    expect(within(dialog).getByLabelText("Name")).toHaveValue("Typed name");
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(BULK)).toHaveLength(2));
    expect((calls(BULK)[1]!.body as { items: unknown[] }).items).toEqual([
      { id: "ch-1", etag: '"e1b"', name: "Typed name" },
    ]);
    // The dialog closes and focus goes back to the row's Edit button.
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(screen.getByRole("button", { name: /^Edit / })).toHaveFocus());
  });

  it("keeps the latest mapping when a placeholder edit conflicts and the channel left the filter", async () => {
    const guide = "PUT /api/v2/admin/tv/channels/{channel_id}/guide";
    let writes = 0;
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: ({ query }) => {
        if (!writes) return page([channel(1)]);
        if ((query as { channel_id?: string }).channel_id !== "ch-1") return page([]);
        return page([
          channel(1, {
            enabled: true,
            etag: '"manual"',
            guide: {
              match: "override",
              guide_source_id: "g1",
              channel_key: "one",
              placeholder_seconds: 3600,
            },
          }),
        ]);
      },
      "GET /api/v2/admin/tv/guide-sources": () => page([guideSource()]),
      [guide]: () => {
        if (writes++ === 0) throw v2Problem(412, "precondition_failed", "changed");
        return channel(1);
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "Disabled" }));
    await waitFor(() => expect(calls(CHANNELS).at(-1)?.query).toMatchObject({ enabled: "false" }));
    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = within(await screen.findByRole("dialog"));
    fireEvent.click(dialog.getByRole("combobox", { name: "Empty guide placeholders" }));
    fireEvent.click(await screen.findByRole("option", { name: "2-hour slots" }));
    fireEvent.click(dialog.getByRole("button", { name: "Save" }));
    expect(await dialog.findByText(/This channel was modified/)).toBeVisible();
    fireEvent.click(dialog.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(guide)).toHaveLength(2));
    expect(calls(guide)[1]).toMatchObject({
      body: {
        match: "override",
        guide_source_id: "g1",
        channel_key: "one",
        placeholder_seconds: 7200,
      },
      headers: { "If-Match": '"manual"' },
    });
  });

  it("offers the source's own number back", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () =>
        page([channel(1, { number: "9", source_number: "101", number_overridden: true })]),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Source number: 101")).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "Use source number" }));
    expect(within(dialog).getByLabelText("Number")).toHaveValue("101");
  });
});

describe("guide timing", () => {
  it("says a mapping shows in the guide within about five minutes", async () => {
    serve({ [GET_SOURCE]: () => source(), [CHANNELS]: () => page([channel(1)]) });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    expect(
      within(dialog).getByText(/Changes appear in the guide in about 5 minutes/),
    ).toBeVisible();
  });

  it.each([
    ["was read before its channels came", "2026-01-02T08:00:00.000Z", true],
    ["was read since", "2026-01-02T10:00:00.000Z", false],
  ])(
    "on a source that is off, offers a refresh of a guide that %s: %s",
    async (_, read, offered) => {
      // The page was opened again: it did not see the channels come.
      serve({
        [GET_SOURCE]: () =>
          source({
            enabled: false,
            unmapped_count: 3,
            last_success_at: "2026-01-02T09:00:00.000Z",
          }),
        "GET /api/v2/admin/tv/guide-sources": () => page([guideSource({ last_success_at: read })]),
      });
      open("/admin/live/sources/s1");
      expect(
        await screen.findByText(
          offered ? /3 channels have no guide data yet/ : /3 channels aren’t in your guide/,
        ),
      ).toBeVisible();
      expect(screen.queryAllByRole("button", { name: "Refresh guide now" })).toHaveLength(
        offered ? 1 : 0,
      );
    },
  );

  it("offers a guide refresh while one can help, and not after it, and reads the channels again after it", async () => {
    const refresh = "POST /api/v2/admin/tv/guide-sources/{guide_source_id}/refresh";
    let refreshed = false;
    // The counts come with the source, read again after the refresh.
    const counted = () =>
      refreshed
        ? source({ channel_count: 2, mapped_count: 1, unmapped_count: 1 })
        : source({ channel_count: 2, mapped_count: 0, unmapped_count: 2 });
    serve({
      [GET_SOURCE]: counted,
      [SOURCES]: () => page([counted()]),
      [CHANNELS]: () =>
        page([
          channel(1, {
            guide: { match: refreshed ? "guide_id" : "none", placeholder_seconds: 3600 },
          }),
          channel(2),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () =>
        page([
          guideSource({ status: refreshed ? "ok" : "never_refreshed" }),
          guideSource({ id: "g2", enabled: false }),
        ]),
      [refresh]: () => {
        refreshed = true;
        return job("succeeded", { kind: "guide_refresh", target_id: "g1" });
      },
    });
    open("/admin/live/sources/s1");

    expect(await screen.findByText(/2 channels have no guide data yet/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Refresh guide now" }));
    await waitFor(() => expect(calls(refresh)).toHaveLength(1));
    expect(calls(refresh)[0]).toMatchObject({ path: { guide_source_id: "g1" } });
    // Refreshed here: what is still unmatched is not waiting for a refresh any more.
    expect(await screen.findByText("2 channels · 0 enabled · 1 with guide")).toBeVisible();
    expect(screen.getByText(/1 channel isn’t in your guide/)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Refresh guide now" })).toBeNull();
  });
});

it("does not call a guide refreshed when its refresh was held", async () => {
  vi.mocked(toast.success).mockReset();
  const refresh = "POST /api/v2/admin/tv/guide-sources/{guide_source_id}/refresh";
  serve({
    [GET_SOURCE]: () => source({ channel_count: 1, unmapped_count: 1 }),
    [CHANNELS]: () => page([channel(1)]),
    "GET /api/v2/admin/tv/guide-sources": () => page([guideSource({ status: "never_refreshed" })]),
    [refresh]: () =>
      job("succeeded", {
        kind: "guide_refresh",
        target_id: "g1",
        held: { code: "shrank", from: 200, to: 3, from_programs: 9000, to_programs: 12 } as never,
      }),
  });
  open("/admin/live/sources/s1");

  fireEvent.click(await screen.findByRole("button", { name: "Refresh guide now" }));
  await waitFor(() =>
    expect(toast.warning).toHaveBeenCalledWith(expect.stringContaining("3 of 200 channels")),
  );
  expect(toast.success).not.toHaveBeenCalled();
  expect(screen.getByRole("button", { name: "Refresh guide now" })).toBeVisible();
});

describe("what an administrator can act on", () => {
  it("shows an unplayable channel's formats and when that was found", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () =>
        page([
          channel(1, {
            unsupported_reason: "unsupported_source",
            video_codec: "hevc",
            audio_codec: "eac3",
            unsupported_since: "2026-01-02T09:00:00.000Z",
          } as never),
          channel(2, { unsupported_reason: "unsupported_source" }),
        ]),
    });
    open("/admin/live/sources/s1");

    expect(await screen.findByText("Video HEVC, audio E-AC-3")).toBeVisible();
    expect(screen.getByText(/Marked unplayable .*2026.* Retries after 24 hours/)).toBeVisible();
    expect(screen.getByText("Marked unplayable by source.")).toBeVisible();
  });

  it("says why a refresh failed when the server could not save the result", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [REFRESH]: () => job("failed", { failure: "store_failed" as never }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Refresh now" }));
    expect(
      await screen.findByText(/Refresh failed\. Source loaded, but saving failed/),
    ).toBeVisible();
  });
});

describe("a guide source's page", () => {
  it.each([
    [
      "shrank",
      /30 of 30 channels and 0 of 1,200 programs\)\. Held to preserve existing listings/,
      "Publish smaller guide?",
    ],
    ["expired", /no current or upcoming programs/, "Publish expired guide?"],
  ] as const)(
    "explains the %s hold and publishes a guide only after confirmation",
    async (code, warning, question) => {
      const refresh = "POST /api/v2/admin/tv/guide-sources/{guide_source_id}/refresh";
      serve({
        "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () =>
          guideSource({
            status: "held",
            status_code: code,
            channel_count: 30,
            program_count: 1200,
            held: {
              channels: 30,
              programs: code === "expired" ? 1200 : 0,
              since: "2026-01-02T09:00:00.000Z",
            },
          }),
        [refresh]: () => job("succeeded", { kind: "guide_refresh" }),
      });
      open("/admin/live/guide-sources/g1");

      expect(await screen.findByText(warning)).toBeVisible();
      expect(screen.getByText(/Stays held until a refresh returns within bounds/)).toBeVisible();
      fireEvent.click(screen.getByRole("button", { name: "Apply anyway" }));
      const dialog = await screen.findByRole("alertdialog");
      expect(within(dialog).getByText(question)).toBeVisible();
      fireEvent.click(within(dialog).getByRole("button", { name: "Apply" }));
      await waitFor(() => expect(calls(refresh)).toHaveLength(1));
      expect(calls(refresh)[0]).toMatchObject({ query: { force: true } });
    },
  );

  it("searches the guide's channels on the server and loads more on request", async () => {
    const list = "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels";
    serve({
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => guideSource(),
      [list]: (options) => {
        const query = options.query as { q?: string; cursor?: string };
        if (query.q) return page([{ key: "found.example", display_names: ["Found"] }]);
        return query.cursor
          ? page([{ key: "b.example", display_names: ["B"] }])
          : {
              items: [{ key: "a.example", display_names: ["A"] }],
              page: { has_more: true, next_cursor: "c1" },
            };
      },
    });
    open("/admin/live/guide-sources/g1");

    expect(await screen.findByText("a.example")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Show more" }));
    expect(await screen.findByText("b.example")).toBeVisible();
    fireEvent.change(screen.getByRole("searchbox", { name: "Search guide channels" }), {
      target: { value: "found" },
    });
    expect(await screen.findByText("found.example")).toBeVisible();
    expect(calls(list).at(-1)).toMatchObject({ query: { q: "found", limit: 100 } });
  });
});
