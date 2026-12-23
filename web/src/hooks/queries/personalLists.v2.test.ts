// @vitest-environment jsdom

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { createElement } from "react";
import type { ReactNode } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";

import { catalogKeys, itemKeys } from "./keys";
import { useDeleteRating, useSetRating } from "./ratings";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

function createWrapper(
  client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  }),
) {
  return function Wrapper({ children }: { children: ReactNode }) {
    return createElement(QueryClientProvider, { client }, children);
  };
}

type FetchMock = ReturnType<typeof vi.fn<typeof fetch>>;

function stubFetch(handler: (url: URL, init?: RequestInit) => Response): FetchMock {
  const fetchMock = vi.fn<typeof fetch>(async (input, init) =>
    handler(new URL(String(input), "http://localhost"), init),
  );
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function callOf(fetchMock: FetchMock, index = 0) {
  const call = fetchMock.mock.calls[index];
  const init = call?.[1];
  return {
    url: String(call?.[0]),
    method: init?.method ?? "GET",
    headers: (init?.headers ?? {}) as Record<string, string>,
    body: init?.body,
  };
}

function noContent() {
  return new Response(null, { status: 204 });
}

describe("personal lists on the v2 contract", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.mocked(toast.error).mockClear();
  });

  it("sets and deletes ratings, restoring both detail caches after rejected writes", async () => {
    const fetchMock = stubFetch(() => noContent());

    const client = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    const wrapper = createWrapper(client);
    const set = renderHook(() => useSetRating("movie:c"), { wrapper });
    const remove = renderHook(() => useDeleteRating("movie:c"), { wrapper });
    await act(async () => {
      await set.result.current.mutateAsync(7);
      await remove.result.current.mutateAsync();
    });

    const setCall = callOf(fetchMock, 0);
    expect(setCall).toMatchObject({ url: "/api/v2/ratings/movie%3Ac", method: "PUT" });
    expect(JSON.parse(String(setCall.body))).toEqual({ rating: 7 });
    expect(callOf(fetchMock, 1)).toMatchObject({
      url: "/api/v2/ratings/movie%3Ac",
      method: "DELETE",
    });

    const detailKeys = [catalogKeys.itemDetail("movie:c"), itemKeys.detail("movie:c")];
    const otherKey = catalogKeys.itemDetail("movie:other");
    for (const key of detailKeys) {
      client.setQueryData(key, { content_id: "movie:c", user_rating: 3 });
    }
    let otherRating = 1;
    client.setQueryData(otherKey, { content_id: "movie:other", user_rating: otherRating });
    fetchMock.mockImplementation(async () => {
      // Another item's update can land while this mutation is in flight.
      // Its cache must not be captured and rolled back with this item's draft.
      client.setQueryData(otherKey, { content_id: "movie:other", user_rating: ++otherRating });
      return new Response(
        JSON.stringify({
          type: "https://siloserver.org/problems/validation_failed",
          title: "Validation failed",
          status: 422,
          detail: "Rating refused",
          instance: "/api/v2/ratings/movie%3Ac",
        }),
        { status: 422, headers: { "Content-Type": "application/problem+json" } },
      );
    });

    try {
      for (const mutation of [
        () => set.result.current.mutateAsync(2),
        () => remove.result.current.mutateAsync(),
      ]) {
        await act(async () => {
          await expect(mutation()).rejects.toThrow("Rating refused");
        });
        for (const key of detailKeys) {
          expect(client.getQueryData(key)).toMatchObject({ user_rating: 3 });
        }
        expect(client.getQueryData(otherKey)).toMatchObject({ user_rating: otherRating });
      }
    } finally {
      set.unmount();
      remove.unmount();
      client.clear();
    }
  });

  it("keeps an item detail refetched during a rating write that fails", async () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    const wrapper = createWrapper(client);
    const set = renderHook(() => useSetRating("movie:c"), { wrapper });
    const remove = renderHook(() => useDeleteRating("movie:c"), { wrapper });
    const detailKey = catalogKeys.itemDetail("movie:c");

    try {
      for (const mutation of [
        () => set.result.current.mutateAsync(5),
        () => remove.result.current.mutateAsync(),
      ]) {
        client.setQueryData(detailKey, { content_id: "movie:c", title: "Old", user_rating: 3 });
        stubFetch(() => {
          // The open item page refetches after another device's metadata save.
          client.setQueryData(detailKey, { content_id: "movie:c", title: "Saved", user_rating: 3 });
          throw new TypeError("Failed to fetch");
        });
        await act(async () => {
          await expect(mutation()).rejects.toThrow();
        });
        expect(client.getQueryData(detailKey)).toEqual({
          content_id: "movie:c",
          title: "Saved",
          user_rating: 3,
        });
      }
    } finally {
      set.unmount();
      remove.unmount();
      client.clear();
    }
  });
});
