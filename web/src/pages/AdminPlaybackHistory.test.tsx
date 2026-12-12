import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";

import type { AdminPlaybackHistoryItem } from "@/api/types";
import type { AdminPlaybackHistoryParams } from "@/hooks/queries/admin/history";
import AdminPlaybackHistory from "./AdminPlaybackHistory";

const { useAdminPlaybackHistoryPageMock } = vi.hoisted(() => ({
  useAdminPlaybackHistoryPageMock: vi.fn(),
}));

vi.mock("@/hooks/queries/admin/history", () => ({
  useAdminPlaybackHistoryPage: useAdminPlaybackHistoryPageMock,
  useAdminPlaybackHistoryEntry: () => ({ data: null, isLoading: false, isError: false }),
  useAdminUserProfiles: () => ({ data: [] }),
}));

vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: [] }),
}));

vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: [] }),
}));

afterEach(() => {
  cleanup();
  useAdminPlaybackHistoryPageMock.mockReset();
});

function episodeRow(overrides: Partial<AdminPlaybackHistoryItem> = {}): AdminPlaybackHistoryItem {
  return {
    session_id: "sess-s1e1",
    user_id: 1,
    username: "admin",
    profile_id: "p-1",
    profile_name: "Admin",
    media_item_id: "ep-s1e1",
    media_file_id: 10,
    media_title: "Pilot",
    media_type: "episode",
    play_method: "direct",
    started_at: "2026-12-12T08:00:00Z",
    ended_at: "2026-12-12T08:45:00Z",
    end_position_seconds: 2700,
    duration_seconds: 2700,
    completed: true,
    played_seconds: 2700,
    measured: true,
    series_title: "Signal Ridge",
    season_number: 1,
    episode_number: 1,
    ...overrides,
  };
}

function renderPage(initialEntry: string) {
  return render(
    <MemoryRouter initialEntries={[initialEntry]}>
      <Routes>
        <Route path="/admin/history" element={<AdminPlaybackHistory />} />
      </Routes>
    </MemoryRouter>,
  );
}

describe("AdminPlaybackHistory season_id filter", () => {
  it("passes season_id to the history query, shows the season chip, and clears it on dismiss", () => {
    const calls: AdminPlaybackHistoryParams[] = [];
    useAdminPlaybackHistoryPageMock.mockImplementation((params: AdminPlaybackHistoryParams) => {
      calls.push(params);
      return {
        data: { items: [episodeRow()], hasMore: false, nextCursor: null },
        isLoading: false,
        isFetching: false,
        error: null,
        refetch: vi.fn(),
      };
    });

    renderPage("/admin/history?season_id=season-1");

    expect(calls[0]?.seasonId).toBe("season-1");
    expect(calls[0]?.mediaItemId).toBeUndefined();

    const seasonLink = screen.getByRole("link", { name: "Signal Ridge · Season 1" });
    expect(seasonLink.getAttribute("href")).toBe("/item/season-1");

    const removeBtn = screen.getByRole("button", { name: /Signal Ridge · Season 1/i });
    fireEvent.click(removeBtn);

    expect(calls[calls.length - 1]?.seasonId).toBeUndefined();
    expect(screen.queryByRole("link", { name: "Signal Ridge · Season 1" })).toBeNull();
  });

  it("labels season 0 as Specials in the active season chip", () => {
    useAdminPlaybackHistoryPageMock.mockReturnValue({
      data: { items: [episodeRow({ season_number: 0 })], hasMore: false, nextCursor: null },
      isLoading: false,
      isFetching: false,
      error: null,
      refetch: vi.fn(),
    });

    renderPage("/admin/history?season_id=season-0");

    const seasonLink = screen.getByRole("link", { name: "Signal Ridge · Specials" });
    expect(seasonLink.getAttribute("href")).toBe("/item/season-0");
  });
});
