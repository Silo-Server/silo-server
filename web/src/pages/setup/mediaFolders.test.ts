import { describe, expect, it } from "vitest";

import type { CreateLibraryRequest, Library } from "@/api/types";

import {
  changedFolders,
  changedSettings,
  foldersOverlap,
  metadataLanguageFor,
  missingSettings,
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

describe("editing a library's settings", () => {
  it("sends only what was changed, so another admin's change stays", () => {
    const was = { metadata_language: "en", realtime_monitoring: true, trailer_kinds: ["trailer"] };
    expect(
      changedSettings(was as unknown as Library, {
        metadata_language: "en",
        realtime_monitoring: false,
        trailer_kinds: ["trailer"],
        chapter_thumbnails_enabled: true,
      }),
    ).toEqual({ realtime_monitoring: false, chapter_thumbnails_enabled: true });
  });

  it("omits an unchanged locale when editing another setting", () => {
    const was = { metadata_language: "pt-BR", realtime_monitoring: true } as Library;
    const body = { metadata_locale: "pt-BR", realtime_monitoring: false } as const;
    expect(changedSettings(was, body)).toEqual({ realtime_monitoring: false });
  });

  it.each<{ from: string; selection: Partial<CreateLibraryRequest> }>([
    { from: "pt-BR", selection: { metadata_locale: "pt-PT" } },
    { from: "pt-BR", selection: { metadata_language: "pt" } },
    { from: "pt", selection: { metadata_locale: "pt-BR" } },
  ])("sends an explicit change from $from to $selection", ({ from, selection }) => {
    expect(changedSettings({ metadata_language: from } as Library, selection)).toEqual(selection);
  });
});

describe("a library an earlier try already added", () => {
  it("gets what was changed since, back to a default too", () => {
    const added = {
      realtime_monitoring: true,
      trickplay_enabled: true,
      trickplay_generate: true,
      dialogue_processing_enabled: false,
      box_sets_enabled: false,
      box_set_min_movies: 2,
      box_sets_in_search: true,
    } as unknown as Library;
    // Seek previews were switched off again, which a create leaves out.
    expect(missingSettings(added, { realtime_monitoring: false })).toEqual({
      realtime_monitoring: false,
      trickplay_enabled: false,
    });
    expect(missingSettings(added, { trickplay_enabled: true })).toEqual({});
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
});
