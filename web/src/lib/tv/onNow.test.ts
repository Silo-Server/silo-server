import { describe, expect, it } from "vitest";
import type { TVOnNowItem } from "@/api/v2/tv";
import { nextOnNowChangeMs, programHeading, titleWithYear } from "./onNow";

const T0 = Date.parse("2026-01-02T18:00:00.000Z");
const MINUTE = 60_000;
const iso = (ms: number) => new Date(ms).toISOString();

function program(title: string, startMs: number, endMs: number, subtitle?: string) {
  return {
    program: {
      id: `${title}@${startMs}`,
      channel_id: "ch",
      title,
      ...(subtitle ? { subtitle } : {}),
      start_at: iso(startMs),
      end_at: iso(endMs),
      categories: [],
      is_live: false,
      is_new: false,
    },
  };
}

function item(
  id: string,
  name: string,
  slots: { now?: TVOnNowItem["now"]; next?: TVOnNowItem["next"] } = {},
  number?: string,
): TVOnNowItem {
  return {
    channel: { id, name, number, mode: "scheduled", tags: [], favorite: false, listed: true },
    ...slots,
    ...(slots.now ? {} : { reason: "no_program" as const }),
  };
}

describe("nextOnNowChangeMs", () => {
  it("is the earliest end among the programs on air", () => {
    expect(
      nextOnNowChangeMs([
        item("a", "Movies", { now: program("Long Film", T0, T0 + 90 * MINUTE) }),
        item("b", "Shorts", { now: program("Short", T0, T0 + 7 * MINUTE) }),
      ]),
    ).toBe(T0 + 7 * MINUTE);
  });

  it("is the start of what follows on a channel with nothing on", () => {
    expect(
      nextOnNowChangeMs([
        item("a", "Movies", { now: program("Long Film", T0, T0 + 90 * MINUTE) }),
        item("b", "Gap", { next: program("After the Gap", T0 + 3 * MINUTE, T0 + 60 * MINUTE) }),
      ]),
    ).toBe(T0 + 3 * MINUTE);
  });

  it("is null when nothing on screen names an instant", () => {
    expect(nextOnNowChangeMs([item("a", "Empty")])).toBeNull();
    expect(nextOnNowChangeMs([])).toBeNull();
  });
});

describe("titleWithYear", () => {
  it("puts the year after the title", () => {
    expect(titleWithYear("The Glass Horizon", 2024)).toBe("The Glass Horizon (2024)");
  });

  it("leaves the title alone when there is no year to give", () => {
    expect(titleWithYear("The Glass Horizon", undefined)).toBe("The Glass Horizon");
    expect(titleWithYear("The Glass Horizon", 0)).toBe("The Glass Horizon");
    expect(titleWithYear("The Glass Horizon", -1)).toBe("The Glass Horizon");
    expect(titleWithYear("The Glass Horizon", 1999.5)).toBe("The Glass Horizon");
  });

  it("does not repeat a year the title already ends with, and adds one that differs", () => {
    expect(titleWithYear("Blade of Tin (1982)", 1982)).toBe("Blade of Tin (1982)");
    expect(titleWithYear("Blade of Tin ( 1982 ) ", 1982)).toBe("Blade of Tin ( 1982 ) ");
    // A remake named for the original's year, or a year inside the title.
    expect(titleWithYear("Blade of Tin (1982)", 2019)).toBe("Blade of Tin (1982) (2019)");
    expect(titleWithYear("2001: A Space Odyssey", 1968)).toBe("2001: A Space Odyssey (1968)");
  });

  it("gives an episode its series' year, after the series", () => {
    const summary = {
      media_item_id: "e",
      type: "episode" as const,
      title: "The Lighthouse",
      series_title: "Harbor of Salt",
      genres: [],
      year: 2021,
    };
    expect(programHeading({ title: "Harbor of Salt" }, summary)).toBe("Harbor of Salt (2021)");
    expect(programHeading({ title: "Harbor of Salt" }, undefined)).toBe("Harbor of Salt");
  });

  it("takes a live channel's year from its guide, and the catalog's over it", () => {
    expect(programHeading({ title: "Night Train", year: 1995 }, undefined)).toBe(
      "Night Train (1995)",
    );
    const summary = {
      media_item_id: "m",
      type: "movie" as const,
      title: "Night Train",
      genres: [],
      year: 1996,
    };
    expect(programHeading({ title: "Night Train", year: 1995 }, summary)).toBe(
      "Night Train (1996)",
    );
  });
});
