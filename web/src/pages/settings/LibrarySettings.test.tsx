import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { createHarness } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import LibrarySettings from "./LibrarySettings";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));
// The page copies these into state in effects, so each must keep its identity.
const libraries = vi.hoisted(() => ({
  available: { data: [{ id: 7, name: "Shows", type: "series" }], isLoading: false },
  display: { disabledLibraryIDs: [], libraryOrder: [], isLoading: false },
}));
vi.mock("@/hooks/queries/libraries", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/libraries")>()),
  useAvailableUserLibraries: () => libraries.available,
  useLibraryDisplayPreferences: () => libraries.display,
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" }, isLoading: false }),
}));

afterEach(() => v2Mock.mockReset());

// The page offers the fallback only once the server's capabilities are known.
// Resetting just the settings it has loaded would leave a stored fallback in force.
it("resets every library override in one request before the server's capabilities are known", async () => {
  v2Mock.mockImplementation((operation: string) => {
    if (operation === "GET /api/v2/settings/contract/capabilities") {
      return Promise.reject(new Error("unavailable"));
    }
    if (operation === "GET /api/v2/settings/values/effective") {
      return Promise.resolve({
        revision: 1,
        items: [
          {
            key: SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
            value: "nl",
            source: "profile_library",
            definition_revision: 1,
          },
        ],
      });
    }
    return Promise.resolve(undefined);
  });
  const { wrapper } = createHarness();
  render(<LibrarySettings />, { wrapper });

  fireEvent.click(await screen.findByRole("button", { name: "Edit playback overrides" }));
  fireEvent.click(await screen.findByRole("button", { name: "Reset to profile defaults" }));

  await waitFor(() =>
    expect(v2Mock).toHaveBeenCalledWith("DELETE /api/v2/library-playback-prefs/{library_id}", {
      path: { library_id: "7" },
    }),
  );
});
