import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import LibraryPage from "./LibraryPage";

// The profile can see no libraries, so any library id is hidden or missing.
vi.mock("@/hooks/queries/libraries", () => ({
  useUserLibraries: () => ({ data: [], isLoading: false }),
}));
vi.mock("@/hooks/queries/libraryPageState", () => ({
  libraryPageStateWriteRetryDelay: () => 0,
  useLibraryPageStatePreference: () => ({
    ownerKey: "a1:p1",
    isLoading: false,
    preference: { libraries: {} },
    rememberEnabled: false,
    saveLibrarySearch: vi.fn(),
  }),
}));
vi.mock("@/hooks/queries/sections", () => ({ useLibraryLayout: () => ({}) }));
vi.mock("@/hooks/queries/shuffles", () => ({
  useStartShuffle: () => ({ startShuffle: vi.fn(), isStarting: false }),
}));

describe("library page for a library the profile cannot see", () => {
  afterEach(cleanup);

  // Like other missing pages, it is a full unavailable page with a heading and
  // ways on, not a bare line of text.
  it("shows the unavailable page with ways forward", () => {
    render(
      <MemoryRouter initialEntries={["/library/999999"]}>
        <Routes>
          <Route path="/library/:libraryId" element={<LibraryPage />} />
        </Routes>
      </MemoryRouter>,
    );

    expect(
      screen.getByRole("heading", {
        name: "This library is hidden or unavailable for your account.",
      }),
    ).toBeTruthy();
    expect(
      screen
        .getByRole("link", { name: "Manage library visibility in Settings" })
        .getAttribute("href"),
    ).toBe("/settings/libraries");
    expect(screen.getByRole("link", { name: "Go home" }).getAttribute("href")).toBe("/");
  });
});
