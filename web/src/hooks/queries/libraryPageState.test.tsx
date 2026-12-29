import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import {
  libraryPageStateWriteRetryDelay,
  shouldRetryLibraryPageStateWrite,
  useLibraryPageStatePreference,
} from "./libraryPageState";

const mocks = vi.hoisted(() => ({
  mutateAsync: vi.fn(),
  accountId: 1,
  profileId: "profile-1",
  preference: {
    version: 1 as const,
    libraries: { "3": { search: "tab=collections" } } as Record<string, { search: string }>,
  },
}));

vi.mock("@/utils/storage", () => ({
  storage: {
    KEYS: { PROFILE_ID: "profile_id" },
    get: () => mocks.profileId,
  },
}));

vi.mock("@/hooks/useAuth", () => ({
  useOptionalAuth: () => ({ user: { id: mocks.accountId } }),
}));

vi.mock("@/hooks/queries/settingValues", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/queries/settingValues")>();
  return {
    ...actual,
    useEffectiveSettings: () => ({
      data: {
        "ui.library_page_state": {
          value: mocks.preference,
        },
        "ui.remember_library_page_state": { value: true },
      },
      isLoading: false,
    }),
    useSetSettingValue: () => ({
      mutateAsync: mocks.mutateAsync,
    }),
  };
});

let profileSequence = 0;

describe("useLibraryPageStatePreference", () => {
  beforeEach(() => {
    mocks.mutateAsync.mockReset();
    profileSequence += 1;
    mocks.accountId = profileSequence;
    mocks.profileId = `profile-test-${profileSequence}`;
    mocks.preference = {
      version: 1,
      libraries: { "3": { search: "tab=collections" } },
    };
  });

  it("removes a rejected value before applying later queued writes", async () => {
    let rejectFirst: ((reason?: unknown) => void) | undefined;
    mocks.mutateAsync
      .mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            rejectFirst = reject;
          }),
      )
      .mockResolvedValueOnce({});
    const { result } = renderHook(() => useLibraryPageStatePreference());

    const rejected = result.current.saveLibrarySearch(3, "tab=library&sort=year");
    const rejectedError = rejected.catch((error: unknown) => error);
    const queued = result.current.saveLibrarySearch(9, "tab=collections");

    await waitFor(() => expect(mocks.mutateAsync).toHaveBeenCalledTimes(1));
    await act(async () => {
      rejectFirst?.(v2Problem(429, "rate_limited", "rate limited"));
      expect(await rejectedError).toEqual(v2Problem(429, "rate_limited", "rate limited"));
      await queued;
    });

    expect(mocks.mutateAsync).toHaveBeenCalledTimes(2);
    expect(mocks.mutateAsync.mock.calls[1]![0].value).toEqual({
      version: 1,
      libraries: {
        "3": { search: "tab=collections" },
        "9": { search: "tab=collections" },
      },
    });
  });

  it("serializes whole-document saves across hook remounts", async () => {
    let resolveFirst: ((value: unknown) => void) | undefined;
    mocks.mutateAsync
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = resolve;
          }),
      )
      .mockResolvedValueOnce({});
    const firstHook = renderHook(() => useLibraryPageStatePreference());

    const first = firstHook.result.current.saveLibrarySearch(7, "tab=library&sort=year");
    await waitFor(() => expect(mocks.mutateAsync).toHaveBeenCalledTimes(1));
    expect(mocks.mutateAsync.mock.calls[0]![0].value).toEqual({
      version: 1,
      libraries: {
        "3": { search: "tab=collections" },
        "7": { search: "tab=library&sort=year" },
      },
    });
    firstHook.unmount();

    const secondHook = renderHook(() => useLibraryPageStatePreference());
    const second = secondHook.result.current.saveLibrarySearch(9, "tab=collections");
    await Promise.resolve();
    expect(mocks.mutateAsync).toHaveBeenCalledTimes(1);

    await act(async () => {
      resolveFirst?.({});
      await first;
      await second;
    });

    expect(mocks.mutateAsync).toHaveBeenCalledTimes(2);
    expect(mocks.mutateAsync.mock.calls[1]![0].value).toEqual({
      version: 1,
      libraries: {
        "3": { search: "tab=collections" },
        "7": { search: "tab=library&sort=year" },
        "9": { search: "tab=collections" },
      },
    });
  });

  it("cancels queued writes when the active profile changes", async () => {
    let resolveFirst: ((value: unknown) => void) | undefined;
    mocks.mutateAsync.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveFirst = resolve;
        }),
    );
    const { result, rerender } = renderHook(() => useLibraryPageStatePreference());

    const first = result.current.saveLibrarySearch(7, "tab=library&sort=year");
    const queued = result.current.saveLibrarySearch(9, "tab=collections");
    const queuedError = queued.catch((error: unknown) => error);

    await waitFor(() => expect(mocks.mutateAsync).toHaveBeenCalledTimes(1));
    act(() => {
      mocks.profileId = `${mocks.profileId}-next`;
      rerender();
    });
    await act(async () => {
      resolveFirst?.({});
      await first;
    });

    const cancellation = await queuedError;
    expect(cancellation).toEqual(
      new Error("Library preference write cancelled because the active profile changed"),
    );
    expect(shouldRetryLibraryPageStateWrite(cancellation)).toBe(true);
    expect(libraryPageStateWriteRetryDelay(cancellation, 2_000)).toBe(0);
    expect(mocks.mutateAsync).toHaveBeenCalledTimes(1);
  });

  it("does not carry an old account's overlay into the same profile id", async () => {
    mocks.mutateAsync
      .mockRejectedValueOnce(new TypeError("response connection lost"))
      .mockResolvedValueOnce({});
    const { result, rerender } = renderHook(() => useLibraryPageStatePreference());

    await act(async () => {
      await expect(result.current.saveLibrarySearch(7, "tab=library&sort=year")).rejects.toThrow(
        "response connection lost",
      );
    });

    act(() => {
      mocks.accountId += 10_000;
      rerender();
    });
    await act(async () => {
      await result.current.saveLibrarySearch(9, "tab=collections");
    });

    expect(mocks.mutateAsync.mock.calls[1]![0].value).toEqual({
      version: 1,
      libraries: {
        "3": { search: "tab=collections" },
        "9": { search: "tab=collections" },
      },
    });
  });
});
