// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvGuideSource } from "@/api/v2/adminTvLive";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  calls,
  channel,
  CHANNELS,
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

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

const SOURCES = "GET /api/v2/admin/tv/sources";
const GUIDES = "GET /api/v2/admin/tv/guide-sources";
const GUIDE = "GET /api/v2/admin/tv/guide-sources/{guide_source_id}";
const PATCH_GUIDE = "PATCH /api/v2/admin/tv/guide-sources/{guide_source_id}";
const ADD_GUIDE = "POST /api/v2/admin/tv/guide-sources";
const PUT_GUIDE = "PUT /api/v2/admin/tv/channels/{channel_id}/guide";

const three = () =>
  page([
    source({ id: "s1", name: "Alpha" }),
    source({ id: "s2", name: "Beta" }),
    source({ id: "s3", name: "Gamma", kind: "tuner" }),
  ]);
const limited = (ids: string[], over: Partial<AdminTvGuideSource> = {}) =>
  guideSource({ scope: "sources", source_ids: ids, ...over });
const refused = (location: string, detail: string) =>
  v2Problem(422, "validation_failed", "Validation failed.", {
    errors: [{ code: "invalid", detail, location }],
  });

function openGuide(guide: AdminTvGuideSource, extra: Parameters<typeof serve>[0] = {}) {
  serve({ [SOURCES]: three, [GUIDES]: () => page([guide]), [GUIDE]: () => guide, ...extra });
  open("/admin/live/guide-sources/g1");
  return screen.findByRole("group", { name: "Sources this guide serves" });
}
const save = () => fireEvent.click(screen.getByRole("button", { name: "Save" }));

