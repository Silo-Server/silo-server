// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvGuideSuggestion } from "@/api/v2/adminTvLive";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import { GuidePicker } from "./GuidePicker";
import {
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

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
  vi.mocked(toast.success).mockReset();
});
afterEach(cleanup);

const SUGGESTIONS = "GET /api/v2/admin/tv/channels/{channel_id}/guide-suggestions";
const GUIDE_SOURCES = "GET /api/v2/admin/tv/guide-sources";
const GUIDE_CHANNELS = "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels";
const PUT_GUIDE = "PUT /api/v2/admin/tv/channels/{channel_id}/guide";

const suggestion = (over: Partial<AdminTvGuideSuggestion>): AdminTvGuideSuggestion => ({
  guide_source_id: "g1",
  channel_key: "alpha.example",
  display_names: ["Alpha Sports"],
  reason: "similar",
  ...over,
});

function serveGuide(extra: Parameters<typeof serve>[0] = {}) {
  serve({
    [GET_SOURCE]: () => source(),
    [CHANNELS]: () =>
      page([channel(1, { name: "Alpha Sports HD", guide_id: "alpha.example" }), channel(2)]),
    [GUIDE_SOURCES]: () => page([guideSource()]),
    [SUGGESTIONS]: () => ({
      items: [
        suggestion({ reason: "guide_id" }),
        suggestion({ channel_key: "alpha2.example", display_names: ["Alpha Sports 2"] }),
      ],
      partial: false,
    }),
    [PUT_GUIDE]: () => channel(1, { guide: { match: "override", placeholder_seconds: 3600 } }),
    ...extra,
  });
}

/** Opens the guide picker from a channel's guide cell. */
async function openPicker(name: string) {
  const [cell] = await screen.findAllByRole("button", {
    name: new RegExp(`Select guide for ${name}$`),
  });
  fireEvent.click(cell!);
  const picker = await screen.findByRole("dialog", { name: `Guide for ${name}` });
  // Opening the picker and reading its suggestions maps nothing.
  expect(calls(PUT_GUIDE)).toHaveLength(0);
  return picker;
}

const suggestions =
  (items: AdminTvGuideSuggestion[], partial = false) =>
  () => ({
    items,
    partial,
  });

