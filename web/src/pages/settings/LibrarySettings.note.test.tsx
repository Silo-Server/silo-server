import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "vitest";
import { createHarness } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import LibrarySettings from "./LibrarySettings";

// jsdom has neither, and the select calls both when it opens.
window.HTMLElement.prototype.scrollIntoView ??= () => {};
window.HTMLElement.prototype.hasPointerCapture ??= () => false;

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

// The field shows the profile's Off at once, but the page still holds the
// library's own Auto until the save and the read after it are done.
it("drops the note as soon as a library goes back to a profile set to Off", async () => {
  const MODE = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;
  let libraryMode: string | null = "auto";
  let finishClear = () => {};
  v2Mock.mockImplementation(
    (operation: string, options?: { query?: { keys?: SettingKey[]; library_ids?: string[] } }) => {
      if (operation === "DELETE /api/v2/settings/values/{key}") {
        return new Promise<void>((resolve) => {
          finishClear = () => {
            libraryMode = null;
            resolve();
          };
        });
      }
      if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
      const own = options?.query?.library_ids ? libraryMode : null;
      return Promise.resolve({
        revision: 1,
        items: (options?.query?.keys ?? []).map((key) => ({
          key,
          value: key === MODE ? (own ?? "off") : SETTING_DEFINITIONS[key].defaultValue,
          source: key !== MODE ? "default" : own ? "profile_library" : "profile",
          definition_revision: 1,
        })),
      });
    },
  );
  const { wrapper } = createHarness();
  render(<LibrarySettings />, { wrapper });
  const user = userEvent.setup();
  const note = () => screen.queryByText(/Choose a preferred subtitle language/);

  await user.click(await screen.findByRole("button", { name: "Edit playback overrides" }));
  await waitFor(() => expect(note()).toBeInTheDocument());
  await user.click(screen.getByLabelText("Subtitle behavior"));
  await user.click(await screen.findByRole("option", { name: /Profile default/ }));
  await waitFor(() =>
    expect(v2Mock).toHaveBeenCalledWith("DELETE /api/v2/settings/values/{key}", expect.anything()),
  );
  expect(note()).not.toBeInTheDocument();
  finishClear();
  // The editor closes once the library has nothing of its own left.
  await screen.findByRole("button", { name: "Edit playback overrides" });
});
