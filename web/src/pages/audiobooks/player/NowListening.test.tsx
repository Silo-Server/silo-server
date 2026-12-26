import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { buildPlayerChapters } from "@/lib/audiobooks/chapters";
import { NowListening } from "./NowListening";
import type { AudiobookPlayback } from "./useAudiobookPlayback";
import type { AudiobookPrefs } from "./useAudiobookPrefs";

const chapter = (index: number, start_seconds: number, end_seconds: number) => ({
  index,
  title: `Part ${index + 1}`,
  source: "embedded",
  start_seconds,
  end_seconds,
});

it("shows the time left at the playback speed and the chapters already heard", () => {
  // At 1:15:00 of 2:00:00, in the silence after the second chapter.
  const chapters = buildPlayerChapters([
    {
      id: 1,
      duration_seconds: 7200,
      chapters: [chapter(0, 0, 1800), chapter(1, 1800, 4000), chapter(2, 5400, 7200)],
    },
  ]);
  const playback = {
    audioRef: { current: null },
    hasFile: true,
    currentTime: 4500,
    duration: 7200,
    buffered: null,
    rate: 1.5,
    chapters,
    currentChapter: chapters[1],
    chapterTimeLeft: 0,
    volume: 1,
    muted: false,
    sleep: { setting: { kind: "off" }, remainingMs: null, endOfChapterAvailable: true },
  } as unknown as AudiobookPlayback;
  const prefs = { skipBack: 15, skipForward: 30, choices: { back: [], forward: [] } };
  const view = (rate: number) => (
    <NowListening
      contentId="c"
      title="Book"
      posterUrl=""
      playback={{ ...playback, rate }}
      prefs={prefs as unknown as AudiobookPrefs}
      onCollapse={vi.fn()}
    />
  );
  const { rerender } = render(view(1.5));

  // 45 minutes of audio take 30 at 1.5x.
  const rightTime = screen.getByTestId("now-listening-right-time");
  expect(rightTime).toHaveTextContent("-30:00 at 1.5");
  expect(screen.getByText("30 min left")).toBeInTheDocument();
  fireEvent.click(rightTime);
  expect(rightTime).toHaveTextContent("2:00:00");
  fireEvent.click(rightTime);
  expect(rightTime).toHaveTextContent("-45:00");
  // Back at 1x the next click has to show something else.
  rerender(view(1));
  fireEvent.click(rightTime);
  expect(rightTime).toHaveTextContent("2:00:00");

  fireEvent.click(screen.getByRole("button", { name: "Chapters" }));
  const rows = within(screen.getByRole("menu")).getAllByRole("menuitem");
  expect(rows.map((row) => row.getAttribute("aria-current"))).toEqual([null, "true", null]);
  // A finished chapter says so to screen readers too.
  expect(rows.map((row) => /0 min left/.test(row.textContent ?? ""))).toEqual([true, false, false]);
  expect(rows[1]).toHaveTextContent("36:40");
});
