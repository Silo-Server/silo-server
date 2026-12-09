import { afterEach, describe, expect, it, vi } from "vitest";
import type { MessageFormatElement } from "react-intl";

import { ENGLISH_APP_LOCALE, setAppLocale } from "@/lib/appLocale";
import { formatDate } from "@/lib/datetime";
import { formatEpisodeCode } from "@/lib/episodeCardLabels";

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
      name: "a translated key wins",
      intl: spanish,
      key: "home.section.continueWatching",
      args: undefined,
      expected: "Seguir viendo",
    },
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
    {
      name: "no key falls back",
      intl: spanish,
      key: undefined,
      args: undefined,
      expected: "Continue Watching",
    },
  ])("$name", ({ intl, key, args, expected }) => {
    expect(serverTextWith(intl, key, args, "Continue Watching")).toBe(expected);
  });

  it("isolates printed arguments in a right-to-left language", () => {
    // The right-to-left pseudo-locale is always generated; `ar` is listed only once it ships.
    const arabic = createAppIntl("ar-XB", translated);
    expect(serverTextWith(arabic, "home.section.recentlyAddedIn", { library: "Movies" }, "x")).toBe(
      `Añadido en ${FSI}Movies${PDI}`,
    );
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

  it("leaves a code tag's value bare in a right-to-left language, so it copies as shown", () => {
    // The <code> element isolates its own text (app.css); isolate characters
    // inside it would only end up in a copy.
    const arabic = createAppIntl("ar-XB", {});
    const tag = (name: string) => (chunks: unknown[]) => `<${name}>${chunks.join("")}</${name}>`;
    expect(
      formatWith(arabic, "web.admin.users.deleteDialog.confirmLabel", {
        username: "rtl-copy-check",
        code: tag("code"),
      }),
    ).toBe("Type <code>rtl-copy-check</code> to confirm");
    // Elsewhere, inside a tag too, the value keeps its isolates.
    expect(
      formatWith(arabic, "web.admin.plugins.detail.missingConfig", {
        name: "TMDB",
        fields: "API key",
        b: tag("b"),
      }),
    ).toBe(
      `<b>Finish setting up ${FSI}TMDB${PDI}.</b> Add ${FSI}API key${PDI}. Until then it can't do its job.`,
    );
    // A code tag that holds more than the value doesn't isolate it alone.
    const mixed = createAppIntl("ar", {
      "home.section.recentlyAddedIn": [
        text("في "),
        { type: 8, value: "code", children: [text("cd "), arg("library")] },
      ],
    });
    expect(
      formatWith(mixed, "home.section.recentlyAddedIn", { library: "/srv", code: tag("code") }),
    ).toBe(`في <code>cd ${FSI}/srv${PDI}</code>`);
  });

  it.each([
    { tag: "url", id: "web.settings.connectApps.provider.tvCode", name: "activate_url" },
    { tag: "id", id: "web.item.split.previewHeading", name: "target_id" },
  ] as const)(
    "leaves a value bare in a right-to-left language inside a $tag tag",
    ({ tag, id, name }) => {
      // These tags render as <code> elements too, so they get the code tag's rule.
      const arabic = createAppIntl("ar-XB", {});
      const out = formatWith(arabic, id, {
        [name]: "/dev/dri",
        count: 2,
        file_count: 2,
        [tag]: (chunks: unknown[]) => `<${tag}>${chunks.join("")}</${tag}>`,
      });
      expect(out).toContain(`<${tag}>/dev/dri</${tag}>`);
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

  it("keeps Latin digits in an English fallback, whose plural # is Latin", () => {
    const intl = createAppIntl("ar", {}, "ar-EG");
    expect(formatWith(intl, "web.home.rows.addToOtherLibraries.confirm", { count: 3 })).toBe(
      "Add to 3 pages",
    );
    expect(formatWith(intl, "web.item.dialog.yearInParens", { year: 1999 })).toBe("(1999)");
  });

  it("keeps an episode code Latin beside a year in Arabic-Indic digits", () => {
    const intl = createAppIntl(
      "ar",
      {
        ...arabic,
        "web.detail.episodeCode": [text("م"), arg("season"), text("ح"), arg("episode")],
      },
      "ar-EG",
    );
    setAppIntl(intl);
    expect(formatEpisodeCode(1, 5)).toBe("م01ح05");
    expect(formatWith(intl, "web.item.dialog.yearInParens", { year: 1999 })).toBe("(١٩٩٩)");
  });
});

describe("ensureExtraMessages", () => {
  afterEach(() => {
    vi.resetModules();
  });

  it("defers extra-request notifications out of synchronous invocation when unloaded or ready", async () => {
    vi.resetModules();
    const catalog = await import("./catalog");
    const format = await import("./format");

    const notifications: number[] = [];
    const unsubscribe = catalog.subscribeExtraRequest(() => {
      notifications.push(catalog.extraMessagesRequestVersion());
    });
    try {
      expect(catalog.extraMessagesRequested()).toBe(false);
      // React.lazy invokes ensureExtraMessages synchronously during render;
      // external store subscribers must not run synchronously inside that call.
      const pending = format.ensureExtraMessages();
      expect(notifications).toEqual([]);
      expect(catalog.extraMessagesRequested()).toBe(false);

      await pending;
      expect(notifications).toEqual([1]);
      expect(catalog.extraMessagesRequested()).toBe(true);
      expect(format.extraMessagesReady()).toBe(true);
    } finally {
      unsubscribe();
    }

    // Same deferral when extra English is already ready before any request.
    vi.resetModules();
    const readyCatalog = await import("./catalog");
    const readyFormat = await import("./format");
    await readyCatalog.loadExtraEnglish();
    expect(readyFormat.extraMessagesReady()).toBe(true);
    expect(readyCatalog.extraMessagesRequested()).toBe(false);

    const readyNotifications: number[] = [];
    const unsubscribeReady = readyCatalog.subscribeExtraRequest(() => {
      readyNotifications.push(readyCatalog.extraMessagesRequestVersion());
    });
    try {
      const resolved = readyFormat.ensureExtraMessages();
      expect(readyNotifications).toEqual([]);
      await resolved;
      await Promise.resolve();
      expect(readyNotifications).toEqual([1]);
      expect(readyCatalog.extraMessagesRequested()).toBe(true);
    } finally {
      unsubscribeReady();
    }
  });

  it("waits for LocaleProvider in non-English locales and recovers after a transient load error", async () => {
    vi.resetModules();
    const appLocale = await import("@/lib/appLocale");
    const catalog = await import("./catalog");
    const format = await import("./format");

    const unregister = catalog.registerLocaleProvider();
    try {
      appLocale.setAppLocale({
        ...appLocale.ENGLISH_APP_LOCALE,
        language: "de",
        catalog: "de",
        formatLocale: "de-DE",
      });
      format.setAppIntl(format.createAppIntl("de", {}), { extra: false, admin: false });

      // Simulate LocaleProvider failing on attempt 1, then succeeding on retry.
      const seenVersions: number[] = [];
      let shouldFail = true;
      const unsubscribe = catalog.subscribeExtraRequest(() => {
        const version = catalog.extraMessagesRequestVersion();
        if (version === 0 || seenVersions.includes(version)) return;
        seenVersions.push(version);
        if (shouldFail) {
          queueMicrotask(() => {
            catalog.setExtraLoadError(new Error("transient chunk 503"));
          });
        } else {
          void catalog.loadExtraTranslations("de").then((extraMessages) => {
            format.setAppIntl(format.createAppIntl("de", extraMessages), {
              extra: true,
              admin: false,
            });
          });
        }
      });

      try {
        await expect(format.ensureExtraMessages()).rejects.toThrow("transient chunk 503");
        expect(seenVersions).toEqual([1]);
        expect(catalog.extraLoadFailure()).toBeInstanceOf(Error);

        shouldFail = false;
        let settled = false;
        const retry = format.ensureExtraMessages().then(() => {
          settled = true;
        });
        // Still waiting on LocaleProvider right after synchronous call.
        expect(settled).toBe(false);
        await retry;
        expect(settled).toBe(true);
        expect(seenVersions).toEqual([1, 2]);
        expect(catalog.extraLoadFailure()).toBeUndefined();
        expect(format.extraMessagesReady()).toBe(true);
      } finally {
        unsubscribe();
      }
    } finally {
      unregister();
      format.setAppIntl(format.createAppIntl("en", {}));
      appLocale.setAppLocale(appLocale.ENGLISH_APP_LOCALE);
    }
  });
});
