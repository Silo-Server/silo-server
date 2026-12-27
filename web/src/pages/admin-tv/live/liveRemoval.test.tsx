// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2, V2ProblemError } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  calls,
  channel,
  CHANNELS,
  GET_SOURCE,
  open,
  page,
  PATCH_SOURCE,
  REFRESH,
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
afterEach(cleanup);

const DAYS = "Remove unlisted channels after (days)";
const HEAVY = "Apply large changes automatically";
const SOURCES = "GET /api/v2/admin/tv/sources";
const DAY = 86_400;
const REMOVAL_DUE = "GET /api/v2/admin/tv/sources/{source_id}/removal-due";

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

describe("whether a source's programs get a type worked out", () => {
  it("is on until turned off, and says that turning it off removes them", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [PATCH_SOURCE]: () => source({ infer_program_kinds: false, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));
    const detect = await screen.findByRole("switch", {
      name: "Detect program types automatically",
    });
    expect(detect).toBeChecked();
    expect(detect).toHaveAccessibleDescription(/removes every type found this way/);
    fireEvent.click(detect);
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({ infer_program_kinds: false });
  });
});

describe("what a source does with channels it stops listing", () => {
  it("keeps them seven days unless told otherwise, and says what holding refreshes protects", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [REMOVAL_DUE]: () => ({ removal_due_count: 0 }),
      [PATCH_SOURCE]: () =>
        source({ remove_unlisted_after_days: 0, changes_heavily: true, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    const days = await screen.findByLabelText(DAYS);
    expect(days).toHaveValue("7");
    expect(screen.getByText(/partial refresh removes missing channels immediately/)).toBeVisible();
    fireEvent.change(days, { target: { value: "0" } });
    fireEvent.click(screen.getByRole("switch", { name: HEAVY }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({
      remove_unlisted_after_days: 0,
      changes_heavily: true,
    });
  });

  it("refuses days outside 0 to 365, and sends nothing", async () => {
    serve({ [GET_SOURCE]: () => source() });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    fireEvent.change(await screen.findByLabelText(DAYS), { target: { value: "366" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Enter a whole number of days from 0 to 365.")).toBeVisible();
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
  });

  it("says when a channel the source no longer lists is removed, as the server counts it", async () => {
    serve({
      [GET_SOURCE]: () => source({ enabled: true }),
      [CHANNELS]: () =>
        page([
          channel(1, { present: false, removal_in_seconds: 5 * DAY - 60 }),
          channel(2, { present: false, removal_in_seconds: 0 }),
        ]),
    });
    open("/admin/live/sources/s1");

    expect(await screen.findByText("Unlisted (removes in 5 days)")).toBeVisible();
    expect(screen.getByText("Unlisted (due for removal)")).toBeVisible();
  });

  it("says a source that is off keeps the channels it no longer lists", async () => {
    serve({
      [GET_SOURCE]: () => source({ enabled: false }),
      [CHANNELS]: () => page([channel(1, { present: false, removal_in_seconds: 0 })]),
    });
    open("/admin/live/sources/s1");

    expect(await screen.findByText("Unlisted (kept while source is disabled)")).toBeVisible();
    expect(screen.queryByText(/Unlisted \((removes|due)/)).toBeNull();
  });

  it("warns, as a source is turned on, of the channels it no longer lists whose days are up", async () => {
    serve({ [SOURCES]: () => page([source({ enabled_count: 2, removal_due_count: 3 })]) });
    open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("switch", { name: "Enable Example provider" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(
      await within(confirm).findByText(
        /3 unlisted channels are past their removal window\. The first refresh keeps them/,
      ),
    ).toBeVisible();
  });

  it("says what applying a held refresh removes, and when", async () => {
    for (const [days, said] of [
      [0, /the next refresh that omits them removes them/],
      [7, /Channels still unlisted after 7 days of successful refreshes will be removed/],
    ] as const) {
      serve({
        [GET_SOURCE]: () =>
          source({
            remove_unlisted_after_days: days,
            status: "held",
            status_code: "shrank",
            present_count: 200,
            channel_count: 200,
            held: { listed: 20, absent: 180, new: 0, since: "2026-01-02T09:00:00.000Z" },
          }),
        [REFRESH]: () => ({}),
      });
      open("/admin/live/sources/s1");
      fireEvent.click(await screen.findByRole("button", { name: "Apply anyway" }));
      const dialog = await screen.findByRole("alertdialog");
      expect(within(dialog).getByText(/No channels are removed immediately/)).toBeVisible();
      expect(within(dialog).getByText(said)).toBeVisible();
      cleanup();
    }
  });

  it("asks before a lower window makes channels due, says how many, and saves once confirmed", async () => {
    serve({
      [GET_SOURCE]: () => source({ enabled: true }),
      [REMOVAL_DUE]: () => ({ removal_due_count: 4 }),
      [PATCH_SOURCE]: () => source({ enabled: true, remove_unlisted_after_days: 2, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText(DAYS), { target: { value: "2" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(
      within(confirm).getByText(/4 unlisted channels are already past the new removal window/),
    ).toBeVisible();
    expect(
      within(confirm).getByText(
        /the next refresh while enabled keeps them, and the following one removes them/,
      ),
    ).toBeVisible();
    expect(calls(REMOVAL_DUE)[0]!.query).toEqual({ remove_unlisted_after_days: 2 });
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
    fireEvent.click(within(confirm).getByRole("button", { name: "Save and remove sooner" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({ remove_unlisted_after_days: 2 });
  });

  it("says, lowering the window to 0, that a channel goes at the first refresh that counts without it", async () => {
    serve({
      [GET_SOURCE]: () => source({ enabled: true }),
      [REMOVAL_DUE]: () => ({ removal_due_count: 1 }),
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText(DAYS), { target: { value: "0" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(
      within(confirm).getByText(
        /At 0 days, unlisted channels are removed on the first missed refresh/,
      ),
    ).toBeVisible();
    expect(
      within(confirm).getByText(/Saving resets the counter for 1 currently unlisted channel/),
    ).toBeVisible();
  });

  it("holds the save while it counts what a lower window makes due", async () => {
    let answer: (body: { removal_due_count: number }) => void = () => {};
    serve({
      [GET_SOURCE]: () => source({ enabled: true }),
      [REMOVAL_DUE]: () => new Promise((resolve) => (answer = resolve)),
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText(DAYS), { target: { value: "2" } });
    const save = screen.getByRole("button", { name: "Save" });
    fireEvent.click(save);
    await waitFor(() => expect(calls(REMOVAL_DUE)).toHaveLength(1));
    fireEvent.click(save);
    expect(calls(REMOVAL_DUE)).toHaveLength(1);
    answer({ removal_due_count: 4 });
    expect(await screen.findByRole("alertdialog")).toBeVisible();
    expect(calls(REMOVAL_DUE)).toHaveLength(1);
  });

  it("says when channels it no longer lists are not being removed because its refreshes fail", async () => {
    serve({ [GET_SOURCE]: () => source({ enabled: true, removal_stalled: true }) });
    open("/admin/live/sources/s1");

    expect(
      await screen.findByText(
        "Unlisted channel cleanup is paused because recent refreshes failed or were held.",
      ),
    ).toBeVisible();
    cleanup();

    vi.mocked(v2).mockReset();
    serve({ [GET_SOURCE]: () => source({ enabled: true }) });
    open("/admin/live/sources/s1");
    await screen.findByLabelText(DAYS);
    expect(screen.queryByText(/cleanup is paused/)).toBeNull();
  });

  it("saves a lower window at once when it makes nothing due, and a higher one without asking", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [REMOVAL_DUE]: () => ({ removal_due_count: 0 }),
      [PATCH_SOURCE]: () => source({ remove_unlisted_after_days: 3, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText(DAYS), { target: { value: "3" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    cleanup();

    vi.mocked(v2).mockReset();
    serve({
      [GET_SOURCE]: () => source(),
      [PATCH_SOURCE]: () => source({ remove_unlisted_after_days: 30, etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");
    fireEvent.change(await screen.findByLabelText(DAYS), { target: { value: "30" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(REMOVAL_DUE)).toHaveLength(0);
  });

  it("names the days among the unsaved changes, and shows a refusal of them once, by the field", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [PATCH_SOURCE]: () => {
        throw refusal("body.remove_unlisted_after_days", "is not a window this server keeps");
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText(DAYS), { target: { value: "366" } });
    expect(await screen.findByText("Unsaved: Details")).toBeVisible();
    fireEvent.change(screen.getByLabelText(DAYS), { target: { value: "30" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(await screen.findAllByText("is not a window this server keeps")).toHaveLength(1);
  });

  it("clears the days error when the edit is discarded", async () => {
    serve({ [GET_SOURCE]: () => source() });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByText("Source settings"));

    const days = await screen.findByLabelText(DAYS);
    fireEvent.change(days, { target: { value: "366" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Enter a whole number of days from 0 to 365.")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Discard" }));
    await waitFor(() => expect(days).toHaveValue("7"));
    expect(days).not.toHaveAttribute("aria-invalid");
    expect(screen.queryByText("Enter a whole number of days from 0 to 365.")).toBeNull();
  });
});
