import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { expect, it, vi } from "vitest";

import LibraryPage from "./LibraryPage";

const saved = vi.hoisted(() => ({ search: "" }));
vi.mock("@/hooks/queries/libraryPageState", () => ({
  libraryPageStateWriteRetryDelay: () => null,
  useLibraryPageStatePreference: () => ({
    ownerKey: "p",
    isLoading: false,
    rememberEnabled: true,
    preference: { libraries: { "1": { search: saved.search } } },
    saveLibrarySearch: () => Promise.resolve(),
  }),
}));
vi.mock("@/hooks/queries/libraries", () => ({
  useUserLibraries: () => ({
    data: [{ id: 1, name: "Books", type: "books", book_formats: ["audiobook", "ebook"] }],
    isLoading: false,
  }),
}));
vi.mock("@/hooks/queries/sections", () => ({ useLibraryLayout: () => ({}) }));
vi.mock("@/hooks/queries/shuffles", () => ({ useStartShuffle: () => ({}) }));
vi.mock("./LibraryRecommended", () => ({ default: () => null }));
vi.mock("./LibraryBrowse", () => ({ default: () => null }));
vi.mock("./LibraryCollections", () => ({ default: () => null }));

// Home and all formats are the empty address, which is also that of a first visit.
it.each([
  ["?tab=library", "tab", "Home"],
  ["?format=ebook", "radio", "All"],
])("keeps the choice made on a page opened at %s", async (search, role, name) => {
  saved.search = search.slice(1);
  const router = createMemoryRouter([{ path: "/library/:libraryId", element: <LibraryPage /> }], {
    initialEntries: [`/library/1${search}`],
  });
  render(<RouterProvider router={router} />);
  const [choice] = await screen.findAllByRole(role, { name });
  fireEvent.mouseDown(choice!);
  fireEvent.click(choice!);
  await waitFor(() => expect(router.state.location.search).toBe(""));
  // The saved address would be back by the next render.
  await waitFor(() => expect(choice!.getAttribute("data-state")).toMatch(/active|checked/));
  expect(router.state.location.search).toBe("");
});
