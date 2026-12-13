import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";

import { requestKeys } from "./keys";
import { useToggleWatchlistTitle } from "./watchlistTitles";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

afterEach(() => vi.unstubAllGlobals());

it("leaves request queries it has nothing to change in alone", async () => {
  // A failed request-status read keeps the missing titles inert; marking a
  // title on the watchlist must not pass the old answer off as a fresh one.
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => Promise.reject(new TypeError("offline"))),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(requestKeys.status(), { requests_enabled: true });
  await client
    .fetchQuery({
      queryKey: requestKeys.status(),
      queryFn: () => Promise.reject(new Error("down")),
      staleTime: 0,
    })
    .catch(() => undefined);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  const { result } = renderHook(() => useToggleWatchlistTitle(), { wrapper });

  await act(() =>
    result.current
      .mutateAsync({ mediaType: "movie", tmdbID: 949, inWatchlist: false, title: "Heat" })
      .catch(() => undefined),
  );

  expect(client.getQueryState(requestKeys.status())?.status).toBe("error");
});

it("marks the title in a request list whose refresh failed without clearing the failure", async () => {
  // The failed refresh keeps its retry and stops paging over old pages, and
  // the bookmark still follows the toggle.
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(null, { status: 204 })),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const list = requestKeys.personMissing("7", undefined);
  client.setQueryData(list, {
    pages: [{ items: [{ media_type: "movie", tmdb_id: 949, in_watchlist: true, request: {} }] }],
    pageParams: [undefined],
  });
  await client
    .fetchQuery({ queryKey: list, queryFn: () => Promise.reject(new Error("down")), staleTime: 0 })
    .catch(() => undefined);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  const { result } = renderHook(() => useToggleWatchlistTitle(), { wrapper });

  await act(() =>
    result.current.mutateAsync({
      mediaType: "movie",
      tmdbID: 949,
      inWatchlist: true,
      title: "Heat",
    }),
  );

  const data = client.getQueryData<{ pages: { items: { in_watchlist: boolean }[] }[] }>(list);
  expect(data?.pages[0]?.items[0]?.in_watchlist).toBe(false);
  expect(client.getQueryState(list)?.status).toBe("error");
});
