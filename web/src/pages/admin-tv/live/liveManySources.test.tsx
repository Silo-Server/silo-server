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

async function fillGuide() {
  const [add] = await screen.findAllByRole("button", { name: "Add guide source" });
  fireEvent.click(add!);
  const dialog = await screen.findByRole("dialog");
  fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "One more" } });
  fireEvent.change(within(dialog).getByRole("textbox", { name: /URL/ }), {
    target: { value: "https://example.test/guide.xml" },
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
  const dialog = await fillGuide();
  const add = within(dialog).getByRole("button", { name: "Add" });
  fireEvent.click(add);
  expect(await within(dialog).findByText(/Your server allows 10 guide sources/)).toBeVisible();

  broken = true;
  fireEvent.click(add);
  const said = await within(dialog).findByText(/takes no more guide sources/);
  expect(within(said).getByRole("link", { name: "Open settings" })).toBeVisible();
});

it.each([
  ["channel sources", 199, 200],
  ["guide sources", 399, 400],
])("at the most %s Silo takes, does not say to raise the limit", async (what, below, most) => {
  const guide = what === "guide sources";
  let limit = below;
  const refuse = () => {
    throw full(guide ? "guide_source_limit" : "live_source_limit", "The server's own words.");
  };
  serve({
    [SETTINGS]: () => ({
      enabled: true,
      live_enabled: true,
      [guide ? "max_guide_sources" : "max_live_sources"]: limit,
      etag: '"s"',
    }),
    [CREATE_SOURCE]: refuse,
    [CREATE_GUIDE]: refuse,
  });
  open(guide ? "/admin/live/sources?tab=guides" : "/admin/live/sources");
  const dialog = await (guide ? fillGuide() : fillPlaylist());
  const add = within(dialog).getByRole("button", { name: "Add" });
  fireEvent.click(add);
  expect(
    await within(dialog).findByRole("link", { name: "Raise the limit in settings" }),
  ).toBeVisible();

  limit = most;
  fireEvent.click(add);
  const said = await within(dialog).findByText(
    `Your server allows ${most} ${what}, the most Silo supports. Remove one to add another.`,
  );
  expect(within(said).queryByRole("link")).toBeNull();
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

/** Counts what is asked for and not yet answered, each answer taking `ms`. */
function inFlight(ms: number) {
  let now = 0;
  const seen = { most: 0 };
  const answer = async <T,>(body: () => T) => {
    seen.most = Math.max(seen.most, ++now);
    await new Promise((resolve) => setTimeout(resolve, ms));
    now -= 1;
    return body();
  };
  return { seen, answer };
}
const pressRefresh = async () =>
  fireEvent.click(await screen.findByRole("button", { name: "Refresh guide now" }));

it("asks for every guide at once, four at a time, and then follows four at a time", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const asks = inFlight(200);
  const polls = inFlight(200);
  let done = false;
  pending(guidesNamed(9), {
    [REFRESH_GUIDE]: ({ path }) => asks.answer(() => guideJob("running", path!.guide_source_id!)),
    [JOB]: ({ path }) =>
      polls.answer(() => guideJob(done ? "succeeded" : "running", path!.job_id!)),
  });
  open("/admin/live/sources/s1");
  const button = await screen.findByRole("button", { name: "Refresh guide now" });
  fireEvent.click(button);
  fireEvent.click(button);
  // No job has ended, and every guide has been asked for, once.
  await vi.advanceTimersByTimeAsync(5_000);
  expect(new Set(calls(REFRESH_GUIDE).map(({ path }) => path!.guide_source_id)).size).toBe(9);
  expect(calls(REFRESH_GUIDE)).toHaveLength(9);
  expect(asks.seen.most).toBe(4);
  expect(screen.getByRole("button", { name: "Refreshing guide" })).toBeDisabled();

  done = true;
  await vi.advanceTimersByTimeAsync(20_000);
  expect(polls.seen.most).toBe(4);
  expect(toast.success).toHaveBeenCalledTimes(1);
  expect(toast.error).not.toHaveBeenCalled();
});

it.each([
  ["the button", false],
  ["a source just added", true],
])("started by %s, goes on asking when the page is left, and follows none", async (_, added) => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const asks = inFlight(1_000);
  pending(guidesNamed(9), {
    [REFRESH_GUIDE]: ({ path }) => asks.answer(() => guideJob("running", path!.guide_source_id!)),
    [JOB]: ({ path }) => guideJob("running", path!.job_id!),
  });
  const router = open(added ? "/admin/live/sources" : "/admin/live/sources/s1");
  if (added)
    await act(() => router.navigate("/admin/live/sources/s1", { state: { justAdded: true } }));
  else await pressRefresh();
  await vi.advanceTimersByTimeAsync(500);
  expect(calls(REFRESH_GUIDE)).toHaveLength(4);

  await act(() => router.navigate("/admin/live/sources"));
  await screen.findByRole("tab", { name: /Guide/ });
  await vi.advanceTimersByTimeAsync(30_000);
  expect(calls(REFRESH_GUIDE)).toHaveLength(9);
  expect(calls(JOB)).toHaveLength(0);
  for (const say of [toast.error, toast.success, toast.info]) expect(say).not.toHaveBeenCalled();
});

