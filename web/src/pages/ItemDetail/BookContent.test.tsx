import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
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
installV2Recorder();

const ITEM = "GET /api/v2/catalog/items/{id}";
const LINK = "PUT /api/v2/admin/books/{id}/editions/{content_id}";
const [narrated, , ebook] = book.book.editions;

const OTHER = {
  ...book,
  content_id: "book-other",
  title: "The Long Road Home",
  book: { ...book.book, editions: [{ ...ebook, content_id: "other-ebook" }] },
};

beforeEach(() => {
  startPlayback.mockClear();
  v2Recorder.answer(ITEM, ({ path }: RecordedCall) => {
    const id = path.split("/").pop();
    if (id === book.content_id) return book;
    if (id === OTHER.content_id) return OTHER;
    const { book: _book, ...item } = book;
    return { ...item, content_id: id, type: "audiobook", work_id: book.content_id };
  });
  v2Recorder.answer("GET /api/v2/admin/books/{id}/editions", adminBook);
});

function openPage(address: string) {
  const router = createMemoryRouter([{ path: "/item/:id", element: <ItemDetail /> }], {
    initialEntries: [address],
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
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
      initialPositionSeconds: 0,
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

  it("links an edition by its own ID when somebody recorded the books as different", async () => {
    v2Recorder.answer("POST /api/v2/catalog/query", { items: [OTHER], page: { has_more: false } });
    v2Recorder.answer("GET /api/v2/catalog/items", { items: [OTHER], page: { has_more: false } });
    v2Recorder.answer(LINK, ({ path }: RecordedCall) => {
      if (path.endsWith("/other-ebook")) return adminBook;
      throw new V2ProblemError("linkAdminBookEdition", {
        type: "https://siloserver.org/docs/api/v2/problems/conflict",
        title: "Conflict",
        status: 409,
        detail: "",
        instance: "",
        errors: [{ location: "path.content_id", code: "separated", detail: "" }],
      });
    });
    openPage(`/item/${book.content_id}`);
    fireEvent.keyDown(await screen.findByRole("button", { name: "More actions" }), {
      key: "Enter",
    });
    fireEvent.click(await screen.findByRole("menuitem", { name: "Link Edition" }));
    const dialog = within(await screen.findByRole("dialog"));
    fireEvent.click(await dialog.findByRole("radio", { name: /The Long Road Home/ }));
    fireEvent.click(dialog.getByRole("button", { name: "Link Book" }));
    fireEvent.click(await dialog.findByRole("button", { name: "Link Anyway" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(v2Recorder.callsOf(LINK).map(({ path }) => path.split("/").pop())).toEqual([
      "book-other",
      "other-ebook",
    ]);
  });
});
