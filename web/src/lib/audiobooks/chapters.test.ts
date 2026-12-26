import { expect, it } from "vitest";
import { buildPlayerChapters, chapterSleepEnd } from "./chapters";

const chapter = (index: number, start_seconds: number, end_seconds: number) => ({
  index,
  title: `Chapter ${index + 1}`,
  source: "embedded",
  start_seconds,
  end_seconds,
});

it("never lets a chapter run into the next file", () => {
  const chapters = buildPlayerChapters([
    // The precise length of the file, past its whole seconds.
    { id: 1, duration_seconds: 300, chapters: [chapter(0, 0, 300.4)] },
    // A marker at the end of the file, and one just past it.
    {
      id: 2,
      duration_seconds: 300,
      chapters: [chapter(0, 0, 300), chapter(1, 300, 300), chapter(2, 300.3, 300.4)],
    },
    { id: 3, duration_seconds: 300, chapters: [chapter(0, 0, 300)] },
  ]);
  expect(chapters.map((c) => [c.start_seconds, c.end_seconds])).toEqual([
    [0, 300],
    [300, 600],
    [600, 600],
    [600, 600],
    [600, 900],
  ]);
  expect(chapterSleepEnd(chapters, 600)).toBe(900);
});
