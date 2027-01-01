import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render } from "@testing-library/react";
import { BrowserRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import { RouteChunkPrewarmer } from "@/App";
import { ROUTE_CHUNK_IDLE_TIMEOUT_MS } from "@/lib/routeChunkPrefetch";

const auth = vi.hoisted(() => ({ user: { id: 1 }, profile: null as { id: string } | null }));
vi.mock("@/hooks/useAuth", async (original) => ({
  ...(await original<typeof import("@/hooks/useAuth")>()),
  useAuth: () => auth,
}));

afterEach(() => {
  vi.useRealTimers();
  window.history.replaceState(null, "", "/");
});

// Home warms these after its rows. Without this, the first title opened from a
// library or search page someone started on waits for its scripts.
it("warms the hot routes on other pages, once a profile is chosen", async () => {
  vi.useFakeTimers();
  const client = new QueryClient();
  const load = vi.fn(async () => {});
  const imports = [load];
  const open = async (path: string, profile: { id: string } | null) => {
    auth.profile = profile;
    window.history.replaceState(null, "", path);
    const view = render(
      <QueryClientProvider client={client}>
        <BrowserRouter>
          <RouteChunkPrewarmer imports={imports} />
        </BrowserRouter>
      </QueryClientProvider>,
    );
    await act(() => vi.advanceTimersByTimeAsync(ROUTE_CHUNK_IDLE_TIMEOUT_MS));
    view.unmount();
  };
  await open("/", { id: "p" });
  await open("/profiles", null);
  expect(load).not.toHaveBeenCalled();
  await open("/library/1", { id: "p" });
  expect(load).toHaveBeenCalledOnce();
});
