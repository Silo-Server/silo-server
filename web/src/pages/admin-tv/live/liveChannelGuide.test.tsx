// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvSourceChannel } from "@/api/v2/adminTvLive";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  BULK,
  calls,
  channel,
  CHANNELS,
  GET_SOURCE,
  guideSource,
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
  vi.mocked(toast.success).mockReset();
});
afterEach(cleanup);

describe("the guide of a source's channel", () => {
  it("says why a channel whose guide id other channels share has no guide", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () =>
        page([
          channel(1, {
            guide_id: "kids.example",
            guide: {
              match: "shared_guide_id",
              channel_key: "kids.example",
              placeholder_seconds: 3600,
            },
          }),
        ]),
    });
    open("/admin/live/sources/s1");

    const labels = await screen.findAllByText("Shared guide ID");
    expect(labels.length).toBeGreaterThan(0);
    for (const label of labels) {
      expect(label).toHaveAttribute(
        "title",
        "This guide ID is shared by unrelated channels, so automatic matching was skipped. Select a guide channel manually.",
      );
    }
  });

  it("shows a match value it does not know as no match", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () =>
        page([
          channel(1, {
            guide: {
              match: "from_a_later_server" as AdminTvSourceChannel["guide"]["match"],
              placeholder_seconds: 3600,
            },
          }),
        ]),
    });
    open("/admin/live/sources/s1");

    expect((await screen.findAllByText("No match")).length).toBeGreaterThan(0);
  });

  it("says in the channel editor why a channel whose guide id other channels share has no guide", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () =>
        page([
          channel(1, {
            guide_id: "kids.example",
            guide: {
              match: "shared_guide_id",
              channel_key: "kids.example",
              placeholder_seconds: 3600,
            },
          }),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () => page([guideSource()]),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels": () => page([]),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    expect(
      within(dialog).getByText(
        "This guide ID is shared by unrelated channels, so automatic matching was skipped. Select a guide channel manually.",
      ),
    ).toBeVisible();
  });

  it("maps a channel to a guide channel chosen by hand, under the channel's validator", async () => {
    const guide = "PUT /api/v2/admin/tv/channels/{channel_id}/guide";
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () => page([channel(1, { guide_id: "one.example" })]),
      "GET /api/v2/admin/tv/guide-sources": () => page([guideSource()]),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels": () =>
        page([
          { key: "one.example", display_names: ["One"] },
          { key: "uno.example", display_names: ["Uno"] },
        ]),
      [guide]: () => channel(1),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    await waitFor(() =>
      expect(within(dialog).getByRole("radio", { name: "Select guide channel" })).toBeEnabled(),
    );
    fireEvent.click(within(dialog).getByRole("radio", { name: "Select guide channel" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    expect(await within(dialog).findByText("Select a guide channel.")).toBeVisible();
    fireEvent.change(within(dialog).getByRole("searchbox", { name: "Search guide channels" }), {
      target: { value: "uno" },
    });
    fireEvent.click(await within(dialog).findByRole("radio", { name: /Uno/ }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(guide)).toHaveLength(1));
    expect(calls(guide)[0]).toMatchObject({
      path: { channel_id: "ch-1" },
      body: {
        match: "override",
        guide_source_id: "g1",
        channel_key: "uno.example",
        placeholder_seconds: 3600,
      },
      headers: { "If-Match": '"e1"' },
    });
  });

  it("offers only guide sources that are on to choose a guide channel from", async () => {
    const listed: string[] = [];
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () => page([channel(1)]),
      "GET /api/v2/admin/tv/guide-sources": () =>
        page([
          guideSource({ id: "g1", name: "Old guide", enabled: false }),
          guideSource({ id: "g2", name: "Example guide" }),
        ]),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels": (options) => {
        listed.push((options.path as { guide_source_id: string }).guide_source_id);
        return page([]);
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    await waitFor(() =>
      expect(within(dialog).getByRole("radio", { name: "Select guide channel" })).toBeEnabled(),
    );
    fireEvent.click(within(dialog).getByRole("radio", { name: "Select guide channel" }));
    fireEvent.click(within(dialog).getByRole("combobox", { name: "Guide source" }));
    const options = await screen.findAllByRole("option");
    expect(options.map((option) => option.textContent)).toEqual(["Example guide"]);
    expect(options[0]!.closest('[data-slot="select-content"]')?.className).toContain(
      "[data-slot=select-item]",
    );
    fireEvent.click(options[0]!);
    fireEvent.change(within(dialog).getByRole("searchbox", { name: "Search guide channels" }), {
      target: { value: "uno" },
    });
    await waitFor(() => expect(listed).toContain("g2"));
    expect(listed).not.toContain("g1");
  });

  it("does not repeat a rename that landed when the guide write after it failed", async () => {
    const guide = "PUT /api/v2/admin/tv/channels/{channel_id}/guide";
    let guideWrites = 0;
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () => page([channel(1)]),
      [BULK]: () => page([{ id: "ch-1", etag: '"renamed"', warnings: [] }]),
      [guide]: () => {
        if (guideWrites++ === 0) throw v2Problem(503, "unavailable", "Try again.");
        return channel(1);
      },
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "One" } });
    fireEvent.click(within(dialog).getByRole("radio", { name: "No guide" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    expect(await within(dialog).findByRole("alert")).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(guide)).toHaveLength(2));
    expect(calls(BULK)).toHaveLength(1);
    expect(calls(guide)[1]).toMatchObject({ headers: { "If-Match": '"renamed"' } });
  });

  it("renames a channel, then sets its guide under the validator the rename answered", async () => {
    const guide = "PUT /api/v2/admin/tv/channels/{channel_id}/guide";
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () => page([channel(1)]),
      [BULK]: () => page([{ id: "ch-1", etag: '"renamed"', warnings: [] }]),
      [guide]: () => channel(1),
    });
    open("/admin/live/sources/s1");

    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "One" } });
    fireEvent.click(within(dialog).getByRole("radio", { name: "No guide" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(guide)).toHaveLength(1));
    expect((calls(BULK)[0]!.body as { items: unknown[] }).items).toEqual([
      { id: "ch-1", etag: '"e1"', name: "One" },
    ]);
    expect(calls(guide)[0]).toMatchObject({
      body: { match: "off" },
      headers: { "If-Match": '"renamed"' },
    });
  });
});
