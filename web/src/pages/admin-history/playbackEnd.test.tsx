import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";

import type { AdminPlaybackHistoryItem } from "@/api/types";
import { Table, TableBody } from "@/components/ui/table";

import { HistoryTableRow } from "./HistoryTableRow";
import { SessionDetailSheet } from "./SessionDetailSheet";

type End = Pick<AdminPlaybackHistoryItem, "end_reason" | "end_cause" | "end_note" | "completed">;

function row(end: Partial<End>): AdminPlaybackHistoryItem {
  return {
    session_id: "session-1",
    user_id: 7,
    username: "alex",
    profile_id: "p1",
    profile_name: "Alex",
    media_item_id: "m1",
    media_file_id: 3,
    media_title: "Example Movie",
    media_type: "movie",
    play_method: "direct",
    started_at: "2026-12-23T19:02:00Z",
    ended_at: "2026-12-23T19:41:00Z",
    end_position_seconds: 2280,
    duration_seconds: 6720,
    completed: false,
    played_seconds: 2220,
    series_title: "",
    season_number: null,
    episode_number: null,
    ...end,
  };
}

function howItEnded(end: Partial<End>) {
  render(
    <MemoryRouter>
      <SessionDetailSheet
        open
        onOpenChange={vi.fn()}
        session={row(end)}
        hasPrevious={false}
        hasNext={false}
        onPrevious={vi.fn()}
        onNext={vi.fn()}
      />
    </MemoryRouter>,
  );
  return screen.getByText("How it ended").nextElementSibling;
}

it.each<[string, Partial<End>, string]>([
  ["a known cause", { end_reason: "expired", end_cause: "paused_timeout" }, "Paused too long"],
  ["a cause this app doesn't know", { end_reason: "expired", end_cause: "novel" }, "Timed out"],
  [
    "an admin's note",
    { end_reason: "terminated", end_cause: "admin_stop", end_note: "Server restart" },
    "Stopped by adminServer restart",
  ],
])("details say how a play ended: %s", (_name, end, text) => {
  expect(howItEnded(end)?.textContent).toBe(text);
});

it.each<[Partial<End>, string]>([
  [{ end_reason: "terminated" }, "PartialStopped by admin"],
  [{ end_reason: "expired", end_cause: "no_progress" }, "PartialPlayback stopped progressing"],
  [{ end_reason: "expired" }, "Partial"],
  [{ end_reason: "terminated", completed: true }, "Completed"],
])("the table explains only plays that were cut short: %o", (end, text) => {
  render(
    <MemoryRouter>
      <Table>
        <TableBody>
          <HistoryTableRow row={row(end)} selected={false} onSelect={vi.fn()} />
        </TableBody>
      </Table>
    </MemoryRouter>,
  );
  expect(screen.getByText(/^(Partial|Completed)$/).closest("td")?.textContent).toBe(text);
});
