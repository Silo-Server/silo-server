// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  calls,
  channel,
  GET_SOURCE,
  guideSource,
  job,
  open,
  page,
  serve,
  source,
} from "./liveAdmin.test-support";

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

describe("the sources page", () => {
  it("lists channel sources and guide sources with their state, and who is watching", async () => {
    serve({
      "GET /api/v2/admin/tv/sources": () =>
        page([
          source(),
          source({
            id: "s2",
            name: "Roof",
            kind: "tuner",
            status: "failed",
            status_code: "unreachable",
          }),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () => page([guideSource()]),
      // The channel with a stream open is read by its id; the lineup is not.
      "GET /api/v2/admin/tv/channels/{channel_id}": () => ({
        id: "ch-1",
        name: "News One",
        etag: '"c1"',
      }),
      "GET /api/v2/admin/tv/streams": () => ({
        ingests: [
          {
            id: "i1",
            channel_id: "ch-1",
            source_id: "s1",
            owner_id: "a",
            state: "ready",
            started_at: "2026-01-02T09:00:00.000Z",
            transcoding: true,
            interlaced: false,
          },
        ],
        viewers: [
          {
            session_id: "v1",
            channel_id: "ch-1",
            ingest_id: "i1",
            user_id: "5",
            profile_id: "p",
            state: "ready",
            paused: false,
            started_at: "2026-01-02T09:00:00.000Z",
            timeshift_window_seconds: 0,
          },
        ],
        scratch_bytes: 0,
        scratch_budget_bytes: 0,
      }),
    });
    open("/admin/live/sources");

    // The row's link, and who is watching's link to the source.
    for (const link of await screen.findAllByRole("link", { name: /Example provider/ })) {
      expect(link).toHaveAttribute("href", "/admin/live/sources/s1");
    }
    expect(screen.getByText("Could not reach the source.")).toBeVisible();
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Guides/ }));
    expect(await screen.findByRole("link", { name: /Example guide/ })).toHaveAttribute(
      "href",
      "/admin/live/guide-sources/g1",
    );
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Active streams/ }));
    expect(await screen.findByText("News One")).toBeVisible();
    expect(screen.getByRole("link", { name: /Example provider/ })).toHaveAttribute(
      "href",
      "/admin/live/sources/s1",
    );
    expect(screen.getByText("Watched by sam")).toBeVisible();
    expect(screen.getByText("Transcoding")).toBeVisible();
  });

  it("names every source that holds a refresh, with a link to apply it", async () => {
    serve({
      "GET /api/v2/admin/tv/sources": () =>
        page([
          source({
            status: "held",
            status_code: "shrank",
            present_count: 200,
            held: { listed: 20, absent: 180, new: 0, since: "2026-01-02T09:00:00.000Z" },
          }),
          source({ id: "s2", name: "Roof", kind: "tuner" }),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () =>
        page([
          guideSource({
            status: "held",
            status_code: "shrank",
            channel_count: 30,
            program_count: 1200,
            held: { channels: 3, programs: 120, since: "2026-01-02T09:00:00.000Z" },
          }),
        ]),
    });
    open("/admin/live/sources");

    const notice = await screen.findByText(/2 refreshes are held/);
    const box = notice.closest("[role=status]") as HTMLElement;
    expect(within(box).getByText(/open a source to review/)).toBeVisible();
    expect(within(box).getByRole("link", { name: "Example provider" })).toHaveAttribute(
      "href",
      "/admin/live/sources/s1",
    );
    expect(within(box).getByRole("link", { name: "Example guide" })).toHaveAttribute(
      "href",
      "/admin/live/guide-sources/g1",
    );
    expect(within(box).queryByRole("link", { name: "Roof" })).toBeNull();
    expect(within(box).getByText(/180 of 200 channels as unlisted/)).toBeVisible();
  });

  it("raises no held notice while nothing is held", async () => {
    serve({
      "GET /api/v2/admin/tv/sources": () => page([source()]),
      "GET /api/v2/admin/tv/guide-sources": () => page([guideSource()]),
    });
    open("/admin/live/sources");

    expect(await screen.findByRole("link", { name: /^Example provider/ })).toBeVisible();
    expect(screen.queryByText(/refreshes? (is|are) held/)).toBeNull();
  });

  it("says a source works again while its page is open, and keeps what is typed in its form", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const failed = source({
      enabled: true,
      status: "failed",
      status_code: "file_not_found",
      consecutive_failures: 5,
      failing_since: "2026-01-02T09:00:00.000Z",
      last_refresh_at: "2026-01-02T09:00:00.000Z",
      next_retry_at: "2026-01-02T09:05:00.000Z",
    });
    let listed = failed;
    serve({
      [GET_SOURCE]: () => failed,
      "GET /api/v2/admin/tv/sources": () => page([listed]),
    });
    open("/admin/live/sources/s1");
    expect(await screen.findByText(/^Failing since/)).toBeVisible();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Mine" } });
    // The file is back, and the server's own next try finds it.
    listed = source({ enabled: true, last_refresh_at: "2026-01-02T09:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Last refresh succeeded")).toBeVisible();
    expect(screen.queryByText("Next retry")).toBeNull();
    expect(screen.getByLabelText("Name")).toHaveValue("Mine");
  });

  it("shows the channels a refresh the server ran by itself brought", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let listed = source({
      enabled: true,
      status: "never_refreshed",
      channel_count: 0,
      present_count: 0,
      unmapped_count: 0,
    });
    const opened = listed;
    serve({
      [GET_SOURCE]: () => opened,
      "GET /api/v2/admin/tv/sources": () => page([listed]),
      "GET /api/v2/admin/tv/sources/{source_id}/channels": () =>
        page(listed.channel_count > 0 ? [channel(1)] : []),
    });
    open("/admin/live/sources/s1");
    expect(await screen.findByText("Not refreshed yet")).toBeVisible();

    listed = source({ enabled: true, last_refresh_at: "2026-01-02T09:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Last refresh succeeded")).toBeVisible();
    expect(await screen.findByText("Channel 1")).toBeVisible();
  });

  it("shows the channels each refresh of a guide the server ran by itself brought", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let listed = guideSource({ status: "never_refreshed", channel_count: 0, program_count: 0 });
    let named = "First";
    const opened = listed;
    serve({
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => opened,
      "GET /api/v2/admin/tv/guide-sources": () => page([listed]),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels": () =>
        page([{ key: "one", display_names: [named] }]),
    });
    open("/admin/live/guide-sources/g1");
    expect(await screen.findByText(/^Not refreshed yet\. Refresh this guide source/)).toBeVisible();

    listed = guideSource({ last_refresh_at: "2026-01-02T09:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("First")).toBeVisible();
    expect(screen.queryByText(/^Not refreshed yet/)).toBeNull();

    named = "Second";
    listed = guideSource({ last_refresh_at: "2026-01-02T21:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Second")).toBeVisible();
  });

  it("keeps the sources on screen when reading them again fails", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let fail = false;
    serve({
      "GET /api/v2/admin/tv/sources": () => {
        if (fail) throw v2Problem(503, "unavailable", "Try again.");
        return page([source()]);
      },
    });
    open("/admin/live/sources");
    expect(await screen.findByRole("link", { name: /^Example provider/ })).toBeVisible();

    fail = true;
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Could not load sources.")).toBeVisible();
    expect(screen.getByRole("link", { name: /^Example provider/ })).toBeVisible();
  });

  it("offers a retry when what is being watched cannot be read", async () => {
    let fail = true;
    serve({
      "GET /api/v2/admin/tv/streams": () => {
        if (fail) throw v2Problem(503, "unavailable", "Try again.");
        return { ingests: [], viewers: [], scratch_bytes: 0, scratch_budget_bytes: 0 };
      },
    });
    open("/admin/live/sources");
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Active streams/ }));

    expect(await screen.findByText("Could not load active streams.")).toBeVisible();
    fail = false;
    fireEvent.click(
      within(screen.getByText("Could not load active streams.").parentElement!).getByRole(
        "button",
        { name: "Retry" },
      ),
    );
    expect(await screen.findByText("No active live streams.")).toBeVisible();
  });

  it("adds a playlist source from an address, with no upload and the two required help texts", async () => {
    serve({
      "POST /api/v2/admin/tv/sources/test": () => ({
        ok: true,
        channel_count: 631,
        capacity: 0,
        rejected: [
          { reason: "duplicate", count: 2 },
          { reason: "stored_file", count: 250000 },
        ],
        truncated: false,
      }),
      "POST /api/v2/admin/tv/sources": () => source({ id: "s9" }),
      [GET_SOURCE]: () => source({ id: "s9", status: "never_refreshed", channel_count: 0 }),
      "POST /api/v2/admin/tv/sources/{source_id}/refresh": () => job("queued"),
      "GET /api/v2/admin/tv/jobs/{job_id}": () => job("queued"),
    });
    const router = open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("button", { name: "Add source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    expect(
      within(dialog).getByText(/reach any private address on this server’s network/),
    ).toBeVisible();
    expect(
      within(dialog).getByText(/keep their combined limits within that account’s limit/),
    ).toBeVisible();
    expect(dialog.querySelector('input[type="file"]')).toBeNull();

    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await within(dialog).findByText("Enter a name.")).toBeVisible();
    fireEvent.change(within(dialog).getByLabelText("Name"), {
      target: { value: "Example provider" },
    });
    fireEvent.change(within(dialog).getByLabelText("Source URL"), {
      target: { value: "https://example.test/list" },
    });
    fireEvent.change(within(dialog).getByLabelText("Concurrent streams"), {
      target: { value: "2" },
    });

    fireEvent.click(within(dialog).getByRole("button", { name: "Test connection" }));
    expect(await within(dialog).findByText("Connected: 631 channels found.")).toBeVisible();
    expect(within(dialog).getByText("2 duplicate entries")).toBeVisible();
    expect(within(dialog).getByText("250,000 movies and episodes skipped")).toBeVisible();
    expect(calls("POST /api/v2/admin/tv/sources/test")[0]!.body).toEqual({
      kind: "playlist",
      playlist: { url: "https://example.test/list" },
    });

    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    // A guide is offered next; its channels are read meanwhile. The dialog has
    // the focus the button had, and its new title.
    const skip = await within(dialog).findByRole("button", { name: "Skip for now" });
    await waitFor(() => expect(dialog).toHaveFocus());
    expect(dialog).toHaveAccessibleName("Add a guide");
    fireEvent.click(skip);
    await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/sources/s9"));
    expect(calls("POST /api/v2/admin/tv/sources")[0]!.body).toEqual({
      kind: "playlist",
      name: "Example provider",
      enabled: true,
      stream_limit: 2,
      playlist: { url: "https://example.test/list" },
    });
    expect(calls("POST /api/v2/admin/tv/sources/{source_id}/refresh").length).toBeGreaterThan(0);
    expect(calls("POST /api/v2/admin/tv/guide-sources")).toHaveLength(0);
  });

  it("says an address was added before once it is typed, and asks the server, which alone can tell", async () => {
    const LOOKUP = "POST /api/v2/admin/tv/sources/lookup";
    serve({
      "GET /api/v2/admin/tv/sources": () => page([source()]),
      [LOOKUP]: ({ body }) =>
        (body as { url: string }).url === "https://example.test/list?u=1"
          ? { id: source().id }
          : {},
    });
    open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    const type = (value: string) =>
      fireEvent.change(within(dialog).getByLabelText("Source URL"), { target: { value } });
    const said = () => within(dialog).queryByText(/^Already added as/);

    // The same provider, another list: no warning. Half an address is not asked about.
    type("https://");
    type("https://example.test/list?u=2");
    await waitFor(() => expect(calls(LOOKUP)).toHaveLength(1));
    expect(said()).toBeNull();
    type("https://example.test/list?u=1");
    await waitFor(() => expect(said()).toHaveTextContent(`Already added as ${source().name}.`));
    // It is about the address it was asked for, and goes with it.
    type("https://example.test/list?u=12");
    expect(said()).toBeNull();
  });

  it.each([
    ["the server has no folder", {}, /No TV import folder is configured/],
    ["it has one", { import_dir: "/tv-import" }, /in \/tv-import/],
  ])("says where to put a file when %s", async (_, settings, said) => {
    serve({
      "GET /api/v2/admin/tv/settings": () => ({
        etag: '"s"',
        enabled: true,
        live_enabled: true,
        ...settings,
      }),
    });
    open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    fireEvent.click(within(dialog).getByRole("radio", { name: "File on server" }));
    expect(await within(dialog).findByText(said)).toBeVisible();
  });

  it("names a file in the import folder instead of an address", async () => {
    serve({
      "POST /api/v2/admin/tv/guide-sources": () => guideSource({ id: "g9" }),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => guideSource({ id: "g9" }),
    });
    open("/admin/live/sources");
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Guides/ }));

    fireEvent.click(await screen.findByRole("button", { name: "Add guide source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Guide" } });
    fireEvent.click(within(dialog).getByRole("radio", { name: "File on server" }));
    fireEvent.change(within(dialog).getByLabelText("File path"), {
      target: { value: "../guide.xml" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await within(dialog).findByText(/Enter a path inside the import folder/)).toBeVisible();
    fireEvent.change(within(dialog).getByLabelText("File path"), {
      target: { value: "guides/home.xml" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(calls("POST /api/v2/admin/tv/guide-sources")).toHaveLength(1));
    expect(calls("POST /api/v2/admin/tv/guide-sources")[0]!.body).toEqual({
      name: "Guide",
      enabled: true,
      file: "guides/home.xml",
    });
  });
});
