// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { adminKeys } from "@/hooks/queries/keys";

import type { InsightsFilterState } from "./insightsHelpers";
import { LiveTvTab } from "./LiveTvTab";

const api = vi.hoisted(() => ({
  insights: vi.fn(),
  history: vi.fn(),
}));

vi.mock("@/api/client", () => ({ captureProfileRequestContext: () => ({ profileId: "admin" }) }));
vi.mock("@/api/v2/adminTv", () => ({
  adminTvScope: () => "scope",
  captureAdminTvAuthority: () => ({ profileId: "admin" }),
}));
vi.mock("@/api/v2/adminTvLive", () => ({
  getAdminTvLiveInsights: api.insights,
  listAdminTvLiveHistory: api.history,
}));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const filters: InsightsFilterState = {
  tab: "livetv",
  range: "custom",
  // Chosen the wrong way round: the tab reads the days between them.
  fromDate: "2026-03-09",
  toDate: "2026-03-08",
  tz: "America/New_York",
  libraryId: 3,
  userId: 7,
};

it("reads the page's window in its timezone, again on Refresh, and shows a failure beside how the session played", async () => {
  api.insights.mockResolvedValue({
    from: "2026-03-08T05:00:00Z",
    to: "2026-03-10T04:00:00Z",
    sessions: 1,
    failed: 1,
    watched_seconds: 600,
    viewers: 1,
    top_channels: [],
    play_methods: [{ code: "copy", count: 1 }],
    transcode_reasons: [],
    failures: [{ code: "upstream_lost", count: 1 }],
  });
  api.history.mockResolvedValue({
    page: { has_more: true, next_cursor: "next" },
    items: [
      {
        session_id: "s1",
        user_id: "7",
        profile_id: "default",
        profile_name: "Den",
        channel_id: "c1",
        channel_name: "News One",
        channel_number: "101",
        programs: [],
        started_at: "2026-03-08T12:00:00Z",
        ended_at: "2026-03-08T12:10:00Z",
        watched_seconds: 600,
        outcome: "failed",
        end_reason: "upstream_lost",
        play_method: "copy",
        reasons: [],
        source: { interlaced: false },
        epochs: 0,
        redials: 0,
      },
    ],
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <LiveTvTab filters={filters} />
    </QueryClientProvider>,
  );
  // In the failures card and in the session's row.
  expect(await screen.findAllByText("Source disconnected")).toHaveLength(2);
  const window = {
    range: "custom",
    from_date: "2026-03-08",
    to_date: "2026-03-09",
    tz: "America/New_York",
    user_id: 7,
  };
  expect(api.insights).toHaveBeenCalledWith(window, expect.anything(), expect.anything());
  expect(api.history).toHaveBeenCalledWith(
    expect.objectContaining(window),
    expect.anything(),
    expect.anything(),
  );
  // The session played as Direct Play before it failed: both are said.
  expect(screen.getByText("Direct Play", { selector: "td *, td" })).toBeTruthy();

  await act(() => queryClient.invalidateQueries({ queryKey: adminKeys.insightsRoot() }));
  await waitFor(() => expect(api.insights).toHaveBeenCalledTimes(2));
  expect(api.history).toHaveBeenCalledTimes(2);

  api.history
    .mockRejectedValueOnce(new Error("more history failed"))
    .mockResolvedValueOnce({ items: [] });
  act(() => screen.getByRole("button", { name: "Show more" }).click());
  expect(await screen.findByText("more history failed")).toBeTruthy();
  expect(screen.getByText("101 News One")).toBeTruthy();
  act(() => screen.getByRole("button", { name: "Retry" }).click());
  await waitFor(() => expect(screen.queryByText("more history failed")).toBeNull());
  expect(api.history).toHaveBeenLastCalledWith(
    expect.objectContaining({ cursor: "next" }),
    expect.anything(),
    expect.anything(),
  );
});

it("says the session list failed, with a retry, rather than that there were none", async () => {
  api.insights.mockResolvedValue({
    from: "2026-03-08T05:00:00Z",
    to: "2026-03-10T04:00:00Z",
    sessions: 3,
    failed: 0,
    watched_seconds: 900,
    viewers: 1,
    top_channels: [],
    play_methods: [],
    transcode_reasons: [],
    failures: [],
  });
  api.history.mockRejectedValueOnce(new Error("history read failed"));
  api.history.mockResolvedValue({ items: [] });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <LiveTvTab filters={filters} />
    </QueryClientProvider>,
  );
  expect(await screen.findByText("history read failed")).toBeTruthy();
  // The empty cards above say so; the session list does not.
  const emptyElsewhere = screen.queryAllByText("No Live sessions in this period.").length;
  act(() => screen.getByRole("button", { name: "Retry" }).click());
  await waitFor(() => expect(api.history).toHaveBeenCalledTimes(2));
  await waitFor(() =>
    expect(screen.queryAllByText("No Live sessions in this period.")).toHaveLength(
      emptyElsewhere + 1,
    ),
  );
  expect(screen.queryByText("history read failed")).toBeNull();
});

