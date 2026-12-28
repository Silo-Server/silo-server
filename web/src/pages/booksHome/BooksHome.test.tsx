import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";

import { sectionKeys } from "@/hooks/queries/keys";
import { applyEditionProgress } from "@/hooks/queries/playbackProgressCache";
import LibraryRecommended from "@/pages/LibraryRecommended";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";
import home from "../../../../contracts/api/v2/fixtures/get_library_books_home_ok.json";
import book from "../../../../contracts/api/v2/fixtures/get_catalog_item_book.json";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("@/pages/audiobooks/player/audiobookPlaybackContext", () => ({
  useAudiobookPlaybackController: () => ({ active: null, startPlayback: vi.fn() }),
}));
vi.mock("@/components/MediaItemMenu", () => ({ default: () => null }));
vi.mock("@/hooks/useAuth", () => {
  const user = { id: 1, role: "user" };
  return { useAuth: () => ({ user }), useOptionalAuth: () => ({ user }) };
});
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p" }, hasSelectedProfile: true }),
}));
vi.mock("@/hooks/queries/sidebarPins", () => ({ useSidebarPins: () => ({ pins: {} }) }));
// Its carousel needs a layout.
vi.mock("@/components/MediaCarousel", () => ({ default: () => null }));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));
installV2Recorder();

const listening = home.in_progress[0]!;
const row = (id: string, section_type: string, title: string) => ({
  id,
  section_type,
  title,
  featured: false,
  item_limit: 20,
  is_custom: false,
  customized: false,
});

function answer(page: object) {
  v2Recorder.answer("GET /api/v2/library/{id}/books-home", page);
}

beforeEach(() => {
  v2Recorder.answer("GET /api/v2/user/libraries", { items: [], next_cursor: null });
  v2Recorder.answer("GET /api/v2/sections/recipes", { recipes: [], presets: [] });
  v2Recorder.answer("GET /api/v2/library/{id}/layout", {
    sections: [
      row("listening", "continue_watching", "Continue Listening"),
      row("next", "next_in_series", "Next in Your Series"),
      row("added", "recently_added", "Recently Added Books"),
    ],
  });
  v2Recorder.answer(
    "GET /api/v2/library/{id}/sections/{section_id}/items",
    ({ path }: RecordedCall) => {
      const id = path.split("/").at(-2)!;
      return { ...row(id, "recently_added", id), total_count: 0, items: [] };
    },
  );
  v2Recorder.answer("GET /api/v2/catalog/items/{id}", ({ path }: RecordedCall) => {
    const id = decodeURIComponent(path.split("/").pop()!);
    const { book: editions, ...item } = book;
    return id === listening.work_id
      ? { ...item, content_id: id, book: editions }
      : { ...item, content_id: id, type: "audiobook", work_id: listening.work_id };
  });
});

function openLibrary(bookFormat?: "audiobook" | "ebook") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const router = createMemoryRouter([
    {
      path: "/",
      element: <LibraryRecommended libraryId={1} libraryType="books" bookFormat={bookFormat} />,
    },
  ]);
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

it("shows the book in progress with its place in the series, and offers its other format", async () => {
  answer(home);
  openLibrary();
  const panel = await screen.findByRole("region", { name: "Now listening" });
  expect(within(panel).getByRole("heading", { level: 1 }).textContent).toBe(listening.title);
  expect(panel.textContent).toContain("Book 2 of Sherlock Holmes");
  expect(
    within(panel).getByRole("link", { name: "Continue listening" }).getAttribute("href"),
  ).toContain(`/item/${listening.work_id}?`);
  const ebook = await within(panel).findByRole("link", { name: /ebook|Continue reading/ });
  expect(ebook.getAttribute("href")).toContain(book.book.play_content_ids.ebook);
  expect(within(panel).getByText("Not in library: 3–4")).toBeTruthy();
  expect(within(panel).getByRole("img", { name: "1 book finished" })).toBeTruthy();
});

it("names the numbers that the library lacks, and counts them when they are many", async () => {
  const lacking = (missing_positions: number[]) => ({ ...home.current_series, missing_positions });
  answer({
    ...home,
    current_series: lacking([5, 8, 12, 13, 14, 15]),
    next_in_series: [lacking([2, 4, 6, 8, 10])],
  });
  openLibrary();
  expect(await screen.findByText("Not in library: 5, 8, 12–15")).toBeTruthy();
  expect(screen.getByText("5 not in library")).toBeTruthy();
});

