import { afterEach, describe, expect, it, vi } from "vitest";
import type { MessageFormatElement } from "react-intl";

import { ENGLISH_APP_LOCALE, setAppLocale } from "@/lib/appLocale";
import { formatDate } from "@/lib/datetime";

import { createAppIntl, formatWith, serverTextWith, setAppIntl } from "./format";

const FSI = "\u2068";
const PDI = "\u2069";

// Hand-built ASTs in the generated catalog's shape.
const text = (value: string): MessageFormatElement => ({ type: 0, value });
const arg = (value: string): MessageFormatElement => ({ type: 1, value });

const translated = {
  "home.section.recentlyAddedIn": [text("Añadido en "), arg("library")],
  "home.section.continueWatching": [text("Seguir viendo")],
  "web.calendar.dayHeading": [
    arg("weekday"),
    text(" "),
    arg("day"),
    text(" "),
    {
      type: 5,
      value: "day",
      options: { "1": { value: [text("primero")] }, other: { value: [text("día")] } },
    } as MessageFormatElement,
  ],
};

afterEach(() => {
  setAppIntl(createAppIntl("en", {}));
  setAppLocale(ENGLISH_APP_LOCALE);
});

describe("serverTextWith", () => {
  const spanish = createAppIntl("es", translated);
  it.each([
    {
      name: "arguments fill the translation",
      intl: spanish,
      key: "home.section.recentlyAddedIn",
      args: { library: "Películas" },
      expected: "Añadido en Películas",
    },
    {
      name: "a missing argument falls back to the server's text",
      intl: spanish,
      key: "home.section.recentlyAddedIn",
      args: {} as Record<string, string>,
      expected: "Continue Watching",
    },
    {
      name: "a key the catalog lacks falls back",
      intl: spanish,
      key: "home.section.somethingNew",
      args: undefined,
      expected: "Continue Watching",
    },
  ])("$name", ({ intl, key, args, expected }) => {
    expect(serverTextWith(intl, key, args, "Continue Watching")).toBe(expected);
  });
});

describe("formatWith", () => {
  it("formats a message the language lacks in English, with English plural rules", () => {
    const japanese = createAppIntl("ja", {});
    expect(formatWith(japanese, "web.home.rows.addToOtherLibraries.confirm", { count: 1 })).toBe(
      "Add to 1 page",
    );
    expect(formatWith(japanese, "web.home.rows.addToOtherLibraries.confirm", { count: 3 })).toBe(
      "Add to 3 pages",
    );
  });

  it("keeps English bytes and selects on the raw value in a right-to-left language", () => {
    const values = { weekday: "Monday", month: "April", day: "1" };
    expect(formatWith(createAppIntl("en", {}), "web.calendar.dayHeading", values)).toBe(
      "Monday, April 1st",
    );
    // `day` is printed and selected on: the select must still see "1".
    expect(formatWith(createAppIntl("ar-XB", translated), "web.calendar.dayHeading", values)).toBe(
      `${FSI}Monday${PDI} 1 primero`,
    );
  });

  it.each([
    // An isolate around "01" would split "S01E03" and render it as "03 S01E".
    { name: "bare numbers", season: "01", episode: "03", expected: "S01E03" },
    // Next to Arabic text, an unisolated "2-3" would show as "3-2" and "8+" as "+8".
    { name: "a range", season: "2-3", episode: "03", expected: `S${FSI}2-3${PDI}E03` },
  ])(
    "isolates $name in a right-to-left language only where needed",
    ({ season, episode, expected }) => {
      const arabic = createAppIntl("ar-XB", {});
      expect(formatWith(arabic, "web.detail.episodeCode", { season, episode })).toBe(expected);
    },
  );
});

