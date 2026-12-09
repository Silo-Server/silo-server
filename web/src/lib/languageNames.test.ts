// @vitest-environment node

import { afterEach, describe, expect, it, vi } from "vitest";

import { languageOptions } from "@/player/utils/languageNames";
import { resolveAppLocale, setAppLocale } from "./appLocale";
import {
  canonicalLanguageTag,
  canonicalLanguageWireValue,
  displayLanguageName,
  getLanguageName,
  loadLanguageNames,
  normalizeLanguageCode,
} from "./languageNames";

function applyLanguage(stored: string) {
  setAppLocale(
    resolveAppLocale({
      stored,
      navigatorLanguages: [],
      runtimeLocale: "en-US",
      hasCatalog: () => true,
      pseudoLocales: false,
    }),
  );
}

describe("languageNames", () => {
  afterEach(() => applyLanguage("en"));

  it("uses bundled English CLDR names for ISO 639-1 and ISO 639-3 values", () => {
    expect(displayLanguageName("sa")).toBe("Sanskrit");
    expect(displayLanguageName("se")).toBe("Northern Sami");
    expect(displayLanguageName("sm")).toBe("Samoan");
    expect(displayLanguageName("yue")).toBe("Cantonese");
  });

  it("preserves region and script specificity in names", () => {
    expect(displayLanguageName("pt-BR")).toBe("Brazilian Portuguese");
    expect(displayLanguageName("sr-Latn")).toBe("Serbian (Latin)");
  });

  it("canonicalizes ISO aliases without changing regional identity", () => {
    expect(canonicalLanguageTag("eng")).toBe("en");
    expect(canonicalLanguageTag("pt_BR")).toBe("pt-BR");
    expect(normalizeLanguageCode("fre-CA")).toBe("fr");
    expect(canonicalLanguageWireValue("Arabic")).toBe("ar");
    expect(canonicalLanguageWireValue("zh-Hant")).toBe("zh-Hant");
    expect(canonicalLanguageWireValue("unknown")).toBeNull();
  });

  it("distinguishes an unassigned tag from a translated language name", () => {
    expect(displayLanguageName("xx")).toBeNull();
    expect(getLanguageName("xx")).toBe("Unknown language (xx)");
    expect(getLanguageName("")).toBe("Unknown");
    expect(getLanguageName("ENG")).toBe("English");
  });

  it("names languages in the interface language once its data has loaded", async () => {
    const germanOption = () => languageOptions().find((option) => option.code === "de")?.label;
    applyLanguage("pt-BR");
    expect(displayLanguageName("de")).toBe("German");
    expect(germanOption()).toBe("German");
    await loadLanguageNames("pt-BR");
    expect(displayLanguageName("de")).toBe("alemão");
    expect(germanOption()).toBe("alemão");

    applyLanguage("zh-Hans");
    await loadLanguageNames("zh-Hans");
    expect(displayLanguageName("fr")).toBe("法语");
  });

  it("uses native Intl.DisplayNames without loading the FormatJS polyfill when supported", async () => {
    applyLanguage("de");
    await loadLanguageNames("de");
    expect(displayLanguageName("fr")).toBe("Französisch");
    expect(
      (Intl.DisplayNames as unknown as { __addLocaleData?: unknown }).__addLocaleData,
    ).toBeUndefined();
  });

  it("lazily installs the FormatJS polyfill when Intl.DisplayNames is missing", async () => {
    const originalDisplayNames = Intl.DisplayNames;
    try {
      Object.defineProperty(Intl, "DisplayNames", {
        value: undefined,
        configurable: true,
        writable: true,
      });
      vi.resetModules();
      const missingMod = await import("./languageNames");
      const missingAppLocale = await import("./appLocale");
      missingAppLocale.setAppLocale(missingAppLocale.ENGLISH_APP_LOCALE);

      await missingMod.loadLanguageNames("en");
      expect(
        typeof (Intl.DisplayNames as unknown as { __addLocaleData?: unknown }).__addLocaleData,
      ).toBe("function");
      expect(missingMod.displayLanguageName("sa")).toBe("Sanskrit");

      missingAppLocale.setAppLocale(
        missingAppLocale.resolveAppLocale({
          stored: "de",
          navigatorLanguages: [],
          runtimeLocale: "en-US",
          hasCatalog: () => true,
          pseudoLocales: false,
        }),
      );
      await missingMod.loadLanguageNames("de");
      expect(missingMod.displayLanguageName("fr")).toBe("Französisch");
    } finally {
      Object.defineProperty(Intl, "DisplayNames", {
        value: originalDisplayNames,
        configurable: true,
        writable: true,
      });
      vi.resetModules();
    }
  });

  it("falls back to the lazy polyfill and locale data when native Intl.DisplayNames lacks a locale", async () => {
    const originalDisplayNames = Intl.DisplayNames;
    const loaded: string[] = [];
    const nativeStub = function NativeStub(
      locales: string | string[],
      options: Intl.DisplayNamesOptions,
    ) {
      return new originalDisplayNames(locales, options);
    } as unknown as typeof Intl.DisplayNames;
    nativeStub.supportedLocalesOf = () => [];

    try {
      Object.defineProperty(Intl, "DisplayNames", {
        value: nativeStub,
        configurable: true,
        writable: true,
      });
      vi.resetModules();
      vi.doMock("@formatjs/intl-displaynames/polyfill-force.js", () => {
        loaded.push("polyfill");
        (nativeStub as unknown as { __addLocaleData?: () => void }).__addLocaleData = () => {};
        return {};
      });
      vi.doMock("@formatjs/intl-displaynames/locale-data/en.js", () => {
        loaded.push("en");
        return {};
      });
      vi.doMock("@formatjs/intl-displaynames/locale-data/de.js", () => {
        loaded.push("de");
        return {};
      });

      const fallbackMod = await import("./languageNames");
      const fallbackAppLocale = await import("./appLocale");
      fallbackAppLocale.setAppLocale(
        fallbackAppLocale.resolveAppLocale({
          stored: "de",
          navigatorLanguages: [],
          runtimeLocale: "en-US",
          hasCatalog: () => true,
          pseudoLocales: false,
        }),
      );
      await fallbackMod.loadLanguageNames("de");
      expect(loaded).toEqual(["polyfill", "en", "de"]);
      expect(fallbackMod.displayLanguageName("fr")).toBe("Französisch");
    } finally {
      vi.doUnmock("@formatjs/intl-displaynames/polyfill-force.js");
      vi.doUnmock("@formatjs/intl-displaynames/locale-data/en.js");
      vi.doUnmock("@formatjs/intl-displaynames/locale-data/de.js");
      Object.defineProperty(Intl, "DisplayNames", {
        value: originalDisplayNames,
        configurable: true,
        writable: true,
      });
      vi.resetModules();
    }
  });
});
