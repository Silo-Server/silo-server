import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AdminSession } from "@/api/types";
import { LiveActivityTab } from "./LiveActivityTab";

interface SessionsState {
  data: AdminSession[] | undefined;
  isLoading: boolean;
  error: Error | null;
}

const state = vi.hoisted(() => ({
  sessions: { data: undefined, isLoading: false, error: null } as SessionsState,
  refetch: vi.fn(async () => ({})),
  liveViewers: [] as unknown[] | undefined,
  liveError: null as Error | null,
}));

vi.mock("@/hooks/queries/admin/stats", () => ({
  useAdminSessions: () => ({ ...state.sessions, refetch: state.refetch }),
}));
vi.mock("@/components/realtimeEventsContext", () => ({
  useRealtimeEvents: () => ({ connectionState: "live" }),
}));
vi.mock("@/hooks/usePageActivity", () => ({
  usePageActivity: () => ({ canApplyRealtimeUpdates: true }),
}));
vi.mock("@/hooks/queries/admin/logs", () => ({
  useOperationalLogs: () => ({ data: undefined, isLoading: false, isFetching: false }),
}));
vi.mock("@/hooks/queries/admin/ips", () => ({
  useIPUsers: () => ({ data: [], isLoading: false, restart: vi.fn() }),
}));
vi.mock("@/components/AdminSessionActions", () => ({ AdminSessionActions: () => null }));
vi.mock("@/pages/admin-tv/live/liveQueries", () => ({
  useAdminTvStreams: () => ({
    data: state.liveViewers ? { ingests: [], viewers: state.liveViewers } : undefined,
    error: state.liveError,
    isPending: state.liveViewers === undefined && !state.liveError,
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({ useAdminUsers: () => ({ data: [] }) }));

function makeSession(id: string, minute = 0): AdminSession {
  return {
    session_id: id,
    user_id: 1,
    username: `viewer-${id}`,
    profile_id: "p1",
    media_file_id: 42,
    requested_media_file_id: 42,
    media_title: `Title ${id}`,
    media_type: "movie",
    play_method: "DirectPlay",
    started_at: `2026-11-25T12:${String(minute).padStart(2, "0")}:00Z`,
  } as AdminSession;
}

function sessions(count: number): AdminSession[] {
  return Array.from({ length: count }, (_, i) => makeSession(`s${i + 1}`, i));
}

const queryClient = new QueryClient();
function ui() {
  return (
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <LiveActivityTab />
      </MemoryRouter>
    </QueryClientProvider>
  );
}

beforeEach(() => {
  localStorage.clear();
  state.sessions = { data: undefined, isLoading: false, error: null };
  state.refetch.mockClear();
  state.liveViewers = [];
  state.liveError = null;
});
afterEach(() => {
  cleanup();
});

describe("LiveActivityTab with live TV", () => {
  it("filters and counts live and library streams together and keeps cached viewers on error", () => {
    state.sessions = { data: [], isLoading: false, error: null };
    state.liveViewers = [
      {
        session_id: "l1",
        channel_id: "c1",
        channel_name: "News One",
        channel_number: "101",
        profile_name: "Alex",
        client_name: "Mobile",
        user_id: "1",
        profile_id: "default",
        state: "ready",
        paused: false,
        timeshift_window_seconds: 0,
        started_at: "2026-12-08T03:00:00Z",
        watched_seconds: 65,
      },
    ];
    const view = render(ui());
    expect(screen.getByText("101 News One")).toBeTruthy();
    expect(screen.queryByText(/no active streams/i)).toBeNull();

    const filter = screen.getByRole("textbox", { name: /Filter by user/ });
    for (const value of ["alex", "mobile", "news"]) {
      fireEvent.change(filter, { target: { value } });
      expect(screen.getByText(/Showing 1 of 1 stream/)).toBeTruthy();
    }
    fireEvent.click(screen.getByRole("button", { name: "Movies" }));
    expect(screen.queryByText("101 News One")).toBeNull();
    expect(screen.getByText(/Showing 0 of 1 stream/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Movies" }));
    state.sessions = { data: sessions(1), isLoading: false, error: null };
    view.rerender(ui());
    expect(screen.getByText(/Showing 1 of 2 streams/)).toBeTruthy();
    fireEvent.change(filter, { target: { value: "" } });
    expect(screen.getByText("Title s1")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Live" }));
    expect(screen.queryByText("Title s1")).toBeNull();
    expect(screen.getByText(/Showing 1 of 2 streams/)).toBeTruthy();
    state.liveError = new Error("offline");
    view.rerender(ui());
    expect(screen.getByText("101 News One")).toBeTruthy();
    expect(screen.getByRole("button", { name: /retry/i })).toBeTruthy();
  });

  it("shows no empty state until a live viewer count is available", () => {
    state.sessions = { data: [], isLoading: false, error: null };
    state.liveViewers = undefined;
    const view = render(ui());
    expect(screen.queryByText(/no active streams/i)).toBeNull();
    state.liveError = new Error("offline");
    view.rerender(ui());
    expect(screen.queryByText(/no active streams/i)).toBeNull();
    expect(screen.getByRole("button", { name: /retry/i })).toBeTruthy();
  });
});
