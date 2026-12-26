import { describe, expect, it } from "vitest";
import {
  dayKey,
  midnightsWithin,
  nextHourStart,
  timeZoneAbbreviation,
  timeZoneChoiceLabel,
  timeZoneName,
} from "./timeZone";

const WINTER = Date.parse("2026-01-02T18:00:00.000Z");
const HOUR = 60 * 60 * 1000;

describe("timeZoneName", () => {
  it("names a zone the way people do, not by its id", () => {
    expect(timeZoneName("Europe/Berlin", WINTER)).toBe("Central European Time");
    expect(timeZoneName("America/Los_Angeles", WINTER)).toBe("Pacific Time");
  });

  it("uses the name in force where the language has no generic one", () => {
    expect(timeZoneName("UTC", WINTER)).toBe("Coordinated Universal Time");
  });

  it("falls back to the id for a zone the browser does not know", () => {
    expect(timeZoneName("Mars/Olympus_Mons", WINTER)).toBe("Mars/Olympus_Mons");
  });

  it("tells apart zones that share a name by their city", () => {
    expect(timeZoneChoiceLabel("Europe/Berlin", WINTER)).toBe("Berlin · Central European Time");
    expect(timeZoneChoiceLabel("Europe/Paris", WINTER)).toBe("Paris · Central European Time");
  });
});

describe("midnightsWithin", () => {
  it("finds where a new day starts in the zone the times are shown in", () => {
    // 18:00 to 24:00 UTC: midnight is the window's end, not inside it.
    expect(midnightsWithin(WINTER, WINTER + 6 * HOUR, "UTC")).toEqual([]);
    // 19:00 to 01:00 in Berlin.
    expect(midnightsWithin(WINTER, WINTER + 6 * HOUR, "Europe/Berlin")).toEqual([
      WINTER + 5 * HOUR,
    ]);
    // 23:45 to 05:45 in Kathmandu, whose offset is not a whole half hour.
    const [midnight] = midnightsWithin(WINTER, WINTER + 6 * HOUR, "Asia/Kathmandu");
    expect(midnight).toBe(WINTER + 15 * 60 * 1000);
    expect(dayKey(midnight!, "Asia/Kathmandu")).toBe("2026-01-03");
    expect(dayKey(midnight! - 1, "Asia/Kathmandu")).toBe("2026-01-02");
  });

  it("does not mark a window that opens exactly at midnight", () => {
    const midnight = Date.parse("2026-01-03T00:00:00.000Z");
    expect(midnightsWithin(midnight, midnight + 6 * HOUR, "UTC")).toEqual([]);
  });
});

describe("timeZoneAbbreviation", () => {
  it("gives the few letters a zone is known by, where it has them", () => {
    expect(timeZoneAbbreviation("America/Los_Angeles", WINTER)).toBe("PST");
    expect(timeZoneAbbreviation("Europe/Berlin", WINTER)).toBe("CET");
    expect(timeZoneAbbreviation("UTC", WINTER)).toBe("UTC");
  });

  it("gives the offset for a zone with no abbreviation, and the id for an unknown one", () => {
    expect(timeZoneAbbreviation("Asia/Kathmandu", WINTER)).toBe("GMT+5:45");
    expect(timeZoneAbbreviation("Mars/Olympus_Mons", WINTER)).toBe("Mars/Olympus_Mons");
  });
});

describe("nextHourStart", () => {
  it("is the next time on the hour, never the present one", () => {
    expect(nextHourStart(WINTER + 10 * 60_000, "UTC")).toBe(WINTER + HOUR);
    expect(nextHourStart(WINTER, "UTC")).toBe(WINTER + HOUR);
  });

  it("finds the hour after a clock change that skips one's start", () => {
    // Lord Howe Island moves its clocks by half an hour: 2:00 becomes 2:30,
    // so after 1:30 the next time on the hour is 3:00.
    const before = Date.parse("2027-10-02T14:30:00.000Z");
    expect(nextHourStart(before, "Australia/Lord_Howe")).toBe(
      Date.parse("2027-10-02T16:00:00.000Z"),
    );
  });

  it("follows a zone whose hours start on the half or three-quarter hour", () => {
    // 18:10 UTC is 23:40 in Kolkata and 23:55 in Kathmandu.
    expect(nextHourStart(WINTER + 10 * 60_000, "Asia/Kolkata")).toBe(WINTER + 30 * 60_000);
    expect(nextHourStart(WINTER + 10 * 60_000, "Asia/Kathmandu")).toBe(WINTER + 15 * 60_000);
  });
});