it("puts a book finished before its turn among the finished ones", async () => {
  const series = home.current_series;
  const books = series.books.map((book) => ({ ...book, finished: book.position !== 2 }));
  answer({ ...home, current_series: { ...series, books, finished_count: 2 } });
  openLibrary();
  const panel = await screen.findByRole("region", { name: "Now listening" });
  expect(within(panel).getByRole("img", { name: "2 books finished" })).toBeTruthy();
  expect(
    within(panel)
      .getAllByRole("listitem")
      .map((item) => item.textContent),
  ).toEqual(["2Finished", "Now"]);
});

it("reads the rows that it replaces no second time", async () => {
  answer(home);
  openLibrary();
  await screen.findByRole("heading", { name: "Next in Your Series" });
  await waitFor(() =>
    expect(v2Recorder.calls.some((call) => call.path.endsWith("/sections/added/items"))).toBe(true),
  );
  const read = v2Recorder.calls.map((call) => call.path);
  expect(read.filter((path) => /sections\/(listening|next)\//.test(path))).toEqual([]);
});

it("shows the home and its rows in one format", async () => {
  answer(home);
  openLibrary("ebook");
  const all = await screen.findAllByRole("link", { name: "All series" });
  expect(all[0]!.getAttribute("href")).toBe("/library/1?tab=library&type=series&format=ebook");
  await waitFor(() => {
    const read = v2Recorder.calls.filter(({ path }) => /books-home|sections\/added/.test(path));
    expect(read.map(({ query }) => query?.format)).toEqual(["ebook", "ebook"]);
  });
});

it("suggests a book to a profile that has begun none, and leaves out what is empty", async () => {
  const [first, second] = [home.watchlist[0]!, { ...home.finished.items[0]!, title: "Another" }];
  answer({
    in_progress: [],
    next_in_series: [],
    new_series: [{ ...home.next_in_series[0]!, finished_count: 0 }],
    suggested: { reason: "watchlist", item: first },
    watchlist: [first, second],
    finished: { year: 2026, count: 0, items: [] },
  });
  openLibrary();
  expect((await screen.findByRole("heading", { level: 1 })).textContent).toBe(first.title);
  expect(screen.getByText("On your watchlist")).toBeTruthy();
  expect(screen.getByRole("link", { name: "Start listening" })).toBeTruthy();
  expect(screen.getByRole("heading", { name: "Start a series" })).toBeTruthy();
  // The suggested book is not on the watchlist row a second time.
  const watchlist = screen.getByRole("heading", { name: "Watchlist" }).closest("section")!;
  expect(within(watchlist).getAllByRole("listitem")).toHaveLength(1);
  expect(screen.queryByRole("heading", { name: /Finished in/ })).toBeNull();
  expect(screen.queryByRole("heading", { name: "Next in Your Series" })).toBeNull();
});

it("keeps the rows of a server that does not know the page", async () => {
  v2Recorder.answer("GET /api/v2/library/{id}/books-home", () => {
    throw new Error("not found");
  });
  openLibrary();
  await waitFor(() => {
    const read = v2Recorder.calls.map((call) => call.path);
    expect(read.some((path) => path.endsWith("/sections/listening/items"))).toBe(true);
    expect(read.some((path) => path.endsWith("/sections/next/items"))).toBe(true);
  });
  expect(screen.queryByRole("region", { name: "Now listening" })).toBeNull();
});

it("shows the new place of a started book at once, without a second read", () => {
  const client = new QueryClient();
  const key = sectionKeys.booksHome(1);
  client.setQueryData(key, { inProgress: [listening, { ...listening, content_id: "other" }] });
  applyEditionProgress(client, listening.content_id, 0.5);
  const shown = client.getQueryData<{ inProgress: (typeof listening)[] }>(key)!.inProgress;
  expect(shown.map((item) => item.position_seconds)).toEqual([
    listening.duration_seconds! / 2,
    listening.position_seconds,
  ]);
});