describe("a channel's guide cell", () => {
  it("offers the closest guide channels and maps one in one click, under the channel's validator", async () => {
    serveGuide();
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    expect(calls(SUGGESTIONS)[0]).toMatchObject({ path: { channel_id: "ch-1" } });
    const offered = await within(picker).findAllByRole("button", { name: /Alpha Sports/ });
    expect(offered.map((button) => button.textContent)).toEqual([
      expect.stringContaining("Guide ID match"),
      expect.stringContaining("Similar name"),
    ]);
    expect(calls(GUIDE_CHANNELS)).toHaveLength(0);
    expect(calls(PUT_GUIDE)).toHaveLength(0);

    fireEvent.click(within(picker).getByRole("button", { name: /Alpha Sports 2/ }));
    await waitFor(() => expect(calls(PUT_GUIDE)).toHaveLength(1));
    // Only the guide channel changes: the placeholder length stays as set.
    expect(calls(PUT_GUIDE)[0]).toEqual(
      expect.objectContaining({
        path: { channel_id: "ch-1" },
        body: { match: "override", guide_source_id: "g1", channel_key: "alpha2.example" },
        headers: { "If-Match": '"e1"' },
      }),
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(toast.success).toHaveBeenCalledWith(
      "Alpha Sports HD mapped to Alpha Sports 2. Listings appear in about 5 minutes.",
    );
  });

  it("searches the guides and maps what it finds in one click", async () => {
    serveGuide({
      [SUGGESTIONS]: suggestions([]),
      [GUIDE_CHANNELS]: (options) =>
        (options.query as { q?: string }).q === "uno"
          ? page([{ key: "uno.example", display_names: ["Uno"] }])
          : page([]),
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Channel 2");
    expect(
      await within(picker).findByText("No close matches found. Try searching above."),
    ).toBeVisible();
    expect(calls(GUIDE_CHANNELS)).toHaveLength(0);
    fireEvent.change(within(picker).getByRole("searchbox", { name: "Search guide channels" }), {
      target: { value: "uno" },
    });
    fireEvent.click(await within(picker).findByRole("button", { name: /Uno/ }));
    await waitFor(() => expect(calls(PUT_GUIDE)).toHaveLength(1));
    expect(calls(PUT_GUIDE)[0]).toMatchObject({
      path: { channel_id: "ch-2" },
      body: { match: "override", guide_source_id: "g1", channel_key: "uno.example" },
    });
  });

  it("marks the guide channel the channel already uses", async () => {
    serveGuide({
      [CHANNELS]: () =>
        page([
          channel(1, {
            name: "Alpha Sports HD",
            guide: {
              match: "override",
              guide_source_id: "g1",
              channel_key: "alpha.example",
              placeholder_seconds: 3600,
            },
          }),
        ]),
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    const [current] = await within(picker).findAllByRole("button", { name: /Alpha Sports/ });
    expect(current).toHaveTextContent("Current");
  });

  it("says when the suggestions cannot be read, and keeps the search", async () => {
    serveGuide({
      [SUGGESTIONS]: () => {
        throw v2Problem(503, "unavailable", "Try again.");
      },
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    expect(await within(picker).findByText("Could not load suggestions.")).toBeVisible();
    expect(within(picker).getByRole("searchbox", { name: "Search guide channels" })).toBeVisible();
  });

  it("says the channel changed when its validator is stale, and maps nothing", async () => {
    serveGuide({
      [PUT_GUIDE]: () => {
        throw v2Problem(412, "precondition-failed", "Changed.");
      },
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    fireEvent.click(await within(picker).findByRole("button", { name: /Alpha Sports 2/ }));
    expect(
      await within(picker).findByText(
        "This channel was modified elsewhere. Review and select again.",
      ),
    ).toBeVisible();
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("names the cell by what it shows, so the visible text is in its name", async () => {
    serveGuide();
    open("/admin/live/sources/s1");

    const [cell] = await screen.findAllByRole("button", {
      name: /Select guide for Channel 2$/,
    });
    expect(cell).toHaveAccessibleName(/^No match/);
  });

  it("shows a guide id other channels share as shared, and offers no pick of it", async () => {
    serveGuide({
      [SUGGESTIONS]: suggestions([
        suggestion({ channel_key: "alpha2.example", display_names: ["Alpha Sports 2"] }),
        suggestion({
          channel_key: "harbor.example",
          display_names: ["Harbor City"],
          reason: "shared_guide_id",
        }),
      ]),
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    expect(
      await within(picker).findByText(
        "Guide ID is shared with other channels, so it isn’t suggested automatically.",
      ),
    ).toBeVisible();
    expect(within(picker).getByText("Harbor City")).toBeVisible();
    expect(within(picker).queryByRole("button", { name: /Harbor City/ })).toBeNull();
    expect(within(picker).getByRole("button", { name: /Alpha Sports 2/ })).toBeEnabled();
  });

  it("says when a guide was too large to compare its names", async () => {
    serveGuide({ [SUGGESTIONS]: suggestions([suggestion({ reason: "guide_id" })], true) });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    expect(
      await within(picker).findByText(
        "A guide is too large for name matching; only exact guide ID matches are shown from it.",
      ),
    ).toBeVisible();
  });

  it("keeps a picker opened again open when a pick from its earlier opening lands", async () => {
    let land: () => void = () => {};
    serveGuide({
      [PUT_GUIDE]: () =>
        new Promise((resolve) => {
          land = () => resolve(channel(1));
        }),
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    fireEvent.click(await within(picker).findByRole("button", { name: /Alpha Sports 2/ }));
    await waitFor(() => expect(calls(PUT_GUIDE)).toHaveLength(1));
    const [cell] = screen.getAllByRole("button", { name: /Select guide for Alpha Sports HD$/ });
    fireEvent.click(cell!);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    fireEvent.click(cell!);
    await screen.findByRole("dialog", { name: "Guide for Alpha Sports HD" });
    land();
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    expect(screen.getByRole("dialog", { name: "Guide for Alpha Sports HD" })).toBeVisible();
  });

  it("searches every guide that is on at once, and says which one a channel is from", async () => {
    serveGuide({
      [GUIDE_SOURCES]: () =>
        page([guideSource(), guideSource({ id: "g2", etag: '"g2"', name: "Second guide" })]),
      [SUGGESTIONS]: suggestions([]),
      [GUIDE_CHANNELS]: (options) =>
        (options.path as { guide_source_id: string }).guide_source_id === "g2"
          ? page([{ key: "uno.two", display_names: ["Uno 1"] }])
          : page([{ key: "uno.one", display_names: ["Uno 2"] }]),
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Channel 2");
    expect(within(picker).getByRole("combobox")).toHaveTextContent("All guides");
    fireEvent.change(within(picker).getByRole("searchbox", { name: "Search guide channels" }), {
      target: { value: "uno" },
    });
    const found = await within(picker).findAllByRole("button", { name: /^Uno/ });
    expect(found.map((button) => button.textContent)).toEqual([
      expect.stringContaining("Second guide"),
      expect.not.stringContaining("Second guide"),
    ]);
    fireEvent.click(found[0]!);
    await waitFor(() => expect(calls(PUT_GUIDE)).toHaveLength(1));
    expect(calls(PUT_GUIDE)[0]!.body).toMatchObject({
      guide_source_id: "g2",
      channel_key: "uno.two",
    });
  });

  it("searches one guide at a time with more than twenty on: the first, or the one last chosen", async () => {
    const guides = Array.from({ length: 22 }, (_, i) =>
      guideSource({ id: `g${i + 1}`, name: `Guide ${i + 1}`, enabled: i > 0 }),
    );
    serveGuide({ [GUIDE_SOURCES]: () => page(guides), [SUGGESTIONS]: suggestions([]) });
    open("/admin/live/sources/s1");
    const picker = await openPicker("Channel 2");
    const where = within(picker).getByRole("combobox");
    expect(where).toHaveTextContent("Guide 2");
    const search = within(picker).getByRole("searchbox", { name: "Search guide channels" });
    fireEvent.change(search, { target: { value: "uno" } });
    await waitFor(() => expect(calls(GUIDE_CHANNELS)).toHaveLength(1));
    expect(calls(GUIDE_CHANNELS)[0]!.path).toEqual({ guide_source_id: "g2" });

    fireEvent.click(where);
    expect(screen.queryByRole("option", { name: "All guides" })).toBeNull();
    fireEvent.click(await screen.findByRole("option", { name: "Guide 5" }));
    await waitFor(() => expect(calls(GUIDE_CHANNELS)).toHaveLength(2));
    expect(calls(GUIDE_CHANNELS)[1]!.path).toEqual({ guide_source_id: "g5" });
    cleanup();

    open("/admin/live/sources/s1");
    const again = await openPicker("Channel 2");
    expect(within(again).getByRole("combobox")).toHaveTextContent("Guide 5");
  });

  it("with more than twenty on, starts in the guide the channel has while it is on", async () => {
    const guides = Array.from({ length: 23 }, (_, i) =>
      guideSource({ id: `g${i + 1}`, name: `Guide ${i + 1}`, enabled: i !== 21 }),
    );
    const mapped = (n: number, name: string, guide_source_id: string) =>
      channel(n, {
        name,
        guide: {
          match: "override",
          guide_source_id,
          channel_key: "uno.example",
          placeholder_seconds: 3600,
        },
      });
    serveGuide({
      [GUIDE_SOURCES]: () => page(guides),
      [CHANNELS]: () => page([mapped(1, "Uno", "g23"), mapped(2, "Dos", "g22"), channel(3)]),
      [SUGGESTIONS]: suggestions([]),
    });
    open("/admin/live/sources/s1");
    // What an earlier test chose is remembered by the module: choose here.
    const plain = await openPicker("Channel 3");
    fireEvent.click(within(plain).getByRole("combobox"));
    fireEvent.click(await screen.findByRole("option", { name: "Guide 7" }));
    fireEvent.keyDown(plain, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    const own = await openPicker("Uno");
    expect(within(own).getByRole("combobox")).toHaveTextContent("Guide 23");
    fireEvent.keyDown(own, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // Its guide is off, so it cannot be searched: the one last chosen.
    const off = await openPicker("Dos");
    expect(within(off).getByRole("combobox")).toHaveTextContent("Guide 7");
  });

  it("searches a guide source that is still on when the chosen one is turned off", async () => {
    serveGuide({ [SUGGESTIONS]: suggestions([]) });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const sources = [guideSource(), guideSource({ id: "g2", etag: '"g2"', name: "Second guide" })];
    const picker = (list: typeof sources) => (
      <QueryClientProvider client={client}>
        <GuidePicker channel={channel(2)} guideSources={list} onPicked={() => {}}>
          Channel 2
        </GuidePicker>
      </QueryClientProvider>
    );
    const { rerender } = render(picker(sources));
    fireEvent.click(screen.getByRole("button", { name: /Select guide for Channel 2$/ }));
    const dialog = await screen.findByRole("dialog", { name: "Guide for Channel 2" });
    fireEvent.click(within(dialog).getByRole("combobox"));
    fireEvent.click(await screen.findByRole("option", { name: "Second guide" }));
    rerender(picker([sources[0]!, { ...sources[1]!, enabled: false }]));
    fireEvent.change(within(dialog).getByRole("searchbox", { name: "Search guide channels" }), {
      target: { value: "uno" },
    });
    await waitFor(() => expect(calls(GUIDE_CHANNELS)).toHaveLength(1));
    expect(calls(GUIDE_CHANNELS)[0]).toMatchObject({ path: { guide_source_id: "g1" } });
  });

  it("takes a mapped channel out of the ones without a guide before the list is read again", async () => {
    let held = false;
    const unmatched = page([channel(1, { name: "Alpha Sports HD" }), channel(2)]);
    serveGuide({
      [CHANNELS]: () => (held ? new Promise(() => {}) : { ...unmatched, matching: 2 }),
      [PUT_GUIDE]: () => {
        held = true;
        return channel(1, { guide: { match: "override", placeholder_seconds: 3600 } });
      },
    });
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByRole("combobox", { name: "Show" }));
    fireEvent.click(await screen.findByRole("option", { name: "Without guide" }));
    await waitFor(() => expect(calls(CHANNELS).at(-1)!.query).toMatchObject({ matched: "false" }));

    const picker = await openPicker("Alpha Sports HD");
    fireEvent.click(await within(picker).findByRole("button", { name: /Alpha Sports 2/ }));
    await waitFor(() => expect(screen.queryByText("Alpha Sports HD")).toBeNull());
    expect(screen.getByText("Channel 2")).toBeVisible();
  });

  it("leaves a channel without a guide for good, and hands it back to automatic matching", async () => {
    let match: "none" | "off" = "none";
    serveGuide({
      [CHANNELS]: () => page([channel(1, { guide: { match, placeholder_seconds: 3600 } })]),
      [PUT_GUIDE]: (options) => {
        match = (options.body as { match: string }).match === "off" ? "off" : "none";
        return channel(1, { guide: { match, placeholder_seconds: 3600 } });
      },
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Channel 1");
    expect(within(picker).queryByRole("button", { name: "Match automatically" })).toBeNull();
    fireEvent.click(within(picker).getByRole("button", { name: "No guide" }));
    await waitFor(() => expect(calls(PUT_GUIDE)).toHaveLength(1));
    expect(calls(PUT_GUIDE)[0]!.body).toEqual({ match: "off" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    fireEvent.click(await screen.findByRole("button", { name: /^No guide.*Select guide for/ }));
    const again = await screen.findByRole("dialog");
    expect(within(again).queryByRole("button", { name: "No guide" })).toBeNull();
    fireEvent.click(within(again).getByRole("button", { name: "Match automatically" }));
    await waitFor(() => expect(calls(PUT_GUIDE)).toHaveLength(2));
    expect(calls(PUT_GUIDE)[1]!.body).toEqual({ match: "auto" });
  });

  it("gives the guide source list touch-sized rows", async () => {
    serveGuide({
      [GUIDE_SOURCES]: () =>
        page([guideSource(), guideSource({ id: "g2", etag: '"g2"', name: "Second guide" })]),
      [SUGGESTIONS]: suggestions([]),
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Channel 2");
    fireEvent.click(within(picker).getByRole("combobox"));
    const option = await screen.findByRole("option", { name: "Second guide" });
    expect(option.closest('[data-slot="select-content"]')?.className).toContain(
      "[data-slot=select-item]",
    );
  });

  it("searches only guide sources that are on, and offers no picker when none is", async () => {
    serveGuide({
      [GUIDE_SOURCES]: () =>
        page([
          guideSource(),
          guideSource({ id: "g2", etag: '"g2"', name: "Old guide", enabled: false }),
        ]),
      [SUGGESTIONS]: suggestions([]),
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Channel 2");
    expect(within(picker).queryByRole("combobox")).toBeNull();
    fireEvent.change(within(picker).getByRole("searchbox", { name: "Search guide channels" }), {
      target: { value: "uno" },
    });
    await waitFor(() => expect(calls(GUIDE_CHANNELS)).toHaveLength(1));
    expect(calls(GUIDE_CHANNELS)[0]).toMatchObject({ path: { guide_source_id: "g1" } });

    cleanup();
    vi.mocked(v2).mockReset();
    serveGuide({ [GUIDE_SOURCES]: () => page([guideSource({ enabled: false })]) });
    open("/admin/live/sources/s1");
    expect(await screen.findByText("Alpha Sports HD")).toBeVisible();
    expect(screen.queryAllByRole("button", { name: /Select guide for/ })).toHaveLength(0);
  });

  it("says why a pick was refused, with no notice of success", async () => {
    serveGuide({
      [PUT_GUIDE]: () => {
        throw v2Problem(422, "validation-failed", "This guide source is turned off.");
      },
    });
    open("/admin/live/sources/s1");

    const picker = await openPicker("Alpha Sports HD");
    fireEvent.click(await within(picker).findByRole("button", { name: /Alpha Sports 2/ }));
    expect(await within(picker).findByRole("alert")).toBeVisible();
    expect(toast.success).not.toHaveBeenCalled();
  });
});
