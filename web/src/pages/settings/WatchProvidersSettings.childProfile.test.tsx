import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

// A child profile never imports watch history on its own (the server refuses
// turning an import on), so its Watch Providers page says so and lets it
// turn an import off but not on. Exports and scrobbling stay its own.

const state = vi.hoisted(() => {
  const mutate = vi.fn();
  return {
    policy: undefined as unknown,
    mutate,
    mutation: () => ({
      mutate,
      mutateAsync: vi.fn(),
      isPending: false,
      variables: undefined,
      reset: vi.fn(),
    }),
  };
});

vi.mock("@/hooks/queries/watchProviders", async (original) => ({
  ...(await original<typeof import("@/hooks/queries/watchProviders")>()),
  useWatchProviders: () => ({
    data: { providers: [{ key: "simkl", connection_settings: [] }] },
    isLoading: false,
  }),
  useWatchProviderConnection: () => ({
    data: {
      etag: '"1"',
      provider: "simkl",
      display_name: "Simkl",
      capabilities: {
        import_watched: true,
        import_progress: true,
        export_watched: true,
        scrobble: true,
      },
      auth_method: "device_code",
      connected: true,
      import_watched_enabled: false,
      import_progress_enabled: true,
      export_watched_enabled: true,
      export_unwatched_enabled: false,
      import_favorites_enabled: false,
      export_favorites_enabled: false,
      sync_favorite_removals_enabled: false,
      import_watchlist_enabled: false,
      export_watchlist_enabled: false,
      sync_watchlist_removals_enabled: false,
      sync_watchlist_order_enabled: false,
      scrobble_enabled: true,
      import_ratings_enabled: false,
      export_ratings_enabled: false,
      sync_dropped_enabled: false,
      credentials_configured: true,
    },
    isLoading: false,
    isFetching: false,
  }),
  useUpdateWatchProviderConnection: state.mutation,
  useStartWatchProviderDeviceAuth: state.mutation,
  usePollWatchProviderDeviceAuth: state.mutation,
  useConnectWatchProviderAPIKey: state.mutation,
  useDeleteWatchProviderConnection: state.mutation,
  useTriggerWatchProviderSync: state.mutation,
  useWatchProviderSyncRuns: () => ({ data: { runs: [] } }),
}));
vi.mock("@/hooks/queries/history-import", () => ({
  useHistoryImportCapability: () => ({
    data: { state: "available", personal_import_policy: true },
  }),
  useHistoryImportPolicy: () => ({ data: state.policy }),
}));

import WatchProvidersSettings from "./WatchProvidersSettings";

function openSettings() {
  render(
    <MemoryRouter>
      <WatchProvidersSettings />
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Settings" }));
}

beforeEach(() => {
  state.mutate.mockReset();
});
afterEach(cleanup);

it("tells a child profile it can't import and lets it turn an import off, not on", () => {
  state.policy = {
    personal_imports: "own_servers",
    admin_sources_allowed: false,
    own_servers_allowed: false,
    child_profile: true,
    watch_providers: [{ key: "simkl", display_name: "Simkl", allowed: false }],
  };
  openSettings();
  expect(screen.getByText("Child profiles can’t import watch history.")).toBeTruthy();
  const importWatched = screen.getByRole("switch", {
    name: "Import watched history",
  }) as HTMLButtonElement;
  expect(importWatched.disabled).toBe(true);
  const importProgress = screen.getByRole("switch", { name: /progress/i }) as HTMLButtonElement;
  expect(importProgress.disabled).toBe(false);
  fireEvent.click(importProgress);
  expect(state.mutate).toHaveBeenCalledWith({ import_progress_enabled: false });
});

it("leaves a grown-up profile's import switches alone", () => {
  state.policy = {
    personal_imports: "own_servers",
    admin_sources_allowed: true,
    own_servers_allowed: true,
    watch_providers: [{ key: "simkl", display_name: "Simkl", allowed: true }],
  };
  openSettings();
  expect(screen.queryByText("Child profiles can’t import watch history.")).toBeNull();
  const importWatched = screen.getByRole("switch", {
    name: "Import watched history",
  }) as HTMLButtonElement;
  expect(importWatched.disabled).toBe(false);
});
