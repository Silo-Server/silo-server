import type { ReactNode } from "react";
import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Library } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";
import { useLibraryForm } from "./useLibraryForm";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
installV2Recorder();

const LIST = "GET /api/v2/libraries";
const CREATE = "POST /api/v2/libraries";
const UPDATE = "PATCH /api/v2/libraries/{id}";
const PROVIDERS = "GET /api/v2/libraries/{id}/providers";
const SAVE_PROVIDERS = "PUT /api/v2/libraries/{id}/providers";
const DEFAULTS = "GET /api/v2/libraries/provider-defaults";

const chain = (content_level: string, capability_id: string, enabled = true) => ({
  content_level,
  entries: [
    { plugin_installation_id: "5", capability_id, provider_slug: "league", priority: 0, enabled },
  ],
});
const sent = (level: ReturnType<typeof chain>) => ({
  content_level: level.content_level,
  entries: level.entries.map(({ provider_slug: _slug, ...entry }) => entry),
});

const DEFAULT_CHAINS: Record<string, ReturnType<typeof chain>[]> = {
  movies: [chain("movie", "films")],
  series: [chain("series", "shows"), chain("season", "shows"), chain("episode", "shows")],
  books: [chain("audiobook", "listen"), chain("ebook", "read")],
  podcasts: [],
};

const books = {
  id: 1,
  name: "Books",
  type: "books",
  book_formats: ["audiobook", "ebook"],
  paths: ["/media"],
} as Library;
const wire = (library: Library) => ({ ...library, id: String(library.id) });

/** What the fake server has now, which a form that was opened earlier does not. */
let server: Library;

beforeEach(() => {
  server = books;
  v2Recorder.answer(LIST, () => ({ items: [wire(server)], page: { has_more: false } }));
  v2Recorder.answer(UPDATE, ({ body }: RecordedCall) => {
    server = { ...server, ...(body as Partial<Library>) };
    return wire(server);
  });
  v2Recorder.answer(PROVIDERS, { levels: DEFAULT_CHAINS.books });
  v2Recorder.answer(SAVE_PROVIDERS, undefined);
  v2Recorder.answer(DEFAULTS, ({ query }: RecordedCall) => ({
    levels: DEFAULT_CHAINS[String(query?.library_type)] ?? [],
  }));
});

type LibraryForm = ReturnType<typeof useLibraryForm>;

async function openForm(library: Library | null) {
  const onClose = vi.fn();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  const { result, unmount } = renderHook(() => useLibraryForm({ library, onClose }), { wrapper });
  const ready = () => waitFor(() => expect(result.current.chainLoading).toBe(false));
  await ready();
  const edit = (change: (form: LibraryForm) => void) => act(() => change(result.current));
  const submit = () => act(() => void result.current.submit());
  return { form: result, onClose, unmount, ready, edit, submit };
}

const bodies = (operation: string) => v2Recorder.callsOf(operation).map(({ body }) => body);

describe("saving a library", () => {
  // Somebody else can have changed the rest since the form was opened.
  it("sends only the settings that the admin changed", async () => {
    const { onClose, edit, submit } = await openForm({
      ...books,
      trickplay_enabled: true,
      trailer_kinds: ["trailer"],
    });
    edit((form) => form.setName("Novels"));
    submit();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(bodies(UPDATE)).toEqual([{ name: "Novels" }]);
    expect(bodies(SAVE_PROVIDERS)).toEqual([]);
  });

  // The server replaces the whole list, so sending the old one would drop a folder that somebody
  // else added, and its titles with it.
  it("keeps the folders that came since the form was opened", async () => {
    const { onClose, edit, submit } = await openForm({ ...books, paths: ["/media", "/old"] });
    server = { ...books, paths: ["/media", "/old", "/added"] };
    edit((form) => form.removePath(1));
    edit((form) => form.mergeBrowsedPaths(["/new"]));
    submit();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(bodies(UPDATE)).toEqual([{ paths: ["/media", "/added", "/new"] }]);
  });

  // The form compares with what it last heard, which is then older than what the server has.
  it("takes back what a save without an answer may have changed", async () => {
    server = { ...books, book_formats: ["audiobook"] };
    const { form, onClose, edit, submit } = await openForm(server);
    v2Recorder.answer(UPDATE, ({ body }: RecordedCall) => {
      server = { ...server, ...(body as Partial<Library>), paths: ["/media", "/wrong", "/added"] };
      throw new TypeError("Failed to fetch");
    });
    edit((current) => current.setBookFormats(["audiobook", "ebook"]));
    edit((current) => current.mergeBrowsedPaths(["/wrong"]));
    submit();
    await waitFor(() => expect(bodies(UPDATE)).toHaveLength(1));
    await waitFor(() => expect(form.current.isPending).toBe(false));

    v2Recorder.answer(UPDATE, ({ body }: RecordedCall) => {
      server = { ...server, ...(body as Partial<Library>) };
      return wire(server);
    });
    edit((current) => current.setBookFormats(["audiobook"]));
    edit((current) => current.removePath(1));
    submit();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(server).toMatchObject({ book_formats: ["audiobook"], paths: ["/media", "/added"] });
  });

  it.each(["books", "podcasts"])("turns off video settings after a change to %s", async (type) => {
    const { onClose, edit, submit, ready } = await openForm({
      ...books,
      type: "series",
      book_formats: undefined,
      trailer_kinds: ["trailer"],
      chapter_thumbnails_enabled: true,
      intro_detection_enabled: true,
    });
    edit((form) => form.handleTypeChange(type));
    await ready();
    submit();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(bodies(UPDATE)).toEqual([
      {
        type,
        trailer_kinds: [],
        chapter_thumbnails_enabled: false,
        intro_detection_enabled: false,
        ...(type === "books" ? { book_formats: ["audiobook", "ebook"] } : {}),
      },
    ]);
  });

  // The save hook shows no toast for this one, so the form has to.
  it("shows that the server refused the type", async () => {
    const { form, onClose, edit, submit } = await openForm(books);
    v2Recorder.answer(UPDATE, () => {
      throw new V2ProblemError("updateLibrary", {
        type: "https://siloserver.org/docs/api/v2/problems/conflict",
        title: "Conflict",
        status: 409,
        detail: "",
        instance: "",
        errors: [{ location: "body.type", code: "conflict", detail: "" }],
      });
    });
    edit((current) => current.handleTypeChange("movies"));
    submit();
    await waitFor(() => expect(form.current.errors.type).toBeTruthy());
    expect(onClose).not.toHaveBeenCalled();
  });
});

