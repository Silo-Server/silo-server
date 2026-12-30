import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { useState, type ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";

import type { Library, LibraryProviderChainResponse } from "@/api/types";

import { useLibrarySettings, type LibrarySettingsEdit } from "./useLibrarySettings";

const entry = (slug: string, id: number, priority: number, local = false) => ({
  plugin_installation_id: id,
  capability_id: slug,
  provider_slug: slug,
  priority,
  enabled: true,
  local,
});
const chain = (first: "tvdb" | "tmdb"): LibraryProviderChainResponse => ({
  levels: Object.fromEntries(
    ["series", "season", "episode"].map((level) => [
      level,
      [
        entry("nfo", 1, 0, true),
        entry("tvdb", 3, first === "tvdb" ? 1 : 2),
        entry("tmdb", 2, first === "tmdb" ? 1 : 2),
      ],
    ]),
  ),
});

vi.mock("@/hooks/queries/admin/libraries", () => ({
  useLibraryProviders: () => ({ data: chain("tvdb") }),
  useLibraryProviderDefaults: () => ({ data: chain("tvdb"), isLoading: false }),
}));

// Saving replaces the whole provider chain, so a stale level would undo what
// another admin saved while the editor was open.
describe("saving a provider order over the library's current one", () => {
  it("changes only what was edited", () => {
    const library = { id: 4, type: "series" } as Library;
    const client = new QueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(
      () => {
        const [edit, onEdit] = useState<LibrarySettingsEdit>({});
        return useLibrarySettings({ library, type: "series", edit, onEdit });
      },
      { wrapper },
    );
    const [first, second] = result.current.remoteLevelChains["series"]!;
    act(() => result.current.reorderLevel("series", [second!, first!]));
    act(() => result.current.toggleLocalMetadata(false));

    // Meanwhile another admin put TMDB first everywhere, and turned TVDB off for episodes.
    const now = chain("tmdb");
    now.levels["episode"]![1]!.enabled = false;
    const saved = result.current.providersBodyOver(now).levels;
    const order = (level: string) =>
      saved[level]!.map((item) => `${item.capability_id}${item.enabled ? "" : " off"}`);
    expect(order("series")).toEqual(["nfo off", "tmdb", "tvdb"]);
    expect(order("season")).toEqual(["nfo off", "tmdb", "tvdb"]);
    expect(order("episode")).toEqual(["nfo off", "tmdb", "tvdb off"]);
  });
});

describe("the notice that saving refreshes the library for its language", () => {
  const changed = (library: Partial<Library> | null, metadataLanguage?: string) =>
    renderHook(
      () =>
        useLibrarySettings({
          library: library as Library | null,
          type: library?.type ?? "movies",
          edit: { metadataLanguage },
          onEdit: () => {},
        }),
      {
        wrapper: ({ children }: { children: ReactNode }) => (
          <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>
        ),
      },
    ).result.current.metadataLanguageChanged;

  it("shows only for an edit the server refreshes titles for", () => {
    const movies = { id: 4, type: "movies", metadata_language: " EN" };
    expect(changed(movies, "fr")).toBe(true);
    expect(changed(movies)).toBe(false);
    expect(changed(movies, "en")).toBe(false);
    expect(changed(null, "fr")).toBe(false);
    expect(changed({ ...movies, type: "audiobooks" }, "fr")).toBe(false);
  });
});