describe("the sources a guide serves, on its page", () => {
  it("asks for a source before it saves, then sends the scope and its ids together", async () => {
    const field = await openGuide(guideSource(), {
      [PATCH_GUIDE]: ({ body }) => guideSource({ ...(body as object), etag: '"g2"' }),
    });
    expect(within(field).getByRole("radio", { name: "All sources" })).toBeChecked();
    const only = within(field).getByRole("radio", { name: "Only these sources" });
    fireEvent.click(only);
    save();
    expect(await within(field).findByText("Select at least one source.")).toBeVisible();
    expect(only).toHaveFocus();
    expect(calls(PATCH_GUIDE)).toHaveLength(0);

    fireEvent.click(await within(field).findByRole("checkbox", { name: "Gamma" }));
    expect(within(field).queryByRole("alert")).toBeNull();
    fireEvent.click(within(field).getByRole("checkbox", { name: "Alpha" }));
    save();
    await waitFor(() => expect(calls(PATCH_GUIDE)).toHaveLength(1));
    expect(calls(PATCH_GUIDE)[0]!.body).toEqual({ scope: "sources", source_ids: ["s1", "s3"] });
  });

  it("shows the server's refusal at the list, once, until the list is corrected", async () => {
    const field = await openGuide(limited(["s1"]), {
      [PATCH_GUIDE]: () => {
        throw refused("body.source_ids[1]", "No such live source.");
      },
    });
    fireEvent.click(await within(field).findByRole("checkbox", { name: "Beta" }));
    save();
    expect(await within(field).findByRole("alert")).toHaveTextContent("No such live source.");
    expect(screen.getAllByRole("alert")).toHaveLength(1);
    fireEvent.click(within(field).getByRole("checkbox", { name: "Gamma" }));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("says a guide whose sources were all deleted gives no listings, and still renames it", async () => {
    await openGuide(limited([]), {
      [PATCH_GUIDE]: () => limited([], { name: "Renamed", etag: '"g2"' }),
    });
    expect(
      screen.getByText(/^This guide serves no source, so it provides no listings/),
    ).toBeVisible();
    expect(screen.queryByText(/provides program listings for mapped channels/)).toBeNull();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Renamed" } });
    save();
    await waitFor(() => expect(calls(PATCH_GUIDE)).toHaveLength(1));
    expect(calls(PATCH_GUIDE)[0]!.body).toEqual({ name: "Renamed" });
  });

  it("keeps a row for a picked source that is gone, so that it can be let go of", async () => {
    const field = await openGuide(limited(["s1", "s9"]), {
      [PATCH_GUIDE]: () => limited(["s1"], { etag: '"g2"' }),
    });
    fireEvent.click(await within(field).findByRole("checkbox", { name: "Deleted source" }));
    save();
    await waitFor(() => expect(calls(PATCH_GUIDE)).toHaveLength(1));
    expect(calls(PATCH_GUIDE)[0]!.body).toEqual({ scope: "sources", source_ids: ["s1"] });
  });

  it("searches a long list, and keeps what is ticked outside the search", async () => {
    const many = Array.from({ length: 24 }, (_, index) =>
      source({ id: `m${index}`, name: `Provider ${index}` }),
    );
    const field = await openGuide(limited(["m3"]), { [SOURCES]: () => page(many) });
    const find = await within(field).findByRole("searchbox", { name: "Search sources" });
    fireEvent.change(find, { target: { value: "provider 17" } });
    expect(within(field).getAllByRole("checkbox")).toHaveLength(1);
    fireEvent.click(within(field).getByRole("checkbox", { name: "Provider 17" }));
    expect(within(field).getByText("2 selected")).toBeVisible();
    fireEvent.change(find, { target: { value: "nowhere" } });
    expect(within(field).getByText("No matching sources.")).toBeVisible();
  });
});

describe("the sources a new guide serves", () => {
  async function toGuideStep(extra: Parameters<typeof serve>[0] = {}) {
    serve({
      [SOURCES]: three,
      "POST /api/v2/admin/tv/sources": () => source({ id: "s9", name: "Zulu" }),
      "POST /api/v2/admin/tv/sources/{source_id}/refresh": () => job("queued"),
      [GET_SOURCE]: () => source({ id: "s9", name: "Zulu" }),
      [ADD_GUIDE]: () => guideSource({ id: "g9" }),
      ...extra,
    });
    open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = await screen.findByRole("dialog");
    const fill = (name: string) => {
      fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: name } });
      fireEvent.change(within(dialog).getByLabelText("Source URL"), {
        target: { value: "https://example.test/list" },
      });
      fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    };
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    fill("Zulu");
    await within(dialog).findByRole("button", { name: "Skip for now" });
    return { dialog, fill };
  }

  it("starts on all sources and lists the one just added first", async () => {
    const { dialog, fill } = await toGuideStep();
    expect(within(dialog).getByRole("radio", { name: "All sources" })).toBeChecked();
    fireEvent.click(within(dialog).getByRole("radio", { name: "Only these sources" }));
    // The list of sources read before the add does not have it.
    const [first, ...rest] = within(dialog).getAllByRole("checkbox", {
      name: /^(Zulu|Alpha|Beta)/,
    });
    expect(first).toHaveAccessibleName("Zulu");
    for (const box of [first!, ...rest]) expect(box).not.toBeChecked();

    fill("Guide");
    expect(await within(dialog).findByText("Select at least one source.")).toBeVisible();
    expect(calls(ADD_GUIDE)).toHaveLength(0);
    fireEvent.click(first!);
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(calls(ADD_GUIDE)).toHaveLength(1));
    expect(calls(ADD_GUIDE)[0]!.body).toMatchObject({ scope: "sources", source_ids: ["s9"] });
  });

  it("shows a refused source at the list, and clears it with the correction", async () => {
    const { dialog, fill } = await toGuideStep({
      [ADD_GUIDE]: () => {
        throw refused("body.source_ids", "No such live source.");
      },
    });
    fireEvent.click(within(dialog).getByRole("radio", { name: "Only these sources" }));
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Zulu" }));
    fill("Guide");
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("No such live source.");
    fireEvent.click(within(dialog).getByRole("radio", { name: "All sources" }));
    expect(within(dialog).queryByRole("alert")).toBeNull();
  });
});

