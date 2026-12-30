// @vitest-environment jsdom

import { forwardRef, useEffect } from "react";
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import type { FileVersion } from "@/api/types";
import { useEbookReaderProgress } from "@/hooks/queries/ebookReaderProgress";
import { ebookKeys } from "@/hooks/queries/keys";
import EbookReader from "./EbookReader";

const mocks = vi.hoisted(() => ({
  item: vi.fn(),
  fetchProgress: vi.fn(),
  opened: vi.fn(),
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogItemDetail: (id: string | undefined) => ({
    data: id ? mocks.item() : undefined,
    isLoading: false,
    error: null,
  }),
}));

vi.mock("@/reader/ebookReaderApi", () => ({
  createEbookAnnotationSession: () => ({ profileContext: null, creates: new Map() }),
  createEbookReaderConfigSession: () => ({
    etag: "test",
    profileContext: null,
    pending: Promise.resolve(),
  }),
  fetchEbookReaderAnnotations: async () => [],
  fetchEbookReaderConfig: async () => ({}),
}));

vi.mock("@/reader/FoliateBookReader", async () => ({
  ...(await vi.importActual<typeof import("@/reader/FoliateBookReader")>(
    "@/reader/FoliateBookReader",
  )),
  fetchEbookReaderProgress: mocks.fetchProgress,
  default: forwardRef<unknown, { file: FileVersion }>(function MockFoliateBookReader({ file }) {
    useEffect(() => {
      mocks.opened(file.file_id);
    }, [file.file_id]);
    return null;
  }),
}));

// Shows when a progress update has reached the page's components.
function ProgressProbe() {
  const { data } = useEbookReaderProgress("book-1");
  return <output>{data?.file_id}</output>;
}

afterEach(cleanup);

it("opens only the file holding the saved place when the link names none", async () => {
  mocks.item.mockReturnValue({
    content_id: "book-1",
    type: "ebook",
    title: "Book",
    versions: [
      { file_id: 7, file_name: "a.epub", container: "epub" },
      { file_id: 8, file_name: "a.pdf", container: "pdf" },
    ],
  });
  mocks.fetchProgress.mockResolvedValue({ file_id: 8, location: "here", progress: 0.4 });
  // This device cached a place in the other file a moment ago.
  const queryClient = new QueryClient({
    defaultOptions: { queries: { staleTime: 2 * 60_000 } },
  });
  queryClient.setQueryData(ebookKeys.readerProgress("book-1"), {
    file_id: 7,
    location: "earlier",
    progress: 0.3,
  });

  const { container } = render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={["/reader/ebook/book-1"]}>
        <Routes>
          <Route path="/reader/ebook/:contentId" element={<EbookReader />} />
        </Routes>
      </MemoryRouter>
      <ProgressProbe />
    </QueryClientProvider>,
  );
  await waitFor(() => expect(mocks.opened).toHaveBeenCalled());

  // Progress saved by another device must not swap the open file.
  act(() => {
    queryClient.setQueryData(ebookKeys.readerProgress("book-1"), {
      file_id: 7,
      location: "there",
      progress: 0.5,
    });
  });
  await waitFor(() => expect(container.querySelector("output")?.textContent).toBe("7"));
  expect(mocks.opened.mock.calls).toEqual([[8]]);
});
