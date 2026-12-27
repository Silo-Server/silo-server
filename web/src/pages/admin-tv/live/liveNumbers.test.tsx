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
  tvInvalidated.mockReset();
});
afterEach(cleanup);

const chooseListOrder = async () => {
  fireEvent.click(await screen.findByRole("combobox", { name: "Channel numbers" }));
  fireEvent.click(await screen.findByRole("option", { name: "Number in list order" }));
};

describe("numbering a source's channels in list order", () => {
  it("asks before a save that numbers the channels again, says how many, and reads the channels again", async () => {
    serve({
      [GET_SOURCE]: () => source({ channel_count: 3 }),
      [PATCH_SOURCE]: () => source({ number_mode: "list_order", etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    await chooseListOrder();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText(/Renumbers 3 channels starting from 1/)).toBeVisible();
    expect(calls(PATCH_SOURCE)).toHaveLength(0);
    fireEvent.click(within(confirm).getByRole("button", { name: "Renumber channels" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(calls(PATCH_SOURCE)[0]!.body).toEqual({ number_mode: "list_order" });
    await waitFor(() => expect(tvInvalidated).toHaveBeenCalled());
  });

  it("asks before a new first number, but not for an edit that numbers nothing", async () => {
    serve({
      [GET_SOURCE]: () => source({ number_mode: "list_order", channel_count: 3 }),
      [PATCH_SOURCE]: (options) =>
        source({ number_mode: "list_order", etag: '"s2"', ...(options.body as object) }),
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(screen.queryByRole("alertdialog")).toBeNull();

    fireEvent.change(screen.getByLabelText("Starting number"), { target: { value: "50" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText(/from 50/)).toBeVisible();
    fireEvent.click(within(confirm).getByRole("button", { name: "Renumber channels" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(2));
    expect(calls(PATCH_SOURCE)[1]!.body).toEqual({ number_start: 50 });
  });

  it("does not ask for a source with no channels yet", async () => {
    serve({
      [GET_SOURCE]: () => source({ channel_count: 0, present_count: 0 }),
      [PATCH_SOURCE]: () => source({ number_mode: "list_order", etag: '"s2"' }),
    });
    open("/admin/live/sources/s1");

    await chooseListOrder();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("counts a first number that cannot be sent as an unsaved detail", async () => {
    serve({ [GET_SOURCE]: () => source({ number_mode: "list_order" }) });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText("Starting number"), { target: { value: "0" } });
    expect(await screen.findByText("Unsaved: Details")).toBeVisible();
  });

  it("says a refused first number once, under its field", async () => {
    serve({
      [GET_SOURCE]: () => source({ number_mode: "list_order", channel_count: 0, present_count: 0 }),
      [PATCH_SOURCE]: () => {
        throw refusal("body.number_start", "numbers the source past the last number");
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.change(await screen.findByLabelText("Starting number"), {
      target: { value: "900000" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(PATCH_SOURCE)).toHaveLength(1));
    expect(await screen.findAllByText("numbers the source past the last number")).toHaveLength(1);
  });

  it("offers the source's number in source mode only, and in list order says how to give a channel back", async () => {
    serve({
      [GET_SOURCE]: () => source({ number_mode: "list_order" }),
      [CHANNELS]: () => page([channel(1, { number: "1", source_number: "500" })]),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).queryByRole("button", { name: "Use source number" })).toBeNull();
    expect(
      within(dialog).getByText(/Leave blank to auto-assign the next available number/),
    ).toBeVisible();
  });

  it("offers the source's number in source mode", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () => page([channel(1, { number: "1", source_number: "500" })]),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("button", { name: "Use source number" })).toBeVisible();
    expect(within(dialog).queryByText(/Leave blank to auto-assign/)).toBeNull();
  });
});
