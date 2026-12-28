import { describe, expect, it } from "vitest";
import { t as format, type Translate } from "@/i18n";
import { clockTimes, episodeParts, overviewText, startTime, upcomingTime } from "./programText";

describe("episodeParts", () => {
  it("names an untitled episode only when it has no season to give a code", () => {
    const untitled = { episode_number: 2, subtitle: "Episode 2" };
    expect(episodeParts(format as Translate, untitled)).toEqual({ code: "", name: "Episode 2" });
    expect(episodeParts(format as Translate, { ...untitled, season_number: 1 }).name).toBe("");
  });
});

describe("clockTimes", () => {
  it("gives the minutes of a span that crosses one", () => {
    expect(clockTimes("2026-01-02T18:00:00.000Z", "2026-01-02T19:30:00.000Z", "UTC")).toEqual({
      start: "6:00 PM",
      end: "7:30 PM",
    });
  });

  it("gives the seconds of a span inside one minute, so it never reads as the same time twice", () => {
    expect(clockTimes("2026-01-02T18:00:05.000Z", "2026-01-02T18:00:45.000Z", "UTC")).toEqual({
      start: "6:00:05 PM",
      end: "6:00:45 PM",
    });
  });
});

describe("overviewText", () => {
  // The server cuts an overview to 280 characters, wherever that falls.
  const cut = (
    "In the twelfth year of his unforgettable odyssey he " + "struggles on and ".repeat(20)
  )
    .slice(0, 280)
    .replace(/ $/, "x");

  it("leaves a whole overview as it is", () => {
    expect(overviewText("A cartographer redraws a city that keeps moving.")).toBe(
      "A cartographer redraws a city that keeps moving.",
    );
    expect(overviewText(undefined)).toBe("");
  });

  it("ends an overview the server cut at its last whole word, with an ellipsis", () => {
    const text = overviewText(cut);
    expect(text.endsWith("\u2026")).toBe(true);
    expect(text.length).toBeLessThanOrEqual(281);
    // What is left is whole words of the original.
    const kept = text.slice(0, -1);
    expect(cut.startsWith(kept)).toBe(true);
    expect(cut.charAt(kept.length)).toBe(" ");
  });

  it("leaves a long overview that ends its sentence", () => {
    const whole = "Word ".repeat(55).trim() + ".";
    expect(overviewText(whole)).toBe(whole);
  });

  it("keeps every character of a cut text that has no spaces", () => {
    const text = "\u5B57".repeat(280);
    expect(overviewText(text)).toBe(text + "\u2026");
  });
});

describe("clockTimes for a short span", () => {
  const at = (time: string) => Date.parse(`2026-01-02T${time}Z`);

  it("gives a clip under two minutes its seconds, though it crosses a minute", () => {
    // Twenty seconds: "10:06 AM to 10:07 AM" would read as a minute.
    expect(clockTimes(at("10:06:43"), at("10:07:03"), "UTC")).toEqual({
      start: "10:06:43 AM",
      end: "10:07:03 AM",
    });
    expect(startTime(at("10:06:43"), at("10:07:03"), "UTC")).toBe("10:06:43 AM");
  });

  it("leaves minutes alone where they say everything", () => {
    expect(clockTimes(at("10:06:00"), at("10:07:00"), "UTC")).toEqual({
      start: "10:06 AM",
      end: "10:07 AM",
    });
    expect(clockTimes(at("10:06:43"), at("10:36:43"), "UTC")).toEqual({
      start: "10:06 AM",
      end: "10:36 AM",
    });
    expect(startTime(at("10:00:00"), at("11:30:00"), "UTC")).toBe("10:00 AM");
  });
});

describe("when a later program starts", () => {
  // The plain formatter, for text with no markup.
  const t = format as unknown as Translate;
  const NEW_YORK = "America/New_York";
  it.each([
    ["the same day", "2026-03-07T18:00:00-05:00", "2026-03-07T21:15:00-05:00", "9:15 PM"],
    ["the next day", "2026-03-07T18:00:00-05:00", "2026-03-08T01:15:00-05:00", "Tomorrow 1:15 AM"],
    // A day of 23 hours lies between.
    [
      "two days on",
      "2026-03-07T23:30:00-05:00",
      "2026-03-09T00:15:00-04:00",
      "Mon, Mar 9 12:15 AM",
    ],
    [
      "the day before",
      "2026-03-08T00:30:00-05:00",
      "2026-03-07T23:59:00-05:00",
      "Sat, Mar 7 11:59 PM",
    ],
  ])("says it for %s", (_when, now, start, text) => {
    expect(upcomingTime(t, Date.parse(start), Date.parse(now), NEW_YORK)).toBe(text);
  });
});
