import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ComponentProps } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setProfileId } from "@/api/client";
import { createEmptyQueryDefinition } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import { installPolicyStorageMocks, jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import LibraryBrowse from "./LibraryBrowse";

// The filters panel reads its own options; this page test is about the grid.
vi.mock("@/components/catalog/CatalogFiltersPanel", () => ({ default: () => null }));

vi.mock("@/components/ItemGrid", () => ({
  default: ({
    pageSize,
    onVisibleRangeChange,
    totalItems,
  }: {
    pageSize: number;
    onVisibleRangeChange: (start: number, end: number) => void;
    totalItems: number;
  }) =>
    totalItems ? (
      <button onClick={() => onVisibleRangeChange(pageSize, pageSize + 1)}>Next page</button>
    ) : (
      <span>No items found.</span>
    ),
}));

function showLibrary(
  props: Pick<ComponentProps<typeof LibraryBrowse>, "libraryType" | "browseType"> = {
    libraryType: "series",
    browseType: "series",
  },
) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <LibraryBrowse
          libraryId={7}
          libraryType={props.libraryType}
          browseType={props.browseType}
          queryDefinition={createEmptyQueryDefinition()}
          onBrowseTypeChange={vi.fn()}
          onQueryDefinitionChange={vi.fn()}
        />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  return client;
}

describe("library browse while offline", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => {
    cleanup();
    onlineManager.setOnline(true);
    vi.unstubAllGlobals();
  });

  // Offline, the first page is paused rather than failed. It must read as a
  // load that can be retried, never as a library with nothing in it.
  it("shows the load error with Try again, not an empty library", async () => {
    const fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal("fetch", fetchMock);
    onlineManager.setOnline(false);

    const client = showLibrary();

    expect(await screen.findByText("Couldn't load this library")).toBeTruthy();
    expect(screen.queryByText("No items found.")).toBeNull();
    // The retry pauses too and settles only on reconnect; the button must
    // not lock up until then.
    const tryAgain = screen.getByRole("button", { name: "Try again" });
    fireEvent.click(tryAgain);
    expect((tryAgain as HTMLButtonElement).disabled).toBe(false);
    expect(fetchMock).not.toHaveBeenCalled();
    client.clear();
  });

  it("keeps Try again available when a failed later page is retried offline", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (_url, options) => {
        const body = JSON.parse(String(options?.body ?? "{}"));
        if (body.cursor || body.seek) throw new TypeError("disconnected");
        return jsonResponse({
          window_cursor: "first",
          items: [
            {
              content_id: "item-1",
              type: "series",
              title: "Example",
              status: "matched",
              genres: [],
            },
          ],
          total: 120,
          total_exact: true,
          page: { has_more: true, next_cursor: "next" },
        });
      }),
    );
    const client = showLibrary();
    fireEvent.click(await screen.findByText("Next page"));
    await screen.findByText("Some items couldn't be loaded.");
    await act(async () => {
      onlineManager.setOnline(false);
      fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    });
    await waitFor(() => {
      expect(
        client
          .getQueryCache()
          .getAll()
          .some((q) => q.state.fetchStatus === "paused"),
      ).toBe(true);
      const retry = screen.getByRole("button", { name: "Try again" }) as HTMLButtonElement;
      expect(retry.disabled).toBe(false);
    });
    client.clear();
  });

  // A failed refresh keeps the loaded titles. Retried offline, it pauses with
  // the titles still on screen; Try again must not lock up until reconnect.
  it("keeps Try again available when a failed refresh is retried offline", async () => {
    let failReads = false;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async () => {
        if (failReads) throw new TypeError("disconnected");
        return jsonResponse({
          window_cursor: "first",
          items: [
            {
              content_id: "item-1",
              type: "series",
              title: "Example",
              status: "matched",
              genres: [],
            },
          ],
          total: 1,
          total_exact: true,
          page: { has_more: false },
        });
      }),
    );
    const client = showLibrary();
    await screen.findByText("Next page");
    failReads = true;
    await act(() => client.refetchQueries({ queryKey: ["catalog", "list"] }));
    await screen.findByText("Couldn't refresh this library.");
    await act(async () => {
      onlineManager.setOnline(false);
      fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    });
    expect(
      client
        .getQueryCache()
        .getAll()
        .some((q) => q.state.fetchStatus === "paused"),
    ).toBe(true);
    const retry = screen.getByRole("button", { name: "Try again" }) as HTMLButtonElement;
    expect(retry.disabled).toBe(false);
    client.clear();
  });

  it("shows the load error on an audiobook library's Authors tab, not an empty one", async () => {
    const fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal("fetch", fetchMock);
    onlineManager.setOnline(false);

    const client = showLibrary({ libraryType: "audiobook", browseType: "authors" });

    expect(await screen.findByText("Couldn't load these authors")).toBeTruthy();
    expect(screen.queryByText("No authors found in this library.")).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
    client.clear();
  });
});