it("asks for 400 guides without passing the server's rate limit", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const at: number[] = [];
  pending(guidesNamed(400), {
    [REFRESH_GUIDE]: ({ path }) => {
      at.push(Date.now());
      return guideJob("succeeded", path!.guide_source_id!);
    },
  });
  open("/admin/live/sources/s1");
  await pressRefresh();
  await vi.advanceTimersByTimeAsync(10_000);
  expect(at).toHaveLength(400);
  // The server takes 120 requests a second from one address, and 120 at once.
  const busiest = Math.max(
    ...at.map((from) => at.filter((t) => t >= from && t < from + 1000).length),
  );
  expect(busiest).toBeLessThanOrEqual(100);
});

it("asks again, after the wait the server names, for a guide the rate limit refused", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const refusedAt = new Map<string, number>();
  const waited: number[] = [];
  pending(guidesNamed(9), {
    [REFRESH_GUIDE]: ({ path }) => {
      const id = path!.guide_source_id!;
      const refused = refusedAt.get(id);
      if (refused === undefined && ["g2", "g7"].includes(id)) {
        refusedAt.set(id, Date.now());
        throw v2Problem(429, "rate_limited", "Too many requests.", { retryAfterSeconds: 3 });
      }
      if (refused !== undefined) waited.push(Date.now() - refused);
      return guideJob("succeeded", id);
    },
  });
  open("/admin/live/sources/s1");
  await pressRefresh();
  await vi.advanceTimersByTimeAsync(10_000);
  expect(calls(REFRESH_GUIDE)).toHaveLength(11);
  expect(waited).toHaveLength(2);
  expect(Math.min(...waited)).toBeGreaterThanOrEqual(3000);
  expect(toast.success).toHaveBeenCalledTimes(1);
  expect(toast.error).not.toHaveBeenCalled();
});

it("says a refresh failed when one guide's could not be started, and reads the others", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  pending(guidesNamed(6), {
    [REFRESH_GUIDE]: ({ path }) => {
      if (path!.guide_source_id === "g2") throw v2Problem(500, "internal", "No.");
      return guideJob("succeeded", path!.guide_source_id!);
    },
  });
  open("/admin/live/sources/s1");
  await pressRefresh();
  await vi.advanceTimersByTimeAsync(5_000);
  expect(calls(REFRESH_GUIDE)).toHaveLength(6);
  expect(toast.error).toHaveBeenCalledTimes(1);
  expect(toast.success).not.toHaveBeenCalled();
  expect(screen.getByRole("button", { name: "Refresh guide now" })).toBeEnabled();
});

it("offers no refresh, and starts none, while no guide is on", async () => {
  pending([guideSource({ enabled: false })], {});
  const router = open("/admin/live/sources");
  await act(() => router.navigate("/admin/live/sources/s1", { state: { justAdded: true } }));
  await screen.findByText("Channel 1");
  expect(screen.queryByRole("button", { name: "Refresh guide now" })).toBeNull();
  expect(calls(REFRESH_GUIDE)).toHaveLength(0);
});

it("does not call a guide refresh failed while the server is still at it", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  // More than are followed at once: the page waits once, not once for every four.
  pending(guidesNamed(9), {
    [REFRESH_GUIDE]: ({ path }) => guideJob("running", path!.guide_source_id!),
    [JOB]: ({ path }) => guideJob("running", path!.job_id!),
  });
  open("/admin/live/sources/s1");
  await pressRefresh();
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
