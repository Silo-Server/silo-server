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
