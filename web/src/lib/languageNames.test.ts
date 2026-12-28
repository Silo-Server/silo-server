// @vitest-environment node

import { afterEach, describe, expect, it } from "vitest";

import { preferredSubtitleSearchLanguage } from "@/player/utils/languageNames";
import { resolveAppLocale, setAppLocale } from "./appLocale";
import {
  canonicalLanguageTag,
  canonicalLanguageWireValue,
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

  it("canonicalizes ISO aliases without changing regional identity", () => {
    expect(canonicalLanguageTag("eng")).toBe("en");
    expect(canonicalLanguageTag("pt_BR")).toBe("pt-BR");
    expect(normalizeLanguageCode("fre-CA")).toBe("fr");
    expect(canonicalLanguageWireValue("Arabic")).toBe("ar");
    expect(canonicalLanguageWireValue("zh-Hant")).toBe("zh-Hant");
    expect(canonicalLanguageWireValue("unknown")).toBeNull();
  });

  it("picks the listed subtitle language that matches a preference", () => {
    const pick = preferredSubtitleSearchLanguage;
    expect(pick("sr")).toBe("sr");
    expect(pick("pt-BR")).toBe("pt-BR");
    expect(pick("sr-Latn")).toBe("sr");
    expect(pick("nb")).toBe("no");
    expect(pick("is")).toBe("en");
    expect(pick(null)).toBe("en");
  });
});
