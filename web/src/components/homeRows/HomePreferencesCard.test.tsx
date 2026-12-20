import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SETTINGS_API_VERSION } from "@/lib/settingsContract";
import { AdminNextUpDefaultsCard } from "./AdminNextUpDefaultsCard";
import { HomePreferencesCard } from "./HomePreferencesCard";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: request,
}));

afterEach(() => {
  request.mockReset();
});

describe("HomePreferencesCard rewatch capability gating", () => {
  it("hides the rewatch switch and reset control when unsupported, and shows them when supported", () => {
    const baseProps = {
      nextUpMode: "combined",
      nextUpChosen: false,
      onNextUpModeChange: vi.fn(),
      onNextUpReset: vi.fn(),
      newReleasesFirst: false,
      newReleasesFirstChosen: false,
      onNewReleasesFirstChange: vi.fn(),
      onNewReleasesFirstReset: vi.fn(),
      rewatchNextUp: true,
      rewatchNextUpChosen: true,
      onRewatchNextUpChange: vi.fn(),
      onRewatchNextUpReset: vi.fn(),
      hideWatched: false,
      onHideWatchedChange: vi.fn(),
      loaded: true,
      disabled: false,
    };

    const { rerender } = render(<HomePreferencesCard {...baseProps} showRewatchNextUp={false} />);
    expect(screen.queryByRole("switch", { name: /show rewatches in next up/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /use server default/i })).toBeNull();

    rerender(<HomePreferencesCard {...baseProps} showRewatchNextUp />);
    expect(screen.getByRole("switch", { name: /show rewatches in next up/i })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /use server default/i })).toBeInTheDocument();
  });
});

describe("AdminNextUpDefaultsCard rewatch capability gating", () => {
  function mockServer(manifestRevision: number) {
    request.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/settings/contract/capabilities") {
        return {
          api_version: SETTINGS_API_VERSION,
          manifest_revision: manifestRevision,
          supports_batched_effective: true,
          supports_idempotent_writes: true,
          supports_atomic_shortcuts: true,
        };
      }
      if (endpoint === "GET /api/v2/admin/settings") {
        return {
          version: 1,
          settings: {},
        };
      }
      return {};
    });
  }

  it("hides the rewatch default switch on a manifest revision 38 server", async () => {
    mockServer(38);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AdminNextUpDefaultsCard />
      </QueryClientProvider>,
    );

    await waitFor(() =>
      expect(request).toHaveBeenCalledWith("GET /api/v2/settings/contract/capabilities"),
    );
    expect(screen.queryByRole("switch", { name: /show rewatches in next up/i })).toBeNull();
  });

  it("renders the rewatch default switch on a manifest revision 39 server", async () => {
    mockServer(39);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AdminNextUpDefaultsCard />
      </QueryClientProvider>,
    );

    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: /show rewatches in next up/i }),
      ).toBeInTheDocument(),
    );
  });
});
