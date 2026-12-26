// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import { PerformancePanel } from "./PerformancePanel";

const state = vi.hoisted(() => ({ put: vi.fn(async () => {}), refetch: vi.fn(async () => {}) }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
vi.mock("@/api/v2/adminTvLive", () => ({ putAdminTvChannelDelay: state.put }));
vi.mock("./liveQueries", () => ({
  useAdminTvPerformance: () => ({
    isError: false,
    refetch: state.refetch,
    data: {
      since: "2026-12-16T09:00:00Z",
      channels: [
        channel("ch-a", "News One", {
          counted_sessions: 3,
          counted_watched_seconds: 7200,
          stall_count: 6,
          stalled_ms: 31_000,
          gap_seconds: 11.4,
          automatic_delay_seconds: 16,
          fixed_delay_seconds: 20,
        }),
        channel("ch-b", "Sports Two", { counted_sessions: 2 }),
        channel("ch-c", "Weather", {}),
      ],
    },
  }),
}));

function channel(id: string, name: string, over: Record<string, unknown>) {
  return {
    channel_id: id,
    channel_name: name,
    source_name: "Antenna",
    sessions: 3,
    watched_seconds: 7200,
    counted_sessions: 0,
    counted_watched_seconds: 0,
    stall_count: 0,
    stalled_ms: 0,
    redials: 0,
    automatic_delay_seconds: 6,
    ...over,
  };
}

afterEach(cleanup);

it("says what is known of each channel, and gives a fixed delay back to the server", async () => {
  render(
    <MemoryRouter>
      <h2 id="heading">Playback</h2>
      <PerformancePanel headingId="heading" />
    </MemoryRouter>,
  );
  const row = (name: string) => screen.getByRole("link", { name }).closest("tr")!;
  expect(row("News One")).toHaveTextContent("6 stalls (31 s total) over 2.0 h watched");
  expect(row("News One")).toHaveTextContent("11.4 s");
  expect(row("Sports Two")).toHaveTextContent("0 stalls");
  // No app has counted: that is not the same as none.
  expect(row("Weather")).toHaveTextContent("Not reported");

  const delay = within(row("News One")).getByRole("combobox", {
    name: "Delay behind live for News One",
  });
  expect(delay).toHaveTextContent("20 seconds");
  delay.focus();
  await userEvent.setup().keyboard("Auto");
  await waitFor(() => expect(state.put).toHaveBeenCalledWith("ch-a", null));
  expect(state.refetch).toHaveBeenCalled();
});