it("says a session under a minute long in seconds", async () => {
  api.insights.mockResolvedValue({
    from: "2026-03-08T05:00:00Z",
    to: "2026-03-10T04:00:00Z",
    sessions: 1,
    failed: 0,
    watched_seconds: 15,
    viewers: 1,
    top_channels: [],
    play_methods: [{ code: "copy", count: 1 }],
    transcode_reasons: [],
    failures: [],
  });
  api.history.mockResolvedValue({
    items: [
      {
        session_id: "s1",
        user_id: "7",
        profile_id: "default",
        profile_name: "Den",
        channel_id: "c1",
        channel_name: "News One",
        channel_number: "101",
        programs: [],
        started_at: "2026-03-08T12:00:00Z",
        ended_at: "2026-03-08T12:00:15Z",
        watched_seconds: 15,
        outcome: "ended",
        end_reason: "stopped",
        play_method: "copy",
        reasons: [],
        source: { interlaced: false },
        epochs: 1,
        redials: 0,
      },
    ],
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <LiveTvTab filters={filters} />
    </QueryClientProvider>,
  );
  expect(await screen.findByText("15s", { selector: "td" })).toBeTruthy();
});

it("counts a reason the stream did not state apart from the same reason with a value", async () => {
  api.insights.mockResolvedValue({
    from: "2026-03-08T05:00:00Z",
    to: "2026-03-10T04:00:00Z",
    sessions: 6,
    failed: 0,
    watched_seconds: 900,
    viewers: 1,
    top_channels: [],
    play_methods: [{ code: "transcode", count: 6 }],
    transcode_reasons: [
      { code: "audio_channels", count: 3 },
      { code: "audio_channels", value: "unknown", count: 2 },
      { code: "audio_profile", count: 1 },
      { code: "audio_profile", value: "unknown", count: 1 },
      { code: "audio_profile", value: "may_be_he", count: 1 },
    ],
    failures: [],
  });
  api.history.mockResolvedValue({ items: [] });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <LiveTvTab filters={filters} />
    </QueryClientProvider>,
  );
  expect(await screen.findByText("More than 2 audio channels")).toBeTruthy();
  expect(screen.getByText("Unknown audio channel count")).toBeTruthy();
  expect(screen.getByText("Non-LC AAC profile")).toBeTruthy();
  expect(screen.getByText("Unknown AAC profile")).toBeTruthy();
  expect(screen.getByText("Possible HE-AAC audio")).toBeTruthy();
});

it("labels the audio codec reason so it fits AAC in the multiplexed framing", async () => {
  api.insights.mockResolvedValue({
    from: "2026-03-08T05:00:00Z",
    to: "2026-03-10T04:00:00Z",
    sessions: 1,
    failed: 0,
    watched_seconds: 60,
    viewers: 1,
    top_channels: [],
    play_methods: [{ code: "direct_stream", count: 1 }],
    transcode_reasons: [{ code: "audio_codec", count: 1 }],
    failures: [],
  });
  api.history.mockResolvedValue({ items: [] });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <LiveTvTab filters={filters} />
    </QueryClientProvider>,
  );
  expect(await screen.findByText("Non-AAC or incompatible AAC audio")).toBeTruthy();
});
