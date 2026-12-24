import { act, renderHook } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Library } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { useLibraryForm } from "./useLibraryForm";

const { mutate } = vi.hoisted(() => ({ mutate: vi.fn() }));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useCreateLibrary: () => ({ mutate, isPending: false }),
  useUpdateLibrary: () => ({ mutate, isPending: false }),
  useSetLibraryProviders: () => ({ mutate: vi.fn(), isPending: false }),
  useLibraryProviders: () => ({ data: { levels: {} } }),
  useLibraryProviderDefaults: () => ({
    data: {
      levels: {
        series: [
          {
            plugin_installation_id: 5,
            provider_slug: "league",
            capability_id: "league",
            enabled: false,
            priority: 0,
          },
        ],
      },
    },
    isLoading: false,
  }),
}));

beforeEach(() => mutate.mockClear());

type LibraryForm = ReturnType<typeof useLibraryForm>;

/** Applies `edit` to a form for `library`, submits it, and returns what the save sent. */
function submitted(library: Library | null, edit: (form: LibraryForm) => void) {
  const { result } = renderHook(() => useLibraryForm({ library }));
  act(() => edit(result.current));
  act(() => {
    result.current.submit();
  });
  return mutate.mock.calls[0]![0];
}

function fillNew(form: LibraryForm, name = "Library") {
  form.setName(name);
  form.updatePath(0, "/media");
}

describe("saving library processing settings", () => {
  it("sends an edited provider chain with creation so the first scan uses it", () => {
    const { result } = renderHook(() => useLibraryForm({ library: null }));
    act(() => {
      fillNew(result.current);
      result.current.handleTypeChange("series");
    });
    act(() => result.current.toggleLevelProvider("series", 0));
    act(() => {
      result.current.submit();
    });
    expect(mutate.mock.calls[0]![0]).toMatchObject({
      providers: {
        levels: { series: [{ plugin_installation_id: 5, capability_id: "league", enabled: true }] },
      },
    });
  });

  it.each(["homevideos", "shows"])("preserves video settings for %s", (type) => {
    const library = {
      id: 1,
      name: "Videos",
      type,
      paths: ["/media"],
      trailer_kinds: ["trailer"],
      chapter_thumbnails_enabled: true,
    } as Library;
    expect(submitted(library, (form) => form.setName("Renamed"))).toMatchObject({
      id: 1,
      body: { name: "Renamed", trailer_kinds: ["trailer"], chapter_thumbnails_enabled: true },
    });
  });

  it.each(["books", "podcasts"])("disables stale video settings after changing to %s", (type) => {
    const library = {
      id: 1,
      name: "Library",
      type: "series",
      paths: ["/media"],
      trailer_kinds: ["trailer"],
      chapter_thumbnails_enabled: true,
      intro_detection_enabled: true,
    } as Library;
    expect(submitted(library, (form) => form.handleTypeChange(type))).toMatchObject({
      id: 1,
      body: {
        type,
        trailer_kinds: [],
        chapter_thumbnails_enabled: false,
        intro_detection_enabled: false,
      },
    });
  });
});

describe("books library", () => {
  const books = {
    id: 1,
    name: "Books",
    type: "books",
    book_formats: ["audiobook", "ebook"],
    paths: ["/media"],
  } as Library;

  // The form can hold an outdated list; sending it would hide or show books.
  it("sends the formats only when they change", () => {
    expect(submitted(books, (form) => form.setName("Novels")).body).not.toHaveProperty(
      "book_formats",
    );
    mutate.mockClear();
    expect(submitted(books, (form) => form.setBookFormats(["audiobook"])).body).toMatchObject({
      book_formats: ["audiobook"],
    });
  });

  // The save hook shows no toast for this one, so the form has to.
  it("shows that the server refused the type", () => {
    const { result } = renderHook(() => useLibraryForm({ library: books }));
    act(() => result.current.handleTypeChange("movies"));
    act(() => {
      result.current.submit();
    });
    act(() =>
      mutate.mock.calls[0]![1].onError(
        new V2ProblemError("PATCH /api/v2/libraries/{id}", {
          type: "https://siloserver.org/docs/api/v2/problems/validation_failed",
          title: "Validation failed",
          status: 422,
          detail: "",
          instance: "",
          errors: [{ location: "body.type", code: "invalid", detail: "" }],
        }),
      ),
    );
    expect(result.current.errors.type).toBeTruthy();
  });
});

describe("seek preview switch", () => {
  const movies = { id: 1, name: "Movies", type: "movies", paths: ["/media"] } as Library;

  it("leaves the setting out of a save that does not change it", () => {
    const saved = submitted({ ...movies, trickplay_enabled: true }, (form) =>
      form.setName("Films"),
    );
    expect(saved.body).not.toHaveProperty("trickplay_enabled");
  });
});
