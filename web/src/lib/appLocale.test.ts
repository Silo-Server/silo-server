import { describe, expect, it } from "vitest";
import { LOCALES } from "../locales/keys";
import { resolveAppLocale } from "./appLocale";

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
  it("selects every language whose catalog ships, in its own direction", () => {
    for (const locale of LOCALES.filter((l) => !l.pseudo)) {
      expect(resolve(locale.tag)).toMatchObject({ language: locale.tag, dir: locale.dir });
    }
  });

  it("keeps a bare pt on Brazilian Portuguese", () => {
    expect(resolve(null, ["pt"]).language).toBe("pt-BR");
  });
});
