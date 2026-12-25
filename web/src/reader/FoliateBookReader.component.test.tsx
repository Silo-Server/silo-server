// @vitest-environment jsdom

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { FileVersion } from "@/api/types";
import type { BookDoc } from "@/reader/readest/libs/document";

import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";

const mocks = vi.hoisted(() => ({
  progress: vi.fn(),
  file: vi.fn(),
  fetch: vi.fn<typeof globalThis.fetch>(),
  loaderOpen: vi.fn(),
}));

function putCalls(keepalive?: boolean) {
  return mocks.fetch.mock.calls.filter(
    ([, options]) =>
      options?.method === "PUT" && (keepalive === undefined || options.keepalive === keepalive),
  );
}

vi.mock("@/reader/readest/libs/document", async () => {
  const actual = await vi.importActual<typeof import("@/reader/readest/libs/document")>(
    "@/reader/readest/libs/document",
  );
  return {
    ...actual,
    DocumentLoader: class {
      private file: File;

      constructor(file: File) {
        this.file = file;
      }

      open() {
        return mocks.loaderOpen(this.file);
      }
    },
  };
});

vi.mock("foliate-js/view.js", () => ({}));

import { catalogKeys } from "@/hooks/queries/keys";
import EbookReader from "@/pages/EbookReader";
import FoliateBookReader, { ebookReaderProgressQueryKey } from "@/reader/FoliateBookReader";

type DestroyableBook = BookDoc & { destroy: () => void };

const createdViews: FakeFoliateView[] = [];

class FakeFoliateView extends HTMLElement {
  book: unknown = null;
  close = vi.fn();
  init = vi.fn(async () => {});
  goToFraction = vi.fn(async () => {});
  clearSearch = vi.fn();
  open = vi.fn(async (book: unknown) => {
    this.book = book;
  });

  constructor() {
    super();
    createdViews.push(this);
  }
}

