import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  api: vi.fn(),
  v2: vi.fn(),
  cancelItemDetailQueries: vi.fn(),
  dropInactiveWatchDetail: vi.fn(),
  invalidateMediaSurfaceQueries: vi.fn(),
  scheduleMediaSurfaceInvalidation: vi.fn(),
  toastError: vi.fn(),
  toastLoading: vi.fn(),
  toastSuccess: vi.fn(),
  toastWarning: vi.fn(),
  updateCatalogItemDetail: vi.fn(),
  useMutation: vi.fn(),
  useQueryClient: vi.fn(),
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

vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  api: mocks.api,
}));

vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: (...args: unknown[]) => mocks.v2(...args) };
});

vi.mock("@/components/realtimeEventsContext", () => ({
  useRealtimeEventsActions: () => ({ awaitAdminJob: vi.fn() }),
}));

vi.mock("@/pages/ItemDetail/watchedState", async () => {
  const actual = await vi.importActual<typeof import("@/pages/ItemDetail/watchedState")>(
    "@/pages/ItemDetail/watchedState",
  );

  return {
    ...actual,
    getCachedWatchedInvalidationKeys: vi.fn(() => []),
  };
});

vi.mock("./mediaSurfaceRefresh", () => ({
  cancelItemDetailQueries: (...args: unknown[]) => mocks.cancelItemDetailQueries(...args),
  dropInactiveWatchDetail: (...args: unknown[]) => mocks.dropInactiveWatchDetail(...args),
  invalidateMediaSurfaceQueries: (...args: unknown[]) =>
    mocks.invalidateMediaSurfaceQueries(...args),
  scheduleMediaSurfaceInvalidation: (...args: unknown[]) =>
    mocks.scheduleMediaSurfaceInvalidation(...args),
  updateCatalogItemDetail: (...args: unknown[]) => mocks.updateCatalogItemDetail(...args),
}));

vi.mock("@/pages/homeSurfaceRefresh", () => ({
  bumpHomeRefreshSignal: vi.fn(),
}));

vi.mock("sonner", () => ({
  toast: {
    error: (...args: unknown[]) => mocks.toastError(...args),
    loading: (...args: unknown[]) => mocks.toastLoading(...args),
    success: (...args: unknown[]) => mocks.toastSuccess(...args),
    warning: (...args: unknown[]) => mocks.toastWarning(...args),
  },
}));

import { V2ProblemError } from "@/api/v2/request";
import { bumpHomeRefreshSignal } from "@/pages/homeSurfaceRefresh";
import {
  useApplyItemImage,
  useRefreshItemMetadata,
  useUpdateItemMetadata,
  useUploadItemImage,
  useWatchedStateMutation,
} from "./items";

type WatchedMutationOptions = {
  mutationFn: (nextPlayed: boolean) => Promise<unknown>;
  onMutate?: (nextPlayed: boolean) => Promise<unknown>;
  onError?: (error: unknown, nextPlayed: boolean, context?: unknown) => void;
  onSuccess?: (data: unknown, nextPlayed: boolean) => void;
  onSettled?: (data?: unknown, error?: unknown) => Promise<unknown>;
};

type RefreshMetadataVariables = {
  item: { content_id: string; type: string; series_id?: string; season_number?: number };
  mode: "quick" | "complete";
  onReplaced?: (contentID: string) => void;
};

type RefreshMetadataContext = { toastID: string | number; startURL: string };

type RefreshMetadataMutationOptions = {
  onMutate?: (variables: RefreshMetadataVariables) => RefreshMetadataContext;
  onSuccess?: (
    data: { job: { result_payload?: Record<string, unknown> } },
    variables: RefreshMetadataVariables,
    context?: RefreshMetadataContext,
  ) => Promise<void>;
  onError?: (
    err: unknown,
    variables: RefreshMetadataVariables,
    context?: RefreshMetadataContext,
  ) => void;
};

