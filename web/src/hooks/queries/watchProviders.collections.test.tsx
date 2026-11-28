import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";

import { PERSONAL_SCOPE } from "@/lib/collections/scope";
import { useConnectWatchProviderAPIKey, useDeleteWatchProviderConnection } from "./watchProviders";

vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: vi.fn(async () => ({ provider: "mdblist", connected: true })),
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

// The personal collection capabilities never go stale on their own, so a
// profile that connects MDBList from the editor's note, or disconnects it,
// must get them read again to see (or lose) its own lists.
describe("watch provider connection changes", () => {
  function setup() {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    queryClient.setQueryData(PERSONAL_SCOPE.keys.capabilities, { mdblist_account_lists: false });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const stale = () => queryClient.getQueryState(PERSONAL_SCOPE.keys.capabilities)?.isInvalidated;
    return { wrapper, stale };
  }

  it("reads the collection capabilities again after connecting", async () => {
    const { wrapper, stale } = setup();
    const { result } = renderHook(() => useConnectWatchProviderAPIKey("mdblist"), { wrapper });
    await act(() => result.current.mutateAsync({ apiKey: "key" }));
    expect(stale()).toBe(true);
  });

  it("reads the collection capabilities again after disconnecting", async () => {
    const { wrapper, stale } = setup();
    const { result } = renderHook(() => useDeleteWatchProviderConnection("mdblist"), { wrapper });
    await act(() => result.current.mutateAsync());
    expect(stale()).toBe(true);
  });
});