it("says in the list which sources each guide serves", async () => {
  const { scope: _, source_ids: __, ...older } = guideSource({ id: "g5", name: "Older server" });
  serve({
    [SOURCES]: three,
    [GUIDES]: () =>
      page([
        guideSource({ id: "g0", name: "Everywhere" }),
        limited(["s3"], { id: "g1", name: "One" }),
        limited(["s1", "s2"], { id: "g2", name: "Two" }),
        limited(["s1", "s2", "s3"], { id: "g3", name: "Three" }),
        limited([], { id: "g4", name: "None" }),
        older,
      ]),
  });
  open("/admin/live/sources?tab=guides");
  const row = async (name: string) =>
    (await screen.findByRole("link", { name: new RegExp(`^${name}`) })).textContent;
  await waitFor(async () => expect(await row("One")).toContain("40 programs · Gamma"));
  expect(await row("Everywhere")).toContain("40 programs · All sources");
  expect(await row("Two")).toContain("40 programs · Alpha, Beta");
  expect(await row("Three")).toContain("40 programs · 3 sources");
  expect(await row("None")).toContain("Serves no source, so it provides no listings");
  expect(await row("Older server")).toContain("40 programs · All sources");
});

describe("the guides offered for a channel", () => {
  const guides = () =>
    page([
      guideSource({ id: "all", name: "Everywhere" }),
      limited(["s1"], { id: "own", name: "Its own" }),
      limited(["s2"], { id: "other", name: "Another's" }),
      limited(["s2"], { id: "held", name: "Picked before" }),
    ]);
  const mapped = channel(1, {
    guide: {
      match: "override",
      guide_source_id: "held",
      channel_key: "one.example",
      placeholder_seconds: 3600,
    },
  });
  const offered = ["Everywhere", "Its own", "Picked before"];
  const options = async () =>
    (await screen.findAllByRole("option")).map((option) => option.textContent);

  it("are those that serve its source, and the one it has, in the picker and the editor", async () => {
    serve({ [GET_SOURCE]: () => source(), [CHANNELS]: () => page([mapped]), [GUIDES]: guides });
    open("/admin/live/sources/s1");
    const [cell] = await screen.findAllByRole("button", { name: /Select guide for Channel 1$/ });
    fireEvent.click(cell!);
    const picker = await screen.findByRole("dialog", { name: "Guide for Channel 1" });
    fireEvent.click(within(picker).getByRole("combobox"));
    expect(await options()).toEqual(["All guides", ...offered]);

    cleanup();
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    const guide = await within(dialog).findByRole("combobox", { name: "Guide source" });
    await waitFor(() => expect(guide).toHaveTextContent("Picked before"));
    fireEvent.click(guide);
    expect(await options()).toEqual(offered);
  });

  it("shows at the guide that the server refused it, until another is picked", async () => {
    serve({
      [GET_SOURCE]: () => source(),
      [CHANNELS]: () => page([channel(1)]),
      [GUIDES]: guides,
      "GET /api/v2/admin/tv/channels/{channel_id}/guide-suggestions": () => ({
        items: [
          {
            guide_source_id: "own",
            channel_key: "one.example",
            display_names: ["One"],
            reason: "similar",
          },
        ],
        partial: false,
      }),
      [PUT_GUIDE]: () => {
        throw refused("body.guide_source_id", "This guide does not serve the channel's source.");
      },
    });
    const said = "This guide does not serve the channel's source.";
    open("/admin/live/sources/s1");
    fireEvent.click(await screen.findByRole("button", { name: "Edit Channel 1" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(await within(dialog).findByRole("radio", { name: /One/ }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    expect(await within(dialog).findByText(said)).toBeVisible();
    expect(within(dialog).getAllByRole("alert")).toHaveLength(1);
    fireEvent.click(within(dialog).getByRole("radio", { name: "Match automatically" }));
    expect(within(dialog).queryByRole("alert")).toBeNull();

    cleanup();
    open("/admin/live/sources/s1");
    const [cell] = await screen.findAllByRole("button", { name: /Select guide for Channel 1$/ });
    fireEvent.click(cell!);
    const picker = await screen.findByRole("dialog", { name: "Guide for Channel 1" });
    fireEvent.click(await within(picker).findByRole("button", { name: /One/ }));
    expect(await within(picker).findByRole("alert")).toHaveTextContent(said);
  });
});