if (!customElements.get("foliate-view")) {
  customElements.define("foliate-view", FakeFoliateView);
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeBook(label: string): DestroyableBook {
  return {
    toc: [{ id: 1, label, href: `${label}.xhtml` }],
    destroy: vi.fn(),
  } as unknown as DestroyableBook;
}

function makeFile(fileID: number, name: string): FileVersion {
  return {
    file_id: fileID,
    file_name: name,
    file_path: `/books/${name}`,
    resolution: "",
    codec_video: "",
    codec_audio: "",
    hdr: false,
    container: "epub",
    file_size: 1,
    duration: 0,
    bitrate: 0,
  };
}

function viewAt(index: number): FakeFoliateView {
  const view = createdViews[index];
  if (!view) throw new Error(`expected a foliate-view at index ${index}`);
  return view;
}

function relocateEvent(current: number, cfi?: string) {
  return new CustomEvent("relocate", {
    detail: { cfi, location: { current, total: 10 } },
  });
}

describe("FoliateBookReader open flow", () => {
  let container: HTMLDivElement;
  let root: Root;
  let queryClient: QueryClient;

  const fileA = makeFile(7, "a.epub");

  function ui(file: FileVersion) {
    return (
      <QueryClientProvider client={queryClient}>
        <FoliateBookReader contentID="book-1" file={file} title="Book" />
      </QueryClientProvider>
    );
  }

  beforeEach(() => {
    (
      globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }
    ).IS_REACT_ACT_ENVIRONMENT = true;
    container = document.createElement("div");
    document.body.appendChild(container);
    root = createRoot(container);
    queryClient = new QueryClient();
    createdViews.length = 0;
    localStorage.clear();
    sessionStorage.clear();
    setAccessToken("synthetic-reader");
    setProfileId("reader");
    setProfileToken(null);
    mocks.progress.mockReset();
    mocks.file.mockReset();
    mocks.fetch.mockReset();
    mocks.loaderOpen.mockReset();
    mocks.progress.mockImplementation(async (options?: RequestInit) => {
      return options?.method === "PUT" ? JSON.parse(String(options.body)) : undefined;
    });
    mocks.file.mockImplementation(
      () => new Response("epub", { headers: { "Content-Type": "application/epub+zip" } }),
    );
    mocks.fetch.mockImplementation(async (input, options) => {
      const url = String(input);
      if (/^\/api\/v2\/ebooks\/book-1\/files\/[78]\/read$/.test(url)) return mocks.file();
      if (url === "/api/v2/ebooks/book-1/progress") {
        const progress = await mocks.progress(options);
        return new Response(JSON.stringify({ progress }), {
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`Unexpected request: ${options?.method} ${url}`);
    });
    vi.stubGlobal("fetch", mocks.fetch);
    let urlCounter = 0;
    URL.createObjectURL = vi.fn(() => `blob:mock-${++urlCounter}`);
    URL.revokeObjectURL = vi.fn();
  });

  afterEach(async () => {
    vi.useRealTimers();
    await act(async () => {
      root.unmount();
    });
    container.remove();
    vi.unstubAllGlobals();
  });

  it("flushes pending progress with a keepalive request when the page hides", async () => {
    const book = makeBook("A");
    mocks.loaderOpen.mockResolvedValue({ book });

    await act(async () => {
      root.render(ui(fileA));
    });
    const view = viewAt(0);

    await act(async () => {
      view.dispatchEvent(relocateEvent(2, "epubcfi(/6/4)"));
    });
    await act(async () => {
      window.dispatchEvent(new Event("pagehide"));
    });

    expect(putCalls(true)).toHaveLength(1);
    expect(putCalls(true)[0]?.[0]).toBe("/api/v2/ebooks/book-1/progress");
    expect(JSON.parse(String(putCalls(true)[0]?.[1]?.body))).toEqual({
      file_id: "7",
      location: "epubcfi(/6/4)",
      progress: 0.3,
      updated_at: expect.any(String),
    });
    expect(new Headers(putCalls(true)[0]?.[1]?.headers).get("X-Profile-Id")).toBe("reader");

    // The pending save was consumed; hiding again must not re-send it.
    await act(async () => {
      window.dispatchEvent(new Event("pagehide"));
    });
    expect(putCalls(true)).toHaveLength(1);
  });

  it("flushes pending progress through the authenticated api when the tab merely hides", async () => {
    const book = makeBook("A");
    mocks.loaderOpen.mockResolvedValue({ book });

    await act(async () => {
      root.render(ui(fileA));
    });
    const view = viewAt(0);

    await act(async () => {
      view.dispatchEvent(relocateEvent(2, "epubcfi(/6/4)"));
    });

    expect(putCalls()).toHaveLength(0);

    // The page is alive while hidden; the normal api path can refresh an
    // expired token, unlike keepalive.
    Object.defineProperty(document, "visibilityState", {
      configurable: true,
      get: () => "hidden",
    });
    try {
      await act(async () => {
        document.dispatchEvent(new Event("visibilitychange"));
      });

      expect(putCalls(true)).toHaveLength(0);
      expect(putCalls()).toHaveLength(1);
      expect(putCalls()[0]?.[0]).toBe("/api/v2/ebooks/book-1/progress");
      expect(putCalls()[0]?.[1]?.keepalive).toBeUndefined();
      expect(JSON.parse(String(putCalls()[0]?.[1]?.body))).toEqual({
        file_id: "7",
        location: "epubcfi(/6/4)",
        progress: 0.3,
        updated_at: expect.any(String),
      });
      expect(new Headers(putCalls()[0]?.[1]?.headers).get("X-Profile-Id")).toBe("reader");

      // The pending save was consumed once; a pagehide with no new progress
      // must not double-send it through keepalive.
      await act(async () => {
        window.dispatchEvent(new Event("pagehide"));
      });
      expect(putCalls(true)).toHaveLength(0);
      expect(putCalls()).toHaveLength(1);
    } finally {
      Object.defineProperty(document, "visibilityState", {
        configurable: true,
        get: () => "visible",
      });
    }
  });

  it("opens external http(s) links itself with noopener and blocks unsafe schemes", async () => {
    const book = makeBook("A");
    mocks.loaderOpen.mockResolvedValue({ book });
    const open = vi.fn();
    vi.stubGlobal("open", open);

    try {
      await act(async () => {
        root.render(ui(fileA));
      });
      const view = viewAt(0);

      // Mirrors the vendored foliate contract: it emits a cancelable
      // 'external-link' event and only runs its own globalThis.open(href,
      // '_blank') when dispatchEvent returns true (no preventDefault).
      const externalLink = (href: string) =>
        new CustomEvent("external-link", { detail: { href }, cancelable: true });

      const httpsEvent = externalLink("https://example.com/page");
      let defaultAllowed = true;
      await act(async () => {
        defaultAllowed = view.dispatchEvent(httpsEvent);
      });
      // The vendor default open must be cancelled; we open safely ourselves.
      expect(defaultAllowed).toBe(false);
      expect(open).toHaveBeenCalledTimes(1);
      expect(open).toHaveBeenCalledWith(
        "https://example.com/page",
        "_blank",
        "noopener,noreferrer",
      );

      for (const href of ["javascript:alert(1)", "data:text/html,hi", "not a url"]) {
        let allowed = true;
        await act(async () => {
          allowed = view.dispatchEvent(externalLink(href));
        });
        expect(allowed).toBe(false);
      }
      expect(open).toHaveBeenCalledTimes(1);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("ignores progress save responses that resolve out of order", async () => {
    const book = makeBook("A");
    mocks.loaderOpen.mockResolvedValue({ book });
    const page = catalogKeys.itemDetail("work-1");
    queryClient.setQueryData(page, { book: { editions: [{ content_id: "book-1" }] } });
    const firstPut = deferred<Record<string, unknown>>();
    const secondPut = deferred<Record<string, unknown>>();
    const puts = [firstPut, secondPut];
    mocks.progress.mockImplementation((options?: RequestInit) => {
      if (options?.method === "PUT") {
        return puts.shift()!.promise;
      }
      return Promise.resolve(undefined);
    });

    await act(async () => {
      root.render(ui(fileA));
    });
    const view = viewAt(0);
    vi.useFakeTimers();

    await act(async () => {
      view.dispatchEvent(relocateEvent(1, "epubcfi(/6/2)"));
      vi.advanceTimersByTime(800);
    });
    await act(async () => {
      view.dispatchEvent(relocateEvent(4, "epubcfi(/6/8)"));
      vi.advanceTimersByTime(800);
    });

    // The newer save resolves first; the older response must not overwrite it.
    await act(async () => {
      secondPut.resolve({ file_id: "7", location: "epubcfi(/6/8)", progress: 0.5 });
    });
    await act(async () => {
      firstPut.resolve({ file_id: "7", location: "epubcfi(/6/2)", progress: 0.2 });
    });

    expect(queryClient.getQueryData(page)).toMatchObject({
      book: { editions: [{ progress_ratio: 0.5 }] },
    });
  });

  // The next page turn saves whatever opened, over the newer place.
  it("opens the file and the place that another tab left, not the cached ones", async () => {
    mocks.loaderOpen.mockResolvedValue({ book: makeBook("A") });
    queryClient.setDefaultOptions({ queries: { staleTime: 120_000, retry: false } });
    const fileB = makeFile(8, "b.epub");
    queryClient.setQueryData(catalogKeys.itemDetail("book-1"), {
      content_id: "book-1",
      type: "ebook",
      title: "Book",
      versions: [fileA, fileB],
    });
    queryClient.setQueryData(ebookReaderProgressQueryKey("book-1"), {
      file_id: 7,
      location: "fraction:0.25",
      progress: 0.25,
    });
    mocks.progress.mockImplementation(async (options?: RequestInit) =>
      options?.method === "PUT"
        ? JSON.parse(String(options.body))
        : { file_id: "8", location: "fraction:0.65", progress: 0.65 },
    );

    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <MemoryRouter initialEntries={["/reader/ebook/book-1"]}>
            <Routes>
              <Route path="/reader/ebook/:contentId" element={<EbookReader />} />
            </Routes>
          </MemoryRouter>
        </QueryClientProvider>,
      );
    });
    await vi.waitFor(() => expect(createdViews).toHaveLength(1));
    const view = viewAt(0);
    await vi.waitFor(() => expect(view.goToFraction).toHaveBeenCalledWith(0.65));
    await act(async () => {
      view.dispatchEvent(relocateEvent(7));
      window.dispatchEvent(new Event("pagehide"));
    });
    expect(JSON.parse(String(putCalls()[0]?.[1]?.body))).toMatchObject({ file_id: "8" });
  });

  // Each search parks until its gate opens, then yields `count` results. It
  // ignores the abort signal so the handle itself must drop a superseded run.
});
