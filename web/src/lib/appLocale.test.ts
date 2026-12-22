import { describe, expect, it } from "vitest";
import { LOCALES } from "../locales/keys";
import { pickerLanguages, resolveAppLocale } from "./appLocale";

function resolve(stored: string | null, navigatorLanguages: string[] = []) {
  return resolveAppLocale({
    stored,
    navigatorLanguages,
    runtimeLocale: "en-US",
    hasCatalog: () => true,
    pseudoLocales: false,
  });
}

describe("resolveAppLocale", () => {
  // A synced catalog the web app can't select is the #5956 regression.
  it("offers and selects every language whose catalog ships, in its own direction", () => {
    const catalogs = LOCALES.filter((l) => !l.pseudo);
    expect(pickerLanguages(false).map((l) => l.tag)).toEqual(
      expect.arrayContaining(catalogs.map((l) => l.tag)),
    );
    for (const locale of catalogs) {
      expect(resolve(locale.tag)).toMatchObject({ language: locale.tag, dir: locale.dir });
    }
  });

  it("keeps a bare pt on Brazilian Portuguese", () => {
    expect(resolve(null, ["pt"]).language).toBe("pt-BR");
  });
});
