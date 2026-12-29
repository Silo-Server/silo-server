// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  calls,
  GET_SOURCE,
  guideSource,
  job,
  JOB,
  open,
  page,
  PATCH_SOURCE,
  REFRESH,
  serve,
  source,
} from "./liveAdmin.test-support";
import { JOB_POLL_MS } from "./liveLogic";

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

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

/**
 * Moves the clock past up to `polls` askings about a job, one at a time,
 * until `shown` finds what the test waits for.
 */
async function pastPolls(polls: number, shown: () => HTMLElement | null) {
  for (let asked = 0; asked < polls && !shown(); asked++)
    await act(() => vi.advanceTimersByTimeAsync(JOB_POLL_MS));
}

describe("a source's page", () => {
  it("names the file a source is read from", async () => {
    serve({ [GET_SOURCE]: () => source({ address_file: "lists/home.m3u" }) });
    open("/admin/live/sources/s1");
    // In Status, without opening the settings, and in the settings.
    expect(await screen.findByText("lists/home.m3u")).toBeVisible();
    fireEvent.click(screen.getByText("Source settings"));
    expect(await screen.findByText(/Using file .*home\.m3u/)).toBeVisible();
  });

  it("shows only where the address is, and a save without a new one sends none", async () => {
    serve({
      [GET_SOURCE]: () => source({ address_origin: "https://lists.example" }),
      [PATCH_SOURCE]: () => source({ name: "Renamed", etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    // In Status, and in the settings.
    expect(await screen.findAllByText("https://lists.example")).toHaveLength(2);
    fireEvent.click(screen.getByText("Source settings"));
    expect(screen.queryByLabelText("Source URL")).toBeNull();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Renamed" } });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]).toMatchObject({
      body: { name: "Renamed" },
      headers: { "If-Match": '"s1"' },
    });
    expect(calls(PATCH_SOURCE)[0]!.body).not.toHaveProperty("playlist");
  });

  it("numbers channels in list order from a first number it checks", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [PATCH_SOURCE]: () => source({ number_mode: "list_order", number_start: 100, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    fireEvent.click(await screen.findByRole("combobox", { name: "Channel numbers" }));
    fireEvent.click(await screen.findByRole("option", { name: "Number in list order" }));
    const first = await screen.findByLabelText("Starting number");
    expect(screen.getByText(/renumbers channels without manual numbers/)).toBeVisible();
    fireEvent.change(first, { target: { value: "0" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Enter a whole number from 1 to 1,000,000.")).toBeVisible();
    // The field names its error, so a screen reader reads it on the field.
    expect(first).toHaveAccessibleDescription(/Enter a whole number from 1 to 1,000,000\./);
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
    fireEvent.change(first, { target: { value: "100" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    fireEvent.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", {
        name: "Renumber channels",
      }),
    );
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({ number_mode: "list_order", number_start: 100 });
  });

  it("shows the pending refresh of a replacement address and follows its result on a manual schedule", async () => {
    const before = source({ enabled: true, refresh_interval_seconds: 0 });
    const waiting = source({ ...before, status: "never_refreshed", etag: '"s2"' });
    const done = source({ ...waiting, status: "failed", status_code: "unreachable" });
    let listed = before;
    serve({
      [GET_SOURCE]: () => before,
      [PATCH_SOURCE]: () => (listed = waiting),
      "GET /api/v2/admin/tv/sources": () => page([listed]),
    });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    fireEvent.click(await screen.findByRole("button", { name: "Replace" }));
    fireEvent.change(screen.getByLabelText("Source URL"), {
      target: { value: "http://192.168.1.9/list" },
    });
    fireEvent.click(screen.getByRole("checkbox", { name: "Allow private network addresses" }));
    fireEvent.change(screen.getByLabelText("Request headers (optional)"), {
      target: { value: "User-Agent: Test" },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({
      playlist: {
        url: "http://192.168.1.9/list",
        allow_private: true,
        headers: { "User-Agent": "Test" },
      },
    });
    // Saved: the field is back to saying one is set, and shows nothing of it.
    expect(await screen.findByText("URL or file saved.")).toBeVisible();
    expect(document.body.textContent).not.toContain("192.168.1.9");
    expect(await screen.findByText(/Waiting to refresh the new address/)).toBeVisible();
    expect(screen.getByRole("button", { name: "Refresh now" })).toBeEnabled();

    // The server finishes the automatic refresh while the admin keeps editing.
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Mine" } });
    listed = done;
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(await screen.findByText("Last refresh failed")).toBeVisible();
    expect(screen.getByLabelText("Name")).toHaveValue("Mine");
    expect(calls(REFRESH)).toHaveLength(0);
  });

  it.each([
    ["source", "/admin/live/sources/s1", GET_SOURCE, PATCH_SOURCE, source()],
    [
      "guide source",
      "/admin/live/guide-sources/g1",
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}",
      "PATCH /api/v2/admin/tv/guide-sources/{guide_source_id}",
      guideSource({ enabled: false }),
    ],
  ])(
    "drops a failed save's error of a %s once the edit is taken back, and keeps a failed switch's",
    async (_, address, read, write, record) => {
      serve({
        [read]: () => record,
        [write]: ({ body }) => {
          const what = "enabled" in (body as object) ? "The switch broke." : "The save broke.";
          throw v2Problem(500, "internal_error", what);
        },
      });
      open(address);
      const name = await screen.findByLabelText("Name");
      const type = (value: string) => fireEvent.change(name, { target: { value } });
      type("Renamed");
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
      expect(await screen.findByText("The save broke.")).toBeVisible();
      type(record.name);
      expect(screen.queryByText("The save broke.")).toBeNull();

      fireEvent.click(screen.getByRole("switch", { name: "Enabled" }));
      // Turning a channel source on is asked about first.
      const confirm = screen.queryByRole("button", { name: "Enable" });
      if (confirm) fireEvent.click(confirm);
      expect(await screen.findByText("The switch broke.")).toBeVisible();
      type("Renamed");
      type(record.name);
      expect(screen.getByText("The switch broke.")).toBeVisible();
    },
  );

  it("drops the refusal of an address once another is typed", async () => {
    const refused = v2Problem(422, "validation_failed", "The request is not valid.");
    refused.problem.errors = [
      { location: "body.playlist.url", code: "invalid", detail: "blocked address" },
    ];
    serve({
      [GET_SOURCE]: () => source(),
      [PATCH_SOURCE]: () => {
        throw refused;
      },
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));
    fireEvent.click(await screen.findByRole("button", { name: "Replace" }));
    const address = screen.getByLabelText("Source URL");
    fireEvent.change(address, { target: { value: "http://192.168.1.9/list" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(address).toBeInvalid());

    fireEvent.change(address, { target: { value: "https://example.test/list" } });
    expect(address).not.toBeInvalid();
    expect(screen.queryByText(/Invalid address/)).toBeNull();
  });

  it("follows a refresh job to its end and says what it did", async () => {
    const answers = [
      job("running"),
      job("succeeded", {
        refresh: {
          added: 3,
          updated: 1,
          unchanged: 627,
          absent: 2,
          removed: 4,
          rejected: [],
        },
      }),
    ];
    let reads = 0;
    serve({
      [GET_SOURCE]: () => source({ status: reads++ === 0 ? "never_refreshed" : "ok" }),
      [REFRESH]: () => job("queued"),
      [JOB]: () => answers.shift(),
    });
    // The job is asked about every second and a half: the clock is moved, not waited for.
    vi.useFakeTimers({ shouldAdvanceTime: true });
    open("/admin/live/sources/s1");

    expect(await screen.findByText("Not refreshed yet")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Refresh now" }));
    await pastPolls(2, () => screen.queryByText(/Refresh complete/));
    expect(
      await screen.findByText(
        /Refresh complete: 3 added, 1 updated, 627 unchanged, 2 unlisted/,
        {},
        { timeout: 6000 },
      ),
    ).toBeVisible();
    // Channels the source stopped listing long enough ago went with it.
    expect(screen.getByText("Removed 4 unlisted channels.")).toBeVisible();
    expect(calls(JOB)).toHaveLength(2);
    // The source was read again when the job ended.
    expect(await screen.findByText("Last refresh succeeded")).toBeVisible();
  }, 10000);

  it("reads a job the server no longer knows as unknown: it stops asking and reads the source again", async () => {
    let reads = 0;
    serve({
      [GET_SOURCE]: () => {
        if (++reads === 2) throw new Error("offline");
        return source({ status: reads === 1 ? "never_refreshed" : "ok" });
      },
      [REFRESH]: () => job("queued"),
      [JOB]: () => {
        throw v2Problem(404, "not_found", "TV job not found.");
      },
    });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Refresh now" }));
    await pastPolls(1, () => screen.queryByRole("alert"));
    const retry = await screen.findByRole("button", { name: "Retry" });
    expect(screen.queryByText(/Current state was reloaded above/)).toBeNull();
    fireEvent.click(retry);
    await waitFor(() => expect(reads).toBe(3));
    expect(calls(REFRESH)).toHaveLength(1);
    expect(
      await screen.findByText(/Refresh status is no longer on record/, {}, { timeout: 4000 }),
    ).toBeVisible();
    expect(screen.queryByText(/Refresh failed/)).toBeNull();
    expect(await screen.findByText("Last refresh succeeded")).toBeVisible();
    // Past the time it would next have asked at.
    await act(() => vi.advanceTimersByTimeAsync(JOB_POLL_MS + 300));
    expect(calls(JOB)).toHaveLength(1);
    expect(screen.getByRole("button", { name: "Refresh now" })).toBeEnabled();
  }, 10000);

  it("takes someone else's change that a refresh brought in, and does not write it back", async () => {
    let reads = 0;
    serve({
      // Another admin raised the limit to 5 before the refresh ended.
      [GET_SOURCE]: () => (reads++ === 0 ? source() : source({ stream_limit: 5, etag: '"s2"' })),
      [REFRESH]: () => job("succeeded"),
      [PATCH_SOURCE]: () => source({ name: "Mine", stream_limit: 5, etag: '"s3"' }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Refresh now" }));
    await waitFor(() => expect(screen.getByLabelText("Concurrent streams")).toHaveValue("5"));
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Mine" } });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]).toMatchObject({
      body: { name: "Mine" },
      headers: { "If-Match": '"s2"' },
    });
    expect(calls(PATCH_SOURCE)[0]!.body).not.toHaveProperty("stream_limit");
  });

  it("keeps an unsaved edit through a refresh and says what else changed", async () => {
    let reads = 0;
    serve({
      [GET_SOURCE]: () => (reads++ === 0 ? source() : source({ stream_limit: 5, etag: '"s2"' })),
      [REFRESH]: () => job("succeeded"),
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Mine" } });
    fireEvent.click(screen.getByRole("button", { name: "Refresh now" }));
    await waitFor(() => expect(screen.getByLabelText("Concurrent streams")).toHaveValue("5"));
    expect(screen.getByLabelText("Name")).toHaveValue("Mine");
    expect(
      await screen.findByText(/Concurrent streams/, { selector: "[role=status] p" }),
    ).toBeVisible();
  });

  it("keeps an edit made while the read after a refresh is still on its way", async () => {
    let reads = 0;
    let finish: (value: unknown) => void = () => {};
    serve({
      [GET_SOURCE]: () => (reads++ === 0 ? source() : new Promise((resolve) => (finish = resolve))),
      [REFRESH]: () => job("succeeded"),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Refresh now" }));
    await waitFor(() => expect(calls(GET_SOURCE)).toHaveLength(2));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Typed meanwhile" } });
    finish(source({ stream_limit: 5, etag: '"s2"' }));
    await waitFor(() => expect(screen.getByLabelText("Concurrent streams")).toHaveValue("5"));
    expect(screen.getByLabelText("Name")).toHaveValue("Typed meanwhile");
  });

  it("drops a read that began before a save and answers after it", async () => {
    let reads = 0;
    let finish: (value: unknown) => void = () => {};
    serve({
      [GET_SOURCE]: () => (reads++ === 0 ? source() : new Promise((resolve) => (finish = resolve))),
      [REFRESH]: () => job("succeeded"),
      [PATCH_SOURCE]: () => source({ name: "Saved", etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Refresh now" }));
    await waitFor(() => expect(calls(GET_SOURCE)).toHaveLength(2));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Saved" } });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
    // The read answers with the record as it was before the save.
    finish(source({ etag: '"s1"' }));
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getByLabelText("Name")).toHaveValue("Saved");
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Again" } });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(2));
    expect(calls(PATCH_SOURCE)[1]).toMatchObject({ headers: { "If-Match": '"s2"' } });
  });

  it("says why a refresh failed from its code", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [REFRESH]: () => job("failed", { failure: "blocked_address" }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Refresh now" }));
    expect(
      await screen.findByText(/Refresh failed. Address is blocked by server network policy/),
    ).toBeVisible();
    expect(calls(JOB)).toHaveLength(0);
  });

  it("says a held refresh read far less, and applies it anyway only when asked twice", async () => {
    serve({
      [GET_SOURCE]: () =>
        source({
          status: "held",
          status_code: "shrank",
          present_count: 200,
          channel_count: 200,
          held: { listed: 20, absent: 180, new: 0, since: "2026-01-02T09:00:00.000Z" },
        }),
      [REFRESH]: () => job("succeeded"),
    });
    open("/admin/live/sources/s1");

    expect(
      await screen.findByText(/would mark 180 of 200 channels as unlisted \(20 found\)/),
    ).toBeVisible();
    expect(screen.getByText("Held").closest("dd")).toHaveClass("text-warning-label");
    expect(screen.getByText(/Stays held until a refresh returns within bounds/)).toBeVisible();
    expect(screen.queryByText(/without you/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Apply anyway" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/180 of 200 channels will be marked unlisted/)).toBeVisible();
    expect(within(dialog).queryByText(/new channel/)).toBeNull();
    expect(calls(REFRESH)).toHaveLength(0);
    fireEvent.click(within(dialog).getByRole("button", { name: "Apply" }));
    await waitFor(() => expect(calls(REFRESH)).toHaveLength(1));
    expect(calls(REFRESH)[0]).toMatchObject({ query: { force: true } });
  });

  it("names a list whose channels all changed identity, and warns what applying it loses", async () => {
    serve({
      [GET_SOURCE]: () =>
        source({
          status: "held",
          status_code: "rekeyed",
          present_count: 200,
          channel_count: 200,
          held: { listed: 250, absent: 200, new: 250, since: "2026-01-02T09:00:00.000Z" },
        }),
    });
    open("/admin/live/sources/s1");

    expect(
      await screen.findByText(/All channels were replaced \(200 unlisted, 250 new\)/),
    ).toBeVisible();
    expect(screen.queryByText(/shorter/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Apply anyway" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Apply replaced channel list?")).toBeVisible();
    // New channels arrive as the source's setting says, on or off: the text states neither.
    expect(
      within(dialog).getByText(/250 new channels will be added using your New channels setting/),
    ).toBeVisible();
    expect(
      within(dialog).getByText(
        /Favorites, collections, numbers, and manual guide mappings stay on the old channels/,
      ),
    ).toBeVisible();
  });

  it("says a forced refresh that failed applied nothing, and arms no later one", async () => {
    serve({
      [GET_SOURCE]: () =>
        source({
          status: "held",
          status_code: "shrank",
          present_count: 200,
          held: { listed: 20, absent: 180, new: 0, since: "2026-01-02T09:00:00.000Z" },
        }),
      [REFRESH]: () => job("failed", { failure: "unreachable", forced: true }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Apply anyway" }));
    fireEvent.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Apply" }),
    );
    expect(await screen.findByText(/Refresh failed, so nothing was applied/)).toBeVisible();
  });

  it("says a refresh was held from its job", async () => {
    serve({
      [GET_SOURCE]: () => source({ present_count: 200, channel_count: 200 }),
      [REFRESH]: () =>
        job("succeeded", {
          held: {
            code: "shrank",
            from: 200,
            to: 20,
            absent: 180,
            new: 0,
            since: "2026-01-02T09:00:00.000Z",
          },
        }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Refresh now" }));
    expect(
      await screen.findByText(
        /would mark 180 of 200 channels as unlisted \(20 found\)\. Held to protect/,
      ),
    ).toBeVisible();
    expect(calls(REFRESH)[0]?.query).toBeUndefined();
  });

  it("offers the reload when someone else changed the source", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [PATCH_SOURCE]: () => {
        throw v2Problem(412, "precondition_failed", "changed");
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Mine" } });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    expect(await screen.findByText(/This source was modified elsewhere/)).toBeVisible();
  });

  it("treats a stream limit that cannot be sent as an unsaved edit, and says what is wrong with it", async () => {
    serve({ [GET_SOURCE]: () => source() });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    fireEvent.change(await screen.findByLabelText("Concurrent streams"), {
      target: { value: "0" },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    expect(await screen.findByText("Enter a whole number from 1 to 16.")).toBeVisible();
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
  });

  it("drops the result of a test that was running when the address was replaced", async () => {
    const run = "POST /api/v2/admin/tv/sources/{source_id}/test";
    let finish: (value: unknown) => void = () => {};
    serve({
      [GET_SOURCE]: () => source(),
      [run]: () => new Promise((resolve) => (finish = resolve)),
      [PATCH_SOURCE]: () => source({ etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByText("Source settings"));
    fireEvent.click(await screen.findByRole("button", { name: "Test connection" }));
    fireEvent.click(screen.getByRole("button", { name: "Replace" }));
    fireEvent.change(screen.getByLabelText("Source URL"), {
      target: { value: "https://example.test/b" },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    finish({ ok: true, channel_count: 9, capacity: 0, rejected: [], truncated: false });
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Test connection" })).toBeEnabled(),
    );
    expect(screen.queryByText("Connected: 9 channels found.")).toBeNull();
  });

  it("says whether the source itself or a channel on its list may not be reached", async () => {
    let channels = 0;
    serve({
      [GET_SOURCE]: () => source(),
      "POST /api/v2/admin/tv/sources/{source_id}/test": () => ({
        ok: false,
        failure: "blocked_address",
        channel_count: channels,
        capacity: 0,
        rejected: [],
      }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    fireEvent.click(await screen.findByRole("button", { name: "Test connection" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      /^Address is blocked by server network policy/,
    );
    channels = 12;
    fireEvent.click(screen.getByRole("button", { name: "Test connection" }));
    expect(
      await screen.findByText(
        /^Channel list loaded, but one or more channels use addresses this server isn’t allowed to reach/,
      ),
    ).toBeVisible();
  });

  it("says what a playlist without channels lists instead", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      "POST /api/v2/admin/tv/sources/{source_id}/test": () => ({
        ok: false,
        failure: "no_channels",
        channel_count: 0,
        capacity: 0,
        // The second is a reason this build does not know.
        rejected: [
          { reason: "stored_file", count: 1200 },
          { reason: "other_host", count: 3 },
        ],
        truncated: false,
      }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    fireEvent.click(await screen.findByRole("button", { name: "Test connection" }));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Source returned no channels.");
    expect(within(alert).getAllByRole("listitem")).toHaveLength(1);
    expect(within(alert).getByText("1,200 movies and episodes skipped")).toBeVisible();
  });

  it("offers the private network switch for a playlist file too: its streams may be on one", async () => {
    serve({ [GET_SOURCE]: () => source(), [PATCH_SOURCE]: () => source({ etag: '"s2"' }) });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Replace" }));
    fireEvent.click(screen.getByRole("radio", { name: "File on server" }));
    fireEvent.change(screen.getByLabelText("File path"), { target: { value: "lists/home.txt" } });
    fireEvent.click(screen.getByRole("checkbox", { name: "Allow private network addresses" }));
    expect(screen.queryByLabelText("Request headers (optional)")).toBeNull();
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({
      playlist: { file: "lists/home.txt", allow_private: true },
    });
  });

  it("says where a playlist source's request headers are sent", async () => {
    serve({ [GET_SOURCE]: () => source() });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    fireEvent.click(await screen.findByRole("button", { name: "Replace" }));
    expect(
      screen.getByText(
        /Sent to the playlist and stream hosts \(dropped on cross-host redirects; sent unencrypted over plain HTTP\)/,
      ),
    ).toBeVisible();
  });

  it("shows a tuner's stream limit without letting it be typed", async () => {
    serve({ [GET_SOURCE]: () => source({ kind: "tuner", stream_limit: 4 }) });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    expect(
      await screen.findByText(/Read from the tuner’s hardware limit on each refresh/),
    ).toBeVisible();
    expect(screen.queryByRole("textbox", { name: "Concurrent streams" })).toBeNull();
  });
});
