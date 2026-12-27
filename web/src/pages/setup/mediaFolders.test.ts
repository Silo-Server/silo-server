import { describe, expect, it } from "vitest";

import type { Library } from "@/api/types";

import {
  foldersOverlap,
  isMediaCandidate,
  libraryNameForFolder,
  libraryRequest,
  metadataLanguageFor,
  typeForFolder,
  withoutAddedFolders,
} from "./mediaFolders";

describe("suggested folders", () => {
  it("names a type only for a folder whose name has one meaning", () => {
    expect(typeForFolder("/mnt/media/Movies")).toBe("movies");
    expect(typeForFolder("/mnt/media/TV_Shows")).toBe("series");
    // Each of these can hold films, shows or both; a guess here would scan
    // them as the wrong thing.
    for (const name of ["Anime", "Kids", "Documentaries", "4K", "Movies 2"]) {
      expect(typeForFolder(`/mnt/media/${name}`), name).toBe("");
    }
  });

  it("leaves out system and download folders", () => {
    const names = ["movies", "@eaDir", "#recycle", ".Trash-1000", "lost+found", "Downloads"];
    expect(names.filter((name) => isMediaCandidate(`/mnt/media/${name}`))).toEqual(["movies"]);
  });

  it("drops a folder that is in a library, holds one or sits inside one", () => {
    const library = { paths: ["/mnt/media/movies", "/mnt/media/tv/kids/"] } as Library;
    expect(
      withoutAddedFolders(
        ["/mnt/media/movies", "/mnt/media/tv", "/mnt/media/movies-4k", "/mnt/media/anime"],
        [library],
      ),
    ).toEqual(["/mnt/media/movies-4k", "/mnt/media/anime"]);
    expect(foldersOverlap("/", "/mnt/media")).toBe(true);
  });

  it("turns folder names into library names", () => {
    expect(["tv", "tv_shows", "Kids Movies", "IMAX"].map(libraryNameForFolder)).toEqual([
      "TV",
      "TV Shows",
      "Kids Movies",
      "IMAX",
    ]);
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
      libraryRequest({ path: "/m", name: "M", type, language: "en" }).intro_detection_enabled;
    expect([request("series"), request("mixed"), request("movies")]).toEqual([true, true, false]);
  });
});