function authorsPage({ hasMore }: { hasMore: boolean }) {
  return {
    pages: [
      {
        groups: [
          {
            name: "Ursula K. Le Guin",
            item_count: 3,
            total_duration_seconds: 36000,
            in_progress_count: 0,
            finished_count: 0,
            poster_urls: [],
          },
        ],
        total: hasMore ? 2 : 1,
        total_exact: true,
        has_more: hasMore,
        next_cursor: hasMore ? "next" : undefined,
      },
    ],
    pageParams: [""],
  };
}

function requestedCursors(fetchMock: ReturnType<typeof vi.fn<typeof fetch>>) {
  return fetchMock.mock.calls.map(([input]) => {
    const url = input instanceof Request ? input.url : String(input);
    return new URL(url, "http://localhost").searchParams.get("cursor") ?? "";
  });
}

describe("audiobook group tabs after a failed refresh", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  // Loaded groups stay on screen when a later read fails, but the tab must
  // say they may be out of date and offer Try again, as the Library tab does.
  it("keeps the loaded authors and shows the refresh notice", async () => {
    vi.stubGlobal("fetch", vi.fn<typeof fetch>().mockRejectedValue(new TypeError("offline")));
    const client = showLibrary({ libraryType: "audiobook", browseType: "authors" });
    await screen.findByText("Couldn't load these authors");

    const key = catalogKeys.audiobookGroups(7, "author", "count", "");
    client.setQueryData(key, authorsPage({ hasMore: false }));
    await client.invalidateQueries({ queryKey: key });

    expect(await screen.findByText("Couldn't refresh this library.")).toBeTruthy();
    expect(screen.getByText("Ursula K. Le Guin")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    client.clear();
  });

  function observeNextPage() {
    // Report the sentinel in view as soon as it is observed.
    vi.stubGlobal(
      "IntersectionObserver",
      class {
        constructor(private readonly callback: IntersectionObserverCallback) {}
        observe() {
          this.callback(
            [{ isIntersecting: true } as IntersectionObserverEntry],
            this as unknown as IntersectionObserver,
          );
        }
        disconnect() {}
      },
    );
  }

  it("shows a retry for an offline next page while keeping loaded authors", async () => {
    observeNextPage();
    const fetchMock = vi.fn<typeof fetch>().mockRejectedValue(new TypeError("disconnected"));
    vi.stubGlobal("fetch", fetchMock);
    const client = showLibrary({ libraryType: "audiobook", browseType: "authors" });
    await screen.findByText("Couldn't load these authors");
    fetchMock.mockClear();
    onlineManager.setOnline(false);
    try {
      const key = catalogKeys.audiobookGroups(7, "author", "count", "");
      client.setQueryData(key, authorsPage({ hasMore: true }));
      expect(await screen.findByText("Some items couldn't be loaded.")).toBeTruthy();
      expect(screen.getByText("Ursula K. Le Guin")).toBeTruthy();
      fireEvent.click(screen.getByRole("button", { name: "Try again" }));
      expect(fetchMock).not.toHaveBeenCalled();
      act(() => onlineManager.setOnline(true));
      await waitFor(() => expect(requestedCursors(fetchMock)).toEqual(["next"]));
    } finally {
      client.clear();
      onlineManager.setOnline(true);
    }
  });

  // The sentinel stays in view after a later page fails. It must not fetch
  // that page again by itself, or Try again stays disabled behind an endless
  // retry.
  it("waits for Try again after a later page fails", async () => {
    observeNextPage();
    const fetchMock = vi.fn<typeof fetch>().mockRejectedValue(new TypeError("offline"));
    vi.stubGlobal("fetch", fetchMock);
    const client = showLibrary({ libraryType: "audiobook", browseType: "authors" });
    await screen.findByText("Couldn't load these authors");
    fetchMock.mockClear();

    const key = catalogKeys.audiobookGroups(7, "author", "count", "");
    client.setQueryData(key, authorsPage({ hasMore: true }));

    expect(await screen.findByText("Some items couldn't be loaded.")).toBeTruthy();
    const tryAgain = screen.getByRole("button", { name: "Try again" }) as HTMLButtonElement;
    await waitFor(() => expect(tryAgain.disabled).toBe(false));
    expect(requestedCursors(fetchMock)).toEqual(["next"]);

    // Try again asks for the failed page, not a refresh of the loaded ones.
    fireEvent.click(tryAgain);
    await waitFor(() => expect(requestedCursors(fetchMock)).toEqual(["next", "next"]));
    await waitFor(() => expect(tryAgain.disabled).toBe(false));

    // A background refresh clears the failed page's flag while it runs. The
    // sentinel must not load the page then: that would cancel the refresh.
    fetchMock.mockClear();
    fetchMock.mockImplementation(() => new Promise<Response>(() => {}));
    void client.refetchQueries({ queryKey: key });
    await waitFor(() => expect(tryAgain.disabled).toBe(true));
    await act(async () => {});
    expect(requestedCursors(fetchMock)).toEqual([""]);
    client.clear();
  });
});