describe("Arabic digits follow the format locale", () => {
  const plural = (forms: Record<string, MessageFormatElement[]>): MessageFormatElement =>
    ({
      type: 6,
      value: "count",
      options: Object.fromEntries(Object.entries(forms).map(([form, value]) => [form, { value }])),
      offset: 0,
      pluralType: "cardinal",
    }) as MessageFormatElement;
  const pound = { type: 7 } as MessageFormatElement;
  // One message on screen: a plural count, a date, two counts passed as
  // numbers, and a title that is only digits (a string, so never changed).
  const arabic = {
    "web.home.rows.addToOtherLibraries.confirm": [
      plural({
        few: [text("أضف إلى "), pound, text(" صفحات")],
        other: [text("أضف إلى "), pound, text(" صفحة")],
      }),
      text(" · "),
      arg("date"),
      text(" · "),
      arg("count_text"),
      text(" · "),
      arg("minutes"),
      text(" · "),
      arg("title"),
    ],
    "web.item.dialog.yearInParens": [text("("), arg("year"), text(")")],
  };
  const values = { count: 3, count_text: 12, minutes: 45, title: "1917" };
  const ARABIC_INDIC = /^[^0-9]*[٠-٩][^0-9]*$/;
  const LATIN = /^[^٠-٩]*[0-9][^٠-٩]*$/;

  it.each([
    {
      name: "ar on ar-EG uses Arabic-Indic digits, as its dates do",
      tag: "ar",
      formatLocale: "ar-EG",
      dateDigits: ARABIC_INDIC,
      message: (date: string) => `أضف إلى ٣ صفحات · ${FSI}${date}${PDI} · ١٢ · ٤٥ · 1917`,
      year: "(١٩٩٩)",
    },
    {
      name: "ar on a Latin-default locale uses Latin digits",
      tag: "ar",
      formatLocale: "ar-AE",
      dateDigits: LATIN,
      message: (date: string) => `أضف إلى 3 صفحات · ${FSI}${date}${PDI} · 12 · 45 · 1917`,
      year: "(1999)",
    },
    {
      name: "English keeps its bytes on an Arabic-region format locale",
      tag: "en",
      formatLocale: "ar-EG",
      dateDigits: ARABIC_INDIC,
      message: () => "Add to 3 pages",
      year: "(1999)",
    },
  ])("$name", ({ tag, formatLocale, dateDigits, message, year }) => {
    const intl = createAppIntl(tag, tag === "en" ? {} : arabic, formatLocale);
    setAppLocale({ ...ENGLISH_APP_LOCALE, formatLocale });
    const date = formatDate(new Date(2026, 10, 7));
    expect(date).toMatch(dateDigits);
    expect(formatWith(intl, "web.home.rows.addToOtherLibraries.confirm", { ...values, date })).toBe(
      message(date),
    );
    expect(formatWith(intl, "web.item.dialog.yearInParens", { year: 1999 })).toBe(year);
  });
});

describe("ensureExtraMessages", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.resetModules();
  });

  // Fresh catalog and formatter modules, in German, with a LocaleProvider
  // stand-in that answers each extra request with `answer`.
  async function germanWithProvider(answer: (version: number) => "load" | "fail" | "own-fails") {
    vi.resetModules();
    const appLocale = await import("@/lib/appLocale");
    const catalog = await import("./catalog");
    const format = await import("./format");
    appLocale.setAppLocale({
      ...appLocale.ENGLISH_APP_LOCALE,
      language: "de",
      catalog: "de",
      formatLocale: "de-DE",
    });
    format.setAppIntl(format.createAppIntl("de", {}));
    const versions: number[] = [];
    const unregister = catalog.registerLocaleProvider();
    const unsubscribe = catalog.subscribeExtraRequest(() => {
      const version = catalog.extraMessagesRequestVersion();
      if (versions.includes(version)) return;
      versions.push(version);
      const outcome = answer(version);
      void catalog.loadExtraTranslations("de").then(({ messages }) => {
        format.setAppIntl(format.createAppIntl("de", messages), { extra: outcome !== "fail" });
        catalog.settleExtraLoad(outcome === "load" ? undefined : new Error("chunk 503"));
      });
    });
    return { catalog, format, versions, cleanup: () => (unsubscribe(), unregister()) };
  }

  it("rejects when the load fails, and a later open retries it", async () => {
    const { format, versions, cleanup } = await germanWithProvider((version) =>
      version === 1 ? "fail" : "load",
    );
    try {
      await expect(format.ensureExtraMessages()).rejects.toThrow("chunk 503");
      await format.ensureExtraMessages();
      expect(versions).toEqual([1, 2]);
      expect(format.extraMessagesReady()).toBe(true);
    } finally {
      cleanup();
    }
  });
});
