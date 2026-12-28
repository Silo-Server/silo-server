import { describe, expect, it } from "vitest";

import {
  changedFolders,
  foldersOverlap,
  libraryRequest,
  metadataLanguageFor,
  parentFolder,
} from "./mediaFolders";

describe("folders", () => {
  it("overlap when one is the other or holds it, not when names only start alike", () => {
    expect(foldersOverlap("/", "/mnt/media")).toBe(true);
    expect(foldersOverlap("/mnt/media/tv/kids/", "/mnt/media/tv")).toBe(true);
    expect(foldersOverlap("/mnt/media/movies", "/mnt/media/movies-4k")).toBe(false);
  });

  it("have a parent, up to the root", () => {
    expect(["/mnt/media/movies", "/mnt/media/", "/mnt", "/"].map(parentFolder)).toEqual([
      "/mnt/media",
      "/mnt",
      "/",
      "/",
    ]);
  });
});

describe("editing a library's folders", () => {
  it("keeps what another admin changed while the editor was open", () => {
    // Opened with a and b; here b was swapped for c, and there d was added and a removed.
    expect(changedFolders(["/a", "/b"], ["/a", "/c"], ["/b", "/d"])).toEqual(["/d", "/c"]);
  });
});

describe("a new library", () => {
  it("starts in the interface's language, by the codes libraries accept", () => {
    const offered = ["en", "pt", "zh", "no"];
    expect(metadataLanguageFor("pt-BR", offered)).toBe("pt");
    expect(metadataLanguageFor("zh-Hans", offered)).toBe("zh");
    expect(metadataLanguageFor("nb", offered)).toBe("no");
    expect(metadataLanguageFor("ca", offered)).toBe("en");
  });

  it("asks for intro detection where the editor does; the API leaves it off", () => {
    const request = (type: string) =>
      libraryRequest({ paths: ["/m"], name: "M", type, language: "en" }).intro_detection_enabled;
    expect([request("series"), request("mixed"), request("movies")]).toEqual([true, true, false]);
  });
});
