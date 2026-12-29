// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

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
  JOB,
  job,
  open,
  page,
  serve,
  source,
} from "./liveAdmin.test-support";

vi.mock("sonner", () => ({
  toast: { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn() },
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

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
  for (const say of [toast.error, toast.success, toast.info]) vi.mocked(say).mockReset();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const SETTINGS = "GET /api/v2/admin/tv/settings";
const GUIDES = "GET /api/v2/admin/tv/guide-sources";
const CREATE_SOURCE = "POST /api/v2/admin/tv/sources";
const CREATE_GUIDE = "POST /api/v2/admin/tv/guide-sources";
const REFRESH_GUIDE = "POST /api/v2/admin/tv/guide-sources/{guide_source_id}/refresh";

const full = (code: string, detail: string) =>
  v2Problem(409, "conflict", detail, { errors: [{ location: "body", code, detail }] });
const guidesNamed = (count: number) =>
  Array.from({ length: count }, (_, i) => guideSource({ id: `g${i + 1}`, name: `Guide ${i + 1}` }));

async function fillPlaylist() {
  fireEvent.click(await screen.findByRole("button", { name: "Add source" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
  fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "One more" } });
  fireEvent.change(within(dialog).getByLabelText("Source URL"), {
    target: { value: "https://example.test/list" },
  });
  return dialog;
}

it("says the server's limit as it is now, links to it, and clears it once there is room", async () => {
  let most = 20;
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/sources": () => page([source()]),
    [SETTINGS]: () => {
      reads += 1;
      return { enabled: true, live_enabled: true, max_live_sources: most, etag: '"s"' };
    },
    [CREATE_SOURCE]: () => {
      if (most <= 25) throw full("live_source_limit", "The server's own words.");
      return source({ id: "s9" });
    },
    "POST /api/v2/admin/tv/sources/{source_id}/refresh": () => job("queued"),
  });
  open("/admin/live/sources");
  const dialog = await fillPlaylist();
  await waitFor(() => expect(reads).toBeGreaterThan(0));
  most = 25;
  fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));

  const said = await within(dialog).findByRole("alert");
  expect(said).toHaveTextContent(
    "Your server allows 25 channel sources. Raise the limit in settings to add more.",
  );
  const link = within(said).getByRole("link", { name: "Raise the limit in settings" });
  expect(link).toHaveAttribute("href", "/admin/settings/live-tv");
  expect(link).toHaveAttribute("target", "_blank");

  fireEvent.click(within(dialog).getByRole("radio", { name: /tuner/i }));
  expect(within(dialog).queryByText(/Your server allows/)).toBeNull();

  fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
  fireEvent.change(within(dialog).getByLabelText("Source URL"), {
    target: { value: "https://example.test/list" },
  });
  most = 26;
  fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
  await within(dialog).findByRole("button", { name: "Skip for now" });
  expect(within(dialog).queryByText(/Your server allows/)).toBeNull();
});

it("says a guide's limit in the server's words when the settings cannot be read", async () => {
  let broken = false;
  serve({
    [GUIDES]: () => page([guideSource()]),
    [SETTINGS]: () => {
      if (broken) throw v2Problem(500, "internal", "No.");
      return { enabled: true, live_enabled: true, max_guide_sources: 10, etag: '"s"' };
    },
    [CREATE_GUIDE]: () => {
      throw full("guide_source_limit", "This server takes no more guide sources.");
    },
  });
  open("/admin/live/sources?tab=guides");
  fireEvent.click(await screen.findByRole("button", { name: "Add guide source" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "One more" } });
  fireEvent.change(within(dialog).getByRole("textbox", { name: /URL/ }), {
    target: { value: "https://example.test/guide.xml" },
  });
  const add = within(dialog).getByRole("button", { name: "Add" });
  fireEvent.click(add);
  expect(await within(dialog).findByText(/Your server allows 10 guide sources/)).toBeVisible();

  broken = true;
  fireEvent.click(add);
  const said = await within(dialog).findByText(/takes no more guide sources/);
  expect(within(said).getByRole("link", { name: "Open settings" })).toBeVisible();
});

const pending = (guides: ReturnType<typeof guidesNamed>, extra: Parameters<typeof serve>[0]) =>
  serve({
    [GET_SOURCE]: () => source({ channel_count: 1, unmapped_count: 1 }),
    [CHANNELS]: () => page([channel(1)]),
    [GUIDES]: () => page(guides.map((guide) => ({ ...guide, status: "never_refreshed" }))),
    ...extra,
  });
const guideJob = (state: "running" | "succeeded", id: string) =>
  job(state, { id, kind: "guide_refresh", target_id: id });

it("refreshes many guides four at a time, and starts no more once the page is left", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const done = new Set<string>();
  pending(guidesNamed(9), {
    [REFRESH_GUIDE]: ({ path }) => guideJob("running", path!.guide_source_id!),
    [JOB]: ({ path }) => guideJob(done.has(path!.job_id!) ? "succeeded" : "running", path!.job_id!),
  });
  const router = open("/admin/live/sources/s1");
  fireEvent.click(await screen.findByRole("button", { name: "Refresh guide now" }));
  await vi.advanceTimersByTimeAsync(10_000);
  expect(calls(REFRESH_GUIDE)).toHaveLength(4);
  done.add("g1");
  await vi.advanceTimersByTimeAsync(10_000);
  expect(calls(REFRESH_GUIDE)).toHaveLength(5);

  await act(() => router.navigate("/admin/live/sources"));
  await screen.findByRole("tab", { name: /Guide/ });
  for (let i = 1; i <= 9; i++) done.add(`g${i}`);
  await vi.advanceTimersByTimeAsync(30_000);
  expect(calls(REFRESH_GUIDE)).toHaveLength(5);
  expect(toast.error).not.toHaveBeenCalled();
});

it("does not call a guide refresh failed while the server is still at it", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  pending(guidesNamed(1), {
    [REFRESH_GUIDE]: () => guideJob("running", "g1"),
    [JOB]: () => guideJob("running", "g1"),
  });
  open("/admin/live/sources/s1");
  fireEvent.click(await screen.findByRole("button", { name: "Refresh guide now" }));
  await vi.advanceTimersByTimeAsync(11 * 60_000);
  expect(toast.info).toHaveBeenCalledWith(
    "Guide refresh is still running. Listings appear when it finishes.",
  );
  expect(toast.error).not.toHaveBeenCalled();
  expect(toast.success).not.toHaveBeenCalled();
});

it("filters a list of more than ten sources by name", async () => {
  const list = (count: number) =>
    Array.from({ length: count }, (_, i) => source({ id: `s${i}`, name: `Provider ${i}` }));
  let shown = list(11);
  serve({ "GET /api/v2/admin/tv/sources": () => page(shown) });
  open("/admin/live/sources");
  const field = await screen.findByRole("searchbox", { name: "Filter by name" });
  const rows = () => screen.queryAllByRole("switch", { name: /Provider/ });
  expect(rows()).toHaveLength(11);
  fireEvent.change(field, { target: { value: " provider 10" } });
  expect(rows()).toHaveLength(1);
  fireEvent.change(field, { target: { value: "nothing" } });
  expect(rows()).toHaveLength(0);
  expect(screen.getByText("No matches.")).toBeVisible();
  cleanup();

  shown = list(10);
  open("/admin/live/sources");
  await waitFor(() => expect(rows()).toHaveLength(10));
  expect(screen.queryByRole("searchbox")).toBeNull();
});
