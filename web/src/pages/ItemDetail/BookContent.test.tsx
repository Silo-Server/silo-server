import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { toast, type Action } from "sonner";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import type { ItemDetail as Item } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import { expireEditionProgress } from "@/hooks/queries/mediaSurfaceRefresh";
import { applyEditionProgress } from "@/hooks/queries/playbackProgressCache";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";
import adminBook from "../../../../contracts/api/v2/fixtures/admin_book_editions.json";
import book from "../../../../contracts/api/v2/fixtures/get_catalog_item_book.json";
// Loaded up front, because the page loads it lazily.
import "./BookContent";
import ItemDetail from "./index";

const { startPlayback } = vi.hoisted(() => ({ startPlayback: vi.fn() }));
vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("@/pages/audiobooks/player/audiobookPlaybackContext", () => ({
  useAudiobookPlaybackController: () => ({ active: null, activeRequest: null, startPlayback }),
}));
vi.mock("@/hooks/useAuth", () => {
  const user = { id: 1, role: "admin", download_allowed: true };
  return { useAuth: () => ({ user }), useOptionalAuth: () => ({ user }) };
});
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p", is_primary: true }, hasSelectedProfile: true }),
}));
// Its carousel needs a layout.
vi.mock("@/pages/audiobooks/components/RelatedRail", () => ({ RelatedRail: () => null }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
installV2Recorder();

const ITEM = "GET /api/v2/catalog/items/{id}";
const EDITIONS = "GET /api/v2/admin/books/{id}/editions";
const LINK = "PUT /api/v2/admin/books/{id}/editions/{content_id}";
const MOVE_OUT = "DELETE /api/v2/admin/books/{id}/editions/{content_id}";
const [narrated, second, ebook] = book.book.editions;

const OTHER = {
  ...book,
  content_id: "book-other",
  title: "The Long Road Home",
  book: { ...book.book, editions: [{ ...ebook, content_id: "other-ebook" }] },
};

let client: QueryClient;

function problem(status: number, code?: string) {
  return new V2ProblemError("getCatalogItem", {
    type: "https://siloserver.org/docs/api/v2/problems/conflict",
    title: "",
    status,
    detail: "",
    instance: "",
    errors: code ? [{ location: "path.content_id", code, detail: "" }] : [],
  });
}

/** The page's book with other editions. */
const withEditions = (editions: unknown[]) => ({ ...book, book: { ...book.book, editions } });

/** Holds the answers to an item's page until the test gives one. */
function holdAnswers(itemId: string) {
  let finish = (_item: unknown) => {};
  const held = new Promise((resolve) => (finish = resolve));
  v2Recorder.answer(ITEM, ({ path }: RecordedCall) => {
    if (path.endsWith(itemId)) return held;
    return path.endsWith(OTHER.content_id) ? OTHER : book;
  });
  return (item: unknown) => act(async () => finish(item));
}

/** What a refresh of an item's page brings while it is open. */
async function refreshed(id: string, item: unknown) {
  await act(async () => {
    client.setQueryData(catalogKeys.itemDetail(id), item as Item);
  });
}

beforeEach(() => {
  startPlayback.mockClear();
  vi.mocked(toast.success).mockClear();
  v2Recorder.answer(ITEM, ({ path }: RecordedCall) => {
    const id = path.split("/").pop();
    if (id === book.content_id) return book;
    if (id === OTHER.content_id) return OTHER;
    const { book: _book, ...item } = book;
    return { ...item, content_id: id, type: "audiobook", work_id: book.content_id };
  });
  v2Recorder.answer(EDITIONS, adminBook);
});

function openPage(address: string) {
  const router = createMemoryRouter([{ path: "/item/:id", element: <ItemDetail /> }], {
    initialEntries: [address],
  });
  client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 60_000 } },
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

const selected = () => screen.getAllByRole("button", { pressed: true }).map((b) => b.ariaLabel);

describe("the page of a book", () => {
  // Notifications, the history and the Continue cards of older versions have such addresses.
  it("opens for an edition's address, with that edition playing", async () => {
    const router = openPage("/item/1840000000000000003?libraryId=2&play=1");
    await screen.findByRole("heading", { level: 1, name: book.title });
    expect(router.state.location.pathname).toBe(`/item/${book.content_id}`);
    expect(selected()).toEqual([expect.stringContaining("Sam Okoro")]);
    await waitFor(() => expect(startPlayback).toHaveBeenCalledTimes(1));
    expect(startPlayback.mock.calls[0]![0]).toMatchObject({
      contentId: "1840000000000000003",
      narrator: "Sam Okoro",
      initialPositionSeconds: second!.position_seconds! - 10, // the player's small step back
    });
  });

  // The player counts a chapter from the start of its file; the page's count over all files.
  it("plays the edition itself, with the chapters of each of its files", async () => {
    openPage(`/item/${book.content_id}`);
    fireEvent.click(await screen.findByRole("button", { name: "Resume · Chapter 2" }));
    const { contentId, files } = startPlayback.mock.calls[0]![0];
    expect(contentId).toBe(narrated!.content_id);
    expect(
      files.map((file: { id: number; chapters: { index: number; start_seconds: number }[] }) => [
        file.id,
        file.chapters.map((chapter) => [chapter.index, chapter.start_seconds]),
      ]),
    ).toEqual([
      [
        301,
        [
          [0, 0],
          [1, 8400],
        ],
      ],
      [302, [[2, 0]]],
    ]);
  });

  it("plays nothing for a link to an edition that left the book", async () => {
    const router = openPage(`/item/${book.content_id}?edition=gone&play=1&restart=1`);
    await screen.findByRole("heading", { level: 1, name: book.title });
    await waitFor(() => expect(v2Recorder.callsOf(ITEM)).toHaveLength(2));
    expect(router.state.location.search).toBe("?edition=gone");
    await act(async () => {});
    expect(startPlayback).not.toHaveBeenCalled();
  });

  it("resumes where the player or the reader last was, also before the server is asked", async () => {
    openPage(`/item/${book.content_id}`);
    await screen.findByRole("heading", { level: 1, name: book.title });
    act(() => {
      applyEditionProgress(client, narrated!.content_id, 12800 / 36000, 12800);
      applyEditionProgress(client, ebook!.content_id, 0.4);
    });
    expect(await screen.findByRole("link", { name: "Read · 40%" })).toBeDefined();
    fireEvent.click(screen.getByRole("button", { name: "Resume · Chapter 2" }));
    expect(startPlayback.mock.calls[0]![0].initialPositionSeconds).toBe(12790);
  });

  it("asks for the position again after another device has played", async () => {
    openPage(`/item/${book.content_id}`);
    const resume = await screen.findByRole("button", { name: "Resume · Chapter 2" });
    v2Recorder.answer(ITEM, withEditions([{ ...narrated, position_seconds: 12800 }]));
    // The event names the edition and has no position.
    act(() => expireEditionProgress(client, narrated!.content_id, "none"));
    fireEvent.click(resume);
    await waitFor(() => expect(startPlayback).toHaveBeenCalledTimes(1));
    expect(startPlayback.mock.calls[0]![0].initialPositionSeconds).toBe(12790);
  });

  // An answer that comes too late would move the player back, or start a book that was left.
  it.each(["starts from the beginning", "opens another book"])(
    "drops a waiting Resume when the person %s",
    async (wish) => {
      const router = openPage(`/item/${book.content_id}`);
      const resume = await screen.findByRole("button", { name: "Resume · Chapter 2" });
      const answer = holdAnswers(book.content_id);
      act(() => expireEditionProgress(client, narrated!.content_id, "none"));
      fireEvent.click(resume);
      await waitFor(() => expect(v2Recorder.callsOf(ITEM)).toHaveLength(2));
      if (wish === "opens another book") {
        await act(() => router.navigate(`/item/${OTHER.content_id}`));
        await screen.findByRole("heading", { level: 1, name: OTHER.title });
      } else {
        fireEvent.click(screen.getByRole("button", { name: "Listen from Start" }));
      }
      await answer(book);
      expect(startPlayback.mock.calls.map(([request]) => request.initialPositionSeconds)).toEqual(
        wish === "opens another book" ? [] : [0],
      );
    },
  );

  it("shows the edition used last elsewhere, once the server says so", async () => {
    const router = openPage(`/item/${OTHER.content_id}`);
    await screen.findByRole("heading", { level: 1, name: OTHER.title });
    await refreshed(book.content_id, book);
    act(() => expireEditionProgress(client, second!.content_id, "none"));
    const answer = holdAnswers(book.content_id);
    await act(() => router.navigate(`/item/${book.content_id}`));
    await screen.findByRole("heading", { level: 1, name: book.title });
    await answer({ ...book, play_content_id: second!.content_id });
    await waitFor(() => expect(selected()).toEqual([expect.stringContaining("Sam Okoro")]));
    fireEvent.click(screen.getByRole("button", { name: /^Resume/ }));
    expect(startPlayback.mock.calls[0]![0].contentId).toBe(second!.content_id);
  });

  it("marks the ebook of the click when the connection comes back", async () => {
    const MARK = "POST /api/v2/watched/{id}";
    v2Recorder.answer(MARK, undefined);
    const other = { ...ebook, content_id: "other-ebook", publisher: "South Press" };
    v2Recorder.answer(ITEM, withEditions([ebook, other]));
    openPage(`/item/${book.content_id}?edition=${ebook!.content_id}`);
    const button = await screen.findByRole("button", { name: "Mark Read" });
    try {
      act(() => onlineManager.setOnline(false));
      fireEvent.click(button);
      await waitFor(() =>
        expect(client.getMutationCache().getAll().at(-1)?.state.isPaused).toBe(true),
      );
      fireEvent.click(screen.getByRole("button", { name: /^Switch to this edition: South/ }));
      await waitFor(() => expect(selected()).toEqual([expect.stringContaining("South Press")]));
      act(() => onlineManager.setOnline(true));
      await waitFor(() => expect(v2Recorder.callsOf(MARK)).toHaveLength(1));
      expect(v2Recorder.callsOf(MARK)[0]!.path).toBe(`/api/v2/watched/${ebook!.content_id}`);
    } finally {
      onlineManager.setOnline(true);
    }
  });

  // The cached copy of the edition would send the page back and forth for ever.
  it("asks an edition again where it is, once, when its book is gone", async () => {
    const editionId = narrated!.content_id;
    const answers = ["gone-book", "new-book"];
    v2Recorder.answer(ITEM, ({ path }: RecordedCall) => {
      if (!path.endsWith(editionId)) throw problem(404);
      const { book: _book, ...item } = book;
      return { ...item, content_id: editionId, type: "audiobook", work_id: answers.shift() };
    });
    v2Recorder.answer("GET /api/v2/user/libraries", { items: [], page: { has_more: false } });
    openPage(`/item/${editionId}`);
    await screen.findByRole(
      "heading",
      { name: "This item isn't available" },
      { timeout: 4000 }, // four pages later
    );
    expect(v2Recorder.callsOf(ITEM).map(({ path }) => path.split("/").pop())).toEqual([
      editionId,
      "gone-book",
      editionId,
      "new-book",
    ]);
  });

  async function openLinkDialog() {
    v2Recorder.answer("POST /api/v2/catalog/query", { items: [OTHER], page: { has_more: false } });
    v2Recorder.answer("GET /api/v2/catalog/items", { items: [OTHER], page: { has_more: false } });
    openPage(`/item/${book.content_id}`);
    fireEvent.keyDown(await screen.findByRole("button", { name: "More actions" }), {
      key: "Enter",
    });
    fireEvent.click(await screen.findByRole("menuitem", { name: "Link Edition" }));
    const dialog = within(await screen.findByRole("dialog"));
    fireEvent.click(await dialog.findByRole("radio", { name: /The Long Road Home/ }));
    return dialog;
  }

  /** The dialog's button, once the picked book is looked up. */
  async function linkButton(dialog: Awaited<ReturnType<typeof openLinkDialog>>, name: string) {
    const button = await dialog.findByRole("button", { name });
    await waitFor(() => expect(button).toBeEnabled());
    return button;
  }

  it("links nothing in place of a chosen edition that went away", async () => {
    const [first, second, third] = ["first", "second", "third"].map((id) => ({
      ...ebook,
      content_id: id,
      publisher: `${id} press`,
    }));
    const other = (...editions: unknown[]) => ({ ...OTHER, book: { ...OTHER.book, editions } });
    v2Recorder.answer(ITEM, ({ path }: RecordedCall) =>
      path.endsWith(OTHER.content_id) ? other(first, second) : book,
    );
    const dialog = await openLinkDialog();
    fireEvent.click(await dialog.findByRole("radio", { name: /first press/ }));
    await refreshed(OTHER.content_id, other(second, third));
    const link = dialog.getByRole("button", { name: "Link Book" });
    await waitFor(() => expect(link).toBeDisabled());
    fireEvent.click(dialog.getByRole("radio", { name: /second press/ }));
    expect(link).toBeEnabled();
  });

  // The ID of a whole book links all of its editions, also those that the dialog has not shown.
  it("links nothing while the picked book is being looked up", async () => {
    v2Recorder.answer(LINK, adminBook);
    const answer = holdAnswers(OTHER.content_id);
    const dialog = await openLinkDialog();
    await waitFor(() => expect(v2Recorder.callsOf(ITEM)).toHaveLength(2));
    expect(dialog.getByRole("button", { name: "Link Book" })).toBeDisabled();
    await answer({ ...OTHER, book: { ...OTHER.book, editions: [ebook, second] } });
    await waitFor(() => expect(dialog.getByRole("button", { name: "Link Book" })).toBeEnabled());
  });

  // Undo in an answer can be an earlier change, or another curator's.
  it("offers to undo the change of its message, and no other", async () => {
    const UNDO = "POST /api/v2/admin/books/{id}/editions/changes/{change_id}/undo";
    v2Recorder.answer(UNDO, adminBook);
    const change = { ...adminBook.undo, id: "61" };
    const offered = () => vi.mocked(toast.success).mock.calls.at(-1)?.[1]?.action;

    v2Recorder.answer(LINK, { ...adminBook, change });
    const dialog = await openLinkDialog();
    fireEvent.click(await linkButton(dialog, "Link Book"));
    await waitFor(() => expect(offered()).toBeDefined());
    act(() => (offered() as Action).onClick({} as Parameters<Action["onClick"]>[0]));
    await waitFor(() => expect(v2Recorder.callsOf(UNDO)).toHaveLength(1));
    expect(v2Recorder.callsOf(UNDO)[0]!.path).toContain("/changes/61/undo");

    // Moving out has no answer, and somebody else changed the book before it was read again.
    vi.mocked(toast.success).mockClear();
    v2Recorder.answer(MOVE_OUT, undefined);
    fireEvent.keyDown(screen.getByRole("button", { name: "More actions for Sam Okoro" }), {
      key: "Enter",
    });
    fireEvent.click(await screen.findByRole("menuitem", { name: "Move to Its Own Book" }));
    await waitFor(() => expect(toast.success).toHaveBeenCalledTimes(1));
    expect(offered()).toBeUndefined();
  });

  it("asks again when the edition of a refusal was replaced by another", async () => {
    v2Recorder.answer(LINK, () => {
      throw problem(409, "separated");
    });
    const dialog = await openLinkDialog();
    fireEvent.click(await linkButton(dialog, "Link Book"));
    await linkButton(dialog, "Link Anyway");
    const replaced = { ...ebook, content_id: "replacement", publisher: "South Press" };
    await refreshed(OTHER.content_id, {
      ...OTHER,
      book: { ...OTHER.book, editions: [replaced] },
    });
    const link = dialog.getByRole("button", { name: "Link Anyway" });
    await waitFor(() => expect(link).toBeDisabled());
    fireEvent.click(dialog.getByRole("radio", { name: /South Press/ }));
    expect(link).toBeEnabled();
  });

  // The message asks to check the editions, which the page then has to show.
  it("reads the page of a book in one library again when the book has changed", async () => {
    v2Recorder.answer(MOVE_OUT, () => {
      throw problem(412);
    });
    openPage(`/item/${book.content_id}?libraryId=2`);
    fireEvent.keyDown(await screen.findByRole("button", { name: "More actions for Sam Okoro" }), {
      key: "Enter",
    });
    fireEvent.click(await screen.findByRole("menuitem", { name: "Move to Its Own Book" }));
    await waitFor(() => expect(v2Recorder.callsOf(EDITIONS)).toHaveLength(2));
    expect(v2Recorder.callsOf(ITEM)).toHaveLength(2);
  });

  it("links an edition by its own ID when somebody recorded the books as different", async () => {
    v2Recorder.answer(LINK, ({ path }: RecordedCall) => {
      if (path.endsWith("/other-ebook")) return adminBook;
      throw problem(409, "separated");
    });
    const dialog = await openLinkDialog();
    fireEvent.click(await linkButton(dialog, "Link Book"));
    fireEvent.click(await linkButton(dialog, "Link Anyway"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(v2Recorder.callsOf(LINK).map(({ path }) => path.split("/").pop())).toEqual([
      "book-other",
      "other-ebook",
    ]);
  });
});
