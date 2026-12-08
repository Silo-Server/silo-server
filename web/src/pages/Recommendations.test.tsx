import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import Recommendations from "./Recommendations";

describe("For You while offline", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => {
    cleanup();
    onlineManager.setOnline(true);
    vi.unstubAllGlobals();
  });

  // Offline, the first read is paused rather than failed. It must read as a
  // load that can be retried, never as a library with nothing to recommend.
  it("shows the load error with Retry, not the empty state", async () => {
    const fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal("fetch", fetchMock);
    onlineManager.setOnline(false);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    render(
      <MemoryRouter>
        <QueryClientProvider client={client}>
          <Recommendations />
        </QueryClientProvider>
      </MemoryRouter>,
    );

    expect(await screen.findByText("Failed to load recommendations.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    expect(screen.queryByText("Nothing to show yet")).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
    client.clear();
  });
});