describe("saving metadata providers", () => {
  it("sends an edited chain with a new library, so that the first scan uses it", async () => {
    v2Recorder.answer(CREATE, wire(books));
    const { edit, submit, ready } = await openForm(null);
    edit((form) => {
      form.setName("Shows");
      form.updatePath(0, "/media");
      form.handleTypeChange("series");
    });
    await ready();
    edit((form) => form.toggleLevelProvider("series", 0));
    submit();
    await waitFor(() => expect(bodies(CREATE)).toHaveLength(1));
    expect(bodies(CREATE)[0]).toMatchObject({
      type: "series",
      providers: {
        levels: [
          sent(chain("series", "shows", false)),
          sent(chain("season", "shows")),
          sent(chain("episode", "shows")),
        ],
      },
    });
  });

  it("sends a format again when a second try changes it back", async () => {
    const { form, onClose, edit, submit } = await openForm(books);
    v2Recorder.answer(SAVE_PROVIDERS, () => {
      throw new TypeError("Failed to fetch");
    });
    edit((current) => current.toggleLevelProvider("audiobook", 0));
    edit((current) => current.setBookFormats(["audiobook"]));
    submit();
    await waitFor(() => expect(bodies(SAVE_PROVIDERS)).toHaveLength(1));
    await waitFor(() => expect(form.current.isPending).toBe(false));
    expect(onClose).not.toHaveBeenCalled();

    v2Recorder.answer(SAVE_PROVIDERS, undefined);
    edit((current) => current.setBookFormats(["audiobook", "ebook"]));
    submit();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(bodies(UPDATE)).toEqual([
      { book_formats: ["audiobook"] },
      { book_formats: ["audiobook", "ebook"] },
    ]);
    expect(bodies(SAVE_PROVIDERS)).toHaveLength(2);
  });

  // As a new library of that type gets them. The levels of the old type are not in the way.
  it("saves the new type's default providers, whatever was edited before", async () => {
    v2Recorder.answer(PROVIDERS, { levels: DEFAULT_CHAINS.movies });
    const { onClose, edit, submit } = await openForm({ ...books, type: "movies" });
    edit((form) => form.toggleLevelProvider("movie", 0));
    edit((form) => form.handleTypeChange("series"));
    submit(); // Before the defaults have arrived.
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(bodies(SAVE_PROVIDERS)).toEqual([
      { levels: [chain("movie", "films"), ...DEFAULT_CHAINS.series!].map(sent) },
    ]);
  });

  // The server replaces the chains of all levels at once.
  it("goes on when the dialog closes, and keeps the other levels as they are now", async () => {
    const { onClose, unmount, edit, submit } = await openForm(books);
    let finishUpdate = (_library: unknown) => {};
    v2Recorder.answer(
      UPDATE,
      () =>
        new Promise((resolve) => {
          finishUpdate = resolve;
        }),
    );
    edit((form) => {
      form.setName("Novels");
      form.toggleLevelProvider("ebook", 0);
    });
    submit();
    await waitFor(() => expect(bodies(UPDATE)).toHaveLength(1));
    unmount();
    v2Recorder.answer(PROVIDERS, { levels: [chain("audiobook", "other"), chain("ebook", "read")] });
    finishUpdate(wire({ ...books, name: "Novels" }));
    await waitFor(() => expect(bodies(SAVE_PROVIDERS)).toHaveLength(1));
    expect(bodies(SAVE_PROVIDERS)).toEqual([
      { levels: [chain("audiobook", "other"), chain("ebook", "read", false)].map(sent) },
    ]);
    // It would close whatever is open by then.
    expect(onClose).not.toHaveBeenCalled();
  });
});