afterEach(() => {
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

describe("item query helpers", () => {
  beforeEach(() => {
    mocks.api.mockReset();
    mocks.api.mockResolvedValue({});
    mocks.v2.mockReset();
    mocks.v2.mockResolvedValue({
      content_id: "ebook 1/isbn:978",
      type: "ebook",
      title: "Book",
      versions: [],
      subtitles: [],
    });
    mocks.cancelItemDetailQueries.mockReset();
    mocks.cancelItemDetailQueries.mockResolvedValue(undefined);
    mocks.invalidateMediaSurfaceQueries.mockReset();
    mocks.scheduleMediaSurfaceInvalidation.mockReset();
    mocks.toastError.mockReset();
    mocks.toastLoading.mockReset();
    mocks.toastLoading.mockReturnValue("refresh-toast");
    mocks.toastSuccess.mockReset();
    mocks.toastWarning.mockReset();
    mocks.updateCatalogItemDetail.mockReset();
    mocks.useMutation.mockReset();
    mocks.useMutation.mockImplementation((options: unknown) => ({
      ...(options as object),
      mutate: vi.fn(),
    }));
    mocks.useQueryClient.mockReset();
    mocks.useQueryClient.mockReturnValue({});
  });

  it("shows why the server refused an uploaded image, not the generic summary", () => {
    useUploadItemImage();
    const options = mocks.useMutation.mock.calls[mocks.useMutation.mock.calls.length - 1]?.[0] as {
      onError: (err: unknown) => void;
    };

    options.onError(
      new V2ProblemError("uploadAdminItemImage", {
        type: "https://silo.example/problems/validation_failed",
        title: "Validation failed",
        status: 422,
        detail: "The request did not pass validation; see errors.",
        errors: [
          {
            location: "body",
            code: "invalid",
            detail: "The file is not a JPEG, PNG or WebP image",
          },
        ],
      } as ConstructorParameters<typeof V2ProblemError>[1]),
    );

    expect(mocks.toastError).toHaveBeenCalledWith("The file is not a JPEG, PNG or WebP image");
  });

  it("refreshes Home's rows as soon as artwork is applied, before the other refetches finish", () => {
    const queryClient = { invalidateQueries: vi.fn(() => new Promise(() => {})) };
    mocks.useQueryClient.mockReturnValue(queryClient);
    vi.mocked(bumpHomeRefreshSignal).mockClear();
    useApplyItemImage();
    const options = mocks.useMutation.mock.calls[mocks.useMutation.mock.calls.length - 1]?.[0] as {
      onSuccess: (data: unknown, variables: unknown) => Promise<void>;
    };

    void options.onSuccess({}, { item: { content_id: "movie-1", type: "movie" } });

    expect(bumpHomeRefreshSignal).toHaveBeenCalledWith(queryClient);
  });

  it.each([
    // A job read through the API: the flag, with admin text that has not loaded formatting as "".
    {
      payload: { artwork_cache_incomplete: true, artwork_cache_warning: "" },
      description: undefined,
    },
    // A job that arrived as a live event: only the server's own warning text.
    {
      payload: { artwork_cache_warning: "2 refreshed artwork image(s) failed to cache" },
      description: "2 refreshed artwork image(s) failed to cache",
    },
  ])("warns when the refresh succeeded but artwork caching did not finish", async (shape) => {
    const invalidateQueries = vi.fn().mockResolvedValue(undefined);
    mocks.useQueryClient.mockReturnValue({
      invalidateQueries,
      cancelQueries: vi.fn().mockResolvedValue(undefined),
      resetQueries: vi.fn().mockResolvedValue(undefined),
    });

    useRefreshItemMetadata();
    const options = mocks.useMutation.mock.calls[
      mocks.useMutation.mock.calls.length - 1
    ]?.[0] as RefreshMetadataMutationOptions;
    const variables: RefreshMetadataVariables = {
      item: { content_id: "series-1", type: "series" },
      mode: "quick",
    };

    const context = options.onMutate?.(variables);
    await options.onSuccess?.(
      {
        job: {
          result_payload: {
            refresh_content_id: "series-1",
            ...shape.payload,
          },
        },
      },
      variables,
      context,
    );

    expect(mocks.toastSuccess).not.toHaveBeenCalled();
    expect(mocks.toastWarning).toHaveBeenCalledWith(
      "Metadata refreshed, but artwork caching did not finish",
      { id: "refresh-toast", description: shape.description },
    );
    // The refresh still committed, so the caches must be invalidated anyway.
    expect(invalidateQueries).toHaveBeenCalled();
  });

  // A refresh can change the numbers and TMDB ID a cached Request chip's
  // request body names, for the series page and every season page.
  it.each([
    {
      label: "a season",
      item: { content_id: "season-2", type: "season", series_id: "series-1", season_number: 2 },
    },
    { label: "the series", item: { content_id: "series-1", type: "series" } },
  ])(
    "reloads missing episodes and season request state after refreshing $label",
    async ({ item }) => {
      const invalidateQueries = vi.fn().mockResolvedValue(undefined);
      const resetQueries = vi.fn().mockResolvedValue(undefined);
      mocks.useQueryClient.mockReturnValue({
        invalidateQueries,
        resetQueries,
        cancelQueries: vi.fn().mockResolvedValue(undefined),
      });

      useRefreshItemMetadata();
      const options = mocks.useMutation.mock.calls[
        mocks.useMutation.mock.calls.length - 1
      ]?.[0] as RefreshMetadataMutationOptions;
      const variables = { item, mode: "quick" } as RefreshMetadataVariables;
      const context = options.onMutate?.(variables);
      const finishing = options.onSuccess?.({ job: { result_payload: {} } }, variables, context);
      // Before any refetch is awaited: a chip clicked meanwhile must not post
      // the request the refresh made stale.
      expect(resetQueries).toHaveBeenCalledWith({
        queryKey: ["requests", "season-state", "series-1"],
      });
      await finishing;

      const missing = ["catalog", "items", "season-2", "unavailable-episodes", "default"];
      expect(
        invalidateQueries.mock.calls.some(([filters]) =>
          filters?.predicate?.({ queryKey: missing }),
        ),
      ).toBe(true);
      expect(resetQueries).toHaveBeenCalledWith({
        queryKey: ["requests", "season-state", "series-1"],
      });
    },
  );

  // A renumbered season keeps its ID, so a cached Request chip would still
  // name the old season number; a series save can change the TMDB ID the
  // chip's request body names.
  it.each([
    {
      label: "a season",
      contentId: "season-2",
      updated: { content_id: "season-2", type: "season", series_id: "series-1", season_number: 3 },
    },
    {
      label: "the series",
      contentId: "series-1",
      updated: { content_id: "series-1", type: "series", series_id: null, tmdb_id: "42" },
    },
  ])(
    "resets the series' season request state after saving $label's metadata",
    async ({ contentId, updated }) => {
      let finishReset!: () => void;
      const resetQueries = vi.fn(
        () =>
          new Promise<void>((resolve) => {
            finishReset = resolve;
          }),
      );
      mocks.useQueryClient.mockReturnValue({ resetQueries });
      mocks.invalidateMediaSurfaceQueries.mockResolvedValue(undefined);

      useUpdateItemMetadata(contentId);
      const options = mocks.useMutation.mock.calls[
        mocks.useMutation.mock.calls.length - 1
      ]?.[0] as {
        onSuccess: (updated: unknown) => Promise<void>;
      };
      let settled = false;
      const saving = options.onSuccess(updated).then(() => {
        settled = true;
      });

      await vi.waitFor(() =>
        expect(resetQueries).toHaveBeenCalledWith({
          queryKey: ["requests", "season-state", "series-1"],
        }),
      );
      expect(settled).toBe(false);
      finishReset();
      await saving;
    },
  );

  // A Complete Refresh can finish minutes later, after the admin has moved on.
  // The page that started it may also have unmounted because the old ID now
  // 404s, so following depends on the URL, not on that page still being mounted.
  it.each([
    { label: "still on the page that started it", laterURL: undefined, follows: true },
    {
      label: "after a skip link changed only the hash",
      laterURL: "/item/movie-1?libraryId=5#main-content",
      follows: true,
    },
    { label: "on another item", laterURL: "/item/movie-2?libraryId=5", follows: false },
    { label: "on another library's page", laterURL: "/item/movie-1?libraryId=6", follows: false },
    { label: "on another page", laterURL: "/search", follows: false },
  ])("follows a replaced item only while $label", async ({ laterURL, follows }) => {
    mocks.useQueryClient.mockReturnValue({
      invalidateQueries: vi.fn().mockResolvedValue(undefined),
      cancelQueries: vi.fn().mockResolvedValue(undefined),
    });
    window.history.pushState(null, "", "/item/movie-1?libraryId=5");
    const onReplaced = vi.fn();

    useRefreshItemMetadata();
    const options = mocks.useMutation.mock.calls[
      mocks.useMutation.mock.calls.length - 1
    ]?.[0] as RefreshMetadataMutationOptions;
    const variables: RefreshMetadataVariables = {
      item: { content_id: "movie-1", type: "movie" },
      mode: "complete",
      onReplaced,
    };

    const context = options.onMutate?.(variables);
    if (laterURL) window.history.pushState(null, "", laterURL);
    await options.onSuccess?.(
      {
        job: { result_payload: { refresh_content_id: "movie-1b", detail_content_id: "movie-1b" } },
      },
      variables,
      context,
    );

    if (follows) {
      expect(onReplaced).toHaveBeenCalledWith("movie-1b");
    } else {
      expect(onReplaced).not.toHaveBeenCalled();
    }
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
    useWatchedStateMutation({ content_id: "series-1", type: "series" });
    const options = mocks.useMutation.mock.calls[
      mocks.useMutation.mock.calls.length - 1
    ]?.[0] as WatchedMutationOptions;

    const updating = options.onMutate?.(true);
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
    options.onError?.(new Error("boom"), true);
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

  it("keeps a rewatch watched when marking it watched again fails", async () => {
    mocks.cancelItemDetailQueries.mockResolvedValueOnce(undefined);
    useWatchedStateMutation({ content_id: "movie-1", type: "movie", user_data: { played: true } });
    const options = mocks.useMutation.mock.calls[
      mocks.useMutation.mock.calls.length - 1
    ]?.[0] as WatchedMutationOptions;

    const context = await options.onMutate?.(true);
    options.onError?.(new Error("boom"), true, context);
    const revert = mocks.updateCatalogItemDetail.mock.calls.at(-1)?.[2] as (
      detail: Record<string, unknown>,
    ) => Record<string, unknown>;
    expect(
      revert({ user_data: { played: true }, user_state: { played: true, is_favorite: false } }),
    ).toMatchObject({ user_data: { played: true }, user_state: { played: true } });
  });

  it("drops a closed player's cached position once a mark lands", () => {
    const queryClient = {};
    mocks.useQueryClient.mockReturnValue(queryClient);
    const related = new Set(["series-1"]);
    mocks.dropInactiveWatchDetail.mockReturnValueOnce(related);
    useWatchedStateMutation({ content_id: "episode-1", type: "episode" });
    const options = mocks.useMutation.mock.calls.at(-1)?.[0] as WatchedMutationOptions;

    options.onSettled?.(undefined, null);
    expect(mocks.dropInactiveWatchDetail).toHaveBeenCalledWith(queryClient, "episode-1");
    expect(mocks.scheduleMediaSurfaceInvalidation).toHaveBeenLastCalledWith(
      queryClient,
      expect.objectContaining({ itemId: "episode-1", knownRelatedIds: related }),
    );

    // A failed mark left the position alone.
    mocks.dropInactiveWatchDetail.mockClear();
    options.onSettled?.(undefined, new Error("boom"));
    expect(mocks.dropInactiveWatchDetail).not.toHaveBeenCalled();
  });

  it("uses read toast copy and refreshes surfaces for ebook watched toggles", async () => {
    useWatchedStateMutation({ content_id: "ebook-1", type: "ebook" });
    const options = mocks.useMutation.mock.calls[
      mocks.useMutation.mock.calls.length - 1
    ]?.[0] as WatchedMutationOptions;

    options.onSuccess?.(undefined, true);
    expect(mocks.toastSuccess).toHaveBeenCalledWith("Marked as read");

    options.onSuccess?.(undefined, false);
    expect(mocks.toastSuccess).toHaveBeenCalledWith("Marked as unread");

    options.onSettled?.();
    // The item's own detail is deliberately not skipped: the server also zeroes
    // the resume position, which the optimistic patch cannot reconstruct.
    expect(mocks.scheduleMediaSurfaceInvalidation).toHaveBeenCalledWith(expect.anything(), {
      itemId: "ebook-1",
      watchedKeys: [],
      skipSimilarItems: true,
    });
  });
});
