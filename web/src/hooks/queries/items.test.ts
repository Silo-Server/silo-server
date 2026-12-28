import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  cancelItemDetailQueries: vi.fn(),
  toastError: vi.fn(),
  updateCatalogItemDetail: vi.fn(),
  useMutation: vi.fn(),
  useQueryClient: vi.fn(),
  v2: vi.fn(),
}));

vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.v2,
}));

vi.mock("@tanstack/react-query", async () => {
  const actual =
    await vi.importActual<typeof import("@tanstack/react-query")>("@tanstack/react-query");

  return {
    ...actual,
    useMutation: (...args: unknown[]) => mocks.useMutation(...args),
    useQueryClient: () => mocks.useQueryClient(),
  };
});

vi.mock("react", async () => ({
  ...(await vi.importActual<typeof import("react")>("react")),
  useCallback: (callback: unknown) => callback,
}));

vi.mock("./mediaSurfaceRefresh", () => ({
  cancelItemDetailQueries: (...args: unknown[]) => mocks.cancelItemDetailQueries(...args),
  dropInactiveWatchDetail: vi.fn(),
  expireEditionProgress: vi.fn(),
  invalidateMediaSurfaceQueries: vi.fn(),
  scheduleMediaSurfaceInvalidation: vi.fn(),
  updateCachedEdition: vi.fn(),
  updateCatalogItemDetail: (...args: unknown[]) => mocks.updateCatalogItemDetail(...args),
}));

vi.mock("sonner", () => ({
  toast: { error: (...args: unknown[]) => mocks.toastError(...args) },
}));

import { useWatchedStateMutation } from "./items";

type WatchedMark = { item: Parameters<typeof useWatchedStateMutation>[0]; played: boolean };
type WatchedMutationOptions = {
  mutationFn?: (mark: WatchedMark) => Promise<unknown>;
  onMutate?: (mark: WatchedMark) => Promise<unknown>;
  onError?: (error: unknown, mark: WatchedMark, context?: unknown) => void;
};

describe("item query helpers", () => {
  beforeEach(() => {
    mocks.cancelItemDetailQueries.mockReset();
    mocks.cancelItemDetailQueries.mockResolvedValue(undefined);
    mocks.toastError.mockReset();
    mocks.updateCatalogItemDetail.mockReset();
    mocks.useMutation.mockReset();
    mocks.useMutation.mockImplementation((options: unknown) => ({
      ...(options as object),
      mutate: vi.fn(),
    }));
    mocks.useQueryClient.mockReset();
    mocks.useQueryClient.mockReturnValue({});
  });

  it("optimistically flips played state and reverts only that field on failure", async () => {
    const queryClient = {};
    mocks.useQueryClient.mockReturnValue(queryClient);
    let finishCancellation!: () => void;
    mocks.cancelItemDetailQueries.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        finishCancellation = resolve;
      }),
    );
    const mark: WatchedMark = { item: { content_id: "series-1", type: "series" }, played: true };
    useWatchedStateMutation(mark.item);
    const options = mocks.useMutation.mock.calls[
      mocks.useMutation.mock.calls.length - 1
    ]?.[0] as WatchedMutationOptions;

    const updating = options.onMutate?.(mark);
    expect(mocks.cancelItemDetailQueries).toHaveBeenCalledWith(queryClient, "series-1");
    expect(mocks.updateCatalogItemDetail).not.toHaveBeenCalled();
    finishCancellation();
    await updating;
    expect(mocks.updateCatalogItemDetail).toHaveBeenCalledWith(
      expect.anything(),
      "series-1",
      expect.any(Function),
    );

    // The updater must set played without dropping the other user_state flags.
    const updater = mocks.updateCatalogItemDetail.mock.calls[0]?.[2] as (
      detail: Record<string, unknown>,
    ) => Record<string, unknown>;
    expect(
      updater({
        user_data: { played: false },
        user_state: { played: false, is_favorite: true, in_watchlist: false },
      }),
    ).toMatchObject({
      user_data: { played: true },
      user_state: { played: true, is_favorite: true, in_watchlist: false },
    });

    // Reverting restores only this mutation's own field, so a concurrent
    // favorite/watchlist toggle's optimistic state survives the failure.
    options.onError?.(new Error("boom"), mark);
    const revert = mocks.updateCatalogItemDetail.mock.calls[1]?.[2] as (
      detail: Record<string, unknown>,
    ) => Record<string, unknown>;
    expect(
      revert({
        user_data: { played: true },
        user_state: { played: true, is_favorite: true, in_watchlist: true },
      }),
    ).toMatchObject({
      user_data: { played: false },
      user_state: { played: false, is_favorite: true, in_watchlist: true },
    });
    expect(mocks.toastError).toHaveBeenCalledWith("boom");
  });

  // The server can keep versions to the library a title is opened from. The mark of a book
  // is then for the edition that its page opens there.
  it.each([
    ["book", true, "POST /api/v2/watched/{id}", { library_id: "7" }],
    ["book", false, "DELETE /api/v2/watched/{id}", { library_id: "7" }],
    ["movie", true, "POST /api/v2/watched/{id}", undefined],
  ] as const)("names the library a %s was opened from, played %s", (type, played, call, query) => {
    const item = { content_id: "item-1", type, libraryId: 7 };
    useWatchedStateMutation(item);
    void (mocks.useMutation.mock.lastCall?.[0] as WatchedMutationOptions).mutationFn?.({
      item,
      played,
    });
    expect(mocks.v2).toHaveBeenLastCalledWith(call, expect.objectContaining({ query }));
  });

  // The server alone would finish the format used last, or the audiobook.
  it.each([
    [true, "POST /api/v2/watched/{id}", { library_id: "7", format: "ebook" }],
    [false, "DELETE /api/v2/watched/{id}", { library_id: "7" }],
  ] as const)("names the format that a book's card is about, played %s", (played, call, query) => {
    const item = { content_id: "book-1", bookFormat: "ebook", type: "book", libraryId: 7 } as const;
    useWatchedStateMutation(item);
    void (mocks.useMutation.mock.lastCall?.[0] as WatchedMutationOptions).mutationFn?.({
      item,
      played,
    });
    expect(mocks.v2).toHaveBeenLastCalledWith(call, expect.objectContaining({ query }));
  });

  it("keeps a rewatch watched when marking it watched again fails", async () => {
    mocks.cancelItemDetailQueries.mockResolvedValueOnce(undefined);
    const mark: WatchedMark = {
      item: { content_id: "movie-1", type: "movie", user_data: { played: true } },
      played: true,
    };
    useWatchedStateMutation(mark.item);
    const options = mocks.useMutation.mock.calls[
      mocks.useMutation.mock.calls.length - 1
    ]?.[0] as WatchedMutationOptions;

    const context = await options.onMutate?.(mark);
    options.onError?.(new Error("boom"), mark, context);
    const revert = mocks.updateCatalogItemDetail.mock.calls.at(-1)?.[2] as (
      detail: Record<string, unknown>,
    ) => Record<string, unknown>;
    expect(
      revert({ user_data: { played: true }, user_state: { played: true, is_favorite: false } }),
    ).toMatchObject({ user_data: { played: true }, user_state: { played: true } });
  });
});
