// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import AdminSidebar from "@/components/AdminSidebar";
import { NowPlayingWidget } from "@/components/admin/dashboard/widgets/NowPlayingWidget";
import { ActiveStreamsStatWidget } from "@/components/admin/dashboard/widgets/statTiles";
import AdminDashboard from "@/pages/AdminDashboard";
import { reply, TEST_AUTHORITY } from "@/pages/admin-tv/adminTv.test-support";
import { stubRadixDom } from "@/pages/adminPage.test-support";

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));
const film = {
  session_id: "library-1",
  user_id: 1,
  username: "sam",
  media_title: "Some Film",
  started_at: "2026-01-02T09:00:00.000Z",
  play_method: "direct",
};
vi.mock("@/hooks/queries/admin/stats", async (original) => ({
  ...(await original<typeof import("@/hooks/queries/admin/stats")>()),
  useAdminSessions: () => ({
    data: [film],
    isLoading: false,
    error: null,
    isStale: false,
    dataUpdatedAt: 1,
    refetch: async () => ({}),
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: [], isStale: false, dataUpdatedAt: 1, refetch: async () => ({}) }),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
// The tiles are rendered by themselves here; the page is, for what is above them.
vi.mock("@/components/admin/dashboard/DashboardGrid", () => ({ DashboardGrid: () => null }));

const STREAMS = "GET /api/v2/admin/tv/streams";
const FAILING = {
  id: "s1",
  name: "Home list",
  kind: "playlist",
  enabled: true,
  status: "failed",
  status_code: "file_not_found",
  missing_file: "lists/home.txt",
  consecutive_failures: 5,
  failing_since: "2026-01-02T09:00:00.000Z",
  next_retry_at: "2026-01-05T09:00:00.000Z",
};

let answers: Record<string, () => unknown>;
const reads = (op: string) => vi.mocked(v2).mock.calls.filter(([key]) => key === op).length;

beforeEach(() => {
  stubRadixDom();
  answers = {
    "GET /api/v2/request-system/status": () => ({ active: false, approves: [] }),
    "GET /api/v2/admin/tv/settings": () => ({
      enabled: true,
      live_enabled: true,
      import_dir: "/tv-import",
    }),
    [STREAMS]: () => ({
      ingests: [],
      resting: [],
      viewers: [
        {
          session_id: "live-1",
          channel_id: "c1",
          channel_number: "7",
          channel_name: "News One",
          user_id: "1",
          state: "ready",
          started_at: "2026-01-02T09:00:00.000Z",
        },
      ],
    }),
  };
  vi.mocked(v2).mockReset();
  vi.mocked(v2).mockImplementation(((op: string, options: never) => {
    const answer = answers[op];
    if (!answer) return reply(options, { items: [], page: { has_more: false } }, { ETag: '"x"' });
    try {
      return reply(options, answer(), { ETag: '"x"' });
    } catch (error) {
      return Promise.reject(error);
    }
  }) as never);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

function show(children: ReactNode) {
  return render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>{children}</MemoryRouter>
    </QueryClientProvider>,
  );
}

it("counts and shows who watches live beside the library, and the library alone when they cannot be read", async () => {
  const tiles = (
    <>
      <ActiveStreamsStatWidget />
      <NowPlayingWidget />
    </>
  );
  const view = show(tiles);
  expect(await screen.findByText("7 News One")).toBeVisible();
  expect(screen.getByText("2 sessions")).toBeVisible();
  view.unmount();

  answers[STREAMS] = () => {
    throw v2Problem(503, "dependency_unavailable", "Try later.");
  };
  show(tiles);
  // The film plays on whatever the live list does, and both say who is missing.
  expect(await screen.findAllByText("Couldn’t load live viewers")).toHaveLength(2);
  expect(screen.getByText("Some Film")).toBeVisible();
  expect(screen.getByText("View all 1 stream ›")).toBeVisible();
});

it("asks who watches live twice a minute, and never while live channels are off", async () => {
  vi.useFakeTimers();
  // The answer takes a moment, as a network does: those who ask meanwhile share it.
  const answer = answers[STREAMS]!();
  answers[STREAMS] = () => new Promise((resolve) => setTimeout(() => resolve(answer), 20));
  const minute = () => act(() => vi.advanceTimersByTimeAsync(59_000));
  const view = show(
    <>
      <AdminSidebar />
      <ActiveStreamsStatWidget />
    </>,
  );
  await minute();
  expect(reads(STREAMS)).toBe(2);
  view.unmount();

  vi.mocked(v2).mockClear();
  answers["GET /api/v2/admin/tv/settings"] = () => ({ enabled: true, live_enabled: false });
  show(
    <>
      <AdminSidebar />
      <ActiveStreamsStatWidget />
    </>,
  );
  await minute();
  expect(reads(STREAMS)).toBe(0);
  expect(screen.getByText("1 session")).toBeTruthy();
});

it.each([
  ["the server is back after a failed read", () => Promise.reject(new Error("offline"))],
  ["they are switched on elsewhere", () => ({ enabled: true, live_enabled: false })],
])("finds live channels on by itself when %s, and then stops asking", async (_, first) => {
  vi.useFakeTimers();
  const SETTINGS = "GET /api/v2/admin/tv/settings";
  const on = answers[SETTINGS]!;
  answers[SETTINGS] = first;
  show(<NowPlayingWidget />);
  await act(() => vi.advanceTimersByTimeAsync(1_000));
  answers[SETTINGS] = on;
  expect(reads(STREAMS)).toBe(0);
  await act(() => vi.advanceTimersByTimeAsync(58_000));
  expect(reads(SETTINGS)).toBe(1);
  await act(() => vi.advanceTimersByTimeAsync(2_000));
  expect(screen.getByText("7 News One")).toBeTruthy();
  await act(() => vi.advanceTimersByTimeAsync(300_000));
  expect(reads(SETTINGS)).toBe(2);
});

it("calls for the administrator on the Dashboard and in the sidebar while a source keeps failing", async () => {
  answers["GET /api/v2/admin/tv/sources"] = () => ({ items: [FAILING], page: { has_more: false } });
  show(
    <>
      <AdminSidebar />
      <AdminDashboard />
    </>,
  );
  const notice = within(await screen.findByRole("region", { name: "Needs attention" }));
  const item = notice.getByRole("link", { name: /Home list · Failing since/ });
  expect(item).toHaveAttribute("href", "/admin/live/sources/s1");
  expect(item).toHaveTextContent("Could not find lists/home.txt");
  expect(item).toHaveTextContent("/tv-import");
  // The mark shows on the closed topic, not only on its Sources entry.
  expect(screen.getByText(/1 source needs attention/)).toBeInTheDocument();
});
